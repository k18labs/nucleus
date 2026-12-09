package admin

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"

	"github.com/k18labs/nucleus/internal/auth"
	"github.com/k18labs/nucleus/internal/policy"
)

const (
	ownerRoleID                = "owner"
	collectionCreationPolicyID = "owner-collection-create"
	maxLegacyRolePermissions   = 1024
)

type builtInRole struct {
	id, name, permissions string
}

// Permission JSON is sorted so equivalent legacy permission sets can be compared.
var builtInRoles = [...]builtInRole{
	{ownerRoleID, auth.ProjectOwnerRoleName, `["audit.read","collection.create","collection.read","membership.manage","policy.manage","record.delete","record.read","record.write","user.manage"]`},
	{"administrator", "administrator", `["audit.read","collection.read","membership.manage","policy.manage","user.manage"]`},
	{"developer", "developer", `["collection.read"]`},
	{"auditor", "auditor", `["audit.read"]`},
	{"application-user", "application user", `["record.delete","record.read","record.write"]`},
}

func seedProjectRole(ctx context.Context, tx *sql.Tx, projectID string, role builtInRole) (string, error) {
	result, err := tx.ExecContext(ctx, `INSERT INTO roles(project_id, id, name, permissions_json, version) VALUES (?, ?, ?, ?, 1)
		ON CONFLICT DO NOTHING`, projectID, role.id, role.name, role.permissions)
	if err != nil {
		return "", fmt.Errorf("seed project role %q: %w", role.name, err)
	}
	count, err := result.RowsAffected()
	if err != nil {
		return "", fmt.Errorf("check project role seed %q: %w", role.name, err)
	}
	if count == 1 {
		return role.id, nil
	}

	// The name and permission set identify a legacy built-in role. Its
	// original ID and version remain valid for clients of that project.
	var id string
	var stored []byte
	err = tx.QueryRowContext(ctx, `SELECT r.id,
		CASE WHEN length(CAST(r.permissions_json AS BLOB)) <= 16384 THEN r.permissions_json END
		FROM roles AS r WHERE r.project_id = ?1 AND r.name = ?2 AND typeof(r.version) = 'integer' AND r.version > 0
		AND NOT EXISTS (
			SELECT 1 FROM roles WHERE project_id = ?1 AND id = ?3 AND name <> ?2
		)`, projectID, role.name, role.id).Scan(&id, &stored)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return "", fmt.Errorf("read legacy project role %q: %w", role.name, err)
	}
	var permissions []string
	if id != "" && json.Unmarshal(stored, &permissions) == nil && len(permissions) <= maxLegacyRolePermissions {
		slices.Sort(permissions)
		normalized, err := json.Marshal(slices.Compact(permissions))
		if err == nil && string(normalized) == role.permissions {
			return id, nil
		}
	}
	return "", fmt.Errorf("%w: role %q", ErrStarterSeedConflict, role.name)
}

func seedCollectionCreationPolicy(ctx context.Context, tx *sql.Tx, projectID, createdAt string) error {
	rows, err := tx.QueryContext(ctx, `SELECT id, resource_type, coalesce(resource_id, ''), action, effect,
		CASE WHEN length(CAST(expression_json AS BLOB)) BETWEEN 1 AND ?3
			AND typeof(version) = 'integer' AND version > 0 THEN expression_json END
		FROM policies WHERE project_id = ?1
		AND (id = ?2 OR (resource_type = 'collection' AND action = 'collection.create'
			AND effect = 'allow' AND coalesce(resource_id, '') = ''))
		ORDER BY (id = ?2) DESC LIMIT ?4`,
		projectID, collectionCreationPolicyID, policy.MaxPolicyBytes, policy.MaxRules+1)
	if err != nil {
		return fmt.Errorf("read legacy collection creation policies: %w", err)
	}
	defer rows.Close()
	// Authorize binds both fields to the scope's project. These are the
	// only operands that stay fixed for every collection creation here.
	projectFields := map[string]policy.Kind{
		"principal.project_id": policy.KindString,
		"record.project_id":    policy.KindString,
	}
	projectValues := map[string]policy.Value{
		"principal.project_id": policy.String(projectID),
		"record.project_id":    policy.String(projectID),
	}
	for rows.Next() {
		var id, resourceType, resourceID, action, effect string
		var expression []byte
		if err := rows.Scan(&id, &resourceType, &resourceID, &action, &effect, &expression); err != nil {
			return fmt.Errorf("read legacy collection creation policy: %w", err)
		}
		if resourceType == "collection" && resourceID == "" && action == "collection.create" && effect == string(policy.EffectAllow) {
			condition, err := policy.Decode(expression, projectFields)
			if err == nil {
				if allowed, err := policy.Evaluate(condition, projectFields, projectValues); err == nil && allowed {
					return nil
				}
			}
		}
		if id == collectionCreationPolicyID {
			return fmt.Errorf("%w: collection creation policy", ErrStarterSeedConflict)
		}
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("read legacy collection creation policies: %w", err)
	}

	if _, err := tx.ExecContext(ctx, `INSERT INTO policies(project_id, id, resource_type, action, effect, expression_json, version, created_at)
		VALUES (?, ?, 'collection', 'collection.create', 'allow', '{"op":"true"}', 1, ?)`, projectID, collectionCreationPolicyID, createdAt); err != nil {
		return fmt.Errorf("seed collection creation policy: %w", err)
	}
	return nil
}
