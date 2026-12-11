package auth

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/mail"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/k18labs/nucleus/internal/audit"
	"github.com/k18labs/nucleus/internal/bootstrap"
	"github.com/k18labs/nucleus/internal/identity"
	"github.com/k18labs/nucleus/internal/persistence/dbx"
)

const (
	accessLifetime      = 15 * time.Minute
	refreshLifetime     = 30 * 24 * time.Hour
	authTimeLayout      = "2006-01-02T15:04:05.000000000Z"
	maxRoleMemberships  = 64
	maxScopePermissions = 1024
	maxRolePermissions  = identity.MaxProjectRolePermissions
)

var (
	ErrInvalidCredentials     = errors.New("invalid credentials")
	ErrInvalidEnrollment      = errors.New("invalid or expired enrollment credential")
	ErrOperatorNotFound       = errors.New("operator not found")
	ErrProjectAccessDenied    = errors.New("project access denied")
	ErrPlatformAccessDenied   = errors.New("platform access denied")
	ErrRecentPasswordRequired = errors.New("a recent operator password login is required")
	ErrLastActiveOperator     = errors.New("cannot disable the last active operator")
)

const dummyPassword = "nucleus dummy account verification password"

var permissionNamePattern = regexp.MustCompile(`^[a-z][a-z0-9._-]{0,63}$`)

// Credentials contains raw bearer credentials for the caller. Persisted rows
// contain only hashes. Callers must never log these fields.
type Credentials struct {
	SessionID       string
	FamilyID        string
	Principal       identity.Principal
	ProjectID       string
	AccessToken     string
	RefreshToken    string
	AccessExpiresAt time.Time
	ExpiresAt       time.Time
	accessHash      [sha256.Size]byte
	refreshHash     [sha256.Size]byte
}

// AuthenticatedPrincipal is a principal established from a live access token.
type AuthenticatedPrincipal struct {
	sessionID  string
	accessHash [sha256.Size]byte
	principal  identity.Principal
	projectID  string
}

func (a AuthenticatedPrincipal) SessionID() string             { return a.sessionID }
func (a AuthenticatedPrincipal) Principal() identity.Principal { return a.principal }
func (a AuthenticatedPrincipal) ProjectID() string             { return a.projectID }

type Service struct {
	db        *dbx.DB
	passwords *PasswordManager
	audit     *audit.Repository
	now       func() time.Time
	dummyHash string
}

func NewService(db *dbx.DB, passwords *PasswordManager) (*Service, error) {
	if db == nil {
		return nil, fmt.Errorf("create auth service: database is nil")
	}
	if passwords == nil {
		return nil, fmt.Errorf("create auth service: password manager is nil")
	}
	dummyHash, err := passwords.Hash(context.Background(), dummyPassword)
	if err != nil {
		return nil, fmt.Errorf("prepare generic credential verifier: %w", err)
	}
	return &Service{db: db, passwords: passwords, audit: audit.NewRepository(db), now: time.Now, dummyHash: dummyHash}, nil
}

// EnrollOperator atomically consumes the local one-time enrollment token,
// creates the first operator, and records the event.
func (s *Service) EnrollOperator(ctx context.Context, rawToken, email, password string) (identity.Principal, error) {
	if s == nil || s.db == nil {
		return identity.Principal{}, fmt.Errorf("enroll operator: auth service is unavailable")
	}
	normalized, err := NormalizeEmail(email)
	if err != nil {
		return identity.Principal{}, err
	}
	passwordHash, err := s.passwords.Hash(ctx, password)
	if err != nil {
		return identity.Principal{}, err
	}
	operatorID, err := newUUID()
	if err != nil {
		return identity.Principal{}, err
	}
	principal, err := identity.NewPrincipal(operatorID, identity.PrincipalOperator)
	if err != nil {
		return identity.Principal{}, err
	}
	platformScope, err := identity.NewPlatformScope(principal)
	if err != nil {
		return identity.Principal{}, err
	}
	requestID, err := newUUID()
	if err != nil {
		return identity.Principal{}, err
	}
	now := s.now().UTC()
	tx, err := s.db.BeginWriteTx(ctx)
	if err != nil {
		return identity.Principal{}, fmt.Errorf("begin operator enrollment: %w", err)
	}
	defer tx.Rollback()
	if err := lockPostgresIdentityWrites(ctx, tx); err != nil {
		return identity.Principal{}, err
	}
	consumed, err := bootstrap.ConsumeTx(ctx, tx, rawToken)
	if err != nil {
		return identity.Principal{}, fmt.Errorf("consume enrollment credential: %w", err)
	}
	if !consumed {
		if _, err := s.audit.AppendPlatformAttemptTx(ctx, tx, nil, audit.Metadata{Action: "operator.enroll", TargetType: "operator", TargetID: "unknown", Outcome: "failure", RequestID: requestID}); err != nil {
			return identity.Principal{}, fmt.Errorf("audit failed operator enrollment: %w", err)
		}
		if err := tx.Commit(); err != nil {
			return identity.Principal{}, fmt.Errorf("commit failed operator enrollment audit: %w", err)
		}
		return identity.Principal{}, ErrInvalidEnrollment
	}
	if err := insertOperator(ctx, tx, operatorID, normalized, passwordHash, identity.PlatformRoleOperator, now); err != nil {
		return identity.Principal{}, err
	}
	if _, err := s.audit.AppendPlatformTx(ctx, tx, platformScope, audit.Metadata{Action: "operator.enroll", TargetType: "operator", TargetID: operatorID, Outcome: "success", RequestID: requestID}); err != nil {
		return identity.Principal{}, fmt.Errorf("audit operator enrollment: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return identity.Principal{}, fmt.Errorf("commit operator enrollment: %w", err)
	}
	return principal, nil
}

// AuthenticateOperator is retained for compatibility and fails closed. Operator
// transports must use AuthenticateOperatorWithMFA and complete its challenge.
func (s *Service) AuthenticateOperator(ctx context.Context, email, password string) (Credentials, error) {
	_, err := s.AuthenticateOperatorWithMFA(ctx, email, password, nil)
	return Credentials{}, err
}

// ValidateAccess resolves a live access credential to an active principal.
func (s *Service) ValidateAccess(ctx context.Context, rawToken string) (AuthenticatedPrincipal, error) {
	if s == nil || s.db == nil {
		return AuthenticatedPrincipal{}, fmt.Errorf("validate access token: auth service is unavailable")
	}
	hash, err := credentialHash(rawToken)
	if err != nil {
		return AuthenticatedPrincipal{}, ErrInvalidCredentials
	}
	now := authTimeParam(s.db.Dialect(), s.now())
	var result AuthenticatedPrincipal
	var sessionID, principalID string
	var principalType string
	var projectID sql.NullString
	var status sql.NullString
	var verifiedAt sql.NullString
	err = s.db.QueryRowContext(ctx, `SELECT s.id, s.principal_id, s.principal_type, s.project_id,
		CASE WHEN s.principal_type = 'operator' THEN o.status ELSE u.status END,
		u.verified_at
		FROM sessions s
		LEFT JOIN operators o ON s.principal_type = 'operator' AND s.principal_id = o.id
		LEFT JOIN users u ON s.principal_type = 'user' AND s.project_id = u.project_id AND s.principal_id = u.id
		WHERE s.access_hash = ? AND s.access_expires_at > ? AND s.revoked_at IS NULL`, hash[:], now).
		Scan(&sessionID, &principalID, &principalType, &projectID, &status, &verifiedAt)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return AuthenticatedPrincipal{}, ErrInvalidCredentials
		}
		return AuthenticatedPrincipal{}, fmt.Errorf("read access session: %w", err)
	}
	result.principal, err = identity.NewPrincipal(principalID, identity.PrincipalType(principalType))
	if err != nil || !status.Valid || status.String != "active" {
		return AuthenticatedPrincipal{}, ErrInvalidCredentials
	}
	result.sessionID = sessionID
	result.accessHash = hash
	if result.principal.Type() == identity.PrincipalUser {
		if !projectID.Valid || !verifiedAt.Valid {
			return AuthenticatedPrincipal{}, ErrInvalidCredentials
		}
		result.projectID = projectID.String
	} else if projectID.Valid {
		return AuthenticatedPrincipal{}, ErrInvalidCredentials
	}
	return result, nil
}

