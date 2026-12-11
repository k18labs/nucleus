package sqlite

import "testing"

func TestPolicyMigrationPreservesLegacyRowsAndEnforcesCollectionScope(t *testing.T) {
	ctx := t.Context()
	db := openDatabase(t)
	if err := migrate(ctx, db, migrationPrefix(t, "migrations/000[1-7]_*.sql")); err != nil {
		t.Fatal(err)
	}
	for _, stmt := range []string{
		"INSERT INTO projects VALUES ('p','first','First','active','2000-01-01T00:00:00Z'),('q','second','Second','active','2000-01-01T00:00:00Z')",
		"INSERT INTO collections VALUES ('p','c','notes','{\"fields\":{}}',1,'before')",
		`INSERT INTO policies VALUES ('p','all','record',NULL,'record.read','allow','{ "op": "true" }',7,'first'),
			('p','one','record','r','record.read','deny','{"op":"true"}',9,'second')`,
		"CREATE TEMP TABLE expected AS SELECT * FROM policies",
	} {
		if _, err := db.ExecContext(ctx, stmt); err != nil {
			t.Fatal(err)
		}
	}
	if err := Migrate(ctx, db); err != nil {
		t.Fatal(err)
	}
	if err := CheckMigrations(ctx, db); err != nil {
		t.Fatal(err)
	}
	var missing, count int
	if err := db.QueryRowContext(ctx, `SELECT (SELECT count(*) FROM (SELECT * FROM expected EXCEPT SELECT project_id,id,resource_type,resource_id,action,effect,expression_json,version,created_at FROM policies WHERE collection_id IS NULL)), (SELECT count(*) FROM policies WHERE resource_type='record')`).Scan(&missing, &count); err != nil || missing != 0 || count != 2 {
		t.Fatalf("preserved legacy policies: missing=%d, count=%d, err=%v", missing, count, err)
	}
	insert := `INSERT INTO policies(project_id,id,resource_type,action,effect,expression_json,version,created_at,collection_id)
		VALUES (?,'scoped','record','record.read','allow','{"op":"true"}',1,'now','c')`
	if _, err := db.ExecContext(ctx, insert, "p"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, insert, "q"); err == nil {
		t.Fatal("accepted collection from another project")
	}
	if _, err := db.ExecContext(ctx, "DELETE FROM collections WHERE project_id='p' AND id='c'"); err != nil {
		t.Fatal(err)
	}
	if err := db.QueryRowContext(ctx, "SELECT count(*) FROM policies WHERE resource_type='record'").Scan(&count); err != nil || count != 2 {
		t.Fatalf("cascade count=%d, err=%v", count, err)
	}
}
