package main

import (
	"bytes"
	"context"
	"errors"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/k18labs/nucleus/internal/auth"
	"github.com/k18labs/nucleus/internal/config"
	"github.com/k18labs/nucleus/internal/operator_mfa"
	"github.com/k18labs/nucleus/internal/persistence/dbx"
	nucleussqlite "github.com/k18labs/nucleus/internal/persistence/sqlite"
	"github.com/k18labs/nucleus/internal/secrets"
	"github.com/pquerna/otp"
	"github.com/pquerna/otp/totp"
)

func TestInitAfterEnrollmentKeepsBootstrapClosed(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "nucleus.toml")
	args := []string{"init", "--config", path}
	var stdout, stderr bytes.Buffer
	if code := Run(t.Context(), args, nil, &stdout, &stderr); code != 0 {
		t.Fatalf("first init failed: %s", stderr.String())
	}
	tokenPath := filepath.Join(root, "data", "bootstrap.token")
	token, err := os.ReadFile(tokenPath)
	if err != nil {
		t.Fatal(err)
	}
	db, err := nucleussqlite.Open(t.Context(), filepath.Join(root, "data", "nucleus.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	passwords, err := auth.NewPasswordManager(auth.PasswordParams{MemoryKiB: 8192, Iterations: 1, Threads: 1}, 1)
	if err != nil {
		t.Fatal(err)
	}
	service, err := auth.NewService(dbx.New(db, dbx.SQLite), passwords)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := service.EnrollOperator(t.Context(), string(token), "admin@example.test", "a long test password"); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(tokenPath); err != nil {
		t.Fatal(err)
	}
	stdout.Reset()
	if code := Run(t.Context(), args, nil, &stdout, &stderr); code != 0 {
		t.Fatalf("init after enrollment failed: %s", stderr.String())
	}
	if _, err := os.Stat(tokenPath); !os.IsNotExist(err) {
		t.Fatalf("init reopened the bootstrap file: %v", err)
	}
	var count int
	if err := db.QueryRowContext(t.Context(), "SELECT count(*) FROM bootstrap_tokens").Scan(&count); err != nil || count != 1 {
		t.Fatalf("bootstrap rows = %d, %v", count, err)
	}
	if strings.Contains(stdout.String(), "expires") {
		t.Fatal("init advertised bootstrap enrollment after enrollment")
	}
}

func TestOperatorEnrollmentRefusesPipedPasswords(t *testing.T) {
	path := filepath.Join(t.TempDir(), "nucleus.toml")
	var stdout, stderr bytes.Buffer
	if code := Run(t.Context(), []string{"init", "--config", path}, nil, &stdout, &stderr); code != 0 {
		t.Fatalf("init failed: %s", stderr.String())
	}
	stdout.Reset()
	const secret = "a long piped password"
	args := []string{"operator", "enroll", "--config", path, "--email", "admin@example.test"}
	if code := Run(context.Background(), args, strings.NewReader(secret+"\n"+secret+"\n"), &stdout, &stderr); code == 0 ||
		!strings.Contains(stderr.String(), "terminal") || strings.Contains(stdout.String()+stderr.String(), secret) {
		t.Fatalf("piped password returned code %d without the expected terminal requirement", code)
	}
}

func TestOperatorCommandsEnrollAndRequireAnOperatorToAddAccounts(t *testing.T) {
	ctx := t.Context()
	root := t.TempDir()
	path := filepath.Join(root, "nucleus.toml")
	var stdout, stderr bytes.Buffer
	if code := Run(ctx, []string{"init", "--config", path}, nil, &stdout, &stderr); code != 0 {
		t.Fatalf("init failed: %s", stderr.String())
	}
	token, err := os.ReadFile(filepath.Join(root, "data", "bootstrap.token"))
	if err != nil {
		t.Fatal(err)
	}
	const firstPassword = "first long test password"
	const newPassword = "new long test password"
	run := func(command, email, role, promptInput string, secrets ...string) error {
		t.Helper()
		stdout.Reset()
		stderr.Reset()
		args := []string{command, "--config", path}
		if email != "" {
			args = append(args, "--email", email)
		}
		if role != "" {
			args = append(args, "--role", role)
		}
		err := runOperator(ctx, args, strings.NewReader(promptInput), &stdout, &stderr, func() (string, error) {
			if len(secrets) == 0 {
				return "", errors.New("unexpected password prompt")
			}
			secret := secrets[0]
			secrets = secrets[1:]
			return secret, nil
		})
		output := stdout.String() + stderr.String()
		if strings.Contains(output, string(token)) || strings.Contains(output, firstPassword) || strings.Contains(output, newPassword) {
			t.Fatal("operator command printed a secret")
		}
		return err
	}
	if err := run("enroll", "", "", "first@example.test\n", firstPassword, newPassword); err == nil {
		t.Fatal("enrollment accepted mismatched passwords")
	}
	if err := run("enroll", "", "", "first@example.test\n", firstPassword, firstPassword); err != nil {
		t.Fatal(err)
	}
	if err := run("enroll", "second@example.test", "", "", firstPassword, firstPassword); err == nil {
		t.Fatal("enrollment accepted a second operator")
	}
	cfg, err := config.LoadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	db, err := nucleussqlite.Open(ctx, filepath.Join(root, "data", "nucleus.db"))
	if err != nil {
		t.Fatal(err)
	}
	passwords, err := auth.NewPasswordManager(auth.PasswordParams{MemoryKiB: 8192, Iterations: 1, Threads: 1}, 1)
	if err != nil {
		t.Fatal(err)
	}
	authService, err := auth.NewService(dbx.New(db, dbx.SQLite), passwords)
	if err != nil {
		t.Fatal(err)
	}
	keyring, err := secrets.LoadKeyring(cfg.Security.KeyFile)
	if err != nil {
		t.Fatal(err)
	}
	mfa := operator_mfa.NewService(keyring, nil)
	enrollMFA := func(email, password string) ([]string, string) {
		t.Helper()
		login, err := authService.AuthenticateOperatorWithMFA(ctx, email, password, mfa)
		if err != nil || login.Challenge == nil {
			t.Fatalf("operator login challenge = %#v, %v", login, err)
		}
		provisioningURI, err := authService.BeginOperatorEnrollment(ctx, mfa, login.Challenge.Token)
		if err != nil {
			t.Fatal(err)
		}
		parsedURI, err := url.Parse(provisioningURI)
		if err != nil {
			t.Fatal(err)
		}
		secret := parsedURI.Query().Get("secret")
		enrollCode, err := totp.GenerateCodeCustom(secret, time.Now().UTC(), totp.ValidateOpts{Period: 30, Skew: 1, Digits: otp.DigitsSix, Algorithm: otp.AlgorithmSHA1})
		if err != nil {
			t.Fatal(err)
		}
		enrolled, err := authService.CompleteOperatorEnrollment(ctx, mfa, login.Challenge.Token, enrollCode)
		if err != nil || len(enrolled.RecoveryCodes) != operator_mfa.RecoveryCodeCount {
			t.Fatalf("operator enrollment result = %d recovery codes, %v", len(enrolled.RecoveryCodes), err)
		}
		if err := authService.LogoutAccess(ctx, "", enrolled.Credentials.AccessToken); err != nil {
			t.Fatal(err)
		}
		stepUpCode, err := totp.GenerateCodeCustom(secret, time.Now().Add(30*time.Second).UTC(), totp.ValidateOpts{Period: 30, Skew: 1, Digits: otp.DigitsSix, Algorithm: otp.AlgorithmSHA1})
		if err != nil {
			t.Fatal(err)
		}
		return enrolled.RecoveryCodes, stepUpCode
	}
	firstRecoveryCodes, firstStepUpCode := enrollMFA("first@example.test", firstPassword)
	promptInput := "first@example.test\naudit@example.test\n"
	if err := run("add", "", "auditor", promptInput, firstPassword, firstRecoveryCodes[0], firstStepUpCode, newPassword, newPassword); err != nil {
		t.Fatalf("MFA-protected operator add: %v", err)
	}
	auditorRecoveryCodes, auditorStepUpCode := enrollMFA("audit@example.test", newPassword)
	if err := run("add", "other@example.test", "operator", "audit@example.test\n", newPassword, auditorRecoveryCodes[0], auditorStepUpCode, newPassword, newPassword); !errors.Is(err, auth.ErrPlatformAccessDenied) {
		t.Fatalf("auditor added another account: %v", err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	db, err = nucleussqlite.Open(ctx, filepath.Join(root, "data", "nucleus.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var operators, auditors, liveSessions int
	if err := db.QueryRowContext(ctx, `SELECT count(*) FILTER (WHERE platform_role='operator'), count(*) FILTER (WHERE platform_role='auditor') FROM operators`).Scan(&operators, &auditors); err != nil || operators != 1 || auditors != 1 {
		t.Fatalf("operator/auditor counts = %d/%d, %v", operators, auditors, err)
	}
	var sessionRows string
	_ = db.QueryRowContext(ctx, "SELECT group_concat(id || '/' || coalesce(revoked_at, 'live')) FROM sessions").Scan(&sessionRows)
	if err := db.QueryRowContext(ctx, "SELECT count(*) FROM sessions WHERE revoked_at IS NULL").Scan(&liveSessions); err != nil || liveSessions != 0 {
		t.Fatalf("live local sessions = %d, %v rows=%s", liveSessions, err, sessionRows)
	}
}

func TestOperatorMFAResetRequiresTerminalConfirmation(t *testing.T) {
	var stdout, stderr bytes.Buffer
	err := runOperatorMFAReset(context.Background(), []string{"reset", "--operator", "operator-1"}, strings.NewReader("RESET MFA operator-1\n"), &stdout, &stderr)
	if err == nil || !strings.Contains(err.Error(), "interactive terminal") || stdout.Len() != 0 {
		t.Fatalf("piped reset confirmation = %v, output=%q", err, stdout.String())
	}
}

func TestOperatorMFAResetTargetValidation(t *testing.T) {
	for _, id := range []string{"operator-1", "A_9", "0123456789abcdef0123456789abcdef0123"} {
		if !operatorResetIDValid(id) {
			t.Errorf("valid reset target %q was rejected", id)
		}
	}
	for _, id := range []string{"", "../operator", "operator;drop", "operator id", "operator@example.test", strings.Repeat("a", 37)} {
		if operatorResetIDValid(id) {
			t.Errorf("invalid reset target %q was accepted", id)
		}
	}
}

func TestOperatorMFAResetConfirmationBindsIdentity(t *testing.T) {
	phrase := operatorMFAResetConfirmation("operator-1", "admin@example.test")
	if phrase != "RESET MFA operator-1 admin@example.test" {
		t.Fatalf("confirmation phrase = %q", phrase)
	}
	if phrase == operatorMFAResetConfirmation("operator-1", "other@example.test") {
		t.Fatal("confirmation phrase did not change when target email changed")
	}
	for _, input := range []string{
		"RESET MFA operator-1\n",
		"RESET MFA operator-1 other@example.test\n",
		"reset mfa operator-1 admin@example.test\n",
		" RESET MFA operator-1 admin@example.test\n",
		"RESET MFA  operator-1 admin@example.test\n",
		"RESET MFA operator-1  admin@example.test\n",
		"RESET MFA operator-1 admin@example.test \n",
		"RESET MFA operator-1 admin@example.test\r\ntrailing input\n",
	} {
		if strings.TrimRight(input, "\r\n") == phrase {
			t.Fatalf("wrong target confirmation unexpectedly matched: %q", input)
		}
	}
	if strings.TrimRight(phrase+"\r\n", "\r\n") != phrase {
		t.Fatal("exact phrase with Windows CRLF line ending did not normalize to the confirmation")
	}
}
