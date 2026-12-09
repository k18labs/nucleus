# Task 1 implementation report

## Changes

- Replaced queue drains based on `len(channel)` followed by a blocking receive with nonblocking receives. The WebSocket writer can now take the final queued frame while revocation or overflow drains without blocking under the connection lock.
- Queued frames continue to capture request ID and exact subscription generation at enqueue. Writer validation now requires both to match. A generation-scoped exception lets the writer deliver a queued revocation error once; replacement subscriptions invalidate it, and writer validation retires the exception.
- Added concurrent writer/revocation and terminal-notification reuse regression tests.

## Verification evidence

Commands and observed output:

```text
go test ./internal/realtime ./internal/gateway/websocket
ok   github.com/k18labs/nucleus/internal/realtime 1.049s
ok   github.com/k18labs/nucleus/internal/gateway/websocket (cached)

go test -race ./internal/realtime ./internal/gateway/websocket
ok   github.com/k18labs/nucleus/internal/realtime 15.012s
ok   github.com/k18labs/nucleus/internal/gateway/websocket (cached)

go vet ./internal/realtime ./internal/gateway/websocket
(exit 0; no output)

git diff --check
(exit 0; no whitespace errors; Git printed LF-to-CRLF working-copy warnings for the two edited Go files)

go test ./internal/core
ok   github.com/k18labs/nucleus/internal/core 74.339s

go test -race ./internal/core
ok   github.com/k18labs/nucleus/internal/core 88.953s

After the final terminal-state cleanup:
go test ./internal/realtime ./internal/gateway/websocket
First run: realtime TestHubLiveSubscriptionDoesNotWaitForAnotherSubscriptionsReplayBacklog timed out at hub_test.go:252; WebSocket package passed.
Immediate rerun:
ok   github.com/k18labs/nucleus/internal/realtime 1.070s
ok   github.com/k18labs/nucleus/internal/gateway/websocket (cached)

go test -race ./internal/realtime ./internal/gateway/websocket
ok   github.com/k18labs/nucleus/internal/realtime 14.996s
ok   github.com/k18labs/nucleus/internal/gateway/websocket (cached)
```

`go list ./...` is unsupported in this Windows checkout because the module path contains a space; focused module package paths above work. The first focused run after the last small cleanup had one timeout in the existing replay/backlog timing test; the immediate rerun and race run passed.

## Remaining risks

- The overflow marker path closes the connection after queue replacement; only exact resync frames installed by that overflow remain writable while buffered messages drain.
- Race checks cover realtime, WebSocket transport, and core integration packages on Windows; Linux execution was not part of this task.

## Fix round 1

Review findings addressed:

- Revocation no longer accepts queued resync metadata after identity/session closure. Only the exact resync frames installed by overflow are writable after an overflow close; ordinary close invalidates all queued frames.
- The WebSocket writer validates and writes under the connection-state lock. Revocation waits for any write already in progress, and after revocation completes no queued frame can start writing.
- Overflow carries the exact subscription pointer and revalidates it under lock before replacing the queue. Reused IDs cannot inherit stale event metadata or trigger disconnect.
- Policy revocation leaves the queue intact and invalidates stale-generation frames at the writer boundary. Unaffected subscription frames retain FIFO order.
- Added controlled paused-writer, terminal-frame/reuse, FIFO, overflow/reuse, and queued-resync invalidation tests. The session/membership transport test requires peer-observed EOF or a valid WebSocket close status, so local timeout alone does not pass.
- The replay fairness test now uses a distinct live collection; the injected one-shot policy failure is scoped to the replay collection.

Commands and observed output for fix round 1:

```text
go test ./internal/realtime ./internal/gateway/websocket
ok   github.com/k18labs/nucleus/internal/realtime 1.153s
ok   github.com/k18labs/nucleus/internal/gateway/websocket (cached)

go test ./internal/core -run '^TestRealtimeActiveConnectionClosesAfterSessionOrMembershipRevocation$' -count=1
ok   github.com/k18labs/nucleus/internal/core 2.347s

go test ./internal/realtime -run '^TestHubLiveSubscriptionDoesNotWaitForAnotherSubscriptionsReplayBacklog$' -count=24
ok   github.com/k18labs/nucleus/internal/realtime 0.746s

go test ./internal/core
ok   github.com/k18labs/nucleus/internal/core 74.744s

go test -race ./internal/realtime ./internal/gateway/websocket ./internal/core
ok   github.com/k18labs/nucleus/internal/realtime 15.766s
ok   github.com/k18labs/nucleus/internal/gateway/websocket (cached)
ok   github.com/k18labs/nucleus/internal/core 88.658s

go vet ./internal/realtime ./internal/gateway/websocket ./internal/core
(exit 0; no output)

git diff --check
(exit 0; no whitespace errors; Git printed LF-to-CRLF working-copy warnings for the four edited Go files)
```

