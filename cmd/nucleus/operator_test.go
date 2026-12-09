package main

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/k18labs/nucleus/internal/auth"
	"github.com/k18labs/nucleus/internal/persistence/dbx"
	nucleussqlite "github.com/k18labs/nucleus/internal/persistence/sqlite"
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
	if err := run("add", "audit@example.test", "auditor", "first@example.test\n", firstPassword, newPassword, newPassword); err != nil {
		t.Fatal(err)
	}
	if err := run("add", "denied@example.test", "operator", "audit@example.test\n", newPassword, firstPassword, firstPassword); !errors.Is(err, auth.ErrPlatformAccessDenied) {
		t.Fatalf("auditor add: %v", err)
	}
	db, err := nucleussqlite.Open(ctx, filepath.Join(root, "data", "nucleus.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var operators, auditors, liveSessions int
	if err := db.QueryRowContext(ctx, `SELECT count(*) FILTER (WHERE platform_role='operator'), count(*) FILTER (WHERE platform_role='auditor') FROM operators`).Scan(&operators, &auditors); err != nil || operators != 1 || auditors != 1 {
		t.Fatalf("operator/auditor counts = %d/%d, %v", operators, auditors, err)
	}
	if err := db.QueryRowContext(ctx, "SELECT count(*) FROM sessions WHERE revoked_at IS NULL").Scan(&liveSessions); err != nil || liveSessions != 0 {
		t.Fatalf("live local sessions = %d, %v", liveSessions, err)
	}
}
