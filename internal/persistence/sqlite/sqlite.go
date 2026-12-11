// Package sqlite opens and migrates the standalone SQLite database.
package sqlite

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"embed"
	"encoding/hex"
	"fmt"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	_ "modernc.org/sqlite"
)

const maxOpenConnections = 4

//go:embed migrations/*.sql
var migrationFiles embed.FS

type migration struct {
	version  int
	name     string
	contents []byte
	checksum [sha256.Size]byte
}

// Open opens a local file-backed database with bounded connections and
// connection-level safety settings. Operators must separately verify that a
// Unix path is not backed by a network-mounted filesystem.
func Open(ctx context.Context, path string) (*sql.DB, error) {
	if err := validateLocalPath(path); err != nil {
		return nil, err
	}
	absPath, err := filepath.Abs(path)
	if err != nil {
		return nil, fmt.Errorf("resolve sqlite path: %w", err)
	}
	parent := filepath.Dir(absPath)
	if err := os.MkdirAll(parent, 0o700); err != nil {
		return nil, fmt.Errorf("create sqlite directory: %w", err)
	}
	file, err := os.OpenFile(absPath, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, fmt.Errorf("create sqlite database: %w", err)
	}
	if err := file.Close(); err != nil {
		return nil, fmt.Errorf("close new sqlite database: %w", err)
	}
	if err := os.Chmod(absPath, 0o600); err != nil {
		return nil, fmt.Errorf("secure sqlite database: %w", err)
	}

	dsnURL := sqliteFileURL(absPath)
	query := dsnURL.Query()
	query.Set("_busy_timeout", "5000")
	query.Set("_foreign_keys", "on")
	query.Set("_journal_mode", "WAL")
	query.Set("_txlock", "immediate")
	dsnURL.RawQuery = query.Encode()
	db, err := sql.Open("sqlite", dsnURL.String())
	if err != nil {
		return nil, fmt.Errorf("open sqlite database: %w", err)
	}
	db.SetMaxOpenConns(maxOpenConnections)
	db.SetMaxIdleConns(maxOpenConnections)
	if err := db.PingContext(ctx); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("ping sqlite database: %w", err)
	}
	return db, nil
}

// OpenReadOnly opens an existing local database without creating files or
// changing permissions or journal mode. It is intended for diagnostic reads.
func OpenReadOnly(ctx context.Context, path string) (*sql.DB, error) {
	if err := validateLocalPath(path); err != nil {
		return nil, err
	}
	absPath, err := filepath.Abs(path)
	if err != nil {
		return nil, fmt.Errorf("resolve sqlite path: %w", err)
	}
	info, err := os.Stat(absPath)
	if err != nil {
		return nil, fmt.Errorf("inspect sqlite database: %w", err)
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("sqlite database %q is not a regular file", absPath)
	}
	dsnURL := sqliteFileURL(absPath)
	query := dsnURL.Query()
	query.Set("mode", "ro")
	query.Set("_busy_timeout", "5000")
	query.Set("_foreign_keys", "on")
	dsnURL.RawQuery = query.Encode()
	db, err := sql.Open("sqlite", dsnURL.String())
	if err != nil {
		return nil, fmt.Errorf("open sqlite database read-only: %w", err)
	}
	db.SetMaxOpenConns(maxOpenConnections)
	db.SetMaxIdleConns(maxOpenConnections)
	if err := db.PingContext(ctx); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("ping sqlite database read-only: %w", err)
	}
	return db, nil
}

func sqliteFileURL(absPath string) *url.URL {
	urlPath := filepath.ToSlash(absPath)
	if filepath.VolumeName(absPath) != "" && !strings.HasPrefix(urlPath, "/") {
		urlPath = "/" + urlPath
	}
	return &url.URL{Scheme: "file", Path: urlPath}
}

func validateLocalPath(path string) error {
	trimmed := strings.TrimSpace(path)
	if trimmed == "" || trimmed != path {
		return fmt.Errorf("sqlite path must be a non-empty unpadded local file path")
	}
	if strings.HasPrefix(path, `\\`) || strings.HasPrefix(path, "//") {
		return fmt.Errorf("sqlite path must not use a Windows network or device namespace")
	}
	lower := strings.ToLower(path)
	if lower == ":memory:" || strings.HasPrefix(lower, "file:") || strings.Contains(path, "://") || strings.ContainsAny(path, "?#") {
		return fmt.Errorf("sqlite path must not be a memory database or URI")
	}
	return nil
}

