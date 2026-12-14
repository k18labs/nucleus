package queues

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/k18labs/nucleus/internal/audit"
	"github.com/k18labs/nucleus/internal/identity"
	"github.com/k18labs/nucleus/internal/persistence/dbx"
	"github.com/k18labs/nucleus/internal/persistence/postgres"
	"github.com/k18labs/nucleus/internal/persistence/testdb"
	"github.com/k18labs/nucleus/internal/persistence/testdb/engines"
)

type fixture struct {
	t     *testing.T
	pool  *sql.DB
	clock atomic.Int64
	db    *dbx.DB
	r     Repository
	s     identity.ProjectScope
	q     Queue
	w     WorkerScope
	now   time.Time
}

func event(action string) audit.Metadata {
	return audit.Metadata{Action: action, TargetType: "job", Outcome: "success", RequestID: uuid.NewString()}
}

func contract(t *testing.T, run func(*fixture)) {
	engines.Run(t, func(t *testing.T, pool *sql.DB, dialect dbx.Dialect) {
		run(newFixture(t, pool, dialect))
	})
}

func postgresFixture(t *testing.T) *fixture {
	pool := testdb.OpenPostgres(t)
	if err := postgres.Migrate(t.Context(), pool); err != nil {
		t.Fatal(err)
	}
	return newFixture(t, pool, dbx.Postgres)
}

func newFixture(t *testing.T, pool *sql.DB, dialect dbx.Dialect) *fixture {
	db := dbx.New(pool, dialect)
	r, err := NewRepository(db, 2)
	if err != nil {
		t.Fatal(err)
	}
	f := &fixture{t: t, pool: pool, db: db, r: r, w: newWorkerScope(), now: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)}
	f.clock.Store(f.now.UnixMicro())
	r.(*repository).clock = func() time.Time { return time.UnixMicro(f.clock.Load()).UTC() }
	f.s = f.project()
	f.q = f.queue(f.s, "work", 1)
	return f
}

// Expire a fixture lease without advancing the shared PostgreSQL server clock.
func (f *fixture) expire(l Lease, at time.Time) {
	f.t.Helper()
	f.clock.Store(at.UnixMicro())
	if f.db.Dialect() == dbx.Postgres {
		if _, err := f.db.ExecContext(f.t.Context(), "UPDATE jobs SET lease_until=pg_catalog.clock_timestamp() WHERE lease_token=?", l.Token); err != nil {
			f.t.Fatal(err)
		}
	}
}

func (f *fixture) project() identity.ProjectScope {
	f.t.Helper()
	id := uuid.NewString()
	if _, err := f.db.ExecContext(f.t.Context(), "INSERT INTO projects(id,slug,name,status,created_at) VALUES(?,?,?,'active',?)", id, id, "test", f.now.Format(time.RFC3339Nano)); err != nil {
		f.t.Fatal(err)
	}
	s, err := identity.NewServiceScope("test", id)
	if err != nil {
		f.t.Fatal(err)
	}
	return s
}

func (f *fixture) queue(s identity.ProjectScope, name string, limit int) Queue {
	f.t.Helper()
	q, err := f.r.RegisterQueue(f.t.Context(), s, Queue{Name: name, ConcurrencyLimit: limit, RetryPolicy: RetryPolicy{MaxAttempts: 2, InitialBackoff: time.Second, MaxBackoff: time.Minute}}, f.now)
	if err != nil {
		f.t.Fatal(err)
	}
	return q
}

func (f *fixture) addJob(s identity.ProjectScope, q Queue) Job {
	f.t.Helper()
	j, err := f.r.Enqueue(f.t.Context(), s, EnqueueRequest{QueueID: q.ID, Handler: "work", Payload: json.RawMessage(`{"v":1}`)}, f.now, event("job.enqueue"))
	if err != nil {
		f.t.Fatal(err)
	}
	return j
}

