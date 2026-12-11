package auth

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"database/sql"
	"encoding/base64"
	"errors"
	"fmt"
	"time"

	"github.com/k18labs/nucleus/internal/audit"
	"github.com/k18labs/nucleus/internal/identity"
	"github.com/k18labs/nucleus/internal/persistence/dbx"
)

var ErrMFARequired = errors.New("operator MFA verification is required")
var ErrInvalidOperatorChallenge = errors.New("invalid or expired operator login challenge")

const operatorChallengeLifetime = 5 * time.Minute
const operatorChallengeCleanupBatch = 100

// OperatorLoginResult separates restricted challenge state from ordinary
// credentials. A challenge never contains an access token or refresh token.
type OperatorLoginResult struct {
	Credentials   *Credentials
	Challenge     *OperatorLoginChallenge
	RecoveryCodes []string
}

type OperatorLoginChallenge struct {
	Token      string
	Enrollment bool
	ExpiresAt  time.Time
}

// OperatorFactorVerifier consumes factor proofs inside the auth-owned login
// transaction. It must not begin or commit its own transaction.
type OperatorFactorVerifier interface {
	HasActiveFactorTx(context.Context, *dbx.Tx, string) (bool, error)
	VerifyProofTx(context.Context, *dbx.Tx, string, string, time.Time) (bool, error)
	BeginEnrollmentTx(context.Context, *dbx.Tx, string, time.Time) (string, error)
	ConfirmEnrollmentTx(context.Context, *dbx.Tx, string, string, time.Time) (bool, error)
	GenerateRecoveryCodesTx(context.Context, *dbx.Tx, string, time.Time) ([]string, error)
}

// RegenerateOperatorRecoveryCodes requires a current password and a factor
// proof, then replaces the code set and writes audit metadata atomically.
func (s *Service) RegenerateOperatorRecoveryCodes(ctx context.Context, principal AuthenticatedPrincipal, password, proof string, verifier OperatorFactorVerifier) ([]string, error) {
	return s.regenerateOperatorRecoveryCodes(ctx, principal, password, proof, verifier, nil)
}

// regenerateOperatorRecoveryCodes keeps the transaction boundary explicit;
// beforeTransaction is a deterministic seam for the concurrent-revocation test.
func (s *Service) regenerateOperatorRecoveryCodes(ctx context.Context, principal AuthenticatedPrincipal, password, proof string, verifier OperatorFactorVerifier, beforeTransaction func()) ([]string, error) {
	if s == nil || principal.principal.Type() != identity.PrincipalOperator || verifier == nil || validatePassword(password) != nil {
		return nil, ErrInvalidCredentials
	}
	var stored string
	if err := s.livePasswordRow(ctx, s.db, principal, "o.password_hash").Scan(&stored); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrInvalidCredentials
		}
		return nil, err
	}
	valid, err := s.passwords.Verify(ctx, stored, password)
	if err != nil {
		return nil, err
	}
	if !valid {
		return nil, ErrInvalidCredentials
	}
	if beforeTransaction != nil {
		beforeTransaction()
	}
	tx, err := s.db.BeginWriteTx(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	if err := lockPostgresIdentityWrites(ctx, tx); err != nil {
		return nil, err
	}
	var currentPasswordHash string
	if err := s.livePasswordRow(ctx, tx, principal, "o.password_hash").Scan(&currentPasswordHash); err != nil || currentPasswordHash != stored {
		if errors.Is(err, sql.ErrNoRows) || err == nil {
			return nil, ErrInvalidCredentials
		}
		return nil, err
	}
	now := s.now().UTC()
	accepted, err := verifier.VerifyProofTx(ctx, tx, principal.principal.ID(), proof, now)
	if err != nil {
		return nil, err
	}
	if !accepted {
		if err := s.appendAuthAudit(ctx, tx, "", &principal.principal, "operator.mfa_recovery_regenerate", "denied", principal.sessionID); err != nil {
			return nil, err
		}
		if err := tx.Commit(); err != nil {
			return nil, err
		}
		return nil, ErrInvalidCredentials
	}
	codes, err := verifier.GenerateRecoveryCodesTx(ctx, tx, principal.principal.ID(), now)
	if err != nil {
		return nil, err
	}
	requestID, err := audit.RequestID(ctx)
	if err != nil {
		return nil, err
	}
	if _, err := s.audit.AppendPlatformAttemptTx(ctx, tx, &principal.principal, audit.Metadata{Action: "operator.mfa_recovery_regenerate", TargetType: "operator", TargetID: principal.principal.ID(), Outcome: "success", RequestID: requestID}); err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return codes, nil
}

