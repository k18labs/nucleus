// Package identity defines authenticated principals and project scopes used
// by internal service and repository boundaries.
package identity

import (
	"fmt"
	"strings"
)

type PrincipalType string

const (
	PrincipalOperator PrincipalType = "operator"
	PrincipalUser     PrincipalType = "user"
	PrincipalService  PrincipalType = "service"
)

// Principal identifies an authenticated operator or project user, or an
// internal service performing trusted project maintenance.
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
	return p.id != "" && (p.type_ == PrincipalOperator || p.type_ == PrincipalUser || p.type_ == PrincipalService)
}

// ProjectScope carries the authenticated principal and the membership role
// resolved for one project. It deliberately exposes no mutators.
type ProjectScope struct {
	principal   Principal
	projectID   string
	roleIDs     []string
	permissions map[string]struct{}
}

// NewStorageRecoveryScope creates a trusted internal principal with no user
// permissions. Credential parsing through NewPrincipal cannot create it.
func NewStorageRecoveryScope(projectID string) (ProjectScope, error) {
	return NewServiceScope("storage-recovery", projectID)
}

// NewServiceScope creates a trusted, permissionless service identity for one
// project. Service principals cannot be created from user credentials.
func NewServiceScope(serviceName, projectID string) (ProjectScope, error) {
	if serviceName == "" || serviceName != strings.TrimSpace(serviceName) || len(serviceName) > 64 {
		return ProjectScope{}, fmt.Errorf("service scope requires a name of 1 to 64 trimmed bytes")
	}
	for _, ch := range serviceName {
		if !(ch >= 'a' && ch <= 'z' || ch >= '0' && ch <= '9' || ch == '-') {
			return ProjectScope{}, fmt.Errorf("service scope name must contain lowercase ASCII letters, digits, or hyphens")
		}
	}
	principal := Principal{id: "service/" + serviceName, type_: PrincipalService}
	return NewProjectScope(principal, projectID, "service/"+serviceName, nil)
}

// NewProjectScope should be called only after checking that principal is
// active and has the selected role in projectID.
func NewProjectScope(principal Principal, projectID, roleID string, permissions []string) (ProjectScope, error) {
	return NewProjectScopeWithRoles(principal, projectID, []string{roleID}, permissions)
}

// NewProjectScopeWithRoles constructs a scope after all memberships for the
// principal/project pair have been resolved by the trusted auth layer.
func NewProjectScopeWithRoles(principal Principal, projectID string, roleIDs, permissions []string) (ProjectScope, error) {
	if !principal.Valid() {
		return ProjectScope{}, fmt.Errorf("project scope requires a valid authenticated principal")
	}
	if projectID == "" || len(roleIDs) == 0 {
		return ProjectScope{}, fmt.Errorf("project scope requires project and role IDs")
	}
	roles := append([]string(nil), roleIDs...)
	for _, roleID := range roles {
		if roleID == "" {
			return ProjectScope{}, fmt.Errorf("project scope contains an empty role ID")
		}
	}
	set := make(map[string]struct{}, len(permissions))
	for _, permission := range permissions {
		if permission == "" {
			return ProjectScope{}, fmt.Errorf("project scope contains an empty permission")
		}
		set[permission] = struct{}{}
	}
	return ProjectScope{principal: principal, projectID: projectID, roleIDs: roles, permissions: set}, nil
}

func (s ProjectScope) Principal() Principal { return s.principal }
func (s ProjectScope) ProjectID() string    { return s.projectID }
func (s ProjectScope) RoleID() string {
	if len(s.roleIDs) == 0 {
		return ""
	}
	return s.roleIDs[0]
}
func (s ProjectScope) RoleIDs() []string { return append([]string(nil), s.roleIDs...) }

func (s ProjectScope) HasPermission(permission string) bool {
	_, ok := s.permissions[permission]
	return ok
}

func (s ProjectScope) Valid() bool {
	return s.principal.Valid() && s.projectID != "" && len(s.roleIDs) > 0
}

type PlatformRole string

const (
	PlatformRoleOperator PlatformRole = "operator"
	PlatformRoleAuditor  PlatformRole = "auditor"
)

func (r PlatformRole) Valid() bool {
	return r == PlatformRoleOperator || r == PlatformRoleAuditor
}

const (
	PlatformPermissionAuditRead      = "audit.read"
	PlatformPermissionHealthRead     = "health.read"
	PlatformPermissionOperatorManage = "operator.manage"
	PlatformPermissionProjectCreate  = "project.create"
	PlatformPermissionProjectAdopt   = "project.adopt"
)

// PlatformScope identifies an authenticated platform operator. It conveys no
// implicit project membership or data access.
type PlatformScope struct {
	principal Principal
	role      PlatformRole
}

// NewPlatformScope constructs an identity for audit attribution. It grants no
// permissions.
func NewPlatformScope(principal Principal) (PlatformScope, error) {
	if !principal.Valid() || principal.Type() != PrincipalOperator {
		return PlatformScope{}, fmt.Errorf("platform scope requires an authenticated operator")
	}
	return PlatformScope{principal: principal}, nil
}

// NewPlatformScopeWithRole constructs a scope using a role resolved by auth.
func NewPlatformScopeWithRole(principal Principal, role PlatformRole) (PlatformScope, error) {
	if !role.Valid() {
		return PlatformScope{}, fmt.Errorf("unsupported platform role")
	}
	scope, err := NewPlatformScope(principal)
	if err != nil {
		return PlatformScope{}, err
	}
	scope.role = role
	return scope, nil
}

func (s PlatformScope) Role() PlatformRole { return s.role }

func (s PlatformScope) HasPermission(permission string) bool {
	if !s.Valid() || !s.role.Valid() {
		return false
	}
	switch permission {
	case PlatformPermissionAuditRead, PlatformPermissionHealthRead:
		return true
	case PlatformPermissionOperatorManage, PlatformPermissionProjectCreate, PlatformPermissionProjectAdopt:
		return s.role == PlatformRoleOperator
	default:
		return false
	}
}

func (s PlatformScope) Principal() Principal { return s.principal }
func (s PlatformScope) Valid() bool {
	return s.principal.Valid() && s.principal.Type() == PrincipalOperator
}
