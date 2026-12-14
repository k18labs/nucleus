package operator_mfa

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/base32"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/k18labs/nucleus/internal/persistence/dbx"
	"github.com/k18labs/nucleus/internal/secrets"
)

const operatorPlatformNamespace = "nucleus.platform"
const RecoveryCodeCount = 10

// VerifyProofTx accepts a TOTP or a one-time recovery code and consumes the
// corresponding proof in the caller's transaction.
func (s *Service) VerifyProofTx(ctx context.Context, tx *dbx.Tx, operatorID, code string, now time.Time) (bool, error) {
	if s == nil || tx == nil || operatorID == "" || now.IsZero() {
		return false, ErrInvalidRepositoryInput
	}
	factor, err := NewRepository(nil).GetFactorTx(ctx, tx, operatorID)
	if err != nil {
		return false, err
	}
	if factor.State != FactorActive {
		return false, nil
	}
	seed, err := s.DecryptSeed(operatorID, factor.FactorVersion, factor.Envelope)
	if err != nil {
		return false, err
	}
	defer clear(seed)
	counter, err := matchTOTPTimeStep(string(seed), code, now, factor.LastAcceptedCounter)
	if err == nil {
		return NewRepository(nil).AdvanceCounterTx(ctx, tx, operatorID, int64(counter))
	}
	// Recovery codes are 160-bit random values in an unambiguous alphabet.
	// Decode canonically before hashing; arbitrary user input never reaches SQL.
	if len(code) != 35 || code[5] != '-' || code[11] != '-' || code[17] != '-' {
		return false, nil
	}
	compact := code[:5] + code[6:11] + code[12:17] + code[18:]
	raw, decodeErr := base32.StdEncoding.WithPadding(base32.NoPadding).DecodeString(strings.ToUpper(compact))
	if decodeErr != nil || len(raw) != 20 {
		clear(raw)
		return false, nil
	}
	defer clear(raw)
	digest := sha256.Sum256(raw)
	return NewRepository(nil).ConsumeRecoveryCodeTx(ctx, tx, operatorID, digest[:], now)
}

// GenerateRecoveryCodes makes ten independent 160-bit, human-readable codes
// and persists only SHA-256 digests. The plaintext is returned to the caller
// once and must not be logged or retained.
func (s *Service) GenerateRecoveryCodesTx(ctx context.Context, tx *dbx.Tx, operatorID string, now time.Time) ([]string, error) {
	if s == nil || tx == nil || operatorID == "" || now.IsZero() {
		return nil, ErrInvalidRepositoryInput
	}
	codes := make([]string, RecoveryCodeCount)
	digests := make([][]byte, RecoveryCodeCount)
	defer func() {
		for _, digest := range digests {
			clear(digest)
		}
	}()
	for i := range codes {
		var raw [20]byte
		if _, err := io.ReadFull(s.random, raw[:]); err != nil {
			clear(raw[:])
			for j := range codes {
				codes[j] = ""
			}
			return nil, fmt.Errorf("generate operator recovery code: %w", err)
		}
		encoded := base32.StdEncoding.WithPadding(base32.NoPadding).EncodeToString(raw[:])
		clear(raw[:])
		codes[i] = encoded[:5] + "-" + encoded[5:10] + "-" + encoded[10:15] + "-" + encoded[15:]
		compact := strings.ReplaceAll(codes[i], "-", "")
		decoded, err := base32.StdEncoding.WithPadding(base32.NoPadding).DecodeString(compact)
		if err != nil {
			return nil, err
		}
		digest := sha256.Sum256(decoded)
		clear(decoded)
		digests[i] = append([]byte(nil), digest[:]...)
	}
	if err := NewRepository(nil).ReplaceRecoveryCodeDigestsTx(ctx, tx, operatorID, digests, now); err != nil {
		for i := range codes {
			codes[i] = ""
		}
		return nil, err
	}
	return codes, nil
}

type keySource interface {
	Active() secrets.Key
	ByID(string) (secrets.Key, bool)
}

// Service owns the factor-envelope boundary. It does not retain master keys.
type Service struct {
	keys   keySource
	random io.Reader
}

func NewService(keys keySource, random io.Reader) *Service {
	if random == nil {
		random = rand.Reader
	}
	return &Service{keys: keys, random: random}
}

