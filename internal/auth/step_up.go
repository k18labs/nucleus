package auth

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"github.com/k18labs/nucleus/internal/audit"
	"github.com/k18labs/nucleus/internal/identity"
	"github.com/k18labs/nucleus/internal/persistence/dbx"
)

// Match both the live access credential and the authenticated account. A
// project-local user may share an ID with another project's user.
const livePasswordSession = ` FROM sessions s
 LEFT JOIN operators o ON s.principal_type='operator' AND s.project_id IS NULL AND o.id=s.principal_id AND o.status='active'
 LEFT JOIN users u ON s.principal_type='user' AND u.project_id=s.project_id AND u.id=s.principal_id AND u.status='active' AND u.verified_at IS NOT NULL
 WHERE s.id=? AND s.access_hash=? AND s.principal_type=? AND s.principal_id=? AND s.project_id `

const livePasswordSessionTail = ` AND s.revoked_at IS NULL AND s.access_expires_at>? AND coalesce(o.password_hash,u.password_hash) IS NOT NULL`

func (s *Service) livePasswordRow(ctx context.Context, db platformSessionReader, p AuthenticatedPrincipal, column string) *dbx.Row {
	return db.QueryRowContext(ctx, "SELECT "+column+livePasswordSession+nullableProjectMatch(db.Dialect(), true)+livePasswordSessionTail, p.sessionID, p.accessHash[:], p.principal.Type(), p.principal.ID(), p.projectID, authTimeParam(db.Dialect(), s.now()))
}

func (s *Service) RequireRecentPassword(ctx context.Context, p AuthenticatedPrincipal) error {
	return s.requireRecentPassword(ctx, s.db, p)
}

// RequireRecentPasswordTx checks the same live access credential under the mutation transaction.
func (s *Service) RequireRecentPasswordTx(ctx context.Context, tx *dbx.Tx, p AuthenticatedPrincipal) error {
	return s.requireRecentPassword(ctx, tx, p)
}
func (s *Service) requireRecentPassword(ctx context.Context, reader platformSessionReader, p AuthenticatedPrincipal) error {
	proof := dbx.Timestamp{Layout: authTimeLayout}
	err := s.livePasswordRow(ctx, reader, p, "s.password_verified_at").Scan(&proof)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrInvalidCredentials
	}
	if err != nil {
		return err
	}
	if !passwordProofCurrent(proof.String, s.now().UTC()) {
		return ErrRecentPasswordRequired
	}
	if p.principal.Type() == identity.PrincipalOperator {
		mfaProof := dbx.Timestamp{Layout: authTimeLayout}
		if err := s.livePasswordRow(ctx, reader, p, "s.mfa_verified_at").Scan(&mfaProof); errors.Is(err, sql.ErrNoRows) {
			return ErrRecentPasswordRequired
		} else if err != nil {
			return err
		}
		if !passwordProofCurrent(mfaProof.String, s.now().UTC()) {
			return ErrRecentPasswordRequired
		}
	}
	return nil
}

func passwordProofCurrent(stored string, now time.Time) bool {
	verified, err := time.Parse(authTimeLayout, stored)
	return err == nil && !verified.After(now) && now.Sub(verified) <= platformPasswordProofLifetime
}