type operatorChallengeRecord struct {
	operatorID, purpose string
	expires             time.Time
	attempts            int
	consumed            bool
	fingerprint         []byte
}

func loadOperatorChallengeTx(ctx context.Context, tx *dbx.Tx, hash []byte) (operatorChallengeRecord, error) {
	var row operatorChallengeRecord
	var expires, consumed any
	query := `SELECT operator_id,purpose,expires_at,attempts,consumed_at,credential_fingerprint FROM operator_login_challenges WHERE challenge_hash=?`
	if tx.Dialect() == dbx.Postgres {
		query += ` FOR UPDATE`
	}
	err := tx.QueryRowContext(ctx, query, hash).Scan(&row.operatorID, &row.purpose, &expires, &row.attempts, &consumed, &row.fingerprint)
	if err != nil {
		return row, err
	}
	row.expires, err = readLoginTime(expires)
	if err != nil {
		return row, err
	}
	row.consumed = consumed != nil
	return row, nil
}

func (s *Service) validateOperatorChallengeTx(ctx context.Context, tx *dbx.Tx, row operatorChallengeRecord, now time.Time) error {
	if row.operatorID == "" || row.consumed || row.attempts >= 5 || !row.expires.After(now) {
		return ErrInvalidOperatorChallenge
	}
	var status, passwordHash string
	err := tx.QueryRowContext(ctx, `SELECT status,password_hash FROM operators WHERE id=?`, row.operatorID).Scan(&status, &passwordHash)
	if errors.Is(err, sql.ErrNoRows) || err == nil && status != "active" {
		return ErrInvalidOperatorChallenge
	}
	if err != nil {
		return err
	}
	fingerprint := sha256.Sum256([]byte(passwordHash))
	if len(row.fingerprint) != len(fingerprint) || subtle.ConstantTimeCompare(row.fingerprint, fingerprint[:]) != 1 {
		return ErrInvalidOperatorChallenge
	}
	return nil
}

