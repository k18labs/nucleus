package postgres

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"io/fs"
	"net/url"
	"strings"
	"sync"
	"testing"
	"testing/fstest"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/k18labs/nucleus/internal/persistence/testdb"
)

func TestMigrateConcurrentStartupAndRestart(t *testing.T) {
	const workers = 8
	dsn, err := url.Parse(testdb.PostgresDSN(t))
	if err != nil {
		t.Fatal("invalid fixture DSN")
	}
	params := dsn.Query()
	params.Set("default_transaction_isolation", "repeatable read")
	dsn.RawQuery = strings.ReplaceAll(params.Encode(), "+", "%20")
	ctx := t.Context()
	pools := make([]*sql.DB, workers)
	for i := range pools {
		db, err := Open(ctx, testConfig(dsn.String()))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = db.Close() })
		pools[i] = db
	}
	if err := CheckMigrations(ctx, pools[0]); err == nil {
		t.Fatal("an empty schema was reported current")
	}

	start := make(chan struct{})
	failures := make(chan error, workers)
	var running sync.WaitGroup
	for _, pool := range pools {
		running.Go(func() {
			<-start
			failures <- Migrate(ctx, pool)
		})
	}
	close(start)
	running.Wait()
	close(failures)
	for err := range failures {
		if err != nil {
			t.Fatalf("concurrent migration failed: %v", err)
		}
	}
	var version, count int
	var originalTime time.Time
	var stored []byte
	if err := pools[0].QueryRowContext(ctx, "SELECT version, checksum, applied_at FROM schema_migrations WHERE version = 20").Scan(&version, &stored, &originalTime); err != nil {
		t.Fatal(err)
	}
	baseline, err := migrationFiles.ReadFile("migrations/0020_baseline.sql")
	if err != nil {
		t.Fatal(err)
	}
	want := sha256.Sum256(baseline)
	const pinnedBaselineChecksum = "07511191b9f39cfd393c32f7255ec3ba1f02588419859b6b5bfd8254fcf3a0b3"
	if got := hex.EncodeToString(want[:]); got != pinnedBaselineChecksum {
		t.Fatalf("version 20 baseline checksum = %s, want %s", got, pinnedBaselineChecksum)
	}
	if version != 20 || !bytes.Equal(stored, want[:]) {
		t.Fatalf("catalog version = %d, checksum valid = %v", version, bytes.Equal(stored, want[:]))
	}
	for _, pool := range pools {
		if err := pool.Close(); err != nil {
			t.Fatal(err)
		}
	}
	reopened, err := Open(ctx, testConfig(dsn.String()))
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	if err := Migrate(ctx, reopened); err != nil {
		t.Fatal(err)
	}
	if err := CheckMigrations(ctx, reopened); err != nil {
		t.Fatal(err)
	}
	var appliedAt time.Time
	if err := reopened.QueryRowContext(ctx, "SELECT count(*), min(applied_at) FROM schema_migrations").Scan(&count, &appliedAt); err != nil {
		t.Fatal(err)
	}
	if count != 12 || !appliedAt.Equal(originalTime) {
		t.Fatalf("migration replay changed catalog: count = %d, want 12, timestamp unchanged = %v", count, appliedAt.Equal(originalTime))
	}
}

func TestMigrateWaitsForTransactionAdvisoryLock(t *testing.T) {
	db := testdb.OpenPostgres(t)
	ctx := t.Context()
	lock, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Rollback()
	if _, err := lock.ExecContext(ctx, "SELECT pg_catalog.pg_advisory_xact_lock($1)", migrationLockKey); err != nil {
		t.Fatal(err)
	}
	waitCtx, cancel := context.WithTimeout(ctx, 150*time.Millisecond)
	defer cancel()
	if err := Migrate(waitCtx, db); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("migration during lock returned %v; want deadline exceeded", err)
	}
	if err := lock.Rollback(); err != nil {
		t.Fatal(err)
	}
	var catalogExists bool
	if err := db.QueryRowContext(ctx, "SELECT to_regclass('schema_migrations') IS NOT NULL").Scan(&catalogExists); err != nil || catalogExists {
		t.Fatalf("blocked migration wrote catalog: exists = %v, error = %v", catalogExists, err)
	}
	if err := Migrate(ctx, db); err != nil {
		t.Fatal(err)
	}
}

