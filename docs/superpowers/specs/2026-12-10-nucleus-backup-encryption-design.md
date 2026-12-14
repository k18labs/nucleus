# Nucleus backup encryption design

## Status

The bounded payload framing primitive and authenticated binary manifest
envelope are implemented and tested under `internal/backup/cryptostream`.
Version 2 bundle creation, protected-keyring lookup, CLI, verification, restore,
and prune integration are implemented. The implementation follows this proposed
format. The feature remains a development contract until the listed platform,
compatibility, and independent security review gates pass.

## Goal

Meet `design.md` section 19 by allowing operators to encrypt offline SQLite and
local-storage backup bundles using a key from the protected nucleus keyring.
Keep memory use bounded for object files up to 1 GiB, authenticate all backup
metadata before using it, preserve verification and restore integrity checks,
and keep existing version 1 plaintext bundles readable.

## CLI behavior

- `nucleus backup --config ... --output ...` creates an encrypted v2 bundle by
  default using the active `security.key_file` key. The keyring is not copied
  into the bundle.
- `nucleus backup --plaintext --config ... --output ...` explicitly creates a
  legacy plaintext v1 bundle. `--encrypt` remains an accepted explicit
  spelling of the encrypted default; combining it with `--plaintext` fails.
- `nucleus backup verify --path ... --config ...` loads the keyring when the
  bundle is encrypted. Plaintext bundles remain verifiable without a config.
- `nucleus restore --backup ... --output ... --config ...` loads the matching
  keyring for encrypted bundles. Restore never creates a keyring from scratch.
- `nucleus backup prune` verifies bundles before deletion. Encrypted bundles
  require `--config` so verification uses their keyring key; pruning fails
  closed if any entry cannot be authenticated and checked.
- CLI output prints the key ID, never key bytes. Errors are generic and do not
  include paths or ciphertext-derived details beyond ordinary command context.
- Encrypted backup plaintext snapshots and copied object bytes are written
  under an owner-only `.staging` directory inside the private destination. A
  process crash can leave that data there; because the destination is
  incomplete and extra entries are rejected, it cannot be verified or restored
  until an operator removes or quarantines it. The staging directory and
  individual files must remain owner-only on supported platforms.
- The encrypted default makes the separately protected keyring a required
  recovery dependency. Match its recovery point to each database bundle.
  Existing plaintext v1 bundles remain readable/restorable; new v1 bundles
  require an explicit `--plaintext` opt-out.

## Version 2 bundle layout

The directory layout stays `database.sqlite`, `objects/<opaque blob id>`, and
`manifest.json`. Each payload file uses a framed streaming AES-256-GCM format.
`manifest.json` uses a binary envelope with this exact layout:

| Offset | Length | Meaning |
| --- | ---: | --- |
| 0 | 8 | ASCII magic `NUCBK002` |
| 8 | 4 | Big-endian format version, exactly `2` |
| 12 | 1 | Key ID byte length, 1–64 |
| 13 | variable | UTF-8 key ID, matching the keyring ID grammar |
| next | 16 | Random bundle ID |
| next | 12 | Random manifest AES-GCM nonce |
| next | 4 | Big-endian ciphertext length, 1–16 MiB + 16 |
| next | length | GCM ciphertext and tag; no trailing bytes allowed |

The complete fixed header through the ciphertext length is GCM additional
authenticated data. It is parsed only within a 105-byte maximum, checked for
exact lengths and valid encodings, and used only to select a key and attempt
authentication. No payload path or semantic manifest field is trusted until
the tag succeeds. Decrypted manifest JSON is strict, duplicate-key checked,
bounded to 16 MiB, and validated before any manifest-provided path is joined to
the bundle root.

The authenticated plaintext manifest contains the version 1 database/object
size and SHA-256 records plus the bundle ID and encryption format version. Its
hashes refer to plaintext. A valid GCM tag authenticates the manifest; the
hashes continue to detect accidental damage after decryption and during
restore.

### Payload framing

- Each file begins with 8 ASCII magic bytes `NUCPAY02`, a 16-byte bundle ID,
  and a fresh 12-byte random nonce prefix. These 36 header bytes are AAD for
  every frame and must match the authenticated manifest bundle ID.
- Each frame begins with a 4-byte big-endian plaintext length (1–65,536; zero
  is reserved for the terminal frame), then exactly `length + 16` ciphertext
  bytes. Frame reads use `io.ReadFull`; short headers/ciphertexts fail.
