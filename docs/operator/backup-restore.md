# Backup and restore

## SQLite with local object storage

`nucleus backup` supports offline installations configured with SQLite and local
object storage. It acquires the database installation lock and storage lock,
creates a consistent SQLite snapshot, copies every committed object referenced
by the database, and writes a manifest containing the database and object
checksums. Stop all nucleus processes first. The configured local storage root
must already exist. The output must be a new directory outside both the
database path and storage root; its parent directory must already exist.

```sh
nucleus backup --config ./nucleus.toml --output ./backups/nucleus-2026-12-10
nucleus backup verify --config ./nucleus.toml --path ./backups/nucleus-2026-12-10
nucleus backup prune --config ./nucleus.toml --directory ./backups --keep 14
```

Retention cleanup operates only on a dedicated directory whose immediate
children are nucleus backup bundles. Before deleting any bundle, it verifies
every child, including its checksums and SQLite integrity. If any child is
unrelated, incomplete, corrupt, or a symlink, pruning stops without deleting
anything. The newest bundles by directory modification time are retained;
use unique, immutable bundle directory names and do not place other files in
this directory. Run prune only after backups have completed and are no longer
being copied or inspected.

By default, new backups are v2 bundles encrypted with the active AES-256-GCM key from `security.key_file`. The keyring itself is never copied into the bundle. Keep a protected keyring backup separate from the database bundle and match its recovery point; losing the key makes encrypted backups unrecoverable. Encrypted verify, restore, and prune commands require `--config` so Nucleus can authenticate the manifest and stream-decrypt payloads. CLI output reports the key ID used by the bundle; it never prints key material. Existing v1 plaintext bundles remain verifiable and restorable without a config. Use `--plaintext` only when a plaintext v1 bundle is specifically required; the explicit opt-out warns that database rows and object bytes are not confidential.
The `backup prune` command provides verified bundle-count retention, but does
not guarantee secure deletion on snapshots or remote filesystems. The
separately stored keyring protects application secrets and encrypted backup
bundles. Keep historical key IDs until all bundles using them have expired;
losing the matching key makes encrypted backups unrecoverable. Do not put the
keyring inside the backup directory or commit either artifact to source
control. The manifest is written last; a directory without `manifest.json` is
an incomplete backup.
Encrypted backup creation keeps temporary plaintext under an owner-only
`.staging` directory inside the private destination. A process crash can leave
staging files behind; the incomplete destination will fail verification and
restore until it is removed or quarantined. Treat these leftovers as sensitive
plaintext.
Verification checks file sizes and SHA-256 digests, SQLite integrity, and
foreign-key integrity. The `restore` command verifies the bundle, restores the
database and every object into a new private directory, rechecks their
integrity, and writes `restore-verified.json` last as a completion marker. It
does not overwrite or switch a live installation.

Files are flushed before success is reported. On Windows, the current
implementation does not flush parent-directory metadata. The backup package's
`DirectorySyncSupported` API reports this limitation, and successful `backup`
and `restore` commands print a warning. Completion therefore does not guarantee
that a sudden power loss preserves the newly created directory entries. After
interruption or a system crash, treat a backup without `manifest.json` or a
restore without `restore-verified.json` as incomplete. Subprocess tests cover
selected process-crash points; actual power-loss durability and complete
filesystem-boundary coverage remain open release gates.
Version 1 manifests are limited to 100,000 objects and 16 MiB; individual
object files are limited to 1 GiB, matching the configured maximum object size.
Version 2 encrypted manifests have a 16 MiB plaintext bound; encrypted payloads
are streamed in 64 KiB authenticated frames and use the same object-count and
per-object limits.

Back up `security.key_file` separately using the operator's protected secret
backup process. Keep its recovery point matched to the database bundle; losing
all copies makes encrypted secret values unrecoverable. Do not put the keyring
inside the backup directory or commit either artifact to source control.

## Encrypted backup recovery drill

Before relying on an encrypted backup, run a restore drill using a separately
recovered copy of the matching keyring, not the live keyring path alone:

1. Create a default encrypted backup and record its key ID and completion time.
2. Back up the keyring through the operator's protected process; record its
   recovery point separately from the database bundle.
3. In an isolated directory or host, restore that keyring to a private file and
   create a recovery config that points to it.
4. Run `nucleus backup verify --config <recovery-config> --path <bundle>` and
   `nucleus restore --config <recovery-config> --backup <bundle> --output <new-dir>`.
5. Run `nucleus doctor` against the restored installation, start an isolated
   instance, and verify representative authorized database and object reads.
6. Confirm a different valid keyring fails verification and restore, and that
   failed restore leaves no destination. Never put the recovery keyring inside
   the bundle or the bundle directory.

Record the bundle digest, key ID, keyring recovery point, software version,
restore duration, integrity results, and application-level read results. This
is an operator validation procedure; local CLI tests do not substitute for a
deployment restore drill.

