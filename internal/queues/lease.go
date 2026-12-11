package queues

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"time"

	"github.com/k18labs/nucleus/internal/persistence/dbx"
)

func checkLease(w WorkerScope, l Lease, now time.Time) error {
	if !w.trusted {
		return ErrDenied
	}
	if !validTime(now) || !validID(l.Job.ProjectID) || !validID(l.Job.QueueID) || !validID(l.Job.ID) || !validID(l.Token) {
		return ErrInvalid
	}
	return nil
}

const ownedLease = "project_id=? AND queue_id=? AND id=? AND state='leased' AND lease_token=?"

func leaseArgs(l Lease) []any { return []any{l.Job.ProjectID, l.Job.QueueID, l.Job.ID, l.Token} }

type heldLease struct {
	attempts, maximum int
	cancelRequested   bool
	observed          time.Time
}

// The caller owns the transaction until it commits the mutation. Sample time
// only after acquiring the SQLite writer lock or the PostgreSQL job row lock.
func (r *repository) lockLease(ctx context.Context, tx *dbx.Tx, l Lease, expired bool) (heldLease, error) {
	var held heldLease
	until := dbx.Timestamp{Layout: timeLayout}
	err := tx.QueryRowContext(ctx, "SELECT attempts,max_attempts,cancel_requested_at IS NOT NULL,lease_until FROM jobs WHERE "+ownedLease+jobLock(tx.Dialect()), leaseArgs(l)...).Scan(&held.attempts, &held.maximum, &held.cancelRequested, &until)
	if errors.Is(err, sql.ErrNoRows) {
		return held, ErrConflict
	}
	if err != nil {
		return held, databaseError(ctx, err)
	}
	deadline, err := time.Parse(timeLayout, until.String)
	if err != nil {
		return held, ErrPersistence
	}
	held.observed, err = r.leaseNow(ctx, tx)
	if err != nil {
		return held, err
	}
	isExpired := !held.observed.Before(deadline)
	if isExpired != expired {
		return held, ErrConflict
	}
	return held, nil
}

func (r *repository) RenewLease(ctx context.Context, w WorkerScope, l Lease, now, until time.Time) (bool, error) {
	if err := checkLease(w, l, now); err != nil {
		return false, err
	}
	if !validTime(until) || stamp(until) <= stamp(now) {
		return false, ErrInvalid
	}
	// Keep a cancellation request's deadline bounded even if a worker repeatedly
	// checks it while waiting for the handler to return.
	tx, err := r.beginWrite(ctx)
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	held, err := r.lockLease(ctx, tx, l, false)
	if err != nil {
		return false, err
	}
	if held.cancelRequested {
		return true, nil
	}
	if tx.Dialect() == dbx.Postgres {
		until = held.observed.Add(until.Sub(now))
	}
	if !validTime(until) || !held.observed.Before(until.Truncate(time.Microsecond)) {
		return false, ErrInvalid
	}
	args := append([]any{stamp(until), stamp(until), stamp(held.observed)}, leaseArgs(l)...)
	if _, err := tx.ExecContext(ctx, `UPDATE jobs SET lease_until=CASE
 WHEN lease_until<? THEN ? ELSE lease_until END, updated_at=? WHERE `+ownedLease, args...); err != nil {
		return false, databaseError(ctx, err)
	}
	return false, databaseError(ctx, tx.Commit())
}

type resolution struct {
	kind    string
	result  any
	retryAt *time.Time
}

func (r *repository) Complete(ctx context.Context, w WorkerScope, l Lease, result json.RawMessage, now time.Time) error {
	if err := checkLease(w, l, now); err != nil {
		return err
	}
	var value any
	if result != nil {
		normalized, err := canonicalJSON(result)
		if err != nil {
			return err
		}
		value = string(normalized)
	}
	return r.finish(ctx, l, now, resolution{kind: "succeeded", result: value})
}

func (r *repository) Fail(ctx context.Context, w WorkerScope, l Lease, retryable bool, retryAt *time.Time, now time.Time) error {
	if err := checkLease(w, l, now); err != nil {
		return err
	}
	kind := "failed"
	if retryable {
		kind = "retry"
	}
	return r.finish(ctx, l, now, resolution{kind: kind, retryAt: retryAt})
}
func (r *repository) AcknowledgeCancellation(ctx context.Context, w WorkerScope, l Lease, now time.Time) error {
	if err := checkLease(w, l, now); err != nil {
		return err
	}
	return r.finish(ctx, l, now, resolution{kind: "cancelled"})
}

