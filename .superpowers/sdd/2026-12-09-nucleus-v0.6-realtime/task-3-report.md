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
