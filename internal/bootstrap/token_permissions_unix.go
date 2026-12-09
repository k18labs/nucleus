//go:build !windows

package bootstrap

import "os"

func createPrivateTokenFile(parent string) (*os.File, error) {
	return os.CreateTemp(parent, ".bootstrap-token-*")
}

func verifyPrivateTokenFile(_ *os.File, info os.FileInfo) error {
	if info.Mode().Perm()&0o077 != 0 {
		return ErrInsecureTokenFile
	}
	return nil
}
