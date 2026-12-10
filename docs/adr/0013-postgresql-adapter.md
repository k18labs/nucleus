# ADR 0013 — PostgreSQL connection and schema baseline

## Status

Accepted for v0.7 development.

## Context

Standalone nucleus uses SQLite on local disk. A PostgreSQL deployment needs the same project-scoped persistence contract and a migration path that multiple server processes can run safely against one database.

## Decision

- Keep SQLite as the standalone default. Use the pgx v5 `database/sql` driver for PostgreSQL. Open a bounded pool and verify connectivity before handing it to the runtime. Omitted TLS mode means `verify-full`. The adapter sets and validates `standard_conforming_strings=on` because shared SQL rebinding relies on PostgreSQL's standard string syntax. Bind the pool to the first connection's resolved application schema and reject later connections that resolve a different namespace.
- Start fresh PostgreSQL installations at logical schema version 20. The baseline represents the tables, constraints, indexes, and initialization required by the SQLite v20 runtime. Keep project IDs in composite relationships and preserve transactional enrollment, append-only audit, storage metadata, and durable realtime state.
- Use UUIDs for generated identifiers, `timestamptz` for instants, and `bytea` for hashes and digests. Use JSONB for permissions and scopes. Use `json` for application documents whose raw bytes or duplicate keys are part of validation. Keep textual scope identifiers where SQL uses a polymorphic target or an empty sentinel. Project role IDs and policy IDs use text because the schemas reserve stable identifiers such as `owner`, `application-user`, and `owner-collection-create`.
- Acquire a PostgreSQL transaction advisory lock before reading or creating the migration catalog. Use read committed isolation so a waiter sees the catalog the preceding runner committed. Store SHA-256 checksums of the embedded PostgreSQL files. Apply the catalog and pending migrations in one transaction.
- PostgreSQL with local blob storage supports one active process on one host using one persistent blob root. Before upload recovery, bind the schema to the root directory's permanent identity in the PostgreSQL-only `local_storage_installation` singleton. A session advisory lock coordinates startup across processes. The filesystem lock excludes another process using the same root even after the PostgreSQL session lock is lost.
- Ship future changes to both engines under the same logical version. Changing engines requires a separately versioned logical export and import procedure.

## Consequences

PostgreSQL requires a reachable server and a role with sufficient schema privileges. The runtime shares repository and service contracts across PostgreSQL and SQLite. The [PostgreSQL migration guide](../migrations/postgresql.md) lists supported server versions, configuration and verification commands.
