package queues

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/k18labs/nucleus/internal/audit"
	"github.com/k18labs/nucleus/internal/identity"
)

func noWork(context.Context, identity.ProjectScope, json.RawMessage) (json.RawMessage, error) {
	return nil, nil
}

func queueService(t *testing.T, repo Repository, now time.Time, limit int, handler Handler) *Service {
	t.Helper()
	registry := &Registry{}
	if err := registry.Register("work", handler); err != nil {
		t.Fatal(err)
	}
	service, err := NewService(repo, registry, Limits{MaxPayloadBytes: limit, MaxResultBytes: limit}, func() time.Time { return now }, func(d time.Duration) time.Duration { return d })
	if err != nil {
		t.Fatal(err)
	}
	return service
}

func TestQueueRegistryKeepsOriginalHandler(t *testing.T) {
	var registry Registry
	original := func(context.Context, identity.ProjectScope, json.RawMessage) (json.RawMessage, error) {
		return json.RawMessage("1"), nil
	}
	if err := registry.Register("work", original); err != nil {
		t.Fatal(err)
	}
	if err := registry.Register("work", noWork); !errors.Is(err, ErrConflict) {
		t.Fatalf("duplicate registration: %v", err)
	}
	if err := registry.Register("missing", nil); !errors.Is(err, ErrInvalid) {
		t.Fatalf("nil handler: %v", err)
	}
	if err := registry.Register(" invalid ", original); !errors.Is(err, ErrInvalid) {
		t.Fatalf("invalid name: %v", err)
	}
	if handler, found := registry.Resolve("WORK"); found || handler != nil {
		t.Fatal("unknown handler resolved")
	}
	handler, found := registry.Resolve("work")
	if !found {
		t.Fatal("registered handler not found")
	}
	got, err := handler(t.Context(), identity.ProjectScope{}, nil)
	if string(got) != "1" || err != nil {
		t.Fatalf("original result: %q, %v", got, err)
	}
}

func TestQueueRegistryBoundsClaimHandlerList(t *testing.T) {
	var registry Registry
	for n := 0; n < 128; n++ {
		if err := registry.Register(fmt.Sprintf("handler-%d", n), noWork); err != nil {
			t.Fatal(err)
		}
	}
	if err := registry.Register("one-too-many", noWork); !errors.Is(err, ErrInvalid) {
		t.Fatalf("oversized registry: %v", err)
	}
}

func TestQueueServiceRejectsInvalidConfiguration(t *testing.T) {
	repo := &repository{}
	registry := &Registry{}
	jitter := func(d time.Duration) time.Duration { return d }
	for _, tc := range []struct {
		name     string
		repo     Repository
		registry *Registry
		limits   Limits
		clock    func() time.Time
		jitter   func(time.Duration) time.Duration
	}{
		{"missing repository", nil, registry, Limits{1, 1}, time.Now, jitter},
		{"missing registry", repo, nil, Limits{1, 1}, time.Now, jitter},
		{"missing clock", repo, registry, Limits{1, 1}, nil, jitter},
		{"missing jitter", repo, registry, Limits{1, 1}, time.Now, nil},
		{"missing payload bound", repo, registry, Limits{0, 1}, time.Now, jitter},
		{"missing result bound", repo, registry, Limits{1, 0}, time.Now, jitter},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := NewService(tc.repo, tc.registry, tc.limits, tc.clock, tc.jitter); err != ErrInvalid {
				t.Fatalf("invalid configuration: %v", err)
			}
		})
	}
}

