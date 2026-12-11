package dbx

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"io"
	"testing"
	"time"
)

func TestNewPreservesMissingPool(t *testing.T) {
	if got := New(nil, SQLite); got != nil {
		t.Fatal("wrapping a missing pool should preserve nil")
	}
}

func TestTransactionObserverRecordsCommitAndRollbackOnce(t *testing.T) {
	db, _ := newRecordingDB(t)
	var count, committed int
	db.SetTransactionObserver(func(duration time.Duration, ok bool) {
		count++
		if duration < 0 {
			t.Errorf("negative transaction duration %s", duration)
		}
		if ok {
			committed++
		}
	})
	committedTx, err := db.BeginTx(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := committedTx.Commit(); err != nil {
		t.Fatal(err)
	}
	if err := committedTx.Rollback(); err == nil {
		t.Fatal("rollback after commit should report sql.ErrTxDone")
	}
	rolledBackTx, err := db.BeginTx(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := rolledBackTx.Rollback(); err != nil {
		t.Fatal(err)
	}
	if count != 2 || committed != 1 {
		t.Fatalf("observed count=%d committed=%d, want 2 and 1", count, committed)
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

func TestDatabaseReusesBoundedPreparedStatements(t *testing.T) {
	const query = "SELECT ?"
	db, conn := newRecordingDB(t)
	ctx := t.Context()
	for i := 0; i < 3; i++ {
		if err := db.QueryRowContext(ctx, query, i).Scan(); !errors.Is(err, sql.ErrNoRows) {
			t.Fatalf("query row error = %v; want sql.ErrNoRows", err)
		}
	}
	if conn.prepareCount != 1 {
		t.Fatalf("prepared statement count = %d; want 1", conn.prepareCount)
	}
	if err := db.CloseStatements(); err != nil {
		t.Fatal(err)
	}
	if conn.closedStatements != 1 {
		t.Fatalf("closed statement count = %d; want 1", conn.closedStatements)
	}
}

func TestDatabaseStatementCacheHasHardCapacity(t *testing.T) {
	db, conn := newRecordingDB(t)
	for i := 0; i < maxCachedStatements+7; i++ {
		query := fmt.Sprintf("SELECT ? /* cache-entry-%d */", i)
		if err := db.QueryRowContext(t.Context(), query, i).Scan(); !errors.Is(err, sql.ErrNoRows) {
			t.Fatalf("query row %d error = %v; want sql.ErrNoRows", i, err)
		}
	}
	if conn.prepareCount != maxCachedStatements {
		t.Fatalf("prepared statement count = %d; want hard limit %d", conn.prepareCount, maxCachedStatements)
	}
	if err := db.CloseStatements(); err != nil {
		t.Fatal(err)
	}
	if conn.closedStatements != maxCachedStatements {
		t.Fatalf("closed statement count = %d; want %d", conn.closedStatements, maxCachedStatements)
	}
}

func TestDatabaseFallsBackWhenDriverDoesNotSupportPrepare(t *testing.T) {
	db, conn := newRecordingDB(t)
	conn.prepareUnsupported = true
	const query = "SELECT ?"
	if err := db.QueryRowContext(t.Context(), query, "value").Scan(); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("query row error = %v; want sql.ErrNoRows", err)
	}
	if conn.query != "SELECT $1" || len(conn.args) != 1 || conn.args[0].Value != "value" {
		t.Fatalf("fallback query = %q with args %v; want SELECT $1 with [value]", conn.query, conn.args)
	}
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
	query              string
	args               []driver.NamedValue
	inTx               bool
	prepareCount       int
	closedStatements   int
	prepareUnsupported bool
}

func (r *recordingConn) Prepare(query string) (driver.Stmt, error) {
	r.prepareCount++
	if r.prepareUnsupported {
		return nil, errors.New("prepare unsupported")
	}
	return &recordingStmt{conn: r, query: query}, nil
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

type recordingStmt struct {
	conn  *recordingConn
	query string
}

func (s *recordingStmt) Close() error {
	s.conn.closedStatements++
	return nil
}
func (*recordingStmt) NumInput() int { return -1 }
func (s *recordingStmt) Exec(args []driver.Value) (driver.Result, error) {
	named := make([]driver.NamedValue, len(args))
	for i, value := range args {
		named[i] = driver.NamedValue{Ordinal: i + 1, Value: value}
	}
	return s.ExecContext(context.Background(), named)
}
func (s *recordingStmt) Query(args []driver.Value) (driver.Rows, error) {
	named := make([]driver.NamedValue, len(args))
	for i, value := range args {
		named[i] = driver.NamedValue{Ordinal: i + 1, Value: value}
	}
	return s.QueryContext(context.Background(), named)
}
func (s *recordingStmt) ExecContext(_ context.Context, args []driver.NamedValue) (driver.Result, error) {
	s.conn.query, s.conn.args = s.query, args
	return driver.RowsAffected(1), nil
}
func (s *recordingStmt) QueryContext(_ context.Context, args []driver.NamedValue) (driver.Rows, error) {
	s.conn.query, s.conn.args = s.query, args
	return emptyRows{}, nil
}

type emptyRows struct{}

func (emptyRows) Columns() []string         { return nil }
func (emptyRows) Close() error              { return nil }
func (emptyRows) Next([]driver.Value) error { return io.EOF }
