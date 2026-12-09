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

Writer validation and output share the connection lock. A socket write can therefore delay revocation completion up to the configured write timeout; after revocation completes, no additional frame write can begin.
