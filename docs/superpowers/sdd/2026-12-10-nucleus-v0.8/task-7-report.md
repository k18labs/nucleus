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

## Consolidated whole-change fix wave

The independent review covered `6da8027..711c200`. This wave starts at `711c200`. A separate scoped review of the fix diff is pending.

| Finding | Change and regression evidence |
| --- | --- |
| Important 1 — PostgreSQL CI | The locked-row test now creates an isolated PostgreSQL fixture directly and locks a real candidate row. The workflow requires this test, both crash/reopen cases and the PostgreSQL skew test to pass. Both matrix invocations use the same `scripts/ci/postgres-conformance.jq` with the original rejection of PostgreSQL skips. |
| Important 2 — crash and reopen | `TestWorkerCrashReopen` starts a child using the SQLite embedded runtime or the PostgreSQL worker runtime. The handler calls `os.Exit(27)` after the claim commits. A new database handle observes an open first attempt and a leased job. A fresh runtime opens the same store, waits for natural expiry and completes attempt two. Both attempts must have end timestamps and the ordered outcomes `expired` and `succeeded`. |
| Important 3 — shared lease clock | PostgreSQL claim and fenced mutations query `clock_timestamp()` after the row locks have been acquired. The worker supplies the renewal duration and the repository applies it to database time. Expiry scans use the database statement timestamp, then recovery checks the token and deadline under lock. SQLite retains its existing clock. The real PostgreSQL regression uses one worker clock four seconds behind wall time and another four seconds ahead, with a three-second lease and one allowed attempt. The peer cannot discover or recover the active job and the owner renews and completes it. |
| Important 4 — stalled renewal | Each claim records a process-local monotonic deadline before the repository samples lease time. Each confirmed renewal extends that conservative deadline. The renewal context has the previous deadline, and an independent timer cancels the handler even when the renewal implementation continues blocking after cancellation. Both engines run the stalled-renewal regression alongside the completion/renewal race regression. |
| Important 5 — handler panic | The invocation boundary recovers a panic and returns the fixed terminal handler error. The existing token check fences the failure write. An integration test observes a single failed attempt with no result, then a successful job on the same worker, and checks logs for the private panic string. |
| Important 6 — persistence diagnostics | Worker failures log a fixed operation name, at most once per operation per minute across worker loops. Expected token conflicts and shutdown cancellations are quiet. Fault injection verifies claim, expiry scan and recovery signals, rate limiting, conflict handling and redaction. |
| Important 7 — authenticated service actor | Migration 23 on each engine adds a nullable service name to audit events, constrained to a project, a disjoint actor representation and the existing 1–64 character service-name grammar. The existing Event reader returns the service principal and actor-present flag. Registration, enqueue, cancellation and schedule mutations use the caller's scope. Scheduler-generated jobs and skips use the scoped `queue-scheduler` identity. The public-to-the-module audit reader distinguishes two services on the same project, including a 64-character name. Upgrade fixtures preserve historical operator identities. NewPrincipal still rejects service credentials. |
| Minor A and B — recovery | A deterministic test presents 301 expired leases to a worker with a budget of 300. The first poll requests 256 and 44, and the second handles the remaining lease. The repository fetches identifiers, token, deadline, cancellation flag, attempt count and retry policy. Payload and result data stay out of recovery pages. |
| Minor C and D — measurements and operations | Corrected the historical PostgreSQL median claim p95 to 4.763 ms and identified benchmark source `711c200` and implementation `f63ed99`. The timer retains its monotonic component. The configuration guide, operator migration guide and ADR specify consistent project concurrency and payload limits across workers. |

The ledger records the handler-identity recommendation for the first supported handler. The approved v0.8 handler signature still accepts a project scope and payload.

### Verification environment

Go 1.27.4 on Windows amd64, file-backed SQLite and the local PostgreSQL 16.16 container. `SHOW server_version_num` returned `160016`. All six Go-bearing source roots were included. The existing Windows checkout still rejects `go list ./...` with `pattern ./...: The filename, directory name, or volume label syntax is incorrect.` CI retains the repository-wide pattern on Ubuntu.

