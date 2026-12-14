package auth

import (
	"database/sql"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/k18labs/nucleus/internal/bootstrap"
	"github.com/k18labs/nucleus/internal/identity"
	"github.com/k18labs/nucleus/internal/persistence/dbx"
	"github.com/k18labs/nucleus/internal/persistence/testdb/engines"
)

const backendPassword = "a long test passphrase"

func newBackendAuth(t *testing.T, db *dbx.DB) *Service {
	t.Helper()
	manager, err := NewPasswordManager(PasswordParams{MemoryKiB: 8192, Iterations: 1, Threads: 1}, 2)
	if err != nil {
		t.Fatal(err)
	}
	service, err := NewService(db, manager)
	if err != nil {
		t.Fatal(err)
	}
	return service
}

func TestAuthBackendProjectUserLifecycle(t *testing.T) {
	engines.Run(t, func(t *testing.T, pool *sql.DB, dialect dbx.Dialect) {
		ctx := t.Context()
		db := dbx.New(pool, dialect)
		const first = "00000000-0000-4000-8000-000000000001"
		const other = "00000000-0000-4000-8000-000000000002"
		if _, err := db.ExecContext(ctx, "INSERT INTO projects(id,slug,name,status,created_at) VALUES (?, 'first', 'First', 'active', ?), (?, 'other', 'Other', 'active', ?)", first, formatAuthTime(time.Now()), other, formatAuthTime(time.Now())); err != nil {
			t.Fatal(err)
		}
		login := newBackendAuth(t, db)
		const email = "user@example.test"
		verification, err := login.RegisterUser(ctx, first, email, backendPassword)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := login.RegisterUser(ctx, first, email, backendPassword); !errors.Is(err, ErrRegistrationUnavailable) {
			t.Fatalf("duplicate registration error = %v", err)
		}
		if err := login.VerifyEmail(ctx, other, verification.Token); !errors.Is(err, ErrInvalidVerification) {
			t.Fatalf("cross-project verification error = %v", err)
		}
		if err := login.VerifyEmail(ctx, first, verification.Token); err != nil {
			t.Fatal(err)
		}
		const memberRole = "00000000-0000-4000-8000-000000000003"
		if _, err := db.ExecContext(ctx, `INSERT INTO roles(project_id,id,name,permissions_json,version) VALUES(?,?,'member','[]',1)`, first, memberRole); err != nil {
			t.Fatal(err)
		}
		if _, err := db.ExecContext(ctx, `INSERT INTO memberships(project_id,principal_type,principal_id,role_id,created_at) VALUES(?,'user',?,?,?)`, first, verification.UserID, memberRole, formatAuthTime(time.Now())); err != nil {
			t.Fatal(err)
		}
		credentials, err := login.AuthenticateUser(ctx, first, email, backendPassword)
		if err != nil {
			t.Fatal(err)
		}
		actor, err := login.ValidateAccess(ctx, credentials.AccessToken)
		if err != nil || actor.ProjectID() != first {
			t.Fatalf("project access scope = %q, %v", actor.ProjectID(), err)
		}
		combinedActor, projectScope, err := login.ValidateAccessAndResolveProjectScope(ctx, credentials.AccessToken, first)
		if err != nil || combinedActor.SessionID() != actor.SessionID() || !projectScope.Valid() || projectScope.ProjectID() != first {
			t.Fatalf("combined access and project scope = %#v, %#v, %v", combinedActor, projectScope, err)
		}
		if _, err := login.ResolveProjectScope(ctx, actor, other); !errors.Is(err, ErrProjectAccessDenied) {
			t.Fatalf("cross-project authorization error = %v", err)
		}
		if _, err := login.RefreshProject(ctx, other, credentials.RefreshToken); !errors.Is(err, ErrProjectAccessDenied) {
			t.Fatalf("cross-project refresh error = %v", err)
		}
		rotated, err := login.RefreshProject(ctx, first, credentials.RefreshToken)
		if err != nil {
			t.Fatal(err)
		}
		rotatedActor, err := login.ValidateAccess(ctx, rotated.AccessToken)
		if err != nil {
			t.Fatal(err)
		}
		if err := login.RequireRecentPassword(ctx, rotatedActor); !errors.Is(err, ErrRecentPasswordRequired) {
			t.Fatalf("password proof after rotation = %v", err)
		}
		if err := login.StepUp(ctx, rotatedActor, backendPassword); err != nil {
			t.Fatal(err)
		}
		if err := login.RequireRecentPassword(ctx, rotatedActor); err != nil {
			t.Fatal(err)
		}
		if err := login.LogoutBrowser(ctx, first, rotated.RefreshToken); err != nil {
			t.Fatal(err)
		}
		if _, err := login.ValidateAccess(ctx, rotated.AccessToken); !errors.Is(err, ErrInvalidCredentials) {
			t.Fatalf("access after logout error = %v", err)
		}
		var rows int
		if err := db.QueryRowContext(ctx, "SELECT count(*) FROM audit_events WHERE project_id=? AND action IN ('auth.register','auth.verify_email','auth.login','auth.refresh','auth.logout') AND outcome='success'", first).Scan(&rows); err != nil || rows != 5 {
			t.Fatalf("successful project lifecycle audit events = %d, %v; want 5", rows, err)
		}
	})
}

