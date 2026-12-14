# nucleus --- Technical Design Specification

**K18Labs \| Version 1.0 design and acceptance baseline \| Apache-2.0**

Status: implementation is in progress against this design. SQLite/PostgreSQL, REST/gRPC/WebSocket and the eight service families are selected requirements; implementation and acceptance evidence are tracked in `docs/compatibility/roadmap-acceptance.md`. Engineering defaults remain subject to review. The repository is not security-certified or production-release accepted; the phase 0.9 and 1.0 gates remain open where that register says so.

## 1. Mission and scope

nucleus is a self-hosted backend infrastructure platform for web, mobile and service developers. It provides authentication, structured data, object storage, realtime events, isolated functions, durable queues, secrets and an administration console. The initial distribution is a modular Go monolith with an embedded console and no required external services in standalone mode. PostgreSQL and S3-compatible storage enable larger installations. nucleus is independent of atomik and all other K18Labs projects.

Non-goals: arbitrary public SQL execution, a custom database engine, custom cryptography, unrestricted native plugins, a Kubernetes replacement, automatic multi-region consistency, and claims of compliance without independent assessment. Do not advertise unimplemented capabilities.

## 2. Architecture and boundaries

``` mermaid
flowchart TD
  C[Clients and SDKs] --> G[REST / gRPC / WebSocket adapters]
  A[Administration console] --> G
  G --> I[Identity and request context]
  I --> P[Authorization and quotas]
  P --> S[Service layer]
  S --> D[Database adapters]
  S --> O[Object storage adapters]
  S --> Q[Durable jobs and outbox]
  Q --> W[Isolated function workers]
  Q --> R[Realtime dispatcher]
  S --> U[Audit and telemetry]
```

Adapters decode and validate requests, authenticate credentials and translate errors. Services own business invariants and transactions. Repositories own persistence and accept explicit project scope; they are not exposed directly to transports. All protocols use the same service and policy implementation. Background workers use scoped service identities. Never accept client-supplied identity or project membership as authoritative.

Use Go modules, standard `net/http`, `context`, `slog`, gRPC-Go and generated protobuf types. Evaluate a pure-Go SQLite driver, pgx for PostgreSQL, a maintained WebSocket implementation and wazero for WASM. Pin reviewed dependencies; avoid writing protocol implementations from scratch. Select a supported Go release at implementation time.

### Process model

`nucleus` provides init, serve, migrate, backup, restore, doctor and version commands. `nucleusd` is an optional server-only entrypoint sharing the same core. Start configuration, database, migrations, key provider, service registry, workers, then listeners. On shutdown stop accepting requests, drain bounded work, release leases and close stores. Readiness requires schema compatibility and mandatory services; liveness only indicates process health.

## 3. Deployment profiles

  -------------------------------------------------------------------------------------------------------
  Profile           Database                 Objects            Execution
  ----------------- ------------------------ ------------------ -----------------------------------------
  Standalone        SQLite WAL, local disk   Local filesystem   Embedded queue; isolated worker process

  Production        PostgreSQL               S3-compatible      Shared durable queue; separate workers
  -------------------------------------------------------------------------------------------------------

SQLite supports one active server per database on a local filesystem. Do not use shared network filesystems or pretend SQLite provides distributed failover. PostgreSQL replicas of nucleus share state; migrations run once under an exclusive migration lock. Use an outbox and durable cursor polling for cross-instance event delivery. Notifications may accelerate delivery but are not durable state.

Example configuration (proposed):

``` toml
[server]
listen = "127.0.0.1:8080"
grpc_listen = "127.0.0.1:9090"
public_url = "http://localhost:8080"
[database]
driver = "sqlite"
path = "./data/nucleus.db"
[storage]
driver = "local"
path = "./data/objects"
[functions]
enabled = false
[security]
key_file = "./keys/master.key"
[limits]
request_bytes = 1048576
```

Production requires HTTPS, explicit trusted proxy configuration, secure key injection, database TLS where applicable, persistent volumes and backup policy. Bind administrative listeners privately where possible. Secrets are not stored in TOML. Reject invalid or unknown configuration fields. No default admin password; bootstrap uses a local command or expiring single-use enrollment credential.

