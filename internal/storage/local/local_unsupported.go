//go:build !linux && !windows

package local

import (
	"errors"
	"os"
)

var errUnsupportedPlatform = errors.New("local storage does not support this platform")

func checkPlatform(string) error                      { return errUnsupportedPlatform }
func checkFilesystem(directory, directory) error      { return errUnsupportedPlatform }
func makeDirectory(directory, string) error           { return errUnsupportedPlatform }
func checkPrivate(*os.File, os.FileInfo) error        { return errUnsupportedPlatform }
func syncDirectory(directory) error                   { return errUnsupportedPlatform }
func syncRootIdentity(directory) error                { return errUnsupportedPlatform }
func publishRootIdentity(directory, string) error     { return errUnsupportedPlatform }
func createStage(directory, string) (*os.File, error) { return nil, errUnsupportedPlatform }
func unlinkFile(directory, string) error              { return errUnsupportedPlatform }
func openRegular(directory, string, bool) (*os.File, os.FileInfo, error) {
	return nil, nil, errUnsupportedPlatform
}
func publish(directory, string, *os.File, os.FileInfo, directory, string) (bool, error) {
	return false, errUnsupportedPlatform
}
