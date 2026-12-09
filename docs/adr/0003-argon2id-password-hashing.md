# ADR 0003: Argon2id password hashing

- Status: Accepted for v0.2
- Date: 2026-12-09

## Context

Design section 7 requires a maintained Argon2id implementation, per-password
random salt, encoded parameters, rehash support, and bounded expensive
verification. Password verification is a resource-exhaustion surface, so
stored parameters must not be trusted without limits.

## Decision

Use the maintained `golang.org/x/crypto/argon2` package and its `IDKey`
function. New hashes use Argon2id with 64 MiB, three iterations, four lanes, a
16-byte random salt, and a 32-byte output. These are RFC 9106's second
recommended settings. Store the algorithm/version/parameters/salt/output in a
PHC-style string so successful logins can identify hashes that need rehashing.

The verifier strictly parses the stored value before work begins. It accepts
at most 128 MiB, ten iterations, eight lanes, 16–64 byte salts, and exactly a
32-byte output. The `PasswordManager` bounds concurrent Argon2 work to two
operations, so its worst accepted memory use is bounded to 256 MiB. Passwords
are limited to 12–1024 bytes. HTTP rate limiting remains a required v0.3 gate
before any public authentication endpoint is enabled.

## Consequences

- The implementation does not provide or modify a cryptographic algorithm.
- The default parameters are a baseline, not a claim of production-optimal
  cost. v0.2 acceptance includes a password hash/verify benchmark on documented
  hardware; operators may need hardware-specific configuration in later work.
- The stored parameter caps are part of the compatibility contract. Raising
  them requires a bounded migration/review and updated capacity measurements.
- Argon2 calls already in progress cannot be canceled; context cancellation
  stops callers waiting for an available work slot.
