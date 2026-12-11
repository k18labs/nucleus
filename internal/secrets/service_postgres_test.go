package secrets

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"github.com/k18labs/nucleus/internal/testauth"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/k18labs/nucleus/internal/audit"
	"github.com/k18labs/nucleus/internal/auth"
	"github.com/k18labs/nucleus/internal/bootstrap"
	"github.com/k18labs/nucleus/internal/identity"
	"github.com/k18labs/nucleus/internal/persistence/dbx"
	"github.com/k18labs/nucleus/internal/persistence/postgres"
	"github.com/k18labs/nucleus/internal/persistence/testdb"
)

type postgresSecretFixture struct {
	ctx       context.Context
	pool      *sql.DB
	db        *dbx.DB
	auth      *auth.Service
	actor     auth.AuthenticatedPrincipal
	scope     identity.ProjectScope
	projectID string
	service   *Service
	key       Key
}

func newPostgresSecretFixture(t *testing.T) *postgresSecretFixture {
	t.Helper()
	ctx := t.Context()
	pool := testdb.OpenPostgres(t)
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
	if _, err := authService.EnrollOperator(ctx, token, "owner@example.test", "a long passphrase for tests"); err != nil {
		t.Fatal(err)
	}
	credentials, err := testauth.AuthenticateOperator(ctx, authService, "owner@example.test", "a long passphrase for tests")
	if err != nil {
		t.Fatal(err)
	}
	actor, err := authService.ValidateAccess(ctx, credentials.AccessToken)
	if err != nil {
		t.Fatal(err)
	}
	projectID, scope := createPostgresSecretProject(t, ctx, pool, authService, actor, "Secrets")
	key := Key{ID: "postgres-master-1", Bytes: bytes.Repeat([]byte{0x53}, MasterKeyBytes)}
	t.Cleanup(func() { clear(key.Bytes) })
	service, err := NewService(db, testKeyring{key})
	if err != nil {
		t.Fatal(err)
	}
	return &postgresSecretFixture{ctx: ctx, pool: pool, db: db, auth: authService, actor: actor, scope: scope, projectID: projectID, service: service, key: key}
}

func createPostgresSecretProject(t *testing.T, ctx context.Context, pool *sql.DB, authService *auth.Service, actor auth.AuthenticatedPrincipal, name string) (string, identity.ProjectScope) {
	t.Helper()
	projectID := uuid.NewString()
	slug := strings.ToLower(name) + "-" + strings.ReplaceAll(projectID, "-", "")
	if _, err := pool.ExecContext(ctx, `INSERT INTO projects(id,slug,name,status,created_at) VALUES($1,$2,$3,'active',now())`, projectID, slug, name); err != nil {
		t.Fatal(err)
	}
	for _, role := range identity.BuiltInProjectRoles() {
		if _, err := pool.ExecContext(ctx, `INSERT INTO roles(project_id,id,name,permissions_json,version) VALUES($1,$2,$3,$4,1)`, projectID, role.ID, role.Name, role.PermissionsJSON); err != nil {
			t.Fatal(err)
		}
	}
	principal := actor.Principal()
	if _, err := pool.ExecContext(ctx, `INSERT INTO memberships(project_id,principal_type,principal_id,role_id,created_at) VALUES($1,$2,$3,'owner',now())`, projectID, principal.Type(), principal.ID()); err != nil {
		t.Fatal(err)
	}
	scope, err := authService.ResolveProjectScope(ctx, actor, projectID)
	if err != nil {
		t.Fatal(err)
	}
	return projectID, scope
}

