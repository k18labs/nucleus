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
query parameters, Authorization headers, cookies, duplicate or unknown
subprotocols, and compressed frames. Failed connection setup consumes a ticket
once it has been validated.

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
{"type":"subscribed","subscription_id":"s1","event_id":"<snapshot-watermark>","sequence":12}
{"type":"event","event_type":"record.created","subscription_id":"s1","event_id":"<opaque-id>","sequence":13,"collection_id":"<id>","resource_id":"<id>","version":2}
{"type":"pong","request_id":"r3"}
{"type":"resync_required","subscription_id":"s1","event_id":"<new-watermark>","sequence":20}
{"type":"error","request_id":"r1","code":"invalid_message","message":"invalid message"}
```

After `subscribed` or `resync_required`, fetch an authorized REST snapshot at
the reported watermark, then process later events. Delivery is at least once;
deduplicate with `event_id`. Ordering is per project only. Payloads include
minimal resource metadata, never record contents. Current session membership
and record policy are checked during delivery. Policy changes stop affected
subscriptions. Slow consumers are disconnected after a bounded resync attempt.

The browser console SDK does not expose a realtime client in this milestone.

The server transport uses `github.com/coder/websocket` v1.8.16 under its ISC
license. The tracked Go runtime license inventory records the source notice
digest.
