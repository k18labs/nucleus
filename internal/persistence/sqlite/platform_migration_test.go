package sqlite

import (
	"io/fs"
	"testing"
	"testing/fstest"
)

func TestPlatformRoleMigrationPreservesLegacyOperatorsAndClosesBootstrap(t *testing.T) {
	ctx := t.Context()
	db := openDatabase(t)
	legacy := fstest.MapFS{}
	paths, err := fs.Glob(migrationFiles, "migrations/000[1-3]_*.sql")
	if err != nil {
		t.Fatal(err)
	}
	for _, path := range paths {
		contents, err := migrationFiles.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		legacy[path] = &fstest.MapFile{Data: contents}
	}
	if err := migrate(ctx, db, legacy); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO operators(id, normalized_email, password_hash, status, created_at) VALUES ('legacy', 'old@example.test', 'preserved', 'disabled', 'previously')`); err != nil {
		t.Fatal(err)
	}
	if err := Migrate(ctx, db); err != nil {
		t.Fatal(err)
	}
	var role, status, passwordHash string
	if err := db.QueryRowContext(ctx, `SELECT platform_role, status, password_hash FROM operators WHERE id='legacy'`).Scan(&role, &status, &passwordHash); err != nil || role != "operator" || status != "disabled" || passwordHash != "preserved" {
		t.Fatalf("migration did not preserve legacy operator and backfill the role: %v", err)
	}
	if _, err := db.ExecContext(ctx, `UPDATE operators SET platform_role='unknown' WHERE id='legacy'`); err == nil {
		t.Fatal("migration permits unknown role values")
	}
	var closed bool
	if err := db.QueryRowContext(ctx, "SELECT closed FROM bootstrap_enrollment WHERE id=1").Scan(&closed); err != nil || !closed {
		t.Fatalf("migration did not close enrollment: %v", err)
	}
}

func TestPlatformRoleMigrationClosesBootstrapFromLegacyEnrollmentAudit(t *testing.T) {
	ctx := t.Context()
	db := openDatabase(t)
	paths, err := fs.Glob(migrationFiles, "migrations/000[1-3]_*.sql")
	if err != nil {
		t.Fatal(err)
	}
	legacy := fstest.MapFS{}
	for _, path := range paths {
		contents, err := migrationFiles.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		legacy[path] = &fstest.MapFile{Data: contents}
	}
	if err := migrate(ctx, db, legacy); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO audit_events(id, actor_type, actor_id, action, target_type, target_id, outcome, request_id, created_at)
		VALUES ('legacy-event', 'operator', 'removed', 'operator.enroll', 'operator', 'removed', 'success', 'request', 'previously')`); err != nil {
		t.Fatal(err)
	}
	if err := Migrate(ctx, db); err != nil {
		t.Fatal(err)
	}
	var closed bool
	if err := db.QueryRowContext(ctx, "SELECT closed FROM bootstrap_enrollment WHERE id=1").Scan(&closed); err != nil || !closed {
		t.Fatalf("migration reopened a previously enrolled installation: closed=%v %v", closed, err)
	}
}
