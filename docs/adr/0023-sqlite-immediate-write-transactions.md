# ADR 0023: acquire SQLite writer admission at transaction start

- **Status:** Accepted
- **Date:** 2026-12-10

## Context

Nucleus uses SQLite in WAL mode with multiple bounded connections. A deferred
transaction can read a snapshot before it owns the single SQLite writer slot.
If another transaction commits a write before the first transaction upgrades
to a writer, the upgrade can fail with `SQLITE_BUSY`/`SQLITE_BUSY_SNAPSHOT`.
This is especially consequential for session revocation and administrative
mutations, which must recheck live authorization and append audit events in one
transaction.

## Decision

Writable SQLite pools opened by `internal/persistence/sqlite.Open` set the
maintained driver's `_txlock=immediate` option. Write transactions reserve the
SQLite writer slot before taking their first read snapshot. Competing write
transactions wait under the existing 5-second SQLite busy timeout; readers and
read-only diagnostic pools retain their existing behavior. PostgreSQL is
unchanged.

## Consequences

- Concurrent application writers serialize at transaction start, avoiding
  stale-snapshot lock upgrades for repository transactions.
- Write transactions that only read for an extended period still hold the
  writer reservation; callers must keep them short and never perform network or
  password-hashing work inside them.
- The option is configured on writable pools, so direct SQL transactions from
  those pools receive the same semantics. External processes remain subject to
  SQLite's own busy handling.
- The SQLite pool regression verifies a second writer waits and proceeds after
  release. The session-revalidation race test passed five race-instrumented
  repetitions, and the full Linux/PostgreSQL race suite passed after this
  change. Wider performance impact should be monitored under the documented
  concurrent-write workloads.
