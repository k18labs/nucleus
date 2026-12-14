package testauth

import (
	"context"
	"time"

	"github.com/k18labs/nucleus/internal/auth"
	"github.com/k18labs/nucleus/internal/persistence/dbx"
)

// AuthenticateOperator completes the mandatory MFA challenge for tests whose
// subject is downstream of operator authentication. Dedicated auth tests cover
// real factor storage, proof validation, replay and transport behavior.
func AuthenticateOperator(ctx context.Context, service *auth.Service, email, password string) (auth.Credentials, error) {
	verifier := verifier{}
	login, err := service.AuthenticateOperatorWithMFA(ctx, email, password, verifier)
	if err != nil {
		return auth.Credentials{}, err
	}
	if login.Challenge == nil {
		return auth.Credentials{}, auth.ErrMFARequired
	}
	if login.Challenge.Enrollment {
		if _, err := service.BeginOperatorEnrollment(ctx, verifier, login.Challenge.Token); err != nil {
			return auth.Credentials{}, err
		}
		result, err := service.CompleteOperatorEnrollment(ctx, verifier, login.Challenge.Token, "test-proof")
		if err != nil {
			return auth.Credentials{}, err
		}
		if result.Credentials == nil {
			return auth.Credentials{}, auth.ErrMFARequired
		}
		return *result.Credentials, nil
	}
	return service.CompleteOperatorLogin(ctx, verifier, login.Challenge.Token, "test-proof")
}

func StepUpOperator(ctx context.Context, service *auth.Service, principal auth.AuthenticatedPrincipal, password string) error {
	return service.StepUpOperator(ctx, principal, password, "test-proof", verifier{})
}

type verifier struct{}

func (verifier) HasActiveFactorTx(context.Context, *dbx.Tx, string) (bool, error) {
	return false, nil
}
func (verifier) VerifyProofTx(context.Context, *dbx.Tx, string, string, time.Time) (bool, error) {
	return true, nil
}
func (verifier) BeginEnrollmentTx(context.Context, *dbx.Tx, string, time.Time) (string, error) {
	return "otpauth://test", nil
}
func (verifier) ConfirmEnrollmentTx(context.Context, *dbx.Tx, string, string, time.Time) (bool, error) {
	return true, nil
}
func (verifier) GenerateRecoveryCodesTx(context.Context, *dbx.Tx, string, time.Time) ([]string, error) {
	return []string{"test-recovery"}, nil
}
