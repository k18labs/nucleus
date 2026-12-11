package admin_test

import (
	"database/sql"
	"encoding/json"
	"errors"
	"github.com/k18labs/nucleus/internal/testauth"
	"testing"
	"time"

	"github.com/k18labs/nucleus/internal/admin"
	"github.com/k18labs/nucleus/internal/auth"
	"github.com/k18labs/nucleus/internal/database"
	"github.com/k18labs/nucleus/internal/identity"
	"github.com/k18labs/nucleus/internal/persistence/dbx"
	"github.com/k18labs/nucleus/internal/persistence/testdb/engines"
	"github.com/k18labs/nucleus/internal/policy"
	"github.com/k18labs/nucleus/internal/projects"
	"github.com/k18labs/nucleus/internal/storage"
)

func adminBackendFixture(t *testing.T, db *dbx.DB) (*admin.Service, *auth.Service, identity.PlatformScope) {
	t.Helper()
	passwords, err := auth.NewPasswordManager(auth.PasswordParams{MemoryKiB: 8192, Iterations: 1, Threads: 1}, 2)
	if err != nil {
		t.Fatal(err)
	}
	login, err := auth.NewService(db, passwords)
	if err != nil {
		t.Fatal(err)
	}
	const id = "00000000-0000-4000-8000-000000000003"
	hash, err := passwords.Hash(t.Context(), "a long owner passphrase")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(t.Context(), "INSERT INTO operators(id, normalized_email, password_hash, status, created_at) VALUES (?, 'owner@example.test', ?, 'active', ?)", id, hash, time.Now().UTC().Format(time.RFC3339Nano)); err != nil {
		t.Fatal(err)
	}
	principal, err := identity.NewPrincipal(id, identity.PrincipalOperator)
	if err != nil {
		t.Fatal(err)
	}
	scope, err := identity.NewPlatformScopeWithRole(principal, identity.PlatformRoleOperator)
	if err != nil {
		t.Fatal(err)
	}
	return admin.NewService(db, login), login, scope
}

func loginBackendOwner(t *testing.T, login *auth.Service, projectID string) (identity.ProjectScope, auth.AuthenticatedPrincipal) {
	t.Helper()
	credentials, err := testauth.AuthenticateOperator(t.Context(), login, "owner@example.test", "a long owner passphrase")
	if err != nil {
		t.Fatal(err)
	}
	actor, err := login.ValidateAccess(t.Context(), credentials.AccessToken)
	if err != nil {
		t.Fatal(err)
	}
	owner, err := login.ResolveProjectScope(t.Context(), actor, projectID)
	if err != nil || owner.RoleID() != "owner" {
		t.Fatalf("owner project scope = %q, %v", owner.RoleID(), err)
	}
	return owner, actor
}

func TestAdminBackendMembershipAndAudit(t *testing.T) {
	engines.Run(t, func(t *testing.T, pool *sql.DB, dialect dbx.Dialect) {
		ctx := t.Context()
		db := dbx.New(pool, dialect)
		service, login, platform := adminBackendFixture(t, db)
		project, err := service.CreateProject(ctx, platform, "First project", "first")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := service.CreateProject(ctx, platform, "Duplicate project", "first"); !errors.Is(err, projects.ErrSlugExists) {
			t.Fatalf("duplicate slug error = %v", err)
		}
		other, err := service.CreateProject(ctx, platform, "Other project", "other")
		if err != nil {
			t.Fatal(err)
		}
		owner, _ := loginBackendOwner(t, login, project.ID)
		otherOwner, _ := loginBackendOwner(t, login, other.ID)

		invitation, err := service.CreateInvitation(ctx, owner, "member@example.test")
		if err != nil {
			t.Fatal(err)
		}
		if err := login.CompleteInvitation(ctx, project.ID, invitation.Token, "a long member passphrase"); err != nil {
			t.Fatal(err)
		}
		if err := service.GrantRole(ctx, otherOwner, identity.PrincipalUser, invitation.UserID, "developer"); !errors.Is(err, admin.ErrNotFound) {
			t.Fatalf("cross-project grant error = %v", err)
		}
		if err := service.GrantRole(ctx, owner, identity.PrincipalUser, invitation.UserID, "developer"); err != nil {
			t.Fatal(err)
		}
		members, err := service.ListMemberships(ctx, owner, admin.MembershipPosition{}, 1)
		if err != nil || len(members.Items) != 1 || members.Next == (admin.MembershipPosition{}) {
			t.Fatalf("first membership page = %+v, %v", members, err)
		}
		users, err := service.ListUsers(ctx, owner, "", 1)
		if err != nil || len(users.Items) != 1 || users.Items[0].ID != invitation.UserID {
			t.Fatalf("visible users = %+v, %v", users, err)
		}
		next, err := service.ListMemberships(ctx, owner, members.Next, 1)
		if err != nil || len(next.Items) != 1 || next.Items[0].PrincipalID != invitation.UserID || next.Items[0].RoleName != "developer" {
			t.Fatalf("second membership page = %+v, %v", next, err)
		}
		if err := service.RevokeRole(ctx, owner, identity.PrincipalUser, invitation.UserID, "developer"); err != nil {
			t.Fatal(err)
		}
		var auditCount int
		if err := db.QueryRowContext(ctx, "SELECT count(*) FROM audit_events WHERE project_id=? AND action IN ('membership.assign','membership.revoke') AND target_id=? AND outcome='success'", project.ID, invitation.UserID).Scan(&auditCount); err != nil || auditCount != 2 {
			t.Fatalf("membership audit events = %d, %v; want 2", auditCount, err)
		}
	})
}

