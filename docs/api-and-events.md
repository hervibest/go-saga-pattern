# API, Events & Data Reference

## 1. HTTP Endpoints

All protected endpoints require a valid JWT Bearer token verified via `user-svc`.

### User Service (`user-svc`)
| Method | Path | Auth | Description |
| :--- | :--- | :--- | :--- |
| `POST` | `/api/v1/user/register` | Public | Register a new user. |
| `POST` | `/api/v1/user/login` | Public | Authenticate user and return JWT access token. |
| `GET` | `/api/v1/users/current` | Bearer | Get current authenticated user profile. |
| `POST` | `/api/v1/users/logout` | Bearer | Revoke current access token in Redis. |

### Product Service (`product-svc`)
| Method | Path | Auth | Description |
| :--- | :--- | :--- | :--- |
| `POST` | `/api/v1/products/` | Bearer | Create a product (owner). |
| `GET` | `/api/v1/products/` | Bearer | List/search products owned by current user. |
| `PUT` | `/api/v1/products/:id` | Bearer | Update a product owned by current user. |
| `DELETE` | `/api/v1/products/delete/:id` | Bearer | Soft-delete a product owned by current user. |

### Transaction Service (`transaction-svc` Web)
| Method | Path | Auth | Description |
| :--- | :--- | :--- | :--- |
| `POST` | `/api/v1/transaction/buy` | Bearer | Initiate checkout Saga and return Midtrans Snap token. |
| `GET` | `/api/v1/transaction/` | Bearer | List current user's transactions. |
| `GET` | `/api/v1/transaction/detail` | Bearer | List current user's transactions with line items. |
| `GET` | `/api/v1/transaction/owner/detail` | Bearer | List transactions for a specific product owned by current user. |

### Webhook Listener (`transaction-svc` Listener)
| Method | Path | Auth | Description |
| :--- | :--- | :--- | :--- |
| `POST` | `/api/v1/transaction/webhook/notify` | Midtrans Signature | Receives Midtrans payment notification and publishes to NATS. |

---

## 2. gRPC Contracts (`proto/`)

### `UserService` (`proto/user.proto`)
- `AuthenticateUser(AuthenticateRequest{token}) → AuthenticateResponse{status, error, user}`
  - Used by `product-svc` and `transaction-svc` auth middlewares.

### `ProductService` (`proto/product.proto`)
- `CheckProductAndReserve(CheckProductAndReserveRequest{transaction_id, products[]}) → CheckProductQuantityResponse{status, error, products[]}`
  - Used by `transaction-svc` during checkout.
- `OwnerGetProduct(OwnerGetProductRequest{product_id, user_id}) → OwnerGetProductResponse{status, error, product}`
  - Used by `transaction-svc` to authorize `OwnerSearchWithDetail`.

---

## 3. NATS JetStream Streams & Subjects

### `TRANSACTION_STREAM`
- **Publisher**: Debezium Server (`EventRouter` SMT streaming `outbox_events` from `transaction-svc` PostgreSQL WAL)
- **Consumer**: `product-svc` (`TransactionConsumer`, idempotent on terminal states)
- **Payload**: `{"transaction_id": "<uuid>", "status": "<COMMITED|CANCELLED|SETTLED|EXPIRED>"}`

| Subject | Durable Consumer | Action in `product-svc` |
| :--- | :--- | :--- |
| `transaction.committed` | `transaction_committed_consumer` | Set status to `COMMITED` |
| `transaction.settled` | `transaction_settled_consumer` | Set status to `SETTLED` |
| `transaction.canceled` | `transaction_canceled_consumer` | Restore stock & set status to `CANCELED` |
| `transaction.expired` | `transaction_expired_consumer` | Restore stock & set status to `EXPIRED` |

### `WEBHOOK_NOTIFY_STREAM`
- **Publisher**: `transaction-svc` (listener)
- **Consumer**: `transaction-svc` (worker — `WebhookConsumer`, durable: `webhook_durable`, pull batch: `10`)
- **Subject**: `webhook.notify`
- **Payload**: Midtrans notification fields (`order_id`, `transaction_status`, `status_code`, `signature_key`, `settlement_time`, `gross_amount`, raw `body`).

---

## 4. Asynq Delayed Tasks & Redis Streams

| Mechanism | Key / Task Type | Triggered By | Handled By |
| :--- | :--- | :--- | :--- |
| Asynq Task | `transaction:expire` | `updateTransactionToken` | `transaction-svc` worker (`ExpirePendingTransaction`) |
| Asynq Task | `transaction:expire:final` | `updateTransactionToken` | `transaction-svc` worker (`ExpireFinalTransaction`) |
| Redis Stream | `midtrans:recovery` | `PaymentAdapter` circuit breaker recovery | `transaction-svc` web recovery goroutine |

---

## 5. Database Schemas (PostgreSQL)

### User DB (`users`)
- `id` (UUID PK), `email` (UNIQUE), `username` (UNIQUE), `password` (bcrypt), `created_at`, `updated_at`, `deleted_at`.

### Product DB (`products`, `product_transactions`)
- **`products`**: `id` (UUID PK), `user_id`, `name`, `slug`, `description`, `price` (`NUMERIC(19,2) > 0`), `quantity`, `created_at`, `updated_at`, `deleted_at`. Partial unique indexes on `name` and `slug` where `deleted_at IS NULL`.
- **`product_transactions`**: Composite PK `(transaction_id, product_id)`, `status` (`RESERVED`, `CANCELED`, `COMMITED`, `EXPIRED`, `SETTLED`), `quantity`, `total_price`, lifecycle timestamps (`reserved_at`, `canceled_at`, `committed_at`, `expired_at`, `settled_at`).

### Transaction DB (`transactions`, `transaction_details`, `outbox_events`)
- **`transactions`**: `id` (UUID PK), `user_id`, `total_price`, `transaction_status` (enum), `internal_status` (enum), `external_status` (enum), `external_settlement_at`, `external_callback_response` (JSONB), `snap_token`, `checkout_at`, `payment_at`, `updated_at`.
- **`transaction_details`**: `id` (UUID PK), `transaction_id`, `product_id`, `quantity`, `price`, `created_at`.
- **`outbox_events`**: `id` (UUID PK), `aggregatetype` (NATS subject), `aggregateid` (`transaction_id`), `type` (event status), `payload` (JSONB), `created_at`. Rows are inserted and immediately deleted within the same SQL transaction so Debezium captures the `INSERT` from WAL while keeping the table empty.
