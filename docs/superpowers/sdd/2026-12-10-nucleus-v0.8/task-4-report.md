# Task 4: Bounded worker runtime

Implementation snapshot: `internal/queues/worker.go`, `internal/queues/worker_test.go`, and queue configuration in `internal/config/config.go` / `config_test.go`.

Initial verification (PostgreSQL 16.16 was required via `POSTGRES_TEST_REQUIRED=1`):

- `go test -count=1 ./internal/queues ./internal/config` — passed on SQLite and PostgreSQL.
- `go test -count=1 -race ./internal/queues ./internal/config` — passed on SQLite and PostgreSQL.
- `go vet ./internal/queues ./internal/config` — passed.
- `git diff --check` — passed.

Independent review found two important lifecycle races and one configuration gap. Fix work and scoped re-review are tracked in the SDD ledger and appended here.
