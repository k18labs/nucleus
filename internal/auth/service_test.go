package auth

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/k18labs/nucleus/internal/bootstrap"
	"github.com/k18labs/nucleus/internal/identity"
	"github.com/k18labs/nucleus/internal/persistence/dbx"
	nucleussqlite "github.com/k18labs/nucleus/internal/persistence/sqlite"
)

func TestEnrollLoginAndPersistOnlyTokenHashes(t *testing.T) {
	ctx := context.Background()
	db := openAuthDB(t)
	service := newTestService(t, db)
	token := issueBootstrapToken(t, db)
	principal, err := service.EnrollOperator(ctx, token, "Admin@Example.test", "a long passphrase for tests")
	if err != nil {
		t.Fatalf("EnrollOperator() error = %v", err)
	}
	if principal.Type() != identity.PrincipalOperator || principal.ID() == "" {
		t.Fatalf("EnrollOperator() principal = %#v", principal)
	}
	if _, err := service.EnrollOperator(ctx, token, "other@example.test", "another long passphrase"); !errors.Is(err, ErrInvalidEnrollment) {
		t.Fatalf("EnrollOperator(reuse) error = %v, want ErrInvalidEnrollment", err)
	}
	credentials, err := authenticateOperatorForTest(t, ctx, service, "admin@example.test", "a long passphrase for tests")
	if err != nil {
		t.Fatalf("AuthenticateOperator() error = %v", err)
	}
	if credentials.AccessToken == "" || credentials.RefreshToken == "" || credentials.AccessToken == credentials.RefreshToken {
		t.Fatal("AuthenticateOperator() returned invalid credentials")
	}
	if !credentials.AccessExpiresAt.After(time.Now()) || !credentials.ExpiresAt.After(credentials.AccessExpiresAt) {
		t.Fatalf("credential lifetimes are invalid: %#v", credentials)
	}
	validated, err := service.ValidateAccess(ctx, credentials.AccessToken)
	if err != nil || validated.Principal() != principal || validated.ProjectID() != "" {
		t.Fatalf("ValidateAccess() = %#v, %v", validated, err)
	}
	assertCredentialHash(t, ctx, db, `SELECT access_hash FROM sessions WHERE id = ?`, credentials.SessionID, credentials.AccessToken)
	assertCredentialHash(t, ctx, db, `SELECT refresh_hash FROM sessions WHERE id = ?`, credentials.SessionID, credentials.RefreshToken)
	assertCredentialHash(t, ctx, db, `SELECT token_hash FROM session_refresh_tokens WHERE session_id = ?`, credentials.SessionID, credentials.RefreshToken)
	var operatorCount, auditCount int
	if err := db.QueryRowContext(ctx, `SELECT count(*) FROM operators WHERE normalized_email = ?`, "admin@example.test").Scan(&operatorCount); err != nil {
		t.Fatal(err)
	}
	if err := db.QueryRowContext(ctx, `SELECT count(*) FROM audit_events WHERE action IN ('operator.enroll','auth.login')`).Scan(&auditCount); err != nil {
		t.Fatal(err)
	}
	if operatorCount != 1 || auditCount != 3 {
		t.Fatalf("operator/audit counts = %d/%d, want 1/3", operatorCount, auditCount)
	}
}

func TestLoginFailuresAreGenericAndAuditedWithoutEmailOrPassword(t *testing.T) {
	ctx := context.Background()
	db := openAuthDB(t)
	service := newTestService(t, db)
	token := issueBootstrapToken(t, db)
	if _, err := service.EnrollOperator(ctx, token, "admin@example.test", "a long passphrase for tests"); err != nil {
		t.Fatal(err)
	}
	for _, attempt := range []struct{ email, password string }{
		{"admin@example.test", "wrong long passphrase"},
		{"missing@example.test", "wrong long passphrase"},
		{"invalid email", "wrong long passphrase"},
	} {
		if _, err := service.AuthenticateOperator(ctx, attempt.email, attempt.password); !errors.Is(err, ErrInvalidCredentials) {
			t.Fatalf("AuthenticateOperator(%q) error = %v, want generic invalid credentials", attempt.email, err)
		}
	}
	var count int
	if err := db.QueryRowContext(ctx, `SELECT count(*) FROM audit_events WHERE action = 'auth.login' AND outcome = 'failure' AND actor_id IS NULL`).Scan(&count); err != nil {
		t.Fatal(err)
	}
	if count != 3 {
		t.Fatalf("failed login audit count = %d, want 3", count)
	}
	var auditMaterial string
	if err := db.QueryRowContext(ctx, `SELECT group_concat(target_id || ':' || request_id) FROM audit_events`).Scan(&auditMaterial); err != nil {
		t.Fatal(err)
	}
	if containsSensitive(auditMaterial, "admin@example.test", "wrong long passphrase") {
		t.Fatalf("audit material contains credential data: %q", auditMaterial)
	}
}

