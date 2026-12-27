# Transactional Outbox & CDC Implementation Progress

**Status:** Implemented & Verified (Phases 1–5 Complete)

---

## 1. Summary of What Was Done

Replaced direct post-commit NATS publishes in `transaction-svc` with the **Transactional Outbox + CDC (Debezium Server → NATS JetStream)** pattern, eliminating dual-write gaps while keeping the NATS / `product-svc` event contract unchanged.

### Before vs. After

```mermaid
flowchart LR
    subgraph Before["Before (Direct Dual-Write)"]
        T1[transaction-svc] -->|1. SQL TX| PG1[(PostgreSQL)]
        T1 -->|2. Direct Publish| N1[(NATS JetStream\nTRANSACTION_STREAM)]
        N1 -->|3. Consume| P1[product-svc]
    end

    subgraph After["After (Transactional Outbox + CDC)"]
        T2[transaction-svc] -->|1. Single Atomic SQL TX:\ntransactions + outbox_events| PG2[(PostgreSQL\nWAL)]
        PG2 -->|2. Logical Replication\npgoutput| DBZ[Debezium Server\nEventRouter SMT]
        DBZ -->|3. Publish raw JSON\nto same subject| N2[(NATS JetStream\nTRANSACTION_STREAM)]
        N2 -->|4. Consume\nIdempotent| P2[product-svc]
    end
```

---

## 2. Changes by Phase

### Phase 1: Infrastructure Setup
- **`docker-compose.yaml`**:
  - Enabled PostgreSQL logical replication (`wal_level=logical`, `max_replication_slots=4`, `max_wal_senders=4`).
  - Added `nats-init` (`natsio/nats-box:latest`) to wait for NATS JetStream and idempotently create `TRANSACTION_STREAM` (`transaction.settled`, `transaction.committed`, `transaction.canceled`, `transaction.expired`).
  - Added `debezium` (`quay.io/debezium/server:2.7`) configured via environment variables (`DEBEZIUM_*`), depending on `nats-init` completing successfully.
  - Configured `EventRouter` SMT with `route.topic.replacement=\${routedByValue}`, `table.expand.json.payload=true`, and `schemas.enable=false` so raw JSON lands on the exact NATS subjects.
- **`debezium/application.properties`**: Added as reference configuration.

### Phase 2: Outbox Table & Repository (`transaction-svc`)
- **`transaction-svc/db/migrations/20261226215000_create_outbox_events_table.sql`**: Created `outbox_events` table (`id`, `aggregatetype`, `aggregateid`, `type`, `payload`, `created_at`).
- **`transaction-svc/internal/entity/outbox_event_entity.go`**: Added `entity.OutboxEvent`.
- **`transaction-svc/internal/repository/outbox_repository.go`**: Added `repository.OutboxRepository.Insert(ctx, db, event)` which inserts and immediately deletes the row within the same SQL transaction (Debezium captures the `INSERT` from WAL while keeping the table empty).

### Phase 3: Atomic Outbox Writes (`transaction-svc`)
- **`transaction-svc/internal/usecase/transaction_usecase.go`**:
  - `CreateTransaction`: Inserts `transaction.committed` inside the SQL transaction; inserts standalone `transaction.canceled` on DB failure.
  - `CheckAndUpdateTransaction`: Inserts `transaction.settled`, `transaction.expired` (for both `EXPIRED` and `FAILED`), or `transaction.canceled` inside the SQL transaction right after `UpdateCallback`.
- **`transaction-svc/internal/usecase/cancelation_usecase.go`**:
  - `ExpireFinalTransaction`: Inserts `transaction.expired` inside the SQL transaction.
  - `CancelPendingTransaction`: Inserts `transaction.canceled` inside the SQL transaction.
- **`transaction-svc/cmd/web/main.go` & `transaction-svc/cmd/worker/main.go`**: Wired `OutboxRepository` into usecases. (`MessagingAdapter` remains for `listener_usecase.go`'s `webhook.notify`.)

### Phase 4: Consumer Idempotency & Safety (`product-svc`)
- **`product-svc/internal/usecase/product_transaction_usecase.go`**:
  - `updateAndRestoreProductTransactions`: Skips stock restoration if `product_transactions` is already in a terminal state (`CANCELED`, `EXPIRED`, `SETTLED`).
  - `updateProductTransactionsStatus`: Skips duplicate target statuses and ignores out-of-order transitions from terminal states.
- **`product-svc/internal/delivery/consumer/transaction/consumer_handler.go`**: Replaced `uuid.MustParse` with `uuid.Parse` + graceful error handling.

### Phase 5: Verification Results
- **Go build**: `go build ./...` passed with zero errors (after updating `github.com/bytedance/sonic` to `@latest` for Go 1.25 compatibility).
- **Migrations**: Created `user_db`, `product_db`, `transaction_db` and ran all Goose migrations (`make user-migrate-up`, `make product-migrate-up`, `make transaction-migrate-up`).
- **Debezium WAL**: Verified `transaction_outbox_slot` replication slot and `transaction_outbox_pub` publication created and streaming.
- **End-to-End CDC**: Verified `outbox_events` insert+delete streamed raw JSON `{"status":"COMMITED","transaction_id":"..."}` to `transaction.committed` in `TRANSACTION_STREAM` and deserialized cleanly into `TransactionEvent`.
- **Fault-Injection Test**: Stopped `nats`, committed a `transaction.expired` outbox row while NATS was down, restarted `nats`, and confirmed Debezium automatically replayed the event without data loss.
- **`nats-init` check**: Verified `nats-init` runs idempotently and exits with code 0.

---

## 3. What Stayed the Same vs. What Changed

| Layer | Stayed the Same | Changed |
| :--- | :--- | :--- |
| **NATS Contract** | Stream `TRANSACTION_STREAM`, subjects `transaction.*`, raw JSON `TransactionEvent` | `nats-init` pre-creates stream on boot |
| **`product-svc`** | Consumer subscriptions & JSON unmarshaling | Added idempotency guards & safe UUID parsing |
| **`transaction-svc`** | Domain tables, HTTP/gRPC/Asynq flows | Atomic outbox inserts replace post-commit NATS publishes |
| **Delivery** | Async event-driven Saga | Eliminated dual-write loss via WAL replay |

---

## 4. Next Steps
1. Start the Go services (`make start-user-svc`, `make start-product-svc`, `make start-transaction-svc`, `make start-transaction-worker`) and run full API checkout/settlement/expiration tests.
2. Review and commit changes (`git status` / `git diff`).
