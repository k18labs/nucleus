package auth

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/k18labs/nucleus/internal/audit"
	"github.com/k18labs/nucleus/internal/identity"
)

const emailVerificationLifetime = 24 * time.Hour

var (
	ErrInvalidVerification     = errors.New("invalid or expired email verification credential")
	ErrRegistrationUnavailable = errors.New("registration is unavailable")
)

// VerificationChallenge carries a single-use credential to the trusted caller
// that will deliver it. Only its hash is persisted; callers must not log Token.
type VerificationChallenge struct {
	ID        string
	UserID    string
	Token     string
	ExpiresAt time.Time
}

// RegisterUser creates a project-local pending account and a hashed,
// single-use email-verification challenge. It does not send email or expose a
// public route; a future transport must deliver Token through a trusted mail
// adapter and apply rate limits before enabling registration.
func (s *Service) RegisterUser(ctx context.Context, projectID, email, password string) (VerificationChallenge, error) {
	if s == nil || s.db == nil || projectID == "" {
		return VerificationChallenge{}, fmt.Errorf("register project user: auth service is unavailable or project is blank")
	}
	normalized, err := NormalizeEmail(email)
	if err != nil {
		return VerificationChallenge{}, err
	}
	passwordHash, err := s.passwords.Hash(ctx, password)
	if err != nil {
		return VerificationChallenge{}, err
	}
	userID, err := newUUID()
	if err != nil {
		return VerificationChallenge{}, err
	}
	// The logical challenge schema is keyed by (project_id,id); using the
	// pending user ID makes the challenge-to-user relationship unambiguous.
	challengeID := userID
	token, tokenHash, err := newOpaqueCredential()
	if err != nil {
		return VerificationChallenge{}, err
	}
	now := s.now().UTC()
	expires := now.Add(emailVerificationLifetime)
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return VerificationChallenge{}, fmt.Errorf("begin project user registration: %w", err)
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, `INSERT INTO users(project_id,id,email_normalized,password_hash,verified_at,status,created_at) VALUES(?,?,?,?,NULL,'pending',?)`, projectID, userID, normalized, passwordHash, formatAuthTime(now)); err != nil {
		if stringsContainsUnique(err.Error()) {
			return VerificationChallenge{}, ErrRegistrationUnavailable
		}
		return VerificationChallenge{}, fmt.Errorf("create project user: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO challenges(project_id,id,purpose,token_hash,expires_at,consumed_at) VALUES(?,?,'email_verify',?,?,NULL)`, projectID, challengeID, tokenHash[:], formatAuthTime(expires)); err != nil {
		return VerificationChallenge{}, fmt.Errorf("create email verification challenge: %w", err)
	}
	if err := s.appendProjectAudit(ctx, tx, projectID, nil, "auth.register", "user", userID, "success"); err != nil {
		return VerificationChallenge{}, err
	}
	if err := tx.Commit(); err != nil {
		return VerificationChallenge{}, fmt.Errorf("commit project user registration: %w", err)
	}
	return VerificationChallenge{ID: challengeID, UserID: userID, Token: token, ExpiresAt: expires}, nil
}

