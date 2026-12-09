package admin_test

import (
	"database/sql"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/k18labs/nucleus/internal/admin"
	"github.com/k18labs/nucleus/internal/audit"
	"github.com/k18labs/nucleus/internal/database"
	"github.com/k18labs/nucleus/internal/identity"
	"github.com/k18labs/nucleus/internal/persistence/dbx"
	"github.com/k18labs/nucleus/internal/policy"
)

const ownedCondition = `{"op":"eq","field":"record.owner","compare_field":"principal.id"}`

func policyCollection(t *testing.T, db *sql.DB, owner identity.ProjectScope) (database.Repository, string) {
	t.Helper()
	repo := database.NewSQLiteRepository(dbx.New(db, dbx.SQLite))
	c, err := repo.CreateCollection(t.Context(), owner, "notes", database.CollectionSchema{Fields: map[string]database.Field{"owner": {Type: database.FieldTypeString, Required: true}}})
	if err != nil {
		t.Fatal(err)
	}
	return repo, c.ID
}

func TestPolicyReplacementPreservesLegacyRulesAndEmptyVersion(t *testing.T) {
	db, service, _, owner, _ := prepareProjectIdentity(t)
	ctx := audit.WithRequestID(t.Context(), "00000000-0000-4000-8000-000000000004")
	repo, collection := policyCollection(t, db, owner)
	data := map[string]json.RawMessage{"owner": json.RawMessage(`"other"`)}
	record, err := repo.CreateRecord(ctx, owner, collection, data)
	if err != nil {
		t.Fatal(err)
	}
	records := database.NewService(repo, policy.NewSQLiteRepository(dbx.New(db, dbx.SQLite)))
	execSQL(t, db, `INSERT INTO policies(project_id,id,resource_type,action,effect,expression_json,version,created_at) VALUES (?,'legacy','record','record.read','allow','{ "op": "true" }',5,'before')`, owner.ProjectID())
	set, err := service.ListPolicies(ctx, owner, collection, "record.read")
	if err != nil || set.Version != 0 || len(set.Rules) != 0 {
		t.Fatalf("initial set: %+v %v", set, err)
	}
	rules := []admin.PolicyRule{{Effect: policy.EffectAllow, Expression: json.RawMessage(ownedCondition)}, {Effect: policy.EffectDeny, Expression: json.RawMessage(`{"op":"true"}`)}}
	set, err = service.ReplacePolicy(ctx, owner, collection, "record.read", 0, rules)
	if err != nil || set.Version != 1 {
		t.Fatalf("first replacement: %+v %v", set, err)
	}
	if _, err := records.GetRecord(ctx, owner, collection, record.ID); !errors.Is(err, database.ErrDenied) {
		t.Fatalf("scoped deny with legacy allow: %v", err)
	}
	set, err = service.ListPolicies(ctx, owner, collection, "record.read")
	if err != nil || set.Version != 1 || len(set.Rules) != 2 || set.Rules[0].Effect != policy.EffectAllow || string(set.Rules[0].Expression) != ownedCondition {
		t.Fatalf("list: %+v %v", set, err)
	}
	set, err = service.ReplacePolicy(ctx, owner, collection, "record.read", 1, nil)
	if err != nil || set.Version != 2 || len(set.Rules) != 0 {
		t.Fatalf("clear: %+v %v", set, err)
	}
	if _, err := records.GetRecord(ctx, owner, collection, record.ID); err != nil {
		t.Fatal(err)
	}
	for _, stale := range []int64{0, 1} {
		if _, err := service.ReplacePolicy(ctx, owner, collection, "record.read", stale, rules); !errors.Is(err, database.ErrConflict) {
			t.Fatalf("stale %d after clear: %v", stale, err)
		}
	}
	set, err = service.ListPolicies(ctx, owner, collection, "record.read")
	if err != nil || set.Version != 2 || len(set.Rules) != 0 {
		t.Fatalf("empty head: %+v %v", set, err)
	}
	inherited := listedInheritance(t, set)
	if len(inherited) != 1 || inherited[0].Scope != "project" || inherited[0].ResourceID != "" || inherited[0].Effect != policy.EffectAllow || inherited[0].Version != 5 || string(inherited[0].Expression) != `{"op":"true"}` {
		t.Fatalf("restored legacy wildcard missing from policy list: %+v", inherited)
	}
	var events, legacy int
	err = db.QueryRowContext(ctx, `SELECT (SELECT count(*) FROM audit_events WHERE project_id=? AND actor_id=? AND target_id=? AND target_type='collection' AND action='policy.replace' AND outcome='success' AND request_id='00000000-0000-4000-8000-000000000004'),
		(SELECT count(*) FROM policies WHERE id='legacy' AND collection_id IS NULL AND expression_json='{ "op": "true" }' AND created_at='before' AND version=5)`, owner.ProjectID(), owner.Principal().ID(), collection).Scan(&events, &legacy)
	if err != nil || events != 2 || legacy != 1 {
		t.Fatalf("events=%d legacy=%d err=%v", events, legacy, err)
	}
}

