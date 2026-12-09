package storage

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/k18labs/nucleus/internal/identity"
	sqlitedriver "modernc.org/sqlite"
	sqlite3 "modernc.org/sqlite/lib"
)

const (
	timestampLayout = "2006-01-02T15:04:05.000000000Z"
	bucketColumns   = "project_id, id, name, quota_bytes, policy_version, created_at"
	objectColumns   = "project_id, bucket_id, id, object_key, blob_id, size, digest, content_type, status, version, created_at"
	uploadColumns   = "project_id, bucket_id, id, expected_size, expires_at, state, created_at"
	activeUpload    = "state = 'reserved' AND expires_at > ?"
)

type sqliteRepository struct {
	db     *sql.DB
	limits Limits
	now    func() time.Time
}

func NewSQLiteRepository(db *sql.DB, limits Limits) Repository {
	return &sqliteRepository{db: db, limits: limits, now: time.Now}
}

func (r *sqliteRepository) CreateBucket(ctx context.Context, scope identity.ProjectScope, name string, now time.Time) (Bucket, error) {
	if err := r.checkScope(scope); err != nil {
		return Bucket{}, err
	}
	if !validText(name, 400) || name == "" || name != strings.TrimSpace(name) || utf8.RuneCountInString(name) > 100 {
		return Bucket{}, fmt.Errorf("%w: bucket name must contain 1–100 trimmed Unicode characters", ErrInvalid)
	}
	if now.IsZero() || r.limits.BucketQuotaBytes <= 0 {
		return Bucket{}, fmt.Errorf("%w: bucket timestamp and positive quota required", ErrInvalid)
	}
	id, err := uuid.NewRandom()
	if err != nil {
		return Bucket{}, fmt.Errorf("generate bucket ID: %w", err)
	}
	bucket, err := scanBucket(r.db.QueryRowContext(ctx, `INSERT INTO buckets
		(project_id, id, name, quota_bytes, policy_version, created_at) VALUES (?, ?, ?, ?, 1, ?)
		ON CONFLICT(project_id, name) DO NOTHING RETURNING `+bucketColumns,
		scope.ProjectID(), id.String(), name, r.limits.BucketQuotaBytes, timestamp(now)))
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return Bucket{}, fmt.Errorf("%w: bucket name already exists", ErrConflict)
	case sqliteErrorCode(err) == sqlite3.SQLITE_CONSTRAINT_FOREIGNKEY:
		return Bucket{}, ErrNotFound
	case err != nil:
		return Bucket{}, fmt.Errorf("create bucket: %w", err)
	}
	return bucket, nil
}

func (r *sqliteRepository) GetBucket(ctx context.Context, scope identity.ProjectScope, bucketID string) (Bucket, error) {
	if err := r.checkScope(scope); err != nil {
		return Bucket{}, err
	}
	bucket, err := scanBucket(r.db.QueryRowContext(ctx, `SELECT `+bucketColumns+` FROM buckets WHERE project_id = ? AND id = ?`,
		scope.ProjectID(), bucketID))
	return bucket, lookupError("get bucket", err)
}

func (r *sqliteRepository) ListBuckets(ctx context.Context, scope identity.ProjectScope, afterID string, limit int) ([]Bucket, error) {
	if err := r.checkScope(scope); err != nil {
		return nil, err
	}
	if err := checkListLimit(limit); err != nil {
		return nil, err
	}
	buckets, err := queryAll(ctx, r.db, scanBucket,
		`SELECT `+bucketColumns+` FROM buckets WHERE project_id = ? AND id > ? ORDER BY id LIMIT ?`, scope.ProjectID(), afterID, limit)
	if err != nil {
		return nil, fmt.Errorf("list buckets: %w", err)
	}
	return buckets, nil
}

func (r *sqliteRepository) GetObject(ctx context.Context, scope identity.ProjectScope, bucketID, objectID string) (Object, error) {
	if err := r.checkScope(scope); err != nil {
		return Object{}, err
	}
	object, err := scanObject(r.db.QueryRowContext(ctx, `SELECT `+objectColumns+` FROM objects
		WHERE project_id = ? AND bucket_id = ? AND id = ? AND status = 'ready'`, scope.ProjectID(), bucketID, objectID))
	return object, lookupError("get object", err)
}

func (r *sqliteRepository) ListObjects(ctx context.Context, scope identity.ProjectScope, bucketID, afterID string, limit int) ([]Object, error) {
	if err := checkListLimit(limit); err != nil {
		return nil, err
	}
	if _, err := r.GetBucket(ctx, scope, bucketID); err != nil {
		return nil, err
	}
	objects, err := queryAll(ctx, r.db, scanObject, `SELECT `+objectColumns+` FROM objects
		WHERE project_id = ? AND bucket_id = ? AND id > ? AND status = 'ready' ORDER BY id LIMIT ?`,
		scope.ProjectID(), bucketID, afterID, limit)
	if err != nil {
		return nil, fmt.Errorf("list objects: %w", err)
	}
	return objects, nil
}

