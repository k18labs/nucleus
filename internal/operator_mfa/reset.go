package operator_mfa

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"regexp"
	"time"

	"github.com/k18labs/nucleus/internal/audit"
	"github.com/k18labs/nucleus/internal/persistence/dbx"
)

var operatorIDPattern = regexp.MustCompile(`^[A-Za-z0-9_-]{1,36}$`)

type ResetTarget struct {
	Email  string
	Status string
	Role   string
}

// LookupResetTarget returns only the operator identity needed for an
// interactive local reset confirmation.
func LookupResetTarget(ctx context.Context, db *dbx.DB, operatorID string) (ResetTarget, error) {
	if ctx == nil || db == nil || !operatorIDPattern.MatchString(operatorID) {
		return ResetTarget{}, ErrInvalidRepositoryInput
	}
	var target ResetTarget
	if err := db.QueryRowContext(ctx, `SELECT normalized_email,status,platform_role FROM operators WHERE id=?`, operatorID).Scan(&target.Email, &target.Status, &target.Role); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return ResetTarget{}, sql.ErrNoRows
		}
		return ResetTarget{}, fmt.Errorf("find operator for MFA reset: %w", err)
	}
	return target, nil
}

// ResetOperator removes the operator's MFA factor and recovery state, revokes
// every active session, and records the local recovery action atomically.
func ResetOperator(ctx context.Context, db *dbx.DB, operatorID string, now time.Time) error {
	return ResetOperatorConfirmed(ctx, db, operatorID, "", now)
}

// ResetOperatorConfirmed additionally requires the normalized email shown to
// the local operator to still match inside the reset transaction.
func ResetOperatorConfirmed(ctx context.Context, db *dbx.DB, operatorID, expectedEmail string, now time.Time) error {
	if db == nil || !operatorIDPattern.MatchString(operatorID) || now.IsZero() {
		return ErrInvalidRepositoryInput
	}
	tx, err := db.BeginWriteTx(ctx)
	if err != nil {
		return fmt.Errorf("begin operator MFA reset: %w", err)
	}
	defer tx.Rollback()
	var target ResetTarget
	if err := tx.QueryRowContext(ctx, `SELECT normalized_email,status,platform_role FROM operators WHERE id=?`+lockSuffix(tx), operatorID).Scan(&target.Email, &target.Status, &target.Role); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return sql.ErrNoRows
		}
		return fmt.Errorf("find operator for MFA reset: %w", err)
	}
	if expectedEmail != "" && target.Email != expectedEmail {
		return errors.New("operator MFA reset target changed after confirmation; review the target and retry")
	}
	if target.Role != "operator" {
		return errors.New("operator MFA reset target is not a platform operator")
	}
	repo := NewRepository(db)
	if err := repo.RevokeOperatorSessionsTx(ctx, tx, operatorID, now); err != nil {
		return fmt.Errorf("revoke operator sessions: %w", err)
	}
	if err := repo.DeleteFactorTx(ctx, tx, operatorID); err != nil {
		return fmt.Errorf("delete operator MFA state: %w", err)
	}
	requestID, err := audit.RequestID(ctx)
	if err != nil {
		return err
	}
	if _, err := audit.NewRepository(db).AppendPlatformAttemptTx(ctx, tx, nil, audit.Metadata{
		Action: "operator.mfa_reset", TargetType: "operator", TargetID: operatorID, Outcome: "success", RequestID: requestID,
	}); err != nil {
		return fmt.Errorf("audit operator MFA reset: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit operator MFA reset: %w", err)
	}
	return nil
}
