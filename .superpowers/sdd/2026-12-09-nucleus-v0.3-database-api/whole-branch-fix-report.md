# Whole-branch fix report

Reviewed base `927de24` on `codex/nucleus-v0.1-foundation`. The eight review findings were addressed in a single local fix wave. Independent scoped re-review remains pending.

## Findings and fixes

| Severity | Finding | Behavior and regression coverage |
| --- | --- | --- |
| Critical | Timestamp ordering | `TestTypedRecordPredicates` checks policies on point reads and lists, plus record filters. A whole second precedes its fractional part, .12 precedes .123, and equivalent instants with different offsets match membership. Two timestamp fields compare by instant. The collection schema binds existing string wire literals to RFC3339 instants. |
| Important | Stored values and AST literal budget | The policy validator applies the 1,024-byte limit to literals. Stored record data uses the schema and 256 KiB record bound. `TestTypedRecordPredicates` covers a 2,048-byte string used in both a policy and a filter. `TestInvalidStoredRecordFailsClosed` exercises a wrong type, a forbidden null and a missing required field on both the list and point-read paths. Invalid stored data returns a server error. An absent optional operand remains a non-match. |
| Important | Failed refresh audit volume | The REST and gRPC guards share a fixed-minute refresh budget of five attempts per TCP peer and at most 4,096 tracked peers. Login has an independent budget. Excess requests receive HTTP 429 or gRPC ResourceExhausted before acquiring a SQLite writer or appending an event. This admission limit also applies to valid credentials until the next window. `TestSharedRefreshBudgetBoundsAuditWrites` uses both listeners, different forwarded headers, malformed and well-formed unknown tokens, a counted audit table, controlled rollover, successful rotation and family revocation on replay. |
| Important | Relative TLS paths | The configuration loader resolves all local paths from the configuration file directory before validation. `TestConfigSelectsItsOwnTLSFiles` runs the CLI with a configuration outside its working directory and compares the selected certificate bytes when a different valid pair has identical filenames in the working directory. |
| Important | Collection creation audit | The repository appends project, actor, action, target type and collection ID, outcome and server request ID in the collection transaction. The event contains no schema or collection name. `TestCreateCollectionAuditTransaction` injects an audit insertion failure and verifies rollback. `TestCollectionAuditUsesTransportRequestID` verifies correlation on both protocols. Existing append-only audit rows restrict project deletion. The migration test still exercises cascading references for historical projects without audit rows. |
| Important | Read-only doctor | The diagnostic shares the migration checksum and ordering validator, requires the complete embedded catalog and inspects existing foreign-key violations. `TestDoctorRejectsCatalogAndReferenceDamage` verifies failure for changed checksums, unknown versions, pending versions and a broken reference. It verifies the fixture damage remains present after each check. |
| Minor | OpenAPI literals and unique metadata | `TestOpenAPIFilterOperandsMatchHandler` checks signed int64 endpoints, values immediately outside them, and ASCII and multibyte string bounds. JSON Schema maxLength counts characters. The contract publishes the byte limit and the named `nucleus-filter-string` format for validators supporting custom formats. Index `unique` is a declaration stored as metadata in this SQLite release. |
| Minor | CLI development version | `TestRunHelpVersionAndUnknownCommand` requires `nucleus 0.3.0-dev`. |

## Query and route review

Collection insertion and reference-target verification use the verified project scope. The new audit insert uses the same transaction and that same scope. The collection and record list/read queries bind the project and record queries bind the collection. Keyset continuation and optimistic mutation predicates retain those bounds. Read and write rules are loaded by project, resource type and action. Existing/proposed update checks and stored-data validation use the selected collection schema. Neither filters nor timestamp comparison generate SQL.

REST and gRPC expose Login, Refresh, Logout, current identity, collection create/list and record create/list/get/update/delete. The two credential-issuance endpoints authenticate their own inputs. Both apply actual-peer admission before database activity. The other nine operations resolve access credentials and live project membership. Data operations also require permission and policy. Refresh hash lookup discovers the owning session, verifies its project before mutation, and constrains family revocation by project and principal. Read-only diagnostic queries inspect the installation catalog and references locally. Only liveness and readiness probes are anonymous status routes. The standard-library AES-GCM cursor implementation and key lifecycle are unchanged.

