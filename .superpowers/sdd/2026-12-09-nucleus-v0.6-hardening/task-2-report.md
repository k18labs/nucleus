# Task 2 implementation report

## Changes

- Migration 0014 remains unchanged. Additive migration 0015 recovers a conservative retained-history boundary for schema-13 and schema-14 projects with missing history or a missing head.
- Random UUID watermarks are persisted for empty/pruned heads; append and prune preserve known watermark aliases across restart, with a 256-entry per-project cap.
- Replay candidates from all subscriptions are sorted by project sequence. A transient replay failure blocks only its own subscription.
- Retention runs bounded 10,000-row batches for up to four projects per step on a rotating cursor. Full batches continue promptly on the background worker. It uses an authorized eventless collection resync marker when the project watermark is synthetic or belongs outside the subscription collection.
- Added schema-13 all-pruned and partial-prune migration coverage, watermark continuity after append/reopen, a >10k multi-batch cleanup test, owner-scoped retention resync, cross-subscription replay ordering, and barriers on both sides of writer admission.

## Test-first evidence

The new schema-13 migration test was run before the migration fix:

```text
go test ./internal/persistence/sqlite -run '^TestRealtimeRetentionMigrationRecoversPartiallyPrunedSchema13$' -count=1
--- FAIL: TestRealtimeRetentionMigrationRecoversPartiallyPrunedSchema13 (0.02s)
    outbox_migration_test.go:92: pruned_through = 0, want 5
FAIL
```

After the fix, the migration test passed:

```text
go test ./internal/persistence/sqlite -run '^TestRealtimeRetentionMigrationRecoversPartiallyPrunedSchema13$' -count=1
ok   github.com/k18labs/nucleus/internal/persistence/sqlite 0.093s
```

## Verification

```text
go test ./internal/realtime -run 'TestRetentionResyncAllowsOwnerScopedCollectionGrantWithoutForeignWatermark|TestHubReplaySequencesAreMonotonicAcrossSubscriptions|TestWriterAdmissionWinsRevocationBeforeSocketCallback' -count=1
ok   github.com/k18labs/nucleus/internal/realtime 0.224s

go test ./internal/outbox ./internal/persistence/sqlite ./internal/realtime -run 'TestRealtimeRetentionMigrationRecoversPartiallyPrunedSchema13|TestOutboxPruneIsBoundedAndReportsOldestCursor|TestHubPruneProcessesMoreThanOneBatchAndReportsMetrics|TestWriterRevokedBeforeAdmissionNeverStartsSocketWrite|TestWriterAndRevocationHaveSingleLinearizationBoundary' -count=1
ok   github.com/k18labs/nucleus/internal/outbox 0.080s
ok   github.com/k18labs/nucleus/internal/persistence/sqlite 0.081s
ok   github.com/k18labs/nucleus/internal/realtime 0.376s

go test ./internal/realtime ./internal/outbox ./internal/persistence/sqlite ./internal/database ./internal/core
ok   github.com/k18labs/nucleus/internal/realtime 1.967s
ok   github.com/k18labs/nucleus/internal/outbox (cached)
ok   github.com/k18labs/nucleus/internal/persistence/sqlite 0.747s
ok   github.com/k18labs/nucleus/internal/database 0.780s
ok   github.com/k18labs/nucleus/internal/core 76.264s

go test -race ./internal/realtime ./internal/outbox ./internal/persistence/sqlite ./internal/database ./internal/core
ok   github.com/k18labs/nucleus/internal/realtime 18.449s
ok   github.com/k18labs/nucleus/internal/outbox 2.845s
ok   github.com/k18labs/nucleus/internal/persistence/sqlite 6.712s
ok   github.com/k18labs/nucleus/internal/database 8.341s
ok   github.com/k18labs/nucleus/internal/core 91.546s

go vet ./internal/realtime ./internal/outbox ./internal/persistence/sqlite ./internal/database ./internal/core
(exit 0; no output)

git diff --check
(exit 0; no whitespace errors; Git printed LF-to-CRLF working-copy notices)
```

After the final cursor-alias bounding refinement, the complete normal suite was rerun:

