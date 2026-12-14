# Nucleus Go SDK

Wire response models and the REST operation registry in `openapi_generated.go`
are generated from the authoritative `api/openapi.yaml` contract. After editing
the OpenAPI document, run `python3 sdk/go/generate_contracts.py`; CI checks that
the generated output is current. The generator uses `js-yaml` from the pinned
root npm lockfile and the Go `gofmt` toolchain.

This package provides a Go client for project-user authentication, collections
and records, object storage, versioned bucket policies, realtime subscriptions,
function metadata and revisions, and secret metadata and value-version
administration over REST. The implementation is intentionally a partial SDK:
function invocation, secret plaintext retrieval, public queue APIs, browser
APIs, and generated protobuf bindings are not exposed. Generated OpenAPI models
cover the current SDK request and response types, while `LookupOpenAPIOperation`
looks up entries in the complete REST operation catalog. It uses the standard library and the project's
WebSocket dependency.

```go
client, err := nucleus.NewClient("https://nucleus.example", projectID)
if err != nil {
	return err
}

credentials, err := client.Login(ctx, email, password)
if err != nil {
	return err
}
// Store credentials in the application's protected token store. The client
// does not retain them; pass the access token explicitly on authenticated calls.
page, err := client.ListCollections(ctx, credentials.AccessToken, 50, "")
if err != nil {
	return err
}
records, err := client.ListRecords(ctx, credentials.AccessToken, page.Items[0].ID,
	nucleus.RecordListOptions{Limit: 50})
```

Remote origins must use HTTPS. For local development only, cleartext HTTP can
be enabled for loopback addresses with `nucleus.AllowInsecureLoopback()`.
`Refresh` makes exactly one request because the server rotates and consumes the
old credential. `RefreshSingleFlight` shares one in-flight rotation among
concurrent calls on the same client with the same token. It does not store the
returned credentials; atomically replace the caller's token pair with the
result. After an ambiguous network failure, do not replay the old token blindly.
Requests have a configurable 30-second maximum via `WithRequestTimeout`; a
shorter call-context deadline wins. Context cancellation stops in-flight
requests, redirects are rejected, and responses are capped at 1 MiB. Error
values omit response bodies.

Record data and schema are exposed as `encoding/json.RawMessage` so `int64` and
fixed-precision JSON number tokens are not rounded. `UpdateRecord` and
`DeleteRecord` require the positive current version and send the quoted
`If-Match` header. List filters are bounded JSON ASTs in `RecordListOptions`
and encoded as unpadded base64url; the server remains authoritative for filter
validation, authorization and policy-before-pagination.

Object uploads accept an `io.Reader` and declared length, default to a 64 MiB
client-side cap, and are sent once without retry. Supply an optional lowercase
SHA-256 digest and UTF-8 display key; the key is encoded as RFC 8187 metadata,
never a filesystem path. Downloads return a streaming `io.ReadCloser` which
the caller must close. Signed download URLs are bearer capabilities and must
not be logged or shared.

Storage bucket/object streaming and versioned bucket policy methods are covered
by a live REST integration test. Object SHA-256 metadata uses the contract's
`sha256` field.

Cursor-paginated list APIs also have context-aware pull iterators: `Collections`,
`Records`, `Buckets`, `Objects`, `Functions`, and `Secrets`. Call `Next()` until
it returns `ok == false`; page errors and context cancellation are returned as
errors. Iterators do not prefetch and hold at most one page. Call `Close()` when
stopping early to release that page and cursor state. Function revision lists
remain a single bounded page because their REST contract has no continuation.

Realtime subscriptions, bucket policy methods, function metadata/revision
operations, and secret metadata/value-version operations are implemented in
this increment. Public queue APIs are not supported by the current server
contract. Operator credentials, browser APIs, and generated OpenAPI/protobuf
bindings are not exposed by this Go package. Automatic async pagination and
cross-process refresh coordination remain open. Safe GET operations retry at most once after
a network failure or HTTP 502, 503 or 504, honoring `Retry-After` only up to
one second. Mutations, including refresh, are never automatically retried.
See `design.md` section 16 and the [roadmap acceptance register](../../docs/compatibility/roadmap-acceptance.md)
for remaining SDK work.

## Development

```console
go test ./sdk/go -count=1
go vet ./sdk/go
```

The package requires Go 1.26 or newer, matching the root module. Project CI is
pinned to Go 1.27.5.


Bucket policy metadata can be read and replaced with `ListBucketPolicies` and
`ReplaceBucketPolicies`. Replacement requires the current positive policy
version; the server enforces authorization, step-up and policy validation.

Realtime connections use `ConnectRealtime` with an explicit access token. The
client requests a short-lived ticket with `Cache-Control: no-store`, then sends
it only in `nucleus.auth.<ticket>` during the WebSocket handshake. Redirects
are disabled for the handshake so the credential is never forwarded to another
origin. The client offers `nucleus.v1`, disables compression, bounds frames,
validates message fields and deduplicates recently seen event IDs in a bounded
cache. `Subscribe` checks that cursors belong to the active project and
collection. `Iterator(ctx)` offers a caller-cancelable pull loop. Delivery is at
least once: deduplicate events durably by `(subscription_id, event_id)` and
fetch an authorized REST snapshot after `subscribed` or `resync_required`.

The Go client exposes metadata-only function listing/revision listing and
versioned function creation, immutable revision upload, and activation. Writes
require a `StepUpProof`; the client completes `/auth/step-up` before sending the
mutation. Operator sessions must provide their MFA code in the proof. Artifacts
are base64 encoded for JSON and limited to 700 KiB decoded. Function invocation
is not exposed because worker isolation has not passed release review.
