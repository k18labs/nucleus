package sqlite

import (
	"bytes"
	"crypto/sha256"
	"testing"
)

func TestOperatorMFAMigrationAddsBoundedStorageAndChecksum(t *testing.T) {
	db := openDatabase(t)
	ctx := t.Context()
	if err := Migrate(ctx, db); err != nil {
		t.Fatal(err)
	}
	var checksum []byte
	if err := db.QueryRowContext(ctx, "SELECT checksum FROM schema_migrations WHERE version=27").Scan(&checksum); err != nil {
		t.Fatal(err)
	}
	body, err := migrationFiles.ReadFile("migrations/0027_operator_mfa.sql")
	if err != nil {
		t.Fatal(err)
	}
	want := sha256.Sum256(bytes.ReplaceAll(body, []byte("\r\n"), []byte("\n")))
	if !bytes.Equal(checksum, want[:]) {
		t.Fatalf("migration 27 checksum = %x, want %x", checksum, want)
	}
	for _, table := range []string{"operator_mfa_factors", "operator_mfa_recovery_codes", "operator_login_challenges"} {
		var name string
		if err := db.QueryRowContext(ctx, "SELECT name FROM sqlite_master WHERE type='table' AND name=?", table).Scan(&name); err != nil {
			t.Fatalf("missing table %s: %v", table, err)
		}
	}
	var fingerprintColumn int
	if err := db.QueryRowContext(ctx, `SELECT count(*) FROM pragma_table_info('operator_login_challenges') WHERE name='credential_fingerprint'`).Scan(&fingerprintColumn); err != nil || fingerprintColumn != 1 {
		t.Fatalf("credential fingerprint column=%d err=%v", fingerprintColumn, err)
	}
	var checksum28 []byte
	if err := db.QueryRowContext(ctx, "SELECT checksum FROM schema_migrations WHERE version=28").Scan(&checksum28); err != nil {
		t.Fatal(err)
	}
	body28, err := migrationFiles.ReadFile("migrations/0028_operator_challenge_credential_fingerprint.sql")
	if err != nil {
		t.Fatal(err)
	}
	want28 := sha256.Sum256(bytes.ReplaceAll(body28, []byte("\r\n"), []byte("\n")))
	if !bytes.Equal(checksum28, want28[:]) {
		t.Fatalf("migration 28 checksum=%x want=%x", checksum28, want28)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO operators(id, normalized_email, password_hash, status, created_at) VALUES ('mfa-op','mfa@example.test','hash','active','2026-12-10T00:00:00Z')`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO operator_mfa_factors(operator_id,state,factor_version,format_version,nonce,encrypted_seed,wrapped_key_id,wrapped_nonce,wrapped_key,created_at) VALUES('mfa-op','pending',1,1,zeroblob(12),zeroblob(16),'key-1',zeroblob(12),zeroblob(48),'2026-12-10T00:00:00Z')`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO operator_login_challenges(challenge_hash,operator_id,purpose,expires_at,attempts,created_at) VALUES(zeroblob(32),'mfa-op','verify','2026-12-10T00:05:00Z',0,'2026-12-10T00:00:00Z')`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO operator_login_challenges(challenge_hash,operator_id,purpose,expires_at,attempts,created_at) VALUES(zeroblob(32),'mfa-op','verify','2026-12-10T00:05:00Z',0,'2026-12-10T00:00:00Z')`); err == nil {
		t.Fatal("duplicate challenge digest accepted")
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO operator_mfa_recovery_codes(operator_id,code_digest,created_at) VALUES('mfa-op',zeroblob(32),'2026-12-10T00:00:00Z')`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO operator_mfa_recovery_codes(operator_id,code_digest,created_at) VALUES('mfa-op',zeroblob(32),'2026-12-10T00:00:00Z')`); err == nil {
		t.Fatal("duplicate recovery digest accepted")
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO operator_login_challenges(challenge_hash,operator_id,purpose,expires_at,attempts,created_at) VALUES(randomblob(32),'mfa-op','verify','2026-12-10T00:05:00Z',6,'2026-12-10T00:00:00Z')`); err == nil {
		t.Fatal("out-of-range challenge attempts accepted")
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO operator_mfa_factors(operator_id,state,factor_version,format_version,nonce,encrypted_seed,wrapped_key_id,wrapped_nonce,wrapped_key,created_at) VALUES('mfa-op','bad',1,1,zeroblob(12),zeroblob(16),'key-1',zeroblob(12),zeroblob(48),'2026-12-10T00:00:00Z')`); err == nil {
		t.Fatal("invalid factor state accepted")
	}
	if _, err := db.ExecContext(ctx, `DELETE FROM operators WHERE id='mfa-op'`); err != nil {
		t.Fatal(err)
	}
	for _, table := range []string{"operator_mfa_factors", "operator_mfa_recovery_codes", "operator_login_challenges"} {
		var remaining int
		if err := db.QueryRowContext(ctx, "SELECT count(*) FROM "+table).Scan(&remaining); err != nil || remaining != 0 {
			t.Fatalf("%s rows after operator deletion = %d, %v", table, remaining, err)
		}
	}
	var hasMFAColumn int
	if err := db.QueryRowContext(ctx, `SELECT count(*) FROM pragma_table_info('sessions') WHERE name='mfa_verified_at'`).Scan(&hasMFAColumn); err != nil || hasMFAColumn != 1 {
		t.Fatalf("sessions.mfa_verified_at present = %d, %v", hasMFAColumn, err)
	}
}

