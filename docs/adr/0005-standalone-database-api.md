# ADR 0005 — Standalone database API and project boundaries

Status — implemented on the v0.3 development branch.

## Transport and policy

REST and generated unary gRPC calls share one authentication service, database service, SQLite repository, cursor encryption key and per-peer credential limits. Only the two HTTP health probes accept anonymous calls without credentials. Login verifies a project-local user password and Refresh verifies a project-bound token. Neither issues role permissions. Logout, current identity and every data operation resolve live project membership from the access credential on each request. The database service also requires the action permission and matches versioned, scoped policy rules. SQLite writes use expected record versions to prevent a concurrent record update from overwriting the version that the service authorized.

## Persistence scope review

| Data | How scope is established |
| --- | --- |
| Collections, records, references | Creation binds the verified project. Lookup, mutation, continuation and mutation-miss queries include the project. Record operations also constrain the collection. Composite foreign keys bind source and target references to the project and the declared target collection. |
| Policies and memberships | Policy queries bind project, resource type and action. Membership and role joins match project and role. User lookup, verification challenges, role assignment and user disable are project-bound. |
| Access sessions and refresh history | Initial lookup uses a globally unique credential hash to discover the session's stored project. Rotation verifies the requested project before any family change. Rotations and logout bind the stored session and project. Family revocation binds family, principal and stored project, including a null project for platform credentials. Refresh history inherits scope through its owning session. |
| Audit | Project reads require a scope with `audit.read`. Platform reads select the null project and require platform authority. The auth service can append attempts for an identified project before issuing a credential. Collection creation appends its project, actor, collection ID, outcome and server request ID in the same transaction. Existing audit references restrict hard project deletion. |
| Installation data | The project catalog, bootstrap tokens, operators, schema migration catalog and diagnostic checks are installation-local. The project data transports expose no catalog, migration, provisioning or audit-management routes. |

Login and refresh each admit five requests per actual TCP peer IP per minute across both listeners. Each operation tracks at most 4,096 peers and rejects additional sources until the window changes. An over-budget refresh returns HTTP 429 or gRPC ResourceExhausted before credential lookup, rotation, replay handling or durable auditing. Clients can retry in the next minute.

Stored policy versions must have SQLite integer storage and be positive. An invalid row invalidates the action's rule set. Repository failures remain distinguishable from malformed policy data. Role and policy changes apply on the next request. Authorization and mutation are separate service steps. Concurrent administrative policy changes do not provide atomic mid-request revocation.

## API choices and deviations from the design

- Migration `0003_database.sql` adds project-keyed collections and records, fixed lookup indexes and referential constraints. Record and reference changes commit together. The checked-in migrations are checksummed. Read-only doctor checks require a complete matching migration catalog and a clean SQLite foreign-key check.
- The supported dynamic schema and record payloads use JSON over both protocols. gRPC uses JSON byte fields for dynamic values and protobuf timestamps for resource metadata. REST PATCH and DELETE require a quoted positive version in `If-Match`. Stale versions use HTTP 412 and gRPC `Aborted`. A duplicate collection name uses HTTP 409 and gRPC `Aborted`.
- Policy evaluation and typed filters run in the service. Record listing scans at most 1,000 candidates per request in batches of at most 200. Both rules and filters bind timestamp operands to parsed RFC3339 instants, including string literals and membership sets. Comparing a timestamp field with a plain string field is invalid. AST string literals have a 1,024 UTF-8 byte limit. Valid record strings follow their collection schema and the 256 KiB record limit. Invalid stored record values fail the request with a server error. Only authorized matches reach the client. Empty pages can carry a continuation. Collection lists use policy-selected IDs in the scoped keyset query.
- A record scan can stop on a policy-denied row. The initial HMAC-only token authenticated its position but exposed the row ID and timestamp. Both listeners now share a 32-byte random process key and encrypt the entire position with AES-256-GCM. Go's authenticated-encryption implementation generates a fresh 96-bit nonce, then verifies the nonce, ciphertext and tag on return. Clients send the unpadded base64url token unchanged. Query bindings and the scan position remain confidential, and tokens expire after 15 minutes. Restarting generates a new key, so the wire-format change requires a fresh list. The key can issue at most 2^32 cursors under Go's random-nonce limit. Existing tokens remain decryptable at that limit and restarting permits new issuance. Stable snapshots across pages, persistent cursor keys and multi-instance deployments remain open.
- Collection index definitions, including `unique`, are validated and stored as metadata. SQLite enforces its built-in constraints only. User-defined indexes and uniqueness enforcement, field-level masks, bulk writes, collection updates, migration preview and export remain future work.
- Public registration requires a verification delivery adapter. Provisioning operators, users, roles and policies remains internal. Public project administration, password recovery, operator MFA, per-project quotas, audit retention/export, backup/restore and production readiness remain open.
- The console and SDKs, local object storage, realtime/WebSocket, PostgreSQL/S3, queues, secrets and functions follow later roadmap phases.

The [conformance notes](../../tests/conformance/README.md) record the measured Windows workload and the outstanding Linux reference targets. The [implementation plan](../superpowers/plans/2026-12-09-nucleus-v0.3-database-api.md) tracks the independent whole-branch release review.
