# ADR 0024 — Project deletion lifecycle

## Status

Proposed for implementation; no deletion API is enabled by this decision alone.

## Context

`design.md` requires project deletion to be asynchronous, audited, confirmation-gated, and governed by documented retention behavior. The current `projects` schema permits only `active`, and no authenticated project deletion service exists. Migration 0030 blocks project-row deletion in SQLite and PostgreSQL, preventing raw deletes from cascading through tenant data. Secret revocation retains encrypted versions and key wrappings, and those rows cannot be removed by deleting their project while this guard is active. A future deletion operation must coordinate tenant authorization, session fencing, database rows, local/S3 objects, audit history, backups, and crash recovery.

## Proposed invariants

1. A supported deletion lifecycle must be asynchronous, audited, confirmation-gated and have explicit retention semantics, as required by `design.md`. It must have durable progress state and bounded, retryable cleanup; no untracked in-memory-only background job is sufficient.
2. Project IDs are never reused. Cross-project/unknown project probes must preserve the existing concealment semantics, and authorization must be derived from authenticated scope and rechecked transactionally.
3. Requesting deletion must fence new authentication and writes at a defined state transition. Audit evidence of the request and completion must survive tenant-row cleanup under an explicitly documented and authorized retention mechanism.
4. Secret data, local/S3 object data and backups need separately specified retention and deletion behavior. A secret-revocation cascade must not be described as retaining ciphertext after the owning project is physically removed.
5. Any physical project-row deletion is restricted to the lifecycle worker after confirmation, authorization, audit, retention and external-resource cleanup gates pass. Raw SQL deletion is not a supported operator workflow.

## Consequences

- Requires paired migrations for lifecycle state, durable jobs, tombstones and installation-level audit retention, plus an upgrade path that leaves existing active projects unchanged.
- Requires CLI/REST/gRPC contract design, status query, cancellation policy, worker lease/retry behavior, and integration tests for permission denial, exact confirmation, audit rollback, write/login fencing, crash recovery, retention expiry, object cleanup failure and PostgreSQL parity.
- Project deletion is not considered implemented until the worker and all resource cleanup adapters are complete. Until then, documentation must not claim project deletion behavior or imply secret data survives project deletion.
- Restores from backups may reintroduce a project and its data; restore procedures must include deletion-job/tombstone reconciliation before accepting traffic.

## Decisions required before implementation

- What is the project secret/data retention duration and scope, and can an operator or project owner alter it?
- Should project deletion be owner-only or available through a new explicit project permission? The current permission model has no project deletion grant.
- What confirmation mechanism is required (exact slug, generated challenge, or another explicit confirmation)?
- Which local storage and S3 version cleanup guarantees can be promised and tested?
- What installation-level audit archive and backup/tombstone reconciliation policy is acceptable?

## Current fail-closed behavior

Project deletion remains unsupported and no implementation exposes a hard-delete workflow as satisfying the design requirement. Migration 0030 adds a database trigger in SQLite and PostgreSQL that rejects every project-row delete, including a starter project without audit references. Paired persistence regressions assert that raw deletion fails and tenant rows remain. This guard deliberately has no bypass mechanism; it does not replace a lifecycle worker, tombstones, retention rules, or backup reconciliation. When project deletion is designed, migration 0030 will need a reviewed transition to an auditable narrow worker boundary. Existing application database roles should not be granted arbitrary destructive SQL beyond the privileges required to operate nucleus.

Until the decisions above are resolved, project deletion remains unsupported and no implementation should expose a hard-delete path as satisfying the design requirement.

## Verification

On December 11, 2026, `go test -race ./internal/persistence/postgres ./internal/persistence/sqlite ./internal/database -count=1` passed with `POSTGRES_TEST_REQUIRED=1` and PostgreSQL 16.16. The PostgreSQL test verifies its trigger rejects deletion with SQLSTATE `55000` and preserves tenant records. Both engines also start from schema 0029, apply migration 0030, retain the prior migration checksum, preserve the project row, and reject its deletion. This proves the guard upgrade on these engines, not lifecycle behavior or PostgreSQL 17.12 hosted conformance.
