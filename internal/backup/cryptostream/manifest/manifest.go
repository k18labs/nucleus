// Package manifest encrypts and authenticates bounded backup metadata.
package manifest

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
)

const (
	Version       = 2
	BundleIDBytes = 16
	KeyIDMaxBytes = 64
	PlainMaxBytes = 16 << 20
	headerBase    = 8 + 4 + 1
	headerTail    = BundleIDBytes + 12 + 4
	TagBytes      = 16
)

var magic = [8]byte{'N', 'U', 'C', 'B', 'K', '0', '0', '2'}

// Envelope contains the encoded authenticated header and ciphertext. BundleID
// and Plaintext are returned only after the GCM tag has been validated.
type Envelope struct {
	KeyID     string
	BundleID  [BundleIDBytes]byte
	Plaintext []byte
}

// KeyIDFromHeader returns the bounded key ID needed to select a keyring entry.
// The value is untrusted until Open successfully authenticates the envelope.
func KeyIDFromHeader(encoded []byte) (string, error) {
	if len(encoded) < headerBase || len(encoded) > headerBase+KeyIDMaxBytes+headerTail+PlainMaxBytes+TagBytes || !bytes.Equal(encoded[:8], magic[:]) || binary.BigEndian.Uint32(encoded[8:12]) != Version {
		return "", errors.New("encrypted backup manifest header is invalid")
	}
	length := int(encoded[12])
	if length < 1 || length > KeyIDMaxBytes || len(encoded) < headerBase+length {
		return "", errors.New("encrypted backup manifest key ID is invalid")
	}
	id := string(encoded[13 : 13+length])
	if !ValidKeyID(id) {
		return "", errors.New("encrypted backup manifest key ID is invalid")
	}
	return id, nil
}

// Seal JSON-encodes value, encrypts it with AES-256-GCM, and returns the
// version 2 envelope. Key material remains owned by the caller.
func SealJSON(plaintext []byte, keyID string, key, bundleID []byte) ([]byte, error) {
	if !ValidKeyID(keyID) || len(key) != 32 || len(bundleID) != BundleIDBytes {
		return nil, errors.New("invalid backup manifest encryption input")
	}
	if len(plaintext) == 0 || len(plaintext) > PlainMaxBytes {
		return nil, errors.New("backup manifest exceeds size limit")
	}
	if err := validateJSON(plaintext); err != nil {
		return nil, errors.New("backup manifest JSON is malformed")
	}
	aead, err := newAEAD(key)
	if err != nil {
		return nil, err
	}
	nonce := make([]byte, aead.NonceSize())
	if _, err := io.ReadFull(rand.Reader, nonce); err != nil {
		return nil, fmt.Errorf("generate backup manifest nonce: %w", err)
	}
	header := make([]byte, headerBase+len(keyID)+headerTail)
	copy(header[:8], magic[:])
	binary.BigEndian.PutUint32(header[8:12], Version)
	header[12] = byte(len(keyID))
	copy(header[13:], keyID)
	position := 13 + len(keyID)
	copy(header[position:position+BundleIDBytes], bundleID)
	position += BundleIDBytes
	copy(header[position:position+len(nonce)], nonce)
	position += len(nonce)
	binary.BigEndian.PutUint32(header[position:position+4], uint32(len(plaintext)+aead.Overhead()))
	ciphertext := aead.Seal(nil, nonce, plaintext, header)
	return append(header, ciphertext...), nil
}

func validateJSON(data []byte) error {
	decoder := json.NewDecoder(bytes.NewReader(data))
	if err := rejectDuplicateJSON(decoder, 0); err != nil {
		return err
	}
	if _, err := decoder.Token(); !errors.Is(err, io.EOF) {
		return errors.New("manifest JSON has trailing data")
	}
	return nil
}

