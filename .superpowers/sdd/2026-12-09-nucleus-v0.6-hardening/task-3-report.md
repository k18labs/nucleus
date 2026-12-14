# Task 3 implementation report

## Scope

Carry forward the Important privacy finding from `review-361e3f8..d698e84-report.md`: a migration recovery cue selected or positioned by retained delete events reveals private activity. The initial Task 3 commit replaced the delete-dependent boundary with a migration-time replay checkpoint independent of event type. Follow-up review found a staged schema-15 → schema-16 → schema-18 gap: migration 0016 creates tombstone storage without backfilling earlier deletes. The follow-up extends the migration epoch to source-16/17 databases and adds actual populated-upgrade WebSocket frame comparisons.

## Test-first red evidence

The migration and replay regressions were added before migration 0018 and checkpoint handling. They failed because the new durable checkpoint table did not exist:

```text
go test ./internal/persistence/sqlite -run '^Test(PreTombstoneMigrationCheckpointsProjectHeadIndependentOfEventType|Schema16TombstoneUpgradeDoesNotCreateReplayCheckpoint)$' -count=1 -timeout=30s
--- FAIL: TestPreTombstoneMigrationCheckpointsProjectHeadIndependentOfEventType
    migrations_test.go:280: SQL logic error: no such table: outbox_replay_checkpoints (1)
--- FAIL: TestSchema16TombstoneUpgradeDoesNotCreateReplayCheckpoint
    migrations_test.go:314: SQL logic error: no such table: outbox_replay_checkpoints (1)
FAIL
FAIL github.com/k18labs/nucleus/internal/persistence/sqlite 0.119s

go test ./internal/realtime -run '^TestMigrationCheckpointHidesPrivateUpdateVersusDeleteWireTrace$' -count=1 -timeout=30s
--- FAIL: TestMigrationCheckpointHidesPrivateUpdateVersusDeleteWireTrace
    hub_test.go:1947: SQL logic error: no such table: outbox_replay_checkpoints (1)
FAIL
FAIL github.com/k18labs/nucleus/internal/realtime 0.103s
```

## Changes

- Added migration 0018 with `outbox_replay_checkpoints` and a persisted `outbox_replay_checkpoint_context`. The migrator reads the source schema version before applying pending migrations and records it with checkpoint creation in the same SQLite transaction as the migration catalog. The catalog migration function wraps all pending versions in one transaction; an injected failure at recording version 18 rolls back migration 0018 and every checkpoint row. Retry tests from source 15 and source 16 confirm the original source version governs the result.
- Checkpoint creation is project-wide and event-type-independent: source schema 15 and older receive every project's migration-time outbox head (including empty projects at sequence 0); existing source schema 17 receives the same conservative all-project backfill because it may contain the prior delete-derived rows. Source schema 16 receives no checkpoint, so tombstone-backed deletes continue ordinary replay.
- The hub and outbox repository now read `ReplayCheckpoint`; the application no longer consults the private-delete-dependent table from migration 0017. Migration 0017 remains byte-identical.
- The paired-history realtime regression builds two histories with the same project head and cursor, differing only in a private update versus delete. It compares complete `Message` structs, including frame type, request/subscription IDs, cursor event ID, sequence, and all identifier fields. Both produce the same subscribed cursor frame followed by the same empty resync cue.
- Preserved the actual populated schema-15 close/reopen WebSocket test, including authorized owner snapshot refresh, an unrelated row owner's identical eventless cue, and normal post-checkpoint cursor behavior. Added schema-16 migration and realtime tests proving an intact tombstone creates no checkpoint and the actual delete event replays with its event ID and sequence.
- Added a migration failure/retry test with an injected version-18 failure. It checks that no partial migration/checkpoint state remains and that retry from both schema 15 and schema 16 preserves the captured origin.

## Final focused verification