func (s *Service) StepUp(ctx context.Context, p AuthenticatedPrincipal, password string) error {
	if p.principal.Type() == identity.PrincipalOperator {
		return ErrMFARequired
	}
	const hashColumn = "coalesce(o.password_hash,u.password_hash)"
	var stored string
	err := s.livePasswordRow(ctx, s.db, p, hashColumn).Scan(&stored)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrInvalidCredentials
	}
	if err != nil {
		return err
	}
	valid := false
	if validatePassword(password) == nil {
		valid, err = s.passwords.Verify(ctx, stored, password)
		if err != nil {
			return err
		}
	}
	if !valid {
		if err := s.recordAuthAttempt(ctx, p.projectID, &p.principal, "auth.step_up", "denied", p.sessionID); err != nil {
			return err
		}
		return ErrInvalidCredentials
	}
	verified := authTimeParam(s.db.Dialect(), s.now())
	tx, err := s.db.BeginWriteTx(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := lockPostgresIdentityWrites(ctx, tx); err != nil {
		return err
	}
	// Recheck password version, session, and account state atomically after
	// hashing outside the write transaction. Rotation invalidates this proof.
	result, err := tx.ExecContext(ctx, `UPDATE sessions SET password_verified_at=? WHERE id IN (SELECT s.id`+livePasswordSession+nullableProjectMatch(tx.Dialect(), true)+livePasswordSessionTail+` AND coalesce(o.password_hash,u.password_hash)=?)`, verified, p.sessionID, p.accessHash[:], p.principal.Type(), p.principal.ID(), p.projectID, authTimeParam(tx.Dialect(), s.now()), stored)
	if err != nil {
		return err
	}
	n, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if n != 1 {
		return ErrInvalidCredentials
	}
	if err := s.appendAuthAudit(ctx, tx, p.projectID, &p.principal, "auth.step_up", "success", p.sessionID); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *Service) StepUpOperator(ctx context.Context, p AuthenticatedPrincipal, password, proof string, verifier OperatorFactorVerifier) error {
	if p.principal.Type() != identity.PrincipalOperator || verifier == nil {
		return ErrMFARequired
	}
	const hashColumn = "o.password_hash"
	var stored string
	err := s.livePasswordRow(ctx, s.db, p, hashColumn).Scan(&stored)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrInvalidCredentials
	}
	if err != nil {
		return err
	}
	valid := false
	if validatePassword(password) == nil {
		valid, err = s.passwords.Verify(ctx, stored, password)
		if err != nil {
			return err
		}
	}
	if !valid {
		if err := s.recordAuthAttempt(ctx, "", &p.principal, "auth.step_up", "denied", p.sessionID); err != nil {
			return err
		}
		return ErrInvalidCredentials
	}
	tx, err := s.db.BeginWriteTx(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := lockPostgresIdentityWrites(ctx, tx); err != nil {
		return err
	}
	now := s.now().UTC()
	accepted, err := verifier.VerifyProofTx(ctx, tx, p.principal.ID(), proof, now)
	if err != nil {
		return err
	}
	if !accepted {
		if err := s.appendAuthAudit(ctx, tx, "", &p.principal, "auth.step_up", "denied", p.sessionID); err != nil {
			return err
		}
		if err := tx.Commit(); err != nil {
			return err
		}
		return ErrInvalidCredentials
	}
	requestID, err := audit.RequestID(ctx)
	if err != nil {
		return err
	}
	if _, err := s.audit.AppendPlatformAttemptTx(ctx, tx, &p.principal, audit.Metadata{Action: "operator.mfa_proof", TargetType: "operator", TargetID: p.principal.ID(), Outcome: "success", RequestID: requestID}); err != nil {
		return err
	}
	verified := authTimeParam(tx.Dialect(), now)
	result, err := tx.ExecContext(ctx, `UPDATE sessions SET password_verified_at=?,mfa_verified_at=? WHERE id IN (SELECT s.id`+livePasswordSession+nullableProjectMatch(tx.Dialect(), true)+livePasswordSessionTail+` AND coalesce(o.password_hash,u.password_hash)=?)`, verified, verified, p.sessionID, p.accessHash[:], p.principal.Type(), p.principal.ID(), p.projectID, authTimeParam(tx.Dialect(), now), stored)
	if err != nil {
		return err
	}
	n, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if n != 1 {
		return ErrInvalidCredentials
	}
	if err := s.appendAuthAudit(ctx, tx, "", &p.principal, "auth.step_up", "success", p.sessionID); err != nil {
		return err
	}
	return tx.Commit()
}
