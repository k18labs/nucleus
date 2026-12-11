package core

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/k18labs/nucleus/internal/config"
	"github.com/k18labs/nucleus/internal/identity"
	"github.com/k18labs/nucleus/internal/persistence/postgres"
	"github.com/k18labs/nucleus/internal/persistence/sqlite"
	"github.com/k18labs/nucleus/internal/persistence/testdb"
	"github.com/k18labs/nucleus/internal/secrets"
)

func TestDatabaseLockConflictsAcrossProcessesAndReleases(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "data", "nucleus.db")
	lock, err := AcquireDatabaseLock(dbPath)
	if err != nil {
		t.Fatalf("AcquireDatabaseLock() error = %v", err)
	}

	runHelper := func() ([]byte, error) {
		cmd := exec.Command(os.Args[0], "-test.run=^TestDatabaseLockHelper$")
		cmd.Env = append(os.Environ(), "NUCLEUS_LOCK_HELPER=1", "NUCLEUS_LOCK_PATH="+dbPath)
		return cmd.CombinedOutput()
	}
	output, err := runHelper()
	if err == nil {
		t.Fatalf("second process acquired active database lock; output=%s", output)
	}
	if !strings.Contains(string(output), "already in use") {
		t.Fatalf("lock conflict output = %q, want actionable conflict", output)
	}
	if err := lock.Close(); err != nil {
		t.Fatalf("lock.Close() error = %v", err)
	}
	if output, err := runHelper(); err != nil {
		t.Fatalf("process could not acquire released lock: %v; output=%s", err, output)
	}
}

func TestDatabaseLockCanonicalizesMissingNestedPathUnderSymlink(t *testing.T) {
	root := t.TempDir()
	real := filepath.Join(root, "real")
	alias := filepath.Join(root, "alias")
	if err := os.Mkdir(real, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(real, alias); err != nil {
		t.Skipf("directory symlinks unavailable: %v", err)
	}
	viaAlias := filepath.Join(alias, "new", "nested", "nucleus.db")
	viaReal := filepath.Join(real, "new", "nested", "nucleus.db")
	canonicalAlias, err := canonicalDatabasePath(viaAlias)
	if err != nil {
		t.Fatalf("canonicalDatabasePath(alias path) error = %v", err)
	}
	canonicalReal, err := canonicalDatabasePath(viaReal)
	if err != nil {
		t.Fatalf("canonicalDatabasePath(real path) error = %v", err)
	}
	if canonicalAlias != canonicalReal {
		t.Fatalf("canonical paths differ: alias %q, real %q", canonicalAlias, canonicalReal)
	}
	lock, err := AcquireDatabaseLock(viaAlias)
	if err != nil {
		t.Fatalf("AcquireDatabaseLock(alias path) error = %v", err)
	}
	defer lock.Close()
	second, err := AcquireDatabaseLock(viaReal)
	if err == nil {
		_ = second.Close()
		t.Fatal("AcquireDatabaseLock(real path) succeeded while alias path is locked")
	}
	if !strings.Contains(err.Error(), "already in use") {
		t.Fatalf("AcquireDatabaseLock(real path) error = %v, want lock conflict", err)
	}
}

func TestDatabaseLockHelper(t *testing.T) {
	if os.Getenv("NUCLEUS_LOCK_HELPER") != "1" {
		return
	}
	lock, err := AcquireDatabaseLock(os.Getenv("NUCLEUS_LOCK_PATH"))
	if err != nil {
		t.Fatal(err)
	}
	if err := lock.Close(); err != nil {
		t.Fatal(err)
	}
}

func TestStartRejectsNonLoopbackWithoutCreatingDatabase(t *testing.T) {
	cfg := testConfig(t)
	cfg.Server.Listen = "0.0.0.0:0"
	if _, err := Start(context.Background(), cfg, discardLogger()); err == nil {
		t.Fatal("Start() succeeded for non-loopback listener")
	}
	if _, err := os.Stat(cfg.Database.Path); !os.IsNotExist(err) {
		t.Fatalf("database stat error = %v, want database untouched", err)
	}
}

func TestStartRejectsMissingKeyringBeforeDatabaseMutation(t *testing.T) {
	cfg := testConfig(t)
	if err := os.Remove(cfg.Security.KeyFile); err != nil {
		t.Fatal(err)
	}
	if _, err := Start(context.Background(), cfg, discardLogger()); err == nil {
		t.Fatal("Start() succeeded without the installation keyring")
	}
	if _, err := os.Stat(cfg.Database.Path); !os.IsNotExist(err) {
		t.Fatalf("database was created before keyring validation: %v", err)
	}
}

func TestAppServesOnlyHealthAndCancellationReleasesResources(t *testing.T) {
	cfg := testConfig(t)
	app, err := Start(context.Background(), cfg, discardLogger())
	if err != nil {
		t.Fatalf("Start() error = %v", err)
	}
	serveCtx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- app.Serve(serveCtx) }()

	client := &http.Client{Timeout: 2 * time.Second}
	baseURL := "http://" + app.Addr().String()
	for _, path := range []string{"/health/live", "/health/ready"} {
		response, err := client.Get(baseURL + path)
		if err != nil {
			t.Fatalf("GET %s error = %v", path, err)
		}
		body, readErr := io.ReadAll(response.Body)
		_ = response.Body.Close()
		if readErr != nil {
			t.Fatalf("GET %s body error = %v", path, readErr)
		}
		if response.StatusCode != http.StatusOK || string(body) != "ok\n" {
			t.Fatalf("GET %s = %d %q, want 200 ok", path, response.StatusCode, body)
		}
	}
	response, err := client.Get(baseURL + "/projects")
	if err != nil {
		t.Fatalf("GET /projects error = %v", err)
	}
	_ = response.Body.Close()
	if response.StatusCode != http.StatusNotFound {
		t.Fatalf("GET /projects status = %d, want 404", response.StatusCode)
	}

	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Serve() after cancellation error = %v", err)
		}
	case <-time.After(7 * time.Second):
		t.Fatal("Serve() did not complete within bounded shutdown window")
	}

	restarted, err := Start(context.Background(), cfg, discardLogger())
	if err != nil {
		t.Fatalf("Start() after cancellation error = %v", err)
	}
	if err := restarted.Close(); err != nil {
		t.Fatalf("restarted.Close() error = %v", err)
	}
}

