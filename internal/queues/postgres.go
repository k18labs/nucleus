package queues

import (
	"context"
	"time"

	"github.com/k18labs/nucleus/internal/persistence/dbx"
)

// Lease ownership across PostgreSQL processes is measured by the database.
// clock_timestamp (unlike transaction_timestamp) advances during lock waits.
func (r *repository) leaseNow(ctx context.Context, tx *dbx.Tx) (time.Time, error) {
	if tx.Dialect() != dbx.Postgres {
		return r.clock().UTC().Truncate(time.Microsecond), nil
	}
	var now time.Time
	err := tx.QueryRowContext(ctx, "SELECT pg_catalog.clock_timestamp()").Scan(&now)
	return now.UTC(), databaseError(ctx, err)
}

// The cursor serializes capacity decisions for all queues in one project.
// Skip jobs or cursors another transaction is changing and try eligible peers.
func claimLocks(d dbx.Dialect) string {
	if d == dbx.Postgres {
		return " FOR UPDATE OF c,j SKIP LOCKED"
	}
	return ""
}

func jobLock(d dbx.Dialect) string {
	if d == dbx.Postgres {
		return " FOR UPDATE"
	}
	return ""
}
