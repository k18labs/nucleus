# nucleus v0.4 Console and SDK Design

**Status:** Implementation design for the v0.4 milestone. The authoritative requirements remain `design.md` sections 4–9, 15–16, 20–24.

## Intent

Make a fresh nucleus installation usable through documented interfaces: securely enroll an initial operator, create or explicitly adopt a project, invite and verify project users, manage collection policies, and use the existing project database API from an embedded console and TypeScript SDK.

## Approaches

1. **Direct database access from the console:** rejected because it would bypass the shared service, scope, audit, and policy boundaries.
2. **CLI-only project administration:** rejected because it cannot meet the v0.4 embedded-console acceptance gate.
3. **Public administrative services with a same-origin console:** selected. The console uses the same permission-checked REST contracts as other browser clients; the protobuf AdminService uses the same application services. Platform and project scopes stay distinct, with explicit project memberships.

## Architecture

- A local `nucleus operator enroll --config PATH` command consumes the existing single-use bootstrap token. Enrollment closes permanently after the first operator; rerunning `init` cannot reopen it. Adopting the ownerless Starter Project is an explicit authenticated platform action. Creating a project grants the creator one explicit owner membership in that project and no access to other projects.
- New project creation atomically adds bounded built-in roles, the creator membership, a narrowly scoped collection-creation policy, and an audit event. Record policies remain deny-by-default. Project discovery returns only projects for which the authenticated principal has explicit membership.
- Project administration is implemented in `internal/admin` and scoped auth, policy, project, and audit services. REST and gRPC call these services; handlers do not use SQL or grant hidden access.
- Owners can list project users and sessions, invite pending users, assign bounded built-in roles, disable users, revoke sessions, manage collection policies with expected versions, and preview a bounded policy against validated sample data. An invitation response returns a single-use verification link only to an authenticated, authorized project administrator. The admin transfers that link out of band. Public self-registration and password recovery remain disabled until a delivery adapter exists.
- Collection-scoped policy rows use a composite `(project_id, collection_id)` reference. Existing project-wide and record-specific rules remain unchanged; new collection rules match only their named collection. Policy changes take effect on the next request.
- Separate browser-session login/refresh/logout endpoints issue `Secure`, `HttpOnly`, `SameSite=Strict` access/refresh cookies for operator and project-user browser sessions. Cookie-authenticated unsafe requests require an exact configured-origin match and a session-bound CSRF token in a custom header. Browser JSON never contains bearer or refresh tokens. Bearer REST/gRPC clients continue to use authorization metadata. Mixed cookie and bearer credentials are rejected. Browser refresh uses the Web Locks API and verifies the shared cookie session after acquiring the lock, avoiding refresh replay across tabs. Sensitive management writes require a fresh password step-up; MFA remains a later milestone.
- The console is a React + TypeScript static build embedded with Go `embed`. It exposes only Overview, Database, Authentication, and Audit features backed by enabled contracts. It uses no third-party assets or trackers, sets a restrictive CSP, and provides keyboard, responsive, loading, empty, error, and denied states.
- The TypeScript SDK generates types from OpenAPI 3.1 and protobuf. It provides REST browser and Node entry points; browser sessions use the dedicated cookie routes, while Node bearer credentials stay in memory unless the caller supplies a protected token provider. `lossless-json` preserves 64-bit integers and fixed-point decimal tokens. Reads can be retried within a bound; mutations are never automatically retried because idempotency keys are not implemented. Pagination continues when an empty page has a cursor.

## Security and compatibility

- TLS remains mandatory for non-loopback listeners. Cookie login and mutations validate Origin and CSRF, including pre-authentication login. The console is same-origin and does not enable CORS.
- Role grants are explicit. The platform operator does not gain implicit access to project data; creating or adopting a project records a specific membership.
- Raw invitation tokens and credentials never appear in logs or normal API responses. Only the authorized invite operation returns its one-time verification link.
- The initial project role set is bounded: owner, administrator, developer, auditor, and application user. Built-in permission names are allowlisted. No custom code execution, unrestricted SQL, field masks, or unimplemented service screens are added.
- Existing v0.3 bearer clients and REST/gRPC data contracts remain supported. New fields and routes are additive. Project-policy migration preserves existing wildcard and record-specific rules.

## Open decisions and limits

- The v0.4 invite path uses administrator-mediated out-of-band delivery. SMTP/provider integration remains open; registration is still disabled.
- Operator MFA and WebAuthn remain deferred to v1.0. Password step-up is required for sensitive v0.4 management actions.
- Performance evidence will cover only measured local workloads. Linux reference p95, sustained throughput, CPU/RSS, startup, and realtime remain unmeasured until those environments/services exist.
- Supported browser/runtime versions and dependency licenses must be recorded in the compatibility matrix and lockfile. No gRPC-Web, storage, realtime, queue, secret, function, PostgreSQL, or S3 client is advertised.


### Browser and cursor contract

The browser obtains a pre-session random nonce with `GET /v1/auth/browser/csrf`.
The response body and a ten-minute `__Host-` cookie carry the same nonce. Login
checks the header and cookie in constant time and replaces the pre-session
cookie. The authenticated CSRF token uses HMAC-SHA-256 keyed by the random
refresh credential over a domain-separated access credential. The tokens
rotate together. The CSRF endpoint recovers the token for a newly opened tab
and reports the non-secret session ID for a current, renewable credential pair.
The separate `access_current` flag indicates whether access has expired. Same-origin
read restrictions and the absence of CORS protect the response.

Refresh clients take a Web Lock shared by all tabs on the origin, fetch the CSRF
state inside the lock and check the session ID. A tab whose credential was
already refreshed reuses the new CSRF state when access remains valid. A
sleeping tab can refresh the newer credential pair again after access expires. A change of account requires a new
sign-in flow. Application mutations are never automatically replayed.

Project, membership, user, session and audit lists use authenticated, encrypted
keyset cursors with a fifteen-minute lifetime. Both transports use the same
operation names and position types, including the exact stored project
timestamp string and the complete membership tuple. Cursors bind to the
principal, session project, requested project, operation, and effective limit.
Cursor encryption keys are process-local, so a restart requires a fresh list.

Regenerate the administration sections of `api/openapi.yaml` with
`python api/generate_admin_openapi.py`. The base OpenAPI contract is maintained
directly in YAML. The protobuf tool versions and generation command are in
`api/proto/README.md`.
