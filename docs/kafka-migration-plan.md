# Switchable Messaging Broker Plan (NATS JetStream ↔ Apache Kafka)

## 1. Goal

Make the messaging broker **pluggable via configuration** (`MESSAGING_BROKER=nats|kafka`) so the system can switch between **NATS JetStream** and **Apache Kafka (KRaft)** without rewriting business logic.

Because the repository already follows Clean Architecture and uses **Transactional Outbox + Debezium Server CDC** for Saga events, the domain usecases and event contracts (`transaction.committed`, `transaction.canceled`, `transaction.expired`, `transaction.settled`, `webhook.notify`) remain **100% identical** across both brokers.

```mermaid
flowchart LR
    TrxSvc[transaction-svc\nweb & worker] -->|Atomic SQL TX:\ntransactions + outbox_events| PG[(PostgreSQL\nWAL pgoutput)]

    subgraph NATS["Profile: nats (MESSAGING_BROKER=nats)"]
        PG --> DBZ_N[debezium-nats\nEventRouter SMT]
        DBZ_N --> NATS_B[(NATS JetStream)]
    end

    subgraph KAFKA["Profile: kafka (MESSAGING_BROKER=kafka)"]
        PG --> DBZ_K[debezium-kafka\nEventRouter SMT]
        DBZ_K --> KAFKA_B[(Apache Kafka KRaft)]
    end

    NATS_B --> Cons[product-svc &\ntransaction-svc worker]
    KAFKA_B --> Cons
```

---

## 2. Implementation Phases

### Phase 1: Infrastructure — Docker Compose Profiles (`docker-compose.yaml`)
1. **Shared Services (no profile):** `postgres` (`wal_level=logical`), `redis`, `consul`.
2. **`nats` Profile (`profiles: ["nats"]`):**
   - `nats` (`nats:2.11.2-alpine`)
   - `nats-init` (`natsio/nats-box:latest`)
   - `debezium-nats` (`quay.io/debezium/server:2.7`, `DEBEZIUM_SINK_TYPE=nats-jetstream`)
3. **`kafka` Profile (`profiles: ["kafka"]`):**
   - `kafka` (`apache/kafka` or `confluentinc/cp-kafka` in **KRaft mode**, no ZooKeeper)
   - `kafka-init` (one-shot container creating topics: `transaction.committed`, `transaction.canceled`, `transaction.expired`, `transaction.settled`, `webhook.notify`, plus optional DLQ topics `transaction.dlq`, `webhook.notify.dlq`)
   - `debezium-kafka` (`quay.io/debezium/server:2.7`, `DEBEZIUM_SINK_TYPE=kafka`, `DEBEZIUM_SINK_KAFKA_PRODUCER_BOOTSTRAP_SERVERS=kafka:9092`, same `EventRouter` SMT)
4. **Usage:**
   ```bash
   # Run with NATS JetStream
   docker compose --profile nats up -d

   # Or switch to Apache Kafka
   docker compose --profile kafka up -d
   ```

> **Note on PostgreSQL Replication Slot:** Use distinct replication slot names (`transaction_outbox_slot_nats` vs `transaction_outbox_slot_kafka`) or drop the inactive slot when switching profiles so PostgreSQL does not retain unconsumed WAL segments.

---

### Phase 2: Go Kafka Client & Producer (`transaction-svc`)
1. **Add Go Kafka Client (`go.mod`):**
   - Add `github.com/twmb/franz-go` (pure Go, no CGO, full Kafka protocol & consumer group support).
2. **Saga Outbox Producers (`transaction-svc` Web & Worker):**
   - **Zero code changes.** `outbox_repository.go`, `transaction_usecase.go`, and `cancelation_usecase.go` only write to PostgreSQL `outbox_events`.
3. **Webhook Listener Producer (`transaction-svc/cmd/listener/main.go`):**
   - Keep existing `NatsMessagingAdapter` implementing `adapter.MessagingAdapter`.
   - Add `KafkaMessagingAdapter` implementing `adapter.MessagingAdapter` (publishes to `webhook.notify` keyed by `order_id`).
   - Wire adapter selection via `MESSAGING_BROKER=nats|kafka`.

---

### Phase 3: Consumers (`product-svc` & `transaction-svc` Worker)
1. **`product-svc` Saga Consumers (`product-svc/internal/delivery/consumer/transaction/`):**
   - Keep existing NATS JetStream consumers.
   - Add Kafka consumer-group implementation subscribing to `transaction.committed`, `transaction.settled`, `transaction.canceled`, and `transaction.expired`, delegating to the same `ProductTransactionUseCase` (with existing terminal-state idempotency guards).
   - Select consumer in `product-svc/cmd/web/main.go` via `MESSAGING_BROKER`.
2. **`transaction-svc` Webhook Consumer (`transaction-svc/internal/delivery/consumer/webhook/`):**
   - Keep existing NATS `webhook_durable` consumer.
   - Add Kafka consumer-group implementation subscribing to `webhook.notify`, delegating to `TransactionUseCase.CheckAndUpdateTransaction`.
   - Select consumer in `transaction-svc/cmd/worker/main.go` via `MESSAGING_BROKER`.
3. **Offset Commit & Retry / DLQ Policy (Kafka Mode):**
   - Use **manual offset commits** (commit only after usecase succeeds or returns a non-retryable error).
   - For transient errors (`ErrInternal`), apply bounded backoff retries and publish exhausted/poison-pill messages to `transaction.dlq` / `webhook.notify.dlq` so a single bad record never stalls a partition.

---

### Phase 4: Configuration & Verification
1. **Environment Variables (`.env.example`):**
   - `MESSAGING_BROKER=nats` (`nats` or `kafka`)
   - `KAFKA_BROKERS=localhost:9092` (used when `MESSAGING_BROKER=kafka`)
   - `NATS_URL=nats://localhost:4222` (used when `MESSAGING_BROKER=nats`)
2. **Verification Checklist:**
   - `go build ./...` passes with both adapters compiled.
   - Boot with `--profile nats` + `MESSAGING_BROKER=nats` → verify checkout, expiration, and webhook settlement end-to-end.
   - Boot with `--profile kafka` + `MESSAGING_BROKER=kafka` → verify `kafka-init` topics, Debezium WAL streaming to Kafka, `product-svc` consumption, and webhook processing end-to-end.
   - Fault-injection test in Kafka mode: stop `kafka` during a DB commit, restart `kafka`, and confirm Debezium replays the outbox event without data loss.