```text
go test ./internal/realtime ./internal/outbox ./internal/persistence/sqlite ./internal/database ./internal/core
ok   github.com/k18labs/nucleus/internal/realtime 2.544s
ok   github.com/k18labs/nucleus/internal/outbox 0.274s
ok   github.com/k18labs/nucleus/internal/persistence/sqlite 0.681s
ok   github.com/k18labs/nucleus/internal/database 0.996s
ok   github.com/k18labs/nucleus/internal/core 75.794s

go test -race ./internal/realtime ./internal/outbox ./internal/persistence/sqlite ./internal/database
ok   github.com/k18labs/nucleus/internal/realtime 18.162s
ok   github.com/k18labs/nucleus/internal/outbox 2.668s
ok   github.com/k18labs/nucleus/internal/persistence/sqlite 6.548s
ok   github.com/k18labs/nucleus/internal/database 8.181s

go test -race ./internal/core
ok   github.com/k18labs/nucleus/internal/core 91.546s

go vet ./internal/realtime ./internal/outbox ./internal/persistence/sqlite ./internal/database ./internal/core
(exit 0; no output)

git diff --check
(exit 0; no whitespace errors; Git printed LF-to-CRLF working-copy notices)
```

## Admission boundary

The final writer validation records `admittedFrame` under the connection mutex while holding the per-connection write gate. The new test pauses immediately after that point and before the socket callback, revokes the subscription, then confirms the callback completes because the frame was already admitted. The existing pre-admission test holds the gate, revokes first, and confirms the callback never starts. This defines admission at the protected `admittedFrame` transition. The hub/state locks are not held across socket I/O.

## Remaining limits

- Linux execution was not available in this Windows worktree.
- Cleanup is capped at four batches per step; a larger backlog continues after a short worker yield while the dispatcher remains available.
- Watermarks older than the retained 256-alias window require resync.

## Independent review fix round 1

### Changes

- Restored migration 0014 exactly to the pre-Task2 blob and moved compatibility corrections to additive migration 0015. Migration 0015 conservatively marks coverage through the sequence head whenever history has holes or a missing head; already-applied schema-14 databases now upgrade without a checksum change.
- Replaced predictable project/sequence cursors with persisted random UUID watermarks. Watermarks are unique and opaque; unchanged heads reuse their watermark. Only synthetic watermark IDs enter the cursor-alias table, which is bounded to 256 rows per project. Pruned real event cursors expire instead of being mistaken for a durable boundary.
- Subscription, retention, overflow and filtered-delete responses now authorize actual event resources before exposing IDs. Cross-collection and denied-resource cases use an eventless marker after current collection resync authorization. Filtered deletes use an eventless snapshot cue because the deleted row cannot be evaluated against the filter.
- A transient retention-marker authorization failure blocks replay for that subscription during the poll, so the cursor cannot advance past an unannounced gap. Queue overflow preserves the sanitized marker fields.
- Replay tracks a connection-wide highest queued sequence. A lagging subscription that retries an older event after a newer sequence was sent receives an authorized eventless resync instead of a regressing event.
- Retention work now runs off the dispatcher loop. A step handles at most four projects with one bounded 10,000-row batch each; full batches continue after 100 ms, and the project cursor rotates between steps. The regular retention check starts every four poll intervals (bounded to 100 ms–5 s).
- Added deterministic ordinary and overflow admission barriers. Tests assert the ordinary admitted token is recorded before callback, revoke-before-overflow-admission suppresses the callback, and revoke-after-admission observes the winning token.

### Test-first findings

Before the corresponding fixes, the new regressions observed:

```text
go test ./internal/database -run '^TestAuthorizeCollectionResyncAcceptsRecordScopedGrantButKeepsCollectionDeny$' -count=1
--- FAIL: TestAuthorizeCollectionResyncAcceptsRecordScopedGrantButKeepsCollectionDeny
    service_test.go:192: record-specific snapshot grant did not authorize resync: database access denied

go test ./internal/realtime -run '^TestSubscribeNeverExposesProjectWideOrForeignCollectionCursor$' -count=1
--- FAIL: TestSubscribeNeverExposesProjectWideOrForeignCollectionCursor
    omitted-project-watermark response disclosed outbox metadata: ... EventID:<project event> Sequence:1 ...
    same-project-other-collection response disclosed outbox metadata: ... EventID:<project event> Sequence:1 ...

go test ./internal/persistence/sqlite -run '^TestRealtimeRetentionMigrationRecoversPartiallyPrunedSchema13$' -count=1
--- FAIL: TestRealtimeRetentionMigrationRecoversPartiallyPrunedSchema13
    outbox_migration_test.go:139: partially pruned history watermark = 0, want 5

go test ./internal/persistence/sqlite -run '^TestRealtimeRetentionCorrectionUpgradesAppliedSchema14$' -count=1
--- FAIL: TestRealtimeRetentionCorrectionUpgradesAppliedSchema14
    outbox_migration_test.go:208: upgrade already-applied schema 14: applied migration 14 checksum mismatch

go test ./internal/realtime -run '^TestFilteredDeleteNeverExposesDeniedResourceCursor$' -count=1
--- FAIL: TestFilteredDeleteNeverExposesDeniedResourceCursor
    hub_test.go:1325: filtered delete exposed denied row cursor: {Type:resync_required ... EventID:<deleted row event> Sequence:2 ...}
```