func TestRefreshRotatesAndReplayRevokesFamily(t *testing.T) {
	ctx := context.Background()
	db := openAuthDB(t)
	service := newTestService(t, db)
	principal := enrollTestOperator(t, service, db)
	first, err := authenticateOperatorForTest(t, ctx, service, "admin@example.test", "a long passphrase for tests")
	if err != nil {
		t.Fatal(err)
	}
	second, err := service.Refresh(ctx, first.RefreshToken)
	if err != nil {
		t.Fatalf("Refresh(first) error = %v", err)
	}
	if second.RefreshToken == first.RefreshToken || second.AccessToken == first.AccessToken || second.SessionID != first.SessionID {
		t.Fatalf("Refresh() did not rotate credentials in session: first=%#v second=%#v", first, second)
	}
	if second.FamilyID != first.FamilyID || first.FamilyID == first.SessionID {
		t.Fatalf("session family was not preserved and distinct: first=%#v second=%#v", first, second)
	}
	if _, err := service.Refresh(ctx, first.RefreshToken); !errors.Is(err, ErrInvalidCredentials) {
		t.Fatalf("Refresh(reuse) error = %v, want invalid credentials", err)
	}
	if _, err := service.ValidateAccess(ctx, second.AccessToken); !errors.Is(err, ErrInvalidCredentials) {
		t.Fatalf("ValidateAccess(after replay) error = %v, want revoked session", err)
	}
	var revoked sql.NullString
	if err := db.QueryRowContext(ctx, `SELECT revoked_at FROM sessions WHERE id = ?`, second.SessionID).Scan(&revoked); err != nil {
		t.Fatal(err)
	}
	if !revoked.Valid {
		t.Fatal("refresh-token reuse did not revoke the family")
	}
	if principal.ID() == "" {
		t.Fatal("unexpected empty test principal")
	}
}

func TestSuccessfulLoginRehashesOldPasswordParameters(t *testing.T) {
	ctx := context.Background()
	db := openAuthDB(t)
	oldManager, err := NewPasswordManager(PasswordParams{MemoryKiB: 8 * 1024, Iterations: 1, Threads: 1}, 1)
	if err != nil {
		t.Fatal(err)
	}
	oldService, err := NewService(dbx.New(db, dbx.SQLite), oldManager)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := oldService.EnrollOperator(ctx, issueBootstrapToken(t, db), "admin@example.test", "a long passphrase for tests"); err != nil {
		t.Fatal(err)
	}
	newManager, err := NewPasswordManager(PasswordParams{MemoryKiB: 8 * 1024, Iterations: 2, Threads: 1}, 1)
	if err != nil {
		t.Fatal(err)
	}
	newService, err := NewService(dbx.New(db, dbx.SQLite), newManager)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := authenticateOperatorForTest(t, ctx, newService, "admin@example.test", "a long passphrase for tests"); err != nil {
		t.Fatal(err)
	}
	var hash string
	if err := db.QueryRowContext(ctx, `SELECT password_hash FROM operators WHERE normalized_email = ?`, "admin@example.test").Scan(&hash); err != nil {
		t.Fatal(err)
	}
	needsRehash, err := newManager.NeedsRehash(hash)
	if err != nil || needsRehash {
		t.Fatalf("password hash still needs rehash = %v, %v", needsRehash, err)
	}
}

