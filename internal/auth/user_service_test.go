package auth

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/k18labs/nucleus/internal/identity"
	"github.com/k18labs/nucleus/internal/persistence/dbx"
)

func TestProjectUserPasswordProofUsesTimeOfVerification(t *testing.T) {
	ctx := t.Context()
	db := openAuthDB(t)
	initial := newTestService(t, db)
	const projectID, email, password = "project-a", "reader@example.test", "a long passphrase for tests"
	createTestProject(t, db, projectID)
	challenge, err := initial.RegisterUser(ctx, projectID, email, password)
	if err != nil {
		t.Fatal(err)
	}
	if err := initial.VerifyEmail(ctx, projectID, challenge.Token); err != nil {
		t.Fatal(err)
	}
	passwords, err := NewPasswordManager(PasswordParams{MemoryKiB: 8192, Iterations: 2, Threads: 1}, 1)
	if err != nil {
		t.Fatal(err)
	}
	service, err := NewService(dbx.New(db, dbx.SQLite), passwords)
	if err != nil {
		t.Fatal(err)
	}
	verifiedAt := time.Now().UTC()
	createdAt := verifiedAt.Add(6 * time.Minute)
	var clockReads int
	service.now = func() time.Time {
		clockReads++
		if clockReads == 1 {
			return verifiedAt
		}
		return createdAt
	}
	credentials, err := service.AuthenticateUser(ctx, projectID, email, password)
	if err != nil {
		t.Fatal(err)
	}
	var proof sql.NullString
	var creation, passwordHash string
	if err := db.QueryRowContext(ctx, `SELECT s.password_verified_at,s.created_at,u.password_hash
		FROM sessions s JOIN users u ON u.project_id = s.project_id AND u.id = s.principal_id
		WHERE s.project_id = ? AND s.id = ?`, projectID, credentials.SessionID).Scan(&proof, &creation, &passwordHash); err != nil {
		t.Fatal(err)
	}
	if proof.String != formatAuthTime(verifiedAt) || creation != formatAuthTime(createdAt) {
		t.Fatalf("stored proof %v and creation %q do not match verification and session creation times", proof, creation)
	}
	if needsRehash, err := passwords.NeedsRehash(passwordHash); err != nil || needsRehash {
		t.Fatalf("password hash was not upgraded: needsRehash=%t, err=%v", needsRehash, err)
	}
}

func TestProjectUserRegistrationVerificationAndProjectBoundSession(t *testing.T) {
	ctx := context.Background()
	db := openAuthDB(t)
	service := newTestService(t, db)
	createTestProject(t, db, "project-a")
	createTestProject(t, db, "project-b")
	challenge, err := service.RegisterUser(ctx, "project-a", "User@Example.test", "a long user password for tests")
	if err != nil {
		t.Fatalf("RegisterUser() error = %v", err)
	}
	if challenge.Token == "" || challenge.UserID == "" || !challenge.ExpiresAt.After(time.Now()) {
		t.Fatalf("RegisterUser() challenge = %#v", challenge)
	}
	var status string
	var verified sql.NullString
	if err := db.QueryRowContext(ctx, `SELECT status, verified_at FROM users WHERE project_id = ? AND id = ?`, "project-a", challenge.UserID).Scan(&status, &verified); err != nil {
		t.Fatal(err)
	}
	if status != "pending" || verified.Valid {
		t.Fatalf("new user status/verification = %q/%v, want pending/unverified", status, verified)
	}
	var storedHash []byte
	if err := db.QueryRowContext(ctx, `SELECT token_hash FROM challenges WHERE project_id = ? AND id = ?`, "project-a", challenge.ID).Scan(&storedHash); err != nil {
		t.Fatal(err)
	}
	wantHash := sha256.Sum256([]byte(challenge.Token))
	if string(storedHash) != string(wantHash[:]) || string(storedHash) == challenge.Token {
		t.Fatal("database did not store only the verification-token hash")
	}
	if _, err := service.AuthenticateUser(ctx, "project-a", "user@example.test", "a long user password for tests"); !errors.Is(err, ErrInvalidCredentials) {
		t.Fatalf("AuthenticateUser(unverified) error = %v", err)
	}
	if err := service.VerifyEmail(ctx, "project-a", challenge.Token); err != nil {
		t.Fatalf("VerifyEmail() error = %v", err)
	}
	if err := service.VerifyEmail(ctx, "project-a", challenge.Token); !errors.Is(err, ErrInvalidVerification) {
		t.Fatalf("VerifyEmail(reuse) error = %v", err)
	}
	credentials, err := service.AuthenticateUser(ctx, "project-a", "user@example.test", "a long user password for tests")
	if err != nil {
		t.Fatalf("AuthenticateUser() error = %v", err)
	}
	authenticated, err := service.ValidateAccess(ctx, credentials.AccessToken)
	if err != nil || authenticated.Principal().Type() != identity.PrincipalUser || authenticated.ProjectID() != "project-a" {
		t.Fatalf("ValidateAccess(user) = %#v, %v", authenticated, err)
	}
	if _, err := service.AuthenticateUser(ctx, "project-b", "user@example.test", "a long user password for tests"); !errors.Is(err, ErrInvalidCredentials) {
		t.Fatalf("AuthenticateUser(other project) error = %v", err)
	}
	if _, err := service.ResolveProjectScope(ctx, authenticated, "project-b"); !errors.Is(err, ErrProjectAccessDenied) {
		t.Fatalf("ResolveProjectScope(other project) error = %v", err)
	}
	rotated, err := service.Refresh(ctx, credentials.RefreshToken)
	if err != nil {
		t.Fatalf("Refresh(user) error = %v", err)
	}
	for _, other := range []string{"project-b", ""} {
		if err := service.LogoutAccess(ctx, other, rotated.AccessToken); !errors.Is(err, ErrProjectAccessDenied) {
			t.Fatalf("logout through wrong scope %q = %v", other, err)
		}
	}
	if err := service.LogoutAccess(ctx, "project-a", rotated.AccessToken); err != nil {
		t.Fatal(err)
	}
	if _, err := service.ValidateAccess(ctx, rotated.AccessToken); !errors.Is(err, ErrInvalidCredentials) {
		t.Fatalf("logged-out access: %v", err)
	}
	if _, err := service.RefreshProject(ctx, "project-a", rotated.RefreshToken); !errors.Is(err, ErrInvalidCredentials) {
		t.Fatalf("logged-out refresh: %v", err)
	}
	var auditCount int
	if err := db.QueryRowContext(ctx, `SELECT count(*) FROM audit_events WHERE project_id = 'project-a' AND action IN ('auth.register','auth.verify_email','auth.login')`).Scan(&auditCount); err != nil {
		t.Fatal(err)
	}
	if auditCount != 5 {
		t.Fatalf("project auth audit count = %d, want 5 including failed unverified and cross-project logins", auditCount)
	}
}

