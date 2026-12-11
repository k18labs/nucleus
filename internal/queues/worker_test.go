package queues

import (
	"context"
	"encoding/json"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/k18labs/nucleus/internal/audit"
	"github.com/k18labs/nucleus/internal/identity"
)

func TestNewWorkerRejectsInvalidDependenciesAndBounds(t *testing.T) {
	registry := &Registry{}
	service, _ := NewService(&repository{}, registry, Limits{1, 1}, time.Now, func(d time.Duration) time.Duration { return d })
	cfg := WorkerConfig{Workers: 1, ProjectConcurrencyLimit: 1, LeaseDuration: 3 * time.Second, PollInterval: 10 * time.Millisecond, RecoveryBatchSize: 1, ShutdownGrace: time.Second, MaxPayloadBytes: 1, MaxResultBytes: 1}
	for _, tc := range []struct {
		name     string
		repo     Repository
		service  *Service
		registry *Registry
		cfg      WorkerConfig
		clock    func() time.Time
	}{
		{"nil repository", nil, service, registry, cfg, time.Now},
		{"nil service", &repository{}, nil, registry, cfg, time.Now},
		{"nil registry", &repository{}, service, nil, cfg, time.Now},
		{"mismatched registry", &repository{}, service, &Registry{}, cfg, time.Now},
		{"nil clock", &repository{}, service, registry, cfg, nil},
		{"invalid config", &repository{}, service, registry, WorkerConfig{}, time.Now},
		{"payload limit mismatch", &repository{}, service, registry, WorkerConfig{Workers: 1, ProjectConcurrencyLimit: 1, LeaseDuration: 3 * time.Second, PollInterval: 10 * time.Millisecond, RecoveryBatchSize: 1, ShutdownGrace: time.Second, MaxPayloadBytes: 2, MaxResultBytes: 1}, time.Now},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := NewWorker(tc.repo, tc.service, tc.registry, tc.cfg, tc.clock); !errors.Is(err, ErrInvalid) {
				t.Fatalf("NewWorker error = %v", err)
			}
		})
	}
}

