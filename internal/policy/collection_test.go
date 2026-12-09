package policy

import "testing"

func TestAuthorizeIgnoresRulesForDifferentCollection(t *testing.T) {
	scope := testScope(t)
	req := Request{Scope: scope, CollectionID: "a", ResourceType: "record", ResourceID: "r", Action: "record.read"}
	rule := Rule{ProjectID: scope.ProjectID(), CollectionID: "b", ResourceType: "record", Action: "record.read", Effect: EffectAllow, Condition: Expression{Op: OpTrue}}
	if ok, err := Authorize(req, []Rule{rule}); err != nil || ok {
		t.Fatalf("other collection allow: %v, %v", ok, err)
	}
	req.CollectionID = "b"
	if ok, err := Authorize(req, []Rule{rule}); err != nil || !ok {
		t.Fatalf("same collection allow: %v, %v", ok, err)
	}
}
