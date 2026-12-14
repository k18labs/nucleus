# ADR 0011. Storage policy and download tickets

## Decision

Each operation requires an authenticated project scope. The shared policy engine checks the role permission and requires a matching allow. A matching deny takes precedence. Bucket discovery applies the authorized resource IDs in SQLite before pagination. Object creation, enumeration, download and deletion use the concrete bucket as the policy target. The repository also checks project and bucket when resolving upload and object IDs.

| Project role | Storage permissions |
| --- | --- |
| Owner, administrator | Create and list buckets, create, read and delete objects |
| Developer | List bucket metadata |
| Application user | Create, read and delete objects |
| Auditor | None |

Migration 0011 supplies project-level bucket rules for existing projects and seeds new projects on insertion. It upgrades recognized built-in role permission sets and retains custom definitions. A new bucket gets three object rules matching both its creator's principal type and ID. An administrator can replace the whole object rule set with an expected bucket policy version. The write transaction verifies current `policy.manage` membership and same-session password proof no older than five minutes. It commits the replacement and its metadata-only audit event together.

## Uploads and deletion

The service reserves declared bytes before streaming. It checks the measured size and optional SHA-256, rechecks the bucket policy, then publishes under the globally unique reservation ID. The SQLite transaction checks reservation expiry, observed policy version, and size before publishing ready metadata and appending the object creation audit event. The object key is display text. The service records `application/octet-stream`. Download transports must send untrusted bytes as an attachment with `X-Content-Type-Options: nosniff`.

A failed request discards its own staged token. A commit failure permits destination removal only when that call reports publication. A destination collision preserves the incumbent blob. After a metadata completion error, the service rereads the reservation on an independent context. A completed reservation resolves to its ready object by project, bucket and blob ID. A confirmed incomplete reservation permits compensation. An unavailable database defers the decision to startup recovery. Cleanup uses a bounded context independent of the disconnected request. The original error and any cleanup failures reach the caller. The reservation expiry puts a bound on quota retention if SQLite is unavailable to record a release.

Deletion removes the bytes first. Deleting metadata and recording the audit event share a SQLite transaction. If that transaction fails, reads report unavailable and an authorized retry can complete the deletion. Reads open a ready object's bytes and append a metadata-only audit event before handing the body to the transport.

## Signed downloads

Each service instance generates a random 256-bit HMAC key in memory. A ticket signs the project ID, bucket ID, object ID, GET method, actor ID and type, and an expiry at most five minutes from issuance using HMAC-SHA-256. Its project-scoped URL is rooted at the configured public origin. The token is a bearer capability and may be redeemed more than once until expiry. Treat the full URL as a credential in logs and diagnostics.

Issuance checks the current read permission and bucket policy. Redemption verifies the MAC, project and expiry, evaluates the current bucket policy for the signed actor, and audits the read. The ticket carries only the read grant from issuance. Changing the bucket policy can revoke access immediately. Restarting the service invalidates all outstanding tickets.

## Lifecycle

Before opening listeners, the standalone process holds exclusive locks for the database and local storage root, then reconciles staging with an empty set of surviving streams. Request drain and adapter shutdown precede lock release. Migration 0012 makes reservation IDs globally unique. New reservations also check for collisions with ready blob IDs under the SQLite writer lock. At startup, the service reads bounded pages of project IDs and uses an internal service scope for each project. For every incomplete upload it removes the reservation's blob before releasing quota. The release transaction records an actorless `upload.recover` event in that project. The service preserves completed objects, including historical ready blobs whose independent ID overlaps an unfinished reservation. This cleanup can run again after interruption. A consistent backup includes SQLite metadata and the corresponding committed object bytes.

## Display-key transport and known operational cost

REST and TypeScript clients encode object display keys as RFC 8187 UTF-8 extended header values: `UTF-8''` followed by percent-encoded UTF-8 bytes. This carries names outside the HTTP header ByteString range, including emoji, without changing the stored display text. Legacy ASCII `X-Object-Key` values without the prefix remain accepted. A literal key beginning `UTF-8''` must itself be encoded as an RFC 8187 value. The decoded value is validated as UTF-8 and remains display metadata only; it is never used in a filesystem path or response filename.

Startup recovery currently enumerates all non-completed upload rows, including already released/expired historical rows, because the recovery query also protects against interrupted earlier cleanup. Re-visiting those rows is idempotent but makes recovery work proportional to that history. This remains a known minor scaling cost; do not skip older rows without preserving the ability to remove a blob left by an interrupted publication and preserving completed or legacy-overlapping blobs.
