package core

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha1"
	"encoding/base32"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/k18labs/nucleus/internal/auth"
	"github.com/k18labs/nucleus/internal/bootstrap"
	"github.com/k18labs/nucleus/internal/gateway"
	"github.com/k18labs/nucleus/internal/operator_mfa"
	"github.com/k18labs/nucleus/internal/persistence/dbx"
	"github.com/k18labs/nucleus/internal/secrets"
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
		{"locking", "--grep", "@locking"}, {"realtime", "--grep", "@realtime"}, {"mfa", "--grep", "@mfa"}, {"interface", "--grep-invert", "@workflow|@proof|@adoption|@locking|@realtime|@mfa"},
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
	// Each simulated request advances the isolated fixture clock so a browser
	// workflow can exercise multiple protected actions without sleeping for
	// real production rate-limit windows.
	limiterTime := time.Now()
	limiter := gateway.NewCredentialLimiter(func() time.Time {
		limiterTime = limiterTime.Add(time.Minute)
		return limiterTime
	})
	app, err := start(t.Context(), cfg, discardLogger(), limiter, builtInQueueHandlers())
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
	var operatorSeed, auditorSeed string
	var operatorRecovery, auditorRecovery []string
	var initialOperator auth.Credentials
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
		keyring, err := secrets.LoadKeyring(cfg.Security.KeyFile)
		if err != nil {
			t.Fatal(err)
		}
		app.operatorMFA = operator_mfa.NewService(keyring, nil)
		operatorSeed, operatorRecovery, initialOperator = enrollConsoleMFA(t, app, dbx.New(app.db, dbx.SQLite), pw, "operator@example.test", pass)
		roles = nil
	}
	for _, role := range roles {
		if _, err := app.db.Exec(`INSERT INTO operators(id,normalized_email,password_hash,status,created_at,platform_role) VALUES (?,?,?,'active',?,?)`, role, role+"@example.test", hash, time.Now().UTC().Format(time.RFC3339Nano), role); err != nil {
			t.Fatal(err)
		}
	}
	if starter == "" && pattern != "@mfa" {
		operatorSeed, operatorRecovery, initialOperator = enrollConsoleMFA(t, app, dbx.New(app.db, dbx.SQLite), pw, "operator@example.test", pass)
		auditorSeed, auditorRecovery, _ = enrollConsoleMFA(t, app, dbx.New(app.db, dbx.SQLite), pw, "auditor@example.test", pass)
	}
	if initialOperator.AccessToken != "" {
		if _, err := app.db.Exec(`UPDATE sessions SET revoked_at=? WHERE id=?`, time.Now().UTC().Format(time.RFC3339Nano), initialOperator.SessionID); err != nil {
			t.Fatal(err)
		}
	}
	httpServer.Config.Handler = app.server.Handler
	httpServer.Start()
	cmd := exec.CommandContext(t.Context(), "node", "node_modules/@playwright/test/cli.js", "test", "--config", "console/playwright.config.mjs", flag, pattern)
	cmd.Dir = root
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	operatorCodes, _ := json.Marshal(operatorRecovery)
	auditorCodes, _ := json.Marshal(auditorRecovery)
	cmd.Env = append(os.Environ(), "NUCLEUS_TEST_ORIGIN="+origin, "NUCLEUS_TEST_PASSWORD="+pass, "NUCLEUS_TEST_STARTER_ID="+starter, "NUCLEUS_TEST_OPERATOR_SEED="+operatorSeed, "NUCLEUS_TEST_AUDITOR_SEED="+auditorSeed, "NUCLEUS_TEST_OPERATOR_RECOVERY="+string(operatorCodes), "NUCLEUS_TEST_AUDITOR_RECOVERY="+string(auditorCodes))
	if err := cmd.Run(); err != nil {
		t.Fatal(err)
	}
	if starter != "" && !strings.Contains(localCLI("doctor"), "Starter project ID (adopted): "+starter) {
		t.Fatal("doctor did not observe the adopted reservation")
	}
}

func enrollConsoleMFA(t *testing.T, app *App, db *dbx.DB, passwords *auth.PasswordManager, email, password string) (string, []string, auth.Credentials) {
	t.Helper()
	login, err := auth.NewService(db, passwords)
	if err != nil {
		t.Fatal(err)
	}
	result, err := login.AuthenticateOperatorWithMFA(t.Context(), email, password, app.operatorMFA)
	if err != nil || result.Challenge == nil {
		t.Fatalf("start test MFA enrollment: %#v %v", result, err)
	}
	uri, err := login.BeginOperatorEnrollment(t.Context(), app.operatorMFA, result.Challenge.Token)
	if err != nil {
		t.Fatal(err)
	}
	parsed, err := url.Parse(uri)
	if err != nil {
		t.Fatal(err)
	}
	secret := parsed.Query().Get("secret")
	code := consoleTOTP(secret, time.Now())
	completed, err := login.CompleteOperatorEnrollment(t.Context(), app.operatorMFA, result.Challenge.Token, code)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Native().ExecContext(t.Context(), `UPDATE sessions SET revoked_at=? WHERE id=?`, time.Now().UTC().Format(time.RFC3339Nano), completed.Credentials.SessionID); err != nil {
		t.Fatal(err)
	}
	return secret, completed.RecoveryCodes, *completed.Credentials
}

func consoleTOTP(secret string, now time.Time) string {
	key, err := base32.StdEncoding.WithPadding(base32.NoPadding).DecodeString(strings.ToUpper(secret))
	if err != nil {
		panic(err)
	}
	var counter [8]byte
	step := uint64(now.Unix() / 30)
	for i := 7; i >= 0; i-- {
		counter[i] = byte(step)
		step >>= 8
	}
	h := hmac.New(sha1.New, key)
	_, _ = h.Write(counter[:])
	sum := h.Sum(nil)
	offset := sum[len(sum)-1] & 15
	n := (uint32(sum[offset]&127) << 24) | (uint32(sum[offset+1]) << 16) | (uint32(sum[offset+2]) << 8) | uint32(sum[offset+3])
	return fmt.Sprintf("%06d", n%1_000_000)
}
