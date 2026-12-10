package core

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/k18labs/nucleus/internal/config"
	"github.com/k18labs/nucleus/internal/persistence/dbx"
	"github.com/k18labs/nucleus/internal/persistence/postgres"
	"github.com/k18labs/nucleus/internal/persistence/sqlite"
)

// Database owns one connection pool and its repository wrapper.
type Database struct {
	pool *sql.DB
	db   *dbx.DB
}

// OpenDatabase opens the configured backend without applying migrations.
// SQLite diagnostics use a read-only file handle. PostgreSQL diagnostics
// use the normal pool and issue only inspection queries.
func OpenDatabase(ctx context.Context, cfg config.DatabaseConfig, readOnly bool) (*Database, error) {
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	var pool *sql.DB
	var err error
	dialect := dbx.SQLite
	if cfg.Driver == config.DatabasePostgres {
		dialect = dbx.Postgres
		pool, err = postgres.Open(ctx, cfg.PostgresConfig())
	} else if readOnly {
		pool, err = sqlite.OpenReadOnly(ctx, cfg.Path)
	} else {
		pool, err = sqlite.Open(ctx, cfg.Path)
	}
	if err != nil {
		return nil, err
	}
	return &Database{pool: pool, db: dbx.New(pool, dialect)}, nil
}

func (d *Database) Repositories() *dbx.DB { return d.db }

func (d *Database) Close() error { return d.pool.Close() }

func (d *Database) Migrate(ctx context.Context) error {
	if d.db.Dialect() == dbx.Postgres {
		return postgres.Migrate(ctx, d.pool)
	}
	return sqlite.Migrate(ctx, d.pool)
}

func (d *Database) CheckMigrations(ctx context.Context) error {
	if d.db.Dialect() == dbx.Postgres {
		return postgres.CheckMigrations(ctx, d.pool)
	}
	return sqlite.CheckMigrations(ctx, d.pool)
}

// LockSQLiteDatabase preserves the cross-process lock for writable SQLite
// commands. PostgreSQL operations use their server-side coordination.
func LockSQLiteDatabase(cfg config.DatabaseConfig) (*DatabaseLock, error) {
	if cfg.Driver != config.DatabaseSQLite {
		return nil, nil
	}
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	return AcquireDatabaseLock(cfg.Path)
}

const (
	localStorageLockClass     int32 = 0x6e75636c
	postgresLockTimeout             = 5 * time.Second
	postgresLockCheckInterval       = time.Second
)

type postgresLocalLock struct {
	conn      *sql.Conn
	namespace int32
}

func lockPostgresLocalStorage(ctx context.Context, pool *sql.DB) (*postgresLocalLock, error) {
	ctx, cancel := context.WithTimeout(ctx, postgresLockTimeout)
	defer cancel()
	conn, err := pool.Conn(ctx)
	if err != nil {
		return nil, fmt.Errorf("open PostgreSQL local storage lock connection: %w", err)
	}
	var schemaOID uint32
	if err := conn.QueryRowContext(ctx, `SELECT oid FROM pg_catalog.pg_namespace WHERE nspname=pg_catalog.current_schema()`).Scan(&schemaOID); err != nil {
		_ = conn.Close()
		return nil, errors.New("select PostgreSQL application schema for the local storage lock")
	}
	// The pair of integer keys belongs to a separate advisory-lock space
	// from the migrator's bigint key. Keep every bit of the schema OID.
	namespace := int32(schemaOID)
	var locked bool
	if err := conn.QueryRowContext(ctx, `SELECT pg_catalog.pg_try_advisory_lock($1, $2)`, localStorageLockClass, namespace).Scan(&locked); err != nil {
		_ = conn.Close()
		return nil, errors.New("acquire PostgreSQL local storage lock")
	}
	if !locked {
		_ = conn.Close()
		return nil, errors.New("PostgreSQL application schema is already in use by a nucleus server with local storage")
	}
	return &postgresLocalLock{conn: conn, namespace: namespace}, nil
}

func (l *postgresLocalLock) Close() error {
	if l == nil {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), postgresLockTimeout)
	defer cancel()
	var unlocked bool
	err := l.conn.QueryRowContext(ctx, `SELECT pg_catalog.pg_advisory_unlock($1, $2)`, localStorageLockClass, l.namespace).Scan(&unlocked)
	if err != nil || !unlocked {
		err = errors.New("release PostgreSQL local storage lock")
	}
	return errors.Join(err, l.conn.Close())
}

func (l *postgresLocalLock) watch(ctx context.Context) error {
	ticker := time.NewTicker(postgresLockCheckInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
			pingCtx, cancel := context.WithTimeout(ctx, postgresLockTimeout)
			err := l.conn.PingContext(pingCtx)
			cancel()
			if err != nil && ctx.Err() == nil {
				return errors.New("PostgreSQL local storage lock connection lost")
			}
		}
	}
}
