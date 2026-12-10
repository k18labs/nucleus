package queues

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/k18labs/nucleus/internal/identity"
)

func reviewWorker(t *testing.T, repo Repository, clock func() time.Time, handler Handler) *Worker {
	t.Helper()
	var registry Registry
	if err := registry.Register("work", handler); err != nil {
		t.Fatal(err)
	}
	svc, err := NewService(repo, &registry, Limits{1024, 1024}, clock, func(time.Duration) time.Duration { return 0 })
	if err != nil {
		t.Fatal(err)
	}
	cfg := WorkerConfig{Workers: 1, ProjectConcurrencyLimit: 2, LeaseDuration: 3 * time.Second, PollInterval: 10 * time.Millisecond, RecoveryBatchSize: 300, ShutdownGrace: time.Second, MaxPayloadBytes: 1024, MaxResultBytes: 1024}
	w, err := NewWorker(repo, svc, &registry, cfg, clock)
	if err != nil {
		t.Fatal(err)
	}
	return w
}

func TestPostgresLeaseSurvivesWorkerClockSkew(t *testing.T) {
	f := postgresFixture(t)
	// The job is due for both callers before exercising their lease clocks.
	f.now = time.Now().Add(-time.Minute)
	ctx := t.Context()
	q, err := f.r.RegisterQueue(ctx, f.s, Queue{Name: "single", ConcurrencyLimit: 1, RetryPolicy: RetryPolicy{MaxAttempts: 1, InitialBackoff: time.Second, MaxBackoff: time.Second}}, f.now)
	if err != nil {
		t.Fatal(err)
	}
	job := f.addJob(f.s, q)
	slow := func() time.Time { return time.Now().Add(-4 * time.Second) }
	fast := func() time.Time { return time.Now().Add(4 * time.Second) }
	owner := f.r.(*repository)
	owner.clock = slow
	peerRepo, err := NewRepository(f.db, 2)
	if err != nil {
		t.Fatal(err)
	}
	peerRepo.(*repository).clock = fast
	peer := reviewWorker(t, peerRepo, fast, noWork)
	var before time.Time
	if err := f.db.QueryRowContext(ctx, "SELECT pg_catalog.clock_timestamp()").Scan(&before); err != nil {
		t.Fatal(err)
	}
	lease, ok, err := owner.Claim(ctx, f.w, []string{"work"}, slow(), 3*time.Second)
	if err != nil || !ok || lease.Until.Before(before.Add(3*time.Second)) {
		t.Fatalf("shared lease start: %v %v %v", lease.Until, ok, err)
	}
	now := slow()
	if stop, err := owner.RenewLease(ctx, f.w, lease, now, now.Add(3*time.Second)); err != nil || stop {
		t.Fatalf("renew: %t %v", stop, err)
	}
	if expired, err := peerRepo.ListExpired(ctx, f.w, fast(), 1); err != nil || len(expired) != 0 {
		t.Fatalf("fast host discovered an active lease: %d %v", len(expired), err)
	}
	if err := peerRepo.RecoverExpired(ctx, f.w, lease, fast(), fast()); !errors.Is(err, ErrConflict) {
		t.Fatalf("fast host recovered active lease: %v", err)
	}
	peer.recoverBatch(ctx, f.w)
	if err := owner.Complete(ctx, f.w, lease, nil, slow()); err != nil {
		t.Fatal(err)
	}
	got, err := owner.GetJob(ctx, f.s, q.ID, job.ID)
	if err != nil || got.State != Succeeded || got.Attempts != 1 {
		t.Fatalf("single allowed attempt: %+v %v", got, err)
	}
	f.attempt(job.ID, 1, "succeeded")
}

// Hold the renewal beyond its context deadline to exercise the independent
// handler watchdog even when a driver is slow to return from cancellation.
type stalledRenewal struct {
	Repository
	deadline chan time.Time
	release  chan struct{}
}

func (r *stalledRenewal) RenewLease(ctx context.Context, _ WorkerScope, _ Lease, _, _ time.Time) (bool, error) {
	deadline, _ := ctx.Deadline()
	r.deadline <- deadline
	<-r.release
	return false, ctx.Err()
}
func TestStalledRenewalCancelsHandlerAtConfirmedDeadline(t *testing.T) {
	contract(t, func(f *fixture) {
		repo := &stalledRenewal{f.r, make(chan time.Time, 1), make(chan struct{})}
		cancelled := make(chan time.Time, 1)
		w := reviewWorker(f.t, repo, time.Now, func(ctx context.Context, _ identity.ProjectScope, _ json.RawMessage) (json.RawMessage, error) {
			<-ctx.Done()
			cancelled <- time.Now()
			return nil, ctx.Err()
		})
		f.addJob(f.s, f.q)
		lease, ok, err := repo.Claim(f.t.Context(), f.w, []string{"work"}, f.now, w.cfg.LeaseDuration)
		if err != nil || !ok {
			f.t.Fatal("claim failed", err)
		}
		done := make(chan struct{})
		ctx, cancel := context.WithCancel(f.t.Context())
		go func() { w.execute(ctx, f.w, lease); close(done) }()
		defer func() { cancel(); close(repo.release); <-done }()
		select {
		case deadline := <-repo.deadline:
			if !deadline.Equal(lease.localDeadline) {
				f.t.Fatal("renewal deadline differs from confirmed lease")
			}
		case <-time.After(2 * time.Second):
			f.t.Fatal("renewal did not start")
		}
		select {
		case observed := <-cancelled:
			if observed.Before(lease.localDeadline) || observed.Sub(lease.localDeadline) > 500*time.Millisecond {
				f.t.Fatalf("handler cancellation offset %v", observed.Sub(lease.localDeadline))
			}
		case <-time.After(time.Until(lease.localDeadline) + time.Second):
			f.t.Fatal("handler outlived stalled renewal")
		}
	})
}

