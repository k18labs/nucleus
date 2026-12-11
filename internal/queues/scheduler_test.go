package queues

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"path/filepath"
	"sync"
	"testing"
	"time"
	_ "time/tzdata"

	"github.com/k18labs/nucleus/internal/audit"
	"github.com/k18labs/nucleus/internal/identity"
	"github.com/k18labs/nucleus/internal/persistence/dbx"
	"github.com/k18labs/nucleus/internal/persistence/sqlite"
)

func scheduleDef(q Queue) ScheduleDefinition {
	return ScheduleDefinition{QueueID: q.ID, Every: time.Minute, Handler: "work", Payload: json.RawMessage(`{"x":1}`)}
}

func TestScheduleDefinitionAndIsolation(t *testing.T) {
	contract(t, func(f *fixture) {
		t, ctx := f.t, f.t.Context()
		svc := queueService(t, f.r, f.now, 16, noWork)
		def := scheduleDef(f.q)
		for _, every := range []time.Duration{0, time.Minute - time.Nanosecond, time.Minute + time.Nanosecond, 365*24*time.Hour + time.Millisecond} {
			d := def
			d.Every = every
			if _, err := svc.CreateSchedule(ctx, f.s, d); !errors.Is(err, ErrInvalid) {
				t.Fatalf("interval %v: %v", every, err)
			}
		}
		for _, payload := range []string{`"{this is too long}"`, `"\u0000"`, `1e22`} {
			d := def
			d.Payload = json.RawMessage(payload)
			if _, err := svc.CreateSchedule(ctx, f.s, d); !errors.Is(err, ErrInvalid) {
				t.Fatalf("invalid payload accepted: %v", err)
			}
		}
		unknown := def
		unknown.Handler = "missing"
		if _, err := svc.CreateSchedule(ctx, f.s, unknown); !errors.Is(err, ErrInvalid) {
			t.Fatalf("unknown handler: %v", err)
		}
		if _, err := svc.CreateSchedule(ctx, identity.ProjectScope{}, def); !errors.Is(err, ErrDenied) {
			t.Fatalf("invalid scope: %v", err)
		}
		foreign := f.project()
		if _, err := svc.CreateSchedule(ctx, foreign, def); !errors.Is(err, ErrNotFound) {
			t.Fatalf("foreign queue: %v", err)
		}
		schedule, err := svc.CreateSchedule(ctx, f.s, def)
		if err != nil || !schedule.Active || !schedule.NextRun.Equal(f.now.Add(time.Minute)) {
			t.Fatalf("created: %+v, %v", schedule, err)
		}
		if _, err := svc.GetSchedule(ctx, foreign, def.QueueID, schedule.ID); !errors.Is(err, ErrNotFound) {
			t.Fatalf("foreign read: %v", err)
		}
		def.Every = 365 * 24 * time.Hour
		if _, err := svc.UpdateSchedule(ctx, foreign, schedule.ID, def); !errors.Is(err, ErrNotFound) {
			t.Fatalf("foreign update: %v", err)
		}
		if err := svc.DisableSchedule(ctx, foreign, def.QueueID, schedule.ID); !errors.Is(err, ErrNotFound) {
			t.Fatalf("foreign disable: %v", err)
		}
		updated, err := svc.UpdateSchedule(ctx, f.s, schedule.ID, def)
		if err != nil || !updated.NextRun.Equal(f.now.Add(def.Every)) {
			t.Fatalf("updated: %+v, %v", updated, err)
		}
		if err := svc.DisableSchedule(ctx, f.s, def.QueueID, schedule.ID); err != nil {
			t.Fatal(err)
		}
		stopped, err := svc.GetSchedule(ctx, f.s, def.QueueID, schedule.ID)
		if err != nil || stopped.Active {
			t.Fatalf("disabled: %+v, %v", stopped, err)
		}
	})
}