- A final frame has length zero and exactly one 16-byte GCM tag. EOF before
  this frame, extra bytes after it, oversized lengths, or counter overflow are
  errors. The terminal tag authenticates completion and prevents valid-prefix
  truncation.
- The nonce is the 12-byte per-file random prefix XORed in its final 8 bytes
  with the big-endian frame counter, starting at zero. AAD is the 36-byte file
  header followed by a 4-byte path length, the UTF-8 logical relative path
  (`database.sqlite` or `objects/<blob id>`), the 8-byte counter and 4-byte
  plaintext length. Paths are bounded to 256 bytes. A fresh random prefix is
  generated for every file; counter exhaustion aborts before reuse.
- Encryption and decryption stream through fixed-size buffers. Decrypted data
  is written only to owner-only temporary files in a private new restore
  destination. Verification uses a private temporary directory and removes it
  on every exit path. The platform-specific private directory helper must be
  reused so Windows ACL behavior matches restore output.

The implementation streams payloads through bounded buffers, so working
payload memory is independent of total
payload size. It must not use `ReadAll`, whole-file AEAD, or plaintext scratch
files inside an externally visible bundle. Backup order is: create the new
owner-only directory; create and hash the SQLite plaintext snapshot; copy and
hash objects while consulting the still-open source database; encrypt each
object in place through a sibling temporary file and atomic replacement;
encrypt the database snapshot the same way; remove all plaintext temporary
files; write and sync the authenticated manifest last; sync directories and
then return success. On any failure, remove the entire new bundle directory.
Temporary replacements are created with owner-only ACL/mode and never replace
a destination symlink. If atomic replacement or directory sync fails, backup
fails and cleans up. The SQLite plaintext snapshot exists only within the
owner-only new backup directory and is replaced by ciphertext before the
manifest is committed. No plaintext secret copy is written into a separate
long-lived path.

## Key rotation and recovery

Bundles store the key ID and use `KeyringFile.ByID`; they do not assume the
current active key. Operators must retain old keyring entries until all
encrypted backups using them expire. `nucleus secrets rotate` must not remove
old keys while backups may still need them. The operator guide documents
matching key backup/recovery points, key retention, and loss-of-key behavior.
No password-derived key or custom cryptographic primitive is introduced.

## Verification and restore order

1. Validate bundle root and fixed envelope files using `Lstat`; reject
   symlinks, non-regular files, oversized envelope data, malformed header
   fields, invalid versions and trailing bytes.
2. Resolve the declared key ID from the protected keyring and authenticate the
   manifest ciphertext with the exact raw header as AAD before decoding or
   using encrypted manifest fields.
3. Strictly decode the authenticated manifest, require its bundle ID/version
   to match the header, and validate bounded IDs/digests/sizes.
4. Require the exact expected root and object entries; reject symlinks,
   unexpected files, duplicate IDs and path traversal.
5. Decrypt every payload to a private temporary file while checking every
   frame tag, terminal frame, plaintext size and SHA-256.
6. Run SQLite integrity, foreign-key, and object metadata parity checks on the
   decrypted database and object stream.
7. Restore by decrypting directly into the isolated destination, then run the
   existing database/object integrity checks and write the completion receipt
   last. Delete the partial destination on any error or cancellation.

## Compatibility and release gates

- **Implemented:** Version 1 plaintext verification and restore stay supported.
- Version 2 is emitted by default; version 1 is emitted only with explicit
  `--plaintext`. **Implemented:** no format autodowngrade occurs
  when an encrypted envelope has a missing or unknown key.
- **Implemented and locally tested:** round trip for database and objects;
  wrong key and missing key ID; historical keyring lookup after rotation and
  rejection of a valid unrelated keyring at the lookup boundary;
  manifest and payload tampering; chunk authentication; truncation and appended
  payload rejection; strict duplicate and unknown JSON handling; path attacks;
  cancellation cleanup; bounded-read behavior on a multi-chunk fixture; v1
  compatibility; Windows and Linux bundle/CLI tests; and race tests for backup,
  restore, and prune integration. This evidence does not replace an independent
  cryptographic review or real power-loss testing.
- Operator guide, ADR 0019, v1.0 plan, and compatibility notes document the
  current CLI and limitations. Keep the v1.0 gate open until independent
  cryptographic/security review, operational restore drills, and applicable
  durability gates pass.

## Risks and limitations

AES-GCM provides confidentiality and authenticity but not secure deletion from
snapshots or copy-on-write storage. The outer manifest envelope reveals the
algorithm and key ID, but no project, object, or database metadata. Random nonce
generation failure aborts the operation. Host root and process-memory access
remain trusted boundaries, consistent with the threat model.
