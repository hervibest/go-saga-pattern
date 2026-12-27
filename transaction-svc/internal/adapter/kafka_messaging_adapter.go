package adapter

import (
	"context"
	"fmt"
	"strings"

	"github.com/bytedance/sonic"
	"github.com/twmb/franz-go/pkg/kgo"
)

type kafkaMessagingAdapter struct {
	client *kgo.Client
}

func NewKafkaMessagingAdapter(brokers string) (MessagingAdapter, func(), error) {
	seedBrokers := parseKafkaBrokers(brokers)
	client, err := kgo.NewClient(
		kgo.SeedBrokers(seedBrokers...),
		kgo.AllowAutoTopicCreation(),
	)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to create kafka client: %w", err)
	}

	return &kafkaMessagingAdapter{client: client}, client.Close, nil
}

func (k *kafkaMessagingAdapter) Publish(ctx context.Context, topic string, data any) error {
	payload, err := sonic.ConfigFastest.Marshal(data)
	if err != nil {
		return fmt.Errorf("failed to marshal message: %w", err)
	}

	record := &kgo.Record{
		Topic: topic,
		Value: payload,
	}

	if err := k.client.ProduceSync(ctx, record).FirstErr(); err != nil {
		return fmt.Errorf("failed to publish to kafka topic %q: %w", topic, err)
	}

	return nil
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