func TestScheduleTickRestartAndConcurrentOccurrence(t *testing.T) {
	contract(t, func(f *fixture) {
		t, ctx := f.t, f.t.Context()
		svc := queueService(t, f.r, f.now, 32, noWork)
		sched, err := NewScheduler(svc, 10*time.Millisecond, 2)
		if err != nil {
			t.Fatal(err)
		}
		def := scheduleDef(f.q)
		sc, err := svc.CreateSchedule(ctx, f.s, def)
		if err != nil {
			t.Fatal(err)
		}
		w := scheduleWriter{f.db}
		start := f.now.Add(10000*time.Hour + 12*time.Second)
		tick := func(now time.Time) error { return sched.tick(ctx, w, start, now) }
		if err := tick(start); err != nil {
			t.Fatal(err)
		}
		curr, err := svc.GetSchedule(ctx, f.s, def.QueueID, sc.ID)
		if err != nil {
			t.Fatal(err)
		}
		due := start.Truncate(time.Minute).Add(time.Minute)
		if !curr.NextRun.Equal(due) || curr.NextRun.Location() != time.UTC {
			t.Fatalf("next after restart: %v", curr.NextRun)
		}
		count := func() int {
			t.Helper()
			var n int
			if err := f.db.QueryRowContext(ctx, "SELECT count(*) FROM jobs WHERE project_id=? AND schedule_id=?", f.s.ProjectID(), sc.ID).Scan(&n); err != nil {
				t.Fatal(err)
			}
			return n
		}
		if n := count(); n != 0 {
			t.Fatalf("restart queued %d missed occurrences", n)
		}
		var wg sync.WaitGroup
		results := make(chan error, 4)
		for range 4 {
			wg.Go(func() { results <- tick(due) })
		}
		wg.Wait()
		close(results)
		for err := range results {
			if err != nil {
				t.Fatal(err)
			}
		}
		if err := tick(due); err != nil {
			t.Fatal(err)
		}
		if n := count(); n != 1 {
			t.Fatalf("concurrent duplicate ticks created %d jobs", n)
		}
		var occurrence string
		if err := f.db.QueryRowContext(ctx, "SELECT occurrence_id FROM jobs WHERE project_id=? AND schedule_id=?", f.s.ProjectID(), sc.ID).Scan(&occurrence); err != nil || occurrence != stamp(due) {
			t.Fatalf("occurrence %q: %v", occurrence, err)
		}
		if err := tick(due.Add(100 * time.Hour)); err != nil {
			t.Fatal(err)
		}
		if n := count(); n != 2 {
			t.Fatalf("delayed poll created backlog, total jobs %d", n)
		}
		if err := svc.DisableSchedule(ctx, f.s, def.QueueID, sc.ID); err != nil {
			t.Fatal(err)
		}
		if err := tick(due.Add(200 * time.Hour)); err != nil {
			t.Fatal(err)
		}
		if n := count(); n != 2 {
			t.Fatalf("disabled schedule produced work: %d", n)
		}
	})
}

func TestScheduleKeepsUTCPhaseAcrossDSTAndCenturies(t *testing.T) {
	zone, err := time.LoadLocation("America/New_York")
	if err != nil {
		t.Fatal(err)
	}
	first := time.Date(2026, 3, 8, 1, 30, 0, 123000, zone)
	now := first.Add(75 * time.Minute)
	due, next, err := scheduleWindow(first, now, time.Hour)
	if err != nil || !due.Equal(first.Add(time.Hour)) || due.In(zone).Hour() != 3 || next.Location() != time.UTC {
		t.Fatalf("spring DST: due %s next %s err %v", due, next, err)
	}
	first = time.Date(2026, 11, 1, 0, 30, 0, 123000, zone)
	now = first.Add(125 * time.Minute)
	due, next, err = scheduleWindow(first, now, time.Hour)
	if err != nil || due.In(zone).Hour() != 1 || !due.Equal(first.Add(2*time.Hour)) || !next.Equal(first.Add(3*time.Hour)) {
		t.Fatalf("fall DST: due %s next %s err %v", due, next, err)
	}
	first = time.Date(1500, 1, 1, 0, 0, 0, 123000, time.UTC)
	now = time.Date(2500, 1, 1, 0, 0, 0, 123000, time.UTC)
	due, next, err = scheduleWindow(first, now, time.Minute)
	if err != nil || !due.Equal(now) || !next.Equal(now.Add(time.Minute)) {
		t.Fatalf("long downtime: %v %v %v", due, next, err)
	}
}

