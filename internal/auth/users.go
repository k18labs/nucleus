package auth

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/k18labs/nucleus/internal/audit"
	"github.com/k18labs/nucleus/internal/identity"
	"github.com/k18labs/nucleus/internal/persistence/dbx"
)

const (
	emailVerificationLifetime = 24 * time.Hour
	emailVerificationPurpose  = "email_verify"
	invitationPurpose         = "invitation"
)

var (
	ErrInvalidVerification     = errors.New("invalid or expired email verification credential")
	ErrRegistrationUnavailable = errors.New("registration is unavailable")
	ErrInvitationUnavailable   = errors.New("invitation is unavailable")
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
	if !validPostgresID(s.db.Dialect(), projectID) {
		return VerificationChallenge{}, ErrRegistrationUnavailable
	}
	normalized, err := NormalizeEmail(email)
	if err != nil {
		return VerificationChallenge{}, err
	}
	passwordHash, err := s.passwords.Hash(ctx, password)
	if err != nil {
		return VerificationChallenge{}, err
	}
	tx, err := s.db.BeginWriteTx(ctx)
	if err != nil {
		return VerificationChallenge{}, fmt.Errorf("begin project user registration: %w", err)
	}
	defer tx.Rollback()
	challenge, err := s.issueVerificationChallenge(ctx, tx, projectID, normalized, sql.NullString{String: passwordHash, Valid: true}, emailVerificationPurpose)
	if err != nil {
		return VerificationChallenge{}, err
	}
	if err := s.appendProjectAudit(ctx, tx, projectID, nil, "auth.register", "user", challenge.UserID, "success"); err != nil {
		return VerificationChallenge{}, err
	}
	if err := tx.Commit(); err != nil {
		return VerificationChallenge{}, fmt.Errorf("commit project user registration: %w", err)
	}
	return challenge, nil
}

// CreateInvitation issues a challenge for a pending project user with no
// stored password, or replaces an expired challenge for the same account.
// Token is returned only after the invitation is committed.
func (s *Service) CreateInvitation(ctx context.Context, actor *AuthenticatedPrincipal, scope identity.ProjectScope, email string) (VerificationChallenge, error) {
	var challenge VerificationChallenge
	err := s.manageProject(ctx, actor, scope, "user.manage", func(tx *dbx.Tx, current identity.ProjectScope) error {
		normalized, err := NormalizeEmail(email)
		if err != nil {
			return err
		}
		action := "user.invite"
		challenge, err = s.issueVerificationChallenge(ctx, tx, current.ProjectID(), normalized, sql.NullString{}, invitationPurpose)
		if errors.Is(err, ErrRegistrationUnavailable) {
			action = "user.invite.reissue"
			challenge, err = s.reissueInvitation(ctx, tx, current.ProjectID(), normalized)
		}
		if err != nil {
			return err
		}
		return s.auditProjectMutation(ctx, tx, current, action, "user", challenge.UserID)
	})
	if err != nil {
		return VerificationChallenge{}, err
	}
	return challenge, nil
}

func (s *Service) reissueInvitation(ctx context.Context, tx *dbx.Tx, projectID, normalized string) (VerificationChallenge, error) {
	var userID string
	storedExpiry := dbx.Timestamp{Layout: authTimeLayout}
	err := tx.QueryRowContext(ctx, `SELECT u.id,c.expires_at
		FROM users u JOIN challenges c ON c.project_id = u.project_id AND c.id = u.id
		WHERE u.project_id = ? AND u.email_normalized = ? AND u.status = 'pending'
			AND u.password_hash IS NULL AND u.verified_at IS NULL
			AND c.purpose = ? AND c.consumed_at IS NULL`, projectID, normalized, invitationPurpose).Scan(&userID, &storedExpiry)
	if errors.Is(err, sql.ErrNoRows) {
		return VerificationChallenge{}, ErrInvitationUnavailable
	}
	if err != nil {
		return VerificationChallenge{}, fmt.Errorf("read existing invitation: %w", err)
	}
	now := s.now().UTC()
	expiresAt, err := time.Parse(authTimeLayout, storedExpiry.String)
	if err != nil || expiresAt.After(now) {
		return VerificationChallenge{}, ErrInvitationUnavailable
	}
	token, tokenHash, err := newOpaqueCredential()
	if err != nil {
		return VerificationChallenge{}, err
	}
	expiresAt = authInstant(tx.Dialect(), now.Add(emailVerificationLifetime))
	if err := updateProjectTarget(ctx, tx, "rotate expired invitation", `UPDATE challenges SET token_hash = ?, expires_at = ?
		WHERE project_id = ? AND id = ? AND purpose = ? AND consumed_at IS NULL`,
		tokenHash[:], authTimeParam(tx.Dialect(), expiresAt), projectID, userID, invitationPurpose); err != nil {
		return VerificationChallenge{}, err
	}
	return VerificationChallenge{ID: userID, UserID: userID, Token: token, ExpiresAt: expiresAt}, nil
}

