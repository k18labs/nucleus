package postgres

import (
	"context"
	"database/sql"
	"errors"
	"net"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/k18labs/nucleus/internal/persistence/testdb"
)

func testConfig(dsn string) Config {
	return Config{DSN: dsn, MaxOpenConns: 4, MaxIdleConns: 2, ConnMaxLifetime: time.Minute}
}

func TestConnectionPoolBounds(t *testing.T) {
	const dsn = "postgres://user@localhost/nucleus?sslmode=disable"
	for _, tt := range []struct {
		name       string
		open, idle int
		lifetime   time.Duration
		valid      bool
	}{
		{"lower bounds", 1, 0, time.Second, true},
		{"upper bounds", 128, 128, 24 * time.Hour, true},
		{"minimum open", 0, 0, time.Minute, false},
		{"maximum open", 129, 1, time.Minute, false},
		{"minimum idle", 1, -1, time.Minute, false},
		{"maximum idle", 4, 5, time.Minute, false},
		{"minimum lifetime", 4, 2, time.Second - 1, false},
		{"maximum lifetime", 4, 2, 24*time.Hour + 1, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			_, err := parseConfig(Config{DSN: dsn, MaxOpenConns: tt.open, MaxIdleConns: tt.idle, ConnMaxLifetime: tt.lifetime})
			if (err == nil) != tt.valid {
				t.Fatalf("valid = %v, error = %v", tt.valid, err)
			}
		})
	}
}

func TestConnectionTLSDefaultsToCertificateAndHostnameVerification(t *testing.T) {
	t.Setenv("PGSSLMODE", "disable")
	cfg, err := parseConfig(testConfig("postgres://user@db.example.invalid/nucleus"))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.TLSConfig == nil || cfg.TLSConfig.InsecureSkipVerify || cfg.TLSConfig.ServerName != "db.example.invalid" {
		t.Fatal("TLS must verify both the server certificate and hostname")
	}
	for _, fallback := range cfg.Fallbacks {
		if fallback.TLSConfig == nil || fallback.TLSConfig.InsecureSkipVerify {
			t.Fatal("fallback weakened TLS verification")
		}
	}
}

