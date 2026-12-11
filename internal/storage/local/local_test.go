//go:build linux || windows

package local_test

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/k18labs/nucleus/internal/storage"
	"github.com/k18labs/nucleus/internal/storage/local"
)

const (
	uploadA = "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa"
	uploadB = "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb"
	uploadC = "cccccccc-cccc-4ccc-8ccc-cccccccccccc"
	blobA   = "dddddddd-dddd-4ddd-8ddd-dddddddddddd"
	blobB   = "eeeeeeee-eeee-4eee-8eee-eeeeeeeeeeee"
)

func TestRootIdentityPersistsAcrossMove(t *testing.T) {
	parent := t.TempDir()
	path := filepath.Join(parent, "original")
	store, err := local.New(path)
	if err != nil {
		t.Fatal(err)
	}
	first, err := local.EnsureRootIdentity(path)
	if err != nil || first == "" {
		_ = store.Close()
		t.Fatalf("first root identity = %q, %v", first, err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	moved := filepath.Join(parent, "moved")
	if err := os.Rename(path, moved); err != nil {
		t.Fatal(err)
	}
	reopened, err := local.EnsureRootIdentity(moved)
	if err != nil || reopened != first {
		t.Fatalf("moved root identity = %q, %v; want %q", reopened, err, first)
	}
}

func TestStageReturnsSizeAndDigest(t *testing.T) {
	adapter, _ := newAdapter(t)
	for id, data := range map[string]string{uploadA: "", uploadB: "an exact limit"} {
		staged := stage(t, adapter, id, data)
		if staged.Size() != int64(len(data)) || staged.Digest() != sha256.Sum256([]byte(data)) {
			t.Fatalf("Stage(%q) reported size %d and digest %x", data, staged.Size(), staged.Digest())
		}
	}
}

func TestStageBoundsReadAndCleansPartialFile(t *testing.T) {
	adapter, root := newAdapter(t)
	source := &countingReader{Reader: strings.NewReader(strings.Repeat("large", 8192))}
	_, err := adapter.Stage(t.Context(), testBlobKey(uploadA), source, 75)
	if !errors.Is(err, storage.ErrObjectTooLarge) || source.bytes != 76 {
		t.Fatalf("Stage() consumed %d bytes, error %v, want 76 and ErrObjectTooLarge", source.bytes, err)
	}
	requireEmptyDir(t, filepath.Join(root, "staging"))
}

func TestStageCancellationCleansPartialFile(t *testing.T) {
	adapter, root := newAdapter(t)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	calls := 0
	src := readerFunc(func(p []byte) (int, error) {
		calls++
		if calls == 2 {
			cancel()
		}
		return copy(p, "chunk"), nil
	})
	_, err := adapter.Stage(ctx, testBlobKey(uploadA), src, 100)
	if !errors.Is(err, context.Canceled) || calls != 2 {
		t.Fatalf("Stage() error = %v after %d reads, want cancellation after two reads", err, calls)
	}
	requireEmptyDir(t, filepath.Join(root, "staging"))
}

func TestStageReaderFailureCleansPartialFile(t *testing.T) {
	adapter, root := newAdapter(t)
	failure := errors.New("source failed")
	src := readerFunc(func(p []byte) (int, error) { return copy(p, "chunk"), failure })
	if _, err := adapter.Stage(t.Context(), testBlobKey(uploadA), src, 100); !errors.Is(err, failure) {
		t.Fatalf("Stage() error = %v, want source failure", err)
	}
	requireEmptyDir(t, filepath.Join(root, "staging"))
}

func TestPrivateStorageModes(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows uses a DACL")
	}
	adapter, root := newAdapter(t)
	staged := stage(t, adapter, uploadA, "blob")
	stagedPath := testStagePath(root, uploadA)
	assertPermissions(t, stagedPath, 0o600)
	commit(t, adapter, staged, blobA)
	for _, dir := range []string{root, filepath.Join(root, "staging"), filepath.Join(root, "objects")} {
		assertPermissions(t, dir, 0o700)
	}
	assertPermissions(t, filepath.Join(root, "objects", blobA), 0o600)
}

func TestNewRejectsUnsafeDirectories(t *testing.T) {
	if adapter, err := local.New("relative"); err == nil {
		adapter.Close()
		t.Fatal("New accepted a relative path")
	}
	for _, name := range []string{"root", "staging", "objects"} {
		t.Run(name, func(t *testing.T) {
			root := filepath.Join(t.TempDir(), "root")
			link := root
			if name != "root" {
				adapter, err := local.New(root)
				if err != nil {
					t.Fatal(err)
				}
				if err := adapter.Close(); err != nil {
					t.Fatal(err)
				}
				link = filepath.Join(root, name)
				if err := os.Remove(link); err != nil {
					t.Fatal(err)
				}
			}
			makeSymlink(t, t.TempDir(), link)
			if adapter, err := local.New(root); err == nil {
				adapter.Close()
				t.Fatalf("New accepted a symlink for %s", name)
			}
		})
	}
}

func TestOperationsRejectNoncanonicalIDs(t *testing.T) {
	adapter, _ := newAdapter(t)
	ctx := t.Context()
	staged := stage(t, adapter, uploadA, "blob")
	for _, id := range []string{"", "..", "../" + uploadB, "..\\" + uploadB, uploadB + "/.", uploadB + ":stream", strings.ToUpper(uploadB), "{" + uploadB + "}", uploadB + "\x00"} {
		t.Run(id, func(t *testing.T) {
			if _, err := adapter.Stage(ctx, testBlobKey(id), strings.NewReader("blob"), 4); !errors.Is(err, storage.ErrInvalid) {
				t.Fatalf("Stage() error = %v, want ErrInvalid", err)
			}
			if err := adapter.Commit(ctx, staged, testBlobKey(id)); !errors.Is(err, storage.ErrInvalid) {
				t.Fatalf("Commit() error = %v, want ErrInvalid", err)
			}
			file, err := adapter.Open(ctx, testBlobKey(id))
			if file != nil {
				file.Close()
			}
			if !errors.Is(err, storage.ErrInvalid) {
				t.Fatalf("Open() error = %v, want ErrInvalid", err)
			}
			if err := adapter.Remove(ctx, testBlobKey(id)); !errors.Is(err, storage.ErrInvalid) {
				t.Fatalf("Remove() error = %v, want ErrInvalid", err)
			}
		})
	}
}

func TestObjectOperationsDoNotFollowSymlinks(t *testing.T) {
	adapter, root := newAdapter(t)
	ctx := t.Context()
	commit(t, adapter, stage(t, adapter, uploadA, "first blob"), blobA)
	link := filepath.Join(root, "objects", blobB)
	makeSymlink(t, filepath.Join(root, "objects", blobA), link)
	second := stage(t, adapter, uploadB, "replacement")
	if file, err := adapter.Open(ctx, testBlobKey(blobB)); err == nil {
		file.Close()
		t.Fatal("Open followed an in-root symlink")
	}
	if err := adapter.Commit(ctx, second, testBlobKey(blobB)); !errors.Is(err, storage.ErrConflict) {
		t.Fatalf("Commit() to a symlink = %v, want ErrConflict", err)
	}
	// Refusing Remove and unlinking the symlink itself both keep its target safe.
	_ = adapter.Remove(ctx, testBlobKey(blobB))
	assertContents(t, adapter, blobA, "first blob")
}

func TestStageRejectsExistingSymlink(t *testing.T) {
	adapter, root := newAdapter(t)
	target := filepath.Join(root, "do-not-write")
	if err := os.WriteFile(target, []byte("untouched"), 0o600); err != nil {
		t.Fatal(err)
	}
	makeSymlink(t, target, testStagePath(root, uploadA))
	if _, err := adapter.Stage(t.Context(), testBlobKey(uploadA), strings.NewReader("replacement"), 20); !errors.Is(err, storage.ErrConflict) {
		t.Fatalf("Stage() with occupied name = %v, want ErrConflict", err)
	}
	if data, err := os.ReadFile(target); err != nil || string(data) != "untouched" {
		t.Fatalf("staging touched symlink target: %q, %v", data, err)
	}
}

func TestCommitRejectsReplacedStagingEntry(t *testing.T) {
	for _, name := range []string{"regular file", "symlink"} {
		t.Run(name, func(t *testing.T) {
			adapter, root := newAdapter(t)
			commit(t, adapter, stage(t, adapter, uploadA, "another blob"), blobA)
			staged := stage(t, adapter, uploadB, "original")
			entry := testStagePath(root, uploadB)
			if err := os.Rename(entry, entry+".moved"); err != nil {
				t.Fatal(err)
			}
			if name == "symlink" {
				makeSymlink(t, filepath.Join(root, "objects", blobA), entry)
			} else if err := os.WriteFile(entry, []byte("separate"), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := adapter.Commit(t.Context(), staged, testBlobKey(blobB)); err == nil {
				t.Fatal("Commit accepted a replaced staging entry")
			}
			assertMissing(t, adapter, blobB)
			assertContents(t, adapter, blobA, "another blob")
		})
	}
}

func TestCommitRejectsUnownedStagingToken(t *testing.T) {
	owner, _ := newAdapter(t)
	other, _ := newAdapter(t)
	staged := stage(t, owner, uploadA, "first blob")
	wrongTokens := []struct {
		name  string
		store storage.BlobStore
		token storage.StagedBlob
	}{
		{name: "missing token", store: owner},
		{name: "forged metadata", store: owner, token: forgedBlob{size: staged.Size(), digest: staged.Digest()}},
		{name: "wrapped token", store: owner, token: struct{ storage.StagedBlob }{staged}},
		{name: "different adapter", store: other, token: staged},
	}
	for _, test := range wrongTokens {
		t.Run(test.name, func(t *testing.T) {
			if err := test.store.Commit(t.Context(), test.token, testBlobKey(blobA)); !errors.Is(err, storage.ErrInvalid) {
				t.Fatalf("Commit() with invalid token = %v, want ErrInvalid", err)
			}
			assertMissing(t, test.store, blobA)
		})
	}
	commit(t, owner, staged, blobA)
	if err := owner.Commit(t.Context(), staged, testBlobKey(blobB)); !errors.Is(err, storage.ErrInvalid) {
		t.Fatalf("Commit() with consumed token = %v, want ErrInvalid", err)
	}
	assertContents(t, owner, blobA, "first blob")
	assertMissing(t, owner, blobB)
}

type forgedBlob struct {
	size   int64
	digest [32]byte
}

func (f forgedBlob) Size() int64      { return f.size }
func (f forgedBlob) Digest() [32]byte { return f.digest }

func TestCommitCollisionPreservesOriginal(t *testing.T) {
	adapter, _ := newAdapter(t)
	first := stage(t, adapter, uploadA, "already saved")
	second := stage(t, adapter, uploadB, "other contents")
	commit(t, adapter, first, blobA)
	err := adapter.Commit(t.Context(), second, testBlobKey(blobA))
	if !errors.Is(err, storage.ErrConflict) {
		t.Fatalf("Commit() error = %v, want ErrConflict", err)
	}
	var failure *storage.CommitError
	if !errors.As(err, &failure) || failure.Published {
		t.Fatalf("Commit() error = %+v, want an unpublished conflict", err)
	}
	assertContents(t, adapter, blobA, "already saved")
	commit(t, adapter, second, blobB)
	assertContents(t, adapter, blobB, "other contents")
}

func TestCommitReportsPrepublicationFailureWithOccupiedDestination(t *testing.T) {
	adapter, root := newAdapter(t)
	commit(t, adapter, stage(t, adapter, uploadA, "already saved"), blobA)
	second := stage(t, adapter, uploadB, "different upload")
	if err := os.Remove(testStagePath(root, uploadB)); err != nil {
		t.Fatal(err)
	}

	err := adapter.Commit(t.Context(), second, testBlobKey(blobA))
	var failure *storage.CommitError
	if !errors.As(err, &failure) || failure.Published || !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("Commit() with missing staging file = %+v, want an unpublished missing-file failure", err)
	}
	assertContents(t, adapter, blobA, "already saved")
}

func TestConcurrentCommitPublishesOneCompleteObject(t *testing.T) {
	adapter, root := newAdapter(t)
	other, err := local.New(root)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { other.Close() })
	start := make(chan struct{})
	responses := make(chan error, 2)
	content := []string{strings.Repeat("a", 64*1024), strings.Repeat("b", 64*1024)}
	first := stage(t, adapter, uploadA, content[0])
	second := stage(t, other, uploadB, content[1])
	assertMissing(t, adapter, blobA)
	go func() { <-start; responses <- adapter.Commit(t.Context(), first, testBlobKey(blobA)) }()
	go func() { <-start; responses <- other.Commit(t.Context(), second, testBlobKey(blobA)) }()
	close(start)
	wins := 0
	for range 2 {
		err := <-responses
		if err == nil {
			wins++
		} else if !errors.Is(err, storage.ErrConflict) {
			t.Fatalf("Commit() error = %v, want success or conflict", err)
		}
	}
	if wins != 1 {
		t.Fatalf("%d commits succeeded, want one", wins)
	}
	data := contents(t, adapter, blobA)
	if data != content[0] && data != content[1] {
		t.Fatalf("Open returned %d bytes of incomplete or mixed contents", len(data))
	}
}