// VerifyEmail activates one pending user after consuming the matching,
// unexpired project-scoped email challenge.
func (s *Service) VerifyEmail(ctx context.Context, projectID, rawToken string) error {
	if s == nil || s.db == nil || projectID == "" {
		return fmt.Errorf("verify project email: auth service is unavailable or project is blank")
	}
	tokenHash, err := credentialHash(rawToken)
	if err != nil {
		if auditErr := s.recordProjectAttempt(ctx, projectID, nil, "auth.verify_email", "failure", "unknown"); auditErr != nil {
			return auditErr
		}
		return ErrInvalidVerification
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin email verification: %w", err)
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, `UPDATE challenges SET consumed_at = consumed_at WHERE project_id = ? AND purpose = 'email_verify' AND token_hash = ?`, projectID, tokenHash[:]); err != nil {
		return fmt.Errorf("serialize email verification: %w", err)
	}
	var userID, expires string
	var consumed sql.NullString
	err = tx.QueryRowContext(ctx, `SELECT id, expires_at, consumed_at FROM challenges WHERE project_id = ? AND purpose = 'email_verify' AND token_hash = ?`, projectID, tokenHash[:]).Scan(&userID, &expires, &consumed)
	if errors.Is(err, sql.ErrNoRows) {
		if auditErr := s.appendProjectAudit(ctx, tx, projectID, nil, "auth.verify_email", "user", "unknown", "failure"); auditErr != nil {
			return auditErr
		}
		if err := tx.Commit(); err != nil {
			return fmt.Errorf("commit invalid email verification audit: %w", err)
		}
		return ErrInvalidVerification
	}
	if err != nil {
		return fmt.Errorf("read email verification challenge: %w", err)
	}
	now := s.now().UTC()
	expiresAt, parseErr := time.Parse(authTimeLayout, expires)
	if consumed.Valid || parseErr != nil || !expiresAt.After(now) {
		if auditErr := s.appendProjectAudit(ctx, tx, projectID, nil, "auth.verify_email", "user", userID, "failure"); auditErr != nil {
			return auditErr
		}
		if err := tx.Commit(); err != nil {
			return fmt.Errorf("commit expired email verification audit: %w", err)
		}
		return ErrInvalidVerification
	}
	result, err := tx.ExecContext(ctx, `UPDATE users SET status = 'active', verified_at = ? WHERE project_id = ? AND id = ? AND status = 'pending' AND verified_at IS NULL`, formatAuthTime(now), projectID, userID)
	if err != nil {
		return fmt.Errorf("activate verified project user: %w", err)
	}
	updated, err := result.RowsAffected()
	if err != nil || updated != 1 {
		return ErrInvalidVerification
	}
	if _, err := tx.ExecContext(ctx, `UPDATE challenges SET consumed_at = ? WHERE project_id = ? AND id = ? AND consumed_at IS NULL`, formatAuthTime(now), projectID, userID); err != nil {
		return fmt.Errorf("consume email verification challenge: %w", err)
	}
	if err := s.appendProjectAudit(ctx, tx, projectID, nil, "auth.verify_email", "user", userID, "success"); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit email verification: %w", err)
	}
	return nil
}

// AuthenticateUser verifies an active, verified project-local user. The
// explicit projectID is part of the credential lookup and resulting session.
func (s *Service) AuthenticateUser(ctx context.Context, projectID, email, password string) (Credentials, error) {
	if s == nil || s.db == nil || projectID == "" {
		return Credentials{}, fmt.Errorf("authenticate project user: auth service is unavailable or project is blank")
	}
	normalized, emailErr := NormalizeEmail(email)
	var userID, passwordHash, status string
	var verifiedAt sql.NullString
	var lookupErr error
	if emailErr == nil {
		lookupErr = s.db.QueryRowContext(ctx, `SELECT id,password_hash,status,verified_at FROM users WHERE project_id = ? AND email_normalized = ?`, projectID, normalized).Scan(&userID, &passwordHash, &status, &verifiedAt)
	}
	known := emailErr == nil && lookupErr == nil
	if lookupErr != nil && !errors.Is(lookupErr, sql.ErrNoRows) {
		return Credentials{}, fmt.Errorf("read project user credentials: %w", lookupErr)
	}
	if !known {
		passwordHash = s.dummyHash
	}
	validPasswordInput := len(password) >= 12 && len(password) <= maxPasswordBytes
	candidate := password
	if !validPasswordInput {
		candidate = dummyPassword
	}
	valid, err := s.passwords.Verify(ctx, passwordHash, candidate)
	if err != nil {
		return Credentials{}, err
	}
	if !validPasswordInput || !known || status != "active" || !verifiedAt.Valid || !valid {
		if err := s.recordProjectAttempt(ctx, projectID, nil, "auth.login", "failure", "unknown"); err != nil {
			return Credentials{}, err
		}
		return Credentials{}, ErrInvalidCredentials
	}
	principal, err := identity.NewPrincipal(userID, identity.PrincipalUser)
	if err != nil {
		return Credentials{}, err
	}
	needsRehash, err := s.passwords.NeedsRehash(passwordHash)
	if err != nil {
		return Credentials{}, err
	}
	updatedPasswordHash := ""
	if needsRehash {
		updatedPasswordHash, err = s.passwords.Hash(ctx, password)
		if err != nil {
			return Credentials{}, err
		}
	}
	credentials, err := s.newCredentials(principal, projectID)
	if err != nil {
		return Credentials{}, err
	}
	if err := s.createSession(ctx, credentials, updatedPasswordHash, time.Time{}); err != nil {
		return Credentials{}, err
	}
	return credentials, nil
}

