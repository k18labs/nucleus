package admin

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/k18labs/nucleus/internal/auth"
	"github.com/k18labs/nucleus/internal/identity"
	"github.com/k18labs/nucleus/internal/persistence/dbx"
	"github.com/k18labs/nucleus/internal/projects"
)

var (
	ErrInvalidRole     = auth.ErrInvalidProjectRole
	ErrRoleConflict    = auth.ErrConflictingProjectRole
	ErrNotFound        = auth.ErrProjectTargetNotFound
	ErrLastActiveOwner = auth.ErrLastActiveOwner
)

// ProjectUser contains account metadata for project administrators.
type ProjectUser struct {
	ID         string     `json:"id"`
	Email      string     `json:"email"`
	Status     string     `json:"status"`
	CreatedAt  time.Time  `json:"created_at"`
	VerifiedAt *time.Time `json:"verified_at"`
}

type Membership struct {
	PrincipalType identity.PrincipalType `json:"principal_type"`
	PrincipalID   string                 `json:"principal_id"`
	RoleName      string                 `json:"role_name"`
	CreatedAt     time.Time              `json:"created_at"`
}

// MembershipPosition uses the exact key of the last returned membership.
type MembershipPosition struct {
	PrincipalType identity.PrincipalType
	PrincipalID   string
	RoleID        string
}

// ProjectSession contains safe metadata for a project user session.
type ProjectSession struct {
	ID              string     `json:"id"`
	UserID          string     `json:"user_id"`
	CreatedAt       time.Time  `json:"created_at"`
	AccessExpiresAt time.Time  `json:"access_expires_at"`
	ExpiresAt       time.Time  `json:"expires_at"`
	RevokedAt       *time.Time `json:"revoked_at"`
}

type Page[T any, Position comparable] struct {
	Items []T
	Next  Position
}

func (s *Service) ListUsers(ctx context.Context, scope identity.ProjectScope, after string, limit int) (Page[ProjectUser, string], error) {
	query := `SELECT id,email_normalized,status,created_at,verified_at
		FROM users WHERE project_id = ? AND id > ? ORDER BY id LIMIT ?`
	keys := []any{after}
	if s.db.Dialect() == dbx.Postgres {
		if after != "" && !validAdminID(s.db.Dialect(), after) {
			return Page[ProjectUser, string]{}, projects.ErrInvalidPage
		}
		query = `SELECT id,email_normalized,status,created_at,verified_at
			FROM users WHERE project_id = ? AND (NULLIF(?, '') IS NULL OR id > NULLIF(?, '')::uuid) ORDER BY id LIMIT ?`
		keys = []any{after, after}
	}
	return listProjectIdentity(ctx, s.db, scope, "user.manage", limit, query,
		func(rows *sql.Rows) (ProjectUser, string, error) {
			var user ProjectUser
			var created string
			var verified sql.NullString
			if err := rows.Scan(&user.ID, &user.Email, &user.Status, &created, &verified); err != nil {
				return ProjectUser{}, "", err
			}
			var err error
			if user.CreatedAt, err = parseUTC(created); err != nil {
				return ProjectUser{}, "", err
			}
			user.VerifiedAt, err = parseOptionalTime(verified)
			return user, user.ID, err
		}, keys...)
}

func (s *Service) CreateInvitation(ctx context.Context, scope identity.ProjectScope, email string) (auth.VerificationChallenge, error) {
	return (SessionWrites{service: s}).CreateInvitation(ctx, scope, email)
}

func (w SessionWrites) CreateInvitation(ctx context.Context, scope identity.ProjectScope, email string) (auth.VerificationChallenge, error) {
	challenge, err := w.service.auth.CreateInvitation(ctx, w.actor, scope, email)
	return challenge, projectAdministrationError(err)
}

