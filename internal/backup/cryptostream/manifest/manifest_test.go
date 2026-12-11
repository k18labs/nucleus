package manifest

import (
	"bytes"
	"encoding/binary"
	"testing"
)

type testManifest struct {
	Version int    `json:"version"`
	Name    string `json:"name"`
}

func TestSealOpenRoundTripAndAuthenticatedHeader(t *testing.T) {
	key := bytes.Repeat([]byte{0x2a}, 32)
	bundleID := bytes.Repeat([]byte{0x91}, BundleIDBytes)
	want := testManifest{Version: 2, Name: "backup"}
	encoded, err := SealJSON([]byte(`{"version":2,"name":"backup"}`), "key-abc_123", key, bundleID)
	if err != nil {
		t.Fatal(err)
	}
	envelope, got, err := Open[testManifest](encoded, key)
	if err != nil || got != want || envelope.KeyID != "key-abc_123" || !bytes.Equal(envelope.BundleID[:], bundleID) {
		t.Fatalf("Open() envelope=%+v value=%+v err=%v", envelope, got, err)
	}
	clear(envelope.Plaintext)
	if len(encoded) <= 13+len("key-abc_123")+BundleIDBytes+12+4 {
		t.Fatal("envelope omitted ciphertext")
	}
}

func TestOpenRejectsTamperingAndMalformedEnvelope(t *testing.T) {
	key := bytes.Repeat([]byte{0x13}, 32)
	bundleID := bytes.Repeat([]byte{0x27}, BundleIDBytes)
	encoded, err := SealJSON([]byte(`{"version":2,"name":"original"}`), "key-1", key, bundleID)
	if err != nil {
		t.Fatal(err)
	}
	keyIDLen := int(encoded[12])
	headerLength := headerBase + keyIDLen + headerTail
	cases := map[string]func([]byte) []byte{
		"magic":         func(b []byte) []byte { b[0] ^= 1; return b },
		"version":       func(b []byte) []byte { binary.BigEndian.PutUint32(b[8:12], 99); return b },
		"key id":        func(b []byte) []byte { b[13] ^= 1; return b },
		"bundle id":     func(b []byte) []byte { b[13+keyIDLen] ^= 1; return b },
		"nonce":         func(b []byte) []byte { b[13+keyIDLen+BundleIDBytes] ^= 1; return b },
		"ciphertext":    func(b []byte) []byte { b[len(b)-1] ^= 1; return b },
		"cipher length": func(b []byte) []byte { binary.BigEndian.PutUint32(b[headerLength-4:headerLength], 1); return b },
		"truncated":     func(b []byte) []byte { return b[:len(b)-1] },
		"trailing":      func(b []byte) []byte { return append(b, 0) },
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			if _, _, err := Open[testManifest](mutate(bytes.Clone(encoded)), key); err == nil {
				t.Fatal("Open accepted malformed or modified envelope")
			}
		})
	}
	if _, _, err := Open[testManifest](encoded, bytes.Repeat([]byte{0x14}, 32)); err == nil {
		t.Fatal("Open accepted the wrong key")
	}
}

func TestOpenRequiresStrictJSON(t *testing.T) {
	key := bytes.Repeat([]byte{0x51}, 32)
	bundleID := bytes.Repeat([]byte{0x52}, BundleIDBytes)
	for name, plaintext := range map[string][]byte{
		"unknown field":   []byte(`{"version":2,"name":"ok","extra":true}`),
		"trailing value":  []byte(`{"version":2,"name":"ok"} {}`),
		"duplicate field": []byte(`{"version":1,"version":2,"name":"ok"}`),
	} {
		t.Run(name, func(t *testing.T) {
			encoded := sealRaw(t, plaintext, "key-1", key, bundleID)
			if _, _, err := Open[testManifest](encoded, key); err == nil {
				t.Fatal("Open accepted non-strict JSON")
			}
		})
	}
}

func TestSealRejectsInvalidInputsAndOversizedPlaintext(t *testing.T) {
	key := bytes.Repeat([]byte{0x81}, 32)
	bundleID := bytes.Repeat([]byte{0x82}, BundleIDBytes)
	for _, keyID := range []string{"", " has-space", "bad.id", string(bytes.Repeat([]byte{'a'}, KeyIDMaxBytes+1))} {
		if _, err := SealJSON([]byte(`{"version":2,"name":"ok"}`), keyID, key, bundleID); err == nil {
			t.Fatalf("Seal accepted key ID %q", keyID)
		}
	}
	if _, err := SealJSON(bytes.Repeat([]byte{'x'}, PlainMaxBytes+1), "key-1", key, bundleID); err == nil {
		t.Fatal("Seal accepted oversized plaintext")
	}
	if _, err := SealJSON([]byte(`{"duplicate":1,"duplicate":2}`), "key-1", key, bundleID); err == nil {
		t.Fatal("Seal accepted duplicate JSON keys")
	}
	if _, _, err := Open[testManifest](nil, key); err == nil {
		t.Fatal("Open accepted empty input")
	}
}

func TestOpenRejectsOversizedEncodedEnvelopeBeforeAllocation(t *testing.T) {
	key := bytes.Repeat([]byte{0x35}, 32)
	encoded := make([]byte, headerBase+KeyIDMaxBytes+headerTail+PlainMaxBytes+TagBytes+1)
	copy(encoded[:8], magic[:])
	binary.BigEndian.PutUint32(encoded[8:12], Version)
	encoded[12] = KeyIDMaxBytes
	if _, _, err := Open[testManifest](encoded, key); err == nil {
		t.Fatal("Open accepted an envelope larger than the format cap")
	}
}

func TestSealAcceptsMaximumKeyIDLength(t *testing.T) {
	key := bytes.Repeat([]byte{0x73}, 32)
	bundleID := bytes.Repeat([]byte{0x74}, BundleIDBytes)
	keyID := "k" + string(bytes.Repeat([]byte{'a'}, KeyIDMaxBytes-1))
	encoded, err := SealJSON([]byte(`{"version":2,"name":"ok"}`), keyID, key, bundleID)
	if err != nil {
		t.Fatal(err)
	}
	envelope, got, err := Open[testManifest](encoded, key)
	if err != nil || envelope.KeyID != keyID || got.Name != "ok" {
		t.Fatalf("maximum key ID round trip envelope=%+v got=%+v err=%v", envelope, got, err)
	}
	clear(envelope.Plaintext)
}

func sealRaw(t *testing.T, plaintext []byte, keyID string, key, bundleID []byte) []byte {
	t.Helper()
	if len(plaintext) == 0 || len(plaintext) > PlainMaxBytes {
		t.Fatal("invalid test plaintext")
	}
	aead, err := newAEAD(key)
	if err != nil {
		t.Fatal(err)
	}
	nonce := bytes.Repeat([]byte{0x31}, aead.NonceSize())
	header := make([]byte, headerBase+len(keyID)+headerTail)
	copy(header[:8], magic[:])
	binary.BigEndian.PutUint32(header[8:12], Version)
	header[12] = byte(len(keyID))
	copy(header[13:], keyID)
	position := 13 + len(keyID)
	copy(header[position:position+BundleIDBytes], bundleID)
	position += BundleIDBytes
	copy(header[position:position+12], nonce)
	position += 12
	binary.BigEndian.PutUint32(header[position:position+4], uint32(len(plaintext)+aead.Overhead()))
	return append(header, aead.Seal(nil, nonce, plaintext, header)...)
}