func TestQueueStatsAggregateDepthAndDueAgeWithoutTenantLabels(t *testing.T) {
	contract(t, func(f *fixture) {
		otherScope := f.project()
		otherQueue := f.queue(otherScope, "other", 1)
		first := f.addJob(f.s, f.q)
		second := f.addJob(otherScope, otherQueue)
		if _, err := f.r.Enqueue(f.t.Context(), f.s, EnqueueRequest{QueueID: f.q.ID, Handler: "work", Payload: json.RawMessage(`{}`)}, f.now, event("job.enqueue")); err != nil {
			f.t.Fatal(err)
		}
		later := f.now.Add(90 * time.Second)
		stats, err := f.r.QueueStats(f.t.Context(), later)
		if err != nil {
			f.t.Fatal(err)
		}
		if stats.Pending != 3 || stats.Leased != 0 || stats.OldestPending != 90*time.Second {
			f.t.Fatalf("pending queue stats = %+v; want depth 3 and age 90s", stats)
		}
		lease, ok, err := f.r.Claim(f.t.Context(), f.w, []string{"work"}, later, time.Minute)
		if err != nil || !ok {
			f.t.Fatalf("claim job: ok=%v err=%v", ok, err)
		}
		if lease.Job.ID != first.ID && lease.Job.ID != second.ID && lease.Job.ProjectID != f.s.ProjectID() {
			f.t.Fatalf("claimed unexpected job %s", lease.Job.ID)
		}
		stats, err = f.r.QueueStats(f.t.Context(), later)
		if err != nil || stats.Leased != 1 || stats.Pending != 2 {
			f.t.Fatalf("leased queue stats = %+v, err=%v", stats, err)
		}
		future := later.Add(time.Hour)
		if _, err := f.r.Enqueue(f.t.Context(), f.s, EnqueueRequest{QueueID: f.q.ID, Handler: "work", Payload: json.RawMessage(`{}`)}, future, event("job.enqueue")); err != nil {
			f.t.Fatal(err)
		}
		stats, err = f.r.QueueStats(f.t.Context(), later)
		if err != nil || stats.Pending != 2 || stats.Leased != 1 {
			f.t.Fatalf("delayed job counted as due: stats=%+v err=%v", stats, err)
		}
	})
}

func (f *fixture) claim(now time.Time) Lease {
	f.t.Helper()
	f.clock.Store(now.UnixMicro())
	l, ok, err := f.r.Claim(f.t.Context(), f.w, []string{"work"}, now, time.Minute)
	if err != nil || !ok {
		f.t.Fatalf("claim: ok=%t err=%v", ok, err)
	}
	return l
}

func TestQueueEnqueueAndScope(t *testing.T) {
	contract(t, func(f *fixture) {
		t := f.t
		ctx := t.Context()
		req := EnqueueRequest{QueueID: f.q.ID, Handler: "work", Payload: json.RawMessage(`{"a":1,"b":2}`), IdempotencyKey: "key"}
		j, err := f.r.Enqueue(ctx, f.s, req, f.now, event("job.enqueue"))
		if err != nil {
			t.Fatal(err)
		}
		req.Payload = json.RawMessage(`{ "b":2, "a":1 }`)
		again, err := f.r.Enqueue(ctx, f.s, req, f.now, event("job.enqueue"))
		if err != nil || again.ID != j.ID {
			t.Fatalf("idempotent replay: %v %v", again.ID, err)
		}
		req.Payload = json.RawMessage(`{"a":3}`)
		if _, err = f.r.Enqueue(ctx, f.s, req, f.now, event("job.enqueue")); !errors.Is(err, ErrConflict) {
			t.Fatalf("changed input: %v", err)
		}
		otherPrincipal, _ := identity.NewServiceScope("second", f.s.ProjectID())
		other, err := f.r.Enqueue(ctx, otherPrincipal, req, f.now, event("job.enqueue"))
		if err != nil || other.ID == j.ID {
			t.Fatalf("principal namespace: %s %v", other.ID, err)
		}
		foreign := f.project()
		if _, err = f.r.GetJob(ctx, foreign, f.q.ID, j.ID); !errors.Is(err, ErrNotFound) {
			t.Fatalf("foreign read: %v", err)
		}
		if _, err = f.r.CancelJob(ctx, foreign, f.q.ID, j.ID, f.now, event("job.cancel")); !errors.Is(err, ErrNotFound) {
			t.Fatalf("foreign cancel: %v", err)
		}
		if _, err = f.r.Enqueue(ctx, foreign, req, f.now, event("job.enqueue")); !errors.Is(err, ErrNotFound) {
			t.Fatalf("foreign queue: %v", err)
		}
		if _, err = f.r.GetJob(ctx, identity.ProjectScope{}, f.q.ID, j.ID); !errors.Is(err, ErrDenied) {
			t.Fatalf("zero scope: %v", err)
		}
		if _, _, err = f.r.Claim(ctx, WorkerScope{}, []string{"work"}, f.now, time.Minute); !errors.Is(err, ErrDenied) {
			t.Fatalf("zero worker: %v", err)
		}
		got, err := f.r.CancelJob(ctx, f.s, f.q.ID, j.ID, f.now, event("job.cancel"))
		if err != nil || got.State != Cancelled {
			t.Fatalf("pending cancel: %s %v", got.State, err)
		}
		var count int
		if err = f.db.QueryRowContext(ctx, "SELECT count(*) FROM jobs").Scan(&count); err != nil || count != 2 {
			t.Fatalf("rollback count %d %v", count, err)
		}
	})
}

