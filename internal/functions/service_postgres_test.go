package functions

import (
	"bytes"
	"github.com/k18labs/nucleus/internal/testauth"
	"path/filepath"
	"testing"
	"time"

	"github.com/k18labs/nucleus/internal/audit"
	"github.com/k18labs/nucleus/internal/auth"
	"github.com/k18labs/nucleus/internal/bootstrap"
	"github.com/k18labs/nucleus/internal/identity"
	"github.com/k18labs/nucleus/internal/persistence/dbx"
	"github.com/k18labs/nucleus/internal/persistence/postgres"
	"github.com/k18labs/nucleus/internal/persistence/testdb"
	"github.com/k18labs/nucleus/internal/projects"
)

func TestPostgresFunctionMetadataRevisionAndActivation(t *testing.T) {
	pool := testdb.OpenPostgres(t)
	ctx := t.Context()
	if err := postgres.Migrate(ctx, pool); err != nil {
		t.Fatal(err)
	}
	db := dbx.New(pool, dbx.Postgres)
	passwords, err := auth.NewPasswordManager(auth.PasswordParams{MemoryKiB: 8 * 1024, Iterations: 1, Threads: 1}, 1)
	if err != nil {
		t.Fatal(err)
	}
	authService, err := auth.NewService(db, passwords)
	if err != nil {
		t.Fatal(err)
	}
	tokenPath := filepath.Join(t.TempDir(), "bootstrap.token")
	if _, err := bootstrap.Ensure(ctx, db, tokenPath, time.Hour); err != nil {
		t.Fatal(err)
	}
	token, err := bootstrap.ReadEnrollmentToken(ctx, db, tokenPath)
	if err != nil {
		t.Fatal(err)
	}
	principal, err := authService.EnrollOperator(ctx, token, "pg-functions@example.test", "a long passphrase for tests")
	if err != nil {
		t.Fatal(err)
	}
	credentials, err := testauth.AuthenticateOperator(ctx, authService, "pg-functions@example.test", "a long passphrase for tests")
	if err != nil {
		t.Fatal(err)
	}
	actor, err := authService.ValidateAccess(ctx, credentials.AccessToken)
	if err != nil {
		t.Fatal(err)
	}
	project, err := projects.NewRepository(db).Create(ctx, "Postgres function project", "pg-functions")
	if err != nil {
		t.Fatal(err)
	}
	otherProject, err := projects.NewRepository(db).Create(ctx, "Other Postgres function project", "pg-functions-other")
	if err != nil {
		t.Fatal(err)
	}
	for _, role := range identity.BuiltInProjectRoles() {
		for _, projectID := range []string{project.ID, otherProject.ID} {
			if _, err := pool.ExecContext(ctx, `INSERT INTO roles(project_id,id,name,permissions_json,version) VALUES($1,$2,$3,$4::jsonb,1)`, projectID, role.ID, role.Name, role.PermissionsJSON); err != nil {
				t.Fatal(err)
			}
		}
	}
	for _, projectID := range []string{project.ID, otherProject.ID} {
		if _, err := pool.ExecContext(ctx, `INSERT INTO memberships(project_id,principal_type,principal_id,role_id,created_at) VALUES($1,$2,$3,$4,$5)`, projectID, principal.Type(), principal.ID(), "owner", time.Now().UTC()); err != nil {
			t.Fatal(err)
		}
	}
	scope, err := authService.ResolveProjectScope(ctx, actor, project.ID)
	if err != nil {
		t.Fatal(err)
	}
	service, err := NewService(db, authService)
	if err != nil {
		t.Fatal(err)
	}
	if err := testauth.StepUpOperator(ctx, authService, actor, "a long passphrase for tests"); err != nil {
		t.Fatal(err)
	}
	callCtx := audit.WithRequestID(ctx, "30000000-0000-4000-8000-000000000001")
	created, err := service.Create(callCtx, actor, scope, "worker", testModule, testManifest)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := service.Create(callCtx, actor, scope, "worker", testModule, testManifest); err != ErrConflict {
		t.Fatalf("duplicate PostgreSQL function name = %v", err)
	}
	revision, err := service.AddRevision(callCtx, actor, scope, created.ID, testModule, testManifest)
	if err != nil || revision.Version != 2 {
		t.Fatalf("AddRevision() = %+v, %v", revision, err)
	}
	active, err := service.SetActive(callCtx, actor, scope, created.ID, revision.ID)
	if err != nil || active.ActiveRevisionID != revision.ID {
		t.Fatalf("SetActive() = %+v, %v", active, err)
	}
	items, err := service.ListRevisions(callCtx, scope, created.ID, 10)
	if err != nil || len(items) != 2 {
		t.Fatalf("ListRevisions() = %+v, %v", items, err)
	}
	otherScope, err := authService.ResolveProjectScope(ctx, actor, otherProject.ID)
	if err != nil {
		t.Fatal(err)
	}
	if items, err := service.ListRevisions(callCtx, otherScope, created.ID, 10); err != ErrNotFound || items != nil {
		t.Fatalf("cross-project ListRevisions() = %+v, %v", items, err)
	}
	var stored []byte
	if err := pool.QueryRowContext(ctx, `SELECT artifact FROM function_revisions WHERE project_id=$1 AND function_id=$2 AND id=$3`, project.ID, created.ID, revision.ID).Scan(&stored); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(stored, testModule) {
		t.Fatal("PostgreSQL function artifact bytes changed")
	}
	var auditCount int
	if err := pool.QueryRowContext(ctx, `SELECT count(*) FROM audit_events WHERE project_id=$1 AND action LIKE 'function.%'`, project.ID).Scan(&auditCount); err != nil || auditCount != 3 {
		t.Fatalf("audit count = %d, %v", auditCount, err)
	}
}
