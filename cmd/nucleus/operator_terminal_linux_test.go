package main

import (
	"io"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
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
	"golang.org/x/sys/unix"
)

func TestOperatorEnrollUnixPasswordLineErase(t *testing.T) {
	ctx := t.Context()
	configPath := filepath.Join(t.TempDir(), "nucleus.toml")
	if code := Run(ctx, []string{"init", "--config", configPath}, nil, io.Discard, io.Discard); code != 0 {
		t.Fatalf("init exit code %d", code)
	}

	master, slave := openPasswordPTY(t)
	defer master.Close()
	initialMode, err := unix.IoctlGetTermios(int(slave.Fd()), unix.TCGETS)
	if err != nil {
		t.Fatal(err)
	}
	var stderr lockedBuffer
	completed := make(chan int, 1)
	go func() {
		completed <- Run(ctx, []string{"operator", "enroll", "--config", configPath, "--email", "operator@example.test"}, slave, io.Discard, &stderr)
	}()
	waitAndType := func(prompt, keys string) {
		t.Helper()
		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			mode, err := unix.IoctlGetTermios(int(slave.Fd()), unix.TCGETS)
			if err != nil {
				t.Fatal(err)
			}
			if mode.Lflag&unix.ECHO == 0 && strings.Contains(stderr.String(), prompt) {
				if _, err := io.WriteString(master, keys); err != nil {
					t.Fatal(err)
				}
				return
			}
			time.Sleep(time.Millisecond)
		}
		t.Fatalf("waiting for hidden %q", prompt)
	}
	waitAndType("New account password:", "mistyped first passphrase\x15a long passphrase for tests\r")
	waitAndType("Confirm new account password:", "a long passphrase for mistakes\x17tests\r")
	select {
	case code := <-completed:
		if code != 0 {
			t.Fatalf("enroll exit code %d: %s", code, stderr.String())
		}
	case <-time.After(5 * time.Second):
		t.Fatal("enroll did not finish")
	}
	restored, err := unix.IoctlGetTermios(int(slave.Fd()), unix.TCGETS)
	if err != nil || restored == nil || *restored != *initialMode {
		t.Fatalf("terminal mode was not restored: %v", err)
	}
}

