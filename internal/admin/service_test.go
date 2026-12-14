package admin_test

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/k18labs/nucleus/internal/testauth"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/k18labs/nucleus/internal/admin"
	"github.com/k18labs/nucleus/internal/audit"
	"github.com/k18labs/nucleus/internal/auth"
	"github.com/k18labs/nucleus/internal/database"
	"github.com/k18labs/nucleus/internal/identity"
	"github.com/k18labs/nucleus/internal/persistence/dbx"
	"github.com/k18labs/nucleus/internal/persistence/sqlite"
	"github.com/k18labs/nucleus/internal/policy"
	"github.com/k18labs/nucleus/internal/projects"
)

func TestCreateProjectSeedsOnlyBoundedProjectAccess(t *testing.T) {
	db, service := setupAdmin(t)
	authService, authenticated, scope := loginOperator(t, db, "operator")
	const requestID = "00000000-0000-4000-8000-000000000001"
	ctx := audit.WithRequestID(t.Context(), requestID)
	project, err := service.CreateProject(ctx, scope, "Alpha Project", "alpha")
	if err != nil {
		t.Fatal(err)
	}
	assertProjectSeed(t, db, project.ID, scope.Principal())
	assertProjectAudit(t, db, "project.create", project.ID, scope.Principal().ID(), requestID)

	resolved, err := authService.ResolveProjectScope(ctx, authenticated, project.ID)
	if err != nil || resolved.RoleID() != "owner" {
		t.Fatalf("new project scope = %v, %v", resolved.RoleIDs(), err)
	}
	recordService := database.NewService(database.NewSQLiteRepository(dbx.New(db, dbx.SQLite)), policy.NewSQLiteRepository(dbx.New(db, dbx.SQLite)))
	collection, err := recordService.CreateCollection(ctx, resolved, "articles", database.CollectionSchema{Fields: map[string]database.Field{}})
	if err != nil {
		t.Fatalf("owner could not create a schema: %v", err)
	}
	if _, err := recordService.CreateRecord(ctx, resolved, collection.ID, map[string]json.RawMessage{}); !errors.Is(err, database.ErrDenied) {
		t.Fatalf("new project grants implicit record write: %v", err)
	}
	if _, _, _, _, err := recordService.ListRecords(ctx, resolved, collection.ID, nil, time.Time{}, "", 0); !errors.Is(err, database.ErrDenied) {
		t.Fatalf("new project grants implicit record read: %v", err)
	}
	other := newProject(t, db, "other")
	if _, err := authService.ResolveProjectScope(ctx, authenticated, other.ID); !errors.Is(err, auth.ErrProjectAccessDenied) {
		t.Fatalf("operator has implicit access to a second project: %v", err)
	}
	assertProjects(t, service, authenticated, project.ID)
}

