### Task 3: Privacy-safe legacy replay epoch

**Carryover:** Close the Important issue in `.superpowers/sdd/2026-12-09-nucleus-v0.6-hardening/review-361e3f8..d698e84-report.md`: migration 0017 currently emits a recovery cue only when a retained delete exists and uses the highest delete sequence. A row-restricted client can infer hidden deletion activity from whether and where the cue arrives.

**Objective:** Replace delete-dependent cutover selection and position with a durable schema-upgrade checkpoint whose project selection and sequence do not depend on hidden event types. Preserve stale-snapshot recovery for pre-tombstone schema-15 databases, including the staged schema-15 → schema-16 → schema-18 upgrade where migration 0016 created tombstone storage but did not backfill deletes that happened before 0016. A populated schema-16 database with retained deletes and intact tombstones must continue normal event replay without an unnecessary checkpoint skip.

**Compatibility design:** Keep applied migrations 0014–0019 immutable. Migration 0018 creates project replay-checkpoint storage and captures the starting schema version. Source versions through 15 and source 17 receive each existing project's full migration-time head. Source 16 uses the recorded schema-16 timestamp epoch and checkpoints each project's highest retained sequence at or before that epoch, so post-0016 tombstoned events replay normally. Migration 0020 repairs already-applied superseded migration-19 checkpoints for source versions through 15 and 17 using migration 0018's applied timestamp, restoring only projects that existed at that boundary. Source 16 checkpoints remain unchanged. Keep checkpoint repair and migration application atomic.

**Tests first:**

- Create otherwise identical pre-tombstone histories with the same project head and cursor, differing only in one private `record.updated` versus `record.deleted` event. Upgrade and drive replay for row-restricted clients. Compare exact peer-visible message frames and sequence fields; the complete observable traces must match.
- Repeat the comparison through populated schema-15 → schema-18 WebSocket upgrades and through staged schema-15 → schema-16 → schema-18 upgrades, decoding frames from real peer connections. The private event differs only by update versus delete; visible rows, cursor, project head, and all public IDs remain matched.
- Preserve the positive schema-15 stale snapshot case: the authorized owner receives an eventless snapshot cue, with no row or sequence metadata, and its current snapshot removes the deleted record. The cue is queued before the internal offset advances.
- Create a populated schema-16 history with a post-0016 delete and intact tombstone, upgrade to the latest schema, and verify the valid cursor replays normally without a checkpoint cue or skipped sequence.
- Create a staged schema-15 → schema-16 history with a retained pre-0016 delete lacking a tombstone, then upgrade to 0018. Verify a previously authorized owner gets the generic refresh cue and that a matched update-only history gets the same exact peer-visible frames.
- Verify migration checkpoint rows cover every project at its migration-time head, including update-only and empty projects as appropriate, and remain stable after reopen and append.
- Upgrade a populated source-15 database through schema 18, append events and create a project, then apply schema 19. Preserve the original source-15 checkpoint, leave the newer project's history without a legacy checkpoint, and prove cursor-12 replay still returns events 13–20.
- Compare the populated paired decoded WebSocket trace for both direct schema-15 → current and staged schema-15 → schema-16 → current upgrades.
- Document that schema-16 timestamp reconstruction assumes outbox creation timestamps are correctly ordered against the migration catalog clock; retain exact-boundary and one-nanosecond-after tests.
- Retain current identity, collection snapshot, transient-error and event/resource authorization checks.

**Implementation scope:** SQLite migration runner and migration 0018, outbox repository interface/implementation, realtime hub checkpoint handling, migration/outbox/realtime integration tests. Keep migration 0017 byte-identical. Do not edit unrelated plan/ledger artifacts. No nested agents and no push.

**Verification/report:** Test first. Run focused migration/replay tests, affected package normal/race tests, vet and diff check. Record exact red/green commands and outputs in `task-3-report.md`; commit only Task 3 implementation/tests and the Task 3 brief/report plus the authorized hardening carryover entry in `progress.md`.
