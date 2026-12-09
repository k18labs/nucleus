# Task 2 implementation report

## Changes

- Migration 0014 now recovers the retained-history boundary for schema-13 projects from the first retained sequence, and treats an empty outbox with a sequence row as fully pruned history. It seeds a project-scoped synthetic watermark for empty history and records cursor aliases.
- Append and prune operations preserve prior watermark aliases, so the last retention cursor remains resolvable after append, later pruning, and restart.
- Replay candidates from all subscriptions are sorted by project sequence. A transient replay failure blocks only its own subscription.
- Retention runs up to four bounded 10,000-row batches per project on each rotating project tick. It uses a safe collection resync marker when the retention watermark is synthetic or belongs outside the subscription collection; a current collection authorization is required before sending an empty marker.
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
- Cleanup is capped at four batches per project per tick; a larger backlog continues on later rotating ticks.
- Cursor aliases grow with retention watermark changes and are removed only with project deletion; long-lived projects may need a future bounded alias-retention policy compatible with cursor lifetime guarantees.