type inheritedView struct {
	Scope      string          `json:"scope"`
	ResourceID string          `json:"resource_id"`
	Effect     policy.Effect   `json:"effect"`
	Expression json.RawMessage `json:"expression"`
	Version    int64           `json:"version"`
}

// Check the read-only context separately from the JSON sent back by an editor.
func listedInheritance(t *testing.T, set admin.PolicySet) []inheritedView {
	t.Helper()
	raw, err := json.Marshal(set)
	if err != nil {
		t.Fatal(err)
	}
	var view struct {
		InheritedRules []inheritedView `json:"inherited_rules"`
	}
	if err := json.Unmarshal(raw, &view); err != nil {
		t.Fatal(err)
	}
	if view.InheritedRules == nil {
		t.Fatal("policy list omits inherited_rules")
	}
	return view.InheritedRules
}

func TestInheritedRecordRulesOnlyDescribeRecordsInTargetCollection(t *testing.T) {
	db, svc, _, owner, _ := prepareProjectIdentity(t)
	ctx := t.Context()
	repo, collection := policyCollection(t, db, owner)
	sibling, err := repo.CreateCollection(ctx, owner, "sibling", database.CollectionSchema{Fields: map[string]database.Field{}})
	if err != nil {
		t.Fatal(err)
	}
	siblingRecord, err := repo.CreateRecord(ctx, owner, sibling.ID, nil)
	if err != nil {
		t.Fatal(err)
	}
	record, err := repo.CreateRecord(ctx, owner, collection, map[string]json.RawMessage{"owner": json.RawMessage(`"sample"`)})
	if err != nil {
		t.Fatal(err)
	}
	other := newProject(t, db, "other")
	insert := `INSERT INTO policies(project_id,id,resource_type,action,resource_id,effect,expression_json,version,created_at) VALUES (?,?,'record',?,?,?,'{"op":"true"}',3,'before')`
	for _, p := range []struct{ project, id, action, target, effect string }{
		{owner.ProjectID(), "baseline", "record.read", "", "allow"},
		{owner.ProjectID(), "this-record", "record.read", record.ID, "deny"},
		{owner.ProjectID(), "sibling-record", "record.read", siblingRecord.ID, "deny"},
		{owner.ProjectID(), "other-action", "record.delete", record.ID, "allow"},
		{owner.ProjectID(), "removed-record", "record.read", "gone", "allow"},
		{other.ID, "other-project", "record.read", record.ID, "deny"},
	} {
		execSQL(t, db, insert, p.project, p.id, p.action, p.target, p.effect)
	}
	rules := []admin.PolicyRule{{Effect: policy.EffectAllow, Expression: json.RawMessage(`{"op":"true"}`)}}
	if _, err := svc.ReplacePolicy(ctx, owner, collection, "record.read", 0, rules); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.ReplacePolicy(ctx, owner, collection, "record.read", 1, nil); err != nil {
		t.Fatal(err)
	}
	set, err := svc.ListPolicies(ctx, owner, collection, "record.read")
	if err != nil || set.Version != 2 || len(set.Rules) != 0 {
		t.Fatalf("cleared rules=%+v, err=%v", set, err)
	}
	inherited := listedInheritance(t, set)
	if len(inherited) != 2 {
		t.Fatalf("inherited rules: %+v", inherited)
	}
	var baseline, concrete bool
	for _, rule := range inherited {
		if rule.Scope == "project" && rule.ResourceID == "" && rule.Effect == policy.EffectAllow {
			baseline = true
		}
		if rule.Scope == "record" && rule.ResourceID == record.ID && rule.Effect == policy.EffectDeny && rule.Version == 3 && string(rule.Expression) == `{"op":"true"}` {
			concrete = true
		}
	}
	if !baseline || !concrete {
		t.Fatalf("inherited rules: %+v", inherited)
	}
	dataSvc := database.NewService(repo, policy.NewSQLiteRepository(dbx.New(db, dbx.SQLite)))
	if _, err := dataSvc.GetRecord(ctx, owner, collection, record.ID); !errors.Is(err, database.ErrDenied) {
		t.Fatalf("targeted inherited deny must override project allow: %v", err)
	}
}

