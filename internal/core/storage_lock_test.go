package core

import (
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestStorageRootLockProtectsOtherDatabases(t *testing.T) {
	first, second := testConfig(t), testConfig(t)
	second.Storage.Path = first.Storage.Path
	app, err := Start(t.Context(), first, discardLogger())
	if err != nil {
		t.Fatal(err)
	}
	defer app.Close()
	stage := filepath.Join(first.Storage.Path, "staging", "live")
	if err = os.WriteFile(stage, []byte("upload"), 0600); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(os.Args[0], "-test.run=^TestStorageLockHelper$")
	cmd.Env = append(os.Environ(), "NUCLEUS_STORAGE_LOCK_HELPER="+first.Storage.Path)
	if out, err := cmd.CombinedOutput(); err == nil || !strings.Contains(string(out), "already in use") {
		t.Fatalf("second process got %q, %v", out, err)
	}
	if other, err := Start(t.Context(), second, discardLogger()); err == nil {
		other.Close()
		t.Fatal("shared root opened with another database")
	}
	if data, err := os.ReadFile(stage); err != nil || string(data) != "upload" {
		t.Fatal("second startup reconciled a live stage", err)
	}
	if err = app.Close(); err != nil {
		t.Fatal(err)
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	second.Server.Listen = ln.Addr().String()
	if other, err := Start(t.Context(), second, discardLogger()); err == nil {
		other.Close()
		t.Fatal("occupied listener accepted")
	}
	second.Server.Listen = "127.0.0.1:0"
	other, err := Start(t.Context(), second, discardLogger())
	if err != nil {
		t.Fatal("failed startup retained root lock", err)
	}
	other.Close()
}
func TestStorageLockHelper(t *testing.T) {
	path := os.Getenv("NUCLEUS_STORAGE_LOCK_HELPER")
	if path == "" {
		return
	}
	lock, err := AcquireStorageLock(path)
	if err != nil {
		t.Fatal(err)
	}
	if err = lock.Close(); err != nil {
		t.Fatal(err)
	}
}
