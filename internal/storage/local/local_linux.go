package local

import (
	"errors"
	"fmt"
	"os"

	"golang.org/x/sys/unix"

	"github.com/k18labs/nucleus/internal/storage"
)

func checkPlatform(string) error {
	var stat unix.Statfs_t
	if err := unix.Statfs("/proc/self/fd", &stat); err != nil {
		return fmt.Errorf("local storage requires procfs descriptor access: %w", err)
	}
	if stat.Type != unix.PROC_SUPER_MAGIC {
		return fmt.Errorf("local storage requires procfs descriptor access")
	}
	return nil
}

func checkFilesystem(staging, objects directory) error {
	var stage, object unix.Stat_t
	if err := unix.Fstat(int(staging.file.Fd()), &stage); err != nil {
		return err
	}
	if err := unix.Fstat(int(objects.file.Fd()), &object); err != nil {
		return err
	}
	if stage.Dev != object.Dev {
		return fmt.Errorf("staging and objects must use the same filesystem")
	}
	if stage.Ino == object.Ino {
		return fmt.Errorf("staging and objects must be distinct directories")
	}
	return nil
}

func makeDirectory(parent directory, name string) error {
	return parent.root.Mkdir(name, 0o700)
}

func checkPrivate(file *os.File, info os.FileInfo) error {
	var stat unix.Stat_t
	if err := unix.Fstat(int(file.Fd()), &stat); err != nil {
		return err
	}
	if stat.Uid != uint32(os.Geteuid()) || info.Mode().Perm()&0o077 != 0 {
		return fmt.Errorf("%w: %q must be private to the server user", errUnsafeEntry, file.Name())
	}
	return nil
}

func syncDirectory(dir directory) error {
	return dir.file.Sync()
}

func publishRootIdentity(root directory, temp string) error {
	if err := root.root.Rename(temp, rootIdentityFile); err != nil {
		return err
	}
	return syncRootIdentity(root)
}

func syncRootIdentity(root directory) error {
	return syncDirectory(root)
}

func createStage(dir directory, name string) (*os.File, error) {
	return dir.root.OpenFile(name, os.O_CREATE|os.O_EXCL|os.O_WRONLY|unix.O_NOFOLLOW, 0o600)
}

func openRegular(dir directory, name string, commit bool) (*os.File, os.FileInfo, error) {
	// O_PATH lets us inspect the exact entry without following a final
	// symlink or opening a device, FIFO or other special file for data I/O.
	fd, err := unix.Openat(int(dir.file.Fd()), name, unix.O_PATH|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, nil, err
	}
	file := os.NewFile(uintptr(fd), name)
	info, err := file.Stat()
	if err == nil && !info.Mode().IsRegular() {
		err = errUnsafeEntry
	}
	if err == nil {
		var stat unix.Stat_t
		err = unix.Fstat(fd, &stat)
		if err == nil && stat.Nlink != 1 {
			err = errHardLink
		}
	}
	if err == nil {
		err = checkPrivate(file, info)
	}
	if err != nil {
		return nil, nil, errors.Join(err, file.Close())
	}
	if commit {
		return file, info, nil
	}
	reader, err := os.Open(fdPath(file))
	if err = errors.Join(err, file.Close()); err != nil {
		if reader != nil {
			err = errors.Join(err, reader.Close())
		}
		return nil, nil, err
	}
	return reader, info, nil
}

func fdPath(file *os.File) string {
	return fmt.Sprintf("/proc/self/fd/%d", file.Fd())
}

func publish(staging directory, uploadID string, staged *os.File, info os.FileInfo, objects directory, blobID string) (bool, error) {
	// The source is the verified inode even if the staging name is
	// concurrently replaced. linkat has no overwrite mode.
	err := unix.Linkat(unix.AT_FDCWD, fdPath(staged), int(objects.file.Fd()), blobID, unix.AT_SYMLINK_FOLLOW)
	if errors.Is(err, os.ErrExist) {
		return false, storage.ErrConflict
	}
	if err != nil {
		return false, err
	}
	if err := syncDirectory(objects); err != nil {
		return true, err
	}
	// The object is durable before we remove its staging name. Recovery can
	// unlink the extra name if the process stops between these operations.
	return true, removeStage(staging, uploadID, info)
}

func unlinkFile(dir directory, name string) error {
	return unix.Unlinkat(int(dir.file.Fd()), name, 0)
}