// ResolveProjectScope verifies that an access token is still live and that
// its principal has at least one explicit membership in projectID. User
// sessions cannot be moved to a different project.
func (s *Service) ResolveProjectScope(ctx context.Context, authenticated AuthenticatedPrincipal, projectID string) (identity.ProjectScope, error) {
	if s == nil || s.db == nil || authenticated.sessionID == "" || !authenticated.principal.Valid() || projectID == "" || !validPostgresID(s.db.Dialect(), projectID) {
		return identity.ProjectScope{}, ErrProjectAccessDenied
	}
	if authenticated.principal.Type() == identity.PrincipalUser && authenticated.projectID != projectID {
		return identity.ProjectScope{}, ErrProjectAccessDenied
	}
	tx, err := s.db.BeginReadTx(ctx)
	if err != nil {
		return identity.ProjectScope{}, fmt.Errorf("begin project scope resolution: %w", err)
	}
	defer tx.Rollback()
	var principalID, principalType string
	accessExpires := dbx.Timestamp{Layout: authTimeLayout}
	var storedProject sql.NullString
	var revokedAt sql.NullString
	err = tx.QueryRowContext(ctx, `SELECT principal_id, principal_type, project_id, access_expires_at, revoked_at
		FROM sessions WHERE id = ? AND access_hash = ? AND project_id `+nullableProjectMatch(tx.Dialect(), true)+``, authenticated.sessionID, authenticated.accessHash[:], authenticated.projectID).
		Scan(&principalID, &principalType, &storedProject, &accessExpires, &revokedAt)
	if errors.Is(err, sql.ErrNoRows) || revokedAt.Valid {
		return identity.ProjectScope{}, ErrInvalidCredentials
	}
	if err != nil {
		return identity.ProjectScope{}, fmt.Errorf("read access session for project scope: %w", err)
	}
	resolvedPrincipal, err := identity.NewPrincipal(principalID, identity.PrincipalType(principalType))
	if err != nil || resolvedPrincipal != authenticated.principal {
		return identity.ProjectScope{}, ErrInvalidCredentials
	}
	expires, err := time.Parse(authTimeLayout, accessExpires.String)
	if err != nil || !expires.After(s.now().UTC()) {
		return identity.ProjectScope{}, ErrInvalidCredentials
	}
	if resolvedPrincipal.Type() == identity.PrincipalUser && (!storedProject.Valid || storedProject.String != projectID) {
		return identity.ProjectScope{}, ErrProjectAccessDenied
	}
	active, err := principalActive(ctx, tx, resolvedPrincipal, storedProject)
	if err != nil {
		return identity.ProjectScope{}, err
	}
	if !active {
		return identity.ProjectScope{}, ErrInvalidCredentials
	}
	scope, err := readProjectRoles(ctx, tx, resolvedPrincipal, projectID)
	if err != nil {
		return identity.ProjectScope{}, err
	}
	if err := tx.Commit(); err != nil {
		return identity.ProjectScope{}, fmt.Errorf("commit project scope resolution: %w", err)
	}
	return scope, nil
}