// AuthenticateOperatorWithMFA performs password verification and returns only
// a restricted challenge. Completing the challenge is a separate operation.
func (s *Service) AuthenticateOperatorWithMFA(ctx context.Context, email, password string, mfa OperatorFactorVerifier) (OperatorLoginResult, error) {
	if s == nil || s.db == nil {
		return OperatorLoginResult{}, errors.New("auth service unavailable")
	}
	normalized, emailErr := NormalizeEmail(email)
	var operatorID, passwordHash, status string
	var lookupErr error
	if emailErr == nil {
		lookupErr = s.db.QueryRowContext(ctx, `SELECT id,password_hash,status FROM operators WHERE normalized_email=?`, normalized).Scan(&operatorID, &passwordHash, &status)
	}
	known := emailErr == nil && lookupErr == nil
	if lookupErr != nil && !errors.Is(lookupErr, sql.ErrNoRows) {
		return OperatorLoginResult{}, lookupErr
	}
	if !known {
		passwordHash = s.dummyHash
	}
	candidate, validInput := password, len(password) >= 12 && len(password) <= maxPasswordBytes
	if !validInput {
		candidate = dummyPassword
	}
	valid, err := s.passwords.Verify(ctx, passwordHash, candidate)
	if err != nil {
		return OperatorLoginResult{}, err
	}
	if !known || status != "active" || !validInput || !valid {
		if err := s.recordAuthAttempt(ctx, "", nil, "auth.login", "failure", "unknown"); err != nil {
			return OperatorLoginResult{}, err
		}
		return OperatorLoginResult{}, ErrInvalidCredentials
	}
	if mfa == nil {
		return OperatorLoginResult{}, ErrMFARequired
	}
	needsRehash, err := s.passwords.NeedsRehash(passwordHash)
	if err != nil {
		return OperatorLoginResult{}, err
	}
	updatedPasswordHash := passwordHash
	if needsRehash {
		updatedPasswordHash, err = s.passwords.Hash(ctx, password)
		if err != nil {
			return OperatorLoginResult{}, err
		}
	}
	now := s.now().UTC()
	tx, err := s.db.BeginWriteTx(ctx)
	if err != nil {
		return OperatorLoginResult{}, err
	}
	defer tx.Rollback()
	if err := lockPostgresIdentityWrites(ctx, tx); err != nil {
		return OperatorLoginResult{}, err
	}
	var currentStatus, currentPasswordHash string
	if err := tx.QueryRowContext(ctx, `SELECT status,password_hash FROM operators WHERE id=?`, operatorID).Scan(&currentStatus, &currentPasswordHash); err != nil || currentStatus != "active" || currentPasswordHash != passwordHash {
		return OperatorLoginResult{}, ErrInvalidCredentials
	}
	if updatedPasswordHash != passwordHash {
		result, err := tx.ExecContext(ctx, `UPDATE operators SET password_hash=? WHERE id=? AND status='active' AND password_hash=?`, updatedPasswordHash, operatorID, passwordHash)
		if err != nil {
			return OperatorLoginResult{}, err
		}
		n, err := result.RowsAffected()
		if err != nil || n != 1 {
			return OperatorLoginResult{}, ErrInvalidCredentials
		}
	}
	active, err := mfa.HasActiveFactorTx(ctx, tx, operatorID)
	if err != nil {
		return OperatorLoginResult{}, err
	}
	purpose := "verify"
	if !active {
		purpose = "enroll"
	}
	if err := cleanupOperatorChallengesTx(ctx, tx, now); err != nil {
		return OperatorLoginResult{}, fmt.Errorf("clean expired operator challenges: %w", err)
	}
	var raw [32]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return OperatorLoginResult{}, fmt.Errorf("generate operator challenge: %w", err)
	}
	token := base64.RawURLEncoding.EncodeToString(raw[:])
	hash := sha256.Sum256([]byte(token))
	expires := now.Add(operatorChallengeLifetime)
	fingerprint := sha256.Sum256([]byte(updatedPasswordHash))
	if _, err := tx.ExecContext(ctx, `INSERT INTO operator_login_challenges(challenge_hash,operator_id,purpose,expires_at,attempts,created_at,credential_fingerprint) VALUES(?,?,?,?,0,?,?)`, hash[:], operatorID, purpose, authTimeParam(tx.Dialect(), expires), authTimeParam(tx.Dialect(), now), fingerprint[:]); err != nil {
		return OperatorLoginResult{}, fmt.Errorf("create operator login challenge: %w", err)
	}
	principal, err := identity.NewPrincipal(operatorID, identity.PrincipalOperator)
	if err != nil {
		return OperatorLoginResult{}, err
	}
	requestID, err := audit.RequestID(ctx)
	if err != nil {
		return OperatorLoginResult{}, err
	}
	if _, err := s.audit.AppendPlatformAttemptTx(ctx, tx, &principal, audit.Metadata{Action: "auth.mfa_challenge", TargetType: "operator", TargetID: operatorID, Outcome: "success", RequestID: requestID}); err != nil {
		return OperatorLoginResult{}, err
	}
	if err := tx.Commit(); err != nil {
		return OperatorLoginResult{}, err
	}
	challenge := OperatorLoginChallenge{Token: token, Enrollment: purpose == "enroll", ExpiresAt: expires}
	return OperatorLoginResult{Challenge: &challenge}, nil
}

// cleanupOperatorChallengesTx bounds MFA challenge retention during normal
// password-authenticated login traffic. Rows are expired or consumed before
// deletion; live challenges and their attempt budgets are never modified.
func cleanupOperatorChallengesTx(ctx context.Context, tx *dbx.Tx, now time.Time) error {
	if ctx == nil || tx == nil || now.IsZero() {
		return ErrInvalidOperatorChallenge
	}
	cutoff := authTimeParam(tx.Dialect(), now)
	_, err := tx.ExecContext(ctx, `DELETE FROM operator_login_challenges WHERE challenge_hash IN (
		SELECT challenge_hash FROM operator_login_challenges
		WHERE expires_at<=? OR consumed_at IS NOT NULL
		ORDER BY expires_at,created_at,challenge_hash LIMIT ?
	)`, cutoff, operatorChallengeCleanupBatch)
	return err
}

