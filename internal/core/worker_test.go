package core

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/k18labs/nucleus/internal/config"
	"github.com/k18labs/nucleus/internal/gateway"
	"github.com/k18labs/nucleus/internal/identity"
	"github.com/k18labs/nucleus/internal/persistence/dbx"
	"github.com/k18labs/nucleus/internal/queues"
)

func workerTestHandlers(t *testing.T, handler queues.Handler) *queues.Registry {
	t.Helper()
	r := &queues.Registry{}
	if err := r.Register("test", handler); err != nil {
		t.Fatal(err)
	}
	return r
}

func waitQueue(t *testing.T, check func() bool) {
	t.Helper()
	until := time.Now().Add(8 * time.Second)
	for !check() {
		if time.Now().After(until) {
			t.Fatal("queue runtime did not reach expected state")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func enqueueWorkerJobs(t *testing.T, app *App, dialect dbx.Dialect, registry *queues.Registry, n int) (*queues.Service, identity.ProjectScope, []queues.Job) {
	t.Helper()
	ctx := t.Context()
	p, err := app.Projects().Create(ctx, "Queue test", "queue-test")
	if err != nil {
		t.Fatal(err)
	}
	scope, err := identity.NewServiceScope("test", p.ID)
	if err != nil {
		t.Fatal(err)
	}
	r, err := queues.NewRepository(dbx.New(app.db, dialect), 2)
	if err != nil {
		t.Fatal(err)
	}
	svc, err := queues.NewService(r, registry, queues.Limits{MaxPayloadBytes: 1024, MaxResultBytes: 1024}, time.Now, func(time.Duration) time.Duration { return 0 })
	if err != nil {
		t.Fatal(err)
	}
	q, err := svc.RegisterQueue(ctx, scope, queues.Queue{Name: "test", ConcurrencyLimit: 4, RetryPolicy: queues.RetryPolicy{MaxAttempts: 2, InitialBackoff: time.Second, MaxBackoff: time.Minute}})
	if err != nil {
		t.Fatal(err)
	}
	var jobs []queues.Job
	for range n {
		j, err := svc.Enqueue(ctx, scope, queues.EnqueueRequest{QueueID: q.ID, Handler: "test", Payload: json.RawMessage("1")})
		if err != nil {
			t.Fatal(err)
		}
		jobs = append(jobs, j)
	}
	return svc, scope, jobs
}

func TestEmbeddedQueueStartsOnlyForSQLiteHandlers(t *testing.T) {
	ctx := t.Context()
	for _, tc := range []struct {
		name              string
		postgres, handler bool
	}{{"sqlite empty", false, false}, {"sqlite handler", false, true}, {"postgres handler", true, true}} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := testConfig(t)
			if tc.postgres {
				cfg = postgresAppConfig(t, 3)
			}
			cfg.Queues.PollInterval = 10 * time.Millisecond
			var r queues.Registry
			if tc.handler {
				if err := r.Register("test", func(context.Context, identity.ProjectScope, json.RawMessage) (json.RawMessage, error) {
					return json.RawMessage("42"), nil
				}); err != nil {
					t.Fatal(err)
				}
			}
			app, err := start(ctx, cfg, discardLogger(), gateway.NewCredentialLimiter(time.Now), &r)
			if err != nil {
				t.Fatal(err)
			}
			defer app.Close()
			if !tc.postgres && tc.handler {
				svc, scope, jobs := enqueueWorkerJobs(t, app, dbx.SQLite, &r, 1)
				waitQueue(t, func() bool {
					j, err := svc.GetJob(ctx, scope, jobs[0].QueueID, jobs[0].ID)
					return err == nil && j.State == queues.Succeeded && string(j.Result) == "42"
				})
				return
			}
			if app.queues != nil {
				t.Fatal("unexpected embedded queue runtime")
			}
			var unused bool
			if err := app.db.QueryRowContext(ctx, "SELECT startup_cutoff IS NULL FROM queue_scheduler_epoch WHERE slot=1").Scan(&unused); err != nil || !unused {
				t.Fatalf("scheduler epoch changed: %t %v", unused, err)
			}
		})
	}
}