func TestMigrateAlreadyCurrentDoesNotIssueDDL(t *testing.T) {
	ctx := t.Context()
	dsn, err := url.Parse(testdb.PostgresDSN(t))
	if err != nil {
		t.Fatal("invalid fixture DSN")
	}
	migrator, err := Open(ctx, testConfig(dsn.String()))
	if err != nil {
		t.Fatal(err)
	}
	defer migrator.Close()
	if err := Migrate(ctx, migrator); err != nil {
		t.Fatal(err)
	}

	params := dsn.Query()
	params.Set("default_transaction_read_only", "on")
	dsn.RawQuery = params.Encode()
	runtime, err := Open(ctx, testConfig(dsn.String()))
	if err != nil {
		t.Fatal(err)
	}
	defer runtime.Close()
	var mode string
	if err := runtime.QueryRowContext(ctx, "SHOW default_transaction_read_only").Scan(&mode); err != nil || mode != "on" {
		t.Fatalf("runtime fixture does not default to read-only transactions: %q, %v", mode, err)
	}
	if err := Migrate(ctx, runtime); err != nil {
		t.Fatalf("validating a current database unexpectedly needs write access: %v", err)
	}
}

func TestMigrateRejectsUnknownOrModifiedCatalogRows(t *testing.T) {
	for _, tc := range []struct{ name, statement, want string }{
		{"changed checksum", "UPDATE schema_migrations SET checksum = decode(repeat('ff', 32), 'hex') WHERE version = 20", "checksum mismatch"},
		{"unknown version", "INSERT INTO schema_migrations(version, checksum, applied_at) VALUES (999999, decode(repeat('00', 32), 'hex'), now())", "missing from this binary"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db := testdb.OpenPostgres(t)
			ctx := t.Context()
			if err := Migrate(ctx, db); err != nil {
				t.Fatal(err)
			}
			if _, err := db.ExecContext(ctx, tc.statement); err != nil {
				t.Fatal(err)
			}
			for _, run := range []func(context.Context, *sql.DB) error{Migrate, CheckMigrations} {
				if err := run(ctx, db); err == nil || !strings.Contains(err.Error(), tc.want) {
					t.Fatalf("catalog corruption was not rejected with %q: %v", tc.want, err)
				}
			}
		})
	}
}

func TestMigrateRollsBackCatalogAndPartialSchema(t *testing.T) {
	db := testdb.OpenPostgres(t)
	ctx := t.Context()
	const path = "migrations/0020_baseline.sql"
	broken := fstest.MapFS{path: &fstest.MapFile{Data: []byte("CREATE TABLE retry_marker (id integer); SELECT 1 / 0;")}}
	if err := migrate(ctx, db, broken); err == nil {
		t.Fatal("migration with a failing statement succeeded")
	}
	for _, table := range []string{"schema_migrations", "retry_marker"} {
		var exists bool
		if err := db.QueryRowContext(ctx, "SELECT to_regclass($1) IS NOT NULL", table).Scan(&exists); err != nil || exists {
			t.Fatalf("relation %s remained after rollback: exists = %v, error = %v", table, exists, err)
		}
	}
	retry := fstest.MapFS{path: &fstest.MapFile{Data: []byte("CREATE TABLE retry_marker (id integer);")}}
	if err := migrate(ctx, db, retry); err != nil {
		t.Fatalf("retry after rollback: %v", err)
	}
	if err := migrate(ctx, db, retry); err != nil {
		t.Fatalf("retry was not idempotent: %v", err)
	}
}

