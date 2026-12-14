# Task 6 report: v0.5 integrity gate and storage operations

## Outcome

Task 6 closes the Task 5 Unicode HTTP-header bug. The REST boundary now accepts strict RFC 8187-style `UTF-8''` percent-encoded UTF-8 display keys and validates percent escapes, UTF-8 and the 1,024-byte key bound. Existing unprefixed ASCII remains accepted. The TypeScript SDK and console use the shared encoder; invalid unpaired UTF-16 surrogates are rejected. Keys remain display metadata and do not enter filesystem paths. OpenAPI and SDK docs describe the wire format. Example: `examples/storage/README.md`.

Added a REST end-to-end restart test that creates a project bucket and object, verifies digest metadata, restarts the service, and confirms the completed bytes survive. It also simulates an orphan published blob plus staged data and verifies restart cleanup. Existing tests already cover interrupted publication, cross-project scoping, quota races, cancellation, size/digest failures, corrupt or missing blobs, malicious MIME/display metadata, policy changes/revocation, ticket expiry/restart invalidation, audit failure and retained completed blobs; no equivalent unit tests were duplicated.

## Contracts and generation

Pinned tooling was installed into `/var/tmp/nucleus-contract-tools-task6` with checksums by:

```text
scripts/ci/contract-tools.sh /var/tmp/nucleus-contract-tools-task6
```

The installed versions were protoc 36.2, buf 1.76.0 and oasdiff 1.42.0. Go plugins were protoc-gen-go v1.36.12 and protoc-gen-go-grpc 1.6.2. TypeScript SDK generation used protoc 36.2 and the repository's ts-proto plugin.

```text
python3 scripts/ci/compatibility.py 559f099b435a0411b03ef399f9c31fbafbf46518 main
```

Passed: buf lint/breaking and oasdiff found no breaking contract changes against baseline `559f099b435a0411b03ef399f9c31fbafbf46518`.

`scripts/ci/generate.sh` completed the OpenAPI and protobuf/SDK generation steps under WSL, then stopped at `npm run build:console` because WSL interpreted its CRLF script name as `build:console\r`. The same console build succeeded under Windows with `npm run build:console`. A repeat Windows build produced the same generated asset name/hash (`index-CFd9YmSj.js`). Thus generated output is stable; the combined shell script itself is not portable to this CRLF checkout in WSL.

## Verification

All listed checks passed unless explicitly noted above.

```text
gofmt -l internal/core/rest_test.go internal/core/storage_rest_test.go internal/gateway/rest/handler_test.go internal/gateway/rest/storage.go benchmarks/storage/main.go
```

No files listed. `git diff --check` passed.

Windows checks:

```text
go mod verify
go build ./internal/... ./api/... ./cmd/... ./tests/... ./console/... ./benchmarks/...
go vet ./internal/... ./api/... ./cmd/... ./tests/... ./console/... ./benchmarks/...
go test -count=1 ./internal/... ./api/... ./cmd/... ./tests/... ./console/... ./benchmarks/...
go test -race -count=1 ./internal/... ./api/... ./cmd/... ./tests/... ./console/... ./benchmarks/...
npm test -w @k18labs/nucleus
npm run build:console
npm run test:console
npm run test:sdk-consumer
npm run test:sdk-live
npm run check:licenses
npm run test:fresh
```

Go checks passed. SDK suite passed 26 tests; packed consumer and live SDK checks passed; console build passed; Chromium suite passed 10 tests including emoji, non-Latin text and literal percent in an object key; licenses and fresh CLI enrollment/starter/invitation/REST/SDK/gRPC flow passed. Fresh install required the documented Windows pseudo-terminal dependency `pywinpty==3.1.2`.

Linux WSL checks:

```text
go mod verify
go test -count=1 ./...
go build ./...
go vet ./...
go test -race -count=1 ./...
```

All passed, including storage restart and integrity tests.

The separate `scripts/ci/generate.sh` WSL console-build error is described above and was resolved by running the exact build command in Windows. No code or contract gate remains failing.

## Performance measurement

The reproducible harness is `benchmarks/storage`; exact host, settings, results and caveats are in [the measurement note](../../docs/performance/v0.5-local-storage.md). On WSL2 Ubuntu 26.04.1, Linux amd64, Go 1.27.4, ext4 virtual disk and warm cache, it measured local adapter upload and download for 1 MiB and 64 MiB payloads. Twenty samples per direction/size had zero errors. The note reports p50/p95/p99 and throughput; GNU time showed 3.63 s wall, 88% CPU and 10,424 KiB process max RSS. Per-operation Go HeapInuse (2.9–4.2 MiB) is explicitly only a proxy. WSL virtual storage is not the design reference Linux host; this does not establish application-level or production performance targets.

## Remaining findings and limits

- Deferred Task 3 Minor: startup recovery rescans historical noncompleted upload rows on every restart. It is idempotent and correct, but the recovery work grows with upload history. Consider an indexed/compacted recovery marker as a later optimization and measure before changing the schema.
- Windows physical power-loss durability remains unverified. The benchmark excludes HTTP/gRPC, TLS, SQLite, authentication, authorization, audit, network transfer, concurrency and cold-cache effects.
- Storage remains a single-node local filesystem adapter. No PostgreSQL, S3-compatible backend, malware scanning or multi-node coordination is claimed.
- Whole-branch independent review is still required before calling the v0.5 milestone complete. This report does not claim security certification or release readiness.