func TestApplicationUserRecordAccessRequiresMatchingPolicy(t *testing.T) {
	db, service := setupAdmin(t)
	authService, owner, platform := loginOperator(t, db, "operator")
	ctx := t.Context()
	project, err := service.CreateProject(ctx, platform, "Alpha Project", "alpha")
	if err != nil {
		t.Fatal(err)
	}
	ownerScope, err := authService.ResolveProjectScope(ctx, owner, project.ID)
	if err != nil {
		t.Fatal(err)
	}
	records := database.NewService(database.NewSQLiteRepository(dbx.New(db, dbx.SQLite)), policy.NewSQLiteRepository(dbx.New(db, dbx.SQLite)))
	collection, err := records.CreateCollection(ctx, ownerScope, "articles", database.CollectionSchema{Fields: map[string]database.Field{}})
	if err != nil {
		t.Fatal(err)
	}

	const email, password = "member@example.test", "a different test passphrase"
	candidate, err := authService.RegisterUser(ctx, project.ID, email, password)
	if err != nil {
		t.Fatal(err)
	}
	if err := authService.VerifyEmail(ctx, project.ID, candidate.Token); err != nil {
		t.Fatal(err)
	}
	execSQL(t, db, "INSERT INTO memberships VALUES (?, 'user', ?, 'application-user', 'now')", project.ID, candidate.UserID)
	session, err := authService.AuthenticateUser(ctx, project.ID, email, password)
	if err != nil {
		t.Fatal(err)
	}
	user, err := authService.ValidateAccess(ctx, session.AccessToken)
	if err != nil {
		t.Fatal(err)
	}
	scope, err := authService.ResolveProjectScope(ctx, user, project.ID)
	if err != nil {
		t.Fatal(err)
	}
	data := map[string]json.RawMessage{}
	if _, err := records.CreateRecord(ctx, scope, collection.ID, data); !errors.Is(err, database.ErrDenied) {
		t.Fatalf("record write before explicit permission policy: %v", err)
	}
	execSQL(t, db, `INSERT INTO policies(project_id, id, resource_type, action, effect, expression_json, version, created_at)
		VALUES (?, 'record-write', 'record', 'record.write', 'allow', '{"op":"false"}', 1, 'now')`, project.ID)
	if _, err := records.CreateRecord(ctx, scope, collection.ID, data); !errors.Is(err, database.ErrDenied) {
		t.Fatalf("record write with nonmatching policy: %v", err)
	}
	execSQL(t, db, `UPDATE policies SET expression_json = '{"op":"true"}' WHERE project_id = ? AND id = 'record-write'`, project.ID)
	record, err := records.CreateRecord(ctx, scope, collection.ID, data)
	if err != nil {
		t.Fatalf("record write with matching policy: %v", err)
	}
	if _, err := records.GetRecord(ctx, scope, collection.ID, record.ID); !errors.Is(err, database.ErrDenied) {
		t.Fatalf("record read with write policy alone: %v", err)
	}
	execSQL(t, db, `INSERT INTO policies(project_id, id, resource_type, resource_id, action, effect, expression_json, version, created_at)
		VALUES (?, 'record-read', 'record', ?, 'record.read', 'allow', '{"op":"true"}', 1, 'now')`, project.ID, record.ID)
	if _, err := records.GetRecord(ctx, scope, collection.ID, record.ID); err != nil {
		t.Fatalf("record read with matching policy: %v", err)
	}
	if err := records.DeleteRecord(ctx, scope, collection.ID, record.ID, record.Version); !errors.Is(err, database.ErrDenied) {
		t.Fatalf("record delete before explicit permission policy: %v", err)
	}
	execSQL(t, db, `INSERT INTO policies(project_id, id, resource_type, resource_id, action, effect, expression_json, version, created_at)
		VALUES (?, 'record-delete', 'record', ?, 'record.delete', 'allow', '{"op":"true"}', 1, 'now')`, project.ID, record.ID)
	if err := records.DeleteRecord(ctx, scope, collection.ID, record.ID, record.Version); err != nil {
		t.Fatalf("record delete with matching policy: %v", err)
	}
}

func TestListProjectsRequiresExplicitTypedMembership(t *testing.T) {
	db, service := setupAdmin(t)
	_, ownerSession, owner := loginOperator(t, db, "shared-id")
	_, otherSession, _ := loginOperator(t, db, "unassigned")
	project, err := service.CreateProject(t.Context(), owner, "Owned", "owned")
	if err != nil {
		t.Fatal(err)
	}
	execSQL(t, db, "INSERT INTO memberships VALUES (?, 'operator', ?, 'developer', 'now')", project.ID, owner.Principal().ID())
	userProject := newProject(t, db, "user-project")
	addUserMembership(t, db, userProject.ID, owner.Principal().ID())
	assertProjects(t, service, ownerSession, project.ID)
	assertProjects(t, service, otherSession)

	execSQL(t, db, "UPDATE operators SET status = 'disabled' WHERE id = ?", owner.Principal().ID())
	assertProjects(t, service, ownerSession)
	if _, err := service.ListProjects(t.Context(), auth.AuthenticatedPrincipal{}, projects.PagePosition{}, 1); !errors.Is(err, admin.ErrDenied) {
		t.Fatalf("ListProjects(zero session) error = %v", err)
	}
}

