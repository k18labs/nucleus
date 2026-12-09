# v0.3 Task 3 REST transport and contract

The implementation commit is `2c44ac5310c5af16d80ddfceefdceca5c60dfa5c`, based on `7779a06`. This slice serves four project authentication operations, two collection operations, and five record operations through the existing services. The HTTP contract also describes the existing liveness and readiness probes.

## Files

| Files | Change |
| --- | --- |
| `api/openapi.yaml` | OpenAPI 3.1 paths, credentials, parameters, request and response schemas, typed filters, status codes and error envelopes |
| `internal/gateway/rest/handler.go`, `internal/gateway/rest/database.go` | HTTP routing, body limits, input decoding, authentication, pagination, conditional writes, responses and error handling |
| `internal/gateway/guards.go` | Shared deadline, authenticated cursors and per-peer login limiter |
| `internal/core/app.go`, `internal/config/config.go` | Startup validation, TLS, shared services and REST wiring |
| `internal/auth/service.go`, `internal/auth/users.go` | Project binding during refresh and generic failed-login behavior for unknown projects |
| `internal/database/records.go`, `internal/database/service.go`, `internal/database/sqlite_repository.go` | Policy-aware collection keysets and typed stale-version conflicts |
| `internal/policy/policy.go` | Export of the bounded AST decoder for use before collection fields are known |
| `internal/core/rest_test.go`, `internal/core/rest_tls_test.go`, `internal/core/openapi_test.go`, `internal/gateway/guards_test.go`, `internal/gateway/rest/handler_test.go`, `go.mod` | Integration, contract, TLS, cursor, limiter, chunked size and deadline coverage. Contract tests use the YAML parser version already in go.sum. |

## Design compliance and transport rulings

- Login authenticates a verified project user. Refresh accepts the refresh token in a JSON body. Protected operations accept one Bearer access token, validate it, and resolve current project membership for that request. Logout revokes that access session. Registration has no enabled route because verification delivery is absent. Platform enrollment and operator login remain separate from project login.
- `auth.Service.RefreshProject(ctx, projectID, rawToken)` checks the stored project in the refresh transaction before rotation, replay revocation or issuing credentials. Existing internal `Refresh` callers retain their original behavior. An anonymous login against an absent project produces the same 401 as a login with unknown credentials in an existing project. The former writes an anonymous platform audit event.
- Responses use snake_case, UTC timestamps, and server-created opaque identifiers. The flat JSON error document contains `code`, a fixed safe `message`, and a generated `request_id` also present in `X-Request-ID`. Scope denial and absent scoped resources return 404/NOT_FOUND. Policy denial returns 403/PERMISSION_DENIED. Invalid input returns 400/INVALID_ARGUMENT and unavailable dependencies return 503/UNAVAILABLE. Quota exhaustion returns 429/RESOURCE_EXHAUSTED. An oversized request body returns 413/RESOURCE_EXHAUSTED.
- Create returns 201, PATCH returns 200, and delete and logout return 204 with empty bodies. Record reads and writes returning a representation include its quoted version in `ETag`. PATCH and DELETE require exactly one strongly quoted positive signed 64-bit decimal version. Stale versions return 412/ABORTED, while other conflicts return 409/ABORTED. `database.ErrStaleVersion` wraps `ErrConflict` so existing service callers can continue testing the broader class.
- The login limiter admits five requests per normalized socket-peer IP per UTC minute. A full table of 4096 distinct IPs rejects new sources until the next minute. Oversized and malformed login attempts count. Forwarded headers do not affect the key. Each REST request has a 30-second context deadline. The server also bounds socket reads and writes to 30 seconds and header reads to five seconds. The configured byte limit covers known and unknown body lengths.
- Non-loopback HTTP requires an HTTPS public URL and a loadable matching PEM certificate and key. The leaf must be within its validity period. The server loads the certificate before binding and serves TLS 1.2 or newer. Configuration keys are `server.tls_cert_file` and `server.tls_key_file`. A cleartext listener's actual bound address is checked for loopback. Client trust and hostname verification still follow normal TLS validation.
- Cursors contain unpadded base64url JSON and an HMAC-SHA-256 signature under a random 32-byte key generated at server startup. They bind project, principal type and ID, escaped resource path, SHA-256 of the exact decoded filter bytes, effective limit, last scanned UTC timestamp and ID, and a 15-minute expiration. Tokens over 4096 bytes are invalid. Restart invalidates outstanding tokens. A terminal page returns a JSON null `next_cursor`.
- Lists default to 50 and cap larger positive limits at 200. Explicit zero, negative, repeated, empty and unknown list parameters are invalid. Only record lists accept a filter. Its unpadded base64url JSON is limited to 16 KiB of decoded input. The policy parser checks the AST shape and limits, and the database service validates field types against the collection. Equivalent expressions with different wire bytes form different cursor queries.
- `database.Service.ListCollectionsPage(ctx, scope, afterCreatedAt, afterID, limit)` returns `([]Collection, time.Time, string, bool, error)`. SQLite applies project and rule ID predicates before the keyset page limit and reads at most one lookahead row. Collection ordering uses `(created_at,id)`. The previous list method delegates to its first page. Record listing retains the 1000-candidate scan budget and continuation.
- Task 4 can share the auth and database services, one `gateway.Cursors`, one `gateway.LoginLimiter`, and the `gateway.HandlerTimeout` constant across listeners. The gRPC transport and cross-transport release gate belong to later tasks. This report records implementation verification and self-review. Independent review is tracked by the parent task.

