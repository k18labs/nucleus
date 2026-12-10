# Task 2 — Durable queue repository

The new Go package implements the tenant and worker operations over migration 21. SQLite and PostgreSQL use shared job transitions and attempt-history writes. Each claim updates the job, opens its attempt, and advances the project's fairness cursor in one transaction. SQLite acquires its write lock before selecting work. PostgreSQL locks the candidate job and project cursor with `FOR UPDATE SKIP LOCKED`, then checks capacity in a fresh read-committed statement while holding those locks.

## Service and worker handoff

- Construct the repository with `NewRepository(db *dbx.DB, projectLimit int) (Repository, error)`. All workers for an installation must receive the same positive project cap. Queue definitions supply a second per-queue cap. A leased job occupies a slot until completion, cancellation acknowledgement, or expiry recovery commits.
- Register queues using their name, concurrency limit and retry policy. The repository generates their IDs. Repeating the same definition in the same project returns its original ID. Changing the settings returns `ErrConflict`.
- `Enqueue` and `CancelJob` take `audit.Metadata` after the operation time. Set action to `job.enqueue` or `job.cancel`, target type to `job`, outcome to `success`, and supply a canonical request UUID. The transaction sets the target to the job ID. The audit schema records service actions with a NULL actor, following storage recovery. Project users and operators retain their actor identity. Replaying an identical mutation does not append another success event.
- Only the queue package can mint a `WorkerScope`. Claims filter the registered handler names and return the retry policy with the lease. Workers use the injected UTC time for the claim, heartbeat, recovery, and terminal transitions. All SQL comparisons use microsecond precision. Normal lease mutations require an unexpired, matching token. Recovery requires the matching token and checks the stored deadline after any renewals.
- An active cancellation request preserves the token. Heartbeats report the request without extending the deadline. Acknowledgement or expiry recovery closes the attempt and releases capacity. A late success, failure, or duplicate acknowledgement cannot overwrite cancellation.
- Enqueue hashes the handler and canonicalized JSON with SHA-256 and scopes the key by project, queue and principal type/ID. Object member ordering and whitespace are normalized. JSON numbers preserve their spelling. Read operations return the engine's serialized JSON, so handlers should interpret the JSON value.

## Evidence

All PostgreSQL runs used the loopback PostgreSQL 16.16 fixture with `POSTGRES_TEST_REQUIRED=1`, `POSTGRES_TEST_VERSION_NUM=160016`, and its explicit test DSN. The integration helper checked the live server version. Each test used an isolated schema.

- RED before implementation: `go test ./internal/queues -count=1` exited 1 with `undefined: Repository`, `undefined: Queue`, and `undefined: WorkerScope`. The subsequent audit-contract test also failed to compile until enqueue and cancellation accepted audit metadata.
- GREEN on the final tree: `go test -count=1 -v ./internal/queues` passed in 5.277s. Eight contract tests passed on each engine, and PostgreSQL passed its additional held-job-lock test. The SQLite subtest for PostgreSQL row locks was explicitly skipped.
- Final race run including renewal at the old deadline and repeated crash exhaustion: `go test -race -count=1 ./internal/queues` passed in 9.451s. The preceding `go test -race -count=1 ./internal/queues ./internal/persistence/sqlite ./internal/persistence/postgres` passed all three packages in 9.286s, 13.554s, and 10.418s respectively.
- `go test -count=6 -run 'TestQueueConcurrencyAndFairness|TestConcurrentProjectCapacityAcrossQueues|TestPostgresSkipsLockedJob' ./internal/queues` passed in 9.768s during implementation. `go vet ./internal/queues` passed on the final tree.

The aggregate capacity test releases sixteen concurrent claimers across four queues in one project. It checks both the number of distinct leased queues and the database count of leased jobs against the project cap of two. Separate assertions cover a one-slot queue and fair selection when another project has never received a turn. The PostgreSQL lock test holds a transaction open on the oldest job and requires a worker to claim the next one before its deadline.

The rollback tests force an AFTER INSERT failure, supply invalid audit metadata, and interrupt the attempt-history invariant. They check that an idempotency key can be reused after a failed enqueue, that failed cancellation leaves the job pending, and that a failed attempt close leaves the lease intact. The state tests exercise pending and active cancellation, stale tokens, retry availability, terminal failure, and dead letters. Testing a database-backed lease after its deadline models the stale state a worker crash leaves behind. Process kill/restart tests and performance measurements belong to the worker milestone.

## Files and self-review

`internal/queues/types.go` defines the contract. `repository.go` owns tenant operations and transactional audit. `claim.go` and `lease.go` are additional files separating claim selection from attempt completion and recovery. `sqlite.go` and `postgres.go` isolate engine-specific locking. `repository_contract_test.go` runs the cases against both engines.

Reviewed project and queue predicates, read-committed capacity checks, expired-token handling, cancellation precedence, row/attempt atomicity and error redaction. The service still owns authorization, handler registration, and configuration-based payload bounds. The worker runtime owns polling, time synchronization and recovery scheduling. No throughput measurements were taken for this repository task.

## Review fix round 1

A worker can block on SQLite's writer lock or PostgreSQL's job row after supplying its operation time. Renewal, success, failure, cancellation acknowledgement and expiry recovery now lock the job with its current token, read its stored deadline, and sample the repository clock while holding the lock. The production clock is `time.Now`. Paired tests inject a clock that crosses the deadline before releasing the lock. Recovery requires that the same token has actually expired, even if the caller supplied a future time.

Queue payloads and completion results are UTF-8 JSON values with at most 64 levels of nested arrays or objects. Decoded keys and strings must contain no U+0000. Numeric validation allows up to 131,072 digits left of the decimal point and 16,383 digits right of it after applying the exponent. It checks these limits with integer arithmetic on the number's textual representation. The tests cover both limits, oversized exponents, NULs in keys and values, and a valid literal backslash followed by `u0000`. PostgreSQL documents the underlying storage limits in its [JSON](https://www.postgresql.org/docs/16/datatype-json.html) and [numeric](https://www.postgresql.org/docs/16/datatype-numeric.html) type references.

The project-capacity test now checks the upper bound immediately after concurrent claims, fills any free slots sequentially, then requires the third claim to return empty. This accounts for workers that skip a currently locked project.

- Before the fix, `go test -count=1 -run 'TestLeaseExpiresWhileWaitingForWriter|TestPortableQueueJSON' ./internal/queues` failed. Each engine allowed renewal and completion after the lock wait. SQLite also accepted the invalid JSON values.
- After the fix, `go test -count=3 -run 'TestLeaseExpiresWhileWaitingForWriter|TestPortableQueueJSON|TestConcurrentProjectCapacityAcrossQueues' ./internal/queues` passed all three repetitions in 11.845s.
- `go test -race -count=1 ./internal/queues ./internal/persistence/sqlite ./internal/persistence/postgres` passed in 16.803s, 14.517s, and 17.425s respectively. All PostgreSQL runs required the live 16.16 fixture. `go vet ./internal/queues` passed.

The schema, handler interface and project concurrency settings remain as described in the original handoff. The clock check above supersedes the original deadline-check behavior.