func (r *sqliteRepository) DeleteObject(ctx context.Context, scope identity.ProjectScope, bucketID, objectID string) (Object, error) {
	if err := r.checkScope(scope); err != nil {
		return Object{}, err
	}
	object, err := scanObject(r.db.QueryRowContext(ctx, `DELETE FROM objects
		WHERE project_id = ? AND bucket_id = ? AND id = ? AND status = 'ready'
		RETURNING `+objectColumns, scope.ProjectID(), bucketID, objectID))
	return object, lookupError("delete object", err)
}

func (r *sqliteRepository) ReserveUpload(ctx context.Context, scope identity.ProjectScope, bucketID string, expectedSize int64) (Upload, error) {
	if err := r.checkScope(scope); err != nil {
		return Upload{}, err
	}
	limits := r.limits
	if expectedSize < 0 ||
		limits.MaxObjectBytes <= 0 || limits.BucketQuotaBytes <= 0 || limits.ProjectQuotaBytes <= 0 ||
		limits.MaxConcurrentUploads <= 0 || limits.ReservationTTL <= 0 {
		return Upload{}, fmt.Errorf("%w: invalid reservation size or limits", ErrInvalid)
	}
	id, err := uuid.NewRandom()
	if err != nil {
		return Upload{}, fmt.Errorf("generate upload ID: %w", err)
	}
	tx, now, err := r.beginUploadWrite(ctx)
	if err != nil {
		return Upload{}, fmt.Errorf("begin upload reservation: %w", err)
	}
	defer tx.Rollback()

	// Persist expired states before reassigning capacity.
	if _, err := tx.ExecContext(ctx, `UPDATE uploads SET state = 'expired'
		WHERE project_id = ? AND state = 'reserved' AND expires_at <= ?`, scope.ProjectID(), timestamp(now)); err != nil {
		return Upload{}, fmt.Errorf("expire upload reservations: %w", err)
	}
	// Include the candidate in all quota measurements. Rollback removes it
	// if admitting it would exceed a limit.
	upload, err := scanUpload(tx.QueryRowContext(ctx, `INSERT INTO uploads
		(project_id, bucket_id, id, expected_size, expires_at, state, created_at)
		VALUES (?, ?, ?, ?, ?, 'reserved', ?) RETURNING `+uploadColumns,
		scope.ProjectID(), bucketID, id.String(), expectedSize, timestamp(now.Add(limits.ReservationTTL)), timestamp(now)), now)
	if sqliteErrorCode(err) == sqlite3.SQLITE_CONSTRAINT_FOREIGNKEY {
		return Upload{}, ErrNotFound
	}
	if err != nil {
		return Upload{}, fmt.Errorf("insert upload reservation: %w", err)
	}
	if expectedSize > limits.MaxObjectBytes {
		return Upload{}, ErrObjectTooLarge
	}
	if err := checkQuota(ctx, tx, limits, upload); err != nil {
		return Upload{}, err
	}
	if err := tx.Commit(); err != nil {
		return Upload{}, fmt.Errorf("commit upload reservation: %w", err)
	}
	return upload, nil
}

func (r *sqliteRepository) beginUploadWrite(ctx context.Context) (*sql.Tx, time.Time, error) {
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, time.Time{}, err
	}
	// SQLite begins a deferred transaction. A write statement acquires its
	// writer lock even when no rows match. Read the clock after that wait.
	if _, err := tx.ExecContext(ctx, "UPDATE uploads SET state = state WHERE 0"); err != nil {
		_ = tx.Rollback()
		return nil, time.Time{}, err
	}
	return tx, r.now(), nil
}

