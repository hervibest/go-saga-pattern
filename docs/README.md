# Documentation Index

Welcome to the documentation for **go-saga-pattern**, a distributed transaction system in Go implementing the **Saga Orchestration Pattern** across microservices.

## Documents

| Document | Description |
| :--- | :--- |
| [Architecture](architecture.md) | System overview, runnable services, infrastructure stack, service discovery, and resilience patterns. |
| [Business Logic](business-logic.md) | Detailed business rules, Saga orchestration flow, state machines, payment confirmation, expiration, and known implementation notes. |
| [API, Events & Data Reference](api-and-events.md) | HTTP endpoints, gRPC contracts, NATS JetStream streams/subjects, Asynq tasks, and PostgreSQL schemas. |
| [Known Issues & Technical Debt](known-issues.md) | Verified logic bugs, transaction/consistency issues, and build/tooling caveats with recommended fixes. |
| [CDC & Transactional Outbox Plan](cdc-outbox-plan.md) | Implementation plan for replacing direct dual-writes with a Transactional Outbox and Debezium Server CDC into NATS JetStream. |
| [CDC & Transactional Outbox Progress](cdc-outbox-progress.md) | Implementation summary, phase-by-phase changes, and verification results for the Transactional Outbox + Debezium CDC migration. |
| [Switchable Broker Plan (NATS ↔ Kafka)](kafka-migration-plan.md) | Plan for making NATS JetStream and Apache Kafka (KRaft) switchable via Docker Compose profiles and `MESSAGING_BROKER`. |

---

## Local Development Quick Start

### Prerequisites
- **Go** 1.23+
- **Docker & Docker Compose**
- **Goose** (`github.com/pressly/goose/v3`) for database migrations
- **Midtrans Sandbox Account** (Server Key for Snap & CoreAPI)
- `.env` file in the repository root (referenced by `Makefile` and `docker-compose.yaml`)

### 1. Start Infrastructure
Start PostgreSQL (logical replication enabled), Redis, NATS JetStream (`nats-init` bootstraps `TRANSACTION_STREAM`), Debezium Server, and Consul:
```bash
docker compose up -d
```

### 2. Run Database Migrations
Create the three databases (`USER_DB_NAME`, `PRODUCT_DB_NAME`, `TRANSACTION_DB_NAME`), then run:
```bash
make user-migrate-up
make product-migrate-up
make transaction-migrate-up
```

### 3. Start Services
Run each service in a separate terminal:
```bash
make start-user-svc            # User HTTP + gRPC server
make start-product-svc         # Product HTTP + gRPC server + NATS consumer
make start-transaction-svc     # Transaction HTTP server (Saga Orchestrator)
make start-transaction-worker  # Asynq worker + NATS webhook consumer + GoCron scheduler
make start-listener-svc        # Stateless Midtrans webhook HTTP listener
```

### Key Environment Variables
- **Database**: `DB_HOST`, `DB_PORT`, `DB_USERNAME`, `DB_PASSWORD`, `USER_DB_NAME`, `PRODUCT_DB_NAME`, `TRANSACTION_DB_NAME`
- **Infrastructure**: `REDIS_PORT`, `NATS_PORT`, `NATS_MONITORING_PORT`, `CONSUL_PORT`
- **Transaction Timers**:
  - `TRANSACTION_EXPIRATION_TTL` — First expiration delay in seconds (default: `60`)
  - `TRANSACTION_EXPIRATION_FINAL_TTL` — Final expiration delay in seconds (default: `120`)
  - `TRANSACTION_CHECK_SCHEDULER_IN_SECONDS` — Midtrans polling interval in seconds (default: `60`)
