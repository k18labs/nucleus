package policy

import (
	"context"
	"fmt"
	"path/filepath"
	"testing"

	"github.com/k18labs/nucleus/internal/identity"
	"github.com/k18labs/nucleus/internal/persistence/dbx"
	"github.com/k18labs/nucleus/internal/persistence/sqlite"
)

func TestAuthorizeRequiresConcreteResourceID(t *testing.T) {
	req := Request{Scope: testScope(t), ResourceType: "record", Action: "record.read"}
	allow := Rule{ProjectID: req.Scope.ProjectID(), ResourceType: "record", Action: req.Action, Effect: EffectAllow, Condition: Expression{Op: OpTrue}}
	deny := allow
	deny.ResourceID, deny.Effect = "target", EffectDeny
	if allowed, err := Authorize(req, []Rule{allow, deny}); err == nil || allowed {
		t.Fatalf("ordinary read without ID = %v, %v", allowed, err)
	}
}

func TestWildcardModeForCreateAndCollectionList(t *testing.T) {
	base := testScope(t)
	scope, err := identity.NewProjectScope(base.Principal(), base.ProjectID(), base.RoleID(), []string{"record.read", "record.write", "collection.create", "collection.read"})
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ resource, action string }{{"record", "record.write"}, {"collection", "collection.create"}, {"collection", "collection.read"}} {
		req := Request{Scope: scope, ResourceType: tc.resource, Action: tc.action, Wildcard: true}
		rule := Rule{ProjectID: scope.ProjectID(), ResourceType: tc.resource, Action: tc.action, Effect: EffectAllow, Condition: Expression{Op: OpTrue}}
		if yes, err := Authorize(req, []Rule{rule}); !yes || err != nil {
			t.Fatalf("%s wildcard allow: %v %v", tc.action, yes, err)
		}
		rule.ResourceID = "existing"
		if yes, err := Authorize(req, []Rule{rule}); yes || err != nil {
			t.Fatalf("%s targeted allow affected baseline: %v %v", tc.action, yes, err)
		}
		req.ResourceID = "existing"
		if yes, err := Authorize(req, []Rule{rule}); yes || err == nil {
			t.Fatalf("%s wildcard with ID: %v %v", tc.action, yes, err)
		}
	}
	req := Request{Scope: scope, ResourceType: "record", Action: "record.read", Wildcard: true}
	if yes, err := Authorize(req, nil); yes || err == nil {
		t.Fatalf("record.read wildcard mode: %v %v", yes, err)
	}
}

func TestSQLiteRulesScopedBoundedAndValidated(t *testing.T) {
	ctx := context.Background()
	db, err := sqlite.Open(ctx, filepath.Join(t.TempDir(), "policy.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err = sqlite.Migrate(ctx, db); err != nil {
		t.Fatal(err)
	}
	scope := testScope(t)
	for _, p := range []string{scope.ProjectID(), "other"} {
		if _, err = db.Exec("INSERT INTO projects VALUES(?,?,?,'active','now')", p, p, p); err != nil {
			t.Fatal(err)
		}
	}
	insert := func(project, id, kind, action, condition string) {
		t.Helper()
		_, err := db.Exec("INSERT INTO policies(project_id,id,resource_type,action,effect,expression_json,version,created_at) VALUES(?,?,?,?,'allow',?,2,'now')", project, id, kind, action, condition)
		if err != nil {
			t.Fatal(err)
		}
	}
	repo := NewSQLiteRepository(dbx.New(db, dbx.SQLite))
	load := func() ([]Rule, error) { return repo.ListRules(ctx, scope, "record", "record.read", "") }
	insert("other", "bad", "record", "record.read", "bad")
	insert(scope.ProjectID(), "bad-action", "record", "record.delete", "bad")
	insert(scope.ProjectID(), "bad-resource", "collection", "record.read", "bad")
	insert(scope.ProjectID(), "valid", "record", "record.read", `{"op":"eq","field":"record.owner","compare_field":"principal.id"}`)
	rules, err := load()
	if err != nil || len(rules) != 1 || rules[0].Condition.CompareField != "principal.id" || rules[0].ResourceID != "" || rules[0].ProjectID != scope.ProjectID() {
		t.Fatalf("rules = %+v, %v", rules, err)
	}
	if _, err := repo.ListRules(ctx, identity.ProjectScope{}, "record", "record.read", ""); err == nil {
		t.Fatal("missing scope accepted")
	}
	for _, bad := range []string{
		`{"op":"true","field":null}`,
		`{"op":"true","field":""}`,
		`{"op":"true","children":[]}`,
		`{"op":"true","value":null}`,
		`{"op":"true","values":null}`,
		`{"op":"eq","field":"record.owner","compare_field":"principal.id","value":null}`,
		`{"op":"eq","field":"record.owner","value":{"kind":"string","string":"a","boolean":null}}`,
		`{"op":"unknown"}`,
		`{"op":"false","op":"true"}`,
		`{"Op":"true"}`,
		`{"op":"eq","field":"principal.id","value":{"kind":"string","ſtring":"a"}}`,
		`{"op":"eq","field":"principal.id","value":{"kind":"string","string":"` + string([]byte{0xff}) + `"}}`,
		`{"op":"and"}`,
		`{"op":"true","extra":true}`,
		`{"op":"true"} {}`,
		`{"op":"in","field":"record.owner","values":[{"kind":"string","string":"a"},{"kind":"integer","integer":1}]}`,
	} {
		if _, err := db.Exec("UPDATE policies SET expression_json=? WHERE id='valid'", bad); err != nil {
			t.Fatal(err)
		}
		if rules, err := load(); err == nil || len(rules) != 0 {
			t.Fatalf("bad expression %s: %+v %v", bad, rules, err)
		}
	}
	if _, err := db.Exec("UPDATE policies SET expression_json=? WHERE id='valid'", `{"op":"true"}`); err != nil {
		t.Fatal(err)
	}
	for i := 1; i < MaxRules; i++ {
		insert(scope.ProjectID(), fmt.Sprint(i), "record", "record.read", `{"op":"true"}`)
	}
	if rules, err := load(); err != nil || len(rules) != MaxRules {
		t.Fatalf("max rules: %d %v", len(rules), err)
	}
	insert(scope.ProjectID(), "overflow", "record", "record.read", `{"op":"true"}`)
	if rules, err := load(); err == nil || len(rules) != 0 {
		t.Fatalf("overflow: %d %v", len(rules), err)
	}
}