func TestOpenUsesConfiguredPoolAndStandardStrings(t *testing.T) {
	dsn := testdb.PostgresDSN(t)
	db, err := Open(t.Context(), testConfig(dsn))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	if got := db.Stats().MaxOpenConnections; got != 4 {
		t.Fatalf("max open connections = %d; want 4", got)
	}
	conn, err := db.Conn(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	checkout, err := db.Conn(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer checkout.Close()
	third, err := db.Conn(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer third.Close()
	for _, leased := range []*sql.Conn{conn, checkout, third} {
		if err := leased.Close(); err != nil {
			t.Fatal(err)
		}
	}
	if got := db.Stats().Idle; got != 2 {
		t.Fatalf("idle connections = %d; want 2", got)
	}

	var standardStrings string
	if err := db.QueryRowContext(t.Context(), "SHOW standard_conforming_strings").Scan(&standardStrings); err != nil || standardStrings != "on" {
		t.Fatalf("standard_conforming_strings = %q, %v; want on", standardStrings, err)
	}
}

func TestOpenControlsStandardConformingStrings(t *testing.T) {
	dsn, err := url.Parse(testdb.PostgresDSN(t))
	if err != nil {
		t.Fatal("invalid fixture DSN")
	}
	query := dsn.Query()
	query.Set("standard_conforming_strings", "off")
	dsn.RawQuery = query.Encode()
	db, err := Open(t.Context(), testConfig(dsn.String()))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var actual string
	if err := db.QueryRowContext(t.Context(), "SHOW standard_conforming_strings").Scan(&actual); err != nil || actual != "on" {
		t.Fatalf("standard_conforming_strings = %q, %v; want on", actual, err)
	}
}

func TestOpenPreservesLiteralPlusAndEscapedSpaceInURL(t *testing.T) {
	dsn := testdb.PostgresDSN(t) + "&application_name=nucleus+adapter%20test"
	db, err := Open(t.Context(), testConfig(dsn))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var name string
	if err := db.QueryRowContext(t.Context(), "SHOW application_name").Scan(&name); err != nil || name != "nucleus+adapter test" {
		t.Fatalf("application_name = %q, %v", name, err)
	}
}

func TestOpenExpiresConnectionsAtConfiguredLifetime(t *testing.T) {
	cfg := testConfig(testdb.PostgresDSN(t))
	cfg.ConnMaxLifetime = time.Second
	db, err := Open(t.Context(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	var first, second int
	if err := db.QueryRowContext(t.Context(), "SELECT pg_backend_pid()").Scan(&first); err != nil {
		t.Fatal(err)
	}
	// A later checkout must replace the expired connection.
	time.Sleep(cfg.ConnMaxLifetime)
	if err := db.QueryRowContext(t.Context(), "SELECT pg_backend_pid()").Scan(&second); err != nil {
		t.Fatal(err)
	}
	if first == second || db.Stats().MaxLifetimeClosed == 0 {
		t.Fatal("connection pool retained the expired connection")
	}
}

func TestOpenDoesNotDowngradeTLSForPlaintextServer(t *testing.T) {
	dsn, err := url.Parse(testdb.PostgresDSN(t))
	if err != nil {
		t.Fatal("invalid fixture DSN")
	}
	query := dsn.Query()
	query.Del("sslmode")
	dsn.RawQuery = query.Encode()
	if db, err := Open(t.Context(), testConfig(dsn.String())); err == nil {
		db.Close()
		t.Fatal("Open unexpectedly downgraded TLS")
	}
}

func TestOpenRedactsURLOnFailure(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	address := listener.Addr().String()
	if err := listener.Close(); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ name, dsn string }{
		{"connection refused", "postgres://private-user:private-password@" + address + "/private-database?sslmode=disable"},
		{"connection configuration", "postgres://private-user:private-password@localhost/private-database?sslmode=private-mode"},
		{"malformed URL", "postgres://private-user:private-password@invalid%escape/private-database"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
			defer cancel()
			db, err := Open(ctx, testConfig(tc.dsn))
			if db != nil {
				db.Close()
				t.Fatal("Open returned a pool for an invalid configuration or unreachable endpoint")
			}
			if err == nil {
				t.Fatal("Open succeeded unexpectedly")
			}
			for _, secret := range []string{"private-user", "private-password", "private-database", "private-mode", "postgres://"} {
				if strings.Contains(err.Error(), secret) {
					t.Fatal("Open disclosed connection details")
				}
			}
		})
	}
}

func TestOpenRedactsFailedReplacementConnection(t *testing.T) {
	admin := testdb.OpenPostgres(t)
	ctx := t.Context()
	user := "nucleus_test_" + strings.ReplaceAll(uuid.NewString(), "-", "")
	password := "test-password-" + user
	role := pgx.Identifier{user}.Sanitize()
	// The generated password contains only ASCII letters, digits, and hyphens/underscores.
	if _, err := admin.ExecContext(ctx, "CREATE ROLE "+role+" LOGIN PASSWORD '"+password+"'"); err != nil {
		t.Fatal("could not create temporary connection test role")
	}
	t.Cleanup(func() {
		cleanup, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if _, err := admin.ExecContext(cleanup, "DROP ROLE "+role); err != nil {
			t.Error("could not drop temporary connection test role")
		}
	})

	dsn, err := url.Parse(testdb.PostgresDSN(t))
	if err != nil {
		t.Fatal("invalid fixture DSN")
	}
	dsn.User = url.UserPassword(user, password)
	db, err := Open(ctx, testConfig(dsn.String()))
	if err != nil {
		t.Fatal("could not open a pool for the temporary test role")
	}
	defer db.Close()
	if _, err := admin.ExecContext(ctx, "ALTER ROLE "+role+" NOLOGIN"); err != nil {
		t.Fatal("could not disable the temporary connection test role")
	}
	// Close the successful idle connection so the next query must authenticate again.
	db.SetMaxIdleConns(0)
	var value int
	err = db.QueryRowContext(ctx, "SELECT 1").Scan(&value)
	if err == nil {
		t.Fatal("a replacement connection unexpectedly succeeded")
	}
	var raw *pgconn.ConnectError
	if errors.As(err, &raw) {
		t.Fatal("the replacement query exposed a raw connection error")
	}
	for _, setting := range []string{user, password, strings.TrimPrefix(dsn.Path, "/"), dsn.String()} {
		if strings.Contains(err.Error(), setting) {
			t.Fatal("the replacement query exposed connection details")
		}
	}
}

func TestTLSRequiringModesRejectUnixSocketEndpoints(t *testing.T) {
	base, err := url.Parse(testdb.PostgresDSN(t))
	if err != nil {
		t.Fatal("invalid fixture DSN")
	}
	for _, mode := range []string{"default", "require", "verify-ca", "verify-full"} {
		for _, tc := range []struct{ name, host string }{
			{"primary", "/var/run/postgresql"},
			{"fallback", "127.0.0.1,/var/run/postgresql"},
		} {
			t.Run(mode+"/"+tc.name, func(t *testing.T) {
				query := base.Query()
				query.Set("host", tc.host)
				if mode == "default" {
					query.Del("sslmode")
				} else {
					query.Set("sslmode", mode)
				}
				target := *base
				target.RawQuery = query.Encode()
				_, err := parseConfig(testConfig(target.String()))
				if err == nil || !strings.Contains(err.Error(), "TCP endpoints") {
					t.Fatalf("expected TLS endpoint validation to reject the socket, got %v", err)
				}
			})
		}
	}
}
