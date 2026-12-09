# Task 6 report — realtime integration gate

## Changes

- Distinguished an omitted WebSocket cursor from an explicitly empty cursor. Omitted cursors retain the legacy behavior of starting at the current watermark; `cursor: ""` resumes at sequence zero and replays retained events. Added the end-to-end empty-watermark, REST snapshot, mutation, app restart, reconnect and duplicate-delivery regression.
- Added integration coverage for retention expiry and snapshot/resync, session and membership revocation, and bounded slow-consumer disconnect. Existing hub coverage exercises policy revocation and queue bounds; the live transport coverage verifies reader shutdown promptly after hub drop.
- Fixed the writer-exit lifecycle path to cancel its reader before waiting for it, and documented `unsubscribed` and empty-cursor behavior.
- Corrected the public TypeScript `resync_required.sequence` type to `LosslessNumber` and added runtime/type coverage.
- Updated README and SECURITY, added ADR 0012 and the v0.6 compatibility and performance reports. Regenerated the SDK OpenAPI types for the existing realtime ticket route. No API YAML or protobuf source/generated protobuf changes resulted.

## Validation

Commands were run from the repository root unless shown otherwise.

| Command | Result |
| --- | --- |
| `go test ./internal/core -run TestRealtimeReplaysMutationFromExplicitEmptyWatermarkAfterRestart -count=1 -v` | Initially failed before the server change while waiting for the replayed event (regression reproduced); passed after the fix. |
| `go test ./internal/core -run 'TestRealtime(ExpiredCursorResyncsBeforeSnapshot\|ReplaysMutationFromExplicitEmptyWatermarkAfterRestart)' -count=1 -v` | PASS, both integration tests. |
| `go test ./internal/core -run TestRealtimeActiveConnectionClosesAfterSessionOrMembershipRevocation -count=1 -v` | PASS, session logout and membership removal. |
| `go test ./internal/core -run TestRealtimeLiveHubDropsBoundedSlowConsumer -count=1 -v` | PASS; active connections returned to zero and a resync marker was recorded. |
| `go test ./internal/core -run 'TestRealtime(ReplaysMutationFromExplicitEmptyWatermarkAfterRestart\|HubDropClosesWebSocketReaderPromptly)' -count=1 -v` | PASS; hub drop reader closed in under the 500 ms assertion. |
| `npm test -w @k18labs/nucleus` | PASS, 41 tests, 0 failed. Includes exact server response frames, cursor scope and empty watermark, and lossless resync sequence. |
| `go test ./cmd/... ./internal/... ./tests/...` | PASS; all module Go command, internal and conformance packages. |
| `go test -race ./cmd/... ./internal/... ./tests/...` | PASS; all same packages under the race detector. |
| `go vet ./cmd/... ./internal/... ./tests/...` | PASS, no diagnostics. |
| `npm run build:sdk` | PASS, TypeScript build. |
| `npm run test:sdk-consumer` | PASS; packed SDK consumer declaration and runtime imports. Package tarball: `k18labs-nucleus-0.4.0-dev.0.tgz`, 30 files. |
| `npm run build:console` | PASS; TypeScript check and Vite production build. |
| `npm run test:console` | PASS; Chromium workflow, proof, adoption, locking and interface tests (9 browser tests). |
| `npm run check:licenses` | PASS: “Console and SDK runtime dependencies match bundled license notices.” |
| `npm run test:fresh` | PASS: “Fresh CLI enrollment, starter adoption, invitation, console policy, REST, SDK and gRPC passed.” |
| `wsl.exe --cd /mnt/c/Users/imattas/.codex/worktrees/nucleus-v0.1/k18 env PATH=/var/tmp/nucleus-contract-tools-task6/bin:/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin TS_PROTO_PLUGIN=/mnt/c/Users/imattas/.codex/worktrees/nucleus-v0.1/k18/node_modules/ts-proto/protoc-gen_ts_proto npm run generate:sdk` | PASS, exit 0. (Actual plugin value was `/mnt/c/Users/imattas/.codex/worktrees/nucleus-v0.1/k18/node_modules/ts-proto/protoc-gen-ts_proto`;) Generated tracked change: `sdk/typescript/src/generated/openapi.ts` adds the ticket path, schema, and operation. No proto generated changes. |
| `oasdiff validate api/openapi.yaml` (WSL pinned tool) | PASS: “No findings detected”. |
| `python3 scripts/ci/compatibility.py eaf2857317ebb3487306fc35a8c09002ea53758e` (WSL, explicit worktree Git paths and pinned `oasdiff`/`buf`) | PASS: “No breaking changes to report, but the specs are different.” followed by “Compatibility checks passed against eaf2857317ebb3487306fc35a8c09002ea53758e”. |
| `git diff --check` | PASS, no whitespace errors. |

The complete `scripts/ci/generate.sh` was attempted under WSL with pinned `protoc` 36.2 and the direct Linux `ts-proto` plugin. Generation of OpenAPI, protobuf, and SDK completed; the final console build step cannot use the Windows `node_modules/.bin/tsc` shim in WSL (`node.exe`/Windows-linked TypeScript target unavailable). Console build and tests passed on Windows as listed above. `protoc` was not installed on Windows; pinned WSL protoc was used. WSL did not have a usable Go toolchain, so Linux Go tests/race runs were unavailable. The bare `go test ./...` wildcard is also unsupported in this Windows checkout because its top-level path includes a space; all module package trees were run explicitly with `./cmd/... ./internal/... ./tests/...`.

## Performance evidence

See [`docs/performance/v0.6-realtime.md`](../../docs/performance/v0.6-realtime.md) for workload, host, methodology and limitations. Command:

```text
go test ./internal/realtime -run '^$' -bench '^BenchmarkHub(PollReplayEvent|ConnectionAtCapacity)$' -benchtime=10000x -count=1 -benchmem
```

On Windows 11 Pro 10.0.26200, Go 1.27.4, AMD Ryzen 7 7800X3D, 63.6 GiB RAM:

```text
BenchmarkHubPollReplayEvent-8        10000    965647 ns/op    319517 p50-ns    431957 p95-ns    481058 p99-ns      3161 poll-events/s    48220 B/op    845 allocs/op
BenchmarkHubConnectionAtCapacity-8  10000    111789 ns/op     9061 connection-cycles/s     98168 p50-ns    175698 p95-ns    397994 p99-ns   16349 B/op    199 allocs/op
PASS
ok github.com/k18labs/nucleus/internal/realtime 10.978s
```

These are single-run local SQLite hub microbenchmarks. They do not measure full WebSocket/network delivery, CPU/RSS under sustained load, Linux, 100 events/s with 100 subscribers, or production capacity. No such conclusions are claimed.

## Deviations and unresolved limits

- The WSL generation script’s final console step could not run because the existing Windows-installed TypeScript shim points to an unavailable Windows path; the equivalent console build/test passed on Windows. The generated OpenAPI TS types were produced and inspected; protobuf generated files remained unchanged.
- Cross-platform Linux Go tests were unavailable because WSL lacks a usable Go installation. Windows unit, integration, race, vet, console, SDK, package-consumer and fresh-install checks passed.
- Whole-branch independent review from the v0.5 base is a required next gate and has not been performed by this implementation task. Preserve and forward prior Task1/4/5 review observations to that review; do not describe v0.6 as complete until Critical/Important review findings are closed and re-reviewed.