```text
go test ./internal/persistence/sqlite -run '^Test(PreTombstoneMigrationCheckpointsProjectHeadIndependentOfEventType|Schema16TombstoneUpgradeDoesNotCreateReplayCheckpoint|ReplayCheckpointMigrationRollbackRetriesWithOriginalSourceVersion|Schema17MigrationBackfillsEveryProjectHead|PopulatedLegacyDeleteUpgradeReopenRefreshesOwnerSnapshotsOverWebSocket|MigrateAppliesCoreSchemaAndIsIdempotent)$' -count=1 -timeout=90s
ok   github.com/k18labs/nucleus/internal/persistence/sqlite 0.264s

go test ./internal/realtime -run '^Test(MigrationCheckpointHidesPrivateUpdateVersusDeleteWireTrace|LegacyReplayCheckpointRefreshesOwnerSnapshotsWithoutRowActivity|Schema16TombstonedDeleteReplaysWithoutMigrationCue)$' -count=1 -timeout=45s
ok   github.com/k18labs/nucleus/internal/realtime 0.279s

go test ./internal/outbox -count=1
ok   github.com/k18labs/nucleus/internal/outbox 0.557s
```

## Full verification

```text
go test ./internal/gateway/websocket ./internal/realtime ./internal/outbox ./internal/persistence/sqlite ./internal/database ./internal/core -count=1
ok   github.com/k18labs/nucleus/internal/gateway/websocket 0.534s
ok   github.com/k18labs/nucleus/internal/realtime 3.215s
ok   github.com/k18labs/nucleus/internal/outbox 0.885s
ok   github.com/k18labs/nucleus/internal/persistence/sqlite 0.960s
ok   github.com/k18labs/nucleus/internal/database 0.851s
ok   github.com/k18labs/nucleus/internal/core 75.813s

go test -race ./internal/gateway/websocket ./internal/realtime ./internal/outbox ./internal/persistence/sqlite ./internal/database ./internal/core -count=1
ok   github.com/k18labs/nucleus/internal/gateway/websocket 2.042s
ok   github.com/k18labs/nucleus/internal/realtime 28.673s
ok   github.com/k18labs/nucleus/internal/outbox 8.610s
ok   github.com/k18labs/nucleus/internal/persistence/sqlite 9.713s
ok   github.com/k18labs/nucleus/internal/database 9.713s
ok   github.com/k18labs/nucleus/internal/core 93.844s

go vet ./internal/gateway/websocket ./internal/realtime ./internal/outbox ./internal/persistence/sqlite ./internal/database ./internal/core
(exit 0; no output)

git diff --check
(exit 0; only LF-to-CRLF working-copy notices)

Migration immutability:
git rev-parse d698e84:internal/persistence/sqlite/migrations/0014_realtime_retention_watermark.sql
80f5e4e44b471a88d097d786416bda4964b94012
git hash-object internal/persistence/sqlite/migrations/0014_realtime_retention_watermark.sql
80f5e4e44b471a88d097d786416bda4964b94012
git rev-parse d698e84:internal/persistence/sqlite/migrations/0017_realtime_legacy_delete_cutover.sql
aaa095988ea77f6a1f8bfe08d5145632c86a7ab7
git hash-object internal/persistence/sqlite/migrations/0017_realtime_legacy_delete_cutover.sql
aaa095988ea77f6a1f8bfe08d5145632c86a7ab7
```

## Known limits

A database starting at schema 17 receives a full migration-18 head checkpoint for each project. Source 16 uses the schema-16 epoch to account for pre-tombstone retained history while allowing later tombstoned events to replay. Migration 0019 persists and uses the original source version plus schema-16 applied timestamp, so retry does not change epoch policy.

## Follow-up: staged schema-16 epoch and wire evidence

Migration 0019 rebuilds only source-16 checkpoints using `max(pruned_through, max(sequence where created_at <= migration 0016 applied_at))`. The comparison is inclusive; timestamps are normalized to fixed-width UTC nanosecond precision so an event exactly at the epoch belongs to the checkpoint, while an event one nanosecond later remains replayable. Source 15 and older, and source 17, preserve the migration-18 full-head checkpoint. No event type or deletion metadata affects selection.

Added migration tests for the exact timestamp boundary, an event one nanosecond after it, source-16 retained history, and the staged 15→16→current path. The populated paired-history WebSocket test stages two schema-15 databases through schema 16, differing only by a private update versus delete, reopens them, then upgrades. It subscribes using a row-restricted viewer cursor and compares complete decoded frames (acknowledgement, eventless checkpoint cue, and the shared post-epoch event frame including ID, sequence, type, request/subscription and resource/collection identifiers). The post-epoch event ID is assigned in the same transaction as append, preventing the dispatcher from observing a random intermediate ID. The existing populated-upgrade test continues to verify owner snapshot refresh and an unrelated owner's eventless cue.

