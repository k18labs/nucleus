// Package outbox stores minimal, project-scoped records of committed changes.
package outbox

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/k18labs/nucleus/internal/identity"
)

var (
	ErrInvalid  = errors.New("invalid outbox input")
	ErrNotFound = errors.New("outbox event not found")
)

type EventType string

const (
	EventRecordCreated EventType = "record.created"
	EventRecordUpdated EventType = "record.updated"
	EventRecordDeleted EventType = "record.deleted"
	MaxPageSize                  = 1000
	MaxPruneBatch                = 10000
	timestampLayout              = "2006-01-02T15:04:05.000000000Z"
)

// Event deliberately contains no record data. Consumers must fetch a current
// record through the authorized database service before any delivery.
type Event struct {
	ProjectID    string
	Sequence     int64
	EventID      string
	Type         EventType
	CollectionID string
	ResourceID   string
	Version      int64
	CreatedAt    time.Time
}

// Repository exposes only project-scoped reads. Prune is maintenance-only
// and bounded so retention cleanup cannot hold a long write transaction.
type Repository interface {
	ListAfter(ctx context.Context, scope identity.ProjectScope, afterSequence int64, limit int) ([]Event, error)
	FindSequence(ctx context.Context, scope identity.ProjectScope, eventID string) (int64, error)
	Latest(ctx context.Context, scope identity.ProjectScope) (Event, bool, error)
	Watermark(ctx context.Context, scope identity.ProjectScope) (eventID string, sequence int64, ok bool, err error)
	EarliestSequence(ctx context.Context, scope identity.ProjectScope) (int64, error)
	PrunedThrough(ctx context.Context, scope identity.ProjectScope) (int64, error)
	Prune(ctx context.Context, scope identity.ProjectScope, before time.Time, batch int) (int, error)
}

// AppendRecordTx adds one event in the caller's record transaction. A failed
// insert is returned to the caller, which must not commit the record mutation.
func AppendRecordTx(ctx context.Context, tx *sql.Tx, scope identity.ProjectScope, collectionID, recordID string, eventType EventType, version int64) error {
	if tx == nil || !scope.Valid() || collectionID == "" || recordID == "" || version < 1 || !validEventType(eventType) {
		return ErrInvalid
	}
	id, err := uuid.NewRandom()
	if err != nil {
		return fmt.Errorf("generate outbox event ID: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO outbox_cursor_alias(project_id,event_id,sequence)
		SELECT project_id,last_event_id,last_sequence FROM outbox_sequence s WHERE project_id=? AND last_event_id<>''
		AND NOT EXISTS (SELECT 1 FROM outbox WHERE project_id=s.project_id AND event_id=s.last_event_id)`, scope.ProjectID()); err != nil {
		return fmt.Errorf("preserve prior outbox watermark: %w", err)
	}
	var sequence int64
	err = tx.QueryRowContext(ctx, `INSERT INTO outbox_sequence(project_id, last_sequence, last_event_id)
		VALUES(?, 1, ?)
		ON CONFLICT(project_id) DO UPDATE SET last_sequence=last_sequence+1, last_event_id=excluded.last_event_id
		WHERE last_sequence < 9223372036854775807
		RETURNING last_sequence`, scope.ProjectID(), id.String()).Scan(&sequence)
	if err != nil {
		return fmt.Errorf("allocate project outbox sequence: %w", err)
	}
	createdAt := time.Now().UTC().Format(timestampLayout)
	_, err = tx.ExecContext(ctx, `INSERT INTO outbox(project_id, sequence, event_id, event_type, collection_id, resource_id, record_version, created_at)
		VALUES(?, ?, ?, ?, ?, ?, ?, ?)`, scope.ProjectID(), sequence, id.String(), string(eventType), collectionID, recordID, version, createdAt)
	if err != nil {
		return fmt.Errorf("append project outbox event: %w", err)
	}
	return nil
}

func validEventType(eventType EventType) bool {
	switch eventType {
	case EventRecordCreated, EventRecordUpdated, EventRecordDeleted:
		return true
	default:
		return false
	}
}
