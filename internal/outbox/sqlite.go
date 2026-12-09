package outbox

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/k18labs/nucleus/internal/identity"
	"github.com/k18labs/nucleus/internal/persistence/dbx"
)

type sqliteRepository struct{ db *dbx.DB }

func NewSQLiteRepository(db *dbx.DB) Repository { return &sqliteRepository{db: db} }

func (r *sqliteRepository) ListAfter(ctx context.Context, scope identity.ProjectScope, afterSequence int64, limit int) ([]Event, error) {
	if err := checkRead(scope); err != nil {
		return nil, err
	}
	if afterSequence < 0 || limit < 1 || limit > MaxPageSize {
		return nil, ErrInvalid
	}
	rows, err := r.db.QueryContext(ctx, `SELECT event.project_id, event.sequence, event.event_id, event.event_type, event.collection_id, event.resource_id, event.record_version, event.created_at,
		(SELECT data_json FROM record_tombstones WHERE project_id=event.project_id AND collection_id=event.collection_id AND record_id=event.resource_id AND event.event_type='record.deleted')
		FROM outbox AS event WHERE event.project_id=? AND event.sequence>? ORDER BY event.sequence LIMIT ?`, scope.ProjectID(), afterSequence, limit)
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

// ReadReplayPage reads the coverage floor and page from one SQLite snapshot.
// The transaction ends before callers authorize or enqueue any event.
func (r *sqliteRepository) ReadReplayPage(ctx context.Context, scope identity.ProjectScope, afterSequence int64, limit int) (int64, []Event, error) {
	if err := checkRead(scope); err != nil {
		return 0, nil, err
	}
	if afterSequence < 0 || limit < 1 || limit > MaxPageSize {
		return 0, nil, ErrInvalid
	}
	tx, err := r.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return 0, nil, fmt.Errorf("begin project outbox replay snapshot: %w", err)
	}
	defer tx.Rollback()
	var floor int64
	err = tx.QueryRowContext(ctx, `SELECT pruned_through FROM outbox_sequence WHERE project_id=?`, scope.ProjectID()).Scan(&floor)
	if errors.Is(err, sql.ErrNoRows) {
		floor = 0
	} else if err != nil {
		return 0, nil, fmt.Errorf("read project outbox replay floor: %w", err)
	}
	rows, err := tx.QueryContext(ctx, `SELECT event.project_id, event.sequence, event.event_id, event.event_type, event.collection_id, event.resource_id, event.record_version, event.created_at,
		(SELECT data_json FROM record_tombstones WHERE project_id=event.project_id AND collection_id=event.collection_id AND record_id=event.resource_id AND event.event_type='record.deleted')
		FROM outbox AS event WHERE event.project_id=? AND event.sequence>? ORDER BY event.sequence LIMIT ?`, scope.ProjectID(), afterSequence, limit)
	if err != nil {
		return 0, nil, fmt.Errorf("list project outbox replay snapshot: %w", err)
	}
	events := make([]Event, 0, min(limit, 32))
	for rows.Next() {
		event, scanErr := scanEvent(rows)
		if scanErr != nil {
			rows.Close()
			return 0, nil, scanErr
		}
		events = append(events, event)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return 0, nil, fmt.Errorf("read project outbox replay snapshot: %w", err)
	}
	if err := rows.Close(); err != nil {
		return 0, nil, fmt.Errorf("close project outbox replay snapshot: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return 0, nil, fmt.Errorf("finish project outbox replay snapshot: %w", err)
	}
	return floor, events, nil
}

func (r *sqliteRepository) FindSequence(ctx context.Context, scope identity.ProjectScope, eventID string) (int64, error) {
	cursor, err := r.ResolveCursor(ctx, scope, eventID)
	if err != nil {
		return 0, err
	}
	return cursor.Sequence, nil
}

func (r *sqliteRepository) ResolveCursor(ctx context.Context, scope identity.ProjectScope, eventID string) (CursorResolution, error) {
	if err := checkRead(scope); err != nil {
		return CursorResolution{}, err
	}
	if !canonicalUUID(eventID) {
		return CursorResolution{Kind: CursorExpiredOrUnknown}, ErrNotFound
	}
	var sequence int64
	err := r.db.QueryRowContext(ctx, `SELECT sequence FROM outbox WHERE project_id=? AND event_id=?`, scope.ProjectID(), eventID).Scan(&sequence)
	if err == nil {
		return CursorResolution{Kind: CursorRetainedEvent, Sequence: sequence}, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return CursorResolution{}, fmt.Errorf("find project outbox cursor: %w", err)
	}
	var collectionID, resourceID, eventType string
	err = r.db.QueryRowContext(ctx, `SELECT sequence,collection_id,resource_id,event_type FROM outbox_cursor_alias WHERE project_id=? AND event_id=?`, scope.ProjectID(), eventID).Scan(&sequence, &collectionID, &resourceID, &eventType)
	if errors.Is(err, sql.ErrNoRows) {
		err = r.db.QueryRowContext(ctx, `SELECT last_sequence FROM outbox_sequence WHERE project_id=? AND last_event_id=?`, scope.ProjectID(), eventID).Scan(&sequence)
	}
	if errors.Is(err, sql.ErrNoRows) {
		return CursorResolution{Kind: CursorExpiredOrUnknown}, ErrNotFound
	}
	if err != nil {
		return CursorResolution{}, fmt.Errorf("find durable project outbox cursor: %w", err)
	}
	return CursorResolution{Kind: CursorWatermarkAlias, Sequence: sequence, CollectionID: collectionID, ResourceID: resourceID, EventType: EventType(eventType)}, nil
}

func (r *sqliteRepository) Watermark(ctx context.Context, scope identity.ProjectScope) (string, int64, bool, error) {
	if err := checkRead(scope); err != nil {
		return "", 0, false, err
	}
	var eventID string
	var sequence int64
	err := r.db.QueryRowContext(ctx, `SELECT last_event_id, last_sequence FROM outbox_sequence WHERE project_id=?`, scope.ProjectID()).Scan(&eventID, &sequence)
	if errors.Is(err, sql.ErrNoRows) {
		return "", 0, false, nil
	}
	if err != nil {
		return "", 0, false, fmt.Errorf("read durable project outbox watermark: %w", err)
	}
	if sequence < 1 {
		return "", 0, false, fmt.Errorf("invalid durable project outbox watermark")
	}
	if eventID == "" {
		generated, err := uuid.NewRandom()
		if err != nil {
			return "", 0, false, fmt.Errorf("generate project retention cursor: %w", err)
		}
		tx, err := r.db.BeginTx(ctx, nil)
		if err != nil {
			return "", 0, false, fmt.Errorf("begin project retention cursor transaction: %w", err)
		}
		defer tx.Rollback()
		var collectionID, resourceID, eventType string
		metaErr := tx.QueryRowContext(ctx, `SELECT collection_id,resource_id,event_type FROM outbox WHERE project_id=? AND sequence=?`, scope.ProjectID(), sequence).Scan(&collectionID, &resourceID, &eventType)
		if metaErr != nil && !errors.Is(metaErr, sql.ErrNoRows) {
			return "", 0, false, fmt.Errorf("read retention cursor resource: %w", metaErr)
		}
		if _, err := tx.ExecContext(ctx, `UPDATE outbox_sequence SET last_event_id=? WHERE project_id=? AND last_event_id='' AND last_sequence=?`, generated.String(), scope.ProjectID(), sequence); err != nil {
			return "", 0, false, fmt.Errorf("store project retention cursor: %w", err)
		}
		if _, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO outbox_cursor_alias(project_id,event_id,sequence,collection_id,resource_id,event_type) SELECT ?,?,?,?,?,? WHERE EXISTS(SELECT 1 FROM outbox_sequence WHERE project_id=? AND last_event_id=?)`, scope.ProjectID(), generated.String(), sequence, collectionID, resourceID, eventType, scope.ProjectID(), generated.String()); err != nil {
			return "", 0, false, fmt.Errorf("index project retention cursor: %w", err)
		}
		if err := tx.Commit(); err != nil {
			return "", 0, false, fmt.Errorf("commit project retention cursor: %w", err)
		}
		if err := r.db.QueryRowContext(ctx, `SELECT last_event_id,last_sequence FROM outbox_sequence WHERE project_id=?`, scope.ProjectID()).Scan(&eventID, &sequence); err != nil {
			return "", 0, false, fmt.Errorf("read stored project retention cursor: %w", err)
		}
	}
	return eventID, sequence, true, nil
}

func (r *sqliteRepository) PrunedThrough(ctx context.Context, scope identity.ProjectScope) (int64, error) {
	if err := checkRead(scope); err != nil {
		return 0, err
	}
	var sequence int64
	err := r.db.QueryRowContext(ctx, `SELECT pruned_through FROM outbox_sequence WHERE project_id=?`, scope.ProjectID()).Scan(&sequence)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	if err != nil {
		return 0, fmt.Errorf("read project outbox retention watermark: %w", err)
	}
	return sequence, nil
}

func (r *sqliteRepository) ReplayCheckpoint(ctx context.Context, scope identity.ProjectScope) (int64, bool, error) {
	if err := checkRead(scope); err != nil {
		return 0, false, err
	}
	var sequence int64
	err := r.db.QueryRowContext(ctx, `SELECT sequence FROM outbox_replay_checkpoints WHERE project_id=?`, scope.ProjectID()).Scan(&sequence)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, false, nil
	}
	if err != nil {
		return 0, false, fmt.Errorf("read project replay checkpoint: %w", err)
	}
	return sequence, true, nil
}

func (r *sqliteRepository) Latest(ctx context.Context, scope identity.ProjectScope) (Event, bool, error) {
	if err := checkRead(scope); err != nil {
		return Event{}, false, err
	}
	event, err := scanEvent(r.db.QueryRowContext(ctx, `SELECT event.project_id, event.sequence, event.event_id, event.event_type, event.collection_id, event.resource_id, event.record_version, event.created_at,
		(SELECT data_json FROM record_tombstones WHERE project_id=event.project_id AND collection_id=event.collection_id AND record_id=event.resource_id AND event.event_type='record.deleted')
		FROM outbox AS event WHERE event.project_id=? ORDER BY event.sequence DESC LIMIT 1`, scope.ProjectID()))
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
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, fmt.Errorf("begin outbox retention transaction: %w", err)
	}
	defer tx.Rollback()
	cutoff := before.UTC().Format(timestampLayout)
	var lastSequence int64
	if err := tx.QueryRowContext(ctx, `SELECT last_sequence FROM outbox_sequence WHERE project_id=?`, scope.ProjectID()).Scan(&lastSequence); err != nil && !errors.Is(err, sql.ErrNoRows) {
		return 0, fmt.Errorf("read project outbox sequence for retention watermark: %w", err)
	}
	var collectionID, resourceID, eventType string
	metaErr := tx.QueryRowContext(ctx, `SELECT collection_id,resource_id,event_type FROM outbox WHERE project_id=? AND sequence=?`, scope.ProjectID(), lastSequence).Scan(&collectionID, &resourceID, &eventType)
	if metaErr != nil && !errors.Is(metaErr, sql.ErrNoRows) {
		return 0, fmt.Errorf("read retention cursor resource: %w", metaErr)
	}
	var through int64
	if err := tx.QueryRowContext(ctx, `SELECT coalesce(max(sequence),0) FROM (
		SELECT sequence FROM outbox WHERE project_id=? AND created_at < ? ORDER BY created_at, sequence LIMIT ?
	)`, scope.ProjectID(), cutoff, batch).Scan(&through); err != nil {
		return 0, fmt.Errorf("find pruned outbox range: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM record_tombstones WHERE rowid IN (
		SELECT tombstone.rowid FROM record_tombstones AS tombstone
		JOIN outbox AS event ON event.project_id=tombstone.project_id AND event.collection_id=tombstone.collection_id AND event.resource_id=tombstone.record_id
		WHERE event.rowid IN (SELECT rowid FROM outbox WHERE project_id=? AND created_at < ? ORDER BY created_at,sequence LIMIT ?)
		  AND event.event_type='record.deleted'
	)`, scope.ProjectID(), cutoff, batch); err != nil {
		return 0, fmt.Errorf("prune deleted record authorization snapshots: %w", err)
	}
	result, err := tx.ExecContext(ctx, `DELETE FROM outbox WHERE rowid IN (
		SELECT rowid FROM outbox WHERE project_id=? AND created_at < ? ORDER BY created_at, sequence LIMIT ?
	)`, scope.ProjectID(), cutoff, batch)
	if err != nil {
		return 0, fmt.Errorf("prune old outbox events: %w", err)
	}
	removed, err := result.RowsAffected()
	if err != nil {
		return 0, fmt.Errorf("count pruned outbox events: %w", err)
	}
	if removed > 0 {
		var watermarkID string
		aliasErr := tx.QueryRowContext(ctx, `SELECT event_id,collection_id,resource_id,event_type FROM outbox_cursor_alias WHERE project_id=? AND sequence=? ORDER BY rowid DESC LIMIT 1`, scope.ProjectID(), lastSequence).Scan(&watermarkID, &collectionID, &resourceID, &eventType)
		if errors.Is(aliasErr, sql.ErrNoRows) {
			generated, err := uuid.NewRandom()
			if err != nil {
				return 0, fmt.Errorf("generate retention watermark: %w", err)
			}
			watermarkID = generated.String()
		} else if aliasErr != nil {
			return 0, fmt.Errorf("read existing retention watermark: %w", aliasErr)
		}
		if _, err := tx.ExecContext(ctx, `UPDATE outbox_sequence SET pruned_through=max(pruned_through, ?), last_event_id=? WHERE project_id=?`, through, watermarkID, scope.ProjectID()); err != nil {
			return 0, fmt.Errorf("advance project retention watermark: %w", err)
		}
		if _, err := tx.ExecContext(ctx, `INSERT OR REPLACE INTO outbox_cursor_alias(project_id,event_id,sequence,collection_id,resource_id,event_type) VALUES(?,?,?,?,?,?)`, scope.ProjectID(), watermarkID, lastSequence, collectionID, resourceID, eventType); err != nil {
			return 0, fmt.Errorf("store retention watermark cursor: %w", err)
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM outbox_cursor_alias WHERE project_id=? AND rowid NOT IN (SELECT rowid FROM outbox_cursor_alias WHERE project_id=? ORDER BY sequence DESC,rowid DESC LIMIT 256)`, scope.ProjectID(), scope.ProjectID()); err != nil {
			return 0, fmt.Errorf("bound project cursor aliases: %w", err)
		}
	}
	if err := tx.Commit(); err != nil {
		return 0, fmt.Errorf("commit outbox retention transaction: %w", err)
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
	var deleteSnapshot sql.NullString
	if err := row.Scan(&event.ProjectID, &event.Sequence, &event.EventID, &eventType, &event.CollectionID, &event.ResourceID, &event.Version, &createdAt, &deleteSnapshot); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return Event{}, err
		}
		return Event{}, fmt.Errorf("scan outbox event: %w", err)
	}
	event.Type = EventType(eventType)
	if deleteSnapshot.Valid {
		event.DeleteSnapshot = json.RawMessage(deleteSnapshot.String)
	}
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
