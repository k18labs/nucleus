//go:build linux || windows

package local

import (
	"os"
	"testing"
)

func TestCheckFilesystemRejectsSameDirectoryIdentity(t *testing.T) {
	path := t.TempDir()
	staging, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer staging.Close()
	objects, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer objects.Close()

	if err := checkFilesystem(directory{file: staging}, directory{file: objects}); err == nil {
		t.Fatal("checkFilesystem accepted two handles to the same directory")
	}
}