// CompleteOperatorLogin consumes a one-time password challenge and factor proof
// before issuing ordinary credentials. The proof, challenge, session and audit
// event commit together.
func (s *Service) CompleteOperatorLogin(ctx context.Context, verifier OperatorFactorVerifier, token, proof string) (Credentials, error) {
	if s == nil || s.db == nil || verifier == nil {
		return Credentials{}, ErrInvalidOperatorChallenge
	}
	hash, err := credentialHash(token)
	if err != nil {
		return Credentials{}, ErrInvalidOperatorChallenge
	}
	tx, err := s.db.BeginWriteTx(ctx)
	if err != nil {
		return Credentials{}, err
	}
	defer tx.Rollback()
	if err := lockPostgresIdentityWrites(ctx, tx); err != nil {
		return Credentials{}, err
	}
	var operatorID, purpose string
	var expires any
	var credentialFingerprint []byte
	var attempts int
	var consumed sql.NullString
	query := `SELECT operator_id,purpose,expires_at,attempts,consumed_at,credential_fingerprint FROM operator_login_challenges WHERE challenge_hash=?`
	if tx.Dialect() == dbx.Postgres {
		query += ` FOR UPDATE`
	}
	err = tx.QueryRowContext(ctx, query, hash[:]).Scan(&operatorID, &purpose, &expires, &attempts, &consumed, &credentialFingerprint)
	if errors.Is(err, sql.ErrNoRows) {
		return Credentials{}, s.denyOperatorMFAChallenge(ctx, tx, "unknown", "operator.mfa_proof")
	}
	if err != nil {
		return Credentials{}, err
	}
	expiresAt, err := readLoginTime(expires)
	if err != nil || purpose != "verify" || consumed.Valid || attempts >= 5 || !expiresAt.After(s.now().UTC()) {
		return Credentials{}, s.denyOperatorMFAChallenge(ctx, tx, operatorID, "operator.mfa_proof")
	}
	var status, passwordHash string
	err = tx.QueryRowContext(ctx, `SELECT status,password_hash FROM operators WHERE id=?`, operatorID).Scan(&status, &passwordHash)
	if errors.Is(err, sql.ErrNoRows) || err == nil && status != "active" {
		return Credentials{}, s.denyOperatorMFAChallenge(ctx, tx, operatorID, "operator.mfa_proof")
	}
	if err != nil {
		return Credentials{}, err
	}
	currentFingerprint := sha256.Sum256([]byte(passwordHash))
	if len(credentialFingerprint) != len(currentFingerprint) || subtle.ConstantTimeCompare(credentialFingerprint, currentFingerprint[:]) != 1 {
		return Credentials{}, s.denyOperatorMFAChallenge(ctx, tx, operatorID, "operator.mfa_proof")
	}
	verified, err := verifier.VerifyProofTx(ctx, tx, operatorID, proof, s.now().UTC())
	if err != nil {
		return Credentials{}, err
	}
	if !verified {
		_, updateErr := tx.ExecContext(ctx, `UPDATE operator_login_challenges SET attempts=attempts+1 WHERE challenge_hash=? AND consumed_at IS NULL AND attempts<5`, hash[:])
		if updateErr != nil {
			return Credentials{}, updateErr
		}
		if err := s.appendOperatorMFAAttempt(ctx, tx, operatorID, "operator.mfa_proof", "denied"); err != nil {
			return Credentials{}, err
		}
		if err := tx.Commit(); err != nil {
			return Credentials{}, err
		}
		return Credentials{}, ErrInvalidOperatorChallenge
	}
	requestID, err := audit.RequestID(ctx)
	if err != nil {
		return Credentials{}, err
	}
	if _, err := s.audit.AppendPlatformAttemptTx(ctx, tx, nil, audit.Metadata{Action: "operator.mfa_proof", TargetType: "operator", TargetID: operatorID, Outcome: "success", RequestID: requestID}); err != nil {
		return Credentials{}, err
	}
	result, err := tx.ExecContext(ctx, `UPDATE operator_login_challenges SET consumed_at=? WHERE challenge_hash=? AND purpose='verify' AND consumed_at IS NULL AND expires_at>? AND attempts<5`, authTimeParam(tx.Dialect(), s.now()), hash[:], authTimeParam(tx.Dialect(), s.now()))
	if err != nil {
		return Credentials{}, err
	}
	n, err := result.RowsAffected()
	if err != nil || n != 1 {
		return Credentials{}, ErrInvalidOperatorChallenge
	}
	principal, err := identity.NewPrincipal(operatorID, identity.PrincipalOperator)
	if err != nil {
		return Credentials{}, err
	}
	credentials, err := s.newCredentials(principal, "")
	if err != nil {
		return Credentials{}, err
	}
	if err := s.createSessionTx(ctx, tx, credentials, "", s.now().UTC(), s.now().UTC()); err != nil {
		return Credentials{}, err
	}
	if err := tx.Commit(); err != nil {
		return Credentials{}, err
	}
	return credentials, nil
}

