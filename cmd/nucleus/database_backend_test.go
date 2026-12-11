package main

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"log/slog"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/k18labs/nucleus/internal/config"
	"github.com/k18labs/nucleus/internal/core"
	"github.com/k18labs/nucleus/internal/persistence/postgres"
	"github.com/k18labs/nucleus/internal/persistence/testdb"
	"github.com/k18labs/nucleus/internal/secrets"
)

func TestConfiguredDatabaseMigrateAndDoctor(t *testing.T) {
	for _, engine := range []string{"sqlite", "postgres"} {
		t.Run(engine, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "nucleus.toml")
			var dsn string
			if engine == "sqlite" {
				// An empty file leaves the driver at its standalone default.
				if err := os.WriteFile(path, nil, 0o600); err != nil {
					t.Fatal(err)
				}
			} else {
				dsn = testdb.PostgresDSN(t)
				writePostgresCLIConfig(t, path, dsn)
			}
			invoke := func(command string, wantCode int, wantText string) {
				t.Helper()
				var stdout, stderr bytes.Buffer
				code := Run(t.Context(), []string{command, "--config", path}, nil, &stdout, &stderr)
				output := stdout.String() + stderr.String()
				if dsn != "" && strings.Contains(output, dsn) {
					t.Fatal("command exposed the PostgreSQL URL")
				}
				if code != wantCode || !strings.Contains(output, wantText) {
					t.Fatalf("%s exit = %d, want %d and %q, got %q", command, code, wantCode, wantText, output)
				}
			}
			if engine == "postgres" {
				invoke("doctor", 1, "migration catalog")
				pool, err := postgres.Open(t.Context(), postgres.Config{DSN: dsn, MaxOpenConns: 1, ConnMaxLifetime: time.Minute})
				if err != nil {
					t.Fatal(err)
				}
				defer pool.Close()
				var exists bool
				if err := pool.QueryRowContext(t.Context(), "SELECT to_regclass('schema_migrations') IS NOT NULL").Scan(&exists); err != nil || exists {
					t.Fatalf("doctor changed unmigrated catalog = %v, %v", exists, err)
				}
			}
			invoke("migrate", 0, "migrate: ok (database="+engine+")")
			invoke("migrate", 0, "migrate: ok (database="+engine+")")
			invoke("doctor", 0, "doctor: ok (database="+engine+")")
			if engine == "postgres" {
				cfg, err := config.LoadFile(path)
				if err != nil {
					t.Fatal(err)
				}
				if _, err := secrets.EnsureKeyring(cfg.Security.KeyFile, nil); err != nil {
					t.Fatal(err)
				}
				cfg.Server.Listen, cfg.Server.GRPCListen = "127.0.0.1:0", "127.0.0.1:0"
				cfg.Database.MaxOpenConns = 2
				app, err := core.Start(t.Context(), cfg, slog.New(slog.NewTextHandler(io.Discard, nil)))
				if err != nil {
					t.Fatal(err)
				}
				defer app.Close()
				invoke("doctor", 0, "doctor: ok (database=postgres)")
				invoke("migrate", 0, "migrate: ok (database=postgres)")
				if err := app.Close(); err != nil {
					t.Fatal(err)
				}
				pool, err := postgres.Open(t.Context(), postgres.Config{DSN: dsn, MaxOpenConns: 1, ConnMaxLifetime: time.Minute})
				if err != nil {
					t.Fatal(err)
				}
				defer pool.Close()
				if _, err := pool.ExecContext(t.Context(), "UPDATE schema_migrations SET checksum=decode(repeat('ff',32),'hex') WHERE version=20"); err != nil {
					t.Fatal(err)
				}
				invoke("doctor", 1, "checksum mismatch")
				invoke("migrate", 1, "checksum mismatch")
			}
		})
	}
}