The new storage-error test confirms that a cursor lookup error is returned without creating a subscription or queueing a marker. The transient retention authorization test confirms the subscription cursor remains unchanged when marker authorization fails.

### Verification after opaque cursor changes

```text
go test ./internal/persistence/sqlite -run 'TestRealtimeRetention(MigrationRecoversPartiallyPrunedSchema13|CorrectionUpgradesAppliedSchema14)' -count=1
ok   github.com/k18labs/nucleus/internal/persistence/sqlite 0.102s

go test ./internal/outbox -run 'TestOutboxPruneIsBoundedAndReportsOldestCursor|TestOutboxCursorAliasesStayBoundedAcrossRetentionCycles' -count=1
ok   github.com/k18labs/nucleus/internal/outbox 0.415s

go test ./internal/realtime -run 'TestRetentionBoundaryCursorResumesAfterAppendOnNewConnection|TestHubResyncsForForeignAndPrunedCursors|TestSubscribeCursorStorageErrorFailsWithoutCreatingSubscription' -count=1
ok   github.com/k18labs/nucleus/internal/realtime 0.162s

go test ./internal/realtime ./internal/outbox ./internal/persistence/sqlite ./internal/database ./internal/core
ok   github.com/k18labs/nucleus/internal/realtime 2.198s
ok   github.com/k18labs/nucleus/internal/outbox 0.757s
ok   github.com/k18labs/nucleus/internal/persistence/sqlite 0.726s
ok   github.com/k18labs/nucleus/internal/database 0.858s
ok   github.com/k18labs/nucleus/internal/core 75.129s

go test -race ./internal/realtime ./internal/outbox ./internal/persistence/sqlite ./internal/database ./internal/core
ok   github.com/k18labs/nucleus/internal/realtime 21.915s
ok   github.com/k18labs/nucleus/internal/outbox 8.442s
ok   github.com/k18labs/nucleus/internal/persistence/sqlite 7.741s
ok   github.com/k18labs/nucleus/internal/database 9.643s
ok   github.com/k18labs/nucleus/internal/core 91.711s

go vet ./internal/realtime ./internal/outbox ./internal/persistence/sqlite ./internal/database ./internal/core
(exit 0; no output)

git diff --check
(exit 0; no whitespace errors; Git printed LF-to-CRLF working-copy notices)

Migration compatibility blob check:
git rev-parse 1db099bca8c92c605b57d685f629d30c99577429:internal/persistence/sqlite/migrations/0014_realtime_retention_watermark.sql
80f5e4e44b471a88d097d786416bda4964b94012
git hash-object internal/persistence/sqlite/migrations/0014_realtime_retention_watermark.sql
80f5e4e44b471a88d097d786416bda4964b94012
```

The cleanup scheduler continuation was exercised repeatedly:

```text
go test ./internal/realtime -run 'TestHubPruneProcessesMoreThanOneBatchAndReportsMetrics|TestRetentionCleanupDoesNotBlockRealtimePolling' -count=3
ok   github.com/k18labs/nucleus/internal/realtime 1.847s

go test -race ./internal/realtime -run 'TestHubPruneProcessesMoreThanOneBatchAndReportsMetrics|TestRetentionCleanupDoesNotBlockRealtimePolling' -count=3
ok   github.com/k18labs/nucleus/internal/realtime 25.060s

go vet ./internal/realtime ./internal/outbox ./internal/persistence/sqlite ./internal/database ./internal/core
(exit 0; no output)

git diff --check
(exit 0; no whitespace errors; Git printed LF-to-CRLF working-copy notices)
```