func TestAuthBackendEnrollmentAndConcurrentRefresh(t *testing.T) {
	engines.Run(t, func(t *testing.T, pool *sql.DB, dialect dbx.Dialect) {
		ctx := t.Context()
		db := dbx.New(pool, dialect)
		login := newBackendAuth(t, db)
		now := time.Now().UTC().Truncate(time.Second).Add(123456789 * time.Nanosecond)
		login.now = func() time.Time { return now }
		path := filepath.Join(t.TempDir(), "bootstrap.token")
		if _, err := bootstrap.Ensure(ctx, db, path, time.Hour); err != nil {
			t.Fatal(err)
		}
		token, err := bootstrap.ReadEnrollmentToken(ctx, db, path)
		if err != nil {
			t.Fatal(err)
		}
		const email = "operator@example.test"
		if _, err := login.EnrollOperator(ctx, token, email, backendPassword); err != nil {
			t.Fatal(err)
		}
		if _, err := login.EnrollOperator(ctx, token, email, backendPassword); !errors.Is(err, ErrInvalidEnrollment) {
			t.Fatalf("reused enrollment error = %v", err)
		}
		credentials, err := authenticateOperatorForTest(t, ctx, login, email, backendPassword)
		if err != nil {
			t.Fatal(err)
		}
		actor, err := login.ValidateAccess(ctx, credentials.AccessToken)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := login.ResolvePlatformScope(ctx, actor); err != nil {
			t.Fatal(err)
		}
		browser, err := login.ProbeBrowserSession(ctx, credentials.AccessToken, credentials.RefreshToken)
		if err != nil || browser.ID != credentials.SessionID || !browser.AccessCurrent || !browser.RecentPassword {
			t.Fatalf("current operator browser session = %+v, %v", browser, err)
		}
		auditor, err := login.AddOperator(ctx, actor, identity.PlatformRoleAuditor, "auditor@example.test", backendPassword)
		if err != nil {
			t.Fatal(err)
		}
		if err := login.DisableOperator(ctx, actor, auditor.ID()); err != nil {
			t.Fatal(err)
		}
		if _, err := login.AuthenticateOperator(ctx, "auditor@example.test", backendPassword); !errors.Is(err, ErrInvalidCredentials) {
			t.Fatalf("disabled operator authentication error = %v", err)
		}
		type result struct {
			credentials Credentials
			err         error
		}
		start := make(chan struct{})
		results := make(chan result, 2)
		for _, service := range []*Service{login, newBackendAuth(t, db)} {
			go func() {
				<-start
				c, err := service.RefreshOperator(ctx, credentials.RefreshToken)
				results <- result{c, err}
			}()
		}
		close(start)
		var winner Credentials
		var successes, rejected int
		for range 2 {
			outcome := <-results
			switch {
			case outcome.err == nil:
				successes++
				winner = outcome.credentials
			case errors.Is(outcome.err, ErrInvalidCredentials):
				rejected++
			default:
				t.Fatalf("concurrent refresh: %v", outcome.err)
			}
		}
		if successes != 1 || rejected != 1 {
			t.Fatalf("refresh successes = %d, rejected = %d; want one of each", successes, rejected)
		}
		if _, err := login.ValidateAccess(ctx, winner.AccessToken); !errors.Is(err, ErrInvalidCredentials) {
			t.Fatalf("refresh replay did not revoke the family: %v", err)
		}
	})
}