func TestSchedulerRunSkipsStartupAndStops(t *testing.T) {
	contract(t, func(f *fixture) {
		t := f.t
		svc := queueService(t, f.r, f.now, 32, noWork)
		def := scheduleDef(f.q)
		sc, err := svc.CreateSchedule(t.Context(), f.s, def)
		if err != nil {
			t.Fatal(err)
		}
		now := func() time.Time { return time.UnixMicro(f.clock.Load()).UTC() }
		svc.clock = now
		start := f.now.Add(time.Hour)
		f.clock.Store(start.UnixMicro())
		sched, err := NewScheduler(svc, 10*time.Millisecond, 8)
		if err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		done := make(chan error, 1)
		go func() { done <- sched.Run(ctx) }()
		waitNext := func(want time.Time) {
			t.Helper()
			deadline := time.Now().Add(3 * time.Second)
			for time.Now().Before(deadline) {
				s, err := svc.GetSchedule(t.Context(), f.s, def.QueueID, sc.ID)
				if err == nil && s.NextRun.Equal(want) {
					return
				}
				time.Sleep(5 * time.Millisecond)
			}
			t.Fatalf("schedule did not advance to %s", want)
		}
		waitNext(start.Add(time.Minute))
		f.clock.Store(start.Add(time.Minute).UnixMicro())
		waitNext(start.Add(2 * time.Minute))
		cancel()
		select {
		case err := <-done:
			if err != nil {
				t.Fatal(err)
			}
		case <-time.After(time.Second):
			t.Fatal("scheduler did not stop")
		}
		var n int
		if err := f.db.QueryRowContext(t.Context(), "SELECT count(*) FROM jobs WHERE schedule_id=?", sc.ID).Scan(&n); err != nil || n != 1 {
			t.Fatalf("jobs after restart: %d, %v", n, err)
		}
		// All sessions have exited. A new scheduler must overwrite the previous
		// epoch and skip everything due during the outage.
		restarted := start.Add(24 * time.Hour)
		f.clock.Store(restarted.UnixMicro())
		resumeCtx, stop := context.WithCancel(t.Context())
		defer stop()
		go func() { done <- sched.Run(resumeCtx) }()
		waitNext(restarted.Add(time.Minute))
		stop()
		select {
		case err := <-done:
			if err != nil {
				t.Fatal(err)
			}
		case <-time.After(time.Second):
			t.Fatal("restarted scheduler did not stop")
		}
		if err := f.db.QueryRowContext(t.Context(), "SELECT count(*) FROM jobs WHERE schedule_id=?", sc.ID).Scan(&n); err != nil || n != 1 {
			t.Fatalf("cold restart generated missed work: %d, %v", n, err)
		}

	})
}

