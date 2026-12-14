// Package bootstrap manages the local, expiring operator enrollment token.
package bootstrap

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"time"

	"github.com/k18labs/nucleus/internal/persistence/dbx"
)

const (
	tokenBytes         = 32
	encodedTokenLength = 43
	timestampLayout    = "2006-01-02T15:04:05.000000000Z"
)

var ErrInsecureTokenFile = errors.New("bootstrap token file permissions are unsafe")

// Ensure preserves a verifiable active enrollment token or creates a new one.
// The token file contains the raw URL-safe token. The database stores only its SHA-256 digest.
// A zero expiry and nil error mean enrollment has closed.
func Ensure(ctx context.Context, db *dbx.DB, tokenFile string, lifetime time.Duration) (time.Time, error) {
	if db == nil {
		return time.Time{}, fmt.Errorf("ensure bootstrap token: database is nil")
	}
	if tokenFile == "" {
		return time.Time{}, fmt.Errorf("ensure bootstrap token: file path is blank")
	}
	if lifetime <= 0 {
		return time.Time{}, fmt.Errorf("ensure bootstrap token: lifetime must be positive")
	}
	for {
		expires, retry, err := ensureAttempt(ctx, db, tokenFile, lifetime)
		if !retry {
			return expires, err
		}
	}
}

