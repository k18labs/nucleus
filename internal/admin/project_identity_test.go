package admin_test

import (
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"testing"

	"github.com/k18labs/nucleus/internal/admin"
	"github.com/k18labs/nucleus/internal/audit"
	"github.com/k18labs/nucleus/internal/auth"
	"github.com/k18labs/nucleus/internal/identity"
	"github.com/k18labs/nucleus/internal/persistence/dbx"
)

const invitedPassword = "the invited user's own test passphrase"

func TestProjectInvitationRequiresManagementAndVerifiedUserChoosesPassword(t *testing.T) {
	db, service, login, owner, _ := prepareProjectIdentity(t)
	other := newProject(t, db, "unrelated")
	const request = "00000000-0000-4000-8000-000000000001"
	ctx := audit.WithRequestID(t.Context(), request)
	if _, err := service.CreateInvitation(ctx, identity.ProjectScope{}, "reader@example.test"); !errors.Is(err, admin.ErrDenied) {
		t.Fatalf("invite without project scope: %v", err)
	}
	invitation, err := service.CreateInvitation(ctx, owner, "Reader@Example.test")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := service.CreateInvitation(ctx, owner, "reader@example.test"); !errors.Is(err, auth.ErrInvitationUnavailable) {
		t.Fatalf("duplicate invite: %v", err)
	}
	var status string
	var passwordHash sql.NullString
	var storedHash []byte
	if err := db.QueryRowContext(ctx, `SELECT u.status,u.password_hash,c.token_hash FROM users u
		JOIN challenges c ON c.project_id = u.project_id AND c.id = u.id
		WHERE u.project_id = ? AND u.id = ?`, owner.ProjectID(), invitation.UserID).Scan(&status, &passwordHash, &storedHash); err != nil {
		t.Fatal(err)
	}
	tokenHash := sha256.Sum256([]byte(invitation.Token))
	if status != "pending" || passwordHash.Valid || string(storedHash) != string(tokenHash[:]) {
		t.Fatalf("invitation persisted status=%q, password present=%t, valid digest=%t", status, passwordHash.Valid, string(storedHash) == string(tokenHash[:]))
	}
	if _, err := login.AuthenticateUser(ctx, owner.ProjectID(), "reader@example.test", invitedPassword); !errors.Is(err, auth.ErrInvalidCredentials) {
		t.Fatalf("login before completion: %v", err)
	}
	if err := service.GrantRole(ctx, owner, identity.PrincipalUser, invitation.UserID, "developer"); !errors.Is(err, admin.ErrNotFound) {
		t.Fatalf("grant to pending user: %v", err)
	}
	if err := login.VerifyEmail(ctx, owner.ProjectID(), invitation.Token); !errors.Is(err, auth.ErrInvalidVerification) {
		t.Fatalf("legacy verification accepted an invitation: %v", err)
	}
	if err := login.CompleteInvitation(ctx, other.ID, invitation.Token, invitedPassword); !errors.Is(err, auth.ErrInvalidVerification) {
		t.Fatalf("complete in another project: %v", err)
	}
	if err := login.CompleteInvitation(ctx, owner.ProjectID(), invitation.Token, "short"); err == nil {
		t.Fatal("invitation accepted a password outside the existing password rules")
	}
	if err := login.CompleteInvitation(ctx, owner.ProjectID(), invitation.Token, invitedPassword); err != nil {
		t.Fatal(err)
	}
	if err := login.CompleteInvitation(ctx, owner.ProjectID(), invitation.Token, "second valid passphrase"); !errors.Is(err, auth.ErrInvalidVerification) {
		t.Fatalf("replayed invitation: %v", err)
	}
	_, authenticated := loginProjectUser(t, login, owner.ProjectID(), "reader@example.test")
	if _, err := login.ResolveProjectScope(ctx, authenticated, owner.ProjectID()); !errors.Is(err, auth.ErrProjectAccessDenied) {
		t.Fatalf("invitation created implicit membership: %v", err)
	}
	for action, actor := range map[string]string{"user.invite": owner.Principal().ID(), "auth.complete_invitation": invitation.UserID} {
		var actorID sql.NullString
		var targetID, requestID string
		if err := db.QueryRowContext(ctx, `SELECT actor_id, target_id, request_id FROM audit_events
			WHERE project_id = ? AND action = ? AND outcome = 'success'`, owner.ProjectID(), action).Scan(&actorID, &targetID, &requestID); err != nil {
			t.Fatal(err)
		}
		if actorID.String != actor || targetID != invitation.UserID || requestID != request {
			t.Fatalf("%s audit actor=%v, target=%q, request=%q", action, actorID, targetID, requestID)
		}
	}
}

