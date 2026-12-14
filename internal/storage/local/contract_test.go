//go:build linux || windows

package local_test

import (
	"path/filepath"
	"testing"

	"github.com/k18labs/nucleus/internal/storage"
	"github.com/k18labs/nucleus/internal/storage/blobtest"
	"github.com/k18labs/nucleus/internal/storage/local"
)

func TestBlobStoreContract(t *testing.T) {
	root := t.TempDir()
	blobtest.Run(t, func(t *testing.T, namespace string) storage.BlobStore {
		t.Helper()
		store, err := local.New(filepath.Join(root, namespace))
		if err != nil {
			t.Fatal(err)
		}
		return store
	})
}
