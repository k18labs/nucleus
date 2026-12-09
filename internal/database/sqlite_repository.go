package database

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/k18labs/nucleus/internal/audit"
	"github.com/k18labs/nucleus/internal/identity"
	"github.com/k18labs/nucleus/internal/outbox"
	"github.com/k18labs/nucleus/internal/persistence/dbx"
	"github.com/k18labs/nucleus/internal/policy"
	sqlitedriver "modernc.org/sqlite"
	sqlite3 "modernc.org/sqlite/lib"
)

const (
	// Fixed width keeps timestamps ordered correctly at second boundaries.
	sqliteTimestampLayout = "2006-01-02T15:04:05.000000000Z"
	collectionColumns     = "id, project_id, name, schema_json, schema_version, created_at"
	recordColumns         = "id, project_id, collection_id, data_json, version, created_at, updated_at"
)

type sqlRepository struct {
	db *dbx.DB
}

// NewRepository creates a record repository for the pool's dialect.
func NewRepository(db *dbx.DB) Repository {
	return &sqlRepository{db: db}
}

func NewSQLiteRepository(db *dbx.DB) Repository {
	return NewRepository(db)
}

func (r *sqlRepository) CreateCollection(ctx context.Context, scope identity.ProjectScope, name string, schema CollectionSchema) (Collection, error) {
	if err := r.checkScope(scope); err != nil {
		return Collection{}, err
	}
	if name == "" || name != strings.TrimSpace(name) || !utf8.ValidString(name) || utf8.RuneCountInString(name) > 100 || strings.IndexByte(name, 0) >= 0 {
		return Collection{}, fmt.Errorf("%w: collection name must contain 1–100 trimmed Unicode characters", ErrInvalid)
	}
	encoded, err := encodeCollectionSchema(schema)
	if err != nil {
		return Collection{}, err
	}
	if idParam(r.db.Dialect(), scope.ProjectID()) == nil {
		return Collection{}, ErrNotFound
	}
	id, err := uuid.NewRandom()
	if err != nil {
		return Collection{}, fmt.Errorf("generate collection ID: %w", err)
	}

	tx, err := r.db.BeginWriteTx(ctx)
	if err != nil {
		return Collection{}, fmt.Errorf("begin collection creation: %w", err)
	}
	defer tx.Rollback()

	row := tx.QueryRowContext(ctx, `INSERT INTO collections (id, project_id, name, schema_json, schema_version, created_at)
		VALUES (?, ?, ?, ?, 1, ?)
		ON CONFLICT(project_id, name) DO NOTHING
		RETURNING `+collectionColumns, id.String(), scope.ProjectID(), name, string(encoded), timestampParam(tx.Dialect(), time.Now()))
	collection, err := scanCollection(row)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return Collection{}, fmt.Errorf("%w: collection name already exists", ErrConflict)
	case isForeignKeyViolation(err):
		return Collection{}, ErrNotFound
	case err != nil:
		return Collection{}, err
	}

	checked := make(map[string]bool)
	for _, field := range collection.Schema.Fields {
		if field.Type != FieldTypeReference || checked[field.ReferenceCollection] {
			continue
		}
		var present int
		err := tx.QueryRowContext(ctx, `SELECT 1 FROM collections WHERE project_id = ? AND id = ?`,
			scope.ProjectID(), field.ReferenceCollection).Scan(&present)
		if errors.Is(err, sql.ErrNoRows) {
			return Collection{}, fmt.Errorf("%w: reference collection does not exist in the project", ErrInvalid)
		}
		if err != nil {
			return Collection{}, fmt.Errorf("read reference collection: %w", err)
		}
		checked[field.ReferenceCollection] = true
	}
	requestID, err := audit.RequestID(ctx)
	if err != nil {
		return Collection{}, err
	}
	_, err = audit.NewRepository(r.db).AppendProjectTx(ctx, tx, scope, audit.Metadata{Action: "collection.create", TargetType: "collection", TargetID: collection.ID, Outcome: "success", RequestID: requestID})
	if err != nil {
		return Collection{}, err
	}
	if err := tx.Commit(); err != nil {
		return Collection{}, fmt.Errorf("commit collection creation: %w", err)
	}
	return collection, nil
}

func (r *sqlRepository) ListCollections(ctx context.Context, scope identity.ProjectScope, limit int) ([]Collection, error) {
	return r.ListCollectionsByID(ctx, scope, nil, true, limit)
}

