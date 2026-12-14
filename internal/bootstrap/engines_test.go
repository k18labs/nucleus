package bootstrap

import (
	"database/sql"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/k18labs/nucleus/internal/persistence/dbx"
	"github.com/k18labs/nucleus/internal/persistence/testdb/engines"
)

func TestBootstrapLifecycleOnBothEngines(t *testing.T) {
	engines.Run(t, func(t *testing.T, raw *sql.DB, dialect dbx.Dialect) {
		ctx := t.Context()
		db := dbx.New(raw, dialect)
		path := filepath.Join(t.TempDir(), "bootstrap.token")
		expiry, err := Ensure(ctx, db, path, time.Hour)
		if err != nil || expiry.IsZero() {
			t.Fatalf("first issuance = %v, %v", expiry, err)
		}
		token, err := ReadEnrollmentToken(ctx, db, path)
		if err != nil {
			t.Fatal(err)
		}
		if reused, err := Ensure(ctx, db, path, time.Hour); err != nil || !reused.Equal(expiry) {
			t.Fatalf("existing expiry = %v, %v, want %v", reused, err, expiry)
		}
		stale := formatTimestamp(time.Now().Add(-time.Hour))
		if _, err := db.ExecContext(ctx, "UPDATE bootstrap_tokens SET expires_at = ?", stale); err != nil {
			t.Fatal(err)
		}
		if used, err := Consume(ctx, db, token); err != nil || used {
			t.Fatalf("expired token redemption = %t, %v", used, err)
		}
		if _, err := Ensure(ctx, db, path, time.Hour); err != nil {
			t.Fatal(err)
		}
		freshToken, err := ReadEnrollmentToken(ctx, db, path)
		if err != nil || freshToken == token {
			t.Fatalf("expired token was reused or could not be replaced: %v", err)
		}
		tx, err := db.BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback()
		if used, err := ConsumeTx(ctx, tx, freshToken); err != nil || !used {
			t.Fatalf("transactional redemption = %t, %v", used, err)
		}
		if err := tx.Rollback(); err != nil {
			t.Fatal(err)
		}

		type result struct {
			used bool
			err  error
		}
		results := make(chan result, 2)
		start := make(chan struct{})
		for range 2 {
			go func() {
				<-start
				used, err := Consume(ctx, db, freshToken)
				results <- result{used, err}
			}()
		}
		close(start)
		winners := 0
		for range 2 {
			got := <-results
			if got.err != nil {
				t.Fatal(got.err)
			}
			if got.used {
				winners++
			}
		}
		if winners != 1 {
			t.Fatalf("concurrent redemptions succeeded %d times, want 1", winners)
		}
		if _, err := Ensure(ctx, db, path, time.Hour); err != nil {
			t.Fatal(err)
		}
		nextToken, err := ReadEnrollmentToken(ctx, db, path)
		if err != nil || nextToken == freshToken {
			t.Fatalf("replacement token did not change: %v", err)
		}
		const operatorID = "00000000-0000-4000-8000-000000000001"
		if _, err := db.ExecContext(ctx, "INSERT INTO operators(id, normalized_email, password_hash, status, created_at) VALUES (?, 'owner@example.test', 'unused', 'disabled', ?)", operatorID, formatTimestamp(time.Now())); err != nil {
			t.Fatal(err)
		}
		if _, err := db.ExecContext(ctx, "DELETE FROM operators WHERE id = ?", operatorID); err != nil {
			t.Fatal(err)
		}
		if expiry, err := Ensure(ctx, db, path, time.Hour); err != nil || !expiry.IsZero() {
			t.Fatalf("issuance after operator deletion = %v, %v", expiry, err)
		}
		if used, err := Consume(ctx, db, nextToken); err != nil || used {
			t.Fatalf("redemption after operator deletion = %t, %v", used, err)
		}
	})
}

func TestBootstrapIssuanceWaitsForOperatorCommitOnBothEngines(t *testing.T) {
	engines.Run(t, func(t *testing.T, raw *sql.DB, dialect dbx.Dialect) {
		ctx := t.Context()
		db := dbx.New(raw, dialect)
		tx, err := db.BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback()
		if _, err := tx.ExecContext(ctx, `INSERT INTO operators(id, normalized_email, password_hash, status, created_at)
			VALUES ('00000000-0000-4000-8000-000000000001','owner@example.test','unused','active',?)`, formatTimestamp(time.Now())); err != nil {
			t.Fatal(err)
		}
		path := filepath.Join(t.TempDir(), "bootstrap.token")
		type result struct {
			expires time.Time
			err     error
		}
		done := make(chan result, 1)
		started := make(chan struct{})
		go func() {
			close(started)
			expiry, err := Ensure(ctx, db, path, time.Hour)
			done <- result{expiry, err}
		}()
		<-started
		select {
		case got := <-done:
			t.Fatalf("issuance returned before the operator transaction committed: %v, %v", got.expires, got.err)
		case <-time.After(50 * time.Millisecond):
		}
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
		if got := <-done; !got.expires.IsZero() || got.err != nil {
			t.Fatalf("issuance after operator commit = %v, %v", got.expires, got.err)
		}
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Fatalf("bootstrap file unexpectedly exists: %v", err)
		}
	})
}
