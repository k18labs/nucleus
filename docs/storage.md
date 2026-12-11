# Object storage

nucleus stores object metadata, authorization policy, quotas, audit records, upload reservations, and integrity metadata in its configured database. The object-byte adapter is selected with `storage.driver`; the local adapter is the default, and the S3-compatible adapter is opt-in.

## S3-compatible storage

S3 stores bytes privately under the configured installation prefix and project-scoped opaque IDs. Client filenames are metadata and never become remote keys. The same storage service enforces authorization, quota, content digest, upload expiry, and project isolation for local and S3 adapters.

Use a dedicated private general-purpose bucket where possible. Enable public access blocks and bucket-owner-enforced ownership on AWS. Do not configure public ACLs. One nucleus installation must own each configured prefix; separate databases must not share a prefix.

Keep the endpoint, bucket, region, and prefix stable for an existing database. v0.7 does not migrate object bytes or persist a binding to an S3 namespace. Switching from local storage or changing a bucket/prefix without an offline copy can leave ready metadata pointing at missing bytes while the server still starts. For an existing installation, stop all nucleus processes and make consistent backups. For each ready object row, copy local `<storage.path>/objects/<blob_id>` to S3 `<prefix>/projects/<project_id>/objects/<blob_id>`; for a prefix or bucket move, copy the old project/blob key to that same key below the new prefix. Verify object size and SHA-256 against the database, update configuration, test application reads, and only then retire the old store. Do not migrate abandoned staging entries or use the S3 configuration example as an in-place migration procedure.

The adapter uses conditional destination `CopyObject` with `If-None-Match: *`. A provider is supported only when it atomically enforces that condition; otherwise a concurrent or repeated write could replace immutable bytes. v0.7's provider integration evidence is limited to the pinned RustFS 1.0.7 fixture. Test any other provider and its policy behavior before deployment.

Required permissions, scoped by bucket and installation prefix:

- `s3:PutObject` on staging and committed object keys.
- `s3:GetObject` on staging and committed object keys.
- `s3:DeleteObject` on staging and committed object keys.
- `s3:ListBucket` for project discovery with `s3:prefix=<prefix>/projects/` and `s3:delimiter=/`, plus per-project staging listing constrained to `<prefix>/projects/*/staging/`.
- `s3:ListBucketMultipartUploads` to find incomplete uploads. AWS does not support prefix restriction for this action; use a dedicated bucket to avoid exposing upload names from other workloads.
- `s3:AbortMultipartUpload` on staging keys only.

The adapter does not require bucket administration, ACL changes, public access, or bucket creation. See [ADR 0014](adr/0014-s3-object-adapter.md) for the full operation table and provider notes.

During startup, the server holds its database instance lock, before listeners open, while it reconciles old staging bytes and releases interrupted upload reservations. That exclusivity is why the startup recovery call can use an empty live-upload set. The lock remains held while the process serves requests. Multi-replica recovery coordination is not implemented in v0.7; shared S3 storage alone does not make multiple nucleus processes safe to run against the same database and prefix.

S3 credentials use the AWS SDK v2 default credential chain and are never stored in object metadata. Keep deployment credentials narrowly scoped and rotate them through the hosting platform or credential provider.

## Local storage

Local storage writes object bytes beneath a private root and uses atomic publication, restrictive permissions, symlink-resistant open, and durable staging recovery. For PostgreSQL, the schema is bound to the root identity marker so a different local root cannot silently serve the same metadata.

Back up database metadata and object bytes as one consistent set. Restore into an isolated installation and verify object digests before switching traffic. A database backup without the corresponding object bytes is incomplete.
