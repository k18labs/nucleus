# Task 4 — gRPC transport and generated contract

Implementation commit `24b230cbd37373cdf1a6c8691fba077593df2f24` follows REST head `a0778d7` on `codex/nucleus-v0.1-foundation`. This report is a follow-up commit. The Task 5 release gate remains open.

## Design compliance and rulings

- The generated package `nucleus.v1` registers Login, Refresh, Logout and GetMe on AuthService, plus the seven DatabaseService collection and record methods. The registered service inventory is tested. Registration awaits verification delivery. The server omits reflection and all later service families.
- Each RPC takes an explicit project ID. Login uses Basic authorization metadata, Refresh uses a Bearer refresh token, and protected methods use a Bearer access token. Core provides the same auth service, SQLite-backed database service, policy repository, signed cursors and peer-IP login limiter to both transports. Each protected call revalidates access and resolves live project membership.
- Envelopes, timestamps, versions and list responses are protobuf messages. The dynamic schema, data and filter AST use UTF-8 JSON bytes so large integers and schema constraints retain precision. Optional limits, cursors, filters and expected versions preserve field presence. Both transports use the same strict object decoding, page binding, service authorization and domain error mapping.
- Interceptors bound the dispatched call to 30 seconds, enforce protobuf size, resolve identity and scope, map safe errors and emit operation, outcome, duration, generated request ID and resolved project ID. gRPC-Go additionally enforces message size before decoding, a 16 KiB HTTP/2 header-list limit and a five-second connection handshake timeout. Application telemetry contains no credentials or request bodies.
- Both listeners validate transport security before database setup, recheck the actual cleartext socket address, and share a shutdown lifecycle. A public gRPC listener requires an HTTPS public URL and a loadable certificate/key. The TLS integration test connects to both public binds, trusts the fixture certificate and verifies cleartext gRPC fails.
- Protoc v36.2, protoc-gen-go v1.36.12, protoc-gen-go-grpc v1.6.2, gRPC-Go v1.85.0 and protobuf Go runtime v1.36.12 are pinned as specified. The official Windows compiler archive matched SHA-256 `f0c128dc0d8492eceece83bb459a4c0e316764b929ffbf1aa416357fd644edd3`. Generated headers record compiler version `v7.36.2`, while the compiler reports `libprotoc 36.2`. Pinned generation reproduced both checked-in outputs.

## Changed files

- `api/proto/README.md`
- `api/proto/generate.ps1`
- `api/proto/nucleus/v1/database.pb.go`
- `api/proto/nucleus/v1/database.proto`
- `api/proto/nucleus/v1/database_grpc.pb.go`
- `cmd/nucleus/main.go`
- `cmd/nucleus/main_test.go`
- `docs/superpowers/plans/2026-12-09-nucleus-v0.3-database-api.md`
- `go.mod`
- `go.sum`
- `internal/config/config.go`
- `internal/core/app.go`
- `internal/core/app_test.go`
- `internal/core/grpc_parity_test.go`
- `internal/core/grpc_test.go`
- `internal/core/rest_tls_test.go`
- `internal/gateway/errors.go`
- `internal/gateway/grpc/auth.go`
- `internal/gateway/grpc/database.go`
- `internal/gateway/grpc/server.go`
- `internal/gateway/grpc/server_test.go`
- `internal/gateway/guards.go`
- `internal/gateway/json.go`
- `internal/gateway/page.go`
- `internal/gateway/rest/database.go`
- `internal/gateway/rest/handler.go`
- `.superpowers/sdd/2026-12-09-nucleus-v0.3-database-api/task-4-report.md` records verification.

## Verification

Windows amd64, Go 1.27.4. All completed checks below exited 0.

### Failing test before implementation

`go test ./internal/core -run TestGRPCProjectAuthAndRecords -count=1` exited 1 before code generation.

```text
# github.com/k18labs/nucleus/internal/core
internal\core\grpc_test.go:9:2: no required module provides package github.com/k18labs/nucleus/api/proto/nucleus/v1; to add it:
	go get github.com/k18labs/nucleus/api/proto/nucleus/v1
FAIL	github.com/k18labs/nucleus/internal/core [setup failed]
FAIL
```

### `go test ./internal/gateway/... ./internal/core -count=1`

