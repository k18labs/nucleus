package testdb

import (
	"errors"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/k18labs/nucleus/internal/persistence/dbx"
	sqlitedriver "modernc.org/sqlite"
	sqlite3 "modernc.org/sqlite/lib"
)

// CheckQueueConstraints runs the same migration contract on both engines.
// The supplied projects must exist and have no queues or jobs.
func CheckQueueConstraints(t *testing.T, db *dbx.DB, projectA, projectB string) {
	t.Helper()
	ctx := t.Context()
	const (
		queueID    = "20000000-0000-4000-8000-000000000001"
		otherQueue = "20000000-0000-4000-8000-000000000002"
		jobID      = "30000000-0000-4000-8000-000000000001"
		otherJob   = "30000000-0000-4000-8000-000000000002"
		schedule   = "40000000-0000-4000-8000-000000000001"
		token      = "50000000-0000-4000-8000-000000000001"
		attemptID  = "60000000-0000-4000-8000-000000000001"
	)
	const queue = `INSERT INTO queues(project_id, id, name, retry_policy_json, concurrency_limit) VALUES (?, ?, ?, '{}', ?)`
	const scheduled = `INSERT INTO schedules(project_id, id, queue_id, handler, payload_json, interval_ms, next_run, active)
		VALUES (?, ?, ?, 'trusted', '{}', 60000, '2026-12-10T00:00:00Z', TRUE)`
	const job = `INSERT INTO jobs(project_id, queue_id, id, handler, payload_json, state, available_at,
		max_attempts, idempotency_principal, idempotency_key, request_hash, schedule_id, occurrence_id, created_at, updated_at)
		VALUES (?, ?, ?, 'trusted', '{}', ?, '2026-12-10T00:00:00Z', 3, 'service/test', ?, ?, ?, ?,
			'2026-12-10T00:00:00Z', '2026-12-10T00:00:00Z')`
	const attempt = `INSERT INTO job_attempts(project_id, job_id, id, attempt, started_at)
		VALUES (?, ?, ?, 1, '2026-12-10T00:00:00Z')`
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := db.ExecContext(ctx, query, args...); err != nil {
			t.Fatal(err)
		}
	}
	type constraint struct {
		pg     string
		sqlite int
	}
	check := constraint{"23514", sqlite3.SQLITE_CONSTRAINT_CHECK}
	fk := constraint{"23503", sqlite3.SQLITE_CONSTRAINT_FOREIGNKEY}
	unique := constraint{"23505", sqlite3.SQLITE_CONSTRAINT_UNIQUE}
	reject := func(label string, code constraint, query string, args ...any) {
		t.Helper()
		_, err := db.ExecContext(ctx, query, args...)
		if db.Dialect() == dbx.Postgres {
			var driverErr *pgconn.PgError
			if !errors.As(err, &driverErr) || driverErr.Code != code.pg {
				t.Errorf("%s: got %v, want PostgreSQL constraint code %s", label, err, code.pg)
			}
			return
		}
		var driverErr *sqlitedriver.Error
		if !errors.As(err, &driverErr) || driverErr.Code() != code.sqlite {
			t.Errorf("%s: got %v, want SQLite constraint code %d", label, err, code.sqlite)
		}
	}
	hash := make([]byte, 32)
	exec(queue, projectA, queueID, "primary", 2)
	exec(queue, projectA, otherQueue, "secondary", 1)
	exec(scheduled, projectA, schedule, queueID)
	exec(job, projectA, queueID, jobID, "pending", "key", hash, schedule, "first")
	exec("INSERT INTO queue_claim_cursors(project_id) VALUES (?)", projectA)

	reject("positive queue concurrency", check, queue, projectA, otherJob, "invalid", 0)
	reject("queue scope for schedule", fk, scheduled, projectB, schedule, queueID)
	reject("queue scope for job", fk, job, projectB, queueID, otherJob, "pending", "other", hash, nil, nil)
	reject("job scope for attempt", fk, attempt, projectB, jobID, attemptID)
	reject("schedule queue for job", fk, job, projectA, otherQueue, otherJob, "pending", "other", hash, schedule, "second")
	reject("invalid state", check, job, projectA, queueID, otherJob, "running", "other", hash, nil, nil)
	reject("missing token and expiry", check, job, projectA, queueID, otherJob, "leased", "other", hash, nil, nil)
	reject("pending job cannot hold a lease", check, "UPDATE jobs SET lease_token = ? WHERE project_id = ? AND id = ?", token, projectA, jobID)
	const requestCancel = `UPDATE jobs SET cancel_requested_at = '2026-12-10T00:00:30Z' WHERE project_id = ? AND id = ?`
	reject("pending job cannot retain a cancellation request", check, requestCancel, projectA, jobID)
	reject("attempts do not exceed maximum", check, "UPDATE jobs SET attempts = 4 WHERE project_id = ? AND id = ?", projectA, jobID)
	reject("idempotency key requires a hash", check, job, projectA, queueID, otherJob, "pending", "other", nil, nil, nil)
	reject("duplicate idempotency key", unique, job, projectA, queueID, otherJob, "pending", "key", hash, nil, nil)
	reject("duplicate occurrence", unique, job, projectA, queueID, otherJob, "pending", "other", hash, schedule, "first")

	exec(`UPDATE jobs SET state = 'leased', lease_token = ?, lease_until = '2026-12-10T00:01:00Z', attempts = 1
		WHERE project_id = ? AND id = ?`, token, projectA, jobID)
	exec(attempt, projectA, jobID, attemptID)
	reject("duplicate attempt number", unique, attempt, projectA, jobID, otherJob)
	reject("unfinished attempt cannot have an outcome", check, "UPDATE job_attempts SET outcome = 'succeeded' WHERE project_id = ? AND id = ?", projectA, attemptID)
	exec(requestCancel, projectA, jobID)
	var activeRequest bool
	if err := db.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM jobs WHERE project_id = ? AND id = ?
		AND state = 'leased' AND lease_token = ? AND lease_until = '2026-12-10T00:01:00Z'
		AND cancel_requested_at = '2026-12-10T00:00:30Z')`, projectA, jobID, token).Scan(&activeRequest); err != nil || !activeRequest {
		t.Fatalf("cancellation request and active lease coexist = %v, error = %v", activeRequest, err)
	}
	const leaveLease = `UPDATE jobs SET state = 'cancelled', lease_token = NULL, lease_until = NULL`
	reject("cancelled job cannot retain a cancellation request", check, leaveLease+" WHERE project_id = ? AND id = ?", projectA, jobID)
	exec(leaveLease+", cancel_requested_at = NULL WHERE project_id = ? AND id = ?", projectA, jobID)
	exec(queue, projectB, queueID, "primary", 1)
	reject("schedule scope for job", fk, job, projectB, queueID, otherJob, "pending", "key", hash, schedule, "first")
	exec(job, projectB, queueID, jobID, "pending", "key", hash, nil, nil)
}