func checkQuota(ctx context.Context, tx *sql.Tx, limits Limits, upload Upload) error {
	var count int
	var projectReserved, bucketReserved int64
	err := tx.QueryRowContext(ctx, `SELECT COUNT(*), COALESCE(SUM(expected_size), 0),
		COALESCE(SUM(CASE WHEN bucket_id = ? THEN expected_size ELSE 0 END), 0)
		FROM uploads WHERE project_id = ? AND `+activeUpload,
		upload.BucketID, upload.ProjectID, timestamp(upload.CreatedAt)).Scan(&count, &projectReserved, &bucketReserved)
	if err != nil {
		return fmt.Errorf("read reserved storage quota: %w", err)
	}
	if count > limits.MaxConcurrentUploads {
		return ErrConcurrentUploads
	}
	var bucketQuota, projectUsed, bucketUsed int64
	err = tx.QueryRowContext(ctx, `SELECT quota_bytes,
		(SELECT COALESCE(SUM(size), 0) FROM objects WHERE project_id = buckets.project_id AND status = 'ready'),
		(SELECT COALESCE(SUM(size), 0) FROM objects WHERE project_id = buckets.project_id AND bucket_id = buckets.id AND status = 'ready')
		FROM buckets WHERE project_id = ? AND id = ?`, upload.ProjectID, upload.BucketID).Scan(&bucketQuota, &projectUsed, &bucketUsed)
	if err != nil {
		return fmt.Errorf("read committed storage quota: %w", err)
	}
	if bucketReserved > min(bucketQuota, limits.BucketQuotaBytes)-bucketUsed {
		return ErrBucketQuota
	}
	if projectReserved > limits.ProjectQuotaBytes-projectUsed {
		return ErrProjectQuota
	}
	return nil
}

func (r *sqliteRepository) GetUpload(ctx context.Context, scope identity.ProjectScope, bucketID, uploadID string, now time.Time) (Upload, error) {
	if err := r.checkScope(scope); err != nil {
		return Upload{}, err
	}
	if now.IsZero() {
		return Upload{}, fmt.Errorf("%w: upload timestamp required", ErrInvalid)
	}
	return getUpload(ctx, r.db, scope.ProjectID(), bucketID, uploadID, now)
}

type rowQuerier interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

func getUpload(ctx context.Context, q rowQuerier, projectID, bucketID, uploadID string, now time.Time) (Upload, error) {
	upload, err := scanUpload(q.QueryRowContext(ctx, `SELECT `+uploadColumns+` FROM uploads
		WHERE project_id = ? AND bucket_id = ? AND id = ?`, projectID, bucketID, uploadID), now)
	return upload, lookupError("get upload", err)
}

