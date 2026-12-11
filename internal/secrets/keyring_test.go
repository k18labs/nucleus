package secrets

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestEnsureKeyringCreatesOnceAndLoadsSameActiveKey(t *testing.T) {
	path := filepath.Join(t.TempDir(), "private", "master.json")
	first, err := EnsureKeyring(path, bytes.NewReader(bytes.Repeat([]byte{0x42}, 44)))
	if err != nil {
		t.Fatal(err)
	}
	if first.Version != 1 || first.ActiveKeyID == "" || len(first.Active().Bytes) != MasterKeyBytes {
		t.Fatalf("created keyring = %#v", first)
	}
	loaded, err := LoadKeyring(path)
	if err != nil {
		t.Fatal(err)
	}
	if loaded.ActiveKeyID != first.ActiveKeyID || !bytes.Equal(loaded.Active().Bytes, first.Active().Bytes) {
		t.Fatal("loaded keyring differs from created keyring")
	}
	if _, err := EnsureKeyring(path, bytes.NewReader(bytes.Repeat([]byte{0x11}, 44))); err != nil {
		t.Fatal(err)
	}
	again, err := LoadKeyring(path)
	if err != nil || !bytes.Equal(again.Active().Bytes, first.Active().Bytes) {
		t.Fatalf("EnsureKeyring overwrote an existing file: %v", err)
	}
}

func TestKeyringAddAndActivateKeyUsesAtomicPendingState(t *testing.T) {
	path := filepath.Join(t.TempDir(), "keys", "master.json")
	initial, err := EnsureKeyring(path, bytes.NewReader(bytes.Repeat([]byte{0x31}, 44)))
	if err != nil {
		t.Fatal(err)
	}
	oldID := initial.ActiveKeyID
	newID, err := AddInactiveKey(path, bytes.NewReader(bytes.Repeat([]byte{0x52}, 44)))
	if err != nil {
		t.Fatal(err)
	}
	updated, err := LoadKeyring(path)
	if err != nil {
		t.Fatal(err)
	}
	if updated.ActiveKeyID != oldID || updated.PendingKeyID != newID {
		t.Fatalf("keyring after add: active=%q pending=%q", updated.ActiveKeyID, updated.PendingKeyID)
	}
	if err := ActivateKey(path, newID); err != nil {
		t.Fatal(err)
	}
	activated, err := LoadKeyring(path)
	if err != nil {
		t.Fatal(err)
	}
	if activated.ActiveKeyID != newID || activated.PendingKeyID != "" || len(activated.keys) != 2 {
		t.Fatalf("activated keyring = %#v", activated)
	}
}

func TestAddRotationKeyRequiresCurrentActiveSource(t *testing.T) {
	path := filepath.Join(t.TempDir(), "keys", "master.json")
	initial, err := EnsureKeyring(path, bytes.NewReader(bytes.Repeat([]byte{0x31}, 44)))
	if err != nil {
		t.Fatal(err)
	}
	oldID, err := AddInactiveKey(path, bytes.NewReader(bytes.Repeat([]byte{0x52}, 44)))
	if err != nil {
		t.Fatal(err)
	}
	if err := ActivateKey(path, oldID); err != nil {
		t.Fatal(err)
	}
	before, err := LoadKeyring(path)
	if err != nil {
		t.Fatal(err)
	}
	for _, sourceID := range []string{initial.ActiveKeyID, "key-missing"} {
		if _, err := AddRotationKey(path, sourceID, bytes.NewReader(bytes.Repeat([]byte{0x73}, 44))); !errors.Is(err, ErrInvalid) {
			t.Fatalf("AddRotationKey(%q) error = %v, want ErrInvalid", sourceID, err)
		}
		after, err := LoadKeyring(path)
		if err != nil {
			t.Fatal(err)
		}
		if after.ActiveKeyID != before.ActiveKeyID || after.PendingKeyID != before.PendingKeyID || after.PendingFromID != before.PendingFromID || len(after.keys) != len(before.keys) {
			t.Fatalf("invalid source %q mutated keyring: before=%#v after=%#v", sourceID, before, after)
		}
	}
	newID, err := AddRotationKey(path, before.ActiveKeyID, bytes.NewReader(bytes.Repeat([]byte{0x64}, 44)))
	if err != nil {
		t.Fatal("active source rejected:", err)
	}
	after, err := LoadKeyring(path)
	if err != nil || after.PendingKeyID != newID || after.PendingFromID != before.ActiveKeyID {
		t.Fatalf("valid rotation binding pending=%q source=%q err=%v", after.PendingKeyID, after.PendingFromID, err)
	}
}