func TestConcurrentInvitationCompletionAcceptsOnePassword(t *testing.T) {
	_, service, login, owner, _ := prepareProjectIdentity(t)
	ctx := t.Context()
	const email = "waiting@example.test"
	invitation, err := service.CreateInvitation(ctx, owner, email)
	if err != nil {
		t.Fatal(err)
	}
	type attempt struct {
		password string
		err      error
	}
	start := make(chan struct{})
	results := make(chan attempt, 2)
	for _, password := range []string{invitedPassword, "another valid test password"} {
		go func() {
			<-start
			results <- attempt{password, login.CompleteInvitation(ctx, owner.ProjectID(), invitation.Token, password)}
		}()
	}
	close(start)
	first, second := <-results, <-results
	if first.err != nil {
		first, second = second, first
	}
	if first.err != nil || !errors.Is(second.err, auth.ErrInvalidVerification) {
		t.Fatalf("completion results = %v, %v", first.err, second.err)
	}
	if _, err := login.AuthenticateUser(ctx, owner.ProjectID(), email, first.password); err != nil {
		t.Fatalf("winning password failed: %v", err)
	}
	if _, err := login.AuthenticateUser(ctx, owner.ProjectID(), email, second.password); !errors.Is(err, auth.ErrInvalidCredentials) {
		t.Fatalf("losing password verification returned: %v", err)
	}
}

func TestProjectUserListCapsLimitAndContinuesAfterRemovedCursorRow(t *testing.T) {
	db, service, _, owner, _ := prepareProjectIdentity(t)
	ctx := t.Context()
	execSQL(t, db, `WITH RECURSIVE numbers(n) AS (VALUES(1) UNION ALL SELECT n+1 FROM numbers WHERE n < 201)
		INSERT INTO users(project_id,id,email_normalized,status,created_at)
		SELECT ?,printf('user-%03d',n),printf('user-%03d@example.test',n),'pending','2026-12-01T00:00:00Z' FROM numbers`, owner.ProjectID())
	page, err := service.ListUsers(ctx, owner, "", 9999)
	if err != nil || len(page.Items) != 200 || page.Next != "user-200" {
		t.Fatalf("large requested page returned %d users, next=%q, err=%v", len(page.Items), page.Next, err)
	}
	execSQL(t, db, "DELETE FROM users WHERE project_id = ? AND id = ?", owner.ProjectID(), page.Next)
	tail, err := service.ListUsers(ctx, owner, page.Next, 1)
	if err != nil || len(tail.Items) != 1 || tail.Items[0].ID != "user-201" || tail.Next != "" {
		t.Fatalf("page after removed cursor: %+v, %v", tail, err)
	}
	if page, err := service.ListUsers(ctx, owner, "", 0); err != nil || len(page.Items) != 50 || page.Next != "user-050" {
		t.Fatalf("default page returned %d users, next=%q, err=%v", len(page.Items), page.Next, err)
	}
}

