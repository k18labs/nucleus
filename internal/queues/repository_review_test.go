package queues

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/k18labs/nucleus/internal/persistence/dbx"
)

// Wait for a real transaction to hold the job while the lease expires. On
// PostgreSQL observe the blocked backend; SQLite permits a single writer.
func TestLeaseExpiresWhileWaitingForWriter(t *testing.T) {
	for _, op := range []string{"renew", "complete"} {
		t.Run(op, func(t *testing.T) {
			contract(t, func(f *fixture) {
				ctx, cancel := context.WithTimeout(f.t.Context(), 5*time.Second)
				defer cancel()
				f.addJob(f.s, f.q)
				l := f.claim(f.now)
				tx, err := f.db.BeginWriteTx(ctx)
				if err != nil {
					f.t.Fatal(err)
				}
				defer tx.Rollback()
				if _, err := tx.ExecContext(ctx, "UPDATE jobs SET updated_at=updated_at WHERE id=?", l.Job.ID); err != nil {
					f.t.Fatal(err)
				}
				var blocker int
				if f.db.Dialect() == dbx.Postgres {
					if err := tx.QueryRowContext(ctx, "SELECT pg_backend_pid()").Scan(&blocker); err != nil {
						f.t.Fatal(err)
					}
				}
				done := make(chan error, 1)
				go func() {
					if op == "renew" {
						_, err := f.r.RenewLease(ctx, f.w, l, f.now, l.Until.Add(time.Minute))
						done <- err
						return
					}
					done <- f.r.Complete(ctx, f.w, l, nil, f.now)
				}()
				for {
					waiting := f.pool.Stats().InUse >= 2
					if blocker != 0 {
						if err := f.db.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM pg_stat_activity WHERE ?=ANY(pg_blocking_pids(pid)))", blocker).Scan(&waiting); err != nil {
							f.t.Fatal(err)
						}
					}
					if waiting {
						break
					}
					select {
					case err := <-done:
						f.t.Fatalf("mutation returned before lock release: %v", err)
					case <-ctx.Done():
						f.t.Fatal(ctx.Err())
					case <-time.After(time.Millisecond):
					}
				}
				f.clock.Store(l.Until.UnixMicro())
				if f.db.Dialect() == dbx.Postgres {
					// Move the persisted deadline to the instant after the caller blocked.
					if _, err := tx.ExecContext(ctx, "UPDATE jobs SET lease_until=pg_catalog.clock_timestamp() WHERE lease_token=?", l.Token); err != nil {
						f.t.Fatal(err)
					}
				}
				if err := tx.Commit(); err != nil {
					f.t.Fatal(err)
				}
				if err := <-done; !errors.Is(err, ErrConflict) {
					f.t.Fatalf("mutation after lock wait returned %v, want ErrConflict", err)
				}
				expired, err := f.r.ListExpired(ctx, f.w, l.Until, 1)
				if err != nil || len(expired) != 1 || expired[0].Token != l.Token {
					f.t.Fatalf("original expired lease changed: %d %v", len(expired), err)
				}
			})
		})
	}
}

func TestPortableQueueJSON(t *testing.T) {
	contract(t, func(f *fixture) {
		ctx := f.t.Context()
		f.addJob(f.s, f.q)
		l := f.claim(f.now)
		cases := map[string]string{
			"nul-value":         `{"field":["hello\u0000"]}`,
			"nul-key":           `[{"key\u0000":true}]`,
			"positive-exponent": `{"n":1e131072}`,
			"negative-exponent": `[-1e-16384]`,
			"huge-exponent":     `[1e99999999999999999999999]`,
			"depth-limit":       strings.Repeat("[", 65) + "0" + strings.Repeat("]", 65),
		}
		for name, body := range cases {
			f.t.Run(name, func(t *testing.T) {
				p := json.RawMessage(body)
				_, err := f.r.Enqueue(ctx, f.s, EnqueueRequest{QueueID: f.q.ID, Handler: "work", Payload: p}, f.now, event("job.enqueue"))
				if !errors.Is(err, ErrInvalid) {
					t.Errorf("enqueue: %v, want ErrInvalid", err)
				}
				if err := f.r.Complete(ctx, f.w, l, p, f.now); !errors.Is(err, ErrInvalid) {
					t.Errorf("complete: %v, want ErrInvalid", err)
				}
			})
		}
		for _, body := range []string{`{"literal":"\\u0000"}`, `{"n":1e131071}`, `[1e-16383]`} {
			_, err := f.r.Enqueue(ctx, f.s, EnqueueRequest{QueueID: f.q.ID, Handler: "work", Payload: json.RawMessage(body)}, f.now, event("job.enqueue"))
			if err != nil {
				f.t.Fatalf("valid portable input %s: %v", body, err)
			}
		}
	})
}
