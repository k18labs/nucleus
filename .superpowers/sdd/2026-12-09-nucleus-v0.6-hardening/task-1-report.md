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

- The overflow marker path still closes the connection after queue replacement; the peer must consume buffered resync markers before observing channel closure. Closed-connection validation only permits generation-tagged resync markers.
- Race checks cover realtime, WebSocket transport, and core integration packages on Windows; Linux execution was not part of this task.
