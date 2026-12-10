# Task 7 — Security, operator documentation, compatibility and measured acceptance

## Outcome

Steps 1–4 are complete against final Task 4 commit `f63ed99`. The independent whole-change review for step 5 is still pending with the controller.

## Documentation

Added ADR 0015, v0.8 compatibility guidance, durable queue configuration details, PostgreSQL worker/scheduler operations, and queue-specific security boundary notes. These documents state the current stock handler registry is empty and that public enqueue/inspect/schedule routes remain disabled. They describe at-least-once delivery, queue-scoped retry policy and full jitter, cooperative cancellation, UTC interval and skip-missed behavior, PostgreSQL standby cutoff inheritance, worker pool connection reservation, rolling upgrades across handler sets, and database/payload security.

## CI conformance

Extended the existing PostgreSQL matrix gate to require passing PostgreSQL queue scope/idempotency, fencing/retry, schedule occurrence, PostgreSQL scheduler coordination, and paired queue migration tests. Existing normal and race suites run with `POSTGRES_TEST_REQUIRED=1`; the JSON gate checks required tests completed rather than silently skipping the PostgreSQL engine. A local JSON output check confirmed all six required passing events from the focused suite.

## Performance

See [v0.8 queue measurements](../../performance/v0.8-queues.md). A reusable SQLite/PostgreSQL `BenchmarkQueueClaimAndComplete` seeds 1 KiB jobs outside the timed region, records claim latency percentiles per sample, and reports claim-plus-completion cycles/sec and Go allocations. Three 100-operation samples per engine were measured against commit `f63ed99`; raw output, host, limitations and summary are in the performance report.

## Verification

All checks below passed with PostgreSQL 16.16 required (`POSTGRES_TEST_REQUIRED=1`, `POSTGRES_TEST_VERSION_NUM=160016`) unless otherwise stated. On this Windows checkout, `go test ./...` failed during Go package-pattern expansion with `pattern ./...: The filename, directory name, or volume label syntax is incorrect`. The explicit patterns below cover every Go-bearing package root (`cmd`, `internal`, `tests`, `benchmarks`, `console`, and `api`).

```text
go test -count=1 ./cmd/... ./internal/... ./tests/... ./benchmarks/... ./console/... ./api/...
PASS: all 34 packages reported ok or [no test files], including queue, scheduler, PostgreSQL and migration tests.

go test -race -count=1 ./cmd/... ./internal/... ./tests/... ./benchmarks/... ./console/... ./api/...
PASS: all 34 packages reported ok or [no test files]; no race reports.

go vet ./cmd/... ./internal/... ./tests/... ./benchmarks/... ./console/... ./api/...
PASS (exit 0, no output).

go test -count=1 -run '^(TestDurableQueuesMigration|TestQueueEnqueueAndScope|TestQueueFencingRetriesAndDeadLetters|TestScheduleTickRestartAndConcurrentOccurrence|TestPostgresSchedulerJoiningAndSessionLoss)$' ./internal/persistence/sqlite ./internal/persistence/postgres ./internal/queues
PASS (SQLite, PostgreSQL 16.16, and queue package; exit 0).

go test ./internal/queues -run '^$' -bench '^BenchmarkQueueClaimAndComplete$' -benchtime=100x -count=3 -benchmem
PASS (SQLite and PostgreSQL 16.16; raw results in docs/performance/v0.8-queues.md).

go test -json -count=1 -run '^Test(QueueEnqueueAndScope|QueueFencingRetriesAndDeadLetters|ScheduleTickRestartAndConcurrentOccurrence|PostgresSchedulerJoiningAndSessionLoss|DurableQueuesMigration)$' ./internal/queues ./internal/persistence/postgres ./internal/persistence/sqlite
PASS: local JSON predicate found all six required PostgreSQL queue and paired migration pass events.
```

The task-specific SQL migration tests check fresh and upgrade schemas, checksums, preserved schedules, constraints and migration catalogs. Both regular and race runs used PostgreSQL 16.16.

## Deviations and limits

No spec correction was needed. The stock build contains no trusted job handler; consequently no public queue routes are enabled and the PostgreSQL worker exits with a diagnostic. Schedule definitions, queue repository methods and tables remain internal. This phase supports UTC fixed intervals, not cron/calendar expressions; delivery is at least once; HTTP serving remains one process per schema. The queue microbenchmark is a serial repository fixture, not a production capacity guarantee. The Windows `./...` expansion issue is a local command limitation; explicit package-root patterns covered the full Go source tree. CI continues to execute `./...` on Ubuntu.
