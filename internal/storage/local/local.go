// Package local stores opaque blob IDs in private directories on a local filesystem.
package local

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/k18labs/nucleus/internal/storage"
)

const (
	stagingName = "staging"
	objectsName = "objects"
)

var (
	errUnsafeEntry = errors.New("unsafe local storage entry")
	errHardLink    = fmt.Errorf("%w: unexpected hard links", errUnsafeEntry)
)

type directory struct {
	root *os.Root
	file *os.File
}

func (d directory) close() error {
	return errors.Join(d.file.Close(), d.root.Close())
}

// Adapter owns separate directory handles for staged and committed data.
type Adapter struct {
	staging directory
	objects directory

	// Close waits for operations using the handles. Reconcile waits for Stage
	// and Commit, which can otherwise operate on independent uploads.
	mu        sync.RWMutex
	stagingMu sync.RWMutex
	closed    bool
	closeErr  error
}

var _ storage.BlobStore = (*Adapter)(nil)

type stageToken struct {
	size   int64
	digest [sha256.Size]byte

	mu        sync.Mutex
	owner     *Adapter
	key       storage.BlobKey
	info      os.FileInfo
	consumed  bool
	discarded bool
}

func (t *stageToken) Size() int64               { return t.size }
func (t *stageToken) Digest() [sha256.Size]byte { return t.digest }

// New opens or creates a private local store at an absolute path.
func New(path string) (*Adapter, error) {
	if !filepath.IsAbs(path) {
		return nil, fmt.Errorf("%w: local storage root must be absolute", storage.ErrInvalid)
	}
	if err := checkPlatform(path); err != nil {
		return nil, err
	}
	root, err := openStoragePath(filepath.Clean(path))
	if err != nil {
		return nil, fmt.Errorf("open storage root: %w", err)
	}
	defer root.close()

	staging, err := openDirectory(root, stagingName, true)
	if err != nil {
		return nil, fmt.Errorf("open staging directory: %w", err)
	}
	objects, err := openDirectory(root, objectsName, true)
	if err != nil {
		return nil, errors.Join(fmt.Errorf("open objects directory: %w", err), staging.close())
	}
	if err := checkFilesystem(staging, objects); err != nil {
		return nil, errors.Join(err, staging.close(), objects.close())
	}
	return &Adapter{staging: staging, objects: objects}, nil
}

func openStoragePath(path string) (directory, error) {
	volume := filepath.VolumeName(path)
	if volume != "" && (len(volume) != 2 || volume[1] != ':') {
		return directory{}, fmt.Errorf("%w: local storage requires a local volume", storage.ErrInvalid)
	}
	separator := string(filepath.Separator)
	var names []string
	for rest := strings.TrimPrefix(path[len(volume):], separator); rest != ""; {
		name, next, _ := strings.Cut(rest, separator)
		names = append(names, name)
		rest = next
	}
	if len(names) == 0 {
		return directory{}, fmt.Errorf("%w: local storage cannot use a volume root", storage.ErrInvalid)
	}

	root, err := os.OpenRoot(volume + separator)
	if err != nil {
		return directory{}, err
	}
	file, err := root.Open(".")
	if err != nil {
		return directory{}, errors.Join(err, root.Close())
	}
	current := directory{root: root, file: file}
	for i, name := range names {
		next, err := openDirectory(current, name, i == len(names)-1)
		closeErr := current.close()
		if err != nil {
			return directory{}, errors.Join(err, closeErr)
		}
		if closeErr != nil {
			return directory{}, errors.Join(closeErr, next.close())
		}
		current = next
	}
	return current, nil
}

func openDirectory(parent directory, name string, private bool) (directory, error) {
	created := false
	before, err := parent.root.Lstat(name)
	if errors.Is(err, os.ErrNotExist) {
		if err := makeDirectory(parent, name); err != nil && !errors.Is(err, os.ErrExist) {
			return directory{}, err
		} else {
			created = err == nil
		}
		before, err = parent.root.Lstat(name)
	}
	if err != nil {
		return directory{}, err
	}
	if !before.IsDir() {
		return directory{}, fmt.Errorf("%w: %q is not a directory", errUnsafeEntry, name)
	}
	root, err := parent.root.OpenRoot(name)
	if err != nil {
		return directory{}, err
	}
	file, err := root.Open(".")
	if err != nil {
		return directory{}, errors.Join(err, root.Close())
	}
	dir := directory{root: root, file: file}
	info, err := file.Stat()
	if err == nil && (!info.IsDir() || !os.SameFile(before, info)) {
		err = fmt.Errorf("%w: directory %q changed while opening", errUnsafeEntry, name)
	}
	if err == nil && private {
		err = checkPrivate(file, info)
	}
	if err == nil && created {
		err = syncDirectory(parent)
	}
	if err != nil {
		return directory{}, errors.Join(err, dir.close())
	}
	return dir, nil
}

func stageName(key storage.BlobKey) string {
	// Encoding the project spelling separates even case variants on NTFS.
	return hex.EncodeToString([]byte(key.ProjectID)) + "_" + key.ID
}

