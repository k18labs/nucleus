package secrets

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"time"

	"github.com/gofrs/flock"
	"github.com/k18labs/nucleus/internal/persistence/dbx"
)

const DefaultRotationBatchSize = 100

// RotateMasterKey adds and activates a key, then rewraps every stored data key
// in bounded transactions. The database checkpoint permits safe restart.
// The caller must stop nucleus and hold its installation lifecycle lock.
func RotateMasterKey(ctx context.Context, db *dbx.DB, keyringPath string, random io.Reader, batchSize int) error {
	if ctx == nil || db == nil || batchSize < 1 || batchSize > 1000 {
		return ErrInvalid
	}
	rotationLock := flock.New(keyringPath+".rotation.lock", flock.SetPermissions(0o600))
	locked, err := rotationLock.TryLock()
	if err != nil {
		return ErrUnavailable
	}
	if !locked {
		return ErrConflict
	}
	defer func() { _ = rotationLock.Unlock() }()
	keyring, err := LoadKeyring(keyringPath)
	if err != nil {
		return fmt.Errorf("load rotation keyring: %w", err)
	}
	fromID, toID, done, err := rotationCheckpoint(ctx, db)
	if err != nil {
		return err
	}
	if done {
		fromID = ""
		if keyring.PendingKeyID != "" {
			if keyring.PendingKeyID != keyring.ActiveKeyID || keyring.PendingFromID == "" {
				return ErrInvalid
			}
			if err := ClearCompletedRotationKey(keyringPath, keyring.ActiveKeyID); err != nil {
				return err
			}
			keyring, err = LoadKeyring(keyringPath)
			if err != nil {
				return err
			}
		}
	}
	started := fromID != ""
	if fromID != "" {
		if keyring.PendingKeyID != toID || keyring.PendingFromID != fromID {
			return fmt.Errorf("rotation checkpoint does not match keyring: %w", ErrInvalid)
		}
	} else if keyring.PendingKeyID != "" {
		// A pending rotation key stores its source independently of ActiveKeyID,
		// because the target is activated before bounded rewrap batches finish.
		if keyring.PendingFromID == "" {
			return fmt.Errorf("rotation pending key source is unavailable: %w", ErrInvalid)
		}
		fromID = keyring.PendingFromID
		toID = keyring.PendingKeyID
		if fromID == toID {
			return fmt.Errorf("rotation pending key matches its source: %w", ErrInvalid)
		}
	}
	if fromID == "" && keyring.PendingKeyID == "" {
		active := keyring.Active()
		toID, err = AddRotationKey(keyringPath, active.ID, random)
		if err != nil {
			clear(active.Bytes)
			return err
		}
		if toID == active.ID {
			clear(active.Bytes)
			return fmt.Errorf("rotation target key equals active key: %w", ErrInvalid)
		}
		fromID = active.ID
		clear(active.Bytes)
		if err := saveRotationCheckpoint(ctx, db, fromID, toID); err != nil {
			// Keep the bound pending key so this same source/target pair can
			// recreate the checkpoint after an interrupted database write.
			return err
		}
		started = true
	} else if !started {
		// The keyring write completed but the database checkpoint did not.
		// Reconstruct precisely the recorded source/target pair.
		if err := saveRotationCheckpoint(ctx, db, fromID, toID); err != nil {
			return err
		}
	}
	keyring, err = LoadKeyring(keyringPath)
	if err != nil {
		return fmt.Errorf("reload rotation keyring: %w", err)
	}
	if _, ok := keyring.keys[fromID]; !ok {
		return fmt.Errorf("rotation source key is unavailable: %w", ErrInvalid)
	}
	if _, ok := keyring.keys[toID]; !ok {
		return fmt.Errorf("rotation target key is unavailable: %w", ErrInvalid)
	}
	if keyring.PendingKeyID != toID || keyring.PendingFromID != fromID {
		return fmt.Errorf("rotation pending key binding mismatch: %w", ErrInvalid)
	}
	if err := ActivateKey(keyringPath, toID); err != nil {
		return fmt.Errorf("activate rotation target key: %w", err)
	}
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		keyring, err = LoadKeyring(keyringPath)
		if err != nil {
			return err
		}
		processed, err := rotateBatch(ctx, db, keyring, toID, batchSize, random)
		if err != nil {
			return err
		}
		if processed == 0 {
			return nil
		}
	}
}

func rotationCheckpoint(ctx context.Context, db *dbx.DB) (fromID, toID string, done bool, err error) {
	var completed any
	err = db.QueryRowContext(ctx, `SELECT from_key_id,to_key_id,completed_at FROM secret_key_rotation WHERE slot=1`).Scan(&fromID, &toID, &completed)
	if errors.Is(err, sql.ErrNoRows) {
		return "", "", false, nil
	}
	if err != nil {
		return "", "", false, ErrUnavailable
	}
	if completed != nil {
		return fromID, toID, true, nil
	}
	return fromID, toID, false, nil
}

