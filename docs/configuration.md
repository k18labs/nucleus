# Database configuration

nucleus reads strict TOML from `nucleus.toml`, or from the path passed to `--config`. Relative filesystem paths resolve from that file's directory.

## SQLite

SQLite is the default when `database.driver` is omitted. A standalone install uses a local file and needs no external database service.

```toml
[database]
driver = "sqlite"
path = "./data/nucleus.db"
```

The SQLite path and driver may both be omitted to use these defaults. SQLite uses a process lock for the database file. `doctor` opens the file read-only and checks the migration catalog, foreign keys, and SQLite integrity.

## PostgreSQL

Use an explicit driver and a URL naming the database. Remove `database.path` from a PostgreSQL configuration.

```toml
[database]
driver = "postgres"
url = "postgres://nucleus@db.example.test/nucleus?sslmode=verify-full"
max_open_conns = 16
max_idle_conns = 4
conn_max_lifetime = "30m"
```

| PostgreSQL setting | Default | Accepted values |
| --- | --- | --- |
| `url` | Required | A PostgreSQL URL with a host and database |
| `max_open_conns` | 16 | 1–128; at least 2 while `serve` holds the instance lock |
| `max_idle_conns` | The smaller of 4 and `max_open_conns` | 0 through `max_open_conns` |
| `conn_max_lifetime` | `"30m"` | `"1s"` through `"24h"` |

Keep any credentials in a protected deployment configuration and percent-encode URL components when required. When the URL omits `sslmode`, nucleus uses `verify-full`. Use the same application schema and search path for the server, migrations, and diagnostics. PostgreSQL settings belong to the PostgreSQL driver. See [PostgreSQL migrations](migrations/postgresql.md) for connection privileges and TLS details.

### Running with local object storage

Run one nucleus server on one host per PostgreSQL application schema while using `storage.driver = "local"`. During startup, the server acquires a schema-scoped session advisory lock before recovering local uploads. It reserves one connection from the configured pool for that lock. Set `max_open_conns` to at least 2 for `serve` so another connection remains available for queries. Use a direct PostgreSQL connection or a proxy that preserves sessions.

Keep the local object directory on persistent storage. The first server binds the schema to the directory's `.nucleus-storage-id` file. To move the directory, stop the server and copy the entire directory, including that marker and its permissions, before restarting. Never run a second server from a copy of a live local store.

### Running with S3-compatible object storage

Keep local storage as the default for standalone installs. To use an S3-compatible object store, set `storage.driver = "s3"`, remove `storage.path`, and provide a private bucket and installation prefix.

```toml
[storage]
driver = "s3"

[storage.s3]
# Omit endpoint for the AWS service endpoint in region.
endpoint = "https://objects.example.test"
region = "us-east-1"
bucket = "nucleus-objects"
prefix = "nucleus/production"
path_style = false
part_size = 8388608
concurrency = 1
request_timeout = "30s"
```

Use the AWS SDK v2 default credential chain (environment, profile, or runtime role). Credentials are not accepted in TOML. Remote endpoints require HTTPS. Cleartext is allowed only for an explicit numeric loopback HTTP endpoint when both `allow_insecure_loopback = true` and `path_style = true`; use that option only with an isolated fixture.

| S3 setting | Default | Accepted values |
| --- | --- | --- |
| `endpoint` | AWS endpoint for `region` | HTTPS origin without userinfo, path, query, or fragment; loopback HTTP only with the explicit test flags |
| `region` | Required | Lowercase AWS or provider region |
| `bucket` | Required | Valid general-purpose bucket name |
| `prefix` | Required | 1–256 characters; path-safe slash-separated segments |
| `path_style` | `false` | Set `true` when required by the provider |
| `allow_insecure_loopback` | `false` | Enables only numeric loopback HTTP with path style |
| `part_size` | `8388608` bytes (8 MiB) | 5–64 MiB |
| `concurrency` | `1` | Must be `1` to bound transfer buffers |
| `request_timeout` | `30s` | 1 second–10 minutes per HTTP exchange |

The object-size cap, upload reservation lifetime, quotas, and concurrent upload limit remain shared `[limits]` settings. See [S3 storage operations and permissions](storage.md) and [ADR 0014](adr/0014-s3-object-adapter.md).

