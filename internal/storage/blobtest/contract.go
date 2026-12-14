// Package blobtest exercises the storage contract reused by blob adapters.
package blobtest

import (
	"errors"
	"io"
	"strings"
	"testing"

	"github.com/k18labs/nucleus/internal/storage"
)

const (
	projectA = "a0000000-0000-4000-8000-000000000001"
	projectB = "a0000000-0000-4000-8000-000000000002"
	uploadID = "a0000000-0000-4000-8000-000000000003"
	otherID  = "a0000000-0000-4000-8000-000000000004"
	blobID   = "a0000000-0000-4000-8000-000000000005"
)

// Run tests the shared BlobStore contract. Reopening one namespace must reuse
// its bytes. Separate namespaces must start empty.
func Run(t *testing.T, open func(t *testing.T, namespace string) storage.BlobStore) {
	t.Helper()
	a := storage.BlobKey{ProjectID: projectA, ID: uploadID}
	b := storage.BlobKey{ProjectID: projectB, ID: uploadID}

	t.Run("commit checks the staging project", func(t *testing.T) {
		store := open(t, "commit")
		defer checkClose(t, store)
		token := stage(t, store, a, "original")
		wrong := storage.BlobKey{ProjectID: projectB, ID: blobID}
		if err := store.Commit(t.Context(), token, wrong); !errors.Is(err, storage.ErrInvalid) {
			t.Fatalf("commit with another project returned %v", err)
		}
		failed, err := store.Open(t.Context(), wrong)
		if failed != nil {
			failed.Close()
		}
		if !errors.Is(err, storage.ErrNotFound) {
			t.Fatalf("cross-project commit left a destination: %v", err)
		}
		correct := storage.BlobKey{ProjectID: projectA, ID: blobID}
		if err := store.Commit(t.Context(), token, correct); err != nil {
			t.Fatalf("commit with the staging project: %v", err)
		}
		if got := read(t, store, correct); got != "original" {
			t.Fatalf("committed bytes = %q", got)
		}
	})

	t.Run("discard preserves the other project stage", func(t *testing.T) {
		store := open(t, "discard")
		defer checkClose(t, store)
		first := stage(t, store, a, "discard me")
		second := stage(t, store, b, "keep me")
		if err := store.Discard(t.Context(), first); err != nil {
			t.Fatal(err)
		}
		if err := store.Commit(t.Context(), second, b); err != nil {
			t.Fatalf("other project's stage did not survive discard: %v", err)
		}
		if got := read(t, store, b); got != "keep me" {
			t.Fatalf("other project's committed bytes = %q", got)
		}
	})

	t.Run("reconcile preserves scoped live stages after reopening", func(t *testing.T) {
		other := storage.BlobKey{ProjectID: projectA, ID: otherID}
		func() {
			before := open(t, "recovery")
			defer checkClose(t, before)
			stage(t, before, a, "stale")
			stage(t, before, b, "live in B")
			stage(t, before, other, "live in A")
		}()

		after := open(t, "recovery")
		defer checkClose(t, after)
		live := map[storage.UploadKey]struct{}{storage.UploadKey(b): {}, storage.UploadKey(other): {}}
		report, err := after.Reconcile(t.Context(), live)
		if err != nil || report.Removed != 1 || report.Preserved != 2 {
			t.Fatalf("reconcile = %+v, %v; want one stale and two live stages", report, err)
		}
		for _, key := range []storage.BlobKey{b, other} {
			replacement, err := after.Stage(t.Context(), key, strings.NewReader("replacement"), 20)
			if errors.Is(err, storage.ErrConflict) {
				continue // Stores may enforce one stage per upload ID.
			}
			if err != nil || replacement == nil {
				t.Fatalf("could not restage live upload %v: %v", key, err)
			}
			if err := after.Discard(t.Context(), replacement); err != nil {
				t.Fatalf("discarding replacement stage for %v: %v", key, err)
			}
		}
		replacement := stage(t, after, a, "replacement")
		if err := after.Discard(t.Context(), replacement); err != nil {
			t.Fatal(err)
		}
	})
}

func stage(t *testing.T, store storage.BlobStore, key storage.BlobKey, body string) storage.StagedBlob {
	t.Helper()
	token, err := store.Stage(t.Context(), key, strings.NewReader(body), int64(len(body)))
	if err != nil {
		t.Fatalf("stage %v: %v", key, err)
	}
	return token
}

func read(t *testing.T, store storage.BlobStore, key storage.BlobKey) string {
	t.Helper()
	f, err := store.Open(t.Context(), key)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	data, err := io.ReadAll(f)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func checkClose(t *testing.T, store storage.BlobStore) {
	t.Helper()
	if err := store.Close(); err != nil {
		t.Error(err)
	}
}