func TestGrantRoleRejectsIncompatibleBuiltInPermissions(t *testing.T) {
	db, service, login, owner, _ := prepareProjectIdentity(t)
	ctx := t.Context()
	memberID := inviteProjectUser(t, service, login, owner, "recipient@example.test")
	execSQL(t, db, "UPDATE roles SET permissions_json = ? WHERE project_id = ? AND name = 'auditor'",
		`["audit.read","membership.manage"]`, owner.ProjectID())
	if err := service.GrantRole(ctx, owner, identity.PrincipalUser, memberID, "auditor"); !errors.Is(err, admin.ErrRoleConflict) {
		t.Fatalf("grant of auditor with incompatible stored permissions: %v", err)
	}
	var count int
	if err := db.QueryRowContext(ctx, `SELECT
		(SELECT count(*) FROM memberships WHERE project_id = ?1 AND principal_type = 'user' AND principal_id = ?2) +
		(SELECT count(*) FROM audit_events WHERE project_id = ?1 AND action = 'membership.assign' AND target_id = ?2)`,
		owner.ProjectID(), memberID).Scan(&count); err != nil || count != 0 {
		t.Fatalf("invalid grant left %d membership or audit rows: %v", count, err)
	}

	execSQL(t, db, "UPDATE roles SET id = 'legacy-auditor', permissions_json = ? WHERE project_id = ? AND name = 'auditor'",
		`["audit.read", "audit.read"]`, owner.ProjectID())
	if err := service.GrantRole(ctx, owner, identity.PrincipalUser, memberID, "auditor"); err != nil {
		t.Fatalf("compatible legacy auditor: %v", err)
	}
	var assignedID string
	if err := db.QueryRowContext(ctx, `SELECT role_id FROM memberships WHERE project_id = ? AND principal_type = 'user' AND principal_id = ?`,
		owner.ProjectID(), memberID).Scan(&assignedID); err != nil || assignedID != "legacy-auditor" {
		t.Fatalf("compatible legacy role assignment = %q, %v", assignedID, err)
	}
}

func TestProjectInvitationReissuesOnlyAnExpiredPendingChallenge(t *testing.T) {
	db, service, login, owner, _ := prepareProjectIdentity(t)
	ctx := t.Context()
	const email = "waiting@example.test"
	invitation, err := service.CreateInvitation(ctx, owner, email)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := service.CreateInvitation(ctx, owner, "Waiting@Example.test"); !errors.Is(err, auth.ErrInvitationUnavailable) {
		t.Fatalf("live duplicate invitation: %v", err)
	}

	expireProjectInvitation(t, db, owner.ProjectID(), invitation.ID)
	reissued, err := service.CreateInvitation(ctx, owner, email)
	if err != nil {
		t.Fatal(err)
	}
	if reissued.UserID != invitation.UserID || reissued.ID != invitation.ID || reissued.Token == invitation.Token {
		t.Fatal("reissue did not rotate the credential for the original pending user")
	}
	var auditActor string
	if err := db.QueryRowContext(ctx, `SELECT actor_id FROM audit_events
		WHERE project_id = ? AND action = 'user.invite.reissue' AND target_id = ? AND outcome = 'success'`,
		owner.ProjectID(), invitation.UserID).Scan(&auditActor); err != nil || auditActor != owner.Principal().ID() {
		t.Fatalf("reissue audit actor = %q, %v", auditActor, err)
	}
	if err := login.CompleteInvitation(ctx, owner.ProjectID(), invitation.Token, invitedPassword); !errors.Is(err, auth.ErrInvalidVerification) {
		t.Fatalf("old invitation after reissue: %v", err)
	}
	if err := login.CompleteInvitation(ctx, owner.ProjectID(), reissued.Token, invitedPassword); err != nil {
		t.Fatal(err)
	}
	if err := login.CompleteInvitation(ctx, owner.ProjectID(), reissued.Token, invitedPassword); !errors.Is(err, auth.ErrInvalidVerification) {
		t.Fatalf("replayed replacement invitation: %v", err)
	}
	expireProjectInvitation(t, db, owner.ProjectID(), reissued.ID)
	if _, err := service.CreateInvitation(ctx, owner, email); !errors.Is(err, auth.ErrInvitationUnavailable) {
		t.Fatalf("reissue for active account: %v", err)
	}
}

func TestProjectInvitationReissueRejectsDisabledAndLegacyRegistrationAccounts(t *testing.T) {
	db, service, login, owner, _ := prepareProjectIdentity(t)
	ctx := t.Context()
	const disabledEmail = "disabled-invite@example.test"
	disabled, err := service.CreateInvitation(ctx, owner, disabledEmail)
	if err != nil {
		t.Fatal(err)
	}
	if err := service.DisableUser(ctx, owner, disabled.UserID); err != nil {
		t.Fatal(err)
	}
	expireProjectInvitation(t, db, owner.ProjectID(), disabled.ID)
	if _, err := service.CreateInvitation(ctx, owner, disabledEmail); !errors.Is(err, auth.ErrInvitationUnavailable) {
		t.Fatalf("reissue for disabled account: %v", err)
	}

	const legacyEmail = "legacy-invite@example.test"
	legacy, err := login.RegisterUser(ctx, owner.ProjectID(), legacyEmail, invitedPassword)
	if err != nil {
		t.Fatal(err)
	}
	expireProjectInvitation(t, db, owner.ProjectID(), legacy.ID)
	if _, err := service.CreateInvitation(ctx, owner, legacyEmail); !errors.Is(err, auth.ErrInvitationUnavailable) {
		t.Fatalf("reissue for a pending legacy self-registration challenge: %v", err)
	}
}