func TestRegistrationAndTransactionalAudit(t *testing.T) {
	contract(t, func(f *fixture) {
		ctx := f.t.Context()
		repeat := f.q
		repeat.ID = ""
		got, err := f.r.RegisterQueue(ctx, f.s, repeat, f.now)
		if err != nil || got.ID != f.q.ID {
			f.t.Fatalf("restart registration: %s %v", got.ID, err)
		}
		repeat.ConcurrencyLimit++
		if _, err := f.r.RegisterQueue(ctx, f.s, repeat, f.now); !errors.Is(err, ErrConflict) {
			f.t.Fatalf("changed queue: %v", err)
		}
		req := EnqueueRequest{QueueID: f.q.ID, Handler: "work", Payload: json.RawMessage("123"), IdempotencyKey: "audited"}
		invalid := event("job.enqueue")
		invalid.RequestID = "invalid"
		if _, err := f.r.Enqueue(ctx, f.s, req, f.now, invalid); err == nil {
			f.t.Fatal("accepted invalid audit metadata")
		}
		req.Payload = json.RawMessage("456")
		e := event("job.enqueue")
		job, err := f.r.Enqueue(ctx, f.s, req, f.now, e)
		if err != nil {
			f.t.Fatal(err)
		}
		var count int
		if err := f.db.QueryRowContext(ctx, `SELECT count(*) FROM audit_events WHERE project_id=? AND service_name='test' AND action='job.enqueue' AND target_id=? AND request_id=?`, f.s.ProjectID(), job.ID, e.RequestID).Scan(&count); err != nil || count != 1 {
			f.t.Fatalf("system audit count %d %v", count, err)
		}
		if _, err := f.r.Enqueue(ctx, f.s, req, f.now, event("job.enqueue")); err != nil {
			f.t.Fatal(err)
		}
		if err := f.db.QueryRowContext(ctx, "SELECT count(*) FROM audit_events WHERE target_id=?", job.ID).Scan(&count); err != nil || count != 1 {
			f.t.Fatalf("replay audit count %d %v", count, err)
		}
		invalid.Action = "job.cancel"
		if _, err := f.r.CancelJob(ctx, f.s, f.q.ID, job.ID, f.now, invalid); err == nil {
			f.t.Fatal("cancel committed without valid audit")
		}
		after, err := f.r.GetJob(ctx, f.s, f.q.ID, job.ID)
		if err != nil || after.State != Pending {
			f.t.Fatalf("cancel rollback: %s %v", after.State, err)
		}
		user, _ := identity.NewPrincipal(uuid.NewString(), identity.PrincipalUser)
		scope, err := identity.NewProjectScope(user, f.s.ProjectID(), "member", nil)
		if err != nil {
			f.t.Fatal(err)
		}
		if _, err := f.r.CancelJob(ctx, scope, f.q.ID, job.ID, f.now, event("job.cancel")); err != nil {
			f.t.Fatal(err)
		}
		if err := f.db.QueryRowContext(ctx, `SELECT count(*) FROM audit_events WHERE target_id=? AND action='job.cancel' AND actor_type='user' AND actor_id=?`, job.ID, user.ID()).Scan(&count); err != nil || count != 1 {
			f.t.Fatalf("user cancel audit: %d %v", count, err)
		}
	})
}

