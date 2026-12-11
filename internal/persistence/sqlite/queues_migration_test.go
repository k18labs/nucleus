package sqlite

import (
	"bytes"
	"crypto/sha256"
	"testing"

	"github.com/k18labs/nucleus/internal/persistence/dbx"
	"github.com/k18labs/nucleus/internal/persistence/testdb"
)

func TestDurableQueuesMigration(t *testing.T) {
	const (
		projectA = "10000000-0000-4000-8000-000000000001"
		projectB = "10000000-0000-4000-8000-000000000002"
	)
	for _, name := range []string{"fresh", "upgrade", "upgrade21"} {
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			db := openDatabase(t)
			exec := func(query string, args ...any) {
				t.Helper()
				if _, err := db.ExecContext(ctx, query, args...); err != nil {
					t.Fatal(err)
				}
			}
			addProjects := func() {
				exec(`INSERT INTO projects(id, slug, name, status, created_at)
					VALUES (?, 'a', 'Project A', 'active', '2026-12-10T00:00:00Z'),
					       (?, 'b', 'Project B', 'active', '2026-12-10T00:00:00Z')`, projectA, projectB)
			}
			if name != "fresh" {
				prefix := migrationPrefix(t, "migrations/00[01][0-9]_*.sql")
				const path = "migrations/0020_realtime_checkpoint_repair.sql"
				prefix[path] = migrationPrefix(t, path)[path]
				if name == "upgrade21" {
					const qpath = "migrations/0021_durable_queues.sql"
					prefix[qpath] = migrationPrefix(t, qpath)[qpath]
				}
				if err := migrate(ctx, db, prefix); err != nil {
					t.Fatal(err)
				}
				addProjects()
				exec(`INSERT INTO audit_events(id,project_id,actor_type,actor_id,action,target_type,target_id,outcome,request_id,created_at)
 VALUES('10000000-0000-4000-8000-000000000003','10000000-0000-4000-8000-000000000001','operator','historical-actor','queue.test','job','historical-job','success','10000000-0000-4000-8000-000000000004','2026-12-10T00:00:00Z')`)
			}
			if name == "upgrade21" {
				exec(`INSERT INTO queues(project_id,id,name,retry_policy_json,concurrency_limit) VALUES('10000000-0000-4000-8000-000000000001','a0000000-0000-4000-8000-000000000001','existing','{}',1)`)
				exec(`INSERT INTO schedules(project_id,id,queue_id,handler,payload_json,interval_ms,next_run,active) VALUES('10000000-0000-4000-8000-000000000001','a0000000-0000-4000-8000-000000000002','a0000000-0000-4000-8000-000000000001','work','{}',60000,'2026-12-10T00:00:00.000000Z',TRUE)`)
			}
			if err := Migrate(ctx, db); err != nil {
				t.Fatal(err)
			}
			if name == "fresh" {
				addProjects()
			} else {
				var preserved int
				if err := db.QueryRowContext(ctx, `SELECT count(*) FROM audit_events WHERE actor_type='operator' AND actor_id='historical-actor' AND service_name IS NULL`).Scan(&preserved); err != nil || preserved != 1 {
					t.Fatalf("historical audit identity count %d: %v", preserved, err)
				}
			}
			if err := CheckMigrations(ctx, db); err != nil {
				t.Fatal(err)
			}
			var blank bool
			if err := db.QueryRowContext(ctx, "SELECT startup_cutoff IS NULL FROM queue_scheduler_epoch WHERE slot=1").Scan(&blank); err != nil || !blank {
				t.Fatalf("scheduler epoch not initialized: %t, %v", blank, err)
			}
			if name == "upgrade21" {
				var active bool
				if err := db.QueryRowContext(ctx, "SELECT active FROM schedules WHERE id='a0000000-0000-4000-8000-000000000002'").Scan(&active); err != nil || !active {
					t.Fatalf("v21 schedule not preserved: %t, %v", active, err)
				}
			}
			var projectName string
			if err := db.QueryRowContext(ctx, "SELECT name FROM projects WHERE id = ?", projectA).Scan(&projectName); err != nil || projectName != "Project A" {
				t.Fatalf("project name = %q, error = %v", projectName, err)
			}
			const migrationPath = "migrations/0021_durable_queues.sql"
			var checksum []byte
			if err := db.QueryRowContext(ctx, "SELECT checksum FROM schema_migrations WHERE version = 21").Scan(&checksum); err != nil {
				t.Fatalf("version 21 checksum is missing: %v", err)
			}
			migration, err := migrationFiles.ReadFile(migrationPath)
			if err != nil {
				t.Fatal(err)
			}
			want := sha256.Sum256(bytes.ReplaceAll(migration, []byte("\r\n"), []byte("\n")))
			if !bytes.Equal(checksum, want[:]) {
				t.Fatalf("version 21 checksum = %x, want %x", checksum, want)
			}

			testdb.CheckQueueConstraints(t, dbx.New(db, dbx.SQLite), projectA, projectB)
		})
	}
}