// A paused leader makes the otherwise tiny window between a live occurrence
// coming due and the next poll reproducible. Losing the physical session
// must also fence all future transactions from that leader.
func TestPostgresSchedulerJoiningAndSessionLoss(t *testing.T) {
	contract(t, func(f *fixture) {
		if f.db.Dialect() != dbx.Postgres {
			return
		}
		t, ctx := f.t, f.t.Context()
		svc := queueService(t, f.r, f.now, 32, noWork)
		def := scheduleDef(f.q)
		sc, err := svc.CreateSchedule(ctx, f.s, def)
		if err != nil {
			t.Fatal(err)
		}
		repo := f.r.(*repository)
		due := sc.NextRun
		svc.clock = func() time.Time { return time.UnixMicro(f.clock.Load()).UTC() }
		scheduler, err := NewScheduler(svc, 10*time.Millisecond, 8)
		if err != nil {
			t.Fatal(err)
		}
		type owner struct {
			writer scheduleWriter
			pid    int
		}
		leader := make(chan owner, 1)
		leaderCtx, stopLeader := context.WithCancel(ctx)
		leaderDone := make(chan error, 1)
		go func() {
			leaderDone <- repo.runScheduler(leaderCtx, f.w, 10*time.Millisecond, f.now, func(w scheduleWriter, _ time.Time) error {
				var pid int
				if err := w.db.(*dbx.Session).QueryRowContext(leaderCtx, "SELECT pg_catalog.pg_backend_pid()").Scan(&pid); err != nil {
					return err
				}
				leader <- owner{w, pid}
				<-leaderCtx.Done()
				return nil
			})
		}()
		defer func() { stopLeader(); <-leaderDone }()
		var owned owner
		select {
		case owned = <-leader:
		case <-time.After(3 * time.Second):
			t.Fatal("leader did not acquire its session")
		}
		f.clock.Store(due.Add(10 * time.Second).UnixMicro())
		standbyCtx, stopStandby := context.WithCancel(ctx)
		standbyDone := make(chan error, 1)
		go func() { standbyDone <- scheduler.Run(standbyCtx) }()
		defer func() {
			stopStandby()
			if err := <-standbyDone; err != nil {
				t.Error(err)
			}
		}()
		deadline := time.Now().Add(3 * time.Second)
		// Wait until both sessions have joined this schema's scheduling epoch.
		members := func() int {
			t.Helper()
			var n int
			err := f.db.QueryRowContext(ctx, `SELECT count(*) FROM pg_catalog.pg_locks l JOIN pg_catalog.pg_namespace n ON n.oid=l.objid
 WHERE n.nspname=pg_catalog.current_schema() AND l.locktype='advisory' AND l.classid::bigint=? AND l.objsubid=2 AND l.mode='ShareLock' AND l.granted AND l.database=(SELECT oid FROM pg_catalog.pg_database WHERE datname=pg_catalog.current_database())`, int64(schedulerMemberClass)).Scan(&n)
			if err != nil {
				t.Fatal(err)
			}
			return n
		}
		for members() < 2 && time.Now().Before(deadline) {
			time.Sleep(time.Millisecond)
		}
		if members() != 2 {
			t.Fatal("standby did not join the leader's epoch")
		}
		var jobs int
		count := func() int {
			t.Helper()
			if err := f.db.QueryRowContext(ctx, "SELECT count(*) FROM jobs WHERE schedule_id=?", sc.ID).Scan(&jobs); err != nil {
				t.Fatal(err)
			}
			return jobs
		}
		if count() != 0 {
			t.Fatal("standby wrote an occurrence while the leader held its lock")
		}
		var terminated bool
		if err := f.db.QueryRowContext(ctx, "SELECT pg_catalog.pg_terminate_backend(?)", owned.pid).Scan(&terminated); err != nil || !terminated {
			t.Fatalf("could not terminate fixture leader: %t %v", terminated, err)
		}
		if err := scheduler.tick(ctx, owned.writer, f.now, svc.clock()); err == nil {
			t.Fatal("scheduler with disconnected ownership session committed another tick")
		}
		deadline = time.Now().Add(3 * time.Second)
		for count() < 1 && time.Now().Before(deadline) {
			time.Sleep(5 * time.Millisecond)
		}
		if count() != 1 {
			t.Fatalf("standby takeover queued %d total jobs, want one due before joining", jobs)
		}
		var occurrence string
		if err := f.db.QueryRowContext(ctx, "SELECT occurrence_id FROM jobs WHERE schedule_id=?", sc.ID).Scan(&occurrence); err != nil || occurrence != stamp(due) {
			t.Fatalf("takeover occurrence %q, want %s (%v)", occurrence, stamp(due), err)
		}
	})
}

