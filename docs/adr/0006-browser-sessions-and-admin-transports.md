# 0006. Browser sessions and administration transports

## Decision

The REST and gRPC adapters expose the same project administration service. An
operator session resolves a platform role for platform actions and an explicit
membership for project actions. The project list uses the authenticated user's
original project binding. Access-token rotation invalidates password proof, and
sensitive administrative writes require a proof at most five minutes old.
Each public administration mutation acquires the database writer lock, then
rechecks the same live session, proof and current platform permission or
project membership before writing.

Browser login starts with a same-origin CSRF read and a random host-only
pre-session cookie. After login the CSRF token binds to the access and refresh
credentials using HMAC-SHA-256. This permits a new tab to recover its CSRF
token and refresh after access expiry using the existing credential store.
All cookie mutations require the exact configured Origin and the matching
custom header. Logout checks the refresh family and the requested project.
It can revoke a session whose access token has expired. An already-revoked
family can clear its browser cookies.

Applications keep credential cookies HttpOnly. Browser refresh takes an
origin-wide Web Lock and checks the current shared session before rotating.
This requires a browser with Web Locks in a secure context. Signing in as
another account requires ending the current browser session first.

## Consequences

Session cookies and token refresh history use the existing tables. The
password proof uses migration 0005. Keyset cursors encrypt typed positions
and expire on process restart. Successful password login and explicit
step-up create independent proofs for their own sessions. Browser password
proof and revocation have the same server semantics as bearer sessions.

Invitation links carry their one-time credential in a fragment and rely on
out-of-band delivery to the invitee. The administration API issues the link.
The console milestone provides its landing page. Browser UI coverage,
operator MFA and independent security review remain pending.