func TestProjectInvitationReissueAuditFailurePreservesOriginalChallenge(t *testing.T) {
	db, service, _, owner, _ := prepareProjectIdentity(t)
	ctx := t.Context()
	const email = "original-invite@example.test"
	invitation, err := service.CreateInvitation(ctx, owner, email)
	if err != nil {
		t.Fatal(err)
	}
	expireProjectInvitation(t, db, owner.ProjectID(), invitation.ID)
	execSQL(t, db, `CREATE TRIGGER reject_reissue_audit BEFORE INSERT ON audit_events WHEN NEW.action = 'user.invite.reissue'
		BEGIN SELECT RAISE(ABORT, 'reissue audit failed'); END`)
	reissued, err := service.CreateInvitation(ctx, owner, email)
	if err == nil || !strings.Contains(err.Error(), "reissue audit failed") || reissued.Token != "" {
		t.Fatalf("reissue with failing audit returned credential=%t, err=%v", reissued.Token != "", err)
	}
	var storedHash []byte
	var expires string
	if err := db.QueryRowContext(ctx, `SELECT token_hash,expires_at FROM challenges WHERE project_id = ? AND id = ?`,
		owner.ProjectID(), invitation.ID).Scan(&storedHash, &expires); err != nil {
		t.Fatal(err)
	}
	wantHash := sha256.Sum256([]byte(invitation.Token))
	if string(storedHash) != string(wantHash[:]) || expires != expiredInvitationTime {
		t.Fatal("failed reissue changed the stored hash or expiry")
	}
	execSQL(t, db, "DROP TRIGGER reject_reissue_audit")
	if _, err := service.CreateInvitation(ctx, owner, email); err != nil {
		t.Fatalf("retry after reissue rollback: %v", err)
	}
}

const expiredInvitationTime = "2000-01-01T00:00:00.000000000Z"

func expireProjectInvitation(t *testing.T, db *sql.DB, projectID, challengeID string) {
	t.Helper()
	execSQL(t, db, "UPDATE challenges SET expires_at = ? WHERE project_id = ? AND id = ?", expiredInvitationTime, projectID, challengeID)
}

