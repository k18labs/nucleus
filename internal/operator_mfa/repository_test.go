package operator_mfa

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/k18labs/nucleus/internal/auth"
	"github.com/k18labs/nucleus/internal/persistence/dbx"
	"github.com/k18labs/nucleus/internal/persistence/sqlite"
	"github.com/k18labs/nucleus/internal/secrets"
)

func TestRepositoryConsumesChallengesAndRecoveryCodesOnceAndAdvancesCounter(t *testing.T) {
	ctx := context.Background()
	raw, err := sqlite.Open(ctx, filepath.Join(t.TempDir(), "mfa.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = raw.Close() })
	if err := sqlite.Migrate(ctx, raw); err != nil {
		t.Fatal(err)
	}
	db := dbx.New(raw, dbx.SQLite)
	if _, err := raw.ExecContext(ctx, `INSERT INTO operators(id,normalized_email,password_hash,status,created_at) VALUES('mfa-op','mfa@example.test','hash','active','2026-12-10T00:00:00Z')`); err != nil {
		t.Fatal(err)
	}
	repo := NewRepository(db)
	start := time.Date(2026, 12, 10, 0, 0, 0, 0, time.UTC)
	challengeHash := make([]byte, 32)
	challengeHash[0] = 1
	expiredHash := make([]byte, 32)
	expiredHash[0] = 3
	codeHash := make([]byte, 32)
	codeHash[0] = 2
	tx, _ := db.BeginTx(ctx, nil)
	if err := repo.CreateChallengeTx(ctx, tx, Challenge{Hash: challengeHash, OperatorID: "mfa-op", Purpose: "verify", ExpiresAt: start.Add(time.Minute), CreatedAt: start}); err != nil {
		t.Fatal(err)
	}
	if err := repo.CreateChallengeTx(ctx, tx, Challenge{Hash: expiredHash, OperatorID: "mfa-op", Purpose: "enroll", ExpiresAt: start.Add(-time.Second), CreatedAt: start.Add(-time.Minute)}); err != nil {
		t.Fatal(err)
	}
	if err := repo.ReplaceRecoveryCodeDigestsTx(ctx, tx, "mfa-op", [][]byte{codeHash}, start); err != nil {
		t.Fatal(err)
	}
	if err := repo.CreateFactorTx(ctx, tx, Factor{OperatorID: "mfa-op", State: FactorActive, FactorVersion: 1, Envelope: validTestEnvelope(), CreatedAt: start, ConfirmedAt: &start}); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	tx, _ = db.BeginTx(ctx, nil)
	if err := repo.ReplaceFactorTx(ctx, tx, Factor{OperatorID: "mfa-op", State: FactorPending, FactorVersion: 2, Envelope: validTestEnvelope(), CreatedAt: start}); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("active factor replacement error = %v, want no rows", err)
	}
	if err := tx.Rollback(); err != nil {
		t.Fatal(err)
	}
	tx, _ = db.BeginTx(ctx, nil)
	challenge, err := repo.GetChallengeTx(ctx, tx, challengeHash)
	if err != nil || challenge.Purpose != "verify" || challenge.Attempts != 0 {
		t.Fatalf("challenge lookup = %#v, %v", challenge, err)
	}
	if ok, err := repo.ConsumeChallengeTx(ctx, tx, challengeHash, "enroll", start.Add(time.Second)); err != nil || ok {
		t.Fatalf("wrong-purpose challenge consumed = %t, %v", ok, err)
	}
	if ok, err := repo.ConsumeChallengeTx(ctx, tx, expiredHash, "enroll", start); err != nil || ok {
		t.Fatalf("expired challenge consumed = %t, %v", ok, err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	tx, _ = db.BeginTx(ctx, nil)
	for i := 1; i <= MaxChallengeAttempts; i++ {
		attempts, err := repo.RecordChallengeAttemptTx(ctx, tx, challengeHash, start.Add(time.Second))
		if err != nil || attempts != i {
			t.Fatalf("attempt %d = %d, %v", i, attempts, err)
		}
	}
	if ok, err := repo.ConsumeChallengeTx(ctx, tx, challengeHash, "verify", start.Add(time.Second)); err != nil || ok {
		t.Fatalf("attempt-exhausted challenge consumed = %v, %v", ok, err)
	}
	if err := tx.Rollback(); err != nil {
		t.Fatal(err)
	}
	tx, _ = db.BeginTx(ctx, nil)
	if ok, err := repo.ConsumeChallengeTx(ctx, tx, challengeHash, "verify", start.Add(time.Second)); err != nil || !ok {
		t.Fatalf("first challenge consumption = %v, %v", ok, err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	tx, _ = db.BeginTx(ctx, nil)
	if ok, err := repo.ConsumeChallengeTx(ctx, tx, challengeHash, "verify", start.Add(time.Second)); err != nil || ok {
		t.Fatalf("replayed challenge consumption = %v, %v", ok, err)
	}
	if err := tx.Rollback(); err != nil && !errors.Is(err, sql.ErrTxDone) {
		t.Fatal(err)
	}
	tx, _ = db.BeginTx(ctx, nil)
	if ok, err := repo.ConsumeRecoveryCodeTx(ctx, tx, "mfa-op", codeHash, start.Add(2*time.Second)); err != nil || !ok {
		t.Fatalf("first recovery consumption = %v, %v", ok, err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	tx, _ = db.BeginTx(ctx, nil)
	if ok, err := repo.ConsumeRecoveryCodeTx(ctx, tx, "mfa-op", codeHash, start.Add(3*time.Second)); err != nil || ok {
		t.Fatalf("replayed recovery consumption = %v, %v", ok, err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	tx, _ = db.BeginTx(ctx, nil)
	if ok, err := repo.AdvanceCounterTx(ctx, tx, "mfa-op", 100); err != nil || !ok {
		t.Fatalf("counter advance = %v, %v", ok, err)
	}
	if ok, err := repo.AdvanceCounterTx(ctx, tx, "mfa-op", 99); err != nil || ok {
		t.Fatalf("old counter accepted = %v, %v", ok, err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	tx, _ = db.BeginTx(ctx, nil)
	if err := repo.DeleteFactorTx(ctx, tx, "mfa-op"); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	tx, _ = db.BeginTx(ctx, nil)
	if _, err := repo.GetFactorTx(ctx, tx, "mfa-op"); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("factor after delete = %v", err)
	}
	if err := tx.Rollback(); err != nil && !errors.Is(err, sql.ErrTxDone) {
		t.Fatal(err)
	}
}

func TestResetOperatorRevokesSessionsAndRemovesMFAWithAuditAtomically(t *testing.T) {
	ctx := context.Background()
	raw, err := sqlite.Open(ctx, filepath.Join(t.TempDir(), "reset.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = raw.Close() })
	if err := sqlite.Migrate(ctx, raw); err != nil {
		t.Fatal(err)
	}
	db := dbx.New(raw, dbx.SQLite)
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	passwords, err := auth.NewPasswordManager(auth.PasswordParams{MemoryKiB: 8192, Iterations: 1, Threads: 1}, 1)
	if err != nil {
		t.Fatal(err)
	}
	passwordHash, err := passwords.Hash(ctx, "a long test password")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := raw.ExecContext(ctx, `INSERT INTO operators(id,normalized_email,password_hash,status,created_at) VALUES('mfa-op','mfa@example.test',?,'active',?)`, passwordHash, now.Format(sqliteTimeLayout)); err != nil {
		t.Fatal(err)
	}
	target, err := LookupResetTarget(ctx, db, "mfa-op")
	if err != nil || target.Email != "mfa@example.test" || target.Status != "active" {
		t.Fatalf("LookupResetTarget = %+v, %v", target, err)
	}
	if _, err := LookupResetTarget(ctx, db, "missing"); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("LookupResetTarget(missing) = %v, want sql.ErrNoRows", err)
	}
	if _, err := raw.ExecContext(ctx, `INSERT INTO sessions(id,family_id,principal_type,principal_id,access_hash,refresh_hash,access_expires_at,expires_at,created_at,password_verified_at,mfa_verified_at) VALUES('s1','f1','operator','mfa-op',randomblob(32),randomblob(32),'later','later',?,'earlier','earlier')`, now.Format(sqliteTimeLayout)); err != nil {
		t.Fatal(err)
	}
	repo := NewRepository(db)
	tx, err := db.BeginWriteTx(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := repo.CreateFactorTx(ctx, tx, Factor{OperatorID: "mfa-op", State: FactorActive, FactorVersion: 1, Envelope: validTestEnvelope(), CreatedAt: now, ConfirmedAt: &now}); err != nil {
		t.Fatal(err)
	}
	if err := repo.ReplaceRecoveryCodeDigestsTx(ctx, tx, "mfa-op", [][]byte{make([]byte, 32)}, now); err != nil {
		t.Fatal(err)
	}
	if err := repo.CreateChallengeTx(ctx, tx, Challenge{Hash: make([]byte, 32), OperatorID: "mfa-op", Purpose: "verify", ExpiresAt: now.Add(time.Minute), CreatedAt: now}); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if _, err := raw.ExecContext(ctx, `UPDATE operators SET platform_role='auditor' WHERE id='mfa-op'`); err != nil {
		t.Fatal(err)
	}
	if err := ResetOperatorConfirmed(ctx, db, "mfa-op", "mfa@example.test", now); err == nil || !strings.Contains(err.Error(), "not a platform operator") {
		t.Fatalf("reset accepted an auditor target: %v", err)
	}
	var untouchedSessions, untouchedFactors int
	if err := raw.QueryRowContext(ctx, `SELECT count(*) FROM sessions WHERE revoked_at IS NULL`).Scan(&untouchedSessions); err != nil {
		t.Fatal(err)
	}
	if err := raw.QueryRowContext(ctx, `SELECT count(*) FROM operator_mfa_factors`).Scan(&untouchedFactors); err != nil {
		t.Fatal(err)
	}
	if untouchedSessions != 1 || untouchedFactors != 1 {
		t.Fatalf("rejected auditor reset changed state: live sessions=%d factors=%d", untouchedSessions, untouchedFactors)
	}
	if _, err := raw.ExecContext(ctx, `UPDATE operators SET platform_role='operator' WHERE id='mfa-op'`); err != nil {
		t.Fatal(err)
	}
	if _, err := raw.ExecContext(ctx, `UPDATE operators SET normalized_email='renamed@example.test' WHERE id='mfa-op'`); err != nil {
		t.Fatal(err)
	}
	if err := ResetOperatorConfirmed(ctx, db, "mfa-op", target.Email, now.Add(time.Second)); err == nil || !strings.Contains(err.Error(), "changed after confirmation") {
		t.Fatalf("stale confirmed target reset = %v", err)
	}
	var staleLive, staleFactors, staleRecovery, staleChallenges int
	_ = raw.QueryRowContext(ctx, `SELECT count(*) FROM sessions WHERE revoked_at IS NULL`).Scan(&staleLive)
	_ = raw.QueryRowContext(ctx, `SELECT count(*) FROM operator_mfa_factors`).Scan(&staleFactors)
	_ = raw.QueryRowContext(ctx, `SELECT count(*) FROM operator_mfa_recovery_codes`).Scan(&staleRecovery)
	_ = raw.QueryRowContext(ctx, `SELECT count(*) FROM operator_login_challenges`).Scan(&staleChallenges)
	if staleLive != 1 || staleFactors != 1 || staleRecovery != 1 || staleChallenges != 1 {
		t.Fatalf("stale confirmation changed state: %d/%d/%d/%d", staleLive, staleFactors, staleRecovery, staleChallenges)
	}
	if _, err := raw.ExecContext(ctx, `UPDATE operators SET normalized_email='mfa@example.test' WHERE id='mfa-op'`); err != nil {
		t.Fatal(err)
	}
	if _, err := raw.ExecContext(ctx, `CREATE TRIGGER reject_mfa_reset_audit BEFORE INSERT ON audit_events WHEN NEW.action='operator.mfa_reset' BEGIN SELECT RAISE(ABORT,'audit unavailable'); END`); err != nil {
		t.Fatal(err)
	}
	if err := ResetOperator(ctx, db, "mfa-op", now.Add(time.Second)); err == nil {
		t.Fatal("reset succeeded when its audit write failed")
	}
	var beforeLive, beforeFactors, beforeRecovery, beforeChallenges int
	if err := raw.QueryRowContext(ctx, `SELECT count(*) FROM sessions WHERE revoked_at IS NULL`).Scan(&beforeLive); err != nil {
		t.Fatal(err)
	}
	if err := raw.QueryRowContext(ctx, `SELECT count(*) FROM operator_mfa_factors`).Scan(&beforeFactors); err != nil {
		t.Fatal(err)
	}
	if err := raw.QueryRowContext(ctx, `SELECT count(*) FROM operator_mfa_recovery_codes`).Scan(&beforeRecovery); err != nil {
		t.Fatal(err)
	}
	if err := raw.QueryRowContext(ctx, `SELECT count(*) FROM operator_login_challenges`).Scan(&beforeChallenges); err != nil {
		t.Fatal(err)
	}
	if beforeLive != 1 || beforeFactors != 1 || beforeRecovery != 1 || beforeChallenges != 1 {
		t.Fatalf("failed-audit reset changed state: %d/%d/%d/%d", beforeLive, beforeFactors, beforeRecovery, beforeChallenges)
	}
	if _, err := raw.ExecContext(ctx, `DROP TRIGGER reject_mfa_reset_audit`); err != nil {
		t.Fatal(err)
	}
	if err := ResetOperator(ctx, db, "mfa-op", now.Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	var live, proofs, factors, recovery, challenges, audits int
	if err := raw.QueryRowContext(ctx, `SELECT count(*),count(mfa_verified_at),count(password_verified_at) FROM sessions WHERE revoked_at IS NULL`).Scan(&live, &proofs, &factors); err != nil {
		t.Fatal(err)
	}
	if err := raw.QueryRowContext(ctx, `SELECT count(*) FROM operator_mfa_factors`).Scan(&factors); err != nil {
		t.Fatal(err)
	}
	if err := raw.QueryRowContext(ctx, `SELECT count(*) FROM operator_mfa_recovery_codes`).Scan(&recovery); err != nil {
		t.Fatal(err)
	}
	if err := raw.QueryRowContext(ctx, `SELECT count(*) FROM operator_login_challenges`).Scan(&challenges); err != nil {
		t.Fatal(err)
	}
	if err := raw.QueryRowContext(ctx, `SELECT count(*) FROM audit_events WHERE action='operator.mfa_reset' AND target_id='mfa-op' AND outcome='success' AND actor_id IS NULL`).Scan(&audits); err != nil {
		t.Fatal(err)
	}
	if live != 0 || factors != 0 || recovery != 0 || challenges != 0 || audits != 1 {
		t.Fatalf("live/factors/recovery/challenges/audit = %d/%d/%d/%d/%d", live, factors, recovery, challenges, audits)
	}
	var revoked, passwordProof, mfaProof sql.NullString
	if err := raw.QueryRowContext(ctx, `SELECT revoked_at,password_verified_at,mfa_verified_at FROM sessions WHERE id='s1'`).Scan(&revoked, &passwordProof, &mfaProof); err != nil {
		t.Fatal(err)
	}
	if !revoked.Valid || passwordProof.Valid || mfaProof.Valid {
		t.Fatalf("reset session state revoked=%v password=%v mfa=%v", revoked, passwordProof, mfaProof)
	}
	keyringPath := filepath.Join(t.TempDir(), "keys", "keyring.json")
	keyring, err := secrets.EnsureKeyring(keyringPath, bytes.NewReader(bytes.Repeat([]byte{0x71}, 44)))
	if err != nil {
		t.Fatal(err)
	}
	authService, err := auth.NewService(db, passwords)
	if err != nil {
		t.Fatal(err)
	}
	login, err := authService.AuthenticateOperatorWithMFA(ctx, "mfa@example.test", "a long test password", NewService(keyring, nil))
	if err != nil || login.Challenge == nil || !login.Challenge.Enrollment || login.Credentials != nil {
		t.Fatalf("post-reset login did not force enrollment: %#v, %v", login, err)
	}
}

func TestSQLiteChallengeExpiryUsesChronologicalTimestampOrdering(t *testing.T) {
	ctx := context.Background()
	raw, err := sqlite.Open(ctx, filepath.Join(t.TempDir(), "mfa-time.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = raw.Close() })
	if err := sqlite.Migrate(ctx, raw); err != nil {
		t.Fatal(err)
	}
	db := dbx.New(raw, dbx.SQLite)
	if _, err := raw.ExecContext(ctx, `INSERT INTO operators(id,normalized_email,password_hash,status,created_at) VALUES('time-op','time@example.test','hash','active','2026-12-10T00:00:00Z')`); err != nil {
		t.Fatal(err)
	}
	repo := NewRepository(db)
	base := time.Date(2026, 12, 10, 0, 0, 0, 0, time.UTC)
	for i, expires := range []time.Time{base.Add(500 * time.Millisecond), base.Add(time.Second)} {
		hash := make([]byte, 32)
		hash[0] = byte(i + 1)
		tx, err := db.BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		if err := repo.CreateChallengeTx(ctx, tx, Challenge{Hash: hash, OperatorID: "time-op", Purpose: "verify", ExpiresAt: expires, CreatedAt: base}); err != nil {
			t.Fatal(err)
		}
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
		tx, err = db.BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		ok, err := repo.ConsumeChallengeTx(ctx, tx, hash, "verify", base)
		if err != nil || !ok {
			t.Fatalf("challenge expiring at %s compared against exact-second now: consumed=%t err=%v", expires, ok, err)
		}
		_ = tx.Rollback()
	}
}

func validTestEnvelope() secrets.Ciphertext {
	return secrets.Ciphertext{FormatVersion: 1, Nonce: make([]byte, 12), Data: make([]byte, 16), WrappedKey: secrets.WrappedDataKey{KeyID: "key-1", Nonce: make([]byte, 12), Ciphertext: make([]byte, 48)}}
}
