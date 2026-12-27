package contract

import (
	"context"
	"time"
)

type CancelationUseCase interface {
	ExpirePendingTransaction(ctx context.Context, transactionId string) error
	ExpireFinalTransaction(ctx context.Context, transactionId string) error
	CancelPendingTransaction(ctx context.Context, transactionId string) error
	CancelStaleInitiatedTransactions(ctx context.Context, ttl time.Duration) error
}