func TestListProjectsUsesTheAuthenticatedUsersProject(t *testing.T) {
	db, service := setupAdmin(t)
	ctx := t.Context()
	passwords, err := auth.NewPasswordManager(auth.PasswordParams{MemoryKiB: 8192, Iterations: 1, Threads: 1}, 1)
	if err != nil {
		t.Fatal(err)
	}
	authService, err := auth.NewService(dbx.New(db, dbx.SQLite), passwords)
	if err != nil {
		t.Fatal(err)
	}
	const userID, password = "same-user-id", "a shared test passphrase"
	hash, err := passwords.Hash(ctx, password)
	if err != nil {
		t.Fatal(err)
	}
	first := newProject(t, db, "first-user-project")
	second := newProject(t, db, "second-user-project")
	sessions := make([]auth.AuthenticatedPrincipal, 0, 2)
	for _, project := range []projects.Project{first, second} {
		addUserMembership(t, db, project.ID, userID)
		execSQL(t, db, "UPDATE users SET password_hash = ?, verified_at = 'now' WHERE project_id = ? AND id = ?", hash, project.ID, userID)
		credentials, err := authService.AuthenticateUser(ctx, project.ID, userID+"@example.test", password)
		if err != nil {
			t.Fatal(err)
		}
		session, err := authService.ValidateAccess(ctx, credentials.AccessToken)
		if err != nil {
			t.Fatal(err)
		}
		sessions = append(sessions, session)
	}
	assertProjects(t, service, sessions[0], first.ID)
	assertProjects(t, service, sessions[1], second.ID)
	execSQL(t, db, "UPDATE users SET status = 'disabled' WHERE project_id = ? AND id = ?", second.ID, userID)
	assertProjects(t, service, sessions[0], first.ID)
	assertProjects(t, service, sessions[1])
	execSQL(t, db, "DELETE FROM memberships WHERE project_id = ? AND principal_type = 'user' AND principal_id = ?", first.ID, userID)
	assertProjects(t, service, sessions[0])
}

func TestListProjectsTraversesMoreThanOneHundredMemberships(t *testing.T) {
	db, service := setupAdmin(t)
	_, authenticated, scope := loginOperator(t, db, "operator")
	// Give every project the same timestamp to exercise the ID tie-breaker.
	execSQL(t, db, `WITH RECURSIVE sequence(n) AS (VALUES(1) UNION ALL SELECT n+1 FROM sequence WHERE n < 102)
		INSERT INTO projects(id, slug, name, status, created_at)
		SELECT printf('project-%03d', n), printf('project-%03d', n), 'Project', 'active', '2026-12-09T00:00:00Z' FROM sequence`)
	execSQL(t, db, "INSERT INTO roles SELECT id, 'reader', 'reader', '[]', 1 FROM projects")
	execSQL(t, db, `INSERT INTO memberships
		SELECT id, 'operator', ?, 'reader', 'now' FROM projects WHERE id <> 'project-050'`, scope.Principal().ID())

	ctx := t.Context()
	page, err := service.ListProjects(ctx, authenticated, projects.PagePosition{}, 100)
	if err != nil || len(page.Items) != 100 || page.Next == nil || page.Next.ID != page.Items[99].ID || page.Next.CreatedAtKey != page.Items[99].CreatedAt.Format(time.RFC3339Nano) {
		t.Fatalf("first page has %d projects and continuation %+v: %v", len(page.Items), page.Next, err)
	}
	var want []string
	for n := 1; n <= 102; n++ {
		if n != 50 {
			want = append(want, fmt.Sprintf("project-%03d", n))
		}
	}
	var got []string
	for _, project := range page.Items {
		got = append(got, project.ID)
	}
	page, err = service.ListProjects(ctx, authenticated, *page.Next, 100)
	if err != nil || len(page.Items) != 1 || page.Next != nil {
		t.Fatalf("last page = %+v: %v", page, err)
	}
	got = append(got, page.Items[0].ID)
	if !slices.Equal(got, want) {
		t.Fatalf("paged project IDs = %v, want %v", got, want)
	}

	defaultPage, err := service.ListProjects(ctx, authenticated, projects.PagePosition{}, 0)
	if err != nil || len(defaultPage.Items) != 50 || defaultPage.Next == nil {
		t.Fatalf("default page has %d projects and continuation %+v: %v", len(defaultPage.Items), defaultPage.Next, err)
	}
	if _, err := service.ListProjects(ctx, authenticated, projects.PagePosition{ID: "incomplete-cursor"}, 100); !errors.Is(err, projects.ErrInvalidPage) {
		t.Fatalf("incomplete page position error = %v", err)
	}
}