func TestQueueServiceRejectsUntrustedScopes(t *testing.T) {
	contract(t, func(f *fixture) {
		t, ctx := f.t, f.t.Context()
		service := queueService(t, f.r, f.now, 64, noWork)
		job := f.addJob(f.s, f.q)
		scopes := map[string]identity.ProjectScope{"zero": {}}
		for _, principalType := range []identity.PrincipalType{identity.PrincipalUser, identity.PrincipalOperator} {
			principal, err := identity.NewPrincipal(uuid.NewString(), principalType)
			if err != nil {
				t.Fatal(err)
			}
			scope, err := identity.NewProjectScope(principal, f.s.ProjectID(), "owner", []string{"job.enqueue", "job.cancel"})
			if err != nil {
				t.Fatal(err)
			}
			scopes[string(principalType)] = scope
		}
		for name, scope := range scopes {
			t.Run(name, func(t *testing.T) {
				definition := Queue{Name: "private", RetryPolicy: f.q.RetryPolicy, ConcurrencyLimit: 1}
				req := EnqueueRequest{QueueID: f.q.ID, Handler: "work", Payload: json.RawMessage("1")}
				_, registerErr := service.RegisterQueue(ctx, scope, definition)
				_, enqueueErr := service.Enqueue(ctx, scope, req)
				_, readErr := service.GetJob(ctx, scope, f.q.ID, job.ID)
				_, cancelErr := service.CancelJob(ctx, scope, f.q.ID, job.ID)
				_, listErr := service.ListDeadLetters(ctx, scope, f.q.ID, "", 1)
				for operation, err := range map[string]error{"register": registerErr, "enqueue": enqueueErr, "get": readErr, "cancel": cancelErr, "list": listErr} {
					if !errors.Is(err, ErrDenied) {
						t.Errorf("%s: %v, want ErrDenied", operation, err)
					}
				}
			})
		}
		foreign := f.project()
		if _, err := service.GetJob(ctx, foreign, f.q.ID, job.ID); !errors.Is(err, ErrNotFound) {
			t.Fatalf("cross-project read: %v", err)
		}
		if _, err := service.CancelJob(ctx, foreign, f.q.ID, job.ID); !errors.Is(err, ErrNotFound) {
			t.Fatalf("cross-project cancellation: %v", err)
		}
	})
}

func TestQueueServicePreservesIdempotencyAndAuditsMutations(t *testing.T) {
	contract(t, func(f *fixture) {
		t, ctx := f.t, f.t.Context()
		service := queueService(t, f.r, f.now, 128, noWork)
		definition := Queue{Name: f.q.Name, RetryPolicy: f.q.RetryPolicy, ConcurrencyLimit: f.q.ConcurrencyLimit}
		if queue, err := service.RegisterQueue(ctx, f.s, definition); err != nil || queue.ID != f.q.ID {
			t.Fatalf("idempotent queue registration: %q, %v", queue.ID, err)
		}
		req := EnqueueRequest{QueueID: f.q.ID, Handler: "work", Payload: json.RawMessage(`{"key":"private-payload","other":0}`), IdempotencyKey: "private-idempotency-key"}
		invalidCtx := audit.WithRequestID(ctx, "private-invalid-request-id")
		if _, err := service.Enqueue(invalidCtx, f.s, req); err != ErrInvalid {
			t.Fatalf("invalid audit request ID: %v", err)
		}
		enqueueRequestID := uuid.NewString()
		job, err := service.Enqueue(audit.WithRequestID(ctx, enqueueRequestID), f.s, req)
		if err != nil {
			t.Fatal(err)
		}
		if !job.AvailableAt.Equal(f.now) {
			t.Fatalf("available at %s, want %s", job.AvailableAt, f.now)
		}
		req.Payload = json.RawMessage(`{ "other": 0, "key": "private-payload" }`)
		replay, err := service.Enqueue(ctx, f.s, req)
		if err != nil || replay.ID != job.ID {
			t.Fatalf("enqueue replay: %q, %v", replay.ID, err)
		}
		req.Payload = json.RawMessage("0")
		if _, err := service.Enqueue(ctx, f.s, req); err != ErrConflict {
			t.Fatalf("different payload with the same key: %v", err)
		}
		other, err := identity.NewServiceScope("other", f.s.ProjectID())
		if err != nil {
			t.Fatal(err)
		}
		distinct, err := service.Enqueue(ctx, other, req)
		if err != nil || distinct.ID == job.ID {
			t.Fatalf("separate service idempotency scope: %q, %v", distinct.ID, err)
		}
		cancelled, err := service.CancelJob(ctx, f.s, f.q.ID, job.ID)
		if err != nil || cancelled.State != Cancelled {
			t.Fatalf("cancel pending job: %s, %v", cancelled.State, err)
		}
		rows, err := f.db.QueryContext(ctx, `SELECT action, target_type, outcome, request_id, service_name
 FROM audit_events WHERE project_id=? AND target_id=? ORDER BY action`, f.s.ProjectID(), job.ID)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		for _, wantAction := range []string{"job.cancel", "job.enqueue"} {
			if !rows.Next() {
				t.Fatalf("missing %s event: %v", wantAction, rows.Err())
			}
			var action, target, outcome, requestID string
			var serviceName string
			if err := rows.Scan(&action, &target, &outcome, &requestID, &serviceName); err != nil {
				t.Fatal(err)
			}
			if action != wantAction || target != "job" || outcome != "success" || serviceName != "test" {
				t.Fatalf("unexpected audit metadata: %q, %q, %q, service %q", action, target, outcome, serviceName)
			}
			id, err := uuid.Parse(requestID)
			if err != nil || id.String() != requestID || id == uuid.Nil {
				t.Fatalf("request ID should be canonical: %q", requestID)
			}
			if action == "job.enqueue" && requestID != enqueueRequestID {
				t.Fatalf("enqueue request ID %q, want %q", requestID, enqueueRequestID)
			}
		}
		if rows.Next() || rows.Err() != nil {
			t.Fatalf("unexpected extra audit event or read error: %v", rows.Err())
		}
	})
}