func TestProjectMembershipUsesCanonicalRoleNamesAndProtectsAnOwner(t *testing.T) {
	db, service, login, owner, _ := prepareProjectIdentity(t)
	ctx := t.Context()
	execSQL(t, db, "INSERT INTO roles VALUES (?, 'custom', 'custom', '[\"membership.manage\"]', 1)", owner.ProjectID())
	execSQL(t, db, "INSERT INTO roles VALUES (?, 'legacy-owner-id', 'legacy name', '[]', 1)", owner.ProjectID())
	execSQL(t, db, "UPDATE roles SET name = 'retired owner ID' WHERE project_id = ? AND id = 'owner'", owner.ProjectID())
	execSQL(t, db, `UPDATE roles SET name = 'owner', permissions_json =
		(SELECT permissions_json FROM roles WHERE project_id = ? AND id = 'owner') WHERE project_id = ? AND id = 'legacy-owner-id'`, owner.ProjectID(), owner.ProjectID())
	execSQL(t, db, "UPDATE memberships SET role_id = 'legacy-owner-id' WHERE project_id = ?", owner.ProjectID())
	adminID := inviteProjectUser(t, service, login, owner, "admin@example.test")
	memberID := inviteProjectUser(t, service, login, owner, "member@example.test")
	for _, invalid := range []string{"custom", "application-user", "legacy-owner-id"} {
		if err := service.GrantRole(ctx, owner, identity.PrincipalUser, memberID, invalid); !errors.Is(err, admin.ErrInvalidRole) {
			t.Fatalf("grant role %q: %v", invalid, err)
		}
	}
	if err := service.RevokeRole(ctx, owner, identity.PrincipalOperator, owner.Principal().ID(), "owner"); !errors.Is(err, admin.ErrLastActiveOwner) {
		t.Fatalf("revoke sole legacy owner: %v", err)
	}
	if err := service.GrantRole(ctx, owner, identity.PrincipalOperator, owner.Principal().ID(), "developer"); !errors.Is(err, admin.ErrDenied) {
		t.Fatalf("grant operator membership: %v", err)
	}
	if err := service.GrantRole(ctx, owner, identity.PrincipalUser, adminID, "administrator"); err != nil {
		t.Fatal(err)
	}
	if err := service.GrantRole(ctx, owner, identity.PrincipalUser, memberID, "application user"); err != nil {
		t.Fatal(err)
	}
	execSQL(t, db, "INSERT INTO memberships VALUES (?, 'user', ?, 'custom', '2026-12-01T00:00:00Z')", owner.ProjectID(), memberID)
	if err := service.RevokeRole(ctx, owner, identity.PrincipalUser, memberID, "custom"); err != nil {
		t.Fatalf("revoke a preexisting custom role by name: %v", err)
	}
	_, adminSession := loginProjectUser(t, login, owner.ProjectID(), "admin@example.test")
	projectAdmin, err := login.ResolveProjectScope(ctx, adminSession, owner.ProjectID())
	if err != nil {
		t.Fatal(err)
	}
	for _, target := range []string{adminID, memberID} {
		if err := service.GrantRole(ctx, projectAdmin, identity.PrincipalUser, target, "owner"); !errors.Is(err, admin.ErrDenied) {
			t.Fatalf("non-owner grant of owner to %q: %v", target, err)
		}
	}
	if err := service.GrantRole(ctx, owner, identity.PrincipalUser, memberID, "owner"); err != nil {
		t.Fatal(err)
	}
	var roleID string
	if err := db.QueryRowContext(ctx, `SELECT role_id FROM memberships
		WHERE project_id = ? AND principal_type = 'user' AND principal_id = ? AND role_id = 'legacy-owner-id'`, owner.ProjectID(), memberID).Scan(&roleID); err != nil {
		t.Fatalf("grant did not resolve the legacy owner ID: %v", err)
	}
	if err := service.DisableUser(ctx, projectAdmin, memberID); !errors.Is(err, admin.ErrDenied) {
		t.Fatalf("administrator disabled an active owner: %v", err)
	}
	if err := service.RevokeRole(ctx, owner, identity.PrincipalUser, adminID, "administrator"); err != nil {
		t.Fatal(err)
	}
	if _, err := login.ResolveProjectScope(ctx, adminSession, owner.ProjectID()); !errors.Is(err, auth.ErrProjectAccessDenied) {
		t.Fatalf("revoked membership effective on next request: %v", err)
	}
	if err := service.GrantRole(ctx, projectAdmin, identity.PrincipalUser, memberID, "auditor"); !errors.Is(err, admin.ErrDenied) {
		t.Fatalf("stale administrator scope authorized a mutation: %v", err)
	}
}

func TestConcurrentOwnerRemovalKeepsAnActiveOwner(t *testing.T) {
	_, service, login, owner, _ := prepareProjectIdentity(t)
	ctx := t.Context()
	userID := inviteProjectUser(t, service, login, owner, "owner@example.test")
	if err := service.GrantRole(ctx, owner, identity.PrincipalUser, userID, "owner"); err != nil {
		t.Fatal(err)
	}
	_, user := loginProjectUser(t, login, owner.ProjectID(), "owner@example.test")
	userOwner, err := login.ResolveProjectScope(ctx, user, owner.ProjectID())
	if err != nil {
		t.Fatal(err)
	}
	start := make(chan struct{})
	results := make(chan error, 2)
	var group sync.WaitGroup
	for _, remove := range []func() error{
		func() error {
			return service.RevokeRole(ctx, owner, identity.PrincipalOperator, owner.Principal().ID(), "owner")
		},
		func() error { return service.DisableUser(ctx, userOwner, userID) },
	} {
		group.Go(func() { <-start; results <- remove() })
	}
	close(start)
	group.Wait()
	first, second := <-results, <-results
	if !(first == nil && errors.Is(second, admin.ErrLastActiveOwner) || second == nil && errors.Is(first, admin.ErrLastActiveOwner)) {
		t.Fatalf("concurrent owner removal results: %v, %v", first, second)
	}
}

