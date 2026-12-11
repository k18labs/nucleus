// Package auth contains password and credential primitives for internal
// authentication services. It does not expose a transport or login endpoint.
package auth

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"golang.org/x/crypto/argon2"
)

const (
	passwordSaltBytes = 16
	passwordKeyBytes  = 32
	maxPasswordBytes  = 1024
	maxHashString     = 512
	maxMemoryKiB      = 128 * 1024
	maxIterations     = 10
	maxThreads        = 8
)

// PasswordParams are Argon2id work factors. MemoryKiB is expressed in KiB.
type PasswordParams struct {
	MemoryKiB  uint32
	Iterations uint32
	Threads    uint8
}

// DefaultPasswordParams follows RFC 9106's lower-memory recommendation.
// Applications should benchmark these values on deployment hardware.
func DefaultPasswordParams() PasswordParams {
	return PasswordParams{MemoryKiB: 64 * 1024, Iterations: 3, Threads: 4}
}

type PasswordManager struct {
	params PasswordParams
	slots  chan struct{}
}

// NewPasswordManager bounds concurrent Argon2 work so attacker-triggered
// verification cannot allocate unbounded memory in parallel.
func NewPasswordManager(params PasswordParams, maxConcurrent int) (*PasswordManager, error) {
	if err := validatePasswordParams(params); err != nil {
		return nil, err
	}
	if maxConcurrent < 1 || maxConcurrent > 2 {
		return nil, fmt.Errorf("password concurrency must be between 1 and 2")
	}
	return &PasswordManager{params: params, slots: make(chan struct{}, maxConcurrent)}, nil
}

func NewDefaultPasswordManager(maxConcurrent int) (*PasswordManager, error) {
	return NewPasswordManager(DefaultPasswordParams(), maxConcurrent)
}

// Hash returns an Argon2id PHC-style string with a fresh random salt.
func (m *PasswordManager) Hash(ctx context.Context, password string) (string, error) {
	if m == nil {
		return "", fmt.Errorf("hash password: manager is nil")
	}
	if err := validatePassword(password); err != nil {
		return "", err
	}
	if err := m.acquire(ctx); err != nil {
		return "", err
	}
	defer m.release()

	salt := make([]byte, passwordSaltBytes)
	if _, err := rand.Read(salt); err != nil {
		return "", fmt.Errorf("generate password salt: %w", err)
	}
	derived := argon2.IDKey([]byte(password), salt, m.params.Iterations, m.params.MemoryKiB, m.params.Threads, passwordKeyBytes)
	return encodePasswordHash(m.params, salt, derived), nil
}

// Verify checks a password using only strictly bounded parameters parsed from
// the stored hash. Invalid hashes fail as data errors instead of selecting
// caller-controlled memory or CPU costs.
func (m *PasswordManager) Verify(ctx context.Context, encoded, password string) (bool, error) {
	if m == nil {
		return false, fmt.Errorf("verify password: manager is nil")
	}
	if err := validatePassword(password); err != nil {
		return false, err
	}
	params, salt, expected, err := parsePasswordHash(encoded)
	if err != nil {
		return false, err
	}
	if err := m.acquire(ctx); err != nil {
		return false, err
	}
	defer m.release()
	actual := argon2.IDKey([]byte(password), salt, params.Iterations, params.MemoryKiB, params.Threads, uint32(len(expected)))
	return subtle.ConstantTimeCompare(actual, expected) == 1, nil
}

// NeedsRehash reports whether a valid encoded hash uses parameters that differ
// from this manager's current settings.
func (m *PasswordManager) NeedsRehash(encoded string) (bool, error) {
	if m == nil {
		return false, fmt.Errorf("check password hash: manager is nil")
	}
	params, _, _, err := parsePasswordHash(encoded)
	if err != nil {
		return false, err
	}
	return params != m.params, nil
}

func (m *PasswordManager) acquire(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("wait for password hashing capacity: %w", err)
	}
	select {
	case m.slots <- struct{}{}:
		return nil
	case <-ctx.Done():
		return fmt.Errorf("wait for password hashing capacity: %w", ctx.Err())
	}
}

func (m *PasswordManager) release() { <-m.slots }

