package policy

import (
	"database/sql"
	"errors"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/k18labs/nucleus/internal/identity"
	"github.com/k18labs/nucleus/internal/persistence/dbx"
	"github.com/k18labs/nucleus/internal/persistence/testdb/engines"
)

func TestPolicyRuleDecisionsOnBothEngines(t *testing.T) {
	engines.Run(t, func(t *testing.T, raw *sql.DB, dialect dbx.Dialect) {
		ctx := t.Context()
		db := dbx.New(raw, dialect)
		repo := NewRepository(db)
		project, otherProject := uuid.NewString(), uuid.NewString()
		collection := uuid.NewString()
		const otherCollection = "00000000-0000-4000-8000-00000000000a"
		for _, id := range []string{project, otherProject} {
			if _, err := db.ExecContext(ctx, "INSERT INTO projects(id, slug, name, status, created_at) VALUES (?, ?, ?, 'active', '2026-12-09T00:00:00Z')", id, id, id); err != nil {
				t.Fatal(err)
			}
		}
		for _, id := range []string{collection, otherCollection} {
			if _, err := db.ExecContext(ctx, "INSERT INTO collections(project_id,id,name,schema_json,schema_version,created_at) VALUES (?, ?, ?, '{}', 1, '2026-12-09T00:00:00Z')", project, id, id); err != nil {
				t.Fatal(err)
			}
		}
		user, err := identity.NewPrincipal("user-a", identity.PrincipalUser)
		if err != nil {
			t.Fatal(err)
		}
		scope, err := identity.NewProjectScope(user, project, "role", []string{"record.write", "object.read"})
		if err != nil {
			t.Fatal(err)
		}
		insert := func(project, kind, action string, collection, target any, effect Effect, expression string) {
			t.Helper()
			if _, err := db.ExecContext(ctx, `INSERT INTO policies(project_id,id,resource_type,action,collection_id,resource_id,effect,expression_json,version,created_at)
				VALUES (?,?,?,?,?,?,?,?,1,'2026-12-09T00:00:00Z')`, project, uuid.NewString(), kind, action, collection, target, effect, expression); err != nil {
				t.Fatal(err)
			}
		}
		insert(project, "record", "record.write", nil, nil, EffectAllow, `{"op":"true"}`)
		insert(project, "record", "record.write", nil, "specific", EffectDeny, `{"op":"true"}`)
		insert(project, "record", "record.write", collection, nil, EffectAllow, `{"op":"true"}`)
		insert(project, "record", "record.write", otherCollection, nil, EffectDeny, `{"op":"false","op":"true"}`)
		insert(otherProject, "record", "record.write", nil, nil, EffectDeny, `{"op":"unknown"}`)

		rules, err := repo.ListRules(ctx, scope, "record", "record.write", collection)
		if err != nil || len(rules) != 3 {
			t.Fatalf("collection and legacy rules = %+v, %v", rules, err)
		}
		req := Request{Scope: scope, CollectionID: collection, ResourceType: "record", Action: "record.write", ResourceID: "specific"}
		if allowed, err := Authorize(req, rules); allowed || err != nil {
			t.Fatalf("targeted deny = %t, %v", allowed, err)
		}
		req.ResourceID, req.Wildcard = "", true
		if allowed, err := Authorize(req, rules); !allowed || err != nil {
			t.Fatalf("wildcard creation = %t, %v", allowed, err)
		}
		for _, id := range []string{"", "not-a-collection-id", strings.ToUpper(otherCollection)} {
			if rules, err := repo.ListRules(ctx, scope, "record", "record.write", id); err != nil || len(rules) != 2 {
				t.Fatalf("legacy rules for %q = %+v, %v", id, rules, err)
			}
		}
		if rules, err := repo.ListRules(ctx, scope, "record", "record.write", otherCollection); !errors.Is(err, ErrInvalidRules) || len(rules) != 0 {
			t.Fatalf("invalid scoped rules = %+v, %v", rules, err)
		}

		const condition = `{"op":"true"}`
		insert(project, "object", "object.read", nil, "bucket-one", EffectAllow, condition+strings.Repeat(" ", MaxPolicyBytes-len(condition)))
		insert(project, "object", "object.read", nil, "bucket-two", EffectDeny, `{"op":"unknown"}`)
		if rules, err := repo.ListRules(ctx, scope, "object", "object.read", "bucket-one"); err != nil || len(rules) != 1 || rules[0].ResourceID != "bucket-one" {
			t.Fatalf("object rules = %+v, %v", rules, err)
		}
		for i := 1; i < MaxRules; i++ {
			insert(project, "object", "object.read", nil, "bucket-one", EffectAllow, `{"op":"true"}`)
		}
		if rules, err := repo.ListRules(ctx, scope, "object", "object.read", "bucket-one"); err != nil || len(rules) != MaxRules {
			t.Fatalf("rules at limit = %d, %v", len(rules), err)
		}
		insert(project, "object", "object.read", nil, "bucket-one", EffectAllow, `{"op":"true"}`)
		if rules, err := repo.ListRules(ctx, scope, "object", "object.read", "bucket-one"); !errors.Is(err, ErrInvalidRules) || len(rules) != 0 {
			t.Fatalf("rules above limit = %d, %v", len(rules), err)
		}
	})
}
