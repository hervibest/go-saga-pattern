# Business Logic & Saga Flows

This document describes the core business rules implemented in each service.

---

## 1. User Service (`user-svc`)

### Registration (`RegisterUser`)
- Validates input fields.
- Checks uniqueness of `username` and `email`; returns `ErrInvalidArgument` if either exists.
- Hashes password with `bcrypt.DefaultCost` and inserts into `users`.

### Login (`LoginUser`)
- Looks up user by `email` and verifies password with `bcrypt.CompareHashAndPassword`.
- Generates a signed JWT access token (`jwtAdapter.GenerateUserAccessToken`).
- Caches the serialized `Auth` object (`id`, `username`, `email`) in Redis under key `<user_id>` with TTL matching the token's remaining lifetime.

### Token Verification (`VerifyUser` — HTTP & gRPC)
- Verifies JWT signature and expiration.
- Checks Redis for key `<raw_token>`: if present (`"revoked"`), rejects as `ErrUnauthorized`.
- Fetches user profile from Redis (`<user_id>`). On cache miss (`redis.Nil`), falls back to PostgreSQL and repopulates Redis.

### Logout (`Logout`)
- Stores `<access_token> = "revoked"` in Redis with TTL equal to `time.Until(expiresAt)` so the token cannot be reused until it naturally expires.

---

## 2. Product Service (`product-svc`)

### Product Management (`ProductUseCase`)
- **Create (`OwnerCreate`)**: Auto-generates URL `slug` from `name`. Enforces uniqueness on `name` and `slug` among non-deleted products (backed by PostgreSQL partial unique indexes `WHERE deleted_at IS NULL`).
- **Update (`OwnerUpdate`)**: Scoped to `(id, user_id)`. If `name` changes, regenerates `slug` and checks uniqueness excluding itself.
- **Delete (`OwnerDelete`)**: Soft-deletes (`deleted_at`) scoped to `(id, user_id)`.
- **Search / Get**: Supports owner-scoped paginated search (`OwnerSearch`), owner single get (`OwnerGet` — also exposed via gRPC for transaction ownership verification), and public paginated search (`PublicSearch`).

### Stock Check & Reservation (`CheckProductsAndReserve` — gRPC)
Executed inside a PostgreSQL transaction:
1. Locks all requested product rows using `SELECT ... FOR UPDATE` (`LockTypeUpdateEnum`).
2. Validates every requested product:
   - Count of found products must match requested count (`ProductNotFound`).
   - `product.Quantity > 0` (`ProductOutOfStock`).
   - `requested.Quantity <= product.Quantity` (`RequestedProductMoreThanAvailable`).
   - `requested.Price == product.Price` (`PriceChanged`).
3. Decrements `products.quantity` for each item.
4. Inserts `product_transactions` rows for `(transaction_id, product_id)`.

### Saga Event Consumption (`TransactionConsumer`)
Listens to `TRANSACTION_STREAM` on 4 subjects:
- `transaction.committed` → Updates `product_transactions.status` to `COMMITED`.
- `transaction.settled` → Updates `product_transactions.status` to `SETTLED` (stock deduction is final).
- `transaction.canceled` → Locks products `FOR UPDATE`, restores `products.quantity`, and sets `product_transactions.status` to `CANCELED`.
- `transaction.expired` → Locks products `FOR UPDATE`, restores `products.quantity`, and sets `product_transactions.status` to `EXPIRED`.

---

## 3. Transaction Service (`transaction-svc`) — Saga Orchestrator

### Checkout Saga (`CreateTransaction`)

```mermaid
sequenceDiagram
    participant C as Client
    participant T as Transaction Web
    participant P as Product Service
    participant DB as Transaction DB
    participant D as Debezium Server
    participant N as NATS JetStream
    participant M as Midtrans Snap
    participant A as Asynq (Redis)

    C->>T: POST /api/v1/transaction/buy
    T->>P: gRPC CheckProductAndReserve(trxID, products)
    alt Reservation Failed
        P-->>T: Error (stock/price/not found)
        T-->>C: Error response
    end
    T->>DB: Atomic TX: Insert transaction (PENDING) + details + outbox_events (transaction.committed)
    alt DB Insert Failed (Compensation)
        T->>DB: Insert standalone outbox_events (transaction.canceled)
        DB-->>D: WAL Capture
        D->>N: Publish transaction.canceled
        T-->>C: Error response
    end
    DB-->>D: WAL Capture
    D->>N: Publish transaction.committed
    T->>M: CreateSnapshot(trxID, totalPrice)
    alt Snap Success
        T->>DB: Update SnapToken + InternalStatus=TOKEN_READY
        T->>A: Enqueue transaction:expire (TTL)
        T->>A: Enqueue transaction:expire:final (Final TTL)
        T-->>C: 200 OK (with snap_token & redirect_url)
    else Snap Failed
        Note over T: Spawns async retry + Redis stream recovery
        T-->>C: 200 OK (without snap_token)
    end
```

