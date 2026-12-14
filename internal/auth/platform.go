package auth

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/k18labs/nucleus/internal/audit"
	"github.com/k18labs/nucleus/internal/identity"
	"github.com/k18labs/nucleus/internal/persistence/dbx"
)

const platformPasswordProofLifetime = 5 * time.Minute

type authQueryRower interface {
	QueryRowContext(context.Context, string, ...any) *dbx.Row
}

type platformSessionReader interface {
	authQueryRower
	Dialect() dbx.Dialect
}

// ResolvePlatformScope checks the live operator session and reads the
// operator's current role. The resulting scope grants no project membership.
func (s *Service) ResolvePlatformScope(ctx context.Context, authenticated AuthenticatedPrincipal) (identity.PlatformScope, error) {
	if s == nil || s.db == nil {
		return identity.PlatformScope{}, ErrInvalidCredentials
	}
	return s.resolvePlatformScope(ctx, s.db, authenticated, 0)
}

func (s *Service) resolvePlatformScope(ctx context.Context, reader platformSessionReader, authenticated AuthenticatedPrincipal, maxPasswordAge time.Duration) (identity.PlatformScope, error) {
	if authenticated.sessionID == "" || !authenticated.principal.Valid() ||
		authenticated.principal.Type() != identity.PrincipalOperator || authenticated.projectID != "" {
		return identity.PlatformScope{}, ErrInvalidCredentials
	}
	var role identity.PlatformRole
	expiry := dbx.Timestamp{Layout: authTimeLayout}
	proof := dbx.Timestamp{Layout: authTimeLayout}
	err := reader.QueryRowContext(ctx, `SELECT o.platform_role, s.access_expires_at, s.password_verified_at
		FROM sessions AS s JOIN operators AS o ON o.id = s.principal_id
		WHERE s.id = ? AND s.access_hash = ? AND s.principal_id = ?
		  AND s.principal_type = 'operator' AND s.project_id IS NULL AND s.revoked_at IS NULL
		  AND o.status = 'active'`, authenticated.sessionID, authenticated.accessHash[:], authenticated.principal.ID()).Scan(&role, &expiry, &proof)
	if errors.Is(err, sql.ErrNoRows) {
		return identity.PlatformScope{}, ErrInvalidCredentials
	}
	if err != nil {
		return identity.PlatformScope{}, fmt.Errorf("read platform session and role: %w", err)
	}
	now := s.now().UTC()
	expires, err := time.Parse(authTimeLayout, expiry.String)
	if err != nil || !expires.After(now) {
		return identity.PlatformScope{}, ErrInvalidCredentials
	}
	scope, err := identity.NewPlatformScopeWithRole(authenticated.principal, role)
	if err != nil {
		return identity.PlatformScope{}, ErrPlatformAccessDenied
	}
	if maxPasswordAge > 0 {
		passwordVerifiedAt, err := time.Parse(authTimeLayout, proof.String)
		if !proof.Valid || err != nil || passwordVerifiedAt.After(now) || now.Sub(passwordVerifiedAt) > maxPasswordAge {
			return identity.PlatformScope{}, ErrRecentPasswordRequired
		}
	}
	return scope, nil
}

func (s *Service) authorizeOperatorManagement(ctx context.Context, reader platformSessionReader, authenticated AuthenticatedPrincipal) (identity.PlatformScope, error) {
	scope, err := s.resolvePlatformScope(ctx, reader, authenticated, platformPasswordProofLifetime)
	if err != nil {
		return identity.PlatformScope{}, err
	}
	if !scope.HasPermission(identity.PlatformPermissionOperatorManage) {
		return identity.PlatformScope{}, ErrPlatformAccessDenied
	}
	return scope, nil
}

// AddOperator creates a platform account and records the actor and target in
// one transaction. Only a live operator session with management access can add it.
func (s *Service) AddOperator(ctx context.Context, authenticated AuthenticatedPrincipal, role identity.PlatformRole, email, password string) (identity.Principal, error) {
	if s == nil || s.db == nil {
		return identity.Principal{}, ErrInvalidCredentials
	}
	if _, err := s.authorizeOperatorManagement(ctx, s.db, authenticated); err != nil {
		return identity.Principal{}, err
	}
	if !role.Valid() {
		return identity.Principal{}, fmt.Errorf("platform role must be operator or auditor")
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
	requestID, err := newUUID()
	if err != nil {
		return identity.Principal{}, err
	}
	tx, err := s.db.BeginWriteTx(ctx)
	if err != nil {
		return identity.Principal{}, fmt.Errorf("begin operator creation: %w", err)
	}
	defer tx.Rollback()
	if err := lockOperatorWrites(ctx, tx); err != nil {
		return identity.Principal{}, err
	}
	scope, err := s.authorizeOperatorManagement(ctx, tx, authenticated)
	if err != nil {
		return identity.Principal{}, err
	}
	if err := insertOperator(ctx, tx, operatorID, normalized, passwordHash, role, s.now().UTC()); err != nil {
		return identity.Principal{}, err
	}
	if _, err := s.audit.AppendPlatformTx(ctx, tx, scope, audit.Metadata{Action: "operator.add", TargetType: "operator", TargetID: operatorID, Outcome: "success", RequestID: requestID}); err != nil {
		return identity.Principal{}, fmt.Errorf("audit operator creation: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return identity.Principal{}, fmt.Errorf("commit operator creation: %w", err)
	}
	return principal, nil
}

func lockOperatorWrites(ctx context.Context, tx *dbx.Tx) error {
	if tx.Dialect() == dbx.Postgres {
		return lockPostgresIdentityWrites(ctx, tx)
	}
	if _, err := tx.ExecContext(ctx, `UPDATE operators SET status = status WHERE 0`); err != nil {
		return fmt.Errorf("serialize operator management: %w", err)
	}
	return nil
}

func insertOperator(ctx context.Context, tx *dbx.Tx, id, email, passwordHash string, role identity.PlatformRole, createdAt time.Time) error {
	if _, err := tx.ExecContext(ctx, `INSERT INTO operators(id, normalized_email, password_hash, status, created_at, platform_role)
		VALUES (?, ?, ?, 'active', ?, ?)`, id, email, passwordHash, authTimeParam(tx.Dialect(), createdAt), role); err != nil {
		return fmt.Errorf("create operator: %w", err)
	}
	return nil
}

// AuthorizePlatformWriteTx takes the writer lock before checking the live
// account, current role, access hash and age of the session's password proof.
func (s *Service) AuthorizePlatformWriteTx(ctx context.Context, tx *dbx.Tx, actor AuthenticatedPrincipal, permission string) (identity.PlatformScope, error) {
	if err := lockOperatorWrites(ctx, tx); err != nil {
		return identity.PlatformScope{}, err
	}
	scope, err := s.resolvePlatformScope(ctx, tx, actor, platformPasswordProofLifetime)
	if err != nil {
		return identity.PlatformScope{}, err
	}
	if !scope.HasPermission(permission) {
		return identity.PlatformScope{}, ErrPlatformAccessDenied
	}
	return scope, nil
}
