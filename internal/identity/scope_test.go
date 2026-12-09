package identity

import "testing"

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