// ValidateAccessAndResolveProjectScope performs the live credential, account,
// and project-membership checks in one query snapshot. Realtime uses this for
// each dispatched event so revocation and role changes remain visible without
// issuing separate session and membership queries.
func (s *Service) ValidateAccessAndResolveProjectScope(ctx context.Context, rawToken, projectID string) (AuthenticatedPrincipal, identity.ProjectScope, error) {
	if s == nil || s.db == nil || projectID == "" || !validPostgresID(s.db.Dialect(), projectID) {
		return AuthenticatedPrincipal{}, identity.ProjectScope{}, ErrProjectAccessDenied
	}
	hash, err := credentialHash(rawToken)
	if err != nil {
		return AuthenticatedPrincipal{}, identity.ProjectScope{}, ErrInvalidCredentials
	}
	now := authTimeParam(s.db.Dialect(), s.now())
	rows, err := s.db.QueryContext(ctx, `SELECT s.id, s.principal_id, s.principal_type, s.project_id,
		CASE WHEN s.principal_type = 'operator' THEN o.status ELSE u.status END,
		u.verified_at, r.id, r.permissions_json
		FROM sessions s
		LEFT JOIN operators o ON s.principal_type = 'operator' AND s.principal_id = o.id
		LEFT JOIN users u ON s.principal_type = 'user' AND s.project_id = u.project_id AND s.principal_id = u.id
		LEFT JOIN memberships m ON m.project_id = ? AND m.principal_type = s.principal_type AND m.principal_id = s.principal_id
		LEFT JOIN roles r ON r.project_id = m.project_id AND r.id = m.role_id
		WHERE s.access_hash = ? AND s.access_expires_at > ? AND s.revoked_at IS NULL
		ORDER BY r.id`, projectID, hash[:], now)
	if err != nil {
		return AuthenticatedPrincipal{}, identity.ProjectScope{}, fmt.Errorf("read access and project scope: %w", err)
	}
	defer rows.Close()
	var authenticated AuthenticatedPrincipal
	var scopePrincipal identity.Principal
	var sessionProject, status, verifiedAt sql.NullString
	var roleIDs []string
	permissionSet := make(map[string]struct{})
	found := false
	for rows.Next() {
		var sessionID, principalID, principalType string
		var roleID, rawPermissions sql.NullString
		if err := rows.Scan(&sessionID, &principalID, &principalType, &sessionProject, &status, &verifiedAt, &roleID, &rawPermissions); err != nil {
			return AuthenticatedPrincipal{}, identity.ProjectScope{}, fmt.Errorf("scan access and project scope: %w", err)
		}
		if !found {
			scopePrincipal, err = identity.NewPrincipal(principalID, identity.PrincipalType(principalType))
			if err != nil || !status.Valid || status.String != "active" {
				return AuthenticatedPrincipal{}, identity.ProjectScope{}, ErrInvalidCredentials
			}
			authenticated = AuthenticatedPrincipal{principal: scopePrincipal, sessionID: sessionID, accessHash: hash}
			if scopePrincipal.Type() == identity.PrincipalUser {
				if !sessionProject.Valid || !verifiedAt.Valid {
					return AuthenticatedPrincipal{}, identity.ProjectScope{}, ErrInvalidCredentials
				}
				authenticated.projectID = sessionProject.String
				if sessionProject.String != projectID {
					return AuthenticatedPrincipal{}, identity.ProjectScope{}, ErrProjectAccessDenied
				}
			} else if sessionProject.Valid {
				return AuthenticatedPrincipal{}, identity.ProjectScope{}, ErrInvalidCredentials
			}
			found = true
		}
		if !roleID.Valid {
			continue
		}
		if len(roleIDs) >= maxRoleMemberships {
			return AuthenticatedPrincipal{}, identity.ProjectScope{}, fmt.Errorf("project scope exceeds the %d-role limit", maxRoleMemberships)
		}
		if !rawPermissions.Valid || len(rawPermissions.String) == 0 || len(rawPermissions.String) > identity.MaxProjectRolePermissionsJSONBytes {
			return AuthenticatedPrincipal{}, identity.ProjectScope{}, fmt.Errorf("project role permissions exceed the supported size")
		}
		var permissions []string
		if err := json.Unmarshal([]byte(rawPermissions.String), &permissions); err != nil || permissions == nil {
			return AuthenticatedPrincipal{}, identity.ProjectScope{}, fmt.Errorf("project role permissions are invalid")
		}
		if len(permissions) > maxRolePermissions {
			return AuthenticatedPrincipal{}, identity.ProjectScope{}, fmt.Errorf("project role exceeds the %d-permission limit", maxRolePermissions)
		}
		roleIDs = append(roleIDs, roleID.String)
		for _, permission := range permissions {
			if !permissionNamePattern.MatchString(permission) {
				return AuthenticatedPrincipal{}, identity.ProjectScope{}, fmt.Errorf("project role contains an invalid permission")
			}
			if _, exists := permissionSet[permission]; !exists && len(permissionSet) >= maxScopePermissions {
				return AuthenticatedPrincipal{}, identity.ProjectScope{}, fmt.Errorf("project scope exceeds the %d-permission limit", maxScopePermissions)
			}
			permissionSet[permission] = struct{}{}
		}
	}
	if err := rows.Err(); err != nil {
		return AuthenticatedPrincipal{}, identity.ProjectScope{}, fmt.Errorf("read access and project scope: %w", err)
	}
	if !found {
		return AuthenticatedPrincipal{}, identity.ProjectScope{}, ErrInvalidCredentials
	}
	if len(roleIDs) == 0 {
		return AuthenticatedPrincipal{}, identity.ProjectScope{}, ErrProjectAccessDenied
	}
	permissions := make([]string, 0, len(permissionSet))
	for permission := range permissionSet {
		permissions = append(permissions, permission)
	}
	sort.Strings(permissions)
	scope, err := identity.NewProjectScopeWithRoles(scopePrincipal, projectID, roleIDs, permissions)
	if err != nil {
		return AuthenticatedPrincipal{}, identity.ProjectScope{}, err
	}
	return authenticated, scope, nil
}

