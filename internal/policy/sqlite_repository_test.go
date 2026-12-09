package policy

import (
	"context"
	"fmt"
	"path/filepath"
	"testing"

	"github.com/k18labs/nucleus/internal/identity"
	"github.com/k18labs/nucleus/internal/persistence/sqlite"
)

func TestAuthorizeCreateMatchesOnlyWildcardRules(t *testing.T) {
	req := Request{Scope: testScope(t), ResourceType: "record", Action: "record.read"}
	rule := Rule{ProjectID: req.Scope.ProjectID(), ResourceType: "record", Action: req.Action, Effect: EffectAllow, Condition: Expression{Op: OpTrue}}
	allowed, err := Authorize(req, []Rule{rule})
	if err != nil || !allowed {
		t.Fatalf("wildcard create = %v, %v", allowed, err)
	}
	rule.ResourceID = "existing"
	if allowed, err = Authorize(req, []Rule{rule}); err != nil || allowed {
		t.Fatalf("targeted create = %v, %v", allowed, err)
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
	repo := NewSQLiteRepository(db)
	load := func() ([]Rule, error) { return repo.ListRules(ctx, scope, "record", "record.read") }
	insert("other", "bad", "record", "record.read", "bad")
	insert(scope.ProjectID(), "bad-action", "record", "record.delete", "bad")
	insert(scope.ProjectID(), "bad-resource", "collection", "record.read", "bad")
	insert(scope.ProjectID(), "valid", "record", "record.read", `{"op":"eq","field":"record.owner","compare_field":"principal.id"}`)
	rules, err := load()
	if err != nil || len(rules) != 1 || rules[0].Condition.CompareField != "principal.id" || rules[0].ResourceID != "" || rules[0].ProjectID != scope.ProjectID() {
		t.Fatalf("rules = %+v, %v", rules, err)
	}
	if _, err := repo.ListRules(ctx, identity.ProjectScope{}, "record", "record.read"); err == nil {
		t.Fatal("missing scope accepted")
	}
	for _, bad := range []string{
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
