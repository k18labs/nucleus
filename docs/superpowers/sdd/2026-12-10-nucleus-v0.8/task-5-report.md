# Task 5 — UTC interval scheduler

Trusted Go services can create, read, update, and disable schedules within a project. Creation schedules the first occurrence one interval from the service clock. Updating the definition resets that phase and retains the enabled or disabled state. Intervals range from one minute through 365 days in whole milliseconds, matching migration 21. The cursor and occurrence key use UTC microseconds on both databases.

Each poll processes up to its configured batch size, with one short transaction per schedule. An eligible schedule advances directly to the next future interval. The scheduler skips occurrences at or before its startup cutoff. For a late live poll, it enqueues only the most recent due occurrence. A deterministic UTC occurrence key, the database uniqueness constraint, audit append, and cursor advance make concurrent polls and retries safe. Trusted services check handler membership on creation and update. Payload limits are checked again on job generation. Workers claim only handlers from their local registry. If a registered handler's existing schedule exceeds a newly reduced payload limit, the scheduler advances its cursor and records a redacted `schedule.skip` event.

SQLite uses the existing single server and writer transaction. PostgreSQL elects one scheduler per application schema using a session advisory lock in its own lock class. As of fix round 1, a standby inherits the cutoff of the live scheduler group on takeover. The elected scheduler performs every schedule transaction on the exact connection holding the lock. Losing that connection prevents further mutations on that session. Exiting the election callback discards the physical connection so its session locks cannot return to the pool.

Task 6 should construct `NewScheduler(service, cfg.PollInterval, cfg.RecoveryBatchSize)` with the same queue service and registry as its workers. Each running PostgreSQL scheduler reserves one database pool slot. Allow at least a second slot for jobs and service requests. Treat a scheduler database error as a runtime lifecycle failure and allow the supervisor or another worker process to resume scheduling. The SQLite scheduler uses the server's existing pool.

## Verification

The first test run failed to build because the schedule definition, service entry points, and scheduler were missing. The paired tests then exercised scope and input validation, both DST changes, a thousand years of elapsed intervals, duplicate and concurrent ticks, transactional audit rollback, startup skipping, batch limits, handler removal, and lowered payload limits. An additional SQLite test closes and reopens the database file. A PostgreSQL integration test terminates the elected scheduler's backend and checks that a standby takes ownership.

The following checks ran with `POSTGRES_TEST_DSN` set to the isolated loopback fixture, `POSTGRES_TEST_REQUIRED=1`, and `POSTGRES_TEST_VERSION_NUM=160016`.

```text
go test -count=1 ./internal/queues
ok      github.com/k18labs/nucleus/internal/queues      31.962s

go test -count=1 -race ./internal/queues
ok      github.com/k18labs/nucleus/internal/queues      41.432s

go vet ./internal/queues
(exit 0, no output)
```

## Fix round 1

The initial regressions reproduced both findings. When a standby joined ten seconds after an occurrence was due and the leader died before inserting it, the v21 worker advanced the cursor with zero jobs. With two different handler registries, the leader enqueued three eligible local jobs and omitted the fourth eligible peer job.

Migration 22 adds one scheduler metadata row to each engine and preserves v21 schedules. SQLite records its standalone startup cutoff in that row. PostgreSQL serializes joins with a short row lock. The first member takes an exclusive transaction advisory lock, writes the UTC cutoff, and acquires shared session membership before commit. A concurrent join inherits that cutoff. Every leader and standby holds shared membership until its dedicated connection closes. A separate exclusive lock elects the writer. After all members exit, the next process acquires exclusive membership and replaces the cutoff to skip the outage. Each participant uses the single reserved connection already required for scheduler leadership.

Schedule creation and update require a trusted project service and a handler in that service's registry. The elected scheduler materializes those approved definitions for the installation during rolling upgrades. A process with an empty registry exits before entering the election or reserving a connection. Local worker claim filters continue to require a registered handler. Operators should disable a schedule before retiring its last capable worker and keep queue payload limits consistent across participants.

Regression coverage includes leader termination before insertion, one timestamped job after standby takeover, simultaneous cold starts sharing a cutoff, fresh cold startup after all sessions close, empty registries leaving ownership free, and delivery of peer-only jobs to a capable worker. Migration tests exercise fresh catalogs, upgrades from v20, and upgrades with live v21 schedule data.

All checks below used the loopback PostgreSQL fixture with `POSTGRES_TEST_REQUIRED=1` and `POSTGRES_TEST_VERSION_NUM=160016`.

```text
go test -count=3 -run 'TestPostgresScheduler|TestSchedulerWithNoHandlers|TestScheduleForPeer|TestSchedulerRunSkips' ./internal/queues
ok      github.com/k18labs/nucleus/internal/queues      7.615s

go test -count=1 ./internal/queues ./internal/persistence/sqlite ./internal/persistence/postgres
ok      github.com/k18labs/nucleus/internal/queues                 38.704s
ok      github.com/k18labs/nucleus/internal/persistence/sqlite      1.274s
ok      github.com/k18labs/nucleus/internal/persistence/postgres   14.087s

go test -count=1 -race ./internal/queues
ok      github.com/k18labs/nucleus/internal/queues      45.456s

go vet ./internal/queues ./internal/persistence/sqlite ./internal/persistence/postgres
(exit 0, no output)
```
