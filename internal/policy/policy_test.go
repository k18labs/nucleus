package policy

import (
	"fmt"
	"strings"
	"testing"

	"github.com/k18labs/nucleus/internal/identity"
)

func TestAuthorizeDenyOverridesAllow(t *testing.T) {
	scope := testScope(t)
	req := Request{
		Scope: scope, ResourceType: "record", ResourceID: "r-1", Action: "record.read",
		AllowedFields: map[string]Kind{"record.owner_id": KindString},
		Values:        map[string]Value{"record.owner_id": String("user-1")},
	}
	rules := []Rule{
		{ProjectID: "project-1", ResourceType: "record", Action: "record.read", Effect: EffectAllow, Condition: Expression{Op: OpEqual, Field: "record.owner_id", Value: valuePtr(String("user-1"))}},
		{ProjectID: "project-1", ResourceType: "record", ResourceID: "r-1", Action: "record.read", Effect: EffectDeny, Condition: Expression{Op: OpEqual, Field: "principal.id", Value: valuePtr(String("user-1"))}},
	}
	allowed, err := Authorize(req, rules)
	if err != nil {
		t.Fatalf("Authorize() error = %v", err)
	}
	if allowed {
		t.Fatal("Authorize() allowed access despite matching deny")
	}
}

func TestAuthorizeRequiresMatchingProjectRuleAndAllow(t *testing.T) {
	scope := testScope(t)
	req := Request{Scope: scope, ResourceType: "record", ResourceID: "shared-id", Action: "record.read"}
	for name, rules := range map[string][]Rule{
		"no rules":             nil,
		"only another project": {{ProjectID: "project-2", ResourceType: "record", Action: "record.read", Effect: EffectAllow, Condition: Expression{Op: OpTrue}}},
		"only deny":            {{ProjectID: "project-1", ResourceType: "record", Action: "record.read", Effect: EffectDeny, Condition: Expression{Op: OpTrue}}},
	} {
		t.Run(name, func(t *testing.T) {
			allowed, err := Authorize(req, rules)
			if err != nil {
				t.Fatalf("Authorize() error = %v", err)
			}
			if allowed {
				t.Fatal("Authorize() allowed without a matching project allow")
			}
		})
	}
}

func TestAuthorizeUsesCurrentPolicyRulesWithoutCachedDecision(t *testing.T) {
	req := Request{Scope: testScope(t), ResourceType: "record", ResourceID: "r-1", Action: "record.read"}
	rule := Rule{ProjectID: "project-1", ResourceType: "record", Action: "record.read", Effect: EffectAllow, Condition: Expression{Op: OpTrue}}
	if allowed, err := Authorize(req, []Rule{rule}); err != nil || !allowed {
		t.Fatalf("Authorize(initial) = %v, %v; want allow", allowed, err)
	}
	rule.Condition = Expression{Op: OpFalse}
	if allowed, err := Authorize(req, []Rule{rule}); err != nil || allowed {
		t.Fatalf("Authorize(updated policy) = %v, %v; want deny", allowed, err)
	}
}

func TestAuthorizeRequiresRolePermissionAndProjectScope(t *testing.T) {
	scope := testScope(t)
	req := Request{Scope: scope, ResourceType: "record", ResourceID: "r-1", Action: "record.write"}
	rules := []Rule{{ProjectID: "project-1", ResourceType: "record", Action: "record.write", Effect: EffectAllow, Condition: Expression{Op: OpTrue}}}
	allowed, err := Authorize(req, rules)
	if err != nil {
		t.Fatalf("Authorize() error = %v", err)
	}
	if allowed {
		t.Fatal("policy allow bypassed the role permission")
	}
}

func TestExpressionComparesRecordToAuthenticatedPrincipal(t *testing.T) {
	scope := testScope(t)
	req := Request{
		Scope: scope, ResourceType: "record", ResourceID: "r-1", Action: "record.read",
		AllowedFields: map[string]Kind{"record.owner_id": KindString},
		Values:        map[string]Value{"record.owner_id": String("user-1")},
	}
	rules := []Rule{{ProjectID: "project-1", ResourceType: "record", Action: "record.read", Effect: EffectAllow,
		Condition: Expression{Op: OpEqual, Field: "record.owner_id", CompareField: "principal.id"}}}
	allowed, err := Authorize(req, rules)
	if err != nil || !allowed {
		t.Fatalf("Authorize() = %v, %v; want allow", allowed, err)
	}
	// A caller cannot override the authenticated identity values.
	req.Values = map[string]Value{"record.owner_id": String("user-2"), "principal.id": String("user-1")}
	allowed, err = Authorize(req, rules)
	if allowed || err == nil {
		t.Fatalf("Authorize() with spoofed principal field = %v, %v; want fail-closed error", allowed, err)
	}
}

func TestDecodeRejectsMalformedUnknownAndTypeConfusedASTs(t *testing.T) {
	allowed := map[string]Kind{"record.owner_id": KindString, "record.score": KindInteger}
	tests := []struct {
		name string
		data string
	}{
		{"unknown operator", `{"op":"exec","field":"record.owner_id","value":{"kind":"string","string":"x"}}`},
		{"unknown field", `{"op":"eq","field":"record.password_hash","value":{"kind":"string","string":"x"}}`},
		{"type mismatch", `{"op":"eq","field":"record.score","value":{"kind":"string","string":"1"}}`},
		{"unknown JSON field", `{"op":"true","unexpected":1}`},
		{"trailing JSON", `{"op":"true"} {"op":"true"}`},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if _, err := Decode([]byte(test.data), allowed); err == nil {
				t.Fatal("Decode() succeeded, want rejection")
			}
		})
	}
}