### Two-Stage Expiration (`CancelationUseCase` + Asynq)
When a Snap token is saved (`updateTransactionToken`), two delayed Asynq tasks are scheduled:
1. **`transaction:expire` (Stage 1 — Soft Expire)**:
   - Calls `ExpirePendingTransaction`: sets `transaction_status = EXPIRED` and `internal_status = EXPIRED`, clears `snap_token`. Does **not** release stock yet, allowing a grace window for in-flight payments.
2. **`transaction:expire:final` (Stage 2 — Final Expire)**:
   - Calls `ExpireFinalTransaction`: atomically sets `transaction_status = EXPIRED` and `internal_status = EXPIRED_CHECKED_INVALID`, clears `snap_token`, and inserts a `transaction.expired` row into `outbox_events` (relayed by Debezium Server to NATS so `product-svc` restores stock).

### Payment Confirmation (`CheckAndUpdateTransaction`)
Triggered by either the **Webhook Consumer** (`webhook.notify`) or the **GoCron Scheduler** (`CheckTransactionStatus`). Executed inside a DB transaction with row lock (`FindByID(..., true)`):

1. **Signature Verification**: Computes `SHA512(order_id + status_code + gross_amount + server_key)` and compares against `signature_key`. Rejects with `ErrForbidden` if invalid.
2. **Idempotency Guard**: Only processes transactions whose `internal_status` is `PENDING`, `TOKEN_READY`, or `EXPIRED`. Final states are ignored.
3. **Grace Period Handling (when `internal_status == EXPIRED`)**:
   - If Midtrans reports `settlement`: parses `settlement_time` and compares against `graceDeadline = transaction.UpdatedAt + 5 minutes`.
     - `settlement_time <= graceDeadline` → `TransactionStatus = SUCCESS`, `InternalStatus = EXPIRED_CHECKED_VALID` (valid late callback).
     - `settlement_time > graceDeadline` → `TransactionStatus = EXPIRED`, `InternalStatus = LATE_SETTLEMENT` (paid too late; requires manual/refund handling).
   - Otherwise → `TransactionStatus = EXPIRED`, `InternalStatus = EXPIRED_CHECKED_INVALID`.
4. **Standard Status Mapping (when `PENDING` or `TOKEN_READY`)**:
   - `capture` / `settlement` → `SUCCESS` / `SETTLED`
   - `pending` → `PENDING` / `PENDING`
   - `expire` → `EXPIRED` / `EXPIRED_CHECKED_INVALID`
   - `failure` / `deny` → `FAILED` / `FAILED`
   - `cancel` → `CANCELED` / `CANCELED_BY_SYSTEM`
5. **Atomic Outbox Event Emission (in-transaction → Debezium CDC → NATS)**:
   - `CANCELED` → inserts `transaction.canceled` into `outbox_events`
   - `EXPIRED` or `FAILED` → inserts `transaction.expired` into `outbox_events`
   - `SUCCESS` → inserts `transaction.settled` into `outbox_events`

### Transaction Queries
- `UserSearch` / `UserSearchWithDetail`: Paginated history for the authenticated buyer.
- `OwnerSearchWithDetail`: Verifies product ownership via gRPC `ProductService.OwnerGetProduct`, then returns paginated transactions containing that product.

---

## 4. State Machines

### Transaction Internal Status (`TrxInternalStatus`)
```
PENDING ──► TOKEN_READY ──► SETTLED (SUCCESS)
   │             │
   │             ├──► EXPIRED ──► EXPIRED_CHECKED_VALID (SUCCESS, within 5m grace)
   │             │       │
   │             │       ├──► LATE_SETTLEMENT (EXPIRED, after 5m grace)
   │             │       └──► EXPIRED_CHECKED_INVALID (EXPIRED, stock restored)
   │             │
   └─────────────┴──► CANCELED_BY_SYSTEM / CANCELED_BY_USER / FAILED
```

### Product Transaction Status (`ProductTransactionStatusEnum`)
`RESERVED` → `COMMITED` → `SETTLED` (final) | `CANCELED` (stock restored) | `EXPIRED` (stock restored)

---

## 5. Known Issues

See [Known Issues & Technical Debt](known-issues.md) for the current status of resolved bugs and open build/tooling items.