func TestOperatorMFAResetUnixPTYConfirmation(t *testing.T) {
	ctx := t.Context()
	configPath := filepath.Join(t.TempDir(), "nucleus.toml")
	if code := Run(ctx, []string{"init", "--config", configPath}, nil, io.Discard, io.Discard); code != 0 {
		t.Fatalf("init exit code %d", code)
	}

	const email = "operator@example.test"
	const password = "a long passphrase for tests"
	dbPath := filepath.Join(filepath.Dir(configPath), "data", "nucleus.db")
	rawDB, err := nucleussqlite.Open(ctx, dbPath)
	if err != nil {
		t.Fatal(err)
	}
	passwords, err := auth.NewPasswordManager(auth.PasswordParams{MemoryKiB: 8192, Iterations: 1, Threads: 1}, 1)
	if err != nil {
		t.Fatal(err)
	}
	service, err := auth.NewService(dbx.New(rawDB, dbx.SQLite), passwords)
	if err != nil {
		t.Fatal(err)
	}
	token, err := os.ReadFile(filepath.Join(filepath.Dir(configPath), "data", "bootstrap.token"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := service.EnrollOperator(ctx, string(token), email, password); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.LoadFile(configPath)
	if err != nil {
		t.Fatal(err)
	}
	keyring, err := secrets.LoadKeyring(cfg.Security.KeyFile)
	if err != nil {
		t.Fatal(err)
	}
	mfa := operator_mfa.NewService(keyring, nil)
	login, err := service.AuthenticateOperatorWithMFA(ctx, email, password, mfa)
	if err != nil || login.Challenge == nil {
		t.Fatalf("operator login challenge = %#v, %v", login, err)
	}
	uri, err := service.BeginOperatorEnrollment(ctx, mfa, login.Challenge.Token)
	if err != nil {
		t.Fatal(err)
	}
	parsedURI, err := url.Parse(uri)
	if err != nil {
		t.Fatal(err)
	}
	code, err := totp.GenerateCodeCustom(parsedURI.Query().Get("secret"), time.Now().UTC(), totp.ValidateOpts{Period: 30, Skew: 1, Digits: otp.DigitsSix, Algorithm: otp.AlgorithmSHA1})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := service.CompleteOperatorEnrollment(ctx, mfa, login.Challenge.Token, code); err != nil {
		t.Fatal(err)
	}
	if err := rawDB.Close(); err != nil {
		t.Fatal(err)
	}
	rawDB, err = nucleussqlite.Open(ctx, dbPath)
	if err != nil {
		t.Fatal(err)
	}
	var operatorID string
	if err := rawDB.QueryRowContext(ctx, "SELECT id FROM operators WHERE normalized_email=?", email).Scan(&operatorID); err != nil {
		t.Fatal(err)
	}
	if err := rawDB.Close(); err != nil {
		t.Fatal(err)
	}
	phrase := operatorMFAResetConfirmation(operatorID, email)
	run := func(input string) (int, string, string) {
		t.Helper()
		master, slave := openPasswordPTY(t)
		defer master.Close()
		var stderr, stdout lockedBuffer
		completed := make(chan int, 1)
		go func() {
			completed <- Run(ctx, []string{"operator", "mfa", "reset", "--config", configPath, "--operator", operatorID}, slave, &stdout, &stderr)
		}()
		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) && !strings.Contains(stderr.String(), "Type "+strconv.Quote(phrase)+" to continue:") {
			time.Sleep(time.Millisecond)
		}
		if !strings.Contains(stderr.String(), "Type "+strconv.Quote(phrase)+" to continue:") {
			t.Fatalf("reset confirmation prompt not shown: %s", stderr.String())
		}
		if _, err := io.WriteString(master, input+"\r"); err != nil {
			t.Fatal(err)
		}
		select {
		case result := <-completed:
			return result, stderr.String() + stdout.String(), phrase
		case <-time.After(5 * time.Second):
			t.Fatal("MFA reset did not finish")
			return -1, stderr.String() + stdout.String(), phrase
		}
	}

	if code, stderr, _ := run("RESET MFA " + operatorID + " wrong@example.test"); code == 0 || !strings.Contains(stderr, "confirmation did not match") {
		t.Fatalf("incorrect PTY confirmation exit code %d: %s", code, stderr)
	}
	checkDB, err := nucleussqlite.Open(ctx, dbPath)
	if err != nil {
		t.Fatal(err)
	}
	var factors, liveSessions int
	if err := checkDB.QueryRowContext(ctx, "SELECT count(*) FROM operator_mfa_factors").Scan(&factors); err != nil {
		t.Fatal(err)
	}
	if err := checkDB.QueryRowContext(ctx, "SELECT count(*) FROM sessions WHERE revoked_at IS NULL").Scan(&liveSessions); err != nil {
		t.Fatal(err)
	}
	if err := checkDB.Close(); err != nil {
		t.Fatal(err)
	}
	if factors != 1 || liveSessions != 1 {
		t.Fatalf("rejected PTY confirmation changed state: factors=%d live sessions=%d", factors, liveSessions)
	}

	if code, stderr, _ := run(phrase); code != 0 || !strings.Contains(stderr, "operator mfa reset: ok") {
		t.Fatalf("exact PTY confirmation exit code %d: %s", code, stderr)
	}
	checkDB, err = nucleussqlite.Open(ctx, dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer checkDB.Close()
	if err := checkDB.QueryRowContext(ctx, "SELECT count(*) FROM operator_mfa_factors").Scan(&factors); err != nil {
		t.Fatal(err)
	}
	var resets int
	if err := checkDB.QueryRowContext(ctx, "SELECT count(*) FROM audit_events WHERE action='operator.mfa_reset' AND target_id=? AND outcome='success'", operatorID).Scan(&resets); err != nil {
		t.Fatal(err)
	}
	if factors != 0 || resets != 1 {
		t.Fatalf("successful PTY reset state: factors=%d audited resets=%d", factors, resets)
	}
}

func openPasswordPTY(t *testing.T) (*os.File, *os.File) {
	t.Helper()
	master, err := os.OpenFile("/dev/ptmx", os.O_RDWR|unix.O_NOCTTY, 0)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = master.Close() })
	if err := unix.IoctlSetPointerInt(int(master.Fd()), unix.TIOCSPTLCK, 0); err != nil {
		t.Fatal(err)
	}
	index, err := unix.IoctlGetInt(int(master.Fd()), unix.TIOCGPTN)
	if err != nil {
		t.Fatal(err)
	}
	slave, err := os.OpenFile(filepath.Join("/dev/pts", strconv.Itoa(index)), os.O_RDWR|unix.O_NOCTTY, 0)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = slave.Close() })
	return master, slave
}
