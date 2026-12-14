package auth

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"github.com/k18labs/nucleus/internal/audit"
	"github.com/k18labs/nucleus/internal/identity"
	"github.com/k18labs/nucleus/internal/persistence/dbx"
)

var (
	ErrLastActiveOwner        = errors.New("cannot remove the last active project owner")
	ErrProjectTargetNotFound  = errors.New("project administration target not found")
	ErrMembershipExists       = errors.New("project membership already exists")
	ErrInvalidProjectRole     = errors.New("role must be a canonical built-in project role name")
	ErrConflictingProjectRole = errors.New("stored permissions conflict with the built-in project role")
)

// AssignRole supports the existing internal role-ID callers. Public project
// administration grants only allowlisted canonical names via GrantRoleByName.
func (s *Service) AssignRole(ctx context.Context, scope identity.ProjectScope, principalType identity.PrincipalType, principalID, roleID string) error {
	return s.grantRole(ctx, nil, scope, principalType, principalID, roleID, false)
}

func (s *Service) GrantRoleByName(ctx context.Context, actor *AuthenticatedPrincipal, scope identity.ProjectScope, principalType identity.PrincipalType, principalID, roleName string) error {
	return s.grantRole(ctx, actor, scope, principalType, principalID, roleName, true)
}

func (s *Service) grantRole(ctx context.Context, actor *AuthenticatedPrincipal, scope identity.ProjectScope, principalType identity.PrincipalType, principalID, roleKey string, byName bool) error {
	// Installation operators acquire project ownership only through project
	// creation or adoption.
	if principalType != identity.PrincipalUser {
		return ErrProjectAccessDenied
	}
	return s.manageProject(ctx, actor, scope, "membership.manage", func(tx *dbx.Tx, current identity.ProjectScope) error {
		projectID := current.ProjectID()
		roleColumn := "id"
		if byName {
			if _, allowed := identity.BuiltInProjectRoleByName(roleKey); !allowed {
				return ErrInvalidProjectRole
			}
			roleColumn = "name"
		}
		query := `SELECT id,name,
			CASE WHEN length(CAST(permissions_json AS BLOB)) <= ?1 THEN permissions_json END
			FROM roles WHERE project_id = ?2 AND ` + roleColumn + " = ?3"
		var reader authQueryRower = tx
		if tx.Dialect() == dbx.Postgres {
			query = `SELECT id,name,
				CASE WHEN octet_length(permissions_json::text) <= $1 THEN permissions_json END
				FROM roles WHERE project_id = $2 AND ` + roleColumn + " = $3"
			reader = tx.Native()
		}
		var roleID, roleName string
		var storedPermissions []byte
		err := reader.QueryRowContext(ctx, query, identity.MaxProjectRolePermissionsJSONBytes, projectID, roleKey).Scan(&roleID, &roleName, &storedPermissions)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrProjectTargetNotFound
		}
		if err != nil {
			return fmt.Errorf("resolve project role: %w", err)
		}
		if role, builtIn := identity.BuiltInProjectRoleByName(roleName); builtIn &&
			(roleID == "" || !role.MatchesPermissions(storedPermissions)) {
			return ErrConflictingProjectRole
		}
		if roleName == identity.ProjectOwnerRoleName {
			if current.Principal().Type() == principalType && current.Principal().ID() == principalID {
				return ErrProjectAccessDenied
			}
			if err := requireProjectOwner(ctx, tx, current); err != nil {
				return err
			}
		}
		target, err := identity.NewPrincipal(principalID, principalType)
		if err != nil {
			return ErrProjectTargetNotFound
		}
		active, err := principalActive(ctx, tx, target, sql.NullString{String: projectID, Valid: true})
		if err != nil {
			return err
		}
		if !active {
			return ErrProjectTargetNotFound
		}
		var memberships int
		var alreadyAssigned bool
		countMemberships := `SELECT count(*), COALESCE(MAX(role_id = ?), 0) FROM memberships
			WHERE project_id = ? AND principal_type = ? AND principal_id = ?`
		if tx.Dialect() == dbx.Postgres {
			countMemberships = `SELECT count(*), COALESCE(bool_or(role_id = ?), false) FROM memberships
				WHERE project_id = ? AND principal_type = ? AND principal_id = ?`
		}
		if err := tx.QueryRowContext(ctx, countMemberships, roleID, projectID, principalType, principalID).Scan(&memberships, &alreadyAssigned); err != nil {
			return fmt.Errorf("count project role memberships: %w", err)
		}
		if alreadyAssigned {
			return ErrMembershipExists
		}
		if memberships >= maxRoleMemberships {
			return fmt.Errorf("principal already has the maximum of %d project role memberships", maxRoleMemberships)
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO memberships(project_id,principal_type,principal_id,role_id,created_at) VALUES(?,?,?,?,?)`,
			projectID, principalType, principalID, roleID, authTimeParam(tx.Dialect(), s.now())); err != nil {
			return fmt.Errorf("assign project role: %w", err)
		}
		return s.auditProjectMutation(ctx, tx, current, "membership.assign", string(principalType), principalID)
	})
}

func (s *Service) RevokeRoleByName(ctx context.Context, actor *AuthenticatedPrincipal, scope identity.ProjectScope, principalType identity.PrincipalType, principalID, roleName string) error {
	return s.manageProject(ctx, actor, scope, "membership.manage", func(tx *dbx.Tx, current identity.ProjectScope) error {
		if roleName == identity.ProjectOwnerRoleName || principalType == identity.PrincipalOperator {
			if err := requireProjectOwner(ctx, tx, current); err != nil {
				return err
			}
		}
		if roleName == identity.ProjectOwnerRoleName {
			if err := ensureProjectRetainsOwner(ctx, tx, current.ProjectID(), principalType, principalID); err != nil {
				return err
			}
		}
		revoke := `DELETE FROM memberships
			WHERE project_id = ?1 AND principal_type = ?2 AND principal_id = ?3 AND role_id = (
				SELECT id FROM roles WHERE project_id = ?1 AND name = ?4
			)`
		var writer projectTargetWriter = tx
		if tx.Dialect() == dbx.Postgres {
			revoke = `DELETE FROM memberships
				WHERE project_id = $1 AND principal_type = $2 AND principal_id = $3 AND role_id = (
					SELECT id FROM roles WHERE project_id = $1 AND name = $4
				)`
			writer = tx.Native()
		}
		if !validPostgresID(tx.Dialect(), principalID) {
			return ErrProjectTargetNotFound
		}
		if err := updateProjectTarget(ctx, writer, "revoke project role", revoke, current.ProjectID(), principalType, principalID, roleName); err != nil {
			return err
		}
		return s.auditProjectMutation(ctx, tx, current, "membership.revoke", string(principalType), principalID)
	})
}

// DisableUser disables a project user and revokes all of their sessions in
// the same transaction. A disabled pending user cannot accept an invitation.
func (s *Service) DisableUser(ctx context.Context, actor *AuthenticatedPrincipal, scope identity.ProjectScope, userID string) error {
	return s.manageProject(ctx, actor, scope, "user.manage", func(tx *dbx.Tx, current identity.ProjectScope) error {
		projectID := current.ProjectID()
		if !validPostgresID(tx.Dialect(), userID) {
			return ErrProjectTargetNotFound
		}
		targetOwner, err := hasProjectOwner(ctx, tx, projectID, identity.PrincipalUser, userID, false)
		if err != nil {
			return err
		}
		if targetOwner {
			if err := requireProjectOwner(ctx, tx, current); err != nil {
				return err
			}
			if err := ensureAnotherProjectOwner(ctx, tx, projectID, identity.PrincipalUser, userID); err != nil {
				return err
			}
		}
		if err := updateProjectTarget(ctx, tx, "disable project user", `UPDATE users SET status = 'disabled'
			WHERE project_id = ? AND id = ? AND status IN ('active', 'pending')`, projectID, userID); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE sessions SET revoked_at = ?
			WHERE project_id = ? AND principal_type = 'user' AND principal_id = ? AND revoked_at IS NULL`,
			authTimeParam(tx.Dialect(), s.now()), projectID, userID); err != nil {
			return fmt.Errorf("revoke disabled user sessions: %w", err)
		}
		return s.auditProjectMutation(ctx, tx, current, "user.disable", "user", userID)
	})
}