func TestEvaluateRejectsTypeConfusionAndMissingValues(t *testing.T) {
	expr := Expression{Op: OpGreaterThan, Field: "record.score", Value: valuePtr(Integer(2))}
	allowed := map[string]Kind{"record.score": KindInteger}
	if _, err := Evaluate(expr, allowed, map[string]Value{"record.score": String("3")}); err == nil {
		t.Fatal("Evaluate() accepted a value with the wrong type")
	}
	if _, err := Evaluate(expr, allowed, nil); err == nil {
		t.Fatal("Evaluate() accepted a missing field value")
	}
	membership := Expression{Op: OpIn, Field: "record.score", Values: []Value{Integer(3)}}
	if _, err := Evaluate(membership, allowed, map[string]Value{"record.score": String("3")}); err == nil {
		t.Fatal("Evaluate() accepted a type-confused membership value")
	}
}

func TestAuthorizeBoundsAndValidatesTrustedAttributes(t *testing.T) {
	base := Request{Scope: testScope(t), ResourceType: "record", ResourceID: "r-1", Action: "record.read"}
	allow := Rule{ProjectID: "project-1", ResourceType: "record", Action: "record.read", Effect: EffectAllow, Condition: Expression{Op: OpTrue}}
	if _, err := Authorize(base, make([]Rule, MaxRules+1)); err == nil {
		t.Fatal("Authorize() accepted too many rules")
	}
	base.AllowedFields = make(map[string]Kind, MaxFields+1)
	for i := 0; i <= MaxFields; i++ {
		base.AllowedFields[fmt.Sprintf("record.field_%03d", i)] = KindString
	}
	if _, err := Authorize(base, []Rule{allow}); err == nil {
		t.Fatal("Authorize() accepted too many record fields")
	}
	base.AllowedFields = nil
	base.PrincipalAttributes = map[string]Value{"email.verified": Boolean(true)}
	if _, err := Authorize(base, []Rule{allow}); err == nil {
		t.Fatal("Authorize() accepted a principal attribute name outside the restricted grammar")
	}
	base.PrincipalAttributes = map[string]Value{"email_verified": Boolean(true)}
	rule := Rule{ProjectID: "project-1", ResourceType: "record", Action: "record.read", Effect: EffectAllow,
		Condition: Expression{Op: OpEqual, Field: "principal.attributes.email_verified", Value: valuePtr(Boolean(true))}}
	if allowed, err := Authorize(base, []Rule{rule}); err != nil || !allowed {
		t.Fatalf("Authorize() trusted attribute = %v, %v; want allow", allowed, err)
	}
}

func TestExpressionBoundsRejectDeepLargeAndOversizedPolicies(t *testing.T) {
	allowed := map[string]Kind{"record.score": KindInteger}
	deep := Expression{Op: OpTrue}
	for i := 0; i < MaxDepth+1; i++ {
		deep = Expression{Op: OpNot, Children: []Expression{deep}}
	}
	if err := Validate(deep, allowed); err == nil {
		t.Fatal("Validate() accepted an over-deep expression")
	}
	children := make([]Expression, MaxNodes, MaxNodes)
	for i := range children {
		children[i] = Expression{Op: OpTrue}
	}
	large := Expression{Op: OpAnd, Children: children}
	if err := Validate(large, allowed); err == nil {
		t.Fatal("Validate() accepted an over-large expression")
	}
	if _, err := Decode([]byte(strings.Repeat(" ", MaxPolicyBytes+1)), allowed); err == nil {
		t.Fatal("Decode() accepted an over-sized policy")
	}
}

func TestEvaluateBooleanMembershipAndNumericComparisons(t *testing.T) {
	allowed := map[string]Kind{"record.status": KindString, "record.score": KindInteger}
	values := map[string]Value{"record.status": String("draft"), "record.score": Integer(5)}
	expr := Expression{Op: OpAnd, Children: []Expression{
		{Op: OpIn, Field: "record.status", Values: []Value{String("draft"), String("review")}},
		{Op: OpGreaterThanOrEqual, Field: "record.score", Value: valuePtr(Integer(5))},
		{Op: OpNot, Children: []Expression{{Op: OpEqual, Field: "record.score", Value: valuePtr(Integer(3))}}},
	}}
	got, err := Evaluate(expr, allowed, values)
	if err != nil || !got {
		t.Fatalf("Evaluate() = %v, %v; want true", got, err)
	}
}

func testScope(t *testing.T) identity.ProjectScope {
	t.Helper()
	principal, err := identity.NewPrincipal("user-1", identity.PrincipalUser)
	if err != nil {
		t.Fatal(err)
	}
	scope, err := identity.NewProjectScope(principal, "project-1", "role-member", []string{"record.read"})
	if err != nil {
		t.Fatal(err)
	}
	return scope
}

func valuePtr(value Value) *Value { return &value }