func (r *sqlRepository) ListCollectionsByID(ctx context.Context, scope identity.ProjectScope, ids []string, exclude bool, limit int) ([]Collection, error) {
	items, _, err := r.ListCollectionsPage(ctx, scope, ids, exclude, time.Time{}, "", limit)
	return items, err
}

func (r *sqlRepository) ListCollectionsPage(ctx context.Context, scope identity.ProjectScope, ids []string, exclude bool, afterCreatedAt time.Time, afterID string, limit int) ([]Collection, bool, error) {
	if err := r.checkScope(scope); err != nil {
		return nil, false, err
	}
	if err := checkListLimit(limit); err != nil {
		return nil, false, err
	}
	if afterCreatedAt.IsZero() != (afterID == "") {
		return nil, false, fmt.Errorf("%w: incomplete collection cursor", ErrInvalid)
	}
	if len(ids) > policy.MaxRules {
		return nil, false, fmt.Errorf("%w: too many collection IDs", ErrInvalid)
	}
	dialect := r.db.Dialect()
	query := `SELECT ` + collectionColumns + ` FROM collections WHERE project_id = ?`
	args := []any{idParam(dialect, scope.ProjectID())}
	if dialect == dbx.Postgres {
		ids = slices.DeleteFunc(slices.Clone(ids), func(id string) bool { return !canonicalUUID(id) })
	}
	if len(ids) > 0 {
		if exclude {
			query += " AND id NOT IN"
		} else {
			query += " AND id IN"
		}
		if dialect == dbx.Postgres {
			query += " (SELECT unnest(CAST(? AS uuid[])))"
			args = append(args, ids)
		} else {
			encoded, err := json.Marshal(ids)
			if err != nil {
				return nil, false, err
			}
			query += " (SELECT value FROM json_each(?))"
			args = append(args, string(encoded))
		}
	} else if !exclude {
		return []Collection{}, false, nil
	}
	if afterID != "" {
		query += cursorPredicate(dialect, afterID)
		args = append(args, timestampParam(dialect, afterCreatedAt), afterID)
	}
	query += " ORDER BY created_at, id LIMIT ?"
	args = append(args, limit+1)
	rows, err := r.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, false, fmt.Errorf("list collections: %w", err)
	}
	defer rows.Close()
	collections := make([]Collection, 0)
	for rows.Next() {
		if len(collections) == limit {
			return collections, true, nil
		}
		collection, err := scanCollection(rows)
		if err != nil {
			return nil, false, err
		}
		collections = append(collections, collection)
	}
	return collections, false, rows.Err()
}

func (r *sqlRepository) GetCollection(ctx context.Context, scope identity.ProjectScope, collectionID string) (Collection, error) {
	if err := r.checkScope(scope); err != nil {
		return Collection{}, err
	}
	return getCollection(ctx, r.db, scope, collectionID)
}

// GetCollectionTx reads the current validated schema in an ongoing administrative transaction.
func GetCollectionTx(ctx context.Context, tx *dbx.Tx, scope identity.ProjectScope, collectionID string) (Collection, error) {
	if !scope.Valid() {
		return Collection{}, ErrInvalid
	}
	return getCollection(ctx, tx, scope, collectionID)
}

func getCollection(ctx context.Context, q interface {
	QueryRowContext(context.Context, string, ...any) *dbx.Row
	Dialect() dbx.Dialect
}, scope identity.ProjectScope, collectionID string) (Collection, error) {
	collection, err := scanCollection(q.QueryRowContext(ctx, `SELECT `+collectionColumns+`
		FROM collections WHERE project_id = ? AND id = ?`, idParam(q.Dialect(), scope.ProjectID()), idParam(q.Dialect(), collectionID)))
	if errors.Is(err, sql.ErrNoRows) {
		return Collection{}, ErrNotFound
	}
	return collection, err
}