func (s *Service) RevokeProjectSession(ctx context.Context, actor *AuthenticatedPrincipal, scope identity.ProjectScope, sessionID string) error {
	return s.manageProject(ctx, actor, scope, "user.manage", func(tx *dbx.Tx, current identity.ProjectScope) error {
		if !validPostgresID(tx.Dialect(), sessionID) {
			return ErrProjectTargetNotFound
		}
		if err := updateProjectTarget(ctx, tx, "revoke project session", `UPDATE sessions SET revoked_at = ?
			WHERE project_id = ? AND principal_type = 'user' AND id = ? AND revoked_at IS NULL`,
			authTimeParam(tx.Dialect(), s.now()), current.ProjectID(), sessionID); err != nil {
			return err
		}
		return s.auditProjectMutation(ctx, tx, current, "session.revoke", "session", sessionID)
	})
}

type projectTargetWriter interface {
	ExecContext(context.Context, string, ...any) (sql.Result, error)
}

func updateProjectTarget(ctx context.Context, tx projectTargetWriter, operation, query string, args ...any) error {
	result, err := tx.ExecContext(ctx, query, args...)
	if err != nil {
		return fmt.Errorf("%s: %w", operation, err)
	}
	updated, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf("%s: %w", operation, err)
	}
	if updated != 1 {
		return ErrProjectTargetNotFound
	}
	return nil
}