// Open validates the fixed bounded header, authenticates the ciphertext before
// decoding it, and strictly decodes exactly one JSON value. Unknown fields and
// trailing JSON are rejected by DisallowUnknownFields and EOF checking.
func Open[T any](encoded, key []byte) (Envelope, T, error) {
	var zero T
	var envelope Envelope
	if len(encoded) < headerBase+1+headerTail+TagBytes || len(encoded) > headerBase+KeyIDMaxBytes+headerTail+PlainMaxBytes+TagBytes {
		return envelope, zero, errors.New("encrypted backup manifest size is invalid")
	}
	if !bytes.Equal(encoded[:8], magic[:]) || binary.BigEndian.Uint32(encoded[8:12]) != Version {
		return envelope, zero, errors.New("encrypted backup manifest header is invalid")
	}
	keyIDLength := int(encoded[12])
	if keyIDLength < 1 || keyIDLength > KeyIDMaxBytes {
		return envelope, zero, errors.New("encrypted backup manifest key ID length is invalid")
	}
	headerLength := headerBase + keyIDLength + headerTail
	if len(encoded) < headerLength+TagBytes {
		return envelope, zero, errors.New("encrypted backup manifest is truncated")
	}
	keyID, err := KeyIDFromHeader(encoded)
	if err != nil || len(key) != 32 {
		return envelope, zero, errors.New("encrypted backup manifest key is unavailable")
	}
	position := 13 + keyIDLength
	copy(envelope.BundleID[:], encoded[position:position+BundleIDBytes])
	position += BundleIDBytes
	nonce := encoded[position : position+12]
	position += 12
	cipherLength := int(binary.BigEndian.Uint32(encoded[position : position+4]))
	if cipherLength < TagBytes || cipherLength > PlainMaxBytes+TagBytes || len(encoded) != headerLength+cipherLength {
		return Envelope{}, zero, errors.New("encrypted backup manifest length is invalid")
	}
	aead, err := newAEAD(key)
	if err != nil {
		return Envelope{}, zero, err
	}
	plaintext, err := aead.Open(nil, nonce, encoded[headerLength:], encoded[:headerLength])
	if err != nil {
		return Envelope{}, zero, errors.New("encrypted backup manifest authentication failed")
	}
	if len(plaintext) == 0 || len(plaintext) > PlainMaxBytes {
		clear(plaintext)
		return Envelope{}, zero, errors.New("decrypted backup manifest size is invalid")
	}
	decoder := json.NewDecoder(bytes.NewReader(plaintext))
	if err := rejectDuplicateJSON(decoder, 0); err != nil {
		clear(plaintext)
		return Envelope{}, zero, errors.New("decrypted backup manifest is malformed")
	}
	if _, err := decoder.Token(); !errors.Is(err, io.EOF) {
		clear(plaintext)
		return Envelope{}, zero, errors.New("decrypted backup manifest has trailing data")
	}
	decoder = json.NewDecoder(bytes.NewReader(plaintext))
	decoder.DisallowUnknownFields()
	var value T
	if err := decoder.Decode(&value); err != nil {
		clear(plaintext)
		return Envelope{}, zero, errors.New("decrypted backup manifest is malformed")
	}
	if err := decoder.Decode(new(any)); !errors.Is(err, io.EOF) {
		clear(plaintext)
		return Envelope{}, zero, errors.New("decrypted backup manifest has trailing data")
	}
	envelope.KeyID = keyID
	envelope.Plaintext = plaintext
	return envelope, value, nil
}

func rejectDuplicateJSON(decoder *json.Decoder, depth int) error {
	if depth > 32 {
		return errors.New("manifest nesting exceeds limit")
	}
	token, err := decoder.Token()
	if err != nil {
		return err
	}
	delim, ok := token.(json.Delim)
	if !ok {
		return nil
	}
	switch delim {
	case '{':
		seen := make(map[string]struct{})
		for decoder.More() {
			keyToken, err := decoder.Token()
			if err != nil {
				return err
			}
			key, ok := keyToken.(string)
			if !ok {
				return errors.New("invalid manifest object key")
			}
			if _, duplicate := seen[key]; duplicate {
				return errors.New("duplicate manifest object key")
			}
			seen[key] = struct{}{}
			if err := rejectDuplicateJSON(decoder, depth+1); err != nil {
				return err
			}
		}
		_, err := decoder.Token()
		return err
	case '[':
		for decoder.More() {
			if err := rejectDuplicateJSON(decoder, depth+1); err != nil {
				return err
			}
		}
		_, err := decoder.Token()
		return err
	default:
		return errors.New("unexpected manifest JSON delimiter")
	}
}

func newAEAD(key []byte) (cipher.AEAD, error) {
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, errors.New("invalid backup AES-256 key")
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		return nil, errors.New("initialize backup AES-GCM")
	}
	return aead, nil
}

// ValidKeyID reports whether an untrusted key identifier fits the bounded
// manifest header syntax. Callers that perform work before sealing a manifest
// should validate it before creating temporary plaintext or bundle files.
func ValidKeyID(id string) bool {
	if id == "" || len(id) > KeyIDMaxBytes || strings.TrimSpace(id) != id {
		return false
	}
	for _, r := range id {
		if !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '-' || r == '_') {
			return false
		}
	}
	return true
}
