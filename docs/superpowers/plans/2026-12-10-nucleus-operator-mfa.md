# Operator MFA Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development. Implement tasks in order; each task has its own tests and review gate.

**Goal:** Require password plus TOTP or a one-time recovery code before an operator obtains a normal session or completes sensitive step-up, with audited local reset for all-factors-lost recovery.

**Architecture:** Keep the Go monolith and shared auth/policy path. Add an operator MFA service that stores only challenge/code hashes and envelope-encrypted TOTP seeds under the existing keyring. Authentication transports return restricted challenge states until verification; only then does the existing auth service mint normal credentials. REST, gRPC and browser-cookie flows share the same MFA service and authorization checks.

**Tech Stack:** Go 1.26.0 module baseline, SQLite, PostgreSQL/pgx, existing `internal/secrets` envelope encryption, maintained `github.com/pquerna/otp` v1.5.0, standard `crypto/rand` and `crypto/sha256`, OpenAPI 3.1, protobuf, TypeScript/React console. Local and CI toolchain versions follow the repository's pinned workflows.

**Status:** TOTP primitives, dual-engine storage, encrypted seeds, password challenge/fingerprint checks, atomic TOTP challenge completion, REST/browser enrollment/login, additive gRPC challenge/enrollment/login, MFA-aware operator step-up, recovery-code lifecycle, and MFA-gated local `operator add` are implemented. `npm run test:fresh` passes against the production five-attempt factor budget, including recovery-code re-login; the console browser suite covers expired challenges and passes with its isolated injected clock; SDK unit, consumer-package and live Chromium/Node suites pass. PostgreSQL reset, SQLite audit rollback, reset target validation, and post-reset forced reenrollment are tested. Windows and Linux full Go suites, Linux full race suite, `go vet ./...`, `go mod verify`, `govulncheck` v1.10.0, pinned protobuf regeneration, Go and npm license checks, npm audit, and `git diff --check` pass. The dependency scan found six Go 1.27.4 standard-library advisories and then a reachable x/net v0.63.0 IDNA CPU advisory; the project now pins Go 1.27.5 and x/net v0.64.0. Full Windows tests, Linux tests/race tests, vet, build, module verification, license checks, and a clean vulnerability scan passed after the remediation. The current `server.public_url` path also rejects inputs over 2 KiB before URL/IDNA parsing, with boundary-focused tests passing on Windows and Linux. An independent static review of sensitive auth/security boundaries reported no confirmed exploitable issue, but is not a formal whole-repository or worker-sandbox audit. Broader independent review and remaining transport/release checks remain open. QR rendering is not implemented; manual setup key remains available.

**Spec:** [`docs/superpowers/specs/2026-12-10-nucleus-operator-mfa-design.md`](../specs/2026-12-10-nucleus-operator-mfa-design.md)

## Global Constraints

- Operators must complete MFA enrollment before any protected operator API access.
- Never return ordinary access or refresh credentials before second-factor verification.
- Use six-digit TOTP, a 30-second period, SHA-1 HMAC through the maintained OTP package, and a ±1 time-step validation window.
- Reject previously accepted or older TOTP steps; consume recovery codes and login challenges atomically.
- Store TOTP seeds only with `secrets.Seal/Open`; bind ciphertext to platform namespace, operator ID and factor version.
- Persist only hashes for login challenges and recovery codes. Never log or audit raw passwords, OTPs, recovery codes, challenge tokens or seeds.
- Recovery codes are ten single-use CSPRNG values, displayed once and regenerated only after password plus a second factor.
- Sensitive operator proof is session-bound and expires after five minutes; refresh and re-authentication clear it.
- Local MFA reset requires an exact target, interactive confirmation, audit record, session revocation and forced re-enrollment. There is no remote reset endpoint.
- Keep project-user login and password-only step-up semantics unchanged.
- Add migrations; never alter applied SQLite or PostgreSQL migration files.
- No MFA or production-readiness claim before full transport tests and independent authentication review.

## Review Focus

1. Replay and concurrent reuse of one TOTP step: only the first transaction may succeed. **Task 1 and Task 2.**
2. Expired, replayed, wrong-purpose or attempt-exhausted challenges: no normal credentials or protected access. **Task 3 and Task 4.**
3. Browser login/enrollment challenge cookies: exact Origin and CSRF required; challenge never becomes an access cookie. **Task 4.**
4. Lost/rotated master keys and reset during live sessions: fail closed; reset invalidates sessions and requires re-enrollment. **Task 2 and Task 6.**
5. Legacy REST/gRPC clients: additive fields may be ignored, but password-only calls receive no usable credentials. **Task 5.**

