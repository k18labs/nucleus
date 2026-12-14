# Task 5 Report: TypeScript realtime client

## Changes

- Added `connectRealtime` for browser and Node project clients. It requests a project-scoped ticket through the existing authenticated REST call, then opens the native WebSocket at `/v1/realtime` with `nucleus.v1` and `nucleus.auth.<ticket>` protocols.
- Added typed `subscribe`, `unsubscribe`, `ack`, `ping`, `close`, and async iteration APIs. The client validates bounded server envelopes, preserves int64 sequence/version precision with `LosslessNumber`, deduplicates recently seen event IDs per subscription, applies a configurable bounded queue (default 128, range 1–4096), and closes on overflow or abort. Reconnection and subscription replay remain caller-controlled.
- Updated TypeScript exports, SDK guidance and realtime protocol docs; added a concise Node example and package-consumer type coverage.
- No dependencies or generated contracts changed.

## Verification

- `npm test` from `sdk/typescript`
  - Output: TypeScript build passed; `tests 37`, `pass 37`, `fail 0`, `cancelled 0`, `skipped 0`.
  - Coverage includes authenticated ticket scope, browser same-origin session, subprotocol negotiation, cancellation/socket closure, queue overflow, duplicate events, int64 precision, explicit reconnect without replay, refreshed and revoked sessions, malformed and unknown messages, and client operations.
- `npm run build:sdk` from repository root
  - Output: `tsc -p tsconfig.json` completed successfully.
- `npm run test:sdk-consumer` from repository root
  - Output: packed SDK installed offline; Node and browser client declarations compiled; `Packed SDK consumer declarations and runtime imports passed.`
- `npm run generate:sdk` from repository root
  - Result: could not run because `protoc` is absent (`Error: spawnSync protoc ENOENT`).
- `git diff --exit-code -- sdk/typescript/src/generated`
  - Output: no diff; exit code 0. The checked-in generated files remain unchanged, but regeneration itself could not be verified without `protoc`.
- `git diff --check`
  - Output: no whitespace errors. Git printed line-ending conversion notices for edited text files.

## Deviations and limitations

- The generator determinism check is limited to confirming the generated directory is unchanged; `protoc` must be installed to regenerate and compare outputs.
- WebSocket behavior was verified with deterministic SDK tests and packed-consumer checks; no live server/browser handshake was run in this task.
- No dependency or protocol changes were needed. No other known Task 5 issue remains.

## Fix round 1: wire validation and cursor scope

- Updated client response validation/types for `request_id`, omitted empty-watermark fields, `unsubscribed`, and subscription-scoped policy errors. Added deterministic tests with frames matching `internal/gateway/websocket/handler.go` output; the protocol implementation was not changed.
- Replaced raw cursor strings with `RealtimeCursor { projectId, collectionId, eventId }`. `subscribe` verifies project and collection scope before sending and serializes only the opaque event ID. Empty event IDs remain valid and serialize as `cursor: ""`.
- Updated the protocol and SDK docs because the handler source proves the previous server-message examples omitted `unsubscribed` and did not show omitted empty-watermark fields.
- Test-first evidence: before implementation, `node --test test/realtime.test.mjs` failed 4 of 14 cases for the expected reasons: rejected scoped cursor objects, rejected valid server responses, and accepted a cross-project cursor.

### Fix round verification

- `npm test` from `sdk/typescript`
  - Output: TypeScript build passed; `tests 40`, `pass 40`, `fail 0`, `cancelled 0`, `skipped 0`.
- `npm run build:sdk` from repository root
  - Output: `tsc -p tsconfig.json` completed successfully.
- `npm run test:sdk-consumer` from repository root
  - Output: offline packed consumer installation and declaration/runtime checks passed; `Packed SDK consumer declarations and runtime imports passed.`
- No dependency changes. The server implementation and protocol behavior were unchanged.