## Verification

The initial REST integration run failed at the missing route boundary.

```text
go test ./internal/core -run '^TestREST' -count=1
--- FAIL: TestRESTGuards (0.04s)
    rest_test.go:60: GET /v1/projects/alpha/auth/me returned 404, want 401
--- FAIL: TestRESTAuthAndIsolation (0.02s)
    rest_test.go:67: POST /v1/projects/alpha/auth/login returned 404, want 200
--- FAIL: TestRESTRecordContractAndPaging (0.03s)
    rest_test.go:80: POST /v1/projects/alpha/auth/login returned 404, want 200
FAIL
FAIL	github.com/k18labs/nucleus/internal/core	0.234s
FAIL
```

Additional red runs caught unknown TLS configuration keys, the absent OpenAPI artifact, a 503 on login to an unknown project, oversized requests bypassing the login counter, and cursor expiry rounded down to whole seconds. The final focused run covers all enabled successes against the checked-in contract, scoped credential rotation, credential revocation, project concealment, policy changes, role removal, pagination after hidden collections, typed filtering, conditional writes, listener TLS and transport bounds.

```text
go test ./internal/gateway/... ./internal/auth ./internal/database ./internal/config ./internal/core -count=1
ok  	github.com/k18labs/nucleus/internal/gateway	0.054s
ok  	github.com/k18labs/nucleus/internal/gateway/rest	0.216s
ok  	github.com/k18labs/nucleus/internal/auth	2.140s
ok  	github.com/k18labs/nucleus/internal/database	1.047s
ok  	github.com/k18labs/nucleus/internal/config	0.148s
ok  	github.com/k18labs/nucleus/internal/core	2.246s
```

```text
go test ./... -count=1
ok  	github.com/k18labs/nucleus/cmd/nucleus	0.417s
ok  	github.com/k18labs/nucleus/internal/audit	0.601s
ok  	github.com/k18labs/nucleus/internal/auth	1.555s
ok  	github.com/k18labs/nucleus/internal/bootstrap	0.392s
ok  	github.com/k18labs/nucleus/internal/config	0.117s
ok  	github.com/k18labs/nucleus/internal/core	2.182s
ok  	github.com/k18labs/nucleus/internal/database	0.817s
ok  	github.com/k18labs/nucleus/internal/gateway	0.123s
ok  	github.com/k18labs/nucleus/internal/gateway/rest	0.197s
ok  	github.com/k18labs/nucleus/internal/identity	0.142s
ok  	github.com/k18labs/nucleus/internal/persistence/sqlite	0.421s
ok  	github.com/k18labs/nucleus/internal/policy	0.405s
ok  	github.com/k18labs/nucleus/internal/projects	0.210s
```

