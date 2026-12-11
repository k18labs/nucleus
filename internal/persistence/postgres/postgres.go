// Package postgres opens PostgreSQL databases and manages their schema.
package postgres

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/stdlib"
)

const connectTimeout = 5 * time.Second

var errApplicationSchemaChanged = errors.New("connect to PostgreSQL: application schema changed")

// Config sets the connection URL and the bounds for one process's pool.
type Config struct {
	DSN             string
	MaxOpenConns    int
	MaxIdleConns    int
	ConnMaxLifetime time.Duration
}

// Validate checks the pool, URL, and TLS settings without connecting.
func (cfg Config) Validate() error {
	_, err := parseConfig(cfg)
	return err
}

// Open connects to PostgreSQL and verifies the connection before returning
// a pool. The caller owns the pool and must close it.
func Open(ctx context.Context, cfg Config) (*sql.DB, error) {
	connConfig, err := parseConfig(cfg)
	if err != nil {
		return nil, err
	}
	var schema applicationSchema
	db := sql.OpenDB(redactingConnector{stdlib.GetConnector(*connConfig, stdlib.OptionAfterConnect(schema.bind))})
	db.SetMaxOpenConns(cfg.MaxOpenConns)
	db.SetMaxIdleConns(cfg.MaxIdleConns)
	db.SetConnMaxLifetime(cfg.ConnMaxLifetime)

	pingCtx, cancel := context.WithTimeout(ctx, connectTimeout)
	defer cancel()
	if err := db.PingContext(pingCtx); err != nil {
		_ = db.Close()
		return nil, safeConnectError(err)
	}
	return db, nil
}

type schemaIdentity struct {
	name string
	oid  uint32
}

type applicationSchema struct {
	mu       sync.Mutex
	selected schemaIdentity
}

func (a *applicationSchema) bind(ctx context.Context, conn *pgx.Conn) error {
	if conn.PgConn().ParameterStatus("standard_conforming_strings") != "on" {
		return errors.New("PostgreSQL requires standard_conforming_strings=on")
	}
	setupCtx, cancel := context.WithTimeout(ctx, connectTimeout)
	defer cancel()
	var actual schemaIdentity
	if err := conn.QueryRow(setupCtx, `SELECT nspname, oid FROM pg_catalog.pg_namespace
		WHERE nspname = pg_catalog.current_schema()`).Scan(&actual.name, &actual.oid); err != nil {
		return err
	}
	a.mu.Lock()
	if a.selected == (schemaIdentity{}) {
		a.selected = actual
	}
	selected := a.selected
	a.mu.Unlock()
	if selected != actual {
		return errApplicationSchemaChanged
	}
	// Keep later changes in the original search path from moving even an
	// already-leased connection away from the application's namespace.
	_, err := conn.Exec(setupCtx, "SELECT pg_catalog.set_config('search_path', pg_catalog.quote_ident($1), false)", selected.name)
	return err
}

// database/sql calls Connect again when it grows or replaces pool connections.
type redactingConnector struct {
	driver.Connector
}

func (c redactingConnector) Connect(ctx context.Context) (driver.Conn, error) {
	conn, err := c.Connector.Connect(ctx)
	if err != nil {
		return nil, safeConnectError(err)
	}
	return conn, nil
}

func safeConnectError(err error) error {
	// pgx connection errors may expose credentials even through errors.As.
	// Retain only safe diagnostics and never wrap the driver error.
	switch {
	case errors.Is(err, errApplicationSchemaChanged):
		return errApplicationSchemaChanged
	case errors.Is(err, context.Canceled):
		return fmt.Errorf("connect to PostgreSQL: %w", context.Canceled)
	case errors.Is(err, context.DeadlineExceeded):
		return fmt.Errorf("connect to PostgreSQL: %w", context.DeadlineExceeded)
	default:
		return errors.New("connect to PostgreSQL: could not establish a connection")
	}
}

