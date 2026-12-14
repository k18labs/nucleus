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

	"github.com/k18labs/nucleus/internal/persistence/dbx"
	"github.com/k18labs/nucleus/internal/persistence/sqlite"
	"github.com/k18labs/nucleus/internal/secrets"
	"github.com/pquerna/otp"
	"github.com/pquerna/otp/totp"
)

func TestSeedEnvelopeBindsOperatorAndVersionAndSurvivesKeyRotation(t *testing.T) {
	path := filepath.Join(t.TempDir(), "keys", "keyring.json")
	keyring, err := secrets.EnsureKeyring(path, bytes.NewReader(bytes.Repeat([]byte{0x31}, 44)))
	if err != nil {
		t.Fatal(err)
	}
	service := NewService(keyring, bytes.NewReader(bytes.Repeat([]byte{0x42}, 128)))
	seed := []byte("JBSWY3DPEHPK3PXP")
	envelope, err := service.EncryptSeed("operator-1", 3, seed)
	if err != nil {
		t.Fatal(err)
	}
	opened, err := service.DecryptSeed("operator-1", 3, envelope)
	if err != nil || !bytes.Equal(opened, seed) {
		t.Fatalf("decrypt seed = %q, %v", opened, err)
	}
	for _, tc := range []struct {
		operator string
		version  int64
	}{{"operator-2", 3}, {"operator-1", 4}} {
		if _, err := service.DecryptSeed(tc.operator, tc.version, envelope); err == nil {
			t.Fatalf("tampered AAD (%s, %d) decrypted", tc.operator, tc.version)
		}
	}
	if _, err := secrets.AddInactiveKey(path, bytes.NewReader(bytes.Repeat([]byte{0x53}, 44))); err != nil {
		t.Fatal(err)
	}
	updated, err := secrets.LoadKeyring(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := secrets.ActivateKey(path, updated.PendingKeyID); err != nil {
		t.Fatal(err)
	}
	updated, err = secrets.LoadKeyring(path)
	if err != nil {
		t.Fatal(err)
	}
	service = NewService(updated, bytes.NewReader(bytes.Repeat([]byte{0x64}, 128)))
	opened, err = service.DecryptSeed("operator-1", 3, envelope)
	if err != nil || !bytes.Equal(opened, seed) {
		t.Fatalf("decrypt after rotation = %q, %v", opened, err)
	}
}

func TestFactorVerifierConsumesTOTPStepInsideCallerTransaction(t *testing.T) {
	ctx := context.Background()
	raw, err := sqlite.Open(ctx, filepath.Join(t.TempDir(), "verify.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = raw.Close() })
	if err := sqlite.Migrate(ctx, raw); err != nil {
		t.Fatal(err)
	}
	if _, err := raw.ExecContext(ctx, `INSERT INTO operators(id,normalized_email,password_hash,status,created_at) VALUES('verify-op','verify@example.test','hash','active','2026-12-10T00:00:00Z')`); err != nil {
		t.Fatal(err)
	}
	db := dbx.New(raw, dbx.SQLite)
	keyring, err := secrets.EnsureKeyring(filepath.Join(t.TempDir(), "keys", "keyring.json"), bytes.NewReader(bytes.Repeat([]byte{0x24}, 44)))
	if err != nil {
		t.Fatal(err)
	}
	service := NewService(keyring, bytes.NewReader(bytes.Repeat([]byte{0x53}, 128)))
	secret := "JBSWY3DPEHPK3PXP"
	now := time.Unix(1_800_000_000, 0).UTC()
	envelope, err := service.EncryptSeed("verify-op", 1, []byte(secret))
	if err != nil {
		t.Fatal(err)
	}
	repo := NewRepository(db)
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := repo.CreateFactorTx(ctx, tx, Factor{OperatorID: "verify-op", State: FactorActive, FactorVersion: 1, Envelope: envelope, CreatedAt: now, ConfirmedAt: &now}); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	code, err := totp.GenerateCodeCustom(secret, now, totp.ValidateOpts{Period: 30, Skew: 0, Digits: otp.DigitsSix, Algorithm: otp.AlgorithmSHA1})
	if err != nil {
		t.Fatal(err)
	}
	tx, err = db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	active, err := service.HasActiveFactorTx(ctx, tx, "verify-op")
	if err != nil || !active {
		t.Fatalf("active factor = %t, %v", active, err)
	}
	valid, err := service.VerifyProofTx(ctx, tx, "verify-op", code, now)
	if err != nil || !valid {
		t.Fatalf("valid proof = %t, %v", valid, err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	tx, err = db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	valid, err = service.VerifyProofTx(ctx, tx, "verify-op", code, now)
	if err != nil || valid {
		t.Fatalf("replayed proof = %t, %v", valid, err)
	}
	if err := tx.Rollback(); err != nil && !errors.Is(err, sql.ErrTxDone) {
		t.Fatal(err)
	}
}

func TestRecoveryCodesAreHighEntropyHashedAndConsumedOnce(t *testing.T) {
	ctx := context.Background()
	raw, err := sqlite.Open(ctx, filepath.Join(t.TempDir(), "recovery.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = raw.Close() })
	if err := sqlite.Migrate(ctx, raw); err != nil {
		t.Fatal(err)
	}
	db := dbx.New(raw, dbx.SQLite)
	now := time.Unix(1_800_000_000, 0).UTC()
	if _, err := raw.ExecContext(ctx, `INSERT INTO operators(id,normalized_email,password_hash,status,created_at) VALUES('recovery-op','recovery@example.test','hash','active',?)`, now.Format(sqliteTimeLayout)); err != nil {
		t.Fatal(err)
	}
	keyring, err := secrets.EnsureKeyring(filepath.Join(t.TempDir(), "keys", "keyring.json"), bytes.NewReader(bytes.Repeat([]byte{0x15}, 44)))
	if err != nil {
		t.Fatal(err)
	}
	entropy := make([]byte, 4096)
	for i := range entropy {
		entropy[i] = byte(i*31 + 7)
	}
	service := NewService(keyring, bytes.NewReader(entropy))
	envelope, err := service.EncryptSeed("recovery-op", 1, []byte("JBSWY3DPEHPK3PXP"))
	if err != nil {
		t.Fatal(err)
	}
	repo := NewRepository(db)
	tx, err := db.BeginWriteTx(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := repo.CreateFactorTx(ctx, tx, Factor{OperatorID: "recovery-op", State: FactorActive, FactorVersion: 1, Envelope: envelope, CreatedAt: now, ConfirmedAt: &now}); err != nil {
		t.Fatal(err)
	}
	codes, err := service.GenerateRecoveryCodesTx(ctx, tx, "recovery-op", now)
	if err != nil || len(codes) != RecoveryCodeCount {
		t.Fatalf("generated %d codes: %v", len(codes), err)
	}
	if len(codes[0]) != 35 {
		t.Fatalf("code shape %q", codes[0])
	}
	var digest []byte
	if err := tx.QueryRowContext(ctx, `SELECT code_digest FROM operator_mfa_recovery_codes ORDER BY id LIMIT 1`).Scan(&digest); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(digest), codes[0]) || len(digest) != 32 {
		t.Fatal("recovery code was persisted in plaintext or with invalid digest")
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	oldCodes := append([]string(nil), codes...)
	tx, err = db.BeginWriteTx(ctx)
	if err != nil {
		t.Fatal(err)
	}
	codes, err = service.GenerateRecoveryCodesTx(ctx, tx, "recovery-op", now.Add(time.Minute))
	if err != nil || len(codes) != RecoveryCodeCount {
		t.Fatalf("replacement generated %d codes: %v", len(codes), err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	tx, err = db.BeginWriteTx(ctx)
	if err != nil {
		t.Fatal(err)
	}
	valid, err := service.VerifyProofTx(ctx, tx, "recovery-op", oldCodes[1], now.Add(2*time.Minute))
	if err != nil || valid {
		t.Fatalf("replaced recovery code valid=%t err=%v", valid, err)
	}
	_ = tx.Rollback()
	tx, err = db.BeginWriteTx(ctx)
	if err != nil {
		t.Fatal(err)
	}
	malformed := codes[0][:5] + codes[0][6:]
	valid, err = service.VerifyProofTx(ctx, tx, "recovery-op", malformed, now.Add(2*time.Minute))
	if err != nil || valid {
		t.Fatalf("misformatted recovery code valid=%t err=%v", valid, err)
	}
	_ = tx.Rollback()
	tx, err = db.BeginWriteTx(ctx)
	if err != nil {
		t.Fatal(err)
	}
	valid, err = service.VerifyProofTx(ctx, tx, "recovery-op", codes[0], now.Add(2*time.Minute))
	if err != nil || !valid {
		t.Fatalf("first use valid=%t err=%v", valid, err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	tx, err = db.BeginWriteTx(ctx)
	if err != nil {
		t.Fatal(err)
	}
	valid, err = service.VerifyProofTx(ctx, tx, "recovery-op", codes[0], now.Add(3*time.Minute))
	if err != nil || valid {
		t.Fatalf("replay valid=%t err=%v", valid, err)
	}
	if err := tx.Rollback(); err != nil {
		t.Fatal(err)
	}
}