func TestQueueServiceBoundsPayloadAcrossEngines(t *testing.T) {
	contract(t, func(f *fixture) {
		t, ctx := f.t, f.t.Context()
		var handlerScope identity.ProjectScope
		var handlerBytes int
		service := queueService(t, f.r, f.now, 16, func(_ context.Context, scope identity.ProjectScope, payload json.RawMessage) (json.RawMessage, error) {
			handlerScope, handlerBytes = scope, len(payload)
			return nil, nil
		})
		for _, tc := range []struct {
			name, handler, payload string
			valid                  bool
		}{
			{"unknown handler", "unknown", "null", false},
			{"raw overflow", "work", `  "12345678901234"`, false},
			{"decimal expansion at limit", "work", "1e15", true},
			{"decimal expansion overflow", "work", "1e16", false},
			{"fraction expansion at limit", "work", "1e-14", true},
			{"fraction expansion overflow", "work", "1e-15", false},
			{"nested expansion overflow", "work", `{"x":1e10}`, false},
			{"string escaping at limit", "work", `"xx<<"`, true},
			{"string escaping overflow", "work", `"xxx<<"`, false},
			{"JSONB separator whitespace", "work", `{"x":1,"y":2345}`, true},
			{"nonportable NUL", "work", `["\u0000"]`, false},
		} {
			t.Run(tc.name, func(t *testing.T) {
				var before int
				if err := f.db.QueryRowContext(ctx, "SELECT count(*) FROM jobs").Scan(&before); err != nil {
					t.Fatal(err)
				}
				req := EnqueueRequest{QueueID: f.q.ID, Handler: tc.handler, Payload: json.RawMessage(tc.payload)}
				job, err := service.Enqueue(ctx, f.s, req)
				if !tc.valid {
					if err != ErrInvalid {
						t.Fatalf("unsupported payload: %v", err)
					}
					var after int
					if err := f.db.QueryRowContext(ctx, "SELECT count(*) FROM jobs").Scan(&after); err != nil || before != after {
						t.Fatalf("invalid input mutated jobs: %d -> %d (%v)", before, after, err)
					}
					return
				}
				if err != nil {
					t.Fatal(err)
				}
				lease := f.claim(f.now)
				if lease.Job.ID != job.ID {
					t.Fatal("claim did not return the accepted job")
				}
				handlerScope, handlerBytes = identity.ProjectScope{}, 0
				result, retryable, err := service.invoke(ctx, f.s, lease.Job.Handler, lease.Job.Payload)
				if result != nil || retryable || err != nil {
					t.Fatalf("accepted job failed dispatch after storage round trip: %t, %v", retryable, err)
				}
				if !handlerScope.Valid() || handlerScope.ProjectID() != f.s.ProjectID() || handlerBytes > 16 {
					t.Fatalf("unexpected handler input: project %q, %d bytes", handlerScope.ProjectID(), handlerBytes)
				}
				if err := f.r.Complete(ctx, f.w, lease, result, f.now); err != nil {
					t.Fatal(err)
				}
			})
		}
	})
}

