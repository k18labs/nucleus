# v0.8 Queue Milestone Ledger

## Design review

- Builder check asked which executable handler must ship because the proposed Go registry plus postponed functions could otherwise leave an unusable public enqueue contract.
- Ruling: v0.8 provides the trusted internal queue engine and worker runtime only; public enqueue and schedule routes remain disabled until a supported handler ships. This preserves the no-arbitrary-code boundary and is recorded as a deviation from the proposed route table.
- User clarification was offered; no alternate handler scope arrived during the 30-second response window. The stated design assumption follows the user-authorized implementation goal and is revisitable if corrected.

## Plan pre-flight conflict scan

| Task(s) | Shared file/interface | Producer and consumer check | Finding / ruling |
|---|---|---|---|
| 1 -> 2 | SQLite/PostgreSQL queue tables | Task 1 creates version 21 schema; Task 2 repositories consume queues, jobs, attempts, schedule and cursor state. | Consistent; Task 1 constrains state and project keys consumed by Task 2. |
| 2 -> 3 | `Repository` | Task 2 owns transactional persistence; Task 3 calls only tenant-scoped registration/enqueue/read/cancel/dead-letter operations. | Consistent; public transports remain disconnected. |
| 2 -> 4 | `Claim` / `Lease` | Task 2 produces leased rows with opaque token/expiry; Task 4 invokes handlers outside transactions and fences all completion. | Consistent; plan now identifies worker-only capability for cross-project claims. |
| 2 -> 5 | Schedule persistence | Task 2 owns base schedule/job tables; Task 5 adds internal interval operations and unique deterministic occurrence insertion. | Consistent; Task 5 owns schedule transitions. |
| 3 -> 4 | `Handler`, retry classification | Task 3 produces allowlisted handlers and retry policy; Task 4 consumes them during bounded execution. | Consistent; terminal vs retryable handler errors are explicit. |
| 3/4/5 -> 6 | service/worker/scheduler lifecycle | Task 6 starts trusted services in standalone mode and worker-only runtime for PostgreSQL without storage/listener startup. | Consistent; Task 6 must not acquire the server's storage-recovery lock from worker mode. |
| 6 -> 7 | Worker command and docs | Task 7 documents and validates actual process topology after Task 6. | Consistent. |
| 1 | Migration paths | Tests target new version 21 SQLite and PostgreSQL migrations; implementation creates both exact paths. | Self-consistent. |
| 2 | Repository files/interfaces | New type/interface/adapters and shared contract test are named; cases match the stated transitions. | Self-consistent; method signatures remain conventional implementation details. |
| 3 | Service files/interfaces | New service and tests cover scope, handler allowlist, bounds, idempotency and redaction. | Self-consistent. |
| 4 | Worker/config files | Worker methods and limits are added with tests for concurrency, lease expiry, cancellation and shutdown. | Self-consistent. |
| 5 | Scheduler files/interfaces | UTC interval representation and startup skip policy match fake-clock tests. | Self-consistent. |
| 6 | CLI/core files | `worker` opens shared DB, checks migration status, avoids listeners/storage reconciliation; SQLite serve embeds runtime. | Self-consistent. |
| 7 | Docs/CI/report files | Operator docs and tests cover only internal queue behavior and explicitly note public route omission. | Self-consistent. |

## Implementation task log