func TestPostgresSecretServiceCreateVersionAndScope(t *testing.T) {
	f := newPostgresSecretFixture(t)
	requestCtx := audit.WithRequestID(f.ctx, "10000000-0000-4000-8000-000000000111")
	first, err := f.service.Create(requestCtx, f.actor, f.scope, "api-token", []byte("pg-secret-one"))
	if err != nil {
		t.Fatal(err)
	}
	second, err := f.service.AddVersion(requestCtx, f.actor, f.scope, first.ID, []byte("pg-secret-two"))
	if err != nil || second.ActiveVersion != 2 {
		t.Fatalf("AddVersion() = %+v, %v", second, err)
	}
	items, err := f.service.List(requestCtx, f.scope, 10)
	if err != nil || len(items) != 1 || items[0].ActiveVersion != 2 {
		t.Fatalf("List() = %+v, %v", items, err)
	}
	if _, err := f.service.Create(requestCtx, f.actor, f.scope, "z-api-token", []byte("pg-secret-three")); err != nil {
		t.Fatal(err)
	}
	firstPage, afterName, afterID, more, err := f.service.ListPage(requestCtx, f.scope, "", "", 1)
	if err != nil || !more || len(firstPage) != 1 || firstPage[0].ID != first.ID {
		t.Fatalf("first page = %+v after %q/%q more=%v err=%v", firstPage, afterName, afterID, more, err)
	}
	secondPage, _, _, more, err := f.service.ListPage(requestCtx, f.scope, afterName, afterID, 1)
	if err != nil || more || len(secondPage) != 1 || secondPage[0].Name != "z-api-token" {
		t.Fatalf("second page = %+v more=%v err=%v", secondPage, more, err)
	}
	encoded, err := json.Marshal(items)
	if err != nil {
		t.Fatal(err)
	}
	for _, forbidden := range []string{"pg-secret-one", "pg-secret-two", "ciphertext", "wrapped_key"} {
		if strings.Contains(string(encoded), forbidden) {
			t.Fatalf("metadata exposed %q", forbidden)
		}
	}
	var ciphertext []byte
	var nonce []byte
	var wrapping WrappedDataKey
	var format int
	var created any
	err = f.pool.QueryRowContext(f.ctx, `SELECT v.format_version,v.nonce,v.ciphertext,w.key_id,w.nonce,w.wrapped_key,v.created_at FROM secret_versions v JOIN secret_key_wrappings w USING(project_id,secret_id,version) WHERE v.project_id=$1 AND v.secret_id=$2 AND v.version=1`, f.projectID, first.ID).Scan(&format, &nonce, &ciphertext, &wrapping.KeyID, &wrapping.Nonce, &wrapping.Ciphertext, &created)
	if err != nil {
		t.Fatal(err)
	}
	if format != FormatVersion || len(nonce) != 12 || bytes.Contains(ciphertext, []byte("pg-secret-one")) {
		t.Fatal("PostgreSQL stored plaintext or invalid envelope metadata")
	}
	opened, err := Open(f.key, f.projectID, first.ID, 1, Ciphertext{FormatVersion: format, Nonce: nonce, Data: ciphertext, WrappedKey: wrapping})
	if err != nil || string(opened) != "pg-secret-one" {
		t.Fatalf("open PostgreSQL ciphertext = %q, %v", opened, err)
	}
	clear(opened)
	var auditCount int
	if err := f.pool.QueryRowContext(f.ctx, `SELECT count(*) FROM audit_events WHERE project_id=$1 AND action LIKE 'secret.%'`, f.projectID).Scan(&auditCount); err != nil || auditCount != 3 {
		t.Fatalf("secret audit count = %d, %v; want 3", auditCount, err)
	}
}

func TestPostgresSecretRevocationHidesMetadataAndRetainsEncryptedHistory(t *testing.T) {
	f := newPostgresSecretFixture(t)
	ctx := audit.WithRequestID(f.ctx, "10000000-0000-4000-8000-000000000150")
	created, err := f.service.Create(ctx, f.actor, f.scope, "revocable-token", []byte("retained ciphertext"))
	if err != nil {
		t.Fatal(err)
	}
	if err := f.service.Revoke(ctx, f.actor, f.scope, created.ID); err != nil {
		t.Fatalf("Revoke() = %v", err)
	}
	items, err := f.service.List(ctx, f.scope, 10)
	if err != nil || len(items) != 0 {
		t.Fatalf("List() after revoke = %+v, %v; want no metadata", items, err)
	}
	if _, err := f.service.AddVersion(ctx, f.actor, f.scope, created.ID, []byte("new value")); !errors.Is(err, ErrNotFound) {
		t.Fatalf("AddVersion() after revoke = %v, want not found", err)
	}
	var versions, wrappings, auditCount int
	if err := f.pool.QueryRowContext(ctx, `SELECT count(*) FROM secret_versions WHERE project_id=$1 AND secret_id=$2`, f.projectID, created.ID).Scan(&versions); err != nil {
		t.Fatal(err)
	}
	if err := f.pool.QueryRowContext(ctx, `SELECT count(*) FROM secret_key_wrappings WHERE project_id=$1 AND secret_id=$2`, f.projectID, created.ID).Scan(&wrappings); err != nil {
		t.Fatal(err)
	}
	if err := f.pool.QueryRowContext(ctx, `SELECT count(*) FROM audit_events WHERE project_id=$1 AND action='secret.revoke'`, f.projectID).Scan(&auditCount); err != nil {
		t.Fatal(err)
	}
	if versions != 1 || wrappings != 1 || auditCount != 1 {
		t.Fatalf("revoked rows versions=%d wrappings=%d revoke-audits=%d", versions, wrappings, auditCount)
	}
}

