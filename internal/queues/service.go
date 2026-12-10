package queues

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/k18labs/nucleus/internal/audit"
	"github.com/k18labs/nucleus/internal/identity"
)

const maxRegisteredHandlers = 128 // Matches the repository's claim filter bound.

var errHandlerFailed = errors.New("queue handler failed")

// Handler is trusted first-party code. It receives its own copy of the payload.
// Handlers must observe cancellation and make external side effects idempotent.
// Cancellation cannot roll back effects that have already occurred.
type Handler func(context.Context, identity.ProjectScope, json.RawMessage) (json.RawMessage, error)

// Registry is an allowlist of named handlers installed by first-party services.
// Its zero value is ready to use, and a registered handler cannot be replaced.
type Registry struct {
	mu       sync.RWMutex
	handlers map[string]Handler
}

func (r *Registry) Register(name string, handler Handler) error {
	if !textID(name, 128) || handler == nil {
		return ErrInvalid
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, exists := r.handlers[name]; exists {
		return ErrConflict
	}
	if len(r.handlers) == maxRegisteredHandlers {
		return ErrInvalid
	}
	if r.handlers == nil {
		r.handlers = make(map[string]Handler)
	}
	r.handlers[name] = handler
	return nil
}

func (r *Registry) Resolve(name string) (Handler, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	handler, ok := r.handlers[name]
	return handler, ok
}

// Empty reports whether this process has any installed handlers.
func (r *Registry) Empty() bool {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return len(r.handlers) == 0
}

type Limits struct {
	MaxPayloadBytes int
	MaxResultBytes  int
}

// Service provides project-scoped queue operations to trusted nucleus modules.
type Service struct {
	repo     Repository
	registry *Registry
	limits   Limits
	clock    func() time.Time
	jitterMu sync.Mutex
	jitter   func(time.Duration) time.Duration
}

// NewService requires a clock that supports concurrent operations.
// It serializes calls to the jitter source, which must return a duration in
// [0, bound].
func NewService(repo Repository, registry *Registry, limits Limits, clock func() time.Time, jitter func(time.Duration) time.Duration) (*Service, error) {
	if repo == nil || registry == nil || limits.MaxPayloadBytes < 1 || limits.MaxResultBytes < 1 || clock == nil || jitter == nil {
		return nil, ErrInvalid
	}
	return &Service{repo: repo, registry: registry, limits: limits, clock: clock, jitter: jitter}, nil
}

func (s *Service) RegisterQueue(ctx context.Context, scope identity.ProjectScope, definition Queue) (Queue, error) {
	if err := queueServiceScope(scope); err != nil {
		return Queue{}, err
	}
	return s.repo.RegisterQueue(ctx, scope, definition, s.clock())
}

func (s *Service) Enqueue(ctx context.Context, scope identity.ProjectScope, req EnqueueRequest) (Job, error) {
	if err := queueServiceScope(scope); err != nil {
		return Job{}, err
	}
	if _, ok := s.registry.Resolve(req.Handler); !ok {
		return Job{}, ErrInvalid
	}
	if err := validateBoundedJSON(req.Payload, s.limits.MaxPayloadBytes); err != nil {
		return Job{}, err
	}
	metadata, err := queueAuditMetadata(ctx, "job.enqueue")
	if err != nil {
		return Job{}, err
	}
	return s.repo.Enqueue(ctx, scope, req, s.clock(), metadata)
}

func (s *Service) GetJob(ctx context.Context, scope identity.ProjectScope, queueID, jobID string) (Job, error) {
	if err := queueServiceScope(scope); err != nil {
		return Job{}, err
	}
	return s.repo.GetJob(ctx, scope, queueID, jobID)
}

// CancelJob cancels pending work or records a cooperative stop request for a
// leased attempt. A worker or expiry recovery finishes a leased cancellation.
func (s *Service) CancelJob(ctx context.Context, scope identity.ProjectScope, queueID, jobID string) (Job, error) {
	if err := queueServiceScope(scope); err != nil {
		return Job{}, err
	}
	metadata, err := queueAuditMetadata(ctx, "job.cancel")
	if err != nil {
		return Job{}, err
	}
	return s.repo.CancelJob(ctx, scope, queueID, jobID, s.clock(), metadata)
}

func (s *Service) ListDeadLetters(ctx context.Context, scope identity.ProjectScope, queueID, afterID string, limit int) ([]Job, error) {
	if err := queueServiceScope(scope); err != nil {
		return nil, err
	}
	return s.repo.ListDeadLetters(ctx, scope, queueID, afterID, limit)
}

func queueServiceScope(scope identity.ProjectScope) error {
	if scope.Principal().Type() != identity.PrincipalService {
		return ErrDenied
	}
	return tenant(scope)
}

func queueAuditMetadata(ctx context.Context, action string) (audit.Metadata, error) {
	requestID, err := audit.RequestID(ctx)
	if err != nil {
		return audit.Metadata{}, ErrPersistence
	}
	if !validID(requestID) {
		return audit.Metadata{}, ErrInvalid
	}
	return audit.Metadata{Action: action, TargetType: "job", Outcome: "success", RequestID: requestID}, nil
}

// RetryDelay bounds full jitter by the configured exponential backoff for a
// one-based attempt number.
func (s *Service) RetryDelay(policy RetryPolicy, attempt int) (time.Duration, error) {
	if !policyOK(policy) || attempt < 1 || attempt > policy.MaxAttempts {
		return 0, ErrInvalid
	}
	bound := policy.InitialBackoff
	for step := 1; step < attempt && bound < policy.MaxBackoff; step++ {
		if bound > policy.MaxBackoff/2 {
			bound = policy.MaxBackoff
			break
		}
		bound *= 2
	}
	s.jitterMu.Lock()
	defer s.jitterMu.Unlock()
	delay := s.jitter(bound)
	if delay < 0 || delay > bound {
		return 0, ErrInvalid
	}
	return delay, nil
}

// invoke prepares one leased payload and runs its trusted handler. A worker
// owns the lease, cancellation context, and resulting persistence transition.
func (s *Service) invoke(ctx context.Context, scope identity.ProjectScope, name string, payload json.RawMessage) (result json.RawMessage, retryable bool, invokeErr error) {
	if err := queueServiceScope(scope); err != nil {
		return nil, false, err
	}
	if err := ctx.Err(); err != nil {
		return nil, false, err
	}
	handler, ok := s.registry.Resolve(name)
	if !ok {
		return nil, false, ErrInvalid
	}
	compact, err := storedPayload(payload, s.limits.MaxPayloadBytes)
	if err != nil {
		return nil, false, err
	}
	if err := ctx.Err(); err != nil {
		return nil, false, err
	}
	defer func() {
		if recover() != nil {
			result, retryable, invokeErr = nil, false, errHandlerFailed
		}
	}()
	result, err = handler(ctx, scope, compact)
	if ctxErr := ctx.Err(); ctxErr != nil {
		return nil, false, ctxErr
	}
	if err != nil {
		var marked interface {
			error
			Retryable() bool
		}
		return nil, errors.As(err, &marked) && marked.Retryable(), errHandlerFailed
	}
	if result != nil {
		if err := validateBoundedJSON(result, s.limits.MaxResultBytes); err != nil {
			return nil, false, err
		}
	}
	return bytes.Clone(result), false, nil
}

func storedPayload(payload json.RawMessage, limit int) (json.RawMessage, error) {
	// JSONB can add a space after each separator. This upper bound prevents
	// copying a large row written under a different configuration.
	if len(payload)-limit > limit {
		return nil, ErrInvalid
	}
	var compact bytes.Buffer
	if err := json.Compact(&compact, payload); err != nil {
		return nil, ErrInvalid
	}
	if err := validateBoundedJSON(compact.Bytes(), limit); err != nil {
		return nil, err
	}
	return compact.Bytes(), nil
}

// validateBoundedJSON limits the submitted bytes and the compact JSON
// representations used after persistence. SQLite stores the repository's
// canonical form. PostgreSQL emits expanded decimal numbers from JSONB.
func validateBoundedJSON(value json.RawMessage, limit int) error {
	if len(value) > limit {
		return ErrInvalid
	}
	canonical, err := canonicalJSON(value)
	if err != nil || len(canonical) > limit {
		return ErrInvalid
	}

	postgresSize := int64(len(canonical))
	decoder := json.NewDecoder(bytes.NewReader(canonical))
	decoder.UseNumber()
	for {
		token, err := decoder.Token()
		if err == io.EOF {
			break
		}
		if err != nil {
			return ErrInvalid
		}
		if number, ok := token.(json.Number); ok {
			postgresSize += decimalJSONSize(string(number)) - int64(len(number))
		}
	}
	if postgresSize > int64(limit) {
		return ErrInvalid
	}
	return nil
}

// decimalJSONSize counts the bytes of a validated JSON number after PostgreSQL
// expands decimal notation. It never allocates a buffer for the expanded value.
func decimalJSONSize(number string) int64 {
	mantissa := strings.TrimPrefix(number, "-")
	var signBytes, exponent int64
	if len(mantissa) != len(number) {
		signBytes = 1
	}
	if i := strings.IndexAny(mantissa, "eE"); i >= 0 {
		exponent, _ = strconv.ParseInt(mantissa[i+1:], 10, 32)
		mantissa = mantissa[:i]
	}
	integer, fraction, _ := strings.Cut(mantissa, ".")
	integerDigits := int64(len(integer)) + exponent
	if integer == "0" {
		significantFraction := strings.TrimLeft(fraction, "0")
		integerDigits = exponent - int64(len(fraction)-len(significantFraction))
		if significantFraction == "" {
			integerDigits, signBytes = 1, 0
		}
	}
	size := signBytes + max(1, integerDigits)
	if scale := int64(len(fraction)) - exponent; scale > 0 {
		size += 1 + scale
	}
	return size
}
