package local

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"github.com/google/uuid"
)

const rootIdentityFile = ".nucleus-storage-id"

// EnsureRootIdentity reads or creates the persistent identity of a private
// blob directory. The caller holds its storage lock while using this method.
func EnsureRootIdentity(path string) (string, error) {
	if !filepath.IsAbs(path) {
		return "", errors.New("local storage root must be absolute")
	}
	root, err := openStoragePath(filepath.Clean(path))
	if err != nil {
		return "", err
	}
	defer root.close()
	file, _, err := openRegular(root, rootIdentityFile, false)
	if errors.Is(err, os.ErrNotExist) {
		return createRootIdentity(root)
	}
	if err != nil {
		return "", err
	}
	data, readErr := io.ReadAll(io.LimitReader(file, 37))
	if err := errors.Join(readErr, file.Close()); err != nil {
		return "", err
	}
	id, err := uuid.Parse(string(data))
	if err != nil || id == uuid.Nil || id.String() != string(data) {
		return "", errors.New("invalid local storage identity file")
	}
	if err := syncRootIdentity(root); err != nil {
		return "", err
	}
	return id.String(), nil
}

func createRootIdentity(root directory) (string, error) {
	id, err := uuid.NewRandom()
	if err != nil {
		return "", fmt.Errorf("generate local storage identity: %w", err)
	}
	temp := rootIdentityFile + "-" + id.String()
	file, err := createStage(root, temp)
	if err != nil {
		return "", err
	}
	defer root.root.Remove(temp)
	_, writeErr := io.WriteString(file, id.String())
	if err := errors.Join(writeErr, file.Sync(), file.Close()); err != nil {
		return "", err
	}
	if err := publishRootIdentity(root, temp); err != nil {
		return "", err
	}
	return id.String(), nil
}
