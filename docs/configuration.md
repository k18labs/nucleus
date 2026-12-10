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
| `max_open_conns` | 16 | 1–128 |
| `max_idle_conns` | The smaller of 4 and `max_open_conns` | 0 through `max_open_conns` |
| `conn_max_lifetime` | `"30m"` | `"1s"` through `"24h"` |

Keep any credentials in a protected deployment configuration and percent-encode URL components when required. When the URL omits `sslmode`, nucleus uses `verify-full`. Use the same application schema and search path for the server, migrations, and diagnostics. PostgreSQL settings belong to the PostgreSQL driver. See [PostgreSQL migrations](migrations/postgresql.md) for connection privileges and TLS details.

### Running with local object storage

Run one nucleus server on one host per PostgreSQL application schema while using `storage.driver = "local"`. During startup, the server acquires a schema-scoped session advisory lock before recovering local uploads. It reserves one connection from the configured pool for that lock. Set `max_open_conns` to at least 2 for `serve` so another connection remains available for queries. Use a direct PostgreSQL connection or a proxy that preserves sessions.

Keep the local object directory on persistent storage. The first server binds the schema to the directory's `.nucleus-storage-id` file. To move the directory, stop the server and copy the entire directory, including that marker and its permissions, before restarting. Never run a second server from a copy of a live local store. Multi-host replicas require shared S3 storage.

The lifecycle lock is independent of the migration lock. `migrate`, `init`, `operator`, and `doctor` can use a pool size of 1.

### Install and inspect

```console
nucleus migrate --config nucleus.toml
nucleus init --config nucleus.toml
nucleus operator enroll --config nucleus.toml
nucleus doctor --config nucleus.toml
nucleus serve --config nucleus.toml
```

`migrate` applies pending migrations and `serve` also applies them during startup. PostgreSQL `init` prints the path to its enrollment token beside `security.key_file`. The filename is specific to the absolute configuration path, so installations can use the same key directory. Run `operator enroll` with the same configuration path. PostgreSQL `doctor` checks the existing migration catalog in a read-only transaction. `migrate` and `doctor` report the selected engine without showing the connection URL.

An engine change with existing data requires a separate logical export and import process.