This example is for a fresh install. Do not change the storage driver, S3 endpoint, bucket, or prefix on an existing database and start serving immediately: database metadata still points to object bytes in the old location, and v0.7 does not copy or bind those namespaces automatically. For an existing installation, stop every nucleus process and take a consistent database and byte backup. For each `objects` row with `status='ready'`, map the local file `<storage.path>/objects/<blob_id>` to S3 key `<prefix>/projects/<project_id>/objects/<blob_id>`; when changing S3 prefixes, map the existing key to the same project and blob ID under the new prefix. Do not copy abandoned staging data. Verify each ready object's size and SHA-256 digest against the database before updating configuration. Keep the previous byte store until verification and application reads succeed. The same requirement applies when changing an S3 bucket or prefix.

v0.7 supports one serving process per database/schema while startup recovery is enabled. SQLite enforces its process lock; PostgreSQL uses a schema-scoped session advisory lock and requires one spare pool connection. S3 does not yet enable concurrent serving replicas; replicated operation is planned for phase 2.x after distributed recovery coordination is implemented and validated.

The lifecycle lock is independent of the migration lock. `migrate`, `init`, `operator`, and `doctor` can use a PostgreSQL pool size of 1.

## Durable queues

Worker bounds are configured in the shared TOML file. Omitted fields use these defaults:

```toml
[queues]
workers = 2
project_concurrency_limit = 16
lease_duration = "30s"
poll_interval = "250ms"
recovery_batch_size = 100
shutdown_grace = "5s"
max_payload_bytes = 1048576
max_result_bytes = 262144
```

| Setting | Default | Accepted values |
| --- | --- | --- |
| `workers` | 2 | 1–128 concurrent handler loops |
| `project_concurrency_limit` | 16 | 1–4096 active leases per project |
| `lease_duration` | `30s` | `3s`–`24h` |
| `poll_interval` | `250ms` | `10ms`–`30s` |
| `recovery_batch_size` | 100 | 1–1000 expired leases per pass |
| `shutdown_grace` | `5s` | 0–5 minutes |
| `max_payload_bytes` | 1 MiB | 1 byte–1 MiB |
| `max_result_bytes` | 256 KiB | 1 byte–1 MiB |

Workers log persistence failures with a fixed operation name at most once per operation per minute. A stalled heartbeat cancels the handler context at the last confirmed lease deadline. PostgreSQL uses the database clock to fence leases across worker hosts.

Set `project_concurrency_limit` and `max_payload_bytes` consistently across all workers in an installation.

Queue retry policy (`max_attempts`, `initial_backoff`, `max_backoff`) is part of the trusted queue definition, not a global TOML setting. Retryable failures use capped exponential backoff with full jitter. Jobs are delivered at least once; design handlers to tolerate repeated external effects.

SQLite `serve` embeds queue workers only when trusted handlers are registered. PostgreSQL `serve` leaves production job execution to `nucleus worker --config nucleus.toml`. Worker mode checks that migrations are already applied and does not start HTTP/gRPC listeners or object-storage recovery. Each nonempty PostgreSQL worker scheduler reserves one pool connection for its pinned coordination session; configure `database.max_open_conns` to at least 2 so job operations have another connection. The stock v0.8 build registers no supported handler, so it starts no embedded queue runtime and the standalone worker command exits with a diagnostic. Public enqueue, inspect and schedule routes are not enabled.

Interval schedules use UTC and skip occurrences due before a cold-start cutoff; they do not support cron/calendar rules. PostgreSQL standby schedulers inherit the current cutoff while any scheduler remains in the group. See [ADR 0015](adr/0015-v0.8-durable-queues.md) and the [v0.8 compatibility guide](compatibility/v0.8.md) for lifecycle and rolling-upgrade behavior.

### Install and inspect

```console
nucleus migrate --config nucleus.toml
nucleus init --config nucleus.toml
nucleus operator enroll --config nucleus.toml
nucleus doctor --config nucleus.toml
nucleus serve --config nucleus.toml
```

`migrate plan` lists pending embedded migration files without applying them; SQLite uses a read-only connection and PostgreSQL a read-only transaction. Existing checksum or ordering drift is an error. `migrate` applies pending migrations and `serve` also applies them during startup. PostgreSQL `init` prints the path to its enrollment token beside `security.key_file`. The filename is specific to the absolute configuration path, so installations can use the same key directory. Run `operator enroll` with the same configuration path. PostgreSQL `doctor` checks the existing migration catalog in a read-only transaction. `migrate` and `doctor` report the selected engine without showing the connection URL.

An engine change with existing data requires a separate logical export and import process.
