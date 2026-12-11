package secrets

import (
	"bytes"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/gofrs/flock"
)

const maxKeyringBytes = 16 << 10
const maxKeyringJSONDepth = 32

var (
	ErrInsecureKeyring  = errors.New("secret keyring file is unsafe")
	ErrMalformedKeyring = errors.New("secret keyring format is invalid")
)

type KeyringFile struct {
	Version       int    `json:"version"`
	ActiveKeyID   string `json:"active_key_id"`
	PendingKeyID  string `json:"pending_key_id,omitempty"`
	PendingFromID string `json:"pending_from_key_id,omitempty"`
	keys          map[string]string
}

type keyringDiskDocument struct {
	Version       int               `json:"version"`
	ActiveKeyID   string            `json:"active_key_id"`
	PendingKeyID  string            `json:"pending_key_id,omitempty"`
	PendingFromID string            `json:"pending_from_key_id,omitempty"`
	Keys          map[string]string `json:"keys"`
}

// LoadKeyring reads a strict, bounded keyring file. It rejects symlinks and
// non-regular files and applies platform-specific owner-only checks.
func LoadKeyring(path string) (*KeyringFile, error) {
	if strings.TrimSpace(path) == "" {
		return nil, ErrInvalid
	}
	if err := verifyKeyringDirectory(filepath.Dir(path)); err != nil {
		return nil, err
	}
	info, err := os.Lstat(path)
	if err != nil {
		return nil, ErrInsecureKeyring
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
		return nil, ErrInsecureKeyring
	}
	f, err := openKeyringRead(path)
	if err != nil {
		return nil, ErrInsecureKeyring
	}
	defer f.Close()
	opened, err := f.Stat()
	if err != nil || !os.SameFile(info, opened) || !opened.Mode().IsRegular() {
		return nil, ErrInsecureKeyring
	}
	if err := verifyKeyringFile(f, opened); err != nil {
		return nil, err
	}
	data, err := io.ReadAll(io.LimitReader(f, maxKeyringBytes+1))
	if err != nil || len(data) > maxKeyringBytes {
		return nil, ErrMalformedKeyring
	}
	if hasDuplicateJSONKey(data) {
		return nil, ErrMalformedKeyring
	}
	var disk keyringDiskDocument
	decoder := json.NewDecoder(strings.NewReader(string(data)))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&disk); err != nil {
		return nil, ErrMalformedKeyring
	}
	file := KeyringFile{Version: disk.Version, ActiveKeyID: disk.ActiveKeyID, PendingKeyID: disk.PendingKeyID, PendingFromID: disk.PendingFromID, keys: disk.Keys}
	if decoder.Decode(new(any)) != io.EOF || !validKeyring(file) {
		return nil, ErrMalformedKeyring
	}
	return &file, nil
}

// EnsureKeyring creates a random 256-bit active master key only if no file is
// present. It never replaces or repairs an existing file.
func EnsureKeyring(path string, random io.Reader) (*KeyringFile, error) {
	if strings.TrimSpace(path) == "" {
		return nil, ErrInvalid
	}
	if err := ensureKeyringDirectory(filepath.Dir(path)); err != nil {
		return nil, ErrInsecureKeyring
	}
	if err := verifyKeyringDirectory(filepath.Dir(path)); err != nil {
		return nil, err
	}
	lock := flock.New(path+".lock", flock.SetPermissions(0o600))
	if err := lock.Lock(); err != nil {
		return nil, ErrInsecureKeyring
	}
	defer func() { _ = lock.Unlock() }()
	if _, err := os.Lstat(path); err == nil {
		return LoadKeyring(path)
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, ErrInsecureKeyring
	}
	if random == nil {
		random = rand.Reader
	}
	bytes := make([]byte, MasterKeyBytes)
	if _, err := io.ReadFull(random, bytes); err != nil {
		return nil, fmt.Errorf("generate master key: %w", err)
	}
	keyIDBytes := make([]byte, 12)
	if _, err := io.ReadFull(random, keyIDBytes); err != nil {
		clear(bytes)
		return nil, fmt.Errorf("generate master key ID: %w", err)
	}
	id := "key-" + base64.RawURLEncoding.EncodeToString(keyIDBytes)
	file := &KeyringFile{Version: 1, ActiveKeyID: id, keys: map[string]string{id: base64.RawStdEncoding.EncodeToString(bytes)}}
	clear(bytes)
	if err := file.WriteNew(path); err != nil {
		return nil, err
	}
	return file, nil
}