func readProjectRoles(ctx context.Context, tx *dbx.Tx, principal identity.Principal, projectID string) (identity.ProjectScope, error) {
	rows, err := tx.QueryContext(ctx, `SELECT r.id, r.permissions_json FROM memberships m
		JOIN roles r ON r.project_id = m.project_id AND r.id = m.role_id
		WHERE m.project_id = ? AND m.principal_type = ? AND m.principal_id = ? ORDER BY r.id`, projectID, principal.Type(), principal.ID())
	if err != nil {
		return identity.ProjectScope{}, fmt.Errorf("read project memberships: %w", err)
	}
	defer rows.Close()
	roleIDs := make([]string, 0, 2)
	permissionSet := make(map[string]struct{})
	for rows.Next() {
		var roleID, rawPermissions string
		if err := rows.Scan(&roleID, &rawPermissions); err != nil {
			return identity.ProjectScope{}, fmt.Errorf("read project role: %w", err)
		}
		if len(rawPermissions) == 0 || len(rawPermissions) > identity.MaxProjectRolePermissionsJSONBytes {
			return identity.ProjectScope{}, fmt.Errorf("project role permissions exceed the supported size")
		}
		if len(roleIDs) >= maxRoleMemberships {
			return identity.ProjectScope{}, fmt.Errorf("project scope exceeds the %d-role limit", maxRoleMemberships)
		}
		var permissions []string
		if err := json.Unmarshal([]byte(rawPermissions), &permissions); err != nil || permissions == nil {
			return identity.ProjectScope{}, fmt.Errorf("project role permissions are invalid")
		}
		if len(permissions) > maxRolePermissions {
			return identity.ProjectScope{}, fmt.Errorf("project role exceeds the %d-permission limit", maxRolePermissions)
		}
		roleIDs = append(roleIDs, roleID)
		for _, permission := range permissions {
			if !permissionNamePattern.MatchString(permission) {
				return identity.ProjectScope{}, fmt.Errorf("project role contains an invalid permission")
			}
			if _, exists := permissionSet[permission]; !exists && len(permissionSet) >= maxScopePermissions {
				return identity.ProjectScope{}, fmt.Errorf("project scope exceeds the %d-permission limit", maxScopePermissions)
			}
			permissionSet[permission] = struct{}{}
		}
	}
	if err := rows.Err(); err != nil {
		return identity.ProjectScope{}, fmt.Errorf("read project memberships: %w", err)
	}
	if err := rows.Close(); err != nil {
		return identity.ProjectScope{}, fmt.Errorf("close project memberships: %w", err)
	}
	if len(roleIDs) == 0 {
		return identity.ProjectScope{}, ErrProjectAccessDenied
	}
	permissions := make([]string, 0, len(permissionSet))
	for permission := range permissionSet {
		permissions = append(permissions, permission)
	}
	sort.Strings(permissions)
	scope, err := identity.NewProjectScopeWithRoles(principal, projectID, roleIDs, permissions)
	if err != nil {
		return identity.ProjectScope{}, fmt.Errorf("construct project scope: %w", err)
	}
	return scope, nil
}

// Refresh rotates the refresh credential transactionally. Any replay of a
// previously consumed token revokes the complete session family.
func (s *Service) Refresh(ctx context.Context, rawToken string) (Credentials, error) {
	return s.refresh(ctx, rawToken, "", "")
}

// RefreshOperator rotates only installation operator sessions.
func (s *Service) RefreshOperator(ctx context.Context, rawToken string) (Credentials, error) {
	return s.refresh(ctx, rawToken, identity.PrincipalOperator, "")
}

// RefreshProject rotates a project user's credential only within its original project.
func (s *Service) RefreshProject(ctx context.Context, projectID, rawToken string) (Credentials, error) {
	if projectID == "" {
		return Credentials{}, ErrProjectAccessDenied
	}
	return s.refresh(ctx, rawToken, identity.PrincipalUser, projectID)
}

const refreshCredentialSource = ` FROM session_refresh_tokens r JOIN sessions s
	ON r.session_id = s.id AND r.family_id = s.family_id WHERE r.token_hash = ?`

const accessCredentialSource = ` FROM sessions s WHERE s.access_hash = ?`

type sessionCredentialScope struct {
	principalType identity.PrincipalType
	projectID     sql.NullString
}

// Read only scope metadata to distinguish an unknown credential from one
// issued for a different scope without reading the other session's state.
func readCredentialScope(ctx context.Context, tx *dbx.Tx, source string, hash []byte) (sessionCredentialScope, error) {
	var scope sessionCredentialScope
	err := tx.QueryRowContext(ctx, "SELECT s.principal_type, s.project_id"+source, hash).Scan(&scope.principalType, &scope.projectID)
	return scope, err
}

func sessionScopePredicate(dialect dbx.Dialect) string {
	return " AND s.project_id " + nullableProjectMatch(dialect, false) + " AND s.principal_type = ?"
}

func (s *Service) rejectUnknownRefresh(ctx context.Context, tx *dbx.Tx) error {
	if err := s.appendRefreshAudit(ctx, tx, "", nil, "failure", "unknown"); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit invalid refresh audit: %w", err)
	}
	return ErrInvalidCredentials
}

