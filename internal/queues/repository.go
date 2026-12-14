package queues

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/k18labs/nucleus/internal/audit"
	"github.com/k18labs/nucleus/internal/identity"
	"github.com/k18labs/nucleus/internal/persistence/dbx"
)

const (
	timeLayout = "2006-01-02T15:04:05.000000Z"
	pageLimit  = 256
	jobColumns = "project_id,queue_id,id,handler,payload_json,state,attempts,max_attempts,available_at,cancel_requested_at IS NOT NULL,result_json"
)

// PostgreSQL stores microseconds. Use exactly that precision and width on both
// engines so lease boundaries and SQLite timestamp ordering agree.
func stamp(t time.Time) string   { return t.UTC().Truncate(time.Microsecond).Format(timeLayout) }
func validTime(t time.Time) bool { return !t.IsZero() && t.UTC().Year() >= 1 && t.UTC().Year() <= 9999 }
func validID(s string) bool {
	u, e := uuid.Parse(s)
	return e == nil && u != uuid.Nil && u.String() == s
}
func textID(s string, max int) bool {
	return s != "" && strings.TrimSpace(s) == s && len(s) <= max && utf8.ValidString(s) && !strings.ContainsRune(s, 0)
}
func tenant(s identity.ProjectScope) error {
	if !s.Valid() {
		return ErrDenied
	}
	if !validID(s.ProjectID()) {
		return ErrNotFound
	}
	return nil
}