func TestAuthBackendWrongProjectDoesNotReadSessionState(t *testing.T) {
	engines.Run(t, func(t *testing.T, pool *sql.DB, dialect dbx.Dialect) {
		ctx := t.Context()
		db := dbx.New(pool, dialect)
		const project = "00000000-0000-4000-8000-000000000001"
		const other = "00000000-0000-4000-8000-000000000002"
		if _, err := db.ExecContext(ctx, "INSERT INTO projects(id,slug,name,status,created_at) VALUES (?, 'first', 'First', 'active', ?), (?, 'other', 'Other', 'active', ?)", project, formatAuthTime(time.Now()), other, formatAuthTime(time.Now())); err != nil {
			t.Fatal(err)
		}
		login := newBackendAuth(t, db)
		const email = "isolated@example.test"
		challenge, err := login.RegisterUser(ctx, project, email, backendPassword)
		if err != nil {
			t.Fatal(err)
		}
		if err := login.VerifyEmail(ctx, project, challenge.Token); err != nil {
			t.Fatal(err)
		}
		credentials, err := login.AuthenticateUser(ctx, project, email, backendPassword)
		if err != nil {
			t.Fatal(err)
		}

		// A mismatched credential may reveal only its scope. Make reads of
		// project principal details fail without changing the hash or scope.
		if _, err := db.ExecContext(ctx, "ALTER TABLE sessions RENAME TO fixture_sessions"); err != nil {
			t.Fatal(err)
		}
		projectPrincipal := "CASE WHEN project_id IS NOT NULL THEN json_extract(principal_id, '$') ELSE principal_id END"
		if dialect == dbx.Postgres {
			projectPrincipal = "CAST(CASE WHEN project_id IS NOT NULL THEN 'blocked' ELSE principal_id::text END AS uuid)"
		}
		if _, err := db.ExecContext(ctx, "CREATE VIEW sessions AS SELECT id,family_id,principal_type,project_id,access_hash,refresh_hash,access_expires_at,expires_at,revoked_at,"+projectPrincipal+" AS principal_id FROM fixture_sessions"); err != nil {
			t.Fatal(err)
		}
		if _, err := login.RefreshProject(ctx, other, credentials.RefreshToken); !errors.Is(err, ErrProjectAccessDenied) {
			t.Errorf("cross-project refresh = %v; want ErrProjectAccessDenied", err)
		}
		if _, err := login.RefreshOperator(ctx, credentials.RefreshToken); !errors.Is(err, ErrInvalidCredentials) {
			t.Errorf("project refresh on platform = %v; want ErrInvalidCredentials", err)
		}
		if err := login.LogoutAccess(ctx, other, credentials.AccessToken); !errors.Is(err, ErrProjectAccessDenied) {
			t.Errorf("cross-project access logout = %v; want ErrProjectAccessDenied", err)
		}
		if err := login.LogoutBrowser(ctx, other, credentials.RefreshToken); !errors.Is(err, ErrProjectAccessDenied) {
			t.Errorf("cross-project browser logout = %v; want ErrProjectAccessDenied", err)
		}
		unknown, _, err := newOpaqueCredential()
		if err != nil {
			t.Fatal(err)
		}
		if _, err := login.RefreshProject(ctx, other, unknown); !errors.Is(err, ErrInvalidCredentials) {
			t.Errorf("unknown refresh = %v; want ErrInvalidCredentials", err)
		}
		if err := login.LogoutAccess(ctx, other, unknown); !errors.Is(err, ErrInvalidCredentials) {
			t.Errorf("unknown access logout = %v; want ErrInvalidCredentials", err)
		}
		if err := login.LogoutBrowser(ctx, other, unknown); err != nil {
			t.Errorf("unknown browser logout = %v; want success", err)
		}
	})
}
