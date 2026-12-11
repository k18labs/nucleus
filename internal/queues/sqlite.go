package queues

import (
	"context"

	"github.com/k18labs/nucleus/internal/persistence/dbx"
)

// Reserve SQLite's writer slot before reading any state in the transaction.
// A deferred read followed by a write can instead fail with BUSY_SNAPSHOT.
func (r *repository) beginWrite(ctx context.Context) (*dbx.Tx, error) {
	return queueWrite(ctx, r.db)
}

type transactionSource interface {
	BeginWriteTx(context.Context) (*dbx.Tx, error)
}

func queueWrite(ctx context.Context, db transactionSource) (*dbx.Tx, error) {
	tx, err := db.BeginWriteTx(ctx)
	if err != nil {
		return nil, databaseError(ctx, err)
	}
	if tx.Dialect() == dbx.SQLite {
		if _, err := tx.ExecContext(ctx, "UPDATE queue_claim_cursors SET last_claimed_at=NULL WHERE 0"); err != nil {
			tx.Rollback()
			return nil, databaseError(ctx, err)
		}
	}
	return tx, nil
}
