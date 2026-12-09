package dbx

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"io"
	"testing"
)

func TestNewPreservesMissingPool(t *testing.T) {
	if got := New(nil, SQLite); got != nil {
		t.Fatal("wrapping a missing pool should preserve nil")
	}
}

type statements interface {
	ExecContext(context.Context, string, ...any) (sql.Result, error)
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
	QueryRowContext(context.Context, string, ...any) *Row
}

func TestNativeQueriesPreservePostgresOperators(t *testing.T) {
	const query = "SELECT payload ? $1, payload ?| ARRAY[$2], payload ?& ARRAY[$2] FROM records"
	db, conn := newRecordingDB(t)
	ctx := t.Context()

	checkStatements(t, db.Native(), conn, query, query, false)

	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	checkStatements(t, tx.Native(), conn, query, query, true)
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}

	nativeTx, err := db.Native().BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer nativeTx.Rollback()
	checkStatements(t, nativeTx, conn, query, query, true)
	if err := nativeTx.Rollback(); err != nil {
		t.Fatal(err)
	}
	checkStatements(t, db.Native(), conn, query, query, false)
}

func TestSharedQueriesRebindAcrossDatabaseAndTransaction(t *testing.T) {
	const query = "SELECT ?, '?', ?"
	const want = "SELECT $1, '?', $2"
	db, conn := newRecordingDB(t)
	ctx := t.Context()

	checkStatements(t, db, conn, query, want, false)
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	checkStatements(t, tx, conn, query, want, true)
}

func TestMalformedQueriesNeverReachDriver(t *testing.T) {
	const query = "SELECT ?, 'unterminated"
	db, conn := newRecordingDB(t)
	ctx := t.Context()
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()

	for _, target := range []statements{db, tx} {
		if _, err := target.ExecContext(ctx, query, 1); err == nil {
			t.Errorf("%T.ExecContext accepted malformed SQL", target)
		}
		if rows, err := target.QueryContext(ctx, query, 1); err == nil {
			_ = rows.Close()
			t.Errorf("%T.QueryContext accepted malformed SQL", target)
		}
		if err := target.QueryRowContext(ctx, query, 1).Scan(); err == nil || errors.Is(err, sql.ErrNoRows) {
			t.Errorf("%T.QueryRowContext.Scan error = %v; want a rebinding error", target, err)
		}
	}
	if conn.query != "" {
		t.Errorf("driver received malformed query %q", conn.query)
	}
}

func checkStatements(t *testing.T, target statements, conn *recordingConn, query, want string, inTx bool) {
	t.Helper()
	ctx := t.Context()
	check := func(operation string) {
		t.Helper()
		if conn.query != want || conn.inTx != inTx || len(conn.args) != 2 ||
			conn.args[0].Value != "first" || conn.args[1].Value != "second" {
			t.Errorf("%T.%s driver received query %q, args %v, in transaction %v; want %q, [first second], in transaction %v",
				target, operation, conn.query, conn.args, conn.inTx, want, inTx)
		}
		conn.query = ""
	}
	if _, err := target.ExecContext(ctx, query, "first", "second"); err != nil {
		t.Fatal(err)
	}
	check("ExecContext")
	rows, err := target.QueryContext(ctx, query, "first", "second")
	if err != nil {
		t.Fatal(err)
	}
	if err := rows.Close(); err != nil {
		t.Fatal(err)
	}
	check("QueryContext")
	if err := target.QueryRowContext(ctx, query, "first", "second").Scan(); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("%T.QueryRowContext.Scan error = %v; want sql.ErrNoRows", target, err)
	}
	check("QueryRowContext")
}

func newRecordingDB(t *testing.T) (*DB, *recordingConn) {
	t.Helper()
	conn := &recordingConn{}
	pool := sql.OpenDB(recordingConnector{conn})
	t.Cleanup(func() { _ = pool.Close() })
	return New(pool, Postgres), conn
}

type recordingConnector struct{ conn *recordingConn }

func (r recordingConnector) Connect(context.Context) (driver.Conn, error) { return r.conn, nil }
func (r recordingConnector) Driver() driver.Driver                        { return r }
func (r recordingConnector) Open(string) (driver.Conn, error)             { return r.conn, nil }

type recordingConn struct {
	query string
	args  []driver.NamedValue
	inTx  bool
}

func (r *recordingConn) Prepare(string) (driver.Stmt, error) {
	return nil, errors.New("unexpected Prepare")
}

func (r *recordingConn) Close() error { return nil }

func (r *recordingConn) Begin() (driver.Tx, error) {
	r.inTx = true
	return r, nil
}

func (r *recordingConn) Commit() error {
	r.inTx = false
	return nil
}

func (r *recordingConn) Rollback() error {
	r.inTx = false
	return nil
}

func (r *recordingConn) ExecContext(_ context.Context, query string, args []driver.NamedValue) (driver.Result, error) {
	r.query, r.args = query, args
	return driver.RowsAffected(1), nil
}

func (r *recordingConn) QueryContext(_ context.Context, query string, args []driver.NamedValue) (driver.Rows, error) {
	r.query, r.args = query, args
	return emptyRows{}, nil
}

type emptyRows struct{}

func (emptyRows) Columns() []string         { return nil }
func (emptyRows) Close() error              { return nil }
func (emptyRows) Next([]driver.Value) error { return io.EOF }