func (s *Service) BeginOperatorEnrollment(ctx context.Context, verifier OperatorFactorVerifier, token string) (string, error) {
	if s == nil || s.db == nil || verifier == nil {
		return "", ErrInvalidOperatorChallenge
	}
	hash, err := credentialHash(token)
	if err != nil {
		return "", ErrInvalidOperatorChallenge
	}
	tx, err := s.db.BeginWriteTx(ctx)
	if err != nil {
		return "", err
	}
	defer tx.Rollback()
	if err := lockPostgresIdentityWrites(ctx, tx); err != nil {
		return "", err
	}
	row, err := loadOperatorChallengeTx(ctx, tx, hash[:])
	if errors.Is(err, sql.ErrNoRows) {
		return "", s.denyOperatorMFAChallenge(ctx, tx, "unknown", "operator.mfa_enrollment_begin")
	}
	if err != nil {
		return "", err
	}
	if row.purpose != "enroll" {
		return "", s.denyOperatorMFAChallenge(ctx, tx, row.operatorID, "operator.mfa_enrollment_begin")
	}
	if err := s.validateOperatorChallengeTx(ctx, tx, row, s.now().UTC()); err != nil {
		if errors.Is(err, ErrInvalidOperatorChallenge) {
			return "", s.denyOperatorMFAChallenge(ctx, tx, row.operatorID, "operator.mfa_enrollment_begin")
		}
		return "", err
	}
	uri, err := verifier.BeginEnrollmentTx(ctx, tx, row.operatorID, s.now().UTC())
	if err != nil {
		return "", err
	}
	requestID, err := audit.RequestID(ctx)
	if err != nil {
		return "", err
	}
	if _, err := s.audit.AppendPlatformAttemptTx(ctx, tx, nil, audit.Metadata{Action: "operator.mfa_enrollment_begin", TargetType: "operator", TargetID: row.operatorID, Outcome: "success", RequestID: requestID}); err != nil {
		return "", err
	}
	if err := tx.Commit(); err != nil {
		return "", err
	}
	return uri, nil
}