// AddInactiveKey durably adds a fresh master key without changing the active
// key. It serializes keyring updates with initialization and other rotations.
func AddInactiveKey(path string, random io.Reader) (string, error) {
	return addInactiveKey(path, "", random)
}

// AddRotationKey adds a pending key bound to the active source key. A
// checkpoint can safely be reconstructed after a crash between keyring and
// database writes because the pending key records its intended source.
func AddRotationKey(path string, fromID string, random io.Reader) (string, error) {
	if !validKeyID(fromID) {
		return "", ErrInvalid
	}
	return addInactiveKey(path, fromID, random)
}

func addInactiveKey(path string, fromID string, random io.Reader) (string, error) {
	if strings.TrimSpace(path) == "" {
		return "", ErrInvalid
	}
	if err := ensureKeyringDirectory(filepath.Dir(path)); err != nil {
		return "", ErrInsecureKeyring
	}
	if err := verifyKeyringDirectory(filepath.Dir(path)); err != nil {
		return "", err
	}
	lock := flock.New(path+".lock", flock.SetPermissions(0o600))
	if err := lock.Lock(); err != nil {
		return "", ErrInsecureKeyring
	}
	defer func() { _ = lock.Unlock() }()
	file, err := LoadKeyring(path)
	if err != nil {
		return "", err
	}
	if fromID != "" {
		if file.ActiveKeyID != fromID {
			return "", fmt.Errorf("rotation source key is not active: %w", ErrInvalid)
		}
		if _, ok := file.keys[fromID]; !ok {
			return "", fmt.Errorf("rotation source key is unavailable: %w", ErrInvalid)
		}
	}
	if file.PendingKeyID != "" {
		if fromID != "" && file.PendingFromID != fromID {
			return "", ErrConflict
		}
		return file.PendingKeyID, nil
	}
	if len(file.keys) >= 64 {
		return "", ErrInvalid
	}
	if random == nil {
		random = rand.Reader
	}
	keyBytes := make([]byte, MasterKeyBytes)
	defer clear(keyBytes)
	if _, err := io.ReadFull(random, keyBytes); err != nil {
		return "", fmt.Errorf("generate master key: %w", err)
	}
	idBytes := make([]byte, 12)
	if _, err := io.ReadFull(random, idBytes); err != nil {
		return "", fmt.Errorf("generate master key ID: %w", err)
	}
	id := "key-" + base64.RawURLEncoding.EncodeToString(idBytes)
	if _, exists := file.keys[id]; exists {
		return "", ErrConflict
	}
	file.keys[id] = base64.RawStdEncoding.EncodeToString(keyBytes)
	file.PendingKeyID = id
	file.PendingFromID = fromID
	if err := replaceKeyring(path, file); err != nil {
		return "", err
	}
	return id, nil
}

// ActivateKey switches writes to an already-installed key and serializes the
// update with other keyring mutations.
func ActivateKey(path, id string) error {
	if strings.TrimSpace(path) == "" || !validKeyID(id) {
		return fmt.Errorf("activate key input is invalid: %w", ErrInvalid)
	}
	lock := flock.New(path+".lock", flock.SetPermissions(0o600))
	if err := lock.Lock(); err != nil {
		return ErrInsecureKeyring
	}
	defer func() { _ = lock.Unlock() }()
	file, err := LoadKeyring(path)
	if err != nil {
		return err
	}
	if _, ok := file.keys[id]; !ok {
		return fmt.Errorf("activate key is not in keyring: %w", ErrInvalid)
	}
	if file.PendingKeyID != "" && file.PendingKeyID != id {
		return fmt.Errorf("another key is pending activation: %w", ErrInvalid)
	}
	if file.PendingKeyID == id && file.PendingFromID != "" {
		if file.ActiveKeyID == id {
			return nil
		}
		if file.ActiveKeyID != file.PendingFromID {
			return fmt.Errorf("pending key source does not match active key: %w", ErrInvalid)
		}
		file.ActiveKeyID = id
		return replaceKeyring(path, file)
	}
	file.ActiveKeyID = id
	if file.PendingKeyID == id {
		file.PendingKeyID = ""
	} else {
		return fmt.Errorf("key is not pending activation: %w", ErrInvalid)
	}
	return replaceKeyring(path, file)
}

