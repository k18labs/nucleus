// Package engines runs repository integration tests against both database engines.
package engines

import (
	"database/sql"
	"path/filepath"
	"testing"
	"time"

	"github.com/k18labs/nucleus/internal/persistence/dbx"
	"github.com/k18labs/nucleus/internal/persistence/postgres"
	"github.com/k18labs/nucleus/internal/persistence/sqlite"
	"github.com/k18labs/nucleus/internal/persistence/testdb"
)

// Run applies the current schema to a fresh database for each engine. An
// unconfigured PostgreSQL service reports a skip through testdb.PostgresDSN.
func Run(t *testing.T, test func(*testing.T, *sql.DB, dbx.Dialect)) {
	t.Helper()
	t.Run("sqlite", func(t *testing.T) {
		db, err := sqlite.Open(t.Context(), filepath.Join(t.TempDir(), "nucleus.db"))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = db.Close() })
		if err := sqlite.Migrate(t.Context(), db); err != nil {
			t.Fatal(err)
		}
		test(t, db, dbx.SQLite)
	})
	t.Run("postgres", func(t *testing.T) {
		dsn := testdb.PostgresDSN(t)
		db, err := postgres.Open(t.Context(), postgres.Config{
			DSN: dsn, MaxOpenConns: 8, MaxIdleConns: 4, ConnMaxLifetime: time.Minute,
		})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = db.Close() })
		if err := postgres.Migrate(t.Context(), db); err != nil {
			t.Fatal(err)
		}
		test(t, db, dbx.Postgres)
	})
}
