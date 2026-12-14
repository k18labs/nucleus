# Security policy

## Supported versions

Nucleus is under development and has no supported stable release yet. Security reports are welcome for development snapshots. Include the full commit SHA so maintainers can identify the affected code.

## Privately report a vulnerability

Use the private **Report a vulnerability** flow on the repository's
**Security → Advisories** page. This creates a private GitHub security advisory
visible to the maintainers. Do not open a public issue or discussion for an
unfixed vulnerability, and do not include credentials, enrollment tokens, or
private user data in a report.

Please include:

- the affected revision or version and operating system;
- the configuration or deployment profile involved, with secrets removed;
- reproduction steps or a minimal proof of concept;
- the security impact you observed; and
- any suggested remediation or disclosure constraints.

Maintainers will coordinate validation, remediation, and disclosure in the
private advisory. Please allow time for investigation before public disclosure.

## Current security boundary

The current development snapshot enforces the following standalone boundaries.

| Entry point | Required authority |
| --- | --- |
| HTTP GET liveness and readiness | Public probes |
| REST/gRPC Login | Verified active user and password for the selected project |
| REST/gRPC Refresh | Valid unexpired refresh token for its original project and an active principal |
| Project bearer logout | The user owns the live access session in its original project, including after loss of their last role |
| Project browser logout | A valid Origin and session-bound CSRF proof with the project refresh family |
| Current project identity | Live access session and current membership in the selected project |
| Platform administration | Active operator session with current password and TOTP/recovery proof, plus explicit platform permission |
| Project administration | Live membership and the action permission for the selected project |
| Project discovery | Active identity and explicit memberships |
| All collection and record methods | Live access session, membership, explicit action permission and applicable policy allow |
| Bucket and object methods | Live project scope, concrete bucket policy, quota and bounded storage service; cross-project IDs do not grant access |
| Signed object GET | Short-lived project/bucket/object/actor-bound HMAC capability; no other credential accepted; current object policy is checked again |
| Queue claim and recovery | Internal worker-only capability, project-scoped repository constraints, bounded worker pool, unique lease token and token-fenced state transitions |

Each scoped call rechecks the session, user status, membership and role permissions.
Data operations load the current policy set. Deny overrides allow. Invalid
persisted rules deny the action and a policy store outage fails the request.
Updates authorize both the stored record and the proposed record. List handlers
apply authorization before returning rows and pagination omits totals. API errors
use a request ID and bounded public messages. Dispatched gRPC calls log the
operation, outcome and duration. Login and Refresh log a project ID only on
successful credential issuance.

Local object storage uses opaque server-generated IDs, a private staging directory,
bounded streaming, size/digest checks and no-overwrite publication. A user's
display key is metadata only; supplied MIME is ignored and downloads use a fixed
binary content type, attachment disposition and `nosniff`. Upload reservations
and committed bytes count against per-object, bucket and project limits. The
local storage root is locked to one process, and startup recovery runs before
listeners accept requests. Metadata/audit failures fail closed. Signed download
URLs are bearer capabilities valid for at most five minutes and are invalidated
by a process restart. Treat the full URL as a credential. The local adapter has
Windows and Linux coverage, but Windows power-loss durability is not verified.

Login and refresh each admit five attempts per TCP peer IP per fixed minute,
with up to 4,096 tracked peers per operation. REST and gRPC share each budget.
Factor completion, enrollment, step-up, and recovery-code operations use a
separate five-attempt factor budget; invitation completion uses the login
budget. Each guard runs before credential processing or audit writes. After the
limit, clients can retry in the next window. Admitted refreshes rotate credentials and
replay revokes the session family. Only the actual peer address sets the budget. Deploying a proxy can put multiple clients in a single budget.
Cleartext requires loopback. Both external listeners require a valid certificate
and key and an HTTPS public URL. The default request limit is 1 MiB and dispatched
handlers have a 30-second deadline.

The host operator, host OS and local filesystem are trusted. Standalone SQLite
permits one active server per database; one local storage root also permits one
server process. Collection and storage mutations commit their scoped audit event
with metadata or roll both back. Audit rows have append-only application and SQL
controls, subject to host administrator access. Registration stays disabled
until a verification delivery adapter exists. Operator MFA implementation is
mandatory for operators: REST, browser and gRPC login use a restricted TOTP
challenge, and factor proof is required for sensitive operator step-up.
Enrollment returns ten one-time recovery codes; the console requires explicit
acknowledgement before opening the session UI. Recovery-code login and atomic
replacement after password plus factor proof are implemented. The local
`operator add` command requires completed operator MFA login and a fresh
MFA-aware step-up; factor prompts do not echo. A host-local reset command
requires an interactive terminal and exact target confirmation, holds the
installation lock, atomically revokes sessions, clears factor/challenge/recovery
state, and appends a metadata-only audit event. Rate limits remain five
factor-related attempts per TCP peer IP per fixed minute across REST and gRPC;
proxy deployments may share a peer budget. MFA implementation and focused
cross-engine/reset tests are present. Full release validation, protobuf
generation checks, dependency advisory review and independent whole-branch
authentication/security review remain open. Do not treat this branch as
production-ready. Production backup/restore, audit retention and
independent production security assessment remain outstanding. The console's upload cap is fixed at 64 MiB even when the
operator configures a larger server limit. Recovery currently scans all
non-completed upload rows at startup, so startup work grows with their history.
The local object adapter has not been assessed for physical power-loss behavior
on Windows.

