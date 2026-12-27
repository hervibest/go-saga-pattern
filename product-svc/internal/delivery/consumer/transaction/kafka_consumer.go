package consumer

import (
	"context"
	"fmt"
	errorcode "go-saga-pattern/commoner/constant/errcode"
	"go-saga-pattern/commoner/helper"
	"go-saga-pattern/commoner/logs"
	"go-saga-pattern/product-svc/internal/model"
	"go-saga-pattern/product-svc/internal/model/event"
	"go-saga-pattern/product-svc/internal/usecase"
	"strings"
	"time"

	"github.com/bytedance/sonic"
	"github.com/google/uuid"
	"github.com/twmb/franz-go/pkg/kgo"
	"go.uber.org/zap"
)

const (
	productConsumerGroup = "product_transaction_consumer_group"
	transactionDLQTopic  = "transaction.dlq"
	transactionMaxRetry  = 3
)

var transactionTopics = []string{
	"transaction.committed",
	"transaction.settled",
	"transaction.canceled",
	"transaction.expired",
}

type KafkaTransactionConsumer struct {
	transactionUseCase usecase.ProductTransactionUseCase
	client             *kgo.Client
	logs               logs.Log
}

func NewKafkaTransactionConsumer(transactionUseCase usecase.ProductTransactionUseCase, brokers string, logs logs.Log) (*KafkaTransactionConsumer, error) {
	seedBrokers := parseKafkaBrokers(brokers)
	client, err := kgo.NewClient(
		kgo.SeedBrokers(seedBrokers...),
		kgo.ConsumerGroup(productConsumerGroup),
		kgo.ConsumeTopics(transactionTopics...),
		kgo.DisableAutoCommit(),
		kgo.AllowAutoTopicCreation(),
	)
	if err != nil {
		return nil, fmt.Errorf("failed to create kafka transaction consumer: %w", err)
	}

	return &KafkaTransactionConsumer{
		transactionUseCase: transactionUseCase,
		client:             client,
		logs:               logs,
	}, nil
}

func (c *KafkaTransactionConsumer) ConsumeAllEvents(ctx context.Context) error {
	go c.run(ctx)
	return nil
}

func (c *KafkaTransactionConsumer) run(ctx context.Context) {
	defer c.client.Close()
	c.logs.Info("Started Kafka transaction consumer", zap.Strings("topics", transactionTopics), zap.String("group", productConsumerGroup))

	for {
		fetches := c.client.PollFetches(ctx)
		if ctx.Err() != nil {
			c.logs.Info("Context done, stopping Kafka transaction consumer")
			return
		}

		if errs := fetches.Errors(); len(errs) > 0 {
			for _, fe := range errs {
				c.logs.Error("Kafka fetch error", zap.String("topic", fe.Topic), zap.Error(fe.Err))
			}
		}

		fetches.EachRecord(func(record *kgo.Record) {
			c.handleRecord(ctx, record)
			if err := c.client.CommitRecords(ctx, record); err != nil {
				c.logs.Error("failed to commit Kafka offset", zap.String("topic", record.Topic), zap.Int64("offset", record.Offset), zap.Error(err))
			}
		})
	}
}

func (c *KafkaTransactionConsumer) handleRecord(ctx context.Context, record *kgo.Record) {
	ev := new(event.TransactionEvent)
	if err := sonic.ConfigFastest.Unmarshal(record.Value, ev); err != nil {
		c.logs.Error("failed to unmarshal Kafka transaction event, routing to DLQ", zap.String("topic", record.Topic), zap.Error(err))
		c.publishDLQ(ctx, record, err)
		return
	}

	transactionID, err := uuid.Parse(ev.TransactionID)
	if err != nil {
		c.logs.Error("invalid transaction_id in Kafka event payload, skipping",
			zap.Error(err),
			zap.String("transaction_id", ev.TransactionID))
		return
	}

	var lastErr error
	for attempt := 0; attempt < transactionMaxRetry; attempt++ {
		err = c.dispatch(ctx, record.Topic, transactionID)
		if err == nil {
			return
		}

		appErr, ok := err.(*helper.AppError)
		if ok && appErr.Code == errorcode.ErrInvalidArgument {
			c.logs.Warn("Invalid argument in Kafka event, committing offset", zap.String("TransactionID", ev.TransactionID), zap.Error(err))
			return
		}

		lastErr = err
		c.logs.Warn("failed to process Kafka transaction event, retrying",
			zap.String("topic", record.Topic),
			zap.String("TransactionID", ev.TransactionID),
			zap.Int("attempt", attempt+1),
			zap.Error(err))
		select {
		case <-ctx.Done():
			return
		case <-time.After(time.Duration(attempt+1) * time.Second):
		}
	}

	c.logs.Error("exhausted retries for Kafka transaction event, routing to DLQ",
		zap.String("topic", record.Topic),
		zap.String("TransactionID", ev.TransactionID),
		zap.Error(lastErr))
	c.publishDLQ(ctx, record, lastErr)
}

func (c *KafkaTransactionConsumer) dispatch(ctx context.Context, topic string, transactionID uuid.UUID) error {
	switch topic {
	case "transaction.committed":
		return c.transactionUseCase.CommitProductTransactionsRequest(ctx, &model.CommitProductTransactionsRequest{
			TransactionID: transactionID,
		})
	case "transaction.settled":
		return c.transactionUseCase.SettleProducts(ctx, &model.SettleProductTransactionRequest{
			TransactionID: transactionID,
		})
	case "transaction.canceled":
		return c.transactionUseCase.CancelProductTransactions(ctx, &model.CancelProductTransactionsRequest{
			TransactionID: transactionID,
		})
	case "transaction.expired":
		return c.transactionUseCase.ExpireProductTransactions(ctx, &model.ExpireProductTransactionsRequest{
			TransactionID: transactionID,
		})
	default:
		return fmt.Errorf("unknown topic: %s", topic)
	}
}

func (c *KafkaTransactionConsumer) publishDLQ(ctx context.Context, record *kgo.Record, cause error) {
	dlqRecord := &kgo.Record{
		Topic: transactionDLQTopic,
		Key:   record.Key,
		Value: record.Value,
		Headers: []kgo.RecordHeader{
			{Key: "source_topic", Value: []byte(record.Topic)},
			{Key: "error", Value: []byte(cause.Error())},
		},
	}
	if err := c.client.ProduceSync(ctx, dlqRecord).FirstErr(); err != nil {
		c.logs.Error("failed to publish transaction record to DLQ", zap.String("dlq", transactionDLQTopic), zap.Error(err))
	}
}

func parseKafkaBrokers(brokers string) []string {
	if strings.TrimSpace(brokers) == "" {
		return []string{"localhost:9092"}
	}
	parts := strings.Split(brokers, ",")
	result := make([]string, 0, len(parts))
	for _, p := range parts {
		if trimmed := strings.TrimSpace(p); trimmed != "" {
			result = append(result, trimmed)
		}
	}
	if len(result) == 0 {
		return []string{"localhost:9092"}
	}
	return result
}
