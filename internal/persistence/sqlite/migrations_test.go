package sqlite

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"github.com/k18labs/nucleus/internal/identity"
	"github.com/k18labs/nucleus/internal/outbox"
	"github.com/k18labs/nucleus/internal/persistence/dbx"
)

func TestOpenConfiguresFileBackedSQLite(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "private", "nucleus.db")
	db, err := Open(ctx, dbPath)
	if err != nil {
		t.Fatalf("Open() error = %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })

	if got := db.Stats().MaxOpenConnections; got != 4 {
		t.Fatalf("MaxOpenConnections = %d, want 4", got)
	}
	connections := make([]*sql.Conn, 0, 4)
	for i := 0; i < 4; i++ {
		conn, err := db.Conn(ctx)
		if err != nil {
			t.Fatalf("Conn(%d) error = %v", i, err)
		}
		connections = append(connections, conn)
		assertPragmaInt(t, ctx, conn, "foreign_keys", 1)
		assertPragmaInt(t, ctx, conn, "busy_timeout", 5000)
	}
	for _, conn := range connections {
		if err := conn.Close(); err != nil {
			t.Fatalf("close connection: %v", err)
		}
	}
	assertPragmaText(t, ctx, db, "journal_mode", "wal")

	// Writable transactions must acquire SQLite's single-writer reservation at
	// BEGIN, before taking a read snapshot that would later need a lock upgrade.
	// This makes concurrent writers wait under busy_timeout instead of failing
	// with SQLITE_BUSY_SNAPSHOT after both read the same old snapshot.
	writes := dbx.New(db, dbx.SQLite)
	first, err := writes.BeginWriteTx(ctx)
	if err != nil {
		t.Fatalf("BeginWriteTx(first): %v", err)
	}
	defer first.Rollback()
	secondReady := make(chan *dbx.Tx, 1)
	secondErr := make(chan error, 1)
	go func() {
		tx, err := writes.BeginWriteTx(ctx)
		if err != nil {
			secondErr <- err
			return
		}
		secondReady <- tx
	}()
	select {
	case tx := <-secondReady:
		_ = tx.Rollback()
		t.Fatal("second SQLite write transaction bypassed the active writer lock")
	case err := <-secondErr:
		t.Fatalf("second BeginWriteTx failed instead of waiting: %v", err)
	case <-time.After(50 * time.Millisecond):
	}
	if err := first.Rollback(); err != nil {
		t.Fatalf("rollback first writer: %v", err)
	}
	select {
	case tx := <-secondReady:
		if err := tx.Rollback(); err != nil {
			t.Fatalf("rollback queued writer: %v", err)
		}
	case err := <-secondErr:
		t.Fatalf("queued BeginWriteTx after unlock: %v", err)
	case <-time.After(time.Second):
		t.Fatal("second SQLite writer did not proceed after release")
	}

	if runtime.GOOS != "windows" {
		if info, err := os.Stat(filepath.Dir(dbPath)); err != nil {
			t.Fatalf("Stat(parent) error = %v", err)
		} else if info.Mode().Perm() != 0o700 {
			t.Fatalf("parent permissions = %04o, want 0700", info.Mode().Perm())
		}
		if info, err := os.Stat(dbPath); err != nil {
			t.Fatalf("Stat(database) error = %v", err)
		} else if info.Mode().Perm() != 0o600 {
			t.Fatalf("database permissions = %04o, want 0600", info.Mode().Perm())
		}
	}
}

func TestOpenPreservesExistingParentDirectoryPermissions(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX directory permissions")
	}
	parent := filepath.Join(t.TempDir(), "caller-owned")
	if err := os.Mkdir(parent, 0o750); err != nil {
		t.Fatal(err)
	}
	dbPath := filepath.Join(parent, "nucleus.db")
	db, err := Open(context.Background(), dbPath)
	if err != nil {
		t.Fatalf("Open() error = %v", err)
	}
	defer db.Close()
	info, err := os.Stat(parent)
	if err != nil {
		t.Fatal(err)
	}
	if got := info.Mode().Perm(); got != 0o750 {
		t.Fatalf("existing parent permissions = %04o, want 0750", got)
	}
}

func TestOpenReadOnlyDoesNotCreateDatabase(t *testing.T) {
	path := filepath.Join(t.TempDir(), "missing.db")
	if db, err := OpenReadOnly(context.Background(), path); err == nil {
		_ = db.Close()
		t.Fatal("OpenReadOnly() succeeded for missing database")
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("database stat error = %v, want not-exist", err)
	}
}

func TestOpenReadOnlyRejectsWrites(t *testing.T) {
	path := filepath.Join(t.TempDir(), "existing.db")
	db, err := Open(context.Background(), path)
	if err != nil {
		t.Fatalf("Open() error = %v", err)
	}
	if err := db.Close(); err != nil {
		t.Fatalf("Close() error = %v", err)
	}
	if runtime.GOOS != "windows" {
		if err := os.Chmod(path, 0o640); err != nil {
			t.Fatalf("Chmod(database) error = %v", err)
		}
	}
	readOnly, err := OpenReadOnly(context.Background(), path)
	if err != nil {
		t.Fatalf("OpenReadOnly() error = %v", err)
	}
	defer readOnly.Close()
	if _, err := readOnly.Exec(`CREATE TABLE forbidden_write (id INTEGER)`); err == nil {
		t.Fatal("read-only database accepted a write")
	}
	if runtime.GOOS != "windows" {
		info, err := os.Stat(path)
		if err != nil {
			t.Fatalf("Stat(database) error = %v", err)
		}
		if got := info.Mode().Perm(); got != 0o640 {
			t.Fatalf("database permissions after read-only open = %04o, want 0640", got)
		}
	}
}

func TestOpenReadOnlyCanInspectLiveWALDatabase(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "live.db")
	writer, err := Open(ctx, path)
	if err != nil {
		t.Fatalf("Open() error = %v", err)
	}
	if err := Migrate(ctx, writer); err != nil {
		t.Fatalf("Migrate() error = %v", err)
	}
	defer writer.Close()
	reader, err := OpenReadOnly(ctx, path)
	if err != nil {
		t.Fatalf("OpenReadOnly() with live WAL writer error = %v", err)
	}
	defer reader.Close()
	var count int
	if err := reader.QueryRow(`SELECT count(*) FROM schema_migrations`).Scan(&count); err != nil {
		t.Fatalf("read schema_migrations: %v", err)
	}
	if count == 0 {
		t.Fatal("live WAL database reported no migrations")
	}
}

func TestOpenRejectsMemoryAndURIPaths(t *testing.T) {
	t.Parallel()
	for _, path := range []string{":memory:", "file:nucleus.db", "nucleus.db?mode=memory", "https://example.test/db"} {
		path := path
		t.Run(path, func(t *testing.T) {
			t.Parallel()
			if db, err := Open(context.Background(), path); err == nil {
				_ = db.Close()
				t.Fatalf("Open(%q) succeeded, want error", path)
			}
		})
	}
}