func (s *Service) refresh(ctx context.Context, rawToken string, expectedType identity.PrincipalType, expectedProject string) (Credentials, error) {
	if s == nil || s.db == nil {
		return Credentials{}, fmt.Errorf("refresh session: auth service is unavailable")
	}
	oldHash, err := credentialHash(rawToken)
	if err != nil {
		if auditErr := s.recordAuthAttempt(ctx, "", nil, "auth.refresh", "failure", "unknown"); auditErr != nil {
			return Credentials{}, auditErr
		}
		return Credentials{}, ErrInvalidCredentials
	}
	tx, err := s.db.BeginWriteTx(ctx)
	if err != nil {
		return Credentials{}, fmt.Errorf("begin session refresh: %w", err)
	}
	defer tx.Rollback()
	// Obtain SQLite's write lock before reading token state. A concurrent refresh
	// then observes the first transaction's consumed marker instead of rotating
	// the same credential twice.
	if err := serializeSessionWrite(ctx, tx, `UPDATE session_refresh_tokens SET consumed_at = consumed_at WHERE 0`); err != nil {
		return Credentials{}, fmt.Errorf("serialize session refresh: %w", err)
	}
	scope, err := readCredentialScope(ctx, tx, refreshCredentialSource, oldHash[:])
	if errors.Is(err, sql.ErrNoRows) {
		return Credentials{}, s.rejectUnknownRefresh(ctx, tx)
	}
	if err != nil {
		return Credentials{}, fmt.Errorf("read refresh scope: %w", err)
	}
	projectID, principalType := scope.projectID, scope.principalType
	if expectedType == identity.PrincipalOperator && (principalType != identity.PrincipalOperator || projectID.Valid) {
		return Credentials{}, ErrInvalidCredentials
	}
	if expectedType == identity.PrincipalUser && (principalType != identity.PrincipalUser || !projectID.Valid || projectID.String != expectedProject) {
		return Credentials{}, ErrProjectAccessDenied
	}

	var sessionID, familyID, principalID string
	expires := dbx.Timestamp{Layout: authTimeLayout}
	var consumedAt, revokedAt sql.NullString
	var currentRefreshHash []byte
	err = tx.QueryRowContext(ctx, `SELECT r.session_id, s.family_id, r.expires_at, r.consumed_at,
		s.principal_id, s.refresh_hash, s.revoked_at`+refreshCredentialSource+sessionScopePredicate(tx.Dialect()),
		oldHash[:], projectID, principalType).Scan(&sessionID, &familyID, &expires, &consumedAt, &principalID, &currentRefreshHash, &revokedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return Credentials{}, s.rejectUnknownRefresh(ctx, tx)
	}
	if err != nil {
		return Credentials{}, fmt.Errorf("read refresh token: %w", err)
	}
	if consumedAt.Valid || string(currentRefreshHash) != string(oldHash[:]) {
		if _, err := tx.ExecContext(ctx, `UPDATE sessions SET revoked_at = ? WHERE family_id = ? AND project_id `+nullableProjectMatch(tx.Dialect(), false)+` AND principal_type = ? AND principal_id = ? AND revoked_at IS NULL`, authTimeParam(tx.Dialect(), s.now().UTC()), familyID, projectID, principalType, principalID); err != nil {
			return Credentials{}, fmt.Errorf("revoke replayed session family: %w", err)
		}
		if err := s.appendRefreshAudit(ctx, tx, nullableString(projectID), nil, "denied", sessionID); err != nil {
			return Credentials{}, err
		}
		if err := tx.Commit(); err != nil {
			return Credentials{}, fmt.Errorf("commit replay response: %w", err)
		}
		return Credentials{}, ErrInvalidCredentials
	}
	now := s.now().UTC()
	parsedExpiry, parseErr := time.Parse(authTimeLayout, expires.String)
	if parseErr != nil || !parsedExpiry.After(now) || revokedAt.Valid {
		if err := s.appendRefreshAudit(ctx, tx, nullableString(projectID), nil, "denied", sessionID); err != nil {
			return Credentials{}, err
		}
		if err := tx.Commit(); err != nil {
			return Credentials{}, fmt.Errorf("commit expired refresh audit: %w", err)
		}
		return Credentials{}, ErrInvalidCredentials
	}
	principal, err := identity.NewPrincipal(principalID, principalType)
	if err != nil {
		return Credentials{}, fmt.Errorf("read session principal: %w", err)
	}
	active, err := principalActive(ctx, tx, principal, projectID)
	if err != nil {
		return Credentials{}, err
	}
	if !active {
		if _, err := tx.ExecContext(ctx, `UPDATE sessions SET revoked_at = ? WHERE family_id = ? AND project_id `+nullableProjectMatch(tx.Dialect(), false)+` AND principal_type = ? AND principal_id = ? AND revoked_at IS NULL`, authTimeParam(tx.Dialect(), now), familyID, projectID, principalType, principalID); err != nil {
			return Credentials{}, fmt.Errorf("revoke inactive principal session family: %w", err)
		}
		if err := s.appendRefreshAudit(ctx, tx, nullableString(projectID), nil, "denied", sessionID); err != nil {
			return Credentials{}, err
		}
		if err := tx.Commit(); err != nil {
			return Credentials{}, fmt.Errorf("commit inactive refresh audit: %w", err)
		}
		return Credentials{}, ErrInvalidCredentials
	}
	rotated, err := s.newCredentials(principal, nullableString(projectID))
	if err != nil {
		return Credentials{}, err
	}
	rotated.SessionID = sessionID
	rotated.FamilyID = familyID
	accessHash := rotated.accessHash
	refreshHash := rotated.refreshHash
	result, err := tx.ExecContext(ctx, `UPDATE session_refresh_tokens SET consumed_at = ?
		WHERE token_hash = ? AND session_id = ? AND consumed_at IS NULL
		AND EXISTS (SELECT 1 FROM sessions s WHERE s.id = session_refresh_tokens.session_id
			AND s.family_id = session_refresh_tokens.family_id`+sessionScopePredicate(tx.Dialect())+`)`,
		authTimeParam(tx.Dialect(), now), oldHash[:], sessionID, projectID, principalType)
	if err != nil {
		return Credentials{}, fmt.Errorf("mark refresh token consumed: %w", err)
	}
	updated, err := result.RowsAffected()
	if err != nil || updated != 1 {
		return Credentials{}, fmt.Errorf("mark refresh token consumed: expected one row, updated %d: %w", updated, err)
	}
	result, err = tx.ExecContext(ctx, `UPDATE sessions SET password_verified_at = NULL, mfa_verified_at = NULL, access_hash = ?, refresh_hash = ?, access_expires_at = ?, expires_at = ? WHERE id = ? AND project_id `+nullableProjectMatch(tx.Dialect(), false)+` AND principal_type = ? AND revoked_at IS NULL`, accessHash[:], refreshHash[:], authTimeParam(tx.Dialect(), rotated.AccessExpiresAt), authTimeParam(tx.Dialect(), rotated.ExpiresAt), sessionID, projectID, principalType)
	if err != nil {
		return Credentials{}, fmt.Errorf("rotate session credentials: %w", err)
	}
	updated, err = result.RowsAffected()
	if err != nil || updated != 1 {
		return Credentials{}, fmt.Errorf("rotate session credentials: expected one row, updated %d: %w", updated, err)
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO session_refresh_tokens(token_hash, session_id, family_id, issued_at, expires_at, consumed_at) VALUES (?, ?, ?, ?, ?, NULL)`, refreshHash[:], sessionID, familyID, authTimeParam(tx.Dialect(), now), authTimeParam(tx.Dialect(), rotated.ExpiresAt)); err != nil {
		return Credentials{}, fmt.Errorf("record rotated refresh token: %w", err)
	}
	if err := s.appendRefreshAudit(ctx, tx, nullableString(projectID), &principal, "success", sessionID); err != nil {
		return Credentials{}, err
	}
	if err := tx.Commit(); err != nil {
		return Credentials{}, fmt.Errorf("commit session refresh: %w", err)
	}
	return rotated, nil
}

// LogoutAccess ends the session owning this access token within its original
// project. An empty project selects only a platform operator session.
func (s *Service) LogoutAccess(ctx context.Context, projectID, rawToken string) error {
	return s.revoke(ctx, rawToken, projectID, false)
}

// LogoutBrowser revokes the family identified by a scoped browser refresh
// cookie, including when access has expired or rotation raced with logout.
// An already-cleared family is an idempotent success.
func (s *Service) LogoutBrowser(ctx context.Context, projectID, refreshToken string) error {
	return s.revoke(ctx, refreshToken, projectID, true)
}
func (s *Service) revoke(ctx context.Context, rawToken, expectedProject string, browser bool) error {
	if s == nil || s.db == nil {
		return fmt.Errorf("revoke session: auth service is unavailable")
	}
	hash, err := credentialHash(rawToken)
	if err != nil {
		return ErrInvalidCredentials
	}
	tx, err := s.db.BeginWriteTx(ctx)
	if err != nil {
		return fmt.Errorf("begin session revocation: %w", err)
	}
	defer tx.Rollback()
	if !browser {
		if err := lockPostgresIdentityWrites(ctx, tx); err != nil {
			return err
		}
	}
	source := accessCredentialSource
	if browser {
		// Serialize with rotation before looking up the refresh family.
		if err := serializeSessionWrite(ctx, tx, `UPDATE session_refresh_tokens SET consumed_at=consumed_at WHERE 0`); err != nil {
			return fmt.Errorf("serialize browser logout: %w", err)
		}
		source = refreshCredentialSource
	}
	source += " AND s.revoked_at IS NULL"
	scope, err := readCredentialScope(ctx, tx, source, hash[:])
	if err != nil {
		return revocationLookupError(err, browser)
	}
	projectID, principalType := scope.projectID, scope.principalType
	if nullableString(projectID) != expectedProject || (principalType == identity.PrincipalOperator) != (expectedProject == "") {
		return ErrProjectAccessDenied
	}
	var sessionID, principalID string
	if err := tx.QueryRowContext(ctx, "SELECT s.id, s.principal_id"+source+sessionScopePredicate(tx.Dialect()),
		hash[:], projectID, principalType).Scan(&sessionID, &principalID); err != nil {
		return revocationLookupError(err, browser)
	}
	principal, err := identity.NewPrincipal(principalID, principalType)
	if err != nil {
		return fmt.Errorf("read session principal: %w", err)
	}
	requestID, err := audit.RequestID(ctx)
	if err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE sessions SET revoked_at = ? WHERE id = ? AND project_id `+nullableProjectMatch(tx.Dialect(), false)+` AND principal_type = ? AND revoked_at IS NULL`, authTimeParam(tx.Dialect(), s.now().UTC()), sessionID, projectID, principalType); err != nil {
		return fmt.Errorf("revoke session: %w", err)
	}
	if projectID.Valid {
		if _, err := s.audit.AppendProjectAttemptTx(ctx, tx, projectID.String, &principal, audit.Metadata{Action: "auth.logout", TargetType: "session", TargetID: sessionID, Outcome: "success", RequestID: requestID}); err != nil {
			return fmt.Errorf("audit session revocation: %w", err)
		}
	} else {
		scope, err := identity.NewPlatformScope(principal)
		if err != nil {
			return ErrInvalidCredentials
		}
		if _, err := s.audit.AppendPlatformTx(ctx, tx, scope, audit.Metadata{Action: "auth.logout", TargetType: "session", TargetID: sessionID, Outcome: "success", RequestID: requestID}); err != nil {
			return fmt.Errorf("audit session revocation: %w", err)
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit session revocation: %w", err)
	}
	return nil
}

func revocationLookupError(err error, browser bool) error {
	if !errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("read session for revocation: %w", err)
	}
	if browser {
		return nil
	}
	return ErrInvalidCredentials
}

