package queues

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"time"

	"github.com/google/uuid"
	"github.com/k18labs/nucleus/internal/identity"
	"github.com/k18labs/nucleus/internal/persistence/dbx"
)

type Scheduler struct {
	service *Service
	poll    time.Duration
	batch   int
}

func NewScheduler(service *Service, poll time.Duration, batch int) (*Scheduler, error) {
	if service == nil || service.repo == nil || service.registry == nil || service.clock == nil || service.limits.MaxPayloadBytes < 1 || service.limits.MaxPayloadBytes > 1<<20 {
		return nil, ErrInvalid
	}
	if poll < 10*time.Millisecond || poll > 30*time.Second || batch < 1 || batch > 1000 {
		return nil, ErrInvalid
	}
	return &Scheduler{service: service, poll: poll, batch: batch}, nil
}

// Run uses the startup cutoff shared by the continuous group of live schedulers.
// Runtime registries are assembled before startup. An empty runtime stays idle.
func (s *Scheduler) Run(ctx context.Context) error {
	return s.RunReady(ctx, nil)
}

// RunReady calls ready once, after the scheduler owns its epoch and its first
// bounded poll succeeds. A PostgreSQL standby keeps waiting for leadership.
func (s *Scheduler) RunReady(ctx context.Context, ready func() error) error {
	if ctx == nil {
		return ErrInvalid
	}
	if len(s.service.registry.names()) == 0 {
		return nil
	}
	start := s.service.clock().UTC().Truncate(time.Microsecond)
	if !validTime(start) {
		return ErrInvalid
	}
	err := s.service.repo.runScheduler(ctx, newWorkerScope(), s.poll, start, func(w scheduleWriter, cutoff time.Time) error {
		for ctx.Err() == nil {
			if err := s.tick(ctx, w, cutoff, s.service.clock()); err != nil {
				return err
			}
			if ready != nil {
				if err := ready(); err != nil {
					return err
				}
				ready = nil
			}
			if !waitForSchedulePoll(ctx, s.poll) {
				break
			}
		}
		return nil
	})
	if ctx.Err() != nil {
		return nil
	}
	return err
}

func waitForSchedulePoll(ctx context.Context, d time.Duration) bool {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}

type scheduleWriter struct{ db transactionSource }

const (
	// These two-int lock classes are distinct from the storage and migration locks.
	schedulerLeaderClass int32 = 0x6e736368
	schedulerMemberClass int32 = 0x6e736370
)

// Joining and leading are separate. Every PostgreSQL participant holds a
// shared membership lock for its lifetime, including while waiting to lead.
func (r *repository) runScheduler(ctx context.Context, scope WorkerScope, poll time.Duration, start time.Time, run func(scheduleWriter, time.Time) error) error {
	if !scope.trusted {
		return ErrDenied
	}
	if r.db.Dialect() == dbx.SQLite {
		// Standalone serve owns the database for its lifetime.
		result, err := r.db.ExecContext(ctx, "UPDATE queue_scheduler_epoch SET startup_cutoff=? WHERE slot=1", stamp(start))
		if err != nil {
			return databaseError(ctx, err)
		}
		if changed, err := result.RowsAffected(); err != nil || changed != 1 {
			return ErrPersistence
		}
		return run(scheduleWriter{r.db}, start)
	}
	err := r.db.WithDedicatedSession(ctx, func(session *dbx.Session) error {
		namespace, cutoff, err := joinSchedulerEpoch(ctx, session, start)
		if err != nil {
			return err
		}
		for ctx.Err() == nil {
			var elected bool
			if err := session.QueryRowContext(ctx, "SELECT pg_catalog.pg_try_advisory_lock(?,?)", schedulerLeaderClass, namespace).Scan(&elected); err != nil {
				return err
			}
			if elected {
				return run(scheduleWriter{session}, cutoff)
			}
			if !waitForSchedulePoll(ctx, poll) {
				break
			}
		}
		return nil
	})
	return databaseError(ctx, err)
}

// The singleton row serializes joins. Cold startup obtains the exclusive
// transaction lock because no previous member remains. Acquiring a shared
// session lock before commit preserves membership when that exclusive lock
// is released. The last departing session implicitly ends the epoch.
func joinSchedulerEpoch(ctx context.Context, session *dbx.Session, start time.Time) (int32, time.Time, error) {
	tx, err := session.BeginWriteTx(ctx)
	if err != nil {
		return 0, time.Time{}, err
	}
	defer tx.Rollback()
	stored := dbx.Timestamp{Layout: timeLayout}
	var namespace int32
	err = tx.QueryRowContext(ctx, `SELECT e.startup_cutoff,n.oid::integer
 FROM queue_scheduler_epoch e JOIN pg_catalog.pg_namespace n ON n.nspname=pg_catalog.current_schema()
 WHERE e.slot=1 FOR UPDATE OF e`).Scan(&stored, &namespace)
	if err != nil {
		return 0, time.Time{}, err
	}
	var first bool
	if err := tx.QueryRowContext(ctx, "SELECT pg_catalog.pg_try_advisory_xact_lock(?,?)", schedulerMemberClass, namespace).Scan(&first); err != nil {
		return 0, time.Time{}, err
	}
	cutoff := start
	if first {
		if _, err := tx.ExecContext(ctx, "UPDATE queue_scheduler_epoch SET startup_cutoff=? WHERE slot=1", stamp(start)); err != nil {
			return 0, time.Time{}, err
		}
	} else {
		cutoff, err = time.Parse(timeLayout, stored.String)
		if err != nil {
			return 0, time.Time{}, ErrPersistence
		}
	}
	if _, err := tx.ExecContext(ctx, "SELECT pg_catalog.pg_advisory_lock_shared(?,?)", schedulerMemberClass, namespace); err != nil {
		return 0, time.Time{}, err
	}
	if err := tx.Commit(); err != nil {
		return 0, time.Time{}, err
	}
	return namespace, cutoff, nil
}