func (s *Service) CompleteOperatorEnrollment(ctx context.Context, verifier OperatorFactorVerifier, token, code string) (OperatorLoginResult, error) {
	if s == nil || s.db == nil || verifier == nil {
		return OperatorLoginResult{}, ErrInvalidOperatorChallenge
	}
	hash, err := credentialHash(token)
	if err != nil {
		return OperatorLoginResult{}, ErrInvalidOperatorChallenge
	}
	tx, err := s.db.BeginWriteTx(ctx)
	if err != nil {
		return OperatorLoginResult{}, err
	}
	defer tx.Rollback()
	if err := lockPostgresIdentityWrites(ctx, tx); err != nil {
		return OperatorLoginResult{}, err
	}
	row, err := loadOperatorChallengeTx(ctx, tx, hash[:])
	if errors.Is(err, sql.ErrNoRows) {
		return OperatorLoginResult{}, s.denyOperatorMFAChallenge(ctx, tx, "unknown", "operator.mfa_enrollment_complete")
	}
	if err != nil {
		return OperatorLoginResult{}, err
	}
	if row.purpose != "enroll" {
		return OperatorLoginResult{}, s.denyOperatorMFAChallenge(ctx, tx, row.operatorID, "operator.mfa_enrollment_complete")
	}
	now := s.now().UTC()
	if err := s.validateOperatorChallengeTx(ctx, tx, row, now); err != nil {
		if errors.Is(err, ErrInvalidOperatorChallenge) {
			return OperatorLoginResult{}, s.denyOperatorMFAChallenge(ctx, tx, row.operatorID, "operator.mfa_enrollment_complete")
		}
		return OperatorLoginResult{}, err
	}
	confirmed, err := verifier.ConfirmEnrollmentTx(ctx, tx, row.operatorID, code, now)
	if err != nil {
		return OperatorLoginResult{}, err
	}
	if !confirmed {
		if _, err := tx.ExecContext(ctx, `UPDATE operator_login_challenges SET attempts=attempts+1 WHERE challenge_hash=? AND attempts<5 AND consumed_at IS NULL`, hash[:]); err != nil {
			return OperatorLoginResult{}, err
		}
		if err := s.appendOperatorMFAAttempt(ctx, tx, row.operatorID, "operator.mfa_enrollment_complete", "denied"); err != nil {
			return OperatorLoginResult{}, err
		}
		if err := tx.Commit(); err != nil {
			return OperatorLoginResult{}, err
		}
		return OperatorLoginResult{}, ErrInvalidOperatorChallenge
	}
	result, err := tx.ExecContext(ctx, `UPDATE operator_login_challenges SET consumed_at=? WHERE challenge_hash=? AND purpose='enroll' AND consumed_at IS NULL AND expires_at>? AND attempts<5`, authTimeParam(tx.Dialect(), now), hash[:], authTimeParam(tx.Dialect(), now))
	if err != nil {
		return OperatorLoginResult{}, err
	}
	n, err := result.RowsAffected()
	if err != nil || n != 1 {
		return OperatorLoginResult{}, ErrInvalidOperatorChallenge
	}
	principal, err := identity.NewPrincipal(row.operatorID, identity.PrincipalOperator)
	if err != nil {
		return OperatorLoginResult{}, err
	}
	recoveryCodes, err := verifier.GenerateRecoveryCodesTx(ctx, tx, row.operatorID, now)
	if err != nil {
		return OperatorLoginResult{}, err
	}
	credentials, err := s.newCredentials(principal, "")
	if err != nil {
		return OperatorLoginResult{}, err
	}
	if err := s.createSessionTx(ctx, tx, credentials, "", now, now); err != nil {
		return OperatorLoginResult{}, err
	}
	requestID, err := audit.RequestID(ctx)
	if err != nil {
		return OperatorLoginResult{}, err
	}
	if _, err := s.audit.AppendPlatformAttemptTx(ctx, tx, &principal, audit.Metadata{Action: "operator.mfa_enrollment_complete", TargetType: "operator", TargetID: row.operatorID, Outcome: "success", RequestID: requestID}); err != nil {
		return OperatorLoginResult{}, err
	}
	if err := tx.Commit(); err != nil {
		return OperatorLoginResult{}, err
	}
	return OperatorLoginResult{Credentials: &credentials, RecoveryCodes: recoveryCodes}, nil
}

func (s *Service) appendOperatorMFAAttempt(ctx context.Context, tx *dbx.Tx, operatorID, action, outcome string) error {
	requestID, err := audit.RequestID(ctx)
	if err != nil {
		return err
	}
	_, err = s.audit.AppendPlatformAttemptTx(ctx, tx, nil, audit.Metadata{
		Action: action, TargetType: "operator", TargetID: operatorID, Outcome: outcome, RequestID: requestID,
	})
	return err
}

func (s *Service) denyOperatorMFAChallenge(ctx context.Context, tx *dbx.Tx, operatorID, action string) error {
	if operatorID == "" {
		operatorID = "unknown"
	}
	if err := s.appendOperatorMFAAttempt(ctx, tx, operatorID, action, "denied"); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	return ErrInvalidOperatorChallenge
}

func readLoginTime(value any) (time.Time, error) {
	switch v := value.(type) {
	case time.Time:
		return v, nil
	case string:
		return time.Parse(authTimeLayout, v)
	case []byte:
		return time.Parse(authTimeLayout, string(v))
	default:
		return time.Time{}, errors.New("invalid challenge timestamp")
	}
}
