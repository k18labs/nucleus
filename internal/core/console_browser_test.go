package core

import (
	"crypto/rand"
	"encoding/base64"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/k18labs/nucleus/internal/auth"
	"github.com/k18labs/nucleus/internal/bootstrap"
	"github.com/k18labs/nucleus/internal/persistence/dbx"
)

// Start an isolated real HTTP application with temporary SQLite storage. The
// externally reachable production binary has no test bootstrap endpoint.
func TestConsoleChromium(t *testing.T) {
	if os.Getenv("NUCLEUS_CONSOLE_BROWSER_TEST") != "1" {
		t.Skip("run npm run test:console")
	}
	// Give the multi-account workflow and explicit step-up cases separate
	// installations. Each runs with the production per-IP credential budget.
	for _, group := range []struct{ name, flag, pattern string }{
		{"workflow", "--grep", "@workflow"}, {"proof", "--grep", "@proof"}, {"adoption", "--grep", "@adoption"},
		{"locking", "--grep", "@locking"}, {"realtime", "--grep", "@realtime"}, {"interface", "--grep-invert", "@workflow|@proof|@adoption|@locking|@realtime"},
	} {
		t.Run(group.name, func(t *testing.T) { runConsoleBrowser(t, group.flag, group.pattern) })
	}
}

func runConsoleBrowser(t *testing.T, flag, pattern string) {
	httpServer := httptest.NewUnstartedServer(nil)
	t.Cleanup(httpServer.Close)
	origin := "http://" + httpServer.Listener.Addr().String()
	cfg := testConfig(t)
	root, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}
	configPath := filepath.Join(filepath.Dir(filepath.Dir(cfg.Database.Path)), "nucleus.toml")
	localCLI := func(command string) string {
		t.Helper()
		cmd := exec.CommandContext(t.Context(), "go", "run", "./cmd/nucleus", command, "--config", configPath)
		cmd.Dir = root
		output, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("local CLI %s: %s: %v", command, output, err)
		}
		return string(output)
	}
	var starter string
	if pattern == "@adoption" {
		initOutput := localCLI("init")
		for _, line := range strings.Split(localCLI("doctor"), "\n") {
			if id, ok := strings.CutPrefix(strings.TrimSpace(line), "Starter project ID (unowned): "); ok {
				starter = id
			}
		}
		if starter == "" || !strings.Contains(initOutput, "Starter project ID (unowned): "+starter) {
			t.Fatal("local init and doctor did not identify the same unowned starter")
		}
	}
	cfg.Server.PublicURL = origin
	app, err := Start(t.Context(), cfg, discardLogger())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { app.Close() })
	var random [24]byte
	if _, err := rand.Read(random[:]); err != nil {
		t.Fatal(err)
	}
	pass := base64.RawURLEncoding.EncodeToString(random[:])
	pw, err := auth.NewDefaultPasswordManager(1)
	if err != nil {
		t.Fatal(err)
	}
	hash, err := pw.Hash(t.Context(), pass)
	if err != nil {
		t.Fatal(err)
	}
	roles := []string{"operator", "auditor"}
	if starter != "" {
		// Use the local init credential to enroll the first operator, as the
		// CLI does after it reads a password from the operator's terminal.
		raw, err := bootstrap.ReadEnrollmentToken(t.Context(), dbx.New(app.db, dbx.SQLite), filepath.Join(filepath.Dir(cfg.Database.Path), "bootstrap.token"))
		if err != nil {
			t.Fatal(err)
		}
		service, err := auth.NewService(dbx.New(app.db, dbx.SQLite), pw)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := service.EnrollOperator(t.Context(), raw, "operator@example.test", pass); err != nil {
			t.Fatal(err)
		}
		roles = nil
	}
	for _, role := range roles {
		if _, err := app.db.Exec(`INSERT INTO operators(id,normalized_email,password_hash,status,created_at,platform_role) VALUES (?,?,?,'active',?,?)`, role, role+"@example.test", hash, time.Now().UTC().Format(time.RFC3339Nano), role); err != nil {
			t.Fatal(err)
		}
	}
	httpServer.Config.Handler = app.server.Handler
	httpServer.Start()
	cmd := exec.CommandContext(t.Context(), "node", "node_modules/@playwright/test/cli.js", "test", "--config", "console/playwright.config.mjs", flag, pattern)
	cmd.Dir = root
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	cmd.Env = append(os.Environ(), "NUCLEUS_TEST_ORIGIN="+origin, "NUCLEUS_TEST_PASSWORD="+pass, "NUCLEUS_TEST_STARTER_ID="+starter)
	if err := cmd.Run(); err != nil {
		t.Fatal(err)
	}
	if starter != "" && !strings.Contains(localCLI("doctor"), "Starter project ID (adopted): "+starter) {
		t.Fatal("doctor did not observe the adopted reservation")
	}
}
