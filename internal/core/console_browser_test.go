package core

import (
	"crypto/rand"
	"encoding/base64"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/k18labs/nucleus/internal/auth"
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
		{"workflow", "--grep", "@workflow"}, {"proof", "--grep", "@proof"}, {"interface", "--grep-invert", "@workflow|@proof"},
	} {
		t.Run(group.name, func(t *testing.T) { runConsoleBrowser(t, group.flag, group.pattern) })
	}
}

func runConsoleBrowser(t *testing.T, flag, pattern string) {
	httpServer := httptest.NewUnstartedServer(nil)
	t.Cleanup(httpServer.Close)
	origin := "http://" + httpServer.Listener.Addr().String()
	cfg := testConfig(t)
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
	for _, role := range []string{"operator", "auditor"} {
		if _, err := app.db.Exec(`INSERT INTO operators(id,normalized_email,password_hash,status,created_at,platform_role) VALUES (?,?,?,'active',?,?)`, role, role+"@example.test", hash, time.Now().UTC().Format(time.RFC3339Nano), role); err != nil {
			t.Fatal(err)
		}
	}
	httpServer.Config.Handler = app.server.Handler
	httpServer.Start()
	root, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.CommandContext(t.Context(), "node", "node_modules/@playwright/test/cli.js", "test", "--config", "console/playwright.config.mjs", flag, pattern)
	cmd.Dir = root
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	cmd.Env = append(os.Environ(), "NUCLEUS_TEST_ORIGIN="+origin, "NUCLEUS_TEST_PASSWORD="+pass)
	if err := cmd.Run(); err != nil {
		t.Fatal(err)
	}
}