func (s *Service) manageProject(ctx context.Context, actor *AuthenticatedPrincipal, scope identity.ProjectScope, permission string, mutate func(*dbx.Tx, identity.ProjectScope) error) error {
	if s == nil || s.db == nil || !scope.Valid() || !scope.HasPermission(permission) {
		return ErrProjectAccessDenied
	}
	tx, err := s.db.BeginWriteTx(ctx)
	if err != nil {
		return fmt.Errorf("begin project administration: %w", err)
	}
	defer tx.Rollback()
	if err := LockProjectWritesTx(ctx, tx, scope.ProjectID()); err != nil {
		return err
	}

	if actor != nil {
		if actor.Principal() != scope.Principal() || (actor.ProjectID() != "" && actor.ProjectID() != scope.ProjectID()) {
			return ErrProjectAccessDenied
		}
		if err := s.RequireRecentPasswordTx(ctx, tx, *actor); err != nil {
			return err
		}
	}
	current, err := RequireProjectPermissionTx(ctx, tx, scope, permission)
	if err != nil {
		return err
	}
	if err := mutate(tx, current); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit project administration: %w", err)
	}
	return nil
}

// RequireProjectPermissionTx verifies both the supplied request scope and the
// actor's current status and memberships in the caller's transaction.
func RequireProjectPermissionTx(ctx context.Context, tx *dbx.Tx, scope identity.ProjectScope, permission string) (identity.ProjectScope, error) {
	if !scope.Valid() || !scope.HasPermission(permission) || !validPostgresID(tx.Dialect(), scope.ProjectID()) {
		return identity.ProjectScope{}, ErrProjectAccessDenied
	}
	actor := scope.Principal()
	actorProject := sql.NullString{String: scope.ProjectID(), Valid: actor.Type() == identity.PrincipalUser}
	active, err := principalActive(ctx, tx, actor, actorProject)
	if err != nil {
		return identity.ProjectScope{}, err
	}
	if !active {
		return identity.ProjectScope{}, ErrProjectAccessDenied
	}
	current, err := readProjectRoles(ctx, tx, actor, scope.ProjectID())
	if err != nil {
		return identity.ProjectScope{}, err
	}
	if !current.HasPermission(permission) {
		return identity.ProjectScope{}, ErrProjectAccessDenied
	}
	return current, nil
}

// LockProjectWritesTx serializes project administration with membership,
// session and cross-project owner changes before reading live authorization.
func LockProjectWritesTx(ctx context.Context, tx *dbx.Tx, projectID string) error {
	if tx.Dialect() == dbx.Postgres {
		if !validPostgresID(tx.Dialect(), projectID) {
			return nil
		}
		if err := lockPostgresIdentityWrites(ctx, tx); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, "SELECT id FROM projects WHERE id = ? FOR NO KEY UPDATE", projectID); err != nil {
			return fmt.Errorf("serialize project writes: %w", err)
		}
		return nil
	}
	// Reserve SQLite's write lock before taking any read snapshot without
	// changing a project row or firing UPDATE triggers.
	if _, err := tx.ExecContext(ctx, `UPDATE projects SET id = id WHERE id = ? AND 0`, projectID); err != nil {
		return fmt.Errorf("serialize project writes: %w", err)
	}
	return nil
}

func (s *Service) auditProjectMutation(ctx context.Context, tx *dbx.Tx, scope identity.ProjectScope, action, targetType, targetID string) error {
	requestID, err := audit.RequestID(ctx)
	if err != nil {
		return err
	}
	_, err = s.audit.AppendProjectTx(ctx, tx, scope, audit.Metadata{
		Action: action, TargetType: targetType, TargetID: targetID, Outcome: "success", RequestID: requestID,
	})
	return err
}