## 4. Identity and tenancy model

An installation contains projects; each project contains users, memberships, collections, buckets, functions, queues and secrets. A platform operator can administer the installation; project administrators have only project-scoped authority. Application users are project-local identities. Platform administrators are trusted operators, not a boundary against a malicious host administrator. Use separate installations for mutually distrustful operators or stronger regulatory isolation.

Project IDs are immutable random identifiers. Every tenant-owned record carries project_id. Composite foreign keys include project_id to prevent cross-project references. All repository operations require a scope object constructed by authenticated middleware. Never infer authorization from possession of an object ID. Project deletion is asynchronous, audited, requires confirmation and has documented retention behavior.

## 5. Logical database schema

Use portable logical types: UUID represented by canonical text in SQLite and UUID in PostgreSQL; UTC timestamps mapped to appropriate engine types; JSON validated by application and mapped to JSONB in PostgreSQL; binary data stored as BLOB/bytea. IDs are server-generated. All project-owned tables use `(project_id,id)` primary or unique keys and matching composite foreign keys. The following is the logical contract, not executable DDL.

  --------------------------------------------------------------------------------------------------------------------------------------------------------------------
  Table                               Key fields and constraints
  ----------------------------------- --------------------------------------------------------------------------------------------------------------------------------
  projects                            id PK, slug UNIQUE, name, status, created_at

  operators                           id PK, normalized_email UNIQUE, password_hash, status

  users                               project_id, id, email_normalized UNIQUE within project, password_hash nullable, verified_at, status

  identities                          project_id, id, user_id, provider, subject; UNIQUE(project_id,provider,subject)

  memberships                         project_id, principal_id, principal_type, role_id; unique membership

  roles                               project_id, id, name, permissions_json, version

  sessions                            project_id, id, user_id, refresh_hash UNIQUE, family_id, expires_at, revoked_at

  credentials                         project_id, id, user_id, credential_id, public_key, sign_count, metadata

  challenges                          project_id, id, purpose, token_hash, expires_at, consumed_at

  api_keys                            project_id, id, prefix, secret_hash, scopes, expires_at, revoked_at

  collections                         project_id, id, name, schema_json, schema_version, UNIQUE(project_id,name)

  records                             project_id, collection_id, id, data_json, version, created_at, updated_at

  policies                            project_id, id, resource_type, resource_id, action, expression_json, version

  buckets                             project_id, id, name, quota_bytes, policy_version

  objects                             project_id, bucket_id, id, object_key, blob_id, size, digest, content_type, status, version

  uploads                             project_id, id, bucket_id, expected_size, expires_at, state

  functions                           project_id, id, name, active_revision_id, limits_json

  function_revisions                  project_id, id, function_id, artifact_digest, manifest_json, created_at

  queues                              project_id, id, name, retry_policy_json, concurrency_limit

  jobs                                project_id, id, queue_id, payload_json, state, available_at, lease_until, lease_token, attempts, max_attempts, idempotency_key

  job_attempts                        project_id, id, job_id, attempt, started_at, ended_at, outcome

  secrets                             project_id, id, name, active_version, UNIQUE(project_id,name)

  secret_versions                     project_id, secret_id, version, ciphertext, nonce, key_id, created_at

  outbox                              project_id, sequence, event_id, type, resource_id, payload_json, created_at

  audit_events                        project_id nullable for platform events, id, actor_id, action, target, outcome, request_id, created_at

  idempotency                         project_id, principal_id, operation, key, request_hash, result_ref, expires_at

  schema_migrations                   version PK, checksum, applied_at
  --------------------------------------------------------------------------------------------------------------------------------------------------------------------

Index project-scoped record lookups, job state/available_at, outbox sequence and audit time. Define collection-specific indexes through reviewed schema metadata, not arbitrary user SQL. MVP uses JSON-backed records with typed validation and an explicit supported filter grammar. Engine-specific indexing is optional; portability does not imply identical query plans. Use bounded transactions, parameterized SQL, optimistic versions and explicit unique constraints. Test foreign keys on both engines; enable SQLite foreign_keys on every connection. Avoid long write transactions and set bounded busy timeouts.

