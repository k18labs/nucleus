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

func (r *repository) RenewLease(ctx context.Context, w WorkerScope, l Lease, now, until time.Time) (bool, error) {
	if err := checkLease(w, l, now); err != nil {
		return false, err
	}
	if !validTime(until) || stamp(until) <= stamp(now) {
		return false, ErrInvalid
	}
	// Keep a cancellation request's deadline bounded even if a worker repeatedly
	// checks it while waiting for the handler to return.
	args := append([]any{stamp(until), stamp(until), stamp(now)}, leaseArgs(l)...)
	var stop bool
	err := r.db.QueryRowContext(ctx, `UPDATE jobs SET lease_until=CASE
 WHEN cancel_requested_at IS NULL AND lease_until<? THEN ? ELSE lease_until END, updated_at=?
 WHERE `+ownedLease+" AND lease_until>? RETURNING cancel_requested_at IS NOT NULL", append(args, stamp(now))...).Scan(&stop)
	if errors.Is(err, sql.ErrNoRows) {
		return false, ErrConflict
	}
	return stop, databaseError(ctx, err)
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
	deadline := " AND lease_until>?"
	if change.kind == "expired" {
		deadline = " AND lease_until<=?"
	}
	predicate := ownedLease + deadline
	args := append(leaseArgs(l), stamp(now))
	var attempts, maximum int
	var cancel bool
	err = tx.QueryRowContext(ctx, "SELECT attempts,max_attempts,cancel_requested_at IS NOT NULL FROM jobs WHERE "+predicate+jobLock(tx.Dialect()), args...).Scan(&attempts, &maximum, &cancel)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrConflict
	}
	if err != nil {
		return databaseError(ctx, err)
	}

	outcome := change.kind
	var next State
	var available any
	switch {
	case cancel && (change.kind == "expired" || change.kind == "cancelled"):
		next = Cancelled
		outcome = "cancelled"
	case cancel || change.kind == "cancelled":
		return ErrConflict
	case change.kind == "succeeded":
		next = Succeeded
	case change.kind == "failed":
		next = Failed
	case attempts >= maximum:
		next = DeadLetter
		if change.kind == "retry" {
			outcome = "failed"
		}
	default:
		if change.retryAt == nil || !validTime(*change.retryAt) || stamp(*change.retryAt) < stamp(now) {
			return ErrInvalid
		}
		next = Pending
		available = stamp(*change.retryAt)
	}
	fields := []any{string(next), available, change.result, stamp(now)}
	res, err := tx.ExecContext(ctx, `UPDATE jobs SET state=?,available_at=COALESCE(?,available_at),result_json=?,updated_at=?,
 lease_token=NULL,lease_until=NULL,cancel_requested_at=NULL WHERE `+predicate, append(fields, args...)...)
	if err != nil {
		return databaseError(ctx, err)
	}
	n, err := res.RowsAffected()
	if err != nil || n != 1 {
		return ErrConflict
	}
	res, err = tx.ExecContext(ctx, `UPDATE job_attempts SET ended_at=?,outcome=?
 WHERE project_id=? AND job_id=? AND attempt=? AND ended_at IS NULL`, stamp(now), outcome, l.Job.ProjectID, l.Job.ID, attempts)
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
	rows, err := r.db.QueryContext(ctx, `SELECT `+jobColumns+`,lease_token,lease_until,
 (SELECT retry_policy_json FROM queues WHERE project_id=jobs.project_id AND id=jobs.queue_id)
 FROM jobs WHERE state='leased' AND lease_until<=? ORDER BY lease_until,project_id,id LIMIT ?`, stamp(now), n)
	if err != nil {
		return nil, databaseError(ctx, err)
	}
	defer rows.Close()
	out := make([]Lease, 0)
	for rows.Next() {
		var l Lease
		var policy []byte
		until := dbx.Timestamp{Layout: timeLayout}
		j, err := scanJob(rows, &l.Token, &until, &policy)
		if err != nil {
			return nil, databaseError(ctx, err)
		}
		l.Until, err = time.Parse(timeLayout, until.String)
		if err != nil || json.Unmarshal(policy, &l.RetryPolicy) != nil || !policyOK(l.RetryPolicy) {
			return nil, ErrPersistence
		}
		l.Job = j
		out = append(out, l)
	}
	return out, databaseError(ctx, rows.Err())
}
