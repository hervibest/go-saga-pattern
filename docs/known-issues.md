# Known Issues & Technical Debt

This document tracks verified bugs, data consistency issues, and build/tooling problems identified in the codebase.

---

## 1. Critical Logic Bugs (All Resolved)

- **1.1 Expiration & Cancellation Always Rejected (Resolved)** — `transaction-svc/internal/usecase/cancelation_usecase.go` (`updateTransactionStatusIfPending`): Replaced `||` with `&&` in the status guard.
- **1.2 Panic on Midtrans Circuit Breaker Recovery (Resolved)** — `transaction-svc/internal/usecase/transaction_usecase.go` (`subscribeMidtransRecoveryAndRetry`): Replaced unchecked `msg.Values["data"].(string)` assertion with `zap.Any("message_values", msg.Values)`.
- **1.3 Final Expiration TTL Fallback Overwrites First TTL (Resolved)** — `transaction-svc/internal/gateway/task/transaction_task.go` (`NewTransactionTask`): Fixed fallback check to validate and default `ttlFinalInt = 120` instead of `ttlInt`.

---

## 2. Transaction & Data Consistency Issues (All Resolved)

- **2.1 Repository Calls Bypass Active SQL Transactions (Resolved)** — `transaction-svc/internal/usecase/transaction_usecase.go` (`CreateTransaction`) and `product-svc/internal/usecase/product_transaction_usecase.go` (`updateAndRestoreProductTransactions`, `updateProductTransactionsStatus`): Updated all repository calls inside `store.BeginTransaction` to use `tx` instead of `uc.databaseStore`.
- **2.2 Initial Product Reservation Status Set to `COMMITED` (Resolved)** — `product-svc/internal/usecase/product_transaction_usecase.go` (`CheckProductsAndReserve`): Initialized `product_transactions.status` to `enum.ProductTransactionStatusReserved`.
- **2.3 Floating-Point Precision for Monetary Values (Mitigated)** — `product-svc/internal/usecase/product_transaction_usecase.go` (`CheckProductsAndReserve`): Updated price comparison to compare rounded 2-decimal minor units (`math.Round(price*100)`) to avoid floating-point rounding mismatches without breaking the existing gRPC/JSON schema. *(Long-term: migrate `proto/product.proto` and models from `float` to integer minor units or decimal strings.)*

---

## 3. Build & Tooling Issues (Open)

### 3.1 `bytedance/sonic` Incompatible with Go 1.24+
- **Location**: `go.mod` (`github.com/bytedance/sonic v1.13.3`)
- **Cause**: `sonic@v1.13.3` references internal Go map iterator symbols removed in Go 1.24+ (`undefined: GoMapIterator`).
- **Impact**: `go build`, `go vet`, and `go test` fail on Go 1.24/1.25 toolchains.
- **Recommended Fix**: Upgrade `github.com/bytedance/sonic` to a Go 1.24/1.25-compatible version (or pin Go 1.23).

### 3.2 Makefile Target Typo
- **Location**: `Makefile` (line 40)
- **Cause**: `generate-proto-user:d` contains a stray `d` prerequisite.
- **Recommended Fix**: Change to `generate-proto-user:`.
