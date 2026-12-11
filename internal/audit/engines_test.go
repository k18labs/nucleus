package audit_test

import (
	"database/sql"
	"testing"
	"time"

	"github.com/k18labs/nucleus/internal/audit"
	"github.com/k18labs/nucleus/internal/identity"
	"github.com/k18labs/nucleus/internal/persistence/dbx"
	"github.com/k18labs/nucleus/internal/persistence/testdb/engines"
)

func TestAuditScopesAndCursorOnBothEngines(t *testing.T) {
	engines.Run(t, func(t *testing.T, raw *sql.DB, dialect dbx.Dialect) {
		ctx := t.Context()
		db := dbx.New(raw, dialect)
		repo := audit.NewRepository(db)
		const (
			projectA  = "00000000-0000-4000-8000-000000000001"
			projectB  = "00000000-0000-4000-8000-000000000002"
			userID    = "00000000-0000-4000-8000-000000000003"
			stamp     = "2026-12-09T10:00:00.123456Z"
			recordA   = "00000000-0000-4000-8000-000000000004"
			recordB   = "00000000-0000-4000-8000-000000000005"
			requestID = "00000000-0000-4000-8000-000000000006"
		)
		for _, projectID := range []string{projectA, projectB} {
			if _, err := db.ExecContext(ctx, "INSERT INTO projects(id,slug,name,status,created_at) VALUES(?,?,?,'active',?)", projectID, projectID, "Test", stamp); err != nil {
				t.Fatal(err)
			}
		}
		if _, err := db.ExecContext(ctx, "INSERT INTO users(project_id,id,email_normalized,status,created_at) VALUES(?,?,'user@example.test','active',?)", projectA, userID, stamp); err != nil {
			t.Fatal(err)
		}
		user, err := identity.NewPrincipal(userID, identity.PrincipalUser)
		if err != nil {
			t.Fatal(err)
		}
		scope, err := identity.NewProjectScope(user, projectA, "auditor", []string{"audit.read"})
		if err != nil {
			t.Fatal(err)
		}
		operator, err := identity.NewPrincipal("operator", identity.PrincipalOperator)
		if err != nil {
			t.Fatal(err)
		}
		platform, err := identity.NewPlatformScopeWithRole(operator, identity.PlatformRoleAuditor)
		if err != nil {
			t.Fatal(err)
		}
		meta := audit.Metadata{Action: "auth.login", TargetType: "operator", TargetID: operator.ID(), Outcome: "success", RequestID: requestID}
		event, err := repo.AppendPlatform(ctx, platform, meta)
		if err != nil {
			t.Fatal(err)
		}
		tx, err := db.BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback()
		if _, err := repo.AppendProjectAttemptTx(ctx, tx, projectB, &user, meta); err == nil {
			t.Fatal("cross-project event accepted an actor belonging to project A")
		}
		if _, err := repo.AppendProjectAttemptTx(ctx, tx, projectA, &user, meta); err != nil {
			t.Fatal(err)
		}
		if err := tx.Rollback(); err != nil {
			t.Fatal(err)
		}
		for _, id := range []string{recordA, recordB} {
			if _, err := db.ExecContext(ctx, `INSERT INTO audit_events(id, project_id, action, target_type, target_id, outcome, request_id, created_at)
				VALUES(?,?,'record.read','record',?,'success',?,?)`, id, projectA, id, requestID, stamp); err != nil {
				t.Fatal(err)
			}
		}
		if _, err := db.ExecContext(ctx, `INSERT INTO audit_events(id, project_id, action, target_type, target_id, outcome, request_id, created_at)
			VALUES(?,?,'record.read','record',?,'success',?,?)`, requestID, projectB, recordA, requestID, stamp); err != nil {
			t.Fatal(err)
		}
		events, err := repo.ListPlatform(ctx, platform, 10)
		if err != nil || len(events) != 1 || events[0].ID != event.ID || events[0].ProjectID != "" || !events[0].ActorPresent || !events[0].CreatedAt.Equal(event.CreatedAt) {
			t.Fatalf("platform events = %+v, %v, want only the appended platform event %+v", events, err, event)
		}
		first, next, err := repo.ListProjectPage(ctx, scope, audit.Position{}, 1)
		if err != nil || len(first) != 1 || first[0].ID != recordB || first[0].ActorPresent || next.ID != recordB {
			t.Fatalf("first project page = %+v, %+v, %v", first, next, err)
		}
		wantTimestamp, err := time.Parse(time.RFC3339Nano, stamp)
		if err != nil {
			t.Fatal(err)
		}
		if !first[0].CreatedAt.Equal(wantTimestamp) || first[0].CreatedAt.Location() != time.UTC {
			t.Fatalf("first timestamp = %v, want %v in UTC", first[0].CreatedAt, wantTimestamp)
		}
		second, next, err := repo.ListProjectPage(ctx, scope, next, 1)
		if err != nil || len(second) != 1 || second[0].ID != recordA || next != (audit.Position{}) {
			t.Fatalf("second project page = %+v, %+v, %v", second, next, err)
		}
		if _, err := db.ExecContext(ctx, `INSERT INTO audit_events(id, action, target_type, target_id, outcome, request_id, created_at)
			VALUES(?,'auth.login','operator',?,'success',?,?)`, userID, operator.ID(), requestID, "2000-01-01T00:00:00Z"); err != nil {
			t.Fatal(err)
		}
		first, next, err = repo.ListPlatformPage(ctx, platform, audit.Position{}, 1)
		if err != nil || len(first) != 1 || first[0].ID != event.ID || next.ID != event.ID {
			t.Fatalf("first platform page = %+v, %+v, %v", first, next, err)
		}
		second, next, err = repo.ListPlatformPage(ctx, platform, next, 1)
		if err != nil || len(second) != 1 || second[0].ID != userID || next != (audit.Position{}) {
			t.Fatalf("second platform page = %+v, %+v, %v", second, next, err)
		}
	})
}