func TestScheduleAuditsAndCursorRollback(t *testing.T) {
	contract(t, func(f *fixture) {
		t, ctx := f.t, f.t.Context()
		svc := queueService(t, f.r, f.now, 128, noWork)
		def := scheduleDef(f.q)
		sc, err := svc.CreateSchedule(ctx, f.s, def)
		if err != nil {
			t.Fatal(err)
		}
		sched, err := NewScheduler(svc, 10*time.Millisecond, 1)
		if err != nil {
			t.Fatal(err)
		}
		w := scheduleWriter{f.db}
		bad := audit.WithRequestID(ctx, "invalid-request")
		if err := sched.tick(bad, w, f.now, sc.NextRun); err != ErrInvalid {
			t.Fatalf("invalid audit request: %v", err)
		}
		curr, err := svc.GetSchedule(ctx, f.s, def.QueueID, sc.ID)
		if err != nil || !curr.NextRun.Equal(sc.NextRun) {
			t.Fatalf("cursor advanced on rollback: %s %v", curr.NextRun, err)
		}
		var count int
		if err := f.db.QueryRowContext(ctx, "SELECT count(*) FROM jobs WHERE schedule_id=?", sc.ID).Scan(&count); err != nil || count != 0 {
			t.Fatalf("rollback retained %d jobs: %v", count, err)
		}
		if err := sched.tick(ctx, w, f.now, sc.NextRun); err != nil {
			t.Fatal(err)
		}
		// Replay the same stored cursor to exercise the occurrence uniqueness path.
		if _, err := f.db.ExecContext(ctx, "UPDATE schedules SET next_run=? WHERE project_id=? AND id=?", stamp(sc.NextRun), sc.ProjectID, sc.ID); err != nil {
			t.Fatal(err)
		}
		if err := sched.tick(ctx, w, f.now, sc.NextRun); err != nil {
			t.Fatal(err)
		}
		if err := f.db.QueryRowContext(ctx, `SELECT count(*) FROM jobs j JOIN audit_events a ON a.project_id=j.project_id AND a.target_id=CAST(j.id AS TEXT) WHERE j.schedule_id=? AND a.action='job.enqueue'`, sc.ID).Scan(&count); err != nil || count != 1 {
			t.Fatalf("replay created %d audited jobs: %v", count, err)
		}
	})
}

func TestScheduleTickHonorsBudgetAndCurrentHandlerLimits(t *testing.T) {
	contract(t, func(f *fixture) {
		t, ctx := f.t, f.t.Context()
		svc := queueService(t, f.r, f.now, 64, noWork)
		if err := svc.registry.Register("peer", noWork); err != nil {
			t.Fatal(err)
		}
		def := scheduleDef(f.q)
		for range 3 {
			if _, err := svc.CreateSchedule(ctx, f.s, def); err != nil {
				t.Fatal(err)
			}
		}
		def.Payload = json.RawMessage(`"exceeds-reduced-limit"`)
		large, err := svc.CreateSchedule(ctx, f.s, def)
		if err != nil {
			t.Fatal(err)
		}
		def.Handler = "peer"
		def.Payload = json.RawMessage("{}")
		peer, err := svc.CreateSchedule(ctx, f.s, def)
		if err != nil {
			t.Fatal(err)
		}
		reduced := queueService(t, f.r, f.now, 8, noWork)
		sched, err := NewScheduler(reduced, 10*time.Millisecond, 1)
		if err != nil {
			t.Fatal(err)
		}
		w := scheduleWriter{f.db}
		due := f.now.Add(time.Minute)
		if err := sched.tick(ctx, w, f.now, due); err != nil {
			t.Fatal(err)
		}
		var n int
		if err := f.db.QueryRowContext(ctx, "SELECT count(*) FROM schedules WHERE next_run>?", stamp(due)).Scan(&n); err != nil || n != 1 {
			t.Fatalf("batch advanced %d rows: %v", n, err)
		}
		for range 4 {
			if err := sched.tick(ctx, w, f.now, due); err != nil {
				t.Fatal(err)
			}
		}
		if err := f.db.QueryRowContext(ctx, "SELECT count(*) FROM jobs WHERE schedule_id IS NOT NULL").Scan(&n); err != nil || n != 4 {
			t.Fatalf("eligible jobs: %d, %v", n, err)
		}
		if err := f.db.QueryRowContext(ctx, "SELECT count(*) FROM jobs WHERE schedule_id=?", large.ID).Scan(&n); err != nil || n != 0 {
			t.Fatalf("jobs outside current bounds: %d, %v", n, err)
		}
		if err := f.db.QueryRowContext(ctx, "SELECT count(*) FROM jobs WHERE schedule_id=? AND handler=?", peer.ID, "peer").Scan(&n); err != nil || n != 1 {
			t.Fatalf("supported peer jobs omitted by the scheduler: %d, %v", n, err)
		}
	})
}