Migrations are ordered, checksummed and tested on both engines. Destructive changes require backup and explicit approval. Do not promise automatic rollback for irreversible migrations. Export/import is a separate versioned logical format, not a raw SQLite-to-PostgreSQL file conversion.

## 6. API contract

REST base `/v1`; gRPC package `nucleus.v1`; WebSocket endpoint `/v1/realtime`. All project resource paths contain `/projects/{project_id}`. Public authentication endpoints still resolve project explicitly. HTTPS required outside local development. REST JSON uses snake_case, UTC RFC3339 timestamps, opaque IDs and cursor pagination. gRPC uses protobuf timestamps and explicit optional fields. Maintain OpenAPI 3.1 and protobuf definitions in source control.

  ---------------------------------------------------------------------------------------------------
  REST route (relative to project)        Method                  Operation
  --------------------------------------- ----------------------- -----------------------------------
  /auth/register                          POST                    Register if enabled

  /auth/login                             POST                    Create session

  /auth/refresh                           POST                    Rotate refresh credential

  /auth/logout                            POST                    Revoke session

  /auth/me                                GET                     Current identity

  /collections                            GET/POST                List/create schema (admin create)

  /collections/{id}/records               GET/POST                List/create authorized records

  /collections/{id}/records/{record_id}   GET/PATCH/DELETE        Read/update/delete record

  /buckets                                GET/POST                List/create buckets

  /buckets/{id}/uploads                   POST                    Initialize bounded upload

  /buckets/{id}/objects/{object_id}       GET/DELETE              Authorized download/delete

  /functions/{id}/invoke                  POST                    Invoke authorized revision

  /queues/{id}/jobs                       POST                    Enqueue job

  /jobs/{id}                              GET                     Inspect authorized job

  /secrets                                GET/POST                List metadata/create secret

  /secrets/{id}/versions                  POST                    Rotate secret

  /audit                                  GET                     Authorized audit query
  ---------------------------------------------------------------------------------------------------

Platform endpoints include `/v1/projects`, `/health/live`, `/health/ready` and protected `/metrics`. Admin mutations require explicit permissions. Separate public and administrative route groups.

Example create record request:

``` json
{"data":{"title":"Hello nucleus","published":true}}
```

Response: HTTP 201, `{"id":"<id>","version":1,"data":{"title":"Hello nucleus","published":true}}`. PATCH requires `If-Match` or explicit expected version; conflicts return 409/412. List responses contain `items` and `next_cursor`; default limit 50, maximum 200. Filters are typed ASTs with allowed operators and field names, bounded nesting and query cost. No arbitrary SQL or regex by default. Cursor tokens are opaque, authenticated, scoped to query and project, and expire.

Errors use stable machine codes, safe message, request_id and optional field violations. Map invalid input to 400/INVALID_ARGUMENT, missing authentication to 401/UNAUTHENTICATED, denied access to 403/PERMISSION_DENIED (or consistent 404 for concealed resources), conflicts to 409/ABORTED, quotas to 429/RESOURCE_EXHAUSTED, unavailable dependencies to 503/UNAVAILABLE. Never return SQL errors, secrets or stack traces. Idempotency keys are scoped to principal, project and operation; same key with different body returns conflict. Persist mutation result and key atomically when supported.

### gRPC service contracts

Define AuthService (Register, Login, Refresh, Logout, GetMe), DatabaseService (ListCollections, CreateCollection, ListRecords, GetRecord, CreateRecord, UpdateRecord, DeleteRecord), StorageService (CreateUpload, CompleteUpload, GetObject, DeleteObject), FunctionService (Invoke, GetInvocation), QueueService (Enqueue, GetJob, CancelJob), SecretService (ListMetadata, Create, Rotate), AdminService (ListProjects, ManageMembership, ListAuditEvents). Each request includes project_id where applicable; credentials are transport metadata. Streaming uploads have total byte limits and deadlines. Browser SDK uses REST; gRPC-Web is not required initially. Apply interceptors for identity, policy context, deadlines, request size and telemetry. Disable public reflection in production unless explicitly authorized.

### WebSocket contract

