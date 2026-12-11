//go:build !windows

package bootstrap

import (
	"os"
	"testing"
)

func exposeTokenFile(t *testing.T, path string) {
	t.Helper()
	if err := os.Chmod(path, 0o644); err != nil {
		t.Fatal(err)
	}
}
