package sqlite

import (
	"context"
	"encoding/hex"
	"fmt"
	"path/filepath"
	"testing"
	"testing/fstest"

	"github.com/k18labs/nucleus/internal/identity"
	"github.com/k18labs/nucleus/internal/outbox"
	"github.com/k18labs/nucleus/internal/persistence/dbx"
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
	if _, err := db.Exec(`DELETE FROM projects WHERE id='project-a'`); err == nil {
		t.Fatal("raw project deletion succeeded before the lifecycle is implemented")
	}
	var remaining int
	if err := db.QueryRow(`SELECT count(*) FROM outbox WHERE project_id='project-a'`).Scan(&remaining); err != nil || remaining != 1 {
		t.Fatalf("outbox rows after rejected project deletion = %d, %v", remaining, err)
	}
}

func TestRealtimeRetentionMigrationRecoversPartiallyPrunedSchema13(t *testing.T) {
	path := filepath.Join(t.TempDir(), "nucleus.db")
	db, err := Open(context.Background(), path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	legacy := fstest.MapFS{}
	for version := 1; version <= 13; version++ {
		name := fmt.Sprintf("migrations/%04d_", version)
		entries, err := migrationFiles.ReadDir("migrations")
		if err != nil {
			t.Fatal(err)
		}
		for _, entry := range entries {
			if len(entry.Name()) >= len(name)-len("migrations/") && entry.Name()[:4] == fmt.Sprintf("%04d", version) {
				data, err := migrationFiles.ReadFile("migrations/" + entry.Name())
				if err != nil {
					t.Fatal(err)
				}
				legacy["migrations/"+entry.Name()] = &fstest.MapFile{Data: data}
				break
			}
		}
	}
	if err := migrate(context.Background(), db, legacy); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO projects(id,slug,name,status,created_at) VALUES('legacy','legacy','Legacy','active','2026-12-09T00:00:00Z')`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO collections(project_id,id,name,schema_json,schema_version,created_at) VALUES('legacy','items','items','{"fields":{}}',1,'2026-12-09T00:00:00Z')`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO outbox_sequence(project_id,last_sequence) VALUES('legacy',5)`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO outbox(project_id,sequence,event_id,event_type,collection_id,resource_id,record_version,created_at) VALUES('legacy',5,'a0c3cfd9-8abd-4c60-b3ed-d5dcb8c41f3e','record.created','items','r5',1,'2026-12-09T00:00:00Z')`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`DELETE FROM outbox`); err != nil {
		t.Fatal(err)
	} // schema-13 retention already pruned all rows
	if _, err := db.Exec(`INSERT INTO projects(id,slug,name,status,created_at) VALUES('partial','partial','Partial','active','2026-12-09T00:00:00Z')`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO collections(project_id,id,name,schema_json,schema_version,created_at) VALUES('partial','items','items','{"fields":{}}',1,'2026-12-09T00:00:00Z')`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO outbox_sequence(project_id,last_sequence) VALUES('partial',5)`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO projects(id,slug,name,status,created_at) VALUES('legacy-b','legacy-b','Legacy B','active','2026-12-09T00:00:00Z')`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO outbox_sequence(project_id,last_sequence) VALUES('legacy-b',5)`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO projects(id,slug,name,status,created_at) VALUES('missing-head','missing-head','Missing Head','active','2026-12-09T00:00:00Z')`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO projects(id,slug,name,status,created_at) VALUES('suffix','suffix','Suffix','active','2026-12-09T00:00:00Z')`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO collections(project_id,id,name,schema_json,schema_version,created_at) VALUES('suffix','items','items','{"fields":{}}',1,'2026-12-09T00:00:00Z')`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO outbox_sequence(project_id,last_sequence) VALUES('suffix',5)`); err != nil {
		t.Fatal(err)
	}
	for sequence, eventID := range map[int]string{3: "a2c3cfd9-8abd-4c60-b3ed-d5dcb8c41f3e", 4: "b2c3cfd9-8abd-4c60-b3ed-d5dcb8c41f3e", 5: "c2c3cfd9-8abd-4c60-b3ed-d5dcb8c41f3e"} {
		if _, err := db.Exec(`INSERT INTO outbox(project_id,sequence,event_id,event_type,collection_id,resource_id,record_version,created_at) VALUES('suffix',?,?,'record.created','items','r',1,'2026-12-09T00:00:00Z')`, sequence, eventID); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := db.Exec(`INSERT INTO collections(project_id,id,name,schema_json,schema_version,created_at) VALUES('missing-head','items','items','{"fields":{}}',1,'2026-12-09T00:00:00Z')`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO outbox_sequence(project_id,last_sequence) VALUES('missing-head',5)`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO outbox(project_id,sequence,event_id,event_type,collection_id,resource_id,record_version,created_at) VALUES('missing-head',4,'f0c3cfd9-8abd-4c60-b3ed-d5dcb8c41f3e','record.created','items','r4',1,'2026-12-09T00:00:00Z')`); err != nil {
		t.Fatal(err)
	}
	for sequence, eventID := range map[int]string{1: "d0c3cfd9-8abd-4c60-b3ed-d5dcb8c41f3e", 3: "e0c3cfd9-8abd-4c60-b3ed-d5dcb8c41f3e", 5: "c0c3cfd9-8abd-4c60-b3ed-d5dcb8c41f3e"} {
		if _, err := db.Exec(`INSERT INTO outbox(project_id,sequence,event_id,event_type,collection_id,resource_id,record_version,created_at) VALUES('partial',?,?,'record.created','items','r',1,'2026-12-09T00:00:00Z')`, sequence, eventID); err != nil {
			t.Fatal(err)
		}
	}
	if err := Migrate(context.Background(), db); err != nil {
		t.Fatal(err)
	}
	var pruned int64
	if err := db.QueryRow(`SELECT pruned_through FROM outbox_sequence WHERE project_id='legacy'`).Scan(&pruned); err != nil {
		t.Fatal(err)
	}
	if pruned != 5 {
		t.Fatalf("pruned_through = %d, want 5", pruned)
	}
	if err := db.QueryRow(`SELECT pruned_through FROM outbox_sequence WHERE project_id='partial'`).Scan(&pruned); err != nil {
		t.Fatal(err)
	}
	if pruned != 4 {
		t.Fatalf("partially pruned history watermark = %d, want 4 (highest gap)", pruned)
	}
	if err := db.QueryRow(`SELECT pruned_through FROM outbox_sequence WHERE project_id='suffix'`).Scan(&pruned); err != nil {
		t.Fatal(err)
	}
	if pruned != 2 {
		t.Fatalf("contiguous suffix floor=%d, want highest missing sequence 2", pruned)
	}
	scope, err := identity.NewServiceScope("migration-test", "legacy")
	if err != nil {
		t.Fatal(err)
	}
	repo := outbox.NewSQLiteRepository(dbx.New(db, dbx.SQLite))
	watermark, sequence, ok, err := repo.Watermark(context.Background(), scope)
	if err != nil || !ok || sequence != 5 {
		t.Fatalf("legacy watermark = %q %d %v %v", watermark, sequence, ok, err)
	}
	otherScope, err := identity.NewServiceScope("migration-test", "legacy-b")
	if err != nil {
		t.Fatal(err)
	}
	otherWatermark, _, otherOK, err := repo.Watermark(context.Background(), otherScope)
	if err != nil || !otherOK || watermark == otherWatermark {
		t.Fatalf("fully pruned projects share a watermark: %q %q %v", watermark, otherWatermark, err)
	}
	if got, err := repo.FindSequence(context.Background(), scope, watermark); err != nil || got != 5 {
		t.Fatalf("legacy watermark cursor = %d %v", got, err)
	}
	missingScope, err := identity.NewServiceScope("migration-test", "missing-head")
	if err != nil {
		t.Fatal(err)
	}
	missingID, missingSequence, missingOK, err := repo.Watermark(context.Background(), missingScope)
	if err != nil || !missingOK || missingSequence != 5 || missingID == "f0c3cfd9-8abd-4c60-b3ed-d5dcb8c41f3e" {
		t.Fatalf("missing-head watermark=%q %d %v %v", missingID, missingSequence, missingOK, err)
	}
	if got, err := repo.FindSequence(context.Background(), missingScope, missingID); err != nil || got != 5 {
		t.Fatalf("missing-head synthetic cursor=%d %v", got, err)
	}
	tx, err := dbx.New(db, dbx.SQLite).BeginTx(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := outbox.AppendRecordTx(context.Background(), tx, scope, "items", "new", outbox.EventRecordCreated, 1); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if got, err := repo.FindSequence(context.Background(), scope, watermark); err != nil || got != 5 {
		t.Fatalf("legacy watermark after append = %d %v", got, err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	db, err = Open(context.Background(), path)
	if err != nil {
		t.Fatal(err)
	}
	repo = outbox.NewSQLiteRepository(dbx.New(db, dbx.SQLite))
	if got, err := repo.FindSequence(context.Background(), scope, watermark); err != nil || got != 5 {
		t.Fatalf("legacy watermark after restart = %d %v", got, err)
	}
}

func TestRealtimeRetentionCorrectionUpgradesAppliedSchema14(t *testing.T) {
	db, err := Open(context.Background(), filepath.Join(t.TempDir(), "schema14.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	oldFS := fstest.MapFS{}
	entries, err := migrationFiles.ReadDir("migrations")
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		if len(entry.Name()) < 4 || entry.Name()[:4] > "0014" {
			continue
		}
		data, err := migrationFiles.ReadFile("migrations/" + entry.Name())
		if err != nil {
			t.Fatal(err)
		}
		oldFS["migrations/"+entry.Name()] = &fstest.MapFile{Data: data}
	}
	if err := migrate(context.Background(), db, oldFS); err != nil {
		t.Fatalf("create schema-14 baseline: %v", err)
	}
	if _, err := db.Exec(`INSERT INTO projects(id,slug,name,status,created_at) VALUES('schema14','schema14','Schema 14','active','2026-12-09T00:00:00Z')`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO collections(project_id,id,name,schema_json,schema_version,created_at) VALUES('schema14','items','items','{"fields":{}}',1,'2026-12-09T00:00:00Z')`); err != nil {
		t.Fatal(err)
	}
	legacyCursor := "7a3bb17b-9261-4fef-bf5f-8f2e86191dc0"
	if _, err := db.Exec(`INSERT INTO outbox_sequence(project_id,last_sequence,last_event_id) VALUES('schema14',5,?)`, legacyCursor); err != nil {
		t.Fatal(err)
	}
	for sequence, eventID := range map[int]string{3: "a1c3cfd9-8abd-4c60-b3ed-d5dcb8c41f3e", 4: "b1c3cfd9-8abd-4c60-b3ed-d5dcb8c41f3e", 5: "c1c3cfd9-8abd-4c60-b3ed-d5dcb8c41f3e"} {
		if _, err := db.Exec(`INSERT INTO outbox(project_id,sequence,event_id,event_type,collection_id,resource_id,record_version,created_at) VALUES('schema14',?,?,'record.created','items','r',1,'2026-12-09T00:00:00Z')`, sequence, eventID); err != nil {
			t.Fatal(err)
		}
	}
	if err := Migrate(context.Background(), db); err != nil {
		t.Fatalf("upgrade already-applied schema 14: %v", err)
	}
	if err := CheckMigrations(context.Background(), db); err != nil {
		t.Fatalf("check upgraded catalog: %v", err)
	}
	var floor int64
	if err := db.QueryRow(`SELECT pruned_through FROM outbox_sequence WHERE project_id='schema14'`).Scan(&floor); err != nil || floor != 2 {
		t.Fatalf("schema-14 contiguous suffix floor=%d err=%v, want 2", floor, err)
	}
	scope, err := identity.NewServiceScope("schema14-test", "schema14")
	if err != nil {
		t.Fatal(err)
	}
	repo := outbox.NewSQLiteRepository(dbx.New(db, dbx.SQLite))
	if sequence, err := repo.FindSequence(context.Background(), scope, legacyCursor); err != nil || sequence != 5 {
		t.Fatalf("preserved schema-14 synthetic cursor=%d err=%v", sequence, err)
	}
}
