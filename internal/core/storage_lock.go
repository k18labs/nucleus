package core

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/gofrs/flock"
)

// StorageLock excludes other standalone processes from the same blob directory.
type StorageLock struct{ file *flock.Flock }

// AcquireStorageLock takes a nonblocking lock in the private root opened by
// the local adapter. Keeping the lock file in the directory also covers mount
// aliases of that directory. It persists across releases to keep its inode stable.
func AcquireStorageLock(path string) (*StorageLock, error) {
	canonical, err := canonicalDatabasePath(path)
	if err != nil {
		return nil, err
	}
	lockPath := filepath.Join(canonical, ".nucleus-storage.lock")
	info, err := os.Lstat(lockPath)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	if err == nil && !info.Mode().IsRegular() {
		return nil, fmt.Errorf("storage lock must be a regular file")
	}
	file := flock.New(lockPath, flock.SetPermissions(0600))
	ok, err := file.TryLock()
	if err != nil {
		_ = file.Close()
		return nil, fmt.Errorf("lock storage root: %w", err)
	}
	if !ok {
		_ = file.Close()
		return nil, fmt.Errorf("storage root %q is already in use by another nucleus process", canonical)
	}
	return &StorageLock{file: file}, nil
}
func (l *StorageLock) Close() error {
	if l == nil {
		return nil
	}
	return l.file.Close()
}
