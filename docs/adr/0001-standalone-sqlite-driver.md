# ADR 0001: Standalone SQLite driver

- Status: Accepted
- Date: 2026-12-08

## Context

nucleus v0.1 needs an embedded SQLite database for its standalone profile. The
initial distribution must not require external services, and builds should not
depend on a platform C compiler. The driver must integrate with Go's
`database/sql` package and support the SQLite behavior required by the design,
including WAL mode, foreign-key enforcement, and busy timeouts.

## Decision

Use `modernc.org/sqlite` at the version pinned in `go.mod` (`v1.64.0` at the
time of this decision).

The module is a pure-Go SQLite implementation and exposes a `database/sql`
driver, so nucleus can build without CGO while keeping persistence behind
standard Go interfaces. Its source distribution declares the BSD 3-Clause
license, which is compatible with this project's Apache-2.0 distribution when
the required notices are retained. The reviewed module version requires Go
1.26, which is reflected in `go.mod`.

## Consequences

- Standalone builds do not require a C toolchain or a separately installed
  SQLite library.
- Later persistence work must explicitly enable foreign keys on every
  connection, select WAL mode, set a bounded busy timeout, and test those
  settings; choosing the driver does not enable them automatically.
- The driver has a larger generated-code and transitive-dependency footprint
  than CGO-backed alternatives. Dependency updates require license, release,
  compatibility, and test review before changing the pinned version.
- SQLite remains limited to one active nucleus server per database on a local
  filesystem. Network filesystems and distributed failover are unsupported.
- The SQLite opener rejects Windows UNC and device-namespace paths. Unix mount
  paths do not reveal whether their backing filesystem is local, so operators
  must verify that the configured database path is not on a network-mounted
  filesystem as part of deployment checks.

## Alternatives considered

`github.com/mattn/go-sqlite3` is mature and widely used, but it requires CGO
and a working C toolchain. That conflicts with the standalone distribution
goal, so it is not selected for v0.1.
