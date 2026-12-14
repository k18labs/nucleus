package gateway

import (
	"testing"

	"github.com/k18labs/nucleus/internal/storage"
	"google.golang.org/grpc/codes"
)

func TestStorageFailuresMapToEquivalentRESTAndGRPCContracts(t *testing.T) {
	for _, tc := range []struct {
		err  error
		http int
		grpc codes.Code
	}{
		{storage.ErrInvalid, 400, codes.InvalidArgument},
		{storage.ErrDigestMismatch, 400, codes.InvalidArgument},
		{storage.ErrSizeMismatch, 400, codes.InvalidArgument},
		{storage.ErrDenied, 403, codes.PermissionDenied},
		{storage.ErrNotFound, 404, codes.NotFound},
		{storage.ErrConflict, 409, codes.Aborted},
		{storage.ErrUploadExpired, 409, codes.Aborted},
		{storage.ErrObjectTooLarge, 413, codes.ResourceExhausted},
		{storage.ErrBucketQuota, 429, codes.ResourceExhausted},
		{storage.ErrProjectQuota, 429, codes.ResourceExhausted},
		{storage.ErrConcurrentUploads, 429, codes.ResourceExhausted},
		{storage.ErrUnavailable, 503, codes.Unavailable},
	} {
		t.Run(tc.err.Error(), func(t *testing.T) {
			got := ClassifyError(tc.err)
			if got.HTTPStatus != tc.http || got.GRPCCode != tc.grpc {
				t.Fatalf("got HTTP %d / gRPC %s, want HTTP %d / gRPC %s", got.HTTPStatus, got.GRPCCode, tc.http, tc.grpc)
			}
		})
	}
}
