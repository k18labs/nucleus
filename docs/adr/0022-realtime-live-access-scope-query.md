# ADR 0022: resolve live realtime access and project scope together

- **Status:** Accepted
- **Date:** 2026-12-10

## Context

The 100-subscriber realtime profile showed repeated session validation and project-scope resolution as a major delivery cost. Previously each event performed separate live-access and project-scope resolution paths, with multiple session, account, membership and role reads. Deferring identity checks or caching scopes would make revoked sessions or changed memberships remain effective for queued events.

## Decision

Realtime uses `auth.Service.ValidateAccessAndResolveProjectScope` for every event. One parameterized SQL statement reads the access-session row, current operator or user status, user verification, and all current membership roles for the requested project. It builds the same bounded `ProjectScope` and rejects expired or revoked sessions, inactive or unverified users, disabled operators, invalid role data, and missing memberships. A single statement gives the session, account, and role checks one database snapshot.

Other callers retain `ValidateAccess` and `ResolveProjectScope`. The realtime hub uses the combined method when its auth provider implements it and retains the existing two-method fallback for test adapters and compatible providers.

## Consequences

- Session, membership, account and role state is still checked for every dispatched event; no authorization result is cached.
- The realtime path reduces several sequential database reads to one live access/scope query per event.
- Role permission and membership removal tests cover changes being reflected on the next combined lookup; logout tests cover immediate session revocation.
- The constrained Docker Desktop Linux 100-event/s, 100-subscriber run measured event-created p95 values of 66.4 ms and 62.8 ms in two ten-second samples with a four-worker fanout cap. This is a development-host result, not reference-host acceptance.
- PostgreSQL query-plan and load measurements and repeatability on local Linux storage remain open.
