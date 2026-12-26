# Transactional Outbox & CDC Implementation Plan

## 1. Problem Statement (Current Dual-Write Gaps)

Currently, `transaction-svc` commits state changes to PostgreSQL and then publishes Saga events to NATS JetStream (or enqueues Asynq tasks in Redis) in separate, non-atomic steps:

| Location | Current Behavior | Failure Scenario |
| :--- | :--- | :--- |
| `CreateTransaction` (`transaction_usecase.go`) | Commits `transactions` + `transaction_details`, then publishes `transaction.committed` to NATS. | If NATS is unavailable or the service crashes after commit, `product-svc` stays stuck in `RESERVED`. |
| `CreateTransaction` compensation (`transaction_usecase.go`) | On DB error, publishes `transaction.canceled` directly to NATS. | If the NATS publish fails, reserved stock in `product-svc` is permanently leaked. |
| `ExpireFinalTransaction` (`cancelation_usecase.go`) | Commits `EXPIRED_CHECKED_INVALID`, then publishes `transaction.expired` to NATS. | If publish fails, Asynq retries see `EXPIRED_CHECKED_INVALID`, return `nil`, and stock is never restored. |
| `CheckAndUpdateTransaction` (`transaction_usecase.go`) | Updates transaction status in PostgreSQL, then publishes `transaction.settled` / `expired` / `canceled`. | Crash or broker outage after commit leaves `product-svc` out of sync. |

---

## 2. Target Architecture

Use the **Transactional Outbox Pattern** paired with **Change Data Capture (CDC)** via **Debezium Server** streaming directly from PostgreSQL WAL into **NATS JetStream** (no Kafka/Zookeeper required).

```mermaid
flowchart LR
    TrxSvc[transaction-svc] -->|1. Atomic SQL TX:\ntransactions + outbox_events| PG[(PostgreSQL\nwal_level=logical)]
    PG -->|2. Logical Replication\npgoutput WAL| Debezium[Debezium Server\nEventRouter SMT]
    Debezium -->|3. Publish to subject\ntransaction.*| NATS[(NATS JetStream\nTRANSACTION_STREAM)]
    NATS -->|4. At-least-once\nIdempotent Consumer| ProductSvc[product-svc]
```

---

## 3. Implementation Phases

### Phase 1: Infrastructure Setup (`docker-compose.yaml`)
1. **Enable PostgreSQL Logical Replication**
   - Update `postgres` service command:
     ```yaml
     command:
       - "postgres"
       - "-c"
       - "wal_level=logical"
       - "-c"
       - "max_replication_slots=4"
       - "-c"
       - "max_wal_senders=4"
     ```
2. **Add Debezium Server (`quay.io/debezium/server`)**
   - Configure `debezium/application.properties` with:
     - **Source:** PostgreSQL (`pgoutput` plugin) watching `public.outbox_events` in `TRANSACTION_DB_NAME`.
     - **Transform:** Debezium `EventRouter` SMT to route each outbox row to its NATS subject (`transaction.committed`, `transaction.canceled`, `transaction.expired`, `transaction.settled`) with the raw JSON payload.
     - **Sink:** Native `nats-jetstream` sink pointing to the existing `nats` container (`TRANSACTION_STREAM`).

### Phase 2: Outbox Table & Repository (`transaction-svc`)
1. **Database Migration** (`transaction-svc/db/migrations/`)
   - Add `outbox_events` table:
     ```sql
     CREATE TABLE outbox_events (
         id UUID PRIMARY KEY,
         aggregatetype VARCHAR(100) NOT NULL, -- e.g. transaction.committed
         aggregateid VARCHAR(100) NOT NULL,   -- transaction_id
         type VARCHAR(100) NOT NULL,          -- COMMITED | CANCELLED | EXPIRED | SETTLED
         payload JSONB NOT NULL,              -- {"transaction_id": "...", "status": "..."}
         created_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
     );
     ```
2. **Entity & Repository**
   - Create `entity.OutboxEvent` and `repository.OutboxRepository` with `Insert(ctx, tx, event)` accepting `store.Querier` / `store.Transaction`.

### Phase 3: Atomic Outbox Writes (`transaction-svc`)
Replace post-commit `messagingAdapter.Publish(...)` calls with `outboxRepo.Insert(ctx, tx, ...)` **inside** the same `store.BeginTransaction`:
1. **`CreateTransaction`**:
   - Insert `transaction.committed` into `outbox_events` inside the same SQL transaction as `transactions` and `transaction_details`.
   - For the DB-failure compensation path, insert a standalone `transaction.canceled` row into `outbox_events` so Debezium guarantees delivery to `product-svc`.
2. **`ExpireFinalTransaction`**:
   - Insert `transaction.expired` into `outbox_events` inside the same SQL transaction that sets `EXPIRED_CHECKED_INVALID`.
3. **`CheckAndUpdateTransaction`**:
   - Insert `transaction.settled` / `transaction.expired` / `transaction.canceled` into `outbox_events` inside the same SQL transaction that updates the transaction status.

### Phase 4: Consumer Idempotency (`product-svc`)
Because CDC + Outbox provides **at-least-once** delivery:
1. Verify all `product-svc` NATS consumers (`transaction.committed`, `transaction.settled`, `transaction.canceled`, `transaction.expired`) guard against duplicate delivery (e.g., check current `product_transactions.status` before mutating or restoring stock so stock is never restored twice).
2. Confirm the JSON payload emitted by Debezium `EventRouter` deserializes cleanly into `event.TransactionEvent`.

### Phase 5: Verification
1. Start infrastructure (`docker compose up -d`), run migrations, and verify Debezium creates the PostgreSQL logical replication slot.
2. Run end-to-end checkout, expiration, and settlement flows and confirm events land in `TRANSACTION_STREAM` and update `product-svc`.
3. **Fault-injection test:** Stop NATS during a checkout/expiration DB commit, restart NATS, and verify Debezium automatically replays the outbox event without data loss.
