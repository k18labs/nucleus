package admin_test

import (
	"errors"
	"testing"

	"github.com/k18labs/nucleus/internal/database"
	"github.com/k18labs/nucleus/internal/identity"
	"github.com/k18labs/nucleus/internal/persistence/dbx"
	"github.com/k18labs/nucleus/internal/policy"
)

func TestCollectionDiscoveryUsesCurrentPermissionsAndDenies(t *testing.T) {
	db, admin, login, owner, _ := prepareProjectIdentity(t)
	ctx := t.Context()
	data := database.NewService(database.NewSQLiteRepository(dbx.New(db, dbx.SQLite)), policy.NewSQLiteRepository(dbx.New(db, dbx.SQLite)))
	collection, err := data.CreateCollection(ctx, owner, "books", database.CollectionSchema{Fields: map[string]database.Field{}})
	if err != nil {
		t.Fatal(err)
	}
	check := func(scope identity.ProjectScope, visible bool) {
		t.Helper()
		list, err := data.ListCollections(ctx, scope, 20)
		if err != nil || visible && (len(list) != 1 || list[0].ID != collection.ID) || !visible && len(list) != 0 {
			t.Fatalf("discovery visible=%v returned %v, %v", visible, list, err)
		}
	}
	check(owner, true)
	for _, role := range []string{"administrator", "developer", "auditor"} {
		email := role + "@example.test"
		id := inviteProjectUser(t, admin, login, owner, email)
		_, actor := loginProjectUser(t, login, owner.ProjectID(), email)
		if _, err := login.ResolveProjectScope(ctx, actor, owner.ProjectID()); err == nil {
			t.Fatal("user without membership received project scope")
		}
		if err := admin.GrantRole(ctx, owner, identity.PrincipalUser, id, role); err != nil {
			t.Fatal(err)
		}
		scope, err := login.ResolveProjectScope(ctx, actor, owner.ProjectID())
		if err != nil {
			t.Fatal(err)
		}
		if role == "auditor" {
			if _, err := data.ListCollections(ctx, scope, 20); !errors.Is(err, database.ErrDenied) {
				t.Fatalf("without permission: %v", err)
			}
		} else {
			check(scope, true)
		}
	}
	execSQL(t, db, `INSERT INTO policies(project_id,id,resource_type,action,effect,expression_json,version,created_at)
		VALUES (?,'custom-deny','collection','collection.read','deny','{"op":"true"}',1,'before')`, owner.ProjectID())
	check(owner, false)
}