func TestBaselineAppliesProjectScopeAndAppendOnlyAudit(t *testing.T) {
	db := testdb.OpenPostgres(t)
	ctx := t.Context()
	if err := Migrate(ctx, db); err != nil {
		t.Fatal(err)
	}
	const first = "00000000-0000-4000-8000-000000000001"
	const second = "00000000-0000-4000-8000-000000000002"
	const collection = "00000000-0000-4000-8000-000000000003"
	var bucketRules int
	_, err := db.ExecContext(ctx, "INSERT INTO projects (id, slug, name, status, created_at) VALUES ($1, 'first', 'First', 'active', now()), ($2, 'second', 'Second', 'active', now())", first, second)
	if err != nil {
		t.Fatal(err)
	}
	if err := db.QueryRowContext(ctx, "SELECT count(*) FROM policies WHERE resource_type = 'bucket'").Scan(&bucketRules); err != nil || bucketRules != 4 {
		t.Fatalf("default bucket policies = %d, %v; want 4", bucketRules, err)
	}
	_, err = db.ExecContext(ctx, "INSERT INTO collections (project_id, id, name, schema_json, schema_version, created_at) VALUES ($1, $2, 'items', '{}', 1, now())", first, collection)
	if err != nil {
		t.Fatal(err)
	}
	_, err = db.ExecContext(ctx, "INSERT INTO records (project_id, collection_id, id, data_json, version, created_at, updated_at) VALUES ($1, $2, $3, '{}', 1, now(), now())", second, collection, collection)
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) || pgErr.Code != "23503" {
		t.Fatalf("cross-project record insert error = %v; want foreign key violation", err)
	}

	_, err = db.ExecContext(ctx, "INSERT INTO audit_events (id, action, target_type, target_id, outcome, request_id, created_at) VALUES ($1, 'init', 'project', 'first', 'success', 'request', now())", collection)
	if err != nil {
		t.Fatal(err)
	}
	for _, query := range []string{"UPDATE audit_events SET action = 'forged'", "DELETE FROM audit_events", "TRUNCATE audit_events"} {
		if _, err := db.ExecContext(ctx, query); err == nil {
			t.Fatalf("%s succeeded against append-only audit", query)
		}
	}
}

func TestProjectDeleteRequiresSupportedLifecycle(t *testing.T) {
	db := testdb.OpenPostgres(t)
	ctx := t.Context()
	if err := Migrate(ctx, db); err != nil {
		t.Fatal(err)
	}
	const projectID = "00000000-0000-4000-8000-000000000011"
	const collectionID = "00000000-0000-4000-8000-000000000012"
	if _, err := db.ExecContext(ctx, `INSERT INTO projects(id,slug,name,status,created_at)
		VALUES ($1,'guard-test','Guard test','active',now())`, projectID); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO collections(project_id,id,name,schema_json,schema_version,created_at)
		VALUES ($1,$2,'items','{}',1,now())`, projectID, collectionID); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO records(project_id,collection_id,id,data_json,version,created_at,updated_at)
		VALUES ($1,$2,$3,'{}',1,now(),now())`, projectID, collectionID, "00000000-0000-4000-8000-000000000013"); err != nil {
		t.Fatal(err)
	}
	_, err := db.ExecContext(ctx, "DELETE FROM projects WHERE id=$1", projectID)
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) || pgErr.Code != "55000" || !strings.Contains(pgErr.Message, "project deletion requires the supported lifecycle") {
		t.Fatalf("project deletion error = %v; want lifecycle trigger rejection", err)
	}
	var count int
	if err := db.QueryRowContext(ctx, "SELECT count(*) FROM records WHERE project_id=$1", projectID).Scan(&count); err != nil || count != 1 {
		t.Fatalf("records after rejected project deletion = %d, %v; want one", count, err)
	}
}

