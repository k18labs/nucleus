# Go SDK Initial Client Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** Add an initial Go SDK slice: a context-aware, typed REST client for project-user login, refresh, logout, identity, collection listing, record CRUD, and object storage.

**Architecture:** Create a small public `sdk/go` package that uses only the Go standard library and mirrors existing REST paths and JSON contracts. The client owns its `http.Client`, origin and project ID; callers own credential storage and explicitly supply bearer tokens to authenticated calls. This is the first SDK increment, not the full auth/database/storage/realtime/functions/queues parity in design section 16.

**Tech Stack:** Go 1.27.5, `net/http`, `encoding/json`, `context`, `net/url`, `httptest`.

**Spec:** `design.md` sections 6, 7, 16 and 21; `api/openapi.yaml` auth and collection contracts.

## Global Constraints

- Keep runtime dependencies minimal; this initial SDK uses only the standard library.
- Require an explicit HTTPS origin except loopback HTTP used for local development and tests.
- Never persist or log credentials; accept refresh credentials from the caller and return rotated credentials.
- Honor caller cancellation and bound responses; never retry non-idempotent mutations.
- Do not expose browser/operator secret management APIs.

## Review Focus

- Invalid origins, project IDs, and bearer tokens fail locally without sending a request.
- Login and refresh use exact project-scoped paths and JSON request shapes.
- Authenticated requests attach only the supplied bearer token and do not leak it on errors.
- Cancellation and oversized/malformed responses return bounded errors.
- Refresh mutation is never automatically retried after ambiguous failure.

---

### Task 1: Context-aware REST transport

**Files:** Create `sdk/go/client.go`, `sdk/go/client_test.go`, `sdk/go/doc.go`.

- [x] Write `httptest` cases for origin/path joining, local-vs-remote scheme rules, bounded response decoding, non-2xx errors, request cancellation, and no token in error strings.
- [x] Run the tests and confirm expected missing API failures.
- [x] Implement `NewClient(origin, projectID string, options ...Option) (*Client, error)` with configurable HTTP transport, one-megabyte response cap, JSON requests, context propagation, and typed `APIError`.
- [x] Run `go test ./sdk/go -count=1` and `go vet ./sdk/go`.

### Task 2: Project-user auth primitives

**Files:** Modify `sdk/go/client.go`; create `sdk/go/auth.go`, `sdk/go/auth_test.go`.

- [x] Add tests for `Login`, `Refresh`, `Logout`, and `Me`, including rotated credential output and bearer propagation.
- [x] Implement typed credentials/identity values and methods that receive/return tokens without storing them on `Client`.
- [x] Verify login and refresh bodies match OpenAPI and logout/me require explicit access tokens.
- [x] Run `go test ./sdk/go -count=1` and `go vet ./sdk/go`.

### Task 3: Collection and record APIs, docs and whole-module verification

**Files:** Create `sdk/go/database.go`, `sdk/go/database_test.go`, `sdk/go/records.go`, `sdk/go/records_test.go`, `sdk/go/README.md`; modify root `README.md` and `docs/compatibility/roadmap-acceptance.md`.

- [x] Add tests for collection page decode and propagation of limit/cursor.
- [x] Implement bounded `ListCollections(ctx, accessToken, limit, cursor)`; no automatic mutation retries.
- [x] Add tests for record list filters/cursors, lossless JSON numeric decoding, versioned mutations, and invalid versions/filters.
- [x] Implement `ListRecords`, `GetRecord`, `CreateRecord`, `UpdateRecord`, and `DeleteRecord` with bounded filter encoding, raw JSON data, quoted `If-Match`, and no mutation retries.
- [x] Add bucket/object metadata listing, bucket create, exact-size streaming upload, streaming download, delete, and signed download URL operations. Storage unit tests cover the REST wires; the shared core SDK fixture does not configure storage, so a live storage integration is not claimed.
- [x] Document explicit partial status and token ownership; record SDK milestone evidence and remaining API coverage.
- [x] Run `GOTOOLCHAIN=go1.27.5 go test ./sdk/go -count=1`, `go test -race ./sdk/go -count=1`, `go vet ./sdk/go ./internal/core`, and `go test -count=1 ./...` with PostgreSQL 16.16 required.