func TestQueueCancellationAndCrash(t *testing.T) {
	contract(t, func(f *fixture) {
		ctx := f.t.Context()
		for _, crash := range []bool{false, true} {
			j := f.addJob(f.s, f.q)
			l := f.claim(f.now)
			got, err := f.r.CancelJob(ctx, f.s, f.q.ID, j.ID, f.now, event("job.cancel"))
			if err != nil || got.State != Leased || !got.CancelRequested {
				f.t.Fatalf("cancel request: %+v %v", got, err)
			}
			stop, err := f.r.RenewLease(ctx, f.w, l, f.now, f.now.Add(time.Minute))
			if err != nil || !stop {
				f.t.Fatalf("heartbeat: %v %v", stop, err)
			}
			if err = f.r.Complete(ctx, f.w, l, nil, f.now); !errors.Is(err, ErrConflict) {
				f.t.Fatalf("completion after request: %v", err)
			}
			if crash {
				f.expire(l, l.Until)
				expired, err := f.r.ListExpired(ctx, f.w, l.Until, 2)
				if err != nil || len(expired) != 1 || expired[0].Token != l.Token {
					f.t.Fatalf("expired: %d %v", len(expired), err)
				}
				err = f.r.RecoverExpired(ctx, f.w, expired[0], l.Until, l.Until)
				if err != nil {
					f.t.Fatal(err)
				}
			} else if err = f.r.AcknowledgeCancellation(ctx, f.w, l, f.now); err != nil {
				f.t.Fatal(err)
			}
			got, err = f.r.GetJob(ctx, f.s, f.q.ID, j.ID)
			if err != nil || got.State != Cancelled || got.CancelRequested {
				f.t.Fatalf("cancelled: %+v %v", got, err)
			}
			f.attempt(j.ID, 1, "cancelled")
		}
	})
}

func (f *fixture) attempt(id string, n int, want string) {
	f.t.Helper()
	var outcome string
	err := f.db.QueryRowContext(f.t.Context(), "SELECT outcome FROM job_attempts WHERE project_id=? AND job_id=? AND attempt=? AND ended_at IS NOT NULL", f.s.ProjectID(), id, n).Scan(&outcome)
	if err != nil || outcome != want {
		f.t.Fatalf("attempt %d = %q, %v", n, outcome, err)
	}
}

func TestQueueFencingRetriesAndDeadLetters(t *testing.T) {
	contract(t, func(f *fixture) {
		ctx := f.t.Context()
		j := f.addJob(f.s, f.q)
		old := f.claim(f.now)
		f.expire(old, old.Until)
		if err := f.r.Complete(ctx, f.w, old, nil, old.Until); !errors.Is(err, ErrConflict) {
			f.t.Fatalf("expired completion: %v", err)
		}
		retry := old.Until.Add(time.Second)
		if err := f.r.RecoverExpired(ctx, f.w, old, retry, old.Until); err != nil {
			f.t.Fatal(err)
		}
		f.attempt(j.ID, 1, "expired")
		if _, ok, err := f.r.Claim(ctx, f.w, []string{"work"}, old.Until, time.Minute); err != nil || ok {
			f.t.Fatalf("early retry: %t %v", ok, err)
		}
		next := f.claim(retry)
		if next.Token == old.Token || next.Job.Attempts != 2 {
			f.t.Fatalf("reclaim: %+v", next)
		}
		if err := f.r.RecoverExpired(ctx, f.w, old, retry, retry); !errors.Is(err, ErrConflict) {
			f.t.Fatalf("stale recovery: %v", err)
		}
		if err := f.r.Complete(ctx, f.w, old, nil, retry); !errors.Is(err, ErrConflict) {
			f.t.Fatalf("stale completion: %v", err)
		}
		if err := f.r.Fail(ctx, f.w, next, true, nil, retry); err != nil {
			f.t.Fatal(err)
		}
		list, err := f.r.ListDeadLetters(ctx, f.s, f.q.ID, "", 1)
		if err != nil || len(list) != 1 || list[0].ID != j.ID || list[0].State != DeadLetter {
			f.t.Fatalf("dead letters: %+v %v", list, err)
		}
		f.attempt(j.ID, 2, "failed")
		j = f.addJob(f.s, f.q)
		l := f.claim(f.now)
		later := f.now.Add(4 * time.Second)
		if f.db.Dialect() == dbx.Postgres {
			later = time.Now().UTC().Add(4 * time.Second)
		}
		if err := f.r.Fail(ctx, f.w, l, true, &later, f.now); err != nil {
			f.t.Fatal(err)
		}
		f.attempt(j.ID, 1, "retry")
		l = f.claim(later)
		if err := f.r.Complete(ctx, f.w, l, json.RawMessage(`{"done":true}`), later); err != nil {
			f.t.Fatal(err)
		}
		f.attempt(j.ID, 2, "succeeded")
		j = f.addJob(f.s, f.q)
		l = f.claim(f.now)
		if err := f.r.Fail(ctx, f.w, l, false, nil, f.now); err != nil {
			f.t.Fatal(err)
		}
		got, err := f.r.GetJob(ctx, f.s, f.q.ID, j.ID)
		if err != nil || got.State != Failed {
			f.t.Fatalf("terminal: %v %v", got.State, err)
		}
	})
}

