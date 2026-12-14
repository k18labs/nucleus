# Realtime WebSocket protocol

Realtime is exposed at `GET /v1/realtime`. Clients first call the authenticated
`POST /v1/projects/{project_id}/realtime/tickets` REST route over HTTPS. Ticket
response bodies are credentials: use `Cache-Control: no-store`, keep the value
only long enough to connect, and never put it in a URL, cookie, bearer header,
logs, or telemetry.

## Handshake

Offer exactly these two WebSocket subprotocols:

```text
nucleus.v1
nucleus.auth.<single-use-ticket>
```

The server negotiates only `nucleus.v1`. Tickets expire within 60 seconds,
are bound to the authenticated project session, and can be consumed once.
Browser `Origin` must exactly match the configured public origin. Non-browser
clients may omit `Origin`, but still need a ticket. The endpoint rejects
query parameters, Authorization headers, duplicate or unknown subprotocols,
and compressed frames. Ambient browser cookies may accompany a same-origin
handshake but are ignored for WebSocket authentication; only the single-use
ticket authenticates the connection. Failed setup consumes a ticket once it
has been validated.

## Client messages

Each message is one UTF-8 JSON object, no larger than the configured frame
limit (16 KiB by default). Duplicate and unknown fields are rejected.

```json
{"type":"subscribe","request_id":"r1","subscription_id":"s1","collection_id":"<id>","cursor":"<optional-event-id>","filter":{"op":"true"}}
{"type":"unsubscribe","request_id":"r2","subscription_id":"s1"}
{"type":"ping","request_id":"r3"}
{"type":"ack","request_id":"r4","subscription_id":"s1","event_id":"<delivered-event-id>"}
```

`filter` uses the same bounded policy expression grammar as REST filters. IDs
are limited to 128 bytes. Acknowledgements must identify an event delivered to
that subscription. A stale, foreign, or expired cursor returns
`resync_required`; it does not grant access to events.

## Server messages

```json
{"type":"subscribed","request_id":"r1","subscription_id":"s1","event_id":"<snapshot-watermark>","sequence":12}
{"type":"event","event_type":"record.created","subscription_id":"s1","event_id":"<opaque-id>","sequence":13,"collection_id":"<id>","resource_id":"<id>","version":2}
{"type":"pong","request_id":"r3"}
{"type":"unsubscribed","request_id":"r2","subscription_id":"s1"}
{"type":"resync_required","request_id":"r1","subscription_id":"s1","event_id":"<new-watermark>","sequence":20}
{"type":"error","request_id":"r1","subscription_id":"s1","code":"permission_denied","message":"subscription access changed"}
```

`request_id` correlates a response with a client request when applicable.
When no outbox watermark exists, `event_id` and `sequence` are omitted from
`subscribed` or `resync_required`. An omitted `cursor` starts at the latest
watermark for compatibility; an explicit empty `cursor` means sequence zero
and requests replay from the beginning. The empty watermark remains valid when
fetching the initial REST snapshot. `subscription_id` is included on policy errors.
After `subscribed` or `resync_required`, fetch an authorized REST snapshot at
the reported watermark, then process later events. Delivery is at least once;
deduplicate with `event_id`. Ordering is per project only. Payloads include
minimal resource metadata, never record contents. Current session membership
and record policy are checked during delivery. Row-specific denied records
are silently omitted while collection access remains allowed; losing
collection access stops the affected subscription. A queue overflow invalidates
queued events and sends a resync marker for every active subscription before
disconnecting the slow connection. The server sends WebSocket ping frames every
25 seconds and closes peers that do not answer; incomplete data frames remain
bounded by a two-minute read deadline.

## TypeScript SDK

The browser and Node project clients expose `connectRealtime({ signal?, maxBufferedEvents? })`. Ticket issuance uses the same authenticated REST session as other project requests. The client offers the ticket only through `nucleus.auth.<ticket>` and negotiates `nucleus.v1`. In browsers, the WebSocket handshake includes the page's `Origin`; configure the server with that exact origin. Browser SDK clients must be served from the configured nucleus origin.

The returned connection provides `subscribe`, `unsubscribe`, `ack`, `ping`, `close` and an async iterator. Its queue defaults to 128 messages and can be set from 1 to 4096. On overflow the SDK closes the connection with a resynchronization error. It deduplicates recently seen event IDs in a bounded cache. Delivery remains at least once; applications should deduplicate by `event_id` in their own durable state. For `subscribed` and `resync_required`, fetch an authorized REST snapshot at the supplied watermark before processing later events. Resume with a cursor object `{ projectId, collectionId, eventId }`; the SDK checks that the project and collection match the active client and subscription, then sends only `eventId` on the wire. An empty `eventId` is valid for the empty watermark. Unscoped raw strings are rejected. The SDK does not automatically reconnect, replay subscriptions, or retry caller operations.

See the concise [TypeScript example](../../sdk/typescript/examples/realtime.ts) and [SDK guidance](../../sdk/typescript/README.md#realtime-events).

The server transport uses `github.com/coder/websocket` v1.8.16 under its ISC
license. The tracked Go runtime license inventory records the source notice
digest.