func TestPostgresCLIReportsConnectionFailureWithoutSecrets(t *testing.T) {
	dsn, err := url.Parse(testdb.PostgresDSN(t))
	if err != nil {
		t.Fatal("could not parse the test PostgreSQL URL")
	}
	const marker = "private-cli-test-credential"
	dsn.User = url.UserPassword(marker, marker)
	path := filepath.Join(t.TempDir(), "nucleus.toml")
	writePostgresCLIConfig(t, path, dsn.String())
	for _, command := range []string{"doctor", "migrate"} {
		var stdout, stderr bytes.Buffer
		code := Run(t.Context(), []string{command, "--config", path}, nil, &stdout, &stderr)
		output := stdout.String() + stderr.String()
		if strings.Contains(output, marker) || strings.Contains(output, "postgres://") || strings.Contains(output, "SQLSTATE") {
			t.Fatalf("%s disclosed private connection details", command)
		}
		if code != 1 || !strings.Contains(output, "could not establish a connection") || !strings.Contains(output, "database=postgres") {
			t.Fatalf("%s did not return a safe connection failure for PostgreSQL (exit %d): %q", command, code, output)
		}
	}
}

func TestPostgresCLIRedactsMalformedCatalogValues(t *testing.T) {
	dsn := testdb.PostgresDSN(t)
	pool, err := postgres.Open(t.Context(), postgres.Config{DSN: dsn, MaxOpenConns: 1, ConnMaxLifetime: time.Minute})
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	const privateMarker = "private-catalog-version-marker"
	if _, err := pool.ExecContext(t.Context(), "CREATE TABLE schema_migrations(version text, checksum bytea)"); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.ExecContext(t.Context(), "INSERT INTO schema_migrations VALUES ($1, decode(repeat('ff',32),'hex'))", privateMarker); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "nucleus.toml")
	writePostgresCLIConfig(t, path, dsn)
	for _, command := range []string{"doctor", "migrate"} {
		var stdout, stderr bytes.Buffer
		code := Run(t.Context(), []string{command, "--config", path}, nil, &stdout, &stderr)
		output := stdout.String() + stderr.String()
		if strings.Contains(output, privateMarker) {
			t.Errorf("%s exposed the malformed catalog value", command)
		}
		if code != 1 || !strings.Contains(output, "invalid PostgreSQL migration catalog") {
			t.Errorf("%s exited %d without the fixed catalog diagnostic", command, code)
		}
	}
}

