package operator_mfa

import (
	"bytes"
	"context"
	"database/sql"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/k18labs/nucleus/internal/persistence/dbx"
	"github.com/k18labs/nucleus/internal/persistence/postgres"
	"github.com/k18labs/nucleus/internal/persistence/testdb"
)

func TestPostgresRepositoryConsumesOnceAndKeepsCounterMonotonic(t *testing.T) {
	ctx := context.Background()
	raw := testdb.OpenPostgres(t)
	if err := postgres.Migrate(ctx, raw); err != nil {
		t.Fatal(err)
	}
	const operator = "10000000-0000-4000-8000-000000000001"
	if _, err := raw.ExecContext(ctx, `INSERT INTO operators(id,normalized_email,password_hash,status,created_at) VALUES($1,'mfa@example.test','hash','active',now())`, operator); err != nil {
		t.Fatal(err)
	}
	db := dbx.New(raw, dbx.Postgres)
	repo := NewRepository(db)
	now := time.Now().UTC()
	hash := make([]byte, 32)
	hash[0] = 1
	recovery := make([]byte, 32)
	recovery[0] = 2
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := repo.CreateChallengeTx(ctx, tx, Challenge{Hash: hash, OperatorID: operator, Purpose: "verify", ExpiresAt: now.Add(time.Minute), CreatedAt: now}); err != nil {
		t.Fatal(err)
	}
	if err := repo.ReplaceRecoveryCodeDigestsTx(ctx, tx, operator, [][]byte{recovery}, now); err != nil {
		t.Fatal(err)
	}
	if err := repo.CreateFactorTx(ctx, tx, Factor{OperatorID: operator, State: FactorActive, FactorVersion: 1, Envelope: validTestEnvelope(), CreatedAt: now, ConfirmedAt: &now}); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	for _, counter := range []int64{900, 899, 901} {
		tx, err := db.BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		ok, err := repo.AdvanceCounterTx(ctx, tx, operator, counter)
		if err != nil {
			t.Fatal(err)
		}
		want := counter == 900 || counter == 901
		if ok != want {
			t.Fatalf("counter %d advanced = %t, want %t", counter, ok, want)
		}
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
	}
	startGate := make(chan struct{})
	results := make(chan error, 2)
	var wg sync.WaitGroup
	for _, counter := range []int64{903, 902} {
		wg.Add(1)
		go func(counter int64) {
			defer wg.Done()
			<-startGate
			tx, err := db.BeginTx(ctx, nil)
			if err != nil {
				results <- err
				return
			}
			if _, err := repo.AdvanceCounterTx(ctx, tx, operator, counter); err != nil {
				_ = tx.Rollback()
				results <- err
				return
			}
			results <- tx.Commit()
		}(counter)
	}
	close(startGate)
	wg.Wait()
	close(results)
	for err := range results {
		if err != nil {
			t.Fatal(err)
		}
	}
	tx, err = db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	factor, err := repo.GetFactorTx(ctx, tx, operator)
	if err != nil {
		t.Fatal(err)
	}
	if factor.LastAcceptedCounter != 903 {
		t.Fatalf("concurrent final counter = %d, want 903", factor.LastAcceptedCounter)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	tx, err = db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if ok, err := repo.ConsumeRecoveryCodeTx(ctx, tx, operator, recovery, now); err != nil || !ok {
		t.Fatalf("first recovery consume = %t, %v", ok, err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	tx, err = db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if ok, err := repo.ConsumeRecoveryCodeTx(ctx, tx, operator, recovery, now); err != nil || ok {
		t.Fatalf("replay recovery consume = %t, %v", ok, err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	tx, err = db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if ok, err := repo.ConsumeChallengeTx(ctx, tx, hash, "verify", now); err != nil || !ok {
		t.Fatalf("first challenge consume = %t, %v", ok, err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	tx, err = db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if ok, err := repo.ConsumeChallengeTx(ctx, tx, hash, "verify", now); err != nil || ok {
		t.Fatalf("replay challenge consume = %t, %v", ok, err)
	}
	_ = tx.Rollback()
}

func TestPostgresResetOperatorRevokesSessionsClearsFactorsAndAudits(t *testing.T) {
	ctx := context.Background()
	raw := testdb.OpenPostgres(t)
	if err := postgres.Migrate(ctx, raw); err != nil {
		t.Fatal(err)
	}
	const operator = "10000000-0000-4000-8000-000000000002"
	const session = "10000000-0000-4000-8000-000000000003"
	now := time.Now().UTC()
	if _, err := raw.ExecContext(ctx, `INSERT INTO operators(id,normalized_email,password_hash,status,created_at) VALUES($1,'reset-mfa@example.test','hash','active',$2)`, operator, now); err != nil {
		t.Fatal(err)
	}
	if _, err := raw.ExecContext(ctx, `INSERT INTO sessions(id,family_id,principal_type,principal_id,access_hash,refresh_hash,access_expires_at,expires_at,created_at,password_verified_at,mfa_verified_at) VALUES($1,$2,'operator',$3,decode(repeat('01',32),'hex'),decode(repeat('02',32),'hex'),$4,$4,$5,$5,$5)`, session, "10000000-0000-4000-8000-000000000004", operator, now.Add(time.Hour), now); err != nil {
		t.Fatal(err)
	}
	db := dbx.New(raw, dbx.Postgres)
	repo := NewRepository(db)
	tx, err := db.BeginWriteTx(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := repo.CreateFactorTx(ctx, tx, Factor{OperatorID: operator, State: FactorActive, FactorVersion: 1, Envelope: validTestEnvelope(), CreatedAt: now, ConfirmedAt: &now}); err != nil {
		t.Fatal(err)
	}
	if err := repo.ReplaceRecoveryCodeDigestsTx(ctx, tx, operator, [][]byte{make([]byte, 32)}, now); err != nil {
		t.Fatal(err)
	}
	if err := repo.CreateChallengeTx(ctx, tx, Challenge{Hash: bytes.Repeat([]byte{3}, 32), OperatorID: operator, Purpose: "verify", ExpiresAt: now.Add(time.Minute), CreatedAt: now}); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if _, err := raw.ExecContext(ctx, `UPDATE operators SET platform_role='auditor' WHERE id=$1`, operator); err != nil {
		t.Fatal(err)
	}
	if err := ResetOperatorConfirmed(ctx, db, operator, "reset-mfa@example.test", now); err == nil || !strings.Contains(err.Error(), "not a platform operator") {
		t.Fatalf("reset accepted a PostgreSQL auditor target: %v", err)
	}
	var untouchedSessions, untouchedFactors int
	if err := raw.QueryRowContext(ctx, `SELECT count(*) FROM sessions WHERE revoked_at IS NULL`).Scan(&untouchedSessions); err != nil {
		t.Fatal(err)
	}
	if err := raw.QueryRowContext(ctx, `SELECT count(*) FROM operator_mfa_factors`).Scan(&untouchedFactors); err != nil {
		t.Fatal(err)
	}
	if untouchedSessions != 1 || untouchedFactors != 1 {
		t.Fatalf("rejected PostgreSQL auditor reset changed state: live sessions=%d factors=%d", untouchedSessions, untouchedFactors)
	}
	if _, err := raw.ExecContext(ctx, `UPDATE operators SET platform_role='operator' WHERE id=$1`, operator); err != nil {
		t.Fatal(err)
	}
	if err := ResetOperator(ctx, db, operator, now.Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	var live, factors, recovery, challenges, audits int
	if err := raw.QueryRowContext(ctx, `SELECT count(*) FROM sessions WHERE revoked_at IS NULL`).Scan(&live); err != nil {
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
	if err := raw.QueryRowContext(ctx, `SELECT count(*) FROM audit_events WHERE action='operator.mfa_reset' AND target_id=$1 AND outcome='success' AND actor_id IS NULL`, operator).Scan(&audits); err != nil {
		t.Fatal(err)
	}
	if live != 0 || factors != 0 || recovery != 0 || challenges != 0 || audits != 1 {
		t.Fatalf("live/factors/recovery/challenges/audit = %d/%d/%d/%d/%d", live, factors, recovery, challenges, audits)
	}
	var revoked sql.NullTime
	var mfaProof sql.NullTime
	if err := raw.QueryRowContext(ctx, `SELECT revoked_at,mfa_verified_at FROM sessions WHERE id=$1`, session).Scan(&revoked, &mfaProof); err != nil {
		t.Fatal(err)
	}
	if !revoked.Valid || mfaProof.Valid {
		t.Fatalf("session reset state revoked=%v mfa=%v", revoked, mfaProof)
	}
}
