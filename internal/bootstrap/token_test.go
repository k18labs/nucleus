package bootstrap

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	nucleussqlite "github.com/k18labs/nucleus/internal/persistence/sqlite"

	"github.com/k18labs/nucleus/internal/persistence/dbx"
)

func TestEnsureStoresOnlyHashAndReusesMatchingActiveToken(t *testing.T) {
	ctx := context.Background()
	db := openBootstrapDB(t)
	tokenFile := filepath.Join(t.TempDir(), "data", "bootstrap.token")

	expires, err := Ensure(ctx, dbx.New(db, dbx.SQLite), tokenFile, 15*time.Minute)
	if err != nil {
		t.Fatalf("Ensure() error = %v", err)
	}
	raw, err := os.ReadFile(tokenFile)
	if err != nil {
		t.Fatalf("ReadFile() error = %v", err)
	}
	decoded, err := base64.RawURLEncoding.DecodeString(string(raw))
	if err != nil || len(decoded) != 32 {
		t.Fatalf("token file does not contain one 32-byte URL-safe token: bytes=%q error=%v", raw, err)
	}
	if info, err := os.Stat(tokenFile); err != nil {
		t.Fatalf("Stat() error = %v", err)
	} else if runtime.GOOS != "windows" && info.Mode().Perm() != 0o600 {
		t.Fatalf("token permissions = %04o, want 0600", info.Mode().Perm())
	}

	var storedHash []byte
	var storedExpiry string
	if err := db.QueryRowContext(ctx, `SELECT token_hash, expires_at FROM bootstrap_tokens WHERE consumed_at IS NULL`).Scan(&storedHash, &storedExpiry); err != nil {
		t.Fatalf("query bootstrap token: %v", err)
	}
	wantHash := sha256.Sum256(raw)
	if string(storedHash) != string(wantHash[:]) {
		t.Fatalf("stored hash = %x, want SHA-256 of token file", storedHash)
	}
	if string(storedHash) == string(raw) {
		t.Fatal("database stored the raw token")
	}
	parsedExpiry, err := time.Parse(time.RFC3339Nano, storedExpiry)
	if err != nil || !parsedExpiry.Equal(expires) {
		t.Fatalf("stored expiry = %q, returned %v, parse error=%v", storedExpiry, expires, err)
	}
	if remaining := time.Until(expires); remaining < 14*time.Minute || remaining > 15*time.Minute {
		t.Fatalf("token lifetime remaining = %v, want approximately 15 minutes", remaining)
	}

	expiresAgain, err := Ensure(ctx, dbx.New(db, dbx.SQLite), tokenFile, 15*time.Minute)
	if err != nil {
		t.Fatalf("Ensure(repeat) error = %v", err)
	}
	if !expiresAgain.Equal(expires) {
		t.Fatalf("Ensure(repeat) expiry = %v, want preserved %v", expiresAgain, expires)
	}
	var count int
	if err := db.QueryRowContext(ctx, `SELECT count(*) FROM bootstrap_tokens`).Scan(&count); err != nil {
		t.Fatalf("count bootstrap tokens: %v", err)
	}
	if count != 1 {
		t.Fatalf("bootstrap token count = %d, want 1", count)
	}
}

func TestEnsureFailsClosedWhenActiveTokenFileIsMissingOrMismatched(t *testing.T) {
	for _, test := range []struct {
		name   string
		mutate func(t *testing.T, path string)
	}{
		{name: "missing", mutate: func(t *testing.T, path string) {
			if err := os.Remove(path); err != nil {
				t.Fatalf("Remove() error = %v", err)
			}
		}},
		{name: "mismatched", mutate: func(t *testing.T, path string) {
			if err := os.WriteFile(path, []byte("not-the-issued-token"), 0o600); err != nil {
				t.Fatalf("WriteFile() error = %v", err)
			}
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			ctx := context.Background()
			db := openBootstrapDB(t)
			path := filepath.Join(t.TempDir(), "bootstrap.token")
			if _, err := Ensure(ctx, dbx.New(db, dbx.SQLite), path, time.Hour); err != nil {
				t.Fatalf("initial Ensure() error = %v", err)
			}
			test.mutate(t, path)
			if _, err := Ensure(ctx, dbx.New(db, dbx.SQLite), path, time.Hour); err == nil {
				t.Fatal("Ensure() succeeded with unverifiable active token, want fail-closed error")
			}
			var count int
			if err := db.QueryRowContext(ctx, `SELECT count(*) FROM bootstrap_tokens`).Scan(&count); err != nil {
				t.Fatalf("count tokens: %v", err)
			}
			if count != 1 {
				t.Fatalf("token count = %d, want no replacement token", count)
			}
		})
	}
}