## Regression evidence

The first focused run failed all eight findings. An initial full-suite run also found that a pagination fixture assumed distinct creation times and a historical cascade assertion now encountered the audit retention constraint. Paging fixtures now set their order explicitly. The repository test checks retention for an audited project and the migration test checks cascading references for an unaudited project. Validation used Go 1.27.4 on Windows amd64 with CGO enabled.

### `go test ./cmd/nucleus ./internal/core ./internal/database -run 'Test(ConfigSelectsItsOwnTLSFiles|DoctorRejectsCatalogAndReferenceDamage|RunHelpVersionAndUnknownCommand|SharedRefreshBudgetBoundsAuditWrites|OpenAPIFilterOperandsMatchHandler|TypedRecordPredicates|InvalidStoredRecordFailsClosed|CreateCollectionAuditTransaction)$' -count=1`

Exit 1.

```text
--- FAIL: TestRunHelpVersionAndUnknownCommand (0.00s)
    main_test.go:40: version stdout="nucleus 0.1.0\n" stderr=""
--- FAIL: TestDoctorRejectsCatalogAndReferenceDamage (0.04s)
    --- FAIL: TestDoctorRejectsCatalogAndReferenceDamage/checksum (0.01s)
        main_test.go:267: doctor returned 0 "doctor: ok\n" ""
    --- FAIL: TestDoctorRejectsCatalogAndReferenceDamage/unknown (0.01s)
        main_test.go:267: doctor returned 0 "doctor: ok\n" ""
    --- FAIL: TestDoctorRejectsCatalogAndReferenceDamage/pending (0.01s)
        main_test.go:267: doctor returned 0 "doctor: ok\n" ""
    --- FAIL: TestDoctorRejectsCatalogAndReferenceDamage/reference (0.01s)
        main_test.go:267: doctor returned 0 "doctor: ok\n" ""
--- FAIL: TestConfigSelectsItsOwnTLSFiles (0.00s)
    main_test.go:292: migrate: nucleus: load config "C:\\Users\\imattas\\AppData\\Local\\Temp\\TestConfigSelectsItsOwnTLSFiles1261032683\\002\\server.toml": load listener certificate and key: open cert.pem: The system cannot find the file specified.
    main_test.go:297: listener selected the cwd certificate
FAIL
FAIL	github.com/k18labs/nucleus/cmd/nucleus	0.185s
--- FAIL: TestSharedRefreshBudgetBoundsAuditWrites (5.07s)
    grpc_test.go:267: REST refresh status 401, want 429
    grpc_test.go:268: got rpc error: code = Unauthenticated desc = Authentication required., want ResourceExhausted
    grpc_test.go:35: context deadline exceeded
--- FAIL: TestOpenAPIFilterOperandsMatchHandler (0.07s)
    --- FAIL: TestOpenAPIFilterOperandsMatchHandler/below_signed_minimum (0.00s)
        openapi_test.go:254: OpenAPI valid=true, want false: <nil>
    --- FAIL: TestOpenAPIFilterOperandsMatchHandler/above_signed_maximum (0.00s)
        openapi_test.go:254: OpenAPI valid=true, want false: <nil>
    --- FAIL: TestOpenAPIFilterOperandsMatchHandler/long_string (0.00s)
        openapi_test.go:254: OpenAPI valid=true, want false: <nil>
FAIL
FAIL	github.com/k18labs/nucleus/internal/core	5.301s
--- FAIL: TestTypedRecordPredicates (0.12s)
    --- FAIL: TestTypedRecordPredicates/policy/whole_before_fraction (0.01s)
        service_test.go:504: listed 1 rows, want match false: <nil>
        service_test.go:507: point read: <nil>, want allow false
    --- FAIL: TestTypedRecordPredicates/policy/fraction_after_whole (0.01s)
        service_test.go:504: listed 0 rows, want match true: <nil>
        service_test.go:507: point read: database access denied, want allow true
    --- FAIL: TestTypedRecordPredicates/policy/fraction_prefixes (0.01s)
        service_test.go:504: listed 0 rows, want match true: <nil>
        service_test.go:507: point read: database access denied, want allow true
    --- FAIL: TestTypedRecordPredicates/policy/same_instant_membership (0.01s)
        service_test.go:504: listed 0 rows, want match true: <nil>
        service_test.go:507: point read: database access denied, want allow true
    --- FAIL: TestTypedRecordPredicates/policy/two_timestamp_fields (0.01s)
        service_test.go:504: listed 1 rows, want match false: <nil>
        service_test.go:507: point read: <nil>, want allow false
    --- FAIL: TestTypedRecordPredicates/policy/long_stored_string (0.01s)
        service_test.go:504: listed 0 rows, want match true: database access denied
        service_test.go:507: point read: database access denied, want allow true
    --- FAIL: TestTypedRecordPredicates/filter/whole_before_fraction (0.01s)
        service_test.go:504: listed 1 rows, want match false: <nil>
    --- FAIL: TestTypedRecordPredicates/filter/fraction_after_whole (0.01s)
        service_test.go:504: listed 0 rows, want match true: <nil>
    --- FAIL: TestTypedRecordPredicates/filter/fraction_prefixes (0.01s)
        service_test.go:504: listed 0 rows, want match true: <nil>
    --- FAIL: TestTypedRecordPredicates/filter/same_instant_membership (0.01s)
        service_test.go:504: listed 0 rows, want match true: <nil>
    --- FAIL: TestTypedRecordPredicates/filter/two_timestamp_fields (0.01s)
        service_test.go:504: listed 1 rows, want match false: <nil>
    --- FAIL: TestTypedRecordPredicates/filter/long_stored_string (0.01s)
        service_test.go:504: listed 0 rows, want match true: <nil>
--- FAIL: TestInvalidStoredRecordFailsClosed (0.01s)
    service_test.go:529: stored {"v":123} returned 0 rows, error json: cannot unmarshal number into Go value of type string
    service_test.go:530: stored {"v":123} point read: <nil>
    service_test.go:529: stored {"v":null} returned 0 rows, error <nil>
    service_test.go:530: stored {"v":null} point read: <nil>
    service_test.go:529: stored {} returned 0 rows, error <nil>
    service_test.go:530: stored {} point read: <nil>
    service_test.go:529: stored {"v":123} returned 0 rows, error database access denied
    service_test.go:530: stored {"v":123} point read: database access denied
    service_test.go:529: stored {"v":null} returned 0 rows, error <nil>
    service_test.go:530: stored {"v":null} point read: database access denied
    service_test.go:529: stored {} returned 0 rows, error <nil>
    service_test.go:530: stored {} point read: database access denied
--- FAIL: TestCreateCollectionAuditTransaction (0.01s)
    service_test.go:543: audit rows=0: <nil>
    service_test.go:545: expected audit failure
    service_test.go:546: rolled-back collections=1: <nil>
FAIL
FAIL	github.com/k18labs/nucleus/internal/database	0.216s
FAIL
```