func TestPostgresSecretListReflectsCurrentRolePermissions(t *testing.T) {
	f := newPostgresSecretFixture(t)
	ctx := audit.WithRequestID(f.ctx, "10000000-0000-4000-8000-000000000151")
	if _, err := f.service.Create(ctx, f.actor, f.scope, "role-protected", []byte("value")); err != nil {
		t.Fatal(err)
	}
	items, err := f.service.List(ctx, f.scope, 10)
	if err != nil || len(items) != 1 {
		t.Fatalf("List before permission change = %+v, %v", items, err)
	}
	if _, err := f.pool.ExecContext(ctx, `UPDATE roles SET permissions_json='[]',version=version+1 WHERE project_id=$1 AND id='owner'`, f.projectID); err != nil {
		t.Fatal(err)
	}
	if _, err := f.service.List(ctx, f.scope, 10); !errors.Is(err, ErrDenied) {
		t.Fatalf("List after permission removal = %v, want ErrDenied", err)
	}
}

func TestPostgresSecretServicePermissionProjectIsolationAndAuditRollback(t *testing.T) {
	f := newPostgresSecretFixture(t)
	ctx := audit.WithRequestID(f.ctx, "10000000-0000-4000-8000-000000000112")
	first, err := f.service.Create(ctx, f.actor, f.scope, "project-a-token", []byte("project-a-value"))
	if err != nil {
		t.Fatal(err)
	}
	_, otherScope := createPostgresSecretProject(t, ctx, f.pool, f.auth, f.actor, "Other")
	other, err := f.service.Create(ctx, f.actor, otherScope, "project-b-token", []byte("project-b-value"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.service.AddVersion(ctx, f.actor, f.scope, other.ID, []byte("cross-project-write")); !errors.Is(err, ErrNotFound) {
		t.Fatalf("AddVersion using another project's ID = %v, want not found", err)
	}
	items, err := f.service.List(ctx, f.scope, 10)
	if err != nil || len(items) != 1 || items[0].ID != first.ID {
		t.Fatalf("project A list = %+v, %v; want only project A's secret", items, err)
	}
	otherItems, err := f.service.List(ctx, otherScope, 10)
	if err != nil || len(otherItems) != 1 || otherItems[0].ID != other.ID {
		t.Fatalf("project B list = %+v, %v; want only project B's secret", otherItems, err)
	}

	var ownerPermissions string
	for _, role := range identity.BuiltInProjectRoles() {
		if role.ID == "owner" {
			ownerPermissions = role.PermissionsJSON
			break
		}
	}
	if ownerPermissions == "" {
		t.Fatal("built-in owner role missing")
	}
	if _, err := f.pool.ExecContext(ctx, `UPDATE roles SET permissions_json='[]' WHERE project_id=$1 AND id='owner'`, f.projectID); err != nil {
		t.Fatal(err)
	}
	if _, err := f.service.Create(ctx, f.actor, f.scope, "stale-permission", []byte("denied")); !errors.Is(err, ErrDenied) {
		t.Fatalf("Create with revoked database permission = %v, want denied", err)
	}
	if _, err := f.pool.ExecContext(ctx, `UPDATE roles SET permissions_json=$1 WHERE project_id=$2 AND id='owner'`, ownerPermissions, f.projectID); err != nil {
		t.Fatal(err)
	}

	ddl := `CREATE FUNCTION nucleus_test_reject_secret_audit() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
  IF NEW.action LIKE 'secret.%' THEN RAISE EXCEPTION 'private audit marker'; END IF;
  RETURN NEW;
END $$;
CREATE TRIGGER nucleus_test_reject_secret_audit BEFORE INSERT ON audit_events FOR EACH ROW EXECUTE FUNCTION nucleus_test_reject_secret_audit()`
	if _, err := f.pool.ExecContext(ctx, ddl); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = f.pool.ExecContext(context.Background(), `DROP TRIGGER IF EXISTS nucleus_test_reject_secret_audit ON audit_events; DROP FUNCTION IF EXISTS nucleus_test_reject_secret_audit()`)
	})
	if _, err := f.service.Create(ctx, f.actor, f.scope, "audit-rollback", []byte("must-not-persist")); err == nil || strings.Contains(err.Error(), "private audit marker") {
		t.Fatalf("Create audit failure = %v, want redacted error", err)
	}
	var count int
	if err := f.pool.QueryRowContext(ctx, `SELECT count(*) FROM secrets WHERE project_id=$1`, f.projectID).Scan(&count); err != nil || count != 1 {
		t.Fatalf("project A secret count after audit rollback = %d, %v; want 1", count, err)
	}
	var auditCount int
	if err := f.pool.QueryRowContext(ctx, `SELECT count(*) FROM audit_events WHERE project_id=$1 AND action LIKE 'secret.%'`, f.projectID).Scan(&auditCount); err != nil || auditCount != 1 {
		t.Fatalf("project A secret audit count after rollback = %d, %v; want 1", auditCount, err)
	}
}