func TestConsumeIsSingleUseAndRejectsExpiredToken(t *testing.T) {
	ctx := context.Background()
	db := openBootstrapDB(t)
	path := filepath.Join(t.TempDir(), "bootstrap.token")
	if _, err := Ensure(ctx, dbx.New(db, dbx.SQLite), path, time.Hour); err != nil {
		t.Fatalf("Ensure() error = %v", err)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("ReadFile() error = %v", err)
	}
	if ok, err := Consume(ctx, dbx.New(db, dbx.SQLite), string(raw)); err != nil || !ok {
		t.Fatalf("Consume(first) = %v, %v; want true, nil", ok, err)
	}
	if ok, err := Consume(ctx, dbx.New(db, dbx.SQLite), string(raw)); err != nil || ok {
		t.Fatalf("Consume(second) = %v, %v; want false, nil", ok, err)
	}
	wrongRaw := "AQEBAQEBAQEBAQEBAQEBAQEBAQEBAQEBAQEBAQEBAQE"
	if ok, err := Consume(ctx, dbx.New(db, dbx.SQLite), wrongRaw); err != nil || ok {
		t.Fatalf("Consume(wrong) = %v, %v; want false, nil", ok, err)
	}

	expiredRaw := "AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA"
	expiredHash := sha256.Sum256([]byte(expiredRaw))
	if _, err := db.ExecContext(ctx, `INSERT INTO bootstrap_tokens(token_hash, created_at, expires_at, consumed_at) VALUES (?, ?, ?, NULL)`, expiredHash[:], time.Now().Add(-2*time.Hour).UTC().Format(time.RFC3339Nano), time.Now().Add(-time.Hour).UTC().Format(time.RFC3339Nano)); err != nil {
		t.Fatalf("insert expired token: %v", err)
	}
	if ok, err := Consume(ctx, dbx.New(db, dbx.SQLite), expiredRaw); err != nil || ok {
		t.Fatalf("Consume(expired) = %v, %v; want false, nil", ok, err)
	}
}

func TestConsumeTxAllowsAtomicEnrollmentRollback(t *testing.T) {
	ctx := context.Background()
	db := openBootstrapDB(t)
	path := filepath.Join(t.TempDir(), "bootstrap.token")
	if _, err := Ensure(ctx, dbx.New(db, dbx.SQLite), path, time.Hour); err != nil {
		t.Fatalf("Ensure() error = %v", err)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	tx, err := dbx.New(db, dbx.SQLite).BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	consumed, err := ConsumeTx(ctx, tx, string(raw))
	if err != nil || !consumed {
		t.Fatalf("ConsumeTx() = %v, %v; want true, nil", consumed, err)
	}
	if err := tx.Rollback(); err != nil {
		t.Fatal(err)
	}
	consumed, err = Consume(ctx, dbx.New(db, dbx.SQLite), string(raw))
	if err != nil || !consumed {
		t.Fatalf("Consume() after rollback = %v, %v; want true, nil", consumed, err)
	}
}

func TestConsumeRejectsMalformedAndOversizedTokensBeforeDatabaseLookup(t *testing.T) {
	db := openBootstrapDB(t)
	for _, raw := range []string{
		"not-base64url",
		"AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA=",
		string(make([]byte, 1<<20)),
	} {
		if ok, err := Consume(context.Background(), dbx.New(db, dbx.SQLite), raw); err == nil || ok {
			t.Fatalf("Consume(%d-byte malformed token) = %v, %v; want false and validation error", len(raw), ok, err)
		}
	}
}

func TestConsumeRejectsExpiryAtWholeSecondBoundary(t *testing.T) {
	ctx := context.Background()
	db := openBootstrapDB(t)
	raw := "AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA"
	hash := sha256.Sum256([]byte(raw))
	boundary := time.Now().UTC().Truncate(time.Second)
	if _, err := db.ExecContext(ctx, `INSERT INTO bootstrap_tokens(token_hash, created_at, expires_at, consumed_at) VALUES (?, ?, ?, NULL)`, hash[:], formatTimestamp(boundary.Add(-time.Hour)), formatTimestamp(boundary)); err != nil {
		t.Fatalf("insert boundary token: %v", err)
	}
	if ok, err := Consume(ctx, dbx.New(db, dbx.SQLite), raw); err != nil || ok {
		t.Fatalf("Consume(expires exactly at whole-second boundary) = %v, %v; want false, nil", ok, err)
	}
}

func TestEnsurePreservesPreexistingParentDirectoryPermissions(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows does not expose portable POSIX directory permission bits")
	}
	parent := filepath.Join(t.TempDir(), "operator-owned")
	if err := os.Mkdir(parent, 0o750); err != nil {
		t.Fatalf("Mkdir() error = %v", err)
	}
	path := filepath.Join(parent, "bootstrap.token")
	if _, err := Ensure(context.Background(), dbx.New(openBootstrapDB(t), dbx.SQLite), path, time.Hour); err != nil {
		t.Fatalf("Ensure() error = %v", err)
	}
	info, err := os.Stat(parent)
	if err != nil {
		t.Fatalf("Stat(parent) error = %v", err)
	}
	if info.Mode().Perm() != 0o750 {
		t.Fatalf("preexisting parent permissions = %04o, want preserved 0750", info.Mode().Perm())
	}
}

func openBootstrapDB(t *testing.T) *sql.DB {
	t.Helper()
	ctx := context.Background()
	db, err := nucleussqlite.Open(ctx, filepath.Join(t.TempDir(), "nucleus.db"))
	if err != nil {
		t.Fatalf("Open() error = %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if err := nucleussqlite.Migrate(ctx, db); err != nil {
		t.Fatalf("Migrate() error = %v", err)
	}
	return db
}