func TestShutdownReadinessAndRequestAdmission(t *testing.T) {
	cfg := testConfig(t)
	app, err := Start(t.Context(), cfg, discardLogger())
	if err != nil {
		t.Fatalf("Start() error = %v", err)
	}
	if err := app.Close(); err != nil {
		t.Fatalf("Close() error = %v", err)
	}
	for _, tc := range []struct {
		path       string
		wantStatus int
	}{
		{path: "/health/ready", wantStatus: http.StatusServiceUnavailable},
		{path: "/health/live", wantStatus: http.StatusOK},
		{path: "/v1/auth/session", wantStatus: http.StatusServiceUnavailable},
	} {
		t.Run(tc.path, func(t *testing.T) {
			request := httptest.NewRequest(http.MethodGet, tc.path, nil)
			response := httptest.NewRecorder()
			app.server.Handler.ServeHTTP(response, request)
			if response.Code != tc.wantStatus {
				t.Fatalf("handler status = %d, want %d", response.Code, tc.wantStatus)
			}
		})
	}
}

func TestStartFailureReleasesDatabaseLock(t *testing.T) {
	cfg := testConfig(t)
	occupied, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("Listen() fixture error = %v", err)
	}
	cfg.Server.Listen = occupied.Addr().String()
	if _, err := Start(context.Background(), cfg, discardLogger()); err == nil {
		t.Fatal("Start() succeeded on occupied listener")
	}
	if err := occupied.Close(); err != nil {
		t.Fatalf("occupied.Close() error = %v", err)
	}
	app, err := Start(context.Background(), cfg, discardLogger())
	if err != nil {
		t.Fatalf("Start() after failed start error = %v", err)
	}
	if err := app.Close(); err != nil {
		t.Fatalf("app.Close() error = %v", err)
	}
}

func TestApplicationRestartPreservesProjectState(t *testing.T) {
	ctx := context.Background()
	cfg := testConfig(t)
	app, err := Start(ctx, cfg, discardLogger())
	if err != nil {
		t.Fatalf("Start() error = %v", err)
	}
	created, err := app.Projects().Create(ctx, "Restart Project", "restart-project")
	if err != nil {
		t.Fatalf("Create() error = %v", err)
	}
	if err := app.Close(); err != nil {
		t.Fatalf("Close() error = %v", err)
	}

	app, err = Start(ctx, cfg, discardLogger())
	if err != nil {
		t.Fatalf("Start(restart) error = %v", err)
	}
	defer app.Close()
	got, err := app.Projects().Get(ctx, created.ID)
	if err != nil {
		t.Fatalf("Get() after restart error = %v", err)
	}
	if got != created {
		t.Fatalf("Get() after restart = %#v, want %#v", got, created)
	}
}