Exact follow-up verification on the final source state:

```text
go test ./internal/persistence/sqlite -run '^Test(StagedUpgradeWebSocketTraceDoesNotRevealPrivateUpdateVersusDelete|Schema16TombstoneUpgradeCheckpointsOnlyPreEpochHistory|StagedSchema15To16CheckpointIgnoresPrivateEventType)$' -count=1 -timeout=90s
ok   github.com/k18labs/nucleus/internal/persistence/sqlite 0.350s

go test ./internal/persistence/sqlite ./internal/realtime ./internal/database ./internal/gateway/websocket
ok   github.com/k18labs/nucleus/internal/persistence/sqlite 3.535s
ok   github.com/k18labs/nucleus/internal/realtime 5.674s
ok   github.com/k18labs/nucleus/internal/database 1.577s
ok   github.com/k18labs/nucleus/internal/gateway/websocket 0.620s

go test -race -count=1 ./internal/persistence/sqlite ./internal/realtime ./internal/database ./internal/gateway/websocket
ok   github.com/k18labs/nucleus/internal/persistence/sqlite 17.891s
ok   github.com/k18labs/nucleus/internal/realtime 40.871s
ok   github.com/k18labs/nucleus/internal/database 15.268s
ok   github.com/k18labs/nucleus/internal/gateway/websocket 2.805s

go vet ./internal/persistence/sqlite ./internal/realtime ./internal/database ./internal/gateway/websocket
(exit 0; no output)

git diff --check
(exit 0; only LF-to-CRLF working-copy notices)

git diff d698e84 --quiet -- internal/persistence/sqlite/migrations/0014_realtime_outbox.sql internal/persistence/sqlite/migrations/0017_realtime_legacy_delete_cutover.sql
(exit 0; migrations 0014 and 0017 are unchanged)
```

## Follow-up: preserve schema-18 checkpoints

The independent review found migration 0019 incorrectly recomputed a source-15 project's checkpoint from its latest head when the database had already run schema 18 and accepted new writes. A regression was added first and failed as expected:

```text
go test ./internal/persistence/sqlite -run '^TestSchema19PreservesInitializedSchema18CheckpointsAndNewProjects$' -count=1 -timeout=60s
--- FAIL: TestSchema19PreservesInitializedSchema18CheckpointsAndNewProjects
    migrations_test.go:457: existing schema-18 checkpoint=20 err=<nil>, want preserved migration boundary 5
FAIL
```

Migration 0019 preserves the rows initialized by migration 0018 for source versions other than 16. Source 16 is the staged path where migration 0018 left no checkpoint; it rebuilds at the schema-16 epoch. The regression upgrades source 15 to schema 18 at head 5, appends events 6–20, adds a second project with events 1–2, then applies 19. It verifies checkpoint 5 remains, cursor-12 replay yields events 13–20, and the new project has no checkpoint and replays events 1–2 normally.

The populated paired WebSocket comparison is parameterized for both direct schema 15 → current and staged schema 15 → 16 → current upgrades. Both compare full decoded traces from update-only and private-delete histories. Existing schema-16 tests include an event timestamp exactly equal to the epoch (included in the checkpoint) and one nanosecond later (left for replay). Epoch reconstruction relies on outbox timestamps and the schema migration catalog using correctly ordered clocks; if the host clock moves backward, a pre-epoch event may have a later creation timestamp and fall outside the inferred prefix. This is an operational limitation of reconstructing the historical boundary from timestamps; this fix documents it rather than changing the already-deployed schema-16 representation.

Final follow-up verification:

```text
go test ./internal/persistence/sqlite -run '^Test(Schema19PreservesInitializedSchema18CheckpointsAndNewProjects|PopulatedUpgradeWebSocketTraceDoesNotRevealPrivateUpdateVersusDelete|Schema16TombstoneUpgradeCheckpointsOnlyPreEpochHistory|StagedSchema15To16CheckpointIgnoresPrivateEventType|ReplayCheckpointMigrationRollbackRetriesWithOriginalSourceVersion|PopulatedLegacyDeleteUpgradeReopenRefreshesOwnerSnapshotsOverWebSocket)$' -count=1 -timeout=120s
ok   github.com/k18labs/nucleus/internal/persistence/sqlite 1.067s

go test ./internal/realtime -run '^Test(MigrationCheckpointHidesPrivateUpdateVersusDeleteWireTrace|LegacyReplayCheckpointRefreshesOwnerSnapshotsWithoutRowActivity|Schema16TombstonedDeleteReplaysWithoutMigrationCue)$' -count=1 -timeout=60s
ok   github.com/k18labs/nucleus/internal/realtime 0.419s

go test ./internal/persistence/sqlite ./internal/realtime ./internal/database ./internal/gateway/websocket -count=1
ok   github.com/k18labs/nucleus/internal/persistence/sqlite 2.615s
ok   github.com/k18labs/nucleus/internal/realtime 5.880s
ok   github.com/k18labs/nucleus/internal/database 2.200s
ok   github.com/k18labs/nucleus/internal/gateway/websocket 0.788s

go test -race -count=1 ./internal/persistence/sqlite ./internal/realtime ./internal/database ./internal/gateway/websocket
ok   github.com/k18labs/nucleus/internal/persistence/sqlite 15.698s
ok   github.com/k18labs/nucleus/internal/realtime 37.527s
ok   github.com/k18labs/nucleus/internal/database 12.938s
ok   github.com/k18labs/nucleus/internal/gateway/websocket 2.578s

go vet ./internal/persistence/sqlite ./internal/realtime ./internal/database ./internal/gateway/websocket
(exit 0; no output)

git diff --check
(exit 0; only LF-to-CRLF working-copy notices)
```

Final focused rerun and migration identity checks:

```text
go test ./internal/persistence/sqlite -run '^Test(Schema20RepairsCorruptedSchema19CheckpointsAndPreservesLaterReplay|Schema19PreservesInitializedSchema18CheckpointsAndNewProjects|PopulatedUpgradeWebSocketTraceDoesNotRevealPrivateUpdateVersusDelete|Schema16TombstoneUpgradeCheckpointsOnlyPreEpochHistory|StagedSchema15To16CheckpointIgnoresPrivateEventType|ReplayCheckpointMigrationRollbackRetriesWithOriginalSourceVersion|MigrateAppliesCoreSchemaAndIsIdempotent)$' -count=1 -timeout=120s
ok   github.com/k18labs/nucleus/internal/persistence/sqlite 0.521s

go test -race -count=1 ./internal/persistence/sqlite ./internal/realtime ./internal/database ./internal/gateway/websocket
ok   github.com/k18labs/nucleus/internal/persistence/sqlite 13.356s
ok   github.com/k18labs/nucleus/internal/realtime 30.909s
ok   github.com/k18labs/nucleus/internal/database 10.866s
ok   github.com/k18labs/nucleus/internal/gateway/websocket 2.172s

git diff 9d256db --quiet -- internal/persistence/sqlite/migrations/0019_realtime_checkpoint_epoch.sql
(exit 0; 0019 unchanged from superseded migration commit)

git diff d698e84 --quiet -- internal/persistence/sqlite/migrations/0014_realtime_retention_watermark.sql internal/persistence/sqlite/migrations/0017_realtime_legacy_delete_cutover.sql
(exit 0; 0014 and 0017 unchanged)
```

## Forward repair: migration 0020

Because migration 0019 may already have been applied to a local database, added migration 0020 without changing 0019. The repair reads the persisted original source schema version and schema-18 applied timestamp. For source versions through 15 and source 17, it rebuilds checkpoint rows only for projects whose parsed creation timestamp is at or before the original schema-18 boundary, using the highest retained event sequence at or before that timestamp and the current retention floor. It omits projects created later, preserving their ordinary replay. Source 16 keeps its correctly reconstructed schema-16 epoch rows. If a project creation timestamp cannot be parsed, the migration fails transactionally rather than silently dropping its checkpoint.

The test creates a populated source-15 database with checkpoint 5, upgrades it through schema 19, appends sequences 6–20, creates a project after the schema-18 timestamp with sequences 1–2, corrupts the old checkpoint to 20 to reproduce superseded 0019, closes and reopens, then applies 0020. It verifies the original checkpoint is restored, cursor 12 still reads sequences 13–20, and the later project has no checkpoint and reads 1–2 normally. The retry fixture now supplies retained event rows so its expected boundary is derivable from migration-time metadata.