Realtime record-change events are available over `GET /v1/realtime` after an
authenticated ticket request. Tickets are single-use, expire within 60 seconds,
are held in process memory, and must be requested again after a server restart.
Browser handshakes require the exact configured public `Origin`; the socket
rejects credentials in URL parameters, cookies and Authorization headers.
Messages contain minimal record identifiers and versions, not record bodies.
The server rechecks session, project membership and current record policy and
uses bounded connections, subscriptions, frames and queues. Delivery is at
least once, ordered only within a project, and limited by outbox retention;
clients must deduplicate event IDs and fetch a REST snapshot after a resync
marker. Custom channels are not exposed. These controls do not replace TLS,
operator controls, backups or independent security review. v0.8 adds internal
SQLite/PostgreSQL durable queue storage and bounded workers, but the stock
build registers no supported handler and exposes no public queue or schedule
route. Queue payloads may contain sensitive application data; protect database
access and backups, and never log payloads or raw handler errors. Delivery is
at least once. Lease fencing prevents stale database transitions but cannot
prevent a repeated external side effect; handlers must be idempotent. Cancellation
is cooperative. Interval schedules are UTC-based and skip occurrences already
due at a cold-start cutoff. PostgreSQL workers reserve one pool connection for
scheduler coordination and need at least one additional connection for job
operations. The PostgreSQL server's per-schema lifecycle lock remains unchanged;
multi-replica HTTP serving is not supported. See the
[v0.8 queue compatibility guide](docs/compatibility/v0.8.md),
[queue operator decision](docs/adr/0015-v0.8-durable-queues.md),
[v0.6 compatibility guide](docs/compatibility/v0.6.md),
[realtime protocol](docs/api/realtime.md), [v0.5 compatibility guide](docs/compatibility/v0.5.md)
and [measured performance results](docs/performance/v0.6-realtime.md).

The development v0.9 secrets slice adds project-scoped write-only secret
version creation and metadata listing. Secret values are encrypted with
AES-GCM envelope encryption and the installation key is stored at
`security.key_file`; protect and back it up separately from the database.
There is no administrative plaintext retrieval endpoint. The offline
`nucleus secrets rotate` command rewraps keys in resumable batches; stop every
nucleus server first and retain protected key backups. Function metadata and
bounded, immutable artifact revision management are available over REST and
gRPC. They require `function.manage` and recent password verification. Artifact
bytes remain in the database under explicit per-project bounds; list responses
expose only digests and manifests. The server checks the Wasm header but does
not fully decode, compile or instantiate untrusted modules. The restricted
Linux worker compiles Core v1 modules with pinned wazero and rejects imported
functions and memories before instantiation; this worker-side validation is
not exposed as a metadata acceptance or public invocation guarantee. Function invocation,
`function.invoke`, secret grants and worker access to plaintext secrets remain
unavailable; isolated execution has not passed its required security review.
The internal Linux worker prototype now applies Landlock/seccomp, verifies a
sandbox handshake, closes inherited descriptors through a close-range exec
trampoline, and limits each process to four worker subprocesses. These controls
have been exercised on Linux amd64 in the available WSL2 kernel, but native
arm64, malicious module, hard process-memory, and independent-review gates are
still open. No invocation route is enabled, and the prototype does not change
the function capability boundary described above.
The routes and exact development limits are recorded in the
[v0.9 compatibility guide](docs/compatibility/v0.9.md), [ADR 0016](docs/adr/0016-v0.9-secrets-and-function-isolation.md), and [ADR 0017](docs/adr/0017-v0.9-function-metadata.md).
Follow the [secret key management guide](docs/operator/secret-key-management.md)
for protected backups and offline rotation recovery.

The fresh-install test uses ephemeral local passwords and real terminal enrollment. CI uses read-only repository permissions and checks runtime module license digests against the tracked inventory. Independent security assessment, restore drills and signed releases are pending.

See the [scope and persistence decisions](docs/adr/0005-standalone-database-api.md)
and [transport conformance tests](tests/conformance/README.md).


### Browser sessions and administrative writes

Configure `server.public_url` as the exact origin used to open the console. The
REST API issues host-only, Secure, HttpOnly, SameSite=Strict cookies. All cookie
mutations require this browser-serialized Origin and the `X-Nucleus-CSRF` header. Obtain the initial
token from `GET /v1/auth/browser/csrf` on the same origin. After login, the header
token binds to both opaque session credentials and changes on refresh. Cookies
expire together so a client can refresh an expired access credential. The server
enforces access expiry on every protected request. Bearer and cookie credentials
cannot be combined.

Sensitive user administrative writes require password verification on the
current live access credential within five minutes. Operator writes require
both that password proof and TOTP or an unused recovery code within five
minutes. Each administrative mutation rechecks the session, applicable proof
timestamps and current permission after taking the writer lock. Refresh clears
both proof timestamps. A client receiving `STEP_UP_REQUIRED` can prompt for the
required proof and submit it to the matching step-up route. Verify the intended
mutation before resubmitting it.
The console serves embedded same-origin assets with a restrictive CSP, no-referrer and nosniff. Its optional X-Nucleus-Session header binds protected requests to the session open in that tab. If the browser holds a revoked session, a fresh sign-in still requires its matching CSRF token and exact Origin. No credential persists in JavaScript storage.

The only response containing an invitation credential is the authorized invite
response. Its link keeps the one-time token in the URL fragment. Submit that
token and the user's chosen password in the completion request body. Protect
these links and redact authorization, cookies, CSRF headers, password metadata
and bodies in upstream proxy logging.
