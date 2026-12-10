package queues

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/k18labs/nucleus/internal/audit"
	"github.com/k18labs/nucleus/internal/identity"
	"github.com/k18labs/nucleus/internal/persistence/dbx"
	"github.com/k18labs/nucleus/internal/persistence/postgres"
	"github.com/k18labs/nucleus/internal/persistence/sqlite"
	"github.com/k18labs/nucleus/internal/persistence/testdb"
)

// BenchmarkQueueClaimAndComplete reports the throughput and allocations of a
// bounded, warm-database worker operation on each supported engine. It measures
// claim plus the fenced completion needed to release project capacity.
func BenchmarkQueueClaimAndComplete(b *testing.B) {
	for _, engine := range []string{"sqlite", "postgres"} {
		b.Run(engine, func(b *testing.B) {
			ctx := context.Background()
			var pool *sql.DB
			var err error
			if engine == "sqlite" {
				pool, err = sqlite.Open(ctx, filepath.Join(b.TempDir(), "queue.db"))
				if err == nil {
					err = sqlite.Migrate(ctx, pool)
				}
			} else {
				pool, err = postgres.Open(ctx, postgres.Config{DSN: testdb.PostgresDSN(b), MaxOpenConns: 8, MaxIdleConns: 4, ConnMaxLifetime: time.Minute})
				if err == nil {
					err = postgres.Migrate(ctx, pool)
				}
			}
			if err != nil {
				b.Fatal(err)
			}
			defer pool.Close()
			var dialect dbx.Dialect
			if engine == "postgres" {
				dialect = dbx.Postgres
			}
			database := dbx.New(pool, dialect)
			repo, err := NewRepository(database, 4096)
			if err != nil {
				b.Fatal(err)
			}
			project := uuid.NewString()
			if _, err := database.ExecContext(ctx, "INSERT INTO projects(id,slug,name,status,created_at) VALUES(?,?,?,'active',?)", project, project, "benchmark", time.Now().UTC().Format(time.RFC3339Nano)); err != nil {
				b.Fatal(err)
			}
			scope, err := identity.NewServiceScope("queue-benchmark", project)
			if err != nil {
				b.Fatal(err)
			}
			now := time.Now().UTC()
			queue, err := repo.RegisterQueue(ctx, scope, Queue{Name: "benchmark", RetryPolicy: RetryPolicy{MaxAttempts: 3, InitialBackoff: time.Second, MaxBackoff: time.Minute}, ConcurrencyLimit: 4096}, now)
			if err != nil {
				b.Fatal(err)
			}
			payload := json.RawMessage(fmt.Sprintf("%q", strings.Repeat("x", 1022)))
			for i := 0; i < b.N; i++ {
				if _, err := repo.Enqueue(ctx, scope, EnqueueRequest{QueueID: queue.ID, Handler: "benchmark", Payload: payload}, now, audit.Metadata{Action: "job.enqueue", TargetType: "job", Outcome: "success", RequestID: uuid.NewString()}); err != nil {
					b.Fatal(err)
				}
			}
			worker := newWorkerScope()
			claimSamples := make([]time.Duration, b.N)
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				started := time.Now().UTC()
				lease, ok, err := repo.Claim(ctx, worker, []string{"benchmark"}, started, time.Hour)
				claimSamples[i] = time.Since(started)
				if err != nil || !ok {
					b.Fatalf("claim %d: leased=%t err=%v", i, ok, err)
				}
				if err := repo.Complete(ctx, worker, lease, json.RawMessage(`{}`), time.Now().UTC()); err != nil {
					b.Fatalf("complete %d: %v", i, err)
				}
			}
			b.StopTimer()
			sort.Slice(claimSamples, func(i, j int) bool { return claimSamples[i] < claimSamples[j] })
			b.ReportMetric(float64(b.N)/b.Elapsed().Seconds(), "cycles/s")
			b.ReportMetric(float64(percentile(claimSamples, 50)), "claim-p50-ns")
			b.ReportMetric(float64(percentile(claimSamples, 95)), "claim-p95-ns")
			b.ReportMetric(float64(percentile(claimSamples, 99)), "claim-p99-ns")
		})
	}
}

func percentile(samples []time.Duration, percentile int) time.Duration {
	if len(samples) == 0 {
		return 0
	}
	index := (len(samples)*percentile + 99) / 100
	if index > len(samples) {
		index = len(samples)
	}
	return samples[index-1]
}
