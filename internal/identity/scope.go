// Package identity defines authenticated principals and project scopes used
// by internal service and repository boundaries.
package identity

import "fmt"

type PrincipalType string

const (
	PrincipalOperator PrincipalType = "operator"
	PrincipalUser     PrincipalType = "user"
)

// Principal identifies an authenticated installation operator or project
// user. Construct principals only after credential and account-state checks.
type Principal struct {
	id    string
	type_ PrincipalType
}

func NewPrincipal(id string, principalType PrincipalType) (Principal, error) {
	if id == "" {
		return Principal{}, fmt.Errorf("principal id must not be empty")
	}
	if principalType != PrincipalOperator && principalType != PrincipalUser {
		return Principal{}, fmt.Errorf("unsupported principal type %q", principalType)
	}
	return Principal{id: id, type_: principalType}, nil
}

func (p Principal) ID() string          { return p.id }
func (p Principal) Type() PrincipalType { return p.type_ }
func (p Principal) Valid() bool {
	return p.id != "" && (p.type_ == PrincipalOperator || p.type_ == PrincipalUser)
}

// ProjectScope carries the authenticated principal and the membership role
// resolved for one project. It deliberately exposes no mutators.
type ProjectScope struct {
	principal   Principal
	projectID   string
	roleID      string
	permissions map[string]struct{}
}

// NewProjectScope should be called only after checking that principal is
// active and has the selected role in projectID.
func NewProjectScope(principal Principal, projectID, roleID string, permissions []string) (ProjectScope, error) {
	if !principal.Valid() {
		return ProjectScope{}, fmt.Errorf("project scope requires a valid authenticated principal")
	}
	if projectID == "" || roleID == "" {
		return ProjectScope{}, fmt.Errorf("project scope requires project and role IDs")
	}
	set := make(map[string]struct{}, len(permissions))
	for _, permission := range permissions {
		if permission == "" {
			return ProjectScope{}, fmt.Errorf("project scope contains an empty permission")
		}
		set[permission] = struct{}{}
	}
	return ProjectScope{principal: principal, projectID: projectID, roleID: roleID, permissions: set}, nil
}

func (s ProjectScope) Principal() Principal { return s.principal }
func (s ProjectScope) ProjectID() string    { return s.projectID }
func (s ProjectScope) RoleID() string       { return s.roleID }

func (s ProjectScope) HasPermission(permission string) bool {
	_, ok := s.permissions[permission]
	return ok
}

func (s ProjectScope) Valid() bool {
	return s.principal.Valid() && s.projectID != "" && s.roleID != ""
}

// PlatformScope identifies an authenticated platform operator. It conveys no
// implicit project membership or data access.
type PlatformScope struct{ principal Principal }

func NewPlatformScope(principal Principal) (PlatformScope, error) {
	if !principal.Valid() || principal.Type() != PrincipalOperator {
		return PlatformScope{}, fmt.Errorf("platform scope requires an authenticated operator")
	}
	return PlatformScope{principal: principal}, nil
}

func (s PlatformScope) Principal() Principal { return s.principal }
func (s PlatformScope) Valid() bool {
	return s.principal.Valid() && s.principal.Type() == PrincipalOperator
}
