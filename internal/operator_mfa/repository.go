package operator_mfa

import (
	"context"
	"crypto/subtle"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/k18labs/nucleus/internal/persistence/dbx"
	"github.com/k18labs/nucleus/internal/secrets"
)

const MaxChallengeAttempts = 5
const sqliteTimeLayout = "2006-01-02T15:04:05.000000000Z"

var ErrInvalidRepositoryInput = errors.New("invalid operator MFA repository input")

type Repository struct{}

func NewRepository(_ *dbx.DB) *Repository { return &Repository{} }

type FactorState string

const (
	FactorPending FactorState = "pending"
	FactorActive  FactorState = "active"
)

type Factor struct {
	OperatorID          string
	State               FactorState
	FactorVersion       int64
	Envelope            secrets.Ciphertext
	CreatedAt           time.Time
	ConfirmedAt         *time.Time
	LastAcceptedCounter int64
}

type Challenge struct {
	Hash       []byte
	OperatorID string
	Purpose    string
	ExpiresAt  time.Time
	Attempts   int
	ConsumedAt *time.Time
	CreatedAt  time.Time
}

func (r *Repository) CreateFactorTx(ctx context.Context, tx *dbx.Tx, factor Factor) error {
	if tx == nil || factor.OperatorID == "" || factor.FactorVersion < 1 || (factor.State != FactorPending && factor.State != FactorActive) || factor.Envelope.FormatVersion != secrets.FormatVersion || factor.CreatedAt.IsZero() || (factor.State == FactorActive) != (factor.ConfirmedAt != nil) {
		return ErrInvalidRepositoryInput
	}
	_, err := tx.ExecContext(ctx, `INSERT INTO operator_mfa_factors
		(operator_id,state,factor_version,format_version,nonce,encrypted_seed,wrapped_key_id,wrapped_nonce,wrapped_key,created_at,confirmed_at,last_accepted_counter)
		VALUES(?,?,?,?,?,?,?,?,?,?,?,?)`, factor.OperatorID, string(factor.State), factor.FactorVersion, factor.Envelope.FormatVersion,
		factor.Envelope.Nonce, factor.Envelope.Data, factor.Envelope.WrappedKey.KeyID, factor.Envelope.WrappedKey.Nonce, factor.Envelope.WrappedKey.Ciphertext,
		storedTime(tx, factor.CreatedAt), storedOptionalTime(tx, factor.ConfirmedAt), int64(-1))
	return err
}

func (r *Repository) GetFactorTx(ctx context.Context, tx *dbx.Tx, operatorID string) (Factor, error) {
	if tx == nil || operatorID == "" {
		return Factor{}, ErrInvalidRepositoryInput
	}
	var f Factor
	var state string
	var confirmed, created any
	err := tx.QueryRowContext(ctx, `SELECT operator_id,state,factor_version,format_version,nonce,encrypted_seed,wrapped_key_id,wrapped_nonce,wrapped_key,created_at,confirmed_at,last_accepted_counter FROM operator_mfa_factors WHERE operator_id=?`+lockSuffix(tx), operatorID).
		Scan(&f.OperatorID, &state, &f.FactorVersion, &f.Envelope.FormatVersion, &f.Envelope.Nonce, &f.Envelope.Data, &f.Envelope.WrappedKey.KeyID, &f.Envelope.WrappedKey.Nonce, &f.Envelope.WrappedKey.Ciphertext, &created, &confirmed, &f.LastAcceptedCounter)
	if errors.Is(err, sql.ErrNoRows) {
		return Factor{}, sql.ErrNoRows
	}
	if err != nil {
		return Factor{}, fmt.Errorf("read operator MFA factor: %w", err)
	}
	f.State = FactorState(state)
	f.CreatedAt, err = readTime(created)
	if err != nil {
		return Factor{}, err
	}
	if confirmed != nil {
		parsed, err := readTime(confirmed)
		if err != nil {
			return Factor{}, err
		}
		f.ConfirmedAt = &parsed
	}
	return f, nil
}

func (r *Repository) ReplaceFactorTx(ctx context.Context, tx *dbx.Tx, factor Factor) error {
	if tx == nil || factor.OperatorID == "" || factor.State != FactorPending || factor.FactorVersion < 1 || factor.Envelope.FormatVersion != secrets.FormatVersion || factor.CreatedAt.IsZero() || factor.ConfirmedAt != nil {
		return ErrInvalidRepositoryInput
	}
	result, err := tx.ExecContext(ctx, `UPDATE operator_mfa_factors SET state='pending',factor_version=?,format_version=?,nonce=?,encrypted_seed=?,wrapped_key_id=?,wrapped_nonce=?,wrapped_key=?,created_at=?,confirmed_at=NULL,last_accepted_counter=-1 WHERE operator_id=? AND state='pending' AND factor_version<?`,
		factor.FactorVersion, factor.Envelope.FormatVersion, factor.Envelope.Nonce, factor.Envelope.Data, factor.Envelope.WrappedKey.KeyID, factor.Envelope.WrappedKey.Nonce, factor.Envelope.WrappedKey.Ciphertext, storedTime(tx, factor.CreatedAt), factor.OperatorID, factor.FactorVersion)
	if err != nil {
		return err
	}
	if n, err := result.RowsAffected(); err != nil {
		return err
	} else if n != 1 {
		return sql.ErrNoRows
	}
	return nil
}