func TestPolicyListValidatesHiddenLegacyRowsBeforeTargetFiltering(t *testing.T) {
	db, svc, _, owner, _ := prepareProjectIdentity(t)
	ctx := t.Context()
	repo, collection := policyCollection(t, db, owner)
	record, err := repo.CreateRecord(ctx, owner, collection, map[string]json.RawMessage{"owner": json.RawMessage(`"sample"`)})
	if err != nil {
		t.Fatal(err)
	}
	sibling, err := repo.CreateCollection(ctx, owner, "sibling", database.CollectionSchema{Fields: map[string]database.Field{"sibling_field": {Type: database.FieldTypeString}}})
	if err != nil {
		t.Fatal(err)
	}
	other, err := repo.CreateRecord(ctx, owner, sibling.ID, nil)
	if err != nil {
		t.Fatal(err)
	}
	dataSvc := database.NewService(repo, policy.NewSQLiteRepository(dbx.New(db, dbx.SQLite)))
	const insert = `INSERT INTO policies(project_id,id,resource_type,action,resource_id,effect,expression_json,version,created_at)
		VALUES (?,?,'record','record.read',?,?,?,?,'before')`
	const always = `{"op":"true"}`
	execSQL(t, db, insert, owner.ProjectID(), "baseline", "", "allow", always, 1)
	// Isolate the deliberately corrupt fixtures on a dedicated connection.
	conn, err := db.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if _, err := conn.ExecContext(ctx, "PRAGMA ignore_check_constraints=ON"); err != nil {
		t.Fatal(err)
	}
	defer conn.ExecContext(ctx, "PRAGMA ignore_check_constraints=OFF")
	for name, target := range map[string]string{"sibling": other.ID, "dangling": "hidden-missing-record"} {
		for _, tc := range []struct {
			name, expr, effect string
			version            any
			corrupt            bool
		}{
			{"invalid AST", `{"op":"hidden_bad_op"}`, "deny", 1, true},
			{"oversized expression", strings.Repeat(" ", policy.MaxPolicyBytes) + always, "deny", 1, true},
			{"fractional version", always, "deny", 1.5, true},
			{"invalid effect", always, "hidden_effect", 1, true},
			{"valid other schema", `{"op":"eq","field":"record.sibling_field","compare_field":"principal.id"}`, "deny", 1, false},
		} {
			t.Run(name+"/"+tc.name, func(t *testing.T) {
				if _, err := conn.ExecContext(ctx, insert, owner.ProjectID(), "hidden", target, tc.effect, tc.expr, tc.version); err != nil {
					t.Fatal(err)
				}
				defer execSQL(t, db, `DELETE FROM policies WHERE project_id=? AND id='hidden'`, owner.ProjectID())
				_, accessErr := dataSvc.GetRecord(ctx, owner, collection, record.ID)
				set, listErr := svc.ListPolicies(ctx, owner, collection, "record.read")
				if tc.corrupt {
					if !errors.Is(accessErr, database.ErrDenied) || !errors.Is(listErr, policy.ErrInvalidRules) {
						t.Fatalf("corrupt policy: CRUD=%v, list=%v", accessErr, listErr)
					}
					if len(set.Rules)+len(set.InheritedRules) != 0 || strings.Contains(listErr.Error(), target) || strings.Contains(listErr.Error(), "hidden_") {
						t.Fatalf("corrupt policy exposed hidden details: %+v, %v", set, listErr)
					}
				} else if accessErr != nil || listErr != nil || len(set.InheritedRules) != 1 || set.InheritedRules[0].Scope != "project" {
					t.Fatalf("valid hidden rule: CRUD=%v list=%+v, %v", accessErr, set, listErr)
				}
			})
		}
	}
}

func TestInheritedRuleListingRejectsOversizedEffectiveSet(t *testing.T) {
	db, svc, _, owner, _ := prepareProjectIdentity(t)
	_, collection := policyCollection(t, db, owner)
	execSQL(t, db, `WITH RECURSIVE n(i) AS (VALUES(1) UNION ALL SELECT i+1 FROM n WHERE i<257)
		INSERT INTO policies(project_id,id,resource_type,action,effect,expression_json,version,created_at)
		SELECT ?,printf('legacy-%d',i),'record','record.read','deny','{"op":"true"}',1,'before' FROM n`, owner.ProjectID())
	if _, err := svc.ListPolicies(t.Context(), owner, collection, "record.read"); !errors.Is(err, policy.ErrInvalidRules) {
		t.Fatalf("over-budget listing: %v", err)
	}
}