### Remaining limits

- Linux execution was not available in this Windows worktree.
- Older synthetic watermark aliases fall out of the retained 256-entry window and then require resync. Current and recent watermarks survive append/prune/restart.
- Retention continuation uses a 100 ms yield and a four-project step. An exceptionally large backlog takes multiple steps, while normal polling continues concurrently.
- Delete tombstones retain only record fields referenced by current read-policy rules, are deleted in the same bounded prune transaction as their matching delete outbox rows, and remain until the corresponding event is pruned.

## Independent re-review fix round 2

### Findings and changes

- Serialized hub replay polls against the retention worker with a read/write guard. A prune cannot commit between the poll's coverage read and replay-page materialization/advance. The page-barrier regression first failed by delivering sequence 3 after sequence 2 was removed; it passes with the guard.
- Filtered deletes now inspect the actual resource authorization result. A denied row advances silently and emits no event ID or eventless notification. Its regression first failed because the old code emitted `resync_required` for the denied delete.
- Added typed cursor resolution for retained event IDs, synthetic boundary aliases, and expired/unknown IDs (with storage failures returned separately). Synthetic aliases carry the head event's collection/resource/type when that information exists. A matching alias is authorized against that event; an alias without resource metadata requires collection resync authorization and is never echoed. Public subscribe now returns a usable authorized alias and the regression reconnects using the token received on the wire after append.
- Migration 0015 preserves legacy schema-14 cursor IDs as aliases, includes available head resource metadata, and sets the retention floor to the highest missing sequence. Prune uses the same highest-gap calculation. Thus a retained contiguous suffix remains replayable while any higher missing sequence requires resync. Migration 0014 remains byte-identical to the baseline.
- Queued ordinary `subscribed` and `resync_required` frames recheck current identity and event or collection authorization immediately before admission. Connection ordering fences advance only when an authorized sequence is queued. Replay ordering compares and enqueues under one connection lock; eventless subscribe frames do not advance the fence.

### Test-first red evidence

Before the relevant fixes, the deterministic prune/page and denied-delete tests failed:

```text
go test ./internal/realtime -run 'TestRetentionBetweenCoverageAndReplayPageCannotSkipGap|TestFilteredDeleteNeverExposesDeniedResourceCursor' -count=1
--- FAIL: TestFilteredDeleteNeverExposesDeniedResourceCursor
    hub_test.go:1364: denied filtered delete caused notification: {Type:resync_required ... EventID: Sequence:0 ...}
--- FAIL: TestRetentionBetweenCoverageAndReplayPageCannotSkipGap
    hub_test.go:1413: post-prune replay did not issue safe resync: {Type:record.created ... Sequence:3 ...}
FAIL
```

### Verification

```text
go test ./internal/realtime ./internal/outbox ./internal/persistence/sqlite ./internal/database -count=1
ok   github.com/k18labs/nucleus/internal/realtime 2.274s
ok   github.com/k18labs/nucleus/internal/outbox 0.690s
ok   github.com/k18labs/nucleus/internal/persistence/sqlite 0.565s
ok   github.com/k18labs/nucleus/internal/database 0.706s

go test ./internal/realtime ./internal/outbox ./internal/persistence/sqlite ./internal/database ./internal/core
ok   github.com/k18labs/nucleus/internal/realtime 2.387s
ok   github.com/k18labs/nucleus/internal/outbox (cached)
ok   github.com/k18labs/nucleus/internal/persistence/sqlite 0.617s
ok   github.com/k18labs/nucleus/internal/database (cached)
ok   github.com/k18labs/nucleus/internal/core (cached)

go vet ./internal/realtime ./internal/outbox ./internal/persistence/sqlite ./internal/database ./internal/core
(exit 0; no output)

git diff --check
(exit 0; only LF-to-CRLF working-copy notices)
```

Final round-3 verification after the batch-by-batch tombstone pruning assertion was added:

```text
go test ./internal/realtime ./internal/outbox ./internal/persistence/sqlite ./internal/database ./internal/core
ok   github.com/k18labs/nucleus/internal/realtime 2.233s
ok   github.com/k18labs/nucleus/internal/outbox 0.611s
ok   github.com/k18labs/nucleus/internal/persistence/sqlite 0.525s
ok   github.com/k18labs/nucleus/internal/database 0.672s
ok   github.com/k18labs/nucleus/internal/core 74.348s

go test -race -count=1 ./internal/realtime ./internal/outbox ./internal/persistence/sqlite ./internal/database ./internal/core
ok   github.com/k18labs/nucleus/internal/realtime 23.675s
ok   github.com/k18labs/nucleus/internal/outbox 7.635s
ok   github.com/k18labs/nucleus/internal/persistence/sqlite 6.579s
ok   github.com/k18labs/nucleus/internal/database 8.220s
ok   github.com/k18labs/nucleus/internal/core 91.327s

go test ./internal/realtime -run '^TestFilteredOwnerDeleteInvalidatesOnlyPreviouslyVisibleOwnerSnapshot$' -count=1
ok   github.com/k18labs/nucleus/internal/realtime 0.125s

go vet ./internal/realtime ./internal/outbox ./internal/persistence/sqlite ./internal/database ./internal/core
(exit 0; no output)

git diff --check
(exit 0; LF-to-CRLF working-copy notices only)

Migration 0014 compatibility:
git rev-parse 1db099b:internal/persistence/sqlite/migrations/0014_realtime_retention_watermark.sql
80f5e4e44b471a88d097d786416bda4964b94012
git hash-object internal/persistence/sqlite/migrations/0014_realtime_retention_watermark.sql
80f5e4e44b471a88d097d786416bda4964b94012
```

## Independent re-review fix round 3

### Findings and changes

- Removed the hub-wide prune mutex. `ReadReplayPage` reads `pruned_through` and the ordered replay page in one short SQLite read transaction, commits before row authorization, and returns a materialized page. Retention cleanup remains concurrent with polling and identity checks. The regression now waits for a fresh poll count, fresh event delivery, and an identity refresh after the prune barrier begins.
- Ordinary and overflow queued event-bearing markers now fall back to an eventless collection-resync marker when the event row is denied, missing, pruned, or no longer carries usable resource authorization. This preserves other subscriptions on an open connection. Invalid identity still revokes the connection, collection denial stops the affected subscription, and transient database failures return an error without treating them as access denial.
- `DeleteRecord` stores only fields referenced by active record-read policy conditions in a scoped tombstone. Delete event authorization uses those captured values for owner/row policy decisions. If filter membership depends on a field that was not needed by policy and is unavailable, the server sends an eventless resync cue only after row authorization; denied and other-owner deletes remain silent. Replay pages join the tombstone data in the same snapshot so a concurrent prune cannot remove authorization data after the page is materialized.
- Tombstones are removed transactionally with the exact bounded batch of matching delete outbox rows. The prune floor now advances with `max(previous floor, highest sequence removed by this batch)`, avoiding a scan over retained history.
- Metadata-free legacy aliases are accepted internally when their resolved sequence is covered and collection resync is authorized; the server does not echo the unscoped token. A public subscribe test resumes sequence 2 from such an alias at sequence 1.
- Omitted-cursor resolution now uses one typed resolution and propagates storage errors. Retained filtered-delete cursors and aliases follow the same eventless-cue rule as live dispatch and queued marker revalidation.

### Test-first red evidence

Before the corresponding fixes, the dispatcher, queued-policy, and owner-delete regressions failed:

```text
go test ./internal/realtime -run 'TestRetentionCleanupDoesNotBlockRealtimePolling|TestQueuedEventBearingWatermarkRechecksCurrentPolicyBeforeWrite' -count=1
--- FAIL: TestQueuedEventBearingWatermarkRechecksCurrentPolicyBeforeWrite
    hub_test.go:1211: row-specific cursor denial closed unrelated subscriptions
--- FAIL: TestRetentionCleanupDoesNotBlockRealtimePolling
    hub_test.go:1884: fresh poll did not run while retention prune was blocked
FAIL

go test ./internal/realtime -run '^TestFilteredOwnerDeleteInvalidatesOnlyPreviouslyVisibleOwnerSnapshot$' -count=1
--- FAIL: TestFilteredOwnerDeleteInvalidatesOnlyPreviouslyVisibleOwnerSnapshot
    hub_test.go:1499: message timed out
FAIL
```

### Verification