func (s *Service) ListMemberships(ctx context.Context, scope identity.ProjectScope, after MembershipPosition, limit int) (Page[Membership, MembershipPosition], error) {
	if after != (MembershipPosition{}) &&
		(after.PrincipalID == "" || after.RoleID == "" || (after.PrincipalType != identity.PrincipalOperator && after.PrincipalType != identity.PrincipalUser)) {
		return Page[Membership, MembershipPosition]{}, projects.ErrInvalidPage
	}
	query := `SELECT m.principal_type,m.principal_id,m.role_id,r.name,m.created_at
		FROM memberships m JOIN roles r ON r.project_id = m.project_id AND r.id = m.role_id
		WHERE m.project_id = ? AND (m.principal_type,m.principal_id,m.role_id) > (?,?,?)
		ORDER BY m.principal_type,m.principal_id,m.role_id LIMIT ?`
	keys := []any{after.PrincipalType, after.PrincipalID, after.RoleID}
	if s.db.Dialect() == dbx.Postgres {
		if after.PrincipalID != "" && !validAdminID(s.db.Dialect(), after.PrincipalID) {
			return Page[Membership, MembershipPosition]{}, projects.ErrInvalidPage
		}
		query = `SELECT m.principal_type,m.principal_id,m.role_id,r.name,m.created_at
			FROM memberships m JOIN roles r ON r.project_id = m.project_id AND r.id = m.role_id
			WHERE m.project_id = ? AND (? = '' OR
				(m.principal_type,m.principal_id,m.role_id) > (?,NULLIF(?, '')::uuid,?))
			ORDER BY m.principal_type,m.principal_id,m.role_id LIMIT ?`
		keys = []any{after.PrincipalType, after.PrincipalType, after.PrincipalID, after.RoleID}
	}
	return listProjectIdentity(ctx, s.db, scope, "membership.manage", limit, query,
		func(rows *sql.Rows) (Membership, MembershipPosition, error) {
			var position MembershipPosition
			var name, created string
			if err := rows.Scan(&position.PrincipalType, &position.PrincipalID, &position.RoleID, &name, &created); err != nil {
				return Membership{}, MembershipPosition{}, err
			}
			createdAt, err := parseUTC(created)
			return Membership{PrincipalType: position.PrincipalType, PrincipalID: position.PrincipalID, RoleName: name, CreatedAt: createdAt}, position, err
		}, keys...)
}

func (s *Service) GrantRole(ctx context.Context, scope identity.ProjectScope, principalType identity.PrincipalType, principalID, roleName string) error {
	return (SessionWrites{service: s}).GrantRole(ctx, scope, principalType, principalID, roleName)
}

func (w SessionWrites) GrantRole(ctx context.Context, scope identity.ProjectScope, principalType identity.PrincipalType, principalID, roleName string) error {
	return projectAdministrationError(w.service.auth.GrantRoleByName(ctx, w.actor, scope, principalType, principalID, roleName))
}

func (s *Service) RevokeRole(ctx context.Context, scope identity.ProjectScope, principalType identity.PrincipalType, principalID, roleName string) error {
	return (SessionWrites{service: s}).RevokeRole(ctx, scope, principalType, principalID, roleName)
}

func (w SessionWrites) RevokeRole(ctx context.Context, scope identity.ProjectScope, principalType identity.PrincipalType, principalID, roleName string) error {
	return projectAdministrationError(w.service.auth.RevokeRoleByName(ctx, w.actor, scope, principalType, principalID, roleName))
}

func (s *Service) DisableUser(ctx context.Context, scope identity.ProjectScope, userID string) error {
	return (SessionWrites{service: s}).DisableUser(ctx, scope, userID)
}

func (w SessionWrites) DisableUser(ctx context.Context, scope identity.ProjectScope, userID string) error {
	return projectAdministrationError(w.service.auth.DisableUser(ctx, w.actor, scope, userID))
}