func TestListProjectsKeepsOffsetTimestampAtPageBoundary(t *testing.T) {
	db, service := setupAdmin(t)
	_, authenticated, scope := loginOperator(t, db, "operator")
	execSQL(t, db, `INSERT INTO projects VALUES
		('first', 'first', 'First', 'active', '2026-12-09T00:00:00+01:00'),
		('second', 'second', 'Second', 'active', '2026-12-09T00:00:00.000000000+01:00'),
		('third', 'third', 'Third', 'active', '2026-12-09T00:30:00Z')`)
	execSQL(t, db, "INSERT INTO roles SELECT id, 'reader', 'reader', '[]', 1 FROM projects")
	execSQL(t, db, "INSERT INTO memberships SELECT id, 'operator', ?, 'reader', 'now' FROM projects", scope.Principal().ID())

	var after projects.PagePosition
	for _, want := range []struct{ id, key string }{
		{id: "first", key: "2026-12-09T00:00:00+01:00"},
		{id: "second", key: "2026-12-09T00:00:00.000000000+01:00"},
		{id: "third"},
	} {
		page, err := service.ListProjects(t.Context(), authenticated, after, 1)
		if err != nil || len(page.Items) != 1 || page.Items[0].ID != want.id {
			t.Fatalf("page after %+v = %+v, want only %q: %v", after, page, want.id, err)
		}
		if page.Items[0].CreatedAt.Location() != time.UTC {
			t.Fatalf("project creation time = %v, want UTC", page.Items[0].CreatedAt)
		}
		if want.key == "" {
			if page.Next != nil {
				t.Fatalf("last page has continuation %+v", page.Next)
			}
		} else {
			if page.Next == nil || page.Next.CreatedAtKey != want.key {
				t.Fatalf("continuation after %q = %+v, want persisted key %q", want.id, page.Next, want.key)
			}
			after = *page.Next
		}
	}
}

func TestCreateProjectRejectsDuplicatesAndReservedSlug(t *testing.T) {
	db, service := setupAdmin(t)
	ctx := t.Context()
	_, authenticated, owner := loginOperator(t, db, "owner")
	if _, err := service.CreateProject(ctx, owner, "Fake Starter", "starter"); !errors.Is(err, projects.ErrSlugExists) {
		t.Fatalf("CreateProject(reserved slug) error = %v", err)
	}
	if _, err := service.CreateProject(ctx, owner, "Bad Name ", "valid-slug"); !errors.Is(err, projects.ErrInvalidProject) {
		t.Fatalf("CreateProject(invalid name) error = %v", err)
	}
	project, err := service.CreateProject(ctx, owner, "First", "duplicate")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := service.CreateProject(ctx, owner, "Second", "duplicate"); !errors.Is(err, projects.ErrSlugExists) {
		t.Fatalf("CreateProject(duplicate slug) error = %v", err)
	}
	assertProjects(t, service, authenticated, project.ID)
	assertCount(t, db, 1, "SELECT count(*) FROM audit_events WHERE action = 'project.create'")
	assertCount(t, db, 5, "SELECT count(*) FROM roles")
}

func TestProjectMutationsDenyUnprivilegedScopes(t *testing.T) {
	db, service := setupAdmin(t)
	ctx := t.Context()
	starter := newStarter(t, db)
	auditor := operatorScope(t, db, "audit", identity.PlatformRoleAuditor)
	attributionScope, err := identity.NewPlatformScope(auditor.Principal())
	if err != nil {
		t.Fatal(err)
	}
	for _, scope := range []identity.PlatformScope{{}, attributionScope, auditor} {
		if _, err := service.CreateProject(ctx, scope, "Denied", "denied"); !errors.Is(err, admin.ErrDenied) {
			t.Fatalf("CreateProject(%q) error = %v", scope.Role(), err)
		}
		if _, err := service.AdoptStarter(ctx, scope, starter.ID); !errors.Is(err, admin.ErrDenied) {
			t.Fatalf("AdoptStarter(%q) error = %v", scope.Role(), err)
		}
	}
	assertCount(t, db, 1, "SELECT count(*) FROM projects")
	assertCount(t, db, 0, "SELECT count(*) FROM roles")
	assertCount(t, db, 0, "SELECT count(*) FROM audit_events")
}

