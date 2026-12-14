package secrets_test

import (
	"bytes"
	"errors"
	"testing"

	"github.com/k18labs/nucleus/internal/secrets"
)

func TestEnvelopeRoundTripAndScopeBinding(t *testing.T) {
	master := secrets.Key{ID: "master-1", Bytes: bytes.Repeat([]byte{0x42}, secrets.MasterKeyBytes)}
	sealed, err := secrets.Seal(nil, master, "project-a", "secret-a", 1, []byte("private-value"))
	if err != nil {
		t.Fatal(err)
	}
	plain, err := secrets.Open(master, "project-a", "secret-a", 1, sealed)
	if err != nil || string(plain) != "private-value" {
		t.Fatalf("Open() = %q, %v", plain, err)
	}
	for _, scope := range []struct {
		project string
		secret  string
		version int64
	}{{"project-b", "secret-a", 1}, {"project-a", "secret-b", 1}, {"project-a", "secret-a", 2}} {
		if _, err := secrets.Open(master, scope.project, scope.secret, scope.version, sealed); !errors.Is(err, secrets.ErrAuthentication) {
			t.Errorf("Open(%q,%q,%d) error = %v, want authentication failure", scope.project, scope.secret, scope.version, err)
		}
	}
	wrongMaster := secrets.Key{ID: master.ID, Bytes: bytes.Repeat([]byte{0x43}, secrets.MasterKeyBytes)}
	if _, err := secrets.Open(wrongMaster, "project-a", "secret-a", 1, sealed); !errors.Is(err, secrets.ErrAuthentication) {
		t.Fatalf("Open with wrong master error = %v", err)
	}
}

func TestEnvelopeDetectsCiphertextAndMetadataTampering(t *testing.T) {
	master := secrets.Key{ID: "active", Bytes: bytes.Repeat([]byte{0x17}, secrets.MasterKeyBytes)}
	sealed, err := secrets.Seal(nil, master, "p", "s", 1, []byte("value"))
	if err != nil {
		t.Fatal(err)
	}
	tamperedData := sealed
	tamperedData.Data = bytes.Clone(sealed.Data)
	tamperedData.Data[len(tamperedData.Data)-1] ^= 1
	if _, err := secrets.Open(master, "p", "s", 1, tamperedData); !errors.Is(err, secrets.ErrAuthentication) {
		t.Errorf("tampered data error = %v", err)
	}
	tamperedWrap := sealed
	tamperedWrap.WrappedKey.Ciphertext = bytes.Clone(sealed.WrappedKey.Ciphertext)
	tamperedWrap.WrappedKey.Ciphertext[0] ^= 1
	if _, err := secrets.Open(master, "p", "s", 1, tamperedWrap); !errors.Is(err, secrets.ErrAuthentication) {
		t.Errorf("tampered wrapping error = %v", err)
	}
}

func TestRewrapPreservesValueCiphertextAndChangesWrappingKey(t *testing.T) {
	old := secrets.Key{ID: "old", Bytes: bytes.Repeat([]byte{0x31}, secrets.MasterKeyBytes)}
	next := secrets.Key{ID: "new", Bytes: bytes.Repeat([]byte{0x32}, secrets.MasterKeyBytes)}
	sealed, err := secrets.Seal(nil, old, "p", "s", 2, []byte("preserved"))
	if err != nil {
		t.Fatal(err)
	}
	rotated, err := secrets.Rewrap(nil, old, next, "p", "s", 2, sealed.WrappedKey)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Equal(rotated.Nonce, sealed.WrappedKey.Nonce) || bytes.Equal(rotated.Ciphertext, sealed.WrappedKey.Ciphertext) || rotated.KeyID != next.ID {
		t.Fatal("Rewrap() did not produce a distinct wrapping under the new key")
	}
	sealed.WrappedKey = rotated
	plain, err := secrets.Open(next, "p", "s", 2, sealed)
	if err != nil || string(plain) != "preserved" {
		t.Fatalf("Open() after rewrap = %q, %v", plain, err)
	}
}

func TestEnvelopeRejectsInvalidInputsAndShortRandomSource(t *testing.T) {
	master := secrets.Key{ID: "m1", Bytes: bytes.Repeat([]byte{0x7f}, secrets.MasterKeyBytes)}
	if _, err := secrets.Seal(nil, master, "p", "s", 0, []byte("value")); !errors.Is(err, secrets.ErrInvalid) {
		t.Errorf("Seal() invalid version error = %v", err)
	}
	if _, err := secrets.Seal(nil, master, "p", "s", 1, bytes.Repeat([]byte{'x'}, secrets.MaxSecretValueBytes+1)); !errors.Is(err, secrets.ErrInvalid) {
		t.Errorf("Seal() oversize error = %v", err)
	}
	if _, err := secrets.Seal(bytes.NewReader([]byte("short")), master, "p", "s", 1, []byte("value")); err == nil {
		t.Error("Seal() succeeded with an exhausted random source")
	}
	sealed, err := secrets.Seal(nil, master, "p", "s", 1, []byte("value"))
	if err != nil {
		t.Fatal(err)
	}
	sealed.WrappedKey.KeyID = "another"
	if _, err := secrets.Open(master, "p", "s", 1, sealed); !errors.Is(err, secrets.ErrInvalid) {
		t.Errorf("Open() key ID mismatch error = %v", err)
	}
}
