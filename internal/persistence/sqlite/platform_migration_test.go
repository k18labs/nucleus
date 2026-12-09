package sqlite

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"fmt"
	"io/fs"
	"strings"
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

func TestInterimPlatformRoleMigrationAcceptsKnownChecksum(t *testing.T) {
	const versionFour = "migrations/0004_platform_roles.sql"
	// These are the exact bytes shipped by 1100f8c.
	const interimSQL = `ALTER TABLE operators ADD COLUMN platform_role TEXT NOT NULL DEFAULT 'operator'
    CHECK (platform_role IN ('operator', 'auditor'));

-- Remember that bootstrap has closed even if the operator rows are removed.
CREATE TABLE bootstrap_enrollment (
    id INTEGER PRIMARY KEY CHECK (id = 1),
    closed INTEGER NOT NULL CHECK (closed IN (0, 1))
);

INSERT INTO bootstrap_enrollment (id, closed)
VALUES (1,
    EXISTS (SELECT 1 FROM operators)
    OR EXISTS (
        SELECT 1 FROM audit_events
        WHERE project_id IS NULL AND action = 'operator.enroll' AND outcome = 'success'
    )
);

CREATE TRIGGER bootstrap_enrollment_close AFTER INSERT ON operators
BEGIN
    UPDATE bootstrap_enrollment SET closed = 1 WHERE id = 1 AND closed = 0;
END;
`
	const interimChecksum = "107ff304ec4f14ee61ecf9dfe334375582335e323c668e1338b9f1f99bba6870"

	ctx := t.Context()
	db := openDatabase(t)
	legacy := fstest.MapFS{versionFour: {Data: []byte(interimSQL)}}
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
	if _, err := db.ExecContext(ctx, `INSERT INTO audit_events(id, actor_type, actor_id, action, target_type, target_id, outcome, request_id, created_at) VALUES ('legacy-event', 'operator', 'removed', 'operator.enroll', 'operator', 'removed', 'success', 'request', 'previously')`); err != nil {
		t.Fatal(err)
	}
	var closed bool
	if err := db.QueryRowContext(ctx, "SELECT closed FROM bootstrap_enrollment WHERE id = 1").Scan(&closed); err != nil || closed {
		t.Fatalf("fixture bootstrap state before migration 0005: closed=%v, err=%v", closed, err)
	}
	if err := CheckMigrations(ctx, db); err == nil || !strings.Contains(err.Error(), "pending migrations") {
		t.Errorf("check interim 0004 before upgrade: got %v, want pending migrations", err)
	}

	if err := Migrate(ctx, db); err != nil {
		t.Fatalf("upgrade interim 0004 to 0005: %v", err)
	}
	if err := CheckMigrations(ctx, db); err != nil {
		t.Fatalf("check upgraded interim 0004: %v", err)
	}
	if err := db.QueryRowContext(ctx, "SELECT closed FROM bootstrap_enrollment WHERE id = 1").Scan(&closed); err != nil || !closed {
		t.Fatalf("migration 0005 did not close bootstrap: closed=%v, err=%v", closed, err)
	}
	var checksum []byte
	if err := db.QueryRowContext(ctx, "SELECT checksum FROM schema_migrations WHERE version = 4").Scan(&checksum); err != nil || fmt.Sprintf("%x", checksum) != interimChecksum {
		t.Fatalf("migration did not preserve the exact 1100f8c checksum: %x, err=%v", checksum, err)
	}

	// The known historical variant is accepted, but a one-byte change is rejected.
	checksum[0] ^= 1
	if _, err := db.ExecContext(ctx, "UPDATE schema_migrations SET checksum = ? WHERE version = 4", checksum); err != nil {
		t.Fatal(err)
	}
	for _, check := range []func(context.Context, *sql.DB) error{CheckMigrations, Migrate} {
		if err := check(ctx, db); err == nil || !strings.Contains(err.Error(), "checksum mismatch") {
			t.Errorf("unrecognized version 4 checksum: got %v, want checksum mismatch", err)
		}
	}
}