// tick holds each schedule lock for one transaction and visits at most batch
// schedules. Every processed next_run advances beyond this fixed poll time.
func (s *Scheduler) tick(ctx context.Context, w scheduleWriter, start, now time.Time) error {
	if !validTime(now) || !validTime(start) {
		return ErrInvalid
	}
	for range s.batch {
		processed, err := w.advance(ctx, s.service.limits.MaxPayloadBytes, start, now)
		if err != nil || !processed {
			return err
		}
	}
	return nil
}

// scheduleWindow returns the latest due occurrence and its successor. Epoch
// microseconds span the entire supported year range; a time.Duration
// subtraction of two instants centuries apart would saturate.
func scheduleWindow(first, now time.Time, every time.Duration) (time.Time, time.Time, error) {
	if !validTime(first) || !validTime(now) || !validInterval(every) || now.Before(first) {
		return time.Time{}, time.Time{}, ErrInvalid
	}
	us := now.UnixMicro() - (now.UnixMicro()-first.UnixMicro())%every.Microseconds()
	due := time.UnixMicro(us).UTC()
	next := due.Add(every)
	if !validTime(next) {
		return time.Time{}, time.Time{}, ErrInvalid
	}
	return due, next, nil
}

func (w scheduleWriter) advance(ctx context.Context, limit int, start, now time.Time) (bool, error) {
	tx, err := queueWrite(ctx, w.db)
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	// Match the due index's boolean predicate on each engine.
	active, lock := "s.active=1", ""
	if tx.Dialect() == dbx.Postgres {
		active, lock = "s.active", " FOR UPDATE OF s SKIP LOCKED"
	}
	var project, id, queue, handler string
	var ms int64
	first := dbx.Timestamp{Layout: timeLayout}
	err = tx.QueryRowContext(ctx, `SELECT s.project_id,s.id,s.queue_id,s.handler,s.interval_ms,s.next_run
 FROM schedules s WHERE `+active+` AND s.next_run<=?
 ORDER BY s.next_run,s.project_id,s.id LIMIT 1`+lock, stamp(now)).Scan(&project, &id, &queue, &handler, &ms, &first)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, databaseError(ctx, err)
	}
	initial, err := time.Parse(timeLayout, first.String)
	if err != nil {
		return false, ErrPersistence
	}
	due, next, err := scheduleWindow(initial, now, time.Duration(ms)*time.Millisecond)
	if err != nil {
		return false, err
	}
	if due.After(start) {
		if err := insertOccurrence(ctx, tx, project, queue, id, handler, due, now, limit); err != nil {
			return false, err
		}
	}
	_, err = tx.ExecContext(ctx, "UPDATE schedules SET next_run=? WHERE project_id=? AND queue_id=? AND id=?", stamp(next), project, queue, id)
	if err != nil {
		return false, databaseError(ctx, err)
	}
	return true, databaseError(ctx, tx.Commit())
}

func insertOccurrence(ctx context.Context, tx *dbx.Tx, project, queue, id, handler string, due, now time.Time, limit int) error {
	// Config may have tightened since creation. Reject excessively large rows
	// in SQL before the driver copies their payload into process memory.
	size := "length(CAST(s.payload_json AS BLOB))"
	if tx.Dialect() == dbx.Postgres {
		size = "octet_length(s.payload_json::text)"
	}
	var raw, policyJSON []byte
	err := tx.QueryRowContext(ctx, `SELECT CASE WHEN `+size+`<=? THEN s.payload_json END,q.retry_policy_json
 FROM schedules s JOIN queues q ON s.project_id=q.project_id AND s.queue_id=q.id
 WHERE s.project_id=? AND s.queue_id=? AND s.id=?`, int64(limit)*2, project, queue, id).Scan(&raw, &policyJSON)
	if err != nil {
		return databaseError(ctx, err)
	}
	scope, err := identity.NewServiceScope("queue-scheduler", project)
	if err != nil {
		return ErrPersistence
	}
	payload, err := storedPayload(raw, limit)
	if err != nil {
		return auditMutation(ctx, tx, scope, "schedule.skip", "schedule", id)
	}
	var p RetryPolicy
	if json.Unmarshal(policyJSON, &p) != nil || !policyOK(p) {
		return ErrPersistence
	}
	job, err := uuid.NewRandom()
	if err != nil {
		return ErrPersistence
	}
	var inserted string
	err = tx.QueryRowContext(ctx, `INSERT INTO jobs(project_id,id,queue_id,handler,payload_json,state,available_at,max_attempts,schedule_id,occurrence_id,created_at,updated_at)
 VALUES(?,?,?,?,?,'pending',?,?,?,?,?,?)
 ON CONFLICT(project_id,schedule_id,occurrence_id) DO NOTHING RETURNING id`, project, job.String(), queue, handler, string(payload), stamp(due), p.MaxAttempts, id, stamp(due), stamp(now), stamp(now)).Scan(&inserted)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return databaseError(ctx, err)
	}
	return auditMutation(ctx, tx, scope, "job.enqueue", "job", inserted)
}