func (r *repository) RecoverExpired(ctx context.Context, w WorkerScope, l Lease, retryAt, now time.Time) error {
	if err := checkLease(w, l, now); err != nil {
		return err
	}
	return r.finish(ctx, l, now, resolution{kind: "expired", retryAt: &retryAt})
}

func (r *repository) finish(ctx context.Context, l Lease, now time.Time, change resolution) error {
	tx, err := r.beginWrite(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	held, err := r.lockLease(ctx, tx, l, change.kind == "expired")
	if err != nil {
		return err
	}

	outcome := change.kind
	var next State
	var available any
	switch {
	case held.cancelRequested && (change.kind == "expired" || change.kind == "cancelled"):
		next = Cancelled
		outcome = "cancelled"
	case held.cancelRequested || change.kind == "cancelled":
		return ErrConflict
	case change.kind == "succeeded":
		next = Succeeded
	case change.kind == "failed":
		next = Failed
	case held.attempts >= held.maximum:
		next = DeadLetter
		if change.kind == "retry" {
			outcome = "failed"
		}
	default:
		if change.retryAt == nil || !validTime(*change.retryAt) || stamp(*change.retryAt) < stamp(now) {
			return ErrInvalid
		}
		next = Pending
		available = max(stamp(*change.retryAt), stamp(held.observed))
	}
	fields := []any{string(next), available, change.result, stamp(held.observed)}
	res, err := tx.ExecContext(ctx, `UPDATE jobs SET state=?,available_at=COALESCE(?,available_at),result_json=?,updated_at=?,
 lease_token=NULL,lease_until=NULL,cancel_requested_at=NULL WHERE `+ownedLease, append(fields, leaseArgs(l)...)...)
	if err != nil {
		return databaseError(ctx, err)
	}
	n, err := res.RowsAffected()
	if err != nil || n != 1 {
		return ErrConflict
	}
	res, err = tx.ExecContext(ctx, `UPDATE job_attempts SET ended_at=?,outcome=?
 WHERE project_id=? AND job_id=? AND attempt=? AND ended_at IS NULL`, stamp(held.observed), outcome, l.Job.ProjectID, l.Job.ID, held.attempts)
	if err != nil {
		return databaseError(ctx, err)
	}
	n, err = res.RowsAffected()
	if err != nil || n != 1 {
		return ErrPersistence
	}
	return databaseError(ctx, tx.Commit())
}

func (r *repository) ListExpired(ctx context.Context, w WorkerScope, now time.Time, n int) ([]Lease, error) {
	if !w.trusted {
		return nil, ErrDenied
	}
	if !validTime(now) || n < 1 || n > pageLimit {
		return nil, ErrInvalid
	}
	cutoff := "?"
	args := []any{stamp(now), n}
	if r.db.Dialect() == dbx.Postgres {
		cutoff = "pg_catalog.statement_timestamp()"
		args = []any{n}
	}
	rows, err := r.db.QueryContext(ctx, `SELECT project_id,queue_id,id,attempts,cancel_requested_at IS NOT NULL,lease_token,lease_until,
 (SELECT retry_policy_json FROM queues WHERE project_id=jobs.project_id AND id=jobs.queue_id)
 FROM jobs WHERE state='leased' AND lease_until<=`+cutoff+` ORDER BY lease_until,project_id,id LIMIT ?`, args...)
	if err != nil {
		return nil, databaseError(ctx, err)
	}
	defer rows.Close()
	out := make([]Lease, 0)
	for rows.Next() {
		var l Lease
		var policy []byte
		until := dbx.Timestamp{Layout: timeLayout}
		err := rows.Scan(&l.Job.ProjectID, &l.Job.QueueID, &l.Job.ID, &l.Job.Attempts, &l.Job.CancelRequested, &l.Token, &until, &policy)
		if err != nil {
			return nil, databaseError(ctx, err)
		}
		l.Until, err = time.Parse(timeLayout, until.String)
		if err != nil || json.Unmarshal(policy, &l.RetryPolicy) != nil || !policyOK(l.RetryPolicy) {
			return nil, ErrPersistence
		}
		out = append(out, l)
	}
	return out, databaseError(ctx, rows.Err())
}
