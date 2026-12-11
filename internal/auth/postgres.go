package auth

import (
	"context"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/k18labs/nucleus/internal/persistence/dbx"
)

// Identity mutations share a transaction lock because disabling an operator
// can affect the owner and session invariants of several projects.
const identityWriteLock int64 = 0x6e75636c65757302

func lockPostgresIdentityWrites(ctx context.Context, tx *dbx.Tx) error {
	if tx.Dialect() == dbx.Postgres {
		if _, err := tx.ExecContext(ctx, "SELECT pg_catalog.pg_advisory_xact_lock(?)", identityWriteLock); err != nil {
			return fmt.Errorf("serialize identity writes: %w", err)
		}
	}
	return nil
}

func serializeSessionWrite(ctx context.Context, tx *dbx.Tx, sqliteQuery string) error {
	if tx.Dialect() == dbx.Postgres {
		return lockPostgresIdentityWrites(ctx, tx)
	}
	_, err := tx.ExecContext(ctx, sqliteQuery)
	return err
}

func nullableProjectMatch(dialect dbx.Dialect, blankAsNull bool) string {
	if dialect == dbx.Postgres {
		if blankAsNull {
			return "IS NOT DISTINCT FROM NULLIF(?, '')::uuid"
		}
		return "IS NOT DISTINCT FROM ?"
	}
	if blankAsNull {
		return "IS NULLIF(?, '')"
	}
	return "IS ?"
}

func validPostgresID(dialect dbx.Dialect, id string) bool {
	if dialect != dbx.Postgres {
		return true
	}
	parsed, err := uuid.Parse(id)
	return err == nil && parsed.String() == id
}

func authInstant(dialect dbx.Dialect, value time.Time) time.Time {
	value = value.UTC()
	if dialect == dbx.Postgres {
		return value.Truncate(time.Microsecond)
	}
	return value
}

func authTimeParam(dialect dbx.Dialect, value time.Time) any {
	if dialect == dbx.Postgres {
		return authInstant(dialect, value)
	}
	return formatAuthTime(value)
}
