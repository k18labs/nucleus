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

A database starting at schema 17 is conservatively checkpointed at the schema-16 migration epoch for every project; row-policy subscriptions before that epoch receive the generic snapshot cue and replay later history. This also covers schema-16 databases that were first upgraded from schema 15 and still contain pre-tombstone events. Migration 0019 persists and uses the original source version plus schema-16 applied timestamp, so retry does not change epoch policy.

## Follow-up: staged schema-16 epoch and wire evidence

The follow-up changes the schema-16 compatibility rule. Migration 0019 adds the persisted epoch timestamp and rebuilds project checkpoints using `max(pruned_through, max(sequence where created_at <= migration 0016 applied_at))` for source versions 16 and 17. The comparison is inclusive; timestamps are normalized to fixed-width UTC nanosecond precision so an event exactly at the epoch belongs to the checkpoint, while an event one nanosecond later remains replayable. Source 15 and older continue to checkpoint each project at its migration-time head. No event type or deletion metadata affects selection.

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