// ClearCompletedRotationKey removes rotation metadata only after the caller
// has observed a durable completed database checkpoint for the same target.
// The active key and all historical keys remain unchanged.
func ClearCompletedRotationKey(path, activeID string) error {
	if strings.TrimSpace(path) == "" || !validKeyID(activeID) {
		return ErrInvalid
	}
	lock := flock.New(path+".lock", flock.SetPermissions(0o600))
	if err := lock.Lock(); err != nil {
		return ErrInsecureKeyring
	}
	defer func() { _ = lock.Unlock() }()
	file, err := LoadKeyring(path)
	if err != nil {
		return err
	}
	if file.ActiveKeyID != activeID || file.PendingKeyID != activeID || file.PendingFromID == "" {
		return ErrInvalid
	}
	file.PendingKeyID = ""
	file.PendingFromID = ""
	return replaceKeyring(path, file)
}

func replaceKeyring(path string, file *KeyringFile) error {
	if file == nil || !validKeyring(*file) {
		return ErrInvalid
	}
	data, err := marshalKeyringForStorage(file)
	if err != nil || len(data) > maxKeyringBytes {
		return ErrInvalid
	}
	defer clear(data)
	var suffix [12]byte
	if _, err := io.ReadFull(rand.Reader, suffix[:]); err != nil {
		return ErrInsecureKeyring
	}
	temp := path + "." + base64.RawURLEncoding.EncodeToString(suffix[:]) + ".tmp"
	f, err := createKeyringNew(temp)
	if err != nil {
		return ErrInsecureKeyring
	}
	keep := false
	defer func() {
		_ = f.Close()
		if !keep {
			_ = os.Remove(temp)
		}
	}()
	if _, err := f.Write(data); err != nil {
		return ErrInsecureKeyring
	}
	if err := f.Sync(); err != nil {
		return ErrInsecureKeyring
	}
	if err := f.Close(); err != nil {
		return ErrInsecureKeyring
	}
	if err := replaceKeyringFile(temp, path); err != nil {
		return ErrInsecureKeyring
	}
	keep = true
	if err := syncKeyringDirectory(filepath.Dir(path)); err != nil {
		return ErrInsecureKeyring
	}
	return nil
}

// Active returns a caller-owned key copy. Callers should clear it after use.
func (k *KeyringFile) Active() Key {
	if k == nil {
		return Key{}
	}
	return k.ByIDValue(k.ActiveKeyID)
}

func (k *KeyringFile) ByIDValue(id string) Key {
	if k == nil {
		return Key{}
	}
	encoded, ok := k.keys[id]
	if !ok {
		return Key{}
	}
	decoded, err := base64.RawStdEncoding.DecodeString(encoded)
	if err != nil {
		return Key{}
	}
	return Key{ID: id, Bytes: decoded}
}

func (k *KeyringFile) ByID(id string) (Key, bool) {
	key := k.ByIDValue(id)
	return key, len(key.Bytes) == MasterKeyBytes
}

func (k *KeyringFile) WriteNew(path string) error {
	if k == nil || !validKeyring(*k) {
		return ErrInvalid
	}
	parent := filepath.Dir(path)
	if err := os.MkdirAll(parent, 0o700); err != nil {
		return ErrInsecureKeyring
	}
	data, err := marshalKeyringForStorage(k)
	if err != nil || len(data) > maxKeyringBytes {
		return ErrInvalid
	}
	defer clear(data)
	f, err := createKeyringNew(path)
	if err != nil {
		if errors.Is(err, os.ErrExist) {
			return os.ErrExist
		}
		return ErrInsecureKeyring
	}
	cleanup := true
	defer func() {
		_ = f.Close()
		if cleanup {
			_ = os.Remove(path)
		}
	}()
	if _, err := f.Write(data); err != nil {
		return ErrInsecureKeyring
	}
	if err := f.Sync(); err != nil {
		return ErrInsecureKeyring
	}
	if err := f.Close(); err != nil {
		return ErrInsecureKeyring
	}
	if err := syncKeyringDirectory(parent); err != nil {
		return ErrInsecureKeyring
	}
	cleanup = false
	return nil
}