const activeOwnerMember = `(
	(m.principal_type = 'operator' AND EXISTS (
		SELECT 1 FROM operators o WHERE o.id = m.principal_id AND o.status = 'active'
	)) OR (m.principal_type = 'user' AND EXISTS (
		SELECT 1 FROM users u WHERE u.project_id = m.project_id AND u.id = m.principal_id AND u.status = 'active' AND u.verified_at IS NOT NULL
	))
)`

func hasProjectOwner(ctx context.Context, tx *dbx.Tx, projectID string, principalType identity.PrincipalType, principalID string, excludeTarget bool) (bool, error) {
	if !validPostgresID(tx.Dialect(), principalID) {
		return false, nil
	}
	var exists bool
	err := tx.QueryRowContext(ctx, `SELECT EXISTS (
		SELECT 1 FROM roles r JOIN memberships m ON m.project_id = r.project_id AND m.role_id = r.id
		WHERE r.project_id = ? AND r.name = ? AND ((m.principal_type, m.principal_id) = (?, ?)) <> ?
		AND `+activeOwnerMember+`
	)`, projectID, identity.ProjectOwnerRoleName, principalType, principalID, excludeTarget).Scan(&exists)
	if err != nil {
		return false, fmt.Errorf("check project ownership: %w", err)
	}
	return exists, nil
}

func requireProjectOwner(ctx context.Context, tx *dbx.Tx, scope identity.ProjectScope) error {
	actor := scope.Principal()
	owner, err := hasProjectOwner(ctx, tx, scope.ProjectID(), actor.Type(), actor.ID(), false)
	if err != nil {
		return err
	}
	if !owner {
		return ErrProjectAccessDenied
	}
	return nil
}

func ensureProjectRetainsOwner(ctx context.Context, tx *dbx.Tx, projectID string, principalType identity.PrincipalType, principalID string) error {
	targetOwner, err := hasProjectOwner(ctx, tx, projectID, principalType, principalID, false)
	if err != nil || !targetOwner {
		return err
	}
	return ensureAnotherProjectOwner(ctx, tx, projectID, principalType, principalID)
}

func ensureAnotherProjectOwner(ctx context.Context, tx *dbx.Tx, projectID string, principalType identity.PrincipalType, principalID string) error {
	other, err := hasProjectOwner(ctx, tx, projectID, principalType, principalID, true)
	if err != nil {
		return err
	}
	if !other {
		return ErrLastActiveOwner
	}
	return nil
}

// Platform operator disable holds the same SQLite write lock as the project
// ownership mutations, across every affected project.
func ensureOperatorProjectsRetainOwners(ctx context.Context, tx *dbx.Tx, operatorID string) error {
	var wouldOrphan bool
	query := `SELECT EXISTS (
		SELECT 1 FROM memberships target
		JOIN roles r ON r.project_id = target.project_id AND r.id = target.role_id
		WHERE target.principal_type = 'operator' AND target.principal_id = ?1 AND r.name = ?2
		AND NOT EXISTS (
			SELECT 1 FROM memberships m
			WHERE m.project_id = target.project_id AND m.role_id = target.role_id
			AND (m.principal_type, m.principal_id) <> ('operator', ?1)
			AND ` + activeOwnerMember + `
		)
	)`
	var reader authQueryRower = tx
	if tx.Dialect() == dbx.Postgres {
		query = `SELECT EXISTS (
		SELECT 1 FROM memberships target
		JOIN roles r ON r.project_id = target.project_id AND r.id = target.role_id
		WHERE target.principal_type = 'operator' AND target.principal_id = $1 AND r.name = $2
		AND NOT EXISTS (
			SELECT 1 FROM memberships m
			WHERE m.project_id = target.project_id AND m.role_id = target.role_id
			AND (m.principal_type, m.principal_id) <> ('operator', $1)
			AND ` + activeOwnerMember + `
		)
	)`
		reader = tx.Native()
	}
	err := reader.QueryRowContext(ctx, query, operatorID, identity.ProjectOwnerRoleName).Scan(&wouldOrphan)
	if err != nil {
		return fmt.Errorf("check operator's project ownership: %w", err)
	}
	if wouldOrphan {
		return ErrLastActiveOwner
	}
	return nil
}
