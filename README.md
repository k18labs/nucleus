# nucleus

nucleus is a self-hosted Go backend. It serves a browser administration console, operator and project-user sessions, typed collections and record CRUD, and private local object storage. REST and gRPC share authentication, project membership and policy services. The TypeScript SDK and embedded console expose the same authorized storage operations.

## Run locally

```console
go run ./cmd/nucleus init
go run ./cmd/nucleus operator enroll --config nucleus.toml
go run ./cmd/nucleus doctor
go run ./cmd/nucleus serve
```

The default REST listener is `127.0.0.1:8080` and the gRPC listener is `127.0.0.1:9090`. Check `GET /health/live` for process liveness and `GET /health/ready` for readiness. To bind either listener outside loopback, configure an HTTPS `server.public_url` and a valid `server.tls_cert_file` and `server.tls_key_file`.

SQLite is the standalone default. For a PostgreSQL installation, see the [database configuration](docs/configuration.md) and [supported PostgreSQL versions](docs/migrations/postgresql.md).

`init` creates `nucleus.toml`, applies checksummed migrations to `data/nucleus.db`, creates the Starter Project, and writes a single-use local enrollment token to `data/bootstrap.token`. It prints the enrollment file path, expiration, and reserved starter project ID. To retrieve the ID later, run `nucleus doctor --config nucleus.toml` on the server. The credential expires in 15 minutes. Running `init` again preserves the config, project and verifiable unexpired token. Relative paths resolve from the config directory. Pass `--config PATH` after `init`, `migrate`, `doctor` or `serve` to select a config.

`migrate plan` lists pending embedded migrations without applying them; `migrate` applies them. `doctor` checks the migration catalog, foreign keys and SQLite integrity. `backup` creates an offline, checksum-verified SQLite/local-storage bundle; `restore` verifies and restores it into a new isolated directory. PostgreSQL and S3 require their native backup tooling. Back up `security.key_file` separately through the protected operator process, and complete an isolated restore review before switching traffic. See the [backup and restore guide](docs/operator/backup-restore.md). `version` reports the CLI version. A fresh installation has no verified user, project membership or allow policy. Public registration is disabled pending a verification delivery adapter. Enroll the first operator locally, then open `/console/` on the configured public origin to create or adopt a project, invite users and manage policies. The default URL is `http://localhost:8080/console/`. Follow the [first project walkthrough](examples/standalone/README.md) for manual invitation delivery, role grants and a first authorized record. See the [console guide](console/README.md).

## Storage limits

Local object storage uses the following `[limits]` settings. Existing configuration files inherit the defaults when these keys are absent.

| Setting | Default | Accepted range |
| --- | ---: | ---: |
| `storage_max_object_bytes` | 67,108,864 (64 MiB) | 1 byte to 1 GiB |
| `storage_bucket_quota_bytes` | 1,073,741,824 (1 GiB) | 1 byte to 16 TiB |
| `storage_project_quota_bytes` | 4,294,967,296 (4 GiB) | 1 byte to 16 TiB |
| `storage_max_concurrent_uploads` | 4 per project | 1 to 128 |
| `storage_reservation_ttl` | `"15m"` | `"1s"` to `"24h"` |

Bucket and project quota include completed object bytes plus the expected size of active uploads. A bucket's maximum for new reservations is the lower of its saved quota and the current bucket configuration. See the [storage quota decision](docs/architecture/decisions/0010-local-storage-quotas.md).

## TypeScript SDK

A browser and Node SDK provides project sign-in, project discovery, typed collection creation, lossless record CRUD, and project-scoped bucket and object methods. See the [SDK guide and version matrix](sdk/typescript/README.md) for examples and local package installation.

## Project API

REST routes below are relative to `/v1/projects/{project_id}`. Project-scoped RPCs in `nucleus.v1` take an explicit `project_id`.

| REST | gRPC | Credentials |
| --- | --- | --- |
| `POST /auth/login` | `AuthService.Login` | Verified project user's email and password |
| `POST /auth/refresh` | `AuthService.Refresh` | Project-bound refresh token |
| `POST /auth/logout` | `Logout` | Access token owned by a user in the selected project, including users without a current role |
| `GET /auth/me` | `GetMe` | Access token and current project membership |
| `GET`, `POST /collections` | `DatabaseService.ListCollections`, `CreateCollection` | Access token, membership, action permission and policy |
| `GET`, `POST /collections/{id}/records` | `ListRecords`, `CreateRecord` | Same project authorization |
| `GET`, `PATCH`, `DELETE /collections/{id}/records/{record_id}` | `GetRecord`, `UpdateRecord`, `DeleteRecord` | Same project authorization |
| `GET`, `POST /buckets` | `StorageService.ListBuckets`, `CreateBucket` | Project membership, bucket permission and policy |
| `POST /buckets/{id}/uploads` | `StorageService.CreateUpload`, `CompleteUpload` | Object-create permission, policy, quota and bounded stream |
| `GET /buckets/{id}/objects` | `StorageService.ListObjects` | Object-read permission and policy before pagination |
| `GET`, `DELETE /buckets/{id}/objects/{object_id}` | `StorageService.GetObject`, `DeleteObject` | Concrete bucket policy; private downloads are attachment plus `nosniff` |
| `POST /buckets/{id}/objects/{object_id}/download-url` | `StorageService.CreateDownloadURL` | Short-lived, project/object-scoped signed capability |
| `GET`, `PUT /buckets/{id}/policies` | `AdminService.ListBucketPolicies`, `ReplaceBucketPolicies` | `policy.manage`, expected version and same-session password step-up |