func TestProjectDeleteGuardUpgradesCurrentSchemaWithoutChangingEarlierChecksums(t *testing.T) {
	db := testdb.OpenPostgres(t)
	ctx := t.Context()
	all, err := loadMigrations(migrationFiles)
	if err != nil {
		t.Fatal(err)
	}
	if len(all) < 3 || all[len(all)-1].version != 31 || all[len(all)-2].version != 30 || all[len(all)-3].version != 29 {
		t.Fatalf("latest migration versions do not end in 29, 30, 31: %#v", all[len(all)-3:])
	}
	entries, err := fs.Glob(migrationFiles, "migrations/*.sql")
	if err != nil {
		t.Fatal(err)
	}
	legacy := fstest.MapFS{}
	for _, name := range entries {
		if name == "migrations/0030_restrict_project_delete.sql" || name == "migrations/0031_storage_delete_recovery.sql" {
			continue
		}
		contents, err := fs.ReadFile(migrationFiles, name)
		if err != nil {
			t.Fatal(err)
		}
		legacy[name] = &fstest.MapFile{Data: contents}
	}
	if err := migrate(ctx, db, legacy); err != nil {
		t.Fatal(err)
	}
	const projectID = "00000000-0000-4000-8000-000000000021"
	if _, err := db.ExecContext(ctx, `INSERT INTO projects(id,slug,name,status,created_at)
		VALUES($1,'guard-upgrade','Guard upgrade','active',now())`, projectID); err != nil {
		t.Fatal(err)
	}
	var checksum29 []byte
	if err := db.QueryRowContext(ctx, "SELECT checksum FROM schema_migrations WHERE version=29").Scan(&checksum29); err != nil {
		t.Fatal(err)
	}
	if err := Migrate(ctx, db); err != nil {
		t.Fatal(err)
	}
	var checksum29After []byte
	if err := db.QueryRowContext(ctx, "SELECT checksum FROM schema_migrations WHERE version=29").Scan(&checksum29After); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(checksum29, checksum29After) {
		t.Fatal("later migrations changed migration 0029 checksum")
	}
	_, err = db.ExecContext(ctx, "DELETE FROM projects WHERE id=$1", projectID)
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) || pgErr.Code != "55000" {
		t.Fatalf("upgraded project deletion error=%v; want lifecycle trigger rejection", err)
	}
	var count int
	if err := db.QueryRowContext(ctx, "SELECT count(*) FROM projects WHERE id=$1", projectID).Scan(&count); err != nil || count != 1 {
		t.Fatalf("upgraded project row count=%d, %v; want one", count, err)
	}
}

func TestBaselineMembershipAndBootstrapConstraints(t *testing.T) {
	db := testdb.OpenPostgres(t)
	ctx := t.Context()
	if err := Migrate(ctx, db); err != nil {
		t.Fatal(err)
	}

	const first = "00000000-0000-4000-8000-000000000001"
	const second = "00000000-0000-4000-8000-000000000002"
	const principal = "00000000-0000-4000-8000-000000000003"
	const role = "owner"
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := db.ExecContext(ctx, query, args...); err != nil {
			t.Fatal(err)
		}
	}

	var closed bool
	if err := db.QueryRowContext(ctx, "SELECT closed FROM bootstrap_enrollment WHERE id = 1").Scan(&closed); err != nil || closed {
		t.Fatalf("bootstrap enrollment starts closed = %v, %v; want false", closed, err)
	}
	exec("INSERT INTO operators (id, normalized_email, password_hash, status, created_at) VALUES ($1, 'op@example.test', 'hash', 'active', now())", principal)
	if err := db.QueryRowContext(ctx, "SELECT closed FROM bootstrap_enrollment WHERE id = 1").Scan(&closed); err != nil || !closed {
		t.Fatalf("bootstrap enrollment after operator is closed = %v, %v; want true", closed, err)
	}

	exec("INSERT INTO projects (id, slug, name, status, created_at) VALUES ($1, 'first', 'First', 'active', now()), ($2, 'second', 'Second', 'active', now())", first, second)
	exec("INSERT INTO roles (project_id, id, name, permissions_json, version) VALUES ($1, $2, 'reader', '[]', 1)", first, role)
	const insertUser = "INSERT INTO users (project_id, id, email_normalized, status, created_at) VALUES ($1, $2, 'user@example.test', 'active', now())"
	exec(insertUser, second, principal)
	const insertMembership = "INSERT INTO memberships (project_id, principal_type, principal_id, role_id, created_at) VALUES ($1, $2, $3, $4, now())"
	_, err := db.ExecContext(ctx, insertMembership, first, "user", principal, role)
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) || pgErr.Code != "23503" {
		t.Fatalf("cross-project user membership error = %v; want foreign key violation", err)
	}
	exec(insertUser, first, principal)
	exec(insertMembership, first, "user", principal, role)
	exec(insertMembership, first, "operator", principal, role)
	exec("DELETE FROM users WHERE project_id = $1 AND id = $2", first, principal)
	var types string
	if err := db.QueryRowContext(ctx, "SELECT string_agg(principal_type, ',') FROM memberships WHERE project_id = $1", first).Scan(&types); err != nil || types != "operator" {
		t.Fatalf("user deletion left membership types %q, %v; want operator only", types, err)
	}
}

