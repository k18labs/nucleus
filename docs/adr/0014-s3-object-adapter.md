# ADR 0014 — S3 object adapter configuration and client

## Status

Accepted for v0.7. Local and S3-compatible object adapters implement the shared BlobStore contract. Local storage remains the standalone default. Runtime recovery still holds the database instance lock for the server lifetime; multi-replica operation is outside this milestone.

## Decision

The S3 client receives endpoint and transfer settings from `[storage.s3]` and the object size cap from `limits.storage_max_object_bytes`. Metadata, quotas, authorization and audit stay in nucleus. Remote object keys use the configured installation prefix and the project-scoped opaque identifiers carried by `BlobStore`.

Use an existing, private, general-purpose bucket. Supply `bucket`, `region`, and a nonempty `prefix` whose slash-separated segments use ASCII letters, numbers, hyphens or underscores. One installation should own its prefix. Set `endpoint` to an HTTPS origin for an S3-compatible service. Omit it for the AWS service endpoint for the configured region. Select `path_style` when the provider requires it. [S3 bucket naming rules](https://docs.aws.amazon.com/AmazonS3/latest/userguide/bucketnamingrules.html), [AWS SDK endpoint configuration](https://docs.aws.amazon.com/sdk-for-go/v2/developer-guide/configure-endpoints.html).

The only cleartext option is an explicit numeric loopback HTTP origin with both `allow_insecure_loopback = true` and `path_style = true`. Use it with an isolated local fixture. Endpoint configuration excludes user information, non-root paths, query strings and fragments. AWS endpoint overrides from the environment and profiles are ignored for S3. The HTTP client uses the host's TLS trust store and declines redirects.

The SDK resolves credentials through its default chain, including the deployment environment, AWS profiles and runtime roles. Use scoped credentials from that chain. TOML has no credential fields. SDK logging is disabled, and constructor and credential-provider failures return fixed diagnostics. Construction validates settings and loads SDK configuration without probing the bucket. AWS credential HTTP clients are bounded and linked to adapter shutdown during construction, including shared refreshes detached from an individual caller. The SDK continues to select and validate its credential endpoints. Closing the adapter cancels its credential and S3 requests and releases its S3 transport's idle connections. [AWS SDK credential resolution](https://docs.aws.amazon.com/sdk-for-go/v2/developer-guide/configure-gosdk.html).

The part size defaults to 8 MiB and supports 5–64 MiB. Transfer concurrency is one. The object size cap follows the existing service limit of 1 GiB. `request_timeout` defaults to 30 seconds and accepts 1 second through 10 minutes. It applies to each HTTP exchange, including the response body. The upload service's stream deadlines will provide the overall operation limit.

## Bucket access

Provision the bucket and its private access controls outside nucleus. On AWS, enable Block Public Access and use bucket-owner-enforced object ownership. Use a dedicated bucket where multipart upload names from other workloads must remain private. [S3 Block Public Access](https://docs.aws.amazon.com/AmazonS3/latest/userguide/access-control-block-public-access.html), [S3 Object Ownership](https://docs.aws.amazon.com/AmazonS3/latest/userguide/about-object-ownership.html).

| Operation | Permission | Scope |
| --- | --- | --- |
| Upload stage, including multipart creation, part upload and completion | `s3:PutObject` | Staging object keys below the installation prefix |
| Inspect stage and committed objects, read committed content, copy the stage as a publication source | `s3:GetObject` | Only the installation's staging and committed object keys |
| Publish a committed blob with a destination condition | `s3:PutObject` | Committed keys below the installation prefix |
| Remove owned staging or committed bytes | `s3:DeleteObject` | Only the installation's staging and committed object keys |
| Discover project prefixes for staging reconciliation | `s3:ListBucket` | The chosen bucket with `s3:prefix` equal to `<prefix>/projects/` and `s3:delimiter` equal to `/` |
| Reconcile staging objects within each discovered project | `s3:ListBucket` | The chosen bucket with `s3:prefix` limited to `<prefix>/projects/*/staging/` |
| Find and abort abandoned multipart uploads | `s3:ListBucketMultipartUploads`, `s3:AbortMultipartUpload` | Listing on the chosen bucket. Abort permission only on the installation's staging keys |

AWS does not apply the `s3:prefix` condition to `ListBucketMultipartUploads`. Recovery must request only its owned staging prefixes and validate candidate keys before aborting. Grant the two `s3:ListBucket` permissions as separate statements with their stated prefix and delimiter conditions; a policy limited to staging prefixes alone cannot perform the installation-scoped project discovery request. Grant these object and listing permissions without bucket administration or ACL changes. [S3 operations and permissions](https://docs.aws.amazon.com/service-authorization/latest/reference/list_amazons3.html).

Final publication requires a provider that enforces destination `If-None-Match: *` atomically for the selected operation. Test that capability against each provider before enabling service use. The v0.7 adapter has integration coverage against the pinned RustFS fixture; that evidence does not establish compatibility with every S3-compatible service. [S3 conditional writes](https://docs.aws.amazon.com/AmazonS3/latest/userguide/conditional-writes.html).