## File Map

- `internal/operator_mfa/totp.go`: library-backed TOTP generation, validation window and counter matching.
- `internal/operator_mfa/service.go`, `repository.go`: encrypted seeds, enrollment, hashed challenges/recovery codes, replay counter, local reset and transactional audit.
- `internal/auth/operator_login.go`, `step_up.go`, `service.go`: password challenge orchestration, credential issuance after MFA, and session-bound factor proof. Existing `AuthenticateOperator` must be removed from transport/CLI use or changed to fail closed; no legacy path may issue a session from password alone.
- `internal/persistence/sqlite/migrations/0027_operator_mfa.sql`, `internal/persistence/postgres/migrations/0027_operator_mfa.sql`: additive tables and session proof column.
- `internal/core/app.go`: construct one MFA service from repository DB and installation keyring; inject into REST and gRPC composition roots.
- `internal/gateway/rest/operator_mfa.go`, `sessions.go`: challenge, enrollment, confirmation, verification, recovery-code regeneration and reset-independent login responses.
- `internal/gateway/grpc/operator_mfa.go`, `platform.go`, `api/proto/nucleus/v1/database.proto`: gRPC challenge completion, MFA fields and operator step-up. Generated Go is in the same protobuf package.
- `api/openapi.yaml`, generated protobuf/OpenAPI clients, `console/src/api.ts`, `main.tsx`, `ui.tsx`: contracts and operator console state.
- `cmd/nucleus/operator.go`: interactive local reset and MFA prompt for `operator add`.
- SQLite/PostgreSQL migration, auth, REST, gRPC, browser, CLI, console and conformance tests; ADR 0020; `SECURITY.md`, operator docs, compatibility and license inventory.

## Interfaces

- Add `auth.OperatorLoginResult` with exactly one of `Credentials *Credentials` or `Challenge *OperatorLoginChallenge` set. `OperatorLoginChallenge` carries an opaque token, purpose (`verify` or `enroll`) and expiry; only bearer routes return the token, while browser routes keep it in a dedicated cookie.
- Add `auth.OperatorFactorVerifier` as the factor boundary, with TOTP verification and seed enrollment/confirmation methods that receive the auth-owned `*dbx.Tx`. Keep challenge creation, proof freshness, session issuance and audit orchestration in `internal/auth`; avoid package cycles.
- Implement auth orchestration as `BeginOperatorLogin(ctx, email, password)`, `CompleteOperatorLogin(ctx, challengeToken, response)`, enrollment completion and `StepUpOperator(ctx, principal, password, response)`. Factor verification, challenge consumption and normal session creation must share a transaction. Return recovery codes only on first enrollment/regeneration and display them once.
- Transactional factor operations accept the existing `*dbx.Tx`. Local reset belongs to the CLI composition path, requires interactive confirmation, and commits factor deletion, session revocation and audit atomically. If current service abstractions cannot guarantee these transaction boundaries, refine the interface before implementation rather than issuing credentials outside the transaction.
- Existing project-user login and `StepUp` remain unchanged. Existing password-only operator login methods must fail closed for transport callers after migration; update test helpers and CLI to complete MFA rather than preserve a bypass.
- REST operator login returns either existing credential fields or `{mfa_required, enrollment_required, challenge_token, challenge_expires_at}`; cookie mode uses `__Host-nucleus-mfa` and does not expose a token in JSON.
- Add gRPC fields at new `Credentials` field numbers for MFA challenge state, leaving existing credential field numbers unchanged, plus `CompleteOperatorLogin` for challenge proof. Pending challenges leave credential fields 1–5 empty. Preserve `OperatorStepUp` only if a new additive request field can carry the factor; otherwise add an MFA-aware RPC and make password-only operator step-up fail closed.

## Task 1: TOTP primitives and dependency

**Files:** Create `internal/operator_mfa/totp.go`, `internal/operator_mfa/totp_test.go`; modify `go.mod`, `go.sum`, and `docs/licenses/go-modules.json`.