func saveRotationCheckpoint(ctx context.Context, db *dbx.DB, fromID, toID string) error {
	tx, err := db.BeginWriteTx(ctx)
	if err != nil {
		return ErrUnavailable
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, `DELETE FROM secret_key_rotation WHERE slot=1 AND completed_at IS NOT NULL`); err != nil {
		return ErrUnavailable
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO secret_key_rotation(slot,from_key_id,to_key_id,started_at,completed_at,processed_versions) VALUES(1,?,?,?,NULL,0)`, fromID, toID, rotationTime(tx.Dialect(), time.Now())); err != nil {
		return ErrUnavailable
	}
	if err := tx.Commit(); err != nil {
		return ErrUnavailable
	}
	return nil
}

type rotationVersion struct {
	projectID string
	secretID  string
	version   int64
}

func rotateBatch(ctx context.Context, db *dbx.DB, keyring *KeyringFile, toID string, batchSize int, random io.Reader) (int, error) {
	tx, err := db.BeginWriteTx(ctx)
	if err != nil {
		return 0, ErrUnavailable
	}
	defer tx.Rollback()
	query := `SELECT v.project_id,v.secret_id,v.version FROM secret_versions v
		WHERE NOT EXISTS (SELECT 1 FROM secret_key_wrappings w WHERE w.project_id=v.project_id AND w.secret_id=v.secret_id AND w.version=v.version AND w.key_id=?)
		ORDER BY v.project_id,v.secret_id,v.version LIMIT ?`
	if tx.Dialect() == dbx.Postgres {
		query = `SELECT v.project_id::text,v.secret_id::text,v.version FROM secret_versions v
			WHERE NOT EXISTS (SELECT 1 FROM secret_key_wrappings w WHERE w.project_id=v.project_id AND w.secret_id=v.secret_id AND w.version=v.version AND w.key_id=?)
			ORDER BY v.project_id,v.secret_id,v.version LIMIT ? FOR UPDATE OF v`
	}
	rows, err := tx.QueryContext(ctx, query, toID, batchSize)
	if err != nil {
		return 0, ErrUnavailable
	}
	items := make([]rotationVersion, 0, batchSize)
	for rows.Next() {
		var item rotationVersion
		if err := rows.Scan(&item.projectID, &item.secretID, &item.version); err != nil {
			_ = rows.Close()
			return 0, ErrUnavailable
		}
		items = append(items, item)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return 0, ErrUnavailable
	}
	if err := rows.Close(); err != nil {
		return 0, ErrUnavailable
	}
	if len(items) == 0 {
		if _, err := tx.ExecContext(ctx, `UPDATE secret_key_rotation SET completed_at=? WHERE slot=1 AND to_key_id=? AND completed_at IS NULL`, rotationTime(tx.Dialect(), time.Now()), toID); err != nil {
			return 0, ErrUnavailable
		}
		if err := tx.Commit(); err != nil {
			return 0, ErrUnavailable
		}
		return 0, nil
	}
	toKey, ok := keyring.ByID(toID)
	if !ok {
		return 0, ErrInvalid
	}
	defer clear(toKey.Bytes)
	for _, item := range items {
		wrapRows, err := tx.QueryContext(ctx, `SELECT key_id,nonce,wrapped_key FROM secret_key_wrappings WHERE project_id=? AND secret_id=? AND version=? ORDER BY created_at DESC`, item.projectID, item.secretID, item.version)
		if err != nil {
			return 0, ErrUnavailable
		}
		var wrapped WrappedDataKey
		found := false
		for wrapRows.Next() {
			var candidate WrappedDataKey
			if err := wrapRows.Scan(&candidate.KeyID, &candidate.Nonce, &candidate.Ciphertext); err != nil {
				_ = wrapRows.Close()
				return 0, ErrUnavailable
			}
			fromKey, ok := keyring.ByID(candidate.KeyID)
			if !ok {
				continue
			}
			wrapped, err = Rewrap(random, fromKey, toKey, item.projectID, item.secretID, item.version, candidate)
			clear(fromKey.Bytes)
			if err != nil {
				_ = wrapRows.Close()
				return 0, ErrAuthentication
			}
			found = true
			break
		}
		if err := wrapRows.Close(); err != nil {
			return 0, ErrUnavailable
		}
		if !found {
			return 0, ErrUnavailable
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO secret_key_wrappings(project_id,secret_id,version,key_id,nonce,wrapped_key,created_at) VALUES(?,?,?,?,?,?,?) ON CONFLICT(project_id,secret_id,version,key_id) DO NOTHING`, item.projectID, item.secretID, item.version, wrapped.KeyID, wrapped.Nonce, wrapped.Ciphertext, rotationTime(tx.Dialect(), time.Now())); err != nil {
			return 0, ErrUnavailable
		}
	}
	if _, err := tx.ExecContext(ctx, `UPDATE secret_key_rotation SET processed_versions=processed_versions+? WHERE slot=1 AND to_key_id=? AND completed_at IS NULL`, len(items), toID); err != nil {
		return 0, ErrUnavailable
	}
	if err := tx.Commit(); err != nil {
		return 0, ErrUnavailable
	}
	return len(items), nil
}

func rotationTime(dialect dbx.Dialect, at time.Time) any {
	if dialect == dbx.Postgres {
		return at.UTC()
	}
	return at.UTC().Format(time.RFC3339Nano)
}