// DisableOperator disables one platform operator and revokes every session.
func (s *Service) DisableOperator(ctx context.Context, authenticated AuthenticatedPrincipal, operatorID string) error {
	if s == nil || s.db == nil {
		return ErrInvalidCredentials
	}
	tx, err := s.db.BeginWriteTx(ctx)
	if err != nil {
		return fmt.Errorf("begin operator disable: %w", err)
	}
	defer tx.Rollback()
	if err := lockOperatorWrites(ctx, tx); err != nil {
		return err
	}
	scope, err := s.authorizeOperatorManagement(ctx, tx, authenticated)
	if err != nil {
		return err
	}
	if !validPostgresID(tx.Dialect(), operatorID) {
		return ErrOperatorNotFound
	}
	var role identity.PlatformRole
	err = tx.QueryRowContext(ctx, `SELECT platform_role FROM operators WHERE id = ? AND status = 'active'`, operatorID).Scan(&role)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrOperatorNotFound
	}
	if err != nil {
		return fmt.Errorf("read target operator role: %w", err)
	}
	if role == identity.PlatformRoleOperator {
		var replacement bool
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM operators WHERE id <> ? AND status = 'active' AND platform_role = ?)`,
			operatorID, identity.PlatformRoleOperator).Scan(&replacement); err != nil {
			return fmt.Errorf("check for a remaining active operator: %w", err)
		}
		if !replacement {
			return ErrLastActiveOperator
		}
	}
	if err := ensureOperatorProjectsRetainOwners(ctx, tx, operatorID); err != nil {
		return err
	}
	result, err := tx.ExecContext(ctx, `UPDATE operators SET status = 'disabled' WHERE id = ? AND status = 'active'`, operatorID)
	if err != nil {
		return fmt.Errorf("disable operator: %w", err)
	}
	updated, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if updated != 1 {
		return ErrOperatorNotFound
	}
	if _, err := tx.ExecContext(ctx, `UPDATE sessions SET revoked_at = ? WHERE project_id IS NULL AND principal_type = 'operator' AND principal_id = ? AND revoked_at IS NULL`, authTimeParam(tx.Dialect(), s.now().UTC()), operatorID); err != nil {
		return fmt.Errorf("revoke disabled operator sessions: %w", err)
	}
	requestID, err := newUUID()
	if err != nil {
		return err
	}
	if _, err := s.audit.AppendPlatformTx(ctx, tx, scope, audit.Metadata{Action: "operator.disable", TargetType: "operator", TargetID: operatorID, Outcome: "success", RequestID: requestID}); err != nil {
		return fmt.Errorf("audit operator disable: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit operator disable: %w", err)
	}
	return nil
}

func (s *Service) createSession(ctx context.Context, credentials Credentials, updatedPasswordHash string, passwordVerifiedAt time.Time) error {
	tx, err := s.db.BeginWriteTx(ctx)
	if err != nil {
		return fmt.Errorf("begin session creation: %w", err)
	}
	defer tx.Rollback()
	if err := lockPostgresIdentityWrites(ctx, tx); err != nil {
		return err
	}
	if err := s.createSessionTx(ctx, tx, credentials, updatedPasswordHash, passwordVerifiedAt, time.Time{}); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit session creation: %w", err)
	}
	return nil
}

func (s *Service) createSessionTx(ctx context.Context, tx *dbx.Tx, credentials Credentials, updatedPasswordHash string, passwordVerifiedAt, mfaVerifiedAt time.Time) error {
	var currentStatus string
	var verifiedAt sql.NullString
	switch credentials.Principal.Type() {
	case identity.PrincipalOperator:
		if credentials.ProjectID != "" {
			return ErrInvalidCredentials
		}
		if err := tx.QueryRowContext(ctx, `SELECT status FROM operators WHERE id = ?`, credentials.Principal.ID()).Scan(&currentStatus); err != nil {
			return ErrInvalidCredentials
		}
	case identity.PrincipalUser:
		if credentials.ProjectID == "" {
			return ErrInvalidCredentials
		}
		if err := tx.QueryRowContext(ctx, `SELECT status,verified_at FROM users WHERE project_id = ? AND id = ?`, credentials.ProjectID, credentials.Principal.ID()).Scan(&currentStatus, &verifiedAt); err != nil {
			return ErrInvalidCredentials
		}
		if !verifiedAt.Valid {
			return ErrInvalidCredentials
		}
	default:
		return ErrInvalidCredentials
	}
	if currentStatus != "active" {
		return ErrInvalidCredentials
	}
	if updatedPasswordHash != "" && credentials.Principal.Type() == identity.PrincipalOperator {
		result, err := tx.ExecContext(ctx, `UPDATE operators SET password_hash = ? WHERE id = ? AND status = 'active'`, updatedPasswordHash, credentials.Principal.ID())
		if err != nil {
			return fmt.Errorf("rehash operator password: %w", err)
		}
		updated, err := result.RowsAffected()
		if err != nil || updated != 1 {
			return ErrInvalidCredentials
		}
	} else if updatedPasswordHash != "" {
		result, err := tx.ExecContext(ctx, `UPDATE users SET password_hash = ? WHERE project_id = ? AND id = ? AND status = 'active' AND verified_at IS NOT NULL`, updatedPasswordHash, credentials.ProjectID, credentials.Principal.ID())
		if err != nil {
			return fmt.Errorf("rehash user password: %w", err)
		}
		updated, err := result.RowsAffected()
		if err != nil || updated != 1 {
			return ErrInvalidCredentials
		}
	}
	accessHash := credentials.accessHash
	refreshHash := credentials.refreshHash
	now := s.now().UTC()
	var projectID any
	if credentials.ProjectID != "" {
		projectID = credentials.ProjectID
	}
	var passwordProof any
	if !passwordVerifiedAt.IsZero() {
		passwordProof = authTimeParam(tx.Dialect(), passwordVerifiedAt)
	}
	var mfaProof any
	if !mfaVerifiedAt.IsZero() {
		mfaProof = authTimeParam(tx.Dialect(), mfaVerifiedAt)
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO sessions(id, family_id, principal_type, principal_id, project_id, access_hash, refresh_hash, access_expires_at, expires_at, revoked_at, created_at, password_verified_at, mfa_verified_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, NULL, ?, ?, ?)`, credentials.SessionID, credentials.FamilyID, credentials.Principal.Type(), credentials.Principal.ID(), projectID, accessHash[:], refreshHash[:], authTimeParam(tx.Dialect(), credentials.AccessExpiresAt), authTimeParam(tx.Dialect(), credentials.ExpiresAt), authTimeParam(tx.Dialect(), now), passwordProof, mfaProof); err != nil {
		return fmt.Errorf("create session: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO session_refresh_tokens(token_hash, session_id, family_id, issued_at, expires_at, consumed_at) VALUES (?, ?, ?, ?, ?, NULL)`, refreshHash[:], credentials.SessionID, credentials.FamilyID, authTimeParam(tx.Dialect(), now), authTimeParam(tx.Dialect(), credentials.ExpiresAt)); err != nil {
		return fmt.Errorf("record refresh credential: %w", err)
	}
	requestID, err := newUUID()
	if err != nil {
		return err
	}
	metadata := audit.Metadata{Action: "auth.login", TargetType: "session", TargetID: credentials.SessionID, Outcome: "success", RequestID: requestID}
	if credentials.ProjectID != "" {
		if _, err := s.audit.AppendProjectAttemptTx(ctx, tx, credentials.ProjectID, &credentials.Principal, metadata); err != nil {
			return fmt.Errorf("audit user login: %w", err)
		}
	} else {
		scope, err := identity.NewPlatformScope(credentials.Principal)
		if err != nil {
			return err
		}
		if _, err := s.audit.AppendPlatformTx(ctx, tx, scope, metadata); err != nil {
			return fmt.Errorf("audit operator login: %w", err)
		}
	}
	return nil
}