// Stage streams up to maxBytes into a new staging file and computes SHA-256.
func (a *Adapter) Stage(ctx context.Context, key storage.BlobKey, src io.Reader, maxBytes int64) (_ storage.StagedBlob, err error) {
	if !key.Valid() || src == nil || maxBytes < 0 {
		return nil, storage.ErrInvalid
	}
	a.mu.RLock()
	defer a.mu.RUnlock()
	if err := a.check(ctx); err != nil {
		return nil, err
	}
	a.stagingMu.RLock()
	defer a.stagingMu.RUnlock()

	// A legacy entry does not identify its project. Preserve the old
	// collision behavior until reconciliation can remove it safely.
	if _, err := a.staging.root.Lstat(key.ID); err == nil {
		return nil, storage.ErrConflict
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("inspect legacy staged upload: %w", err)
	}
	name := stageName(key)
	file, err := createStage(a.staging, name)
	if errors.Is(err, os.ErrExist) {
		return nil, storage.ErrConflict
	}
	if err != nil {
		return nil, fmt.Errorf("create staged upload: %w", err)
	}
	created, err := file.Stat()
	if err != nil {
		return nil, errors.Join(err, file.Close())
	}
	defer func() {
		if err != nil {
			err = errors.Join(err, removeStage(a.staging, name, created))
		}
	}()

	digest := sha256.New()
	size, streamErr := stream(ctx, io.MultiWriter(file, digest), src, maxBytes)
	if streamErr == nil {
		streamErr = file.Sync()
	}
	if err := errors.Join(streamErr, file.Close()); err != nil {
		return nil, fmt.Errorf("write staged upload: %w", err)
	}
	// The name must still identify the file we wrote. On Windows the last
	// write time is only guaranteed to be current after the writer closes.
	info, err := a.staging.root.Lstat(name)
	if err != nil {
		return nil, fmt.Errorf("stat staged upload: %w", err)
	}
	if !info.Mode().IsRegular() || !os.SameFile(created, info) || info.Size() != size {
		return nil, fmt.Errorf("%w: staging entry changed while writing", errUnsafeEntry)
	}
	if err := syncDirectory(a.staging); err != nil {
		return nil, fmt.Errorf("sync staging directory: %w", err)
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	token := &stageToken{size: size, owner: a, key: key, info: info}
	digest.Sum(token.digest[:0])
	return token, nil
}

func removeStage(staging directory, name string, owned os.FileInfo) error {
	current, err := staging.root.Lstat(name)
	switch {
	case errors.Is(err, os.ErrNotExist):
		return nil
	case err != nil:
		return err
	case !os.SameFile(owned, current):
		return fmt.Errorf("%w: staging entry changed before cleanup", errUnsafeEntry)
	}
	err = unlinkFile(staging, name)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	return syncDirectory(staging)
}

func stream(ctx context.Context, dst io.Writer, src io.Reader, limit int64) (int64, error) {
	buf := make([]byte, 32*1024)
	var size int64
	for emptyReads := 0; ; {
		if err := ctx.Err(); err != nil {
			return size, err
		}

		remaining := limit - size
		chunk := buf
		if remaining < int64(len(chunk)) {
			chunk = chunk[:remaining+1]
		}
		n, readErr := src.Read(chunk)
		if err := ctx.Err(); err != nil {
			return size, err
		}
		if n < 0 || n > len(chunk) {
			return size, fmt.Errorf("upload reader returned an invalid byte count")
		}
		if int64(n) > remaining {
			return size, storage.ErrObjectTooLarge
		}
		if n > 0 {
			written, err := dst.Write(chunk[:n])
			size += int64(written)
			if err != nil {
				return size, err
			}
			if written != n {
				return size, io.ErrShortWrite
			}
			emptyReads = 0
		} else {
			emptyReads++
		}
		if readErr == io.EOF {
			return size, nil
		}
		if readErr != nil {
			return size, readErr
		}
		if emptyReads == 100 {
			return size, io.ErrNoProgress
		}
	}
}

// Commit publishes the staged file under a fresh blob ID. A collision leaves
// both the existing blob and the staged upload intact. CommitError reports
// whether this call created the destination before returning an error.
func (a *Adapter) Commit(ctx context.Context, staged storage.StagedBlob, key storage.BlobKey) (err error) {
	published := false
	defer func() {
		if err != nil {
			err = &storage.CommitError{Published: published, Err: err}
		}
	}()

	token, _ := staged.(*stageToken)
	if !key.Valid() || token == nil || token.owner != a || key.ProjectID != token.key.ProjectID {
		return storage.ErrInvalid
	}
	a.mu.RLock()
	defer a.mu.RUnlock()
	if err := a.check(ctx); err != nil {
		return err
	}
	a.stagingMu.RLock()
	defer a.stagingMu.RUnlock()
	token.mu.Lock()
	defer token.mu.Unlock()
	if token.consumed {
		return storage.ErrInvalid
	}

	name := stageName(token.key)
	file, info, err := openRegular(a.staging, name, true)
	if err != nil {
		return fmt.Errorf("open staged upload for commit: %w", err)
	}
	defer func() { err = errors.Join(err, file.Close()) }()
	if !os.SameFile(token.info, info) || token.info.Size() != info.Size() || !token.info.ModTime().Equal(info.ModTime()) {
		return fmt.Errorf("%w: staged upload changed before commit", errUnsafeEntry)
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	published, err = publish(a.staging, name, file, info, a.objects, key.ID)
	if published {
		token.consumed = true
		token.discarded = err == nil
	}
	if err != nil {
		return fmt.Errorf("commit staged upload: %w", err)
	}
	return nil
}

// Discard removes only the owned staging entry. It also handles an interrupted
// publication that left a second link in staging. It never opens the destination.
func (a *Adapter) Discard(ctx context.Context, staged storage.StagedBlob) error {
	token, ok := staged.(*stageToken)
	if !ok || token == nil || token.owner != a {
		return storage.ErrInvalid
	}
	a.mu.RLock()
	defer a.mu.RUnlock()
	if err := a.check(ctx); err != nil {
		return err
	}
	a.stagingMu.RLock()
	defer a.stagingMu.RUnlock()
	token.mu.Lock()
	defer token.mu.Unlock()
	if token.discarded {
		return nil
	}
	if err := removeStage(a.staging, stageName(token.key), token.info); err != nil {
		return err
	}
	token.consumed = true
	token.discarded = true
	return nil
}

// Open returns a read-only handle to a committed object. Local objects retain
// their global opaque ID pathname. The service authorizes their project.
func (a *Adapter) Open(ctx context.Context, key storage.BlobKey) (io.ReadCloser, error) {
	if !key.Valid() {
		return nil, storage.ErrInvalid
	}
	a.mu.RLock()
	defer a.mu.RUnlock()
	if err := a.check(ctx); err != nil {
		return nil, err
	}
	file, _, err := openRegular(a.objects, key.ID, false)
	if errors.Is(err, os.ErrNotExist) || errors.Is(err, errHardLink) {
		return nil, storage.ErrNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("open committed blob: %w", err)
	}
	return file, nil
}

// Remove unlinks a committed object. An absent blob is already removed.
func (a *Adapter) Remove(ctx context.Context, key storage.BlobKey) error {
	if !key.Valid() {
		return storage.ErrInvalid
	}
	a.mu.RLock()
	defer a.mu.RUnlock()
	if err := a.check(ctx); err != nil {
		return err
	}
	err := unlinkFile(a.objects, key.ID)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("remove committed blob: %w", err)
	}
	return syncDirectory(a.objects)
}

// Reconcile removes abandoned staging entries using a stable snapshot of live
// upload reservations. It never accesses the committed objects directory.
func (a *Adapter) Reconcile(ctx context.Context, live map[storage.UploadKey]struct{}) (report storage.RecoveryReport, err error) {
	liveStages := make(map[string]struct{}, len(live))
	for upload := range live {
		key := storage.BlobKey(upload)
		if !key.Valid() {
			return report, storage.ErrInvalid
		}
		liveStages[stageName(key)] = struct{}{}
		// An old unscoped stage can match any live reservation for this ID.
		liveStages[key.ID] = struct{}{}
	}
	a.mu.RLock()
	defer a.mu.RUnlock()
	if err := a.check(ctx); err != nil {
		return report, err
	}
	a.stagingMu.Lock()
	defer a.stagingMu.Unlock()
	dir, err := a.staging.root.Open(".")
	if err != nil {
		return report, err
	}
	defer func() {
		err = errors.Join(err, dir.Close())
		if report.Removed > 0 {
			err = errors.Join(err, syncDirectory(a.staging))
		}
	}()

	for {
		if err := ctx.Err(); err != nil {
			return report, err
		}
		entries, readErr := dir.ReadDir(128)
		for _, entry := range entries {
			if err := ctx.Err(); err != nil {
				return report, err
			}
			name := entry.Name()
			if _, live := liveStages[name]; live && entry.Type().IsRegular() {
				file, _, err := openRegular(a.staging, name, false)
				if err == nil {
					if err := file.Close(); err != nil {
						return report, err
					}
					report.Preserved++
					continue
				}
				if !errors.Is(err, errUnsafeEntry) && !errors.Is(err, os.ErrNotExist) {
					return report, err
				}
			}
			err := unlinkFile(a.staging, name)
			switch {
			case err == nil:
				report.Removed++
			case !errors.Is(err, os.ErrNotExist):
				return report, fmt.Errorf("remove abandoned staging entry: %w", err)
			}
		}
		if readErr == io.EOF {
			return report, nil
		}
		if readErr != nil {
			return report, readErr
		}
	}
}

func (a *Adapter) check(ctx context.Context) error {
	if a.closed {
		return os.ErrClosed
	}
	return ctx.Err()
}

// Close releases the adapter's handles. It can be called more than once.
func (a *Adapter) Close() error {
	a.mu.Lock()
	defer a.mu.Unlock()
	if !a.closed {
		a.closed = true
		a.closeErr = errors.Join(a.staging.close(), a.objects.close())
	}
	return a.closeErr
}
