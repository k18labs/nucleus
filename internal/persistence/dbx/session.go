package dbx

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"time"
)

// Session runs scheduler transactions on the connection that owns its
// PostgreSQL advisory lock. database/sql cannot replace a lost sql.Conn.
type Session struct {
	queryMethods
	conn                *sql.Conn
	transactionObserver *transactionObserver
}

func (s *Session) BeginWriteTx(ctx context.Context) (*Tx, error) {
	tx, err := s.conn.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return nil, err
	}
	return &Tx{queryMethods: queryMethods{source: tx, dialect: Postgres}, tx: tx, observer: s.transactionObserver, started: time.Now()}, nil
}

// WithDedicatedSession reserves one PostgreSQL pool slot until fn returns.
// Discard the physical connection on every exit, releasing all session locks
// even when the caller was cancelled during acquisition or cleanup.
func (db *DB) WithDedicatedSession(ctx context.Context, fn func(*Session) error) error {
	if db.Dialect() != Postgres || fn == nil {
		return errors.New("dedicated session requires a PostgreSQL database and callback")
	}
	conn, err := db.pool.Conn(ctx)
	if err != nil {
		return err
	}
	defer conn.Close()
	defer conn.Raw(func(any) error { return driver.ErrBadConn })
	return fn(&Session{queryMethods: queryMethods{source: conn, dialect: Postgres}, conn: conn, transactionObserver: db.transactionObserver.Load()})
}
