package audit_test

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/k18labs/nucleus/internal/audit"
	"github.com/k18labs/nucleus/internal/identity"
	"github.com/k18labs/nucleus/internal/persistence/dbx"
	nucleussqlite "github.com/k18labs/nucleus/internal/persistence/sqlite"
)

func TestRepositoryAppendsAndListsOnlyWithinAuthenticatedScope(t *testing.T) {
	ctx := context.Background()
	db, err := nucleussqlite.Open(ctx, filepath.Join(t.TempDir(), "nucleus.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := nucleussqlite.Migrate(ctx, db); err != nil {
		t.Fatal(err)
	}
	for _, projectID := range []string{"project-a", "project-b"} {
		if _, err := db.ExecContext(ctx, `INSERT INTO projects(id,slug,name,status,created_at) VALUES(?,?,?,'active',?)`, projectID, projectID, projectID, "2026-12-09T00:00:00Z"); err != nil {
			t.Fatal(err)
		}
	}
	user, err := identity.NewPrincipal("user-a", identity.PrincipalUser)
	if err != nil {
		t.Fatal(err)
	}
	scopeA, err := identity.NewProjectScope(user, "project-a", "role-a", []string{"audit.read"})
	if err != nil {
		t.Fatal(err)
	}
	scopeB, err := identity.NewProjectScope(user, "project-b", "role-b", []string{"audit.read"})
	if err != nil {
		t.Fatal(err)
	}
	repo := audit.NewRepository(dbx.New(db, dbx.SQLite))
	for _, scope := range []identity.ProjectScope{scopeA, scopeB} {
		if _, err := repo.AppendProject(ctx, scope, audit.Metadata{
			Action: "record.read", TargetType: "record", TargetID: "record-a",
			Outcome: "success", RequestID: "550e8400-e29b-41d4-a716-446655440000",
		}); err != nil {
			t.Fatalf("AppendProject(%s): %v", scope.ProjectID(), err)
		}
	}
	events, err := repo.ListProject(ctx, scopeA, 10)
	if err != nil {
		t.Fatalf("ListProject(project-a): %v", err)
	}
	if len(events) != 1 || events[0].ProjectID != "project-a" || events[0].Actor.ID() != "user-a" {
		t.Fatalf("ListProject(project-a) = %#v, want only project-a event", events)
	}
	if _, err := repo.ListProject(ctx, identity.ProjectScope{}, 10); err == nil {
		t.Fatal("ListProject accepted an empty scope")
	}
	noRead, err := identity.NewProjectScope(user, "project-a", "role-a", []string{"record.read"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := repo.ListProject(ctx, noRead, 10); err == nil {
		t.Fatal("ListProject accepted a scope without audit.read")
	}
}

func TestRepositorySupportsPlatformEventsAndBoundsMetadata(t *testing.T) {
	ctx := context.Background()
	db, err := nucleussqlite.Open(ctx, filepath.Join(t.TempDir(), "nucleus.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := nucleussqlite.Migrate(ctx, db); err != nil {
		t.Fatal(err)
	}
	operator, err := identity.NewPrincipal("operator-a", identity.PrincipalOperator)
	if err != nil {
		t.Fatal(err)
	}
	platformScope, err := identity.NewPlatformScopeWithRole(operator, identity.PlatformRoleAuditor)
	if err != nil {
		t.Fatal(err)
	}
	repo := audit.NewRepository(dbx.New(db, dbx.SQLite))
	meta := audit.Metadata{Action: "operator.enroll", TargetType: "operator", TargetID: "operator-a", Outcome: "success", RequestID: "550e8400-e29b-41d4-a716-446655440000"}
	if _, err := repo.AppendPlatform(ctx, platformScope, meta); err != nil {
		t.Fatalf("AppendPlatform(): %v", err)
	}
	events, err := repo.ListPlatform(ctx, platformScope, 10)
	if err != nil {
		t.Fatalf("ListPlatform(): %v", err)
	}
	if len(events) != 1 || events[0].ProjectID != "" || events[0].Actor.Type() != identity.PrincipalOperator {
		t.Fatalf("ListPlatform() = %#v, want one platform event", events)
	}
	for _, invalid := range []audit.Metadata{
		{Action: "AUTH LOGIN", TargetType: "operator", TargetID: "operator-a", Outcome: "success", RequestID: "550e8400-e29b-41d4-a716-446655440000"},
		{Action: "operator.disable", TargetType: "operator", TargetID: string(make([]byte, 1000)), Outcome: "success", RequestID: "550e8400-e29b-41d4-a716-446655440000"},
		{Action: "operator.disable", TargetType: "operator", TargetID: "operator-a", Outcome: "secret", RequestID: "550e8400-e29b-41d4-a716-446655440000"},
	} {
		if _, err := repo.AppendPlatform(ctx, platformScope, invalid); err == nil {
			t.Errorf("AppendPlatform(%#v) succeeded, want validation error", invalid)
		}
	}
	if _, err := repo.ListPlatform(ctx, platformScope, 0); err == nil {
		t.Fatal("ListPlatform accepted an unbounded zero limit")
	}
}

func TestPlatformAuditAppendsUseCallerTransaction(t *testing.T) {
	ctx := context.Background()
	db, err := nucleussqlite.Open(ctx, filepath.Join(t.TempDir(), "nucleus.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := nucleussqlite.Migrate(ctx, db); err != nil {
		t.Fatal(err)
	}
	operator, err := identity.NewPrincipal("operator-a", identity.PrincipalOperator)
	if err != nil {
		t.Fatal(err)
	}
	platformScope, err := identity.NewPlatformScopeWithRole(operator, identity.PlatformRoleAuditor)
	if err != nil {
		t.Fatal(err)
	}
	repo := audit.NewRepository(dbx.New(db, dbx.SQLite))
	metadata := audit.Metadata{Action: "operator.enroll", TargetType: "operator", TargetID: "operator-a", Outcome: "success", RequestID: "550e8400-e29b-41d4-a716-446655440001"}
	tx, err := dbx.New(db, dbx.SQLite).BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if event, err := repo.AppendPlatformTx(ctx, tx, platformScope, metadata); err != nil || !event.ActorPresent {
		t.Fatalf("AppendPlatformTx() = %#v, %v", event, err)
	}
	if err := tx.Rollback(); err != nil {
		t.Fatal(err)
	}
	var count int
	if err := db.QueryRowContext(ctx, `SELECT count(*) FROM audit_events`).Scan(&count); err != nil {
		t.Fatal(err)
	}
	if count != 0 {
		t.Fatalf("rolled back audit rows = %d, want 0", count)
	}
	tx, err = dbx.New(db, dbx.SQLite).BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if event, err := repo.AppendPlatformAttemptTx(ctx, tx, nil, metadata); err != nil || event.ActorPresent {
		t.Fatalf("AppendPlatformAttemptTx(nil actor) = %#v, %v", event, err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	events, err := repo.ListPlatform(ctx, platformScope, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(events) != 1 || events[0].ActorPresent {
		t.Fatalf("ListPlatform() = %#v, want one unauthenticated event", events)
	}
}

func TestProjectAuditAppendsAreTransactionalAndScopeBound(t *testing.T) {
	ctx := context.Background()
	db, err := nucleussqlite.Open(ctx, filepath.Join(t.TempDir(), "nucleus.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := nucleussqlite.Migrate(ctx, db); err != nil {
		t.Fatal(err)
	}
	for _, projectID := range []string{"project-a", "project-b"} {
		if _, err := db.ExecContext(ctx, `INSERT INTO projects(id,slug,name,status,created_at) VALUES(?,?,?,'active',?)`, projectID, projectID, projectID, "2026-12-09T00:00:00Z"); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO users(project_id,id,email_normalized,status,created_at) VALUES('project-a','user-a','user@example.test','active','2026-12-09T00:00:00Z')`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO roles(project_id,id,name,permissions_json,version) VALUES('project-a','role-a','reader','[]',1)`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO memberships(project_id,principal_type,principal_id,role_id,created_at) VALUES('project-a','user','user-a','role-a','2026-12-09T00:00:00Z')`); err != nil {
		t.Fatal(err)
	}
	user, err := identity.NewPrincipal("user-a", identity.PrincipalUser)
	if err != nil {
		t.Fatal(err)
	}
	scope, err := identity.NewProjectScope(user, "project-a", "role-a", []string{"audit.read"})
	if err != nil {
		t.Fatal(err)
	}
	repo := audit.NewRepository(dbx.New(db, dbx.SQLite))
	metadata := audit.Metadata{Action: "auth.register", TargetType: "user", TargetID: "user-a", Outcome: "success", RequestID: "550e8400-e29b-41d4-a716-446655440002"}
	tx, err := dbx.New(db, dbx.SQLite).BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if event, err := repo.AppendProjectTx(ctx, tx, scope, metadata); err != nil || event.ProjectID != "project-a" {
		t.Fatalf("AppendProjectTx() = %#v, %v", event, err)
	}
	if err := tx.Rollback(); err != nil {
		t.Fatal(err)
	}
	var count int
	if err := db.QueryRowContext(ctx, `SELECT count(*) FROM audit_events`).Scan(&count); err != nil || count != 0 {
		t.Fatalf("audit rows after project rollback = %d, err %v; want 0", count, err)
	}
	tx, err = dbx.New(db, dbx.SQLite).BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := repo.AppendProjectTx(ctx, tx, scope, metadata); err != nil {
		t.Fatalf("AppendProjectTx(commit): %v", err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	eventsA, err := repo.ListProject(ctx, scope, 10)
	if err != nil || len(eventsA) != 1 || eventsA[0].ProjectID != "project-a" {
		t.Fatalf("ListProject(project-a) = %#v, %v", eventsA, err)
	}
	tx, err = dbx.New(db, dbx.SQLite).BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := repo.AppendProjectAttemptTx(ctx, tx, "project-b", &user, metadata); err == nil {
		_ = tx.Rollback()
		t.Fatal("AppendProjectAttemptTx accepted a project-a user for project-b")
	}
	_ = tx.Rollback()
	tx, err = dbx.New(db, dbx.SQLite).BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if event, err := repo.AppendProjectAttemptTx(ctx, tx, "project-b", nil, metadata); err != nil || event.ProjectID != "project-b" || event.ActorPresent {
		t.Fatalf("AppendProjectAttemptTx(anonymous) = %#v, %v", event, err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	tx, err = dbx.New(db, dbx.SQLite).BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := repo.AppendProjectAttemptTx(ctx, tx, "missing-project", nil, metadata); err == nil {
		_ = tx.Rollback()
		t.Fatal("AppendProjectAttemptTx accepted a missing project")
	}
	_ = tx.Rollback()
	var projectBCount int
	if err := db.QueryRowContext(ctx, `SELECT count(*) FROM audit_events WHERE project_id = 'project-b'`).Scan(&projectBCount); err != nil || projectBCount != 1 {
		t.Fatalf("project-b audit rows = %d, err %v; want one anonymous event", projectBCount, err)
	}
}