func validKeyring(file KeyringFile) bool {
	if file.Version != 1 || !validKeyID(file.ActiveKeyID) || len(file.keys) == 0 || len(file.keys) > 64 {
		return false
	}
	if _, ok := file.keys[file.ActiveKeyID]; !ok {
		return false
	}
	if file.PendingKeyID != "" && !validKeyID(file.PendingKeyID) {
		return false
	}
	if file.PendingFromID != "" && (!validKeyID(file.PendingFromID) || file.PendingKeyID == "" || file.PendingFromID == file.PendingKeyID) {
		return false
	}
	if file.PendingFromID != "" {
		if file.ActiveKeyID != file.PendingKeyID && file.ActiveKeyID != file.PendingFromID {
			return false
		}
		if _, ok := file.keys[file.PendingFromID]; !ok {
			return false
		}
	}
	if file.PendingKeyID != "" {
		if _, ok := file.keys[file.PendingKeyID]; !ok {
			return false
		}
	}
	for id, encoded := range file.keys {
		if !validKeyID(id) {
			return false
		}
		decoded, err := base64.RawStdEncoding.DecodeString(encoded)
		if err != nil || len(decoded) != MasterKeyBytes || base64.RawStdEncoding.EncodeToString(decoded) != encoded {
			return false
		}
		clear(decoded)
	}
	return true
}

func (k KeyringFile) MarshalJSON() ([]byte, error) {
	return json.Marshal(struct {
		Version       int    `json:"version"`
		ActiveKeyID   string `json:"active_key_id"`
		PendingKeyID  string `json:"pending_key_id,omitempty"`
		PendingFromID string `json:"pending_from_key_id,omitempty"`
		KeyCount      int    `json:"key_count"`
		KeysRedacted  bool   `json:"keys_redacted"`
	}{Version: k.Version, ActiveKeyID: k.ActiveKeyID, PendingKeyID: k.PendingKeyID, PendingFromID: k.PendingFromID, KeyCount: len(k.keys), KeysRedacted: true})
}

func marshalKeyringForStorage(k *KeyringFile) ([]byte, error) {
	if k == nil {
		return nil, ErrInvalid
	}
	return json.Marshal(keyringDiskDocument{Version: k.Version, ActiveKeyID: k.ActiveKeyID, PendingKeyID: k.PendingKeyID, PendingFromID: k.PendingFromID, Keys: k.keys})
}

func (k KeyringFile) String() string {
	return fmt.Sprintf("KeyringFile{Version:%d ActiveKeyID:%q PendingKeyID:%q PendingFromID:%q Keys:<redacted:%d>}", k.Version, k.ActiveKeyID, k.PendingKeyID, k.PendingFromID, len(k.keys))
}

func (k KeyringFile) GoString() string { return k.String() }

func hasDuplicateJSONKey(raw []byte) bool {
	d := json.NewDecoder(bytes.NewReader(raw))
	return hasDuplicateJSONValue(d, 0)
}

func hasDuplicateJSONValue(d *json.Decoder, depth int) bool {
	if depth > maxKeyringJSONDepth {
		return true
	}
	token, err := d.Token()
	if err != nil {
		return false
	}
	delim, ok := token.(json.Delim)
	if !ok {
		return false
	}
	switch delim {
	case '{':
		seen := make(map[string]struct{})
		for d.More() {
			keyToken, err := d.Token()
			if err != nil {
				return false
			}
			key, ok := keyToken.(string)
			if !ok {
				return false
			}
			if _, exists := seen[key]; exists {
				return true
			}
			seen[key] = struct{}{}
			if hasDuplicateJSONValue(d, depth+1) {
				return true
			}
		}
		_, _ = d.Token()
	case '[':
		for d.More() {
			if hasDuplicateJSONValue(d, depth+1) {
				return true
			}
		}
		_, _ = d.Token()
	}
	return false
}
