# Task 4: Bounded worker runtime

Implementation snapshot: `internal/queues/worker.go`, `internal/queues/worker_test.go`, and queue configuration in `internal/config/config.go` / `config_test.go`.

Initial verification (PostgreSQL 16.16 was required via `POSTGRES_TEST_REQUIRED=1`):

- `go test -count=1 ./internal/queues ./internal/config` — passed on SQLite and PostgreSQL.
- `go test -count=1 -race ./internal/queues ./internal/config` — passed on SQLite and PostgreSQL.
- `go vet ./internal/queues ./internal/config` — passed.
- `git diff --check` — passed.

Independent review found two important lifecycle races and one configuration gap. Fix work and scoped re-review are tracked in the SDD ledger and appended here.

## Fix round 1

Addressed both Important findings and the configuration mismatch:

- Renewal errors caused by stopping a handler after normal completion no longer mark the lease fenced. A deterministic barrier test holds renewal in flight until the handler finishes and verifies three jobs still complete.
- If Complete or Fail conflicts because cancellation was recorded after the last heartbeat, the worker attempts `AcknowledgeCancellation` using the same fenced token. A barrier test races persisted cancellation against completion. A stale token still cannot change state.
- NewWorker rejects payload/result limits that differ from the service limits.
- Expired recovery processes the configured batch in bounded pages of at most the repository page limit (256), preserving configured limits through 1000.
- `ProjectConcurrencyLimit` is applied when constructing the repository in Task 6; the worker cannot inspect arbitrary Repository implementations for their internal cap. Task 6 must pass the same validated config value used by the worker.

Required PostgreSQL 16.16 verification (`POSTGRES_TEST_REQUIRED=1`, `POSTGRES_TEST_VERSION_NUM=160016`):

- `go test -count=1 ./internal/queues ./internal/config` — passed (SQLite and PostgreSQL).
- `go test -count=1 -race ./internal/queues ./internal/config` — passed (SQLite and PostgreSQL).
- `go vet ./internal/queues ./internal/config` — passed.
- `git diff --check` — passed.