func TestLeaseRenewalAndExpiryUsesStoredDeadline(t *testing.T) {
	contract(t, func(f *fixture) {
		ctx := f.t.Context()
		job := f.addJob(f.s, f.q)
		if _, ok, err := f.r.Claim(ctx, f.w, []string{"absent"}, f.now, time.Minute); err != nil || ok {
			f.t.Fatalf("handler allowlist: %t %v", ok, err)
		}
		first := f.claim(f.now)
		extended := first.Until.Add(time.Minute)
		if requested, err := f.r.RenewLease(ctx, f.w, first, first.Until.Add(-time.Second), extended); requested || err != nil {
			f.t.Fatalf("renewal: %t %v", requested, err)
		}
		if err := f.r.RecoverExpired(ctx, f.w, first, first.Until, first.Until); !errors.Is(err, ErrConflict) {
			f.t.Fatalf("premature recovery: %v", err)
		}
		if err := f.r.AcknowledgeCancellation(ctx, f.w, first, first.Until); !errors.Is(err, ErrConflict) {
			f.t.Fatalf("unrequested cancel: %v", err)
		}
		if err := f.r.RecoverExpired(ctx, f.w, first, extended, extended); !errors.Is(err, ErrConflict) {
			f.t.Fatalf("caller time alone authorized early recovery: %v", err)
		}
		f.expire(first, extended)
		if err := f.r.RecoverExpired(ctx, f.w, first, extended, extended); err != nil {
			f.t.Fatal(err)
		}
		second := f.claim(extended)
		if _, err := f.r.RenewLease(ctx, f.w, first, extended, extended.Add(time.Minute)); !errors.Is(err, ErrConflict) {
			f.t.Fatalf("stale renewal: %v", err)
		}
		f.expire(second, second.Until)
		if err := f.r.RecoverExpired(ctx, f.w, second, second.Until, second.Until); err != nil {
			f.t.Fatal(err)
		}
		got, err := f.r.GetJob(ctx, f.s, f.q.ID, job.ID)
		if err != nil || got.State != DeadLetter || got.Attempts != 2 {
			f.t.Fatalf("crash exhaustion: %s attempts=%d err=%v", got.State, got.Attempts, err)
		}
		f.attempt(job.ID, 2, "expired")
	})
}

func TestQueueConcurrencyAndFairness(t *testing.T) {
	contract(t, func(f *fixture) {
		ctx := f.t.Context()
		for range 4 {
			f.addJob(f.s, f.q)
		}
		var wg sync.WaitGroup
		ch := make(chan Lease, 8)
		for range 8 {
			wg.Go(func() {
				l, ok, err := f.r.Claim(ctx, f.w, []string{"work"}, f.now, time.Minute)
				if err != nil {
					f.t.Errorf("concurrent claim: %v", err)
				} else if ok {
					ch <- l
				}
			})
		}
		wg.Wait()
		close(ch)
		if len(ch) != 1 {
			f.t.Fatalf("leased %d jobs with queue limit 1", len(ch))
		}
		q2 := f.queue(f.s, "second", 5)
		for range 3 {
			f.addJob(f.s, q2)
		}
		other := f.project()
		q3 := f.queue(other, "work", 4)
		f.addJob(other, q3)
		if l := f.claim(f.now.Add(time.Second)); l.Job.ProjectID != other.ProjectID() {
			f.t.Fatal("waiting project missed its turn")
		}
		if l := f.claim(f.now.Add(2 * time.Second)); l.Job.QueueID != q2.ID {
			f.t.Fatal("wrong eligible queue")
		}
		if _, ok, err := f.r.Claim(ctx, f.w, []string{"work"}, f.now.Add(3*time.Second), time.Minute); ok || err != nil {
			f.t.Fatalf("project limit: %t %v", ok, err)
		}
	})
}

