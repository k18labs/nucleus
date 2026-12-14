# Operator MFA design

**Status:** Approved by the user. TOTP with recovery codes and an audited local reset command are selected. Implementation and local acceptance coverage are present; hosted release acceptance and independent security review remain open.

## Intent

Add operator MFA for the self-hosted installation and close the v1.0 roadmap gap. Today `AuthenticateOperator` creates a live access/refresh session after password verification, and sensitive administration uses a five-minute, session-bound password proof. MFA must protect both issuance of normal operator sessions and sensitive step-up; adding a second-factor prompt only to the console would leave REST and gRPC paths weaker.

## Goals

- Require a second factor before any operator session can access platform or project APIs.
- Use interoperable TOTP through a maintained Go library. Generate and validate RFC 6238 codes; do not implement OTP cryptography.
- Encrypt pending and active TOTP seeds with the existing installation keyring and envelope-encryption implementation. Bind ciphertext to the operator and factor version.
- Reject TOTP replay by persisting the accepted time step and updating it atomically with login-challenge consumption.
- Issue high-entropy, single-use recovery codes, persist only keyed-independent cryptographic hashes, display each set once, and audit regeneration and use without logging codes.
- Require password plus TOTP or a one-time recovery code for sensitive operator step-up. Project-user step-up behavior remains unchanged.
- Preserve equivalent REST, gRPC and browser-cookie security semantics, including CSRF and generic credential errors.
- Support existing installations through additive checksummed migrations and an explicit enrollment-required login state.

## Non-goals

- WebAuthn/passkeys, OIDC, SMS/email factors, third-party MFA services, project-user MFA, or a claim that TOTP resists phishing.
- Changing the existing password hashing scheme or session/refresh lifetimes.
- Allowing password-only operator access while MFA enrollment is pending.

## Approaches

1. **TOTP and recovery codes (selected by the user):** offline and self-hosted, with broad authenticator support. It requires careful enrollment, seed encryption, replay prevention, recovery handling and throttling. TOTP is susceptible to phishing and clock drift.
2. **WebAuthn/passkeys:** stronger phishing resistance, but introduces authenticator registration, browser/platform variation, origin/RP-ID configuration and device recovery. This is a later enhancement.
3. **External OIDC/MFA provider:** delegates factor management but creates a required external dependency and does not meet the standalone profile.

## Proposed behavior

### Login and enrollment

1. Password verification creates only a short-lived, high-entropy login challenge. Store its hash, operator ID, purpose, expiry and bounded attempt count; never create or return ordinary access/refresh credentials yet. Preserve generic failures for unknown, disabled and invalid accounts.
2. An operator with an active factor submits a TOTP code or unused recovery code. Validate challenge state, expiry, account status and credential in one transaction. TOTP validation allows the current 30-second step and one adjacent step in either direction, but accepts only a counter newer than the persisted last-accepted counter. Consume a matching recovery code in the same transaction. Then consume the challenge and create the ordinary session.
3. An operator without a factor receives an enrollment-required challenge. It authorizes only factor enrollment, challenge completion, and logout. The enrollment route creates an encrypted pending seed and returns the provisioning URI once. Confirmation requires a valid TOTP code; it activates the factor, stores recovery-code hashes, consumes the challenge and issues the first session. No project/platform API is available before confirmation.
4. Add a separate secure, HttpOnly, SameSite=Strict browser challenge cookie. Browser login and enrollment mutations retain exact-origin and CSRF checks. Bearer clients receive a challenge token only for the restricted challenge routes. Do not put challenge tokens in URLs or logs.
5. Keep the REST login path and return a documented `oneOf` response: ordinary credentials on successful second-factor completion, or an MFA/enrollment challenge response with no access token, refresh token or session ID. Add completion methods without weakening existing routes. For gRPC, add challenge state fields to `Credentials` at new protobuf field numbers and add an operator challenge-completion RPC. When a challenge is pending, the fields 1–5 remain empty and the additive challenge fields are populated. Older clients ignore the new fields and fail closed because they receive no access token; no old method may mint password-only operator credentials. Update the OpenAPI/protobuf compatibility policy and clients before v1.0.

### TOTP and recovery data

- Use six-digit TOTP, a 30-second period, and SHA-1 HMAC parameters for compatibility with common authenticator applications, through the maintained OTP package. Keep validation window and algorithm fixed in this first version.
- Store TOTP seed material only as envelope-encrypted bytes using `internal/secrets.Seal/Open` and the protected installation keyring. The AAD scope uses a fixed platform namespace, immutable operator ID and factor version. Never include a TOTP seed in audit data, telemetry, errors or routine API responses after initial enrollment.
- Generate ten recovery codes from the operating system CSPRNG. Show plaintext once; store only SHA-256 digests of sufficiently random codes. Consume by constant-time digest comparison and a conditional transaction update. Regeneration requires recent password plus TOTP or a recovery code, atomically invalidates the old set, and returns the new set once.
- Require wall-clock UTC and reject invalid or too-far-future challenge times. Record and test clock-window behavior. The operator installation must have a functioning system clock.

### Step-up and recovery

