package gateway

import (
	"testing"

	"github.com/k18labs/nucleus/internal/auth"
	"google.golang.org/grpc/codes"
)

func TestMFARequiredHasStableUnauthenticatedContract(t *testing.T) {
	failure := ClassifyError(auth.ErrMFARequired)
	if failure.HTTPStatus != 401 || failure.Code != "MFA_REQUIRED" || failure.GRPCCode != codes.Unauthenticated {
		t.Fatalf("MFA failure classification = %#v", failure)
	}
}
