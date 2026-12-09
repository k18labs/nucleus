# ADR 0012: Transactional outbox and project-scoped realtime delivery

## Status

Accepted for v0.6 development. This decision describes the SQLite standalone implementation; it does not claim production scale or a stable public API.

## Context

Record changes need durable ordered delivery without exposing record bodies or losing the mutation/event relationship. WebSocket connections must use the same current identity and authorization rules as REST, and memory use must stay bounded when clients stop reading.

## Decision

- Append minimal event metadata to the project-scoped SQLite outbox in the same transaction as record create, update or delete. A committed mutation has its corresponding event; an append failure rolls the mutation back.
- Poll the outbox by project sequence. Recheck live session, membership and record policy before each delivery. The WebSocket adapter sends event IDs, sequence, type, collection/resource IDs and version only.
- Issue a short-lived, single-use ticket through authenticated REST. Keep ticket state in process memory and present the value only in the WebSocket authentication subprotocol. Browser Origin must exactly match the configured origin.
- Bound ticket count, connections, subscriptions, frame size, replay pages, queues and retention. Slow consumers are resynchronized and disconnected.
- Deliver at least once within retention. Clients deduplicate by event ID and fetch authorized REST snapshots after a subscription watermark or `resync_required`. A missing cursor requests resynchronization; an explicit empty cursor resumes from sequence zero. Event ordering is per project only.
- Keep the first transport to the existing REST and WebSocket adapters in the modular Go monolith. Do not add a broker, custom channels, record payload replication, or a separate service.

## Consequences

SQLite outbox state survives process restart, while tickets and open subscriptions do not; clients request a fresh ticket and reconnect after restart. Polling introduces configurable delivery delay and one active server per SQLite database. Delivery is not exactly once and has no global cross-project order. PostgreSQL notifications may later wake a poller, but the durable outbox remains the source of truth. Any future backend must preserve project scoping, current-policy checks and bounded replay.

## Evidence and limits

See [v0.6 compatibility](../compatibility/v0.6.md), [realtime performance measurements](../performance/v0.6-realtime.md), the [protocol](../api/realtime.md), and Task 1–6 reports under `.superpowers/sdd/2026-12-09-nucleus-v0.6-realtime/`. Independent whole-branch review and Linux reference-host performance remain outstanding.