The transport test observed server TCP EOF after revocation rather than a WebSocket close frame because the handler closes the socket with `CloseNow`; it now accepts that peer-observed EOF or a valid close status and rejects local timeout errors.

After refining terminal-reuse and revocation-drop assertions:

```text
go test ./internal/realtime ./internal/gateway/websocket
ok   github.com/k18labs/nucleus/internal/realtime 1.276s
ok   github.com/k18labs/nucleus/internal/gateway/websocket (cached)

go test -race ./internal/realtime -run 'TestRevocation|TestWriterAndRevocation|TestOverflowForOldGeneration'
ok   github.com/k18labs/nucleus/internal/realtime 2.505s

go vet ./internal/realtime ./internal/gateway/websocket ./internal/core
(exit 0; no output)

git diff --check
(exit 0; no whitespace errors; Git printed LF-to-CRLF working-copy warnings for edited files)
```

Writer validation and output share a per-connection write gate, while the connection state lock is released during I/O. A socket write can delay revocation completion up to the configured write timeout; after revocation completes, no additional frame write can begin.

## Fix round 3

Review findings addressed:

- Ordinary/session/membership revocation now supersedes an earlier overflow close, clears pending overflow and terminal frames, closes the message stream, then waits for the per-connection write gate without holding either the state mutex or hub registry mutex.
- Overflowed connections remain in the identity-check registry while resync markers are pending. The transport slow-consumer test checks this lifetime and removes the connection after marker drain/close.
- Replaced socket-I/O-under-state-lock with a per-connection writer gate. Writers hold the gate across validation and output but release the connection state mutex before I/O. Other connections, Stats, and close/revoke operations continue while a socket write is paused.
- Added a controlled overflow-then-revocation test: the writer gate is held while overflow queues terminal metadata, identity revoke invalidates it, and the simulated peer writer sees closure without receiving event/watermark metadata. The core transport test separately verifies peer-observed close/EOF on session and membership revocation.
- Added a blocked writer A / active writer B test covering B delivery, Stats, and B revocation while A remains paused.

Commands and observed output for fix round 3:

```text
go test ./internal/realtime ./internal/gateway/websocket
ok   github.com/k18labs/nucleus/internal/realtime 1.302s
ok   github.com/k18labs/nucleus/internal/gateway/websocket (cached)

go test ./internal/core -run 'TestRealtimeLiveHubDropsBoundedSlowConsumer|TestRealtimeActiveConnectionClosesAfterSessionOrMembershipRevocation' -count=1
ok   github.com/k18labs/nucleus/internal/core 2.551s

go test ./internal/core
ok   github.com/k18labs/nucleus/internal/core 74.314s

go test -race ./internal/realtime ./internal/gateway/websocket ./internal/core
ok   github.com/k18labs/nucleus/internal/realtime (cached)
ok   github.com/k18labs/nucleus/internal/gateway/websocket (cached)
ok   github.com/k18labs/nucleus/internal/core 88.308s

go test ./internal/realtime -run '^TestHubLiveSubscriptionDoesNotWaitForAnotherSubscriptionsReplayBacklog$' -count=24
ok   github.com/k18labs/nucleus/internal/realtime 0.749s

go vet ./internal/realtime ./internal/gateway/websocket ./internal/core
(exit 0; no output)

git diff --check
(exit 0; no whitespace errors; Git printed LF-to-CRLF working-copy warnings for edited Go files)
```

Race checks were also explicitly rerun for the realtime and WebSocket packages after the writer-gate changes: both passed (`realtime 17.048s`, WebSocket cached). A paused socket write can delay revocation completion up to the configured write timeout; the gate is per connection and no state or hub lock is held while waiting or writing.

Policy revocation through `stopSubscription` also supersedes pending overflow markers, and unsubscribe invalidates markers for its exact subscription. Final rerun after these refinements:

```text
go test ./internal/realtime ./internal/gateway/websocket
ok   github.com/k18labs/nucleus/internal/realtime 1.219s
ok   github.com/k18labs/nucleus/internal/gateway/websocket (cached)

go test ./internal/core
ok   github.com/k18labs/nucleus/internal/core 74.391s

go test -race ./internal/realtime ./internal/gateway/websocket ./internal/core
ok   github.com/k18labs/nucleus/internal/realtime 18.509s
ok   github.com/k18labs/nucleus/internal/gateway/websocket (cached)
ok   github.com/k18labs/nucleus/internal/core 93.043s

go vet ./internal/realtime ./internal/gateway/websocket ./internal/core
(exit 0; no output)

git diff --check
(exit 0; no whitespace errors; Git printed LF-to-CRLF working-copy warnings for edited files)
```

## Fix round 4

Review findings addressed:

