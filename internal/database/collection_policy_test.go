package database

import (
	"errors"
	"testing"
	"time"

	"github.com/k18labs/nucleus/internal/persistence/dbx"
	"github.com/k18labs/nucleus/internal/policy"
)

func TestRecordCRUDUsesOnlyItsCollectionPolicies(t *testing.T) {
	ctx := t.Context()
	db, repo, scope, _ := setupRepository(t)
	scope = grantScope(t, scope, "record.write", "record.read", "record.delete")
	service := NewService(repo, policy.NewSQLiteRepository(dbx.New(db, dbx.SQLite)))
	open := createTestCollection(t, repo, scope, "open", nil)
	closed := createTestCollection(t, repo, scope, "closed", nil)
	for _, action := range []string{"record.write", "record.read", "record.delete"} {
		for id, effect := range map[string]string{open.ID: "allow", closed.ID: "deny"} {
			if _, err := db.ExecContext(ctx, `INSERT INTO policies(project_id,collection_id,id,resource_type,action,effect,expression_json,version,created_at)
				VALUES (?,?,hex(randomblob(16)),'record',?,?,'{"op":"true"}',1,'now')`, scope.ProjectID(), id, action, effect); err != nil {
				t.Fatal(err)
			}
		}
	}
	record, err := service.CreateRecord(ctx, scope, open.ID, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := service.CreateRecord(ctx, scope, closed.ID, nil); !errors.Is(err, ErrDenied) {
		t.Fatalf("closed create: %v", err)
	}
	other, err := repo.CreateRecord(ctx, scope, closed.ID, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := service.GetRecord(ctx, scope, open.ID, record.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := service.GetRecord(ctx, scope, closed.ID, other.ID); !errors.Is(err, ErrDenied) {
		t.Fatalf("closed read: %v", err)
	}
	rows, _, _, _, err := service.ListRecords(ctx, scope, open.ID, nil, time.Time{}, "", 1)
	if err != nil || len(rows) != 1 || rows[0].ID != record.ID {
		t.Fatalf("open list: %v %v", rows, err)
	}
	if _, _, _, _, err := service.ListRecords(ctx, scope, closed.ID, nil, time.Time{}, "", 1); !errors.Is(err, ErrDenied) {
		t.Fatalf("closed list: %v", err)
	}
	if _, err := service.UpdateRecord(ctx, scope, open.ID, record.ID, 1, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := service.UpdateRecord(ctx, scope, closed.ID, other.ID, 1, nil); !errors.Is(err, ErrDenied) {
		t.Fatalf("closed update: %v", err)
	}
	if err := service.DeleteRecord(ctx, scope, open.ID, record.ID, 2); err != nil {
		t.Fatal(err)
	}
	if err := service.DeleteRecord(ctx, scope, closed.ID, other.ID, 1); !errors.Is(err, ErrDenied) {
		t.Fatalf("closed delete: %v", err)
	}
}