```text
go test ./internal/realtime ./internal/outbox ./internal/persistence/sqlite ./internal/database ./internal/core
ok   github.com/k18labs/nucleus/internal/realtime 2.233s
ok   github.com/k18labs/nucleus/internal/outbox 0.611s
ok   github.com/k18labs/nucleus/internal/persistence/sqlite 0.525s
ok   github.com/k18labs/nucleus/internal/database 0.672s
ok   github.com/k18labs/nucleus/internal/core 74.348s

go vet ./internal/realtime ./internal/outbox ./internal/persistence/sqlite ./internal/database ./internal/core
(exit 0; no output)

git diff --check
(exit 0; only LF-to-CRLF working-copy notices)

Round-3 race output previously recorded below this point was duplicated and stale; final-head verification for the current fix round is recorded in the round-4 section. End of prior verification block.

## Independent re-review fix round 4

### Findings and changes

- Added `WriteAuthorizedMessageIfCurrentContext`, which passes the actual post-revalidation `Message` to the transport callback. The ordinary and overflow paths assign the returned sanitized value back to the outer message; this avoids shadowing it and accidentally serializing the pre-authorization value. The WebSocket handler now serializes only the callback argument.
- Added real client WebSocket tests that decode ordinary and overflow frames after a row-specific deny is installed at a deterministic writer barrier. The overflow case checks the dropped-connection counter before releasing the marker. The ordinary case sends a follow-up ping to prove the authorized connection remains usable.
- Updated the `outbox.Event` comment: `DeleteSnapshot` is internal authorization-only metadata and contains only active record-read policy fields. It must never be serialized or delivered.
- For a retained pre-migration delete with no tombstone, only an unconditional collection-wide read allow can produce a generic eventless cue. A known row-specific deny, row-dependent deny, or row-dependent-only allow suppresses the activity and preserves the subscription. No missing old row fields are invented or inferred.
- Queued marker revalidation now propagates transient event and collection lookup failures through a bounded three-attempt retry. It does not turn indeterminate failures into a successful downgrade or access denial. Invalid identity still revokes, and explicit collection denial follows the existing stop/drop path.

### Test-first red evidence

The actual peer WebSocket tests failed before the admitted-message assignment fix: both ordinary and overflow downgrade frames still contained the denied event ID.

```text
go test ./internal/gateway/websocket -run 'Test(Ordinary|Overflow)PolicyDowngradeIsSerializedAsEventlessWebSocketFrame' -count=1 -timeout=30s
--- FAIL: TestOrdinaryPolicyDowngradeIsSerializedAsEventlessWebSocketFrame
    handler_test.go:188: decoded websocket frame leaked denied event_id "1ad201d2-c07d-4006-a751-20d28e99e547" (expected "1ad201d2-c07d-4006-a751-20d28e99e547" to remain private): map[string]interface {}{"event_id":"1ad201d2-c07d-4006-a751-20d28e99e547", "request_id":"wire-request", "sequence":1, "subscription_id":"wire-sub", "type":"subscribed"}
--- FAIL: TestOverflowPolicyDowngradeIsSerializedAsEventlessWebSocketFrame
    handler_test.go:245: decoded overflow websocket frame leaked denied event_id "8da58403-fbfd-4c6c-b8f0-5574419ac259"
FAIL
```

The legacy replay test failed before the missing-tombstone recovery branch, and all four queued-marker transient cases failed before bounded retry was added:

```text
go test ./internal/realtime -run '^TestLegacyDeleteWithoutTombstoneProducesSafeReplayCue$' -count=1 -timeout=10s
--- FAIL: TestLegacyDeleteWithoutTombstoneProducesSafeReplayCue
    hub_test.go:1643: message timed out
FAIL

go test ./internal/realtime -run '^TestQueuedMarkersRetryTransientCursorAndCollectionStorageFailures$' -count=1 -timeout=30s
--- FAIL: TestQueuedMarkersRetryTransientCursorAndCollectionStorageFailures/ordinary/cursor
    hub_test.go:418: transient cursor failure prevented ordinary marker delivery: written=false callback=false err=unreachable queued marker authorization retry
--- FAIL: TestQueuedMarkersRetryTransientCursorAndCollectionStorageFailures/ordinary/collection
    hub_test.go:418: transient collection failure prevented ordinary marker delivery: written=false callback=false err=unreachable queued marker authorization retry
--- FAIL: TestQueuedMarkersRetryTransientCursorAndCollectionStorageFailures/overflow/cursor
    hub_test.go:418: transient cursor failure prevented overflow marker delivery: written=false callback=false err=unreachable queued marker authorization retry
