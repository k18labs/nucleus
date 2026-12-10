package postgres

import (
	"bytes"
	"crypto/sha256"
	"testing"
	"testing/fstest"

	"github.com/k18labs/nucleus/internal/persistence/dbx"
	"github.com/k18labs/nucleus/internal/persistence/testdb"
)

func TestDurableQueuesMigration(t *testing.T) {
	const (
		projectA = "10000000-0000-4000-8000-000000000001"
		projectB = "10000000-0000-4000-8000-000000000002"
	)
	for _, name := range []string{"fresh", "upgrade"} {
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			db := testdb.OpenPostgres(t)
			exec := func(query string, args ...any) {
				t.Helper()
				if _, err := db.ExecContext(ctx, query, args...); err != nil {
					t.Fatal(err)
				}
			}
			addProjects := func() {
				exec(`INSERT INTO projects(id, slug, name, status, created_at)
					VALUES ($1, 'a', 'Project A', 'active', '2026-12-10T00:00:00Z'),
					       ($2, 'b', 'Project B', 'active', '2026-12-10T00:00:00Z')`, projectA, projectB)
			}
			if name == "upgrade" {
				const path = "migrations/0020_baseline.sql"
				baseline, err := migrationFiles.ReadFile(path)
				if err != nil {
					t.Fatal(err)
				}
				if err := migrate(ctx, db, fstest.MapFS{path: {Data: baseline}}); err != nil {
					t.Fatal(err)
				}
				addProjects()
			}
			if err := Migrate(ctx, db); err != nil {
				t.Fatal(err)
			}
			if name == "fresh" {
				addProjects()
			}
			if err := CheckMigrations(ctx, db); err != nil {
				t.Fatal(err)
			}
			var projectName string
			if err := db.QueryRowContext(ctx, "SELECT name FROM projects WHERE id = $1", projectA).Scan(&projectName); err != nil || projectName != "Project A" {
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
			want := sha256.Sum256(migration)
			if !bytes.Equal(checksum, want[:]) {
				t.Fatalf("version 21 checksum = %x, want %x", checksum, want)
			}

			testdb.CheckQueueConstraints(t, dbx.New(db, dbx.Postgres), projectA, projectB)
		})
	}
}