The following PowerShell commands reproduce the final package runs and use the exact jq program invoked by CI. The Docker invocation supplies jq 1.8.1 on this host.

```powershell
$env:POSTGRES_TEST_DSN = 'postgres://nucleus_test:nucleus_test@127.0.0.1:55432/nucleus_test?sslmode=disable'
$env:POSTGRES_TEST_REQUIRED = '1'
$env:POSTGRES_TEST_VERSION_NUM = '160016'
$roots = './cmd/... ./internal/... ./tests/... ./benchmarks/... ./console/... ./api/...'.Split(' ')
foreach ($mode in 'normal','race') {
    $options = @()
    $directory = 'nucleus-v08-final-normal'
    if ($mode -eq 'race') {
        $options += '-race'
        $directory = 'nucleus-v08-review-gates'
    }
    $checkDir = Join-Path $env:TEMP $directory
    New-Item -Path $checkDir -ItemType Directory -Force | Out-Null
    Copy-Item scripts/ci/postgres-conformance.jq $checkDir
    $testLog = Join-Path $checkDir "$mode.jsonl"
    go test -mod=readonly -json -count=1 @options @roots > $testLog
    $testExit = $LASTEXITCODE
    docker run --rm --mount "type=bind,src=$checkDir,dst=/checks,readonly" ghcr.io/jqlang/jq:1.8.1 -e -s -f /checks/postgres-conformance.jq "/checks/$mode.jsonl"
    "$mode go_test_exit=$testExit jq_exit=$LASTEXITCODE"
}
go vet ./cmd/... ./internal/... ./tests/... ./benchmarks/... ./console/... ./api/...
git diff --check
```

Observed gate output, with each mode evaluated against its own complete JSON log:

```text
true
normal go_test_exit=0 jq_exit=0
true
race go_test_exit=0 jq_exit=0
```

Each run reported 1,206 passing test/subtest events, 16 skipped test events and zero failures. Of the 34 packages, 26 passed and eight reported no test files. The test skips were unrelated platform-dependent file tests and separately gated RustFS, fresh-install, Chromium and SDK checks. Every required PostgreSQL test event passed. Vet, gofmt and the whitespace check returned exit 0 with no output. Both engines also passed their migration checks, including historical audit identity preservation.

Two negative controls used copies of a successful full JSON log. Removing the pass event for `TestPostgresSkipsLockedJob` yielded `false` and jq exit 1. Appending a skipped `TestUnexpected/postgres` event in the queue package also yielded `false` and jq exit 1.

The final benchmark used the same environment and the following command after both full suites completed.

```text
go test ./internal/queues -run '^$' -bench '^BenchmarkQueueClaimAndComplete$' -benchtime=100x -count=3 -benchmem
PASS
ok github.com/k18labs/nucleus/internal/queues 6.704s
```

Across three samples, median SQLite claim p95 was 1.505 ms at 995.5 claim/complete cycles per second. PostgreSQL claim p95 was 5.456 ms at 120.5 cycles per second. The [performance report](../../../performance/v0.8-queues.md) contains the raw samples and separate historical measurements.

## Final review

The whole-change review of `6da8027..711c200` found seven Important and four Minor issues. The consolidated fix at `84d45c6` addressed all eleven, and the scoped re-review verified every finding as addressed with no new Critical or Important breakage. Full normal/race PostgreSQL CI conformance, negative controls, vet, formatting, and diff checks are recorded above.

The reviewer noted one new Minor behavior: PostgreSQL retry availability is compared using each worker's local clock, so a host clock behind the database can delay a zero-jitter retry until local time catches up. This cannot cause an early lease takeover or stale transition, but it can increase retry latency. The ledger records this for resolution before the first trusted PostgreSQL handler ships. A Repository implementation that indefinitely ignores context cancellation can also leave its worker loop blocked after its handler has been cancelled; the production SQLite/PostgreSQL adapters use deadline-bound contexts and are expected to honor them.
