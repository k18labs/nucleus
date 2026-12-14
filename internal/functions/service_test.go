package functions

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"github.com/k18labs/nucleus/internal/testauth"
	"path/filepath"
	"testing"
	"time"

	"github.com/k18labs/nucleus/internal/audit"
	"github.com/k18labs/nucleus/internal/auth"
	"github.com/k18labs/nucleus/internal/bootstrap"
	"github.com/k18labs/nucleus/internal/identity"
	"github.com/k18labs/nucleus/internal/persistence/dbx"
	"github.com/k18labs/nucleus/internal/persistence/sqlite"
	"github.com/k18labs/nucleus/internal/projects"
)

var testManifest = []byte(`{"abi_version":1,"entrypoint":"handle","capabilities":[]}`)
var testModule = []byte{0, 'a', 's', 'm', 1, 0, 0, 0}

type fixture struct {
	db        *sql.DB
	auth      *auth.Service
	actor     auth.AuthenticatedPrincipal
	scope     identity.ProjectScope
	service   *Service
	projectID string
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	db, err := sqlite.Open(t.Context(), filepath.Join(t.TempDir(), "nucleus.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if err := sqlite.Migrate(t.Context(), db); err != nil {
		t.Fatal(err)
	}
	dbwrap := dbx.New(db, dbx.SQLite)
	passwords, err := auth.NewPasswordManager(auth.PasswordParams{MemoryKiB: 8 * 1024, Iterations: 1, Threads: 1}, 1)
	if err != nil {
		t.Fatal(err)
	}
	authService, err := auth.NewService(dbwrap, passwords)
	if err != nil {
		t.Fatal(err)
	}
	tokenPath := filepath.Join(t.TempDir(), "bootstrap.token")
	if _, err := bootstrap.Ensure(t.Context(), dbwrap, tokenPath, time.Hour); err != nil {
		t.Fatal(err)
	}
	token, err := bootstrap.ReadEnrollmentToken(t.Context(), dbwrap, tokenPath)
	if err != nil {
		t.Fatal(err)
	}
	principal, err := authService.EnrollOperator(t.Context(), token, "functions@example.test", "a long passphrase for tests")
	if err != nil {
		t.Fatal(err)
	}
	credentials, err := testauth.AuthenticateOperator(t.Context(), authService, "functions@example.test", "a long passphrase for tests")
	if err != nil {
		t.Fatal(err)
	}
	actor, err := authService.ValidateAccess(t.Context(), credentials.AccessToken)
	if err != nil {
		t.Fatal(err)
	}
	project, err := projects.NewSQLiteRepository(dbwrap).Create(t.Context(), "Function project", "functions")
	if err != nil {
		t.Fatal(err)
	}
	for _, role := range identity.BuiltInProjectRoles() {
		if _, err := db.ExecContext(t.Context(), `INSERT INTO roles(project_id,id,name,permissions_json,version) VALUES(?,?,?,?,1)`, project.ID, role.ID, role.Name, role.PermissionsJSON); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := db.ExecContext(t.Context(), `INSERT INTO memberships(project_id,principal_type,principal_id,role_id,created_at) VALUES(?,?,?,?,?)`, project.ID, principal.Type(), principal.ID(), "owner", time.Now().UTC().Format(time.RFC3339Nano)); err != nil {
		t.Fatal(err)
	}
	scope, err := authService.ResolveProjectScope(t.Context(), actor, project.ID)
	if err != nil {
		t.Fatal(err)
	}
	service, err := NewService(dbwrap, authService)
	if err != nil {
		t.Fatal(err)
	}
	return &fixture{db: db, auth: authService, actor: actor, scope: scope, service: service, projectID: project.ID}
}

func TestFunctionRevisionsAreImmutableAndActivationRollsBackAtomically(t *testing.T) {
	f := newFixture(t)
	ctx := audit.WithRequestID(t.Context(), "20000000-0000-4000-8000-000000000001")
	created, err := f.service.Create(ctx, f.actor, f.scope, "worker", testModule, testManifest)
	if err != nil {
		t.Fatal(err)
	}
	if created.ActiveRevisionID == "" {
		t.Fatalf("created function has no active revision: %+v", created)
	}
	first, err := f.service.ListRevisions(ctx, f.scope, created.ID, 10)
	if err != nil || len(first) != 1 || first[0].Version != 1 {
		t.Fatalf("initial revisions = %+v, %v", first, err)
	}
	firstDigest := sha256.Sum256(testModule)
	if first[0].ArtifactDigest != hex.EncodeToString(firstDigest[:]) {
		t.Fatalf("digest = %s", first[0].ArtifactDigest)
	}
	secondModule := append(append([]byte(nil), testModule...), 0, 1, 0)
	second, err := f.service.AddRevision(ctx, f.actor, f.scope, created.ID, secondModule, testManifest)
	if err != nil || second.Version != 2 {
		t.Fatalf("AddRevision() = %+v, %v", second, err)
	}
	if _, err := f.db.ExecContext(ctx, `UPDATE function_revisions SET artifact=? WHERE project_id=? AND function_id=? AND id=?`, []byte("replacement"), f.projectID, created.ID, second.ID); err == nil {
		t.Fatal("database accepted an update to an immutable function revision")
	}
	activated, err := f.service.SetActive(ctx, f.actor, f.scope, created.ID, second.ID)
	if err != nil || activated.ActiveRevisionID != second.ID {
		t.Fatalf("SetActive() = %+v, %v", activated, err)
	}
	rolledBack, err := f.service.SetActive(ctx, f.actor, f.scope, created.ID, first[0].ID)
	if err != nil || rolledBack.ActiveRevisionID != first[0].ID {
		t.Fatalf("rollback = %+v, %v", rolledBack, err)
	}
	if _, err := f.service.SetActive(ctx, f.actor, f.scope, created.ID, first[0].ID); !errors.Is(err, ErrConflict) {
		t.Fatalf("re-activating active revision = %v", err)
	}
	items, err := f.service.List(ctx, f.scope, 10)
	if err != nil || len(items) != 1 || items[0].ActiveRevisionID != first[0].ID {
		t.Fatalf("List() = %+v, %v", items, err)
	}
	var stored []byte
	if err := f.db.QueryRowContext(ctx, `SELECT artifact FROM function_revisions WHERE project_id=? AND function_id=? AND id=?`, f.projectID, created.ID, second.ID).Scan(&stored); err != nil {
		t.Fatal(err)
	}
	if string(stored) != string(secondModule) {
		t.Fatal("activating or rolling back changed immutable revision bytes")
	}
	var auditCount int
	if err := f.db.QueryRowContext(ctx, `SELECT count(*) FROM audit_events WHERE project_id=? AND action LIKE 'function.%'`, f.projectID).Scan(&auditCount); err != nil || auditCount != 4 {
		t.Fatalf("function audit count = %d, %v", auditCount, err)
	}
}

func TestConcurrentFunctionActivationKeepsOneScopedPointer(t *testing.T) {
	f := newFixture(t)
	ctx := audit.WithRequestID(t.Context(), "20000000-0000-4000-8000-000000000005")
	created, err := f.service.Create(ctx, f.actor, f.scope, "worker", testModule, testManifest)
	if err != nil {
		t.Fatal(err)
	}
	second, err := f.service.AddRevision(ctx, f.actor, f.scope, created.ID, testModule, testManifest)
	if err != nil {
		t.Fatal(err)
	}
	start := make(chan struct{})
	results := make(chan error, 2)
	for _, revisionID := range []string{created.ActiveRevisionID, second.ID} {
		go func(id string) {
			<-start
			_, err := f.service.SetActive(ctx, f.actor, f.scope, created.ID, id)
			results <- err
		}(revisionID)
	}
	close(start)
	for range 2 {
		err := <-results
		if err != nil && !errors.Is(err, ErrUnavailable) && !errors.Is(err, ErrConflict) {
			t.Fatalf("concurrent activation error = %v", err)
		}
	}
	items, err := f.service.List(ctx, f.scope, 10)
	if err != nil || len(items) != 1 || (items[0].ActiveRevisionID != created.ActiveRevisionID && items[0].ActiveRevisionID != second.ID) {
		t.Fatalf("function activation pointer = %+v, %v", items, err)
	}
	var matches int
	if err := f.db.QueryRowContext(ctx, `SELECT count(*) FROM function_activations WHERE project_id=? AND function_id=?`, f.projectID, created.ID).Scan(&matches); err != nil || matches != 1 {
		t.Fatalf("activation row count = %d, %v", matches, err)
	}
}

func TestFunctionManagementRequiresPermissionAndScopesEveryReference(t *testing.T) {
	f := newFixture(t)
	ctx := audit.WithRequestID(t.Context(), "20000000-0000-4000-8000-000000000002")
	created, err := f.service.Create(ctx, f.actor, f.scope, "worker", testModule, testManifest)
	if err != nil {
		t.Fatal(err)
	}
	deniedScope, err := identity.NewProjectScope(f.scope.Principal(), f.projectID, "custom", nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.service.AddRevision(ctx, f.actor, deniedScope, created.ID, testModule, testManifest); !errors.Is(err, ErrDenied) {
		t.Fatalf("AddRevision without function.manage = %v", err)
	}
	other, err := projects.NewSQLiteRepository(dbx.New(f.db, dbx.SQLite)).Create(ctx, "Other project", "other-functions")
	if err != nil {
		t.Fatal(err)
	}
	for _, role := range identity.BuiltInProjectRoles() {
		if _, err := f.db.ExecContext(ctx, `INSERT INTO roles(project_id,id,name,permissions_json,version) VALUES(?,?,?,?,1)`, other.ID, role.ID, role.Name, role.PermissionsJSON); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := f.db.ExecContext(ctx, `INSERT INTO memberships(project_id,principal_type,principal_id,role_id,created_at) VALUES(?,?,?,?,?)`, other.ID, f.actor.Principal().Type(), f.actor.Principal().ID(), "owner", time.Now().UTC().Format(time.RFC3339Nano)); err != nil {
		t.Fatal(err)
	}
	otherScope, err := f.auth.ResolveProjectScope(ctx, f.actor, other.ID)
	if err != nil {
		t.Fatal(err)
	}
	if revisions, err := f.service.ListRevisions(ctx, otherScope, created.ID, 10); !errors.Is(err, ErrNotFound) || revisions != nil {
		t.Fatalf("cross-project ListRevisions = %+v, %v", revisions, err)
	}
	if _, err := f.service.AddRevision(ctx, f.actor, otherScope, created.ID, testModule, testManifest); !errors.Is(err, ErrNotFound) {
		t.Fatalf("cross-project AddRevision = %v", err)
	}
}

func TestFunctionAuditFailureRollsBackMetadataAndArtifact(t *testing.T) {
	f := newFixture(t)
	ctx := audit.WithRequestID(t.Context(), "20000000-0000-4000-8000-000000000003")
	if _, err := f.db.ExecContext(ctx, `CREATE TRIGGER reject_function_audit BEFORE INSERT ON audit_events WHEN NEW.action LIKE 'function.%' BEGIN SELECT RAISE(ABORT,'private audit marker'); END`); err != nil {
		t.Fatal(err)
	}
	if _, err := f.service.Create(ctx, f.actor, f.scope, "worker", testModule, testManifest); err == nil {
		t.Fatal("Create succeeded despite audit failure")
	}
	var count int
	if err := f.db.QueryRowContext(ctx, `SELECT count(*) FROM functions WHERE project_id=?`, f.projectID).Scan(&count); err != nil || count != 0 {
		t.Fatalf("function rows after rollback = %d, %v", count, err)
	}
	if err := f.db.QueryRowContext(ctx, `SELECT count(*) FROM function_revisions WHERE project_id=?`, f.projectID).Scan(&count); err != nil || count != 0 {
		t.Fatalf("revision rows after rollback = %d, %v", count, err)
	}
}

func TestFunctionArtifactQuotaFailureDoesNotPersistRevision(t *testing.T) {
	f := newFixture(t)
	ctx := audit.WithRequestID(t.Context(), "20000000-0000-4000-8000-000000000004")
	created, err := f.service.Create(ctx, f.actor, f.scope, "worker", testModule, testManifest)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.db.ExecContext(ctx, `UPDATE function_usage SET artifact_bytes=? WHERE project_id=?`, MaxArtifactBytesPerProject, f.projectID); err != nil {
		t.Fatal(err)
	}
	if _, err := f.service.AddRevision(ctx, f.actor, f.scope, created.ID, testModule, testManifest); !errors.Is(err, ErrQuota) {
		t.Fatalf("AddRevision over artifact quota = %v", err)
	}
	var count int
	if err := f.db.QueryRowContext(ctx, `SELECT count(*) FROM function_revisions WHERE project_id=? AND function_id=?`, f.projectID, created.ID).Scan(&count); err != nil || count != 1 {
		t.Fatalf("revision count after quota rejection = %d, %v", count, err)
	}
}

func TestDuplicateFunctionNameReturnsConflictWithoutConsumingQuota(t *testing.T) {
	f := newFixture(t)
	ctx := audit.WithRequestID(t.Context(), "20000000-0000-4000-8000-000000000006")
	if _, err := f.service.Create(ctx, f.actor, f.scope, "worker", testModule, testManifest); err != nil {
		t.Fatal(err)
	}
	if _, err := f.service.Create(ctx, f.actor, f.scope, "worker", testModule, testManifest); !errors.Is(err, ErrConflict) {
		t.Fatalf("duplicate function name = %v", err)
	}
	var functionCount, usedBytes int64
	if err := f.db.QueryRowContext(ctx, `SELECT function_count,artifact_bytes FROM function_usage WHERE project_id=?`, f.projectID).Scan(&functionCount, &usedBytes); err != nil {
		t.Fatal(err)
	}
	if functionCount != 1 || usedBytes != int64(len(testModule)) {
		t.Fatalf("usage after duplicate create = functions %d, bytes %d", functionCount, usedBytes)
	}
}

func TestFunctionCreationRejectsMalformedArtifactAndManifest(t *testing.T) {
	f := newFixture(t)
	if _, err := f.service.Create(context.Background(), f.actor, f.scope, "bad", []byte("not wasm"), testManifest); !errors.Is(err, ErrInvalid) {
		t.Fatalf("bad artifact = %v", err)
	}
	if _, err := f.service.Create(context.Background(), f.actor, f.scope, "bad", testModule, []byte(`{"abi_version":1,"entrypoint":"handle","capabilities":["secret.read"]}`)); !errors.Is(err, ErrInvalid) {
		t.Fatalf("bad manifest = %v", err)
	}
}

func TestSensitiveFunctionWritesRecheckPasswordProofInsideTransaction(t *testing.T) {
	f := newFixture(t)
	if _, err := f.db.ExecContext(t.Context(), `UPDATE sessions SET password_verified_at=NULL WHERE id=?`, f.actor.SessionID()); err != nil {
		t.Fatal(err)
	}
	if _, err := f.service.Create(t.Context(), f.actor, f.scope, "worker", testModule, testManifest); !errors.Is(err, auth.ErrRecentPasswordRequired) {
		t.Fatalf("Create with stale proof = %v", err)
	}
	if err := testauth.StepUpOperator(t.Context(), f.auth, f.actor, "a long passphrase for tests"); err != nil {
		t.Fatal(err)
	}
	if _, err := f.service.Create(t.Context(), f.actor, f.scope, "worker", testModule, testManifest); err != nil {
		t.Fatalf("Create after step-up = %v", err)
	}
}