Restore into a separate directory using the recovery config that points at the
separately recovered keyring. Then create a dedicated configuration for the
restored instance and review it before switching traffic:

```sh
nucleus backup verify --config ./recovery/key-recovery.toml --path ./backups/nucleus-2026-12-10
nucleus restore --config ./recovery/key-recovery.toml --backup ./backups/nucleus-2026-12-10 --output ./recovery/nucleus-2026-12-10
nucleus doctor --config ./recovery/nucleus.toml
```

Create `recovery/key-recovery.toml` before verification and restore, pointing
its `security.key_file` to the separately recovered keyring. After restore,
create `recovery/nucleus.toml` for the recovered installation, pointing its
SQLite path to the restored `database.sqlite`, local storage path to the
restored `storage` directory, and key file to the same recovered keyring. For
example:

```toml
[database]
driver = "sqlite"
path = "./nucleus-2026-12-10/database.sqlite"

[storage]
driver = "local"
path = "./nucleus-2026-12-10/storage"

[security]
key_file = "./keys/master.key"
```

Keep listeners bound to loopback while checking users, projects, records, and
object reads. Only switch traffic after that review. A restore directory
without `restore-verified.json` is incomplete; preserve it for investigation
and use a different new destination for another attempt.

## PostgreSQL and S3

The built-in `nucleus backup` and `nucleus restore` commands refuse PostgreSQL
and S3 configurations. The following is a deployment runbook outline, not an
automated Nucleus backup feature. Validate the exact commands and permissions
with the selected PostgreSQL and object-store providers before relying on it.

### Configure recovery before an incident

1. Enable and test PostgreSQL base backups plus continuous WAL archiving/PITR
   using the provider's supported tooling. Protect database backups and WAL as
   sensitive data, monitor archive lag and backup completion, and retain
   restore credentials separately from the database workload credentials.
2. Enable object versioning or an equivalent immutable recovery mechanism on
   the S3 bucket. Configure lifecycle rules so versions and delete markers
   outlive the database recovery window. Deny application credentials the
   ability to suspend versioning or permanently delete historical versions.
   Verify these controls against the actual S3-compatible provider; nucleus
   does not claim every provider implements AWS versioning semantics.
3. Schedule a read-only object inventory at a known time and retain it with
   the database recovery metadata. For every committed Nucleus object, record
   the exact bucket/key, provider version ID when available, byte size, and
   Nucleus SHA-256 digest. Nucleus keys use the configured prefix followed by
   `projects/<project-id>/objects/<opaque-blob-id>`; staging keys are under
   `projects/<project-id>/staging/`. Do not treat staging keys as committed
   objects. Encrypt and access-control inventories because key names and
   project identifiers may be sensitive.
4. Record UTC timestamps for database backup completion, WAL archive position,
   object inventory completion, and any object-store replication lag. Set and
   test deployment-specific RPO/RTO. A matching wall-clock timestamp alone
   does not prove that asynchronous object replication had completed.
5. Perform a restore drill into isolated PostgreSQL and object-store
   destinations. Preserve the source and target until validation and traffic
   cutover are complete. Define how clients are held or writes are quiesced
   during recovery-point selection. Include the protected keyring and its
   recovery point in the drill record; database PITR, selected object versions,
   and keyring state must be mutually compatible.

### Disposable provider compatibility drill

Use this procedure only for a non-production compatibility exercise with
disposable PostgreSQL and S3-compatible resources. It does not replace the
provider-backed restore and traffic-cutover drill above. Do not point the Nucleus
test suite or application at production credentials, buckets, or databases.

1. Create an isolated PostgreSQL 17 instance configured with `wal_level=replica`,
   `archive_mode=on`, and a provider-tested `archive_command` that copies each
   completed WAL segment to a durable archive. Take a base backup and record its
   identifier, backup start LSN, and backup end LSN. Then create a named restore
   point at or after that backup's start LSN, write a `before` marker row, and
   force a WAL switch. Write an `after` marker only after the named restore
   point. Wait until the archive contains every required WAL segment from the
   backup's start through the target; a successful `pg_switch_wal()` alone does
   not prove archive completion. Confirm the restore point appears in the
   server's WAL inspection output before copying the archive.
2. Enable versioning on a disposable S3 bucket before writing data. Upload a
   known byte sequence at one key and record its version ID and SHA-256. Overwrite
   it with different bytes and record the new version ID; delete the key and
   record the delete-marker version ID. Confirm the provider can retrieve the
   original bytes using the recorded version ID.