func TestWorkerBoundsConcurrentHandlersAndStops(t *testing.T) {
	contract(t, func(f *fixture) {
		started := make(chan struct{}, 2)
		release := make(chan struct{})
		var active, maximum atomic.Int32
		var registry Registry
		if err := registry.Register("work", func(ctx context.Context, _ identity.ProjectScope, _ json.RawMessage) (json.RawMessage, error) {
			current := active.Add(1)
			for old := maximum.Load(); current > old && !maximum.CompareAndSwap(old, current); old = maximum.Load() {
			}
			started <- struct{}{}
			defer active.Add(-1)
			select {
			case <-release:
				return json.RawMessage(`{"ok":true}`), nil
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}); err != nil {
			f.t.Fatal(err)
		}
		service, err := NewService(f.r, &registry, Limits{1024, 1024}, func() time.Time { return f.now }, func(d time.Duration) time.Duration { return d })
		if err != nil {
			f.t.Fatal(err)
		}
		ctx := audit.WithRequestID(f.t.Context(), uuid.NewString())
		jobs := make([]Job, 0, 2)
		for i := 0; i < 2; i++ {
			job, err := service.Enqueue(ctx, f.s, EnqueueRequest{QueueID: f.q.ID, Handler: "work", Payload: json.RawMessage(`{}`)})
			if err != nil {
				f.t.Fatal(err)
			}
			jobs = append(jobs, job)
		}
		cfg := WorkerConfig{Workers: 1, ProjectConcurrencyLimit: 2, LeaseDuration: 3 * time.Second, PollInterval: 10 * time.Millisecond, RecoveryBatchSize: 10, ShutdownGrace: time.Second, MaxPayloadBytes: 1024, MaxResultBytes: 1024}
		worker, err := NewWorker(f.r, service, &registry, cfg, time.Now)
		if err != nil {
			f.t.Fatal(err)
		}
		runCtx, cancel := context.WithCancel(f.t.Context())
		runDone := make(chan struct{})
		go func() { _ = worker.Run(runCtx); close(runDone) }()
		select {
		case <-started:
		case <-time.After(3 * time.Second):
			f.t.Fatal("first handler did not start")
		}
		if stats := worker.Stats(); stats.Active != 1 || stats.Limit != 1 || !stats.Running {
			f.t.Fatalf("worker saturation stats while handler blocked = %+v", stats)
		}
		select {
		case <-started:
			f.t.Fatal("worker exceeded its handler concurrency")
		case <-time.After(50 * time.Millisecond):
		}
		release <- struct{}{}
		select {
		case <-started:
		case <-time.After(3 * time.Second):
			f.t.Fatal("second handler did not start")
		}
		release <- struct{}{}
		deadline := time.Now().Add(3 * time.Second)
		allSucceeded := false
		for time.Now().Before(deadline) {
			succeeded := 0
			for _, queued := range jobs {
				current, err := f.r.GetJob(f.t.Context(), f.s, f.q.ID, queued.ID)
				if err == nil && current.State == Succeeded {
					succeeded++
				}
			}
			if succeeded == 2 {
				allSucceeded = true
				break
			}
			time.Sleep(10 * time.Millisecond)
		}
		if !allSucceeded {
			f.t.Fatal("worker did not complete both jobs")
		}
		if maximum.Load() != 1 {
			f.t.Fatalf("maximum active handlers = %d, want 1", maximum.Load())
		}
		cancel()
		select {
		case <-runDone:
		case <-time.After(2 * time.Second):
			f.t.Fatal("worker did not stop")
		}
		if stats := worker.Stats(); stats.Active != 0 || stats.Running {
			f.t.Fatalf("worker stats after stop = %+v", stats)
		}
	})
}

func TestWorkerRecoversExpiredLease(t *testing.T) {
	contract(t, func(f *fixture) {
		f.now = time.Now().UTC()
		f.clock.Store(f.now.UnixMicro())
		job := f.addJob(f.s, f.q)
		lease, ok, err := f.r.Claim(f.t.Context(), f.w, []string{"work"}, f.now, 3*time.Second)
		if err != nil || !ok || lease.Job.ID != job.ID {
			f.t.Fatalf("Claim() = %#v, %v, %v", lease, ok, err)
		}
		advanced := time.Now().Add(4 * time.Second).UTC()
		f.expire(lease, advanced)
		observed := make(chan ExecutionInfo, 1)
		registry := &Registry{}
		if err := registry.Register("work", func(ctx context.Context, _ identity.ProjectScope, _ json.RawMessage) (json.RawMessage, error) {
			info, ok := ExecutionInfoFromContext(ctx)
			if !ok {
				return nil, errors.New("queue execution identity missing")
			}
			observed <- info
			return json.RawMessage(`{"recovered":true}`), nil
		}); err != nil {
			f.t.Fatal(err)
		}
		service, err := NewService(f.r, registry, Limits{1024, 1024}, func() time.Time { return advanced }, func(d time.Duration) time.Duration { return 0 })
		if err != nil {
			f.t.Fatal(err)
		}
		cfg := WorkerConfig{Workers: 1, ProjectConcurrencyLimit: 2, LeaseDuration: 3 * time.Second, PollInterval: 10 * time.Millisecond, RecoveryBatchSize: 10, ShutdownGrace: time.Second, MaxPayloadBytes: 1024, MaxResultBytes: 1024}
		worker, err := NewWorker(f.r, service, registry, cfg, func() time.Time { return advanced })
		if err != nil {
			f.t.Fatal(err)
		}
		runCtx, cancel := context.WithCancel(f.t.Context())
		done := make(chan struct{})
		go func() { _ = worker.Run(runCtx); close(done) }()
		deadline := time.Now().Add(3 * time.Second)
		var execution ExecutionInfo
		select {
		case execution = <-observed:
		case <-time.After(3 * time.Second):
			cancel()
			<-done
			f.t.Fatal("recovered handler did not receive execution identity")
		}
		if execution.JobID != job.ID || execution.Attempt != 2 {
			cancel()
			<-done
			f.t.Fatalf("recovered execution identity = %+v, want job %s attempt 2", execution, job.ID)
		}
		for time.Now().Before(deadline) {
			got, err := f.r.GetJob(f.t.Context(), f.s, f.q.ID, job.ID)
			if err == nil && got.State == Succeeded {
				break
			}
			time.Sleep(10 * time.Millisecond)
		}
		got, err := f.r.GetJob(f.t.Context(), f.s, f.q.ID, job.ID)
		if err != nil || got.State != Succeeded {
			cancel()
			<-done
			f.t.Fatalf("recovered job = %+v, %v", got, err)
		}
		cancel()
		select {
		case <-done:
		case <-time.After(2 * time.Second):
			f.t.Fatal("worker did not stop")
		}
	})
}

func TestWorkerProvidesStableJobIdentityAcrossRetries(t *testing.T) {
	contract(t, func(f *fixture) {
		f.now = time.Now().UTC()
		f.clock.Store(f.now.UnixMicro())
		observed := make(chan ExecutionInfo, 2)
		var calls atomic.Int32
		var registry Registry
		if err := registry.Register("work", func(ctx context.Context, _ identity.ProjectScope, _ json.RawMessage) (json.RawMessage, error) {
			info, ok := ExecutionInfoFromContext(ctx)
			if !ok {
				return nil, errors.New("queue execution identity missing")
			}
			observed <- info
			if calls.Add(1) == 1 {
				return nil, privateHandlerError{retryable: true}
			}
			return json.RawMessage(`{"ok":true}`), nil
		}); err != nil {
			f.t.Fatal(err)
		}
		service, err := NewService(f.r, &registry, Limits{1024, 1024}, time.Now, func(time.Duration) time.Duration { return 0 })
		if err != nil {
			f.t.Fatal(err)
		}
		job, err := service.Enqueue(audit.WithRequestID(f.t.Context(), uuid.NewString()), f.s, EnqueueRequest{QueueID: f.q.ID, Handler: "work", Payload: json.RawMessage(`{}`)})
		if err != nil {
			f.t.Fatal(err)
		}
		cfg := WorkerConfig{Workers: 1, ProjectConcurrencyLimit: 2, LeaseDuration: 3 * time.Second, PollInterval: 10 * time.Millisecond, RecoveryBatchSize: 10, ShutdownGrace: time.Second, MaxPayloadBytes: 1024, MaxResultBytes: 1024}
		worker, err := NewWorker(f.r, service, &registry, cfg, time.Now)
		if err != nil {
			f.t.Fatal(err)
		}
		runCtx, cancel := context.WithCancel(f.t.Context())
		done := make(chan struct{})
		go func() { _ = worker.Run(runCtx); close(done) }()
		defer cancel()
		var attempts [2]ExecutionInfo
		for i := range attempts {
			select {
			case attempts[i] = <-observed:
			case <-time.After(3 * time.Second):
				f.t.Fatal("handler retry did not receive execution identity")
			}
		}
		if attempts[0] != (ExecutionInfo{JobID: job.ID, Attempt: 1}) || attempts[1] != (ExecutionInfo{JobID: job.ID, Attempt: 2}) {
			f.t.Fatalf("retry execution identities = %+v, want stable job ID %s with attempts 1 and 2", attempts, job.ID)
		}
		deadline := time.Now().Add(3 * time.Second)
		for time.Now().Before(deadline) {
			got, err := f.r.GetJob(f.t.Context(), f.s, f.q.ID, job.ID)
			if err == nil && got.State == Succeeded {
				break
			}
			time.Sleep(10 * time.Millisecond)
		}
		got, err := f.r.GetJob(f.t.Context(), f.s, f.q.ID, job.ID)
		if err != nil || got.State != Succeeded {
			f.t.Fatalf("retried job = %+v, %v", got, err)
		}
		cancel()
		select {
		case <-done:
		case <-time.After(2 * time.Second):
			f.t.Fatal("worker did not stop")
		}
	})
}

type observedRenewalRepository struct {
	Repository
	renewed chan struct{}
}

func (r *observedRenewalRepository) RenewLease(ctx context.Context, scope WorkerScope, lease Lease, now, until time.Time) (bool, error) {
	cancelRequested, err := r.Repository.RenewLease(ctx, scope, lease, now, until)
	r.renewed <- struct{}{}
	return cancelRequested, err
}

func TestWorkerRenewsLeaseWhileHandlerRuns(t *testing.T) {
	contract(t, func(f *fixture) {
		started := make(chan struct{}, 2)
		release := make(chan struct{})
		var registry Registry
		if err := registry.Register("work", func(context.Context, identity.ProjectScope, json.RawMessage) (json.RawMessage, error) {
			started <- struct{}{}
			<-release
			return nil, nil
		}); err != nil {
			f.t.Fatal(err)
		}
		clock := func() time.Time { return time.UnixMicro(f.clock.Load()).UTC() }
		observed := &observedRenewalRepository{Repository: f.r, renewed: make(chan struct{}, 8)}
		service, err := NewService(f.r, &registry, Limits{1024, 1024}, clock, func(d time.Duration) time.Duration { return d })
		if err != nil {
			f.t.Fatal(err)
		}
		job, err := service.Enqueue(audit.WithRequestID(f.t.Context(), uuid.NewString()), f.s, EnqueueRequest{QueueID: f.q.ID, Handler: "work", Payload: json.RawMessage(`{}`)})
		if err != nil {
			f.t.Fatal(err)
		}
		leaseDuration := 3 * time.Second
		cfg := WorkerConfig{Workers: 2, ProjectConcurrencyLimit: 2, LeaseDuration: leaseDuration, PollInterval: 10 * time.Millisecond, RecoveryBatchSize: 10, ShutdownGrace: time.Second, MaxPayloadBytes: 1024, MaxResultBytes: 1024}
		worker, err := NewWorker(observed, service, &registry, cfg, clock)
		if err != nil {
			f.t.Fatal(err)
		}
		runCtx, cancel := context.WithCancel(f.t.Context())
		done := make(chan struct{})
		go func() { _ = worker.Run(runCtx); close(done) }()
		select {
		case <-started:
		case <-time.After(3 * time.Second):
			cancel()
			f.t.Fatal("handler did not start")
		}
		for i := 0; i < 3; i++ {
			f.clock.Add((2 * time.Second).Microseconds())
			select {
			case <-observed.renewed:
			case <-time.After(2 * time.Second):
				cancel()
				close(release)
				<-done
				f.t.Fatal("lease heartbeat did not renew")
			}
		}
		current := clock()
		if !current.After(f.now.Add(leaseDuration)) {
			cancel()
			close(release)
			<-done
			f.t.Fatalf("test clock %s did not pass initial lease expiry", current)
		}
		expired, err := f.r.ListExpired(f.t.Context(), f.w, current, 10)
		if err != nil || len(expired) != 0 {
			cancel()
			close(release)
			<-done
			f.t.Fatalf("renewed lease appears expired: %d leases, %v", len(expired), err)
		}
		select {
		case <-started:
			cancel()
			close(release)
			<-done
			f.t.Fatal("worker duplicated work after original lease deadline")
		default:
		}
		close(release)
		deadline := time.Now().Add(2 * time.Second)
		for time.Now().Before(deadline) {
			got, err := f.r.GetJob(f.t.Context(), f.s, f.q.ID, job.ID)
			if err == nil && got.State == Succeeded {
				break
			}
			time.Sleep(10 * time.Millisecond)
		}
		got, err := f.r.GetJob(f.t.Context(), f.s, f.q.ID, job.ID)
		if err != nil || got.State != Succeeded {
			cancel()
			<-done
			f.t.Fatalf("renewed job = %+v, %v", got, err)
		}
		cancel()
		select {
		case <-done:
		case <-time.After(2 * time.Second):
			f.t.Fatal("worker did not stop")
		}
	})
}

func TestWorkerAcknowledgesPersistedCancellation(t *testing.T) {
	contract(t, func(f *fixture) {
		started := make(chan struct{}, 1)
		var registry Registry
		if err := registry.Register("work", func(ctx context.Context, _ identity.ProjectScope, _ json.RawMessage) (json.RawMessage, error) {
			close(started)
			<-ctx.Done()
			return nil, ctx.Err()
		}); err != nil {
			f.t.Fatal(err)
		}
		service, err := NewService(f.r, &registry, Limits{1024, 1024}, time.Now, func(d time.Duration) time.Duration { return d })
		if err != nil {
			f.t.Fatal(err)
		}
		job, err := service.Enqueue(audit.WithRequestID(f.t.Context(), uuid.NewString()), f.s, EnqueueRequest{QueueID: f.q.ID, Handler: "work", Payload: json.RawMessage(`{}`)})
		if err != nil {
			f.t.Fatal(err)
		}
		cfg := WorkerConfig{Workers: 1, ProjectConcurrencyLimit: 2, LeaseDuration: 3 * time.Second, PollInterval: 10 * time.Millisecond, RecoveryBatchSize: 10, ShutdownGrace: time.Second, MaxPayloadBytes: 1024, MaxResultBytes: 1024}
		worker, err := NewWorker(f.r, service, &registry, cfg, time.Now)
		if err != nil {
			f.t.Fatal(err)
		}
		runCtx, cancel := context.WithCancel(f.t.Context())
		defer cancel()
		done := make(chan struct{})
		go func() { _ = worker.Run(runCtx); close(done) }()
		select {
		case <-started:
		case <-time.After(3 * time.Second):
			f.t.Fatal("handler did not start")
		}
		if _, err := service.CancelJob(audit.WithRequestID(f.t.Context(), uuid.NewString()), f.s, f.q.ID, job.ID); err != nil {
			f.t.Fatal(err)
		}
		deadline := time.Now().Add(3 * time.Second)
		for time.Now().Before(deadline) {
			got, err := f.r.GetJob(f.t.Context(), f.s, f.q.ID, job.ID)
			if err == nil && got.State == Cancelled {
				break
			}
			time.Sleep(10 * time.Millisecond)
		}
		got, err := f.r.GetJob(f.t.Context(), f.s, f.q.ID, job.ID)
		if err != nil || got.State != Cancelled {
			f.t.Fatalf("cancelled job = %+v, %v", got, err)
		}
		cancel()
		select {
		case <-done:
		case <-time.After(2 * time.Second):
			f.t.Fatal("worker did not stop")
		}
	})
}

func TestWorkerShutdownGraceLeavesUnresponsiveLeaseForRecovery(t *testing.T) {
	contract(t, func(f *fixture) {
		started := make(chan struct{}, 1)
		release := make(chan struct{})
		var registry Registry
		if err := registry.Register("work", func(context.Context, identity.ProjectScope, json.RawMessage) (json.RawMessage, error) {
			started <- struct{}{}
			<-release
			return nil, nil
		}); err != nil {
			f.t.Fatal(err)
		}
		service, err := NewService(f.r, &registry, Limits{1024, 1024}, time.Now, func(d time.Duration) time.Duration { return d })
		if err != nil {
			f.t.Fatal(err)
		}
		job, err := service.Enqueue(audit.WithRequestID(f.t.Context(), uuid.NewString()), f.s, EnqueueRequest{QueueID: f.q.ID, Handler: "work", Payload: json.RawMessage(`{}`)})
		if err != nil {
			f.t.Fatal(err)
		}
		cfg := WorkerConfig{Workers: 1, ProjectConcurrencyLimit: 2, LeaseDuration: 3 * time.Second, PollInterval: 10 * time.Millisecond, RecoveryBatchSize: 10, ShutdownGrace: 25 * time.Millisecond, MaxPayloadBytes: 1024, MaxResultBytes: 1024}
		worker, err := NewWorker(f.r, service, &registry, cfg, time.Now)
		if err != nil {
			f.t.Fatal(err)
		}
		runCtx, cancel := context.WithCancel(f.t.Context())
		done := make(chan struct{})
		go func() { _ = worker.Run(runCtx); close(done) }()
		select {
		case <-started:
		case <-time.After(3 * time.Second):
			cancel()
			close(release)
			f.t.Fatal("handler did not start")
		}
		cancel()
		select {
		case <-done:
		case <-time.After(500 * time.Millisecond):
			close(release)
			f.t.Fatal("shutdown exceeded configured grace")
		}
		got, err := f.r.GetJob(f.t.Context(), f.s, f.q.ID, job.ID)
		if err != nil || got.State != Leased {
			close(release)
			f.t.Fatalf("unfinished work state = %s, %v; want leased for expiry recovery", got.State, err)
		}
		close(release)
	})
}

type renewalBarrierRepository struct {
	Repository
	started chan struct{}
}

func (r *renewalBarrierRepository) RenewLease(ctx context.Context, scope WorkerScope, lease Lease, now, until time.Time) (bool, error) {
	r.started <- struct{}{}
	<-ctx.Done()
	return false, ctx.Err()
}

type completeBarrierRepository struct {
	Repository
	entered chan struct{}
	proceed chan struct{}
}

func (r *completeBarrierRepository) Complete(ctx context.Context, scope WorkerScope, lease Lease, result json.RawMessage, now time.Time) error {
	r.entered <- struct{}{}
	select {
	case <-r.proceed:
	case <-ctx.Done():
		return ctx.Err()
	}
	return r.Repository.Complete(ctx, scope, lease, result, now)
}

func TestWorkerCompletesWhenHandlerFinishesDuringRenewal(t *testing.T) {
	contract(t, func(f *fixture) {
		renewals := &renewalBarrierRepository{Repository: f.r, started: make(chan struct{}, 4)}
		var registry Registry
		if err := registry.Register("work", func(context.Context, identity.ProjectScope, json.RawMessage) (json.RawMessage, error) {
			<-renewals.started
			return json.RawMessage(`{"done":true}`), nil
		}); err != nil {
			f.t.Fatal(err)
		}
		service, err := NewService(f.r, &registry, Limits{1024, 1024}, time.Now, func(d time.Duration) time.Duration { return d })
		if err != nil {
			f.t.Fatal(err)
		}
		jobs := make([]Job, 0, 3)
		for range 3 {
			job, err := service.Enqueue(audit.WithRequestID(f.t.Context(), uuid.NewString()), f.s, EnqueueRequest{QueueID: f.q.ID, Handler: "work", Payload: json.RawMessage(`{}`)})
			if err != nil {
				f.t.Fatal(err)
			}
			jobs = append(jobs, job)
		}
		cfg := WorkerConfig{Workers: 1, ProjectConcurrencyLimit: 2, LeaseDuration: 3 * time.Second, PollInterval: 10 * time.Millisecond, RecoveryBatchSize: 10, ShutdownGrace: time.Second, MaxPayloadBytes: 1024, MaxResultBytes: 1024}
		worker, err := NewWorker(renewals, service, &registry, cfg, time.Now)
		if err != nil {
			f.t.Fatal(err)
		}
		runCtx, cancel := context.WithCancel(f.t.Context())
		done := make(chan struct{})
		go func() { _ = worker.Run(runCtx); close(done) }()
		deadline := time.Now().Add(6 * time.Second)
		for time.Now().Before(deadline) {
			succeeded := 0
			for _, job := range jobs {
				got, err := f.r.GetJob(f.t.Context(), f.s, f.q.ID, job.ID)
				if err == nil && got.State == Succeeded {
					succeeded++
				}
			}
			if succeeded == len(jobs) {
				break
			}
			time.Sleep(10 * time.Millisecond)
		}
		for _, job := range jobs {
			got, err := f.r.GetJob(f.t.Context(), f.s, f.q.ID, job.ID)
			if err != nil || got.State != Succeeded {
				cancel()
				<-done
				f.t.Fatalf("completion during renewal: state=%s err=%v", got.State, err)
			}
		}
		cancel()
		select {
		case <-done:
		case <-time.After(2 * time.Second):
			f.t.Fatal("worker did not stop")
		}
	})
}

func TestWorkerAcknowledgesCancellationRacingCompletion(t *testing.T) {
	contract(t, func(f *fixture) {
		barrier := &completeBarrierRepository{Repository: f.r, entered: make(chan struct{}, 1), proceed: make(chan struct{})}
		var registry Registry
		if err := registry.Register("work", func(context.Context, identity.ProjectScope, json.RawMessage) (json.RawMessage, error) {
			return nil, nil
		}); err != nil {
			f.t.Fatal(err)
		}
		service, err := NewService(f.r, &registry, Limits{1024, 1024}, time.Now, func(d time.Duration) time.Duration { return d })
		if err != nil {
			f.t.Fatal(err)
		}
		job, err := service.Enqueue(audit.WithRequestID(f.t.Context(), uuid.NewString()), f.s, EnqueueRequest{QueueID: f.q.ID, Handler: "work", Payload: json.RawMessage(`{}`)})
		if err != nil {
			f.t.Fatal(err)
		}
		cfg := WorkerConfig{Workers: 1, ProjectConcurrencyLimit: 2, LeaseDuration: 3 * time.Second, PollInterval: 10 * time.Millisecond, RecoveryBatchSize: 10, ShutdownGrace: time.Second, MaxPayloadBytes: 1024, MaxResultBytes: 1024}
		worker, err := NewWorker(barrier, service, &registry, cfg, time.Now)
		if err != nil {
			f.t.Fatal(err)
		}
		runCtx, cancel := context.WithCancel(f.t.Context())
		defer cancel()
		done := make(chan struct{})
		go func() { _ = worker.Run(runCtx); close(done) }()
		select {
		case <-barrier.entered:
		case <-time.After(3 * time.Second):
			f.t.Fatal("worker did not enter completion")
		}
		if _, err := service.CancelJob(audit.WithRequestID(f.t.Context(), uuid.NewString()), f.s, f.q.ID, job.ID); err != nil {
			f.t.Fatal(err)
		}
		close(barrier.proceed)
		deadline := time.Now().Add(3 * time.Second)
		for time.Now().Before(deadline) {
			got, err := f.r.GetJob(f.t.Context(), f.s, f.q.ID, job.ID)
			if err == nil && got.State == Cancelled {
				break
			}
			time.Sleep(10 * time.Millisecond)
		}
		got, err := f.r.GetJob(f.t.Context(), f.s, f.q.ID, job.ID)
		if err != nil || got.State != Cancelled {
			f.t.Fatalf("completion-racing cancellation = %+v, %v", got, err)
		}
		cancel()
		select {
		case <-done:
		case <-time.After(2 * time.Second):
			f.t.Fatal("worker did not stop")
		}
	})
}