REST login and refresh accept JSON. gRPC takes credentials in authorization metadata. Clients send a Bearer access token for subsequent calls. Updates and deletes require the record's current version, supplied as a quoted `If-Match` value in REST or `expected_version` in gRPC. A stale write returns HTTP 412 or gRPC `Aborted`. Both transports conceal foreign-project resources with a not-found response.

Collection fields support string, signed integer, fixed-precision decimal, boolean, RFC3339 timestamp, UUID, JSON and project-local record references. Collections have a 32 KiB schema limit and records have a 256 KiB data limit. List pages default to 50 and cap at 200. Follow the encrypted continuation even after an empty page. Tokens expire after 15 minutes and a restart invalidates them. Bounded typed filters operate on declared filterable fields. Timestamp predicates compare RFC3339 instants. String literals allow 1,024 UTF-8 bytes, and stored strings follow the collection schema and record size limit. REST upload bytes are streamed, size-checked and SHA-256 verified; client MIME values are ignored. Object keys are display metadata, never paths. See the [OpenAPI contract](api/openapi.yaml), [protobuf contract](api/proto/nucleus/v1/database.proto) and [gRPC client and generation notes](api/proto/README.md).

## Milestone limits

Standalone SQLite runs on a local filesystem with WAL, foreign keys, a five-second busy timeout and up to four open connections per pool. File-based configuration resolves relative paths, including TLS certificate and key paths, from the configuration directory. The read-only `doctor` command checks migration checksums and completeness, foreign keys and structural integrity. A process lock permits one active `serve`, `init` or `migrate` per canonical database path. The server drains HTTP and gRPC for up to five seconds on shutdown.

Collection index declarations are metadata in this version. The database enforces the built-in project, name, version and reference constraints. Field-level masks, public schema evolution, migration preview, export and batch writes remain open. v0.5 added single-process local object storage with configurable object/project/bucket quotas and a 64 MiB console upload cap. v0.6 adds project-scoped record-change events through authenticated, single-use WebSocket tickets and the TypeScript browser and Node SDK. v0.9 development work adds project-scoped secrets over REST and gRPC and bounded function metadata/revision management over REST and gRPC. The Node SDK provides secret metadata listing, creation, versioning and revocation; gRPC provides the same administrative operations. The Go SDK supports project-user authentication, collection/record CRUD, bucket/object operations, versioned policies, realtime subscriptions, function metadata and revision administration, and secret metadata/value-version administration. Go SDK mutations require step-up; sensitive requests do not follow redirects. Live secret lifecycle integration and full Go suite evidence are tracked in the [roadmap acceptance register](docs/compatibility/roadmap-acceptance.md). Go SDK function invocation, secret plaintext retrieval, queue APIs (not enabled by the v0.8 public contract), browser APIs and generated OpenAPI/protobuf bindings remain unavailable; storage-policy live authorization coverage and refresh coordination remain open. Standalone SQLite/local storage backup and restore and operator MFA are implemented; PostgreSQL/S3 recovery, Linux reference performance, independent security review and hosted release/attestation execution remain open. MFA release validation, broader cross-engine recovery, independent review and v1.0 acceptance are not complete. Non-root multi-architecture OCI packaging and keyless signature workflow changes are implemented locally; hosted build execution is pending. See the [Go SDK](sdk/go/README.md), [backup guide](docs/operator/backup-restore.md), [release artifact guide](docs/operator/release-artifacts.md), [operator MFA plan](docs/superpowers/plans/2026-12-10-nucleus-operator-mfa.md), [v1.0 compatibility guide](docs/compatibility/v1.0.md), [realtime protocol and limitations](docs/api/realtime.md), [v0.9 compatibility guide](docs/compatibility/v0.9.md), and [v0.6 compatibility guide](docs/compatibility/v0.6.md).

The [v0.6 realtime benchmark](docs/performance/v0.6-realtime.md) measures hub poll/delivery and connection replacement at its configured cap on a Windows development host; it is not the design's Linux reference-host load test. The [v0.5 local-storage benchmark](docs/performance/v0.5-local-storage.md) reports warm local adapter throughput and resource use on WSL; the [v0.4 Windows record benchmark](docs/performance/v0.4-standalone.md) reports warm sequential reads and updates. The [conformance suite and historical API baseline](tests/conformance/README.md) cover the standalone transports. The [v0.2 password benchmark](docs/performance/v0.2-argon2id-baseline.md) covers Argon2id hashing and verification. Linux service latency, idle RSS, startup and the design's realtime target under 100 events/s and 100 subscribers remain unmeasured.

See the [v0.5 compatibility and upgrade guide](docs/compatibility/v0.5.md) for the supported interfaces, limits and outstanding design work.

The [roadmap acceptance register](docs/compatibility/roadmap-acceptance.md) maps every phase in `design.md` section 23 to current evidence, status and remaining gates. It is a worktree status audit, not a claim of hosted CI or release acceptance.

## Development checks

```console
go fmt ./...
go test ./... -count=1
go vet ./...
go test -race ./... -count=1
git diff --check
npm ci --ignore-scripts
npm run test:sdk
npm run test:sdk-consumer
npm exec -- playwright install chromium
npm run test:console
npm run test:sdk-live
npm run test:fresh
```

The [conformance guide](tests/conformance/README.md) lists the Python terminal requirements and the commands used by CI.

See [SECURITY.md](SECURITY.md) for the trust boundary, supported releases and private reporting process.
Linux draft-release assets, checksums, SBOMs and attestation verification are described in the [release artifact guide](docs/operator/release-artifacts.md).
The non-root Linux container build and standalone volume setup are documented in the [container guide](docs/operator/container.md).