--- FAIL: TestQueuedMarkersRetryTransientCursorAndCollectionStorageFailures/overflow/collection
    hub_test.go:418: transient collection failure prevented overflow marker delivery: written=false callback=false err=unreachable queued marker authorization retry
FAIL
```

### Verification

```text
go test ./internal/gateway/websocket ./internal/realtime ./internal/outbox ./internal/persistence/sqlite ./internal/database ./internal/core
ok   github.com/k18labs/nucleus/internal/gateway/websocket 0.431s
ok   github.com/k18labs/nucleus/internal/realtime 2.503s
ok   github.com/k18labs/nucleus/internal/outbox 0.625s
ok   github.com/k18labs/nucleus/internal/persistence/sqlite 0.528s
ok   github.com/k18labs/nucleus/internal/database 0.684s
ok   github.com/k18labs/nucleus/internal/core 74.475s

go test -race -count=1 ./internal/gateway/websocket ./internal/realtime ./internal/outbox ./internal/persistence/sqlite ./internal/database ./internal/core
ok   github.com/k18labs/nucleus/internal/gateway/websocket 2.072s
ok   github.com/k18labs/nucleus/internal/realtime 24.384s
ok   github.com/k18labs/nucleus/internal/outbox 7.801s
ok   github.com/k18labs/nucleus/internal/persistence/sqlite 6.717s
ok   github.com/k18labs/nucleus/internal/database 8.529s
ok   github.com/k18labs/nucleus/internal/core 90.387s

go test ./internal/gateway/websocket -run 'Test(Ordinary|Overflow)PolicyDowngradeIsSerializedAsEventlessWebSocketFrame' -count=5
ok   github.com/k18labs/nucleus/internal/gateway/websocket 1.660s

go vet ./internal/gateway/websocket ./internal/realtime ./internal/outbox ./internal/persistence/sqlite ./internal/database ./internal/core
(exit 0; no output)

git diff --check
(exit 0; LF-to-CRLF working-copy notices only)

Migration 0014 compatibility:
git rev-parse 1db099b:internal/persistence/sqlite/migrations/0014_realtime_retention_watermark.sql
80f5e4e44b471a88d097d786416bda4964b94012
git hash-object internal/persistence/sqlite/migrations/0014_realtime_retention_watermark.sql
80f5e4e44b471a88d097d786416bda4964b94012
```

Known limits: queued marker lookups retry transient failures three times with short backoff, then return the unresolved error. Legacy delete events without tombstones do not expose row-specific event metadata. Row-policy-dependent clients recover through the migration cutover cue when the pre-tombstone delete remains in the database at upgrade. For new deletes, tombstones retain only active read-policy operands, so a filter that depends on a different field receives an eventless resync cue after row authorization.

## Independent re-review fix round 5

### Findings and changes

- Added additive migration 0017, preserving applied migrations 0014 and 0016. It records a project-scoped legacy-delete cutover at the highest retained outbox sequence containing a pre-tombstone `record.deleted` event. This gives replay a durable boundary without encoding which record was deleted.
- For a row-policy-dependent subscription whose cursor is before that cutover, the hub verifies identity and current collection snapshot authorization, queues one generic eventless `resync_required` cue, and advances the internal replay cursor to the cutover only from the successful enqueue callback. The same recovery decision applies regardless of which row or principal produced the old delete. Unauthorized collections receive no cue; transient lookup errors block replay and retry.
- Added a real populated schema-15 upgrade/reopen test using WebSocket clients: an owner and an unrelated row owner each receive the same eventless cue, their current authorized snapshots exclude the stale row and retain only their own rows, and a post-cutover cursor receives an ordinary subscribed response without another legacy cue.
- Added the exact-resource unconditional allow authorization case. Removed the obsolete zero-argument write callback wrappers; all transports/tests receive and serialize the exact admitted `Message`.

### Test-first evidence

The migration regression was run against a populated schema-15 database before migration 0017 existed:

```text
go test ./internal/persistence/sqlite -run 'Test(PopulatedPreTombstoneUpgradeRecordsHighestLegacyDeleteBoundary|MigrateAppliesCoreSchemaAndIsIdempotent)$' -count=1
--- FAIL: TestPopulatedPreTombstoneUpgradeRecordsHighestLegacyDeleteBoundary
    migrations_test.go:278: SQL logic error: no such table: outbox_legacy_delete_cutover (1)