func (s *Service) recordAuthAttempt(ctx context.Context, projectID string, actor *identity.Principal, action, outcome, targetID string) error {
	tx, err := s.db.BeginWriteTx(ctx)
	if err != nil {
		return fmt.Errorf("begin login audit: %w", err)
	}
	defer tx.Rollback()
	if err := s.appendAuthAudit(ctx, tx, projectID, actor, action, outcome, targetID); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit login audit: %w", err)
	}
	return nil
}

func (s *Service) appendRefreshAudit(ctx context.Context, tx *dbx.Tx, projectID string, actor *identity.Principal, outcome, targetID string) error {
	return s.appendAuthAudit(ctx, tx, projectID, actor, "auth.refresh", outcome, targetID)
}

func (s *Service) appendAuthAudit(ctx context.Context, tx *dbx.Tx, projectID string, actor *identity.Principal, action, outcome, targetID string) error {
	requestID, err := audit.RequestID(ctx)
	if err != nil {
		return err
	}
	targetType := "session"
	switch action {
	case "operator.enroll", "operator.disable":
		targetType = "operator"
	case "auth.register", "auth.verify_email", "auth.complete_invitation":
		targetType = "user"
	case "auth.login":
		if projectID != "" {
			targetType = "user"
		} else {
			targetType = "operator"
		}
	}
	metadata := audit.Metadata{Action: action, TargetType: targetType, TargetID: targetID, Outcome: outcome, RequestID: requestID}
	if projectID != "" {
		_, err = s.audit.AppendProjectAttemptTx(ctx, tx, projectID, actor, metadata)
	} else {
		_, err = s.audit.AppendPlatformAttemptTx(ctx, tx, actor, metadata)
	}
	if err != nil {
		return fmt.Errorf("audit authentication attempt: %w", err)
	}
	return nil
}