func (s *Service) EncryptSeed(operatorID string, factorVersion int64, seed []byte) (secrets.Ciphertext, error) {
	if s == nil || s.keys == nil {
		return secrets.Ciphertext{}, secrets.ErrInvalid
	}
	key := s.keys.Active()
	defer clear(key.Bytes)
	owned := append([]byte(nil), key.Bytes...)
	defer clear(owned)
	return secrets.Seal(s.random, secrets.Key{ID: key.ID, Bytes: owned}, operatorPlatformNamespace, operatorID, factorVersion, seed)
}

func (s *Service) DecryptSeed(operatorID string, factorVersion int64, encrypted secrets.Ciphertext) ([]byte, error) {
	if s == nil || s.keys == nil {
		return nil, secrets.ErrInvalid
	}
	key, ok := s.keys.ByID(encrypted.WrappedKey.KeyID)
	if !ok {
		clear(key.Bytes)
		return nil, secrets.ErrInvalid
	}
	defer clear(key.Bytes)
	owned := append([]byte(nil), key.Bytes...)
	defer clear(owned)
	return secrets.Open(secrets.Key{ID: key.ID, Bytes: owned}, operatorPlatformNamespace, operatorID, factorVersion, encrypted)
}

// HasActiveFactorTx reports whether the operator has completed enrollment.
func (s *Service) HasActiveFactorTx(ctx context.Context, tx *dbx.Tx, operatorID string) (bool, error) {
	if s == nil || tx == nil || operatorID == "" {
		return false, ErrInvalidRepositoryInput
	}
	var state string
	err := tx.QueryRowContext(ctx, `SELECT state FROM operator_mfa_factors WHERE operator_id=?`, operatorID).Scan(&state)
	if err == sql.ErrNoRows {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return state == string(FactorActive), nil
}

// BeginEnrollmentTx stores an encrypted pending seed and returns its URI once.
func (s *Service) BeginEnrollmentTx(ctx context.Context, tx *dbx.Tx, operatorID string, now time.Time) (string, error) {
	if s == nil || tx == nil || operatorID == "" || now.IsZero() {
		return "", ErrInvalidRepositoryInput
	}
	var email string
	if err := tx.QueryRowContext(ctx, `SELECT normalized_email FROM operators WHERE id=? AND status='active'`, operatorID).Scan(&email); err != nil {
		return "", err
	}
	repo := NewRepository(nil)
	factor, err := repo.GetFactorTx(ctx, tx, operatorID)
	version := int64(1)
	if err == nil {
		if factor.State == FactorActive {
			return "", errors.New("operator factor is already active")
		}
		version = factor.FactorVersion + 1
	} else if !errors.Is(err, sql.ErrNoRows) {
		return "", err
	}
	secret, uri, err := generateTOTPSecret("Nucleus", email)
	if err != nil {
		return "", err
	}
	envelope, err := s.EncryptSeed(operatorID, version, []byte(secret))
	if err != nil {
		return "", err
	}
	pending := Factor{OperatorID: operatorID, State: FactorPending, FactorVersion: version, Envelope: envelope, CreatedAt: now}
	if factor.OperatorID == "" {
		err = repo.CreateFactorTx(ctx, tx, pending)
	} else {
		err = repo.ReplaceFactorTx(ctx, tx, pending)
	}
	if err != nil {
		return "", fmt.Errorf("store pending operator factor: %w", err)
	}
	return uri, nil
}

// ConfirmEnrollmentTx verifies a pending factor and records its first accepted
// timestep while activating it in the caller's transaction.
func (s *Service) ConfirmEnrollmentTx(ctx context.Context, tx *dbx.Tx, operatorID, code string, now time.Time) (bool, error) {
	if s == nil || tx == nil || operatorID == "" || now.IsZero() {
		return false, ErrInvalidRepositoryInput
	}
	repo := NewRepository(nil)
	factor, err := repo.GetFactorTx(ctx, tx, operatorID)
	if err != nil {
		return false, err
	}
	if factor.State != FactorPending {
		return false, nil
	}
	seed, err := s.DecryptSeed(operatorID, factor.FactorVersion, factor.Envelope)
	if err != nil {
		return false, err
	}
	defer clear(seed)
	counter, err := matchTOTPTimeStep(string(seed), code, now, -1)
	if err != nil {
		return false, nil
	}
	activated, err := repo.ActivateFactorTx(ctx, tx, operatorID, now)
	if err != nil || !activated {
		return false, err
	}
	advanced, err := repo.AdvanceCounterTx(ctx, tx, operatorID, int64(counter))
	if err != nil || !advanced {
		return false, err
	}
	return true, nil
}
