package usecase

import (
	"context"
	"errors"
	"fmt"
	"go-saga-pattern/commoner/constant/enum"
	errorcode "go-saga-pattern/commoner/constant/errcode"
	"go-saga-pattern/commoner/constant/message"
	"go-saga-pattern/commoner/helper"
	"go-saga-pattern/commoner/logs"
	"go-saga-pattern/product-svc/internal/entity"
	"go-saga-pattern/product-svc/internal/model"
	"go-saga-pattern/product-svc/internal/model/converter"
	"go-saga-pattern/product-svc/internal/repository"
	"go-saga-pattern/product-svc/internal/repository/store"
	"log"
	"math"
	"strings"
	"time"

	"github.com/google/uuid"
	"go.uber.org/zap"
)

type ProductTransactionUseCase interface {
	CancelProductTransactions(ctx context.Context, request *model.CancelProductTransactionsRequest) error
	CheckProductsAndReserve(ctx context.Context, request *model.CheckProductsQuantityRequest) (*model.CheckProductsQuantityRequestResponse, error)
	CommitProductTransactionsRequest(ctx context.Context, request *model.CommitProductTransactionsRequest) error
	ExpireProductTransactions(ctx context.Context, request *model.ExpireProductTransactionsRequest) error
	ExpireStaleReservations(ctx context.Context, ttl time.Duration) error
	SettleProducts(ctx context.Context, request *model.SettleProductTransactionRequest) error
	updateAndRestoreProductTransactions(ctx context.Context, transactionID uuid.UUID, status enum.ProductTransactionStatusEnum) error
}

type productTransactionUseCase struct {
	productRepository      repository.ProductRepository
	productTransactionRepo repository.ProductTransactionRepository
	databaseStore          store.DatabaseStore
	validator              helper.CustomValidator
	log                    logs.Log
}

func NewProductTransactionUseCase(productRepository repository.ProductRepository,
	productTransactionRepo repository.ProductTransactionRepository, databaseStore store.DatabaseStore,
	validator helper.CustomValidator, log logs.Log,
) ProductTransactionUseCase {
	return &productTransactionUseCase{
		productRepository:      productRepository,
		productTransactionRepo: productTransactionRepo,
		databaseStore:          databaseStore,
		validator:              validator,
		log:                    log,
	}
}

// TODO : Cannot deleted product when product transaction exists and status != canceled or expired
func (uc *productTransactionUseCase) CancelProductTransactions(ctx context.Context, request *model.CancelProductTransactionsRequest) error {
	if err := uc.updateAndRestoreProductTransactions(ctx, request.TransactionID, enum.ProductTransactionStatusCanceled); err != nil {
		return err
	}

	return nil
}

// TODO : Cannot deleted product when product transaction exists and status != canceled or expired
func (uc *productTransactionUseCase) ExpireProductTransactions(ctx context.Context, request *model.ExpireProductTransactionsRequest) error {
	if err := uc.updateAndRestoreProductTransactions(ctx, request.TransactionID, enum.ProductTransactionStatusExpired); err != nil {
		return err
	}

	return nil
}

func (uc *productTransactionUseCase) ExpireStaleReservations(ctx context.Context, ttl time.Duration) error {
	trxIDs, err := uc.productTransactionRepo.FindStaleReservedTrxIDs(ctx, uc.databaseStore, ttl)
	if err != nil {
		return helper.WrapInternalServerError(uc.log, "failed to find stale reserved product transactions", err)
	}

	for _, trxID := range trxIDs {
		uc.log.Warn("Expiring stale RESERVED product transaction", zap.String("transaction_id", trxID.String()))
		if err := uc.updateAndRestoreProductTransactions(ctx, trxID, enum.ProductTransactionStatusExpired); err != nil {
			uc.log.Error("failed to expire stale reserved product transaction",
				zap.String("transaction_id", trxID.String()),
				zap.Error(err))
		}
	}

	return nil
}