var ErrInvalidPassword = errors.New("invalid password length")

func validatePassword(password string) error {
	if len(password) < 12 || len(password) > maxPasswordBytes {
		return fmt.Errorf("%w: password must be between 12 and %d bytes", ErrInvalidPassword, maxPasswordBytes)
	}
	return nil
}

func validatePasswordParams(params PasswordParams) error {
	if params.MemoryKiB < 8*uint32(params.Threads) || params.MemoryKiB > maxMemoryKiB {
		return fmt.Errorf("Argon2id memory must be between 8 KiB per thread and %d KiB", maxMemoryKiB)
	}
	if params.Iterations < 1 || params.Iterations > maxIterations {
		return fmt.Errorf("Argon2id iterations must be between 1 and %d", maxIterations)
	}
	if params.Threads < 1 || params.Threads > maxThreads {
		return fmt.Errorf("Argon2id threads must be between 1 and %d", maxThreads)
	}
	return nil
}

func encodePasswordHash(params PasswordParams, salt, derived []byte) string {
	return fmt.Sprintf("$argon2id$v=19$m=%d,t=%d,p=%d$%s$%s",
		params.MemoryKiB, params.Iterations, params.Threads,
		base64.RawStdEncoding.EncodeToString(salt), base64.RawStdEncoding.EncodeToString(derived))
}

func parsePasswordHash(encoded string) (PasswordParams, []byte, []byte, error) {
	if len(encoded) == 0 || len(encoded) > maxHashString {
		return PasswordParams{}, nil, nil, fmt.Errorf("password hash has an invalid length")
	}
	parts := strings.Split(encoded, "$")
	if len(parts) != 6 || parts[0] != "" || parts[1] != "argon2id" || parts[2] != "v=19" {
		return PasswordParams{}, nil, nil, fmt.Errorf("password hash has an unsupported format")
	}
	var params PasswordParams
	seen := make(map[string]bool, 3)
	for _, item := range strings.Split(parts[3], ",") {
		key, value, ok := strings.Cut(item, "=")
		if !ok {
			return PasswordParams{}, nil, nil, fmt.Errorf("password hash has invalid parameters")
		}
		n, err := strconv.ParseUint(value, 10, 32)
		if err != nil {
			return PasswordParams{}, nil, nil, fmt.Errorf("password hash has invalid parameters")
		}
		switch key {
		case "m":
			if seen[key] {
				return PasswordParams{}, nil, nil, fmt.Errorf("password hash repeats parameter %q", key)
			}
			seen[key] = true
			params.MemoryKiB = uint32(n)
		case "t":
			if seen[key] {
				return PasswordParams{}, nil, nil, fmt.Errorf("password hash repeats parameter %q", key)
			}
			seen[key] = true
			params.Iterations = uint32(n)
		case "p":
			if seen[key] {
				return PasswordParams{}, nil, nil, fmt.Errorf("password hash repeats parameter %q", key)
			}
			seen[key] = true
			if n > 255 {
				return PasswordParams{}, nil, nil, fmt.Errorf("password hash has invalid parallelism")
			}
			params.Threads = uint8(n)
		default:
			return PasswordParams{}, nil, nil, fmt.Errorf("password hash has an unknown parameter")
		}
	}
	if len(seen) != 3 {
		return PasswordParams{}, nil, nil, fmt.Errorf("password hash is missing parameters")
	}
	if err := validatePasswordParams(params); err != nil {
		return PasswordParams{}, nil, nil, fmt.Errorf("password hash parameters are unsafe: %w", err)
	}
	salt, err := base64.RawStdEncoding.DecodeString(parts[4])
	if err != nil || len(salt) < passwordSaltBytes || len(salt) > 64 || base64.RawStdEncoding.EncodeToString(salt) != parts[4] {
		return PasswordParams{}, nil, nil, fmt.Errorf("password hash salt is invalid")
	}
	derived, err := base64.RawStdEncoding.DecodeString(parts[5])
	if err != nil || len(derived) != passwordKeyBytes || base64.RawStdEncoding.EncodeToString(derived) != parts[5] {
		return PasswordParams{}, nil, nil, fmt.Errorf("password hash digest is invalid")
	}
	return params, salt, derived, nil
}