- Operator step-up verifies the password and TOTP/recovery code, then writes password and MFA proof timestamps to the same live session. Sensitive mutations must recheck both proofs, account state, session identity and current permission under their existing writer transaction. Session refresh/re-authentication does not transfer either proof.
- A local `nucleus operator mfa reset` recovery command is proposed for loss of all factors. It must select one exact operator, require interactive confirmation, write a platform audit event, revoke that operator's sessions, remove active/pending factor and recovery-code records, and force enrollment on the next password login. It must not print secrets or provide a hidden network endpoint. This host-level recovery path relies on the trusted-host boundary in `design.md`.
- Enrollment, successful/failed challenge, recovery-code use/regeneration, step-up and local reset receive metadata-only audit events. Rate limits apply per source address and per challenge; lockout must not disable the operator account permanently.

## Persistence and migrations

Use additive migrations on both engines:

- `operator_mfa_factors`: one row per operator, encrypted-envelope fields, pending/active state, created/confirmed timestamps and last accepted TOTP counter. Composite identity is the operator ID; delete factor data when its operator is deleted.
- `operator_mfa_recovery_codes`: operator ID, code digest, creation/consumption timestamps; unique digest and cascading operator FK.
- `operator_login_challenges`: challenge digest, operator ID, purpose (`verify` or `enroll`), expiry, bounded attempts, consumption timestamp and creation timestamp. Index expiry and operator; store no raw challenge token.
- `sessions.mfa_verified_at`: factor proof timestamp bound to the session. Null for project-user sessions and cleared with password proof on refresh/re-authentication.

Use BLOB/bytea and UTC timestamp types consistent with each engine. Enforce bounded ciphertext/code fields and foreign keys. Migration tests cover SQLite and PostgreSQL, fresh installs, upgrades from current schema, rollback on DDL failure where supported, and checksums.

## API and console changes

- REST/OpenAPI: document password challenge response, operator challenge verify/enrollment/confirm/recovery-code regeneration, step-up's required factor field, stable errors and redaction behavior.
- gRPC/protobuf: add equivalent challenge state and operator MFA methods; do not return ordinary credentials until verification. Preserve shared auth service semantics.
- Browser console: add authenticator enrollment and challenge screens, one-time recovery-code display with explicit acknowledgement, and safe states for pending enrollment, invalid/expired challenge and depleted recovery codes. Existing CSRF and same-session protections remain active.
- Update TypeScript SDK only where it handles operator login or step-up; do not expose operator recovery or secrets functionality to project-user clients.

## Security and validation requirements

- Tests cover RFC test vectors through the dependency, code drift window, invalid/malformed codes, replay and concurrent replay, challenge expiry/attempt limits/one-time consumption, disabled operator, encrypted seed AAD tampering/key rotation, recovery-code one-time use, audit rollback, transaction races, refresh proof clearing, session/project isolation, browser CSRF/cookies, and REST/gRPC parity.
- Negative transport tests prove a password-only operator challenge cannot call any protected route or obtain an ordinary credential. Add no bypass to enrollment or reset beyond the documented local host command.
- Run SQLite and PostgreSQL migration/service tests, full Go test/race/vet, OpenAPI/protobuf generation and compatibility checks, SDK/console browser tests, and fresh-install enrollment.
- Update `SECURITY.md`, operator docs, compatibility report, ADR, license inventory and the v1.0 operations plan. Keep v1.0 and production-readiness status open until independent auth review and all other gates pass.

## Builder decisions

- The TOTP algorithm parameters and recovery-code design above are proposed defaults. Confirm interoperability tests against the selected maintained library before release.
- Challenge, factor and recovery-code maximum lifetimes/counts should be explicit constants, bounded, documented, and tested. Builder may choose conservative values without changing the contract.
- Local MFA reset will have no remote analogue. Implement only if the CLI can securely identify the target and reliably append an audit event; otherwise leave recovery as an explicit incomplete capability and do not claim full operator MFA readiness.

## Builder-check disposition

- The builder flagged login-contract compatibility. The proposed additive REST challenge response and gRPC challenge fields/completion RPC now specify the transition; old clients receive no access token and fail closed. Keep the existing password-only route from minting sessions.
- The builder flagged loss of every factor. The user selected an audited local reset command that revokes sessions and forces enrollment again.

## Implementation evidence

- The local reset command holds the installation lock across migration checks, target inspection, confirmation, and the atomic reset. It displays the normalized email, ID, platform role, and account status; only platform operators are eligible. The transactional role and email rechecks prevent an account changed after preview from being reset. SQLite and PostgreSQL tests verify auditor rejection leaves live sessions and factors unchanged, and successful reset revokes sessions, removes MFA material and writes one audit event.
- Linux PTY coverage runs the real CLI: an incorrect confirmation preserves the factor/session state, while the exact confirmation clears factors and records the audit event. The focused race test passes under Go 1.27.5 Linux.
- REST and gRPC integration tests verify enrollment challenges have no ordinary session credentials and cannot access operator identity or regenerate recovery codes. The browser test verifies the challenge stays out of JSON, uses a protected HttpOnly cookie, cannot access operator identity, creates no session, and requires CSRF on enrollment mutation. The focused transport tests pass under Go 1.27.5 Linux with the race detector.
- Full local Windows/Linux Go suites and Linux race validation, generation and SDK/browser/fresh-install checks are recorded in the v1.0 operations plan. The design's independent authentication/security review, hosted release evidence, provider recovery/cutover, delegated worker enforcement and reference-host measurements are still required; local tests do not close them.

## Approval requested

Approve this design before implementation. The selected scope includes mandatory TOTP enrollment, login challenges, recovery codes, factor-protected step-up, REST/gRPC/browser parity, and an interactive local reset command with audit and session revocation. WebAuthn and external identity providers remain later work.
