# PostgreSQL migrations

## Starting schema

The PostgreSQL baseline installs logical version 20 into a fresh PostgreSQL 14 or newer database schema. It uses PostgreSQL built-in types and functions. The schema includes the project-scoped relationships, policy defaults, bootstrap singleton, append-only audit, storage metadata, and realtime replay state present in nucleus's deployed SQLite v20 schema. Fresh PostgreSQL databases have no legacy replay data to backfill. Project role IDs and policy IDs use text because the schemas reserve stable identifiers such as `owner`, `application-user`, and `owner-collection-create`.

SQLite remains the standalone default. To select PostgreSQL, set `database.driver = "postgres"` and `database.url` in the [database configuration](../configuration.md).

## Connection and privileges

The adapter requires a PostgreSQL URL naming a host and database. Keep credentials in the deployment's secret configuration. An omitted `sslmode` defaults to `verify-full`, which verifies the certificate and host name. The driver also accepts explicit `verify-ca`, `require`, `prefer`, `allow`, and `disable` modes. Reserve plaintext for isolated local testing such as the Compose fixture. Percent-encode special characters in URLs, including whitespace as `%20`. Every established connection must report `standard_conforming_strings=on`.

Set the maximum open connections between 1 and 128, maximum idle connections between 0 and the maximum open count, and connection lifetime between 1 second and 24 hours. Size the per-process maximum against the server's capacity and the number of nucleus replicas. The adapter bounds connection setup to five seconds.

Use an empty application schema writable by the migration role. Keep the migration and runtime connections on the same application schema through their PostgreSQL search path. The migration role needs privileges to create tables, indexes, functions, and triggers in that schema. Runtime access needs the application table and sequence privileges its operations require.

## Applying and checking migrations

Run `nucleus migrate --config nucleus.toml` to apply the migrations explicitly, or start the server to apply pending migrations before opening the listeners. Run `nucleus doctor --config nucleus.toml` to verify the current catalog in a read-only transaction. The commands identify the selected engine in their status messages.

The runner acquires a database-local, transaction-scoped advisory lock and reads the schema catalog. A second runner waits for the transaction and validates the committed catalog before deciding whether any work is pending. The lock is released on commit or rollback.

When serving with local object storage, nucleus also holds a separate session lock for the application schema on one reserved connection from the configured pool. This limits the installation to one active server per schema and protects upload recovery. Migration commands and diagnostics use no lifecycle lock.

The catalog contains PostgreSQL-specific SHA-256 checksums and application times. Any checksum mismatch, unknown applied version, or missing earlier migration stops the runner. Pending migration files and their catalog updates commit together. The checker verifies the catalog without applying changes.

Keep applied SQL files immutable and use LF line endings. Add a new PostgreSQL migration and a SQLite migration under the same logical version for subsequent changes. Follow the deployment's backup and restore procedure before upgrades involving destructive changes.

Changing the connection URL does not move existing SQLite data. Moving between engines requires a separate, versioned logical export and import process.

## Local verification

The repository's PowerShell harness starts a loopback-only PostgreSQL 16.16 service. Each Go integration test creates and cleans up its own schema. The test database role therefore needs permission to create schemas. With the DSN unset, the package reports that it skipped PostgreSQL integration tests.

```powershell
$env:POSTGRES_TEST_DSN = & ./scripts/test-postgres.ps1
try {
    go test -v -count=1 ./internal/persistence/postgres ./internal/persistence/sqlite
    if ($LASTEXITCODE -ne 0) { throw 'Database verification failed' }
    go test -race -count=1 ./internal/persistence/postgres ./internal/persistence/sqlite
    if ($LASTEXITCODE -ne 0) { throw 'Database race verification failed' }
} finally {
    & ./scripts/test-postgres.ps1 -Action Stop
    Remove-Item Env:POSTGRES_TEST_DSN
}
```

Stopping the fixture removes its dedicated Compose volume.