Authenticate through a short-lived single-use connection ticket obtained over HTTPS; avoid long-lived credentials in URLs. Validate browser Origin. Messages: `subscribe`, `unsubscribe`, `ping`, `ack`, `event`, `error`, `resync_required`. Envelope includes type, request_id, subscription_id, sequence and payload where applicable. Subscription request identifies collection/channel and optional bounded filter. Server authorizes subscription and each delivery using current policy. Revoke on identity or policy changes. Durable outbox provides at-least-once delivery within retention, not exactly-once. Clients deduplicate event_id and resume from authorized cursor; expired cursor requires fresh snapshot. Bound buffers, connections and subscriptions; disconnect slow consumers with resync instruction. Never broadcast raw database rows across tenants.

## 7. Authentication

Use maintained Argon2id implementation with random per-password salts and encoded parameters; benchmark parameters on deployment hardware and rate-limit expensive verification. Rehash on successful login when policy changes. Support email verification and password reset via random single-use hashed tokens with expiration. Return generic responses for account recovery to reduce enumeration. Require TLS for credentials. Never log passwords, reset tokens or session tokens.

Use opaque high-entropy access and refresh credentials stored as hashes, with proposed 15-minute access and 30-day refresh lifetime. Rotate refresh tokens transactionally; detect reuse and revoke token family. Revoke on password reset, disabled account or administrator action. Browser console uses Secure HttpOnly SameSite cookies with CSRF protection on mutations; SDK bearer credentials are held securely by clients. Do not persist long-lived tokens in browser localStorage by default.

Later releases may support OIDC authorization code + PKCE, verified issuer/audience/state/nonce, explicit account linking and WebAuthn using maintained libraries. Require step-up authentication for sensitive operator operations. Operator MFA is a v1.0 release requirement; this repository implements TOTP with one-use recovery codes and an audited local reset, while passkeys remain unimplemented. The operator MFA implementation is present, but independent authentication-flow and MFA review remains a production release gate.

## 8. Authorization and policy

Deny by default. Evaluate principal, project, action, resource and validated attributes. Platform roles: operator and read-only auditor. Project roles: owner, administrator, developer, auditor, application user, service identity. Roles are explicit permission bundles, not implicit access to all projects. API keys are random, scoped, expiring and revocable; store only hash and display prefix. Never expose privileged service keys to browser SDKs.

Record policies use a restricted typed expression AST (boolean, equality, membership, comparisons on approved fields and identity attributes). No arbitrary code, network calls or SQL. Example: allow record.read when record.owner_id equals principal.user_id. Create checks proposed record; update checks existing and proposed record; delete checks existing record. Apply authorized filtering before pagination and counts. Compile only supported expressions to parameterized queries; reject unsupported policies rather than falling back to unsafe filtering. Deny overrides allow; absent allow denies. Field-level read/write masks are applied before serialization and mutation. Version policies and invalidate caches on change. Audit administrative changes and sensitive access without storing secret values.

## 9. Database service

Collections define fields, types, required/nullable flags, defaults, constraints and indexes. Supported types initially: string, integer, decimal with explicit precision, boolean, timestamp, UUID, JSON and project-scoped reference. Validate unknown fields and sizes. Server-managed fields cannot be overwritten. Use schema version checks and optimistic record versions. Batch operations are bounded and transactional within one project. Support explicit migration preview and export. PostgreSQL row-level security may add defense in depth after review; it is not a substitute for common service authorization.

## 10. Storage service

Expose buckets and opaque object IDs; never use user filenames as filesystem paths. Local adapter uses controlled directories, atomic staging/rename, restrictive permissions and safe file opening; reject symlink traversal. S3 adapter uses project-scoped prefixes and narrowly scoped credentials. Upload flow: authorize, reserve quota, stream bounded bytes, verify size/digest, commit metadata, then expose object. Reconcile abandoned staging objects after crashes. Download checks policy; signed URLs are short-lived and scoped to operation/object. Private by default. Serve untrusted content from separate origin or as attachment with nosniff; do not trust supplied MIME type. Enforce per-object and project quotas, concurrent upload limits and lifecycle cleanup. Malware scanning is optional and does not establish safety. Backups include object manifests and consistency checks.

## 11. Realtime service