func TestEmbeddedQueueInitializationPrecedesListenersAndReadiness(t *testing.T) {
	cfg := testConfig(t)
	ctx := t.Context()
	registry := workerTestHandlers(t, func(context.Context, identity.ProjectScope, json.RawMessage) (json.RawMessage, error) {
		return nil, nil
	})
	db, err := OpenDatabase(ctx, cfg.Database, false)
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := db.pool.ExecContext(ctx, "CREATE TRIGGER fail_epoch BEFORE UPDATE ON queue_scheduler_epoch BEGIN SELECT RAISE(ABORT,'injected failure'); END"); err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	occupied, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer occupied.Close()
	cfg.Server.Listen = occupied.Addr().String()
	var logs bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&logs, nil))
	startApp := func() (*App, error) { return start(ctx, cfg, logger, gateway.NewCredentialLimiter(time.Now), registry) }
	if app, err := startApp(); err == nil || !strings.Contains(err.Error(), "initialize embedded queues") {
		if app != nil {
			_ = app.Close()
		}
		t.Fatalf("expected queue initialization error before occupied listener, got %v", err)
	}
	if strings.Contains(logs.String(), "outcome=ready") {
		t.Fatal("server advertised ready after epoch failure")
	}
	if _, err := db.pool.ExecContext(ctx, "DROP TRIGGER fail_epoch"); err != nil {
		t.Fatal(err)
	}
	// With the epoch repaired, startup should now reach the occupied listener.
	if app, err := startApp(); err == nil || !strings.Contains(err.Error(), "listen") {
		if app != nil {
			_ = app.Close()
		}
		t.Fatalf("server did not release locks after epoch failure: %v", err)
	}
	var recorded bool
	if err := db.pool.QueryRowContext(ctx, "SELECT startup_cutoff IS NOT NULL FROM queue_scheduler_epoch WHERE slot=1").Scan(&recorded); err != nil || !recorded {
		t.Fatalf("listener bound before epoch initialization: %v", err)
	}
	// A successful retry also proves the initialized runtime and both instance
	// locks were released on the listener failure path.
	if _, err := db.pool.ExecContext(ctx, "UPDATE queue_scheduler_epoch SET startup_cutoff=NULL"); err != nil {
		t.Fatal(err)
	}
	cfg.Server.Listen = "127.0.0.1:0"
	app, err := startApp()
	if err != nil {
		t.Fatal(err)
	}
	defer app.Close()
	if !app.acceptingRequests() {
		t.Fatal("queue-enabled server returned unready")
	}
	if err := db.pool.QueryRowContext(ctx, "SELECT startup_cutoff IS NOT NULL FROM queue_scheduler_epoch WHERE slot=1").Scan(&recorded); err != nil || !recorded {
		t.Fatalf("published readiness before queue startup: %v", err)
	}
}

func TestWorkerRejectsPendingSchemaAndUndersizedPool(t *testing.T) {
	ctx := t.Context()
	cfg := postgresAppConfig(t, 2)
	r := workerTestHandlers(t, func(context.Context, identity.ProjectScope, json.RawMessage) (json.RawMessage, error) {
		return nil, nil
	})
	if err := runWorker(ctx, cfg, r); err == nil || !strings.Contains(err.Error(), "migration") {
		t.Fatalf("unmigrated schema: %v", err)
	}
	db, err := OpenDatabase(ctx, cfg.Database, false)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var created bool
	if err := db.pool.QueryRowContext(ctx, "SELECT to_regclass('schema_migrations') IS NOT NULL").Scan(&created); err != nil || created {
		t.Fatalf("worker mutated schema: %v %v", created, err)
	}
	cfg.Database.MaxOpenConns = 1
	if err := runWorker(ctx, cfg, r); err == nil || !strings.Contains(err.Error(), "at least 2") {
		t.Fatalf("single-slot pool: %v", err)
	}
}