func TestNormalizeEmailCanonicalizesAndRejectsDisplayNames(t *testing.T) {
	got, err := NormalizeEmail("Admin@Example.test")
	if err != nil || got != "admin@example.test" {
		t.Fatalf("NormalizeEmail() = %q, %v", got, err)
	}
	for _, value := range []string{"", " admin@example.test", "Admin <admin@example.test>", "admin@@example.test", strings.Repeat("a", 250) + "@example.test"} {
		if _, err := NormalizeEmail(value); err == nil {
			t.Errorf("NormalizeEmail(%q) succeeded", value)
		}
	}
}

func TestConcurrentRefreshSerializesAndDetectsReplay(t *testing.T) {
	ctx := context.Background()
	db := openAuthDB(t)
	service := newTestService(t, db)
	enrollTestOperator(t, service, db)
	credentials, err := authenticateOperatorForTest(t, ctx, service, "admin@example.test", "a long passphrase for tests")
	if err != nil {
		t.Fatal(err)
	}
	var wait sync.WaitGroup
	errs := make(chan error, 2)
	for i := 0; i < 2; i++ {
		wait.Add(1)
		go func() {
			defer wait.Done()
			_, err := service.Refresh(ctx, credentials.RefreshToken)
			errs <- err
		}()
	}
	wait.Wait()
	close(errs)
	var successes, invalids int
	for err := range errs {
		switch {
		case err == nil:
			successes++
		case errors.Is(err, ErrInvalidCredentials):
			invalids++
		default:
			t.Fatalf("concurrent Refresh() unexpected error = %v", err)
		}
	}
	if successes != 1 || invalids != 1 {
		t.Fatalf("concurrent refresh results = successes %d, invalid %d; want 1 and 1", successes, invalids)
	}
	var revoked int
	if err := db.QueryRowContext(ctx, `SELECT count(*) FROM sessions WHERE revoked_at IS NOT NULL`).Scan(&revoked); err != nil {
		t.Fatal(err)
	}
	if revoked != 1 {
		t.Fatalf("revoked sessions = %d, want reused-token family revoked", revoked)
	}
}

func TestDisableOperatorRevokesAllSessions(t *testing.T) {
	ctx := context.Background()
	db := openAuthDB(t)
	service := newTestService(t, db)
	principal := enrollTestOperator(t, service, db)
	credentials, err := authenticateOperatorForTest(t, ctx, service, "admin@example.test", "a long passphrase for tests")
	if err != nil {
		t.Fatal(err)
	}
	authenticated, err := service.ValidateAccess(ctx, credentials.AccessToken)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := service.AddOperator(ctx, authenticated, identity.PlatformRoleOperator, "second@example.test", "a long passphrase for tests"); err != nil {
		t.Fatal(err)
	}
	if err := service.DisableOperator(ctx, authenticated, principal.ID()); err != nil {
		t.Fatalf("DisableOperator() error = %v", err)
	}
	if _, err := service.ValidateAccess(ctx, credentials.AccessToken); !errors.Is(err, ErrInvalidCredentials) {
		t.Fatalf("ValidateAccess(disabled) error = %v, want invalid credentials", err)
	}
	if _, err := service.Refresh(ctx, credentials.RefreshToken); !errors.Is(err, ErrInvalidCredentials) {
		t.Fatalf("Refresh(disabled) error = %v, want invalid credentials", err)
	}
}

