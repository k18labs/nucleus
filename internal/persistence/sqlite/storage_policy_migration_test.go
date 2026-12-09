package sqlite

import (
	"encoding/hex"
	"testing"
)

func TestStoragePolicyUpgradeSeedsWildcardAndPreservesCustomRoles(t *testing.T) {
	db := openDatabase(t)
	ctx := t.Context()
	legacy := migrationPrefix(t, "migrations/000[1-9]_*.sql")
	for name, file := range migrationPrefix(t, "migrations/0010_*.sql") {
		legacy[name] = file
	}
	if err := migrate(ctx, db, legacy); err != nil {
		t.Fatal(err)
	}
	for _, stmt := range []string{
		"INSERT INTO projects VALUES ('p','p','p','active','2000-01-01T00:00:00Z'),('q','q','q','active','2000-01-01T00:00:00Z')",
		`INSERT INTO roles VALUES ('p','old','developer','["collection.read"]',2),('q','custom','developer','["unknown.permission"]',7)`,
		`INSERT INTO policies(project_id,id,resource_type,resource_id,action,effect,expression_json,version,created_at) VALUES ('p','old','bucket','one','bucket.read','deny','{"op":"true"}',1,'before')`,
	} {
		if _, err := db.Exec(stmt); err != nil {
			t.Fatal(err)
		}
	}
	if err := Migrate(ctx, db); err != nil {
		t.Fatal(err)
	}
	var count int
	if err := db.QueryRow("SELECT count(*) FROM policies WHERE resource_type='bucket' AND resource_id IS NULL AND effect='allow'").Scan(&count); err != nil || count != 4 {
		t.Fatal("wildcard seed", count, err)
	}
	var perms string
	var version int
	for _, row := range []struct {
		id, permissions string
		v               int
	}{{"old", `["bucket.read","collection.read"]`, 3}, {"custom", `["unknown.permission"]`, 7}} {
		if err := db.QueryRow("SELECT permissions_json,version FROM roles WHERE id=?", row.id).Scan(&perms, &version); err != nil || perms != row.permissions || version != row.v {
			t.Fatal(row.id, perms, version, err)
		}
	}
	var sum []byte
	if err := db.QueryRow("SELECT checksum FROM schema_migrations WHERE version=11").Scan(&sum); err != nil {
		t.Fatal(err)
	}
	const pinned = "59680637f319f1a9a3823416fce0939e8cfd0dcd731ec680cb6e70925a80e284"
	if hex.EncodeToString(sum) != pinned {
		t.Fatalf("migration 0011 checksum %x, want %s", sum, pinned)
	}
}

func TestGlobalUploadIDsMigrationChecksum(t *testing.T) {
	db := openDatabase(t)
	if err := Migrate(t.Context(), db); err != nil {
		t.Fatal(err)
	}
	var sum []byte
	if err := db.QueryRow("SELECT checksum FROM schema_migrations WHERE version=12").Scan(&sum); err != nil {
		t.Fatal(err)
	}
	if got := hex.EncodeToString(sum); got != "47369ae6a16eb656642084de6f6b49741a5f9075b806c125a418e94e79d21da0" {
		t.Fatal("migration 0012 checksum", got)
	}
}
