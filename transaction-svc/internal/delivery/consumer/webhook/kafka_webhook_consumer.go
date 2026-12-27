package consumer

import (
	"context"
	"fmt"
	errorcode "go-saga-pattern/commoner/constant/errcode"
	"go-saga-pattern/commoner/helper"
	"go-saga-pattern/commoner/logs"
	"go-saga-pattern/transaction-svc/internal/model"
	"go-saga-pattern/transaction-svc/internal/model/event"
	"go-saga-pattern/transaction-svc/internal/usecase/contract"
	"strings"
	"time"

	"github.com/bytedance/sonic"
	"github.com/twmb/franz-go/pkg/kgo"
	"go.uber.org/zap"
)

const (
	webhookTopic         = "webhook.notify"
	webhookDLQTopic      = "webhook.notify.dlq"
	webhookConsumerGroup = "webhook_consumer_group"
	webhookMaxRetries    = 3
)

type KafkaWebhookConsumer struct {
	transactionUseCase contract.TransactionUseCase
	client             *kgo.Client
	logs               logs.Log
}

func NewKafkaWebhookConsumer(transactionUseCase contract.TransactionUseCase, brokers string, logs logs.Log) (*KafkaWebhookConsumer, error) {
	seedBrokers := parseBrokers(brokers)
	client, err := kgo.NewClient(
		kgo.SeedBrokers(seedBrokers...),
		kgo.ConsumerGroup(webhookConsumerGroup),
		kgo.ConsumeTopics(webhookTopic),
		kgo.DisableAutoCommit(),
		kgo.AllowAutoTopicCreation(),
	)
	if err != nil {
		return nil, fmt.Errorf("failed to create kafka webhook consumer: %w", err)
	}

	return &KafkaWebhookConsumer{
		transactionUseCase: transactionUseCase,
		client:             client,
		logs:               logs,
	}, nil
}

func (c *KafkaWebhookConsumer) Start(ctx context.Context) error {
	defer c.client.Close()
	c.logs.Info("Started Kafka webhook consumer", zap.String("topic", webhookTopic), zap.String("group", webhookConsumerGroup))

	for {
		fetches := c.client.PollFetches(ctx)
		if ctx.Err() != nil {
			c.logs.Info("Context done, stopping Kafka webhook consumer")
			return nil
		}

		if errs := fetches.Errors(); len(errs) > 0 {
			for _, fe := range errs {
				c.logs.Error("Kafka fetch error", zap.String("topic", fe.Topic), zap.Error(fe.Err))
			}
		}

		fetches.EachRecord(func(record *kgo.Record) {
			c.processRecord(ctx, record)
			if err := c.client.CommitRecords(ctx, record); err != nil {
				c.logs.Error("failed to commit Kafka offset", zap.String("topic", record.Topic), zap.Int64("offset", record.Offset), zap.Error(err))
			}
		})
	}
}

func (c *KafkaWebhookConsumer) processRecord(ctx context.Context, record *kgo.Record) {
	ev := new(event.WebhookNotifyEvent)
	if err := sonic.ConfigFastest.Unmarshal(record.Value, ev); err != nil {
		c.logs.Error("failed to unmarshal Kafka webhook message, routing to DLQ", zap.Error(err))
		c.publishDLQ(ctx, record, err)
		return
	}

	c.logs.Info("Received Kafka webhook message for order", zap.String("OrderID", ev.OrderID))

	request := &model.CheckAndUpdateTransactionRequest{
		MidtransTransactionStatus: ev.MidtransTransactionStatus,
		StatusCode:                ev.StatusCode,
		SignatureKey:              ev.SignatureKey,
		SettlementTime:            ev.SettlementTime,
		OrderID:                   ev.OrderID,
		GrossAmount:               ev.GrossAmount,
		Body:                      ev.Body,
	}

	var lastErr error
	for attempt := 0; attempt < webhookMaxRetries; attempt++ {
		err := c.transactionUseCase.CheckAndUpdateTransaction(ctx, request)
		if err == nil {
			return
		}

		appErr, ok := err.(*helper.AppError)
		if !ok || appErr.Code != errorcode.ErrInternal {
			c.logs.Warn("non-retryable webhook error, committing offset", zap.String("OrderID", ev.OrderID), zap.Error(err))
			return
		}

		lastErr = err
		c.logs.Warn("internal error processing Kafka webhook, retrying",
			zap.String("OrderID", ev.OrderID),
			zap.Int("attempt", attempt+1),
			zap.Error(err))
		select {
		case <-ctx.Done():
			return
		case <-time.After(time.Duration(attempt+1) * time.Second):
		}
	}

	c.logs.Error("exhausted retries for Kafka webhook, routing to DLQ", zap.String("OrderID", ev.OrderID), zap.Error(lastErr))
	c.publishDLQ(ctx, record, lastErr)
}

func (c *KafkaWebhookConsumer) publishDLQ(ctx context.Context, record *kgo.Record, cause error) {
	dlqRecord := &kgo.Record{
		Topic: webhookDLQTopic,
		Key:   record.Key,
		Value: record.Value,
		Headers: []kgo.RecordHeader{
			{Key: "source_topic", Value: []byte(record.Topic)},
			{Key: "error", Value: []byte(cause.Error())},
		},
	}
	if err := c.client.ProduceSync(ctx, dlqRecord).FirstErr(); err != nil {
		c.logs.Error("failed to publish webhook record to DLQ", zap.String("dlq", webhookDLQTopic), zap.Error(err))
	}
}

func parseBrokers(brokers string) []string {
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
