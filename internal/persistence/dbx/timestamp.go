package dbx

import (
	"database/sql"
	"time"
)

// Timestamp preserves a SQLite timestamp's stored cursor text and formats a
// PostgreSQL instant in UTC using the repository's layout.
type Timestamp struct {
	sql.NullString
	Layout string
}

func (t *Timestamp) Scan(src any) error {
	if value, ok := src.(time.Time); ok {
		src = value.UTC().Format(t.Layout)
	}
	return t.NullString.Scan(src)
}