func TestConcurrentProjectCapacityAcrossQueues(t *testing.T) {
	contract(t, func(f *fixture) {
		ctx := f.t.Context()
		for _, name := range []string{"a", "b", "c", "d"} {
			q := f.queue(f.s, name, 1)
			for range 3 {
				f.addJob(f.s, q)
			}
		}
		start := make(chan struct{})
		var wg sync.WaitGroup
		leases := make(chan Lease, 16)
		for range 16 {
			wg.Go(func() {
				<-start
				for range 3 {
					l, ok, err := f.r.Claim(ctx, f.w, []string{"work"}, f.now, time.Minute)
					if err != nil {
						f.t.Errorf("concurrent claim: %v", err)
						return
					}
					if ok {
						leases <- l
						return
					}
				}
			})
		}
		close(start)
		wg.Wait()
		close(leases)
		queues := map[string]bool{}
		for l := range leases {
			if queues[l.Job.QueueID] {
				f.t.Fatal("queue concurrency exceeded")
			}
			queues[l.Job.QueueID] = true
		}
		var active int
		if err := f.db.QueryRowContext(ctx, "SELECT count(*) FROM jobs WHERE project_id=? AND state='leased'", f.s.ProjectID()).Scan(&active); err != nil {
			f.t.Fatal(err)
		}
		if active != len(queues) || active > 2 {
			f.t.Fatalf("distinct queues = %d, active leases = %d, project cap 2", len(queues), active)
		}
		for active < 2 {
			l := f.claim(f.now)
			if queues[l.Job.QueueID] {
				f.t.Fatal("sequential claim exceeded queue limit")
			}
			queues[l.Job.QueueID] = true
			active++
		}
		if _, ok, err := f.r.Claim(ctx, f.w, []string{"work"}, f.now, time.Minute); ok || err != nil {
			f.t.Fatalf("third slot: ok=%t err=%v", ok, err)
		}
	})
}

func TestQueueWriteRollback(t *testing.T) {
	contract(t, func(f *fixture) {
		ctx := f.t.Context()
		// The fault occurs after the job has been written. Reusing its key after
		// removing the fault must insert a new job with the new payload.
		trigger := "CREATE TRIGGER reject_job AFTER INSERT ON jobs BEGIN SELECT RAISE(ABORT, 'test enqueue fault'); END"
		drop := "DROP TRIGGER reject_job"
		if f.db.Dialect() == dbx.Postgres {
			if _, err := f.db.ExecContext(ctx, `CREATE FUNCTION fail_job_insert() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RAISE EXCEPTION 'test enqueue fault'; END; $$`); err != nil {
				f.t.Fatal(err)
			}
			trigger = "CREATE TRIGGER reject_job AFTER INSERT ON jobs FOR EACH ROW EXECUTE FUNCTION fail_job_insert()"
			drop += " ON jobs"
		}
		if _, err := f.db.ExecContext(ctx, trigger); err != nil {
			f.t.Fatal(err)
		}
		req := EnqueueRequest{QueueID: f.q.ID, Handler: "work", Payload: json.RawMessage("1"), IdempotencyKey: "rollback"}
		if _, err := f.r.Enqueue(ctx, f.s, req, f.now, event("job.enqueue")); !errors.Is(err, ErrPersistence) {
			f.t.Fatalf("enqueue fault: %v", err)
		}
		if _, err := f.db.ExecContext(ctx, drop); err != nil {
			f.t.Fatal(err)
		}
		req.Payload = json.RawMessage("2")
		if _, err := f.r.Enqueue(ctx, f.s, req, f.now, event("job.enqueue")); err != nil {
			f.t.Fatal(err)
		}
		l := f.claim(f.now)
		// An inconsistent attempt history must roll back the job transition.
		if _, err := f.db.ExecContext(ctx, "DELETE FROM job_attempts WHERE project_id=? AND job_id=?", f.s.ProjectID(), l.Job.ID); err != nil {
			f.t.Fatal(err)
		}
		if err := f.r.Complete(ctx, f.w, l, nil, f.now); !errors.Is(err, ErrPersistence) {
			f.t.Fatalf("missing attempt history: %v", err)
		}
		j, err := f.r.GetJob(ctx, f.s, f.q.ID, l.Job.ID)
		if err != nil || j.State != Leased {
			f.t.Fatalf("incomplete rollback: %v %v", j.State, err)
		}
	})
}

