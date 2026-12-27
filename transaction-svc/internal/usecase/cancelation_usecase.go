package usecase

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"go-saga-pattern/commoner/constant/enum"
	"go-saga-pattern/commoner/constant/message"
	"go-saga-pattern/commoner/helper"
	"go-saga-pattern/commoner/logs"
	"go-saga-pattern/transaction-svc/internal/entity"
	"go-saga-pattern/transaction-svc/internal/model/event"
	"go-saga-pattern/transaction-svc/internal/repository"
	"go-saga-pattern/transaction-svc/internal/repository/store"
	"go-saga-pattern/transaction-svc/internal/usecase/contract"
	"strings"
	"time"

	"github.com/google/uuid"
	"go.uber.org/zap"
)

type cancelationUseCase struct {
	db              store.DatabaseStore
	transactionRepo repository.TransactionRepository
	outboxRepo      repository.OutboxRepository
	logs            logs.Log
}

func NewCancelationUseCase(db store.DatabaseStore, transactionRepo repository.TransactionRepository, outboxRepo repository.OutboxRepository,
	logs logs.Log) contract.CancelationUseCase {
	return &cancelationUseCase{
		db:              db,
		transactionRepo: transactionRepo,
		outboxRepo:      outboxRepo,
		logs:            logs,
	}
}

func (uc *cancelationUseCase) insertOutboxEvent(ctx context.Context, db store.Querier, subject string, transactionID string, status string) error {
	payload, err := json.Marshal(&event.TransactionEvent{
		TransactionID: transactionID,
		Status:        status,
	})
	if err != nil {
		return err
	}

	return uc.outboxRepo.Insert(ctx, db, &entity.OutboxEvent{
		ID:            uuid.New(),
		AggregateType: subject,
		AggregateID:   transactionID,
		Type:          status,
		Payload:       payload,
	})
}

func (uc *cancelationUseCase) ExpirePendingTransaction(ctx context.Context, transactionId string) error {
	if err := store.BeginTransaction(ctx, uc.logs, uc.db, func(tx store.Transaction) error {
		if err := uc.updateTransactionStatusIfPending(ctx, tx, transactionId, enum.TrxInternalStatusExpired); err != nil {

			return helper.WrapInternalServerError(uc.logs, "expire failed", err)
		}
		return nil
	}); err != nil {
		uc.logs.Error("failed to expired pending transaction", zap.String("transactionId", transactionId), zap.Error(err))
	}

	uc.logs.Info("success expired pending transaction", zap.String("transactionId", transactionId))

	return nil
}

func (uc *cancelationUseCase) ExpireFinalTransaction(ctx context.Context, transactionId string) error {
	if err := store.BeginTransaction(ctx, uc.logs, uc.db, func(tx store.Transaction) error {
		if err := uc.updateTransactionStatusIfPending(ctx, tx, transactionId, enum.TrxInternalStatusExpiredCheckedInvalid); err != nil {
			if strings.Contains(err.Error(), message.TransactionIsNotExpirable) {
				return err
			}
			return helper.WrapInternalServerError(uc.logs, "expire failed", err)
		}

		if err := uc.insertOutboxEvent(ctx, tx, "transaction.expired", transactionId, enum.TransactionEventExpired); err != nil {
			return helper.WrapInternalServerError(uc.logs, "failed to insert transaction expired outbox event", err)
		}

		return nil
	}); err != nil {
		if strings.Contains(err.Error(), message.TransactionIsNotExpirable) {
			return nil
		}
		uc.logs.Error("failed to expired final transaction", zap.String("transactionId", transactionId), zap.Error(err))
		return err
	}

	uc.logs.Info("success expired final transaction", zap.String("transactionId", transactionId))
	return nil
}