func TestEmbeddedQueueUsesConfiguredProjectAndResultLimits(t *testing.T) {
	cfg := testConfig(t)
	cfg.Queues.Workers = 2
	cfg.Queues.ProjectConcurrencyLimit = 1
	cfg.Queues.PollInterval = 10 * time.Millisecond
	cfg.Queues.MaxResultBytes = 1
	started := make(chan struct{}, 2)
	release := make(chan struct{})
	r := workerTestHandlers(t, func(ctx context.Context, _ identity.ProjectScope, _ json.RawMessage) (json.RawMessage, error) {
		started <- struct{}{}
		select {
		case <-release:
			return json.RawMessage("42"), nil
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	})
	app, err := start(t.Context(), cfg, discardLogger(), gateway.NewCredentialLimiter(time.Now), r)
	if err != nil {
		t.Fatal(err)
	}
	defer app.Close()
	svc, scope, jobs := enqueueWorkerJobs(t, app, dbx.SQLite, r, 2)
	select {
	case <-started:
	case <-time.After(3 * time.Second):
		t.Fatal("first handler did not start")
	}
	select {
	case <-started:
		t.Fatal("second handler started while the project was at capacity")
	case <-time.After(100 * time.Millisecond):
	}
	close(release)
	for _, j := range jobs {
		waitQueue(t, func() bool {
			job, err := svc.GetJob(t.Context(), scope, j.QueueID, j.ID)
			return err == nil && job.State == queues.Failed && job.Result == nil
		})
	}
}

func TestEmbeddedQueueShutdownPreservesActiveLease(t *testing.T) {
	cfg := testConfig(t)
	cfg.Queues.PollInterval = 10 * time.Millisecond
	started, stopped := make(chan struct{}), make(chan struct{})
	registry := workerTestHandlers(t, func(ctx context.Context, _ identity.ProjectScope, _ json.RawMessage) (json.RawMessage, error) {
		close(started)
		<-ctx.Done()
		close(stopped)
		return nil, ctx.Err()
	})
	app, err := start(t.Context(), cfg, discardLogger(), gateway.NewCredentialLimiter(time.Now), registry)
	if err != nil {
		t.Fatal(err)
	}
	defer app.Close()
	_, _, jobs := enqueueWorkerJobs(t, app, dbx.SQLite, registry, 1)
	select {
	case <-started:
	case <-time.After(3 * time.Second):
		t.Fatal("handler did not start")
	}
	if err := app.Close(); err != nil {
		t.Fatal(err)
	}
	select {
	case <-stopped:
	default:
		t.Fatal("server shutdown returned before cooperative handler stopped")
	}
	db, err := OpenDatabase(t.Context(), cfg.Database, true)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var state string
	if err := db.pool.QueryRow("SELECT state FROM jobs WHERE id=?", jobs[0].ID).Scan(&state); err != nil || state != "leased" {
		t.Fatalf("unfinished job after server shutdown: %s %v", state, err)
	}
}

func TestPostgresWorkerProcessHelper(t *testing.T) {
	path := os.Getenv("NUCLEUS_WORKER_TEST_CONFIG")
	if path == "" {
		return
	}
	cfg, err := config.LoadWorkerFile(path)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	release := make(chan struct{})
	go func() {
		scanner := bufio.NewScanner(os.Stdin)
		if scanner.Scan() && scanner.Text() == "release" {
			close(release)
			scanner.Scan()
		}
		cancel()
	}()
	r := workerTestHandlers(t, func(ctx context.Context, _ identity.ProjectScope, _ json.RawMessage) (json.RawMessage, error) {
		select {
		case <-release:
			return json.RawMessage(strconv.Itoa(os.Getpid())), nil
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	})
	if err := runWorker(ctx, cfg, r); err != nil {
		t.Fatal(err)
	}
}

func TestPostgresTwoWorkerProcessesAlongsideServer(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	cfg := postgresAppConfig(t, 3)
	app, err := Start(ctx, cfg, discardLogger())
	if err != nil {
		t.Fatal(err)
	}
	defer app.Close()
	serving := make(chan error, 1)
	go func() { serving <- app.Serve(ctx) }()
	defer func() {
		cancel()
		if err := <-serving; err != nil {
			t.Error(err)
		}
	}()
	root := t.TempDir()
	path := filepath.Join(root, "worker.toml")
	storagePath := filepath.Join(root, "unused")
	doc := fmt.Sprintf("[database]\ndriver='postgres'\nurl=%q\nmax_open_conns=2\nmax_idle_conns=1\n[server]\nlisten=%q\ngrpc_listen=%q\ntls_cert_file='absent'\ntls_key_file='absent'\n[storage]\npath=%q\n[queues]\nworkers=1\nproject_concurrency_limit=2\npoll_interval='10ms'\n", cfg.Database.URL, app.Addr().String(), app.GRPCAddr().String(), filepath.ToSlash(storagePath))
	if err := os.WriteFile(path, []byte(doc), 0600); err != nil {
		t.Fatal(err)
	}
	registry := workerTestHandlers(t, func(context.Context, identity.ProjectScope, json.RawMessage) (json.RawMessage, error) {
		return nil, nil
	})
	svc, scope, jobs := enqueueWorkerJobs(t, app, dbx.Postgres, registry, 2)
	type child struct {
		input  io.WriteCloser
		done   chan error
		output bytes.Buffer
	}
	children := []*child{}
	defer func() {
		for _, c := range children {
			_ = c.input.Close()
			select {
			case err := <-c.done:
				if err != nil {
					t.Errorf("worker exited: %v, %s", err, &c.output)
				}
			case <-time.After(10 * time.Second):
				t.Error("worker did not stop")
			}
		}
	}()
	for range 2 {
		c := &child{done: make(chan error, 1)}
		cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestPostgresWorkerProcessHelper$")
		cmd.Env = append(os.Environ(), "NUCLEUS_WORKER_TEST_CONFIG="+path)
		cmd.Stdout = &c.output
		cmd.Stderr = &c.output
		c.input, err = cmd.StdinPipe()
		if err != nil {
			t.Fatal(err)
		}
		if err = cmd.Start(); err != nil {
			t.Fatal(err)
		}
		children = append(children, c)
		go func() { c.done <- cmd.Wait() }()
	}
	waitQueue(t, func() bool {
		var n int
		return app.db.QueryRowContext(ctx, "SELECT count(*) FROM jobs WHERE state='leased'").Scan(&n) == nil && n == 2
	})
	if other, err := Start(ctx, cfg, discardLogger()); err == nil {
		other.Close()
		t.Fatal("worker displaced server ownership")
	}
	for _, c := range children {
		if _, err := io.WriteString(c.input, "release\n"); err != nil {
			t.Fatal(err)
		}
	}
	results := map[string]bool{}
	for _, j := range jobs {
		waitQueue(t, func() bool {
			current, err := svc.GetJob(ctx, scope, j.QueueID, j.ID)
			if err == nil && current.State == queues.Succeeded && current.Attempts == 1 {
				results[string(current.Result)] = true
				return true
			}
			return false
		})
	}
	if len(results) != 2 {
		t.Fatal("both worker processes did not execute a job")
	}
	if _, err := os.Stat(storagePath); !os.IsNotExist(err) {
		t.Fatalf("worker accessed object storage: %v", err)
	}
}

func TestWorkerSchedulerFailureReleasesSession(t *testing.T) {
	ctx := t.Context()
	cfg := postgresAppConfig(t, 2)
	cfg.Queues.PollInterval = 10 * time.Millisecond
	db, err := OpenDatabase(ctx, cfg.Database, false)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := db.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	r := workerTestHandlers(t, func(context.Context, identity.ProjectScope, json.RawMessage) (json.RawMessage, error) {
		return nil, nil
	})
	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- runWorker(runCtx, cfg, r) }()
	const owners = "SELECT pid FROM pg_catalog.pg_locks WHERE locktype='advisory' AND mode='ExclusiveLock' AND classid=1853055848 AND objid=(SELECT oid FROM pg_catalog.pg_namespace WHERE nspname=current_schema()) AND database=(SELECT oid FROM pg_catalog.pg_database WHERE datname=current_database()) AND granted"
	var pid int
	waitQueue(t, func() bool { return db.pool.QueryRowContext(ctx, owners).Scan(&pid) == nil })
	var killed bool
	if err := db.pool.QueryRowContext(ctx, "SELECT pg_catalog.pg_terminate_backend($1)", pid).Scan(&killed); err != nil || !killed {
		t.Fatalf("terminate fixture: %v", err)
	}
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("scheduler failure was hidden")
		}
	case <-time.After(3 * time.Second):
		t.Fatal("worker did not exit after losing scheduler connection")
	}
}

