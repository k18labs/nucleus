package postgres

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"embed"
	"fmt"
	"io/fs"
	"strconv"
	"strings"

	"github.com/jackc/pgx/v5"
)

//go:embed migrations/*.sql
var migrationFiles embed.FS

// The transaction-scoped key is constant across nucleus instances and
// releases. PostgreSQL advisory locks have database-local scope.
const migrationLockKey int64 = 0x6e75636c65757301

type migration struct {
	version  int
	name     string
	contents []byte
	checksum [sha256.Size]byte
}

// Migrate checks previously applied checksums and applies pending migration
// files atomically, serializing concurrent runners in the same database.
func Migrate(ctx context.Context, db *sql.DB) error {
	return migrate(ctx, db, migrationFiles)
}

func migrate(ctx context.Context, db *sql.DB, migrationFS fs.FS) error {
	if db == nil {
		return fmt.Errorf("migrate PostgreSQL: database is nil")
	}
	migrations, err := loadMigrations(migrationFS)
	if err != nil {
		return err
	}

	// READ COMMITTED lets a runner that waited for the lock see the catalog
	// committed by the previous runner, even if the database default differs.
	tx, err := db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return fmt.Errorf("begin PostgreSQL migration: %w", err)
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, "SELECT pg_catalog.pg_advisory_xact_lock($1)", migrationLockKey); err != nil {
		return fmt.Errorf("lock PostgreSQL migrations: %w", err)
	}
	catalog, err := currentMigrationCatalog(ctx, tx)
	if err != nil {
		return err
	}
	var exists bool
	if err := tx.QueryRowContext(ctx, "SELECT pg_catalog.to_regclass($1) IS NOT NULL", catalog).Scan(&exists); err != nil {
		return fmt.Errorf("find PostgreSQL migration catalog: %w", err)
	}
	if !exists {
		if _, err := tx.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS `+catalog+` (
			version integer PRIMARY KEY CHECK (version >= 20),
			checksum bytea NOT NULL CHECK (octet_length(checksum) = 32),
			applied_at timestamptz NOT NULL
		)`); err != nil {
			return fmt.Errorf("create PostgreSQL migration catalog: %w", err)
		}
	}
	applied, err := checkedMigrations(ctx, tx, catalog, migrations)
	if err != nil {
		return err
	}
	for _, m := range migrations[applied:] {
		if _, err := tx.ExecContext(ctx, string(m.contents)); err != nil {
			return fmt.Errorf("apply PostgreSQL migration %s: %w", m.name, err)
		}
		if _, err := tx.ExecContext(ctx, "INSERT INTO "+catalog+"(version, checksum, applied_at) VALUES ($1, $2, clock_timestamp())", m.version, m.checksum[:]); err != nil {
			return fmt.Errorf("record PostgreSQL migration %s: %w", m.name, err)
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit PostgreSQL migrations: %w", err)
	}
	return nil
}

// CheckMigrations verifies that the database exactly matches the embedded
// migration catalog. It leaves pending migrations unapplied.
func CheckMigrations(ctx context.Context, db *sql.DB) error {
	if db == nil {
		return fmt.Errorf("check PostgreSQL migrations: database is nil")
	}
	migrations, err := loadMigrations(migrationFiles)
	if err != nil {
		return err
	}
	tx, err := db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return fmt.Errorf("connect to check PostgreSQL migrations: %w", err)
	}
	defer tx.Rollback()
	catalog, err := currentMigrationCatalog(ctx, tx)
	if err != nil {
		return err
	}
	applied, err := checkedMigrations(ctx, tx, catalog, migrations)
	if err != nil {
		return err
	}
	if applied != len(migrations) {
		return fmt.Errorf("PostgreSQL database has pending migrations")
	}
	return nil
}

// PlanMigrations returns embedded migrations not yet applied. It runs inside a
// read-only transaction and validates version order and checksums.
func PlanMigrations(ctx context.Context, db *sql.DB) ([]string, error) {
	if db == nil {
		return nil, fmt.Errorf("plan PostgreSQL migrations: database is nil")
	}
	migrations, err := loadMigrations(migrationFiles)
	if err != nil {
		return nil, err
	}
	tx, err := db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, fmt.Errorf("connect to plan PostgreSQL migrations: %w", err)
	}
	defer tx.Rollback()
	catalog, err := currentMigrationCatalog(ctx, tx)
	if err != nil {
		return nil, err
	}
	var exists bool
	if err := tx.QueryRowContext(ctx, "SELECT pg_catalog.to_regclass($1) IS NOT NULL", catalog).Scan(&exists); err != nil {
		return nil, fmt.Errorf("find PostgreSQL migration catalog: %w", err)
	}
	if !exists {
		pending := make([]string, len(migrations))
		for i, migration := range migrations {
			pending[i] = migration.name
		}
		return pending, nil
	}
	applied, err := checkedMigrations(ctx, tx, catalog, migrations)
	if err != nil {
		return nil, err
	}
	pending := make([]string, 0, len(migrations)-applied)
	for _, migration := range migrations[applied:] {
		pending = append(pending, migration.name)
	}
	return pending, nil
}

func currentMigrationCatalog(ctx context.Context, db interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}) (string, error) {
	var schema sql.NullString
	if err := db.QueryRowContext(ctx, "SELECT pg_catalog.current_schema()").Scan(&schema); err != nil {
		return "", fmt.Errorf("identify PostgreSQL application schema: %w", err)
	}
	if !schema.Valid {
		return "", fmt.Errorf("PostgreSQL search path does not resolve an application schema")
	}
	return pgx.Identifier{schema.String, "schema_migrations"}.Sanitize(), nil
}

func checkedMigrations(ctx context.Context, db interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}, catalog string, migrations []migration) (int, error) {
	rows, err := db.QueryContext(ctx, "SELECT version, checksum FROM "+catalog+" ORDER BY version")
	if err != nil {
		return 0, fmt.Errorf("read PostgreSQL migration catalog: %w", err)
	}
	defer rows.Close()
	applied := 0
	for rows.Next() {
		var version int
		var checksum []byte
		if err := rows.Scan(&version, &checksum); err != nil {
			if ctx.Err() != nil {
				return 0, ctx.Err()
			}
			return 0, fmt.Errorf("invalid PostgreSQL migration catalog")
		}
		if version < 20 || version-20 >= len(migrations) {
			return 0, fmt.Errorf("applied PostgreSQL migration %d is missing from this binary", version)
		}
		m := migrations[version-20]
		if applied >= len(migrations) || m.version != migrations[applied].version {
			return 0, fmt.Errorf("applied PostgreSQL migration %d follows a missing earlier migration", version)
		}
		if !bytes.Equal(checksum, m.checksum[:]) {
			return 0, fmt.Errorf("applied PostgreSQL migration %d checksum mismatch", version)
		}
		applied++
	}
	if err := rows.Err(); err != nil {
		return 0, fmt.Errorf("read PostgreSQL migration catalog: %w", err)
	}
	return applied, nil
}

func loadMigrations(migrationFS fs.FS) ([]migration, error) {
	entries, err := fs.Glob(migrationFS, "migrations/*.sql")
	if err != nil {
		return nil, fmt.Errorf("find PostgreSQL migrations: %w", err)
	}
	if len(entries) == 0 || entries[0] != "migrations/0020_baseline.sql" {
		return nil, fmt.Errorf("missing PostgreSQL schema version 20 baseline")
	}
	migrations := make([]migration, 0, len(entries))
	for _, path := range entries {
		name := strings.TrimPrefix(path, "migrations/")
		prefix, _, found := strings.Cut(name, "_")
		version, err := strconv.Atoi(prefix)
		if !found || err != nil || version != 20+len(migrations) || prefix != fmt.Sprintf("%04d", version) {
			return nil, fmt.Errorf("invalid or out-of-order PostgreSQL migration %q", name)
		}
		data, err := fs.ReadFile(migrationFS, path)
		if err != nil {
			return nil, fmt.Errorf("read PostgreSQL migration %q: %w", name, err)
		}
		migrations = append(migrations, migration{version: version, name: name, contents: data, checksum: sha256.Sum256(data)})
	}
	return migrations, nil
}
