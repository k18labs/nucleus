# Project deletion lifecycle design

**Status:** preliminary engineering outline; policy decisions below block implementation and no project deletion capability is claimed.

## Problem

The design requires asynchronous, audited, confirmation-gated project deletion with documented retention. Current project storage supports only `active`, hard deletion is reachable through SQL cascades, and there is no project deletion API. Secret revocation retains ciphertext and key wrappers, but a project cascade removes both. A deletion operation must coordinate tenant authorization, session fencing, database rows, local/S3 objects, audit history, backups, and crash recovery.

## Lifecycle shape (subject to policy decisions)

```text
active -> deletion_pending -> deleting -> deleted tombstone
                 |                    |
                 +-- cancel           +-- retry bounded cleanup
```

- Request must transactionally recheck explicit project-delete authority, enforce the selected confirmation and step-up policy, mark pending, create a durable job, fence sessions/realtime tickets, and write an audit event. The authority and confirmation choices are unresolved, not assumed here.
- Pending projects reject new login and writes immediately. Read access is denied by default while pending; operator recovery tools can inspect job status without restoring access.
- A leased worker claims jobs and performs idempotent bounded batches. Crash recovery resumes the same job. Cancellation is allowed only before a worker claim; after cleanup starts, the operation is irreversible.
- Keep immutable UUID/slug tombstone after cleanup; never reuse identifiers. Move audit rows into an operator-only archive before tenant rows are removed.
- Apply a documented retention deadline to encrypted secrets and specify when key wrappers and ciphertext are removed. Backup copies have independent retention and can reintroduce data on restore, so restore must reconcile deletion tombstones.
- Local objects are removed by exact database object identity. S3 deletion is idempotent; versioned bucket delete markers do not permanently erase prior versions. The bucket lifecycle remains operator-managed and documented.
- Only the worker may physically remove the project row; direct SQL deletes are restricted by service boundaries and tests.

## Required implementation slices

1. Resolve deletion authority, confirmation UX, retention default/configuration and backup reconciliation in an accepted ADR.
2. Paired SQLite/PostgreSQL migrations for lifecycle state, deletion jobs, tombstones and installation-level audit archive; tests from existing schemas and empty install.
3. Project service operations for request/status/cancel, permission revalidation, audit transaction and write/login fencing.
4. Durable leased cleanup worker with bounded retries; database rows first, local/S3 objects with explicit idempotency and failure recovery, then tombstone completion.
5. REST/gRPC and operator CLI contracts, OpenAPI/protobuf, SDK where appropriate, admin-console confirmation flow, compatibility/security/runbook docs.
6. Cross-engine crash/retry/retention/restore conformance, concurrency/race tests, and independent review before declaring deletion supported.

## Acceptance evidence

- Wrong slug, wrong project, stale permission and missing step-up do not enqueue work or leak resource existence.
- Audit insertion failure rolls back the lifecycle state and job creation.
- Pending state fences authentication and mutations across REST/gRPC and both database engines.
- Repeated claim/retry, crashes at every cleanup boundary and concurrent requests do not double-delete, skip audit, or revive a project.
- Audit remains available to an authorized operator after tenant data cleanup; secret key wrappers are removed at documented retention expiry; backups obey their independent retention and restore reconciliation.
- Local and S3 object cleanup is verified against database metadata, including versioned-object behavior.
- Project IDs/slugs remain reserved by tombstones and are not reused.

## Decisions required before implementation

- Retention duration/default and override authority.
- Owner-only versus explicit project-delete permission.
- Confirmation token format.
- Audit archive storage, export, and configurable audit retention interaction.
- S3 permanent-version cleanup guarantees under operator lifecycle policy.