func TestWorkerContainsHandlerPanic(t *testing.T) {
	contract(t, func(f *fixture) {
		const secret = "private panic value"
		calls := 0
		w := reviewWorker(f.t, f.r, time.Now, func(context.Context, identity.ProjectScope, json.RawMessage) (json.RawMessage, error) {
			calls++
			if calls == 1 {
				panic(secret)
			}
			return json.RawMessage("42"), nil
		})
		var logs bytes.Buffer
		w.logger = slog.New(slog.NewTextHandler(&logs, nil))
		previous := slog.Default()
		slog.SetDefault(w.logger)
		defer slog.SetDefault(previous)
		for i, want := range []State{Failed, Succeeded} {
			job := f.addJob(f.s, f.q)
			l := f.claim(f.now)
			w.execute(f.t.Context(), f.w, l)
			got, err := f.r.GetJob(f.t.Context(), f.s, f.q.ID, job.ID)
			if err != nil || got.State != want || got.Attempts != 1 || (i == 0 && len(got.Result) > 0) {
				f.t.Fatalf("job %d state %s, attempts %d, error %v", i, got.State, got.Attempts, err)
			}
			f.attempt(job.ID, 1, string(want))
		}
		if strings.Contains(logs.String(), secret) {
			f.t.Fatal("logged handler panic")
		}
	})
}

type recoveryFixture struct {
	Repository
	leases  []Lease
	sizes   []int
	err     error
	listErr error
	cancel  context.CancelFunc
	claims  int
}

func (r *recoveryFixture) Claim(context.Context, WorkerScope, []string, time.Time, time.Duration) (Lease, bool, error) {
	r.claims++
	if r.claims == 2 {
		r.cancel()
	}
	return Lease{}, false, r.err
}
func (r *recoveryFixture) ListExpired(_ context.Context, _ WorkerScope, _ time.Time, n int) ([]Lease, error) {
	r.sizes = append(r.sizes, n)
	if r.listErr != nil {
		return nil, r.listErr
	}
	return r.leases[:min(n, len(r.leases))], nil
}
func (r *recoveryFixture) RecoverExpired(_ context.Context, _ WorkerScope, l Lease, _, _ time.Time) error {
	if r.err != nil {
		return r.err
	}
	if len(r.leases) == 0 || r.leases[0].Job.ID != l.Job.ID {
		return ErrConflict
	}
	r.leases = r.leases[1:]
	return nil
}
func TestRecoveryBudgetAcrossPages(t *testing.T) {
	r := &recoveryFixture{leases: make([]Lease, 301)}
	for i := range r.leases {
		r.leases[i].Job.ID = strconv.Itoa(i)
		r.leases[i].Job.CancelRequested = true
	}
	w := reviewWorker(t, r, time.Now, noWork)
	w.recoverBatch(t.Context(), newWorkerScope())
	if !reflect.DeepEqual(r.sizes, []int{256, 44}) || len(r.leases) != 1 || r.leases[0].Job.ID != "300" {
		t.Fatalf("requests %v, remaining %d", r.sizes, len(r.leases))
	}
	w.recoverBatch(t.Context(), newWorkerScope())
	if len(r.leases) != 0 || !reflect.DeepEqual(r.sizes, []int{256, 44, 256}) {
		t.Fatalf("next poll: requests %v, remaining %d", r.sizes, len(r.leases))
	}
}
func TestWorkerReportsRedactedPersistenceFaults(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	private := errors.New("private payload or database error")
	r := &recoveryFixture{leases: []Lease{{Job: Job{CancelRequested: true}}}, err: private, listErr: private, cancel: cancel}
	w := reviewWorker(t, r, time.Now, noWork)
	var logs bytes.Buffer
	w.logger = slog.New(slog.NewTextHandler(&logs, nil))
	w.claimLoop(ctx)
	w.recoverBatch(t.Context(), newWorkerScope())
	r.listErr = nil
	for range 2 {
		w.recoverBatch(t.Context(), newWorkerScope())
	}
	for _, op := range []string{"claim", "list_expired", "recover_expired"} {
		if strings.Count(logs.String(), "operation="+op) != 1 {
			t.Fatalf("expected one log for %s", op)
		}
	}
	if strings.Contains(logs.String(), private.Error()) {
		t.Fatal("raw error logged")
	}
	logs.Reset()
	w.nextFaultLog = make(map[string]time.Time)
	r.err = ErrConflict
	w.recoverBatch(t.Context(), newWorkerScope())
	if logs.Len() != 0 {
		t.Fatal("logged expected stale token")
	}
}
