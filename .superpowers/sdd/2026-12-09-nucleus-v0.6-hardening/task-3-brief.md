### Task 3: Privacy-safe legacy replay epoch

**Carryover:** Close the Important issue in `.superpowers/sdd/2026-12-09-nucleus-v0.6-hardening/review-361e3f8..d698e84-report.md`: migration 0017 currently emits a recovery cue only when a retained delete exists and uses the highest delete sequence. A row-restricted client can infer hidden deletion activity from whether and where the cue arrives.

**Objective:** Replace delete-dependent cutover selection and position with a durable schema-upgrade checkpoint whose project selection and sequence do not depend on hidden event types. Preserve stale-snapshot recovery for pre-tombstone schema-15 databases. A populated schema-16 database with retained deletes and intact tombstones must continue normal event replay without an unnecessary checkpoint skip.

**Compatibility design:** Keep applied migrations 0014–0017 immutable. Add migration 0018 to create project replay-checkpoint storage. Capture the database's starting schema version before applying pending migrations. For a source schema below 16, populate one checkpoint per project at that project's migration-time outbox head, independent of whether its history contains deletes. For a source schema 16, leave checkpoints empty because retained delete events have tombstones and can be replayed with current row authorization. For a schema-17 database that already received the prior delete-dependent migration, conservatively replace it with all-project head checkpoints, so the corrected behavior is independent of its old delete-derived rows. Keep checkpoint creation atomic with migration application.

**Tests first:**

- Create otherwise identical pre-tombstone histories with the same project head and cursor, differing only in one private `record.updated` versus `record.deleted` event. Upgrade and drive replay for row-restricted clients. Compare exact peer-visible message frames and sequence fields; the complete observable traces must match.
- Preserve the positive schema-15 stale snapshot case: the authorized owner receives an eventless snapshot cue, with no row or sequence metadata, and its current snapshot removes the deleted record. The cue is queued before the internal offset advances.
- Create a populated schema-16 history with a delete and intact tombstone, upgrade to the latest schema, and verify the valid cursor replays normally without a checkpoint cue or skipped sequence.
- Verify migration checkpoint rows cover every project at its migration-time head, including update-only and empty projects as appropriate, and remain stable after reopen and append.
- Retain current identity, collection snapshot, transient-error and event/resource authorization checks.

**Implementation scope:** SQLite migration runner and migration 0018, outbox repository interface/implementation, realtime hub checkpoint handling, migration/outbox/realtime integration tests. Keep migration 0017 byte-identical. Do not edit unrelated plan/ledger artifacts. No nested agents and no push.

**Verification/report:** Test first. Run focused migration/replay tests, affected package normal/race tests, vet and diff check. Record exact red/green commands and outputs in `task-3-report.md`; commit only Task 3 implementation/tests and the Task 3 brief/report plus the authorized hardening carryover entry in `progress.md`.
