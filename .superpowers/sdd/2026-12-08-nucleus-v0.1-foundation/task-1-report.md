# Task 1 Report: Strict Configuration and Dependency Decisions

## Outcome

Implemented the nucleus v0.1 configuration foundation. The package exposes
`config.Load(io.Reader) (Config, error)` and
`config.LoadFile(path string) (Config, error)`, applies standalone defaults,
strictly rejects unknown TOML fields and malformed values, and validates the
supported SQLite/local/functions-disabled profile.

## Files

- `go.mod`: establishes `github.com/k18labs/nucleus` as a Go 1.26 module and
  pins the reviewed TOML and pure-Go SQLite modules.
- `go.sum`: records module checksums for the pinned direct dependencies.
- `internal/config/config.go`: configuration types, defaults, strict loading,
  file loading, and standalone validation.
- `internal/config/config_test.go`: contract and negative tests.
- `docs/adr/0001-standalone-sqlite-driver.md`: records the pure-Go SQLite
  choice, license rationale, constraints, and rejected CGO alternative.

## TDD evidence

The initial test-first run failed at compile time because `Load`, `Config`, and
the section types did not exist. This was the expected RED state:

```text
# github.com/k18labs/nucleus/internal/config
internal\config\config_test.go:29:14: undefined: Load
internal\config\config_test.go:34:10: undefined: Config
...
FAIL github.com/k18labs/nucleus/internal/config [build failed]
```

After implementing the first minimal loader, a review found listener, public
URL, and request-limit validation branches without independent test-first
evidence. Those branches were removed, tests were added, and the focused RED
run failed in all five intended cases (HTTP listen, gRPC listen, public URL,
zero limit, and negative limit). Reintroducing the minimal validation made the
focused test and full package test pass.

## Behavior covered

- Loads the exact design example and exposes every documented field.
- Applies local standalone defaults to an empty document.
- Rejects unknown keys through TOML metadata inspection.
- Rejects malformed TOML value types.
- Accepts only `sqlite` database and `local` storage drivers in v0.1.
- Keeps functions disabled until the planned isolation work is reviewed.
- Rejects blank database, storage, and security key paths.
- Rejects malformed listen addresses, non-HTTP(S) public URLs, and
  non-positive request-byte limits.
- Loads a valid on-disk configuration and reports file-open errors.

## Dependency decision

- `github.com/BurntSushi/toml v1.6.0` is pinned for TOML decoding; the reviewed
  module declares the MIT license.
- `modernc.org/sqlite v1.64.0` is pinned for Task 2; the reviewed module is a
  pure-Go `database/sql` driver and declares the BSD 3-Clause license. It
  requires Go 1.26, which sets the module baseline.

The ADR explicitly defers WAL, per-connection foreign-key enforcement, and a
bounded busy timeout to the persistence task, where those behaviors can be
tested against a real database.

## Verification

Fresh verification before commit:

```text
go test ./internal/config -count=1
ok github.com/k18labs/nucleus/internal/config

go vet ./internal/config
(exit 0, no diagnostics)

go test ./... -count=1
ok github.com/k18labs/nucleus/internal/config

git diff --check
(exit 0, no diagnostics)
```

## Concerns and follow-up

- The selected SQLite module adds a sizable generated-code and transitive
  dependency footprint once imported by Task 2; upgrades need explicit review.
- Task 1 only selects and pins the driver. It does not open SQLite or claim WAL,
  foreign-key, timeout, or filesystem-safety behavior; Task 2 owns those tests.
