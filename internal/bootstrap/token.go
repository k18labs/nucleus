// Package bootstrap manages the local, expiring operator enrollment token.
package bootstrap

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"database/sql"
	"encoding/base64"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"
)

const (
	tokenBytes         = 32
	encodedTokenLength = 43
	timestampLayout    = "2006-01-02T15:04:05.000000000Z"
)

// Ensure preserves a verifiable active enrollment token or creates a new one.
// The token file contains the raw URL-safe token; SQLite stores only SHA-256.
func Ensure(ctx context.Context, db *sql.DB, tokenFile string, lifetime time.Duration) (time.Time, error) {
	if db == nil {
		return time.Time{}, fmt.Errorf("ensure bootstrap token: database is nil")
	}
	if tokenFile == "" {
		return time.Time{}, fmt.Errorf("ensure bootstrap token: file path is blank")
	}
	if lifetime <= 0 {
		return time.Time{}, fmt.Errorf("ensure bootstrap token: lifetime must be positive")
	}

	now := time.Now().UTC()
	storedHash, expires, found, err := activeToken(ctx, db, now)
	if err != nil {
		return time.Time{}, err
	}
	if found {
		raw, err := os.ReadFile(tokenFile)
		if err != nil {
			return time.Time{}, fmt.Errorf("verify active bootstrap token file: %w", err)
		}
		fileHash := sha256.Sum256(raw)
		if len(storedHash) != sha256.Size || subtle.ConstantTimeCompare(storedHash, fileHash[:]) != 1 {
			return time.Time{}, fmt.Errorf("verify active bootstrap token file: token does not match stored hash")
		}
		if err := secureRegularFile(tokenFile); err != nil {
			return time.Time{}, err
		}
		return expires, nil
	}

	random := make([]byte, tokenBytes)
	if _, err := rand.Read(random); err != nil {
		return time.Time{}, fmt.Errorf("generate bootstrap token: %w", err)
	}
	raw := base64.RawURLEncoding.EncodeToString(random)
	hash := sha256.Sum256([]byte(raw))
	expires = now.Add(lifetime)
	if err := writeTokenFile(tokenFile, []byte(raw)); err != nil {
		return time.Time{}, err
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO bootstrap_tokens(token_hash, created_at, expires_at, consumed_at) VALUES (?, ?, ?, NULL)`, hash[:], formatTimestamp(now), formatTimestamp(expires)); err != nil {
		_ = os.Remove(tokenFile)
		return time.Time{}, fmt.Errorf("store bootstrap token: %w", err)
	}
	return expires, nil
}

// Consume atomically consumes a matching, unexpired enrollment token.
func Consume(ctx context.Context, db *sql.DB, rawToken string) (bool, error) {
	if db == nil {
		return false, fmt.Errorf("consume bootstrap token: database is nil")
	}
	tx, err := db.BeginTx(ctx, nil)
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
func ConsumeTx(ctx context.Context, tx *sql.Tx, rawToken string) (bool, error) {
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
	now := formatTimestamp(time.Now().UTC())
	result, err := tx.ExecContext(ctx, `UPDATE bootstrap_tokens
		SET consumed_at = ?
		WHERE token_hash = ? AND consumed_at IS NULL
		  AND expires_at > ?`, now, hash[:], now)
	if err != nil {
		return false, fmt.Errorf("consume bootstrap token: %w", err)
	}
	count, err := result.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("consume bootstrap token result: %w", err)
	}
	return count == 1, nil
}

func activeToken(ctx context.Context, db *sql.DB, now time.Time) ([]byte, time.Time, bool, error) {
	rows, err := db.QueryContext(ctx, `SELECT token_hash, expires_at FROM bootstrap_tokens WHERE consumed_at IS NULL ORDER BY created_at DESC`)
	if err != nil {
		return nil, time.Time{}, false, fmt.Errorf("find active bootstrap token: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var hash []byte
		var rawExpiry string
		if err := rows.Scan(&hash, &rawExpiry); err != nil {
			return nil, time.Time{}, false, fmt.Errorf("read active bootstrap token: %w", err)
		}
		expires, err := time.Parse(timestampLayout, rawExpiry)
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

func writeTokenFile(path string, contents []byte) error {
	parent := filepath.Dir(path)
	if err := os.MkdirAll(parent, 0o700); err != nil {
		return fmt.Errorf("create bootstrap token directory: %w", err)
	}
	if info, err := os.Lstat(path); err == nil && info.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("write bootstrap token: destination is a symbolic link")
	} else if err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("inspect bootstrap token file: %w", err)
	}
	temp, err := os.CreateTemp(parent, ".bootstrap-token-*")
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
	if err := temp.Chmod(0o600); err != nil {
		return fmt.Errorf("secure temporary bootstrap token: %w", err)
	}
	if _, err := temp.Write(contents); err != nil {
		return fmt.Errorf("write temporary bootstrap token: %w", err)
	}
	if err := temp.Sync(); err != nil {
		return fmt.Errorf("sync temporary bootstrap token: %w", err)
	}
	if err := temp.Close(); err != nil {
		return fmt.Errorf("close temporary bootstrap token: %w", err)
	}
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("replace bootstrap token: %w", err)
	}
	if err := os.Rename(tempPath, path); err != nil {
		return fmt.Errorf("install bootstrap token: %w", err)
	}
	keep = true
	return secureRegularFile(path)
}

func formatTimestamp(value time.Time) string {
	return value.UTC().Format(timestampLayout)
}

func secureRegularFile(path string) error {
	info, err := os.Lstat(path)
	if err != nil {
		return fmt.Errorf("inspect bootstrap token file: %w", err)
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("inspect bootstrap token file: not a regular file")
	}
	if err := os.Chmod(path, 0o600); err != nil {
		return fmt.Errorf("secure bootstrap token file: %w", err)
	}
	return nil
}