3. Restore the base backup to a separate PostgreSQL data directory and copy the
   complete archived WAL set into a separate recovery archive. Configure
   `restore_command` and `recovery_target_name` for the named point. Before
   starting recovery, confirm the target is at or after the base backup's redo
   start and that the archived WAL range covers it. Start the restored server
   isolated from application traffic. Require recovery to report that the
   target was reached, the pre-point marker to exist, and the post-point marker
   to be absent. A startup that waits for missing WAL or exits because the
   recovery target was not reached is a failed drill, not a successful restore.
   Record the selected recovery time/LSN and actual restore duration.
4. Copy the recorded pre-overwrite S3 version into a separate recovery bucket
   or prefix. Verify the recovered object digest and size without changing the
   source bucket. Confirm the current key still returns the later state or
   delete marker, proving the test selected an explicit historical version.
5. Compare the recovered database's ready-object rows and digests with the
   recovered object inventory, validate the protected keyring IDs against
   restored secret metadata, then start Nucleus in the isolated environment.
   Run `doctor` and authorized read checks before any traffic switch.
6. Record PostgreSQL backup/WAL identifiers, target LSN/time, object version
   IDs, keyring recovery point and key IDs, missing/unreferenced object counts,
   integrity results, restore durations, observed RPO/RTO, cleanup confirmation,
   and the operator who reviewed the results. A compatibility drill proves only
   the tested versions and commands; production acceptance requires repeating
   this procedure with the selected deployment provider and traffic path.

### Recover into an isolated environment

1. Stop or fence application writes and prevent automated cleanup jobs from
   mutating the recovery source. Select a PostgreSQL backup and PITR target
   timestamp/LSN, then record the selected point and the expected data-loss
   interval. Select the latest protected keyring backup known to contain every
   wrapping-key ID referenced by secret rows at that database point; when key
   rotation overlaps the point, preserve both old and new keys and its rotation
   checkpoint. A wall-clock-near keyring copy is not sufficient evidence of
   compatibility.
2. Restore PostgreSQL into a new isolated instance using the provider's
   documented procedure. Keep it inaccessible to production clients. Do not
   point Nucleus at it yet.
3. Restore the S3 bucket/prefix to a separate destination or recover exact
   object versions into a separate bucket/prefix. Do not restore versions by
   blindly copying current keys: a delete marker or later overwrite may not
   match the database PITR point. Use the retained inventory and provider
   version IDs to select bytes corresponding to the chosen database recovery
   point. Preserve the source versions and record every selected version ID.
4. Restore the selected protected keyring to a new private path, separate from
   the source and recovery database files. Confirm its required key IDs against
   the restored database's secret wrapping metadata using the documented
   operator procedure; do not print or export key material. If any referenced
   key is absent or the rotation checkpoint and keyring disagree, stop and
   select a compatible database/keyring recovery point.
5. Compare the restored database's ready-object rows against the selected
   object inventory. For each row, derive its project-scoped key from the
   configured prefix, project ID, and opaque blob ID; require an exact object
   match, expected size, and SHA-256 equal to the database digest. Stream reads
   to calculate digests instead of loading large objects into memory. Treat a
   missing object or mismatch as a failed recovery: do not expose traffic.
6. Inventory the recovered Nucleus object prefix and compare it with all
   ready-object rows from the restored database. Report unreferenced committed
   objects and staging objects separately. Keep unreferenced data for manual
   review; do not delete it during the drill. Nucleus's automatic S3
   reconciliation only cleans stale staging objects and multipart uploads;
   it does not validate, restore, or garbage-collect committed object keys.
7. Start Nucleus against the isolated restored PostgreSQL and S3 destinations,
   with the selected protected keyring and the same compatible configuration.
   Bind listeners to loopback/private interfaces, run `doctor`, and exercise
   authenticated reads for representative records and objects. Nucleus
   administrative APIs do not return secret plaintext and function secret
   access remains disabled. If the deployment has a separately approved
   application path that consumes secrets, validate it without logging or
   exporting plaintext; otherwise confirm required key IDs and rotation state
   from metadata only. Review audit records, project isolation, and service
   readiness.
8. Switch traffic only after validation. Keep the old database and object
   versions read-only until the deployment's rollback window ends. Record
   actual achieved RPO/RTO, selected database recovery point, object inventory
   and version IDs, keyring recovery point and key IDs, discrepancies, and the
   operator who approved the switch.

The metadata/object comparison above is an operator-run check; Nucleus does
not currently ship a PostgreSQL/S3 manifest exporter, version-aware S3 restore,
or automated reconciliation command. Do not run startup staging reconciliation
as a substitute for this comparison, and do not delete unmatched objects
until a separately reviewed retention decision is made.

## Restore status

The CLI restore path and post-copy integrity checks are implemented. An
automated integration test starts the restored service with the matching
keyring and reads a protected object through REST. This validates local service
recovery, but does not test an operator's DNS, load balancer, or client traffic
switch. Follow the review sequence above for a manual recovery; deployment
owners must test their actual traffic path and define RPO and RTO. Nucleus does
not promise universal recovery times.