// Migrate validates applied migration checksums and applies pending migrations
// in version order in a single transaction.
func Migrate(ctx context.Context, db *sql.DB) error {
	return migrate(ctx, db, migrationFiles)
}

func migrate(ctx context.Context, db *sql.DB, migrationFS fs.FS) error {
	if db == nil {
		return fmt.Errorf("migrate sqlite: database is nil")
	}
	migrations, err := loadMigrations(migrationFS)
	if err != nil {
		return err
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin sqlite migration: %w", err)
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS schema_migrations (
        version INTEGER PRIMARY KEY,
        checksum BLOB NOT NULL,
        applied_at TEXT NOT NULL
    )`); err != nil {
		return fmt.Errorf("create migration catalog: %w", err)
	}

	applied, err := readApplied(ctx, tx)
	if err != nil {
		return err
	}
	// Capture the source schema before applying any pending migration. Version
	// 0018 uses this stable origin to decide whether old row snapshots need a
	// project-wide replay checkpoint. The value and all resulting rows are
	// persisted in the same transaction as migration 0018.
	sourceVersion := 0
	for version := range applied {
		if version > sourceVersion {
			sourceVersion = version
		}
	}
	if err := validateApplied(migrations, applied); err != nil {
		return err
	}
	for _, m := range migrations {
		if _, exists := applied[m.version]; exists {
			continue
		}
		if _, err := tx.ExecContext(ctx, string(m.contents)); err != nil {
			return fmt.Errorf("apply migration %s: %w", m.name, err)
		}
		if m.version == 18 {
			if err := initializeReplayCheckpoints(ctx, tx, sourceVersion); err != nil {
				return fmt.Errorf("initialize replay checkpoint migration context: %w", err)
			}
		}
		if m.version == 19 {
			if err := rebuildReplayCheckpointsFromSchemaEpoch(ctx, tx); err != nil {
				return fmt.Errorf("rebuild replay checkpoints from schema epoch: %w", err)
			}
		}
		if m.version == 20 {
			if err := repairEstablishedReplayCheckpoints(ctx, tx); err != nil {
				return fmt.Errorf("repair established replay checkpoints: %w", err)
			}
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO schema_migrations(version, checksum, applied_at) VALUES (?, ?, ?)`, m.version, m.checksum[:], time.Now().UTC().Format(time.RFC3339Nano)); err != nil {
			return fmt.Errorf("record migration %s: %w", m.name, err)
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit sqlite migrations: %w", err)
	}
	return nil
}

func initializeReplayCheckpoints(ctx context.Context, tx *sql.Tx, sourceVersion int) error {
	if _, err := tx.ExecContext(ctx, `INSERT INTO outbox_replay_checkpoint_context(singleton,source_schema_version,recorded_at) VALUES(1,?,?)`, sourceVersion, time.Now().UTC().Format(time.RFC3339Nano)); err != nil {
		return err
	}
	// Pre-tombstone sources need a refresh fence across every project's full
	// migration-time history. Schema 16 temporarily leaves this empty so
	// migration 0019 can reconstruct its pre-epoch boundary.
	if sourceVersion > 15 && sourceVersion < 17 {
		return nil
	}
	_, err := tx.ExecContext(ctx, `INSERT INTO outbox_replay_checkpoints(project_id,sequence)
		SELECT projects.id, COALESCE(outbox_sequence.last_sequence,0)
		FROM projects LEFT JOIN outbox_sequence ON outbox_sequence.project_id=projects.id`)
	return err
}