- [x] Add tests for the RFC 6238 SHA-1 vector, six-digit input, 30-second steps, ±1 drift, invalid input, malformed seed, old-step replay rejection, matched counter and enrollment URI formatting.
- [x] Run `go test ./internal/operator_mfa -run 'TestTOTP' -count=1` and confirm the initial expected failure because the primitives were absent.
- [x] Add pinned `github.com/pquerna/otp` v1.5.0 and implement `generateTOTPSecret` and `matchTOTPTimeStep` exclusively through its TOTP APIs. Return the matched counter so the persistence layer can enforce replay protection.
- [x] Rerun the focused tests; inspect the package's bundled Apache-2.0 license. The linked-module inventory check passes and has no manifest change because this package is not yet imported by the CLI; update the inventory when Task 3 wires MFA into the binary.
- [x] Independent focused review found no concrete defect; replay atomicity and future-time bounds remain correctly assigned to persistence/service layers. Keep changes as reviewable patches without a separate commit while shared dependency files also contain the in-progress v0.9 worker additions.

## Task 2: Dual-engine factor storage and migration

**Files:** Create SQLite/PostgreSQL migration 0027, `internal/operator_mfa/repository.go`, `repository_test.go`, PostgreSQL integration tests and migration checksum tests; modify `internal/operator_mfa/service.go`.

- [x] Add migration tests for `operator_mfa_factors`, `operator_mfa_recovery_codes`, `operator_login_challenges`, and `sessions.mfa_verified_at`, including foreign keys, field bounds, unique challenge/code digests and upgrade from schema 0026.
- [x] Add repository tests for pending/active factor state, challenge expiry/attempt count/consume-once, increasing last accepted TOTP step under concurrent transactions, recovery-code consume-once on SQLite and PostgreSQL.
- [x] Add `Repository` methods with explicit operator ID and `*dbx.Tx` for factor lookup/update, challenge creation/consume, recovery-code consume/replace and session revocation. Use conditional updates and row locking on PostgreSQL; keep transactions bounded.
- [x] Implement encrypted seed storage using `secrets.Seal/Open` with scope `("nucleus.platform", operatorID, factorVersion)`. Copy and clear master-key bytes; return generic verification failures.
- [x] Run SQLite migrations, PostgreSQL 17.12 migration/service tests, and `go test -race ./internal/operator_mfa ./internal/persistence/sqlite ./internal/persistence/postgres -count=1`.
- [x] Independent review found and fixed SQLite timestamp ordering; fixed-width timestamp regression and focused diff checks pass. Audit rollback tests remain in Task 3/6 transaction work.

## Task 3: Auth service login challenge and proof lifecycle

**Files:** Create `internal/auth/operator_login.go` and tests; modify `internal/auth/service.go`, `internal/auth/step_up.go`, auth platform/session tests, and `internal/operator_mfa/service.go`.

- [x] Add failing test proving password-only login returns no credentials or session without an MFA service; add restricted challenge result test proving password success alone creates no session.
- [x] Add auth tests for disabled operators, challenge purpose binding, bounded attempts, and broader proof lifecycle. Generic invalid credentials, fail-closed missing verifier, successful/failed challenge consumption, and refresh clearing both proof timestamps are covered.
- [x] Define the factor boundary and `StepUpOperator` with `OperatorLoginResult`/`OperatorLoginChallenge` and `OperatorFactorVerifier`; project-user authentication retains its existing methods.
- [x] Refactor operator password verification so successful password alone cannot create a session. Challenge completion rechecks the password fingerprint and records success audit with the session transaction.
- [x] Implement enrollment confirmation and login verification with TOTP counter and challenge consumption in the same writer transaction before session creation. Recovery-code proof is implemented with transactional single-use consumption.
- [x] Run `go test ./internal/auth ./internal/operator_mfa -count=1`; focused race and PostgreSQL-specific coverage remain release checks.
- [x] Review auth call sites, disabled/missing factor behavior and session proof timestamps; focused race tests and targeted independent review pass. No commit was made because this shared branch contains concurrent milestone work.

## Task 4: REST and browser login/enrollment contracts

**Files:** Create `internal/gateway/rest/operator_mfa.go` and tests; modify `internal/gateway/rest/sessions.go`, `handler.go`, `internal/core/app.go`, `internal/core/browser_test.go`, `internal/core/admin_contract_test.go`, and `api/openapi.yaml`.