The migration-0020 regression was red against the superseded migration behavior:

```text
go test ./internal/persistence/sqlite -run '^TestSchema20RepairsCorruptedSchema19CheckpointsAndPreservesLaterReplay$' -count=1 -timeout=60s
--- FAIL: TestSchema20RepairsCorruptedSchema19CheckpointsAndPreservesLaterReplay
    migrations_test.go:481: existing schema-18 checkpoint=20 err=<nil>, want preserved migration boundary 5
FAIL
```

Final verification after migration 0020:

```text
go test ./internal/persistence/sqlite -run '^TestSchema20RepairsCorruptedSchema19CheckpointsAndPreservesLaterReplay$' -count=1 -timeout=60s
ok   github.com/k18labs/nucleus/internal/persistence/sqlite 0.131s

go test ./internal/persistence/sqlite -count=1
ok   github.com/k18labs/nucleus/internal/persistence/sqlite 1.260s

go test ./internal/persistence/sqlite ./internal/realtime ./internal/database ./internal/gateway/websocket -count=1
ok   github.com/k18labs/nucleus/internal/persistence/sqlite 1.366s
ok   github.com/k18labs/nucleus/internal/realtime 3.542s
ok   github.com/k18labs/nucleus/internal/database 0.942s
ok   github.com/k18labs/nucleus/internal/gateway/websocket 0.462s

go vet ./internal/persistence/sqlite ./internal/realtime ./internal/database ./internal/gateway/websocket
(exit 0; no output)

git diff --check
(exit 0; only LF-to-CRLF working-copy notices)
```

## Review correction: migration-0020 discriminator and pong-aware WebSocket reads

Independent review of migration 0020 found that rebuilding checkpoints on every source-15/17 database could move a healthy boundary if timestamps changed. Repair now requires the durable `schema16_epoch_at` marker written by superseded migration 0019; corrected schema-19 upgrades leave it unset. Regression coverage seeds the marker and includes a later-project checkpoint that the repair must remove. A paired corrected-upgrade test advances the outbox head after schema 19 and proves schema 20 preserves the original checkpoint.

Independent socket review found that an unconditional read timeout disconnected healthy idle clients and that the initial negative tests could pass on their own client deadlines. The gateway now uses `Conn.Reader` to wait for data frames under the connection-scoped context. After a data header arrives, a timer bounds the entire message body (including fragments) to two minutes. Actual pong activity refreshes the idle liveness timer; three missed heartbeat intervals close the peer. Tests cover idle pongs followed by event delivery, missed-pong closure, an unfinished fragmented message that continues answering pings, and a denied row followed by a visible event on the same collection subscription.

Focused acceptance tests:

```text
go test ./internal/gateway/websocket -run 'TestIdlePongs|TestWebSocketClosesPeer|TestWebSocketBoundsIncomplete|TestDeniedRow' -count=1 -timeout=30s
ok   github.com/k18labs/nucleus/internal/gateway/websocket 1.128s
```

The final affected-package normal suite passed before the monotonic timestamp-only change; the final gateway normal and race suites passed after that change.
Final verification for the reviewed source state:

```text
go test -race ./internal/persistence/sqlite ./internal/realtime ./internal/database ./internal/gateway/websocket -count=1
ok   github.com/k18labs/nucleus/internal/persistence/sqlite 13.941s
ok   github.com/k18labs/nucleus/internal/realtime 30.985s
ok   github.com/k18labs/nucleus/internal/database 11.248s
ok   github.com/k18labs/nucleus/internal/gateway/websocket 4.468s

go vet ./internal/persistence/sqlite ./internal/realtime ./internal/database ./internal/gateway/websocket
(exit 0; no output)

git diff --check
(exit 0; only LF-to-CRLF working-copy notices)
```

Independent review `.superpowers/sdd/2026-12-09-nucleus-v0.6-hardening/review-final-current.md`: **Yes, no open Critical or Important findings.** The review verified the schema-20 migration discriminator, the two migration regression paths, idle pongs, missed-pong closure, a pong-responsive unfinished message isolated from idle expiry, row-level event filtering, monotonic heartbeat accounting, and handler cleanup. The four wire tests passed three consecutive race-detector runs after the final heartbeat timestamp change.
