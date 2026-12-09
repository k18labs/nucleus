package sqlite

import "testing"

func TestDiscoveryMigrationOnlyBackfillsKnownDefaults(t *testing.T) {
	db := openDatabase(t)
	ctx := t.Context()
	if err := migrate(ctx, db, migrationPrefix(t, "migrations/000[1-8]_*.sql")); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"created", "adopted", "custom", "older"} {
		if _, err := db.Exec("INSERT INTO projects VALUES (?,?,?,'active','2000-01-01T00:00:00Z')", id, id, id); err != nil {
			t.Fatal(err)
		}
		if id != "older" {
			action := "project.create"
			if id == "adopted" {
				action = "project.adopt"
			}
			_, err := db.Exec(`INSERT INTO audit_events(id,project_id,actor_type,actor_id,action,target_type,target_id,outcome,request_id,created_at)
				VALUES (?,NULL,'operator','first',?,'project',?,'success',?,'2026-01-01T00:00:00Z')`, id, action, id, id)
			if err != nil {
				t.Fatal(err)
			}
		}
	}
	if _, err := db.Exec(`INSERT INTO policies(project_id,id,resource_type,action,effect,expression_json,version,created_at)
		VALUES ('custom','legacy','collection','collection.read','deny','{"op":"true"}',7,'before')`); err != nil {
		t.Fatal(err)
	}
	if err := Migrate(ctx, db); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		id    string
		count int
	}{{"created", 1}, {"adopted", 1}, {"custom", 0}, {"older", 0}} {
		var count int
		if err := db.QueryRow("SELECT count(*) FROM policies WHERE project_id=? AND id='console-collection-read' AND action='collection.read' AND effect='allow'", tc.id).Scan(&count); err != nil || count != tc.count {
			t.Errorf("%s count=%d err=%v", tc.id, count, err)
		}
	}
	var preserved int
	if err := db.QueryRow("SELECT count(*) FROM policies WHERE project_id='custom' AND id='legacy' AND effect='deny' AND version=7 AND created_at='before'").Scan(&preserved); err != nil || preserved != 1 {
		t.Fatalf("legacy rule changed: %v", err)
	}
}
