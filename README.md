# nucleus

nucleus is a self-hosted backend platform under active development. The v0.1
foundation is a local, modular Go monolith with strict configuration, SQLite
persistence, a project catalog, lifecycle commands, and an expiring local
enrollment credential. Authentication, public project APIs, the administration
console, storage APIs, realtime, queues, secrets, and functions are not enabled
in v0.1.

## Local quick start

```console
go run ./cmd/nucleus init
go run ./cmd/nucleus doctor
go run ./cmd/nucleus serve
```

`init` exclusively creates `nucleus.toml` when it is absent, applies SQLite
migrations, creates the `Starter Project`, and creates a single-use enrollment
token valid for 15 minutes. It prints only the token file path and expiry. It
never prints the credential and never creates a default password. A repeated
`init` preserves the existing config, starter project, and verifiable unexpired
token.

The default local files are:

- `nucleus.toml`
- `data/nucleus.db`
- `data/bootstrap.token`

Relative data paths are resolved from the configuration file's directory. Use
`--config PATH` after `init`, `migrate`, `doctor`, or `serve` to select another
configuration.

## Commands

- `nucleus init` creates the local foundation without overwriting config.
- `nucleus migrate` applies checksummed embedded SQLite migrations.
- `nucleus doctor` checks the migration catalog, foreign keys, and SQLite
  integrity for an initialized database.
- `nucleus serve` starts loopback-only HTTP health endpoints.
- `nucleus version` prints the CLI version.

The only v0.1 HTTP routes are `GET /health/live` and `GET /health/ready`.
Project data is deliberately not exposed before authenticated scope middleware
exists.

## Enforced v0.1 limits

These are implementation limits, not performance claims:

- one active `serve`, `init`, or `migrate` process per canonical local SQLite
  path, enforced with a non-blocking cross-process lock;
- local filesystem SQLite only, with WAL, foreign keys on every connection, a
  5-second busy timeout, and at most four open connections;
- loopback HTTP only;
- a 15-minute bootstrap token containing 32 random bytes, stored as a
  mode-0600 file where supported; SQLite stores only its SHA-256 hash;
- 30-second bounds on init, migration, and doctor work;
- at most 5 seconds to drain HTTP work during shutdown.

No benchmark targets in `design.md` have been measured yet. Network filesystems,
distributed failover, PostgreSQL, backups, public enrollment, authentication,
and external key providers remain later design and implementation decisions.
See [the single-server lock ADR](docs/adr/0002-single-server-lock.md) for the
SQLite process model.

## Development checks

```console
go test ./...
go vet ./...
go test -race ./...
```

Report security issues through the private process in [SECURITY.md](SECURITY.md).