func rebuildReplayCheckpointsFromSchemaEpoch(ctx context.Context, tx *sql.Tx) error {
	var sourceVersion int
	if err := tx.QueryRowContext(ctx, `SELECT source_schema_version FROM outbox_replay_checkpoint_context WHERE singleton=1`).Scan(&sourceVersion); err != nil {
		return fmt.Errorf("read persisted source schema version: %w", err)
	}
	// Migration 0018 already records the correct full-history boundary for
	// sources <=15 and 17. Preserve it when 0019 is applied later so post-0018
	// events and projects remain replayable. Only source 16 lacks an 0018
	// checkpoint and needs reconstruction from the 0016 epoch.
	if sourceVersion != 16 {
		return nil
	}
	var epochText string
	if err := tx.QueryRowContext(ctx, `SELECT applied_at FROM schema_migrations WHERE version=16`).Scan(&epochText); err != nil {
		return fmt.Errorf("read schema-16 migration epoch: %w", err)
	}
	epoch, err := time.Parse(time.RFC3339Nano, epochText)
	if err != nil {
		return fmt.Errorf("parse schema-16 migration epoch: %w", err)
	}
	epoch = epoch.UTC()
	// Outbox timestamps use a fixed-width nanosecond layout, so a normalized
	// epoch can be compared lexically without losing sub-microsecond ordering.
	epochKey := epoch.Format("2006-01-02T15:04:05.000000000Z")
	if _, err := tx.ExecContext(ctx, `UPDATE outbox_replay_checkpoint_context SET schema16_epoch_at=? WHERE singleton=1`, epochKey); err != nil {
		return fmt.Errorf("persist schema-16 replay epoch: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM outbox_replay_checkpoints`); err != nil {
		return fmt.Errorf("clear intermediate replay checkpoints: %w", err)
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO outbox_replay_checkpoints(project_id,sequence)
		SELECT projects.id,
			max(COALESCE(outbox_sequence.pruned_through,0), COALESCE((
				SELECT max(event.sequence) FROM outbox AS event
				WHERE event.project_id=projects.id AND event.created_at<=?
			),0))
		FROM projects LEFT JOIN outbox_sequence ON outbox_sequence.project_id=projects.id`, epochKey)
	return err
}

func repairEstablishedReplayCheckpoints(ctx context.Context, tx *sql.Tx) error {
	var sourceVersion int
	if err := tx.QueryRowContext(ctx, `SELECT source_schema_version FROM outbox_replay_checkpoint_context WHERE singleton=1`).Scan(&sourceVersion); err != nil {
		return fmt.Errorf("read persisted source schema version: %w", err)
	}
	// Source 16 has the correctly reconstructed 0016 epoch checkpoint. Source
	// 15-or-earlier and 17 got a correct full-head boundary from 0018; repair
	// those rows in case an already-applied 0019 moved them to today's head.
	if sourceVersion == 0 || sourceVersion == 16 || sourceVersion > 17 {
		return nil
	}
	// The superseded schema-19 migration stamped this column while rebuilding
	// established checkpoints. The corrected schema-19 returns before writing
	// it. Use that durable marker to avoid re-repairing pristine databases,
	// where recomputing from timestamps could move a valid migration boundary.
	var supersededEpoch sql.NullString
	if err := tx.QueryRowContext(ctx, `SELECT schema16_epoch_at FROM outbox_replay_checkpoint_context WHERE singleton=1`).Scan(&supersededEpoch); err != nil {
		return fmt.Errorf("read superseded checkpoint repair marker: %w", err)
	}
	if !supersededEpoch.Valid {
		return nil
	}
	var appliedAt string
	if err := tx.QueryRowContext(ctx, `SELECT applied_at FROM schema_migrations WHERE version=18`).Scan(&appliedAt); err != nil {
		return fmt.Errorf("read schema-18 checkpoint epoch: %w", err)
	}
	epoch, err := time.Parse(time.RFC3339Nano, appliedAt)
	if err != nil {
		return fmt.Errorf("parse schema-18 checkpoint epoch: %w", err)
	}
	epoch = epoch.UTC()
	epochKey := epoch.Format("2006-01-02T15:04:05.000000000Z")
	if _, err := tx.ExecContext(ctx, `DELETE FROM outbox_replay_checkpoints`); err != nil {
		return fmt.Errorf("clear corrupted replay checkpoints: %w", err)
	}
	rows, err := tx.QueryContext(ctx, `SELECT id,created_at FROM projects`)
	if err != nil {
		return fmt.Errorf("list replay checkpoint projects: %w", err)
	}
	type projectRow struct{ id, createdAt string }
	var projects []projectRow
	for rows.Next() {
		var project projectRow
		if err := rows.Scan(&project.id, &project.createdAt); err != nil {
			rows.Close()
			return fmt.Errorf("read replay checkpoint project: %w", err)
		}
		projects = append(projects, project)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return fmt.Errorf("iterate replay checkpoint projects: %w", err)
	}
	if err := rows.Close(); err != nil {
		return fmt.Errorf("close replay checkpoint projects: %w", err)
	}
	for _, project := range projects {
		createdAt, err := time.Parse(time.RFC3339Nano, project.createdAt)
		if err != nil {
			return fmt.Errorf("parse project %s creation time: %w", project.id, err)
		}
		if createdAt.After(epoch) {
			continue
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO outbox_replay_checkpoints(project_id,sequence)
			SELECT ?, max(COALESCE(outbox_sequence.pruned_through,0), COALESCE((
				SELECT max(event.sequence) FROM outbox AS event WHERE event.project_id=? AND event.created_at<=?
			),0)) FROM projects LEFT JOIN outbox_sequence ON outbox_sequence.project_id=projects.id WHERE projects.id=?`, project.id, project.id, epochKey, project.id); err != nil {
			return fmt.Errorf("restore replay checkpoint for project %s: %w", project.id, err)
		}
	}
	if _, err := tx.ExecContext(ctx, `UPDATE outbox_replay_checkpoint_context SET repaired_at=? WHERE singleton=1`, time.Now().UTC().Format(time.RFC3339Nano)); err != nil {
		return fmt.Errorf("record replay checkpoint repair: %w", err)
	}
	return nil
}

