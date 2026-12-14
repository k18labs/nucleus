# ADR 0019 — Offline SQLite and local object backups

## Status

Implemented for creating, verifying, and restoring standalone SQLite/local-storage bundles.
A complete operational restore drill remains open.

## Context

The v1.0 roadmap requires a consistent standalone backup containing database
metadata and referenced object bytes. The installation keyring must remain
separately protected. PostgreSQL recovery uses server-native backup and PITR
tools; S3 recovery depends on provider versioning and object manifests.

## Decision

- New bundles use encrypted v2 by default with the active key from the separate
  protected keyring. Operators must match a protected keyring backup to the
  database bundle recovery point. `--plaintext` explicitly opts into a new v1
  plaintext bundle and emits a confidentiality warning. Existing v1 bundles
  remain verifiable and restorable.
- `nucleus backup --config ... --output ...` is supported only for SQLite and
  local storage. It acquires the database instance lock and storage lock before
  making a snapshot, so a nucleus server or worker cannot mutate the install.
- SQLite `VACUUM INTO` creates a consistent database snapshot. Every ready
  object row is copied through the local adapter's symlink-resistant `Open`,
  and its byte count and SHA-256 must match the database metadata.
- The new output directory has owner-only permissions. It contains
  `database.sqlite`, `objects/<blob_id>`, and a versioned `manifest.json` written
  last. Existing destinations are rejected. Verification checks all file
  digests, SQLite integrity and foreign-key integrity, and manifest/database
  object parity. The manifest is capped at 16 MiB/100,000 entries and each
  object is capped at 1 GiB.
- `nucleus backup verify --config ... --path ...` authenticates encrypted
  bundles without modifying them; existing plaintext v1 bundles can still be
  verified without a config. The keyring is excluded and must be backed up
  through the protected operator process with a matching recovery point.
- `nucleus backup prune --directory ... --keep N` applies bounded retention to
  a dedicated directory of immutable bundles. It verifies every immediate
  child before deleting any, refuses non-bundle entries and symlinks, and
  retains the newest verified bundles by directory modification time. It
  rechecks the retention directory's filesystem identity before removal so a
  replaced root cannot redirect cleanup into another directory. Encrypted
  bundles require the matching keyring through `--config`.
- `nucleus restore --config ... --backup ... --output ...` verifies encrypted
  bundles first and restores into a new private directory; existing plaintext
  v1 bundles remain restorable without a config. Restore recreates local object
  storage through secure staging and commit, verifies SQLite and object hashes
  again, and writes a completion receipt last. Existing destinations and
  destinations overlapping the source bundle are rejected.
- PostgreSQL and S3 are rejected by the command with directions to use their
  native recovery tooling. No restore or traffic-switch operation is claimed.
- The operator guide now specifies a manual recovery outline: PostgreSQL PITR
  into isolation, version-aware object recovery to a separate prefix, exact
  database-row/object inventory comparison by key, size and SHA-256, and
  manual review before traffic cutover. This is provider-dependent operational
  guidance, not a Nucleus manifest exporter, S3 restore implementation or
  validated recovery drill. Startup S3 reconciliation handles staging and
  multipart state only; it is not committed-object reconciliation.

## Consequences

- Backups require an offline installation and an existing parent directory.
- V1 plaintext bundle verification detects accidental corruption. V2 bundles use standard-library AES-256-GCM for payload confidentiality and manifest authenticity; neither format establishes that an operational cutover has succeeded.
- The versioned, bounded-memory AES-GCM format is implemented in `internal/backup/cryptostream` and integrated into bundle creation, verification, restore, and pruning. Existing v1 plaintext bundles remain supported. Independent cryptographic and security review remains a v1.0 release gate.
- Retention pruning does not provide secure deletion on copy-on-write, snapshotting, or remote storage systems.
- An end-to-end restore drill with a matching keyring and application-level
  object reads, restore fault injection, PostgreSQL PITR procedure validation,
  and S3 object-manifest reconciliation remain required v1.0 work. The
  documented procedure does not close these validation gates.