### `go test ./internal/core -run 'Test(CollectionAuditUsesTransportRequestID|OpenAPIFilterOperandsMatchHandler)$' -count=1`

Exit 1.

```text
--- FAIL: TestCollectionAuditUsesTransportRequestID (0.15s)
    grpc_test.go:311: stored request id "08438376-b9db-48ef-babe-c320f0643ad5", transport "f21f1db4-7351-461c-973b-56e14c82f675": <nil>
    grpc_test.go:317: stored request id "745c4af7-297a-4fd2-90e8-aa9d7784263e", transport "50815285-743e-4471-a915-f51afb0dded5": <nil>
--- FAIL: TestOpenAPIFilterOperandsMatchHandler (0.16s)
    --- FAIL: TestOpenAPIFilterOperandsMatchHandler/over_multibyte_boundary (0.00s)
        openapi_test.go:262: OpenAPI valid=true, want false: <nil>
FAIL
FAIL	github.com/k18labs/nucleus/internal/core	0.458s
FAIL
```

## Final gates

### `gofmt -w .`

Exit 0. No output.

### `go test ./cmd/nucleus ./internal/core ./internal/database ./internal/persistence/sqlite -run 'Test(ConfigSelectsItsOwnTLSFiles|DoctorRejectsCatalogAndReferenceDamage|RunHelpVersionAndUnknownCommand|SharedRefreshBudgetBoundsAuditWrites|OpenAPIFilterOperandsMatchHandler|TypedRecordPredicates|InvalidStoredRecordFailsClosed|CreateCollectionAuditTransaction|CollectionAuditUsesTransportRequestID|RecordReferencesAreScopedAndUpdatedAtomically|DatabaseMigrationEnforcesProjectCompositeKeys|RESTRecordContractAndPaging|GRPCPaginationAndExactJSON)$' -count=1`

