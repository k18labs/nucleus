package database

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/k18labs/nucleus/internal/auth"
	"github.com/k18labs/nucleus/internal/identity"
	"github.com/k18labs/nucleus/internal/persistence/dbx"
	"github.com/k18labs/nucleus/internal/policy"
)

const always = `{"op":"true"}`
const owned = `{"op":"eq","field":"record.owner","compare_field":"principal.id"}`

func grantScope(t *testing.T, scope identity.ProjectScope, permissions ...string) identity.ProjectScope {
	t.Helper()
	s, err := identity.NewProjectScope(scope.Principal(), scope.ProjectID(), scope.RoleID(), permissions)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func addRule(t *testing.T, db *sql.DB, scope identity.ProjectScope, resourceType, action, resourceID, effect, expr string) {
	t.Helper()
	_, err := db.Exec(`INSERT INTO policies(project_id,id,resource_type,action,resource_id,effect,expression_json,version,created_at) VALUES(?,hex(randomblob(16)),?,?,?,?,?,1,'now')`, scope.ProjectID(), resourceType, action, resourceID, effect, expr)
	if err != nil {
		t.Fatal(err)
	}
}

func TestServiceCollectionAuthorization(t *testing.T) {
	ctx := context.Background()
	db, repo, a, b := setupRepository(t)
	svc := NewService(repo, policy.NewSQLiteRepository(dbx.New(db, dbx.SQLite)))
	schema := CollectionSchema{Fields: map[string]Field{}}
	grant := grantScope(t, a, "collection.create", "collection.read")
	addRule(t, db, b, "collection", "collection.create", "", "allow", always)
	if _, err := svc.CreateCollection(ctx, grant, "private", schema); !errors.Is(err, ErrDenied) {
		t.Fatalf("other project's allow: %v", err)
	}
	addRule(t, db, a, "collection", "collection.create", "", "allow", always)
	if _, err := svc.CreateCollection(ctx, a, "private", schema); !errors.Is(err, ErrDenied) {
		t.Fatalf("missing permission: %v", err)
	}
	c, err := svc.CreateCollection(ctx, grant, "private", schema)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := svc.CreateCollection(ctx, grant, "private", schema); !errors.Is(err, ErrConflict) {
		t.Fatalf("duplicate: %v", err)
	}
	createTestCollection(t, repo, a, "second", nil)
	addRule(t, db, a, "collection", "collection.read", c.ID, "allow", always)
	cs, err := svc.ListCollections(ctx, grant, 0)
	if err != nil || len(cs) != 1 || cs[0].ID != c.ID {
		t.Fatalf("list: %+v, %v", cs, err)
	}
}

func TestLegacyDeleteResyncRequiresUnconditionalReadAndNoKnownDeny(t *testing.T) {
	ctx := context.Background()
	db, repo, scope, _ := setupRepository(t)
	scope = grantScope(t, scope, "record.read")
	c := createTestCollection(t, repo, scope, "legacy-delete", map[string]Field{"owner": {Type: FieldTypeString}})
	svc := NewService(repo, policy.NewSQLiteRepository(dbx.New(db, dbx.SQLite)))
	addRule(t, db, scope, "record", "record.read", "", "allow", always)
	if err := svc.AuthorizeLegacyDeleteResync(ctx, scope, c.ID, "deleted-row"); err != nil {
		t.Fatalf("unconditional collection allow rejected: %v", err)
	}
	if _, err := db.ExecContext(ctx, `DELETE FROM policies WHERE project_id=? AND action='record.read'`, scope.ProjectID()); err != nil {
		t.Fatal(err)
	}
	addRule(t, db, scope, "record", "record.read", "deleted-row", "allow", always)
	if err := svc.AuthorizeLegacyDeleteResync(ctx, scope, c.ID, "deleted-row"); err != nil {
		t.Fatalf("exact-resource unconditional allow rejected: %v", err)
	}
	addRule(t, db, scope, "record", "record.read", "deleted-row", "deny", always)
	if err := svc.AuthorizeLegacyDeleteResync(ctx, scope, c.ID, "deleted-row"); !errors.Is(err, ErrLegacyDeleteHidden) {
		t.Fatalf("known row-specific deny authorized legacy resync: %v", err)
	}
	if _, err := db.ExecContext(ctx, `DELETE FROM policies WHERE project_id=? AND action='record.read'`, scope.ProjectID()); err != nil {
		t.Fatal(err)
	}
	addRule(t, db, scope, "record", "record.read", "", "allow", owned)
	if err := svc.AuthorizeLegacyDeleteResync(ctx, scope, c.ID, "deleted-row"); !errors.Is(err, ErrLegacyDeleteHidden) {
		t.Fatalf("row-dependent read authorized legacy resync without old values: %v", err)
	}
}

func TestServiceRecordDecisionsAndPatches(t *testing.T) {
	ctx := context.Background()
	db, repo, a, b := setupRepository(t)
	a = grantScope(t, a, "record.read", "record.write", "record.delete")
	b = grantScope(t, b, "record.read", "record.write", "record.delete")
	svc := NewService(repo, policy.NewSQLiteRepository(dbx.New(db, dbx.SQLite)))
	c := createTestCollection(t, repo, a, "docs", map[string]Field{"owner": {Type: FieldTypeString, Required: true}, "body": {Type: FieldTypeString}})
	mine := map[string]json.RawMessage{"owner": json.RawMessage(`"principal"`)}
	theirs := map[string]json.RawMessage{"owner": json.RawMessage(`"else"`)}
	for _, action := range []string{"record.write", "record.read", "record.delete"} {
		addRule(t, db, a, "record", action, "", "allow", owned)
		addRule(t, db, b, "record", action, "", "allow", always)
	}
	if _, err := svc.CreateRecord(ctx, a, c.ID, theirs); !errors.Is(err, ErrDenied) {
		t.Fatalf("create other owner: %v", err)
	}
	for _, bad := range []map[string]json.RawMessage{nil, {"owner": json.RawMessage("null")}, {"owner": json.RawMessage("5")}, {"id": json.RawMessage("1")}, {"unknown": json.RawMessage("1")}} {
		if _, err := svc.CreateRecord(ctx, a, c.ID, bad); !errors.Is(err, ErrInvalid) {
			t.Fatalf("invalid create: %v", err)
		}
	}
	mine["body"] = json.RawMessage(`"` + strings.Repeat("a", 3000) + `"`)
	r, err := svc.CreateRecord(ctx, a, c.ID, mine)
	if err != nil {
		t.Fatal(err)
	}
	other, err := repo.CreateRecord(ctx, a, c.ID, theirs)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := svc.GetRecord(ctx, b, c.ID, r.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("cross project read: %v", err)
	}
	if _, err := svc.GetRecord(ctx, a, c.ID, other.ID); !errors.Is(err, ErrDenied) {
		t.Fatalf("read other: %v", err)
	}
	if _, err := svc.UpdateRecord(ctx, a, c.ID, other.ID, 1, mine); !errors.Is(err, ErrDenied) {
		t.Fatalf("update old: %v", err)
	}
	if _, err := svc.UpdateRecord(ctx, a, c.ID, r.ID, 1, theirs); !errors.Is(err, ErrDenied) {
		t.Fatalf("update proposed: %v", err)
	}
	if err := svc.DeleteRecord(ctx, a, c.ID, other.ID, 1); !errors.Is(err, ErrDenied) {
		t.Fatalf("delete other: %v", err)
	}
	changed, err := svc.UpdateRecord(ctx, a, c.ID, r.ID, 1, map[string]json.RawMessage{"body": json.RawMessage(`"new"`)})
	if err != nil || changed.Version != 2 || string(changed.Data["owner"]) != `"principal"` {
		t.Fatalf("partial patch: %+v %v", changed, err)
	}
	if _, err := svc.UpdateRecord(ctx, a, c.ID, r.ID, 1, mine); !errors.Is(err, ErrConflict) {
		t.Fatalf("stale update: %v", err)
	}
	if err := svc.DeleteRecord(ctx, a, c.ID, r.ID, 1); !errors.Is(err, ErrConflict) {
		t.Fatalf("stale delete: %v", err)
	}
	if _, err := svc.GetRecord(ctx, a, c.ID, r.ID); err != nil {
		t.Fatal(err)
	}
	addRule(t, db, a, "record", "record.read", r.ID, "deny", always)
	if _, err := svc.GetRecord(ctx, a, c.ID, r.ID); !errors.Is(err, ErrDenied) {
		t.Fatalf("policy change: %v", err)
	}
	if err := svc.DeleteRecord(ctx, a, c.ID, r.ID, 2); err != nil {
		t.Fatal(err)
	}
}

func TestAuthorizeRecordEventReturnsOnlyCurrentDecision(t *testing.T) {
	ctx := context.Background()
	db, repo, scope, _ := setupRepository(t)
	scope = grantScope(t, scope, "record.read")
	svc := NewService(repo, policy.NewSQLiteRepository(dbx.New(db, dbx.SQLite)))
	c := createTestCollection(t, repo, scope, "realtime", map[string]Field{"visibility": {Type: FieldTypeString, Required: true}})
	addRule(t, db, scope, "record", "record.read", "", "allow", always)
	record, err := repo.CreateRecord(ctx, scope, c.ID, map[string]json.RawMessage{"visibility": json.RawMessage(`"public"`)})
	if err != nil {
		t.Fatal(err)
	}
	public := policy.String("public")
	filter := policy.Expression{Op: policy.OpEqual, Field: "record.visibility", Value: &public}
	allowed, err := svc.AuthorizeRecordEvent(ctx, scope, c.ID, record.ID, "record.created", &filter)
	if err != nil || !allowed {
		t.Fatalf("authorized current event = %v, %v", allowed, err)
	}
	addRule(t, db, scope, "record", "record.read", record.ID, "deny", always)
	allowed, err = svc.AuthorizeRecordEvent(ctx, scope, c.ID, record.ID, "record.updated", nil)
	if err != nil || allowed {
		t.Fatalf("record-specific deny should hide only the row event: %v, %v", allowed, err)
	}
	if _, err := db.Exec(`DELETE FROM policies WHERE project_id=? AND resource_id=? AND action='record.read' AND effect='deny'`, scope.ProjectID(), record.ID); err != nil {
		t.Fatal(err)
	}
	addRule(t, db, scope, "record", "record.read", "", "deny", always)
	if _, err := svc.AuthorizeRecordEvent(ctx, scope, c.ID, record.ID, "record.updated", nil); !errors.Is(err, ErrDenied) {
		t.Fatalf("collection-wide denial should revoke subscription: %v", err)
	}
	if _, err := db.Exec(`DELETE FROM policies WHERE project_id=? AND action='record.read' AND effect='deny'`, scope.ProjectID()); err != nil {
		t.Fatal(err)
	}
	private := policy.String("private")
	filter.Value = &private
	allowed, err = svc.AuthorizeRecordEvent(ctx, scope, c.ID, record.ID, "record.updated", &filter)
	if err != nil || allowed {
		t.Fatalf("nonmatching event = %v, %v", allowed, err)
	}
	if err := repo.DeleteRecord(ctx, scope, c.ID, record.ID, record.Version); err != nil {
		t.Fatal(err)
	}
	allowed, err = svc.AuthorizeRecordEvent(ctx, scope, c.ID, record.ID, "record.deleted", nil)
	if err != nil || !allowed {
		t.Fatalf("static delete authorization = %v, %v", allowed, err)
	}
	allowed, err = svc.AuthorizeRecordEvent(ctx, scope, c.ID, record.ID, "record.deleted", &filter)
	if err != nil || !allowed {
		t.Fatalf("unknown historical filter membership should authorize only a safe invalidation cue = %v, %v", allowed, err)
	}
}

func TestAuthorizeRealtimeRecordEventCombinesRecordAndResyncDecision(t *testing.T) {
	ctx := context.Background()
	db, repo, scope, _ := setupRepository(t)
	scope = grantScope(t, scope, "record.read")
	svc := NewService(repo, policy.NewSQLiteRepository(dbx.New(db, dbx.SQLite)))
	c := createTestCollection(t, repo, scope, "realtime-combined", map[string]Field{"visibility": {Type: FieldTypeString, Required: true}})
	addRule(t, db, scope, "record", "record.read", "", "allow", always)
	record, err := repo.CreateRecord(ctx, scope, c.ID, map[string]json.RawMessage{"visibility": json.RawMessage(`"public"`)})
	if err != nil {
		t.Fatal(err)
	}
	allowed, err := svc.AuthorizeRealtimeRecordEvent(ctx, scope, c.ID, record.ID, "record.created", nil)
	if err != nil || !allowed {
		t.Fatalf("combined event/resync authorization = %v, %v; want allowed", allowed, err)
	}
	addRule(t, db, scope, "record", "record.read", record.ID, "deny", always)
	allowed, err = svc.AuthorizeRealtimeRecordEvent(ctx, scope, c.ID, record.ID, "record.updated", nil)
	if err != nil || allowed {
		t.Fatalf("record-specific denial = %v, %v; want hidden event without revocation", allowed, err)
	}
	addRule(t, db, scope, "record", "record.read", "", "deny", always)
	if _, err := svc.AuthorizeRealtimeRecordEvent(ctx, scope, c.ID, record.ID, "record.updated", nil); !errors.Is(err, ErrDenied) {
		t.Fatalf("collection-wide denial error = %v, want ErrDenied", err)
	}
}

func TestAuthorizeCollectionResyncAcceptsRecordScopedGrantButKeepsCollectionDeny(t *testing.T) {
	ctx := context.Background()
	db, repo, scope, _ := setupRepository(t)
	scope = grantScope(t, scope, "record.read", "record.write")
	svc := NewService(repo, policy.NewSQLiteRepository(dbx.New(db, dbx.SQLite)))
	c := createTestCollection(t, repo, scope, "resync-row-grant", map[string]Field{"owner": {Type: FieldTypeString}})
	allowedRow, err := repo.CreateRecord(ctx, scope, c.ID, map[string]json.RawMessage{"owner": json.RawMessage(`"principal"`)})
	if err != nil {
		t.Fatal(err)
	}
	_, err = repo.CreateRecord(ctx, scope, c.ID, map[string]json.RawMessage{"owner": json.RawMessage(`"other"`)})
	if err != nil {
		t.Fatal(err)
	}
	addRule(t, db, scope, "record", "record.read", allowedRow.ID, "allow", always)
	if err := svc.AuthorizeCollectionResync(ctx, scope, c.ID); err != nil {
		t.Fatalf("record-specific snapshot grant did not authorize resync: %v", err)
	}
	rows, _, _, _, err := svc.ListRecords(ctx, scope, c.ID, nil, time.Time{}, "", 10)
	if err != nil || len(rows) != 1 || rows[0].ID != allowedRow.ID {
		t.Fatalf("row grant snapshot = %+v, %v; want only authorized row", rows, err)
	}
	addRule(t, db, scope, "record", "record.read", "", "deny", always)
	if err := svc.AuthorizeCollectionResync(ctx, scope, c.ID); !errors.Is(err, ErrDenied) {
		t.Fatalf("collection-wide deny was bypassed by row grant: %v", err)
	}
}

func TestServiceListsAllowedCollectionBeyondFirstCandidateBatch(t *testing.T) {
	ctx := context.Background()
	db, repo, a, _ := setupRepository(t)
	a = grantScope(t, a, "collection.read")
	_, err := db.Exec(`WITH RECURSIVE seq(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM seq WHERE i<203)
 INSERT INTO collections(project_id,id,name,schema_json,schema_version,created_at) SELECT ?,printf('%03d',i),printf('%03d',i),'{"fields":{}}',1,? FROM seq`, a.ProjectID(), sqliteTimestamp(time.Now()))
	if err != nil {
		t.Fatal(err)
	}
	addRule(t, db, a, "collection", "collection.read", "203", "allow", always)
	svc := NewService(repo, policy.NewSQLiteRepository(dbx.New(db, dbx.SQLite)))
	cs, err := svc.ListCollections(ctx, a, 1)
	if err != nil || len(cs) != 1 || cs[0].ID != "203" {
		t.Fatalf("targeted list: %+v, %v", cs, err)
	}
	addRule(t, db, a, "collection", "collection.read", "", "allow", always)
	addRule(t, db, a, "collection", "collection.read", "001", "deny", always)
	cs, err = svc.ListCollections(ctx, a, 1)
	if err != nil || len(cs) != 1 || cs[0].ID != "002" {
		t.Fatalf("wildcard with deny: %+v, %v", cs, err)
	}
}

func TestServiceChecksRulesBeforeCollectionLookup(t *testing.T) {
	ctx := context.Background()
	db, repo, a, _ := setupRepository(t)
	a = grantScope(t, a, "record.read")
	c := createTestCollection(t, repo, a, "docs", nil)
	svc := NewService(repo, policy.NewSQLiteRepository(dbx.New(db, dbx.SQLite)))
	denied := func() {
		t.Helper()
		for _, id := range []string{c.ID, "absent"} {
			_, _, _, _, err := svc.ListRecords(ctx, a, id, nil, time.Time{}, "", 1)
			if !errors.Is(err, ErrDenied) {
				t.Errorf("lookup with unavailable rules, collection %s: %v", id, err)
			}
		}
	}
	denied()
	addRule(t, db, a, "record", "record.read", "", "deny", always)
	denied()
	addRule(t, db, a, "record", "record.read", "", "allow", `{"op":"unknown"}`)
	denied()
	if _, err := db.Exec("DELETE FROM policies WHERE effect='deny'"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("UPDATE policies SET expression_json=?", always); err != nil {
		t.Fatal(err)
	}
	if _, _, _, _, err := svc.ListRecords(ctx, a, "absent", nil, time.Time{}, "", 1); !errors.Is(err, ErrNotFound) {
		t.Fatalf("authorized missing collection: %v", err)
	}
}

func TestServiceChecksResourceSelectorBeforeCollectionLookup(t *testing.T) {
	ctx := context.Background()
	db, repo, a, _ := setupRepository(t)
	a = grantScope(t, a, "record.read", "record.write", "record.delete")
	c := createTestCollection(t, repo, a, "docs", nil)
	allowed, err := repo.CreateRecord(ctx, a, c.ID, nil)
	if err != nil {
		t.Fatal(err)
	}
	hidden, err := repo.CreateRecord(ctx, a, c.ID, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, action := range []string{"record.read", "record.write", "record.delete"} {
		addRule(t, db, a, "record", action, allowed.ID, "allow", always)
	}
	svc := NewService(repo, policy.NewSQLiteRepository(dbx.New(db, dbx.SQLite)))
	for _, collectionID := range []string{c.ID, "absent-collection"} {
		if _, err := svc.CreateRecord(ctx, a, collectionID, map[string]json.RawMessage{}); !errors.Is(err, ErrDenied) {
			t.Errorf("create collection %q: %v", collectionID, err)
		}
		for _, recordID := range []string{hidden.ID, "absent-record"} {
			if _, err := svc.GetRecord(ctx, a, collectionID, recordID); !errors.Is(err, ErrDenied) {
				t.Errorf("get %q/%q: %v", collectionID, recordID, err)
			}
			if _, err := svc.UpdateRecord(ctx, a, collectionID, recordID, 1, nil); !errors.Is(err, ErrDenied) {
				t.Errorf("update %q/%q: %v", collectionID, recordID, err)
			}
			if err := svc.DeleteRecord(ctx, a, collectionID, recordID, 1); !errors.Is(err, ErrDenied) {
				t.Errorf("delete %q/%q: %v", collectionID, recordID, err)
			}
		}
	}
	if _, err := svc.GetRecord(ctx, a, c.ID, allowed.ID); err != nil {
		t.Fatalf("exact selector: %v", err)
	}
	if _, err := svc.GetRecord(ctx, a, "absent-collection", allowed.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("matching selector against absent collection: %v", err)
	}
	rows, _, _, _, err := svc.ListRecords(ctx, a, c.ID, nil, time.Time{}, "", 2)
	if err != nil || len(rows) != 1 || rows[0].ID != allowed.ID {
		t.Fatalf("targeted-only listing = %+v, %v", rows, err)
	}
}

func TestServiceOptionalPolicyOperandsDenyOnlyAffectedCandidates(t *testing.T) {
	ctx := context.Background()
	db, repo, a, _ := setupRepository(t)
	a = grantScope(t, a, "record.read")
	c := createTestCollection(t, repo, a, "docs", map[string]Field{"owner": {Type: FieldTypeString, Nullable: true}})
	addRule(t, db, a, "record", "record.read", "", "allow", owned)
	// Stable timestamp and IDs put both forms of missing data between visible rows.
	for _, row := range []struct{ id, data string }{
		{"a", `{"owner":"principal"}`}, {"b", `{}`}, {"c", `{"owner":null}`}, {"d", `{"owner":"principal"}`}, {"e", `{"owner":"principal"}`},
	} {
		_, err := db.Exec(`INSERT INTO records(project_id,collection_id,id,data_json,version,created_at,updated_at) VALUES(?,?,?,?,1,?,?)`, a.ProjectID(), c.ID, row.id, row.data, sqliteTimestamp(c.CreatedAt), sqliteTimestamp(c.CreatedAt))
		if err != nil {
			t.Fatal(err)
		}
	}
	svc := NewService(repo, policy.NewSQLiteRepository(dbx.New(db, dbx.SQLite)))
	items, _, id, more, err := svc.ListRecords(ctx, a, c.ID, nil, time.Time{}, "", 5)
	if err != nil || len(items) != 3 || items[0].ID != "a" || items[1].ID != "d" || items[2].ID != "e" || id != "e" || more {
		t.Fatalf("optional policy operands: %+v %s %v %v", items, id, more, err)
	}
	for _, id := range []string{"b", "c"} {
		if _, err := svc.GetRecord(ctx, a, c.ID, id); !errors.Is(err, ErrDenied) {
			t.Fatalf("get missing operand %s: %v", id, err)
		}
	}
	// A bad persisted rule aborts the whole page even after valid rows.
	addRule(t, db, a, "record", "record.read", "c", "allow", `{"op":"eq","field":"record.unknown","compare_field":"principal.id"}`)
	if items, _, _, _, err := svc.ListRecords(ctx, a, c.ID, nil, time.Time{}, "", 5); !errors.Is(err, ErrDenied) || len(items) != 0 {
		t.Fatalf("malformed policy: %+v %v", items, err)
	}
}

func TestServicePreservesPolicyReadFailure(t *testing.T) {
	db, repo, scope, _ := setupRepository(t)
	scope = grantScope(t, scope, "collection.read")
	addRule(t, db, scope, "collection", "collection.read", "", "allow", always)
	svc := NewService(repo, policy.NewSQLiteRepository(dbx.New(db, dbx.SQLite)))
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	items, err := svc.ListCollections(ctx, scope, 10)
	if len(items) != 0 || !errors.Is(err, ErrUnavailable) || !errors.Is(err, context.Canceled) || errors.Is(err, ErrDenied) {
		t.Fatalf("failed policy query returned %v, %v", items, err)
	}
}

func TestOversizedStoredRuleDisablesEntireAction(t *testing.T) {
	ctx := context.Background()
	db, repo, a, _ := setupRepository(t)
	a = grantScope(t, a, "record.read")
	c := createTestCollection(t, repo, a, "docs", nil)
	r, err := repo.CreateRecord(ctx, a, c.ID, nil)
	if err != nil {
		t.Fatal(err)
	}
	addRule(t, db, a, "record", "record.read", "", "allow", always)
	rules := policy.NewSQLiteRepository(dbx.New(db, dbx.SQLite))
	svc := NewService(repo, rules)
	if _, err := svc.GetRecord(ctx, a, c.ID, r.ID); err != nil {
		t.Fatal(err)
	}
	// This is below SQLite's character limit but above the policy byte limit.
	expr := `{"op":"eq","field":"principal.id","value":{"kind":"string","string":"` + strings.Repeat("界", 6000) + `"}}`
	addRule(t, db, a, "record", "record.read", "", "deny", expr)
	if got, err := rules.ListRules(ctx, a, "record", "record.read", ""); err == nil || len(got) != 0 {
		t.Fatalf("oversized rule: %+v %v", got, err)
	}
	if _, err := svc.GetRecord(ctx, a, c.ID, r.ID); !errors.Is(err, ErrDenied) {
		t.Fatalf("oversized policy did not deny: %v", err)
	}
}

type countingRules struct {
	policy.Repository
	calls int
}

func (r *countingRules) ListRules(ctx context.Context, s identity.ProjectScope, k, a, collectionID string) ([]policy.Rule, error) {
	r.calls++
	return r.Repository.ListRules(ctx, s, k, a, collectionID)
}

func TestServiceListScansBoundedCandidatesAndFiltersBeforePagination(t *testing.T) {
	ctx := context.Background()
	db, repo, a, _ := setupRepository(t)
	a = grantScope(t, a, "record.read")
	rules := &countingRules{Repository: policy.NewSQLiteRepository(dbx.New(db, dbx.SQLite))}
	svc := NewService(repo, rules)
	c := createTestCollection(t, repo, a, "many", map[string]Field{"i": {Type: FieldTypeInteger}, "visible": {Type: FieldTypeBoolean}})
	addRule(t, db, a, "record", "record.read", "", "allow", `{"op":"eq","field":"record.visible","value":{"kind":"boolean","boolean":true}}`)
	_, err := db.Exec(`WITH RECURSIVE seq(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM seq WHERE i<1004)
 INSERT INTO records SELECT ?,?,printf('%04d',i), '{"i":'||i||',"visible":'||CASE WHEN i BETWEEN 1001 AND 1003 THEN 'true' ELSE 'false' END||'}',1,?,? FROM seq`, a.ProjectID(), c.ID, sqliteTimestamp(c.CreatedAt), sqliteTimestamp(c.CreatedAt))
	if err != nil {
		t.Fatal(err)
	}
	threshold := policy.Integer(1002)
	filter := &policy.Expression{Op: policy.OpGreaterThanOrEqual, Field: "record.i", Value: &threshold}
	rs, at, id, more, err := svc.ListRecords(ctx, a, c.ID, filter, time.Time{}, "", 1)
	if err != nil || len(rs) != 0 || id != "1000" || !more || rules.calls != 1 {
		t.Fatalf("scan budget: %d %s %v loads=%d %v", len(rs), id, more, rules.calls, err)
	}
	rs, at, id, more, err = svc.ListRecords(ctx, a, c.ID, filter, at, id, 1)
	if err != nil || len(rs) != 1 || rs[0].ID != "1002" || id != "1002" || !more {
		t.Fatalf("page 2: %+v %s %v %v", rs, id, more, err)
	}
	rs, _, id, more, err = svc.ListRecords(ctx, a, c.ID, filter, at, id, 2)
	if err != nil || len(rs) != 1 || rs[0].ID != "1003" || id != "1004" || more {
		t.Fatalf("final: %+v %s %v %v", rs, id, more, err)
	}
	if _, err := db.Exec("UPDATE policies SET expression_json=?, version=2 WHERE project_id=?", always, a.ProjectID()); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ limit, want int }{{0, 50}, {201, 200}} {
		rs, _, _, more, err = svc.ListRecords(ctx, a, c.ID, nil, time.Time{}, "", tc.limit)
		if err != nil || len(rs) != tc.want || !more {
			t.Fatalf("limit %d: %d %v %v", tc.limit, len(rs), more, err)
		}
	}
	for _, name := range []string{"principal.id", "record.project_id", "record.unknown"} {
		bad := &policy.Expression{Op: policy.OpEqual, Field: name, CompareField: name}
		if _, _, _, _, err := svc.ListRecords(ctx, a, c.ID, bad, time.Time{}, "", 1); !errors.Is(err, ErrInvalid) {
			t.Fatalf("filter %s: %v", name, err)
		}
	}
	if _, err := db.Exec("UPDATE policies SET expression_json=? WHERE project_id=?", `{"op":"unknown"}`, a.ProjectID()); err != nil {
		t.Fatal(err)
	}
	if rs, _, _, _, err := svc.ListRecords(ctx, a, c.ID, nil, time.Time{}, "", 1); !errors.Is(err, ErrDenied) || len(rs) != 0 {
		t.Fatalf("malformed rules: %+v %v", rs, err)
	}
}

func TestServiceUsesScopeFromCurrentMembership(t *testing.T) {
	ctx := context.Background()
	db, repo, a, _ := setupRepository(t)
	pw, err := auth.NewPasswordManager(auth.PasswordParams{MemoryKiB: 8192, Iterations: 1, Threads: 1}, 1)
	if err != nil {
		t.Fatal(err)
	}
	login, err := auth.NewService(dbx.New(db, dbx.SQLite), pw)
	if err != nil {
		t.Fatal(err)
	}
	const email, password = "member@example.test", "a long user password for tests"
	challenge, err := login.RegisterUser(ctx, a.ProjectID(), email, password)
	if err != nil {
		t.Fatal(err)
	}
	if err = login.VerifyEmail(ctx, a.ProjectID(), challenge.Token); err != nil {
		t.Fatal(err)
	}
	if _, err = db.Exec(`INSERT INTO roles VALUES(?,'member','member','["record.read"]',1)`, a.ProjectID()); err != nil {
		t.Fatal(err)
	}
	if _, err = db.Exec(`INSERT INTO memberships VALUES(?,'user',?,'member','now')`, a.ProjectID(), challenge.UserID); err != nil {
		t.Fatal(err)
	}
	cred, err := login.AuthenticateUser(ctx, a.ProjectID(), email, password)
	if err != nil {
		t.Fatal(err)
	}
	c := createTestCollection(t, repo, a, "docs", nil)
	r, err := repo.CreateRecord(ctx, a, c.ID, nil)
	if err != nil {
		t.Fatal(err)
	}
	addRule(t, db, a, "record", "record.read", "", "allow", always)
	svc := NewService(repo, policy.NewSQLiteRepository(dbx.New(db, dbx.SQLite)))
	read := func() error {
		p, err := login.ValidateAccess(ctx, cred.AccessToken)
		if err != nil {
			return err
		}
		scope, err := login.ResolveProjectScope(ctx, p, a.ProjectID())
		if err != nil {
			return err
		}
		_, err = svc.GetRecord(ctx, scope, c.ID, r.ID)
		return err
	}
	if err := read(); err != nil {
		t.Fatal(err)
	}
	if _, err = db.Exec("UPDATE roles SET permissions_json='[]', version=2 WHERE project_id=? AND id='member'", a.ProjectID()); err != nil {
		t.Fatal(err)
	}
	if err := read(); !errors.Is(err, ErrDenied) {
		t.Fatalf("role removal: %v", err)
	}
	if _, err = db.Exec("DELETE FROM memberships WHERE project_id=? AND principal_id=?", a.ProjectID(), challenge.UserID); err != nil {
		t.Fatal(err)
	}
	if err := read(); !errors.Is(err, auth.ErrProjectAccessDenied) {
		t.Fatalf("membership removal: %v", err)
	}
}

type snapshotRepository struct {
	Repository
	row Record
}

func (r snapshotRepository) GetRecord(context.Context, identity.ProjectScope, string, string) (Record, error) {
	return r.row, nil
}

func TestPatchPreservesRepositorySnapshot(t *testing.T) {
	db, repo, scope, _ := setupRepository(t)
	scope = grantScope(t, scope, "record.write")
	addRule(t, db, scope, "record", "record.write", "", "allow", always)
	c := createTestCollection(t, repo, scope, "notes", map[string]Field{"n": {Type: FieldTypeInteger}})
	for _, snapshot := range []map[string]json.RawMessage{nil, {"n": json.RawMessage("1")}} {
		row, err := repo.CreateRecord(t.Context(), scope, c.ID, snapshot)
		if err != nil {
			t.Fatal(err)
		}
		row.Data = snapshot
		svc := NewService(snapshotRepository{repo, row}, policy.NewSQLiteRepository(dbx.New(db, dbx.SQLite)))
		updated, err := svc.UpdateRecord(t.Context(), scope, c.ID, row.ID, 1, map[string]json.RawMessage{"n": json.RawMessage("2")})
		if err != nil || string(updated.Data["n"]) != "2" || (snapshot != nil && string(snapshot["n"]) != "1") {
			t.Fatalf("patch result %v, prior snapshot %v, error %v", updated.Data, snapshot, err)
		}
	}
}

func TestMalformedPolicyVersionDeniesEntireAction(t *testing.T) {
	db, repo, scope, _ := setupRepository(t)
	scope = grantScope(t, scope, "collection.create")
	addRule(t, db, scope, "collection", "collection.create", "", "allow", always)
	addRule(t, db, scope, "collection", "collection.create", "", "deny", always)
	rules := policy.NewSQLiteRepository(dbx.New(db, dbx.SQLite))
	svc := NewService(repo, rules)
	for _, version := range []any{"invalid", 1.5, []byte("2")} {
		if _, err := db.Exec("UPDATE policies SET version=? WHERE project_id=? AND effect='deny'", version, scope.ProjectID()); err != nil {
			t.Fatal(err)
		}
		got, err := rules.ListRules(t.Context(), scope, "collection", "collection.create", "")
		if len(got) != 0 || !errors.Is(err, policy.ErrInvalidRules) {
			t.Fatalf("version %T: rules %v, err %v", version, got, err)
		}
		_, err = svc.CreateCollection(t.Context(), scope, "blocked", CollectionSchema{Fields: map[string]Field{}})
		if !errors.Is(err, ErrDenied) || errors.Is(err, ErrUnavailable) {
			t.Fatalf("invalid stored version %T: %v", version, err)
		}
	}
}

func TestTypedRecordPredicates(t *testing.T) {
	for _, mode := range []string{"policy", "filter"} {
		for _, tc := range []struct {
			name              string
			typ               FieldType
			actual, predicate string
			want              bool
		}{
			{"whole before fraction", FieldTypeTimestamp, "2026-01-01T00:00:00Z", `{"op":"gt","field":"record.v","value":{"kind":"string","string":"2026-01-01T00:00:00.1Z"}}`, false},
			{"fraction after whole", FieldTypeTimestamp, "2026-01-01T00:00:00.1Z", `{"op":"gt","field":"record.v","value":{"kind":"string","string":"2026-01-01T00:00:00Z"}}`, true},
			{"fraction prefixes", FieldTypeTimestamp, "2026-01-01T00:00:00.12Z", `{"op":"lt","field":"record.v","value":{"kind":"string","string":"2026-01-01T00:00:00.123Z"}}`, true},
			{"same instant membership", FieldTypeTimestamp, "2026-01-01T00:00:00Z", `{"op":"in","field":"record.v","values":[{"kind":"string","string":"2025-12-31T19:00:00-05:00"}]}`, true},
			{"two timestamp fields", FieldTypeTimestamp, "2026-01-01T00:00:00Z", `{"op":"gte","field":"record.v","compare_field":"record.other"}`, false},
			{"long stored string", FieldTypeString, strings.Repeat("z", 2048), `{"op":"gt","field":"record.v","value":{"kind":"string","string":"a"}}`, true},
		} {
			t.Run(mode+"/"+tc.name, func(t *testing.T) {
				db, repo, a, _ := setupRepository(t)
				a = grantScope(t, a, "record.read")
				c := createTestCollection(t, repo, a, "events", map[string]Field{"v": {Type: tc.typ}, "other": {Type: FieldTypeTimestamp}})
				raw, _ := json.Marshal(tc.actual)
				r, err := repo.CreateRecord(t.Context(), a, c.ID, map[string]json.RawMessage{"v": raw, "other": json.RawMessage(`"2026-01-01T00:00:00.1Z"`)})
				if err != nil {
					t.Fatal(err)
				}
				rule := tc.predicate
				var filter *policy.Expression
				if mode == "filter" {
					rule = always
					e, err := policy.DecodeUnbound([]byte(tc.predicate))
					if err != nil {
						t.Fatal(err)
					}
					filter = &e
				}
				addRule(t, db, a, "record", "record.read", "", "allow", rule)
				svc := NewService(repo, policy.NewSQLiteRepository(dbx.New(db, dbx.SQLite)))
				rows, _, _, _, err := svc.ListRecords(t.Context(), a, c.ID, filter, time.Time{}, "", 10)
				if err != nil || (len(rows) == 1) != tc.want {
					t.Errorf("listed %d rows, want match %v: %v", len(rows), tc.want, err)
				}
				if mode == "policy" {
					_, err = svc.GetRecord(t.Context(), a, c.ID, r.ID)
					if tc.want && err != nil || !tc.want && !errors.Is(err, ErrDenied) {
						t.Errorf("point read: %v, want allow %v", err, tc.want)
					}
				}
			})
		}
	}
}

func TestInvalidStoredRecordFailsClosed(t *testing.T) {
	db, repo, a, _ := setupRepository(t)
	a = grantScope(t, a, "record.read")
	c := createTestCollection(t, repo, a, "docs", map[string]Field{"v": {Type: FieldTypeString, Required: true}})
	r, err := repo.CreateRecord(t.Context(), a, c.ID, map[string]json.RawMessage{"v": json.RawMessage(`"ok"`)})
	if err != nil {
		t.Fatal(err)
	}
	svc := NewService(repo, policy.NewSQLiteRepository(dbx.New(db, dbx.SQLite)))
	pred := `{"op":"neq","field":"record.v","value":{"kind":"string","string":"other"}}`
	filter, err := policy.DecodeUnbound([]byte(pred))
	if err != nil {
		t.Fatal(err)
	}
	for _, rule := range []string{always, pred} {
		if _, err := db.Exec("DELETE FROM policies"); err != nil {
			t.Fatal(err)
		}
		addRule(t, db, a, "record", "record.read", "", "allow", rule)
		for _, bad := range []string{`{"v":123}`, `{"v":null}`, `{}`} {
			if _, err := db.Exec("UPDATE records SET data_json=? WHERE project_id=? AND id=?", bad, a.ProjectID(), r.ID); err != nil {
				t.Fatal(err)
			}
			rows, _, _, _, err := svc.ListRecords(t.Context(), a, c.ID, &filter, time.Time{}, "", 10)
			if !errors.Is(err, ErrUnavailable) || len(rows) != 0 {
				t.Errorf("stored %s returned %d rows, error %v", bad, len(rows), err)
			}
			if _, err := svc.GetRecord(t.Context(), a, c.ID, r.ID); !errors.Is(err, ErrUnavailable) {
				t.Errorf("stored %s point read: %v", bad, err)
			}
		}
	}
}

func TestCreateCollectionAuditTransaction(t *testing.T) {
	db, repo, a, _ := setupRepository(t)
	a = grantScope(t, a, "collection.create")
	addRule(t, db, a, "collection", "collection.create", "", "allow", always)
	svc := NewService(repo, policy.NewSQLiteRepository(dbx.New(db, dbx.SQLite)))
	schema := CollectionSchema{Fields: map[string]Field{}}
	c, err := svc.CreateCollection(t.Context(), a, "private-name", schema)
	if err != nil {
		t.Fatal(err)
	}
	var count int
	if err := db.QueryRow(`SELECT count(*) FROM audit_events WHERE project_id=? AND actor_id=? AND actor_type=? AND action='collection.create' AND target_type='collection' AND target_id=? AND outcome='success'`, a.ProjectID(), a.Principal().ID(), a.Principal().Type(), c.ID).Scan(&count); err != nil || count != 1 {
		t.Errorf("audit rows=%d: %v", count, err)
	}
	if _, err := db.Exec(`CREATE TRIGGER reject_audit BEFORE INSERT ON audit_events BEGIN SELECT RAISE(ABORT,'test audit failure'); END`); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.CreateCollection(t.Context(), a, "must-rollback", schema); err == nil {
		t.Error("expected audit failure")
	}
	if err := db.QueryRow("SELECT count(*) FROM collections WHERE project_id=? AND name='must-rollback'", a.ProjectID()).Scan(&count); err != nil || count != 0 {
		t.Errorf("rolled-back collections=%d: %v", count, err)
	}
}