func TestRegistrationChallengeExpiry(t *testing.T) {
	ctx := context.Background()
	db := openAuthDB(t)
	service := newTestService(t, db)
	createTestProject(t, db, "project-a")
	challenge, err := service.RegisterUser(ctx, "project-a", "reader@example.test", "a long user password for tests")
	if err != nil {
		t.Fatal(err)
	}
	service.now = func() time.Time { return challenge.ExpiresAt.Add(time.Second) }
	if err := service.VerifyEmail(ctx, "project-a", challenge.Token); !errors.Is(err, ErrInvalidVerification) {
		t.Fatalf("VerifyEmail(expired) error = %v", err)
	}
	var verified sql.NullString
	if err := db.QueryRowContext(ctx, `SELECT verified_at FROM users WHERE project_id = ? AND id = ?`, "project-a", challenge.UserID).Scan(&verified); err != nil || verified.Valid {
		t.Fatalf("expired challenge verified user: %v, %v", verified, err)
	}
}

func TestRoleAssignmentBuildsScopedUserAuthority(t *testing.T) {
	ctx := context.Background()
	db := openAuthDB(t)
	service := newTestService(t, db)
	createTestProject(t, db, "project-a")
	challenge, err := service.RegisterUser(ctx, "project-a", "reader@example.test", "a long user password for tests")
	if err != nil {
		t.Fatal(err)
	}
	if err := service.VerifyEmail(ctx, "project-a", challenge.Token); err != nil {
		t.Fatal(err)
	}
	operator := enrollTestOperator(t, service, db)
	adminCredentials, err := authenticateOperatorForTest(t, ctx, service, "admin@example.test", "a long passphrase for tests")
	if err != nil {
		t.Fatal(err)
	}
	adminAuth, err := service.ValidateAccess(ctx, adminCredentials.AccessToken)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO roles(project_id,id,name,permissions_json,version) VALUES('project-a','role-admin','admin','["membership.manage"]',1)`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO memberships(project_id,principal_type,principal_id,role_id,created_at) VALUES('project-a','operator',?,?,?)`, operator.ID(), "role-admin", formatAuthTime(time.Now())); err != nil {
		t.Fatal(err)
	}
	adminScope, err := service.ResolveProjectScope(ctx, adminAuth, "project-a")
	if err != nil {
		t.Fatal(err)
	}
	if err := service.AssignRole(ctx, adminScope, identity.PrincipalUser, challenge.UserID, "role-reader"); err == nil {
		t.Fatal("AssignRole succeeded for a missing role")
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO roles(project_id,id,name,permissions_json,version) VALUES('project-a','role-reader','reader','["record.read"]',1)`); err != nil {
		t.Fatal(err)
	}
	if err := service.AssignRole(ctx, adminScope, identity.PrincipalUser, challenge.UserID, "role-reader"); err != nil {
		t.Fatalf("AssignRole() error = %v", err)
	}
	userCredentials, err := service.AuthenticateUser(ctx, "project-a", "reader@example.test", "a long user password for tests")
	if err != nil {
		t.Fatal(err)
	}
	userAuth, err := service.ValidateAccess(ctx, userCredentials.AccessToken)
	if err != nil {
		t.Fatal(err)
	}
	userScope, err := service.ResolveProjectScope(ctx, userAuth, "project-a")
	if err != nil || !userScope.HasPermission("record.read") {
		t.Fatalf("ResolveProjectScope(user) = %#v, %v", userScope, err)
	}
}

func TestResolveProjectScopeBoundsRoleAndPermissionCounts(t *testing.T) {
	for _, test := range []struct {
		name            string
		roleCount       int
		permissionsEach int
	}{
		{name: "role count", roleCount: maxRoleMemberships + 1, permissionsEach: 1},
		{name: "aggregate permissions", roleCount: maxRoleMemberships, permissionsEach: maxScopePermissions/maxRoleMemberships + 1},
	} {
		t.Run(test.name, func(t *testing.T) {
			ctx := context.Background()
			db := openAuthDB(t)
			service := newTestService(t, db)
			createTestProject(t, db, "project-a")
			challenge, err := service.RegisterUser(ctx, "project-a", "scope@example.test", "a long user password for tests")
			if err != nil {
				t.Fatal(err)
			}
			if err := service.VerifyEmail(ctx, "project-a", challenge.Token); err != nil {
				t.Fatal(err)
			}
			credentials, err := service.AuthenticateUser(ctx, "project-a", "scope@example.test", "a long user password for tests")
			if err != nil {
				t.Fatal(err)
			}
			authenticated, err := service.ValidateAccess(ctx, credentials.AccessToken)
			if err != nil {
				t.Fatal(err)
			}
			for roleIndex := 0; roleIndex < test.roleCount; roleIndex++ {
				permissions := make([]string, 0, test.permissionsEach)
				for permissionIndex := 0; permissionIndex < test.permissionsEach; permissionIndex++ {
					permissions = append(permissions, fmt.Sprintf("resource.%03d.%03d", roleIndex, permissionIndex))
				}
				encoded, err := json.Marshal(permissions)
				if err != nil {
					t.Fatal(err)
				}
				roleID := fmt.Sprintf("role-%03d", roleIndex)
				if _, err := db.ExecContext(ctx, `INSERT INTO roles(project_id,id,name,permissions_json,version) VALUES(?,?,?,?,1)`, "project-a", roleID, roleID, string(encoded)); err != nil {
					t.Fatal(err)
				}
				if _, err := db.ExecContext(ctx, `INSERT INTO memberships(project_id,principal_type,principal_id,role_id,created_at) VALUES('project-a','user',?,?,?)`, challenge.UserID, roleID, formatAuthTime(time.Now())); err != nil {
					t.Fatal(err)
				}
			}
			if _, err := service.ResolveProjectScope(ctx, authenticated, "project-a"); err == nil {
				t.Fatal("ResolveProjectScope accepted inputs above configured bounds")
			}
		})
	}
}

func TestResolveProjectScopeReflectsMembershipAndRoleChanges(t *testing.T) {
	ctx := context.Background()
	db := openAuthDB(t)
	service := newTestService(t, db)
	createTestProject(t, db, "project-a")
	challenge, err := service.RegisterUser(ctx, "project-a", "changing@example.test", "a long user password for tests")
	if err != nil {
		t.Fatal(err)
	}
	if err := service.VerifyEmail(ctx, "project-a", challenge.Token); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO roles(project_id,id,name,permissions_json,version) VALUES('project-a','role-reader','reader','["record.read"]',1)`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO memberships(project_id,principal_type,principal_id,role_id,created_at) VALUES('project-a','user',?,'role-reader',?)`, challenge.UserID, formatAuthTime(time.Now())); err != nil {
		t.Fatal(err)
	}
	credentials, err := service.AuthenticateUser(ctx, "project-a", "changing@example.test", "a long user password for tests")
	if err != nil {
		t.Fatal(err)
	}
	authenticated, err := service.ValidateAccess(ctx, credentials.AccessToken)
	if err != nil {
		t.Fatal(err)
	}
	combinedPrincipal, combinedScope, err := service.ValidateAccessAndResolveProjectScope(ctx, credentials.AccessToken, "project-a")
	if err != nil || combinedPrincipal.SessionID() != authenticated.SessionID() || !combinedScope.HasPermission("record.read") {
		t.Fatalf("combined access and scope = %#v, %#v, %v", combinedPrincipal, combinedScope, err)
	}
	scope, err := service.ResolveProjectScope(ctx, authenticated, "project-a")
	if err != nil || !scope.HasPermission("record.read") {
		t.Fatalf("initial project scope = %#v, %v", scope, err)
	}
	if _, err := db.ExecContext(ctx, `UPDATE roles SET permissions_json = '[]', version = version + 1 WHERE project_id = 'project-a' AND id = 'role-reader'`); err != nil {
		t.Fatal(err)
	}
	scope, err = service.ResolveProjectScope(ctx, authenticated, "project-a")
	if err != nil || scope.HasPermission("record.read") {
		t.Fatalf("scope after role version change = %#v, %v; stale permission retained", scope, err)
	}
	_, combinedScope, err = service.ValidateAccessAndResolveProjectScope(ctx, credentials.AccessToken, "project-a")
	if err != nil || combinedScope.HasPermission("record.read") {
		t.Fatalf("combined scope after role version change = %#v, %v; stale permission retained", combinedScope, err)
	}
	if _, err := db.ExecContext(ctx, `DELETE FROM memberships WHERE project_id = 'project-a' AND principal_id = ?`, challenge.UserID); err != nil {
		t.Fatal(err)
	}
	if _, err := service.ResolveProjectScope(ctx, authenticated, "project-a"); !errors.Is(err, ErrProjectAccessDenied) {
		t.Fatalf("ResolveProjectScope after membership removal = %v, want denial", err)
	}
	if _, _, err := service.ValidateAccessAndResolveProjectScope(ctx, credentials.AccessToken, "project-a"); !errors.Is(err, ErrProjectAccessDenied) {
		t.Fatalf("combined scope after membership removal = %v, want denial", err)
	}
	if err := service.LogoutAccess(ctx, "project-a", credentials.AccessToken); err != nil {
		t.Fatal(err)
	}
	if _, _, err := service.ValidateAccessAndResolveProjectScope(ctx, credentials.AccessToken, "project-a"); !errors.Is(err, ErrInvalidCredentials) {
		t.Fatalf("combined scope after session revocation = %v, want invalid credentials", err)
	}
}

func createTestProject(t *testing.T, db *sql.DB, id string) {
	t.Helper()
	if _, err := db.Exec(`INSERT INTO projects(id,slug,name,status,created_at) VALUES(?,?,?,'active',?)`, id, id, id, formatAuthTime(time.Now())); err != nil {
		t.Fatal(err)
	}
}

func TestProjectRefreshReplayRevokesOnlyOwningProjectFamily(t *testing.T) {
	ctx := t.Context()
	db := openAuthDB(t)
	auth := newTestService(t, db)
	var sessions []Credentials
	for _, project := range []string{"alpha", "beta"} {
		createTestProject(t, db, project)
		challenge, err := auth.RegisterUser(ctx, project, "reader@example.test", "a long test password")
		if err != nil {
			t.Fatal(err)
		}
		if err := auth.VerifyEmail(ctx, project, challenge.Token); err != nil {
			t.Fatal(err)
		}
		// Principal IDs are also project-local and can coincide.
		if _, err := db.ExecContext(ctx, "UPDATE users SET id='reader' WHERE project_id=? AND id=?", project, challenge.UserID); err != nil {
			t.Fatal(err)
		}
		c, err := auth.AuthenticateUser(ctx, project, "reader@example.test", "a long test password")
		if err != nil {
			t.Fatal(err)
		}
		sessions = append(sessions, c)
	}
	// The schema permits family IDs to coincide between projects.
	for _, query := range []string{"UPDATE sessions SET family_id=? WHERE id=?", "UPDATE session_refresh_tokens SET family_id=? WHERE session_id=?"} {
		if _, err := db.ExecContext(ctx, query, sessions[0].FamilyID, sessions[1].SessionID); err != nil {
			t.Fatal(err)
		}
	}
	rotated, err := auth.RefreshProject(ctx, "alpha", sessions[0].RefreshToken)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := auth.RefreshProject(ctx, "alpha", sessions[0].RefreshToken); !errors.Is(err, ErrInvalidCredentials) {
		t.Fatalf("replay: %v", err)
	}
	if _, err := auth.ValidateAccess(ctx, rotated.AccessToken); !errors.Is(err, ErrInvalidCredentials) {
		t.Fatalf("owner family remained live: %v", err)
	}
	if _, err := auth.RefreshProject(ctx, "beta", sessions[1].RefreshToken); err != nil {
		t.Fatalf("other project lost its session: %v", err)
	}
}