func TestProjectIdentityListsAndMutationsAreScoped(t *testing.T) {
	db, service, login, first, authenticatedOwner := prepareProjectIdentity(t)
	ctx := t.Context()
	platform, err := login.ResolvePlatformScope(ctx, authenticatedOwner)
	if err != nil {
		t.Fatal(err)
	}
	secondProject, err := service.CreateProject(ctx, platform, "Second project", "second")
	if err != nil {
		t.Fatal(err)
	}
	second, err := login.ResolveProjectScope(ctx, authenticatedOwner, secondProject.ID)
	if err != nil {
		t.Fatal(err)
	}
	firstID := inviteProjectUser(t, service, login, first, "first@example.test")
	secondID := inviteProjectUser(t, service, login, second, "second@example.test")
	execSQL(t, db, `UPDATE users SET id = ? WHERE project_id = ? AND id = ?`, firstID, second.ProjectID(), secondID)
	if err := service.GrantRole(ctx, first, identity.PrincipalUser, firstID, "developer"); err != nil {
		t.Fatal(err)
	}
	if err := service.GrantRole(ctx, second, identity.PrincipalUser, firstID, "auditor"); err != nil {
		t.Fatal(err)
	}
	firstCredentials, firstUser := loginProjectUser(t, login, first.ProjectID(), "first@example.test")
	secondCredentials, secondUser := loginProjectUser(t, login, second.ProjectID(), "second@example.test")
	developer, err := login.ResolveProjectScope(ctx, firstUser, first.ProjectID())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := service.ListUsers(ctx, developer, "", 1); !errors.Is(err, admin.ErrDenied) {
		t.Fatalf("developer could read the user directory: %v", err)
	}
	if _, err := service.ListMemberships(ctx, developer, admin.MembershipPosition{}, 1); !errors.Is(err, admin.ErrDenied) {
		t.Fatalf("developer could list memberships: %v", err)
	}
	if _, err := service.ListSessions(ctx, developer, "", 1); !errors.Is(err, admin.ErrDenied) {
		t.Fatalf("developer could list project sessions: %v", err)
	}
	users, err := service.ListUsers(ctx, first, "", 1)
	if err != nil || len(users.Items) != 1 || users.Items[0].Email != "first@example.test" || users.Next != "" {
		t.Fatalf("first-project user list: %+v, %v", users, err)
	}
	members, err := service.ListMemberships(ctx, first, admin.MembershipPosition{}, 1)
	if err != nil || len(members.Items) != 1 || members.Items[0].PrincipalType != identity.PrincipalOperator || members.Next.PrincipalID == "" {
		t.Fatalf("first-project membership first page: %+v, %v", members, err)
	}
	members, err = service.ListMemberships(ctx, first, members.Next, 1)
	if err != nil || len(members.Items) != 1 || members.Items[0].RoleName != "developer" || members.Next.PrincipalID != "" {
		t.Fatalf("first-project membership second page: %+v, %v", members, err)
	}
	sessions, err := service.ListSessions(ctx, first, "", 1)
	if err != nil || len(sessions.Items) != 1 || sessions.Items[0].ID != firstUser.SessionID() || sessions.Items[0].UserID != firstID || sessions.Next != "" {
		t.Fatalf("first-project session list: %+v, %v", sessions, err)
	}
	serialized, err := json.Marshal(sessions.Items[0])
	if err != nil {
		t.Fatal(err)
	}
	for _, secret := range []string{firstCredentials.AccessToken, firstCredentials.RefreshToken, "hash", "token", "family", "agent", "ip_address", "password"} {
		if strings.Contains(strings.ToLower(string(serialized)), strings.ToLower(secret)) {
			t.Fatal("session metadata contains a credential or internal session field")
		}
	}
	if err := service.RevokeSession(ctx, first, secondUser.SessionID()); !errors.Is(err, admin.ErrNotFound) {
		t.Fatalf("revoke another project's session: %v", err)
	}
	if err := service.RevokeSession(ctx, first, firstUser.SessionID()); err != nil {
		t.Fatal(err)
	}
	if _, err := login.ResolveProjectScope(ctx, firstUser, first.ProjectID()); !errors.Is(err, auth.ErrInvalidCredentials) {
		t.Fatalf("revoked session could resolve a new project scope: %v", err)
	}
	if _, err := login.ValidateAccess(ctx, firstCredentials.AccessToken); !errors.Is(err, auth.ErrInvalidCredentials) {
		t.Fatalf("revoked access token remains valid: %v", err)
	}
	if _, err := login.RefreshProject(ctx, first.ProjectID(), firstCredentials.RefreshToken); !errors.Is(err, auth.ErrInvalidCredentials) {
		t.Fatalf("revoked refresh token remains valid: %v", err)
	}
	if err := service.DisableUser(ctx, first, firstID); err != nil {
		t.Fatal(err)
	}
	if _, err := login.ValidateAccess(ctx, secondCredentials.AccessToken); err != nil {
		t.Fatalf("disabling matching user ID affected another project's session: %v", err)
	}
}