func TestAdoptStarterAcceptsOnlyTheReservedUnassignedProject(t *testing.T) {
	db, service := setupAdmin(t)
	const requestID = "00000000-0000-4000-8000-000000000002"
	ctx := audit.WithRequestID(t.Context(), requestID)
	_, ownerSession, owner := loginOperator(t, db, "owner")
	_, otherSession, other := loginOperator(t, db, "other")
	starter := newStarter(t, db)
	regular := newProject(t, db, "other")
	for _, id := range []string{regular.ID, "unknown", "starter", ""} {
		if _, err := service.AdoptStarter(ctx, owner, id); !errors.Is(err, admin.ErrStarterUnavailable) {
			t.Fatalf("AdoptStarter(%q) error = %v", id, err)
		}
	}
	assertProjects(t, service, ownerSession)

	adopted, err := service.AdoptStarter(ctx, owner, starter.ID)
	if err != nil || adopted != starter {
		t.Fatalf("AdoptStarter(reserved) = %+v, %v", adopted, err)
	}
	assertProjects(t, service, ownerSession, starter.ID)
	assertProjects(t, service, otherSession)
	assertProjectSeed(t, db, starter.ID, owner.Principal())
	assertProjectAudit(t, db, "project.adopt", starter.ID, owner.Principal().ID(), requestID)
	if _, err := service.AdoptStarter(ctx, other, starter.ID); !errors.Is(err, admin.ErrStarterUnavailable) {
		t.Fatalf("AdoptStarter(already adopted) error = %v", err)
	}
	execSQL(t, db, "DELETE FROM memberships WHERE project_id = ?", starter.ID)
	if _, err := service.AdoptStarter(ctx, other, starter.ID); !errors.Is(err, admin.ErrStarterUnavailable) {
		t.Fatalf("AdoptStarter(after removing ownership) error = %v", err)
	}
}

func TestAdoptStarterRejectsLegacyMembershipAndUnmarkedLookalike(t *testing.T) {
	t.Run("existing non-owner membership", func(t *testing.T) {
		db, service := setupAdmin(t)
		owner := operatorScope(t, db, "owner", identity.PlatformRoleOperator)
		starter := newStarter(t, db)
		addUserMembership(t, db, starter.ID, "reader")
		if _, err := service.AdoptStarter(t.Context(), owner, starter.ID); !errors.Is(err, admin.ErrStarterUnavailable) {
			t.Fatalf("AdoptStarter(starter with a non-owner member) error = %v", err)
		}
		assertCount(t, db, 1, "SELECT count(*) FROM roles WHERE project_id = ?", starter.ID)
		assertCount(t, db, 0, "SELECT count(*) FROM audit_events")
	})
	t.Run("unmarked project", func(t *testing.T) {
		db, service := setupAdmin(t)
		owner := operatorScope(t, db, "owner", identity.PlatformRoleOperator)
		execSQL(t, db, "INSERT INTO projects(id, name, slug, status, created_at) VALUES ('lookalike', 'Starter Project', 'starter', 'active', 'now')")
		if _, err := service.AdoptStarter(t.Context(), owner, "lookalike"); !errors.Is(err, admin.ErrStarterUnavailable) {
			t.Fatalf("AdoptStarter(unmarked lookalike) error = %v", err)
		}
		assertCount(t, db, 0, "SELECT count(*) FROM audit_events")
	})
}