func (s *Service) issueVerificationChallenge(ctx context.Context, tx *dbx.Tx, projectID, normalized string, passwordHash sql.NullString, purpose string) (VerificationChallenge, error) {
	// Using the user ID as the challenge ID binds it to the pending account.
	userID, err := newUUID()
	if err != nil {
		return VerificationChallenge{}, err
	}
	token, tokenHash, err := newOpaqueCredential()
	if err != nil {
		return VerificationChallenge{}, err
	}
	now := s.now().UTC()
	expires := authInstant(tx.Dialect(), now.Add(emailVerificationLifetime))
	query := `INSERT INTO users(project_id,id,email_normalized,password_hash,verified_at,status,created_at) VALUES(?,?,?,?,NULL,'pending',?)`
	if tx.Dialect() == dbx.Postgres {
		// A handled conflict must leave the transaction available to reissue
		// an existing invitation.
		query += " ON CONFLICT DO NOTHING"
	}
	result, err := tx.ExecContext(ctx, query, projectID, userID, normalized, passwordHash, authTimeParam(tx.Dialect(), now))
	if err != nil {
		if stringsContainsUnique(err.Error()) {
			return VerificationChallenge{}, ErrRegistrationUnavailable
		}
		return VerificationChallenge{}, fmt.Errorf("create project user: %w", err)
	}
	if tx.Dialect() == dbx.Postgres {
		count, err := result.RowsAffected()
		if err != nil {
			return VerificationChallenge{}, fmt.Errorf("count created project users: %w", err)
		}
		if count == 0 {
			return VerificationChallenge{}, ErrRegistrationUnavailable
		}
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO challenges(project_id,id,purpose,token_hash,expires_at,consumed_at) VALUES(?,?,?,?,?,NULL)`, projectID, userID, purpose, tokenHash[:], authTimeParam(tx.Dialect(), expires)); err != nil {
		return VerificationChallenge{}, fmt.Errorf("create verification challenge: %w", err)
	}
	return VerificationChallenge{ID: userID, UserID: userID, Token: token, ExpiresAt: expires}, nil
}

// VerifyEmail activates one pending user after consuming the matching,
// unexpired project-scoped email challenge.
func (s *Service) VerifyEmail(ctx context.Context, projectID, rawToken string) error {
	if s == nil || s.db == nil || projectID == "" {
		return ErrInvalidVerification
	}
	const action = "auth.verify_email"
	tokenHash, err := credentialHash(rawToken)
	if err != nil || !validPostgresID(s.db.Dialect(), projectID) {
		return s.rejectVerification(ctx, projectID, action)
	}
	return s.verifyChallenge(ctx, projectID, tokenHash, emailVerificationPurpose, action, "")
}

// CompleteInvitation authenticates the pending account with its one-time
// challenge and sets the invited user's chosen password before activation.
func (s *Service) CompleteInvitation(ctx context.Context, projectID, rawToken, password string) error {
	if s == nil || s.db == nil || projectID == "" {
		return ErrInvalidVerification
	}
	const action = "auth.complete_invitation"
	tokenHash, err := credentialHash(rawToken)
	if err != nil || !validPostgresID(s.db.Dialect(), projectID) {
		return s.rejectVerification(ctx, projectID, action)
	}
	// A cheap preflight avoids hashing a password for a random or consumed
	// credential. The transaction rechecks the challenge and pending account.
	var allowed bool
	err = s.db.QueryRowContext(ctx, `SELECT EXISTS (
		SELECT 1 FROM challenges c JOIN users u ON u.project_id = c.project_id AND u.id = c.id
		WHERE c.project_id = ? AND c.purpose = ? AND c.token_hash = ? AND c.consumed_at IS NULL AND c.expires_at > ?
		AND u.status = 'pending' AND u.verified_at IS NULL AND u.password_hash IS NULL
	)`, projectID, invitationPurpose, tokenHash[:], authTimeParam(s.db.Dialect(), s.now())).Scan(&allowed)
	if err != nil {
		return fmt.Errorf("check project invitation: %w", err)
	}
	if !allowed {
		return s.rejectVerification(ctx, projectID, action)
	}
	passwordHash, err := s.passwords.Hash(ctx, password)
	if err != nil {
		return err
	}
	return s.verifyChallenge(ctx, projectID, tokenHash, invitationPurpose, action, passwordHash)
}

func (s *Service) rejectVerification(ctx context.Context, projectID, action string) error {
	if err := s.recordProjectAttempt(ctx, projectID, nil, action, "failure", "unknown"); err != nil {
		return err
	}
	return ErrInvalidVerification
}

func (s *Service) verifyChallenge(ctx context.Context, projectID string, tokenHash [sha256.Size]byte, purpose, action, passwordHash string) error {
	tx, err := s.db.BeginWriteTx(ctx)
	if err != nil {
		return fmt.Errorf("begin email verification: %w", err)
	}
	defer tx.Rollback()
	if err := LockProjectWritesTx(ctx, tx, projectID); err != nil {
		return err
	}
	var userID string
	expires := dbx.Timestamp{Layout: authTimeLayout}
	var consumed sql.NullString
	err = tx.QueryRowContext(ctx, `SELECT id, expires_at, consumed_at FROM challenges WHERE project_id = ? AND purpose = ? AND token_hash = ?`, projectID, purpose, tokenHash[:]).Scan(&userID, &expires, &consumed)
	if errors.Is(err, sql.ErrNoRows) {
		if auditErr := s.appendProjectAudit(ctx, tx, projectID, nil, action, "user", "unknown", "failure"); auditErr != nil {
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
	expiresAt, parseErr := time.Parse(authTimeLayout, expires.String)
	if consumed.Valid || parseErr != nil || !expiresAt.After(now) {
		if auditErr := s.appendProjectAudit(ctx, tx, projectID, nil, action, "user", userID, "failure"); auditErr != nil {
			return auditErr
		}
		if err := tx.Commit(); err != nil {
			return fmt.Errorf("commit expired email verification audit: %w", err)
		}
		return ErrInvalidVerification
	}
	activate := `UPDATE users SET status = 'active', verified_at = ?1, password_hash = COALESCE(NULLIF(?2, ''), password_hash)
		WHERE project_id = ?3 AND id = ?4 AND status = 'pending' AND verified_at IS NULL
		AND (password_hash IS NULL) = (?2 <> '')`
	args := []any{authTimeParam(tx.Dialect(), now), passwordHash, projectID, userID}
	var writer projectTargetWriter = tx
	if tx.Dialect() == dbx.Postgres {
		activate = `UPDATE users SET status = 'active', verified_at = $1, password_hash = COALESCE(NULLIF($2, ''), password_hash)
			WHERE project_id = $3 AND id = $4 AND status = 'pending' AND verified_at IS NULL
			AND (password_hash IS NULL) = ($2 <> '')`
		writer = tx.Native()
	}
	if err := updateProjectTarget(ctx, writer, "activate verified project user", activate, args...); err != nil {
		if errors.Is(err, ErrProjectTargetNotFound) {
			return ErrInvalidVerification
		}
		return err
	}
	if err := updateProjectTarget(ctx, tx, "consume verification challenge", `UPDATE challenges SET consumed_at = ?
		WHERE project_id = ? AND id = ? AND purpose = ? AND consumed_at IS NULL`, authTimeParam(tx.Dialect(), now), projectID, userID, purpose); err != nil {
		return err
	}
	var actor *identity.Principal
	if purpose == invitationPurpose {
		invitedUser, err := identity.NewPrincipal(userID, identity.PrincipalUser)
		if err != nil {
			return err
		}
		actor = &invitedUser
	}
	if err := s.appendProjectAudit(ctx, tx, projectID, actor, action, "user", userID, "success"); err != nil {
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
	var verifiedAt, storedPasswordHash sql.NullString
	var lookupErr error
	if emailErr == nil && validPostgresID(s.db.Dialect(), projectID) {
		lookupErr = s.db.QueryRowContext(ctx, `SELECT id,password_hash,status,verified_at FROM users WHERE project_id = ? AND email_normalized = ?`, projectID, normalized).Scan(&userID, &storedPasswordHash, &status, &verifiedAt)
	}
	known := emailErr == nil && lookupErr == nil && storedPasswordHash.Valid
	if lookupErr != nil && !errors.Is(lookupErr, sql.ErrNoRows) {
		return Credentials{}, fmt.Errorf("read project user credentials: %w", lookupErr)
	}
	if known {
		passwordHash = storedPasswordHash.String
	} else {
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
	passwordVerifiedAt := s.now().UTC()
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
	if err := s.createSession(ctx, credentials, updatedPasswordHash, passwordVerifiedAt); err != nil {
		return Credentials{}, err
	}
	return credentials, nil
}

func (s *Service) recordProjectAttempt(ctx context.Context, projectID string, actor *identity.Principal, action, outcome, targetID string) error {
	tx, err := s.db.BeginWriteTx(ctx)
	if err != nil {
		return fmt.Errorf("begin project authentication audit: %w", err)
	}
	defer tx.Rollback()
	// An anonymous attempt at a nonexistent project cannot use a project
	// audit row. Record it without caller-supplied identifiers.
	if err := LockProjectWritesTx(ctx, tx, projectID); err != nil {
		return err
	}
	var exists bool
	if validPostgresID(tx.Dialect(), projectID) {
		if err := tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM projects WHERE id = ?)", projectID).Scan(&exists); err != nil {
			return fmt.Errorf("resolve authentication audit project: %w", err)
		}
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

func (s *Service) appendProjectAudit(ctx context.Context, tx *dbx.Tx, projectID string, actor *identity.Principal, action, targetType, targetID, outcome string) error {
	requestID, err := audit.RequestID(ctx)
	if err != nil {
		return err
	}
	_, err = s.audit.AppendProjectAttemptTx(ctx, tx, projectID, actor, audit.Metadata{Action: action, TargetType: targetType, TargetID: targetID, Outcome: outcome, RequestID: requestID})
	if err != nil {
		return fmt.Errorf("audit project authentication event: %w", err)
	}
	return nil
}

func stringsContainsUnique(message string) bool {
	return strings.Contains(message, "UNIQUE constraint failed")
}