- Overflow watermarks are reauthorized immediately before output using current session/membership scope plus `AuthorizeRecordEvent`'s collection-level policy check. Denial invalidates the marker set, closes the connection's revocation signal, and prevents the peer write.
- Added an actual WebSocket peer test with a narrow before-write test hook. It pauses a record frame, fills the bounded queue to produce an overflow marker, pauses that marker, changes the collection policy, releases the writer, and requires peer-observed EOF/close without receiving the watermark. Timeout-only results fail.
- Overflow and policy-revocation paths in the shared hub loop no longer wait for the connection write gate. State invalidation is synchronous; gate cleanup runs asynchronously. The WebSocket handler watches the connection revocation signal, cancels in-flight writes, and closes the peer.
- Added a dispatcher test with connection A's writer paused while A overflows and is revoked; connection B receives a polled event, completes writer validation, and Stats/identity checks/revocation proceed within one second.
- Updated the slow-consumer integration test to retain the overflowed connection in the identity registry until its terminal marker drains and the handler closes it.

Commands and observed output for fix round 4:

```text
go test ./internal/core -run '^TestRealtimeOverflowMarkerIsReauthorizedBeforePeerWrite$' -count=1
ok   github.com/k18labs/nucleus/internal/core 0.348s

go test ./internal/realtime -run 'TestWriterAndRevocationHaveSingleLinearizationBoundary|TestHubUsesCurrentPolicyFilterAndMembership|TestPausedWriterDoesNotBlockOtherConnectionsOrHubState' -count=1
ok   github.com/k18labs/nucleus/internal/realtime 0.161s

go test ./internal/realtime ./internal/gateway/websocket ./internal/core
ok   github.com/k18labs/nucleus/internal/realtime 1.340s
ok   github.com/k18labs/nucleus/internal/gateway/websocket (cached)
ok   github.com/k18labs/nucleus/internal/core (cached)

go test -race ./internal/realtime ./internal/gateway/websocket ./internal/core
ok   github.com/k18labs/nucleus/internal/realtime 18.044s
ok   github.com/k18labs/nucleus/internal/gateway/websocket (cached)
ok   github.com/k18labs/nucleus/internal/core 91.668s

go test ./internal/realtime -run '^TestHubLiveSubscriptionDoesNotWaitForAnotherSubscriptionsReplayBacklog$' -count=24
ok   github.com/k18labs/nucleus/internal/realtime 0.942s

go vet ./internal/realtime ./internal/gateway/websocket ./internal/core
(exit 0; no output)

git diff --check
(exit 0; no whitespace errors; Git printed LF-to-CRLF working-copy warnings for edited files)
```

The before-write hook is test-only in purpose and is unset in production. A blocked write is isolated to its connection; revocation on the shared hub loop marks state and schedules gate cleanup without waiting for socket I/O.

## Fix round 5 (final)

Review findings addressed:

- Event-bearing overflow watermarks now resolve the outbox event by event ID, verify its sequence and subscription collection, and authorize the actual record/type under current policy. Missing, mismatched, denied, and lookup-error cases fail closed. Eventless watermarks use a collection resync check that binds trusted principal fields and permits row-dependent allow rules while rejecting unconditional denial.
- The writer acquires its connection write gate before its final generation check and records admission under the state lock. A revoke that wins before admission prevents the callback/write from starting; an already-admitted write can complete while hub/state locks remain free.
- Added tests for broad allow plus record-specific deny on the actual watermark resource, safe owner-rule collection resync, and revocation before writer admission. Existing admitted-write and slow-connection tests continue to cover the other side of the boundary.

Commands and observed output for fix round 5:

```text
go test ./internal/realtime -run 'TestOverflowMarkerUsesActualEventPolicyAndOwnerCollectionAccess|TestWriterRevokedBeforeAdmissionNeverStartsSocketWrite|TestWriterAndRevocationHaveSingleLinearizationBoundary' -count=1
ok   github.com/k18labs/nucleus/internal/realtime 0.158s

go test ./internal/realtime ./internal/gateway/websocket ./internal/core
ok   github.com/k18labs/nucleus/internal/realtime 1.631s
ok   github.com/k18labs/nucleus/internal/gateway/websocket (cached)
ok   github.com/k18labs/nucleus/internal/core 76.457s

go test -race ./internal/realtime ./internal/gateway/websocket ./internal/core
ok   github.com/k18labs/nucleus/internal/realtime 17.902s
ok   github.com/k18labs/nucleus/internal/gateway/websocket (cached)
ok   github.com/k18labs/nucleus/internal/core 91.505s

go vet ./internal/realtime ./internal/gateway/websocket ./internal/core
(exit 0; no output)

git diff --check
(exit 0; no whitespace errors; Git printed LF-to-CRLF working-copy warnings for edited files)
```

The owner-policy test initially exposed that collection resync evaluated policy conditions without trusted principal bindings. `AuthorizeCollectionResync` now evaluates via `policy.Request.EvaluateCondition`, matching normal authorization. No remaining schema or policy limitation was found in the covered cases.
