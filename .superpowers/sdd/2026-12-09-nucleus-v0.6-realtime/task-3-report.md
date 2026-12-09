# Task 3 implementation report

## Implemented
- Added a configurable replay hub with bounded connection and subscription counts, bounded per-connection queues, per-project ordered outbox polling, identity and membership revalidation, ticket cleanup, and project-scoped retention pruning.
- Added replay cursors and `subscribed` / `resync_required` envelopes. Foreign, invalid, and pruned cursors are indistinguishable and trigger a resync watermark.
- Added an authorization helper that returns only a boolean decision. Create/update events are checked against the current record policy and optional filter; delete events fail closed for row-dependent filters, with the dispatcher requesting a resnapshot only after rechecking list access.
- Changed outbox pruning to require a permissionless trusted service scope and constrain every prune query to that project.
- Added realtime dispatcher settings and bounded defaults to application config, plus tests for the service scope, scoped prune, policy/filter authorization, hub connection limits, and config defaults.

## Validation
- `go test ./internal/config ./internal/realtime ./internal/outbox ./internal/database ./internal/auth ./internal/projects` — passed.
- `go test -race ./internal/...` — passed.
- `go vet ./internal/...` — passed.
- `go test ./cmd/nucleus ./tests/conformance` — passed.
- `git diff --check` — passed.
- `go test ./...` and `go test github.com/k18labs/nucleus/...` — package discovery failed because the checkout contains a root directory whose name is whitespace; Go reports malformed import paths such as `github.com/k18labs/nucleus/ /internal`. Running the complete real internal package set, command package, and conformance package explicitly succeeded.

## Deviations and unresolved work
- The hub consumes typed messages but does not implement the WebSocket transport, REST ticket endpoint, or transport frame-size enforcement; these are outside Task 3 and must be wired by later realtime transport work. `MaxFrameBytes` is configured but currently not consumed by the hub.
- No performance benchmark suite or measured throughput/latency data exists for this task, so no performance claim is made.
- There is no separate configurable retention sweep interval; cleanup runs every `Retention/24` (with safe duration minimums inherited from config validation).
- No new ADR or migration was needed. The outbox table and contracts from Tasks 1–2 were reused.

## Round 1/5 review fixes

- **ACK ownership and cumulative behavior:** each subscription tracks only event IDs actually queued to that subscription, with a bounded 1,000-cursor window. ACK rejects unknown, unseen, cross-collection, out-of-order, or evicted cursors; an ACK for a sent cursor advances cumulatively and releases older tracking entries. Repeating the current cumulative ACK is idempotent.
- **Poll lag:** `Stats.PollLag` is now the age of the oldest outbox event processed in the latest poll, measured from its durable `created_at`; it is zero when the latest poll has no pending events.
- **Project polling scale:** polling groups active subscriptions by project and reads one bounded `ReplayPageSize` page per active project per poll. The same ordered events are fanned out after per-connection identity and current-policy checks. `TestHubPollsOneBoundedProjectPageAndFansOutInOrder` verifies 12 connections on one project produce one outbox read per tick with page size one, stable event IDs, ordered delivery, and no duplicates.
- **Close statistics:** explicit `Connection.Close` and `Hub.Close` now close gracefully without incrementing `DroppedConnections`; invalidated identities and backpressure drops remain counted.
- **Behavior coverage:** added `internal/realtime/hub_test.go` covering ACKs, foreign/pruned cursor resync, current policy and membership revocation, filters, slow consumers, stats, project-scoped prune, page bounds, ordering, duplicate suppression, and graceful close. Existing focused policy and outbox coverage remains in `internal/database/service_test.go` and `internal/outbox/sqlite_test.go`.

### Verification commands and output

`go test ./internal/realtime -run 'TestHub' -count=1 -v`

```text
=== RUN   TestHubPollsOneBoundedProjectPageAndFansOutInOrder
--- PASS: TestHubPollsOneBoundedProjectPageAndFansOutInOrder (0.04s)
=== RUN   TestHubAckRequiresSentCursorAndIsCumulative
--- PASS: TestHubAckRequiresSentCursorAndIsCumulative (0.03s)
=== RUN   TestHubResyncsForForeignAndPrunedCursors
--- PASS: TestHubResyncsForForeignAndPrunedCursors (0.03s)
=== RUN   TestHubUsesCurrentPolicyFilterAndMembership
--- PASS: TestHubUsesCurrentPolicyFilterAndMembership (0.03s)
=== RUN   TestHubSlowConsumerGetsResyncAndCountsDrop
--- PASS: TestHubSlowConsumerGetsResyncAndCountsDrop (0.02s)
=== RUN   TestHubGracefulCloseDoesNotCountAsDrop
--- PASS: TestHubGracefulCloseDoesNotCountAsDrop (0.02s)
=== RUN   TestHubPruneEnumeratesProjectScopes
--- PASS: TestHubPruneEnumeratesProjectScopes (0.03s)
=== RUN   TestHubCursorLookupDoesNotLeakForeignProjectEvent
--- PASS: TestHubCursorLookupDoesNotLeakForeignProjectEvent (0.02s)
=== RUN   TestHubBoundsConnectionsAndClosesCleanly
--- PASS: TestHubBoundsConnectionsAndClosesCleanly (0.02s)
PASS
ok  github.com/k18labs/nucleus/internal/realtime 0.314s
```

`go test ./internal/config ./internal/realtime ./internal/outbox ./internal/database ./internal/auth ./internal/projects`

```text
ok  github.com/k18labs/nucleus/internal/config (cached)
ok  github.com/k18labs/nucleus/internal/realtime 0.502s
ok  github.com/k18labs/nucleus/internal/outbox (cached)
ok  github.com/k18labs/nucleus/internal/database (cached)
ok  github.com/k18labs/nucleus/internal/auth (cached)
ok  github.com/k18labs/nucleus/internal/projects (cached)
```

`go test -race ./internal/...`

```text
ok  github.com/k18labs/nucleus/internal/admin (cached)
ok  github.com/k18labs/nucleus/internal/audit (cached)
ok  github.com/k18labs/nucleus/internal/auth (cached)
ok  github.com/k18labs/nucleus/internal/bootstrap (cached)
ok  github.com/k18labs/nucleus/internal/config (cached)
ok  github.com/k18labs/nucleus/internal/core (cached)
ok  github.com/k18labs/nucleus/internal/database (cached)
ok  github.com/k18labs/nucleus/internal/gateway (cached)
ok  github.com/k18labs/nucleus/internal/gateway/grpc (cached)
ok  github.com/k18labs/nucleus/internal/gateway/rest (cached)
ok  github.com/k18labs/nucleus/internal/identity (cached)
ok  github.com/k18labs/nucleus/internal/outbox (cached)
ok  github.com/k18labs/nucleus/internal/persistence/sqlite (cached)
ok  github.com/k18labs/nucleus/internal/policy (cached)
ok  github.com/k18labs/nucleus/internal/projects (cached)
ok  github.com/k18labs/nucleus/internal/realtime 4.904s
?   github.com/k18labs/nucleus/internal/scalar [no test files]
ok  github.com/k18labs/nucleus/internal/storage (cached)
ok  github.com/k18labs/nucleus/internal/storage/local (cached)
```

`go vet ./internal/...` — exit 0, no diagnostics.

`git diff --check` — exit 0, no whitespace errors. Git emitted only its existing LF-to-CRLF working-copy notices.
