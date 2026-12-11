package operator_mfa

import (
	"errors"
	"fmt"
	"regexp"
	"time"

	"github.com/pquerna/otp"
	"github.com/pquerna/otp/totp"
)

const (
	totpPeriodSeconds = 30
	totpDigits        = otp.DigitsSix
	totpSkew          = 1
)

var sixDigitTOTP = regexp.MustCompile(`^[0-9]{6}$`)

var errInvalidTOTP = errors.New("invalid TOTP")

// generateTOTPSecret creates a new SHA-1, six-digit, 30-second provisioning key.
func generateTOTPSecret(issuer, accountName string) (secret, provisioningURI string, err error) {
	if issuer == "" || accountName == "" {
		return "", "", fmt.Errorf("issuer and account name are required")
	}
	key, err := totp.Generate(totp.GenerateOpts{
		Issuer: issuer, AccountName: accountName,
		Period: totpPeriodSeconds, SecretSize: 20,
		Digits: totpDigits, Algorithm: otp.AlgorithmSHA1,
	})
	if err != nil {
		return "", "", fmt.Errorf("generate TOTP key: %w", err)
	}
	return key.Secret(), key.URL(), nil
}

// matchTOTPTimeStep validates a code in the current 30-second window and one
// adjacent window on either side. lastAcceptedCounter is -1 before any code has
// been accepted; matching steps at or below it are rejected as replays.
func matchTOTPTimeStep(secret, code string, now time.Time, lastAcceptedCounter int64) (uint64, error) {
	if !sixDigitTOTP.MatchString(code) {
		return 0, errInvalidTOTP
	}
	if now.Unix() < 0 {
		return 0, errInvalidTOTP
	}
	current := now.Unix() / totpPeriodSeconds
	start := current - totpSkew
	if start < 0 {
		start = 0
	}
	end := current + totpSkew
	options := totp.ValidateOpts{
		Period: totpPeriodSeconds, Skew: 0,
		Digits: totpDigits, Algorithm: otp.AlgorithmSHA1,
	}
	for counter := start; counter <= end; counter++ {
		if counter <= lastAcceptedCounter {
			continue
		}
		valid, err := totp.ValidateCustom(code, secret, time.Unix(counter*totpPeriodSeconds, 0), options)
		if err != nil {
			return 0, errInvalidTOTP
		}
		if valid {
			return uint64(counter), nil
		}
	}
	return 0, errInvalidTOTP
}