// Do not propagate database errors that may contain payloads or keys.
func databaseError(ctx context.Context, err error) error {
	if err == nil {
		return nil
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if errors.Is(err, sql.ErrNoRows) {
		return ErrNotFound
	}
	var pg *pgconn.PgError
	if errors.As(err, &pg) {
		switch pg.Code {
		case "23503":
			return ErrNotFound
		case "23505":
			return ErrConflict
		case "22P02", "22P05", "22003", "22021":
			return ErrInvalid
		}
	}
	return ErrPersistence
}

func canonicalJSON(input json.RawMessage) ([]byte, error) {
	if !utf8.Valid(input) || !json.Valid(input) {
		return nil, ErrInvalid
	}
	d := json.NewDecoder(bytes.NewReader(input))
	d.UseNumber()
	var v any
	if err := d.Decode(&v); err != nil {
		return nil, ErrInvalid
	}
	if !portableJSON(v, 0) {
		return nil, ErrInvalid
	}
	out, err := json.Marshal(v)
	if err != nil {
		return nil, ErrInvalid
	}
	return out, nil
}

// Validate the value we will store after decoding and normalizing its keys.
// Both engines accept this nesting depth, UTF-8 strings without U+0000 and
// numbers representable by PostgreSQL jsonb's numeric type.
func portableJSON(value any, depth int) bool {
	switch v := value.(type) {
	case string:
		return !strings.ContainsRune(v, 0)
	case json.Number:
		return portableNumber(string(v))
	case []any:
		if depth >= 64 {
			return false
		}
		for _, child := range v {
			if !portableJSON(child, depth+1) {
				return false
			}
		}
	case map[string]any:
		if depth >= 64 {
			return false
		}
		for k, child := range v {
			if strings.ContainsRune(k, 0) || !portableJSON(child, depth+1) {
				return false
			}
		}
	}
	return true
}

// Count digits around the adjusted decimal point without expanding the
// exponent or rounding through a floating-point representation.
func portableNumber(number string) bool {
	mantissa := strings.TrimPrefix(number, "-")
	var exponent int64
	if i := strings.IndexAny(mantissa, "eE"); i >= 0 {
		var err error
		exponent, err = strconv.ParseInt(mantissa[i+1:], 10, 32)
		if err != nil {
			return false
		}
		mantissa = mantissa[:i]
	}
	integer, fraction, _ := strings.Cut(mantissa, ".")
	left := int64(len(strings.TrimLeft(integer, "0")))
	if left == 0 {
		left = -int64(len(fraction) - len(strings.TrimLeft(fraction, "0")))
	}
	return left+exponent <= 131072 && int64(len(fraction))-exponent <= 16383
}

func policyOK(p RetryPolicy) bool {
	return p.MaxAttempts > 0 && p.MaxAttempts <= 2147483647 && p.InitialBackoff > 0 && p.MaxBackoff >= p.InitialBackoff
}

func (r *repository) RegisterQueue(ctx context.Context, s identity.ProjectScope, q Queue, now time.Time) (Queue, error) {
	if err := tenant(s); err != nil {
		return Queue{}, err
	}
	if q.ProjectID != "" && q.ProjectID != s.ProjectID() {
		return Queue{}, ErrDenied
	}
	if !validTime(now) || !textID(q.Name, 256) || !policyOK(q.RetryPolicy) || q.ConcurrencyLimit < 1 || q.ConcurrencyLimit > 2147483647 {
		return Queue{}, ErrInvalid
	}
	if q.ID != "" {
		return Queue{}, ErrInvalid
	}
	id, err := uuid.NewRandom()
	if err != nil {
		return Queue{}, err
	}
	q.ID = id.String()
	q.ProjectID = s.ProjectID()
	policy, err := json.Marshal(q.RetryPolicy)
	if err != nil {
		return Queue{}, ErrInvalid
	}
	tx, err := r.beginWrite(ctx)
	if err != nil {
		return Queue{}, err
	}
	defer tx.Rollback()
	var inserted string
	err = tx.QueryRowContext(ctx, `INSERT INTO queues(project_id,id,name,retry_policy_json,concurrency_limit)
 SELECT id,?,?,?,? FROM projects WHERE id=?
 ON CONFLICT(project_id,name) DO NOTHING RETURNING id`, q.ID, q.Name, string(policy), q.ConcurrencyLimit, q.ProjectID).Scan(&inserted)
	if errors.Is(err, sql.ErrNoRows) {
		var rawPolicy []byte
		var storedLimit int
		if err := tx.QueryRowContext(ctx, "SELECT id,retry_policy_json,concurrency_limit FROM queues WHERE project_id=? AND name=?", q.ProjectID, q.Name).Scan(&q.ID, &rawPolicy, &storedLimit); err != nil {
			return Queue{}, databaseError(ctx, err)
		}
		var storedPolicy RetryPolicy
		if json.Unmarshal(rawPolicy, &storedPolicy) != nil {
			return Queue{}, ErrPersistence
		}
		if q.RetryPolicy != storedPolicy || q.ConcurrencyLimit != storedLimit {
			return Queue{}, ErrConflict
		}
		return q, nil
	}
	if err != nil {
		return Queue{}, databaseError(ctx, err)
	}
	if _, err := tx.ExecContext(ctx, "INSERT INTO queue_claim_cursors(project_id) VALUES(?) ON CONFLICT(project_id) DO NOTHING", q.ProjectID); err != nil {
		return Queue{}, databaseError(ctx, err)
	}
	if err := auditMutation(ctx, tx, s, "queue.register", "queue", q.ID); err != nil {
		return Queue{}, err
	}
	if err := tx.Commit(); err != nil {
		return Queue{}, databaseError(ctx, err)
	}
	return q, nil
}

type scanner interface{ Scan(...any) error }

func scanJob(row scanner, extra ...any) (Job, error) {
	var j Job
	date := dbx.Timestamp{Layout: timeLayout}
	var payload []byte
	var result []byte
	dest := []any{&j.ProjectID, &j.QueueID, &j.ID, &j.Handler, &payload, &j.State, &j.Attempts, &j.MaxAttempts, &date, &j.CancelRequested, &result}
	if err := row.Scan(append(dest, extra...)...); err != nil {
		return Job{}, err
	}
	when, err := time.Parse(timeLayout, date.String)
	if err != nil {
		return Job{}, err
	}
	j.Payload = payload
	j.Result = result
	j.AvailableAt = when
	return j, nil
}

func (r *repository) Enqueue(ctx context.Context, s identity.ProjectScope, req EnqueueRequest, now time.Time, meta audit.Metadata) (Job, error) {
	if err := tenant(s); err != nil {
		return Job{}, err
	}
	if !validID(req.QueueID) {
		return Job{}, ErrNotFound
	}
	if !validTime(now) || !textID(req.Handler, 128) || (req.IdempotencyKey != "" && !textID(req.IdempotencyKey, 256)) {
		return Job{}, ErrInvalid
	}
	payload, err := canonicalJSON(req.Payload)
	if err != nil {
		return Job{}, err
	}
	var principal, key any
	var hash []byte
	if req.IdempotencyKey != "" {
		principal = string(s.Principal().Type()) + "/" + s.Principal().ID()
		key = req.IdempotencyKey
		h := sha256.New()
		h.Write([]byte(req.Handler))
		h.Write([]byte{0})
		h.Write(payload)
		hash = h.Sum(nil)
	}
	id, err := uuid.NewRandom()
	if err != nil {
		return Job{}, err
	}
	tx, err := r.beginWrite(ctx)
	if err != nil {
		return Job{}, err
	}
	defer tx.Rollback()
	var rawPolicy []byte
	if err := tx.QueryRowContext(ctx, "SELECT retry_policy_json FROM queues WHERE project_id=? AND id=?", s.ProjectID(), req.QueueID).Scan(&rawPolicy); err != nil {
		return Job{}, databaseError(ctx, err)
	}
	var p RetryPolicy
	if json.Unmarshal(rawPolicy, &p) != nil || !policyOK(p) {
		return Job{}, ErrPersistence
	}
	when := stamp(now)
	j, err := scanJob(tx.QueryRowContext(ctx, `INSERT INTO jobs
 (project_id,id,queue_id,handler,payload_json,state,available_at,max_attempts,idempotency_principal,idempotency_key,request_hash,created_at,updated_at)
 VALUES (?,?,?,?,?,'pending',?,?,?,?,?,?,?)
 ON CONFLICT(project_id,queue_id,idempotency_principal,idempotency_key) DO NOTHING RETURNING `+jobColumns,
		s.ProjectID(), id.String(), req.QueueID, req.Handler, string(payload), when, p.MaxAttempts, principal, key, hash, when, when))
	if errors.Is(err, sql.ErrNoRows) && key != nil {
		var existingHash []byte
		j, err = scanJob(tx.QueryRowContext(ctx, "SELECT "+jobColumns+",request_hash FROM jobs WHERE project_id=? AND queue_id=? AND idempotency_principal=? AND idempotency_key=?", s.ProjectID(), req.QueueID, principal, key), &existingHash)
		if err == nil && !bytes.Equal(existingHash, hash) {
			return Job{}, ErrConflict
		}
		return j, databaseError(ctx, err)
	}
	if err != nil {
		return Job{}, databaseError(ctx, err)
	}
	return r.commitJob(ctx, tx, s, j, "job.enqueue", meta)
}

func (r *repository) GetJob(ctx context.Context, s identity.ProjectScope, queueID, id string) (Job, error) {
	if err := tenant(s); err != nil {
		return Job{}, err
	}
	if !validID(queueID) || !validID(id) {
		return Job{}, ErrNotFound
	}
	j, err := scanJob(r.db.QueryRowContext(ctx, "SELECT "+jobColumns+" FROM jobs WHERE project_id=? AND queue_id=? AND id=?", s.ProjectID(), queueID, id))
	return j, databaseError(ctx, err)
}

func (r *repository) CancelJob(ctx context.Context, s identity.ProjectScope, queueID, id string, now time.Time, meta audit.Metadata) (Job, error) {
	if err := tenant(s); err != nil {
		return Job{}, err
	}
	if !validID(queueID) || !validID(id) {
		return Job{}, ErrNotFound
	}
	if !validTime(now) {
		return Job{}, ErrInvalid
	}
	tx, err := r.beginWrite(ctx)
	if err != nil {
		return Job{}, err
	}
	defer tx.Rollback()
	when := stamp(now)
	j, err := scanJob(tx.QueryRowContext(ctx, `UPDATE jobs SET
 cancel_requested_at=CASE WHEN state='leased' THEN COALESCE(cancel_requested_at,?) END,
 state=CASE WHEN state='pending' THEN 'cancelled' ELSE state END,updated_at=?
 WHERE project_id=? AND queue_id=? AND id=? AND state IN ('leased','pending') AND cancel_requested_at IS NULL RETURNING `+jobColumns, when, when, s.ProjectID(), queueID, id))
	if errors.Is(err, sql.ErrNoRows) {
		existing, err := scanJob(tx.QueryRowContext(ctx, "SELECT "+jobColumns+" FROM jobs WHERE project_id=? AND queue_id=? AND id=?", s.ProjectID(), queueID, id))
		if err != nil {
			return Job{}, databaseError(ctx, err)
		}
		if existing.State == Cancelled || existing.CancelRequested {
			return existing, nil
		}
		return Job{}, ErrConflict
	}
	if err != nil {
		return Job{}, databaseError(ctx, err)
	}
	return r.commitJob(ctx, tx, s, j, "job.cancel", meta)
}

func (r *repository) commitJob(ctx context.Context, tx *dbx.Tx, s identity.ProjectScope, j Job, action string, meta audit.Metadata) (Job, error) {
	if meta.Action != action || meta.TargetType != "job" || meta.Outcome != "success" {
		return Job{}, ErrInvalid
	}
	meta.TargetID = j.ID
	_, err := audit.NewRepository(r.db).AppendProjectTx(ctx, tx, s, meta)
	if err != nil {
		return Job{}, databaseError(ctx, err)
	}
	if err := tx.Commit(); err != nil {
		return Job{}, databaseError(ctx, err)
	}
	return j, nil
}

func (r *repository) ListDeadLetters(ctx context.Context, s identity.ProjectScope, q, after string, n int) ([]Job, error) {
	if err := tenant(s); err != nil {
		return nil, err
	}
	if !validID(q) {
		return nil, ErrNotFound
	}
	if n < 1 || n > pageLimit || (after != "" && !validID(after)) {
		return nil, ErrInvalid
	}
	query := "SELECT " + jobColumns + " FROM jobs WHERE project_id=? AND queue_id=? AND state='dead_letter'"
	args := []any{s.ProjectID(), q}
	if after != "" {
		query += " AND id>?"
		args = append(args, after)
	}
	rows, err := r.db.QueryContext(ctx, query+" ORDER BY id LIMIT ?", append(args, n)...)
	if err != nil {
		return nil, databaseError(ctx, err)
	}
	defer rows.Close()
	jobs := make([]Job, 0)
	for rows.Next() {
		j, err := scanJob(rows)
		if err != nil {
			return nil, databaseError(ctx, err)
		}
		jobs = append(jobs, j)
	}
	return jobs, databaseError(ctx, rows.Err())
}

func auditMutation(ctx context.Context, tx *dbx.Tx, scope identity.ProjectScope, action, target, id string) error {
	meta, err := queueAuditMetadata(ctx, action)
	if err != nil {
		return err
	}
	meta.TargetType, meta.TargetID = target, id
	_, err = audit.NewRepository(nil).AppendProjectTx(ctx, tx, scope, meta)
	return databaseError(ctx, err)
}