// CheckMigrations verifies the complete embedded catalog using read-only queries.
func CheckMigrations(ctx context.Context, db *sql.DB) error {
	migrations, err := loadMigrations(migrationFiles)
	if err != nil {
		return err
	}
	applied, err := readApplied(ctx, db)
	if err != nil {
		return err
	}
	if err := validateApplied(migrations, applied); err != nil {
		return err
	}
	if len(applied) != len(migrations) {
		return fmt.Errorf("database has pending migrations")
	}
	return nil
}

// PlanMigrations returns the embedded migrations not yet applied. It performs
// read-only catalog queries and validates every applied checksum and version.
func PlanMigrations(ctx context.Context, db *sql.DB) ([]string, error) {
	if db == nil {
		return nil, fmt.Errorf("plan sqlite migrations: database is nil")
	}
	migrations, err := loadMigrations(migrationFiles)
	if err != nil {
		return nil, err
	}
	var exists bool
	if err := db.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM sqlite_master WHERE type='table' AND name='schema_migrations')`).Scan(&exists); err != nil {
		return nil, fmt.Errorf("inspect sqlite migration catalog: %w", err)
	}
	applied := map[int][]byte{}
	if !exists {
		pending := make([]string, len(migrations))
		for i, migration := range migrations {
			pending[i] = migration.name
		}
		return pending, nil
	}
	applied, err = readApplied(ctx, db)
	if err != nil {
		return nil, err
	}
	if err := validateApplied(migrations, applied); err != nil {
		return nil, err
	}
	pending := make([]string, 0, len(migrations)-len(applied))
	for _, migration := range migrations {
		if _, ok := applied[migration.version]; !ok {
			pending = append(pending, migration.name)
		}
	}
	return pending, nil
}

func validateApplied(migrations []migration, applied map[int][]byte) error {
	known := make(map[int]migration, len(migrations))
	for _, m := range migrations {
		known[m.version] = m
	}
	for version, checksum := range applied {
		m, ok := known[version]
		if !ok {
			return fmt.Errorf("applied migration %d is missing from this binary", version)
		}
		if !bytes.Equal(checksum, m.checksum[:]) && !matchesHistoricalPlatformMigration(m, checksum) && !matchesLegacyCRLF(m, checksum) {
			return fmt.Errorf("applied migration %d checksum mismatch", version)
		}
	}
	missingSeen := false
	for _, m := range migrations {
		_, exists := applied[m.version]
		if !exists {
			missingSeen = true
			continue
		}
		if missingSeen {
			return fmt.Errorf("applied migration %d follows a missing earlier migration", m.version)
		}
	}
	return nil
}

// These four immutable migrations were once checked out with native line
// endings. Only the exact canonical file and its historical CRLF digest are
// interchangeable. Changes to SQL or the migration catalog still fail closed.
func matchesLegacyCRLF(m migration, applied []byte) bool {
	canonicalLF := map[string]string{
		"0001_core.sql":                    "0cff3b7716e703dc302e2acac761ac9f0e779ade9f71b521cc2812849a45808c",
		"0002_identity_auth.sql":           "174b427068aa75d4a94ab53749792e12bf5ab882ba76b96bcf1efe1151c663d0",
		"0003_database.sql":                "65fcccdee2b7f73d31d8c66e888b1dd62e1317463b41e583f6834d7a6b4f553c",
		"0005_operator_password_proof.sql": "b7b9b21c065db59b908d4c7b4223fc6153e89e53defbc6cf92ad47abe77134a1",
	}
	if canonicalLF[m.name] != hex.EncodeToString(m.checksum[:]) {
		return false
	}
	historical := sha256.Sum256(bytes.ReplaceAll(m.contents, []byte("\n"), []byte("\r\n")))
	return bytes.Equal(applied, historical[:])
}

// Migration 0004 from d0bc9b9 and its interim revision from 1100f8c each
// shipped in LF and CRLF checkouts. Migration 0005 backfills both schemas.
func matchesHistoricalPlatformMigration(m migration, applied []byte) bool {
	if m.version != 4 || m.name != "0004_platform_roles.sql" {
		return false
	}
	const (
		canonicalLF   = "91a0683c49b436eced88caf5227554a89214a926565cc4a5abe339f917092c60"
		canonicalCRLF = "4397647e563c3ce013c5e9082c0e33b56c258c748e16244a4874e1c58ce321e2"
		interimLF     = "107ff304ec4f14ee61ecf9dfe334375582335e323c668e1338b9f1f99bba6870"
		interimCRLF   = "5eed8d0858ac37fee9d4f3e9c88cb17129a2d65f924e802bb58605cb681c6ebe"
	)
	embedded := hex.EncodeToString(m.checksum[:])
	if embedded != canonicalLF && embedded != canonicalCRLF {
		return false
	}
	switch hex.EncodeToString(applied) {
	case canonicalLF, canonicalCRLF, interimLF, interimCRLF:
		return true
	}
	return false
}

func loadMigrations(migrationFS fs.FS) ([]migration, error) {
	entries, err := fs.ReadDir(migrationFS, "migrations")
	if err != nil {
		return nil, fmt.Errorf("read embedded migrations: %w", err)
	}
	migrations := make([]migration, 0, len(entries))
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".sql") {
			continue
		}
		prefix, _, ok := strings.Cut(entry.Name(), "_")
		if !ok {
			return nil, fmt.Errorf("invalid migration filename %q", entry.Name())
		}
		version, err := strconv.Atoi(prefix)
		if err != nil || version <= 0 {
			return nil, fmt.Errorf("migration %q has an invalid version", entry.Name())
		}
		contents, err := fs.ReadFile(migrationFS, "migrations/"+entry.Name())
		if err != nil {
			return nil, fmt.Errorf("read migration %q: %w", entry.Name(), err)
		}
		migrations = append(migrations, migration{version: version, name: entry.Name(), contents: contents, checksum: sha256.Sum256(contents)})
	}
	if len(migrations) == 0 {
		return nil, fmt.Errorf("no embedded sqlite migrations")
	}
	sort.Slice(migrations, func(i, j int) bool {
		if migrations[i].version == migrations[j].version {
			return migrations[i].name < migrations[j].name
		}
		return migrations[i].version < migrations[j].version
	})
	for i := 1; i < len(migrations); i++ {
		if migrations[i-1].version == migrations[i].version {
			return nil, fmt.Errorf("migration version %d is duplicated by %q and %q", migrations[i].version, migrations[i-1].name, migrations[i].name)
		}
	}
	return migrations, nil
}

func readApplied(ctx context.Context, q interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}) (map[int][]byte, error) {
	rows, err := q.QueryContext(ctx, `SELECT version, checksum FROM schema_migrations ORDER BY version`)
	if err != nil {
		return nil, fmt.Errorf("read applied migrations: %w", err)
	}
	defer rows.Close()
	applied := map[int][]byte{}
	for rows.Next() {
		var version int
		var checksum []byte
		if err := rows.Scan(&version, &checksum); err != nil {
			return nil, fmt.Errorf("scan applied migration: %w", err)
		}
		applied[version] = checksum
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("read applied migrations: %w", err)
	}
	return applied, nil
}