func TestValidateLocalPathRejectsWindowsNetworkNamespaces(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("Windows path syntax")
	}
	for _, path := range []string{
		`\\server\share\nucleus.db`,
		`//server/share/nucleus.db`,
		`\\?\UNC\server\share\nucleus.db`,
		`\\.\UNC\server\share\nucleus.db`,
	} {
		if err := validateLocalPath(path); err == nil {
			t.Errorf("validateLocalPath(%q) succeeded, want network path error", path)
		}
	}
}

func TestMigrateAppliesCoreSchemaAndIsIdempotent(t *testing.T) {
	t.Parallel()
	db := openDatabase(t)
	ctx := context.Background()
	if err := Migrate(ctx, db); err != nil {
		t.Fatalf("Migrate(first) error = %v", err)
	}
	if err := Migrate(ctx, db); err != nil {
		t.Fatalf("Migrate(second) error = %v", err)
	}

	var count int
	if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM schema_migrations`).Scan(&count); err != nil {
		t.Fatalf("count migrations: %v", err)
	}
	if count != 31 {
		t.Fatalf("migration count = %d, want 31", count)
	}
	for _, table := range []string{"outbox_sequence", "outbox", "record_tombstones", "outbox_legacy_delete_cutover", "outbox_replay_checkpoints", "outbox_replay_checkpoint_context"} {
		var present int
		if err := db.QueryRowContext(ctx, `SELECT count(*) FROM sqlite_master WHERE type='table' AND name=?`, table).Scan(&present); err != nil || present != 1 {
			t.Fatalf("migration 0013 table %s present=%d, err=%v", table, present, err)
		}
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO projects (id, slug, name, status, created_at) VALUES (?, ?, ?, ?, ?)`, "id", "core", "Core", "active", "2026-12-08T00:00:00Z"); err != nil {
		t.Fatalf("core projects schema unavailable: %v", err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO secrets(project_id,id,name,active_version,created_at,updated_at) VALUES('id','secret','token',1,'2026-12-10T00:00:00Z','2026-12-10T00:00:00Z')`); err != nil {
		t.Fatalf("secrets schema unavailable: %v", err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO secret_versions(project_id,secret_id,version,format_version,nonce,ciphertext,created_at) VALUES('id','secret',1,1,zeroblob(12),zeroblob(16),'2026-12-10T00:00:00Z')`); err != nil {
		t.Fatalf("secret versions schema unavailable: %v", err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO secret_key_wrappings(project_id,secret_id,version,key_id,nonce,wrapped_key,created_at) VALUES('id','secret',1,'key-1',zeroblob(12),zeroblob(48),'2026-12-10T00:00:00Z')`); err != nil {
		t.Fatalf("secret wrapping schema unavailable: %v", err)
	}
	if _, err := db.ExecContext(ctx, `UPDATE secret_versions SET ciphertext=zeroblob(16) WHERE project_id='id' AND secret_id='secret' AND version=1`); err == nil {
		t.Fatal("immutable secret version update was accepted")
	}
	if _, err := db.ExecContext(ctx, `UPDATE secret_key_wrappings SET wrapped_key=zeroblob(48) WHERE project_id='id' AND secret_id='secret' AND version=1`); err == nil {
		t.Fatal("immutable secret wrapping update was accepted")
	}
	hash := sha256.Sum256([]byte("single-use-secret"))
	if _, err := db.ExecContext(ctx, `INSERT INTO bootstrap_tokens (token_hash, created_at, expires_at, consumed_at) VALUES (?, ?, ?, NULL)`, hash[:], "2026-12-08T00:00:00Z", "2026-12-08T00:10:00Z"); err != nil {
		t.Fatalf("bootstrap token schema unavailable: %v", err)
	}
	rows, err := db.QueryContext(ctx, `PRAGMA table_info(bootstrap_tokens)`)
	if err != nil {
		t.Fatalf("inspect bootstrap token schema: %v", err)
	}
	defer rows.Close()
	columns := map[string]bool{}
	for rows.Next() {
		var cid, notNull, primaryKey int
		var name, columnType string
		var defaultValue any
		if err := rows.Scan(&cid, &name, &columnType, &notNull, &defaultValue, &primaryKey); err != nil {
			t.Fatalf("scan bootstrap token column: %v", err)
		}
		columns[name] = true
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("inspect bootstrap token schema rows: %v", err)
	}
	for _, name := range []string{"token_hash", "created_at", "expires_at", "consumed_at"} {
		if !columns[name] {
			t.Errorf("bootstrap_tokens missing %q", name)
		}
	}
	if len(columns) != 4 {
		t.Errorf("bootstrap_tokens columns = %v, want only hash and lifecycle timestamps", columns)
	}
	for _, forbidden := range []string{"token", "plaintext_token", "password"} {
		if columns[forbidden] {
			t.Errorf("bootstrap_tokens must not contain %q", forbidden)
		}
	}
}

func TestSecretsMigrationUpgradesOnlyCanonicalBuiltInRoles(t *testing.T) {
	ctx := t.Context()
	db := openDatabase(t)
	if err := migrate(ctx, db, migrationFSThrough(t, 23)); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO projects (id,slug,name,status,created_at) VALUES ('role-project','role-project','Role','active','2026-12-10T00:00:00Z')`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO roles(project_id,id,name,permissions_json,version) VALUES
		('role-project','owner','owner','["audit.read","bucket.create","bucket.read","collection.create","collection.read","membership.manage","object.create","object.delete","object.read","policy.manage","record.delete","record.read","record.write","user.manage"]',1),
		('role-project','custom','custom','["custom.permission"]',1)`); err != nil {
		t.Fatal(err)
	}
	if err := migrate(ctx, db, migrationFiles); err != nil {
		t.Fatal(err)
	}
	var ownerPermissions, customPermissions string
	if err := db.QueryRowContext(ctx, `SELECT permissions_json FROM roles WHERE project_id='role-project' AND name='owner'`).Scan(&ownerPermissions); err != nil || !strings.Contains(ownerPermissions, `"secret.manage"`) || !strings.Contains(ownerPermissions, `"function.manage"`) {
		t.Fatalf("legacy owner permissions not upgraded: %q, %v", ownerPermissions, err)
	}
	if err := db.QueryRowContext(ctx, `SELECT permissions_json FROM roles WHERE project_id='role-project' AND name='custom'`).Scan(&customPermissions); err != nil || customPermissions != `["custom.permission"]` {
		t.Fatalf("custom permissions changed: %q, %v", customPermissions, err)
	}
}

func TestReplayCheckpointMigrationRollbackRetriesWithOriginalSourceVersion(t *testing.T) {
	for _, sourceVersion := range []int{15, 16} {
		t.Run(fmt.Sprintf("source_schema_%d", sourceVersion), func(t *testing.T) {
			ctx := context.Background()
			db := openDatabase(t)
			if err := migrate(ctx, db, migrationFSThrough(t, sourceVersion)); err != nil {
				t.Fatalf("migrate to schema %d: %v", sourceVersion, err)
			}
			if _, err := db.ExecContext(ctx, `INSERT INTO projects(id,slug,name,status,created_at) VALUES('retry-project','retry-project','Retry','active','2026-12-09T00:00:00Z')`); err != nil {
				t.Fatal(err)
			}
			if _, err := db.ExecContext(ctx, `INSERT INTO collections(id,project_id,name,schema_json,schema_version,created_at) VALUES('retry-items','retry-project','items','{"fields":{}}',1,'2000-01-01T00:00:00Z')`); err != nil {
				t.Fatal(err)
			}
			if _, err := db.ExecContext(ctx, `INSERT INTO outbox_sequence(project_id,last_sequence,last_event_id) VALUES('retry-project',4,'retry-head')`); err != nil {
				t.Fatal(err)
			}
			if sourceVersion <= 15 {
				for sequence := 1; sequence <= 4; sequence++ {
					eventID := fmt.Sprintf("00000000-0000-4000-8000-%012d", sequence)
					if _, err := db.ExecContext(ctx, `INSERT INTO outbox(project_id,sequence,event_id,event_type,collection_id,resource_id,record_version,created_at) VALUES('retry-project',?,?, 'record.updated','retry-items','row',1,'2000-01-01T00:00:00.000000000Z')`, sequence, eventID); err != nil {
						t.Fatal(err)
					}
				}
			}
			if _, err := db.ExecContext(ctx, `CREATE TRIGGER inject_v19_failure BEFORE INSERT ON schema_migrations WHEN NEW.version=19 BEGIN SELECT RAISE(ABORT,'injected checkpoint migration failure'); END`); err != nil {
				t.Fatal(err)
			}
			if err := Migrate(ctx, db); err == nil {
				t.Fatal("Migrate succeeded despite injected version-19 failure")
			}
			var migrationCount, checkpointTableCount int
			if err := db.QueryRowContext(ctx, `SELECT count(*) FROM schema_migrations WHERE version=19`).Scan(&migrationCount); err != nil {
				t.Fatal(err)
			}
			if err := db.QueryRowContext(ctx, `SELECT count(*) FROM sqlite_master WHERE type='table' AND name='outbox_replay_checkpoints'`).Scan(&checkpointTableCount); err != nil {
				t.Fatal(err)
			}
			var highestVersion int
			if err := db.QueryRowContext(ctx, `SELECT max(version) FROM schema_migrations`).Scan(&highestVersion); err != nil {
				t.Fatal(err)
			}
			if migrationCount != 0 || checkpointTableCount != 0 || highestVersion != sourceVersion {
				t.Fatalf("failed migration left partial state: migration rows=%d checkpoint table=%d highest schema=%d; want source %d", migrationCount, checkpointTableCount, highestVersion, sourceVersion)
			}
			if _, err := db.ExecContext(ctx, `DROP TRIGGER inject_v19_failure`); err != nil {
				t.Fatal(err)
			}
			if err := Migrate(ctx, db); err != nil {
				t.Fatalf("retry migration: %v", err)
			}
			var recordedSource int
			if err := db.QueryRowContext(ctx, `SELECT source_schema_version FROM outbox_replay_checkpoint_context WHERE singleton=1`).Scan(&recordedSource); err != nil {
				t.Fatal(err)
			}
			var checkpointCount int
			if err := db.QueryRowContext(ctx, `SELECT count(*) FROM outbox_replay_checkpoints WHERE project_id='retry-project'`).Scan(&checkpointCount); err != nil {
				t.Fatal(err)
			}
			if recordedSource != sourceVersion {
				t.Fatalf("retry recorded source %d, want %d", recordedSource, sourceVersion)
			}
			if sourceVersion <= 15 {
				var checkpoint int64
				if err := db.QueryRowContext(ctx, `SELECT sequence FROM outbox_replay_checkpoints WHERE project_id='retry-project'`).Scan(&checkpoint); err != nil {
					t.Fatal(err)
				}
				if checkpoint != 4 || checkpointCount != 1 {
					t.Fatalf("schema-%d retry checkpoint=%d rows=%d, want head 4 and one row", sourceVersion, checkpoint, checkpointCount)
				}
			} else {
				var checkpoint int64
				if err := db.QueryRowContext(ctx, `SELECT sequence FROM outbox_replay_checkpoints WHERE project_id='retry-project'`).Scan(&checkpoint); err != nil {
					t.Fatal(err)
				}
				if checkpoint != 0 || checkpointCount != 1 {
					t.Fatalf("schema-%d retry checkpoint=%d rows=%d, want epoch floor 0 and one row", sourceVersion, checkpoint, checkpointCount)
				}
			}
		})
	}
}

func TestPreTombstoneMigrationCheckpointsProjectHeadIndependentOfEventType(t *testing.T) {
	ctx := context.Background()
	db := openDatabase(t)
	if err := migrate(ctx, db, migrationFSThrough(t, 15)); err != nil {
		t.Fatalf("migrate to pre-tombstone schema: %v", err)
	}
	for _, history := range []struct {
		project string
		op      string
	}{
		{"update-history", "record.updated"},
		{"delete-history", "record.deleted"},
	} {
		if _, err := db.ExecContext(ctx, `INSERT INTO projects(id,slug,name,status,created_at) VALUES(?,?,?,'active','2026-12-09T00:00:00Z')`, history.project, history.project, history.project); err != nil {
			t.Fatal(err)
		}
		if _, err := db.ExecContext(ctx, `INSERT INTO collections(id,project_id,name,schema_json,schema_version,created_at) VALUES(?,?,'items','{"fields":{}}',1,'2026-12-09T00:00:00Z')`, history.project+"-items", history.project); err != nil {
			t.Fatal(err)
		}
		if _, err := db.ExecContext(ctx, `INSERT INTO outbox_sequence(project_id,last_sequence,last_event_id) VALUES(?,3,'cursor-three')`, history.project); err != nil {
			t.Fatal(err)
		}
		for sequence, kind := range []string{"record.created", history.op, "record.updated"} {
			if _, err := db.ExecContext(ctx, `INSERT INTO outbox(project_id,sequence,event_id,event_type,collection_id,resource_id,record_version,created_at) VALUES(?,?,?,?,?,'private-row',1,'2026-12-09T00:00:00Z')`, history.project, sequence+1, fmt.Sprintf("%s-event-%d", history.project, sequence+1), kind, history.project+"-items"); err != nil {
				t.Fatal(err)
			}
		}
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO projects(id,slug,name,status,created_at) VALUES('empty-history','empty-history','Empty history','active','2026-12-09T00:00:00Z')`); err != nil {
		t.Fatal(err)
	}
	if err := Migrate(ctx, db); err != nil {
		t.Fatalf("upgrade populated pre-tombstone schema: %v", err)
	}
	var updateHead, deleteHead, emptyHead int64
	for project, target := range map[string]*int64{"update-history": &updateHead, "delete-history": &deleteHead, "empty-history": &emptyHead} {
		if err := db.QueryRowContext(ctx, `SELECT sequence FROM outbox_replay_checkpoints WHERE project_id=?`, project).Scan(target); err != nil {
			t.Fatal(err)
		}
	}
	if updateHead != 3 || deleteHead != updateHead || emptyHead != 0 {
		t.Fatalf("migration checkpoints depend on event type or omit empty projects: update=%d delete=%d empty=%d, want 3, 3, 0", updateHead, deleteHead, emptyHead)
	}
}

func TestSchema17MigrationBackfillsEveryProjectHead(t *testing.T) {
	ctx := context.Background()
	db := openDatabase(t)
	if err := migrate(ctx, db, migrationFSThrough(t, 17)); err != nil {
		t.Fatalf("migrate to schema 17: %v", err)
	}
	for _, project := range []string{"eventful-a", "eventful-b", "empty"} {
		if _, err := db.ExecContext(ctx, `INSERT INTO projects(id,slug,name,status,created_at) VALUES(?,?,?,'active','2026-12-09T00:00:00Z')`, project, project, project); err != nil {
			t.Fatal(err)
		}
	}
	for _, project := range []string{"eventful-a", "eventful-b"} {
		if _, err := db.ExecContext(ctx, `INSERT INTO collections(id,project_id,name,schema_json,schema_version,created_at) VALUES(?,?,'items','{"fields":{}}',1,'2000-01-01T00:00:00Z')`, project+"-items", project); err != nil {
			t.Fatal(err)
		}
	}
	for _, project := range []string{"eventful-a", "eventful-b"} {
		if _, err := db.ExecContext(ctx, `INSERT INTO outbox_sequence(project_id,last_sequence,last_event_id) VALUES(?,2,'event-head')`, project); err != nil {
			t.Fatal(err)
		}
		for sequence, eventID := range []string{"11111111-1111-4111-8111-111111111111", "22222222-2222-4222-8222-222222222222"} {
			if _, err := db.ExecContext(ctx, `INSERT INTO outbox(project_id,sequence,event_id,event_type,collection_id,resource_id,record_version,created_at) VALUES(?,?,?,'record.updated',?,'row',1,'2000-01-01T00:00:00.000000000Z')`, project, sequence+1, eventID, project+"-items"); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := Migrate(ctx, db); err != nil {
		t.Fatalf("upgrade existing schema 17: %v", err)
	}
	var count int
	if err := db.QueryRowContext(ctx, `SELECT count(*) FROM outbox_replay_checkpoints`).Scan(&count); err != nil {
		t.Fatal(err)
	}
	if count != 3 {
		t.Fatalf("schema-17 upgrade checkpoint rows=%d, want every project (3)", count)
	}
	var sourceVersion int
	if err := db.QueryRowContext(ctx, `SELECT source_schema_version FROM outbox_replay_checkpoint_context WHERE singleton=1`).Scan(&sourceVersion); err != nil || sourceVersion != 17 {
		t.Fatalf("schema-17 upgrade source version=%d, err=%v", sourceVersion, err)
	}
	for project, want := range map[string]int64{"eventful-a": 2, "eventful-b": 2, "empty": 0} {
		var got int64
		if err := db.QueryRowContext(ctx, `SELECT sequence FROM outbox_replay_checkpoints WHERE project_id=?`, project).Scan(&got); err != nil || got != want {
			t.Fatalf("schema-17 checkpoint %s=%d err=%v, want epoch sequence %d", project, got, err, want)
		}
	}
}

func TestSchema20RepairsCorruptedSchema19CheckpointsAndPreservesLaterReplay(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "schema19-corrupt.db")
	db, err := Open(ctx, dbPath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if err := migrate(ctx, db, migrationFSThrough(t, 15)); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO projects(id,slug,name,status,created_at) VALUES('old','old','Old','active','2026-12-09T00:00:00Z')`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO collections(id,project_id,name,schema_json,schema_version,created_at) VALUES('old-items','old','items','{"fields":{}}',1,'2026-12-09T00:00:00Z')`); err != nil {
		t.Fatal(err)
	}
	eventCreatedAt := "2026-12-09T00:00:00.000000000Z"
	insertEvents := func(project, collection string, start, end int) {
		t.Helper()
		for seq := start; seq <= end; seq++ {
			eventID := fmt.Sprintf("00000000-0000-4000-8000-%012d", seq)
			if _, err := db.ExecContext(ctx, `INSERT INTO outbox(project_id,sequence,event_id,event_type,collection_id,resource_id,record_version,created_at) VALUES(?,?,?,'record.updated',?,'row',1,?)`, project, seq, eventID, collection, eventCreatedAt); err != nil {
				t.Fatal(err)
			}
		}
		lastID := fmt.Sprintf("00000000-0000-4000-8000-%012d", end)
		if _, err := db.ExecContext(ctx, `INSERT INTO outbox_sequence(project_id,last_sequence,last_event_id) VALUES(?,?,?) ON CONFLICT(project_id) DO UPDATE SET last_sequence=excluded.last_sequence,last_event_id=excluded.last_event_id`, project, end, lastID); err != nil {
			t.Fatal(err)
		}
	}
	insertEvents("old", "old-items", 1, 5)
	if err := migrate(ctx, db, migrationFSThrough(t, 18)); err != nil {
		t.Fatal(err)
	}
	var schema18Applied string
	if err := db.QueryRowContext(ctx, `SELECT applied_at FROM schema_migrations WHERE version=18`).Scan(&schema18Applied); err != nil {
		t.Fatal(err)
	}
	eventCreatedAt = mustTimestampPlus(t, schema18Applied, time.Second)
	if _, err := db.ExecContext(ctx, `INSERT INTO projects(id,slug,name,status,created_at) VALUES('new','new','New','active',?)`, mustTimestampPlus(t, schema18Applied, time.Second)); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO collections(id,project_id,name,schema_json,schema_version,created_at) VALUES('new-items','new','items','{"fields":{}}',1,'2026-12-09T00:00:00Z')`); err != nil {
		t.Fatal(err)
	}
	insertEvents("old", "old-items", 6, 20)
	insertEvents("new", "new-items", 1, 2)
	if err := migrate(ctx, db, migrationFSThrough(t, 19)); err != nil {
		t.Fatal(err)
	}
	// Simulate the superseded migration-19 behavior on a database that already
	// applied schema 19, then reopen before the additive repair migration.
	if _, err := db.ExecContext(ctx, `UPDATE outbox_replay_checkpoint_context SET schema16_epoch_at='2026-12-09T00:00:00.000000000Z' WHERE singleton=1`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `UPDATE outbox_replay_checkpoints SET sequence=20 WHERE project_id='old'`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO outbox_replay_checkpoints(project_id,sequence) VALUES('new',2)`); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	db, err = Open(ctx, dbPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := migrate(ctx, db, migrationFSThrough(t, 20)); err != nil {
		t.Fatalf("apply additive schema-20 repair after reopen: %v", err)
	}
	var checkpoint int64
	if err := db.QueryRowContext(ctx, `SELECT sequence FROM outbox_replay_checkpoints WHERE project_id='old'`).Scan(&checkpoint); err != nil || checkpoint != 5 {
		t.Fatalf("existing schema-18 checkpoint=%d err=%v, want preserved migration boundary 5", checkpoint, err)
	}
	var newCheckpointCount int
	if err := db.QueryRowContext(ctx, `SELECT count(*) FROM outbox_replay_checkpoints WHERE project_id='new'`).Scan(&newCheckpointCount); err != nil || newCheckpointCount != 0 {
		t.Fatalf("new project's legacy checkpoint rows=%d err=%v, want none", newCheckpointCount, err)
	}
	newScope, err := identity.NewServiceScope("migration-test", "new")
	if err != nil {
		t.Fatal(err)
	}
	newFloor, newEvents, err := outbox.NewSQLiteRepository(dbx.New(db, dbx.SQLite)).ReadReplayPage(ctx, newScope, 0, 32)
	if err != nil || newFloor != 0 || len(newEvents) != 2 || newEvents[0].Sequence != 1 || newEvents[1].Sequence != 2 {
		t.Fatalf("new project's ordinary replay floor=%d events=%v err=%v, want sequences 1,2 without checkpoint", newFloor, sequences(newEvents), err)
	}
	scope, err := identity.NewServiceScope("migration-test", "old")
	if err != nil {
		t.Fatal(err)
	}
	pageFloor, events, err := outbox.NewSQLiteRepository(dbx.New(db, dbx.SQLite)).ReadReplayPage(ctx, scope, 12, 32)
	if err != nil {
		t.Fatal(err)
	}
	if pageFloor != 0 || len(events) != 8 || events[0].Sequence != 13 || events[len(events)-1].Sequence != 20 {
		t.Fatalf("post-checkpoint replay floor=%d events=%d first/last=%v, want sequences 13..20", pageFloor, len(events), sequences(events))
	}
}

func TestSchema20PreservesCorrectedSchema19Checkpoints(t *testing.T) {
	ctx := context.Background()
	db := openDatabase(t)
	if err := migrate(ctx, db, migrationFSThrough(t, 15)); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO projects(id,slug,name,status,created_at) VALUES('project','project','Project','active','2026-12-09T00:00:00Z')`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO outbox_sequence(project_id,last_sequence,last_event_id) VALUES('project',5,'00000000-0000-4000-8000-000000000005')`); err != nil {
		t.Fatal(err)
	}
	if err := migrate(ctx, db, migrationFSThrough(t, 18)); err != nil {
		t.Fatal(err)
	}
	var boundary int64
	if err := db.QueryRowContext(ctx, `SELECT sequence FROM outbox_replay_checkpoints WHERE project_id='project'`).Scan(&boundary); err != nil || boundary != 5 {
		t.Fatalf("schema-18 checkpoint=%d err=%v, want 5", boundary, err)
	}
	if err := migrate(ctx, db, migrationFSThrough(t, 19)); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `UPDATE outbox_sequence SET last_sequence=20,last_event_id='00000000-0000-4000-8000-000000000020' WHERE project_id='project'`); err != nil {
		t.Fatal(err)
	}
	if err := migrate(ctx, db, migrationFSThrough(t, 20)); err != nil {
		t.Fatal(err)
	}
	if err := db.QueryRowContext(ctx, `SELECT sequence FROM outbox_replay_checkpoints WHERE project_id='project'`).Scan(&boundary); err != nil || boundary != 5 {
		t.Fatalf("corrected schema-19 checkpoint=%d err=%v, want preserved boundary 5", boundary, err)
	}
}

