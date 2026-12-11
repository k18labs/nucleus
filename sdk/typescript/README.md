# nucleus TypeScript SDK

The `@k18labs/nucleus` package provides project-user authentication, project discovery, typed collection creation and record CRUD, project-scoped object storage, and Node-only write-only secret management over REST. A project administrator must invite and verify the user, grant a project role and configure applicable data and storage policies. See the [REST contract](https://github.com/k18labs/nucleus/blob/main/api/openapi.yaml).

## Browser

Serve the application on the nucleus origin over HTTPS or a local development loopback address. The browser supplies the Origin and HttpOnly cookies. Open a project client for the immutable project ID selected by the application.

```ts
import { createBrowserClient } from "@k18labs/nucleus/browser";

const db = createBrowserClient({ projectId });
if (!(await db.restore())) await db.login(email, password);
const identity = await db.me();
const collections = await db.listCollections({ limit: 25 });
```

`restore()` explicitly attaches the client to the current browser session for this project. Calls check the original session ID and bind reads and writes to it. The client uses the server's CSRF token for writes and coordinates expired access through an origin-wide Web Lock. Once rotation is sent it finishes under the lock with its own 30-second deadline. A caller that cancels immediately stops waiting and skips its application request. Calling `logout()` affects only the selected session. A verified user can sign out before receiving a role or after losing their last role. `completeInvitation(token, password)` accepts an invitation with credentials omitted. Handle a changed or revoked session by returning the application to sign-in.

The browser client intentionally has no secret-management methods. Browser applications must not create, rotate, or list secret metadata through the public SDK.

### Realtime events

Both clients expose `connectRealtime({ signal, maxBufferedEvents })`. The SDK first requests a short-lived single-use ticket through the authenticated REST session, then offers that ticket only in the `nucleus.auth.<ticket>` WebSocket subprotocol alongside `nucleus.v1`. It never places the ticket in the URL, a cookie, or persistent storage. Browser connections send their normal same-origin `Origin`; the server must be configured for that exact public origin. Node connections use the same HTTPS origin and native WebSocket support.

```ts
const realtime = await db.connectRealtime({ signal: controller.signal });
realtime.subscribe({ subscriptionId: "updates", collectionId });
for await (const message of realtime) {
  if (message.type === "subscribed" || message.type === "resync_required") {
    // Fetch the authorized snapshot at message.event_id before processing later events.
  } else if (message.type === "event") {
    // Delivery is at least once; deduplicate using event_id before applying it.
  }
}
```

The iterator retains at most 128 messages by default. Configure `maxBufferedEvents` from 1 through 4096; a full queue closes the connection with an error so the app can fetch a new snapshot and reconnect. Server event IDs and cursors are opaque and valid only for this client's project and the subscribed collection. `subscribe`, `unsubscribe`, `ack` and `ping` are sent once. The SDK does not reconnect or replay subscriptions; the application decides when to reconnect, requests fresh tickets, and re-establishes subscriptions. Closing the connection or aborting its signal closes the socket.

When resuming, pass `cursor: { projectId, collectionId, eventId }` to `subscribe`. The SDK rejects cursors tagged for another project or collection and sends only the opaque `eventId` to the server. Use `eventId: ""` for an empty watermark; do not pass a bare event ID string.

## Node

Pass a token provider to each client. Use a separate provider for each account, especially in a server handling requests for multiple people. The memory provider scopes each pair of credentials to an origin and project. A custom provider implements `read(scope)` and `write(scope, credentialsOrNull)`, storing each update atomically. Share one provider object among clients that use the same account in a process. A persistent store needs a single process owning each refresh family. Concurrent processes must have separate sessions.

```ts
import { createNodeClient, MemoryTokenProvider } from "@k18labs/nucleus/node";
import { LosslessNumber } from "@k18labs/nucleus";

const db = createNodeClient({
  origin: "https://nucleus.example", projectId, tokens: new MemoryTokenProvider()
});
await db.login(email, password);
const row = await db.createRecord(collectionId, {
  count: 9223372036854775807n, price: new LosslessNumber("1234.5600")
});
await db.updateRecord(collectionId, row.id, row.version, { price: new LosslessNumber("1200.0000") });
await db.logout();
```

On both clients `refresh()` ensures access is current. It rotates when access expires. Normal requests call it as needed. Node clears the previous refresh credential before sending a rotation, so a lost response requires a new login. This avoids replaying a token the server may already have consumed. A rate-limit rejection before rotation preserves the old pair. Once rotation is in flight, it can finish under its own 30-second deadline if a caller cancels. The cancelled data request exits immediately. The project-user password check is available through `stepUp(password)`.

The Node client exposes `listSecrets({ limit, cursor })`, `createSecret(name, value)`, `createSecretVersion(secretId, value)`, and `revokeSecret(secretId)`. List responses contain metadata only. Create, version, and revoke writes require the user's `secret.manage` permission and a recent server-verified password step-up; the SDK never returns submitted values. Revocation hides the secret and prevents new versions while retaining encrypted history for retention and audit. These mutations are sent once and are not retried after an ambiguous network failure. Check metadata before deciding whether to repeat a write.

## Object storage

Browser and Node project clients provide bucket and object listing, bucket creation, bounded binary upload, authorized download, delete, signed URL creation, and bucket policy methods. Storage calls use the same project-bound session, CSRF protection and refresh coordination as database calls.

Upload a `Blob` or `File` with `uploadObject(bucketId, file, options)`. The client sends raw bytes with `application/octet-stream` and never uses a display key as a path. Display keys use RFC 8187 UTF-8 extended header values, so Unicode, emoji, and literal percent signs round-trip safely; older REST clients may send legacy ASCII values without the `UTF-8''` prefix. The optional `sha256` value must be 64 lowercase hexadecimal characters. Upload progress reports bytes supplied to Fetch's request stream; it does not mean the server has committed the object. Pass an `AbortSignal` to cancel; the server then cleans up the reservation and staging bytes. Upload mutations are never retried. Client uploads default to 64 MiB; set `maxStorageUploadBytes` on `createBrowserClient` or `createNodeClient` to match a server configured with a different object limit.

`downloadObject(bucketId, objectId)` returns a `Blob` from the authorized attachment route. `createDownloadURL` requests a short-lived signed capability; treat the returned URL as a bearer secret and do not log or share it. `listBucketPolicies` and `replaceBucketPolicies` operate on the complete versioned bucket rule set; replacement requires a recent password proof and the expected policy version.

## Data, errors and cancellation

All numbers from a dynamic JSON response, including record and schema versions, are `LosslessNumber` objects. Use `.toString()` for the original token. Pass `bigint` for large integers and construct fixed-point decimals from strings. The client sends bare numeric JSON tokens and rejects unsafe JavaScript integer inputs. A stale version on update or delete produces a `NucleusError` with HTTP status 412. Pass the version received from the server to generate the quoted `If-Match` header.

```ts
import { NucleusError } from "@k18labs/nucleus";
try {
  for await (const row of db.records(collectionId, {
    limit: 50, timeoutMs: 3000, signal: controller.signal,
    filter: { op: "eq", field: "record.published", value: { kind: "boolean", boolean: true } }
  })) {
    consume(row);
  }
} catch (error) {
  if (error instanceof NucleusError) report(error.code, error.requestId);
  else throw error;
}
```

`listProjects`, `listCollections`, and `listRecords` return `{ items, next_cursor }`. `records()` advances until the server returns a null cursor, including through empty pages. The exported `paginate(fetchPage)` applies the same rule to any page method. Keep filters, limits, project and identity fixed during pagination.

Each call defaults to a 30-second deadline. Iteration gives each page its own deadline. Pass an `AbortSignal` for cancellation or an overall iteration deadline. A GET can make one additional attempt on a network failure or HTTP 502, 503 or 504 within the deadline. The retry waits at most one second and respects longer Retry-After by returning the failure. Mutations are sent once. If a write loses its response, check server state before deciding whether to repeat it.

## Versions and development

| Component | Compatibility evidence |
| --- | --- |
| SDK `0.4.0-dev.0` | Built against nucleus v0.4 development REST and protobuf contracts. |
| Node | Tested on Node 26.12.1, Windows amd64. ESM, Fetch and AbortSignal.any are required. |
| Browser | Tested on Chromium 159 on Windows. Same-origin Fetch, Web Locks and AbortSignal.any are required. |
| TypeScript | Package declarations compiled in a clean ESM consumer with TypeScript 5.9.3, strict mode, ES2022 and NodeNext. |

The root entry exports public types, `LosslessNumber`, `NucleusError` and `paginate`. Browser and Node project clients also expose storage methods. The `/openapi` entry exports generated wire types, including `paths` and `components`. The `/protobuf` entry exports generated message interfaces with `bigint` for int64 fields and `Uint8Array` for bytes. The client uses REST. Go and Python SDKs are later deliverables.

From the repository root:

```console
npm ci
npm run build:sdk
npm run test:sdk
npm run test:sdk-consumer
npm exec -- playwright install chromium
npm run test:sdk-live
npm pack --workspace @k18labs/nucleus
```

Install protoc 36.2 with its bundled include directory. Set `PROTOC` to its executable if it is outside PATH. Run `npm run generate:sdk` then `git diff --exit-code -- sdk/typescript/src/generated` to verify the checked-in output. The workspace lockfile pins openapi-typescript 7.13.0, ts-proto 2.24.3 and the generator's compatible TypeScript 5.9.3. Package consumers use the compiled output. The pack check installs the local tarball in a fresh directory with npm's offline cache populated by `npm ci`.

The SDK is Apache-2.0. Runtime and generated-code notices ship in [THIRD-PARTY-NOTICES.md](THIRD-PARTY-NOTICES.md).