func TestRemoveIsIdempotent(t *testing.T) {
	adapter, _ := newAdapter(t)
	commit(t, adapter, stage(t, adapter, uploadA, "blob"), blobA)
	for range 2 {
		if err := adapter.Remove(t.Context(), testBlobKey(blobA)); err != nil {
			t.Fatal(err)
		}
		assertMissing(t, adapter, blobA)
	}
}

func TestReconcileRemovesAbandonedStagesAndPreservesLiveUploads(t *testing.T) {
	before, root := newAdapter(t)
	commit(t, before, stage(t, before, uploadA, "committed"), blobA)
	stage(t, before, uploadB, "abandoned")
	stage(t, before, uploadC, "live")
	if err := before.Close(); err != nil {
		t.Fatal(err)
	}
	after, err := local.New(root)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { after.Close() })
	live := map[storage.UploadKey]struct{}{storage.UploadKey(testBlobKey(uploadC)): {}}
	report, err := after.Reconcile(t.Context(), live)
	if err != nil || report.Removed != 1 || report.Preserved != 1 {
		t.Fatalf("Reconcile() = %+v, %v, want one removed and one preserved", report, err)
	}
	if _, err := os.Stat(testStagePath(root, uploadB)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("abandoned file lookup: %v, want missing", err)
	}
	if data, err := os.ReadFile(testStagePath(root, uploadC)); err != nil || string(data) != "live" {
		t.Fatalf("live reservation: %q, %v", data, err)
	}
	assertContents(t, after, blobA, "committed")
	report, err = after.Reconcile(t.Context(), live)
	if err != nil || report.Removed != 0 || report.Preserved != 1 {
		t.Fatalf("second Reconcile() = %+v, %v, want one preserved", report, err)
	}
}