func TestLatestMigrationsUpgradeSchema0027(t *testing.T) {
	ctx := t.Context()
	db := openDatabase(t)
	if err := migrate(ctx, db, migrationFSThrough(t, 27)); err != nil {
		t.Fatal(err)
	}
	var before []byte
	if err := db.QueryRowContext(ctx, "SELECT checksum FROM schema_migrations WHERE version=27").Scan(&before); err != nil {
		t.Fatal(err)
	}
	if err := Migrate(ctx, db); err != nil {
		t.Fatal(err)
	}
	var after []byte
	if err := db.QueryRowContext(ctx, "SELECT checksum FROM schema_migrations WHERE version=27").Scan(&after); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(before, after) {
		t.Fatal("later migrations changed migration 0027 checksum")
	}
	var version int
	if err := db.QueryRowContext(ctx, "SELECT max(version) FROM schema_migrations").Scan(&version); err != nil || version != 31 {
		t.Fatalf("latest schema version=%d err=%v", version, err)
	}
}

func TestProjectDeleteGuardUpgradesSchema0029WithoutChangingEarlierChecksums(t *testing.T) {
	ctx := t.Context()
	db := openDatabase(t)
	if err := migrate(ctx, db, migrationFSThrough(t, 29)); err != nil {
		t.Fatal(err)
	}
	const projectID = "guard-upgrade"
	if _, err := db.ExecContext(ctx, `INSERT INTO projects(id,slug,name,status,created_at)
		VALUES(?,?,'Guard upgrade','active','2026-12-11T00:00:00Z')`, projectID, projectID); err != nil {
		t.Fatal(err)
	}
	var checksum29 []byte
	if err := db.QueryRowContext(ctx, "SELECT checksum FROM schema_migrations WHERE version=29").Scan(&checksum29); err != nil {
		t.Fatal(err)
	}
	if err := Migrate(ctx, db); err != nil {
		t.Fatal(err)
	}
	var checksum29After []byte
	if err := db.QueryRowContext(ctx, "SELECT checksum FROM schema_migrations WHERE version=29").Scan(&checksum29After); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(checksum29, checksum29After) {
		t.Fatal("later migrations changed migration 0029 checksum")
	}
	if _, err := db.ExecContext(ctx, "DELETE FROM projects WHERE id=?", projectID); err == nil {
		t.Fatal("migration 0030 did not block project deletion on an upgraded database")
	}
	var count int
	if err := db.QueryRowContext(ctx, "SELECT count(*) FROM projects WHERE id=?", projectID).Scan(&count); err != nil || count != 1 {
		t.Fatalf("upgraded project row count=%d, %v; want one", count, err)
	}
}

func TestLatestMigrationsUpgradeSchema0026(t *testing.T) {
	ctx := t.Context()
	db := openDatabase(t)
	prefix := migrationPrefix(t, "migrations/0*.sql")
	delete(prefix, "migrations/0027_operator_mfa.sql")
	delete(prefix, "migrations/0028_operator_challenge_credential_fingerprint.sql")
	delete(prefix, "migrations/0029_secret_revocation.sql")
	delete(prefix, "migrations/0030_restrict_project_delete.sql")
	delete(prefix, "migrations/0031_storage_delete_recovery.sql")
	if err := migrate(ctx, db, prefix); err != nil {
		t.Fatal(err)
	}
	var checksum26 []byte
	if err := db.QueryRowContext(ctx, "SELECT checksum FROM schema_migrations WHERE version=26").Scan(&checksum26); err != nil {
		t.Fatal(err)
	}
	if err := Migrate(ctx, db); err != nil {
		t.Fatal(err)
	}
	var checksum26After []byte
	if err := db.QueryRowContext(ctx, "SELECT checksum FROM schema_migrations WHERE version=26").Scan(&checksum26After); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(checksum26, checksum26After) {
		t.Fatal("upgrade modified migration 0026 checksum")
	}
	var hasFactor int
	if err := db.QueryRowContext(ctx, "SELECT count(*) FROM sqlite_master WHERE type='table' AND name='operator_mfa_factors'").Scan(&hasFactor); err != nil || hasFactor != 1 {
		t.Fatalf("factor table after 0026 upgrade = %d, %v", hasFactor, err)
	}
}