func TestProjectInvitationAuditFailureRollsBack(t *testing.T) {
	db, service, _, owner, _ := prepareProjectIdentity(t)
	execSQL(t, db, "CREATE TRIGGER reject_invitation_audit BEFORE INSERT ON audit_events WHEN NEW.action = 'user.invite' BEGIN SELECT RAISE(ABORT, 'audit failed'); END")
	if result, err := service.CreateInvitation(t.Context(), owner, "no-commit@example.test"); err == nil || result.Token != "" {
		t.Fatal("invitation with failing audit returned a credential")
	}
	var count int
	if err := db.QueryRowContext(t.Context(), `SELECT
		(SELECT count(*) FROM users WHERE project_id = ?) +
		(SELECT count(*) FROM challenges WHERE project_id = ?)`, owner.ProjectID(), owner.ProjectID()).Scan(&count); err != nil || count != 0 {
		t.Fatalf("rows after rollback = %d, %v", count, err)
	}
}

func TestPlatformDisableCannotOrphanAnOwnedProject(t *testing.T) {
	db, service, login, owner, authenticatedOwner := prepareProjectIdentity(t)
	ctx := t.Context()
	_, successor, _ := loginOperator(t, db, "other-operator")
	if err := login.DisableOperator(ctx, successor, authenticatedOwner.Principal().ID()); !errors.Is(err, auth.ErrLastActiveOwner) {
		t.Fatalf("disable last project owner with another platform operator: %v", err)
	}
	userID := inviteProjectUser(t, service, login, owner, "replacement@example.test")
	if err := service.GrantRole(ctx, owner, identity.PrincipalUser, userID, "owner"); err != nil {
		t.Fatal(err)
	}
	if err := login.DisableOperator(ctx, successor, authenticatedOwner.Principal().ID()); err != nil {
		t.Fatalf("disable former sole project owner: %v", err)
	}
}

func prepareProjectIdentity(t *testing.T) (*sql.DB, *admin.Service, *auth.Service, identity.ProjectScope, auth.AuthenticatedPrincipal) {
	t.Helper()
	db, _ := setupAdmin(t)
	login, authenticated, platform := loginOperator(t, db, "project-creator")
	service := admin.NewService(dbx.New(db, dbx.SQLite), login)
	project, err := service.CreateProject(t.Context(), platform, "Project Identity", "identity")
	if err != nil {
		t.Fatal(err)
	}
	owner, err := login.ResolveProjectScope(t.Context(), authenticated, project.ID)
	if err != nil {
		t.Fatal(err)
	}
	return db, service, login, owner, authenticated
}

func inviteProjectUser(t *testing.T, service *admin.Service, login *auth.Service, scope identity.ProjectScope, email string) string {
	t.Helper()
	invitation, err := service.CreateInvitation(t.Context(), scope, email)
	if err != nil {
		t.Fatal(err)
	}
	if err := login.CompleteInvitation(t.Context(), scope.ProjectID(), invitation.Token, invitedPassword); err != nil {
		t.Fatal(err)
	}
	return invitation.UserID
}

func loginProjectUser(t *testing.T, login *auth.Service, projectID, email string) (auth.Credentials, auth.AuthenticatedPrincipal) {
	t.Helper()
	credentials, err := login.AuthenticateUser(t.Context(), projectID, email, invitedPassword)
	if err != nil {
		t.Fatalf("login %s: %v", email, err)
	}
	authenticated, err := login.ValidateAccess(t.Context(), credentials.AccessToken)
	if err != nil {
		t.Fatal(err)
	}
	return credentials, authenticated
}