func TestReconcileRejectsLiveSymlinkAndPreservesTarget(t *testing.T) {
	adapter, root := newAdapter(t)
	commit(t, adapter, stage(t, adapter, uploadA, "committed"), blobA)
	makeSymlink(t, filepath.Join(root, "objects", blobA), testStagePath(root, uploadB))
	report, err := adapter.Reconcile(t.Context(), map[storage.UploadKey]struct{}{storage.UploadKey(testBlobKey(uploadB)): {}})
	if report.Preserved != 0 || err == nil && report.Removed != 1 {
		t.Fatalf("Reconcile did not reject or remove the live symlink: %+v, %v", report, err)
	}
	assertContents(t, adapter, blobA, "committed")
}

func TestReconcilePreservesMatchingLegacyUnscopedStage(t *testing.T) {
	store, root := newAdapter(t)
	stage(t, store, uploadA, "legacy")
	legacy := filepath.Join(root, "staging", uploadA)
	if err := os.Rename(testStagePath(root, uploadA), legacy); err != nil {
		t.Fatal(err)
	}
	live := storage.UploadKey{ProjectID: "unknown-legacy-project", ID: uploadA}
	report, err := store.Reconcile(t.Context(), map[storage.UploadKey]struct{}{live: {}})
	if err != nil || report.Preserved != 1 || report.Removed != 0 {
		t.Fatalf("matching legacy stage was not preserved: %+v, %v", report, err)
	}
	if _, err := store.Stage(t.Context(), storage.BlobKey(live), strings.NewReader("new"), 3); !errors.Is(err, storage.ErrConflict) {
		t.Fatalf("live legacy stage did not block reuse of its physical ID: %v", err)
	}
	report, err = store.Reconcile(t.Context(), nil)
	if err != nil || report.Removed != 1 {
		t.Fatalf("abandoned legacy stage was not removed: %+v, %v", report, err)
	}
}

