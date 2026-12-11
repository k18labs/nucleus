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
	cfg  config.DatabaseConfig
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
	return &Database{pool: pool, db: dbx.New(pool, dialect), cfg: cfg}, nil
}

func (d *Database) Repositories() *dbx.DB { return d.db }

func (d *Database) Close() error {
	if d == nil {
		return nil
	}
	return errors.Join(d.db.CloseStatements(), d.pool.Close())
}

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

// PlanMigrations inspects the applied catalog without applying changes.
func (d *Database) PlanMigrations(ctx context.Context) ([]string, error) {
	if d == nil || d.pool == nil {
		return nil, errors.New("plan migrations: database is unavailable")
	}
	if d.db.Dialect() == dbx.Postgres {
		return postgres.PlanMigrations(ctx, d.pool)
	}
	return sqlite.PlanMigrations(ctx, d.pool)
}

// WithInstallationLock runs fn while excluding a serving nucleus instance.
// Offline maintenance commands use this before changing installation keys.
func (d *Database) WithInstallationLock(ctx context.Context, fn func() error) (err error) {
	if d == nil || fn == nil {
		return errors.New("installation lock requires a database and callback")
	}
	if d.cfg.Driver == config.DatabaseSQLite {
		lock, err := LockSQLiteDatabase(d.cfg)
		if err != nil {
			return err
		}
		defer func() { err = errors.Join(err, lock.Close()) }()
		return fn()
	}
	lock, err := lockPostgresLocalStorage(ctx, d.pool)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, lock.Close()) }()
	if err := lock.verify(ctx); err != nil {
		return err
	}
	callErr := fn()
	return errors.Join(callErr, lock.verify(ctx))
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

func bindPostgresLocalStorage(ctx context.Context, db *sql.DB, rootID string) error {
	const lookup = "SELECT root_id FROM local_storage_installation WHERE slot = 1"
	var bound string
	err := db.QueryRowContext(ctx, lookup).Scan(&bound)
	if errors.Is(err, sql.ErrNoRows) {
		if _, err := db.ExecContext(ctx, `INSERT INTO local_storage_installation (slot, root_id)
			VALUES (1, $1) ON CONFLICT (slot) DO NOTHING`, rootID); err != nil {
			return fmt.Errorf("bind PostgreSQL local storage root: %w", err)
		}
		err = db.QueryRowContext(ctx, lookup).Scan(&bound)
	}
	if err != nil {
		return fmt.Errorf("read PostgreSQL local storage identity: %w", err)
	}
	if bound != rootID {
		return errors.New("PostgreSQL application schema is bound to a different local storage root")
	}
	return nil
}

const (
	localStorageLockClass     int32 = 0x6e75636c
	postgresLockTimeout             = 5 * time.Second
	postgresLockCheckInterval       = time.Second
)

type postgresLocalLock struct {
	conn      *sql.Conn
	namespace int32
	ctx       context.Context
	cancel    context.CancelCauseFunc
	done      chan struct{}
}

var errPostgresLocalLockLost = errors.New("PostgreSQL local storage lock connection lost")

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
		return nil, errors.New("PostgreSQL application schema is already in use by a nucleus server")
	}
	ownershipCtx, cancelOwnership := context.WithCancelCause(context.Background())
	lock := &postgresLocalLock{conn: conn, namespace: namespace, ctx: ownershipCtx, cancel: cancelOwnership, done: make(chan struct{})}
	go lock.monitor(conn.PingContext)
	return lock, nil
}

func (l *postgresLocalLock) Close() error {
	if l == nil {
		return nil
	}
	l.cancel(nil)
	<-l.done
	ctx, cancel := context.WithTimeout(context.Background(), postgresLockTimeout)
	defer cancel()
	var unlocked bool
	err := l.conn.QueryRowContext(ctx, `SELECT pg_catalog.pg_advisory_unlock($1, $2)`, localStorageLockClass, l.namespace).Scan(&unlocked)
	if err != nil || !unlocked {
		err = errors.New("release PostgreSQL local storage lock")
	}
	return errors.Join(err, l.conn.Close())
}

func (l *postgresLocalLock) verify(ctx context.Context) error {
	if cause := context.Cause(l.ctx); cause != nil {
		return cause
	}
	checkCtx, cancel := context.WithTimeout(ctx, postgresLockTimeout)
	defer cancel()
	var held bool
	err := l.conn.QueryRowContext(checkCtx, `SELECT EXISTS (SELECT 1 FROM pg_catalog.pg_locks
		WHERE locktype='advisory' AND pid=pg_catalog.pg_backend_pid() AND granted
		  AND classid::bigint=$1 AND objid::bigint=$2 AND objsubid=2 AND mode='ExclusiveLock')`,
		int64(localStorageLockClass), int64(uint32(l.namespace))).Scan(&held)
	if cause := context.Cause(ctx); cause != nil {
		return cause
	}
	if err != nil || !held {
		l.cancel(errPostgresLocalLockLost)
		return errPostgresLocalLockLost
	}
	return context.Cause(l.ctx)
}

func (l *postgresLocalLock) monitor(ping func(context.Context) error) {
	defer close(l.done)
	ticker := time.NewTicker(postgresLockCheckInterval)
	defer ticker.Stop()
	for {
		select {
		case <-l.ctx.Done():
			return
		case <-ticker.C:
			if l.ctx.Err() != nil {
				return
			}
			// Close waits for the bounded ping to finish before unlocking.
			// Canceling the ping itself may make pgx discard the session.
			pingCtx, cancel := context.WithTimeout(context.Background(), postgresLockTimeout)
			err := ping(pingCtx)
			cancel()
			if err != nil {
				l.cancel(errPostgresLocalLockLost)
				return
			}
		}
	}
}
