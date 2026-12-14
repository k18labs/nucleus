# Standalone REST and gRPC conformance

Run `go test ./tests/conformance -count=1`. The suite starts the production service on temporary loopback listeners with a fresh SQLite file for each transport. It provisions two projects and drives the same operations across both adapters. Fixtures change permissions and membership between calls to verify fresh authorization.

| Case | REST | gRPC |
| --- | --- | --- |
| Successful collection/record calls | 200, 201 or 204 | OK |
| Undeclared record field | 400 INVALID_ARGUMENT | InvalidArgument |
| Missing access credential | 401 UNAUTHENTICATED | Unauthenticated |
| Membership without an applicable allow, or role missing the action | 403 PERMISSION_DENIED | PermissionDenied |
| Foreign project, foreign collection, removed membership or missing record | 404 NOT_FOUND | NotFound |
| Update using an old version | 412 ABORTED | Aborted |

The suite also fills one scan window with 1,000 policy-denied records. It checks that the empty REST page conceals the boundary record ID and timestamp in its encrypted continuation, then uses that cursor over gRPC to read the single authorized record in the next window. The suite checks request IDs on both transports. The core integration tests also exercise actual OpenAPI response documents, filter schema/handler agreement, session rotation, cursor interoperability, TLS and the shared login budget. The repository and service tests cover atomic reference changes, composite foreign keys, concurrent version checks, bounded scans and policy changes.

## Fresh v0.4 installation

The following commands install the locked dependencies, build the embedded console and run the fresh installation gate. Use Go 1.27.4, Node 26.12.1 and Python 3 with the `python` executable on PATH. Linux uses the Python standard library's pseudoterminal. On Windows install `python -m pip install pywinpty==3.1.2` to provide a Windows ConPTY.

```console
npm ci --ignore-scripts
npm run build:console
npm exec -- playwright install chromium
npm run test:fresh
```

The harness creates a temporary configuration and database, runs `nucleus init`, and answers both hidden password prompts in `nucleus operator enroll`. A Chromium operator session adopts the unowned starter, invites a project user and assigns the application-user role. The user opens the private verification link and signs in separately. The operator defines a collection and scoped policies. The Node SDK checks default denial and creates a record once authorized. Browser REST and the generated Go gRPC client read that exact record. The harness shuts down the service and removes the installation.

| Invariant | Executable check |
| --- | --- |
| Membership removal and cross-project denial on both transports | `TestDatabaseTransportAuthorizationParity` |
| No policy grants across collections | `TestRecordCRUDUsesOnlyItsCollectionPolicies` |
| Owner removal and concurrent changes preserve an active owner | `TestConcurrentOwnerRemovalKeepsAnActiveOwner` |
| Session revocation is respected during a waiting mutation | `TestTransportMutationsCheckSessionAfterWaitingForWriter` |
| Cookie flags, exact origin, CSRF and session selection | `TestBrowserLoginAndSessionGuards` |
| Cookie rotation and revocation after refresh token reuse | `TestBrowserRefreshReplayRevokesRotatedCookies` |
| Same-session step-up across REST and gRPC | `TestAdminGRPCAndRESTSessionProofParity` |
| Stale policy versions, concurrent edits and rollback on audit failure | `TestPolicyConcurrentWritersAndAuditRollback` |
| Invitation and project mutations roll back when audit fails | `TestProjectInvitationAuditFailureRollsBack` and `TestProjectAuditFailureRollsBackAllWrites` |

Run `go test -count=1 ./...` for the table, `npm run test:console` for real-browser interactions, and `npm run test:sdk-live` for the browser and Node SDK clients. The separate `npm run test:sdk-consumer` builds the tarball and compiles and runs a clean consumer offline. The CI browser is Playwright Chromium on Linux amd64. The fresh install also runs with Chromium on Windows amd64. Firefox, WebKit, mobile devices and assistive-technology compatibility have not been established.

The [v0.4 standalone benchmark](../../docs/performance/v0.4-standalone.md) reports measured record read and update batch means for this milestone.

## Opt-in fixed-rate service measurement

`TestRecordLoadAtFixedRate` sends authorized REST and gRPC point reads and conditional writes at a configured rate, and reports achieved requests/s, expected/scheduled/omitted request slots, and nearest-rank latency percentiles. Its absolute open-loop scheduler records latency from the target timestamp, including scheduler queue delay. It is skipped during ordinary test runs. Run it with `NUCLEUS_RUN_LOADTEST=1`, optionally setting `NUCLEUS_LOAD_SECONDS` (default 10, maximum 300) and `NUCLEUS_LOAD_RPS` (default 100, maximum 10,000). At the default 100 requests/s it uses ten workers; it uses a warm loopback service and SQLite, independent rows per worker, and 1-KiB payloads. For v1.0 methodology, constraints and current observations, see the [Docker Desktop Linux performance report](../../docs/performance/v1.0-docker-desktop-linux.md). These development-container measurements are not reference-host acceptance results.