func TestReconcileRejectsInvalidSnapshotBeforeRemovingStages(t *testing.T) {
	store, _ := newAdapter(t)
	token := stage(t, store, uploadA, "live")
	invalid := storage.UploadKey{ProjectID: "../outside", ID: uploadB}
	if _, err := store.Reconcile(t.Context(), map[storage.UploadKey]struct{}{invalid: {}}); !errors.Is(err, storage.ErrInvalid) {
		t.Fatalf("invalid live snapshot returned %v", err)
	}
	commit(t, store, token, blobA)
	assertContents(t, store, blobA, "live")
}

func TestCommittedBlobKeepsLegacyPathAcrossReopen(t *testing.T) {
	before, root := newAdapter(t)
	commit(t, before, stage(t, before, uploadA, "legacy layout"), blobA)
	if data, err := os.ReadFile(filepath.Join(root, "objects", blobA)); err != nil || string(data) != "legacy layout" {
		t.Fatalf("legacy committed path = %q, %v", data, err)
	}
	if err := before.Close(); err != nil {
		t.Fatal(err)
	}
	after, err := local.New(root)
	if err != nil {
		t.Fatal(err)
	}
	defer after.Close()
	assertContents(t, after, blobA, "legacy layout")
}

func testStagePath(root, id string) string {
	return filepath.Join(root, "staging", hex.EncodeToString([]byte(testBlobKey(id).ProjectID))+"_"+id)
}