func (r *Repository) ActivateFactorTx(ctx context.Context, tx *dbx.Tx, operatorID string, confirmedAt time.Time) (bool, error) {
	if tx == nil || operatorID == "" || confirmedAt.IsZero() {
		return false, ErrInvalidRepositoryInput
	}
	result, err := tx.ExecContext(ctx, `UPDATE operator_mfa_factors SET state='active',confirmed_at=? WHERE operator_id=? AND state='pending'`, storedTime(tx, confirmedAt), operatorID)
	if err != nil {
		return false, err
	}
	n, err := result.RowsAffected()
	return n == 1, err
}

func (r *Repository) AdvanceCounterTx(ctx context.Context, tx *dbx.Tx, operatorID string, counter int64) (bool, error) {
	if tx == nil || operatorID == "" || counter < 0 {
		return false, ErrInvalidRepositoryInput
	}
	result, err := tx.ExecContext(ctx, `UPDATE operator_mfa_factors SET last_accepted_counter=? WHERE operator_id=? AND state='active' AND last_accepted_counter < ?`, counter, operatorID, counter)
	if err != nil {
		return false, err
	}
	n, err := result.RowsAffected()
	return n == 1, err
}

func (r *Repository) CreateChallengeTx(ctx context.Context, tx *dbx.Tx, c Challenge) error {
	if tx == nil || len(c.Hash) != 32 || c.OperatorID == "" || (c.Purpose != "verify" && c.Purpose != "enroll") || c.ExpiresAt.IsZero() || c.CreatedAt.IsZero() {
		return ErrInvalidRepositoryInput
	}
	_, err := tx.ExecContext(ctx, `INSERT INTO operator_login_challenges(challenge_hash,operator_id,purpose,expires_at,attempts,created_at) VALUES(?,?,?,?,0,?)`, c.Hash, c.OperatorID, c.Purpose, storedTime(tx, c.ExpiresAt), storedTime(tx, c.CreatedAt))
	return err
}

func (r *Repository) GetChallengeTx(ctx context.Context, tx *dbx.Tx, hash []byte) (Challenge, error) {
	if tx == nil || len(hash) != 32 {
		return Challenge{}, ErrInvalidRepositoryInput
	}
	var c Challenge
	var consumed, expires, created any
	err := tx.QueryRowContext(ctx, `SELECT challenge_hash,operator_id,purpose,expires_at,attempts,consumed_at,created_at FROM operator_login_challenges WHERE challenge_hash=?`+lockSuffix(tx), hash).
		Scan(&c.Hash, &c.OperatorID, &c.Purpose, &expires, &c.Attempts, &consumed, &created)
	if err != nil {
		return Challenge{}, err
	}
	c.ExpiresAt, err = readTime(expires)
	if err != nil {
		return Challenge{}, err
	}
	c.CreatedAt, err = readTime(created)
	if err != nil {
		return Challenge{}, err
	}
	if consumed != nil {
		parsed, err := readTime(consumed)
		if err != nil {
			return Challenge{}, err
		}
		c.ConsumedAt = &parsed
	}
	return c, nil
}

func readTime(value any) (time.Time, error) {
	switch v := value.(type) {
	case time.Time:
		return v, nil
	case string:
		return parseRepositoryTime(v)
	case []byte:
		return parseRepositoryTime(strings.TrimSpace(string(v)))
	default:
		return time.Time{}, fmt.Errorf("unexpected timestamp value %T", value)
	}
}

func parseRepositoryTime(v string) (time.Time, error) {
	for _, layout := range []string{time.RFC3339Nano, "2006-01-02 15:04:05.999999999 -0700 MST"} {
		if parsed, err := time.Parse(layout, v); err == nil {
			return parsed, nil
		}
	}
	return time.Time{}, fmt.Errorf("invalid operator MFA timestamp")
}

func storedTime(tx *dbx.Tx, t time.Time) any {
	if tx != nil && tx.Dialect() == dbx.SQLite {
		return t.UTC().Format(sqliteTimeLayout)
	}
	return t
}

func storedOptionalTime(tx *dbx.Tx, t *time.Time) any {
	if t == nil {
		return nil
	}
	return storedTime(tx, *t)
}

func lockSuffix(tx *dbx.Tx) string {
	if tx.Dialect() == dbx.Postgres {
		return " FOR UPDATE"
	}
	return ""
}