func TestConfiguredDatabaseStartupAndHealth(t *testing.T) {
	for _, engine := range []string{"sqlite", "postgres"} {
		t.Run(engine, func(t *testing.T) {
			cfg := testConfig(t)
			checkMigrations := sqlite.CheckMigrations
			if engine == "postgres" {
				cfg = postgresAppConfig(t, 2)
				checkMigrations = postgres.CheckMigrations
			}
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			app, err := Start(ctx, cfg, discardLogger())
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = app.Close() })
			if err := checkMigrations(ctx, app.db); err != nil {
				t.Fatalf("startup did not apply the %s migration catalog: %v", engine, err)
			}
			project, err := app.Projects().Create(ctx, "Restart Project", "restart-project")
			if err != nil {
				t.Fatal(err)
			}
			served := make(chan error, 1)
			go func() { served <- app.Serve(ctx) }()
			client := &http.Client{Timeout: 3 * time.Second}
			for _, path := range []string{"/health/live", "/health/ready"} {
				response, err := client.Get("http://" + app.Addr().String() + path)
				if err != nil {
					t.Fatal(err)
				}
				body, err := io.ReadAll(response.Body)
				_ = response.Body.Close()
				if err != nil || response.StatusCode != http.StatusOK || string(body) != "ok\n" {
					t.Fatalf("%s = %d, %q, %v", path, response.StatusCode, body, err)
				}
			}
			cancel()
			select {
			case err := <-served:
				if err != nil {
					t.Fatal(err)
				}
			case <-time.After(7 * time.Second):
				t.Fatal("serve did not stop")
			}
			restarted, err := Start(t.Context(), cfg, discardLogger())
			if err != nil {
				t.Fatal(err)
			}
			defer restarted.Close()
			if got, err := restarted.Projects().Get(t.Context(), project.ID); err != nil || got != project {
				t.Fatalf("project after restart = %+v, %v", got, err)
			}
		})
	}
}

