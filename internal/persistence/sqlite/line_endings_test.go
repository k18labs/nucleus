package sqlite

import (
	"bytes"
	"crypto/sha256"
	"strings"
	"testing"
)

func TestUpgradeInitialWindowsMigrationCatalog(t *testing.T) {
	db := openDatabase(t)
	ctx := t.Context()
	legacy := migrationPrefix(t, "migrations/000[1-5]_*.sql")
	for name, file := range legacy {
		if strings.Contains(name, "0004_") {
			continue
		} // Already pinned at this point in the roadmap.
		file.Data = bytes.ReplaceAll(file.Data, []byte("\n"), []byte("\r\n"))
	}
	if err := migrate(ctx, db, legacy); err != nil {
		t.Fatal(err)
	}
	if err := Migrate(ctx, db); err != nil {
		t.Fatal(err)
	}
	if err := CheckMigrations(ctx, db); err != nil {
		t.Fatal(err)
	}
	for _, version := range []int{1, 2, 3, 5} {
		var stored []byte
		if err := db.QueryRow("SELECT checksum FROM schema_migrations WHERE version=?", version).Scan(&stored); err != nil {
			t.Fatal(err)
		}
		changed := sha256.Sum256(append(bytes.Clone(stored), ' '))
		if _, err := db.Exec("UPDATE schema_migrations SET checksum=? WHERE version=?", changed[:], version); err != nil {
			t.Fatal(err)
		}
		if err := CheckMigrations(ctx, db); err == nil || !strings.Contains(err.Error(), "checksum mismatch") {
			t.Fatalf("version %d modified checksum accepted: %v", version, err)
		}
		if _, err := db.Exec("UPDATE schema_migrations SET checksum=? WHERE version=?", stored, version); err != nil {
			t.Fatal(err)
		}
	}
}
