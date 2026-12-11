// Package secrets contains project-scoped secret encryption primitives.
// It deliberately does not expose persistence or transport capabilities.
package secrets

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"strings"
)

const (
	FormatVersion       = 1
	MasterKeyBytes      = 32
	DataKeyBytes        = 32
	MaxSecretValueBytes = 1 << 20
	MaxKeyIDBytes       = 64
)

var (
	ErrInvalid        = errors.New("invalid secret encryption input")
	ErrAuthentication = errors.New("secret authentication failed")
)

// Key identifies one installation master key. Callers must protect and never
// log Key.Bytes; key bytes are not retained by this package.
type Key struct {
	ID    string
	Bytes []byte
}

// WrappedDataKey and Ciphertext hold AES-GCM outputs and their nonces.
type WrappedDataKey struct {
	KeyID      string
	Nonce      []byte
	Ciphertext []byte
}

type Ciphertext struct {
	FormatVersion int
	Nonce         []byte
	Data          []byte
	WrappedKey    WrappedDataKey
}

// Seal creates a fresh random data key for one immutable secret version,
// encrypts the value, then wraps that data key under master. All metadata that
// chooses a tenant/object/version/key is authenticated as length-prefixed AAD.
func Seal(random io.Reader, master Key, projectID, secretID string, version int64, plaintext []byte) (Ciphertext, error) {
	if random == nil {
		random = rand.Reader
	}
	if !validKey(master) || !validScope(projectID, secretID, version) || len(plaintext) > MaxSecretValueBytes {
		return Ciphertext{}, ErrInvalid
	}
	dataKey := make([]byte, DataKeyBytes)
	if _, err := io.ReadFull(random, dataKey); err != nil {
		return Ciphertext{}, fmt.Errorf("generate secret data key: %w", err)
	}
	defer clear(dataKey)

	dataAEAD, err := newAEAD(dataKey)
	if err != nil {
		return Ciphertext{}, err
	}
	dataNonce := make([]byte, dataAEAD.NonceSize())
	if _, err := io.ReadFull(random, dataNonce); err != nil {
		return Ciphertext{}, fmt.Errorf("generate secret nonce: %w", err)
	}
	data := dataAEAD.Seal(nil, dataNonce, plaintext, secretAAD(projectID, secretID, version))

	wrapAEAD, err := newAEAD(master.Bytes)
	if err != nil {
		return Ciphertext{}, err
	}
	wrapNonce := make([]byte, wrapAEAD.NonceSize())
	if _, err := io.ReadFull(random, wrapNonce); err != nil {
		return Ciphertext{}, fmt.Errorf("generate secret key wrapping nonce: %w", err)
	}
	wrapped := wrapAEAD.Seal(nil, wrapNonce, dataKey, wrappingAAD(projectID, secretID, version, master.ID))
	return Ciphertext{
		FormatVersion: FormatVersion,
		Nonce:         dataNonce,
		Data:          data,
		WrappedKey:    WrappedDataKey{KeyID: master.ID, Nonce: wrapNonce, Ciphertext: wrapped},
	}, nil
}

// Open authenticates the wrapped key and secret ciphertext against the full
// project/secret/version scope. It returns a caller-owned plaintext slice.
func Open(master Key, projectID, secretID string, version int64, encrypted Ciphertext) ([]byte, error) {
	if !validKey(master) || !validScope(projectID, secretID, version) || encrypted.FormatVersion != FormatVersion ||
		encrypted.WrappedKey.KeyID != master.ID || len(encrypted.Nonce) != 12 || len(encrypted.WrappedKey.Nonce) != 12 ||
		len(encrypted.WrappedKey.Ciphertext) != DataKeyBytes+16 || len(encrypted.Data) < 16 || len(encrypted.Data) > MaxSecretValueBytes+16 {
		return nil, ErrInvalid
	}
	wrapAEAD, err := newAEAD(master.Bytes)
	if err != nil {
		return nil, ErrInvalid
	}
	dataKey, err := wrapAEAD.Open(nil, encrypted.WrappedKey.Nonce, encrypted.WrappedKey.Ciphertext, wrappingAAD(projectID, secretID, version, master.ID))
	if err != nil {
		return nil, ErrAuthentication
	}
	defer clear(dataKey)
	if len(dataKey) != DataKeyBytes {
		return nil, ErrAuthentication
	}
	dataAEAD, err := newAEAD(dataKey)
	if err != nil {
		return nil, ErrInvalid
	}
	plaintext, err := dataAEAD.Open(nil, encrypted.Nonce, encrypted.Data, secretAAD(projectID, secretID, version))
	if err != nil {
		return nil, ErrAuthentication
	}
	return plaintext, nil
}