func ensureAttempt(ctx context.Context, db *dbx.DB, tokenFile string, lifetime time.Duration) (time.Time, bool, error) {
	tx, err := db.BeginWriteTx(ctx)
	if err != nil {
		return time.Time{}, false, fmt.Errorf("begin bootstrap issuance: %w", err)
	}
	defer tx.Rollback()
	if err := lockEnrollmentWrites(ctx, tx); err != nil {
		return time.Time{}, false, err
	}
	var closed bool
	if err := tx.QueryRowContext(ctx, `SELECT closed OR EXISTS (SELECT 1 FROM operators) FROM bootstrap_enrollment WHERE id = 1`).Scan(&closed); err != nil {
		return time.Time{}, false, fmt.Errorf("read bootstrap enrollment state: %w", err)
	}
	if closed {
		return time.Time{}, false, nil
	}

	now := time.Now().UTC()
	storedHash, expires, found, err := activeToken(ctx, tx, now)
	if err != nil {
		return time.Time{}, false, err
	}
	if found {
		raw, err := ReadTokenFile(tokenFile)
		if errors.Is(err, ErrInsecureTokenFile) {
			if err := retireExposedTokens(ctx, tx); err != nil {
				return time.Time{}, false, err
			}
			return time.Time{}, true, nil
		}
		if err != nil {
			return time.Time{}, false, fmt.Errorf("verify active bootstrap token file: %w", err)
		}
		fileHash := sha256.Sum256([]byte(raw))
		if len(storedHash) != sha256.Size || subtle.ConstantTimeCompare(storedHash, fileHash[:]) != 1 {
			return time.Time{}, false, fmt.Errorf("verify active bootstrap token file: token does not match stored hash")
		}
		return expires, false, nil
	}

	random := make([]byte, tokenBytes)
	if _, err := rand.Read(random); err != nil {
		return time.Time{}, false, fmt.Errorf("generate bootstrap token: %w", err)
	}
	raw := base64.RawURLEncoding.EncodeToString(random)
	hash := sha256.Sum256([]byte(raw))
	expires = now.Add(lifetime)
	if tx.Dialect() == dbx.Postgres {
		expires = expires.Truncate(time.Microsecond)
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO bootstrap_tokens(token_hash, created_at, expires_at, consumed_at) VALUES (?, ?, ?, NULL)`, hash[:], storedTimestamp(tx, now), storedTimestamp(tx, expires)); err != nil {
		return time.Time{}, false, fmt.Errorf("store bootstrap token: %w", err)
	}
	if err := writeTokenFile(tokenFile, []byte(raw)); err != nil {
		return time.Time{}, false, err
	}
	if err := tx.Commit(); err != nil {
		return time.Time{}, false, fmt.Errorf("commit bootstrap issuance: %w", err)
	}
	return expires, false, nil
}

// ReadEnrollmentToken reads the CLI credential and retires the stored digests
// if the file fails the confidentiality check.
func ReadEnrollmentToken(ctx context.Context, db *dbx.DB, tokenFile string) (string, error) {
	tx, err := db.BeginWriteTx(ctx)
	if err != nil {
		return "", fmt.Errorf("begin bootstrap file check: %w", err)
	}
	defer tx.Rollback()
	if err := lockEnrollmentWrites(ctx, tx); err != nil {
		return "", err
	}
	raw, err := ReadTokenFile(tokenFile)
	if errors.Is(err, ErrInsecureTokenFile) {
		if retireErr := retireExposedTokens(ctx, tx); retireErr != nil {
			return "", errors.Join(err, retireErr)
		}
	}
	return raw, err
}

func retireExposedTokens(ctx context.Context, tx *dbx.Tx) error {
	// Commit invalidation before a replacement attempt so that a filesystem
	// failure cannot restore the authority of a credential that may have leaked.
	if _, err := tx.ExecContext(ctx, `UPDATE bootstrap_tokens SET consumed_at = ? WHERE consumed_at IS NULL`, storedTimestamp(tx, time.Now())); err != nil {
		return fmt.Errorf("invalidate exposed bootstrap credentials: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit exposed bootstrap credential invalidation: %w", err)
	}
	return nil
}

// Consume atomically consumes a matching, unexpired enrollment token.
func Consume(ctx context.Context, db *dbx.DB, rawToken string) (bool, error) {
	if db == nil {
		return false, fmt.Errorf("consume bootstrap token: database is nil")
	}
	tx, err := db.BeginWriteTx(ctx)
	if err != nil {
		return false, fmt.Errorf("begin bootstrap token consumption: %w", err)
	}
	defer tx.Rollback()
	consumed, err := ConsumeTx(ctx, tx, rawToken)
	if err != nil {
		return false, err
	}
	if err := tx.Commit(); err != nil {
		return false, fmt.Errorf("commit bootstrap token consumption: %w", err)
	}
	return consumed, nil
}

// ConsumeTx consumes a matching enrollment token inside the caller's
// transaction. The caller must commit only after the related enrollment work
// succeeds, or roll back to leave the token available.
func ConsumeTx(ctx context.Context, tx *dbx.Tx, rawToken string) (bool, error) {
	if tx == nil {
		return false, fmt.Errorf("consume bootstrap token: transaction is nil")
	}
	if len(rawToken) != encodedTokenLength {
		return false, fmt.Errorf("consume bootstrap token: token must be a %d-character base64url value", encodedTokenLength)
	}
	decoded, err := base64.RawURLEncoding.DecodeString(rawToken)
	if err != nil || len(decoded) != tokenBytes || base64.RawURLEncoding.EncodeToString(decoded) != rawToken {
		return false, fmt.Errorf("consume bootstrap token: token is not canonical base64url")
	}
	hash := sha256.Sum256([]byte(rawToken))
	if err := lockEnrollmentWrites(ctx, tx); err != nil {
		return false, err
	}
	now := storedTimestamp(tx, time.Now())
	openEnrollment := "closed = 0"
	if tx.Dialect() == dbx.Postgres {
		openEnrollment = "NOT closed"
	}
	result, err := tx.ExecContext(ctx, `UPDATE bootstrap_tokens
		SET consumed_at = ?
		WHERE token_hash = ? AND consumed_at IS NULL
		  AND expires_at > ?
		  AND EXISTS (SELECT 1 FROM bootstrap_enrollment WHERE id = 1 AND `+openEnrollment+`)
		  AND NOT EXISTS (SELECT 1 FROM operators)`, now, hash[:], now)
	if err != nil {
		return false, fmt.Errorf("consume bootstrap token: %w", err)
	}
	count, err := result.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("consume bootstrap token result: %w", err)
	}
	return count == 1, nil
}

// Acquire the writer lock before checking enrollment, sampling expiry or
// touching the token file. PostgreSQL's operator-insert trigger updates the
// same singleton row, so issuance also waits for concurrent enrollment.
func lockEnrollmentWrites(ctx context.Context, tx *dbx.Tx) error {
	var err error
	if tx.Dialect() == dbx.Postgres {
		var slot int
		err = tx.QueryRowContext(ctx, `SELECT id FROM bootstrap_enrollment WHERE id = 1 FOR UPDATE`).Scan(&slot)
	} else {
		_, err = tx.ExecContext(ctx, `UPDATE bootstrap_enrollment SET closed = closed WHERE 0`)
	}
	if err != nil {
		return fmt.Errorf("serialize bootstrap enrollment: %w", err)
	}
	return nil
}

func activeToken(ctx context.Context, tx *dbx.Tx, now time.Time) ([]byte, time.Time, bool, error) {
	rows, err := tx.QueryContext(ctx, `SELECT token_hash, expires_at FROM bootstrap_tokens WHERE consumed_at IS NULL ORDER BY created_at DESC`)
	if err != nil {
		return nil, time.Time{}, false, fmt.Errorf("find active bootstrap token: %w", err)
	}
	defer rows.Close()
	layout := timestampLayout
	if tx.Dialect() == dbx.Postgres {
		layout = time.RFC3339Nano
	}
	for rows.Next() {
		var hash []byte
		var rawExpiry string
		if err := rows.Scan(&hash, &rawExpiry); err != nil {
			return nil, time.Time{}, false, fmt.Errorf("read active bootstrap token: %w", err)
		}
		expires, err := time.Parse(layout, rawExpiry)
		if err != nil {
			return nil, time.Time{}, false, fmt.Errorf("parse bootstrap token expiry: %w", err)
		}
		if expires.After(now) {
			return hash, expires.UTC(), true, nil
		}
	}
	if err := rows.Err(); err != nil {
		return nil, time.Time{}, false, fmt.Errorf("find active bootstrap token: %w", err)
	}
	return nil, time.Time{}, false, nil
}

// ReadTokenFile accepts only a regular file containing one encoded token.
func ReadTokenFile(path string) (string, error) {
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrPermission) {
		return "", fmt.Errorf("%w: %v", ErrInsecureTokenFile, err)
	}
	if err != nil {
		return "", fmt.Errorf("inspect bootstrap token file: %w", err)
	}
	if !info.Mode().IsRegular() {
		return "", fmt.Errorf("%w: not a regular file", ErrInsecureTokenFile)
	}
	file, err := os.Open(path)
	if errors.Is(err, os.ErrPermission) {
		return "", fmt.Errorf("%w: %v", ErrInsecureTokenFile, err)
	}
	if err != nil {
		return "", fmt.Errorf("open bootstrap token file: %w", err)
	}
	defer file.Close()
	opened, err := file.Stat()
	if err != nil {
		return "", fmt.Errorf("inspect opened bootstrap token file: %w", err)
	}
	if !os.SameFile(info, opened) || !opened.Mode().IsRegular() {
		return "", fmt.Errorf("%w: file changed while opening", ErrInsecureTokenFile)
	}
	if err := verifyPrivateTokenFile(file, opened); err != nil {
		return "", err
	}
	raw, err := io.ReadAll(io.LimitReader(file, encodedTokenLength+1))
	if err != nil {
		return "", fmt.Errorf("read bootstrap token file: %w", err)
	}
	if len(raw) != encodedTokenLength {
		return "", fmt.Errorf("bootstrap token file has an invalid length")
	}
	return string(raw), nil
}

func writeTokenFile(path string, contents []byte) error {
	parent := filepath.Dir(path)
	if err := os.MkdirAll(parent, 0o700); err != nil {
		return fmt.Errorf("create bootstrap token directory: %w", err)
	}
	if info, err := os.Lstat(path); err == nil && !info.Mode().IsRegular() {
		return fmt.Errorf("write bootstrap token: destination is not a regular file")
	} else if err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("inspect bootstrap token file: %w", err)
	}
	temp, err := createPrivateTokenFile(parent)
	if err != nil {
		return fmt.Errorf("create temporary bootstrap token: %w", err)
	}
	tempPath := temp.Name()
	keep := false
	defer func() {
		_ = temp.Close()
		if !keep {
			_ = os.Remove(tempPath)
		}
	}()
	if _, err := temp.Write(contents); err != nil {
		return fmt.Errorf("write temporary bootstrap token: %w", err)
	}
	if err := temp.Sync(); err != nil {
		return fmt.Errorf("sync temporary bootstrap token: %w", err)
	}
	if err := temp.Close(); err != nil {
		return fmt.Errorf("close temporary bootstrap token: %w", err)
	}
	if err := os.Rename(tempPath, path); err != nil {
		return fmt.Errorf("install bootstrap token: %w", err)
	}
	keep = true
	return nil
}

func storedTimestamp(tx *dbx.Tx, value time.Time) any {
	if tx.Dialect() == dbx.Postgres {
		return value.UTC().Truncate(time.Microsecond)
	}
	return formatTimestamp(value)
}

func formatTimestamp(value time.Time) string {
	return value.UTC().Format(timestampLayout)
}
