# Task 1 — Versioned durable queue schema

Migration 21 adds `queues`, `schedules`, `jobs`, `job_attempts`, and `queue_claim_cursors` on both database engines. It leaves migrations 1 through 20 intact.

## Repository handoff

- Define a queue with its project-scoped ID and name, `retry_policy_json`, and `concurrency_limit`. Each project may independently reuse an ID or name.
- Use a project-scoped `queue_claim_cursors` row with nullable `last_claimed_at` for fair scheduling. Claims and concurrency accounting belong in the repository transaction.
- Jobs start with `attempts = 0`. Setting `state = 'leased'`, the token, expiry, and incremented attempts must be one write. Clear the token and expiry on any transition out of `leased`. The repository must check the current token and expiry in its lease mutations.
- The three idempotency columns are optional as a group. When supplied, the principal and key must be nonempty and the request hash must contain 32 bytes. The tuple is unique per project, queue, and principal. The schedule and occurrence identifiers are optional as a separate pair. A scheduled job's project and queue must match its parent schedule.
- An open attempt has neither `ended_at` nor `outcome`. Closing an attempt sets both. Supported outcomes are `succeeded`, `failed`, `retry`, `expired`, `released`, and `cancelled`.
- Schedules store a millisecond interval from 60,000 through 31,536,000,000 and one `next_run`. The repository should use fixed-width UTC timestamp text on SQLite for lexical ordering and native `timestamptz` on PostgreSQL. SQLite stores validated JSON text and PostgreSQL uses JSONB.

## RED

With migrations absent, `go test ./internal/persistence/sqlite -run '^TestDurableQueuesMigration$' -count=1` and the same command for `./internal/persistence/postgres` both exited 1. All four fresh and upgrade cases failed with `version 21 checksum is missing: sql: no rows in result set`. The PostgreSQL fixture used the repository Compose service with `POSTGRES_TEST_REQUIRED=1` and `POSTGRES_TEST_VERSION_NUM=160016`.

## GREEN and regression checks

- `go test -v ./internal/persistence/sqlite ./internal/persistence/postgres -run '^TestDurableQueuesMigration$' -count=1` passed all four fresh and upgrade cases. SQLite returned `ok 0.156s`; PostgreSQL returned `ok 1.021s`.
- `go test -count=1 ./internal/persistence/sqlite ./internal/persistence/postgres ./internal/persistence/testdb/...` passed. SQLite returned `ok 1.189s`; PostgreSQL returned `ok 6.796s`. The helper packages reported no test files.
- `go test -count=1 ./internal/persistence/sqlite ./internal/persistence/postgres ./internal/core ./cmd/nucleus` passed against the same migrations before the test refactor. SQLite returned `ok 1.213s`, PostgreSQL `ok 10.749s`, core `ok 83.229s`, and CLI `ok 6.100s`.
- `git diff --check` passed. `gofmt -l` reported no unformatted new Go files.

## Files and self-review

- The paired `0021_durable_queues.sql` files implement the queue schema. The paired `queues_migration_test.go` files verify checksums, fresh installs, and that a project written on version 20 remains readable after upgrading.
- `internal/persistence/testdb/queue_schema.go` provides shared SQL assertions for project and queue foreign keys, lease coherence, attempt bounds and outcomes, idempotency key integrity, and occurrence uniqueness. It checks each engine's specific violation code.
- Existing `migrate_test.go` (PostgreSQL) and `migrations_test.go` (SQLite) needed catalog count updates. The PostgreSQL test now queries the baseline row explicitly and uses a version outside the known catalog for its unknown-version case.
- Reviewed foreign-key direction, uniqueness scope, nullable-field checks, and query indexes. The schedule foreign key includes the queue as well as the project so a job cannot refer to a schedule for a different queue in the same project. The shared test checks the exact foreign-key error with a distinct occurrence value.
- The schema sets the structural constraints. Fair claims, expiration, cancellation, retries, project concurrency totals, schedule advancement, and JSON payload bounds still require the repository and service. No public routes are involved.

## Cooperative cancellation follow-up

Both version 21 migrations now define nullable `jobs.cancel_requested_at` using the engine's existing timestamp representation. The same database check on each engine permits a request only while the job is leased. The repository sets the request while preserving the lease and must clear the request in the same write that leaves the leased state. This lets workers observe cancellation while retaining their fencing token. Pending jobs can transition directly to `cancelled`. Version 21 is still unreleased.

- RED: `go test ./internal/persistence/sqlite ./internal/persistence/postgres -run '^TestDurableQueuesMigration$' -count=1` failed all four fresh and upgrade cases before the migrations changed. SQLite reported the missing column and PostgreSQL returned SQLSTATE 42703.
- GREEN: The same command with `-v` passed all four cases with the required PostgreSQL 16.16 fixture. SQLite returned `ok 0.156s`; PostgreSQL returned `ok 1.020s`. The shared assertions prove the database rejects a request on pending jobs, persists a request alongside the live lease, and requires the request to be cleared on transition to `cancelled`.
- The complete SQLite and PostgreSQL persistence packages passed with `go test -count=1 ./internal/persistence/sqlite ./internal/persistence/postgres`. SQLite returned `ok 1.096s`; PostgreSQL returned `ok 6.542s`. Staged whitespace checks passed.