func (r *sqlRepository) CreateRecord(ctx context.Context, scope identity.ProjectScope, collectionID string, data map[string]json.RawMessage) (Record, error) {
	collection, err := r.GetCollection(ctx, scope, collectionID)
	if err != nil {
		return Record{}, err
	}
	normalized, encoded, err := prepareRecordData(collection.Schema, data)
	if err != nil {
		return Record{}, err
	}
	id, err := uuid.NewRandom()
	if err != nil {
		return Record{}, fmt.Errorf("generate record ID: %w", err)
	}

	tx, err := r.db.BeginWriteTx(ctx)
	if err != nil {
		return Record{}, fmt.Errorf("begin record creation: %w", err)
	}
	defer tx.Rollback()

	now := timestampParam(tx.Dialect(), time.Now())
	// The transaction begins with a write to avoid upgrading a read snapshot
	// under contention. Recheck the schema version read before the write.
	row := tx.QueryRowContext(ctx, `INSERT INTO records (id, project_id, collection_id, data_json, version, created_at, updated_at)
		SELECT ?, project_id, id, ?, 1, ?, ? FROM collections
		WHERE project_id = ? AND id = ? AND schema_version = ?
		RETURNING `+recordColumns, id.String(), string(encoded), now, now, scope.ProjectID(), collectionID, collection.SchemaVersion)
	record, err := scanRecord(row)
	if errors.Is(err, sql.ErrNoRows) {
		return Record{}, mutationMiss(tx.QueryRowContext(ctx, `SELECT 1 FROM collections WHERE project_id = ? AND id = ?`,
			scope.ProjectID(), collectionID))
	}
	if err != nil {
		return Record{}, err
	}
	if err := insertRecordReferences(ctx, tx, record, collection.Schema, normalized); err != nil {
		return Record{}, err
	}
	if err := outbox.AppendRecordTx(ctx, tx, scope, collectionID, record.ID, outbox.EventRecordCreated, record.Version); err != nil {
		return Record{}, fmt.Errorf("append record creation event: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return Record{}, fmt.Errorf("commit record creation: %w", err)
	}
	return record, nil
}

func (r *sqlRepository) GetRecord(ctx context.Context, scope identity.ProjectScope, collectionID, recordID string) (Record, error) {
	if err := r.checkScope(scope); err != nil {
		return Record{}, err
	}
	dialect := r.db.Dialect()
	record, err := scanRecord(r.db.QueryRowContext(ctx, `SELECT `+recordColumns+`
		FROM records WHERE project_id = ? AND collection_id = ? AND id = ?`, idParam(dialect, scope.ProjectID()), idParam(dialect, collectionID), idParam(dialect, recordID)))
	if errors.Is(err, sql.ErrNoRows) {
		return Record{}, ErrNotFound
	}
	return record, err
}

func (r *sqlRepository) ListRecordCandidates(ctx context.Context, scope identity.ProjectScope, collectionID string, afterCreatedAt time.Time, afterID string, limit int) ([]Record, bool, error) {
	if err := r.checkScope(scope); err != nil {
		return nil, false, err
	}
	if err := checkListLimit(limit); err != nil {
		return nil, false, err
	}
	if afterCreatedAt.IsZero() != (afterID == "") {
		return nil, false, fmt.Errorf("%w: incomplete record cursor", ErrInvalid)
	}

	dialect := r.db.Dialect()
	tx, err := r.db.BeginReadTx(ctx)
	if err != nil {
		return nil, false, fmt.Errorf("begin record listing: %w", err)
	}
	defer tx.Rollback()

	var present int
	err = tx.QueryRowContext(ctx, `SELECT 1 FROM collections WHERE project_id = ? AND id = ?`,
		idParam(dialect, scope.ProjectID()), idParam(dialect, collectionID)).Scan(&present)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, false, ErrNotFound
	}
	if err != nil {
		return nil, false, fmt.Errorf("read collection for record listing: %w", err)
	}

	query := `SELECT ` + recordColumns + ` FROM records WHERE project_id = ? AND collection_id = ?`
	args := []any{scope.ProjectID(), collectionID}
	if afterID != "" {
		query += cursorPredicate(dialect, afterID)
		args = append(args, timestampParam(dialect, afterCreatedAt), afterID)
	} else if dialect == dbx.SQLite {
		query += cursorPredicate(dialect, afterID)
		args = append(args, "", "")
	}
	rows, err := tx.QueryContext(ctx, query+" ORDER BY created_at, id LIMIT ?", append(args, limit+1)...)
	if err != nil {
		return nil, false, fmt.Errorf("list record candidates: %w", err)
	}
	defer rows.Close()

	records := make([]Record, 0, limit)
	for rows.Next() {
		if len(records) == limit {
			return records, true, nil
		}
		record, err := scanRecord(rows)
		if err != nil {
			return nil, false, err
		}
		records = append(records, record)
	}
	if err := rows.Err(); err != nil {
		return nil, false, fmt.Errorf("read record candidates: %w", err)
	}
	return records, false, nil
}

