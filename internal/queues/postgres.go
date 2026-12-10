package queues

import "github.com/k18labs/nucleus/internal/persistence/dbx"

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
