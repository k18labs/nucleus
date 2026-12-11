package conformance_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/k18labs/nucleus/internal/auth"
	"github.com/k18labs/nucleus/internal/config"
	"github.com/k18labs/nucleus/internal/core"
	"github.com/k18labs/nucleus/internal/persistence/sqlite"
	"github.com/k18labs/nucleus/internal/secrets"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
)

type fixture struct {
	t          testing.TB
	db         *sql.DB
	url, token string
	conn       *grpc.ClientConn
	http       *http.Client
}

// Public listeners serve every assertion. SQL only provisions the test identities,
// policy changes and fixtures for operations without a public administrative API.
func startFixture(t testing.TB) *fixture {
	return startFixtureWithPollInterval(t, config.Default().Realtime.PollInterval)
}

func startFixtureWithPollInterval(t testing.TB, realtimePollInterval time.Duration) *fixture {
	t.Helper()
	cfg := config.Default()
	cfg.Realtime.PollInterval = realtimePollInterval
	cfg.Storage.Path = filepath.Join(t.TempDir(), "objects")
	cfg.Database.Path = filepath.Join(t.TempDir(), "test.db")
	cfg.Security.KeyFile = filepath.Join(t.TempDir(), "keys", "master.key")
	if _, err := secrets.EnsureKeyring(cfg.Security.KeyFile, nil); err != nil {
		t.Fatal(err)
	}
	cfg.Server.Listen, cfg.Server.GRPCListen = "127.0.0.1:0", "127.0.0.1:0"
	app, err := core.Start(t.Context(), cfg, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := app.Close(); err != nil {
			t.Error(err)
		}
	})
	db, err := sqlite.Open(t.Context(), cfg.Database.Path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	conn, err := grpc.NewClient(app.GRPCAddr().String(), grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })
	client := &http.Client{Timeout: 10 * time.Second, Transport: &http.Transport{}}
	t.Cleanup(client.CloseIdleConnections)
	f := &fixture{t: t, db: db, conn: conn, url: "http://" + app.Addr().String(), http: client}
	f.exec(`INSERT INTO projects VALUES('alpha','alpha','Alpha','active','now'),('beta','beta','Beta','active','now')`)
	pw, err := auth.NewDefaultPasswordManager(1)
	if err != nil {
		t.Fatal(err)
	}
	hash, err := pw.Hash(t.Context(), "a long test password")
	if err != nil {
		t.Fatal(err)
	}
	f.exec(`INSERT INTO users(project_id,id,email_normalized,password_hash,verified_at,status,created_at) VALUES('alpha','reader','reader@example.test',?,'now','active','now')`, hash)
	f.exec(`INSERT INTO roles VALUES('alpha','editor','editor','["collection.create","collection.read","record.read","record.write","record.delete"]',1)`)
	f.exec(`INSERT INTO memberships VALUES('alpha','user','reader','editor','now')`)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- app.Serve(ctx) }()
	t.Cleanup(func() {
		cancel()
		if err := <-done; err != nil {
			t.Error(err)
		}
	})
	return f
}

func (f *fixture) exec(q string, args ...any) {
	f.t.Helper()
	if _, err := f.db.ExecContext(f.t.Context(), q, args...); err != nil {
		f.t.Fatal(err)
	}
}

func (f *fixture) grant() {
	for _, action := range []string{"collection.create", "collection.read", "record.read", "record.write", "record.delete"} {
		f.exec(`INSERT INTO policies(project_id,id,resource_type,action,effect,expression_json,version,created_at) VALUES('alpha',?,?,?,'allow','{"op":"true"}',1,'now')`, action, strings.Split(action, ".")[0], action)
	}
}

func (f *fixture) login() {
	f.t.Helper()
	out := f.call("POST", "/v1/projects/alpha/auth/login", `{"email":"reader@example.test","password":"a long test password"}`, nil, 200, "")
	f.token = out["access_token"].(string)
}

func (f *fixture) call(method, path, body string, headers map[string]string, want int, code string) map[string]any {
	f.t.Helper()
	req, err := http.NewRequestWithContext(f.t.Context(), method, f.url+path, strings.NewReader(body))
	if err != nil {
		f.t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	if f.token != "" {
		req.Header.Set("Authorization", "Bearer "+f.token)
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := f.http.Do(req)
	if err != nil {
		f.t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != want || resp.Header.Get("X-Request-ID") == "" {
		f.t.Fatalf("%s %s: got %d, want %d and request ID", method, path, resp.StatusCode, want)
	}
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		f.t.Fatal(err)
	}
	if want == http.StatusNoContent {
		if len(raw) != 0 {
			f.t.Fatal("unexpected response body")
		}
		return nil
	}
	var result map[string]any
	if err := json.Unmarshal(raw, &result); err != nil {
		f.t.Fatal(err)
	}
	message, _ := result["message"].(string)
	if code != "" && (result["code"] != code || result["request_id"] != resp.Header.Get("X-Request-ID") || message == "") {
		f.t.Fatalf("invalid error envelope for %s %s", method, path)
	}
	return result
}
