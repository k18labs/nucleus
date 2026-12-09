package sqlite_test

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	nucleussqlite "github.com/k18labs/nucleus/internal/persistence/sqlite"
)

func TestOpenConfiguresFileBackedSQLite(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "private", "nucleus.db")
	db, err := nucleussqlite.Open(ctx, dbPath)
	if err != nil {
		t.Fatalf("Open() error = %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })

	if got := db.Stats().MaxOpenConnections; got != 4 {
		t.Fatalf("MaxOpenConnections = %d, want 4", got)
	}
	connections := make([]*sql.Conn, 0, 4)
	for i := 0; i < 4; i++ {
		conn, err := db.Conn(ctx)
		if err != nil {
			t.Fatalf("Conn(%d) error = %v", i, err)
		}
		connections = append(connections, conn)
		assertPragmaInt(t, ctx, conn, "foreign_keys", 1)
		assertPragmaInt(t, ctx, conn, "busy_timeout", 5000)
	}
	for _, conn := range connections {
		if err := conn.Close(); err != nil {
			t.Fatalf("close connection: %v", err)
		}
	}
	assertPragmaText(t, ctx, db, "journal_mode", "wal")

	if runtime.GOOS != "windows" {
		if info, err := os.Stat(filepath.Dir(dbPath)); err != nil {
			t.Fatalf("Stat(parent) error = %v", err)
		} else if info.Mode().Perm()&0o077 != 0 {
			t.Fatalf("parent permissions = %04o, want no group/other bits", info.Mode().Perm())
		}
		if info, err := os.Stat(dbPath); err != nil {
			t.Fatalf("Stat(database) error = %v", err)
		} else if info.Mode().Perm()&0o077 != 0 {
			t.Fatalf("database permissions = %04o, want no group/other bits", info.Mode().Perm())
		}
	}
}

func TestOpenRejectsMemoryAndURIPaths(t *testing.T) {
	t.Parallel()
	for _, path := range []string{":memory:", "file:nucleus.db", "nucleus.db?mode=memory", "https://example.test/db"} {
		path := path
		t.Run(path, func(t *testing.T) {
			t.Parallel()
			if db, err := nucleussqlite.Open(context.Background(), path); err == nil {
				_ = db.Close()
				t.Fatalf("Open(%q) succeeded, want error", path)
			}
		})
	}
}

func TestMigrateAppliesCoreSchemaAndIsIdempotent(t *testing.T) {
	t.Parallel()
	db := openDatabase(t)
	ctx := context.Background()
	if err := nucleussqlite.Migrate(ctx, db); err != nil {
		t.Fatalf("Migrate(first) error = %v", err)
	}
	if err := nucleussqlite.Migrate(ctx, db); err != nil {
		t.Fatalf("Migrate(second) error = %v", err)
	}

	var count int
	if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM schema_migrations`).Scan(&count); err != nil {
		t.Fatalf("count migrations: %v", err)
	}
	if count != 1 {
		t.Fatalf("migration count = %d, want 1", count)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO projects (id, slug, name, status, created_at) VALUES (?, ?, ?, ?, ?)`, "id", "core", "Core", "active", "2026-12-08T00:00:00Z"); err != nil {
		t.Fatalf("core projects schema unavailable: %v", err)
	}
	hash := sha256.Sum256([]byte("single-use-secret"))
	if _, err := db.ExecContext(ctx, `INSERT INTO bootstrap_tokens (token_hash, created_at, expires_at, consumed_at) VALUES (?, ?, ?, NULL)`, hash[:], "2026-12-08T00:00:00Z", "2026-12-08T00:10:00Z"); err != nil {
		t.Fatalf("bootstrap token schema unavailable: %v", err)
	}
	rows, err := db.QueryContext(ctx, `PRAGMA table_info(bootstrap_tokens)`)
	if err != nil {
		t.Fatalf("inspect bootstrap token schema: %v", err)
	}
	defer rows.Close()
	columns := map[string]bool{}
	for rows.Next() {
		var cid, notNull, primaryKey int
		var name, columnType string
		var defaultValue any
		if err := rows.Scan(&cid, &name, &columnType, &notNull, &defaultValue, &primaryKey); err != nil {
			t.Fatalf("scan bootstrap token column: %v", err)
		}
		columns[name] = true
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("inspect bootstrap token schema rows: %v", err)
	}
	for _, name := range []string{"token_hash", "created_at", "expires_at", "consumed_at"} {
		if !columns[name] {
			t.Errorf("bootstrap_tokens missing %q", name)
		}
	}
	if len(columns) != 4 {
		t.Errorf("bootstrap_tokens columns = %v, want only hash and lifecycle timestamps", columns)
	}
	for _, forbidden := range []string{"token", "plaintext_token", "password"} {
		if columns[forbidden] {
			t.Errorf("bootstrap_tokens must not contain %q", forbidden)
		}
	}
}

func TestMigrateFailsClosedOnChecksumMismatchOrUnknownAppliedVersion(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name    string
		version int
		sum     []byte
	}{
		{name: "checksum mismatch", version: 1, sum: make([]byte, sha256.Size)},
		{name: "unknown applied version", version: 999, sum: make([]byte, sha256.Size)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db := openDatabase(t)
			ctx := context.Background()
			if _, err := db.ExecContext(ctx, `CREATE TABLE schema_migrations (version INTEGER PRIMARY KEY, checksum BLOB NOT NULL, applied_at TEXT NOT NULL)`); err != nil {
				t.Fatalf("create migration table: %v", err)
			}
			if _, err := db.ExecContext(ctx, `INSERT INTO schema_migrations(version, checksum, applied_at) VALUES (?, ?, ?)`, tc.version, tc.sum, "2026-12-08T00:00:00Z"); err != nil {
				t.Fatalf("seed migration: %v", err)
			}
			if err := nucleussqlite.Migrate(ctx, db); err == nil {
				t.Fatal("Migrate() succeeded, want fail-closed error")
			}
		})
	}
}

func openDatabase(t *testing.T) *sql.DB {
	t.Helper()
	db, err := nucleussqlite.Open(context.Background(), filepath.Join(t.TempDir(), "nucleus.db"))
	if err != nil {
		t.Fatalf("Open() error = %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return db
}

type pragmaQuerier interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

func assertPragmaInt(t *testing.T, ctx context.Context, q pragmaQuerier, name string, want int) {
	t.Helper()
	var got int
	if err := q.QueryRowContext(ctx, "PRAGMA "+name).Scan(&got); err != nil {
		t.Fatalf("PRAGMA %s: %v", name, err)
	}
	if got != want {
		t.Fatalf("PRAGMA %s = %d, want %d", name, got, want)
	}
}

func assertPragmaText(t *testing.T, ctx context.Context, q pragmaQuerier, name, want string) {
	t.Helper()
	var got string
	if err := q.QueryRowContext(ctx, "PRAGMA "+name).Scan(&got); err != nil {
		t.Fatalf("PRAGMA %s: %v", name, err)
	}
	if got != want {
		t.Fatalf("PRAGMA %s = %q, want %q", name, got, want)
	}
}