func TestAdoptStarterPreservesCollectionCreationDeny(t *testing.T) {
	db, service := setupAdmin(t)
	authService, authenticated, platform := loginOperator(t, db, "operator")
	starter := newStarter(t, db)

	execSQL(t, db, `INSERT INTO policies(project_id, id, resource_type, action, effect, expression_json, version, created_at)
		VALUES (?, 'legacy-deny', 'collection', 'collection.create', 'deny', '{"op":"true"}', 1, 'previously')`, starter.ID)
	ctx := audit.WithRequestID(t.Context(), "00000000-0000-4000-8000-000000000003")
	if _, err := service.AdoptStarter(ctx, platform, starter.ID); err != nil {
		t.Fatalf("adopt Starter Project with existing deny: %v", err)
	}
	assertProjectAudit(t, db, "project.adopt", starter.ID, platform.Principal().ID(), "00000000-0000-4000-8000-000000000003")
	assertCount(t, db, 1, `SELECT count(*) FROM policies WHERE project_id = ? AND id = 'legacy-deny'
		AND resource_type = 'collection' AND action = 'collection.create' AND effect = 'deny'
		AND expression_json = '{"op":"true"}' AND version = 1 AND created_at = 'previously'`, starter.ID)
	assertCount(t, db, 1, `SELECT count(*) FROM policies WHERE project_id = ? AND id = 'owner-collection-create'
		AND action = 'collection.create' AND effect = 'allow'`, starter.ID)

	owner, err := authService.ResolveProjectScope(ctx, authenticated, starter.ID)
	if err != nil || !owner.HasPermission("collection.create") {
		t.Fatalf("resolve adopted owner scope = %v, %v", owner.RoleIDs(), err)
	}
	records := database.NewService(database.NewSQLiteRepository(dbx.New(db, dbx.SQLite)), policy.NewSQLiteRepository(dbx.New(db, dbx.SQLite)))
	schema := database.CollectionSchema{Fields: map[string]database.Field{}}
	if _, err := records.CreateCollection(ctx, owner, "articles", schema); !errors.Is(err, database.ErrDenied) {
		t.Fatalf("collection creation with existing deny: %v", err)
	}
	execSQL(t, db, `UPDATE policies SET expression_json = '{"op":"false"}', version = 2 WHERE project_id = ? AND id = 'legacy-deny'`, starter.ID)
	if _, err := records.CreateCollection(ctx, owner, "articles", schema); err != nil {
		t.Fatalf("collection creation after explicit policy change: %v", err)
	}
}

func TestAdoptStarterAllowsOnlyOneConcurrentOwner(t *testing.T) {
	db, service := setupAdmin(t)
	starter := newStarter(t, db)
	scopes := []identity.PlatformScope{
		operatorScope(t, db, "first", identity.PlatformRoleOperator),
		operatorScope(t, db, "second", identity.PlatformRoleOperator),
	}
	start := make(chan struct{})
	results := make(chan error, len(scopes))
	for _, scope := range scopes {
		go func() {
			<-start
			_, err := service.AdoptStarter(t.Context(), scope, starter.ID)
			results <- err
		}()
	}
	close(start)
	var succeeded, unavailable int
	for range scopes {
		err := <-results
		switch {
		case err == nil:
			succeeded++
		case errors.Is(err, admin.ErrStarterUnavailable):
			unavailable++
		default:
			t.Errorf("concurrent AdoptStarter error = %v", err)
		}
	}
	if succeeded != 1 || unavailable != 1 {
		t.Fatalf("successful calls = %d, unavailable calls = %d", succeeded, unavailable)
	}
	assertCount(t, db, 1, "SELECT count(*) FROM memberships WHERE project_id = ?", starter.ID)
	assertCount(t, db, 1, "SELECT count(*) FROM audit_events WHERE action = 'project.adopt' AND target_id = ?", starter.ID)
}

