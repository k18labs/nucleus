package sqlite

import (
	"bytes"
	"crypto/sha256"
	"fmt"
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
	if _, err := db.ExecContext(ctx, `INSERT INTO sessions(id, family_id, principal_type, principal_id, access_hash, refresh_hash, access_expires_at, expires_at, created_at) VALUES ('legacy-session', 'legacy-family', 'operator', 'legacy', randomblob(32), randomblob(32), 'expires', 'expires', 'previously')`); err != nil {
		t.Fatal(err)
	}
	if err := Migrate(ctx, db); err != nil {
		t.Fatal(err)
	}
	var missingProof bool
	if err := db.QueryRowContext(ctx, "SELECT password_verified_at IS NULL FROM sessions WHERE id='legacy-session'").Scan(&missingProof); err != nil || !missingProof {
		t.Fatalf("migration inferred password proof from a legacy session: %v", err)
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
	const migration004 = "migrations/0004_platform_roles.sql"
	contents, err := migrationFiles.ReadFile(migration004)
	if err != nil {
		t.Fatal(err)
	}
	// Pin the committed SQL to the d0bc9b9 release, independent of checkout line endings.
	const originalChecksum = "91a0683c49b436eced88caf5227554a89214a926565cc4a5abe339f917092c60"
	if checksum := fmt.Sprintf("%x", sha256.Sum256(bytes.ReplaceAll(contents, []byte("\r\n"), []byte("\n")))); checksum != originalChecksum {
		t.Errorf("migration 0004 differs from the original committed bytes: %s", checksum)
	}

	for _, tc := range []struct {
		name string
		glob string
	}{
		{"pre-v0.4", "migrations/000[1-3]_*.sql"},
		{"initial-v0.4", "migrations/000[1-4]_*.sql"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			db := openDatabase(t)
			paths, err := fs.Glob(migrationFiles, tc.glob)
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
			if _, err := db.ExecContext(ctx, `INSERT INTO audit_events(id, actor_type, actor_id, action, target_type, target_id, outcome, request_id, created_at) VALUES ('legacy-event', 'operator', 'removed', 'operator.enroll', 'operator', 'removed', 'success', 'request', 'previously')`); err != nil {
				t.Fatal(err)
			}
			if err := Migrate(ctx, db); err != nil {
				t.Fatal(err)
			}
			if err := CheckMigrations(ctx, db); err != nil {
				t.Fatal(err)
			}
			var closed bool
			if err := db.QueryRowContext(ctx, "SELECT closed FROM bootstrap_enrollment WHERE id=1").Scan(&closed); err != nil || !closed {
				t.Fatalf("migration reopened a previously enrolled installation: closed=%v %v", closed, err)
			}
		})
	}
}
