package queues

import (
	"context"
	"fmt"
	"time"
)

// QueueStats returns bounded aggregate depth and age across all projects.
// Only due pending jobs count toward oldest pending age, excluding delayed
// retries that are not yet eligible for work.
func (r *repository) QueueStats(ctx context.Context, now time.Time) (QueueStats, error) {
	if r == nil || r.db == nil || ctx == nil || !validTime(now) {
		return QueueStats{}, ErrInvalid
	}
	var stats QueueStats
	var oldest any
	err := r.db.QueryRowContext(ctx, `SELECT
	(SELECT count(*) FROM jobs WHERE state='pending' AND available_at<=?),
	(SELECT count(*) FROM jobs WHERE state='leased'),
	(SELECT min(available_at) FROM jobs WHERE state='pending' AND available_at<=?)`, stamp(now), stamp(now)).Scan(&stats.Pending, &stats.Leased, &oldest)
	if err != nil {
		return QueueStats{}, databaseError(ctx, err)
	}
	if oldest != nil {
		var queuedAt time.Time
		switch value := oldest.(type) {
		case time.Time:
			queuedAt = value.UTC()
		case string:
			queuedAt, err = time.Parse(timeLayout, value)
		case []byte:
			queuedAt, err = time.Parse(timeLayout, string(value))
		default:
			err = fmt.Errorf("unexpected available_at database value %T", oldest)
		}
		if err != nil {
			return QueueStats{}, ErrPersistence
		}
		stats.OldestPending = now.Sub(queuedAt)
		if stats.OldestPending < 0 {
			stats.OldestPending = 0
		}
	}
	return stats, nil
}