func TestBaselineLocalStorageBindingIsAStandalonePostgresSingleton(t *testing.T) {
	db := testdb.OpenPostgres(t)
	ctx := t.Context()
	if err := Migrate(ctx, db); err != nil {
		t.Fatal(err)
	}
	var count int
	if err := db.QueryRowContext(ctx, "SELECT count(*) FROM local_storage_installation").Scan(&count); err != nil || count != 0 {
		t.Fatalf("migration prebound a local storage root: %d, %v", count, err)
	}
	const id = "00000000-0000-4000-8000-000000000001"
	const insert = "INSERT INTO local_storage_installation (slot, root_id) VALUES ($1, $2)"
	if _, err := db.ExecContext(ctx, insert, 1, id); err != nil {
		t.Fatal(err)
	}
	var kind string
	if err := db.QueryRowContext(ctx, "SELECT pg_typeof(root_id)::text FROM local_storage_installation WHERE slot=1").Scan(&kind); err != nil || kind != "uuid" {
		t.Fatalf("root identity type = %q, %v", kind, err)
	}
	for slot, code := range map[int]string{1: "23505", 2: "23514"} {
		_, err := db.ExecContext(ctx, insert, slot, id)
		var constraint *pgconn.PgError
		if !errors.As(err, &constraint) || constraint.Code != code {
			t.Errorf("insert another local storage root in slot %d: %v", slot, err)
		}
	}
}

func TestCheckMigrationsUsesOnlyCurrentSchemaCatalog(t *testing.T) {
	ctx := t.Context()
	other := testdb.OpenPostgres(t)
	if err := Migrate(ctx, other); err != nil {
		t.Fatal(err)
	}
	var otherSchema string
	if err := other.QueryRowContext(ctx, "SELECT current_schema()").Scan(&otherSchema); err != nil {
		t.Fatal(err)
	}

	dsn, err := url.Parse(testdb.PostgresDSN(t))
	if err != nil {
		t.Fatal("invalid fixture DSN")
	}
	params := dsn.Query()
	params.Set("search_path", params.Get("search_path")+","+otherSchema)
	dsn.RawQuery = params.Encode()
	app, err := Open(ctx, testConfig(dsn.String()))
	if err != nil {
		t.Fatal(err)
	}
	defer app.Close()

	err = CheckMigrations(ctx, app)
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) || pgErr.Code != "42P01" {
		t.Fatalf("check in the empty application schema returned %v; want undefined catalog", err)
	}
	if err := Migrate(ctx, app); err != nil {
		t.Fatal(err)
	}
	if err := CheckMigrations(ctx, app); err != nil {
		t.Fatal(err)
	}
	if err := CheckMigrations(ctx, other); err != nil {
		t.Fatal(err)
	}
}

func TestPlanMigrationsReadOnlyAndChecksums(t *testing.T) {
	ctx := t.Context()
	db := testdb.OpenPostgres(t)
	pending, err := PlanMigrations(ctx, db)
	if err != nil || len(pending) == 0 || pending[0] != "0020_baseline.sql" {
		t.Fatalf("plan empty database pending=%v err=%v", pending, err)
	}
	var exists bool
	if err := db.QueryRowContext(ctx, "SELECT to_regclass('schema_migrations') IS NOT NULL").Scan(&exists); err != nil || exists {
		t.Fatalf("plan created migration catalog: exists=%v err=%v", exists, err)
	}
	if err := Migrate(ctx, db); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, "DELETE FROM schema_migrations WHERE version=(SELECT max(version) FROM schema_migrations)"); err != nil {
		t.Fatal(err)
	}
	pending, err = PlanMigrations(ctx, db)
	if err != nil || len(pending) != 1 {
		t.Fatalf("plan one pending migration=%v err=%v", pending, err)
	}
	if _, err := db.ExecContext(ctx, "UPDATE schema_migrations SET checksum=decode(repeat('ff',32),'hex') WHERE version=20"); err != nil {
		t.Fatal(err)
	}
	if _, err := PlanMigrations(ctx, db); err == nil || !strings.Contains(err.Error(), "checksum mismatch") {
		t.Fatalf("plan accepted modified checksum: %v", err)
	}
}
