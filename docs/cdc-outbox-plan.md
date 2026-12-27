# Transactional Outbox & CDC Implementation Plan

## 1. Problem Statement (Current Dual-Write Gaps)

Currently, `transaction-svc` commits state changes to PostgreSQL and then publishes Saga events to NATS JetStream (or enqueues Asynq tasks in Redis) in separate, non-atomic steps:

| Location | Current Behavior | Failure Scenario |
| :--- | :--- | :--- |
| `CreateTransaction` (`transaction_usecase.go`) | Commits `transactions` + `transaction_details`, then publishes `transaction.committed` to NATS. | If NATS is unavailable or the service crashes after commit, `product-svc` stays stuck in `RESERVED`. |
| `CreateTransaction` compensation (`transaction_usecase.go`) | On DB error, publishes `transaction.canceled` directly to NATS. | If the NATS publish fails, reserved stock in `product-svc` is permanently leaked. |
| `ExpireFinalTransaction` (`cancelation_usecase.go`) | Commits `EXPIRED_CHECKED_INVALID`, then publishes `transaction.expired` to NATS. | If publish fails, Asynq retries see `EXPIRED_CHECKED_INVALID`, return `nil`, and stock is never restored. |
| `CheckAndUpdateTransaction` (`transaction_usecase.go`) | Updates transaction status in PostgreSQL, then publishes `transaction.settled` / `expired` / `canceled`. | Crash or broker outage after commit leaves `product-svc` out of sync. |
| `CancelPendingTransaction` (`cancelation_usecase.go`) | Updates transaction to `CANCELED_BY_USER`, but never publishes `transaction.canceled`. | Reserved stock in `product-svc` is never restored if this flow is invoked. |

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
     - **Transform:** Debezium `EventRouter` SMT to route each outbox row to its NATS subject (`transaction.committed`, `transaction.canceled`, `transaction.expired`, `transaction.settled`) with the raw JSON payload:
       - Set `route.topic.replacement=${routedByValue}` (otherwise `EventRouter` defaults to `outbox.event.<aggregatetype>`).
       - Set `table.expand.json.payload=true` and `debezium.format.value.schemas.enable=false` so `product-svc` receives raw `{"transaction_id":"...","status":"..."}` JSON without schema wrappers or string-escaping.
     - **Sink:** Native `nats-jetstream` sink pointing to the existing `nats` container (`TRANSACTION_STREAM`).
   - **Stream Startup Dependency:** `TRANSACTION_STREAM` is currently created by `product-svc` (`InitTransactionStream`). Ensure the stream exists before Debezium begins publishing (either via startup ordering or a NATS stream init step).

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
   - **Table Growth / Cleanup:** Since Debezium reads from PostgreSQL WAL, `outbox_events` rows are not automatically deleted. Either delete the row immediately after insert within the same transaction (Debezium still captures the `INSERT` from WAL) or add a periodic cleanup job.

### Phase 3: Atomic Outbox Writes (`transaction-svc`)
Replace post-commit `messagingAdapter.Publish(...)` calls with `outboxRepo.Insert(ctx, tx, ...)` **inside** the same `store.BeginTransaction`:
1. **`CreateTransaction`**:
   - Insert `transaction.committed` into `outbox_events` inside the same SQL transaction as `transactions` and `transaction_details`.
   - For the DB-failure compensation path, insert a standalone `transaction.canceled` row into `outbox_events` so Debezium guarantees delivery to `product-svc`.
2. **`ExpireFinalTransaction`**:
   - Insert `transaction.expired` into `outbox_events` inside the same SQL transaction that sets `EXPIRED_CHECKED_INVALID`.
3. **`CheckAndUpdateTransaction`**:
   - Insert `transaction.settled` (`TransactionStatusSuccess`), `transaction.expired` (both `TransactionStatusExpired` **and** `TransactionStatusFailed`), or `transaction.canceled` (`TransactionStatusCancelled`) into `outbox_events` inside the same SQL transaction that updates the transaction status.
   - Placing the insert inside the transaction after `UpdateCallback` also ensures no event is emitted on early returns (e.g., when `InternalStatus` is already final or `MidtransTransactionStatus == pending`).
4. **`CancelPendingTransaction`** (`cancelation_usecase.go`):
   - Insert `transaction.canceled` into `outbox_events` inside the same SQL transaction that marks the transaction `CANCELED_BY_USER`.
5. **Wiring Scope**:
   - Inject `OutboxRepository` in both `transaction-svc/cmd/web/main.go` and `transaction-svc/cmd/worker/main.go`.
   - Keep `MessagingAdapter` for `listener_usecase.go` (`webhook.notify`), which is outside the transactional outbox scope.

### Phase 4: Consumer Idempotency & Safety (`product-svc`)
Because CDC + Outbox provides **at-least-once** delivery and current consumers do **not** guard against duplicates or out-of-order events:
1. **Prevent double stock restoration** in `updateAndRestoreProductTransactions` (`product_transaction_usecase.go`):
   - Check the current `product_transactions.status` before calling `RestoreQuantity`; if already `CANCELED`, `EXPIRED`, or `SETTLED`, treat as a no-op and return `nil`.
2. **Prevent state regression** in `updateProductTransactionsStatus` (`product_transaction_usecase.go`):
   - Guard valid state transitions so an out-of-order or retried `transaction.committed` cannot overwrite `SETTLED`, `CANCELED`, or `EXPIRED`.
3. **Avoid consumer panics** in `consumer_handler.go`:
   - Replace `uuid.MustParse(event.TransactionID)` with `uuid.Parse(event.TransactionID)` and handle parse errors gracefully instead of panicking the consumer goroutine.
4. Confirm the JSON payload emitted by Debezium `EventRouter` deserializes cleanly into `event.TransactionEvent`.

### Phase 5: Verification
1. Start infrastructure (`docker compose up -d`), run migrations, and verify Debezium creates the PostgreSQL logical replication slot.
2. Run end-to-end checkout, expiration, and settlement flows and confirm events land in `TRANSACTION_STREAM` and update `product-svc`.
3. **Fault-injection test:** Stop NATS during a checkout/expiration DB commit, restart NATS, and verify Debezium automatically replays the outbox event without data loss.
