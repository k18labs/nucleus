package sqlite

import (
	"context"
	"encoding/hex"
	"path/filepath"
	"testing"
)

func TestRealtimeOutboxMigrationChecksumAndConstraints(t *testing.T) {
	db, err := Open(context.Background(), filepath.Join(t.TempDir(), "nucleus.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := Migrate(context.Background(), db); err != nil {
		t.Fatal(err)
	}
	var checksum []byte
	if err := db.QueryRow(`SELECT checksum FROM schema_migrations WHERE version=13`).Scan(&checksum); err != nil {
		t.Fatal(err)
	}
	if got := hex.EncodeToString(checksum); got != "bba5cca8230d6d2fc0e36eca809ead222ff0987e26f577f052e9b5c119a25ef6" {
		t.Fatalf("migration 0013 checksum = %s", got)
	}
	for _, id := range []string{"project-a", "project-b"} {
		if _, err := db.Exec(`INSERT INTO projects(id,slug,name,status,created_at) VALUES(?,?,?,'active','2026-12-09T00:00:00.000000000Z')`, id, id, id); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := db.Exec(`INSERT INTO collections(project_id,id,name,schema_json,schema_version,created_at) VALUES('project-a','collection-a','items','{"fields":{}}',1,'2026-12-09T00:00:00.000000000Z')`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO collections(project_id,id,name,schema_json,schema_version,created_at) VALUES('project-b','collection-b','items','{"fields":{}}',1,'2026-12-09T00:00:00.000000000Z')`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO outbox_sequence(project_id,last_sequence) VALUES('project-a',1)`); err != nil {
		t.Fatal(err)
	}
	insert := `INSERT INTO outbox(project_id,sequence,event_id,event_type,collection_id,resource_id,record_version,created_at) VALUES(?,?,?,?,?,?,?,?)`
	if _, err := db.Exec(insert, "project-a", 1, "a0c3cfd9-8abd-4c60-b3ed-d5dcb8c41f3e", "record.created", "collection-a", "record-a", 1, "2026-12-09T00:00:00.000000000Z"); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]any{
		{"project-a", 1, "b0c3cfd9-8abd-4c60-b3ed-d5dcb8c41f3e", "record.updated", "collection-a", "record-a", 2, "2026-12-09T00:00:00.000000000Z"},
		{"project-a", 2, "c0c3cfd9-8abd-4c60-b3ed-d5dcb8c41f3e", "record.published", "collection-a", "record-a", 2, "2026-12-09T00:00:00.000000000Z"},
		{"project-a", 2, "d0c3cfd9-8abd-4c60-b3ed-d5dcb8c41f3e", "record.updated", "collection-b", "record-a", 2, "2026-12-09T00:00:00.000000000Z"},
		{"project-a", 2, "e0c3cfd9-8abd-4c60-b3ed-d5dcb8c41f3e", "record.updated", "collection-a", "record-a", 0, "2026-12-09T00:00:00.000000000Z"},
	} {
		if _, err := db.Exec(insert, args...); err == nil {
			t.Errorf("outbox accepted invalid row %v", args)
		}
	}
	if _, err := db.Exec(`DELETE FROM projects WHERE id='project-a'`); err != nil {
		t.Fatal(err)
	}
	var remaining int
	if err := db.QueryRow(`SELECT count(*) FROM outbox WHERE project_id='project-a'`).Scan(&remaining); err != nil || remaining != 0 {
		t.Fatalf("outbox rows after project deletion = %d, %v", remaining, err)
	}
}