Write outbox events in the same transaction as record mutations. Dispatcher reads ordered per-project sequences and applies current authorization before delivery. Events contain minimal metadata by default; fetch full records through authorized API. PostgreSQL notification can wake pollers, not replace outbox. Retention is configurable; use bounded replay and cursor expiration. Track lag, dropped connections and queue depth. No global ordering guarantee across projects. Publish custom channels only with explicit publish/subscribe policies.

## 12. Functions service

Start with reviewed WASM modules in separate restricted workers using wazero or equivalent. No arbitrary Go plugins or native executable upload in MVP. Default no filesystem, network, environment or host credentials. Expose a small versioned host capability API for authorized data operations and explicitly granted secret access. Validate module format and size, content digest and manifest. Enforce memory, execution deadline, concurrency, output and host-call budgets; isolate workers at OS level for defense in depth. Terminate over-budget workers. Treat uploaded modules as untrusted. Do not claim WASM alone provides complete isolation. Disable functions until isolation tests pass. Function revisions are immutable, activation atomic at metadata level, and rollback changes active revision. Synchronous invocation has bounded timeout; asynchronous invocation uses queues. Record invocation outcome and redacted logs. Network-enabled functions and native containers require separate future threat review.

## 13. Queues and scheduling

Durable job states: pending, leased, succeeded, failed, dead_letter, cancelled. Enqueue transaction persists payload and idempotency key. Workers claim jobs with bounded leases and unique fencing tokens; completion requires current token. PostgreSQL uses transactional row locking; SQLite serializes short claim transactions. Expired leases permit retry. Delivery is at-least-once; handlers must be idempotent. Use exponential backoff with jitter, maximum attempts and dead-letter inspection. Cancellation is cooperative and does not undo external side effects. Scheduled jobs store UTC next_run and schedule definition; define missed-run policy and unique occurrence ID. Apply per-project concurrency and fair scheduling. Do not promise exactly-once external effects.

## 14. Secrets service

Use authenticated encryption from standard reviewed libraries (AES-GCM with unique nonces under each key). Envelope encryption with versioned key IDs; master key lives outside database in protected file or external key manager. Bind ciphertext to project, secret ID and version using associated data. Never return plaintext through administrative list APIs; authorized worker receives only specifically granted secrets for invocation lifetime. Audit metadata and access, redact logs, and document memory exposure limits in Go. Rotate by creating new versions and rewrapping keys with resumable migration. Back up keys separately with access controls; loss of master key means encrypted data cannot be recovered. No custom cryptographic primitives.

## 15. Administration console

React + TypeScript static build embedded with Go embed. Neutral dark/light K18Labs design, yellow accent #EAB308, keyboard-accessible navigation, responsive layouts, WCAG 2.2 AA target. Sidebar: Overview, Database, Authentication, Storage, Realtime, Functions, Queues, Secrets, Audit, Settings. Project switcher only lists authorized projects. Overview shows actual request metrics and service health, not fabricated numbers. Collection editor supports typed schema and policy preview; record table uses server pagination. Auth screen manages users and sessions. Storage browser uses authorized downloads. Functions shows revisions and limits; queues shows attempts and dead letters; secrets shows metadata only. Destructive actions require confirmation and appropriate step-up. No unrestricted SQL editor. Console uses same public service contracts with administrative scopes, not a hidden privileged bypass. CSP, CSRF protection, secure cookies, escaped output, no third-party trackers. Include loading, empty, error and permission-denied states.

## 16. SDKs and developer experience

TypeScript SDK first, Go SDK next, Python later. Generate transport types from OpenAPI/protobuf, wrap with ergonomic typed clients. Provide auth, collection CRUD, storage, realtime, functions and queue modules. Client handles token refresh with single-flight coordination, bounded retries only for safe/idempotent operations, deadlines and cancellation. Never retry non-idempotent mutations automatically without key. Browser clients cannot manage secrets or use operator keys. Version SDKs independently with compatibility matrix and examples. CLI supports `init`, `serve`, `doctor`, `migrate plan`, `migrate apply`, `backup`, `restore`, `version`; administrative commands require explicit local or authenticated context. Never print credentials by default.

## 17. Threat model