func TestResolveProjectScopeRequiresLiveMembershipAndAggregatesRoles(t *testing.T) {
	ctx := context.Background()
	db := openAuthDB(t)
	service := newTestService(t, db)
	principal := enrollTestOperator(t, service, db)
	credentials, err := authenticateOperatorForTest(t, ctx, service, "admin@example.test", "a long passphrase for tests")
	if err != nil {
		t.Fatal(err)
	}
	authenticated, err := service.ValidateAccess(ctx, credentials.AccessToken)
	if err != nil {
		t.Fatal(err)
	}
	for _, projectID := range []string{"project-a", "project-b"} {
		if _, err := db.ExecContext(ctx, `INSERT INTO projects(id,slug,name,status,created_at) VALUES(?,?,?,'active',?)`, projectID, projectID, projectID, formatAuthTime(time.Now())); err != nil {
			t.Fatal(err)
		}
	}
	for _, role := range []struct{ id, project, name, permissions string }{
		{"role-read", "project-a", "reader", `["record.read"]`},
		{"role-audit", "project-a", "auditor", `["audit.read"]`},
		{"role-other", "project-b", "reader", `["record.read"]`},
	} {
		if _, err := db.ExecContext(ctx, `INSERT INTO roles(project_id,id,name,permissions_json,version) VALUES(?,?,?,?,1)`, role.project, role.id, role.name, role.permissions); err != nil {
			t.Fatal(err)
		}
		if role.project == "project-a" {
			if _, err := db.ExecContext(ctx, `INSERT INTO memberships(project_id,principal_type,principal_id,role_id,created_at) VALUES(?,'operator',?,?,?)`, role.project, principal.ID(), role.id, formatAuthTime(time.Now())); err != nil {
				t.Fatal(err)
			}
		}
	}
	scope, err := service.ResolveProjectScope(ctx, authenticated, "project-a")
	if err != nil {
		t.Fatalf("ResolveProjectScope(project-a) error = %v", err)
	}
	if !scope.Valid() || scope.Principal() != principal || scope.ProjectID() != "project-a" || len(scope.RoleIDs()) != 2 {
		t.Fatalf("scope = %#v, want both explicit project-a roles", scope)
	}
	if !scope.HasPermission("record.read") || !scope.HasPermission("audit.read") || scope.HasPermission("record.write") {
		t.Fatal("scope permissions do not match the union of assigned roles")
	}
	if _, err := service.ResolveProjectScope(ctx, authenticated, "project-b"); !errors.Is(err, ErrProjectAccessDenied) {
		t.Fatalf("ResolveProjectScope(unassigned project) error = %v", err)
	}
	if err := service.LogoutAccess(ctx, "", credentials.AccessToken); err != nil {
		t.Fatal(err)
	}
	if _, err := service.ResolveProjectScope(ctx, authenticated, "project-a"); !errors.Is(err, ErrInvalidCredentials) {
		t.Fatalf("ResolveProjectScope(revoked session) error = %v", err)
	}
}

func openAuthDB(t *testing.T) *sql.DB {
	t.Helper()
	db, err := nucleussqlite.Open(context.Background(), filepath.Join(t.TempDir(), "nucleus.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if err := nucleussqlite.Migrate(context.Background(), db); err != nil {
		t.Fatal(err)
	}
	return db
}

func newTestService(t *testing.T, db *sql.DB) *Service {
	t.Helper()
	manager, err := NewPasswordManager(PasswordParams{MemoryKiB: 8 * 1024, Iterations: 1, Threads: 1}, 1)
	if err != nil {
		t.Fatal(err)
	}
	service, err := NewService(dbx.New(db, dbx.SQLite), manager)
	if err != nil {
		t.Fatal(err)
	}
	return service
}

func issueBootstrapToken(t *testing.T, db *sql.DB) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "bootstrap.token")
	if _, err := bootstrap.Ensure(context.Background(), dbx.New(db, dbx.SQLite), path, time.Hour); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

func enrollTestOperator(t *testing.T, service *Service, db *sql.DB) identity.Principal {
	t.Helper()
	principal, err := service.EnrollOperator(context.Background(), issueBootstrapToken(t, db), "admin@example.test", "a long passphrase for tests")
	if err != nil {
		t.Fatal(err)
	}
	return principal
}

func assertCredentialHash(t *testing.T, ctx context.Context, db *sql.DB, query string, id, raw string) {
	t.Helper()
	var got []byte
	if err := db.QueryRowContext(ctx, query, id).Scan(&got); err != nil {
		t.Fatal(err)
	}
	want := sha256.Sum256([]byte(raw))
	if string(got) != string(want[:]) {
		t.Fatalf("credential hash = %x, want SHA-256", got)
	}
	if string(got) == raw {
		t.Fatal("database stored a raw credential")
	}
}

func containsSensitive(haystack string, values ...string) bool {
	for _, value := range values {
		if value != "" && strings.Contains(haystack, value) {
			return true
		}
	}
	return false
}