type privateHandlerError struct{ retryable bool }

func (e privateHandlerError) Error() string   { return "private handler failure details" }
func (e privateHandlerError) Retryable() bool { return e.retryable }

func TestQueueServiceBoundsHandlerResultsAndRedactsErrors(t *testing.T) {
	contract(t, func(f *fixture) {
		t, ctx := f.t, f.t.Context()
		payload := json.RawMessage(`{"a":1}`)
		for _, tc := range []struct {
			name      string
			result    string
			err       error
			wantErr   error
			retryable bool
		}{
			{name: "ordinary failure", err: errors.New("private failure"), wantErr: errHandlerFailed},
			{name: "terminal marker", err: privateHandlerError{}, wantErr: errHandlerFailed},
			{name: "wrapped retry marker", err: fmt.Errorf("private wrapper: %w", privateHandlerError{true}), wantErr: errHandlerFailed, retryable: true},
			{name: "oversized result with retryable error", result: `"123456789012345"`, err: privateHandlerError{true}, wantErr: errHandlerFailed, retryable: true},
			{name: "oversized result with terminal error", result: `"123456789012345"`, err: privateHandlerError{}, wantErr: errHandlerFailed},
			{name: "bounded result with retryable error", result: `"private"`, err: privateHandlerError{true}, wantErr: errHandlerFailed, retryable: true},
			{name: "success at limit", result: `"xx<<"`},
			{name: "oversized result", result: `"123456789012345"`, wantErr: ErrInvalid},
			{name: "result decimal expansion", result: "1e16", wantErr: ErrInvalid},
			{name: "result escaped size", result: `"xxx<<"`, wantErr: ErrInvalid},
			{name: "invalid result", result: `{"broken":`, wantErr: ErrInvalid},
		} {
			t.Run(tc.name, func(t *testing.T) {
				service := queueService(t, f.r, f.now, 16, func(_ context.Context, _ identity.ProjectScope, value json.RawMessage) (json.RawMessage, error) {
					value[0] = '['
					if tc.result == "" {
						return nil, tc.err
					}
					return json.RawMessage(tc.result), tc.err
				})
				result, retryable, err := service.invoke(ctx, f.s, "work", payload)
				if retryable != tc.retryable || err != tc.wantErr {
					t.Fatalf("classification: retryable %t, error %v", retryable, err)
				}
				if err != nil && result != nil {
					t.Fatal("handler failure exposed a result")
				}
				if tc.err != nil && tc.result != "" {
					f.addJob(f.s, f.q)
					lease := f.claim(f.now)
					retryAt := f.now.Add(time.Minute)
					if err := f.r.Fail(ctx, f.w, lease, retryable, &retryAt, f.now); err != nil {
						t.Fatalf("store handler failure: %v", err)
					}
					failedJob, err := service.GetJob(ctx, f.s, f.q.ID, lease.Job.ID)
					wantState := Failed
					if tc.retryable {
						wantState = Pending
					}
					if err != nil || failedJob.State != wantState || failedJob.Result != nil {
						t.Fatalf("stored handler failure: state %s, result present %t, error %v", failedJob.State, failedJob.Result != nil, err)
					}
				}
				if err == nil && string(result) != tc.result {
					t.Fatalf("handler success returned %q", result)
				}
				if err == nil {
					f.addJob(f.s, f.q)
					lease := f.claim(f.now)
					if err := f.r.Complete(ctx, f.w, lease, result, f.now); err != nil {
						t.Fatalf("store handler result: %v", err)
					}
					completed, err := service.GetJob(ctx, f.s, f.q.ID, lease.Job.ID)
					var value string
					if err != nil || completed.State != Succeeded || json.Unmarshal(completed.Result, &value) != nil || value != "xx<<" {
						t.Fatalf("stored handler result: state %s, value %q, error %v", completed.State, value, err)
					}
				}
				if string(payload) != `{"a":1}` {
					t.Fatal("handler was able to mutate the caller's payload")
				}
			})
		}
	})
}