Assets: credentials, tenant records, objects, secret keys, job payloads, function artifacts, audit trail and availability. Adversaries: unauthenticated internet clients, malicious application users, compromised project credentials, untrusted function authors, dependency compromise and network attackers. Trusted boundaries: host OS/operator, configured database and key provider, service core. Host root compromise is out of scope for confidentiality guarantees.

  ----------------------------------------------------------------------------------------------------------------------------
  Risk                                Required controls
  ----------------------------------- ----------------------------------------------------------------------------------------
  Cross-project access                Scoped repositories, composite keys, common policy engine, negative tests

  Credential abuse                    TLS, rotation, rate limits, MFA, revocation

  Injection                           Typed inputs, parameterized queries, bounded policy grammar

  Unsafe object handling              Opaque paths, quotas, staging, safe download headers

  Function escape                     Separate workers, deny capabilities, resource limits, review

  Resource exhaustion                 Per-project quotas, deadlines, bounded queues and buffers

  Secret disclosure                   External keys, authenticated encryption, redaction

  Replay/duplicate jobs               Idempotency, fencing, expiration, documented semantics

  Supply chain                        Locked dependencies, SBOM, signed releases, vulnerability review

  Data loss                           Consistent backups, restore drills, migration gates

  Audit tampering                     Restricted append access, optional external export; not tamper-proof against host root
  ----------------------------------------------------------------------------------------------------------------------------

Fail closed when identity or policy cannot be established. Do not silently downgrade TLS, isolation or encryption. Publish SECURITY.md with private disclosure channel and supported versions. Security claims require evidence, not merely architecture diagrams.

## 18. Observability and operations

Structured slog logs with request_id, project ID where appropriate, operation, outcome and duration; redact credentials and sensitive payloads. Prometheus-compatible metrics: request rate/errors/latency, DB pool and transaction latency, queue age, worker saturation, realtime lag, storage quota. Avoid high-cardinality user/object labels. Optional OpenTelemetry traces with sampling and redaction. Audit events are distinct from diagnostic logs and have configurable retention. Readiness, health and metrics must not expose internal secrets. Document incident response, key revocation, maintenance and upgrade procedures.

## 19. Backup, restore and deployment

Ship signed Linux amd64/arm64 binaries and non-root OCI image; other OS support after tests. Use persistent data directories and separate protected keys. Standalone backup uses SQLite online backup API or quiesced consistent snapshot plus object manifest. PostgreSQL uses supported backup tooling and documented PITR option; object versioning and manifest reconcile metadata. Backup encryption and retention configured by operator. Restore into isolated instance, verify checksums and referential integrity, then switch traffic. Define RPO/RTO per deployment rather than promising universal recovery. Production replicas require shared database/storage, consistent key configuration and compatible schema. Rolling upgrades require backward-compatible migrations; otherwise maintenance window. Optional atomik deployment examples only after verified integration. No vFS dependency.

## 20. Repository layout

``` text
nucleus/
  cmd/nucleus/             CLI and server entry
  cmd/nucleusd/            optional daemon entry
  internal/core/           lifecycle and service wiring
  internal/config/         configuration
  internal/gateway/        REST, gRPC, WebSocket adapters
  internal/auth/           identity and sessions
  internal/policy/         authorization
  internal/projects/       tenancy
  internal/database/       collections and records
  internal/storage/        object adapters
  internal/realtime/       outbox and subscriptions
  internal/functions/      worker control and runtime
  internal/queues/         durable jobs
  internal/secrets/        encryption and key providers
  internal/audit/          audit events
  internal/observability/  metrics and logs
  internal/persistence/    SQLite and PostgreSQL repositories
  api/openapi.yaml
  api/proto/nucleus/v1/
  console/
  sdk/typescript/
  sdk/go/
  sdk/python/
  migrations/sqlite/
  migrations/postgres/
  examples/
  tests/integration/
  tests/conformance/
  benchmarks/
  docs/
  .github/workflows/
  go.mod
  DESIGN.md
  SECURITY.md
  LICENSE
  README.md
```

Keep internal implementation private; expose stable SDK and protocol contracts. Avoid circular service imports; wire interfaces at composition root. Apache-2.0 applies to project code; track third-party licenses and separate brand usage rules.

## 21. Testing and release gates

