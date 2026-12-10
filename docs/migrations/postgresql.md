# PostgreSQL migrations

## Supported versions

nucleus supports PostgreSQL majors 15–19, the upstream-supported range on December 9, 2026. PostgreSQL 14 reached end of life on November 12, 2026. The conformance matrix pins the current minor of each supported major. See the [PostgreSQL versioning policy](https://www.postgresql.org/support/versioning/).

| Major version | Pinned conformance release |
| --- | --- |
| 15 | 15.20 |
| 16 | 16.16 |
| 17 | 17.12 |
| 18 | 18.7 |
| 19 | 19.0 |

## Starting schema

The PostgreSQL baseline installs logical version 20 into a fresh database schema. It uses PostgreSQL built-in types and functions. The schema includes the project-scoped relationships, policy defaults, bootstrap singleton, append-only audit, storage metadata, and realtime replay state present in nucleus's SQLite v20 schema. PostgreSQL adds a `local_storage_installation` singleton to bind a schema to its local blob directory. Project role IDs and policy IDs use text because the schemas reserve stable identifiers such as `owner`, `application-user`, and `owner-collection-create`.

SQLite remains the standalone default. To select PostgreSQL, set `database.driver = "postgres"` and `database.url` in the [database configuration](../configuration.md).

## Connection and privileges

The adapter requires a PostgreSQL URL naming a host and database. Keep credentials in the deployment's secret configuration. An omitted `sslmode` defaults to `verify-full`, which verifies the certificate and host name. The driver also accepts explicit `verify-ca`, `require`, `prefer`, `allow`, and `disable` modes. Reserve plaintext for isolated local testing such as the Compose fixture. Percent-encode special characters in URLs, including whitespace as `%20`. Every established connection must report `standard_conforming_strings=on`.

Set the maximum open connections between 1 and 128, maximum idle connections between 0 and the maximum open count, and connection lifetime between 1 second and 24 hours. Size the per-process maximum against the server's capacity and the number of nucleus replicas. The adapter bounds connection setup to five seconds.

Use an empty application schema writable by the migration role. Give migration and runtime connections the same first usable application schema in their PostgreSQL search path. Each pool pins that schema and rejects later connections that resolve a different one. The migration role needs privileges to create tables, indexes, functions, and triggers in that schema. For a separate runtime role, apply migrations first. Grant it schema `USAGE`, `SELECT` on `schema_migrations`, and the application table and sequence privileges its operations require. The runtime also needs `SELECT` on `local_storage_installation` and `INSERT` there on the first local-storage startup.

## Applying and checking migrations

Run `nucleus migrate --config nucleus.toml` to apply the migrations explicitly, or start the server to apply pending migrations before opening the listeners. Run `nucleus doctor --config nucleus.toml` to verify the current catalog in a read-only transaction. The commands identify the selected engine in their status messages.

The runner acquires a database-local, transaction-scoped advisory lock and reads the schema catalog. A second runner waits for the transaction and validates the committed catalog before deciding whether any work is pending. The lock is released on commit or rollback.

While serving, nucleus holds a separate session lock for the application schema on one reserved connection from the configured pool. With local object storage, startup checks the persistent identity marker in the locked local root against the schema's installation row. With S3-compatible storage, the same lock excludes another nucleus process during staging reconciliation and interrupted-upload recovery. v0.7 supports one active server per schema for both drivers; the design's replicated deployment phase is later. Set `max_open_conns` to at least 2 while serving. Migration commands and diagnostics use no lifecycle lock.

### Queue workers and scheduler coordination

The v0.8 PostgreSQL `nucleus worker --config nucleus.toml` process verifies the existing migration catalog; it does not apply migrations. Run `nucleus migrate` or start the server before launching workers. Worker mode does not bind HTTP/gRPC listeners, recover object storage, or take the server's lifecycle lock.

Each nonempty worker scheduler keeps a dedicated PostgreSQL session for coordination. All active schedulers hold schema-scoped shared membership; one holds the writer lock to materialize due occurrences. A standby inherits the persisted UTC startup cutoff when it takes over. When the final scheduler session exits, the next cold scheduler startup creates a new cutoff and skips occurrences already due at startup. The scheduler materializes at most one due occurrence per schedule per poll. These locks use one pool connection per scheduler process, separate from the server's lifecycle lock. Configure `database.max_open_conns >= 2` for each worker so a connection remains available to claims and job transitions. The stock v0.8 build has no trusted handler, so an empty worker exits and does not join scheduler coordination.

During rolling upgrades, a scheduler can materialize a schedule whose trusted handler is registered by a peer binary. Each worker claims only its local handler allowlist. Configure the same queue payload limit and per-project concurrency limit on every worker in the installation and disable a schedule before retiring its last capable worker. Queue storage and worker coordination are internal v0.8 contracts; see [ADR 0015](../adr/0015-v0.8-durable-queues.md) and the [compatibility guide](../compatibility/v0.8.md).

The catalog contains PostgreSQL-specific SHA-256 checksums and application times. Any checksum mismatch, unknown applied version, or missing earlier migration stops the runner. Pending migration files and their catalog updates commit together. The checker verifies the catalog without applying changes.

Keep applied SQL files immutable and use LF line endings. Add a new PostgreSQL migration and a SQLite migration under the same logical version for subsequent changes. Follow the deployment's backup and restore procedure before upgrades involving destructive changes.

Moving existing data between engines requires a separate, versioned logical export and import process.

## Local verification

The repository's PowerShell harness starts a loopback-only PostgreSQL 16.16 service. Each Go integration test creates and cleans up its own schema. The fixture database role needs permission to create schemas. Set `POSTGRES_TEST_REQUIRED=1` to fail if the DSN is missing and `POSTGRES_TEST_VERSION_NUM` to require a particular server version. The CI matrix runs normal and race suites and checks that PostgreSQL conformance completed without skipped PostgreSQL tests.

```powershell
$env:POSTGRES_TEST_DSN = & ./scripts/test-postgres.ps1
$env:POSTGRES_TEST_REQUIRED = '1'
$env:POSTGRES_TEST_VERSION_NUM = '160016'
try {
    go test -v -count=1 ./internal/conformance ./internal/persistence/postgres ./internal/persistence/sqlite ./cmd/nucleus
    if ($LASTEXITCODE -ne 0) { throw 'Database verification failed' }
    go test -race -count=1 ./internal/conformance ./internal/persistence/postgres ./internal/persistence/sqlite ./cmd/nucleus
    if ($LASTEXITCODE -ne 0) { throw 'Database race verification failed' }
} finally {
    & ./scripts/test-postgres.ps1 -Action Stop
    Remove-Item Env:POSTGRES_TEST_DSN, Env:POSTGRES_TEST_REQUIRED, Env:POSTGRES_TEST_VERSION_NUM
}
```

Stopping the fixture removes its dedicated Compose volume. With `POSTGRES_TEST_DSN` and `POSTGRES_TEST_REQUIRED` unset, ordinary Go tests run SQLite and report PostgreSQL fixture skips.
