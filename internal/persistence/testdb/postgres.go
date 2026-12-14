package testdb

import (
	"context"
	"database/sql"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/stdlib"
)

// PostgresDSN provisions one empty schema on the explicitly configured test
// server. All pools opened with the returned URL share that schema.
func PostgresDSN(t testing.TB) string {
	t.Helper()
	dsn := os.Getenv("POSTGRES_TEST_DSN")
	if dsn == "" {
		if os.Getenv("POSTGRES_TEST_REQUIRED") == "1" {
			t.Fatal("POSTGRES_TEST_DSN is required when POSTGRES_TEST_REQUIRED=1")
		}
		t.Skip("POSTGRES_TEST_DSN is unset; start the PostgreSQL integration service to run this test")
	}
	target, err := url.Parse(dsn)
	if err != nil || (target.Scheme != "postgres" && target.Scheme != "postgresql") {
		t.Fatal("POSTGRES_TEST_DSN must be a PostgreSQL URL")
	}

	admin := openPostgresPool(t, dsn)
	name := "nucleus_test_" + strings.ReplaceAll(uuid.NewString(), "-", "")
	schema := pgx.Identifier{name}.Sanitize()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	if expected := os.Getenv("POSTGRES_TEST_VERSION_NUM"); expected != "" {
		var actual string
		if err := admin.QueryRowContext(ctx, "SHOW server_version_num").Scan(&actual); err != nil {
			t.Fatal("could not verify the PostgreSQL test server version")
		}
		if actual != expected {
			t.Fatalf("PostgreSQL test server version %s, want %s", actual, expected)
		}
	}
	if _, err := admin.ExecContext(ctx, "CREATE SCHEMA "+schema); err != nil {
		t.Fatalf("create isolated PostgreSQL test schema: %v", err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if _, err := admin.ExecContext(ctx, "DROP SCHEMA "+schema+" CASCADE"); err != nil {
			t.Errorf("drop isolated PostgreSQL test schema: %v", err)
		}
	})

	if target.RawQuery != "" && !strings.HasSuffix(target.RawQuery, "&") {
		target.RawQuery += "&"
	}
	target.RawQuery += "search_path=" + name
	return target.String()
}

// OpenPostgres opens an empty, isolated PostgreSQL test schema. Callers apply
// migrations explicitly when the test needs a current schema.
func OpenPostgres(t testing.TB) *sql.DB {
	t.Helper()
	return openPostgresPool(t, PostgresDSN(t))
}

func openPostgresPool(t testing.TB, dsn string) *sql.DB {
	t.Helper()
	cfg, err := pgx.ParseConfig(dsn)
	if err != nil {
		t.Fatal("could not parse the PostgreSQL test configuration")
	}
	db := stdlib.OpenDB(*cfg)
	t.Cleanup(func() { _ = db.Close() })
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	if err := db.PingContext(ctx); err != nil {
		t.Fatal("could not connect to the PostgreSQL test service")
	}
	return db
}