func TestAdminBackendPolicyDecisionsAndConcurrentReplacement(t *testing.T) {
	engines.Run(t, func(t *testing.T, pool *sql.DB, dialect dbx.Dialect) {
		ctx := t.Context()
		db := dbx.New(pool, dialect)
		service, login, platform := adminBackendFixture(t, db)
		project, err := service.CreateProject(ctx, platform, "Policy project", "policies")
		if err != nil {
			t.Fatal(err)
		}
		owner, _ := loginBackendOwner(t, login, project.ID)
		repo := database.NewRepository(db)
		col, err := repo.CreateCollection(ctx, owner, "items", database.CollectionSchema{Fields: map[string]database.Field{"owner": {Type: database.FieldTypeString}}})
		if err != nil {
			t.Fatal(err)
		}
		record, err := repo.CreateRecord(ctx, owner, col.ID, map[string]json.RawMessage{"owner": json.RawMessage("\"other\"")})
		if err != nil {
			t.Fatal(err)
		}
		data := database.NewService(repo, policy.NewRepository(db))
		if _, err := data.GetRecord(ctx, owner, col.ID, record.ID); !errors.Is(err, database.ErrDenied) {
			t.Fatalf("read without an allow rule = %v", err)
		}
		rules := []admin.PolicyRule{{Effect: policy.EffectAllow, Expression: json.RawMessage(ownedCondition)}}
		if _, err := service.ReplacePolicy(ctx, owner, col.ID, "record.read", 0, rules); err != nil {
			t.Fatal(err)
		}
		if _, err := data.GetRecord(ctx, owner, col.ID, record.ID); !errors.Is(err, database.ErrDenied) {
			t.Fatalf("read with denied record field value = %v", err)
		}

		allow := []admin.PolicyRule{{Effect: policy.EffectAllow, Expression: json.RawMessage("{\"op\":\"true\"}")}}
		start := make(chan struct{})
		outcomes := make(chan error, 2)
		for range 2 {
			go func() {
				<-start
				_, err := service.ReplacePolicy(ctx, owner, col.ID, "record.read", 1, allow)
				outcomes <- err
			}()
		}
		close(start)
		var success, conflict int
		for range 2 {
			switch err := <-outcomes; {
			case err == nil:
				success++
			case errors.Is(err, database.ErrConflict):
				conflict++
			default:
				t.Fatalf("concurrent policy replacement: %v", err)
			}
		}
		if success != 1 || conflict != 1 {
			t.Fatalf("policy successes = %d, conflicts = %d; want one of each", success, conflict)
		}
		set, err := service.ListPolicies(ctx, owner, col.ID, "record.read")
		if err != nil || set.Version != 2 || len(set.Rules) != 1 {
			t.Fatalf("policy set after CAS = %+v, %v", set, err)
		}
		if _, err := data.GetRecord(ctx, owner, col.ID, record.ID); err != nil {
			t.Fatal(err)
		}
	})
}

func TestAdminBackendBucketPolicy(t *testing.T) {
	engines.Run(t, func(t *testing.T, pool *sql.DB, dialect dbx.Dialect) {
		ctx := t.Context()
		db := dbx.New(pool, dialect)
		service, login, platform := adminBackendFixture(t, db)
		project, err := service.CreateProject(ctx, platform, "Bucket project", "bucket-project")
		if err != nil {
			t.Fatal(err)
		}
		owner, actor := loginBackendOwner(t, login, project.ID)
		const bucket = "00000000-0000-4000-8000-000000000007"
		if _, err := db.ExecContext(ctx, "INSERT INTO buckets(project_id,id,name,quota_bytes,policy_version,created_at) VALUES (?,?,'test',1024,1,?)", project.ID, bucket, time.Now().UTC().Format(time.RFC3339Nano)); err != nil {
			t.Fatal(err)
		}
		rules := []admin.BucketPolicyRule{{Action: "object.read", Effect: policy.EffectAllow, Expression: json.RawMessage("{\"op\":\"true\"}")}}
		set, err := service.ReplaceBucketPolicies(ctx, actor, owner, bucket, 1, rules)
		if err != nil || set.Version != 2 {
			t.Fatalf("bucket policy replacement = %+v, %v", set, err)
		}
		if _, err := service.ReplaceBucketPolicies(ctx, actor, owner, bucket, 1, rules); !errors.Is(err, storage.ErrConflict) {
			t.Fatalf("stale bucket policy replacement error = %v", err)
		}
		set, err = service.ListBucketPolicies(ctx, owner, bucket)
		if err != nil || set.Version != 2 || len(set.Rules) != 1 || set.Rules[0].Action != "object.read" {
			t.Fatalf("bucket policy list = %+v, %v", set, err)
		}
	})
}