func (uc *cancelationUseCase) CancelPendingTransaction(ctx context.Context, transactionId string) error {
	if err := store.BeginTransaction(ctx, uc.logs, uc.db, func(tx store.Transaction) error {
		if err := uc.updateTransactionStatusIfPending(ctx, tx, transactionId, enum.TrxInternalStatusCancelledByUser); err != nil {
			if strings.Contains(err.Error(), message.TransactionIsNotExpirable) {
				return err
			}
			return helper.WrapInternalServerError(uc.logs, "cancel failed", err)
		}

		if err := uc.insertOutboxEvent(ctx, tx, "transaction.canceled", transactionId, enum.TransactionEventCancelled); err != nil {
			return helper.WrapInternalServerError(uc.logs, "failed to insert transaction canceled outbox event", err)
		}

		return nil
	}); err != nil {
		if strings.Contains(err.Error(), message.TransactionIsNotExpirable) {
			return err
		}
		uc.logs.Error("failed to cancel pending transaction", zap.String("transactionId", transactionId), zap.Error(err))
		return helper.WrapInternalServerError(uc.logs, "cancel pending transaction failed", err)
	}
	uc.logs.Info("success cancelled pending transaction", zap.String("transactionId", transactionId))
	return nil
}

func (uc *cancelationUseCase) CancelStaleInitiatedTransactions(ctx context.Context, ttl time.Duration) error {
	staleTrxs, err := uc.transactionRepo.FindStaleInitiated(ctx, uc.db, ttl)
	if err != nil {
		return helper.WrapInternalServerError(uc.logs, "failed to find stale initiated transactions", err)
	}

	for _, trx := range staleTrxs {
		trxID := trx.ID.String()
		uc.logs.Warn("Recovering stale INITIATED transaction", zap.String("transaction_id", trxID))
		if err := store.BeginTransaction(ctx, uc.logs, uc.db, func(tx store.Transaction) error {
			locked, err := uc.transactionRepo.FindByID(ctx, tx, trxID, true)
			if err != nil {
				return err
			}
			if locked.InternalStatus != enum.TrxInternalStatusInitiated {
				return nil
			}

			now := time.Now()
			locked.TransactionStatus = enum.TransactionStatusCancelled
			locked.InternalStatus = enum.TrxInternalStatusCancelledBySystem
			locked.UpdatedAt = &now

			if err := uc.transactionRepo.UpdateStatus(ctx, tx, locked); err != nil {
				return err
			}

			return uc.insertOutboxEvent(ctx, tx, "transaction.canceled", trxID, enum.TransactionEventCancelled)
		}); err != nil {
			uc.logs.Error("failed to recover stale initiated transaction", zap.String("transaction_id", trxID), zap.Error(err))
		}
	}

	return nil
}

func (uc *cancelationUseCase) updateTransactionStatusIfPending(ctx context.Context, tx store.Querier, transactionId string, status enum.TrxInternalStatus) error {
	transaction, err := uc.transactionRepo.FindByID(ctx, tx, transactionId, true)
	if err != nil {
		return err
	}

	//Make sure that only pending or token ready or expired transactions can be cancelled
	if transaction.InternalStatus != enum.TrxInternalStatusPending &&
		transaction.InternalStatus != enum.TrxInternalStatusTokenReady &&
		transaction.InternalStatus != enum.TrxInternalStatusExpired {
		uc.logs.Warn(message.TransactionIsNotExpirable, zap.String("transactionId", transactionId), zap.String("internalStatus", string(transaction.InternalStatus)))
		return errors.New(message.TransactionIsNotExpirable)
	}

	now := time.Now()
	switch status {
	case enum.TrxInternalStatusExpired:
		transaction.TransactionStatus = enum.TransactionStatusExpired
		transaction.InternalStatus = enum.TrxInternalStatusExpired
	case enum.TrxInternalStatusExpiredCheckedInvalid:
		transaction.TransactionStatus = enum.TransactionStatusExpired
		transaction.InternalStatus = enum.TrxInternalStatusExpiredCheckedInvalid
	default:
		transaction.TransactionStatus = enum.TransactionStatusCancelled
		transaction.InternalStatus = enum.TrxInternalStatusCancelledByUser
	}
	transaction.SnapToken = sql.NullString{Valid: true, String: ""}
	transaction.UpdatedAt = &now

	if err := uc.transactionRepo.UpdateStatus(ctx, tx, transaction); err != nil {
		if strings.Contains(err.Error(), message.InternalNoRowsAffected) {
			uc.logs.Error("[LOGIC UPDATE FAILED] no rows affected when updating transaction status", zap.String("transactionId", transactionId), zap.Error(err))
			return errors.New(message.InternalNoRowsAffected)
		}
		uc.logs.Error("failed to update transaction status", zap.String("transactionId", transactionId), zap.Error(err))

		return err
	}

	return nil
}