Unit tests for validators, policy evaluation, token lifecycle, state machines and quota accounting. Integration tests run against real SQLite and PostgreSQL. Contract suite checks identical authorization and error semantics across REST/gRPC/WebSocket. Negative tests cover cross-project IDs, revoked identities, denied fields, policy changes, malformed input, expired cursors and duplicate jobs. Fuzz parsers and policy ASTs with bounded local fixtures. Run Go race detector and concurrency tests. Fault injection in isolated test deployments covers worker crash, DB restart, interrupted upload, lease expiry, outbox lag and backup restore. Browser tests cover console keyboard navigation, CSRF defenses, empty/error states and role restrictions. CI runs gofmt, vet, tests, race tests, dependency checks, API compatibility and frontend checks; release artifacts include checksums, SBOM and signatures. Production release requires reviewed threat model, no unresolved critical/high security defects, successful restore drill and documented limitations. Independent review is a goal, not a completed milestone.

## 22. Performance targets and measurement

Proposed, unmeasured targets on a documented Linux amd64 reference machine (4 vCPU, 8 GiB RAM, local SSD), release build, warm database, local clients, 1 KiB records, no functions unless specified:

  Metric                                  Target
  --------------------------------------- --------------------------------------------
  Standalone idle RSS                     \<=64 MiB excluding worker processes
  Warm startup readiness                  \<=1 second with existing schema
  Authorized point read p95               \<=10 ms at 100 requests/s
  Authorized record write p95             \<=25 ms at 100 requests/s
  Realtime delivery p95                   \<=250 ms at 100 events/s, 100 subscribers
  Standalone required external services   0
  Core distribution                       1 executable including console

Measure cold/warm startup separately, report p50/p95/p99, throughput, CPU, RSS, errors and dataset size. Run SQLite and PostgreSQL independently; disclose durability settings and hardware. Benchmark password hashing separately; never weaken security to meet latency targets. Establish baselines before setting regression thresholds. Functions and storage throughput depend on workload and external systems.

## 23. Roadmap and acceptance criteria

  -------------------------------------------------------------------------------------------------------------------------------------------
  Phase                               Deliverables and exit gate
  ----------------------------------- -------------------------------------------------------------------------------------------------------
  0.1                                 Config, lifecycle, SQLite, project model, local bootstrap; restart preserves state

  0.2                                 Auth, scoped identities, policy core, audit; negative tenant tests pass

  0.3                                 Collections, CRUD, migrations, REST and gRPC parity; conformance suite passes

  0.4                                 Embedded console, TypeScript SDK; end-to-end authenticated app works

  0.5                                 Local object storage, quotas, staging recovery; integrity tests pass

  0.6                                 Outbox and WebSocket subscriptions; replay/revocation tests pass

  0.7                                 PostgreSQL and S3 adapters; dual-engine suite and migration docs pass

  0.8                                 Durable queues, schedules, retries; crash recovery tests pass

  0.9                                 Secrets and isolated WASM functions; isolation and key rotation review passes

  1.0                                 Operator MFA, backups, restore, stable APIs, signed releases, security review and measured benchmarks

  2.x                                 Replicated production deployments, scaling validation, optional K18Labs integrations
  -------------------------------------------------------------------------------------------------------------------------------------------

Every phase ships only enabled, tested capabilities. Authentication and authorization precede public data access. Functions remain disabled until reviewed. The MVP is phases 0.1--0.4: create a project, authenticate, define a collection, enforce record policies, access via REST/gRPC and manage via console. A complete BaaS release includes all eight services and WebSocket support.

## 24. Open decisions and implementation instructions

Evaluate exact Go version, SQLite driver, WebSocket library, WASM worker isolation, email delivery adapter, external key provider, protobuf generation tooling and frontend dependencies. Decide supported OS versions, retention defaults, project quotas and production deployment topology using tests and operator feedback. The yellow logo is provisional until approved. Repository name availability and dependency licenses have not been independently verified.

Implementation agents must read this document, create small reviewable milestones, maintain API/schema contracts, write tests before enabling public capabilities, and document deviations in architecture decision records. Never invent benchmarks, security certifications or completed features. Prefer established libraries and explicit failure semantics over clever custom infrastructure.