func TestProjectAuditFailureRollsBackAllWrites(t *testing.T) {
	for _, action := range []string{"project.create", "project.adopt"} {
		t.Run(action, func(t *testing.T) {
			db, service := setupAdmin(t)
			owner := operatorScope(t, db, "owner", identity.PlatformRoleOperator)
			var starter projects.Project
			if action == "project.adopt" {
				starter = newStarter(t, db)
			}
			execSQL(t, db, "CREATE TRIGGER reject_project_audit BEFORE INSERT ON audit_events BEGIN SELECT RAISE(ABORT, 'injected audit failure'); END")
			var err error
			if action == "project.create" {
				_, err = service.CreateProject(t.Context(), owner, "Alpha", "alpha")
			} else {
				_, err = service.AdoptStarter(t.Context(), owner, starter.ID)
			}
			if err == nil || !strings.Contains(err.Error(), "injected audit failure") {
				t.Fatalf("mutation error = %v, want injected audit failure", err)
			}
			for _, table := range []string{"roles", "memberships", "policies", "audit_events"} {
				want := 0
				if action == "project.adopt" && table == "policies" {
					want = 2
				}
				assertCount(t, db, want, "SELECT count(*) FROM "+table)
			}
			assertCount(t, db, 0, "SELECT count(*) FROM projects WHERE slug = 'alpha'")
			execSQL(t, db, "DROP TRIGGER reject_project_audit")
			if action == "project.create" {
				_, err = service.CreateProject(t.Context(), owner, "Alpha", "alpha")
			} else {
				_, err = service.AdoptStarter(t.Context(), owner, starter.ID)
			}
			if err != nil {
				t.Fatalf("retry after rollback: %v", err)
			}
		})
	}
}