// RedactServerError removes PostgreSQL server messages at output boundaries.
// Leave other errors intact, including safe diagnostics from the adapter.
func RedactServerError(err error) error {
	var serverErr *pgconn.PgError
	if errors.As(err, &serverErr) {
		return errors.New("PostgreSQL operation failed")
	}
	return err
}

func parseConfig(cfg Config) (*pgx.ConnConfig, error) {
	if cfg.MaxOpenConns < 1 || cfg.MaxOpenConns > 128 {
		return nil, errors.New("PostgreSQL maximum open connections must be between 1 and 128")
	}
	if cfg.MaxIdleConns < 0 || cfg.MaxIdleConns > cfg.MaxOpenConns {
		return nil, errors.New("PostgreSQL maximum idle connections must be between zero and the maximum open connections")
	}
	if cfg.ConnMaxLifetime < time.Second || cfg.ConnMaxLifetime > 24*time.Hour {
		return nil, errors.New("PostgreSQL connection lifetime must be between 1 second and 24 hours")
	}

	target, err := url.Parse(cfg.DSN)
	if err != nil || strings.TrimSpace(cfg.DSN) != cfg.DSN ||
		(target.Scheme != "postgres" && target.Scheme != "postgresql") ||
		target.Host == "" || target.Path == "" || target.Path == "/" || target.Fragment != "" {
		return nil, errors.New("PostgreSQL requires a valid URL naming a host and database")
	}
	// libpq-style URLs treat a raw plus as literal and require %20 for a space.
	query, err := url.ParseQuery(strings.ReplaceAll(target.RawQuery, "+", "%2B"))
	if err != nil {
		return nil, errors.New("PostgreSQL URL contains invalid options")
	}
	if modes, ok := query["sslmode"]; ok {
		if len(modes) != 1 || !supportedTLSMode(modes[0]) {
			return nil, errors.New("PostgreSQL URL specifies an invalid sslmode")
		}
	} else {
		query.Set("sslmode", "verify-full")
	}
	target.RawQuery = strings.ReplaceAll(query.Encode(), "+", "%20")

	parsed, err := pgx.ParseConfig(target.String())
	if err != nil {
		return nil, errors.New("could not parse PostgreSQL connection configuration")
	}
	if err := validateTLSEndpoints(parsed, *target); err != nil {
		return nil, err
	}
	parsed.RuntimeParams["standard_conforming_strings"] = "on"
	if parsed.ConnectTimeout <= 0 || parsed.ConnectTimeout > connectTimeout {
		parsed.ConnectTimeout = connectTimeout
	}
	return parsed, nil
}

func validateTLSEndpoints(cfg *pgx.ConnConfig, target url.URL) error {
	if network, _ := pgconn.NetworkAddress(cfg.Host, cfg.Port); network == "unix" {
		return validateSocketTLS(target)
	}
	for _, fallback := range cfg.Fallbacks {
		if network, _ := pgconn.NetworkAddress(fallback.Host, fallback.Port); network == "unix" {
			return validateSocketTLS(target)
		}
	}
	return nil
}

func validateSocketTLS(target url.URL) error {
	// pgx omits TLS setup on Unix sockets. Parse the same options with a
	// TCP host to see whether pgx would permit a plaintext connection.
	// This also accounts for TLS options from the environment and service
	// files without duplicating pgx's option precedence or TLS rules.
	query := target.Query()
	query.Set("host", "localhost")
	query.Set("port", "5432")
	target.RawQuery = strings.ReplaceAll(query.Encode(), "+", "%20")
	tcp, err := pgx.ParseConfig(target.String())
	if err != nil {
		return errors.New("could not validate PostgreSQL TLS configuration")
	}
	if tcp.TLSConfig == nil {
		return nil
	}
	for _, fallback := range tcp.Fallbacks {
		if fallback.TLSConfig == nil {
			return nil
		}
	}
	return errors.New("PostgreSQL TLS mode requires TCP endpoints with TLS")
}

func supportedTLSMode(mode string) bool {
	switch mode {
	case "disable", "allow", "prefer", "require", "verify-ca", "verify-full":
		return true
	default:
		return false
	}
}