// TODO : Cannot deleted product when product transaction exists and status != canceled or expired
func (uc *productTransactionUseCase) updateAndRestoreProductTransactions(ctx context.Context, transactionID uuid.UUID,
	status enum.ProductTransactionStatusEnum) error {
	if err := store.BeginTransaction(ctx, uc.log, uc.databaseStore, func(tx store.Transaction) error {
		productTransactions, err := uc.productTransactionRepo.FindManyByTrxID(ctx, tx, transactionID, true)
		if err != nil {
			return helper.WrapInternalServerError(uc.log, "failed to find products by user id", err)
		}

		if len(productTransactions) == 0 {
			return helper.NewUseCaseError(errorcode.ErrInvalidArgument, message.ProductTranscationNotFound)
		}

		currentStatus := productTransactions[0].Status
		if currentStatus == enum.ProductTransactionStatusCanceled ||
			currentStatus == enum.ProductTransactionStatusExpired ||
			currentStatus == enum.ProductTransactionStatusSettled {
			uc.log.Warn("product transaction already in terminal state, skipping stock restore",
				zap.String("transaction_id", transactionID.String()),
				zap.String("current_status", string(currentStatus)),
				zap.String("target_status", string(status)))
			return nil
		}

		productIDs := make([]uuid.UUID, 0, len(productTransactions))
		for _, productReq := range productTransactions {
			productIDs = append(productIDs, productReq.ProductID)
		}

		products, err := uc.productRepository.FindManyByIDs(ctx, tx, productIDs, enum.LockTypeUpdateEnum)
		if err != nil {
			return helper.WrapInternalServerError(uc.log, "failed to find products by user id", err)
		}

		// CASE WHEN PRODUCT ALREADY DELETED (HAVE TO HANDLE PRODUCT CONSISTENCY WELL)
		if len(productIDs) != len(products) {
			return helper.NewUseCaseError(errorcode.ErrInvalidArgument, "product product")
		}

		// NO NEED TO VALIDATE QUANTITY OR PRICE
		for _, productTransaction := range productTransactions {
			if err := uc.productRepository.RestoreQuantity(ctx, tx, productTransaction.ProductID,
				productTransaction.Quantity); err != nil {
				if strings.Contains(err.Error(), message.InternalNoRowsAffected) {
					return helper.NewUseCaseError(errorcode.ErrResourceNotFound, message.ProductNotFoundOrAlreadyDeleted)
				}
				return err
			}
		}

		err = uc.productTransactionRepo.UpdateStatus(ctx, tx, transactionID, status)
		if err != nil {
			return helper.WrapInternalServerError(uc.log, "failed to update many product transactions", err)
		}
		return nil
	}); err != nil {
		uc.log.Error("failed to check products and reserve", zap.Error(err))
		return err
	}

	return nil
}

func (uc *productTransactionUseCase) CheckProductsAndReserve(ctx context.Context, request *model.CheckProductsQuantityRequest) (*model.CheckProductsQuantityRequestResponse, error) {
	// Log entry point
	uc.log.Info("[CheckProductsAndReserve] Starting to check products and reserve quantities", zap.String("TransactionID", request.TransactionID.String()))

	if request == nil {
		log.Println("[CheckProductsAndReserve] Error: nil request received")
		return nil, errors.New("nil request")
	}

	// Log products count
	log.Printf("[CheckProductsAndReserve] Processing %d products", len(request.Products))

	// Initialize data structures
	productReqMap := make(map[uuid.UUID]*model.CheckProductQuantity)
	var productIDs []uuid.UUID
	log.Println("[CheckProductsAndReserve] Initialized empty map and slice")

	for i, productReq := range request.Products {
		// Log current product being processed
		log.Printf("[CheckProductsAndReserve] Processing product %d: %+v", i, productReq)

		if productReq == nil {
			log.Printf("[CheckProductsAndReserve] Warning: nil product at position %d, skipping", i)
			continue
		}

		// Validate UUID
		if productReq.ProductID == uuid.Nil {
			errMsg := fmt.Sprintf("[CheckProductsAndReserve] Error: invalid product ID at position %d", i)
			log.Println(errMsg)
			return nil, fmt.Errorf("invalid product ID at position %d", i)
		}

		productReqMap[productReq.ProductID] = productReq
		productIDs = append(productIDs, productReq.ProductID)

		// Log successful processing
		log.Printf("[CheckProductsAndReserve] Successfully processed product %s at position %d",
			productReq.ProductID.String(), i)
	}

	// Log summary before continuing
	log.Printf("[CheckProductsAndReserve] Processed %d valid products out of %d",
		len(productReqMap), len(request.Products))
	log.Printf("[CheckProductsAndReserve] Product IDs collected: %v", productIDs)

	var products []*entity.Product

	if err := store.BeginTransaction(ctx, uc.log, uc.databaseStore, func(tx store.Transaction) error {
		var err error
		products, err = uc.productRepository.FindManyByIDs(ctx, tx, productIDs, enum.LockTypeUpdateEnum)
		if err != nil {
			return helper.WrapInternalServerError(uc.log, "failed to find products by user id", err)
		}

		if len(productIDs) != len(products) {
			return helper.NewUseCaseError(errorcode.ErrInvalidArgument, message.ProductNotFound)
		}

		productTransactions := make([]*entity.ProductTransaction, 0, len(products))
		for _, product := range products {
			productReq := productReqMap[product.ID]
			if product.Quantity == 0 {
				return helper.NewUseCaseError(errorcode.ErrInvalidArgument, message.ProductOutOfStock)
			}

			if productReq.Quantity > product.Quantity {
				return helper.NewUseCaseError(errorcode.ErrInvalidArgument, message.RequestedProductMoreThanAvailable)
			}

			if math.Round(productReq.Price*100) != math.Round(product.Price*100) {
				return helper.NewUseCaseError(errorcode.ErrInvalidArgument, message.PriceChanged)
			}

			//TODO N+1 Issue
			if err := uc.productRepository.ReduceQuantity(ctx, tx, productReq.ProductID, productReq.Quantity); err != nil {
				if strings.Contains(err.Error(), message.InternalNoRowsAffected) {
					return helper.NewUseCaseError(errorcode.ErrResourceNotFound, message.ProductNotFoundOrAlreadyDeleted)
				}
				return helper.WrapInternalServerError(uc.log, "failed to reduce product quantity", err)
			}

			productTransaction := &entity.ProductTransaction{
				TransactionID: request.TransactionID,
				ProductID:     product.ID,
				Status:        enum.ProductTransactionStatusReserved,
				Quantity:      productReq.Quantity,
				TotalPrice:    product.Price,
			}

			productTransactions = append(productTransactions, productTransaction)
		}

		_, err = uc.productTransactionRepo.InsertMany(ctx, tx, productTransactions)
		if err != nil {
			return helper.WrapInternalServerError(uc.log, "failed to insert many product transactions", err)
		}
		return nil
	}); err != nil {
		uc.log.Error("failed to check products and reserve", zap.Error(err))
		return nil, err
	}

	return converter.ProductsToCheckQuantityResponse(request.TransactionID, products), nil
}