func (r *sqliteRepository) CompleteUpload(ctx context.Context, scope identity.ProjectScope, bucketID, uploadID string, completion ObjectCompletion) (Object, error) {
	if err := r.checkScope(scope); err != nil {
		return Object{}, err
	}
	if completion.Size < 0 || completion.BlobID == "" || !validText(completion.BlobID, 100) ||
		!validText(completion.ObjectKey, 1024) || !validText(completion.ContentType, 255) {
		return Object{}, fmt.Errorf("%w: invalid completed blob metadata", ErrInvalid)
	}
	id, err := uuid.NewRandom()
	if err != nil {
		return Object{}, fmt.Errorf("generate object ID: %w", err)
	}
	tx, now, err := r.beginUploadWrite(ctx)
	if err != nil {
		return Object{}, fmt.Errorf("begin upload completion: %w", err)
	}
	defer tx.Rollback()

	var expectedSize int64
	err = tx.QueryRowContext(ctx, `UPDATE uploads SET state = 'completed'
		WHERE project_id = ? AND bucket_id = ? AND id = ? AND `+activeUpload+` RETURNING expected_size`,
		scope.ProjectID(), bucketID, uploadID, timestamp(now)).Scan(&expectedSize)
	if errors.Is(err, sql.ErrNoRows) {
		upload, err := getUpload(ctx, tx, scope.ProjectID(), bucketID, uploadID, now)
		if err != nil {
			return Object{}, err
		}
		if upload.State == UploadExpired {
			return Object{}, ErrUploadExpired
		}
		return Object{}, ErrConflict
	}
	if err != nil {
		return Object{}, fmt.Errorf("complete upload reservation: %w", err)
	}
	if completion.Size != expectedSize {
		return Object{}, ErrSizeMismatch
	}
	object, err := scanObject(tx.QueryRowContext(ctx, `INSERT INTO objects
		(project_id, bucket_id, id, object_key, blob_id, size, digest, content_type, status, version, created_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, 'ready', 1, ?) RETURNING `+objectColumns,
		scope.ProjectID(), bucketID, id.String(), completion.ObjectKey, completion.BlobID,
		completion.Size, completion.Digest[:], completion.ContentType, timestamp(now)))
	if sqliteErrorCode(err) == sqlite3.SQLITE_CONSTRAINT_UNIQUE {
		return Object{}, fmt.Errorf("%w: blob ID already exists", ErrConflict)
	}
	if err != nil {
		return Object{}, fmt.Errorf("insert object metadata: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return Object{}, fmt.Errorf("commit upload completion: %w", err)
	}
	return object, nil
}

func (r *sqliteRepository) ReleaseUpload(ctx context.Context, scope identity.ProjectScope, bucketID, uploadID string, now time.Time) (Upload, error) {
	if err := r.checkScope(scope); err != nil {
		return Upload{}, err
	}
	if now.IsZero() {
		return Upload{}, fmt.Errorf("%w: upload timestamp required", ErrInvalid)
	}
	upload, err := scanUpload(r.db.QueryRowContext(ctx, `UPDATE uploads
		SET state = CASE WHEN expires_at <= ? THEN 'expired' ELSE 'released' END
		WHERE project_id = ? AND bucket_id = ? AND id = ? AND state = 'reserved' RETURNING `+uploadColumns,
		timestamp(now), scope.ProjectID(), bucketID, uploadID), now)
	if errors.Is(err, sql.ErrNoRows) {
		upload, err = getUpload(ctx, r.db, scope.ProjectID(), bucketID, uploadID, now)
	}
	if err != nil {
		return Upload{}, lookupError("release upload", err)
	}
	if upload.State == UploadCompleted {
		return Upload{}, ErrConflict
	}
	return upload, nil
}

func (r *sqliteRepository) CountActiveUploads(ctx context.Context, scope identity.ProjectScope, now time.Time) (int, error) {
	if err := r.checkScope(scope); err != nil {
		return 0, err
	}
	if now.IsZero() {
		return 0, fmt.Errorf("%w: upload timestamp required", ErrInvalid)
	}
	var count int
	if err := r.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM uploads WHERE project_id = ? AND `+activeUpload,
		scope.ProjectID(), timestamp(now)).Scan(&count); err != nil {
		return 0, fmt.Errorf("count active uploads: %w", err)
	}
	return count, nil
}

func (r *sqliteRepository) checkScope(scope identity.ProjectScope) error {
	if r.db == nil || !scope.Valid() {
		return fmt.Errorf("%w: database and authenticated project scope required", ErrInvalid)
	}
	return nil
}

func checkListLimit(limit int) error {
	if limit <= 0 || limit > MaxListLimit {
		return fmt.Errorf("%w: list limit must be between 1 and %d", ErrInvalid, MaxListLimit)
	}
	return nil
}

func timestamp(t time.Time) string {
	return t.UTC().Format(timestampLayout)
}

func validText(value string, maxBytes int) bool {
	return len(value) <= maxBytes && utf8.ValidString(value) && strings.IndexByte(value, 0) < 0
}

func lookupError(action string, err error) error {
	if errors.Is(err, sql.ErrNoRows) {
		return ErrNotFound
	}
	if err != nil {
		return fmt.Errorf("%s: %w", action, err)
	}
	return nil
}

func sqliteErrorCode(err error) int {
	var sqliteErr *sqlitedriver.Error
	if errors.As(err, &sqliteErr) {
		return sqliteErr.Code()
	}
	return 0
}

type rowScanner interface {
	Scan(...any) error
}

func scanBucket(row rowScanner) (Bucket, error) {
	var bucket Bucket
	var created string
	if err := row.Scan(&bucket.ProjectID, &bucket.ID, &bucket.Name, &bucket.QuotaBytes, &bucket.PolicyVersion, &created); err != nil {
		return Bucket{}, err
	}
	var err error
	bucket.CreatedAt, err = time.Parse(timestampLayout, created)
	return bucket, err
}

func scanObject(row rowScanner) (Object, error) {
	var object Object
	var digest []byte
	var created string
	if err := row.Scan(&object.ProjectID, &object.BucketID, &object.ID, &object.ObjectKey, &object.BlobID,
		&object.Size, &digest, &object.ContentType, &object.Status, &object.Version, &created); err != nil {
		return Object{}, err
	}
	if len(digest) != len(object.Digest) {
		return Object{}, fmt.Errorf("invalid stored object digest")
	}
	copy(object.Digest[:], digest)
	var err error
	object.CreatedAt, err = time.Parse(timestampLayout, created)
	return object, err
}

func scanUpload(row rowScanner, now time.Time) (Upload, error) {
	var upload Upload
	var expires, created string
	if err := row.Scan(&upload.ProjectID, &upload.BucketID, &upload.ID, &upload.ExpectedSize, &expires, &upload.State, &created); err != nil {
		return Upload{}, err
	}
	var err error
	upload.ExpiresAt, err = time.Parse(timestampLayout, expires)
	if err != nil {
		return Upload{}, err
	}
	upload.CreatedAt, err = time.Parse(timestampLayout, created)
	if upload.State == UploadReserved && !now.Before(upload.ExpiresAt) {
		upload.State = UploadExpired
	}
	return upload, err
}

func queryAll[T any](ctx context.Context, db *sql.DB, scan func(rowScanner) (T, error), query string, args ...any) ([]T, error) {
	rows, err := db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	results := []T{}
	for rows.Next() {
		item, err := scan(rows)
		if err != nil {
			return nil, err
		}
		results = append(results, item)
	}
	return results, rows.Err()
}