// Rewrap authenticates and unwraps a version's DEK, then wraps it under next.
// Secret ciphertext and data nonce remain unchanged. The caller must persist
// the new wrapping and rotation checkpoint transactionally.
func Rewrap(random io.Reader, current, next Key, projectID, secretID string, version int64, existing WrappedDataKey) (WrappedDataKey, error) {
	if random == nil {
		random = rand.Reader
	}
	if !validKey(current) || !validKey(next) || !validScope(projectID, secretID, version) || existing.KeyID != current.ID || len(existing.Nonce) != 12 || len(existing.Ciphertext) != DataKeyBytes+16 {
		return WrappedDataKey{}, ErrInvalid
	}
	oldAEAD, err := newAEAD(current.Bytes)
	if err != nil {
		return WrappedDataKey{}, ErrInvalid
	}
	dataKey, err := oldAEAD.Open(nil, existing.Nonce, existing.Ciphertext, wrappingAAD(projectID, secretID, version, current.ID))
	if err != nil {
		return WrappedDataKey{}, ErrAuthentication
	}
	defer clear(dataKey)
	if len(dataKey) != DataKeyBytes {
		return WrappedDataKey{}, ErrAuthentication
	}
	newAEAD, err := newAEAD(next.Bytes)
	if err != nil {
		return WrappedDataKey{}, ErrInvalid
	}
	nonce := make([]byte, newAEAD.NonceSize())
	if _, err := io.ReadFull(random, nonce); err != nil {
		return WrappedDataKey{}, fmt.Errorf("generate rotated wrapping nonce: %w", err)
	}
	return WrappedDataKey{KeyID: next.ID, Nonce: nonce, Ciphertext: newAEAD.Seal(nil, nonce, dataKey, wrappingAAD(projectID, secretID, version, next.ID))}, nil
}

func newAEAD(key []byte) (cipher.AEAD, error) {
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, fmt.Errorf("initialize AES-GCM: %w", err)
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		return nil, fmt.Errorf("initialize AES-GCM: %w", err)
	}
	return aead, nil
}

func validKey(key Key) bool {
	return validKeyID(key.ID) && len(key.Bytes) == MasterKeyBytes
}

func validKeyID(id string) bool {
	if len(id) == 0 || len(id) > MaxKeyIDBytes || strings.TrimSpace(id) != id {
		return false
	}
	for _, r := range id {
		if !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '-' || r == '_') {
			return false
		}
	}
	return true
}

func validScope(projectID, secretID string, version int64) bool {
	return projectID != "" && secretID != "" && len(projectID) <= 128 && len(secretID) <= 128 && version > 0
}

func secretAAD(projectID, secretID string, version int64) []byte {
	return associatedData("nucleus.secret.value", projectID, secretID, "1", versionBytes(version))
}

func wrappingAAD(projectID, secretID string, version int64, keyID string) []byte {
	return associatedData("nucleus.secret.dek", projectID, secretID, "1", versionBytes(version), keyID)
}

func versionBytes(version int64) string {
	var b [8]byte
	binary.BigEndian.PutUint64(b[:], uint64(version))
	return string(b[:])
}

func associatedData(fields ...string) []byte {
	var total int
	for _, field := range fields {
		total += 4 + len(field)
	}
	out := make([]byte, 0, total)
	var size [4]byte
	for _, field := range fields {
		binary.BigEndian.PutUint32(size[:], uint32(len(field)))
		out = append(out, size[:]...)
		out = append(out, field...)
	}
	return out
}