func TestPostgresCLIInitAndOperatorEnrollment(t *testing.T) {
	dsn := testdb.PostgresDSN(t)
	root := t.TempDir()
	path := filepath.Join(root, "nucleus.toml")
	writePostgresCLIConfig(t, path, dsn)
	var stdout, stderr bytes.Buffer
	if code := Run(t.Context(), []string{"init", "--config", path}, nil, &stdout, &stderr); code != 0 {
		t.Fatalf("init failed (%d): %s", code, stderr.String())
	}
	tokenPath := printedBootstrapPath(t, stdout.String())
	if filepath.Dir(tokenPath) != filepath.Join(root, "keys") {
		t.Fatal("PostgreSQL enrollment token was stored outside the configured key directory")
	}
	if _, err := os.Stat(tokenPath); err != nil {
		t.Fatalf("PostgreSQL enrollment token was not created near the configured key file: %v", err)
	}
	if _, err := os.Stat(filepath.Join(root, "data", "nucleus.db")); !os.IsNotExist(err) {
		t.Fatalf("PostgreSQL init created a SQLite file: %v", err)
	}
	if err := runOperator(t.Context(), []string{"enroll", "--config", path, "--email", "operator@example.test"}, strings.NewReader(""), io.Discard, io.Discard, func() (string, error) {
		return "a long test password", nil
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(tokenPath); !os.IsNotExist(err) {
		t.Fatalf("enrollment token survived successful PostgreSQL enrollment: %v", err)
	}
	loaded, err := config.LoadFile(path)
	if err != nil || loaded.Database.Driver != "postgres" {
		t.Fatalf("load configured backend: %v", err)
	}
}

func TestPostgresCLIConcurrentInitSharesCommittedStarter(t *testing.T) {
	dsn := testdb.PostgresDSN(t)
	path := filepath.Join(t.TempDir(), "nucleus.toml")
	writePostgresCLIConfig(t, path, dsn)
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	pool, err := postgres.Open(ctx, postgres.Config{DSN: dsn, MaxOpenConns: 2, ConnMaxLifetime: time.Minute})
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	if err := postgres.Migrate(ctx, pool); err != nil {
		t.Fatal(err)
	}
	holder, err := pool.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer holder.Rollback()
	// Let both commands observe an empty projects table before either inserts.
	if _, err := holder.ExecContext(ctx, "LOCK TABLE projects IN SHARE MODE"); err != nil {
		t.Fatal(err)
	}
	var holderPID int
	if err := holder.QueryRowContext(ctx, "SELECT pg_catalog.pg_backend_pid()").Scan(&holderPID); err != nil {
		t.Fatal(err)
	}
	type result struct {
		code           int
		stdout, stderr string
	}
	finished := make(chan result, 2)
	for range 2 {
		go func() {
			var stdout, stderr bytes.Buffer
			code := Run(ctx, []string{"init", "--config", path}, nil, &stdout, &stderr)
			finished <- result{code, stdout.String(), stderr.String()}
		}()
	}
	tick := time.NewTicker(10 * time.Millisecond)
	defer tick.Stop()
	for {
		var waiting int
		err := pool.QueryRowContext(ctx, `SELECT count(*) FROM pg_catalog.pg_locks
			WHERE locktype='relation' AND relation='projects'::regclass AND mode='RowExclusiveLock'
			  AND NOT granted AND $1 = ANY(pg_catalog.pg_blocking_pids(pid))`, holderPID).Scan(&waiting)
		if err != nil {
			t.Fatal(err)
		}
		if waiting == 2 {
			break
		}
		select {
		case <-tick.C:
		case early := <-finished:
			t.Fatalf("init exited before the starter race: %d, %s", early.code, early.stderr)
		case <-ctx.Done():
			t.Fatal("both init commands did not reach the starter insert")
		}
	}
	if err := holder.Commit(); err != nil {
		t.Fatal(err)
	}
	var starterLines [2]string
	for i := range starterLines {
		select {
		case got := <-finished:
			if got.code != 0 {
				t.Fatalf("concurrent init failed (%d): %s", got.code, got.stderr)
			}
			starterLines[i], _, _ = strings.Cut(got.stdout, "\n")
		case <-ctx.Done():
			t.Fatal("concurrent init did not finish")
		}
	}
	if !strings.HasPrefix(starterLines[0], "Starter project ID (unowned): ") || starterLines[0] != starterLines[1] {
		t.Fatalf("concurrent init returned different starter projects: %q", starterLines)
	}
	var projects, reservations int
	if err := pool.QueryRowContext(ctx, "SELECT (SELECT count(*) FROM projects), (SELECT count(*) FROM starter_project)").Scan(&projects, &reservations); err != nil || projects != 1 || reservations != 1 {
		t.Fatalf("concurrent init left %d projects and %d reservations: %v", projects, reservations, err)
	}
}

func TestPostgresBootstrapTokensAreIsolatedByConfig(t *testing.T) {
	root := t.TempDir()
	initialize := func(name string) (string, []byte) {
		t.Helper()
		path := filepath.Join(root, name+".toml")
		writePostgresCLIConfig(t, path, testdb.PostgresDSN(t))
		var stdout, stderr bytes.Buffer
		if code := Run(t.Context(), []string{"init", "--config", path}, nil, &stdout, &stderr); code != 0 {
			t.Fatalf("init failed for %s (%d): %s", name, code, stderr.String())
		}
		tokenPath := printedBootstrapPath(t, stdout.String())
		payload, err := os.ReadFile(tokenPath)
		if err != nil {
			t.Fatal(err)
		}
		return tokenPath, payload
	}
	firstPath, firstToken := initialize("first")
	secondPath, secondToken := initialize("second")
	if firstPath == secondPath || bytes.Equal(firstToken, secondToken) {
		t.Fatal("distinct PostgreSQL installations share an enrollment token file or credential")
	}
	currentFirst, err := os.ReadFile(firstPath)
	if err != nil || !bytes.Equal(currentFirst, firstToken) {
		t.Fatalf("the second installation replaced the first token: %v", err)
	}
}

func printedBootstrapPath(t *testing.T, stdout string) string {
	t.Helper()
	_, details, found := strings.Cut(stdout, "init: ok; enrollment file ")
	name, _, hasExpiry := strings.Cut(details, " expires ")
	if !found || !hasExpiry || name == "" {
		t.Fatal("init did not identify the enrollment file")
	}
	return name
}

func writePostgresCLIConfig(t *testing.T, path, dsn string) {
	t.Helper()
	contents := fmt.Sprintf("[database]\ndriver='postgres'\nurl=%q\nmax_open_conns=1\nmax_idle_conns=0\n", dsn)
	if err := os.WriteFile(path, []byte(contents), 0o600); err != nil {
		t.Fatal(err)
	}
}
