package queues

import (
	"context"
	"errors"
	"log/slog"
	"sort"
	"sync"
	"sync/atomic"
	"time"

	"github.com/k18labs/nucleus/internal/identity"
)

const (
	minLeaseDuration = 3 * time.Second
	maxLeaseDuration = 24 * time.Hour
)

// WorkerConfig contains validated bounds for all queue runtime activity.
type WorkerConfig struct {
	Workers                 int
	ProjectConcurrencyLimit int
	LeaseDuration           time.Duration
	PollInterval            time.Duration
	RecoveryBatchSize       int
	ShutdownGrace           time.Duration
	MaxPayloadBytes         int
	MaxResultBytes          int
}

func (c WorkerConfig) Validate() error {
	if c.Workers < 1 || c.Workers > 128 || c.ProjectConcurrencyLimit < 1 || c.ProjectConcurrencyLimit > 4096 ||
		c.LeaseDuration < minLeaseDuration || c.LeaseDuration > maxLeaseDuration ||
		c.PollInterval < 10*time.Millisecond || c.PollInterval > 30*time.Second ||
		c.RecoveryBatchSize < 1 || c.RecoveryBatchSize > 1000 ||
		c.ShutdownGrace < 0 || c.ShutdownGrace > 5*time.Minute ||
		c.MaxPayloadBytes < 1 || c.MaxPayloadBytes > 1<<20 || c.MaxResultBytes < 1 || c.MaxResultBytes > 1<<20 {
		return ErrInvalid
	}
	return nil
}

// Worker claims and executes only handlers registered by trusted nucleus code.
type Worker struct {
	faultMu      sync.Mutex
	nextFaultLog map[string]time.Time
	logger       *slog.Logger
	repo         Repository
	service      *Service
	registry     *Registry
	cfg          WorkerConfig
	clock        func() time.Time
	active       atomic.Int64
	running      atomic.Bool
}

func NewWorker(repo Repository, service *Service, registry *Registry, cfg WorkerConfig, clock func() time.Time) (*Worker, error) {
	if repo == nil || service == nil || registry == nil || service.registry != registry || service.limits.MaxPayloadBytes != cfg.MaxPayloadBytes || service.limits.MaxResultBytes != cfg.MaxResultBytes || clock == nil || cfg.Validate() != nil {
		return nil, ErrInvalid
	}
	return &Worker{logger: slog.Default(), nextFaultLog: make(map[string]time.Time), repo: repo, service: service, registry: registry, cfg: cfg, clock: clock}, nil
}

// reportFault logs fixed operation names only. Content from storage errors can
// include private SQL parameters. Limit each operation across all claim loops.
func (w *Worker) reportFault(ctx context.Context, op string, err error) {
	if err == nil || ctx.Err() != nil || errors.Is(err, ErrConflict) {
		return
	}
	now := time.Now()
	w.faultMu.Lock()
	if now.Before(w.nextFaultLog[op]) {
		w.faultMu.Unlock()
		return
	}
	w.nextFaultLog[op] = now.Add(time.Minute)
	w.faultMu.Unlock()
	w.logger.ErrorContext(ctx, "queue persistence failed", "operation", op)
}

// Run starts a fixed number of claim loops and one bounded lease recovery loop.
// It stops claiming on cancellation, cancels active handlers, then waits at most
// ShutdownGrace. Handlers that ignore cancellation may outlive this method; no
// lease transition is attempted for such abandoned work.
func (w *Worker) Run(ctx context.Context) error {
	wait, err := w.Start(ctx)
	if err != nil {
		return err
	}
	wait()
	return nil
}

// Start launches the bounded pool. The returned function waits for context
// cancellation and then allows active handlers their configured grace period.
func (w *Worker) Start(ctx context.Context) (wait func(), err error) {
	if ctx == nil {
		return nil, ErrInvalid
	}
	w.running.Store(true)
	var loops sync.WaitGroup
	for i := 0; i < w.cfg.Workers; i++ {
		loops.Add(1)
		go func() { defer loops.Done(); w.claimLoop(ctx) }()
	}
	loops.Add(1)
	go func() { defer loops.Done(); w.recoveryLoop(ctx) }()
	return func() {
		<-ctx.Done()
		w.running.Store(false)
		if w.cfg.ShutdownGrace == 0 {
			return
		}
		done := make(chan struct{})
		go func() { loops.Wait(); close(done) }()
		timer := time.NewTimer(w.cfg.ShutdownGrace)
		defer timer.Stop()
		select {
		case <-done:
		case <-timer.C:
		}
	}, nil
}

func (w *Worker) claimLoop(ctx context.Context) {
	names := w.registry.names()
	if len(names) == 0 {
		<-ctx.Done()
		return
	}
	scope := newWorkerScope()
	for ctx.Err() == nil {
		lease, ok, err := w.repo.Claim(ctx, scope, names, w.clock(), w.cfg.LeaseDuration)
		w.reportFault(ctx, "claim", err)
		if err == nil && ok {
			w.execute(ctx, scope, lease)
			continue
		}
		if ctx.Err() != nil {
			return
		}
		w.wait(ctx, w.cfg.PollInterval)
	}
}