`TestPostgresRecordLoadAtFixedRate` runs the same four HTTP/gRPC read/write workloads against PostgreSQL. Set `NUCLEUS_RUN_POSTGRES_LOADTEST=1`, `POSTGRES_TEST_DSN` and `POSTGRES_TEST_REQUIRED=1`; it provisions and drops an isolated schema and uses UUID project/user IDs. It shares `NUCLEUS_LOAD_SECONDS` and `NUCLEUS_LOAD_RPS`. This is an opt-in local benchmark, not part of the normal CI suite.

Both Go load tests check the section 22 p95 threshold (10 ms for reads, 25 ms for writes) and that the absolute scheduler did not skip request slots or fall below 99% of target offered rate; a workload outside either check fails. Output separates offered rate over the schedule window from completed throughput including drain time. This gate is opt-in so ordinary unit/conformance runs remain bounded. PostgreSQL requires the configured disposable integration database. Use at least 10-second runs for diagnostic samples; a one-second run is a functional smoke test only and is sensitive to process and host startup costs.

`TestRealtimeDeliveryAtFixedRate` exercises the design section 22 target of 100 events/s and 100 WebSocket subscribers. It opens authenticated subscriptions, schedules record creation at a fixed rate, acknowledges every event, and measures both schedule-to-frame and persisted-event-created-to-frame delay using the outbox timestamp. It reports both sets of p50/p95/p99, source rate, and fully delivered frame rate; event-created p95 must meet 250 ms and achieved source rate must remain at or above 99 events/s. A missed event fails the test. It is skipped in ordinary test runs. Set `NUCLEUS_RUN_REALTIME_LOADTEST=1`; optionally set `NUCLEUS_REALTIME_LOAD_SECONDS` (default 10, maximum 30) and `NUCLEUS_REALTIME_POLL_INTERVAL` (default 50ms, minimum 10ms) to measure configured polling intervals. Use a 10-second run for measurements; one second is only a functional smoke test. Developer workstation results are preliminary and do not replace reference-host validation.

```console
NUCLEUS_RUN_REALTIME_LOADTEST=1 NUCLEUS_REALTIME_LOAD_SECONDS=10 go test ./tests/conformance -run '^TestRealtimeDeliveryAtFixedRate$' -count=1 -v
```

## Measured v0.3 development baseline

The command below measures sequential authenticated reads and updates to one warm SQLite row containing a 1,024-byte text field. Each client and server runs in the Go benchmark process over loopback TCP. Each operation includes access validation, scope and policy lookup, SQLite work, serialization and client decoding. Setup, login and a warm-up call are outside the timer. A conditional update increments the version and the next operation uses the returned value.

```console
go test ./tests/conformance -run '^$' -bench '^BenchmarkRecord$' -benchtime=100x -count=3
```

Environment: Go 1.27.4, Windows amd64, AMD Ryzen 7 7800X3D, 8 logical processors, 63.6 GiB RAM, local NTFS on NVMe. SQLite used the application's WAL, foreign-key and five-second busy-timeout settings with the driver's default synchronous setting. One client issued one outstanding request. All four workloads completed successfully. Each column below is the arithmetic mean of one batch of 100 requests, in milliseconds per operation.

| Transport and operation | Run 1 | Run 2 | Run 3 |
| --- | ---: | ---: | ---: |
| REST read | 0.507 | 0.507 | 0.427 |
| REST update | 1.112 | 0.937 | 1.080 |
| gRPC read | 0.732 | 0.528 | 2.817 |
| gRPC update | 1.817 | 0.938 | 0.812 |

The design specifies a Linux 4-vCPU, 8-GiB reference host and p95 read/write latency at 100 requests/s. Those measurements are outstanding. This run measured batch means only. Per-request percentiles, sustained throughput under load, CPU, RSS, cold/warm readiness and realtime delivery remain unmeasured. No production capacity or regression threshold has been established.

The separate v0.2 Argon2id baseline measured median batch means of 30.74 ms for password hashing and 27.44 ms for verification on Windows amd64. Those timings cover the password primitive only. [Password benchmark methodology and ranges](../../docs/performance/v0.2-argon2id-baseline.md)
