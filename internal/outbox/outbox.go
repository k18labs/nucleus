// Package outbox stores minimal, project-scoped records of committed changes.
package outbox

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/k18labs/nucleus/internal/identity"
	"github.com/k18labs/nucleus/internal/persistence/dbx"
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

// Event contains no user record payload. DeleteSnapshot may contain only the
// policy fields needed to authorize a delete, captured in the record-delete
// transaction. It is internal authorization metadata: transport consumers
// must never serialize or deliver it. New snapshots are populated from active
// record-read policy operands, not from the full deleted record.
type Event struct {
	ProjectID      string
	Sequence       int64
	EventID        string
	Type           EventType
	CollectionID   string
	ResourceID     string
	Version        int64
	CreatedAt      time.Time
	DeleteSnapshot json.RawMessage
}

type CursorKind uint8

const (
	CursorRetainedEvent CursorKind = iota + 1
	CursorWatermarkAlias
	CursorExpiredOrUnknown
)

type CursorResolution struct {
	Kind         CursorKind
	Sequence     int64
	CollectionID string
	ResourceID   string
	EventType    EventType
}

// Repository exposes only project-scoped reads. Prune is maintenance-only
// and bounded so retention cleanup cannot hold a long write transaction.
type Repository interface {
	ListAfter(ctx context.Context, scope identity.ProjectScope, afterSequence int64, limit int) ([]Event, error)
	ReadReplayPage(ctx context.Context, scope identity.ProjectScope, afterSequence int64, limit int) (prunedThrough int64, events []Event, err error)
	FindSequence(ctx context.Context, scope identity.ProjectScope, eventID string) (int64, error)
	ResolveCursor(ctx context.Context, scope identity.ProjectScope, eventID string) (CursorResolution, error)
	Latest(ctx context.Context, scope identity.ProjectScope) (Event, bool, error)
	Watermark(ctx context.Context, scope identity.ProjectScope) (eventID string, sequence int64, ok bool, err error)
	EarliestSequence(ctx context.Context, scope identity.ProjectScope) (int64, error)
	PrunedThrough(ctx context.Context, scope identity.ProjectScope) (int64, error)
	ReplayCheckpoint(ctx context.Context, scope identity.ProjectScope) (sequence int64, ok bool, err error)
	Prune(ctx context.Context, scope identity.ProjectScope, before time.Time, batch int) (int, error)
}

// AppendRecordTx adds one event in the caller's record transaction. A failed
// insert is returned to the caller, which must not commit the record mutation.
func AppendRecordTx(ctx context.Context, tx *dbx.Tx, scope identity.ProjectScope, collectionID, recordID string, eventType EventType, version int64) error {
	if tx == nil || !scope.Valid() || collectionID == "" || recordID == "" || version < 1 || !validEventType(eventType) {
		return ErrInvalid
	}
	id, err := uuid.NewRandom()
	if err != nil {
		return fmt.Errorf("generate outbox event ID: %w", err)
	}
	var sequence int64
	err = tx.QueryRowContext(ctx, `INSERT INTO outbox_sequence(project_id, last_sequence, last_event_id)
		VALUES(?, 1, ?)
		ON CONFLICT(project_id) DO UPDATE SET last_sequence=outbox_sequence.last_sequence+1, last_event_id=excluded.last_event_id
		WHERE outbox_sequence.last_sequence < 9223372036854775807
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
