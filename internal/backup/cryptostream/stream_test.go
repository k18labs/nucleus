package cryptostream

import (
	"bytes"
	"context"
	"errors"
	"io"
	"strconv"
	"testing"
)

func TestEncryptDecryptRoundTripsBoundaries(t *testing.T) {
	key := bytes.Repeat([]byte{0x37}, 32)
	bundleID := bytes.Repeat([]byte{0x91}, 16)
	for _, size := range []int{0, 1, ChunkSize - 1, ChunkSize, ChunkSize + 1, 3*ChunkSize + 19} {
		t.Run(strconv.Itoa(size), func(t *testing.T) {
			plain := bytes.Repeat([]byte{byte(size % 251)}, size)
			var encrypted bytes.Buffer
			if err := Encrypt(context.Background(), &encrypted, bytes.NewReader(plain), key, bundleID, "objects/blob-1"); err != nil {
				t.Fatal(err)
			}
			var restored bytes.Buffer
			count, err := Decrypt(context.Background(), &restored, bytes.NewReader(encrypted.Bytes()), key, bundleID, "objects/blob-1")
			if err != nil || count != int64(size) || !bytes.Equal(restored.Bytes(), plain) {
				t.Fatalf("round trip size=%d count=%d err=%v", size, count, err)
			}
		})
	}
}

func TestDecryptRejectsTamperingTruncationAndTrailingBytes(t *testing.T) {
	key := bytes.Repeat([]byte{0x12}, 32)
	bundleID := bytes.Repeat([]byte{0x34}, 16)
	var encrypted bytes.Buffer
	plain := bytes.Repeat([]byte("payload"), 20000)
	if err := Encrypt(context.Background(), &encrypted, bytes.NewReader(plain), key, bundleID, "database.sqlite"); err != nil {
		t.Fatal(err)
	}
	cases := map[string]func([]byte) []byte{
		"header":             func(b []byte) []byte { b[10] ^= 1; return b },
		"first frame length": func(b []byte) []byte { b[36] = 0x7f; return b },
		"ciphertext":         func(b []byte) []byte { b[41] ^= 1; return b },
		"truncated":          func(b []byte) []byte { return b[:len(b)-1] },
		"trailing":           func(b []byte) []byte { return append(b, 0) },
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			corrupt := mutate(bytes.Clone(encrypted.Bytes()))
			var output bytes.Buffer
			if _, err := Decrypt(context.Background(), &output, bytes.NewReader(corrupt), key, bundleID, "database.sqlite"); err == nil {
				t.Fatal("Decrypt accepted modified input")
			}
		})
	}
	var wrongPath bytes.Buffer
	if _, err := Decrypt(context.Background(), &wrongPath, bytes.NewReader(encrypted.Bytes()), key, bundleID, "objects/database.sqlite"); err == nil {
		t.Fatal("Decrypt accepted a different logical path")
	}
	var wrongKey bytes.Buffer
	if _, err := Decrypt(context.Background(), &wrongKey, bytes.NewReader(encrypted.Bytes()), bytes.Repeat([]byte{0x13}, 32), bundleID, "database.sqlite"); err == nil {
		t.Fatal("Decrypt accepted a wrong key")
	}
}

func TestDecryptWaitsForRealEOFAfterTerminalFrame(t *testing.T) {
	key := bytes.Repeat([]byte{0x29}, 32)
	bundleID := bytes.Repeat([]byte{0x83}, 16)
	var encrypted bytes.Buffer
	if err := Encrypt(context.Background(), &encrypted, bytes.NewReader(nil), key, bundleID, "database.sqlite"); err != nil {
		t.Fatal(err)
	}
	reader := &zeroThenEOFReader{data: bytes.NewReader(encrypted.Bytes())}
	if _, err := Decrypt(context.Background(), io.Discard, reader, key, bundleID, "database.sqlite"); err != nil {
		t.Fatalf("Decrypt rejected a legal zero-progress read: %v", err)
	}
}

func TestEncryptDecryptCancellationAndInputValidation(t *testing.T) {
	key := bytes.Repeat([]byte{0x42}, 32)
	bundleID := bytes.Repeat([]byte{0x24}, 16)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	var encrypted bytes.Buffer
	if err := Encrypt(ctx, &encrypted, bytes.NewReader([]byte("x")), key, bundleID, "database.sqlite"); !errors.Is(err, context.Canceled) {
		t.Fatalf("Encrypt canceled error=%v", err)
	}
	if err := Encrypt(context.Background(), io.Discard, bytes.NewReader(nil), key, bundleID, "../escape"); err == nil {
		t.Fatal("Encrypt accepted a traversal path")
	}
	if _, err := Decrypt(context.Background(), io.Discard, bytes.NewReader(nil), key, bundleID, "database.sqlite"); err == nil {
		t.Fatal("Decrypt accepted a truncated header")
	}
}

type boundedReader struct {
	reader io.Reader
	max    int
}

func (r boundedReader) Read(p []byte) (int, error) {
	if len(p) > r.max {
		return 0, errors.New("reader buffer exceeded configured limit")
	}
	return r.reader.Read(p)
}

type zeroThenEOFReader struct {
	data *bytes.Reader
	zero bool
}

func (r *zeroThenEOFReader) Read(p []byte) (int, error) {
	if r.data.Len() == 0 && !r.zero {
		r.zero = true
		return 0, nil
	}
	return r.data.Read(p)
}

func TestEncryptUsesBoundedReads(t *testing.T) {
	key := bytes.Repeat([]byte{0x77}, 32)
	bundleID := bytes.Repeat([]byte{0x55}, 16)
	plain := bytes.Repeat([]byte{0x61}, 8*ChunkSize+3)
	var encrypted bytes.Buffer
	if err := Encrypt(context.Background(), &encrypted, boundedReader{reader: bytes.NewReader(plain), max: ChunkSize}, key, bundleID, "database.sqlite"); err != nil {
		t.Fatal(err)
	}
}

func TestEncryptHandlesShortWritesAndRejectsNoProgressWriter(t *testing.T) {
	key := bytes.Repeat([]byte{0x6a}, 32)
	bundleID := bytes.Repeat([]byte{0x5b}, 16)
	plain := bytes.Repeat([]byte("short-write"), ChunkSize/3+7)
	var encoded shortWriter
	if err := Encrypt(context.Background(), &encoded, bytes.NewReader(plain), key, bundleID, "database.sqlite"); err != nil {
		t.Fatalf("Encrypt with legal short writes: %v", err)
	}
	var restored bytes.Buffer
	if _, err := Decrypt(context.Background(), &restored, bytes.NewReader(encoded.Bytes()), key, bundleID, "database.sqlite"); err != nil || !bytes.Equal(restored.Bytes(), plain) {
		t.Fatalf("Decrypt after short writes: err=%v restored=%d", err, restored.Len())
	}
	if err := Encrypt(context.Background(), noProgressWriter{}, bytes.NewReader(plain), key, bundleID, "database.sqlite"); !errors.Is(err, io.ErrShortWrite) {
		t.Fatalf("Encrypt with no-progress writer = %v, want io.ErrShortWrite", err)
	}
}

type shortWriter struct{ bytes.Buffer }

func (w *shortWriter) Write(p []byte) (int, error) {
	if len(p) > 7 {
		p = p[:7]
	}
	return w.Buffer.Write(p)
}

type noProgressWriter struct{}

func (noProgressWriter) Write([]byte) (int, error) { return 0, nil }