func principalActive(ctx context.Context, tx *dbx.Tx, principal identity.Principal, projectID sql.NullString) (bool, error) {
	if !validPostgresID(tx.Dialect(), principal.ID()) || (projectID.Valid && !validPostgresID(tx.Dialect(), projectID.String)) {
		return false, nil
	}
	var status string
	if principal.Type() == identity.PrincipalOperator {
		if projectID.Valid {
			return false, nil
		}
		err := tx.QueryRowContext(ctx, `SELECT status FROM operators WHERE id = ?`, principal.ID()).Scan(&status)
		if errors.Is(err, sql.ErrNoRows) {
			return false, nil
		}
		if err != nil {
			return false, fmt.Errorf("check operator status: %w", err)
		}
		return status == "active", nil
	}
	if !projectID.Valid {
		return false, nil
	}
	var verified sql.NullString
	err := tx.QueryRowContext(ctx, `SELECT status, verified_at FROM users WHERE project_id = ? AND id = ?`, projectID.String, principal.ID()).Scan(&status, &verified)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("check user status: %w", err)
	}
	return status == "active" && verified.Valid, nil
}

func (s *Service) newCredentials(principal identity.Principal, projectID string) (Credentials, error) {
	sessionID, err := newUUID()
	if err != nil {
		return Credentials{}, err
	}
	familyID, err := newUUID()
	if err != nil {
		return Credentials{}, err
	}
	access, accessHash, err := newOpaqueCredential()
	if err != nil {
		return Credentials{}, err
	}
	refresh, refreshHash, err := newOpaqueCredential()
	if err != nil {
		return Credentials{}, err
	}
	now := authInstant(s.db.Dialect(), s.now())
	return Credentials{SessionID: sessionID, FamilyID: familyID, Principal: principal, ProjectID: projectID, AccessToken: access, RefreshToken: refresh, AccessExpiresAt: now.Add(accessLifetime), ExpiresAt: now.Add(refreshLifetime), accessHash: accessHash, refreshHash: refreshHash}, nil
}

func newOpaqueCredential() (string, [sha256.Size]byte, error) {
	var value [32]byte
	if _, err := rand.Read(value[:]); err != nil {
		return "", [sha256.Size]byte{}, fmt.Errorf("generate opaque credential: %w", err)
	}
	raw := base64.RawURLEncoding.EncodeToString(value[:])
	return raw, sha256.Sum256([]byte(raw)), nil
}

func credentialHash(raw string) ([sha256.Size]byte, error) {
	if len(raw) != 43 {
		return [sha256.Size]byte{}, fmt.Errorf("credential must be 43-character base64url")
	}
	decoded, err := base64.RawURLEncoding.DecodeString(raw)
	if err != nil || len(decoded) != 32 || base64.RawURLEncoding.EncodeToString(decoded) != raw {
		return [sha256.Size]byte{}, fmt.Errorf("credential is not canonical base64url")
	}
	return sha256.Sum256([]byte(raw)), nil
}

var ErrInvalidEmail = errors.New("email address is invalid")

func NormalizeEmail(raw string) (string, error) {
	if raw == "" || len(raw) > 254 || strings.TrimSpace(raw) != raw {
		return "", ErrInvalidEmail
	}
	parsed, err := mail.ParseAddress(raw)
	if err != nil || parsed.Address != raw || strings.Count(raw, "@") != 1 {
		return "", ErrInvalidEmail
	}
	local, domain, ok := strings.Cut(raw, "@")
	if !ok || local == "" || domain == "" || strings.ContainsAny(raw, "\r\n\x00") {
		return "", ErrInvalidEmail
	}
	return strings.ToLower(raw), nil
}

func newUUID() (string, error) {
	value, err := uuid.NewRandom()
	if err != nil {
		return "", fmt.Errorf("generate identifier: %w", err)
	}
	return value.String(), nil
}

func formatAuthTime(value time.Time) string { return value.UTC().Format(authTimeLayout) }

func nullableString(value sql.NullString) string {
	if value.Valid {
		return value.String
	}
	return ""
}