func (w *Worker) execute(parent context.Context, workerScope WorkerScope, lease Lease) {
	w.active.Add(1)
	defer w.active.Add(-1)
	scope, err := identity.NewServiceScope("queue-worker", lease.Job.ProjectID)
	if err != nil {
		return
	}
	handlerParent := withExecutionInfo(parent, ExecutionInfo{JobID: lease.Job.ID, Attempt: lease.Job.Attempts})
	handlerCtx, stopHandler := context.WithCancel(handlerParent)
	defer stopHandler()
	if !time.Now().Before(lease.localDeadline) {
		return
	}
	var requested atomic.Bool
	var fenced atomic.Bool
	deadline := lease.localDeadline
	expire := func() { fenced.Store(true); stopHandler() }
	watchdog := time.AfterFunc(time.Until(deadline), expire)
	heartbeatDone := make(chan struct{})
	go func() {
		defer close(heartbeatDone)
		defer watchdog.Stop()
		tick := time.NewTicker(w.cfg.LeaseDuration / 3)
		defer tick.Stop()
		for {
			select {
			case <-handlerCtx.Done():
				return
			case <-tick.C:
				renewCtx, cancelRenew := context.WithDeadline(handlerCtx, deadline)
				// Start before the repository samples its clock, leaving transport and
				// commit time inside the confirmed lease interval.
				nextDeadline := time.Now().Add(w.cfg.LeaseDuration - time.Microsecond)
				now := w.clock()
				cancelRequested, renewErr := w.repo.RenewLease(renewCtx, workerScope, lease, now, now.Add(w.cfg.LeaseDuration))
				cancelRenew()
				if renewErr != nil {
					// A normal handler completion cancels this context to stop a
					// renewal already in flight. That is not evidence of fencing.
					if handlerCtx.Err() == nil {
						w.reportFault(handlerCtx, "renew", renewErr)
						expire()
					}
					return
				}
				if !watchdog.Stop() || !time.Now().Before(deadline) {
					expire()
					return
				}
				if cancelRequested {
					requested.Store(true)
					stopHandler()
					return
				}
				deadline = nextDeadline
				watchdog.Reset(time.Until(deadline))
			}
		}
	}()

	result, retryable, invokeErr := w.service.invoke(handlerCtx, scope, lease.Job.Handler, lease.Job.Payload)
	stopHandler()
	<-heartbeatDone
	if parent.Err() != nil || fenced.Load() {
		return
	}
	now := w.clock()
	if requested.Load() {
		w.reportFault(parent, "acknowledge", w.repo.AcknowledgeCancellation(parent, workerScope, lease, now))
		return
	}
	if invokeErr == nil {
		if err := w.repo.Complete(parent, workerScope, lease, result, now); err != nil {
			w.ackCancellationAfterConflict(parent, workerScope, lease, err)
		}
		return
	}
	var retryAt *time.Time
	if retryable && lease.Job.Attempts < lease.Job.MaxAttempts {
		delay, delayErr := w.service.RetryDelay(lease.RetryPolicy, lease.Job.Attempts)
		if delayErr == nil {
			at := now.Add(delay)
			retryAt = &at
		} else {
			retryable = false
		}
	}
	if err := w.repo.Fail(parent, workerScope, lease, retryable, retryAt, now); err != nil {
		w.ackCancellationAfterConflict(parent, workerScope, lease, err)
	}
}

// WorkerStats reports bounded worker capacity usage for operator telemetry.
// Active counts handlers executing in this worker instance only.
type WorkerStats struct {
	Active  int64
	Limit   int64
	Running bool
}

func (w *Worker) Stats() WorkerStats {
	if w == nil {
		return WorkerStats{}
	}
	return WorkerStats{Active: w.active.Load(), Limit: int64(w.cfg.Workers), Running: w.running.Load()}
}

// A cancellation can commit after the heartbeat's last renewal and before the
// handler's terminal transition. Completion/failure and cancellation both
// remain fenced by the same lease token, so a stale attempt cannot acknowledge
// cancellation for a newer lease.
func (w *Worker) ackCancellationAfterConflict(ctx context.Context, workerScope WorkerScope, lease Lease, transitionErr error) {
	if errors.Is(transitionErr, ErrConflict) {
		w.reportFault(ctx, "acknowledge", w.repo.AcknowledgeCancellation(ctx, workerScope, lease, w.clock()))
	} else {
		w.reportFault(ctx, "finish", transitionErr)
	}
}

func (w *Worker) recoveryLoop(ctx context.Context) {
	workerScope := newWorkerScope()
	for ctx.Err() == nil {
		w.recoverBatch(ctx, workerScope)
		w.wait(ctx, w.cfg.PollInterval)
	}
}

func (w *Worker) recoverBatch(ctx context.Context, workerScope WorkerScope) {
	now := w.clock()
	remaining := w.cfg.RecoveryBatchSize
	for remaining > 0 && ctx.Err() == nil {
		batch := min(remaining, pageLimit)
		leases, err := w.repo.ListExpired(ctx, workerScope, now, batch)
		w.reportFault(ctx, "list_expired", err)
		if err != nil || len(leases) == 0 {
			break
		}
		for _, lease := range leases {
			if ctx.Err() != nil {
				return
			}
			delay := time.Duration(0)
			if !lease.Job.CancelRequested {
				delay, _ = w.service.RetryDelay(lease.RetryPolicy, max(1, lease.Job.Attempts))
			}
			err := w.repo.RecoverExpired(ctx, workerScope, lease, now.Add(delay), now)
			w.reportFault(ctx, "recover_expired", err)
		}
		remaining -= len(leases)
		if len(leases) < batch {
			break
		}
	}
}

func (w *Worker) wait(ctx context.Context, duration time.Duration) {
	timer := time.NewTimer(duration)
	defer timer.Stop()
	select {
	case <-ctx.Done():
	case <-timer.C:
	}
}

func (r *Registry) names() []string {
	r.mu.RLock()
	defer r.mu.RUnlock()
	names := make([]string, 0, len(r.handlers))
	for name := range r.handlers {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}