// AssignRole creates an explicit project membership. A caller needs the
// membership.manage permission in a scope already resolved for this project.
func (s *Service) AssignRole(ctx context.Context, scope identity.ProjectScope, principalType identity.PrincipalType, principalID, roleID string) error {
	if s == nil || s.db == nil || !scope.Valid() || !scope.HasPermission("membership.manage") {
		return ErrProjectAccessDenied
	}
	_, err := identity.NewPrincipal(principalID, principalType)
	if err != nil {
		return err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin membership assignment: %w", err)
	}
	defer tx.Rollback()
	if principalType == identity.PrincipalOperator {
		var status string
		if err := tx.QueryRowContext(ctx, `SELECT status FROM operators WHERE id = ?`, principalID).Scan(&status); err != nil || status != "active" {
			return ErrProjectAccessDenied
		}
	} else {
		var status string
		var verified sql.NullString
		if err := tx.QueryRowContext(ctx, `SELECT status,verified_at FROM users WHERE project_id = ? AND id = ?`, scope.ProjectID(), principalID).Scan(&status, &verified); err != nil || status != "active" || !verified.Valid {
			return ErrProjectAccessDenied
		}
	}
	var memberships int
	if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM memberships WHERE project_id = ? AND principal_type = ? AND principal_id = ?`, scope.ProjectID(), principalType, principalID).Scan(&memberships); err != nil {
		return fmt.Errorf("count project role memberships: %w", err)
	}
	if memberships >= maxRoleMemberships {
		return fmt.Errorf("principal already has the maximum of %d project role memberships", maxRoleMemberships)
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO memberships(project_id,principal_type,principal_id,role_id,created_at) VALUES(?,?,?,?,?)`, scope.ProjectID(), principalType, principalID, roleID, formatAuthTime(s.now())); err != nil {
		return fmt.Errorf("assign project role: %w", err)
	}
	if err := s.appendProjectAudit(ctx, tx, scope.ProjectID(), ptrPrincipal(scope.Principal()), "membership.assign", string(principalType), principalID, "success"); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit membership assignment: %w", err)
	}
	return nil
}

// DisableUser disables one project-local user and revokes all of that user's
// project sessions in the same transaction.
func (s *Service) DisableUser(ctx context.Context, scope identity.ProjectScope, userID string) error {
	if s == nil || s.db == nil || !scope.Valid() || !scope.HasPermission("user.manage") {
		return ErrProjectAccessDenied
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin project user disable: %w", err)
	}
	defer tx.Rollback()
	result, err := tx.ExecContext(ctx, `UPDATE users SET status = 'disabled' WHERE project_id = ? AND id = ? AND status = 'active'`, scope.ProjectID(), userID)
	if err != nil {
		return fmt.Errorf("disable project user: %w", err)
	}
	updated, err := result.RowsAffected()
	if err != nil || updated != 1 {
		return ErrProjectAccessDenied
	}
	if _, err := tx.ExecContext(ctx, `UPDATE sessions SET revoked_at = ? WHERE principal_type = 'user' AND principal_id = ? AND project_id = ? AND revoked_at IS NULL`, formatAuthTime(s.now()), userID, scope.ProjectID()); err != nil {
		return fmt.Errorf("revoke disabled user sessions: %w", err)
	}
	if err := s.appendProjectAudit(ctx, tx, scope.ProjectID(), ptrPrincipal(scope.Principal()), "user.disable", "user", userID, "success"); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit project user disable: %w", err)
	}
	return nil
}

func (s *Service) recordProjectAttempt(ctx context.Context, projectID string, actor *identity.Principal, action, outcome, targetID string) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin project authentication audit: %w", err)
	}
	defer tx.Rollback()
	// An anonymous attempt at a nonexistent project cannot use a project
	// audit row. Record it without caller-supplied identifiers.
	var exists bool
	if err := tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM projects WHERE id = ?)", projectID).Scan(&exists); err != nil {
		return fmt.Errorf("resolve authentication audit project: %w", err)
	}
	if !exists && actor == nil {
		err = s.appendAuthAudit(ctx, tx, "", nil, action, outcome, targetID)
	} else {
		err = s.appendProjectAudit(ctx, tx, projectID, actor, action, "user", targetID, outcome)
	}
	if err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit project authentication audit: %w", err)
	}
	return nil
}

func (s *Service) appendProjectAudit(ctx context.Context, tx *sql.Tx, projectID string, actor *identity.Principal, action, targetType, targetID, outcome string) error {
	requestID, err := newUUID()
	if err != nil {
		return err
	}
	_, err = s.audit.AppendProjectAttemptTx(ctx, tx, projectID, actor, audit.Metadata{Action: action, TargetType: targetType, TargetID: targetID, Outcome: outcome, RequestID: requestID})
	if err != nil {
		return fmt.Errorf("audit project authentication event: %w", err)
	}
	return nil
}

func ptrPrincipal(principal identity.Principal) *identity.Principal { return &principal }

func stringsContainsUnique(message string) bool {
	return strings.Contains(message, "UNIQUE constraint failed")
}