func TestPostgresSkipsLockedJob(t *testing.T) {
	f := postgresFixture(t)
	j := f.addJob(f.s, f.q)
	f.now = f.now.Add(time.Second)
	free := f.addJob(f.s, f.q)
	tx, err := f.db.BeginWriteTx(f.t.Context())
	if err != nil {
		f.t.Fatal(err)
	}
	defer tx.Rollback()
	var locked string
	if err := tx.QueryRowContext(f.t.Context(), "SELECT id FROM jobs WHERE id=? FOR UPDATE", j.ID).Scan(&locked); err != nil {
		f.t.Fatal(err)
	}
	ctx, stop := context.WithTimeout(f.t.Context(), time.Second)
	defer stop()
	l, ok, err := f.r.Claim(ctx, f.w, []string{"work"}, f.now, time.Minute)
	if err != nil || !ok || l.Job.ID != free.ID {
		f.t.Fatalf("locked candidate: job=%s ok=%t err=%v", l.Job.ID, ok, err)
	}
}

func TestClaimLeaseClockStartsAfterContentionWait(t *testing.T) {
	contract(t, func(f *fixture) {
		f.addJob(f.s, f.q)
		ctx, cancel := context.WithTimeout(f.t.Context(), 5*time.Second)
		defer cancel()
		leaseFor := time.Minute
		advanced := f.now.Add(10 * time.Minute)
		leaseResult := make(chan struct {
			lease Lease
			ok    bool
			err   error
		}, 1)
		started := make(chan struct{}, 1)
		var release func()
		if f.db.Dialect() == dbx.SQLite {
			lock, err := f.db.BeginWriteTx(ctx)
			if err != nil {
				f.t.Fatal(err)
			}
			if _, err := lock.ExecContext(ctx, "UPDATE queue_claim_cursors SET last_claimed_at=? WHERE project_id=?", stamp(f.now), f.s.ProjectID()); err != nil {
				_ = lock.Rollback()
				f.t.Fatal(err)
			}
			release = func() { _ = lock.Rollback() }
		} else {
			// PostgreSQL claims use SKIP LOCKED for project cursors/jobs, so they
			// never wait on another claim's row lock. Exhaust the pool instead to
			// force pre-transaction contention before the claim acquires row locks.
			f.pool.SetMaxOpenConns(1)
			conn, err := f.pool.Conn(ctx)
			if err != nil {
				f.t.Fatal(err)
			}
			release = func() { _ = conn.Close() }
		}
		before := f.pool.Stats()
		go func() {
			started <- struct{}{}
			lease, ok, err := f.r.Claim(ctx, f.w, []string{"work"}, f.now, leaseFor)
			leaseResult <- struct {
				lease Lease
				ok    bool
				err   error
			}{lease, ok, err}
		}()
		<-started
		deadline := time.Now().Add(3 * time.Second)
		for time.Now().Before(deadline) {
			stats := f.pool.Stats()
			waiting := stats.WaitCount > before.WaitCount
			if f.db.Dialect() == dbx.SQLite {
				waiting = stats.InUse >= 2
			}
			if waiting {
				break
			}
			time.Sleep(5 * time.Millisecond)
		}
		stats := f.pool.Stats()
		if f.db.Dialect() == dbx.SQLite && stats.InUse < 2 {
			release()
			f.t.Fatal("SQLite claim did not contend for writer while holding a connection")
		}
		if f.db.Dialect() == dbx.Postgres && stats.WaitCount <= before.WaitCount {
			release()
			f.t.Fatal("PostgreSQL claim did not contend for the sole pool connection")
		}
		f.clock.Store(advanced.UnixMicro())
		released := time.Now()
		release()
		select {
		case result := <-leaseResult:
			if result.err != nil || !result.ok {
				f.t.Fatalf("Claim after contention: ok=%v err=%v", result.ok, result.err)
			}
			wantUntil := advanced.Add(leaseFor).Truncate(time.Microsecond)
			if f.db.Dialect() == dbx.Postgres {
				if result.lease.localDeadline.Before(released.Add(leaseFor - time.Microsecond)) {
					f.t.Fatal("deadline sampled before pool slot became available")
				}
			} else if !result.lease.Until.Equal(wantUntil) {
				f.t.Fatalf("lease expiry = %s, want full duration from lock acquisition %s", result.lease.Until, wantUntil)
			}
		case <-ctx.Done():
			f.t.Fatal("Claim remained blocked after contention was released")
		}
	})
}
