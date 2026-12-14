package identity

import (
	"strings"
	"testing"
)

func TestProjectScopeCarriesOnlyResolvedMembership(t *testing.T) {
	principal, err := NewPrincipal("user-1", PrincipalUser)
	if err != nil {
		t.Fatal(err)
	}
	scope, err := NewProjectScope(principal, "project-1", "role-reader", []string{"record.read"})
	if err != nil {
		t.Fatal(err)
	}
	if !scope.Valid() || scope.ProjectID() != "project-1" || scope.Principal() != principal {
		t.Fatalf("scope = %#v, not the resolved project scope", scope)
	}
	if !scope.HasPermission("record.read") || scope.HasPermission("record.write") {
		t.Fatal("scope permissions do not match the resolved role")
	}
	if scope.ProjectID() == "project-2" {
		t.Fatal("scope changed to another project")
	}
}

func TestProjectScopeAndPlatformScopeRejectInvalidPrincipals(t *testing.T) {
	if _, err := NewPrincipal("", PrincipalOperator); err == nil {
		t.Fatal("NewPrincipal accepted an empty identifier")
	}
	if _, err := NewPrincipal("p-1", "guest"); err == nil {
		t.Fatal("NewPrincipal accepted an unsupported type")
	}
	user, err := NewPrincipal("u-1", PrincipalUser)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := NewPlatformScope(user); err == nil {
		t.Fatal("NewPlatformScope accepted a project user")
	}
}

func TestRecoveryScopeCannotBeIssuedByCredentialConstructor(t *testing.T) {
	if _, err := NewPrincipal("storage-recovery", PrincipalService); err == nil {
		t.Fatal("credential accepted service principal")
	}
	scope, err := NewStorageRecoveryScope("one")
	if err != nil || !scope.Valid() || scope.ProjectID() != "one" || scope.Principal().Type() != PrincipalService || scope.HasPermission("object.read") {
		t.Fatal(scope, err)
	}
	if _, err = NewPlatformScope(scope.Principal()); err == nil {
		t.Fatal("service principal acquired platform scope")
	}
}

func TestNamedServiceScopeIsTrustedProjectScopedAndPermissionless(t *testing.T) {
	scope, err := NewServiceScope("realtime-retention", "project-a")
	if err != nil || !scope.Valid() || scope.ProjectID() != "project-a" || scope.Principal().Type() != PrincipalService || scope.HasPermission("record.read") {
		t.Fatalf("service scope = %#v, %v", scope, err)
	}
	if scope.Principal().ID() != "service/realtime-retention" {
		t.Fatalf("service principal ID = %q", scope.Principal().ID())
	}
	for _, name := range []string{"", "Realtime", "realtime retention", "realtime/retention", strings.Repeat("a", 65)} {
		if _, err := NewServiceScope(name, "project-a"); err == nil {
			t.Errorf("NewServiceScope(%q) succeeded", name)
		}
	}
}