func (s *Service) ListSessions(ctx context.Context, scope identity.ProjectScope, after string, limit int) (Page[ProjectSession, string], error) {
	query := `SELECT id,principal_id,created_at,access_expires_at,expires_at,revoked_at
		FROM sessions WHERE project_id = ? AND principal_type = 'user' AND id > ? ORDER BY id LIMIT ?`
	keys := []any{after}
	if s.db.Dialect() == dbx.Postgres {
		if after != "" && !validAdminID(s.db.Dialect(), after) {
			return Page[ProjectSession, string]{}, projects.ErrInvalidPage
		}
		query = `SELECT id,principal_id,created_at,access_expires_at,expires_at,revoked_at
			FROM sessions WHERE project_id = ? AND principal_type = 'user'
			AND (NULLIF(?, '') IS NULL OR id > NULLIF(?, '')::uuid) ORDER BY id LIMIT ?`
		keys = []any{after, after}
	}
	return listProjectIdentity(ctx, s.db, scope, "user.manage", limit, query,
		func(rows *sql.Rows) (ProjectSession, string, error) {
			var session ProjectSession
			var created, accessExpires, expires string
			var revoked sql.NullString
			if err := rows.Scan(&session.ID, &session.UserID, &created, &accessExpires, &expires, &revoked); err != nil {
				return ProjectSession{}, "", err
			}
			var err error
			if session.CreatedAt, err = parseUTC(created); err != nil {
				return ProjectSession{}, "", err
			}
			if session.AccessExpiresAt, err = parseUTC(accessExpires); err != nil {
				return ProjectSession{}, "", err
			}
			if session.ExpiresAt, err = parseUTC(expires); err != nil {
				return ProjectSession{}, "", err
			}
			session.RevokedAt, err = parseOptionalTime(revoked)
			return session, session.ID, err
		}, keys...)
}

func (s *Service) RevokeSession(ctx context.Context, scope identity.ProjectScope, sessionID string) error {
	return (SessionWrites{service: s}).RevokeSession(ctx, scope, sessionID)
}

func (w SessionWrites) RevokeSession(ctx context.Context, scope identity.ProjectScope, sessionID string) error {
	return projectAdministrationError(w.service.auth.RevokeProjectSession(ctx, w.actor, scope, sessionID))
}

func projectAdministrationError(err error) error {
	if errors.Is(err, auth.ErrProjectAccessDenied) {
		return ErrDenied
	}
	return err
}

func listProjectIdentity[T any, Position comparable](ctx context.Context, db *dbx.DB, scope identity.ProjectScope, permission string,
	limit int, query string, scan func(*sql.Rows) (T, Position, error), keys ...any) (Page[T, Position], error) {
	if !scope.Valid() || !scope.HasPermission(permission) || !validAdminID(db.Dialect(), scope.ProjectID()) {
		return Page[T, Position]{}, ErrDenied
	}
	if limit < 0 {
		return Page[T, Position]{}, projects.ErrInvalidPage
	}
	if limit == 0 {
		limit = projects.DefaultListLimit
	}
	limit = min(limit, projects.MaxListLimit)
	args := append([]any{scope.ProjectID()}, keys...)
	rows, err := db.QueryContext(ctx, query, append(args, limit+1)...)
	if err != nil {
		return Page[T, Position]{}, fmt.Errorf("list project identity: %w", err)
	}
	defer rows.Close()
	page := Page[T, Position]{Items: make([]T, 0, limit)}
	var last Position
	for rows.Next() {
		if len(page.Items) == limit {
			page.Next = last
			break
		}
		item, position, err := scan(rows)
		if err != nil {
			return Page[T, Position]{}, fmt.Errorf("scan project identity: %w", err)
		}
		page.Items = append(page.Items, item)
		last = position
	}
	if err := rows.Err(); err != nil {
		return Page[T, Position]{}, fmt.Errorf("list project identity: %w", err)
	}
	return page, nil
}

func parseUTC(value string) (time.Time, error) {
	t, err := time.Parse(time.RFC3339Nano, value)
	return t.UTC(), err
}

func parseOptionalTime(raw sql.NullString) (*time.Time, error) {
	if !raw.Valid {
		return nil, nil
	}
	value, err := parseUTC(raw.String)
	if err != nil {
		return nil, err
	}
	return &value, nil
}