- [x] Add REST tests for challenge, cookie, failure and no-access cases. Bearer TOTP enrollment/login, browser cookie secrecy/CSRF and recovery-code regeneration are covered; full transport parity and some logout cases remain release checks.
- [x] Add MFA-aware `OperatorLoginResult` response handling without changing project-user login. Browser flow uses secure HttpOnly SameSite=Strict `__Host-nucleus-mfa`; challenge value is omitted from browser JSON.
- [x] Add challenge-only enrollment endpoints; bearer and browser recovery-code regeneration are implemented. Browser mutations retain CSRF/origin checks and auth endpoints use the credential limiter.
- [x] Wire the factor verifier once in `core.Start`; REST and gRPC routes map stable MFA challenge errors without exposing database or OTP details.
- [x] Update OpenAPI with `oneOf` login responses, challenge/enrollment schemas, MFA step-up schemas and errors. `TestOpenAPIResponsesMatchServedRoutes` passes, including the browser recovery-code alias.
- [x] Focused auth, operator-MFA and OpenAPI route tests pass. Challenge/session race and platform-specific runs remain.

## Task 5: gRPC and sensitive operator step-up

**Files:** Modify `api/proto/nucleus/v1/database.proto`, generated protobuf Go files, `internal/gateway/grpc/platform.go`, create `internal/gateway/grpc/operator_mfa.go`, modify `internal/gateway/grpc/server.go`, `internal/auth/step_up.go`, and gRPC/core tests.

- [x] Complete equivalent gRPC parity tests for restricted password login challenge, successful completion, replay and cross-operator factor proof. The integration test covers wrong-purpose denial, a second operator's recovery code rejected against the first operator's login challenge, confirms that code remains valid for the second operator's own login, and checks successful TOTP completion, consumed-challenge replay denial and MFA step-up. It also asserts live operator-session counts: password challenges and wrong-purpose/cross-operator/replay attempts create no session, while only successful enrollment/login proofs create sessions. Normal and race test runs pass. The challenge remains a bearer credential; no caller-identity binding is implied.
- [x] Additive protobuf challenge fields and `CompleteOperatorLogin` are present; generated Go sources and SDK clients include the new wire contract. Generator-drift verification remains.
- [x] Add `OperatorStepUpWithMFA`; password-only legacy operator step-up fails closed and project `StepUp` remains unchanged.
- [x] In `RequireRecentPassword` and transactional variants, require a current `mfa_verified_at` for operators with active MFA; recheck both timestamps, live session, password hash and current account state under the sensitive mutation transaction.
- [x] Update gRPC login interceptors and protobuf contracts; focused core tests assert the MFA challenge flow and fail-closed legacy step-up. Aggregate OpenAPI REST contract test passes.
- [x] Run focused gRPC/core MFA tests and focused race tests; the expanded login/purpose/replay scenario passes 10 normal and 3 race-detector repetitions, and wire-level conformance plus gRPC step-up integration pass. Pinned protobuf regeneration is reproducible.

## Task 6: Recovery codes, local reset and operator CLI

**Files:** Modify `internal/operator_mfa/service.go` and tests, `cmd/nucleus/operator.go`, `cmd/nucleus/main.go`, `cmd/nucleus/main_test.go`, operator help/docs and audit tests.

- [x] Add tests for ten high-entropy recovery codes, hash-only persistence, single-use consumption, and old-code invalidation after regeneration. REST contract coverage verifies password-plus-factor replacement; reset audit rollback and PostgreSQL reset coverage pass.
- [x] Add local command `nucleus operator mfa reset --config PATH --operator ID`; validate bounded exact target ID, display normalized email/ID/platform-role/status, reject auditor accounts without changing state, require an interactive `RESET MFA ID EMAIL` confirmation, acquire the installation lock before target lookup and hold it through confirmation and reset, append a metadata-only audit event and revoke sessions before clearing factor/challenge/recovery rows in one transaction. The reset transaction compares the email with the confirmed preview and requires `platform_role='operator'`; a stale target or auditor fails without changing state. SQLite regression tests cover both cases and target lookup; CLI tests cover the confirmation phrase helper, mismatch cases, and non-terminal refusal. The CLI test does not exercise a successful or rejected confirmation through a pseudo-terminal.
- [x] Add CLI non-terminal refusal and SQLite reset state/audit tests. Target validation, audit rollback, PostgreSQL reset, and forced-reenrollment tests pass.
- [x] Update `nucleus operator add` to require an enrolled operator, complete MFA login with TOTP or a recovery code, perform a fresh MFA-aware step-up, and revoke its temporary session. Factor prompts use the terminal no-echo password reader.
- [x] Run the CLI package tests on Windows and Linux; full Windows Go suite and PostgreSQL-specific validation pass.