func TestPostgresAppLockIsSharedAcrossLocalStoragePaths(t *testing.T) {
	cfg := postgresAppConfig(t, 2)
	app, err := Start(t.Context(), cfg, discardLogger())
	if err != nil {
		t.Fatal(err)
	}
	defer app.Close()
	other := cfg
	other.Storage.Path = filepath.Join(t.TempDir(), "other-objects")
	if second, err := Start(t.Context(), other, discardLogger()); err == nil {
		_ = second.Close()
		t.Fatal("the same PostgreSQL schema accepted a second server with a different blob path")
	} else if !strings.Contains(err.Error(), "already in use") {
		t.Fatalf("second startup returned %v", err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	if err := postgres.Migrate(ctx, app.db); err != nil {
		t.Fatalf("app lock blocked the separate migrator: %v", err)
	}
	if got := app.db.Stats().MaxOpenConnections; got != 2 {
		t.Fatalf("configured max connections = %d, want 2", got)
	}
	separateSchema, err := Start(t.Context(), postgresAppConfig(t, 2), discardLogger())
	if err != nil {
		t.Fatalf("the same PostgreSQL database could not serve another schema: %v", err)
	}
	if err := separateSchema.Close(); err != nil {
		t.Fatal(err)
	}
	if err := app.Close(); err != nil {
		t.Fatal(err)
	}
	if wrong, err := Start(t.Context(), other, discardLogger()); err == nil {
		_ = wrong.Close()
		t.Error("the migrated installation accepted a different root after shutdown")
	} else if !strings.Contains(err.Error(), "different local storage root") {
		t.Errorf("wrong root returned %v", err)
	}
	// Moving the actual root preserves its identity and allows startup again.
	moved := cfg
	moved.Storage.Path = cfg.Storage.Path + "-moved"
	if err := os.Rename(cfg.Storage.Path, moved.Storage.Path); err != nil {
		t.Fatal(err)
	}
	second, err := Start(t.Context(), moved, discardLogger())
	if err != nil {
		t.Fatalf("could not start with the same root at its new path: %v", err)
	}
	defer second.Close()
}

func TestPostgresTakeoverWithAnotherRootPreservesInFlightUpload(t *testing.T) {
	cfg := postgresAppConfig(t, 2)
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	app, err := Start(ctx, cfg, discardLogger())
	if err != nil {
		t.Fatal(err)
	}
	defer app.Close()
	control, err := postgres.Open(ctx, cfg.Database.PostgresConfig())
	if err != nil {
		t.Fatal(err)
	}
	defer control.Close()

	project, err := app.Projects().Create(ctx, "Upload project", "upload-project")
	if err != nil {
		t.Fatal(err)
	}
	principal, err := identity.NewPrincipal("test-operator", identity.PrincipalOperator)
	if err != nil {
		t.Fatal(err)
	}
	scope, err := identity.NewProjectScope(principal, project.ID, "owner", []string{"bucket.create", "object.create"})
	if err != nil {
		t.Fatal(err)
	}
	bucket, err := app.storage.CreateBucket(ctx, scope, "takeover")
	if err != nil {
		t.Fatal(err)
	}
	upload, err := app.storage.CreateUpload(ctx, scope, bucket.ID, 4)
	if err != nil {
		t.Fatal(err)
	}
	reader, writer := io.Pipe()
	defer reader.Close()
	defer writer.Close()
	started, finished := make(chan struct{}), make(chan error, 1)
	go func() {
		_, err := app.storage.CompleteUpload(ctx, scope, bucket.ID, upload.ID, "in-flight", nil, &notifyingUploadReader{Reader: reader, started: started})
		finished <- err
	}()
	select {
	case <-started:
	case err := <-finished:
		t.Fatalf("upload stopped before reading its stream: %v", err)
	case <-ctx.Done():
		t.Fatal("upload never started streaming")
	}

	var pid int
	if err := app.postgresLock.conn.QueryRowContext(ctx, "SELECT pg_catalog.pg_backend_pid()").Scan(&pid); err != nil {
		t.Fatal(err)
	}
	var terminated bool
	if err := control.QueryRowContext(ctx, "SELECT pg_catalog.pg_terminate_backend($1, 5000)", pid).Scan(&terminated); err != nil || !terminated {
		t.Fatalf("could not terminate the fixture's storage lock: %v", err)
	}
	other := cfg
	other.Storage.Path = filepath.Join(t.TempDir(), "other-objects")
	if replacement, err := Start(ctx, other, discardLogger()); err == nil {
		defer replacement.Close()
		t.Error("a replacement with a different root started during an in-flight upload")
	} else if !strings.Contains(err.Error(), "different local storage root") {
		t.Errorf("replacement did not reject the different local storage root: %v", err)
	}
	var state string
	if err := control.QueryRowContext(ctx, "SELECT state FROM uploads WHERE project_id=$1 AND id=$2", project.ID, upload.ID).Scan(&state); err != nil || state != "reserved" {
		t.Errorf("replacement changed the in-flight reservation to %q: %v", state, err)
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	select {
	case <-finished:
	case <-ctx.Done():
		t.Fatal("upload did not drain")
	}
}

type notifyingUploadReader struct {
	io.Reader
	started chan struct{}
}

func (r *notifyingUploadReader) Read(p []byte) (int, error) {
	if r.started != nil {
		close(r.started)
		r.started = nil
	}
	return r.Reader.Read(p)
}

func TestPostgresAppRequiresCapacityForLockAndQueries(t *testing.T) {
	cfg := postgresAppConfig(t, 1)
	if app, err := Start(t.Context(), cfg, discardLogger()); err == nil {
		_ = app.Close()
		t.Fatal("serve started without a PostgreSQL connection available for queries")
	} else if !strings.Contains(err.Error(), "max_open_conns") {
		t.Fatalf("missing actionable pool capacity error: %v", err)
	}
}

func TestPostgresAppStopsWhenLocalStorageLockConnectionIsLost(t *testing.T) {
	cfg := postgresAppConfig(t, 2)
	app, err := Start(t.Context(), cfg, discardLogger())
	if err != nil {
		t.Fatal(err)
	}
	defer app.Close()
	served := make(chan error, 1)
	go func() { served <- app.Serve(t.Context()) }()
	var pid int
	if err := app.postgresLock.conn.QueryRowContext(t.Context(), "SELECT pg_catalog.pg_backend_pid()").Scan(&pid); err != nil {
		t.Fatal(err)
	}
	var terminated bool
	if err := app.db.QueryRowContext(t.Context(), "SELECT pg_catalog.pg_terminate_backend($1)", pid).Scan(&terminated); err != nil || !terminated {
		t.Fatalf("could not terminate the fixture's lock connection: %v", err)
	}
	select {
	case <-served:
		if app.ready.Load() {
			t.Fatal("application was still ready after losing its storage lock connection")
		}
	case <-time.After(10 * time.Second):
		t.Fatal("application kept serving after losing its storage lock connection")
	}
	restarted, err := Start(t.Context(), cfg, discardLogger())
	if err != nil {
		t.Fatal(err)
	}
	defer restarted.Close()
}

func TestPostgresLockCloseLetsInFlightHeartbeatFinish(t *testing.T) {
	cfg := postgresAppConfig(t, 2)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	pool, err := postgres.Open(ctx, cfg.Database.PostgresConfig())
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	conn, err := pool.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	var schemaOID uint32
	if err := conn.QueryRowContext(ctx, `SELECT oid FROM pg_catalog.pg_namespace WHERE nspname=pg_catalog.current_schema()`).Scan(&schemaOID); err != nil {
		t.Fatal(err)
	}
	namespace := int32(schemaOID)
	if _, err := conn.ExecContext(ctx, "SELECT pg_catalog.pg_advisory_lock($1,$2)", localStorageLockClass, namespace); err != nil {
		t.Fatal(err)
	}
	lockCtx, stop := context.WithCancelCause(context.Background())
	lock := &postgresLocalLock{conn: conn, namespace: namespace, ctx: lockCtx, cancel: stop, done: make(chan struct{})}
	entered := make(chan context.Context, 1)
	finish := make(chan struct{})
	go lock.monitor(func(probeCtx context.Context) error {
		entered <- probeCtx
		<-finish
		return conn.PingContext(probeCtx)
	})
	var probeCtx context.Context
	select {
	case probeCtx = <-entered:
	case <-ctx.Done():
		close(finish)
		_ = lock.Close()
		t.Fatal("lock monitor did not start a heartbeat")
	}
	closed := make(chan error, 1)
	go func() { closed <- lock.Close() }()
	select {
	case <-lockCtx.Done():
	case <-ctx.Done():
		close(finish)
		t.Fatal("shutdown did not stop the lock monitor")
	}
	if err := probeCtx.Err(); err != nil {
		t.Errorf("clean shutdown canceled its in-flight heartbeat: %v", err)
	}
	select {
	case err := <-closed:
		close(finish)
		t.Fatalf("shutdown returned before the in-flight heartbeat finished: %v", err)
	default:
	}
	close(finish)
	select {
	case err := <-closed:
		if err != nil {
			t.Fatalf("shutdown could not unlock its pinned connection: %v", err)
		}
	case <-ctx.Done():
		t.Fatal("shutdown did not unlock after the in-flight heartbeat finished")
	}
}

func TestPostgresStartupCancelsWhenLocalLockIsLostDuringMigration(t *testing.T) {
	cfg := postgresAppConfig(t, 2)
	control, err := postgres.Open(t.Context(), cfg.Database.PostgresConfig())
	if err != nil {
		t.Fatal(err)
	}
	defer control.Close()
	if err := postgres.Migrate(t.Context(), control); err != nil {
		t.Fatal(err)
	}
	holder, err := control.BeginTx(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer holder.Rollback()
	if _, err := holder.ExecContext(t.Context(), "LOCK TABLE schema_migrations IN ACCESS EXCLUSIVE MODE"); err != nil {
		t.Fatal(err)
	}
	var holderPID int
	if err := holder.QueryRowContext(t.Context(), "SELECT pg_catalog.pg_backend_pid()").Scan(&holderPID); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	type result struct {
		app *App
		err error
	}
	started := make(chan result, 1)
	go func() {
		app, err := Start(ctx, cfg, discardLogger())
		started <- result{app: app, err: err}
	}()
	var lockPID int
	poll := time.NewTicker(10 * time.Millisecond)
	defer poll.Stop()
	for lockPID == 0 {
		if err := control.QueryRowContext(ctx, `SELECT COALESCE((SELECT pid FROM pg_catalog.pg_locks
			WHERE locktype='advisory' AND granted AND objsubid=2 AND classid::bigint=$1
			  AND objid=(SELECT oid FROM pg_catalog.pg_namespace WHERE nspname=pg_catalog.current_schema())
			  AND EXISTS (SELECT 1 FROM pg_catalog.pg_stat_activity WHERE $2=ANY(pg_catalog.pg_blocking_pids(pid)))),0)`,
			int64(localStorageLockClass), holderPID).Scan(&lockPID); err != nil {
			t.Fatal(err)
		}
		if lockPID == 0 {
			select {
			case <-poll.C:
			case <-ctx.Done():
				t.Fatal("startup did not acquire the local storage lock and block on migrations")
			}
		}
	}
	var terminated bool
	if err := control.QueryRowContext(ctx, "SELECT pg_catalog.pg_terminate_backend($1)", lockPID).Scan(&terminated); err != nil || !terminated {
		t.Fatalf("could not terminate the fixture's startup lock session: %v", err)
	}
	select {
	case got := <-started:
		if got.app != nil {
			_ = got.app.Close()
			t.Fatal("startup published an application after its local storage lock was lost")
		}
		if got.err == nil || !strings.Contains(got.err.Error(), "local storage lock connection lost") {
			t.Fatalf("startup returned %v after local storage lock loss", got.err)
		}
	case <-time.After(8 * time.Second):
		t.Fatal("startup kept waiting on migration after losing its storage lock")
	}
	if _, err := os.Stat(cfg.Storage.Path); !os.IsNotExist(err) {
		t.Fatalf("startup advanced to storage recovery after lock loss: %v", err)
	}
}

func postgresAppConfig(t *testing.T, maxOpen int) config.Config {
	t.Helper()
	dsn := testdb.PostgresDSN(t)
	document := fmt.Sprintf("[database]\ndriver='postgres'\nurl=%q\nmax_open_conns=%d\nmax_idle_conns=1\n", dsn, maxOpen)
	cfg, err := config.Load(strings.NewReader(document))
	if err != nil {
		t.Fatal(err)
	}
	cfg.Server.Listen = "127.0.0.1:0"
	cfg.Server.GRPCListen = "127.0.0.1:0"
	cfg.Storage.Path = filepath.Join(t.TempDir(), "objects")
	cfg.Security.KeyFile = filepath.Join(t.TempDir(), "keys", "master.key")
	if _, err := secrets.EnsureKeyring(cfg.Security.KeyFile, nil); err != nil {
		t.Fatal(err)
	}
	return cfg
}

func testConfig(t *testing.T) config.Config {
	t.Helper()
	cfg := config.Default()
	cfg.Server.Listen = "127.0.0.1:0"
	cfg.Server.GRPCListen = "127.0.0.1:0"
	cfg.Database.Path = filepath.Join(t.TempDir(), "data", "nucleus.db")
	cfg.Storage.Path = filepath.Join(t.TempDir(), "objects")
	cfg.Security.KeyFile = filepath.Join(t.TempDir(), "keys", "master.key")
	if _, err := secrets.EnsureKeyring(cfg.Security.KeyFile, nil); err != nil {
		t.Fatal(err)
	}
	return cfg
}

func discardLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

func TestStorageRecoveryPrecedesListeners(t *testing.T) {
	cfg := testConfig(t)
	app, err := Start(t.Context(), cfg, discardLogger())
	if err != nil {
		t.Fatal(err)
	}
	if err = app.Close(); err != nil {
		t.Fatal(err)
	}
	stage := filepath.Join(cfg.Storage.Path, "staging", "abandoned")
	if err = os.WriteFile(stage, []byte("partial"), 0600); err != nil {
		t.Fatal(err)
	}
	app, err = Start(t.Context(), cfg, discardLogger())
	if err != nil {
		t.Fatal(err)
	}
	app.Close()
	if _, err = os.Stat(stage); !os.IsNotExist(err) {
		t.Fatal("stage survived recovery", err)
	}
	if err = os.Mkdir(stage, 0700); err != nil {
		t.Fatal(err)
	}
	if app, err = Start(t.Context(), cfg, discardLogger()); err == nil {
		app.Close()
		t.Fatal("started after failed recovery")
	}
}