func TestPolicyManagementValidatesScopeSchemaBoundsAndPreview(t *testing.T) {
	db, service, login, owner, authenticated := prepareProjectIdentity(t)
	_, collection := policyCollection(t, db, owner)
	ctx := t.Context()
	sample := map[string]json.RawMessage{"owner": json.RawMessage(`"project-creator"`)}
	limited, err := identity.NewProjectScope(owner.Principal(), owner.ProjectID(), owner.RoleID(), []string{"record.read"})
	if err != nil {
		t.Fatal(err)
	}
	platform, err := login.ResolvePlatformScope(ctx, authenticated)
	if err != nil {
		t.Fatal(err)
	}
	other, err := service.CreateProject(ctx, platform, "Foreign", "foreign")
	if err != nil {
		t.Fatal(err)
	}
	foreign, err := login.ResolveProjectScope(ctx, authenticated, other.ID)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		scope identity.ProjectScope
		want  error
	}{{limited, admin.ErrDenied}, {foreign, admin.ErrNotFound}} {
		if _, err := service.ListPolicies(ctx, tc.scope, collection, "record.read"); !errors.Is(err, tc.want) {
			t.Fatalf("list: %v", err)
		}
		if _, err := service.ReplacePolicy(ctx, tc.scope, collection, "record.read", 0, nil); !errors.Is(err, tc.want) {
			t.Fatalf("replace: %v", err)
		}
		if _, err := service.PreviewPolicy(ctx, tc.scope, collection, "record.read", json.RawMessage(ownedCondition), sample); !errors.Is(err, tc.want) {
			t.Fatalf("preview: %v", err)
		}
	}
	for _, raw := range []string{`{"op":"false","op":"true"}`, `{"op":"eq","field":"record.unknown","compare_field":"principal.id"}`, `{"op":"eq","field":"record.owner","value":{"kind":"boolean","boolean":true}}`, strings.Repeat(" ", policy.MaxPolicyBytes) + `{"op":"true"}`} {
		rules := []admin.PolicyRule{{Effect: policy.EffectAllow, Expression: json.RawMessage(raw)}}
		if _, err := service.ReplacePolicy(ctx, owner, collection, "record.write", 0, rules); !errors.Is(err, database.ErrInvalid) {
			t.Fatalf("invalid AST replacement: %v", err)
		}
		if _, err := service.PreviewPolicy(ctx, owner, collection, "record.write", json.RawMessage(raw), sample); !errors.Is(err, database.ErrInvalid) {
			t.Fatalf("invalid AST preview: %v", err)
		}
	}
	for _, rules := range [][]admin.PolicyRule{make([]admin.PolicyRule, policy.MaxRules+1), {{Effect: "bogus", Expression: json.RawMessage(`{"op":"true"}`)}}} {
		if _, err := service.ReplacePolicy(ctx, owner, collection, "record.write", 0, rules); !errors.Is(err, database.ErrInvalid) {
			t.Fatalf("invalid rule set: %v", err)
		}
	}
	if _, err := service.ReplacePolicy(ctx, owner, collection, "collection.create", 0, nil); !errors.Is(err, database.ErrInvalid) {
		t.Fatalf("unsupported action: %v", err)
	}
	for _, bad := range []map[string]json.RawMessage{nil, {"owner": json.RawMessage("1")}, {"principal.id": json.RawMessage(`"other"`)}, {"owner": json.RawMessage(strings.Repeat(" ", database.MaxRecordBytes) + `"x"`)}} {
		if _, err := service.PreviewPolicy(ctx, owner, collection, "record.read", json.RawMessage(ownedCondition), bad); !errors.Is(err, database.ErrInvalid) {
			t.Fatalf("invalid sample: %v", err)
		}
	}
	// A preview with no records table must still evaluate solely against the sample.
	execSQL(t, db, "DROP TABLE records")
	manager, err := identity.NewProjectScope(owner.Principal(), owner.ProjectID(), owner.RoleID(), []string{"policy.manage"})
	if err != nil {
		t.Fatal(err)
	}
	actualID, _ := json.Marshal(owner.Principal().ID())
	sample["owner"] = actualID
	match, err := service.PreviewPolicy(ctx, manager, collection, "record.read", json.RawMessage(ownedCondition), sample)
	if err != nil || !match {
		t.Fatalf("preview caller: %t %v", match, err)
	}
	sample["owner"] = json.RawMessage(`"someone-else"`)
	match, err = service.PreviewPolicy(ctx, manager, collection, "record.read", json.RawMessage(ownedCondition), sample)
	if err != nil || match {
		t.Fatalf("preview someone else: %t %v", match, err)
	}
	var count int
	if err := db.QueryRowContext(ctx, `SELECT (SELECT count(*) FROM audit_events WHERE action LIKE 'policy.%') + (SELECT count(*) FROM policies WHERE collection_id IS NOT NULL) + (SELECT count(*) FROM collection_policy_versions)`).Scan(&count); err != nil || count != 0 {
		t.Fatalf("preview/invalid edit persisted %d changes: %v", count, err)
	}
}

