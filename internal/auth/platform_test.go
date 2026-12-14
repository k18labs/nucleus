package auth

import (
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/k18labs/nucleus/internal/identity"
	nucleussqlite "github.com/k18labs/nucleus/internal/persistence/sqlite"
)

func TestEnrollmentAcceptsOnlyTheFirstOperatorAcrossDatabaseHandles(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "nucleus.db")
	first, err := nucleussqlite.Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	defer first.Close()
	if err := nucleussqlite.Migrate(ctx, first); err != nil {
		t.Fatal(err)
	}
	second, err := nucleussqlite.Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	defer second.Close()
	firstToken := issueBootstrapToken(t, first)
	// A legacy installation can contain multiple compatible unspent rows.
	secondToken, hash, err := newOpaqueCredential()
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	if _, err := first.ExecContext(ctx, `INSERT INTO bootstrap_tokens(token_hash, created_at, expires_at) VALUES (?, ?, ?)`, hash[:], formatAuthTime(now), formatAuthTime(now.Add(time.Hour))); err != nil {
		t.Fatal(err)
	}
	services := []*Service{newTestService(t, first), newTestService(t, second)}
	type attempt struct {
		index int
		err   error
	}
	start := make(chan struct{})
	outcomes := make(chan attempt, 2)
	tokens := []string{firstToken, secondToken}
	emails := []string{"one@example.test", "two@example.test"}
	for i, service := range services {
		go func() {
			<-start
			_, err := service.EnrollOperator(ctx, tokens[i], emails[i], "a long test password")
			outcomes <- attempt{i, err}
		}()
	}
	close(start)
	failed := -1
	for range 2 {
		outcome := <-outcomes
		if errors.Is(outcome.err, ErrInvalidEnrollment) {
			failed = outcome.index
		} else if outcome.err != nil {
			t.Fatalf("concurrent enrollment: %v", outcome.err)
		}
	}
	var count int
	if err := first.QueryRowContext(ctx, "SELECT count(*) FROM operators").Scan(&count); err != nil {
		t.Fatal(err)
	}
	if count != 1 || failed < 0 {
		t.Fatalf("concurrent enrollment created %d operators, want one", count)
	}
	if _, err := services[failed].EnrollOperator(ctx, tokens[failed], emails[failed], "a long test password"); !errors.Is(err, ErrInvalidEnrollment) {
		t.Fatalf("repeat enrollment: %v", err)
	}
}

