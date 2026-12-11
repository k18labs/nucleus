package identity

import (
	"encoding/json"
	"slices"
)

const (
	ProjectOwnerRoleName               = "owner"
	MaxProjectRolePermissions          = 1024
	MaxProjectRolePermissionsJSONBytes = 16 * 1024
)

type ProjectRoleDefinition struct {
	ID              string
	Name            string
	PermissionsJSON string
}

// Keep permission JSON sorted to compare equivalent legacy permission sets.
var builtInProjectRoles = []ProjectRoleDefinition{
	{ProjectOwnerRoleName, ProjectOwnerRoleName, `["audit.read","bucket.create","bucket.read","collection.create","collection.read","function.manage","membership.manage","object.create","object.delete","object.read","policy.manage","record.delete","record.read","record.write","secret.manage","user.manage"]`},
	{"administrator", "administrator", `["audit.read","bucket.create","bucket.read","collection.read","function.manage","membership.manage","object.create","object.delete","object.read","policy.manage","secret.manage","user.manage"]`},
	{"developer", "developer", `["bucket.read","collection.read"]`},
	{"auditor", "auditor", `["audit.read"]`},
	{"application-user", "application user", `["object.create","object.delete","object.read","record.delete","record.read","record.write"]`},
}

func BuiltInProjectRoles() []ProjectRoleDefinition {
	return slices.Clone(builtInProjectRoles)
}

func BuiltInProjectRoleByName(name string) (ProjectRoleDefinition, bool) {
	for _, role := range builtInProjectRoles {
		if role.Name == name {
			return role, true
		}
	}
	return ProjectRoleDefinition{}, false
}

// MatchesPermissions accepts the canonical set in any order, including
// legacy metadata containing duplicates.
func (r ProjectRoleDefinition) MatchesPermissions(stored []byte) bool {
	if len(stored) == 0 || len(stored) > MaxProjectRolePermissionsJSONBytes {
		return false
	}
	var permissions []string
	if err := json.Unmarshal(stored, &permissions); err != nil || len(permissions) > MaxProjectRolePermissions {
		return false
	}
	slices.Sort(permissions)
	normalized, err := json.Marshal(slices.Compact(permissions))
	return err == nil && string(normalized) == r.PermissionsJSON
}