func testBlobKey(id string) storage.BlobKey {
	return storage.BlobKey{ProjectID: "local-test", ID: id}
}

func newAdapter(t *testing.T) (storage.BlobStore, string) {
	t.Helper()
	root := filepath.Join(t.TempDir(), "root")
	adapter, err := local.New(root)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := adapter.Close(); err != nil {
			t.Errorf("Close(): %v", err)
		}
	})
	return adapter, root
}

func stage(t *testing.T, adapter storage.BlobStore, id, data string) storage.StagedBlob {
	t.Helper()
	staged, err := adapter.Stage(t.Context(), testBlobKey(id), strings.NewReader(data), int64(len(data)))
	if err != nil {
		t.Fatalf("Stage(): %v", err)
	}
	return staged
}

func commit(t *testing.T, adapter storage.BlobStore, staged storage.StagedBlob, id string) {
	t.Helper()
	if err := adapter.Commit(t.Context(), staged, testBlobKey(id)); err != nil {
		t.Fatalf("Commit(): %v", err)
	}
}

func contents(t *testing.T, adapter storage.BlobStore, id string) string {
	t.Helper()
	file, err := adapter.Open(t.Context(), testBlobKey(id))
	if err != nil {
		t.Fatalf("Open(): %v", err)
	}
	defer file.Close()
	data, err := io.ReadAll(file)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func assertContents(t *testing.T, adapter storage.BlobStore, id, want string) {
	t.Helper()
	if data := contents(t, adapter, id); data != want {
		t.Fatalf("blob contents = %q, want %q", data, want)
	}
}

func assertMissing(t *testing.T, adapter storage.BlobStore, id string) {
	t.Helper()
	file, err := adapter.Open(t.Context(), testBlobKey(id))
	if file != nil {
		file.Close()
	}
	if !errors.Is(err, storage.ErrNotFound) {
		t.Fatalf("Open() error = %v, want ErrNotFound", err)
	}
}

func requireEmptyDir(t *testing.T, dir string) {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil || len(entries) != 0 {
		t.Fatalf("ReadDir(%s) = %v, %v, want empty directory", dir, entries, err)
	}
}

func assertPermissions(t *testing.T, path string, want os.FileMode) {
	t.Helper()
	info, err := os.Lstat(path)
	if err != nil {
		t.Fatal(err)
	}
	if perm := info.Mode().Perm(); perm != want {
		t.Fatalf("%s permissions = %#o, want %#o", path, perm, want)
	}
}

func makeSymlink(t *testing.T, target, path string) {
	t.Helper()
	if err := os.Symlink(target, path); err != nil {
		if runtime.GOOS == "windows" && (errors.Is(err, os.ErrPermission) || strings.Contains(err.Error(), "privilege")) {
			t.Skipf("symlink unavailable: %v", err)
		}
		t.Fatal(err)
	}
}

type readerFunc func([]byte) (int, error)

func (read readerFunc) Read(p []byte) (int, error) { return read(p) }

type countingReader struct {
	io.Reader
	bytes int
}

func (r *countingReader) Read(p []byte) (int, error) {
	n, err := r.Reader.Read(p)
	r.bytes += n
	return n, err
}

func TestSlowStageDoesNotBlockCommit(t *testing.T) {
	adapter, _ := newAdapter(t)
	prepared := stage(t, adapter, uploadA, "ready")
	blocked := make(chan struct{})
	unblock := make(chan struct{})
	staging := make(chan error, 1)
	defer func() {
		close(unblock)
		if err := <-staging; err != nil {
			t.Errorf("slow Stage(): %v", err)
		}
	}()
	go func() {
		_, err := adapter.Stage(t.Context(), testBlobKey(uploadB), readerFunc(func([]byte) (int, error) {
			close(blocked)
			<-unblock
			return 0, io.EOF
		}), 0)
		staging <- err
	}()
	<-blocked
	committed := make(chan error, 1)
	go func() { committed <- adapter.Commit(t.Context(), prepared, testBlobKey(blobA)) }()
	select {
	case err := <-committed:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("commit waited for an unrelated blocked upload reader")
	}
}

func TestStageRejectsReplacementBeforeReturning(t *testing.T) {
	adapter, root := newAdapter(t)
	entry := testStagePath(root, uploadA)
	src := readerFunc(func(p []byte) (int, error) {
		if err := os.Rename(entry, entry+".moved"); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(entry, []byte("separate"), 0o600); err != nil {
			t.Fatal(err)
		}
		return copy(p, "upload"), io.EOF
	})
	if _, err := adapter.Stage(t.Context(), testBlobKey(uploadA), src, 6); err == nil {
		t.Fatal("Stage returned success after its file was replaced")
	}
	if data, err := os.ReadFile(entry); err != nil || string(data) != "separate" {
		t.Fatalf("Stage modified the replacement entry: %q, %v", data, err)
	}
}

func TestReconcilePreservesBlobAfterInterruptedPublication(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("Linux publication can leave both names after a crash")
	}
	adapter, root := newAdapter(t)
	stage(t, adapter, uploadA, "committed bytes")
	staged := testStagePath(root, uploadA)
	object := filepath.Join(root, "objects", blobA)
	if err := os.Link(staged, object); err != nil {
		t.Fatal(err)
	}
	assertMissing(t, adapter, blobA)
	report, err := adapter.Reconcile(t.Context(), map[storage.UploadKey]struct{}{storage.UploadKey(testBlobKey(uploadA)): {}})
	if err != nil || report.Removed != 1 || report.Preserved != 0 {
		t.Fatalf("Reconcile() = %+v, %v, want the completed stage removed", report, err)
	}
	assertContents(t, adapter, blobA, "committed bytes")
}