func TestPlatformScopeUsesLiveRoleAndNoImplicitProjectMembership(t *testing.T) {
	ctx := t.Context()
	db := openAuthDB(t)
	service := newTestService(t, db)
	operator := enrollTestOperator(t, service, db)
	session, err := authenticateOperatorForTest(t, ctx, service, "admin@example.test", "a long passphrase for tests")
	if err != nil {
		t.Fatal(err)
	}
	authenticated, err := service.ValidateAccess(ctx, session.AccessToken)
	if err != nil {
		t.Fatal(err)
	}
	scope, err := service.ResolvePlatformScope(ctx, authenticated)
	if err != nil || scope.Role() != "operator" || !scope.HasPermission("project.create") || !scope.HasPermission("project.adopt") || !scope.HasPermission("operator.manage") {
		t.Fatalf("first operator scope = %v, error = %v", scope.Role(), err)
	}
	auditor, err := service.AddOperator(ctx, authenticated, identity.PlatformRoleAuditor, "audit@example.test", "a second long test password")
	if err != nil {
		t.Fatal(err)
	}
	auditorSession, err := authenticateOperatorForTest(t, ctx, service, "audit@example.test", "a second long test password")
	if err != nil {
		t.Fatal(err)
	}
	auditorAuth, err := service.ValidateAccess(ctx, auditorSession.AccessToken)
	if err != nil {
		t.Fatal(err)
	}
	auditScope, err := service.ResolvePlatformScope(ctx, auditorAuth)
	if err != nil || auditScope.Role() != "auditor" || !auditScope.HasPermission("audit.read") || !auditScope.HasPermission("health.read") {
		t.Fatalf("auditor scope = %v, error = %v", auditScope.Role(), err)
	}
	for _, permission := range []string{"project.create", "project.adopt", "operator.manage", "anything-else"} {
		if auditScope.HasPermission(permission) {
			t.Errorf("auditor has %q", permission)
		}
	}
	if _, err := service.AddOperator(ctx, auditorAuth, identity.PlatformRoleOperator, "denied@example.test", "a second long test password"); !errors.Is(err, ErrPlatformAccessDenied) {
		t.Fatalf("auditor add: %v", err)
	}
	if err := service.DisableOperator(ctx, auditorAuth, operator.ID()); !errors.Is(err, ErrPlatformAccessDenied) {
		t.Fatalf("auditor disable: %v", err)
	}
	createTestProject(t, db, "alpha")
	if _, err := service.ResolveProjectScope(ctx, authenticated, "alpha"); !errors.Is(err, ErrProjectAccessDenied) {
		t.Fatalf("implicit project membership: %v", err)
	}
	if _, err := db.ExecContext(ctx, "UPDATE operators SET platform_role='auditor' WHERE id=?", operator.ID()); err != nil {
		t.Fatal(err)
	}
	updated, err := service.ResolvePlatformScope(ctx, authenticated)
	if err != nil || updated.Role() != "auditor" || updated.HasPermission("operator.manage") {
		t.Fatalf("role change was ignored: %v, %v", updated.Role(), err)
	}
	if err := service.DisableOperator(ctx, authenticated, auditor.ID()); !errors.Is(err, ErrPlatformAccessDenied) {
		t.Fatalf("stale operator scope still disables accounts: %v", err)
	}
	if _, err := db.ExecContext(ctx, "UPDATE operators SET status='disabled' WHERE id=?", auditor.ID()); err != nil {
		t.Fatal(err)
	}
	if _, err := service.ResolvePlatformScope(ctx, auditorAuth); !errors.Is(err, ErrInvalidCredentials) {
		t.Fatalf("disabled auditor scope: %v", err)
	}
	var changes int
	if err := db.QueryRowContext(ctx, `SELECT count(*) FROM audit_events WHERE action = 'operator.add' AND actor_id = ? AND target_id = ? AND project_id IS NULL`, operator.ID(), auditor.ID()).Scan(&changes); err != nil || changes != 1 {
		t.Fatalf("operator add audit entries = %d, %v", changes, err)
	}
}

func TestRefreshOperatorRejectsProjectCredentialsBeforeReplayHandling(t *testing.T) {
	ctx := t.Context()
	db := openAuthDB(t)
	service := newTestService(t, db)
	createTestProject(t, db, "alpha")
	challenge, err := service.RegisterUser(ctx, "alpha", "reader@example.test", "a long test password")
	if err != nil {
		t.Fatal(err)
	}
	if err := service.VerifyEmail(ctx, "alpha", challenge.Token); err != nil {
		t.Fatal(err)
	}
	user, err := service.AuthenticateUser(ctx, "alpha", "reader@example.test", "a long test password")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := service.RefreshOperator(ctx, user.RefreshToken); !errors.Is(err, ErrInvalidCredentials) {
		t.Fatalf("operator refresh accepted a live project user credential: %v", err)
	}
	rotatedUser, err := service.RefreshProject(ctx, "alpha", user.RefreshToken)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := service.RefreshOperator(ctx, user.RefreshToken); !errors.Is(err, ErrInvalidCredentials) {
		t.Fatalf("operator refresh accepted a consumed project user credential: %v", err)
	}
	if _, err := service.ValidateAccess(ctx, rotatedUser.AccessToken); err != nil {
		t.Fatalf("cross-boundary replay revoked project user session: %v", err)
	}
	enrollTestOperator(t, service, db)
	operator, err := authenticateOperatorForTest(t, ctx, service, "admin@example.test", "a long passphrase for tests")
	if err != nil {
		t.Fatal(err)
	}
	rotated, err := service.RefreshOperator(ctx, operator.RefreshToken)
	if err != nil || rotated.Principal.Type() != identity.PrincipalOperator || rotated.ProjectID != "" {
		t.Fatalf("operator refresh did not rotate an operator session: %v", err)
	}
	if _, err := service.RefreshOperator(ctx, operator.RefreshToken); !errors.Is(err, ErrInvalidCredentials) {
		t.Fatalf("operator replay: %v", err)
	}
	if _, err := service.ValidateAccess(ctx, rotated.AccessToken); !errors.Is(err, ErrInvalidCredentials) {
		t.Fatalf("operator replay left the rotated session live: %v", err)
	}
}
