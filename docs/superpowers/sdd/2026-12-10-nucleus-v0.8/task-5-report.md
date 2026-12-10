# Task 5 — UTC interval scheduler

Trusted Go services can create, read, update, and disable schedules within a project. Creation schedules the first occurrence one interval from the service clock. Updating the definition resets that phase and retains the enabled or disabled state. Intervals range from one minute through 365 days in whole milliseconds, matching migration 21. The cursor and occurrence key use UTC microseconds on both databases.

Each poll processes up to its configured batch size, with one short transaction per schedule. An eligible schedule advances directly to the next future interval. The scheduler skips occurrences at or before its startup cutoff. For a late live poll, it enqueues only the most recent due occurrence. A deterministic UTC occurrence key, the database uniqueness constraint, audit append, and cursor advance make concurrent polls and retries safe. Registry membership and payload limits are checked on creation, update, and job generation. If a registered handler's existing schedule exceeds a newly reduced payload limit, the scheduler advances its cursor and records a redacted `schedule.skip` event.

SQLite uses the existing single server and writer transaction. PostgreSQL elects one scheduler per application schema using a session advisory lock in its own lock class. A standby retains its process startup cutoff on takeover. The elected scheduler performs every schedule transaction on the exact connection holding the lock. Losing that connection prevents further mutations on that session. Exiting the election callback discards the physical connection so its session locks cannot return to the pool.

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