func sequences(events []outbox.Event) []int64 {
	result := make([]int64, len(events))
	for i, event := range events {
		result[i] = event.Sequence
	}
	return result
}

func mustTimestampPlus(t *testing.T, value string, delta time.Duration) string {
	t.Helper()
	parsed, err := time.Parse(time.RFC3339Nano, value)
	if err != nil {
		t.Fatal(err)
	}
	return parsed.Add(delta).UTC().Format(time.RFC3339Nano)
}

func TestSchema16TombstoneUpgradeCheckpointsOnlyPreEpochHistory(t *testing.T) {
	ctx := context.Background()
	db := openDatabase(t)
	if err := migrate(ctx, db, migrationFSThrough(t, 16)); err != nil {
		t.Fatalf("migrate to schema 16: %v", err)
	}
	var epochText string
	if err := db.QueryRowContext(ctx, `SELECT applied_at FROM schema_migrations WHERE version=16`).Scan(&epochText); err != nil {
		t.Fatal(err)
	}
	epoch, err := time.Parse(time.RFC3339Nano, epochText)
	if err != nil {
		t.Fatal(err)
	}
	epochExact := epoch.UTC().Format("2006-01-02T15:04:05.000000000Z")
	epochAfter := epoch.Add(time.Nanosecond).UTC().Format("2006-01-02T15:04:05.000000000Z")
	if _, err := db.ExecContext(ctx, `INSERT INTO projects(id,slug,name,status,created_at) VALUES('schema16','schema16','Schema 16','active','2026-12-09T00:00:00Z')`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO collections(id,project_id,name,schema_json,schema_version,created_at) VALUES('schema16-items','schema16','items','{"fields":{}}',1,'2026-12-09T00:00:00Z')`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO outbox_sequence(project_id,last_sequence,last_event_id) VALUES('schema16',3,'33333333-3333-4333-8333-333333333333')`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO outbox(project_id,sequence,event_id,event_type,collection_id,resource_id,record_version,created_at) VALUES('schema16',1,'11111111-1111-4111-8111-111111111111','record.created','schema16-items','owned-row',1,'2000-01-01T00:00:00.000000000Z'),('schema16',2,'22222222-2222-4222-8222-222222222222','record.updated','schema16-items','owned-row',2,?),('schema16',3,'33333333-3333-4333-8333-333333333333','record.deleted','schema16-items','owned-row',2,?)`, epochExact, epochAfter); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO record_tombstones(project_id,collection_id,record_id,record_version,data_json,deleted_at) VALUES('schema16','schema16-items','owned-row',2,'{}',?)`, epochAfter); err != nil {
		t.Fatal(err)
	}
	if err := Migrate(ctx, db); err != nil {
		t.Fatalf("upgrade populated schema 16: %v", err)
	}
	var checkpoint int64
	if err := db.QueryRowContext(ctx, `SELECT sequence FROM outbox_replay_checkpoints WHERE project_id='schema16'`).Scan(&checkpoint); err != nil {
		t.Fatal(err)
	}
	if checkpoint != 2 {
		t.Fatalf("schema-16 checkpoint=%d, want inclusive epoch boundary 2 and post-epoch replay at 3", checkpoint)
	}
}

