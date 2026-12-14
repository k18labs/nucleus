# ADR 0020: Mandatory TOTP for platform operators

**Status:** Accepted for v1.0 development; release gate remains open pending the work listed below.

## Context

Password-only operator sessions expose every platform and project boundary to a
single credential. Operators need a second factor for session issuance and
sensitive platform mutations without making a hosted identity provider a
runtime dependency. This decision follows the approved
[operator MFA design](../superpowers/specs/2026-12-10-nucleus-operator-mfa-design.md).

## Decision

- Require six-digit, 30-second TOTP through the maintained OTP library before
  issuing an ordinary operator session. Enrollment is mandatory on the first
  successful password login.
- Encrypt pending and active seeds with the installation keyring and bind the
  envelope to platform namespace, operator ID and factor version. Persist only
  hashes of login challenges and recovery codes.
- Reject reused or older TOTP counters transactionally. Recovery codes are
  one-use, issued ten at a time, and shown only during enrollment or explicit
  regeneration.
- Require password plus a factor for sensitive operator step-up. Keep project
  user login and password-only step-up semantics unchanged.
- Expose equivalent restricted challenge flows through REST, gRPC and the
  browser console. A challenge cannot access protected APIs or obtain an
  ordinary access or refresh credential.
- Provide only a host-local `nucleus operator mfa reset` for total factor loss.
  It requires an interactive exact-target confirmation and atomically records
  a metadata-only audit event, revokes sessions and clears factor state.
- Enforce a separate limit of five factor-related requests per TCP peer IP per
  fixed minute, bounded to 4,096 tracked peers. REST and gRPC share the budget.

## Consequences

TOTP works offline and with common authenticator applications, but remains
susceptible to phishing and depends on a usable system clock. Operators must
store recovery codes securely. Deployments behind a proxy may place multiple
operators in one source-address budget. Losing the database keyring makes
encrypted factors unavailable and requires the documented local reset after
key recovery has been ruled out.

## Validation and remaining gates

The worktree has SQLite and PostgreSQL storage migrations, challenge and replay
tests, REST/gRPC/browser contracts, console flow, local reset, and a passing
fresh-install workflow through CLI enrollment, browser administration, REST,
SDK and gRPC. PostgreSQL reset and SQLite reset-audit rollback tests pass;
`go vet ./...`, module verification, `govulncheck` v1.10.0, pinned protobuf
regeneration, license checks, Windows and Linux full Go tests, Linux full Go
race suite, SDK/console suites and `npm run test:fresh` pass. An independent
static review of sensitive auth/security boundaries found no confirmed
exploitable issue; it did not constitute a formal repository-wide or
worker-sandbox audit. The expired-challenge console state is covered.

This ADR does not declare the MFA milestone complete. Broader REST/gRPC edge
cases and formal independent whole-repository authentication/security review
remain release gates. The console shows a manual setup key; QR rendering is
not in the approved design. Track remaining work in the
[MFA plan](../superpowers/plans/2026-12-10-nucleus-operator-mfa.md).
