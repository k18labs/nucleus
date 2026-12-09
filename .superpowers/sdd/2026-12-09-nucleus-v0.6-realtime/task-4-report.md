# Task 4 implementation report

## Implemented

- Added authenticated `POST /v1/projects/{project_id}/realtime/tickets`, returning a no-store, process-local, single-use ticket. The existing project authorization path conceals inaccessible and unknown projects consistently.
- Added `/v1/realtime` using `github.com/coder/websocket` v1.8.16. The handshake accepts only the exact configured browser Origin (or no Origin for non-browser clients), requires `nucleus.v1` plus one `nucleus.auth.<ticket>` subprotocol, rejects URL query parameters, Authorization headers, cookies, and unknown/duplicate subprotocols, and consumes tickets before connection setup.
- Added strict text JSON framing with duplicate and unknown key rejection, bounded frame size, identifier limits, policy filter decoding, one reader and one writer, bounded read/write contexts, application pings, safe protocol errors, ACK routing, and minimal `event` envelopes with `event_type` and no record contents.
- Cleared HTTP read/write deadlines only for the upgraded connection. The integration test proves a WebSocket survives several intervals of a real server configured with 100 ms HTTP read/write timeouts while a slow ordinary REST request remains bounded.
- Wired ticket, hub, dispatcher, handler, readiness, and shutdown in `core.App`. Dispatcher starts before readiness; fatal dispatcher exits mark the app unready. Shutdown cancels and waits for the dispatcher, closes hub connections and upgraded sockets, drains HTTP/gRPC handlers, then closes SQLite.
- Updated OpenAPI 3.1 and added `docs/api/realtime.md`. Added the dependency's ISC license digest to the tracked Go module inventory.

## Validation

- `go test ./internal/gateway/... ./internal/core` — passed.
- `go test -race ./internal/gateway/... ./internal/core` — passed.
- `go vet ./internal/gateway/... ./internal/core` — passed with no diagnostics.
- `python scripts/ci/go-licenses.py` — passed; checked 20 linked Go runtime modules.
- `go mod verify` — passed; all modules verified.
- `git diff --check` — passed; Git printed only existing LF-to-CRLF working-copy notices.
- `python api/generate_admin_openapi.py` and `python api/generate_storage_openapi.py` — passed; generated sections remained deterministic.
- `oasdiff validate api/openapi.yaml` — passed with no findings.
- `python3 scripts/ci/compatibility.py eaf2857317ebb3487306fc35a8c09002ea53758e` (pinned oasdiff 1.42.0 and buf 1.76.0 from `/var/tmp/nucleus-contract-tools-task6/bin`) — passed; no breaking API changes against v0.5.
- Core integration coverage includes unauthorized/unknown/inaccessible ticket requests, ticket issue and replay, setup-failure ticket consumption, hostile Origin, cookie/header/query credential rejection, subscribe/event/ACK/unsubscribe/ping/resync, policy revocation and safe error, 16 KiB exact and over-limit frames, malformed duplicate JSON, binary frames, short HTTP timeout survival, ordinary HTTP timeout, hub-drop socket closure, and active-connection shutdown.

## Deviations and unresolved limitations

- A separate test that saturates the operating system TCP send buffer with a non-reading client was not added. Bounded slow-consumer queue/resync behavior is already tested in Task 3 (`TestHubSlowConsumerGetsResyncAndCountsDrop`); Task 4 adds transport coverage proving that hub channel closure promptly closes the corresponding WebSocket reader.
- `go mod tidy` cannot enumerate this checkout because it contains a pre-existing whitespace-named root directory that Go treats as malformed import paths. The dependency was moved into the direct `require` block manually; package tests, the tracked license check, and `go mod verify` all pass.
- No application-level performance benchmark was run for this transport task. v0.6 performance remains to be measured by the milestone integration gate.

## Reviewable files

`internal/gateway/websocket/handler.go`, its tests, `internal/gateway/rest/realtime.go`, `internal/gateway/rest/handler.go`, `internal/core/app.go`, OpenAPI and contract tests, `docs/api/realtime.md`, `go.mod`, `go.sum`, and `docs/licenses/go-modules.json`.

## Fix round 1

- **Finding:** Denied subscriptions could leave their request-ID correlation entries in the per-connection map after the hub removed those subscriptions.
- **Fix:** The hub-message encoder captures the request ID for the permission-denial error, deletes the mapping, then builds the safe error frame. This keeps correlation data bounded across repeated denied subscriptions.
- **Covering test command:** `go test ./internal/gateway/websocket -run TestDeniedSubscriptionRequestIDsAreRemoved -count=1 -v`
- **Output:**

```text
=== RUN   TestDeniedSubscriptionRequestIDsAreRemoved
--- PASS: TestDeniedSubscriptionRequestIDsAreRemoved (0.00s)
PASS
ok  github.com/k18labs/nucleus/internal/gateway/websocket 0.127s
```