```text
ok  	github.com/k18labs/nucleus/internal/gateway	0.070s
ok  	github.com/k18labs/nucleus/internal/gateway/grpc	0.454s
ok  	github.com/k18labs/nucleus/internal/gateway/rest	0.530s
ok  	github.com/k18labs/nucleus/internal/core	6.437s
```

### `go test ./... -count=1`

```text
?   	github.com/k18labs/nucleus/api/proto/nucleus/v1	[no test files]
ok  	github.com/k18labs/nucleus/cmd/nucleus	1.014s
ok  	github.com/k18labs/nucleus/internal/audit	0.340s
ok  	github.com/k18labs/nucleus/internal/auth	5.269s
ok  	github.com/k18labs/nucleus/internal/bootstrap	1.719s
ok  	github.com/k18labs/nucleus/internal/config	0.360s
ok  	github.com/k18labs/nucleus/internal/core	5.917s
ok  	github.com/k18labs/nucleus/internal/database	1.626s
ok  	github.com/k18labs/nucleus/internal/gateway	0.088s
ok  	github.com/k18labs/nucleus/internal/gateway/grpc	0.250s
ok  	github.com/k18labs/nucleus/internal/gateway/rest	0.153s
ok  	github.com/k18labs/nucleus/internal/identity	0.053s
ok  	github.com/k18labs/nucleus/internal/persistence/sqlite	0.584s
ok  	github.com/k18labs/nucleus/internal/policy	0.450s
ok  	github.com/k18labs/nucleus/internal/projects	0.322s
```

### `go test -race ./... -count=1`

```text
?   	github.com/k18labs/nucleus/api/proto/nucleus/v1	[no test files]
ok  	github.com/k18labs/nucleus/cmd/nucleus	2.026s
ok  	github.com/k18labs/nucleus/internal/audit	1.802s
ok  	github.com/k18labs/nucleus/internal/auth	5.321s
ok  	github.com/k18labs/nucleus/internal/bootstrap	2.411s
ok  	github.com/k18labs/nucleus/internal/config	1.239s
ok  	github.com/k18labs/nucleus/internal/core	7.135s
ok  	github.com/k18labs/nucleus/internal/database	3.912s
ok  	github.com/k18labs/nucleus/internal/gateway	1.212s
ok  	github.com/k18labs/nucleus/internal/gateway/grpc	1.295s
ok  	github.com/k18labs/nucleus/internal/gateway/rest	1.231s
ok  	github.com/k18labs/nucleus/internal/identity	1.110s
ok  	github.com/k18labs/nucleus/internal/persistence/sqlite	1.942s
ok  	github.com/k18labs/nucleus/internal/policy	1.512s
ok  	github.com/k18labs/nucleus/internal/projects	1.233s
```

### `go vet ./...`

Exit 0 with empty output.

### `gofmt -l api/proto internal cmd`

Exit 0 with empty output.

### `git diff --check a0778d7..24b230c`

Exit 0 with empty output.

### `go mod verify`

```text
all modules verified
```

### Regeneration

With the pinned compiler and plugins first on PATH, `./api/proto/generate.ps1` exited 0 with empty output. `git diff --exit-code -- api/proto/nucleus/v1` exited 0. Git printed its Windows line-ending notices for the two generated Go files. Before and after SHA-256 hashes were identical.

```text
E2471CFEEDBA8F4C330E34DDA81FD226035D73A50B221BD97B2AAF58EB0087F2  database.pb.go
F77D74C9844C9A7859B5C12D521ACD33208C20956A257C112D67FB04D6C784B3  database_grpc.pb.go
```

## Self-review and remaining decisions

The parity matrix exercises all seven database operations through the generated gRPC contract and REST routes. It checks missing authentication, concealed projects, role and policy denial, successful operations, stale mutations and immediate membership revocation. Foreign collection and record IDs are tested under an authorized local project. Further generated-client tests cover credential rotation, logout, strict JSON, precise 64-bit data and cross-transport continuation of a filtered list. The wire tests cover request size, duplicate authorization metadata and a shared login budget.

HTTP/2 framing, oversize messages and decoding failures can end before unary dispatch, so those failures may lack the application request ID. Clients expecting multi-megabyte list responses can select a smaller page or set the client's receive-size limit. Later SDKs still need a page-size and response-budget default. The milestone-wide independent review and conformance gate belong to Task 5.
