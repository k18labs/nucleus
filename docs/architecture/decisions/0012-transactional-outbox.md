# ADR 0012: Transactional record-change outbox

- **Status:** Accepted
- **Date:** 2026-12-09
- **Decision owners:** nucleus maintainers

## Context

Realtime delivery must not announce a record mutation that later rolls back, or miss a mutation that commits just before a process crash. The standalone database is SQLite; later PostgreSQL replicas will need to poll durable state instead of relying on process-local notifications. Event messages must also avoid retaining or broadcasting raw records.

## Decision

Migration 0013 adds a per-project monotonic sequence head and an append-only-by-convention `outbox` table. Record create, update and delete operations append one minimal event in the same SQLite transaction as the mutation. The event stores a random event ID, project-local sequence, event type, collection/resource IDs, record version and UTC creation time; it stores no record body or credentials. A failed append aborts the record mutation.

The repository requires an explicit project scope for event reads and cursor lookup. Cursor IDs only select replay position; they do not grant authorization. Pruning is a bounded maintenance operation using event age, while sequence heads remain so future events do not reuse sequence numbers. Realtime delivery remains at-least-once and later consumers must re-check current policy before sending event metadata.

## Consequences

- Record transactions now include a small event insert and per-project sequence update. SQLite serializes these short writes, matching the standalone profile.
- If outbox storage is unavailable, record writes fail closed rather than commit without a corresponding event.
- Deleted records may be pruned from the outbox before their sequence IDs are reused; sequence IDs are never reused. Old cursors become unresolvable and require resynchronization.
- The design avoids a second durable event payload and avoids leaking record contents through replay.
- A future PostgreSQL adapter must preserve per-project ordering and transactional append; notifications may wake pollers but cannot replace the outbox.

## Validation

Migration and repository tests cover ordered project-scoped reads, event IDs, cursor lookup, bounded pruning, and append rollback for create/update/delete. Historical migrations 0001–0012 remain unchanged.
