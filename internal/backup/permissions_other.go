//go:build !windows

package backup

import (
	"errors"
	"os"
)

func mkdirPrivate(path string) error { return os.Mkdir(path, 0o700) }

// DirectorySyncSupported reports whether backup operations request a directory
// metadata flush on this platform. A successful flush is still subject to the
// filesystem and storage device honoring the request.
func DirectorySyncSupported() bool { return true }

func syncDirectory(path string) error {
	directory, err := os.Open(path)
	if err != nil {
		return err
	}
	return errors.Join(directory.Sync(), directory.Close())
}
