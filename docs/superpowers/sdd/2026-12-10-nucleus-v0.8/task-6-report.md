# Task 6 — Worker process lifecycle

SQLite serving starts an embedded worker and interval scheduler when a trusted module has registered a handler. Closing the server cancels both before closing its pool and releasing instance ownership. An unfinished handler leaves a recoverable database lease. An embedded scheduler failure shuts down the server and reaches the caller of Serve or Close.

PostgreSQL serving leaves queue execution to a separate process. `nucleus worker --config <path>` reads the shared TOML schema, validates database and queue settings and verifies the current migration catalog. Run `nucleus migrate` or start the server before launching workers against a new schema. The worker needs at least two pool connections, including the one its scheduler reserves. Worker startup requires neither the server's listener TLS keys nor access to its object store. Losing the scheduler session cancels the worker, releases its pool and returns an error.

Both roles use the same built-in handler registry factory. The stock v0.8 build contains no supported job handler. An empty PostgreSQL worker exits with a diagnostic. An empty SQLite server registry creates no queue background tasks. No public queue or schedule route was added.

## Verification

The initial tests failed at worker command dispatch and at compilation of the missing core lifecycle functions. Integration tests then used an actual SQLite file and isolated PostgreSQL schemas. Two worker subprocesses with trusted fixture handlers acquired separate jobs and returned their process IDs while a server served the same schema. The fixture gave workers the server's occupied addresses, absent TLS files and a separate unused storage path. A forced PostgreSQL fixture backend disconnect exercised scheduler failure. SQLite tests covered empty and populated registries, runtime project and result limits, cancellation of a running handler and lease persistence after server shutdown.

The following runs required PostgreSQL 16.16 using `POSTGRES_TEST_REQUIRED=1`, `POSTGRES_TEST_VERSION_NUM=160016` and the loopback fixture's `POSTGRES_TEST_DSN`. The core package's optional RustFS and Chromium checks run separately from the queue lifecycle tests.

```text
go test -count=1 ./cmd/nucleus ./internal/config ./internal/core
ok      github.com/k18labs/nucleus/cmd/nucleus       4.181s
ok      github.com/k18labs/nucleus/internal/config   0.093s
ok      github.com/k18labs/nucleus/internal/core    83.187s

go test -count=1 -race -run 'Test(Worker|PostgresTwoWorkerProcessesAlongsideServer|EmbeddedQueue)' ./internal/core ./cmd/nucleus
ok      github.com/k18labs/nucleus/internal/core    6.692s
ok      github.com/k18labs/nucleus/cmd/nucleus      1.786s

go vet ./cmd/nucleus ./internal/config ./internal/core ./internal/queues
(exit 0, no output)
```

## Worker observations for follow-up

- The Task 4 renewal test drives the worker with the wall clock while the fixture repository clock stays fixed. Use a shared advancing clock and prove that the job survives its initial lease deadline.
- The claim path computes its lease deadline before acquiring the write transaction. Investigate whether a delayed SQLite writer can receive an already expired lease, and check PostgreSQL for the same timing condition. This requires a contention regression before declaring a defect.

## Fix round 1

SQLite startup now waits until the scheduler has persisted its epoch, completed its first bounded poll, and launched the configured worker pool. These steps precede listener binding and readiness. A subsequent listener failure cancels and joins the embedded runtime before releasing storage and database ownership.

`TestEmbeddedQueueInitializationPrecedesListenersAndReadiness` injects a SQLite trigger that rejects the epoch update and reserves the HTTP port. Before the fix, Start reported a listener error. With the fix, it first reports the epoch failure and produces no ready log. Removing the trigger allows the next attempt to reach the occupied listener. A final successful restart verifies cleanup and checks the persisted epoch at readiness.

Checks used the required PostgreSQL 16.16 fixture and SQLite.

```text
go test -count=3 -run '^TestEmbeddedQueue' ./internal/core
ok      github.com/k18labs/nucleus/internal/core    2.930s

go test -count=1 ./internal/core ./internal/config ./internal/queues
ok      github.com/k18labs/nucleus/internal/core    91.382s
ok      github.com/k18labs/nucleus/internal/config   0.155s
ok      github.com/k18labs/nucleus/internal/queues  40.010s

go test -count=1 -run '^TestWorkerCLI' ./cmd/nucleus
ok      github.com/k18labs/nucleus/cmd/nucleus      1.900s

go test -count=1 -race -run 'Test(Worker|EmbeddedQueue|PostgresTwoWorkerProcessesAlongsideServer|Scheduler|PostgresScheduler)' ./internal/core ./internal/queues ./cmd/nucleus
ok      github.com/k18labs/nucleus/internal/core    9.727s
ok      github.com/k18labs/nucleus/internal/queues  27.525s
ok      github.com/k18labs/nucleus/cmd/nucleus      1.934s

go vet ./cmd/nucleus ./internal/config ./internal/core ./internal/queues
(exit 0, no output)
```