func (r *sqlRepository) UpdateRecord(ctx context.Context, scope identity.ProjectScope, collectionID, recordID string, expectedVersion int64, data map[string]json.RawMessage) (Record, error) {
	if expectedVersion < 1 {
		return Record{}, fmt.Errorf("%w: expected record version must be positive", ErrInvalid)
	}
	collection, err := r.GetCollection(ctx, scope, collectionID)
	if err != nil {
		return Record{}, err
	}
	normalized, encoded, err := prepareRecordData(collection.Schema, data)
	if err != nil {
		return Record{}, err
	}

	tx, err := r.db.BeginWriteTx(ctx)
	if err != nil {
		return Record{}, fmt.Errorf("begin record update: %w", err)
	}
	defer tx.Rollback()

	dialect := tx.Dialect()
	latest := "max"
	if dialect == dbx.Postgres {
		latest = "greatest"
	}
	row := tx.QueryRowContext(ctx, `UPDATE records
		SET data_json = ?, updated_at = `+latest+`(updated_at, ?), version = version + 1
		WHERE project_id = ? AND collection_id = ? AND id = ? AND version = ?
			AND version < 9223372036854775807 AND EXISTS (
				SELECT 1 FROM collections AS c
				WHERE c.project_id = records.project_id AND c.id = records.collection_id AND c.schema_version = ?
			)
		RETURNING `+recordColumns, string(encoded), timestampParam(dialect, time.Now()), scope.ProjectID(), collectionID, idParam(dialect, recordID), expectedVersion, collection.SchemaVersion)
	record, err := scanRecord(row)
	if errors.Is(err, sql.ErrNoRows) {
		return Record{}, missingRecordMutation(ctx, tx, scope, collectionID, recordID)
	}
	if err != nil {
		return Record{}, err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM record_references WHERE project_id = ? AND source_id = ?`, scope.ProjectID(), recordID); err != nil {
		return Record{}, fmt.Errorf("replace record references: %w", err)
	}
	if err := insertRecordReferences(ctx, tx, record, collection.Schema, normalized); err != nil {
		return Record{}, err
	}
	if err := outbox.AppendRecordTx(ctx, tx, scope, collectionID, record.ID, outbox.EventRecordUpdated, record.Version); err != nil {
		return Record{}, fmt.Errorf("append record update event: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return Record{}, fmt.Errorf("commit record update: %w", err)
	}
	return record, nil
}

func (r *sqlRepository) DeleteRecord(ctx context.Context, scope identity.ProjectScope, collectionID, recordID string, expectedVersion int64) error {
	return r.deleteRecord(ctx, scope, collectionID, recordID, expectedVersion, nil)
}

func (r *sqlRepository) DeleteRecordWithSnapshot(ctx context.Context, scope identity.ProjectScope, collectionID, recordID string, expectedVersion int64, snapshot map[string]json.RawMessage) error {
	return r.deleteRecord(ctx, scope, collectionID, recordID, expectedVersion, snapshot)
}

func (r *sqlRepository) deleteRecord(ctx context.Context, scope identity.ProjectScope, collectionID, recordID string, expectedVersion int64, snapshot map[string]json.RawMessage) error {
	if err := r.checkScope(scope); err != nil {
		return err
	}
	if expectedVersion < 1 {
		return fmt.Errorf("%w: expected record version must be positive", ErrInvalid)
	}
	tx, err := r.db.BeginWriteTx(ctx)
	if err != nil {
		return fmt.Errorf("begin record deletion: %w", err)
	}
	defer tx.Rollback()
	dialect := tx.Dialect()
	_, err = scanRecord(tx.QueryRowContext(ctx, `SELECT `+recordColumns+` FROM records WHERE project_id=? AND collection_id=? AND id=? AND version=?`,
		idParam(dialect, scope.ProjectID()), idParam(dialect, collectionID), idParam(dialect, recordID), expectedVersion))
	if errors.Is(err, sql.ErrNoRows) {
		return missingRecordMutation(ctx, tx, scope, collectionID, recordID)
	}
	if err != nil {
		return fmt.Errorf("read record for deletion authorization tombstone: %w", err)
	}
	dataToStore := map[string]json.RawMessage{}
	if snapshot != nil {
		dataToStore = snapshot
	}
	deletedData, err := json.Marshal(dataToStore)
	if err != nil {
		return fmt.Errorf("encode deleted record authorization data: %w", err)
	}

	result, err := tx.ExecContext(ctx, `DELETE FROM records
		WHERE project_id = ? AND collection_id = ? AND id = ? AND version = ?`, scope.ProjectID(), collectionID, recordID, expectedVersion)
	if isForeignKeyViolation(err) {
		return fmt.Errorf("%w: record is still referenced", ErrConflict)
	}
	if err != nil {
		return fmt.Errorf("delete record: %w", err)
	}
	deleted, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf("read record deletion result: %w", err)
	}
	if deleted == 0 {
		return missingRecordMutation(ctx, tx, scope, collectionID, recordID)
	}
	query := `INSERT OR REPLACE INTO record_tombstones (project_id, collection_id, record_id, record_version, data_json, deleted_at)
		VALUES (?, ?, ?, ?, ?, ?)`
	if dialect == dbx.Postgres {
		query = `INSERT INTO record_tombstones (project_id, collection_id, record_id, record_version, data_json, deleted_at)
			VALUES (?, ?, ?, ?, ?, ?)
			ON CONFLICT (project_id, collection_id, record_id) DO UPDATE SET
				record_version = excluded.record_version, data_json = excluded.data_json, deleted_at = excluded.deleted_at`
	}
	if _, err := tx.ExecContext(ctx, query, scope.ProjectID(), collectionID, recordID, expectedVersion, string(deletedData), timestampParam(dialect, time.Now())); err != nil {
		return fmt.Errorf("store deleted record authorization snapshot: %w", err)
	}
	if err := outbox.AppendRecordTx(ctx, tx, scope, collectionID, recordID, outbox.EventRecordDeleted, expectedVersion); err != nil {
		return fmt.Errorf("append record deletion event: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit record deletion: %w", err)
	}
	return nil
}

func (r *sqlRepository) GetDeletedRecord(ctx context.Context, scope identity.ProjectScope, collectionID, recordID string) (Record, error) {
	if err := r.checkScope(scope); err != nil {
		return Record{}, err
	}
	dialect := r.db.Dialect()
	var raw []byte
	deletedAt := dbx.Timestamp{Layout: sqliteTimestampLayout}
	record := Record{ProjectID: scope.ProjectID(), CollectionID: collectionID, ID: recordID}
	if err := r.db.QueryRowContext(ctx, `SELECT data_json,record_version,deleted_at FROM record_tombstones WHERE project_id=? AND collection_id=? AND record_id=?`,
		idParam(dialect, scope.ProjectID()), idParam(dialect, collectionID), idParam(dialect, recordID)).Scan(&raw, &record.Version, &deletedAt); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return Record{}, ErrNotFound
		}
		return Record{}, fmt.Errorf("read deleted record authorization snapshot: %w", err)
	}
	if err := json.Unmarshal(raw, &record.Data); err != nil {
		return Record{}, fmt.Errorf("decode deleted record authorization snapshot: %w", err)
	}
	if record.Data == nil {
		return Record{}, fmt.Errorf("invalid deleted record authorization snapshot")
	}
	updatedAt, err := time.Parse(sqliteTimestampLayout, deletedAt.String)
	if err != nil {
		return Record{}, fmt.Errorf("decode deleted record timestamp: %w", err)
	}
	record.UpdatedAt = updatedAt
	return record, nil
}

func insertRecordReferences(ctx context.Context, tx *dbx.Tx, record Record, schema CollectionSchema, normalized map[string]json.RawMessage) error {
	for name, raw := range normalized {
		field := schema.Fields[name]
		if field.Type != FieldTypeReference || bytes.Equal(raw, []byte("null")) {
			continue
		}
		var targetID string
		if err := json.Unmarshal(raw, &targetID); err != nil {
			return fmt.Errorf("decode normalized reference: %w", err)
		}
		_, err := tx.ExecContext(ctx, `INSERT INTO record_references (project_id, source_id, field_name, target_collection_id, target_id)
			VALUES (?, ?, ?, ?, ?)`, record.ProjectID, record.ID, name, field.ReferenceCollection, targetID)
		if isForeignKeyViolation(err) {
			return fmt.Errorf("%w: field %q does not reference a record in the target collection", ErrInvalid, name)
		}
		if err != nil {
			return fmt.Errorf("insert record reference: %w", err)
		}
	}
	return nil
}

func missingRecordMutation(ctx context.Context, tx *dbx.Tx, scope identity.ProjectScope, collectionID, recordID string) error {
	dialect := tx.Dialect()
	return mutationMiss(tx.QueryRowContext(ctx, `SELECT 1 FROM records
		WHERE project_id = ? AND collection_id = ? AND id = ?`, idParam(dialect, scope.ProjectID()), idParam(dialect, collectionID), idParam(dialect, recordID)))
}

func mutationMiss(row *dbx.Row) error {
	var present int
	err := row.Scan(&present)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return ErrNotFound
	case err != nil:
		return fmt.Errorf("read mutation target: %w", err)
	default:
		return ErrStaleVersion
	}
}

type rowScanner interface {
	Scan(...any) error
}

func scanCollection(row rowScanner) (Collection, error) {
	var collection Collection
	var raw []byte
	created := dbx.Timestamp{Layout: sqliteTimestampLayout}
	if err := row.Scan(&collection.ID, &collection.ProjectID, &collection.Name, &raw, &collection.SchemaVersion, &created); err != nil {
		return Collection{}, fmt.Errorf("read collection: %w", err)
	}
	schema, err := decodeCollectionSchema(raw)
	if err != nil {
		return Collection{}, fmt.Errorf("read stored collection schema: %w", err)
	}
	collection.Schema = schema
	collection.CreatedAt, err = time.Parse(sqliteTimestampLayout, created.String)
	if err != nil {
		return Collection{}, fmt.Errorf("read collection creation time: %w", err)
	}
	return collection, nil
}

func scanRecord(row rowScanner) (Record, error) {
	var record Record
	var raw []byte
	created := dbx.Timestamp{Layout: sqliteTimestampLayout}
	updated := dbx.Timestamp{Layout: sqliteTimestampLayout}
	if err := row.Scan(&record.ID, &record.ProjectID, &record.CollectionID, &raw, &record.Version, &created, &updated); err != nil {
		return Record{}, fmt.Errorf("read record: %w", err)
	}
	var err error
	record.Data, err = decodeObject(raw, maxSchemaFields)
	if err != nil {
		return Record{}, fmt.Errorf("read stored record data: %w", err)
	}
	record.CreatedAt, err = time.Parse(sqliteTimestampLayout, created.String)
	if err != nil {
		return Record{}, fmt.Errorf("read record creation time: %w", err)
	}
	record.UpdatedAt, err = time.Parse(sqliteTimestampLayout, updated.String)
	if err != nil {
		return Record{}, fmt.Errorf("read record update time: %w", err)
	}
	return record, nil
}

func (r *sqlRepository) checkScope(scope identity.ProjectScope) error {
	if !scope.Valid() {
		return fmt.Errorf("%w: a valid project scope is required", ErrInvalid)
	}
	if r == nil || r.db == nil {
		return errors.New("database repository is not initialized")
	}
	return nil
}

func checkListLimit(limit int) error {
	if limit < 1 || limit > MaxListLimit {
		return fmt.Errorf("%w: list limit must be between 1 and %d", ErrInvalid, MaxListLimit)
	}
	return nil
}

func sqliteTimestamp(value time.Time) string {
	return value.UTC().Format(sqliteTimestampLayout)
}

func timestampParam(dialect dbx.Dialect, value time.Time) any {
	if dialect == dbx.Postgres {
		return value.UTC()
	}
	return sqliteTimestamp(value)
}

func idParam(dialect dbx.Dialect, id string) any {
	if dialect == dbx.Postgres && !canonicalUUID(id) {
		return nil
	}
	return id
}

func cursorPredicate(dialect dbx.Dialect, id string) string {
	if dialect == dbx.Postgres && !canonicalUUID(id) {
		return ` AND (created_at, CAST(id AS text) COLLATE "C") > (?, ?)`
	}
	return " AND (created_at, id) > (?, ?)"
}

func isForeignKeyViolation(err error) bool {
	var postgresError *pgconn.PgError
	if errors.As(err, &postgresError) {
		return postgresError.Code == "23503"
	}
	var sqliteError *sqlitedriver.Error
	return errors.As(err, &sqliteError) && sqliteError.Code() == sqlite3.SQLITE_CONSTRAINT_FOREIGNKEY
}
