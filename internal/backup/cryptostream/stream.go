// Package cryptostream implements the bounded-memory payload framing used by
// encrypted nucleus backup bundles.
package cryptostream

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math"
	"strings"
)

const (
	ChunkSize  = 64 << 10
	headerSize = 36
	maxPath    = 256
)

var fileMagic = [8]byte{'N', 'U', 'C', 'P', 'A', 'Y', '0', '2'}

// Encrypt writes one framed AES-256-GCM stream. logicalPath is authenticated
// as AAD and must be a stable relative bundle path.
func Encrypt(ctx context.Context, dst io.Writer, src io.Reader, key, bundleID []byte, logicalPath string) error {
	if ctx == nil || dst == nil || src == nil || len(key) != 32 || len(bundleID) != 16 || !validPath(logicalPath) {
		return errors.New("invalid encrypted backup stream input")
	}
	aead, err := newAEAD(key)
	if err != nil {
		return err
	}
	header := make([]byte, headerSize)
	copy(header, fileMagic[:])
	copy(header[8:24], bundleID)
	if _, err := io.ReadFull(rand.Reader, header[24:]); err != nil {
		return fmt.Errorf("generate encrypted backup nonce prefix: %w", err)
	}
	if err := writeAll(dst, header); err != nil {
		return err
	}
	buffer := make([]byte, ChunkSize)
	var counter uint64
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		n, readErr := io.ReadFull(contextReader{ctx: ctx, r: src}, buffer)
		if readErr != nil && !errors.Is(readErr, io.EOF) && !errors.Is(readErr, io.ErrUnexpectedEOF) {
			return fmt.Errorf("read encrypted backup source: %w", readErr)
		}
		if n > 0 {
			if err := writeFrame(dst, aead, header, logicalPath, counter, buffer[:n]); err != nil {
				return err
			}
			if counter == math.MaxUint64 {
				return errors.New("encrypted backup frame counter exhausted")
			}
			counter++
		}
		if errors.Is(readErr, io.EOF) || errors.Is(readErr, io.ErrUnexpectedEOF) {
			break
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	return writeFrame(dst, aead, header, logicalPath, counter, nil)
}

// Decrypt authenticates and streams one encrypted backup payload. Each frame
// is verified before its plaintext is written; total length is never buffered.
func Decrypt(ctx context.Context, dst io.Writer, src io.Reader, key, bundleID []byte, logicalPath string) (int64, error) {
	if ctx == nil || dst == nil || src == nil || len(key) != 32 || len(bundleID) != 16 || !validPath(logicalPath) {
		return 0, errors.New("invalid encrypted backup stream input")
	}
	aead, err := newAEAD(key)
	if err != nil {
		return 0, err
	}
	header := make([]byte, headerSize)
	if _, err := io.ReadFull(contextReader{ctx: ctx, r: src}, header); err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return 0, ctxErr
		}
		return 0, errors.New("encrypted backup payload header is truncated")
	}
	if !bytes.Equal(header[:8], fileMagic[:]) || !bytes.Equal(header[8:24], bundleID) {
		return 0, errors.New("encrypted backup payload header is invalid")
	}
	buffer := make([]byte, ChunkSize+aead.Overhead())
	var counter uint64
	var total int64
	for {
		if err := ctx.Err(); err != nil {
			return total, err
		}
		var lengthBytes [4]byte
		if _, err := io.ReadFull(contextReader{ctx: ctx, r: src}, lengthBytes[:]); err != nil {
			if ctxErr := ctx.Err(); ctxErr != nil {
				return total, ctxErr
			}
			return total, errors.New("encrypted backup frame header is truncated")
		}
		length := binary.BigEndian.Uint32(lengthBytes[:])
		if length > ChunkSize {
			return total, errors.New("encrypted backup frame length exceeds limit")
		}
		cipherLength := int(length) + aead.Overhead()
		if _, err := io.ReadFull(contextReader{ctx: ctx, r: src}, buffer[:cipherLength]); err != nil {
			if ctxErr := ctx.Err(); ctxErr != nil {
				return total, ctxErr
			}
			return total, errors.New("encrypted backup frame is truncated")
		}
		nonce := frameNonce(header[24:36], counter)
		aad := frameAAD(header, logicalPath, counter, length)
		plain, err := aead.Open(buffer[:0], nonce, buffer[:cipherLength], aad)
		if err != nil {
			return total, errors.New("encrypted backup frame authentication failed")
		}
		if length == 0 {
			var extra [1]byte
			for {
				n, readErr := contextReader{ctx: ctx, r: src}.Read(extra[:])
				if n != 0 {
					return total, errors.New("encrypted backup payload has trailing data")
				}
				if errors.Is(readErr, io.EOF) {
					return total, nil
				}
				if readErr != nil {
					return total, readErr
				}
			}
		}
		if err := ctx.Err(); err != nil {
			return total, err
		}
		if err := writeAll(dst, plain); err != nil {
			return total, fmt.Errorf("write decrypted backup frame: %w", err)
		}
		total += int64(len(plain))
		if counter == math.MaxUint64 {
			return total, errors.New("encrypted backup frame counter exhausted")
		}
		counter++
	}
}

type contextReader struct {
	ctx context.Context
	r   io.Reader
}

func (r contextReader) Read(p []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	return r.r.Read(p)
}

func writeFrame(dst io.Writer, aead cipher.AEAD, header []byte, logicalPath string, counter uint64, plaintext []byte) error {
	if len(plaintext) > ChunkSize {
		return errors.New("encrypted backup frame length exceeds limit")
	}
	var length [4]byte
	binary.BigEndian.PutUint32(length[:], uint32(len(plaintext)))
	nonce := frameNonce(header[24:36], counter)
	ciphertext := aead.Seal(nil, nonce, plaintext, frameAAD(header, logicalPath, counter, uint32(len(plaintext))))
	if err := writeAll(dst, length[:]); err != nil {
		return err
	}
	return writeAll(dst, ciphertext)
}

func newAEAD(key []byte) (cipher.AEAD, error) {
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, errors.New("invalid AES-256 backup key")
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		return nil, errors.New("initialize backup AES-GCM")
	}
	return aead, nil
}

func frameNonce(prefix []byte, counter uint64) []byte {
	nonce := append([]byte(nil), prefix...)
	var encoded [8]byte
	binary.BigEndian.PutUint64(encoded[:], counter)
	for i := range encoded {
		nonce[4+i] ^= encoded[i]
	}
	return nonce
}

func frameAAD(header []byte, logicalPath string, counter uint64, length uint32) []byte {
	aad := make([]byte, 0, len(header)+4+len(logicalPath)+12)
	aad = append(aad, header...)
	var size [4]byte
	binary.BigEndian.PutUint32(size[:], uint32(len(logicalPath)))
	aad = append(aad, size[:]...)
	aad = append(aad, logicalPath...)
	var suffix [12]byte
	binary.BigEndian.PutUint64(suffix[:8], counter)
	binary.BigEndian.PutUint32(suffix[8:], length)
	return append(aad, suffix[:]...)
}

func validPath(path string) bool {
	return path != "" && len(path) <= maxPath && !strings.HasPrefix(path, "/") && !strings.Contains(path, "\\") && path != "." && path != ".." && !strings.Contains(path, "../") && !strings.Contains(path, "/..")
}

func writeAll(dst io.Writer, data []byte) error {
	for len(data) > 0 {
		n, err := dst.Write(data)
		if err != nil {
			return err
		}
		if n <= 0 {
			return io.ErrShortWrite
		}
		data = data[n:]
	}
	return nil
}
