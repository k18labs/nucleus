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
	workerDone := make(chan error, 1)
	go func() { workerDone <- r.worker.Run(ctx) }()
	schedulerErr := r.scheduler.Run(ctx)
	cancel()
	return errors.Join(schedulerErr, <-workerDone)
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
