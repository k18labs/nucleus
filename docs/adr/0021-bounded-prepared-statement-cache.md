# ADR 0021: bounded prepared statement cache for shared SQL

- **Status:** Accepted
- **Date:** 2026-12-10

## Context

The v1.0 realtime workload repeatedly validates the same session and project membership and reads current policy, collection schema, and record data for every delivered event. A Linux Docker Desktop CPU profile attributed 39.4% of sampled CPU cumulatively to SQLite SQL preparation and parsing before reuse. Authentication and authorization state must still be read for each event so that session, membership, and policy revocations are not hidden by a result cache.

## Decision

The shared `dbx.DB` wrapper prepares and reuses SQL statements by the final dialect-specific SQL string. The cache has a hard limit of 128 statements per wrapper. Once full, unseen SQL executes through the existing uncached path. `NativeDB` shares the same cache; transactions retain their current transaction-bound execution path. `dbx.DB.CloseStatements` closes cached statements, and the core database owner calls it before closing the pool.

This caches query plans only. It does not cache rows, identity scopes, policies, schemas, or authorization outcomes. Existing database isolation and query ordering remain responsible for current reads.

## Consequences

- Repeated statements avoid reparsing on each database connection after their first use.
- Prepared statement count is bounded per wrapper and released during normal core shutdown.
- A wrapper that sees more than 128 distinct statements uses the uncached path for later unseen statements; no eviction or unbounded growth occurs.
- Separate wrappers around one pool maintain separate bounded caches. The serving core uses one shared wrapper.
- The Windows and Docker Desktop Linux realtime measurements remain variable. The design p95 gate is not declared met from one favorable sample; repeat reference-host measurements after this change.
- PostgreSQL prepared-statement behavior and performance require a live PostgreSQL benchmark. Unit tests cover cache lifecycle and SQL rebinding; repository conformance tests cover existing semantics.
