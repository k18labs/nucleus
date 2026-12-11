package core

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"time"

	"github.com/k18labs/nucleus/internal/config"
	"github.com/k18labs/nucleus/internal/persistence/dbx"
	"github.com/k18labs/nucleus/internal/persistence/postgres"
	"github.com/k18labs/nucleus/internal/queues"
)

// builtInQueueHandlers is the shared registration point for trusted nucleus
// modules in both process roles. This milestone ships no job handler.
func builtInQueueHandlers() *queues.Registry { return &queues.Registry{} }

type queueRuntime struct {
	worker    *queues.Worker
	scheduler *queues.Scheduler
}

func (r *queueRuntime) WorkerStats() queues.WorkerStats {
	if r == nil || r.worker == nil {
		return queues.WorkerStats{}
	}
	return r.worker.Stats()
}

func newQueueRuntime(db *dbx.DB, cfg config.QueuesConfig, registry *queues.Registry) (*queueRuntime, error) {
	bounds := queues.WorkerConfig(cfg)
	if err := bounds.Validate(); err != nil {
		return nil, fmt.Errorf("invalid queue configuration: %w", err)
	}
	repo, err := queues.NewRepository(db, bounds.ProjectConcurrencyLimit)
	if err != nil {
		return nil, err
	}
	limits := queues.Limits{MaxPayloadBytes: bounds.MaxPayloadBytes, MaxResultBytes: bounds.MaxResultBytes}
	jitter := func(bound time.Duration) time.Duration { return time.Duration(rand.Uint64N(uint64(bound) + 1)) }
	service, err := queues.NewService(repo, registry, limits, time.Now, jitter)
	if err != nil {
		return nil, err
	}
	worker, err := queues.NewWorker(repo, service, registry, bounds, time.Now)
	if err != nil {
		return nil, err
	}
	scheduler, err := queues.NewScheduler(service, bounds.PollInterval, bounds.RecoveryBatchSize)
	if err != nil {
		return nil, err
	}
	return &queueRuntime{worker: worker, scheduler: scheduler}, nil
}

func (r *queueRuntime) run(ctx context.Context) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	wait, err := r.worker.Start(ctx)
	if err != nil {
		return err
	}
	schedulerErr := r.scheduler.Run(ctx)
	cancel()
	wait()
	return schedulerErr
}

type embeddedQueues struct {
	cancel  context.CancelFunc
	done    chan struct{}
	err     error // published when done closes
	runtime *queueRuntime
}

func (q *embeddedQueues) WorkerStats() queues.WorkerStats {
	if q == nil || q.runtime == nil {
		return queues.WorkerStats{}
	}
	return q.runtime.WorkerStats()
}

func (q *embeddedQueues) stop() error {
	q.cancel()
	<-q.done
	return q.err
}

// Prepare the scheduler and launch the pool while startup still owns all
// resources. After successful initialization, App.Close owns cancellation.
func (r *queueRuntime) startEmbedded(startup context.Context) (*embeddedQueues, error) {
	ctx, cancel := context.WithCancel(context.WithoutCancel(startup))
	q := &embeddedQueues{cancel: cancel, done: make(chan struct{}), runtime: r}
	ready := make(chan struct{})
	go func() {
		var wait func()
		q.err = r.scheduler.RunReady(ctx, func() error {
			var err error
			wait, err = r.worker.Start(ctx)
			if err == nil {
				close(ready)
			}
			return err
		})
		cancel()
		if wait != nil {
			wait()
		}
		close(q.done)
	}()
	select {
	case <-startup.Done():
		return nil, errors.Join(startup.Err(), q.stop())
	case <-q.done:
		return nil, errors.Join(errors.New("embedded queue runtime stopped during startup"), q.err)
	case <-ready:
		return q, nil
	}
}

// RunWorker serves the trusted handlers compiled into this build. PostgreSQL
// workers share a schema already prepared by serve or nucleus migrate.
func RunWorker(ctx context.Context, cfg config.Config) error {
	return runWorker(ctx, cfg, builtInQueueHandlers())
}

func runWorker(ctx context.Context, cfg config.Config, registry *queues.Registry) (err error) {
	if ctx == nil {
		return errors.New("worker context is required")
	}
	if cfg.Database.Driver != config.DatabasePostgres {
		return errors.New("worker requires PostgreSQL (SQLite runs workers inside serve)")
	}
	if cfg.Database.MaxOpenConns < 2 {
		return errors.New("worker requires database.max_open_conns of at least 2 for scheduling and jobs")
	}
	db, err := OpenDatabase(ctx, cfg.Database, false)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, db.Close()) }()
	if err := db.CheckMigrations(ctx); err != nil {
		return fmt.Errorf("check worker migration catalog (run nucleus migrate before starting workers): %w", postgres.RedactServerError(err))
	}
	if registry.Empty() {
		return errors.New("no trusted queue handlers are registered in this build")
	}
	runtime, err := newQueueRuntime(db.Repositories(), cfg.Queues, registry)
	if err != nil {
		return err
	}
	return runtime.run(ctx)
}