- Task 1: complete (commits `93a5bc8`, `f65f0d7`; initial review and cancellation follow-up review clean).
- Task 2: minor finding fixed opportunistically during fix round 1 — contention test now accepts valid `SKIP LOCKED` skips and checks the cap sequentially.
- Task 2: fix round 1/5 (2 addressed, 0 open — stale lease times; non-portable JSON; commits `68db5af`..`3791818`).
- Task 2: complete (commits `68db5af`..`3791818`, review clean).
- Task 3: complete (commit `d0a14cc`, review clean).
- Task 4: initial independent review found two Important worker races and a configuration consistency issue; fix round pending.
- Task 4: fix round 1/5 (3 addressed, 0 open — renewal completion race; cancel/completion race; config limits and recovery page bounds). Repository project cap must be wired from shared config in Task 6.
- Task 4: fix round 1 review clean (all 3 findings addressed; no new Critical/Important issues; commit `feb9cd7`).
- Task 4: minor (deferred): no regression test exercises recovery batches above 256; final whole-change review should triage.
- Task 4: complete (commits `dd72e3a`..`feb9cd7`).
- Task 5: scheduler implementation and paired tests complete. PostgreSQL uses one pinned session per scheduler process for schema-scoped leadership. Task 6 must leave a pool slot for the workers and handle loss of the elected session. Independent review pending.
- Task 5: fix round 1/5 implemented after review of `5b15f63`. Migration 22 preserves one cutoff across overlapping PostgreSQL sessions and resets it on cold startup. The scheduler queues jobs for trusted peer definitions across mixed handler registries. Empty registries skip election. Paired migration and queue tests, queue race tests, and vet passed. Scoped re-review pending.
- Task 5: initial independent review found a live-occurrence failover gap and mixed-registry/empty-leader compatibility concerns.
- Task 5: fix round 1/5 (2 addressed, 0 open — shared scheduler cutoff across handoff; scheduler registry independence and empty-runtime guard; migration `0022`; commits `e29c726`).
- Task 5: fix round 1 re-review clean; no new Critical/Important findings.
- Task 5: complete (commits `5b15f63`..`e29c726`).
- Task 6: implemented SQLite embedded queues and the separate PostgreSQL worker lifecycle. The stock CLI reports that no trusted handlers ship in this build. Two subprocesses with trusted test handlers completed jobs alongside a live server. Independent review pending.
- Task 6 observations for Task 4 follow-up: renewal coverage uses different worker and repository clocks. Check whether Claim can return a lease that expired while acquiring the database write lock. See the Task 6 report.
- Task 6 fix round 1: the SQLite server now waits for scheduler initialization and worker pool startup before binding listeners. Injected epoch failures return from Start and release resources. Scoped re-review pending.
- Task 6: fix round 1/5 (1 addressed, 0 open — SQLite embedded queue startup before listeners/readiness; commit 4d9cf00).
- Task 6: fix round 1 re-review clean; no new Critical/Important findings.
- Task 6: complete (commits 7ad995c..4d9cf00).
- Task 4: follow-up fix round 2/5 (2 addressed, 0 open — shared deterministic renewal clock; claim lease starts after contention/row-lock acquisition; commit `f63ed99`).
- Task 4: fix round 2 scoped re-review clean (both findings addressed; no new breakage). Task 4 follow-up complete.
- Task 7: documentation and PostgreSQL CI conformance gate implemented. Full normal and race suites passed across all Go-bearing package roots with PostgreSQL 16.16 required; queue/migration checks and vet passed. Queue benchmark measurements recorded in `docs/performance/v0.8-queues.md` against `f63ed99`.
- Task 7: independent whole-change review remains pending; do not consider v0.8 complete until root review and any required fix rounds finish.

## Whole-change review follow-up

- The independent review of `6da8027..711c200` reported seven Important findings and four Minor findings. One consolidated implementation wave addressed all eleven. The fix report and verification commands are in [Task 7](task-7-report.md).
- Queue registration, enqueue, cancellation, schedule management and scheduler materialization now record the project service identity through additive migration 23. The historical NULL-actor note in Task 2 describes the earlier implementation.
- The deferred Task 4 recovery pagination regression now covers 301 expired leases with a poll budget of 300.
- Before shipping the first supported handler, define a stable job or business idempotency identifier available across repeated invocations, document its scope, and test deduplication with a real handler. The v0.8 handler signature remains the one specified in the approved implementation plan.
- Fix-wave re-review: all seven Important and four Minor findings addressed; no new Critical or Important breakage (commit `84d45c6`).
- Task 7 parked minor: a PostgreSQL worker whose host clock lags database time can claim a zero-delay retry late because pending-job eligibility still uses the worker time. No duplicate, stale mutation or lost attempt occurs; retry latency follows clock skew. Revisit database-time availability comparison before the first supported PostgreSQL handler is enabled. Cost if wrong: retry work may remain pending longer than intended while worker clocks lag.
- Task 7 out-of-scope observation: a pathological Repository implementation that ignores context cancellation indefinitely can keep a worker claim loop blocked after the cooperative handler is cancelled. Production database adapters receive deadline-bound contexts and are expected to honor cancellation; the fix test uses a deliberately noncompliant wrapper. Cost if that assumption fails: worker capacity can remain occupied until the call returns.
- Task 7: consolidated fix wave committed as `84d45c6`; normal and race suites, PostgreSQL 16.16 conformance, exact CI predicate and negative controls, vet, gofmt and diff checks passed.
- Task 7: complete for v0.8 (whole-change review plus scoped re-review complete; one Minor parked).