// TODO : Cannot deleted product when product transaction exists and status != canceled or expired
func (uc *productTransactionUseCase) CommitProductTransactionsRequest(ctx context.Context, request *model.CommitProductTransactionsRequest) error {
	if err := uc.updateProductTransactionsStatus(ctx, request.TransactionID, enum.ProductTransactionStatusComitted); err != nil {
		return err
	}

	return nil
}

// TODO : Cannot deleted product when product transaction exists and status != canceled or expired
func (uc *productTransactionUseCase) SettleProducts(ctx context.Context, request *model.SettleProductTransactionRequest) error {
	if err := uc.updateProductTransactionsStatus(ctx, request.TransactionID, enum.ProductTransactionStatusSettled); err != nil {
		return err
	}

	return nil
}

// TODO : Cannot deleted product when product transaction exists and status != canceled or expired
func (uc *productTransactionUseCase) updateProductTransactionsStatus(ctx context.Context, transactionID uuid.UUID,
	status enum.ProductTransactionStatusEnum) error {
	if err := store.BeginTransaction(ctx, uc.log, uc.databaseStore, func(tx store.Transaction) error {
		productTransactions, err := uc.productTransactionRepo.FindManyByTrxID(ctx, tx, transactionID, true)
		if err != nil {
			return helper.WrapInternalServerError(uc.log, "failed to find products by user id", err)
		}

		if len(productTransactions) == 0 {
			return helper.NewUseCaseError(errorcode.ErrInvalidArgument, message.ProductTranscationNotFound)
		}

		currentStatus := productTransactions[0].Status
		if currentStatus == status {
			uc.log.Warn("product transaction already in target status, skipping update",
				zap.String("transaction_id", transactionID.String()),
				zap.String("status", string(status)))
			return nil
		}
		if currentStatus == enum.ProductTransactionStatusSettled ||
			currentStatus == enum.ProductTransactionStatusCanceled ||
			currentStatus == enum.ProductTransactionStatusExpired {
			uc.log.Warn("product transaction already in terminal state, ignoring out-of-order transition",
				zap.String("transaction_id", transactionID.String()),
				zap.String("current_status", string(currentStatus)),
				zap.String("target_status", string(status)))
			return nil
		}

		productIDs := make([]uuid.UUID, 0, len(productTransactions))
		for _, productReq := range productTransactions {
			productIDs = append(productIDs, productReq.ProductID)
		}

		products, err := uc.productRepository.FindManyByIDs(ctx, tx, productIDs, enum.LockTypeShareEnum)
		if err != nil {
			return helper.WrapInternalServerError(uc.log, "failed to find products by user id", err)
		}

		// CASE WHEN PRODUCT ALREADY DELETED (HAVE TO HANDLE PRODUCT CONSISTENCY WELL) (THIS SHOULD BE IMPOSSIBLE CASE)
		if len(productIDs) != len(products) {
			return helper.NewUseCaseError(errorcode.ErrInvalidArgument, message.ProductNotFoundOrAlreadyDeleted)
		}

		err = uc.productTransactionRepo.UpdateStatus(ctx, tx, transactionID, status)
		if err != nil {
			uc.log.Error("failed to update many product transactions", zap.Error(err))
			return helper.WrapInternalServerError(uc.log, "failed to insert many product transactions", err)
		}
		return nil
	}); err != nil {
		uc.log.Error("failed to check products and reserve", zap.Error(err))
		return err
	}

	return nil
}
