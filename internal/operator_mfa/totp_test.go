package operator_mfa

import (
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/pquerna/otp"
	"github.com/pquerna/otp/totp"
)

func TestTOTPMatchesRFC6238Vector(t *testing.T) {
	// RFC 6238 SHA-1 test secret, at Unix time 59. The six-digit form is 287082.
	secret := "GEZDGNBVGY3TQOJQGEZDGNBVGY3TQOJQ"
	counter, err := matchTOTPTimeStep(secret, "287082", time.Unix(59, 0), -1)
	if err != nil {
		t.Fatalf("match RFC vector: %v", err)
	}
	if counter != 1 {
		t.Fatalf("counter = %d, want 1", counter)
	}
}

func TestTOTPRequiresSixDigits(t *testing.T) {
	secret := "GEZDGNBVGY3TQOJQGEZDGNBVGY3TQOJQ"
	for _, code := range []string{"87082", "0287082", "28a082", " 287082", "287082 "} {
		t.Run(code, func(t *testing.T) {
			if _, err := matchTOTPTimeStep(secret, code, time.Unix(59, 0), -1); err == nil {
				t.Fatalf("accepted malformed code %q", code)
			}
		})
	}
}

func TestTOTPUsesThirtySecondStepsAndOneStepDrift(t *testing.T) {
	secret := "GEZDGNBVGY3TQOJQGEZDGNBVGY3TQOJQ"
	for _, counter := range []uint64{0, 2} {
		code, err := generateTOTPCodeAtCounterForTest(secret, counter)
		if err != nil {
			t.Fatal(err)
		}
		got, err := matchTOTPTimeStep(secret, code, time.Unix(30, 0), -1)
		if err != nil {
			t.Fatalf("counter %d not accepted in drift window: %v", counter, err)
		}
		if got != counter {
			t.Fatalf("matched counter = %d, want %d", got, counter)
		}
	}
	outside, err := generateTOTPCodeAtCounterForTest(secret, 3)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := matchTOTPTimeStep(secret, outside, time.Unix(30, 0), -1); err == nil {
		t.Fatal("accepted code two steps in the future")
	}
	outside, err = generateTOTPCodeAtCounterForTest(secret, 8)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := matchTOTPTimeStep(secret, outside, time.Unix(300, 0), -1); err == nil {
		t.Fatal("accepted code two steps in the past")
	}
}

func TestTOTPRejectsMalformedSeedAndReplayedStep(t *testing.T) {
	if _, err := matchTOTPTimeStep("not base32!", "287082", time.Unix(59, 0), -1); err == nil {
		t.Fatal("accepted malformed seed")
	}
	secret := "GEZDGNBVGY3TQOJQGEZDGNBVGY3TQOJQ"
	if _, err := matchTOTPTimeStep(secret, "287082", time.Unix(59, 0), 1); err == nil {
		t.Fatal("accepted already-used step")
	}
}

func TestTOTPEnrollmentSecretFormatting(t *testing.T) {
	secret, uri, err := generateTOTPSecret("Nucleus Platform", "alice@example.com")
	if err != nil {
		t.Fatalf("generate secret: %v", err)
	}
	if len(secret) != 32 || strings.Trim(secret, "ABCDEFGHIJKLMNOPQRSTUVWXYZ234567") != "" {
		t.Fatalf("secret is not 160-bit unpadded base32: %q", secret)
	}
	u, err := url.Parse(uri)
	if err != nil {
		t.Fatalf("parse provisioning URI: %v", err)
	}
	if u.Scheme != "otpauth" || u.Host != "totp" {
		t.Fatalf("URI = %q, want otpauth://totp", uri)
	}
	if u.Query().Get("secret") != secret || u.Query().Get("issuer") != "Nucleus Platform" || u.Query().Get("digits") != "6" || u.Query().Get("period") != "30" || u.Query().Get("algorithm") != "SHA1" {
		t.Fatalf("unexpected provisioning URI: %s", uri)
	}
	if u.Path != "/Nucleus Platform:alice@example.com" {
		t.Fatalf("URI label = %q", u.Path)
	}
}

func generateTOTPCodeAtCounterForTest(secret string, counter uint64) (string, error) {
	return totp.GenerateCodeCustom(secret, time.Unix(int64(counter*30), 0), totp.ValidateOpts{
		Period: 30, Skew: 0, Digits: otp.DigitsSix, Algorithm: otp.AlgorithmSHA1,
	})
}
