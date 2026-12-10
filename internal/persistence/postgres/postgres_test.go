package postgres

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/stdlib"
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

func TestOpenPinsApplicationSchemaWhenSearchPathDrifts(t *testing.T) {
	ctx := t.Context()
	dsn, err := url.Parse(testdb.PostgresDSN(t))
	if err != nil {
		t.Fatal("invalid fixture DSN")
	}
	admin, err := Open(ctx, testConfig(dsn.String()))
	if err != nil {
		t.Fatal(err)
	}
	defer admin.Close()
	options := dsn.Query()
	applicationSchema := options.Get("search_path")
	preferredSchema := applicationSchema + "_first"
	options.Set("search_path", preferredSchema+","+applicationSchema)
	dsn.RawQuery = options.Encode()

	db, err := Open(ctx, testConfig(dsn.String()))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	original, err := db.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer original.Close()
	var current string
	if err := original.QueryRowContext(ctx, "SELECT pg_catalog.current_schema()").Scan(&current); err != nil || current != applicationSchema {
		t.Fatalf("initial application schema = %q, %v", current, err)
	}

	name := pgx.Identifier{preferredSchema}.Sanitize()
	if _, err := admin.ExecContext(ctx, "CREATE SCHEMA "+name); err != nil {
		t.Fatal(err)
	}
	defer func() {
		if _, err := admin.ExecContext(ctx, "DROP SCHEMA "+name); err != nil {
			t.Error(err)
		}
	}()
	if err := original.QueryRowContext(ctx, "SELECT pg_catalog.current_schema()").Scan(&current); err != nil || current != applicationSchema {
		t.Errorf("leased connection switched to application schema %q, %v", current, err)
	}
	replacement, err := db.Conn(ctx)
	if err == nil {
		defer replacement.Close()
		if err := replacement.QueryRowContext(ctx, "SELECT pg_catalog.current_schema()").Scan(&current); err != nil {
			t.Fatal(err)
		}
		t.Fatalf("pool accepted a new connection to schema %q", current)
	}
	if !strings.Contains(err.Error(), "application schema") {
		t.Fatalf("schema-drift connection returned %v", err)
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

func TestRedactingConnectorDiscardsDriverError(t *testing.T) {
	const private = "private PostgreSQL connection details"
	for _, tc := range []struct {
		name       string
		raw, cause error
	}{
		{"connection failure", errors.New(private), nil},
		{"canceled", fmt.Errorf("%s: %w", private, context.Canceled), context.Canceled},
		{"deadline", fmt.Errorf("%s: %w", private, context.DeadlineExceeded), context.DeadlineExceeded},
	} {
		t.Run(tc.name, func(t *testing.T) {
			connector := redactingConnector{failingConnector{tc.raw}}
			conn, err := connector.Connect(t.Context())
			if conn != nil || err == nil {
				t.Fatal("failed connection did not return a sanitized error")
			}
			if strings.Contains(err.Error(), private) || errors.Is(err, tc.raw) {
				t.Fatal("connector disclosed the original connection error")
			}
			switch tc.cause {
			case nil:
				if errors.Unwrap(err) != nil {
					t.Fatal("connection failure retained a wrapped error")
				}
			default:
				if !errors.Is(err, tc.cause) {
					t.Fatal("connector discarded the context status")
				}
			}
		})
	}
}

type failingConnector struct{ err error }

func (c failingConnector) Connect(context.Context) (driver.Conn, error) { return nil, c.err }
func (failingConnector) Driver() driver.Driver                          { return nil }

func TestPoolRedactsFailedReplacementConnection(t *testing.T) {
	ctx := t.Context()
	cfg, err := parseConfig(testConfig(testdb.PostgresDSN(t)))
	if err != nil {
		t.Fatal(err)
	}
	const private = "private replacement dial details"
	originalDial := cfg.DialFunc
	var reject atomic.Bool
	cfg.DialFunc = func(ctx context.Context, network, address string) (net.Conn, error) {
		if reject.Load() {
			return nil, errors.New(private)
		}
		return originalDial(ctx, network, address)
	}
	db := sql.OpenDB(redactingConnector{stdlib.GetConnector(*cfg)})
	defer db.Close()
	if err := db.PingContext(ctx); err != nil {
		t.Fatal("could not connect to the isolated PostgreSQL schema")
	}

	reject.Store(true)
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
	if strings.Contains(err.Error(), private) {
		t.Fatal("the replacement query exposed the private dial error")
	}
	const want = "connect to PostgreSQL: could not establish a connection"
	if err.Error() != want {
		t.Fatal("the replacement query did not return the stable sanitized error")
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

func TestTLSOptionsRejectSocketsWhenTheyImplyTLS(t *testing.T) {
	serviceFile := filepath.Join(t.TempDir(), "pg_service.conf")
	if err := os.WriteFile(serviceFile, []byte("[nucleus]\nsslrootcert=system\n"), 0600); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, option, value, env string
	}{
		{"direct choice in URL", "sslnegotiation", "direct", ""},
		{"direct choice in environment", "sslnegotiation", "direct", "PGSSLNEGOTIATION"},
		{"system roots in URL", "sslrootcert", "system", ""},
		{"system roots in environment", "sslrootcert", "system", "PGSSLROOTCERT"},
		{"system roots in service file", "service", "nucleus", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("PGSSLNEGOTIATION", "")
			t.Setenv("PGSSLROOTCERT", "")
			t.Setenv("PGSERVICE", "")
			if tc.env != "" {
				t.Setenv(tc.env, tc.value)
			}
			for _, endpoint := range []struct{ name, hosts string }{
				{"primary", "/var/run/postgresql"},
				{"fallback", "127.0.0.1,/var/run/postgresql"},
			} {
				t.Run(endpoint.name, func(t *testing.T) {
					target := url.URL{Scheme: "postgres", Host: "localhost", Path: "/nucleus"}
					params := url.Values{"sslmode": {"prefer"}, "host": {endpoint.hosts}}
					if tc.env == "" {
						params.Set(tc.option, tc.value)
					}
					if tc.option == "service" {
						params.Set("servicefile", serviceFile)
					}
					target.RawQuery = strings.ReplaceAll(params.Encode(), "+", "%20")
					_, err := parseConfig(testConfig(target.String()))
					if err == nil || !strings.Contains(err.Error(), "TCP endpoints") {
						t.Fatalf("expected TLS endpoint validation to reject the socket, got %v", err)
					}
				})
			}
		})
	}
}

func TestOptionalTLSModesPermitSockets(t *testing.T) {
	t.Setenv("PGSSLNEGOTIATION", "")
	t.Setenv("PGSSLROOTCERT", "")
	t.Setenv("PGSERVICE", "")
	for _, mode := range []string{"allow", "prefer", "disable"} {
		t.Run(mode, func(t *testing.T) {
			_, err := parseConfig(testConfig("postgres://user@localhost/nucleus?host=%2Fvar%2Frun%2Fpostgresql&sslmode=" + mode))
			if err != nil {
				t.Fatal(err)
			}
		})
	}
}
