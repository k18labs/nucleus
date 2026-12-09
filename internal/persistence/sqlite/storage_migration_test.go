package sqlite

import (
	"crypto/sha256"
	"encoding/hex"
	"strings"
	"testing"

	sqlitedriver "modernc.org/sqlite"
	sqlite3 "modernc.org/sqlite/lib"
)

func TestStorageMigrationUpgradesV9AndRejectsChecksumChanges(t *testing.T) {
	db := openDatabase(t)
	ctx := t.Context()
	if err := migrate(ctx, db, migrationPrefix(t, "migrations/000[1-9]_*.sql")); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("INSERT INTO projects VALUES ('existing','existing','Existing','active','2000-01-01T00:00:00Z')"); err != nil {
		t.Fatal(err)
	}
	if err := Migrate(ctx, db); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("INSERT INTO buckets(project_id,id,name,quota_bytes,policy_version,created_at) VALUES ('existing','bucket','Files',10,1,'after')"); err != nil {
		t.Fatal(err)
	}
	if err := CheckMigrations(ctx, db); err != nil {
		t.Fatal(err)
	}
	var checksum []byte
	if err := db.QueryRow("SELECT checksum FROM schema_migrations WHERE version=10").Scan(&checksum); err != nil {
		t.Fatal(err)
	}
	const want = "692c0c4ab1c54958c623bcb07d2354e082e7f6d3c4d1ff5324e3ecf9f3ba242e"
	if actual := hex.EncodeToString(checksum); actual != want {
		t.Fatalf("migration 0010 checksum = %s, want %s", actual, want)
	}
	changed := sha256.Sum256(append(checksum, ' '))
	if _, err := db.Exec("UPDATE schema_migrations SET checksum=? WHERE version=10", changed[:]); err != nil {
		t.Fatal(err)
	}
	for _, err := range []error{CheckMigrations(ctx, db), Migrate(ctx, db)} {
		if err == nil || !strings.Contains(err.Error(), "applied migration 10 checksum mismatch") {
			t.Fatalf("changed migration checksum accepted: %v", err)
		}
	}
}

func TestStorageMigrationEnforcesCompositeForeignKeys(t *testing.T) {
	db := openDatabase(t)
	if err := Migrate(t.Context(), db); err != nil {
		t.Fatal(err)
	}
	for _, query := range []string{
		"INSERT INTO projects VALUES ('a','a','A','active','2000-01-01T00:00:00Z'), ('b','b','B','active','2000-01-01T00:00:00Z')",
		"INSERT INTO buckets(project_id,id,name,quota_bytes,policy_version,created_at) VALUES ('a','bucket','Files',10,1,'after')",
	} {
		if _, err := db.Exec(query); err != nil {
			t.Fatal(err)
		}
	}
	for _, query := range []string{
		"INSERT INTO buckets(project_id,id,name,quota_bytes,policy_version,created_at) VALUES ('missing','bucket','Files',10,1,'after')",
		"INSERT INTO objects(project_id,bucket_id,id,object_key,blob_id,size,digest,content_type,status,version,created_at) VALUES ('b','bucket','object','display','blob',1,zeroblob(32),'application/octet-stream','ready',1,'after')",
		"INSERT INTO uploads(project_id,bucket_id,id,expected_size,expires_at,state,created_at) VALUES ('b','bucket','upload',1,'later','reserved','before')",
	} {
		_, err := db.Exec(query)
		sqliteErr, ok := err.(*sqlitedriver.Error)
		if !ok || sqliteErr.Code() != sqlite3.SQLITE_CONSTRAINT_FOREIGNKEY {
			t.Fatalf("expected foreign key violation, got %v for %s", err, query)
		}
	}
}
