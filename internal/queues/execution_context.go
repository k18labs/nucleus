package queues

import "context"

type executionInfoKey struct{}

// ExecutionInfo identifies the durable job and the one-based delivery attempt
// currently invoking a trusted queue handler. JobID stays the same when a job
// is retried or recovered after a worker crash; Attempt changes per claim.
// Handlers may use JobID as an idempotency key for their own external effects.
// Queue delivery remains at-least-once and this does not create exactly-once
// side-effect guarantees.
type ExecutionInfo struct {
	JobID   string
	Attempt int
}

// ExecutionInfoFromContext returns worker-supplied execution identity. It is
// absent for contexts created outside a queue handler invocation.
func ExecutionInfoFromContext(ctx context.Context) (ExecutionInfo, bool) {
	if ctx == nil {
		return ExecutionInfo{}, false
	}
	info, ok := ctx.Value(executionInfoKey{}).(ExecutionInfo)
	return info, ok
}

func withExecutionInfo(ctx context.Context, info ExecutionInfo) context.Context {
	return context.WithValue(ctx, executionInfoKey{}, info)
}
