package dbx

import (
	"context"
	"database/sql"
	"errors"
	"sync"
	"sync/atomic"
	"time"
)

const maxCachedStatements = 128

// Dialect selects the placeholder syntax for shared SQL.
type Dialect uint8

const (
	SQLite Dialect = iota
	Postgres
)

// DB executes shared repository SQL against a database pool.
type DB struct {
	queryMethods
	pool                *sql.DB
	cache               *statementCache
	transactionObserver atomic.Pointer[transactionObserver]
}

type transactionObserver struct {
	observe func(time.Duration, bool)
}

// New wraps a database pool without changing its lifetime or settings.
func New(pool *sql.DB, dialect Dialect) *DB {
	if pool == nil {
		return nil
	}
	cache := &statementCache{pool: pool, stmts: make(map[string]*sql.Stmt)}
	return &DB{queryMethods: queryMethods{source: pool, dialect: dialect, cache: cache}, pool: pool, cache: cache}
}

// Dialect reports the database engine used by shared SQL.
func (db *DB) Dialect() Dialect { return db.dialect }

// CloseStatements closes the bounded set of shared prepared statements.
// Database owners call this before closing the underlying pool.
func (db *DB) CloseStatements() error {
	if db == nil || db.cache == nil {
		return nil
	}
	return db.cache.close()
}

// SetTransactionObserver installs an optional callback for completed shared
// transactions. Call it during startup before repositories begin serving work.
func (db *DB) SetTransactionObserver(observer func(time.Duration, bool)) {
	if db != nil {
		if observer == nil {
			db.transactionObserver.Store(nil)
		} else {
			db.transactionObserver.Store(&transactionObserver{observe: observer})
		}
	}
}

func (db *DB) BeginTx(ctx context.Context, opts *sql.TxOptions) (*Tx, error) {
	tx, err := db.pool.BeginTx(ctx, opts)
	if err != nil {
		return nil, err
	}
	return &Tx{queryMethods: queryMethods{source: tx, dialect: db.dialect}, tx: tx, observer: db.transactionObserver.Load(), started: time.Now()}, nil
}

// BeginWriteTx obtains fresh PostgreSQL snapshots after waits for writer locks.
func (db *DB) BeginWriteTx(ctx context.Context) (*Tx, error) {
	if db.Dialect() == Postgres {
		return db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	}
	return db.BeginTx(ctx, nil)
}

// BeginReadTx uses one snapshot across reads on either engine.
func (db *DB) BeginReadTx(ctx context.Context) (*Tx, error) {
	opts := &sql.TxOptions{ReadOnly: true}
	if db.Dialect() == Postgres {
		opts.Isolation = sql.LevelRepeatableRead
	}
	return db.BeginTx(ctx, opts)
}

// Native executes SQL already written in the database's own dialect.
func (db *DB) Native() *NativeDB {
	return &NativeDB{queryMethods: queryMethods{source: db.pool, native: true, cache: db.cache}, pool: db.pool}
}

// Tx executes shared repository SQL within an existing transaction.
type Tx struct {
	queryMethods
	tx       *sql.Tx
	observer *transactionObserver
	started  time.Time
	finished bool
}

// Dialect reports the database engine used by the transaction.
func (tx *Tx) Dialect() Dialect { return tx.dialect }

func (tx *Tx) Commit() error {
	err := tx.tx.Commit()
	tx.observe(err == nil)
	return err
}

func (tx *Tx) Rollback() error {
	err := tx.tx.Rollback()
	// Rollbacks are included in duration statistics too: they still consume
	// transaction and connection capacity even when not committed. A rollback
	// after a failed commit must not double-count the same transaction.
	if tx != nil && tx.finished {
		return err
	}
	tx.observe(false)
	return err
}

func (tx *Tx) observe(committed bool) {
	if tx == nil || tx.finished {
		return
	}
	tx.finished = true
	if tx.observer != nil && tx.observer.observe != nil {
		defer func() { _ = recover() }()
		tx.observer.observe(time.Since(tx.started), committed)
	}
}

