# System Architecture

## Overview

The system is a Go monorepo structured around **Clean Architecture** (`cmd` → `delivery` → `usecase` → `repository` / `adapter` → `entity`) with a shared `commoner` package for constants, enums, error handling, Consul service discovery, logging, and HTTP/gRPC helpers.

It consists of **3 domain microservices** deployed as **5 runnable binaries**:

| Binary | Entrypoint | Responsibilities |
| :--- | :--- | :--- |
| **User Service** | `user-svc/cmd/web/main.go` | HTTP auth API (Fiber) + gRPC `UserService` for token verification. |
| **Product Service** | `product-svc/cmd/web/main.go` | HTTP product CRUD API (Fiber) + gRPC `ProductService` for stock reservation/ownership + NATS JetStream consumer for Saga events. |
| **Transaction Web** | `transaction-svc/cmd/web/main.go` | HTTP checkout & query API (Fiber) acting as the **Saga Orchestrator**. |
| **Transaction Worker** | `transaction-svc/cmd/worker/main.go` | Background processor running: (1) Asynq expiration workers, (2) NATS webhook consumer, and (3) GoCron Midtrans status poller. |
| **Webhook Listener** | `transaction-svc/cmd/listener/main.go` | Stateless HTTP endpoint receiving Midtrans webhooks and publishing them directly to NATS JetStream (`webhook.notify`). |

---

## High-Level Component Diagram

```mermaid
flowchart LR
    Client([Client / Frontend]) -->|HTTP| UserSvc[user-svc]
    Client -->|HTTP| ProductSvc[product-svc]
    Client -->|HTTP| TrxWeb[transaction-svc: web]
    Midtrans([Midtrans Gateway]) -->|Webhook HTTP| Listener[transaction-svc: listener]

    TrxWeb -->|gRPC Auth| UserSvc
    TrxWeb -->|gRPC Reserve / OwnerGet| ProductSvc
    ProductSvc -->|gRPC Auth| UserSvc

    TrxWeb -->|Snap API| Midtrans
    TrxWeb -->|Enqueue expire tasks| Redis[(Redis / Asynq)]

    Listener -->|Publish webhook.notify| NATS[(NATS JetStream)]
    NATS -->|Consume webhook.notify| TrxWorker[transaction-svc: worker]
    NATS -->|Consume transaction.*| ProductSvc
    Redis -->|Dequeue expire tasks| TrxWorker

    TrxWorker -->|CoreAPI Poll| Midtrans

    UserSvc --- PG[(PostgreSQL\nwal_level=logical)]
    ProductSvc --- PG
    TrxWeb -->|Atomic TX + outbox_events| PG
    TrxWorker -->|Atomic TX + outbox_events| PG
    PG -->|WAL pgoutput| Debezium[Debezium Server\nEventRouter SMT]
    Debezium -->|Publish transaction.*| NATS
    UserSvc --- Redis
```

---

## Infrastructure Stack

| Component | Technology | Role |
| :--- | :--- | :--- |
| **Web Framework** | Fiber v2 + Sonic JSON | High-performance HTTP servers. |
| **RPC** | gRPC + Protobuf | Synchronous inter-service calls (Auth, Stock Reservation, Ownership check). |
| **Service Discovery** | HashiCorp Consul | Registers and discovers gRPC service instances (`commoner/discovery/consul`). |
| **Database** | PostgreSQL 17 (`pgx/v5` + `scany`) | Database-per-service pattern (separate DBs for User, Product, Transaction) with `wal_level=logical` for CDC. |
| **CDC / Outbox Relay** | Debezium Server 2.7 (`EventRouter` SMT) | Streams `outbox_events` inserts from PostgreSQL WAL directly to NATS JetStream subjects (`transaction.*`). |
| **Message Broker** | NATS JetStream (`nats-init` bootstrap) | Durable pub/sub for Saga events (`TRANSACTION_STREAM`) and webhooks (`WEBHOOK_NOTIFY_STREAM`). |
| **Cache & Task Queue** | Redis 7 + Asynq | User session/revocation cache, delayed expiration jobs, and circuit-breaker recovery stream (`midtrans:recovery`). |
| **Scheduler** | GoCron v2 | Periodic polling of pending/expired transactions against Midtrans CoreAPI. |
| **Payment Gateway** | Midtrans (Snap & CoreAPI) | Payment token generation and transaction status verification. |

---

## Resilience Patterns

1. **Circuit Breaker (`sony/gobreaker`) on Midtrans**:
   - Wraps both `CreateSnapshot` (Snap) and `CheckTransactionStatus` (CoreAPI) with a 5-second per-request timeout.
   - Trips open when `Requests >= 5` and failure ratio `>= 60%` (`Interval: 60s`, `Timeout: 10s`, `MaxRequests: 3` in half-open).
   - When transitioning from `Open` → `HalfOpen`/`Closed`, publishes a recovery signal to Redis Stream `midtrans:recovery`.
2. **Async Exponential Backoff & Stream Recovery**:
   - If `CreateSnapshot` fails during checkout, the transaction is still returned to the user without a token, while a background goroutine retries up to 5 times (`2s, 4s, 8s, 16s, 32s`).
   - If the circuit breaker is open or retries exhaust, the goroutine blocks on Redis Stream `midtrans:recovery` (`XREAD`) and retries once Midtrans recovers.
3. **Dual Payment Confirmation (Webhook + Polling)**:
   - Midtrans webhooks are decoupled via the stateless Listener → NATS JetStream → Worker.
   - A GoCron scheduler runs concurrently to catch missed webhooks using a two-stage worker pool (10 pollers → 5 updaters).
4. **Consumer Retry Policy**:
   - `product-svc` NATS consumers use explicit ACK, `MaxDeliver: 5`, backoff `[1s, 5s, 10s]`, and `AckWait: 30s`. `ErrInvalidArgument` is ACKed immediately (non-retryable); other errors are NAKed with a 10s delay.
   - `transaction-svc` webhook consumer retries only on `ErrInternal` (`NAK`); business/validation errors are ACKed.