func TestStagedSchema15To16CheckpointIgnoresPrivateEventType(t *testing.T) {
	ctx := context.Background()
	db := openDatabase(t)
	if err := migrate(ctx, db, migrationFSThrough(t, 15)); err != nil {
		t.Fatalf("migrate to schema 15: %v", err)
	}
	for _, history := range []struct{ project, eventType string }{{"staged-update", "record.updated"}, {"staged-delete", "record.deleted"}} {
		if _, err := db.ExecContext(ctx, `INSERT INTO projects(id,slug,name,status,created_at) VALUES(?,?,?,'active','2000-01-01T00:00:00Z')`, history.project, history.project, history.project); err != nil {
			t.Fatal(err)
		}
		if _, err := db.ExecContext(ctx, `INSERT INTO collections(id,project_id,name,schema_json,schema_version,created_at) VALUES(?,?,'items','{"fields":{}}',1,'2000-01-01T00:00:00Z')`, history.project+"-items", history.project); err != nil {
			t.Fatal(err)
		}
		if _, err := db.ExecContext(ctx, `INSERT INTO outbox_sequence(project_id,last_sequence,last_event_id) VALUES(?,2,'22222222-2222-4222-8222-222222222222')`, history.project); err != nil {
			t.Fatal(err)
		}
		for sequence, eventType := range []string{"record.created", history.eventType} {
			eventID := []string{"11111111-1111-4111-8111-111111111111", "22222222-2222-4222-8222-222222222222"}[sequence]
			if _, err := db.ExecContext(ctx, `INSERT INTO outbox(project_id,sequence,event_id,event_type,collection_id,resource_id,record_version,created_at) VALUES(?,?,?,?,?,'private-row',1,'2000-01-01T00:00:00.000000000Z')`, history.project, sequence+1, eventID, eventType, history.project+"-items"); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := migrate(ctx, db, migrationFSThrough(t, 16)); err != nil {
		t.Fatalf("stage upgrade at schema 16: %v", err)
	}
	var epochText string
	if err := db.QueryRowContext(ctx, `SELECT applied_at FROM schema_migrations WHERE version=16`).Scan(&epochText); err != nil {
		t.Fatal(err)
	}
	epoch, err := time.Parse(time.RFC3339Nano, epochText)
	if err != nil {
		t.Fatal(err)
	}
	boundary := epoch.UTC().Format("2006-01-02T15:04:05.000000000Z")
	for _, project := range []string{"staged-update", "staged-delete"} {
		if _, err := db.ExecContext(ctx, `UPDATE outbox_sequence SET last_sequence=4,last_event_id='44444444-4444-4444-8444-444444444444' WHERE project_id=?`, project); err != nil {
			t.Fatal(err)
		}
		if _, err := db.ExecContext(ctx, `INSERT INTO outbox(project_id,sequence,event_id,event_type,collection_id,resource_id,record_version,created_at) VALUES(?,3,'33333333-3333-4333-8333-333333333333','record.updated',?,'boundary-row',1,?),(?,4,'44444444-4444-4444-8444-444444444444','record.created',?,'post-epoch-row',1,?)`, project, project+"-items", boundary, project, project+"-items", epoch.Add(time.Nanosecond).UTC().Format("2006-01-02T15:04:05.000000000Z")); err != nil {
			t.Fatal(err)
		}
	}
	if err := Migrate(ctx, db); err != nil {
		t.Fatalf("complete staged upgrade: %v", err)
	}
	var updateCheckpoint, deleteCheckpoint int64
	for project, target := range map[string]*int64{"staged-update": &updateCheckpoint, "staged-delete": &deleteCheckpoint} {
		if err := db.QueryRowContext(ctx, `SELECT sequence FROM outbox_replay_checkpoints WHERE project_id=?`, project).Scan(target); err != nil {
			t.Fatal(err)
		}
	}
	if updateCheckpoint != 3 || deleteCheckpoint != updateCheckpoint {
		t.Fatalf("staged schema-16 epoch depends on private event type: update=%d delete=%d, want both 3 (epoch inclusive, post-epoch seq4 replayed)", updateCheckpoint, deleteCheckpoint)
	}
}

func migrationFSThrough(t *testing.T, maxVersion int) fstest.MapFS {
	t.Helper()
	migrations, err := loadMigrations(migrationFiles)
	if err != nil {
		t.Fatal(err)
	}
	fs := make(fstest.MapFS)
	for _, migration := range migrations {
		if migration.version <= maxVersion {
			fs["migrations/"+migration.name] = &fstest.MapFile{Data: append([]byte(nil), migration.contents...)}
		}
	}
	return fs
}

func TestDatabaseMigrationEnforcesProjectCompositeKeys(t *testing.T) {
	ctx := context.Background()
	db := openDatabase(t)
	if err := Migrate(ctx, db); err != nil {
		t.Fatal(err)
	}
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := db.ExecContext(ctx, query, args...); err != nil {
			t.Fatal(err)
		}
	}
	reject := func(query string, args ...any) {
		t.Helper()
		if _, err := db.ExecContext(ctx, query, args...); err == nil {
			t.Fatalf("unexpected success for %q with %v", query, args)
		}
	}
	const insertProject = `INSERT INTO projects (id, slug, name, status, created_at) VALUES (?, ?, 'Project', 'active', '2026-12-09T00:00:00Z')`
	const insertCollection = `INSERT INTO collections (project_id, id, name, schema_json, schema_version, created_at) VALUES (?, ?, ?, '{"fields":{}}', 1, '2026-12-09T00:00:00.000000000Z')`
	const insertRecord = `INSERT INTO records (project_id, collection_id, id, data_json, version, created_at, updated_at) VALUES (?, ?, ?, '{}', 1, '2026-12-09T00:00:00.000000000Z', '2026-12-09T00:00:00.000000000Z')`
	const insertReference = `INSERT INTO record_references (project_id, source_id, field_name, target_collection_id, target_id) VALUES (?, ?, ?, ?, ?)`
	exec(insertProject, "a", "a")
	exec(insertProject, "b", "b")
	exec(insertCollection, "a", "shared", "items")
	exec(insertCollection, "b", "shared", "items")
	exec(insertCollection, "a", "only-a", "other")
	exec(insertCollection, "b", "only-b", "other")
	reject(insertCollection, "a", "shared", "different")
	reject(insertCollection, "a", "new", "items")
	reject(insertCollection, "missing", "new", "new")
	exec(insertRecord, "a", "shared", "shared")
	exec(insertRecord, "b", "shared", "shared")
	exec(insertRecord, "a", "only-a", "target-a")
	exec(insertRecord, "b", "only-b", "target-b")
	reject(insertRecord, "a", "only-a", "shared")
	reject(insertRecord, "b", "only-a", "cross-project")
	reject(insertReference, "b", "shared", "target", "only-a", "target-a")
	reject(insertReference, "b", "shared", "target", "shared", "target-b")
	reject(insertReference, "b", "target-a", "target", "only-b", "target-b")
	exec(insertReference, "b", "shared", "target", "only-b", "target-b")
	// Project deletion is intentionally fail-closed even without references;
	// only a future supported lifecycle may perform the cascade.
	reject("DELETE FROM projects WHERE id = ?", "b")
	var remaining, foreign int
	if err := db.QueryRow("SELECT count(*) FROM records WHERE project_id='b'").Scan(&remaining); err != nil || remaining != 2 {
		t.Errorf("project records after rejected deletion %d: %v", remaining, err)
	}
	if err := db.QueryRow("SELECT count(*) FROM records WHERE project_id='a'").Scan(&foreign); err != nil || foreign != 2 {
		t.Errorf("other project records %d: %v", foreign, err)
	}
}

func TestIdentityMigrationEnforcesTenantRelationsAndAuditAppendOnly(t *testing.T) {
	db := openDatabase(t)
	ctx := context.Background()
	if err := Migrate(ctx, db); err != nil {
		t.Fatalf("Migrate() error = %v", err)
	}
	for _, table := range []string{"operators", "users", "identities", "memberships", "roles", "sessions", "session_refresh_tokens", "api_keys", "challenges", "policies", "audit_events"} {
		var count int
		if err := db.QueryRowContext(ctx, `SELECT count(*) FROM sqlite_master WHERE type = 'table' AND name = ?`, table).Scan(&count); err != nil {
			t.Fatalf("inspect %s: %v", table, err)
		}
		if count != 1 {
			t.Errorf("table %s exists %d times, want once", table, count)
		}
	}
	for _, project := range []struct{ id, slug string }{{"project-a", "project-a"}, {"project-b", "project-b"}} {
		if _, err := db.ExecContext(ctx, `INSERT INTO projects(id, slug, name, status, created_at) VALUES (?, ?, ?, 'active', ?)`, project.id, project.slug, project.id, "2026-12-09T00:00:00Z"); err != nil {
			t.Fatalf("insert %s: %v", project.id, err)
		}
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO users(project_id,id,email_normalized,status,created_at) VALUES('project-a','user-a','user@example.test','active','2026-12-09T00:00:00Z')`); err != nil {
		t.Fatalf("insert project user: %v", err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO users(project_id,id,email_normalized,status,created_at) VALUES('project-a','user-duplicate','user@example.test','active','2026-12-09T00:00:00Z')`); err == nil {
		t.Fatal("duplicate normalized email in one project succeeded")
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO users(project_id,id,email_normalized,status,created_at) VALUES('project-b','user-b','user@example.test','active','2026-12-09T00:00:00Z')`); err != nil {
		t.Fatalf("same email in a different project failed: %v", err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO identities(project_id,id,user_id,provider,subject) VALUES('project-b','identity-b','user-a','oidc','subject-a')`); err == nil {
		t.Fatal("identity accepted a user from another project")
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO roles(project_id,id,name,permissions_json,version) VALUES('project-a','role-a','owner','[]',1)`); err != nil {
		t.Fatalf("insert role: %v", err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO memberships(project_id,principal_type,principal_id,role_id,created_at) VALUES('project-a','user','user-a','role-a','2026-12-09T00:00:00Z')`); err != nil {
		t.Fatalf("insert membership: %v", err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO memberships(project_id,principal_type,principal_id,role_id,created_at) VALUES('project-b','user','user-a','role-a','2026-12-09T00:00:00Z')`); err == nil {
		t.Fatal("membership accepted a role from another project")
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO memberships(project_id,principal_type,principal_id,role_id,created_at) VALUES('project-a','user','missing-user','role-a','2026-12-09T00:00:00Z')`); err == nil {
		t.Fatal("membership accepted a missing principal")
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO policies(project_id,id,resource_type,action,effect,expression_json,version,created_at) VALUES('project-a','policy-allow','record','record.read','allow','{"op":"true"}',1,'2026-12-09T00:00:00Z')`); err != nil {
		t.Fatalf("insert allow policy: %v", err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO policies(project_id,id,resource_type,action,effect,expression_json,version,created_at) VALUES('project-a','policy-deny','record','record.read','deny','{"op":"true"}',1,'2026-12-09T00:00:00Z')`); err != nil {
		t.Fatalf("insert deny policy: %v", err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO policies(project_id,id,resource_type,action,effect,expression_json,version,created_at) VALUES('project-a','policy-invalid','record','record.read','permit','{"op":"true"}',1,'2026-12-09T00:00:00Z')`); err == nil {
		t.Fatal("policy accepted unsupported effect")
	}
	accessHash := make([]byte, 32)
	refreshHash := make([]byte, 32)
	accessHash[0], refreshHash[0] = 1, 2
	if _, err := db.ExecContext(ctx, `INSERT INTO sessions(id,family_id,principal_type,principal_id,project_id,access_hash,refresh_hash,access_expires_at,expires_at,created_at) VALUES(?,?,?,?,?,?,?,?,?,?)`, "session-user-a", "family-a", "user", "user-a", "project-a", accessHash, refreshHash, "2026-12-09T00:15:00Z", "2027-01-08T00:00:00Z", "2026-12-09T00:00:00Z"); err != nil {
		t.Fatalf("insert project session: %v", err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO sessions(id,family_id,principal_type,principal_id,project_id,access_hash,refresh_hash,access_expires_at,expires_at,created_at) VALUES(?,?,?,?,?,?,?,?,?,?)`, "session-cross-project", "family-b", "user", "user-a", "project-b", bytes.Repeat([]byte{3}, 32), bytes.Repeat([]byte{4}, 32), "2026-12-09T00:15:00Z", "2027-01-08T00:00:00Z", "2026-12-09T00:00:00Z"); err == nil {
		t.Fatal("session accepted a user from another project")
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO sessions(id,family_id,principal_type,principal_id,project_id,access_hash,refresh_hash,access_expires_at,expires_at,created_at) VALUES(?,?,?,?,?,?,?,?,?,?)`, "session-operator-project", "family-c", "operator", "operator-a", "project-a", bytes.Repeat([]byte{5}, 32), bytes.Repeat([]byte{6}, 32), "2026-12-09T00:15:00Z", "2027-01-08T00:00:00Z", "2026-12-09T00:00:00Z"); err == nil {
		t.Fatal("operator session accepted a project scope")
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO audit_events(id,project_id,actor_type,actor_id,action,target_type,target_id,outcome,request_id,created_at) VALUES('event-a','project-a','user','user-a','record.read','record','record-a','success','request-a','2026-12-09T00:00:00Z')`); err != nil {
		t.Fatalf("insert audit event: %v", err)
	}
	if _, err := db.ExecContext(ctx, `UPDATE audit_events SET outcome = 'denied' WHERE id = 'event-a'`); err == nil {
		t.Fatal("audit event update succeeded")
	}
	if _, err := db.ExecContext(ctx, `DELETE FROM audit_events WHERE id = 'event-a'`); err == nil {
		t.Fatal("audit event deletion succeeded")
	}
	if _, err := db.ExecContext(ctx, `INSERT OR REPLACE INTO audit_events(id,project_id,actor_type,actor_id,action,target_type,target_id,outcome,request_id,created_at) VALUES('event-a','project-a','user','user-a','record.delete','record','record-a','success','request-b','2026-12-09T00:00:01Z')`); err == nil {
		t.Fatal("audit event replacement succeeded")
	}
}

func TestMigrateFailsClosedOnChecksumMismatchOrUnknownAppliedVersion(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name    string
		version int
		sum     []byte
	}{
		{name: "checksum mismatch", version: 1, sum: make([]byte, sha256.Size)},
		{name: "unknown applied version", version: 999, sum: make([]byte, sha256.Size)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db := openDatabase(t)
			ctx := context.Background()
			if _, err := db.ExecContext(ctx, `CREATE TABLE schema_migrations (version INTEGER PRIMARY KEY, checksum BLOB NOT NULL, applied_at TEXT NOT NULL)`); err != nil {
				t.Fatalf("create migration table: %v", err)
			}
			if _, err := db.ExecContext(ctx, `INSERT INTO schema_migrations(version, checksum, applied_at) VALUES (?, ?, ?)`, tc.version, tc.sum, "2026-12-08T00:00:00Z"); err != nil {
				t.Fatalf("seed migration: %v", err)
			}
			if err := Migrate(ctx, db); err == nil {
				t.Fatal("Migrate() succeeded, want fail-closed error")
			}
		})
	}
}

func TestLoadMigrationsOrdersNumericVersions(t *testing.T) {
	migrationFS := fstest.MapFS{
		"migrations/10_tenth.sql": &fstest.MapFile{Data: []byte("SELECT 10;")},
		"migrations/2_second.sql": &fstest.MapFile{Data: []byte("SELECT 2;")},
	}
	migrations, err := loadMigrations(migrationFS)
	if err != nil {
		t.Fatalf("loadMigrations() error = %v", err)
	}
	if len(migrations) != 2 || migrations[0].version != 2 || migrations[1].version != 10 {
		t.Fatalf("loadMigrations() versions = %#v, want [2 10]", migrations)
	}
}

func TestLoadMigrationsRejectsDuplicateNumericVersions(t *testing.T) {
	migrationFS := fstest.MapFS{
		"migrations/02_second.sql":   &fstest.MapFile{Data: []byte("SELECT 2;")},
		"migrations/2_duplicate.sql": &fstest.MapFile{Data: []byte("SELECT 2;")},
	}
	if _, err := loadMigrations(migrationFS); err == nil {
		t.Fatal("loadMigrations() succeeded, want duplicate version error")
	}
}

func TestMigrateAppliesNumericOrderAndStoresContentChecksums(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	db := openDatabase(t)
	secondSQL := []byte(`CREATE TABLE migration_order (version INTEGER NOT NULL); INSERT INTO migration_order(version) VALUES (2);`)
	tenthSQL := []byte(`INSERT INTO migration_order(version) VALUES (10);`)
	migrationFS := fstest.MapFS{
		"migrations/10_tenth.sql": {Data: tenthSQL},
		"migrations/2_second.sql": {Data: secondSQL},
	}
	if err := migrate(ctx, db, migrationFS); err != nil {
		t.Fatalf("migrate() error = %v", err)
	}

	rows, err := db.QueryContext(ctx, `SELECT version FROM migration_order ORDER BY rowid`)
	if err != nil {
		t.Fatalf("query migration order: %v", err)
	}
	defer rows.Close()
	var appliedOrder []int
	for rows.Next() {
		var version int
		if err := rows.Scan(&version); err != nil {
			t.Fatalf("scan migration order: %v", err)
		}
		appliedOrder = append(appliedOrder, version)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("query migration order rows: %v", err)
	}
	if len(appliedOrder) != 2 || appliedOrder[0] != 2 || appliedOrder[1] != 10 {
		t.Fatalf("applied migration order = %v, want [2 10]", appliedOrder)
	}

	expectedChecksums := map[int][sha256.Size]byte{
		2:  sha256.Sum256(secondSQL),
		10: sha256.Sum256(tenthSQL),
	}
	checksumRows, err := db.QueryContext(ctx, `SELECT version, checksum FROM schema_migrations ORDER BY version`)
	if err != nil {
		t.Fatalf("query migration checksums: %v", err)
	}
	defer checksumRows.Close()
	seen := 0
	for checksumRows.Next() {
		var version int
		var checksum []byte
		if err := checksumRows.Scan(&version, &checksum); err != nil {
			t.Fatalf("scan migration checksum: %v", err)
		}
		if want, ok := expectedChecksums[version]; !ok || !bytes.Equal(checksum, want[:]) {
			t.Errorf("stored checksum for version %d = %x, want SHA-256 of fixture contents", version, checksum)
		}
		seen++
	}
	if err := checksumRows.Err(); err != nil {
		t.Fatalf("query migration checksum rows: %v", err)
	}
	if seen != 2 {
		t.Fatalf("stored checksum count = %d, want 2", seen)
	}
}

func TestMigrateFailsWhenEarlierKnownVersionIsMissing(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	db := openDatabase(t)
	firstSQL := []byte(`CREATE TABLE first_migration (id INTEGER PRIMARY KEY);`)
	secondSQL := []byte(`CREATE TABLE second_migration (id INTEGER PRIMARY KEY);`)
	migrationFS := fstest.MapFS{
		"migrations/1_first.sql":  {Data: firstSQL},
		"migrations/2_second.sql": {Data: secondSQL},
	}
	if _, err := db.ExecContext(ctx, `CREATE TABLE schema_migrations (version INTEGER PRIMARY KEY, checksum BLOB NOT NULL, applied_at TEXT NOT NULL)`); err != nil {
		t.Fatalf("create migration table: %v", err)
	}
	secondChecksum := sha256.Sum256(secondSQL)
	if _, err := db.ExecContext(ctx, `INSERT INTO schema_migrations(version, checksum, applied_at) VALUES (?, ?, ?)`, 2, secondChecksum[:], "2026-12-08T00:00:00Z"); err != nil {
		t.Fatalf("seed later migration: %v", err)
	}
	if err := migrate(ctx, db, migrationFS); err == nil {
		t.Fatal("migrate() succeeded, want missing earlier migration error")
	}
}

func TestPlanMigrationsReadOnlyAndFailsOnCatalogDrift(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "plan.db")
	db, err := Open(ctx, dbPath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	migrations, err := loadMigrations(migrationFiles)
	if err != nil {
		t.Fatal(err)
	}
	pending, err := PlanMigrations(ctx, db)
	if err != nil || len(pending) != len(migrations) {
		t.Fatalf("plan on empty database returned %d migrations, error %v", len(pending), err)
	}
	var exists int
	if err := db.QueryRowContext(ctx, `SELECT count(*) FROM sqlite_master WHERE type='table' AND name='schema_migrations'`).Scan(&exists); err != nil || exists != 0 {
		t.Fatalf("plan created migration catalog: exists=%d err=%v", exists, err)
	}
	if err := Migrate(ctx, db); err != nil {
		t.Fatal(err)
	}
	readOnly, err := OpenReadOnly(ctx, dbPath)
	if err != nil {
		t.Fatal(err)
	}
	pendingReadOnly, err := PlanMigrations(ctx, readOnly)
	if err != nil || len(pendingReadOnly) != 0 {
		readOnly.Close()
		t.Fatalf("read-only plan pending=%v err=%v", pendingReadOnly, err)
	}
	if err := readOnly.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, "UPDATE schema_migrations SET checksum=? WHERE version=1", make([]byte, sha256.Size)); err != nil {
		t.Fatal(err)
	}
	if _, err := PlanMigrations(ctx, db); err == nil || !strings.Contains(err.Error(), "checksum mismatch") {
		t.Fatalf("plan accepted modified checksum: %v", err)
	}
}

func openDatabase(t *testing.T) *sql.DB {
	t.Helper()
	db, err := Open(context.Background(), filepath.Join(t.TempDir(), "nucleus.db"))
	if err != nil {
		t.Fatalf("Open() error = %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return db
}

type pragmaQuerier interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

func assertPragmaInt(t *testing.T, ctx context.Context, q pragmaQuerier, name string, want int) {
	t.Helper()
	var got int
	if err := q.QueryRowContext(ctx, "PRAGMA "+name).Scan(&got); err != nil {
		t.Fatalf("PRAGMA %s: %v", name, err)
	}
	if got != want {
		t.Fatalf("PRAGMA %s = %d, want %d", name, got, want)
	}
}

func assertPragmaText(t *testing.T, ctx context.Context, q pragmaQuerier, name, want string) {
	t.Helper()
	var got string
	if err := q.QueryRowContext(ctx, "PRAGMA "+name).Scan(&got); err != nil {
		t.Fatalf("PRAGMA %s: %v", name, err)
	}
	if got != want {
		t.Fatalf("PRAGMA %s = %q, want %q", name, got, want)
	}
}
