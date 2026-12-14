# ADR 0002: Canonical per-database single-server lock

- Status: Accepted
- Date: 2026-12-08

## Context

Standalone nucleus uses SQLite WAL on a local filesystem. SQLite coordinates
database access, but the v0.1 lifecycle also needs one owner for migrations,
listeners, and process-local services. Starting a second server for the same
database could otherwise create competing lifecycle owners. A lock must be
obtained before a mutating command opens the database or a server opens a
listener, must fail without waiting, and must be released on every error and
shutdown path.

The lock must work across processes on supported local filesystems. An
in-memory mutex or PID file cannot provide that guarantee. Implementing OS lock
protocols directly would add avoidable platform-specific security and
correctness risk.

## Decision

`serve`, `init`, and `migrate` use the reviewed, pinned
`github.com/gofrs/flock` dependency. nucleus derives a lock file by resolving
the database path to an absolute, cleaned local path, resolving available
symlinks, normalizing case on Windows, and appending `.lock`. Parent directories
needed for a new local database are created owner-only. Lock files request
owner-only permissions.

Acquisition is non-blocking. A conflict returns an actionable error and no
listener is opened. `serve` holds the lock until bounded HTTP shutdown finishes
and SQLite is closed. Maintenance commands hold it until their database work is
closed. Startup defers release immediately after acquisition so validation,
migration, database, and listener errors all release it.

`doctor` opens the database with SQLite `mode=ro`, does not create or chmod
database files, and does not change journal mode. It does not take the exclusive
lifecycle lock, so it can inspect an initialized database while a server owns
the lifecycle lock. This relies on SQLite's read-only WAL support and may still
wait up to the configured busy timeout when the database is busy.

## Consequences

- Exactly one nucleus lifecycle owner can mutate or serve a local database at a
  time, including when path spellings differ but canonicalize to the same file.
- A crashed process relies on the operating system to release the advisory file
  lock; the lock file itself may remain and is not evidence that a process is
  alive.
- This is an advisory local-filesystem guarantee, not distributed consensus.
  Network filesystems are unsupported, and the lock does not provide failover.
- Filesystem canonicalization can only resolve path components that exist. The
  database parent is therefore the stable unit for a not-yet-created database.
- Future PostgreSQL deployments need a database-backed migration/leadership
  design and must not reuse this file-lock decision as a distributed lock.
