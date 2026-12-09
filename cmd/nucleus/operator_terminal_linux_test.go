package main

import (
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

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