Exit 0.

```text
ok  	github.com/k18labs/nucleus/cmd/nucleus	0.206s
ok  	github.com/k18labs/nucleus/internal/core	0.600s
ok  	github.com/k18labs/nucleus/internal/database	0.260s
ok  	github.com/k18labs/nucleus/internal/persistence/sqlite	0.078s
```

### `gofmt -l .`

Exit 0. No output.

### `go test ./... -count=1`

Exit 0.

```text
?   	github.com/k18labs/nucleus/api/proto/nucleus/v1	[no test files]
ok  	github.com/k18labs/nucleus/cmd/nucleus	0.555s
ok  	github.com/k18labs/nucleus/internal/audit	0.280s
ok  	github.com/k18labs/nucleus/internal/auth	8.834s
ok  	github.com/k18labs/nucleus/internal/bootstrap	4.245s
ok  	github.com/k18labs/nucleus/internal/config	0.124s
ok  	github.com/k18labs/nucleus/internal/core	9.855s
ok  	github.com/k18labs/nucleus/internal/database	7.474s
ok  	github.com/k18labs/nucleus/internal/gateway	0.122s
ok  	github.com/k18labs/nucleus/internal/gateway/grpc	0.224s
ok  	github.com/k18labs/nucleus/internal/gateway/rest	0.141s
ok  	github.com/k18labs/nucleus/internal/identity	0.049s
ok  	github.com/k18labs/nucleus/internal/persistence/sqlite	2.714s
ok  	github.com/k18labs/nucleus/internal/policy	2.946s
ok  	github.com/k18labs/nucleus/internal/projects	1.075s
?   	github.com/k18labs/nucleus/internal/scalar	[no test files]
ok  	github.com/k18labs/nucleus/tests/conformance	2.974s
```

### `go vet ./...`

Exit 0. No output.

### `go test -race ./... -count=1`

Exit 0.

```text
?   	github.com/k18labs/nucleus/api/proto/nucleus/v1	[no test files]
ok  	github.com/k18labs/nucleus/cmd/nucleus	3.283s
ok  	github.com/k18labs/nucleus/internal/audit	2.077s
ok  	github.com/k18labs/nucleus/internal/auth	6.258s
ok  	github.com/k18labs/nucleus/internal/bootstrap	2.717s
ok  	github.com/k18labs/nucleus/internal/config	1.137s
ok  	github.com/k18labs/nucleus/internal/core	9.509s
ok  	github.com/k18labs/nucleus/internal/database	7.057s
ok  	github.com/k18labs/nucleus/internal/gateway	1.193s
ok  	github.com/k18labs/nucleus/internal/gateway/grpc	1.297s
ok  	github.com/k18labs/nucleus/internal/gateway/rest	1.253s
ok  	github.com/k18labs/nucleus/internal/identity	1.099s
ok  	github.com/k18labs/nucleus/internal/persistence/sqlite	1.868s
ok  	github.com/k18labs/nucleus/internal/policy	1.994s
ok  	github.com/k18labs/nucleus/internal/projects	1.394s
?   	github.com/k18labs/nucleus/internal/scalar	[no test files]
ok  	github.com/k18labs/nucleus/tests/conformance	2.658s
```

### `git diff --check`

Exit 0. No output.

### `git diff --cached --check`

Exit 0. No output.