// The handler runs after the claim transaction commits. Exit without running
// defers, simulating a process lost before it can acknowledge or release work.
func TestWorkerCrashProcessHelper(t *testing.T) {
	path := os.Getenv("NUCLEUS_CRASH_FIXTURE")
	if path == "" {
		return
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var cfg config.Config
	if err := json.Unmarshal(data, &cfg); err != nil {
		t.Fatal(err)
	}
	registry := workerTestHandlers(t, func(context.Context, identity.ProjectScope, json.RawMessage) (json.RawMessage, error) {
		os.Exit(27)
		return nil, nil
	})
	if cfg.Database.Driver == config.DatabasePostgres {
		t.Fatal(runWorker(t.Context(), cfg, registry))
	}
	app, err := start(t.Context(), cfg, discardLogger(), gateway.NewCredentialLimiter(time.Now), registry)
	if err != nil {
		t.Fatal(err)
	}
	defer app.Close()
	<-t.Context().Done()
}

func TestWorkerCrashReopen(t *testing.T) {
	for _, engine := range []string{"sqlite", "postgres"} {
		t.Run(engine, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
			defer cancel()
			cfg := testConfig(t)
			dialect := dbx.SQLite
			if engine == "postgres" {
				cfg = postgresAppConfig(t, 3)
				dialect = dbx.Postgres
			}
			cfg.Queues.LeaseDuration = 3 * time.Second
			cfg.Queues.PollInterval = 10 * time.Millisecond
			registry := workerTestHandlers(t, func(context.Context, identity.ProjectScope, json.RawMessage) (json.RawMessage, error) {
				return json.RawMessage("42"), nil
			})
			seed, err := Start(ctx, cfg, discardLogger())
			if err != nil {
				t.Fatal(err)
			}
			_, scope, jobs := enqueueWorkerJobs(t, seed, dialect, registry, 1)
			if err := seed.Close(); err != nil {
				t.Fatal(err)
			}
			path := filepath.Join(t.TempDir(), "config.json")
			contents, err := json.Marshal(cfg)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(path, contents, 0600); err != nil {
				t.Fatal(err)
			}
			child := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestWorkerCrashProcessHelper$")
			child.Env = append(os.Environ(), "NUCLEUS_CRASH_FIXTURE="+path)
			output, err := child.CombinedOutput()
			var exit *exec.ExitError
			if !errors.As(err, &exit) || exit.ExitCode() != 27 {
				t.Fatalf("child did not exit in handler: %v %s", err, output)
			}

			db, err := OpenDatabase(ctx, cfg.Database, true)
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			args := []any{scope.ProjectID(), jobs[0].ID}
			var count int
			if err := db.db.QueryRowContext(ctx, `SELECT count(*) FROM jobs j JOIN job_attempts a ON a.project_id=j.project_id AND a.job_id=j.id
 WHERE j.project_id=? AND j.id=? AND j.state='leased' AND j.lease_token IS NOT NULL
 AND a.attempt=1 AND a.ended_at IS NULL`, args...).Scan(&count); err != nil || count != 1 {
				t.Fatalf("committed abandoned lease count %d: %v", count, err)
			}
			if dialect == dbx.SQLite {
				app, err := start(ctx, cfg, discardLogger(), gateway.NewCredentialLimiter(time.Now), registry)
				if err != nil {
					t.Fatal(err)
				}
				defer app.Close()
			} else {
				done := make(chan error, 1)
				go func() { done <- runWorker(ctx, cfg, registry) }()
				defer func() {
					cancel()
					if err := <-done; err != nil {
						t.Error(err)
					}
				}()
			}
			waitQueue(t, func() bool {
				return db.db.QueryRowContext(ctx, `SELECT count(*) FROM jobs WHERE project_id=? AND id=? AND state='succeeded' AND attempts=2`, args...).Scan(&count) == nil && count == 1
			})
			for i, want := range []string{"expired", "succeeded"} {
				var outcome string
				if err := db.db.QueryRowContext(ctx, "SELECT outcome FROM job_attempts WHERE project_id=? AND job_id=? AND attempt=? AND ended_at IS NOT NULL", scope.ProjectID(), jobs[0].ID, i+1).Scan(&outcome); err != nil || outcome != want {
					t.Fatalf("attempt %d: %q %v", i+1, outcome, err)
				}
			}
		})
	}
}