func TestQueueServiceCancellationKeepsActiveLease(t *testing.T) {
	contract(t, func(f *fixture) {
		t, ctx := f.t, f.t.Context()
		started := make(chan struct{})
		done := make(chan error, 1)
		service := queueService(t, f.r, f.now, 16, func(ctx context.Context, _ identity.ProjectScope, _ json.RawMessage) (json.RawMessage, error) {
			close(started)
			<-ctx.Done()
			return nil, ctx.Err()
		})
		job := f.addJob(f.s, f.q)
		lease := f.claim(f.now)
		handlerCtx, cancelHandler := context.WithCancel(ctx)
		defer cancelHandler()
		go func() {
			_, _, err := service.invoke(handlerCtx, f.s, lease.Job.Handler, lease.Job.Payload)
			done <- err
		}()
		select {
		case <-started:
		case err := <-done:
			t.Fatalf("handler did not start: %v", err)
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for handler")
		}
		requested, err := service.CancelJob(ctx, f.s, f.q.ID, job.ID)
		if err != nil || requested.State != Leased || !requested.CancelRequested {
			t.Fatalf("request active cancellation: state %s, requested %t, error %v", requested.State, requested.CancelRequested, err)
		}
		stop, err := f.r.RenewLease(ctx, f.w, lease, f.now, lease.Until.Add(time.Second))
		if err != nil || !stop {
			t.Fatalf("worker did not observe cancellation: %t, %v", stop, err)
		}
		cancelHandler()
		select {
		case err := <-done:
			if err != context.Canceled {
				t.Fatalf("handler cancellation: %v", err)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("handler did not return after cancellation")
		}
		if err := f.r.AcknowledgeCancellation(ctx, f.w, lease, f.now); err != nil {
			t.Fatal(err)
		}
		job, err = service.GetJob(ctx, f.s, f.q.ID, job.ID)
		if err != nil || job.State != Cancelled || job.CancelRequested {
			t.Fatalf("acknowledged cancellation: state %s, requested %t, error %v", job.State, job.CancelRequested, err)
		}
	})
}

func TestQueueServiceRetryDelaySaturatesBeforeJitter(t *testing.T) {
	// RetryDelay does not need a database. The real service is initialized
	// with a repository interface value that RetryDelay never accesses.
	repo := &repository{}
	registry := &Registry{}
	for _, tc := range []struct {
		name    string
		policy  RetryPolicy
		attempt int
		jitter  func(time.Duration) time.Duration
		want    time.Duration
		wantErr error
	}{
		{"initial", RetryPolicy{5, 3, 16}, 1, func(cap time.Duration) time.Duration { return cap }, 3, nil},
		{"exponential", RetryPolicy{5, 3, 16}, 3, func(cap time.Duration) time.Duration { return cap / 2 }, 6, nil},
		{"clamped", RetryPolicy{5, 3, 16}, 5, func(cap time.Duration) time.Duration { return cap }, 16, nil},
		{"overflow", RetryPolicy{math.MaxInt32, time.Duration(math.MaxInt64/2 + 1), time.Duration(math.MaxInt64)}, math.MaxInt32, func(cap time.Duration) time.Duration { return cap }, time.Duration(math.MaxInt64), nil},
		{"zero jitter", RetryPolicy{5, 3, 16}, 2, func(time.Duration) time.Duration { return 0 }, 0, nil},
		{"jitter above cap", RetryPolicy{5, 3, 16}, 1, func(cap time.Duration) time.Duration { return cap + 1 }, 0, ErrInvalid},
		{"negative jitter", RetryPolicy{5, 3, 16}, 1, func(time.Duration) time.Duration { return -1 }, 0, ErrInvalid},
		{"invalid attempt", RetryPolicy{5, 3, 16}, 0, func(time.Duration) time.Duration { panic("jitter called for invalid attempt") }, 0, ErrInvalid},
		{"beyond max attempts", RetryPolicy{5, 3, 16}, 6, func(time.Duration) time.Duration { panic("jitter called after last attempt") }, 0, ErrInvalid},
		{"invalid policy", RetryPolicy{5, 16, 3}, 1, func(time.Duration) time.Duration { panic("jitter called for invalid policy") }, 0, ErrInvalid},
	} {
		t.Run(tc.name, func(t *testing.T) {
			service, err := NewService(repo, registry, Limits{MaxPayloadBytes: 1, MaxResultBytes: 1}, time.Now, tc.jitter)
			if err != nil {
				t.Fatal(err)
			}
			got, err := service.RetryDelay(tc.policy, tc.attempt)
			if got != tc.want || err != tc.wantErr {
				t.Fatalf("delay %s, error %v, want %s, %v", got, err, tc.want, tc.wantErr)
			}
		})
	}
}

func TestQueueServiceSerializesJitterSource(t *testing.T) {
	const callers = 32
	var picks time.Duration
	service, err := NewService(&repository{}, &Registry{}, Limits{1, 1}, time.Now, func(time.Duration) time.Duration {
		next := picks + 1
		runtime.Gosched()
		picks = next
		return picks
	})
	if err != nil {
		t.Fatal(err)
	}
	type outcome struct {
		delay time.Duration
		err   error
	}
	start := make(chan struct{})
	results := make(chan outcome, callers)
	policy := RetryPolicy{MaxAttempts: 2, InitialBackoff: callers, MaxBackoff: callers}
	for range callers {
		go func() {
			<-start
			delay, err := service.RetryDelay(policy, 1)
			results <- outcome{delay, err}
		}()
	}
	close(start)
	seen := make(map[time.Duration]bool, callers)
	for range callers {
		got := <-results
		if got.err != nil {
			t.Errorf("concurrent jitter: %v", got.err)
		}
		if seen[got.delay] {
			t.Errorf("jitter callback returned %s more than once", got.delay)
		}
		seen[got.delay] = true
	}
	if picks != callers {
		t.Fatalf("stateful jitter recorded %d calls, want %d", picks, callers)
	}
}

func TestQueueAndScheduleAuditDistinguishesServicePrincipals(t *testing.T) {
	contract(t, func(f *fixture) {
		t, ctx := f.t, f.t.Context()
		svc := queueService(t, f.r, f.now, 1024, noWork)
		other, err := identity.NewServiceScope(strings.Repeat("b", 64), f.s.ProjectID())
		if err != nil {
			t.Fatal(err)
		}
		job := f.addJob(f.s, f.q)
		if _, err := svc.CancelJob(ctx, other, f.q.ID, job.ID); err != nil {
			t.Fatal(err)
		}
		schedule, err := svc.CreateSchedule(ctx, other, scheduleDef(f.q))
		if err != nil {
			t.Fatal(err)
		}
		if err := svc.DisableSchedule(ctx, f.s, f.q.ID, schedule.ID); err != nil {
			t.Fatal(err)
		}
		reader, _ := identity.NewPrincipal(uuid.NewString(), identity.PrincipalOperator)
		readerScope, err := identity.NewProjectScope(reader, f.s.ProjectID(), "auditor", []string{"audit.read"})
		if err != nil {
			t.Fatal(err)
		}
		events, err := audit.NewRepository(f.db).ListProject(ctx, readerScope, 20)
		if err != nil {
			t.Fatal(err)
		}
		want := map[string]identity.Principal{
			"queue.register":   f.s.Principal(),
			"job.enqueue":      f.s.Principal(),
			"job.cancel":       other.Principal(),
			"schedule.create":  other.Principal(),
			"schedule.disable": f.s.Principal(),
		}
		for _, e := range events {
			expected, ok := want[e.Action]
			if !ok {
				continue
			}
			if !e.ActorPresent || e.Actor != expected || e.ProjectID != f.s.ProjectID() {
				t.Fatalf("unexpected actor for %s: %v", e.Action, e.Actor.ID())
			}
			delete(want, e.Action)
		}
		if len(want) != 0 {
			t.Fatalf("missing audit actions %v", want)
		}
	})
}
