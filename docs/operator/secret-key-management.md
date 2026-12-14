# Secret key management

Nucleus encrypts each secret version with a random data key and wraps that key
with the installation master key at `security.key_file`. Keep the keyring and
its backups private to the nucleus operator. Back it up separately from the
database; a database backup without its matching keyring cannot recover secret
values. A lost or corrupted keyring cannot be reconstructed from the database.

## Initialize and back up

`nucleus init` creates the keyring only when it is absent. It uses an exclusive
file create, a restrictive file ACL/mode, and a sibling lock file to serialize
initialization and key updates. The keyring directory must also be owned and
private to the operator; newly created directories receive restrictive
permissions. Startup fails if the keyring is missing,
malformed, linked, or accessible to other users. Keep the keyring path outside
the database backup and document its recovery owner and location. Do not copy
key bytes into `nucleus.toml`, logs, shell history, or tickets.

## Rotate the wrapping key

Stop every nucleus process using the installation before running rotation.
Before starting, back up the current database and keyring as a matched pair.
The command acquires the database installation lock and refuses to run while a
server owns it:

```text
nucleus secrets rotate --config nucleus.toml
```

Rotation creates a fresh key, records it as pending in the keyring, and stores
the old/new key IDs in the database checkpoint. It activates the new key and
rewraps historical data keys in bounded transactions. Secret ciphertext and
secret versions do not change. New writes after the command use the new active
key.

If the command stops or the host restarts, keep both keys and rerun the same
command. The checkpoint and pending key marker resume the operation. A
completed rotation is recorded in the database. The old key remains in the
keyring for recovery; this release has no old-key retirement command. Never
remove keys from the keyring by hand. Back up the keyring again after a
successful rotation and retain backups that match each database backup.

Rotation performance depends on the number of stored secret versions and
database IO. Each transaction processes at most 100 versions by default; no
reference-host throughput or duration claim has been measured.

## Recovery

Restore the database and keyring from the same backup point. Preserve both old
and new keys when a rotation checkpoint is incomplete, then rerun the rotation
command while the server is stopped. If the database indicates an incomplete
rotation but its target key is absent from the keyring, stop and restore the
matching keyring backup; do not generate a replacement key. Ask the operator
responsible for the protected backup if the original keyring cannot be found.

Administrative APIs never return secret plaintext. Function execution and
authorized function secret access remain disabled in this development slice.