## Task 7: Console and SDK experience

**Files:** Modify `console/src/api.ts`, `console/src/main.tsx`, `console/src/ui.tsx`, `console/src/style.css`, console tests, and generated TypeScript API types as required.

- [x] Add browser tests for password challenge, mandatory setup, provisioning URI/manual-key display without remote assets, code confirmation, one-time recovery-code acknowledgement, recovery-code login, expired-challenge UI and MFA-protected destructive-action step-up. QR rendering remains unimplemented and is outside the approved design requirements.
- [x] Implement explicit `password → challenge → enrollment or verification → ordinary session` UI states. Credentials and seeds stay out of localStorage; recovery codes clear after the one-time acknowledgement screen.
- [x] Update operator `stepUp` client flow to collect password plus TOTP or recovery code. Project-user authentication remains unchanged.
- [x] Regenerate embedded console assets with `npm run build:console`; `npm run test:console` passes, including CSP, CSRF, keyboard/accessibility and narrow-layout coverage.
- [x] Run `npm run test:console`, `npm run test:sdk`, `npm run test:sdk-consumer`, `npm run test:sdk-live`, and `npm run test:fresh`; all passed in the current worktree.

## Task 8: End-to-end acceptance, documentation and review

**Files:** Add end-to-end auth tests; create `docs/adr/0020-operator-mfa.md`; update `SECURITY.md`, OpenAPI/proto docs, operator guides, `docs/compatibility/v1.0.md`, license inventory, v1.0 plan and CI as needed.

- [x] Add fresh-install integration coverage through first enrollment, mandatory TOTP, REST/gRPC/browser login, protected admin mutation and recovery-code login. The gRPC lifecycle integration also revokes the first operator session, completes a later login using a recovery code, and rejects reuse of that consumed code without issuing another session; normal and race runs pass. Separate auth/operator-MFA integration tests cover TOTP replay denial, local reset and forced reenrollment. A single end-to-end run combining REST, browser, gRPC and privileged mutation in one app lifecycle remains open.
- [ ] Run Linux and Windows `go test ./... -count=1`, full `go test -race ./... -count=1` on Linux, `go vet ./...`, `go mod verify`, migrations on SQLite and PostgreSQL, OpenAPI/protobuf generation/compatibility, dependency advisories, Go license checks, console/SDK/fresh-install suites, and `git diff --check`. Windows and Linux full suites, Linux full race suite, vet, modules, `govulncheck` v1.10.0, compatibility unit tests (10/10), first-push compatibility, Go and npm license checks, npm audit, OpenAPI routes, migrations, console/SDK/fresh and PostgreSQL integration pass. The patched Go 1.27.5/x/net v0.64.0 dependency set passed Windows tests, Linux tests and Linux race tests; `govulncheck` reports no vulnerabilities. Console browser/MFA, all 44 SDK tests, SDK consumer, live Node/Chromium and fresh-install integration pass after the public-origin input-bound test was added. Broader transport edge cases and formal independent whole-repository/security review remain open. A repeated forced PostgreSQL invocation without `POSTGRES_TEST_DSN` correctly failed at test setup and did not run database assertions; the earlier disposable PostgreSQL 17.12 run is the passing evidence.
- [ ] Verify all API flows fail closed, logs/audit omit credentials and factors, migrations are additive/checksummed, and local reset is host-only, scoped, audited and revokes sessions. Audit redaction has a focused SQLite service test: denied and successful MFA completion use sentinel password, challenge-token, and TOTP/recovery proof values; persisted audit columns omit them and retain only metadata outcome events. The gRPC interceptor redaction test now also places sentinel bearer, password metadata, MFA challenge, and TOTP/recovery values in their actual request channels and confirms captured structured logs contain none; it passes normally and under `-race`. Full API-flow logging plus migration/reset boundary review remain open.
- [x] Document RFC 6238 parameters, rate limits, recovery behavior, key dependency, clock requirements, known TOTP phishing limits and independent review status in `SECURITY.md`, ADR 0020, operator guide and compatibility notes.
- [ ] Request formal independent whole-branch security/auth review; address all critical/high findings. A read-only targeted static review of sensitive auth/security boundaries found no confirmed exploitable issue but explicitly did not constitute a full repository audit or worker-sandbox assessment. Keep v1.0 incomplete until remaining backup, signed release, benchmark and independent-review gates also pass.
- [ ] Review the focused files and commit `feat: complete operator MFA milestone`.