func TestSQLiteScheduleSurvivesCloseAndReopen(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "schedules.db")
	open := func() (*sql.DB, *fixture) {
		t.Helper()
		pool, err := sqlite.Open(ctx, path)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = pool.Close() })
		if err := sqlite.Migrate(ctx, pool); err != nil {
			t.Fatal(err)
		}
		db := dbx.New(pool, dbx.SQLite)
		repo, err := NewRepository(db, 2)
		if err != nil {
			t.Fatal(err)
		}
		return pool, &fixture{t: t, db: db, r: repo, now: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)}
	}
	pool, f := open()
	scope := f.project()
	q := f.queue(scope, "work", 1)
	initial := queueService(t, f.r, f.now, 32, noWork)
	sc, err := initial.CreateSchedule(ctx, scope, scheduleDef(q))
	if err != nil {
		t.Fatal(err)
	}
	sched, err := NewScheduler(initial, 10*time.Millisecond, 4)
	if err != nil {
		t.Fatal(err)
	}
	if err := sched.tick(ctx, scheduleWriter{f.db}, f.now, sc.NextRun); err != nil {
		t.Fatal(err)
	}
	if err := pool.Close(); err != nil {
		t.Fatal(err)
	}
	_, reopened := open()
	restart := sc.NextRun.Add(24 * time.Hour)
	resumed := queueService(t, reopened.r, restart, 32, noWork)
	sched, err = NewScheduler(resumed, 10*time.Millisecond, 4)
	if err != nil {
		t.Fatal(err)
	}
	w := scheduleWriter{reopened.db}
	if err := sched.tick(ctx, w, restart, restart); err != nil {
		t.Fatal(err)
	}
	if err := sched.tick(ctx, w, restart, restart.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	rows, err := reopened.db.QueryContext(ctx, "SELECT occurrence_id FROM jobs WHERE project_id=? AND schedule_id=? ORDER BY occurrence_id", scope.ProjectID(), sc.ID)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	for _, want := range []time.Time{sc.NextRun, restart.Add(time.Minute)} {
		var got string
		if !rows.Next() {
			t.Fatalf("missing occurrence %s (%v)", want, rows.Err())
		}
		if err := rows.Scan(&got); err != nil || got != stamp(want) {
			t.Fatalf("occurrence %q, want %s (%v)", got, want, err)
		}
	}
	if rows.Next() || rows.Err() != nil {
		t.Fatalf("unexpected occurrences after reopen: %v", rows.Err())
	}
}

func TestSchedulerWithNoHandlersLeavesEpochAndLockFree(t *testing.T) {
	contract(t, func(f *fixture) {
		t, ctx := f.t, f.t.Context()
		svc, err := NewService(f.r, &Registry{}, Limits{32, 32}, time.Now, func(time.Duration) time.Duration { return 0 })
		if err != nil {
			t.Fatal(err)
		}
		scheduler, err := NewScheduler(svc, 10*time.Millisecond, 1)
		if err != nil {
			t.Fatal(err)
		}
		idle, cancel := context.WithTimeout(ctx, time.Second)
		defer cancel()
		if err := scheduler.Run(idle); err != nil || idle.Err() != nil {
			t.Fatalf("empty scheduler entered runtime: %v, %v", err, idle.Err())
		}
		var untouched bool
		if err := f.db.QueryRowContext(ctx, "SELECT startup_cutoff IS NULL FROM queue_scheduler_epoch WHERE slot=1").Scan(&untouched); err != nil || !untouched {
			t.Fatalf("empty registry started epoch: %t %v", untouched, err)
		}
		if f.db.Dialect() == dbx.Postgres {
			var free bool
			if err := f.db.QueryRowContext(ctx, `SELECT pg_catalog.pg_try_advisory_xact_lock(?,oid::integer) FROM pg_catalog.pg_namespace WHERE nspname=pg_catalog.current_schema()`, schedulerLeaderClass).Scan(&free); err != nil || !free {
				t.Fatalf("empty registry retained leader lock: %t %v", free, err)
			}
		}
	})
}

