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

// Run captures one startup cutoff. A standby keeps that cutoff on takeover,
// so an already-running process can deliver the most recent live occurrence.
func (s *Scheduler) Run(ctx context.Context) error {
	if ctx == nil {
		return ErrInvalid
	}
	start := s.service.clock().UTC().Truncate(time.Microsecond)
	if !validTime(start) {
		return ErrInvalid
	}
	err := s.service.repo.runScheduler(ctx, newWorkerScope(), s.poll, func(w scheduleWriter) error {
		for ctx.Err() == nil {
			if err := s.tick(ctx, w, start, s.service.clock()); err != nil {
				return err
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

// A schema can have many PostgreSQL job workers. Only the elected scheduler
// performs startup skipping. In particular, a newly joining process cannot
// skip a live leader's imminent occurrence. The SQLite server already owns
// its database for its lifetime.
func (r *repository) runScheduler(ctx context.Context, scope WorkerScope, poll time.Duration, run func(scheduleWriter) error) error {
	if !scope.trusted {
		return ErrDenied
	}
	if r.db.Dialect() == dbx.SQLite {
		return run(scheduleWriter{r.db})
	}
	err := r.db.WithDedicatedSession(ctx, func(session *dbx.Session) error {
		for ctx.Err() == nil {
			var elected bool
			// A separate two-int lock class from server storage and bigint migrations.
			err := session.QueryRowContext(ctx, `SELECT pg_catalog.pg_try_advisory_lock(?,n.oid::integer)
 FROM pg_catalog.pg_namespace n WHERE n.nspname=pg_catalog.current_schema()`, int32(0x6e736368)).Scan(&elected)
			if err != nil {
				return databaseError(ctx, err)
			}
			if elected {
				return run(scheduleWriter{session})
			}
			if !waitForSchedulePoll(ctx, poll) {
				break
			}
		}
		return nil
	})
	return databaseError(ctx, err)
}

// tick holds each schedule lock for one transaction and visits at most batch
// schedules. Every processed next_run advances beyond this fixed poll time.
func (s *Scheduler) tick(ctx context.Context, w scheduleWriter, start, now time.Time) error {
	if !validTime(now) || !validTime(start) {
		return ErrInvalid
	}
	names := s.service.registry.names()
	if len(names) == 0 {
		return nil
	}
	for range s.batch {
		processed, err := w.advance(ctx, names, s.service.limits.MaxPayloadBytes, start, now)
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

func (w scheduleWriter) advance(ctx context.Context, names []string, limit int, start, now time.Time) (bool, error) {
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
	slots := strings.TrimSuffix(strings.Repeat("?,", len(names)), ",")
	args := []any{stamp(now)}
	for _, name := range names {
		args = append(args, name)
	}
	var project, id, queue, handler string
	var ms int64
	first := dbx.Timestamp{Layout: timeLayout}
	err = tx.QueryRowContext(ctx, `SELECT s.project_id,s.id,s.queue_id,s.handler,s.interval_ms,s.next_run
 FROM schedules s WHERE `+active+` AND s.next_run<=? AND s.handler IN (`+slots+`)
 ORDER BY s.next_run,s.project_id,s.id LIMIT 1`+lock, args...).Scan(&project, &id, &queue, &handler, &ms, &first)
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
	payload, err := storedPayload(raw, limit)
	if err != nil {
		return scheduleAudit(ctx, tx, project, "schedule.skip", "schedule", id)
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
	return scheduleAudit(ctx, tx, project, "job.enqueue", "job", inserted)
}