func TestPolicyManagementRechecksRevokedPermission(t *testing.T) {
	db, service, _, owner, _ := prepareProjectIdentity(t)
	_, collection := policyCollection(t, db, owner)
	ctx := t.Context()
	execSQL(t, db, "DELETE FROM memberships WHERE project_id=? AND principal_id=?", owner.ProjectID(), owner.Principal().ID())
	if _, err := service.ReplacePolicy(ctx, owner, collection, "record.write", 0, nil); !errors.Is(err, admin.ErrDenied) {
		t.Errorf("stale edit: %v", err)
	}
	if _, err := service.ListPolicies(ctx, owner, collection, "record.write"); !errors.Is(err, admin.ErrDenied) {
		t.Errorf("stale list: %v", err)
	}
	if _, err := service.PreviewPolicy(ctx, owner, collection, "record.write", json.RawMessage(`{"op":"true"}`), map[string]json.RawMessage{"owner": json.RawMessage(`"other"`)}); !errors.Is(err, admin.ErrDenied) {
		t.Errorf("stale preview: %v", err)
	}
}

func TestPolicyReplacementCountsLegacyRulesAndListChecksStoredSchema(t *testing.T) {
	db, service, _, owner, _ := prepareProjectIdentity(t)
	_, collection := policyCollection(t, db, owner)
	ctx := t.Context()
	execSQL(t, db, `WITH RECURSIVE seq(i) AS (VALUES(1) UNION ALL SELECT i+1 FROM seq WHERE i<255)
		INSERT INTO policies(project_id,id,resource_type,resource_id,action,effect,expression_json,version,created_at)
		SELECT ?,printf('legacy-%d',i),'record',printf('r%d',i),'record.read','allow','{"op":"true"}',5,'before' FROM seq`, owner.ProjectID())
	rule := admin.PolicyRule{Effect: policy.EffectAllow, Expression: json.RawMessage(ownedCondition)}
	if _, err := service.ReplacePolicy(ctx, owner, collection, "record.read", 0, []admin.PolicyRule{rule, rule}); !errors.Is(err, database.ErrInvalid) {
		t.Fatalf("exceeded effective rule limit: %v", err)
	}
	if _, err := service.ReplacePolicy(ctx, owner, collection, "record.read", 0, []admin.PolicyRule{rule}); err != nil {
		t.Fatal(err)
	}
	execSQL(t, db, `UPDATE policies SET expression_json='{"op":"eq","field":"record.undeclared","compare_field":"principal.id"}' WHERE collection_id=?`, collection)
	if _, err := service.ListPolicies(ctx, owner, collection, "record.read"); !errors.Is(err, policy.ErrInvalidRules) {
		t.Fatalf("invalid stored schema binding: %v", err)
	}
}

func TestPolicyConcurrentWritersAndAuditRollback(t *testing.T) {
	db, service, _, owner, _ := prepareProjectIdentity(t)
	_, collection := policyCollection(t, db, owner)
	ctx := t.Context()
	start := make(chan struct{})
	results := make(chan error, 2)
	rules := []admin.PolicyRule{{Effect: policy.EffectDeny, Expression: json.RawMessage(`{"op":"true"}`)}}
	for range 2 {
		go func() {
			<-start
			_, err := service.ReplacePolicy(ctx, owner, collection, "record.delete", 0, rules)
			results <- err
		}()
	}
	close(start)
	a, b := <-results, <-results
	if a != nil {
		a, b = b, a
	}
	if a != nil || !errors.Is(b, database.ErrConflict) {
		t.Fatalf("concurrent replacements: %v, %v", a, b)
	}
	execSQL(t, db, `CREATE TRIGGER fail_policy_audit BEFORE INSERT ON audit_events WHEN NEW.action='policy.replace' BEGIN SELECT RAISE(ABORT,'audit unavailable'); END`)
	if _, err := service.ReplacePolicy(ctx, owner, collection, "record.delete", 1, nil); err == nil {
		t.Fatal("accepted edit without audit")
	}
	set, err := service.ListPolicies(ctx, owner, collection, "record.delete")
	if err != nil || set.Version != 1 || len(set.Rules) != 1 || set.Rules[0].Effect != policy.EffectDeny {
		t.Fatalf("audit rollback: %+v, %v", set, err)
	}
}