`go vet ./...`, `gofmt -l internal/gateway internal/core internal/auth internal/database internal/config internal/policy`, and `git diff --cached --check` each exited 0 with empty output. The staged diff and route-to-service wiring were reviewed before committing. No push or publication was performed.

## Independent review fix round 1

Implementation commit `2fd2c34764de589078ad4d511396f60de8dec9d3` resolves both Important findings.

### Policy store outages

SQLite marks invalid stored rules with `policy.ErrInvalidRules`. The database service continues to deny operations when the rule set is malformed, exceeds policy bounds, or contains no matching allow. A failed policy query now returns `database.ErrUnavailable` with its underlying cause. REST's existing dependency mapping returns a generic 503/UNAVAILABLE and the service stops before reading or mutating the requested collection.

The HTTP regression authenticates and reads collections successfully, makes only the policy table unavailable in a temporary database, and confirms that identity resolution still succeeds. Creating a collection returns 503 with safe error fields. Restoring the table and listing collections confirms the write never happened. The service regression checks that a canceled policy query returns zero items and preserves both its cause and the typed dependency error.

### Health probe methods

Both health endpoints accept GET. Other methods receive HTTP 405 and `Allow: GET` before the handler evaluates probe status. Tests check HEAD, POST, DELETE, and OPTIONS on both endpoints as well as the existing successful GET contract.

### Verification

The initial focused run reproduced the 403 on an authenticated write during the policy outage and 200 for all eight unsupported method/endpoint pairs. The final commands and output follow.

```text
go test ./internal/database ./internal/core ./internal/policy -run '^(TestServicePreservesPolicyReadFailure|TestOversizedStoredRuleDisablesEntireAction|TestRESTPolicyStoreOutageAfterAuthentication|TestHealthProbesRejectUndocumentedMethods|TestOpenAPIResponsesMatchServedRoutes|TestSQLiteRulesScopedBoundedAndValidated)$' -count=1
ok  	github.com/k18labs/nucleus/internal/database	0.415s
ok  	github.com/k18labs/nucleus/internal/core	1.313s
ok  	github.com/k18labs/nucleus/internal/policy	0.681s
```

```text
go test ./... -count=1
ok  	github.com/k18labs/nucleus/cmd/nucleus	0.655s
ok  	github.com/k18labs/nucleus/internal/audit	0.675s
ok  	github.com/k18labs/nucleus/internal/auth	1.495s
ok  	github.com/k18labs/nucleus/internal/bootstrap	0.762s
ok  	github.com/k18labs/nucleus/internal/config	0.105s
ok  	github.com/k18labs/nucleus/internal/core	1.729s
ok  	github.com/k18labs/nucleus/internal/database	0.955s
ok  	github.com/k18labs/nucleus/internal/gateway	0.058s
ok  	github.com/k18labs/nucleus/internal/gateway/rest	0.131s
ok  	github.com/k18labs/nucleus/internal/identity	0.090s
ok  	github.com/k18labs/nucleus/internal/persistence/sqlite	0.243s
ok  	github.com/k18labs/nucleus/internal/policy	0.293s
ok  	github.com/k18labs/nucleus/internal/projects	0.150s
```

`go vet ./...` and the whitespace check exited 0 with empty output. Self-review covered policy validation and availability classifications, error redaction, fail-closed write behavior, and method dispatch on both probes. The Minor OpenAPI filter-schema finding remains scheduled for Task 5 conformance.
