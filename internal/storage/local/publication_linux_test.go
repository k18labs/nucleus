package local

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/k18labs/nucleus/internal/storage"
	"golang.org/x/sys/unix"
)

func TestCommitReportsPublicationWhenDirectorySyncFails(t *testing.T) {
	const (
		uploadID = "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa"
		blobID   = "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb"
		data     = "fresh upload"
	)
	root := filepath.Join(t.TempDir(), "root")
	adapter, err := New(root)
	if err != nil {
		t.Fatal(err)
	}
	defer adapter.Close()
	upload := storage.BlobKey{ProjectID: "local-test", ID: uploadID}
	blob := storage.BlobKey{ProjectID: upload.ProjectID, ID: blobID}
	staged, err := adapter.Stage(t.Context(), upload, strings.NewReader(data), int64(len(data)))
	if err != nil {
		t.Fatal(err)
	}
	objectDir := filepath.Join(root, "objects")
	// Linux accepts an O_PATH dirfd for linkat, but fsync rejects that
	// descriptor. This exercises a real error after successful publication.
	fd, err := unix.Open(objectDir, unix.O_PATH|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		t.Fatal(err)
	}
	fault := os.NewFile(uintptr(fd), objectDir)
	defer fault.Close()
	original := adapter.objects.file
	adapter.objects.file = fault
	err = adapter.Commit(t.Context(), staged, blob)
	adapter.objects.file = original

	var failure *storage.CommitError
	if !errors.As(err, &failure) || !failure.Published || !errors.Is(err, unix.EBADF) || errors.Is(err, storage.ErrConflict) {
		t.Fatalf("Commit() error = %+v, want a published directory-sync failure", err)
	}
	if err := adapter.Discard(t.Context(), staged); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(root, "staging", stageName(upload))); !errors.Is(err, os.ErrNotExist) {
		t.Fatal(err)
	}
	if got, err := os.ReadFile(filepath.Join(objectDir, blobID)); err != nil || string(got) != data {
		t.Fatalf("new destination bytes = %q, %v", got, err)
	}
	if err := adapter.Remove(t.Context(), blob); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(filepath.Join(objectDir, blobID)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("destination after compensation = %v, want it removed", err)
	}
}