func setupAdmin(t *testing.T) (*sql.DB, *admin.Service) {
	t.Helper()
	db, err := sqlite.Open(t.Context(), filepath.Join(t.TempDir(), "nucleus.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if err := sqlite.Migrate(t.Context(), db); err != nil {
		t.Fatal(err)
	}
	return db, admin.NewService(dbx.New(db, dbx.SQLite), nil)
}

func operatorScope(t *testing.T, db *sql.DB, id string, role identity.PlatformRole) identity.PlatformScope {
	t.Helper()
	execSQL(t, db, "INSERT INTO operators(id, normalized_email, password_hash, status, created_at, platform_role) VALUES (?, ?, 'unused', 'active', 'now', ?)", id, id+"@example.test", role)
	principal, err := identity.NewPrincipal(id, identity.PrincipalOperator)
	if err != nil {
		t.Fatal(err)
	}
	scope, err := identity.NewPlatformScopeWithRole(principal, role)
	if err != nil {
		t.Fatal(err)
	}
	return scope
}

func loginOperator(t *testing.T, db *sql.DB, id string) (*auth.Service, auth.AuthenticatedPrincipal, identity.PlatformScope) {
	t.Helper()
	passwords, err := auth.NewPasswordManager(auth.PasswordParams{MemoryKiB: 8192, Iterations: 1, Threads: 1}, 1)
	if err != nil {
		t.Fatal(err)
	}
	service, err := auth.NewService(dbx.New(db, dbx.SQLite), passwords)
	if err != nil {
		t.Fatal(err)
	}
	const password = "a long test passphrase"
	hash, err := passwords.Hash(t.Context(), password)
	if err != nil {
		t.Fatal(err)
	}
	email := id + "@example.test"
	execSQL(t, db, "INSERT INTO operators(id, normalized_email, password_hash, status, created_at) VALUES (?, ?, ?, 'active', 'now')", id, email, hash)
	session, err := testauth.AuthenticateOperator(t.Context(), service, email, password)
	if err != nil {
		t.Fatal(err)
	}
	authenticated, err := service.ValidateAccess(t.Context(), session.AccessToken)
	if err != nil {
		t.Fatal(err)
	}
	scope, err := service.ResolvePlatformScope(t.Context(), authenticated)
	if err != nil {
		t.Fatal(err)
	}
	return service, authenticated, scope
}

func newProject(t *testing.T, db *sql.DB, slug string) projects.Project {
	t.Helper()
	project, err := projects.NewSQLiteRepository(dbx.New(db, dbx.SQLite)).Create(t.Context(), "A regular project", slug)
	if err != nil {
		t.Fatal(err)
	}
	return project
}

func newStarter(t *testing.T, db *sql.DB) projects.Project {
	t.Helper()
	project, err := projects.NewSQLiteRepository(dbx.New(db, dbx.SQLite)).CreateStarter(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	return project
}

func addUserMembership(t *testing.T, db *sql.DB, projectID, userID string) {
	t.Helper()
	execSQL(t, db, "INSERT INTO users(project_id, id, email_normalized, status, created_at) VALUES (?, ?, ?, 'active', 'now')", projectID, userID, userID+"@example.test")
	execSQL(t, db, "INSERT INTO roles VALUES (?, 'reader', 'reader', '[]', 1)", projectID)
	execSQL(t, db, "INSERT INTO memberships VALUES (?, 'user', ?, 'reader', 'now')", projectID, userID)
}

func assertProjectSeed(t *testing.T, db *sql.DB, projectID string, owner identity.Principal) {
	t.Helper()
	wantRoles := map[string][]string{
		"owner":            {"audit.read", "bucket.create", "bucket.read", "collection.create", "collection.read", "function.manage", "membership.manage", "object.create", "object.delete", "object.read", "policy.manage", "record.delete", "record.read", "record.write", "secret.manage", "user.manage"},
		"administrator":    {"audit.read", "bucket.create", "bucket.read", "collection.read", "function.manage", "membership.manage", "object.create", "object.delete", "object.read", "policy.manage", "secret.manage", "user.manage"},
		"developer":        {"bucket.read", "collection.read"},
		"auditor":          {"audit.read"},
		"application user": {"object.create", "object.delete", "object.read", "record.delete", "record.read", "record.write"},
	}
	rows, err := db.QueryContext(t.Context(), "SELECT name, permissions_json FROM roles WHERE project_id = ?", projectID)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	for rows.Next() {
		var name string
		var raw []byte
		if err := rows.Scan(&name, &raw); err != nil {
			t.Fatal(err)
		}
		var permissions []string
		expected, ok := wantRoles[name]
		if err := json.Unmarshal(raw, &permissions); err != nil || !ok || permissions == nil || !slices.Equal(permissions, expected) {
			t.Errorf("role %q permissions = %s, want %v: %v", name, raw, expected, err)
		}
		delete(wantRoles, name)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	if len(wantRoles) != 0 {
		t.Fatalf("missing built-in roles: %v", wantRoles)
	}
	assertCount(t, db, 1, "SELECT count(*) FROM memberships WHERE project_id = ?", projectID)
	assertCount(t, db, 1, "SELECT count(*) FROM memberships WHERE project_id = ? AND principal_type = ? AND principal_id = ? AND role_id = 'owner'", projectID, owner.Type(), owner.ID())
	assertCount(t, db, 4, "SELECT count(*) FROM policies WHERE project_id = ?", projectID)
	assertCount(t, db, 1, "SELECT count(*) FROM policies WHERE project_id = ? AND resource_type = 'collection' AND action = 'collection.read' AND effect = 'allow'", projectID)
	assertCount(t, db, 1, "SELECT count(*) FROM policies WHERE project_id = ? AND resource_type = 'collection' AND action = 'collection.create' AND effect = 'allow' AND resource_id IS NULL AND version = 1", projectID)
}

func assertProjects(t *testing.T, service *admin.Service, authenticated auth.AuthenticatedPrincipal, want ...string) {
	t.Helper()
	var ids []string
	got, err := service.ListProjects(t.Context(), authenticated, projects.PagePosition{}, 0)
	if err != nil {
		t.Fatal(err)
	}
	for _, project := range got.Items {
		ids = append(ids, project.ID)
	}
	if !slices.Equal(ids, want) {
		t.Fatalf("ListProjects(%v, %q) = %v, want %v", authenticated.Principal().Type(), authenticated.Principal().ID(), ids, want)
	}
}

func assertProjectAudit(t *testing.T, db *sql.DB, action, projectID, actorID, requestID string) {
	t.Helper()
	assertCount(t, db, 1, "SELECT count(*) FROM audit_events WHERE project_id IS NULL AND actor_type = 'operator' AND actor_id = ? AND action = ? AND target_type = 'project' AND target_id = ? AND outcome = 'success' AND request_id = ?", actorID, action, projectID, requestID)
}

func assertCount(t *testing.T, db *sql.DB, want int, query string, args ...any) {
	t.Helper()
	var got int
	if err := db.QueryRowContext(t.Context(), query, args...).Scan(&got); err != nil || got != want {
		t.Fatalf("%s = %d, want %d: %v", query, got, want, err)
	}
}

func execSQL(t *testing.T, db *sql.DB, query string, args ...any) {
	t.Helper()
	if _, err := db.ExecContext(t.Context(), query, args...); err != nil {
		t.Fatal(err)
	}
}
