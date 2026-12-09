package core

import (
	"context"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/k18labs/nucleus/internal/config"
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

func testConfig(t *testing.T) config.Config {
	t.Helper()
	cfg := config.Default()
	cfg.Server.Listen = "127.0.0.1:0"
	cfg.Server.GRPCListen = "127.0.0.1:0"
	cfg.Database.Path = filepath.Join(t.TempDir(), "data", "nucleus.db")
	cfg.Storage.Path = filepath.Join(t.TempDir(), "objects")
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
