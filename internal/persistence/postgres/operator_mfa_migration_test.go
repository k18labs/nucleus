package postgres

import (
	"bytes"
	"crypto/sha256"
	"testing"

	"github.com/k18labs/nucleus/internal/persistence/testdb"
)

func TestOperatorMFAMigrationChecksumConstraintsAndCascade(t *testing.T) {
	ctx := t.Context()
	db := testdb.OpenPostgres(t)
	if err := Migrate(ctx, db); err != nil {
		t.Fatal(err)
	}
	const operator = "10000000-0000-4000-8000-000000000001"
	if _, err := db.ExecContext(ctx, `INSERT INTO operators(id,normalized_email,password_hash,status,created_at) VALUES($1,'mfa@example.test','hash','active',now())`, operator); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO operator_mfa_factors(operator_id,state,factor_version,format_version,nonce,encrypted_seed,wrapped_key_id,wrapped_nonce,wrapped_key,created_at) VALUES($1,'pending',1,1,decode(repeat('00',12),'hex'),decode(repeat('00',16),'hex'),'key-1',decode(repeat('00',12),'hex'),decode(repeat('00',48),'hex'),now())`, operator); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO operator_login_challenges(challenge_hash,operator_id,purpose,expires_at,attempts,created_at) VALUES(decode(repeat('01',32),'hex'),$1,'verify',now()+interval '1 minute',0,now())`, operator); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO operator_login_challenges(challenge_hash,operator_id,purpose,expires_at,attempts,created_at) VALUES(decode(repeat('01',32),'hex'),$1,'verify',now()+interval '1 minute',0,now())`, operator); err == nil {
		t.Fatal("duplicate challenge hash accepted")
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO operator_mfa_factors(operator_id,state,factor_version,format_version,nonce,encrypted_seed,wrapped_key_id,wrapped_nonce,wrapped_key,created_at) VALUES($1,'invalid',1,1,decode(repeat('00',12),'hex'),decode(repeat('00',16),'hex'),'key-1',decode(repeat('00',12),'hex'),decode(repeat('00',48),'hex'),now())`, operator); err == nil {
		t.Fatal("invalid factor state accepted")
	}
	var checksum []byte
	if err := db.QueryRowContext(ctx, "SELECT checksum FROM schema_migrations WHERE version=27").Scan(&checksum); err != nil {
		t.Fatal(err)
	}
	body, err := migrationFiles.ReadFile("migrations/0027_operator_mfa.sql")
	if err != nil {
		t.Fatal(err)
	}
	want := sha256.Sum256(body)
	if !bytes.Equal(checksum, want[:]) {
		t.Fatalf("migration 27 checksum = %x, want %x", checksum, want)
	}
	if _, err := db.ExecContext(ctx, "DELETE FROM operators WHERE id=$1", operator); err != nil {
		t.Fatal(err)
	}
	var count int
	if err := db.QueryRowContext(ctx, "SELECT count(*) FROM operator_mfa_factors WHERE operator_id=$1", operator).Scan(&count); err != nil || count != 0 {
		t.Fatalf("factor rows after operator delete = %d, %v", count, err)
	}
}
