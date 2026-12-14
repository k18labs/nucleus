//go:build linux

package functionworker

import (
	"math"

	"golang.org/x/sys/unix"
)

// ExecWithClosedDescriptors isolates the launcher's descriptor table and marks
// every descriptor above stderr close-on-exec before replacing the process.
func ExecWithClosedDescriptors(path string, argv []string) error {
	if path == "" || len(argv) == 0 {
		return ErrUnavailable
	}
	if err := unix.CloseRange(3, math.MaxUint32, unix.CLOSE_RANGE_UNSHARE|unix.CLOSE_RANGE_CLOEXEC); err != nil {
		return err
	}
	return unix.Exec(path, argv, []string{})
}