func TestReconcileProcessesMultipleBatches(t *testing.T) {
	adapter, root := newAdapter(t)
	dir := filepath.Join(root, "staging")
	for i := range 260 {
		name := fmt.Sprintf("aaaaaaaa-aaaa-4aaa-8aaa-%012x", i)
		if err := os.WriteFile(filepath.Join(dir, name), nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	report, err := adapter.Reconcile(t.Context(), nil)
	if err != nil || report.Removed != 260 || report.Preserved != 0 {
		t.Fatalf("Reconcile() = %+v, %v, want 260 removed", report, err)
	}
	requireEmptyDir(t, dir)
}

func TestDiscardOwnStageIsIdempotentAndPreservesReplacement(t *testing.T) {
	a, root := newAdapter(t)
	b, _ := newAdapter(t)
	first := stage(t, a, uploadA, "first")
	other := stage(t, a, uploadB, "other")
	if err := b.Discard(t.Context(), first); !errors.Is(err, storage.ErrInvalid) {
		t.Fatal(err)
	}
	if err := a.Discard(t.Context(), nil); !errors.Is(err, storage.ErrInvalid) {
		t.Fatal(err)
	}
	if err := a.Discard(t.Context(), first); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(testStagePath(root, uploadA)); !errors.Is(err, os.ErrNotExist) {
		t.Fatal(err)
	}
	replacement := stage(t, a, uploadA, "replacement")
	if err := a.Discard(t.Context(), first); err != nil {
		t.Fatal(err)
	}
	if err := a.Commit(t.Context(), first, testBlobKey(blobA)); !errors.Is(err, storage.ErrInvalid) {
		t.Fatal(err)
	}
	if err := a.Commit(t.Context(), replacement, testBlobKey(blobA)); err != nil {
		t.Fatal(err)
	}
	if err := a.Discard(t.Context(), replacement); err != nil {
		t.Fatal(err)
	}
	if err := a.Commit(t.Context(), other, testBlobKey(blobB)); err != nil {
		t.Fatal(err)
	}
	for id, want := range map[string]string{blobA: "replacement", blobB: "other"} {
		buf, err := os.ReadFile(filepath.Join(root, "objects", id))
		if err != nil || string(buf) != want {
			t.Fatal(string(buf), err)
		}
	}
}
