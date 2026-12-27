package repository

import (
	"context"
	"go-saga-pattern/transaction-svc/internal/entity"
	"go-saga-pattern/transaction-svc/internal/repository/store"

	"github.com/google/uuid"
)

type OutboxRepository interface {
	Insert(ctx context.Context, db store.Querier, event *entity.OutboxEvent) error
}

type outboxRepository struct{}

func NewOutboxRepository() OutboxRepository {
	return &outboxRepository{}
}

func (r *outboxRepository) Insert(ctx context.Context, db store.Querier, event *entity.OutboxEvent) error {
	if event.ID == uuid.Nil {
		event.ID = uuid.New()
	}

	insertQuery := `
	INSERT INTO outbox_events
		(id, aggregatetype, aggregateid, type, payload)
	VALUES
		($1, $2, $3, $4, $5)
	`
	if _, err := db.Exec(ctx, insertQuery, event.ID, event.AggregateType, event.AggregateID, event.Type, event.Payload); err != nil {
		return err
	}

	// Delete immediately in the same transaction so the table stays empty while
	// Debezium still captures the INSERT from PostgreSQL WAL (EventRouter ignores DELETEs).
	deleteQuery := `DELETE FROM outbox_events WHERE id = $1`
	if _, err := db.Exec(ctx, deleteQuery, event.ID); err != nil {
		return err
	}

	return nil
}