func TestPostgresSchedulerConcurrentJoinsShareOneCutoff(t *testing.T) {
	contract(t, func(f *fixture) {
		if f.db.Dialect() != dbx.Postgres {
			return
		}
		t := f.t
		ctx, cancel := context.WithCancel(t.Context())
		var group sync.WaitGroup
		defer func() { cancel(); group.Wait() }()
		type joined struct {
			cutoff time.Time
			err    error
		}
		joinedCh := make(chan joined, 2)
		start := make(chan struct{})
		ready := make(chan struct{}, 2)
		first, second := f.now, f.now.Add(time.Minute)
		for _, local := range []time.Time{first, second} {
			group.Go(func() {
				err := f.db.WithDedicatedSession(ctx, func(session *dbx.Session) error {
					ready <- struct{}{}
					select {
					case <-start:
					case <-ctx.Done():
						return ctx.Err()
					}
					_, cutoff, err := joinSchedulerEpoch(ctx, session, local)
					if err != nil {
						return err
					}
					joinedCh <- joined{cutoff: cutoff}
					<-ctx.Done()
					return nil
				})
				if err != nil {
					joinedCh <- joined{err: err}
				}
			})
		}
		for range 2 {
			select {
			case <-ready:
			case <-time.After(3 * time.Second):
				t.Fatal("concurrent joins did not start")
			}
		}
		close(start)
		var shared time.Time
		for range 2 {
			select {
			case result := <-joinedCh:
				if result.err != nil {
					t.Fatal(result.err)
				}
				if shared.IsZero() {
					shared = result.cutoff
				}
				if !result.cutoff.Equal(shared) {
					t.Fatalf("concurrent joins chose different cutoffs: %s and %s", shared, result.cutoff)
				}
			case <-time.After(3 * time.Second):
				t.Fatal("concurrent joins did not finish")
			}
		}
		if !shared.Equal(first) && !shared.Equal(second) {
			t.Fatalf("unexpected startup cutoff: %s", shared)
		}
		cancel()
		group.Wait()
		cold := second.Add(48 * time.Hour)
		err := f.db.WithDedicatedSession(t.Context(), func(session *dbx.Session) error {
			_, cutoff, err := joinSchedulerEpoch(t.Context(), session, cold)
			if err == nil && !cutoff.Equal(cold) {
				t.Errorf("cold start inherited stale cutoff %s", cutoff)
			}
			return err
		})
		if err != nil {
			t.Fatal(err)
		}
	})
}

func TestScheduleForPeerHandlerCanOnlyBeClaimedByThatPeer(t *testing.T) {
	contract(t, func(f *fixture) {
		t, ctx := f.t, f.t.Context()
		peer := queueService(t, f.r, f.now, 64, noWork)
		if err := peer.registry.Register("peer", noWork); err != nil {
			t.Fatal(err)
		}
		def := scheduleDef(f.q)
		def.Handler = "peer"
		sc, err := peer.CreateSchedule(ctx, f.s, def)
		if err != nil {
			t.Fatal(err)
		}
		leader := queueService(t, f.r, f.now, 64, noWork)
		scheduler, err := NewScheduler(leader, 10*time.Millisecond, 4)
		if err != nil {
			t.Fatal(err)
		}
		if err := scheduler.tick(ctx, scheduleWriter{f.db}, f.now, sc.NextRun); err != nil {
			t.Fatal(err)
		}
		if _, ok, err := f.r.Claim(ctx, f.w, leader.registry.names(), sc.NextRun, time.Minute); ok || err != nil {
			t.Fatalf("leader claimed unsupported handler: %t, %v", ok, err)
		}
		lease, ok, err := f.r.Claim(ctx, f.w, peer.registry.names(), sc.NextRun, time.Minute)
		if err != nil || !ok || lease.Job.Handler != "peer" {
			t.Fatalf("registered peer could not claim job: %t, %v", ok, err)
		}
	})
}
