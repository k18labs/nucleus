package dbx

import (
	"context"
	"database/sql"
)

// Dialect selects the placeholder syntax for shared SQL.
type Dialect uint8

const (
	SQLite Dialect = iota
	Postgres
)

// DB executes shared repository SQL against a database pool.
type DB struct {
	queryMethods
	pool *sql.DB
}

// New wraps a database pool without changing its lifetime or settings.
func New(pool *sql.DB, dialect Dialect) *DB {
	if pool == nil {
		return nil
	}
	return &DB{queryMethods: queryMethods{source: pool, dialect: dialect}, pool: pool}
}

// Dialect reports the database engine used by shared SQL.
func (db *DB) Dialect() Dialect { return db.dialect }

func (db *DB) BeginTx(ctx context.Context, opts *sql.TxOptions) (*Tx, error) {
	tx, err := db.pool.BeginTx(ctx, opts)
	if err != nil {
		return nil, err
	}
	return &Tx{queryMethods: queryMethods{source: tx, dialect: db.dialect}, tx: tx}, nil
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
	return &NativeDB{queryMethods: queryMethods{source: db.pool, native: true}, pool: db.pool}
}

// Tx executes shared repository SQL within an existing transaction.
type Tx struct {
	queryMethods
	tx *sql.Tx
}

// Dialect reports the database engine used by the transaction.
func (tx *Tx) Dialect() Dialect { return tx.dialect }

func (tx *Tx) Commit() error   { return tx.tx.Commit() }
func (tx *Tx) Rollback() error { return tx.tx.Rollback() }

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
	return m.source.ExecContext(ctx, query, args...)
}

func (m queryMethods) QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error) {
	query, err := m.statement(query)
	if err != nil {
		return nil, err
	}
	return m.source.QueryContext(ctx, query, args...)
}

func (m queryMethods) QueryRowContext(ctx context.Context, query string, args ...any) *Row {
	query, err := m.statement(query)
	if err != nil {
		return &Row{err: err}
	}
	return &Row{row: m.source.QueryRowContext(ctx, query, args...)}
}
