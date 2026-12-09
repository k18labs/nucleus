package bootstrap

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	nucleussqlite "github.com/k18labs/nucleus/internal/persistence/sqlite"

	"github.com/k18labs/nucleus/internal/persistence/dbx"
)

func TestEnsureReissuesExpiredStateOnlyBeforeAnyOperatorExists(t *testing.T) {
	ctx := t.Context()
	db := openBootstrapDB(t)
	path := filepath.Join(t.TempDir(), "bootstrap.token")
	firstExpiry, err := Ensure(ctx, dbx.New(db, dbx.SQLite), path, time.Hour)
	if err != nil || firstExpiry.IsZero() {
		t.Fatalf("first issuance: %v, %v", firstExpiry, err)
	}
	firstToken, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	expired := formatTimestamp(time.Now().Add(-time.Hour))
	if _, err := db.ExecContext(ctx, "UPDATE bootstrap_tokens SET expires_at = ?", expired); err != nil {
		t.Fatal(err)
	}
	nextExpiry, err := Ensure(ctx, dbx.New(db, dbx.SQLite), path, time.Hour)
	if err != nil || nextExpiry.IsZero() {
		t.Fatalf("reissuance before enrollment: %v, %v", nextExpiry, err)
	}
	nextToken, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(firstToken) == string(nextToken) {
		t.Fatal("expired bootstrap token was reused")
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO operators(id, normalized_email, password_hash, status, created_at) VALUES ('existing','existing@example.test','unused','disabled',?)`, expired); err != nil {
		t.Fatal(err)
	}
	if expires, err := Ensure(ctx, dbx.New(db, dbx.SQLite), path, time.Hour); err != nil || !expires.IsZero() {
		t.Fatalf("issuance with existing operator: %v, %v", expires, err)
	}
	if consumed, err := Consume(ctx, dbx.New(db, dbx.SQLite), string(nextToken)); err != nil || consumed {
		t.Fatalf("redemption with existing operator: %v, %v", consumed, err)
	}
	if _, err := db.ExecContext(ctx, "DELETE FROM operators WHERE id='existing'"); err != nil {
		t.Fatal(err)
	}
	if expires, err := Ensure(ctx, dbx.New(db, dbx.SQLite), path, time.Hour); err != nil || !expires.IsZero() {
		t.Fatalf("deleting the operator reopened enrollment: %v, %v", expires, err)
	}
	if consumed, err := Consume(ctx, dbx.New(db, dbx.SQLite), string(nextToken)); err != nil || consumed {
		t.Fatalf("deleting the operator reopened redemption: %v, %v", consumed, err)
	}
}

func TestEnsureWaitsForOperatorCreationAcrossDatabaseHandles(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "nucleus.db")
	writer, err := nucleussqlite.Open(ctx, dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer writer.Close()
	if err := nucleussqlite.Migrate(ctx, writer); err != nil {
		t.Fatal(err)
	}
	db, err := nucleussqlite.Open(ctx, dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	tx, err := writer.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, `INSERT INTO operators(id, normalized_email, password_hash, status, created_at) VALUES ('existing','existing@example.test','unused','active',?)`, formatTimestamp(time.Now())); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "bootstrap.token")
	type result struct {
		expiry time.Time
		err    error
	}
	issued := make(chan result, 1)
	go func() {
		expiry, err := Ensure(ctx, dbx.New(db, dbx.SQLite), path, time.Hour)
		issued <- result{expiry, err}
	}()
	// Give issuance an opportunity to start while the operator row is uncommitted.
	select {
	case value := <-issued:
		t.Fatalf("issuance returned before the operator creation committed: %v, %v", value.expiry, value.err)
	case <-time.After(50 * time.Millisecond):
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	value := <-issued
	if value.err != nil || !value.expiry.IsZero() {
		t.Fatalf("issuance raced committed operator: %v, %v", value.expiry, value.err)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("unexpected bootstrap file after operator creation: %v", err)
	}
}

func TestConsumeChecksExpiryAfterWaitingForWriter(t *testing.T) {
	ctx := t.Context()
	db := openBootstrapDB(t)
	path := filepath.Join(t.TempDir(), "bootstrap.token")
	if _, err := Ensure(ctx, dbx.New(db, dbx.SQLite), path, time.Minute); err != nil {
		t.Fatal(err)
	}
	token, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	expiry := time.Now().Add(500 * time.Millisecond)
	if _, err := db.ExecContext(ctx, "UPDATE bootstrap_tokens SET expires_at = ?", formatTimestamp(expiry)); err != nil {
		t.Fatal(err)
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, "UPDATE bootstrap_tokens SET expires_at = expires_at WHERE 0"); err != nil {
		t.Fatal(err)
	}
	type result struct {
		consumed bool
		err      error
	}
	completed := make(chan result, 1)
	go func() {
		consumed, err := Consume(ctx, dbx.New(db, dbx.SQLite), string(token))
		completed <- result{consumed, err}
	}()
	select {
	case got := <-completed:
		t.Fatalf("consume did not wait for the database writer: %+v", got)
	case <-time.After(time.Until(expiry)):
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	got := <-completed
	if got.err != nil || got.consumed {
		t.Fatalf("token expired before the write lock became available: %+v", got)
	}
}

func TestEnsureReplacesExposedTokenAndInvalidatesOldDigest(t *testing.T) {
	ctx := t.Context()
	db := openBootstrapDB(t)
	path := filepath.Join(t.TempDir(), "bootstrap.token")
	if _, err := Ensure(ctx, dbx.New(db, dbx.SQLite), path, time.Hour); err != nil {
		t.Fatal(err)
	}
	prior, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	exposeTokenFile(t, path)
	if _, err := ReadTokenFile(path); !errors.Is(err, ErrInsecureTokenFile) {
		t.Errorf("reading exposed token: %v", err)
	}
	if _, err := Ensure(ctx, dbx.New(db, dbx.SQLite), path, time.Hour); err != nil {
		t.Fatal(err)
	}
	after, err := ReadTokenFile(path)
	if err != nil || after == string(prior) {
		t.Fatalf("exposed token was not replaced: %v", err)
	}
	if consumed, err := Consume(ctx, dbx.New(db, dbx.SQLite), string(prior)); err != nil || consumed {
		t.Fatalf("old digest remained live: %v, %v", consumed, err)
	}
	if consumed, err := Consume(ctx, dbx.New(db, dbx.SQLite), after); err != nil || !consumed {
		t.Fatalf("new private credential could not be redeemed: %v, %v", consumed, err)
	}
}

func TestReadEnrollmentTokenInvalidatesExposedDigestWithoutReplacement(t *testing.T) {
	ctx := t.Context()
	db := openBootstrapDB(t)
	path := filepath.Join(t.TempDir(), "bootstrap.token")
	if _, err := Ensure(ctx, dbx.New(db, dbx.SQLite), path, time.Hour); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	exposeTokenFile(t, path)
	if got, err := ReadEnrollmentToken(ctx, dbx.New(db, dbx.SQLite), path); got != "" || !errors.Is(err, ErrInsecureTokenFile) {
		t.Fatalf("reading an exposed token: %v", err)
	}
	if consumed, err := Consume(ctx, dbx.New(db, dbx.SQLite), string(raw)); err != nil || consumed {
		t.Fatalf("old digest remained live after a rejected read: %v, %v", consumed, err)
	}
}

func TestExposedTokenStaysInvalidWhenReplacementFails(t *testing.T) {
	ctx := t.Context()
	db := openBootstrapDB(t)
	path := filepath.Join(t.TempDir(), "bootstrap.token")
	if _, err := Ensure(ctx, dbx.New(db, dbx.SQLite), path, time.Hour); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(path, 0o700); err != nil {
		t.Fatal(err)
	}
	if _, err := Ensure(ctx, dbx.New(db, dbx.SQLite), path, time.Hour); err == nil {
		t.Fatal("issuance overwrote an unexpected nonregular destination")
	}
	if consumed, err := Consume(ctx, dbx.New(db, dbx.SQLite), string(raw)); err != nil || consumed {
		t.Fatalf("failed replacement left the old digest live: %v, %v", consumed, err)
	}
}