FAIL
FAIL github.com/k18labs/nucleus/internal/persistence/sqlite 0.108s
```

The replay regression was also run with the cutover handling disabled; the old cursor did not receive the required refresh cue:

```text
go test ./internal/realtime -run '^TestLegacyDeleteCutoverRefreshesOwnerSnapshotsWithoutRowActivity$' -count=1 -timeout=30s
--- FAIL: TestLegacyDeleteCutoverRefreshesOwnerSnapshotsWithoutRowActivity
    hub_test.go:1851: message timed out
FAIL
```

After implementing migration 0017 and cutover-aware replay, the schema-upgrade/reopen WebSocket integration test passed:

```text
go test ./internal/persistence/sqlite -run '^TestPopulatedLegacyDeleteUpgradeReopenRefreshesOwnerSnapshotsOverWebSocket$' -count=1 -timeout=60s
ok   github.com/k18labs/nucleus/internal/persistence/sqlite 0.188s
```

### Final verification on round-5 working tree

```text
go test ./internal/database -run '^TestLegacyDeleteResyncRequiresUnconditionalReadAndNoKnownDeny$' -count=1
ok   github.com/k18labs/nucleus/internal/database 0.078s

go test ./internal/persistence/sqlite -run 'Test(PopulatedPreTombstoneUpgradeRecordsHighestLegacyDeleteBoundary|PopulatedLegacyDeleteUpgradeReopenRefreshesOwnerSnapshotsOverWebSocket|MigrateAppliesCoreSchemaAndIsIdempotent)$' -count=1 -timeout=90s
ok   github.com/k18labs/nucleus/internal/persistence/sqlite 0.209s

go test ./internal/realtime -run 'TestLegacyDelete(CutoverRefreshesOwnerSnapshotsWithoutRowActivity|WithoutTombstoneProducesSafeReplayCue|WithoutUnconditionalReadDoesNotCue)|TestQueuedMarkersRetryTransientCursorAndCollectionStorageFailures' -count=1 -timeout=60s
ok   github.com/k18labs/nucleus/internal/realtime 0.405s

go test ./internal/gateway/websocket ./internal/realtime ./internal/outbox ./internal/persistence/sqlite ./internal/database ./internal/core -count=1
ok   github.com/k18labs/nucleus/internal/gateway/websocket 0.418s
ok   github.com/k18labs/nucleus/internal/realtime 2.619s
ok   github.com/k18labs/nucleus/internal/outbox 0.627s
ok   github.com/k18labs/nucleus/internal/persistence/sqlite 0.706s
ok   github.com/k18labs/nucleus/internal/database 0.726s
ok   github.com/k18labs/nucleus/internal/core 74.359s

go test -race ./internal/gateway/websocket ./internal/realtime ./internal/outbox ./internal/persistence/sqlite ./internal/database ./internal/core -count=1
ok   github.com/k18labs/nucleus/internal/gateway/websocket 2.127s
ok   github.com/k18labs/nucleus/internal/realtime 24.508s
ok   github.com/k18labs/nucleus/internal/outbox 7.959s
ok   github.com/k18labs/nucleus/internal/persistence/sqlite 7.712s
ok   github.com/k18labs/nucleus/internal/database 8.706s
ok   github.com/k18labs/nucleus/internal/core 90.270s

go vet ./internal/gateway/websocket ./internal/realtime ./internal/outbox ./internal/persistence/sqlite ./internal/database ./internal/core
(exit 0; no output)

git diff --check
(exit 0; LF-to-CRLF working-copy notices only)

Migration 0014 compatibility:
git rev-parse 1db099b:internal/persistence/sqlite/migrations/0014_realtime_retention_watermark.sql
80f5e4e44b471a88d097d786416bda4964b94012
git hash-object internal/persistence/sqlite/migrations/0014_realtime_retention_watermark.sql
80f5e4e44b471a88d097d786416bda4964b94012
```

Round-5 known limits: the migration cutover records the highest retained legacy delete sequence. If retention has already removed that event before upgrade, no boundary can be inferred from the remaining outbox rows. Resync cues contain no event, sequence, collection, or resource identifiers; clients must refresh their currently authorized snapshot after receiving one.