// Native uses native SQL within the same transaction.
func (tx *Tx) Native() *NativeTx {
	return &NativeTx{queryMethods: queryMethods{source: tx.tx, native: true}, tx: tx.tx}
}

// NativeDB executes SQL verbatim, preserving native bind markers and operators.
type NativeDB struct {
	queryMethods
	pool *sql.DB
}

func (db *NativeDB) BeginTx(ctx context.Context, opts *sql.TxOptions) (*NativeTx, error) {
	tx, err := db.pool.BeginTx(ctx, opts)
	if err != nil {
		return nil, err
	}
	return &NativeTx{queryMethods: queryMethods{source: tx, native: true}, tx: tx}, nil
}

// NativeTx executes SQL verbatim within a transaction.
type NativeTx struct {
	queryMethods
	tx *sql.Tx
}

func (tx *NativeTx) Commit() error   { return tx.tx.Commit() }
func (tx *NativeTx) Rollback() error { return tx.tx.Rollback() }

// Row defers both rebinding and driver errors until Scan.
type Row struct {
	row *sql.Row
	err error
}

func (r *Row) Scan(dest ...any) error {
	if r.err != nil {
		return r.err
	}
	return r.row.Scan(dest...)
}

type sqlQueryer interface {
	ExecContext(context.Context, string, ...any) (sql.Result, error)
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

type queryMethods struct {
	source  sqlQueryer
	dialect Dialect
	native  bool
	cache   *statementCache
}

type statementCache struct {
	mu     sync.RWMutex
	pool   *sql.DB
	stmts  map[string]*sql.Stmt
	closed bool
}

func (c *statementCache) prepare(ctx context.Context, query string) (*sql.Stmt, bool, error) {
	c.mu.RLock()
	stmt := c.stmts[query]
	closed := c.closed
	full := len(c.stmts) >= maxCachedStatements
	c.mu.RUnlock()
	if stmt != nil {
		return stmt, true, nil
	}
	if closed || full {
		return nil, false, nil
	}

	c.mu.Lock()
	defer c.mu.Unlock()
	if stmt := c.stmts[query]; stmt != nil {
		return stmt, true, nil
	}
	if c.closed || len(c.stmts) >= maxCachedStatements {
		return nil, false, nil
	}
	stmt, err := c.pool.PrepareContext(ctx, query)
	if err != nil {
		return nil, false, err
	}
	c.stmts[query] = stmt
	return stmt, true, nil
}

func (c *statementCache) close() error {
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return nil
	}
	c.closed = true
	stmts := make([]*sql.Stmt, 0, len(c.stmts))
	for _, stmt := range c.stmts {
		stmts = append(stmts, stmt)
	}
	c.stmts = nil
	c.mu.Unlock()
	var err error
	for _, stmt := range stmts {
		err = errors.Join(err, stmt.Close())
	}
	return err
}

func (m queryMethods) statement(query string) (string, error) {
	if m.native {
		return query, nil
	}
	return rebind(m.dialect, query)
}

func (m queryMethods) ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error) {
	query, err := m.statement(query)
	if err != nil {
		return nil, err
	}
	if m.cache != nil {
		stmt, cached, _ := m.cache.prepare(ctx, query)
		if cached {
			return stmt.ExecContext(ctx, args...)
		}
	}
	return m.source.ExecContext(ctx, query, args...)
}

func (m queryMethods) QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error) {
	query, err := m.statement(query)
	if err != nil {
		return nil, err
	}
	if m.cache != nil {
		stmt, cached, _ := m.cache.prepare(ctx, query)
		if cached {
			return stmt.QueryContext(ctx, args...)
		}
	}
	return m.source.QueryContext(ctx, query, args...)
}

func (m queryMethods) QueryRowContext(ctx context.Context, query string, args ...any) *Row {
	query, err := m.statement(query)
	if err != nil {
		return &Row{err: err}
	}
	if m.cache != nil {
		stmt, cached, _ := m.cache.prepare(ctx, query)
		if cached {
			return &Row{row: stmt.QueryRowContext(ctx, args...)}
		}
	}
	return &Row{row: m.source.QueryRowContext(ctx, query, args...)}
}
