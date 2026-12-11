# 0008. Project-scoped TypeScript SDK

The SDK takes an explicit project ID at construction. Its Node entry takes an explicit token provider scoped to an origin, a project and one account. The browser entry holds a project session ID in memory. It resolves the CSRF token from the same-origin server and checks the session ID on every protected call. Both entries share the database client and the JSON transport.

Read responses preserve numeric tokens with lossless-json. Callers can supply bigint and decimal strings wrapped as LosslessNumber. Raw OpenAPI types remain available alongside public types that describe decoded values. Separate pinned generators produce OpenAPI types and protobuf message interfaces. The generated protobuf output requires no runtime library.

The client makes at most two attempts for a transient GET failure within one deadline. A mutation is sent once because this milestone has no idempotency keys. Multiple clients in one process can share a token provider. The provider serializes access to each project's credentials through the SDK. The origin-wide Web Lock coordinates cookie refresh across tabs. Cancellation before dispatch prevents rotation. Once the POST is sent the lock stays held until the browser processes the response or its independent deadline expires. An individual caller can stop waiting immediately. Each process owning a persistent Node token store needs exclusive use of its refresh family.

The package has its own development version and can be installed from a local tarball. The [SDK guide](../../sdk/typescript/README.md) records the version matrix, tests and reproduction commands.
