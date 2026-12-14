# Task 3 — Scoped queue service and retry policy

The queue service requires a valid service identity for the selected project on registration, enqueue, inspection, cancellation, and dead letter listing. It accepts jobs only for explicitly registered Go handlers. Registry entries cannot be replaced. The registry accepts up to 128 names, matching the repository claim filter.

Enqueue and cancellation obtain canonical request UUIDs through the audit package. The repository records the metadata in the same transaction as the job mutation and preserves idempotency across identical requests. The service carries action and target metadata without including payloads or idempotency keys in audit events.

The service validates the submitted payload and successful handler result sizes, including the repository's string escaping and PostgreSQL JSONB decimal expansion. Handler input is compacted into its own buffer. This removes PostgreSQL's separator whitespace and lets accepted jobs run on either engine at the configured byte limit. The decimal size check counts digits without allocating the expanded numeric token. Scientific notation is accepted when the expanded form and the submitted and canonical forms all fit. The portable value rules from Task 2 also apply, including the limits of 131,072 integer digits and 16,383 fractional digits.

The package-local `service.invoke(ctx, scope, name, payload)` helper returns a checked JSON result, a retryable flag, and an error. It accepts retryable errors that implement `Retryable() bool`, including wrapped markers. It validates successful results against the byte limit. If the handler reports an error, the helper discards the result bytes and returns a fixed error with the handler's retry classification. Cancellation uses the handler context. External effects still require idempotence because they can survive a retry or cancellation.

`RetryDelay` computes a one-based exponential cap with saturation at the configured maximum. It serializes calls to the injected jitter source and validates each result against the inclusive range from zero to the cap. The worker supplies a clock that supports concurrent calls.

## RED evidence

- Before implementation, `go test -count=1 -run '^TestQueue(Service|Registry)' ./internal/queues` exited with code 1. The package build reported `undefined: Handler`, `undefined: Service`, `undefined: Registry`, and `undefined: NewService`.
- With result validation ahead of handler error classification, `go test -count=1 -run '^TestQueueServiceBoundsHandlerResultsAndRedactsErrors$' ./internal/queues` exited with code 1. The SQLite and PostgreSQL oversized-result cases reported `classification: retryable false, error invalid queue input` for both terminal and retryable errors. The final contract preserves the error classification and discards the result on either path.
- Before serializing the jitter source, `go test -race -count=1 -run '^TestQueueServiceSerializesJitterSource$' ./internal/queues` exited with code 1. The race detector reported concurrent accesses inside the injected callback, and the test recorded 1 call result where it expected 32 distinct results.

## GREEN evidence

PostgreSQL checks used the live loopback PostgreSQL 16.16 fixture with `POSTGRES_TEST_REQUIRED=1`, `POSTGRES_TEST_VERSION_NUM=160016`, and its explicit test DSN. Integration cases used isolated PostgreSQL schemas and disposable SQLite files.

- `go test -count=1 -v -run '^TestQueue(Service|Registry)' ./internal/queues` passed in 2.438s. Paired cases covered service scope, idempotency and persisted audit metadata, accepted payloads after claim, decimal expansion and string escape boundaries, result bounds and redaction, and cooperative cancellation. Unit cases covered registry validation, construction limits, and retry arithmetic.
- After the error classification and jitter changes, `go test -race -count=1 -run '^TestQueueService(BoundsHandlerResultsAndRedactsErrors|SerializesJitterSource)$' ./internal/queues` passed in 2.050s. The failed jobs retained no result after repository transitions, including when the handler returned an oversized buffer with its error.
- `go test -race -count=1 ./internal/queues` passed in 31.298s and passed again in 14.327s after improving the payload assertion diagnostics.
- `go test -count=1 ./api/... ./benchmarks/... ./cmd/... ./console/... ./internal/... ./tests/...` exited with code 0. The queue package passed in 24.598s and the core package passed in 98.813s. The command required live PostgreSQL. Optional live S3 integration was outside this task's verification.
- `go vet ./internal/queues` passed, and `gofmt -l internal/queues/service.go internal/queues/service_test.go` listed no files.

## Files and self-review

- `internal/queues/service.go` implements the service authorization, handler registry and invocation boundary, JSON byte checks, and retry delay.
- `internal/queues/service_test.go` exercises those contracts using the actual SQLite and PostgreSQL repositories and trusted test handlers.

Reviewed project scope at each service entry point, audit UUID validation before mutation, handler access to copied data, error redaction, and retry saturation. The worker remains responsible for lease management, responding to heartbeats, and persisting outcomes. The scheduler can reuse the byte and allowlist checks when it accepts schedule definitions. Queue calls remain internal to trusted nucleus modules in v0.8, as recorded in the milestone plan's deviation from the public route table in `design.md`.
