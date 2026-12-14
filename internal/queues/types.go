// Package queues persists project-scoped jobs and their execution attempts.
package queues

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/k18labs/nucleus/internal/audit"
	"github.com/k18labs/nucleus/internal/identity"
	"github.com/k18labs/nucleus/internal/persistence/dbx"
)

var (
	ErrInvalid     = errors.New("invalid queue input")
	ErrNotFound    = errors.New("queue resource not found")
	ErrConflict    = errors.New("queue state conflict")
	ErrDenied      = errors.New("queue scope denied")
	ErrPersistence = errors.New("queue persistence failed")
)

type State string

const (
	Pending    State = "pending"
	Leased     State = "leased"
	Succeeded  State = "succeeded"
	Failed     State = "failed"
	DeadLetter State = "dead_letter"
	Cancelled  State = "cancelled"
)

type RetryPolicy struct {
	MaxAttempts    int           `json:"max_attempts"`
	InitialBackoff time.Duration `json:"initial_backoff_ns"`
	MaxBackoff     time.Duration `json:"max_backoff_ns"`
}

type Queue struct {
	ProjectID, ID, Name string
	RetryPolicy         RetryPolicy
	ConcurrencyLimit    int
}

type EnqueueRequest struct {
	QueueID, Handler string
	Payload          json.RawMessage
	IdempotencyKey   string
}

type Job struct {
	ProjectID, QueueID, ID, Handler string
	Payload, Result                 json.RawMessage
	State                           State
	Attempts, MaxAttempts           int
	AvailableAt                     time.Time
	CancelRequested                 bool
}

type Lease struct {
	// Conservative monotonic deadline for the worker that acquired this lease.
	localDeadline time.Time
	Job           Job
	Token         string
	Until         time.Time
	RetryPolicy   RetryPolicy
}

// WorkerScope is minted only inside the queue worker and scheduler package.
type WorkerScope struct{ trusted bool }

func newWorkerScope() WorkerScope { return WorkerScope{trusted: true} }

type Repository interface {
	scheduleRepository
	QueueStats(context.Context, time.Time) (QueueStats, error)
	RegisterQueue(context.Context, identity.ProjectScope, Queue, time.Time) (Queue, error)
	Enqueue(context.Context, identity.ProjectScope, EnqueueRequest, time.Time, audit.Metadata) (Job, error)
	GetJob(context.Context, identity.ProjectScope, string, string) (Job, error)
	CancelJob(context.Context, identity.ProjectScope, string, string, time.Time, audit.Metadata) (Job, error)
	ListDeadLetters(context.Context, identity.ProjectScope, string, string, int) ([]Job, error)
	Claim(context.Context, WorkerScope, []string, time.Time, time.Duration) (Lease, bool, error)
	RenewLease(context.Context, WorkerScope, Lease, time.Time, time.Time) (bool, error)
	Complete(context.Context, WorkerScope, Lease, json.RawMessage, time.Time) error
	Fail(context.Context, WorkerScope, Lease, bool, *time.Time, time.Time) error
	AcknowledgeCancellation(context.Context, WorkerScope, Lease, time.Time) error
	ListExpired(context.Context, WorkerScope, time.Time, int) ([]Lease, error)
	RecoverExpired(context.Context, WorkerScope, Lease, time.Time, time.Time) error
}

// QueueStats is an aggregate process view. It deliberately contains no project,
// queue, handler, or job identifiers and is suitable for operator metrics.
type QueueStats struct {
	Pending       int64
	Leased        int64
	OldestPending time.Duration
}

type repository struct {
	db           *dbx.DB
	projectLimit int
	clock        func() time.Time
}

func NewRepository(db *dbx.DB, projectLimit int) (Repository, error) {
	if db == nil || projectLimit < 1 || projectLimit > 2147483647 {
		return nil, ErrInvalid
	}
	return &repository{db: db, projectLimit: projectLimit, clock: time.Now}, nil
}
