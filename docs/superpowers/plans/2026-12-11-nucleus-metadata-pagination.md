# Metadata API Pagination Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:executing-plans to implement this plan task-by-task.

**Goal:** Make REST, gRPC, and TypeScript secret metadata lists resumable with authenticated opaque cursors.

**Architecture:** Secret count is unbounded, so reuse the existing project/principal/path/limit-bound opaque cursor tokens and `(name,id)` keyset pagination on both transports. Add a service method that returns one bounded page plus its last key and a `more` flag; preserve the existing service list method as a compatibility wrapper. REST exposes encrypted tokens; gRPC exposes the same cursor as an opaque field bound to authenticated project/principal/limit. Functions and revisions have hard per-project caps no larger than their page limit, so they are not changed.

**Tech Stack:** Go, SQLite/PostgreSQL via dbx, REST, OpenAPI, TypeScript SDK.

**Spec:** `design.md` sections 3, 12, 21, 23.

## Global Constraints

- Keep all queries project scoped and revalidate authorization within each page transaction.
- Enforce bounded limits (functions: 100; revisions: 100; secrets: 200).
- Never return function artifact bytes or secret values from list responses.
- Cursor tokens remain opaque and bound to project, principal, endpoint, and limit.
- Do not enable function invocation.

## Review Focus

- Invalid, cross-project, cross-principal, cross-endpoint, and changed-limit cursors are rejected.
- Keyset ordering remains stable for equal secret names through the secret ID tie-breaker.
- Revoked secrets are excluded on all pages.
- An empty final page returns `next_cursor: null` and iterators terminate.
- gRPC cursors are bound to project, principal, and limit and malformed/replayed cursors fail.

---

### Task 1: Secret service keyset page

**Files:** `internal/secrets/service.go`, `internal/secrets/service_test.go`, `internal/secrets/service_postgres_test.go`.

- [x] Add tests with more than one page and stable `(name,id)` ordering; existing tests cover current revocation exclusion and cross-project authorization.
- [x] Add `ListPage` returning `items`, last `name`/ID key, and `more`; use `limit+1` and authorized read transactions.
- [x] Keep `List` as a compatibility wrapper.
- [x] Run SQLite and required PostgreSQL package tests plus race tests.

### Task 2: REST and gRPC cursor contracts

**Files:** `internal/gateway/rest/secrets.go`, `internal/gateway/grpc/secrets.go`, REST/core and gRPC tests, `api/openapi.yaml`, `api/proto/nucleus/v1/database.proto` and generated bindings.

- [x] Test continuation, token binding, final null cursor, and page limits in REST and gRPC.
- [x] Use the shared cursor envelope and service keyset pages.
- [x] Add `next_cursor` to page schemas and require it.
- [x] Add optional gRPC cursor request and next-cursor response fields; preserve existing field numbers and regenerate bindings with pinned tools.
- [x] Run REST/core suites and OpenAPI compatibility checks.

### Task 3: TypeScript iterator and compatibility docs

**Files:** `sdk/typescript/src/secrets.ts`, `sdk/typescript/test`, generated OpenAPI declarations, compatibility docs.

- [x] Test paged responses and async iterators over multiple pages, abort handling, and limits.
- [x] Add `secrets` async generator using the shared paginator.
- [x] Regenerate SDK OpenAPI types and document both transport cursor contracts.
- [x] Run the complete SDK build and tests.