func (r *Repository) RecordChallengeAttemptTx(ctx context.Context, tx *dbx.Tx, hash []byte, now time.Time) (int, error) {
	if tx == nil || len(hash) != 32 || now.IsZero() {
		return 0, ErrInvalidRepositoryInput
	}
	result, err := tx.ExecContext(ctx, `UPDATE operator_login_challenges SET attempts=attempts+1 WHERE challenge_hash=? AND consumed_at IS NULL AND expires_at>? AND attempts<?`, hash, storedTime(tx, now), MaxChallengeAttempts)
	if err != nil {
		return 0, err
	}
	n, err := result.RowsAffected()
	if err != nil || n == 0 {
		return 0, err
	}
	var attempts int
	err = tx.QueryRowContext(ctx, `SELECT attempts FROM operator_login_challenges WHERE challenge_hash=?`, hash).Scan(&attempts)
	return attempts, err
}

func (r *Repository) ConsumeChallengeTx(ctx context.Context, tx *dbx.Tx, hash []byte, purpose string, now time.Time) (bool, error) {
	if tx == nil || len(hash) != 32 || (purpose != "verify" && purpose != "enroll") || now.IsZero() {
		return false, ErrInvalidRepositoryInput
	}
	result, err := tx.ExecContext(ctx, `UPDATE operator_login_challenges SET consumed_at=? WHERE challenge_hash=? AND purpose=? AND consumed_at IS NULL AND expires_at>? AND attempts<?`, storedTime(tx, now), hash, purpose, storedTime(tx, now), MaxChallengeAttempts)
	if err != nil {
		return false, err
	}
	n, err := result.RowsAffected()
	return n == 1, err
}

func (r *Repository) ReplaceRecoveryCodeDigestsTx(ctx context.Context, tx *dbx.Tx, operatorID string, digests [][]byte, now time.Time) error {
	if tx == nil || operatorID == "" || len(digests) > 10 || now.IsZero() {
		return ErrInvalidRepositoryInput
	}
	for _, d := range digests {
		if len(d) != 32 {
			return ErrInvalidRepositoryInput
		}
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM operator_mfa_recovery_codes WHERE operator_id=?`, operatorID); err != nil {
		return err
	}
	for _, d := range digests {
		if _, err := tx.ExecContext(ctx, `INSERT INTO operator_mfa_recovery_codes(operator_id,code_digest,created_at) VALUES(?,?,?)`, operatorID, d, storedTime(tx, now)); err != nil {
			return err
		}
	}
	return nil
}

func (r *Repository) ConsumeRecoveryCodeTx(ctx context.Context, tx *dbx.Tx, operatorID string, digest []byte, now time.Time) (bool, error) {
	if tx == nil || operatorID == "" || len(digest) != 32 || now.IsZero() {
		return false, ErrInvalidRepositoryInput
	}
	rows, err := tx.QueryContext(ctx, `SELECT id,code_digest FROM operator_mfa_recovery_codes WHERE operator_id=? AND consumed_at IS NULL ORDER BY id LIMIT 11`+lockSuffix(tx), operatorID)
	if err != nil {
		return false, err
	}
	var matchID int64
	var matches int
	count := 0
	for rows.Next() {
		var id int64
		var candidate []byte
		if err := rows.Scan(&id, &candidate); err != nil {
			_ = rows.Close()
			return false, err
		}
		count++
		equal := subtle.ConstantTimeCompare(candidate, digest)
		matches |= equal
		if equal == 1 {
			matchID = id
		}
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return false, err
	}
	if err := rows.Close(); err != nil {
		return false, err
	}
	if count > 10 {
		return false, fmt.Errorf("operator MFA recovery code count exceeds bound")
	}
	if matches != 1 {
		return false, nil
	}
	result, err := tx.ExecContext(ctx, `UPDATE operator_mfa_recovery_codes SET consumed_at=? WHERE id=? AND operator_id=? AND consumed_at IS NULL`, storedTime(tx, now), matchID, operatorID)
	if err != nil {
		return false, err
	}
	n, err := result.RowsAffected()
	return n == 1, err
}

func (r *Repository) DeleteFactorTx(ctx context.Context, tx *dbx.Tx, operatorID string) error {
	if tx == nil || operatorID == "" {
		return ErrInvalidRepositoryInput
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM operator_mfa_recovery_codes WHERE operator_id=?`, operatorID); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM operator_login_challenges WHERE operator_id=?`, operatorID); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx, `DELETE FROM operator_mfa_factors WHERE operator_id=?`, operatorID)
	return err
}

func (r *Repository) RevokeOperatorSessionsTx(ctx context.Context, tx *dbx.Tx, operatorID string, now time.Time) error {
	if tx == nil || operatorID == "" || now.IsZero() {
		return ErrInvalidRepositoryInput
	}
	_, err := tx.ExecContext(ctx, `UPDATE sessions SET revoked_at=?,mfa_verified_at=NULL,password_verified_at=NULL WHERE principal_type='operator' AND principal_id=? AND revoked_at IS NULL`, storedTime(tx, now), operatorID)
	return err
}
