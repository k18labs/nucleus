# Task 4 report: REST and gRPC transport contracts

## Implementation

- Added REST bucket listing/creation, bounded streamed uploads, authorized object pages, private object downloads/deletes, signed GET capabilities, and versioned bucket policy GET/PUT.
- Added the `StorageService` protobuf contract with client-streaming upload and server-streaming download, plus bucket policy methods on `AdminService`. Generated Go and TypeScript bindings and OpenAPI paths/schemas are checked in.
- Wired transports to the Task 3 storage/admin services only. Uploads authorize before reading the body, enforce configured size and digest checks, and keep request MIME and display key out of storage paths. Private downloads use fixed binary/attachment/nosniff headers.
- Added parity and security tests for auth and project boundaries, bounded streaming, cancellation cleanup, size/digest mismatch, safe headers, signed access, policies, and mapped errors.
- Stream interceptor adds request IDs and audit logging. Existing gRPC status errors are preserved when mapped, so stream auth failures keep their public status.

## Verification

Commands ran from the repository root on Windows. All listed commands exited 0.

```text
go test -race -count=1 ./internal/gateway/... ./internal/core
ok github.com/k18labs/nucleus/internal/gateway
ok github.com/k18labs/nucleus/internal/gateway/grpc
ok github.com/k18labs/nucleus/internal/gateway/rest
ok github.com/k18labs/nucleus/internal/core

go test -count=1 ./internal/... ./api/... ./cmd/... ./tests/... ./console/...
All Go packages passed; internal/scalar, api/proto/nucleus/v1, and console have no test files.

go test -race -count=1 ./internal/... ./api/... ./cmd/... ./tests/... ./console/...
All Go packages passed; internal/scalar, api/proto/nucleus/v1, and console have no test files.

go vet ./internal/... ./api/... ./cmd/... ./tests/... ./console/...
No diagnostics.

npm run test:sdk
TypeScript build passed; 19 tests passed.

npm run build:console
Vite production build passed.

python scripts/ci/test_compatibility.py -v
7 tests passed.
```

The Go `./...` wildcard form is not usable in this PowerShell environment (`pattern ./...: The filename...`); explicit package groups above cover the Go source packages.

## Contract tooling and limitations

- `api/generate_storage_openapi.py` and the protobuf generator are wired into `scripts/ci/generate.sh`; the OpenAPI and protobuf/SDK outputs were generated with the pinned tool versions documented in `api/proto/README.md`.
- Automated external compatibility commands could not run because `oasdiff` and `buf` are not installed. `python scripts/ci/compatibility.py 559f099b435a0411b03ef399f9c31fbafbf46518 main` stopped with `FileNotFoundError` for `oasdiff`. The protocol additions are additive by inspection, but those external checks are not claimed as passing.
- No throughput/latency benchmark was run. Uploads/downloads use bounded streaming buffers and the configured object limit; measured performance results are therefore unavailable.
- TypeScript SDK bindings are generated. Dedicated convenience wrappers and console storage-browser UI remain outside Task 4 and are planned for the following task.
