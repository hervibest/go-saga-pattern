package main

import (
	"context"
	"fmt"

	"go-saga-pattern/commoner/helper"
	"go-saga-pattern/commoner/logs"

	"go-saga-pattern/transaction-svc/internal/adapter"
	"go-saga-pattern/transaction-svc/internal/config"
	consumer "go-saga-pattern/transaction-svc/internal/delivery/consumer/webhook"
	"go-saga-pattern/transaction-svc/internal/delivery/scheduler"
	taskhandler "go-saga-pattern/transaction-svc/internal/delivery/task"
	"go-saga-pattern/transaction-svc/internal/gateway/task"
	"go-saga-pattern/transaction-svc/internal/repository"
	"go-saga-pattern/transaction-svc/internal/repository/store"
	"go-saga-pattern/transaction-svc/internal/usecase"

	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/hibiken/asynq"
	"go.uber.org/zap"
)

// ISSUE : nil in some usecase (i think it was not a good idea and best practice)
func worker(ctx context.Context) error {
	logger, _ := logs.NewLogger()
	db := config.NewPostgresDatabase()
	defer db.Close()
	redis := config.NewRedisClient(logger)
	asyncClient := config.NewAsyncConfig()
	midtransClient := config.NewMidtransClient()
	goCronConfig := config.NewGocron(logger)
	asynqServer := config.NewAsynqServer()

	databaseStore := store.NewDatabaseStore(db)
	cacheAdapter := adapter.NewCacheAdapter(redis)
	paymentAdapter := adapter.NewPaymentAdapter(midtransClient, cacheAdapter, logger)

	customValidator := helper.NewCustomValidator()
	timeParserHelper := helper.NewTimeParserHelper(logger)

	transactionRepo := repository.NewTransactionRepository()
	transactionTransactionRepo := repository.NewTransactionDetailRepository()
	outboxRepo := repository.NewOutboxRepository()

	transactionTask := task.NewTransactionTask(asyncClient)

	transactionUC := usecase.NewTransactionUseCase(transactionRepo, transactionTransactionRepo, outboxRepo, databaseStore, nil,
		paymentAdapter, cacheAdapter, transactionTask, timeParserHelper, customValidator, logger)
	cancelationUC := usecase.NewCancelationUseCase(databaseStore, transactionRepo, outboxRepo, logger)
	schedulerUC := usecase.NewSchedulerUseCase(databaseStore, transactionRepo, transactionUC, cancelationUC, paymentAdapter, logger)

	serverErrors := make(chan error, 1)
	broker := strings.ToLower(strings.TrimSpace(os.Getenv("MESSAGING_BROKER")))
	if broker == "kafka" {
		kafkaConsumer, err := consumer.NewKafkaWebhookConsumer(transactionUC, os.Getenv("KAFKA_BROKERS"), logger)
		if err != nil {
			return fmt.Errorf("failed to initialize kafka webhook consumer: %w", err)
		}
		logger.Info("Worker using Kafka messaging broker")
		go func() {
			serverErrors <- kafkaConsumer.Start(ctx)
		}()
	} else {
		js := config.NewJetStream(logger)
		config.DeleteWebhookStream(js, logger)
		config.InitWebhookStream(js, logger)
		logger.Info("Worker using NATS JetStream messaging broker")
		transactionConsumer := consumer.NewWebhookConsumer(transactionUC, js, logger)
		go func() {
			serverErrors <- transactionConsumer.Start(ctx)
		}()
	}

	schedulerRunner := scheduler.NewSchedulerRunner(goCronConfig, schedulerUC, logger)
	go schedulerRunner.Start()

	expireTaskHandler := taskhandler.NewTransactionTaskHandler(cancelationUC, logger)

	mux := asynq.NewServeMux()
	mux.HandleFunc(task.TypeTransactionExpire, expireTaskHandler.HandleExpire)
	mux.HandleFunc(task.TypeTransactionExpireFinal, expireTaskHandler.HandleFinalExpire)
	go func() {
		serverErrors <- asynqServer.Run(mux)
	}()

	initiatedTTL := 120 * time.Second
	if v, err := strconv.Atoi(os.Getenv("INITIATED_TTL_SECONDS")); err == nil && v > 0 {
		initiatedTTL = time.Duration(v) * time.Second
	}
	initiatedInterval := 30 * time.Second
	if v, err := strconv.Atoi(os.Getenv("INITIATED_RECOVERY_INTERVAL_SECONDS")); err == nil && v > 0 {
		initiatedInterval = time.Duration(v) * time.Second
	}
	go func() {
		ticker := time.NewTicker(initiatedInterval)
		defer ticker.Stop()
		logger.Info("Started INITIATED transaction recovery worker",
			zap.Duration("ttl", initiatedTTL),
			zap.Duration("interval", initiatedInterval))
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				if err := cancelationUC.CancelStaleInitiatedTransactions(ctx, initiatedTTL); err != nil {
					logger.Error("INITIATED transaction recovery failed", zap.Error(err))
				}
			}
		}
	}()

	select {
	case <-ctx.Done():
		return nil
	case err := <-serverErrors:
		return err
	}

}

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	if err := worker(ctx); err != nil {
		fmt.Printf("Error starting web server: %v\n", err)
		stop()
		return
	}
}
