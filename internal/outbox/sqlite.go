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

type sqliteRepository struct{ db *sql.DB }

func NewSQLiteRepository(db *sql.DB) Repository { return &sqliteRepository{db: db} }

func (r *sqliteRepository) ListAfter(ctx context.Context, scope identity.ProjectScope, afterSequence int64, limit int) ([]Event, error) {
	if err := checkRead(scope); err != nil {
		return nil, err
	}
	if afterSequence < 0 || limit < 1 || limit > MaxPageSize {
		return nil, ErrInvalid
	}
	rows, err := r.db.QueryContext(ctx, `SELECT project_id, sequence, event_id, event_type, collection_id, resource_id, record_version, created_at
		FROM outbox WHERE project_id=? AND sequence>? ORDER BY sequence LIMIT ?`, scope.ProjectID(), afterSequence, limit)
	if err != nil {
		return nil, fmt.Errorf("list project outbox events: %w", err)
	}
	defer rows.Close()
	events := make([]Event, 0, min(limit, 32))
	for rows.Next() {
		event, err := scanEvent(rows)
		if err != nil {
			return nil, err
		}
		events = append(events, event)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("read project outbox events: %w", err)
	}
	return events, nil
}

func (r *sqliteRepository) FindSequence(ctx context.Context, scope identity.ProjectScope, eventID string) (int64, error) {
	if err := checkRead(scope); err != nil {
		return 0, err
	}
	if !canonicalUUID(eventID) {
		return 0, ErrNotFound
	}
	var sequence int64
	err := r.db.QueryRowContext(ctx, `SELECT sequence FROM outbox WHERE project_id=? AND event_id=?`, scope.ProjectID(), eventID).Scan(&sequence)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, ErrNotFound
	}
	if err != nil {
		return 0, fmt.Errorf("find project outbox cursor: %w", err)
	}
	return sequence, nil
}

func (r *sqliteRepository) Latest(ctx context.Context, scope identity.ProjectScope) (Event, bool, error) {
	if err := checkRead(scope); err != nil {
		return Event{}, false, err
	}
	event, err := scanEvent(r.db.QueryRowContext(ctx, `SELECT project_id, sequence, event_id, event_type, collection_id, resource_id, record_version, created_at
		FROM outbox WHERE project_id=? ORDER BY sequence DESC LIMIT 1`, scope.ProjectID()))
	if errors.Is(err, sql.ErrNoRows) {
		return Event{}, false, nil
	}
	if err != nil {
		return Event{}, false, err
	}
	return event, true, nil
}

func (r *sqliteRepository) EarliestSequence(ctx context.Context, scope identity.ProjectScope) (int64, error) {
	if err := checkRead(scope); err != nil {
		return 0, err
	}
	var sequence int64
	if err := r.db.QueryRowContext(ctx, `SELECT coalesce(min(sequence), 0) FROM outbox WHERE project_id=?`, scope.ProjectID()).Scan(&sequence); err != nil {
		return 0, fmt.Errorf("find earliest project outbox sequence: %w", err)
	}
	return sequence, nil
}

func (r *sqliteRepository) Prune(ctx context.Context, scope identity.ProjectScope, before time.Time, batch int) (int, error) {
	if !scope.Valid() || scope.Principal().Type() != identity.PrincipalService || before.IsZero() || batch < 1 || batch > MaxPruneBatch {
		return 0, ErrInvalid
	}
	result, err := r.db.ExecContext(ctx, `DELETE FROM outbox WHERE rowid IN (
		SELECT rowid FROM outbox WHERE project_id=? AND created_at < ? ORDER BY created_at, sequence LIMIT ?
	)`, scope.ProjectID(), before.UTC().Format(timestampLayout), batch)
	if err != nil {
		return 0, fmt.Errorf("prune old outbox events: %w", err)
	}
	removed, err := result.RowsAffected()
	if err != nil {
		return 0, fmt.Errorf("count pruned outbox events: %w", err)
	}
	return int(removed), nil
}

func checkRead(scope identity.ProjectScope) error {
	if !scope.Valid() {
		return ErrInvalid
	}
	return nil
}

type scanner interface{ Scan(...any) error }

func scanEvent(row scanner) (Event, error) {
	var event Event
	var eventType, createdAt string
	if err := row.Scan(&event.ProjectID, &event.Sequence, &event.EventID, &eventType, &event.CollectionID, &event.ResourceID, &event.Version, &createdAt); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return Event{}, err
		}
		return Event{}, fmt.Errorf("scan outbox event: %w", err)
	}
	event.Type = EventType(eventType)
	parsed, err := time.Parse(time.RFC3339Nano, createdAt)
	if err != nil {
		return Event{}, fmt.Errorf("decode outbox event time: %w", err)
	}
	event.CreatedAt = parsed.UTC()
	if event.Sequence < 1 || !canonicalUUID(event.EventID) || !validEventType(event.Type) || event.ProjectID == "" || event.CollectionID == "" || event.ResourceID == "" || event.Version < 1 {
		return Event{}, fmt.Errorf("invalid persisted outbox event")
	}
	return event, nil
}

func canonicalUUID(value string) bool {
	id, err := uuid.Parse(value)
	return err == nil && id.String() == value
}