func TestKeyringRejectsMalformedAndUnknownFields(t *testing.T) {
	for name, contents := range map[string]string{
		"unknown-field":             `{"version":1,"active_key_id":"m1","keys":{"m1":"AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA="},"extra":true}`,
		"duplicate-top-level":       `{"version":1,"version":1,"active_key_id":"m1","keys":{"m1":"AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA="}}`,
		"duplicate-nested-key-id":   `{"version":1,"active_key_id":"m1","keys":{"m1":"AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA=","m1":"AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA="}}`,
		"duplicate-nested-property": `{"version":1,"active_key_id":"m1","keys":{"m1":"AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA="},"keys":{"m1":"AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA="}}`,
		"excessive-depth":           strings.Repeat("[", maxKeyringJSONDepth+2) + `0` + strings.Repeat("]", maxKeyringJSONDepth+2),
		"invalid-key":               `{"version":1,"active_key_id":"m1","keys":{"m1":"short"}}`,
		"missing-active":            `{"version":1,"active_key_id":"absent","keys":{"m1":"AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA="}}`,
		"trailing":                  `{"version":1,"active_key_id":"m1","keys":{"m1":"AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA="}} {}`,
	} {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "private", "keyring.json")
			if err := writePrivateTestFile(path, []byte(contents)); err != nil {
				t.Fatal(err)
			}
			if _, err := LoadKeyring(path); !errors.Is(err, ErrMalformedKeyring) {
				t.Fatalf("LoadKeyring() = %v, want ErrInvalid", err)
			}
		})
	}
}

func TestKeyringStringRedactsMasterKeyMaterial(t *testing.T) {
	keyring := &KeyringFile{Version: 1, ActiveKeyID: "key-1", keys: map[string]string{"key-1": "secret-key-material"}}
	for _, rendered := range []string{
		keyring.String(),
		fmt.Sprintf("%v", keyring),
		fmt.Sprintf("%#v", keyring),
		fmt.Sprintf("%v", *keyring),
		fmt.Sprintf("%#v", *keyring),
	} {
		if strings.Contains(rendered, "secret-key-material") {
			t.Fatalf("keyring rendering leaked key material: %s", rendered)
		}
	}
	for _, value := range []any{keyring, *keyring} {
		encoded, err := json.Marshal(value)
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(encoded), "secret-key-material") || !strings.Contains(string(encoded), `"keys_redacted":true`) {
			t.Fatalf("keyring JSON did not redact key material: %s", encoded)
		}
	}
}

func TestKeyringRejectsSymlink(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "private")
	if err := ensureKeyringDirectory(dir); err != nil {
		t.Fatal(err)
	}
	actual := filepath.Join(dir, "actual")
	link := filepath.Join(dir, "link")
	if err := writePrivateTestFile(actual, []byte(`{"version":1,"active_key_id":"m1","keys":{"m1":"AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA="}}`)); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(actual, link); err != nil {
		t.Skipf("symlink creation unavailable: %v", err)
	}
	if _, err := LoadKeyring(link); !errors.Is(err, ErrInsecureKeyring) {
		t.Fatalf("LoadKeyring(symlink) = %v", err)
	}
}

func TestKeyringRejectsInsecureFilePermissions(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows ACL test covered by platform-specific tests")
	}
	path := filepath.Join(t.TempDir(), "private", "keyring.json")
	file, err := EnsureKeyring(path, bytes.NewReader(bytes.Repeat([]byte{0x19}, 44)))
	if err != nil || file == nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadKeyring(path); !errors.Is(err, ErrInsecureKeyring) {
		t.Fatalf("LoadKeyring(insecure mode) = %v", err)
	}
}

func TestKeyringRejectsHardLink(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Unix inode link-count check")
	}
	path := filepath.Join(t.TempDir(), "private", "keyring.json")
	if _, err := EnsureKeyring(path, bytes.NewReader(bytes.Repeat([]byte{0x29}, 44))); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(filepath.Dir(path), "keyring-alias.json")
	if err := os.Link(path, link); err != nil {
		t.Skipf("hard-link creation unavailable: %v", err)
	}
	if _, err := LoadKeyring(path); !errors.Is(err, ErrInsecureKeyring) {
		t.Fatalf("LoadKeyring(multiply linked file) = %v, want ErrInsecureKeyring", err)
	}
}

func TestKeyringRejectsInsecureParentDirectory(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows ACL parent check is platform-specific")
	}
	dir := filepath.Join(t.TempDir(), "keys")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "master.json")
	if _, err := LoadKeyring(path); !errors.Is(err, ErrInsecureKeyring) {
		t.Fatalf("LoadKeyring with a shared parent directory = %v", err)
	}
}

func writePrivateTestFile(path string, data []byte) error {
	if err := ensureKeyringDirectory(filepath.Dir(path)); err != nil {
		return err
	}
	f, err := createKeyringNew(path)
	if err != nil {
		return err
	}
	if _, err := f.Write(data); err != nil {
		_ = f.Close()
		return err
	}
	return f.Close()
}
