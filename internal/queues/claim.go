package queues

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/k18labs/nucleus/internal/persistence/dbx"
)

// Keep capacity checks identical in candidate selection and the fresh
// statement executed after the project cursor has been locked.
// Recovery releases capacity for expired leases in the same transaction that
// closes the attempt. Workers whose clocks differ cannot renew an old lease
// into a slot another worker has already reused.
const capacity = `(SELECT count(*) FROM jobs active WHERE active.project_id=j.project_id
 AND active.state='leased') < ?
 AND (SELECT count(*) FROM jobs active WHERE active.project_id=j.project_id AND active.queue_id=j.queue_id
 AND active.state='leased') < q.concurrency_limit`

func (r *repository) Claim(ctx context.Context, w WorkerScope, handlers []string, now time.Time, leaseFor time.Duration) (Lease, bool, error) {
	if !w.trusted {
		return Lease{}, false, ErrDenied
	}
	if !validTime(now) || leaseFor < time.Microsecond || !validTime(now.Add(leaseFor)) || len(handlers) > 128 {
		return Lease{}, false, ErrInvalid
	}
	if len(handlers) == 0 {
		return Lease{}, false, nil
	}
	args := []any{stamp(now)}
	for _, handler := range handlers {
		if !textID(handler, 128) {
			return Lease{}, false, ErrInvalid
		}
		args = append(args, handler)
	}
	args = append(args, r.projectLimit)
	slots := strings.TrimSuffix(strings.Repeat("?,", len(handlers)), ",")
	tx, err := r.beginWrite(ctx)
	if err != nil {
		return Lease{}, false, err
	}
	defer tx.Rollback()
	var project, id string
	var policyJSON []byte
	cursor := dbx.Timestamp{Layout: timeLayout}
	query := `SELECT j.project_id,j.id,c.last_claimed_at,q.retry_policy_json
 FROM queue_claim_cursors c JOIN jobs j ON j.project_id=c.project_id
 JOIN queues q ON q.project_id=j.project_id AND q.id=j.queue_id
 WHERE j.state='pending' AND j.available_at<=? AND j.attempts<j.max_attempts
 AND j.handler IN (` + slots + `) AND ` + capacity + ` ORDER BY c.last_claimed_at NULLS FIRST,c.project_id,j.available_at,j.id LIMIT 1` + claimLocks(tx.Dialect())
	err = tx.QueryRowContext(ctx, query, args...).Scan(&project, &id, &cursor, &policyJSON)
	if errors.Is(err, sql.ErrNoRows) {
		return Lease{}, false, nil
	}
	if err != nil {
		return Lease{}, false, databaseError(ctx, err)
	}
	var policy RetryPolicy
	if json.Unmarshal(policyJSON, &policy) != nil || !policyOK(policy) {
		return Lease{}, false, ErrPersistence
	}
	// Lock acquisition may have waited on the SQLite writer slot or the
	// PostgreSQL project cursor/job rows. Start the lease clock only after
	// those locks are held so the returned lease has its full duration.
	localStart := time.Now()
	leaseNow, err := r.leaseNow(ctx, tx)
	if err != nil {
		return Lease{}, false, err
	}
	if !validTime(leaseNow) || !validTime(leaseNow.Add(leaseFor)) {
		return Lease{}, false, ErrInvalid
	}
	when := stamp(leaseNow)
	until := leaseNow.Add(leaseFor).Truncate(time.Microsecond)
	token, err := uuid.NewRandom()
	if err != nil {
		return Lease{}, false, err
	}
	// At READ COMMITTED the candidate query may have started before a previous
	// claim committed. Count again under the held project cursor lock.
	j, err := scanJob(tx.QueryRowContext(ctx, `UPDATE jobs SET state='leased',lease_token=?,lease_until=?,attempts=attempts+1,updated_at=?
 WHERE project_id=? AND id=? AND state='pending' AND EXISTS (
 SELECT 1 FROM jobs j JOIN queues q ON q.project_id=j.project_id AND q.id=j.queue_id
 WHERE j.project_id=? AND j.id=? AND `+capacity+`) RETURNING `+jobColumns,
		token.String(), stamp(until), when, project, id, project, id, r.projectLimit))
	if errors.Is(err, sql.ErrNoRows) {
		return Lease{}, false, nil
	}
	if err != nil {
		return Lease{}, false, databaseError(ctx, err)
	}
	attempt, err := uuid.NewRandom()
	if err != nil {
		return Lease{}, false, err
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO job_attempts(project_id,id,job_id,attempt,started_at) VALUES(?,?,?,?,?)`, project, attempt.String(), id, j.Attempts, when); err != nil {
		return Lease{}, false, databaseError(ctx, err)
	}
	turn := when
	if cursor.Valid && cursor.String >= when {
		last, err := time.Parse(timeLayout, cursor.String)
		if err != nil {
			return Lease{}, false, ErrPersistence
		}
		turn = stamp(last.Add(time.Microsecond))
	}
	if _, err := tx.ExecContext(ctx, "UPDATE queue_claim_cursors SET last_claimed_at=? WHERE project_id=?", turn, project); err != nil {
		return Lease{}, false, databaseError(ctx, err)
	}
	if err := tx.Commit(); err != nil {
		return Lease{}, false, databaseError(ctx, err)
	}
	return Lease{Job: j, Token: token.String(), Until: until, localDeadline: localStart.Add(leaseFor - time.Microsecond), RetryPolicy: policy}, true, nil
}
