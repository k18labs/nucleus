package gateway

import (
	"errors"

	"github.com/k18labs/nucleus/internal/auth"
	"github.com/k18labs/nucleus/internal/database"
	"google.golang.org/grpc/codes"
)

var ErrBodySize = errors.New("request too large")
var ErrCredentialLimit = errors.New("too many credential attempts")

type Failure struct {
	HTTPStatus int
	Code       string
	GRPCCode   codes.Code
	Message    string
}

// ClassifyError maps service failures to the public error contract of both transports.
func ClassifyError(err error) Failure {
	switch {
	case errors.Is(err, database.ErrInvalid):
		return Failure{400, "INVALID_ARGUMENT", codes.InvalidArgument, "Invalid request."}
	case errors.Is(err, auth.ErrInvalidCredentials):
		return Failure{401, "UNAUTHENTICATED", codes.Unauthenticated, "Authentication required."}
	case errors.Is(err, database.ErrDenied):
		return Failure{403, "PERMISSION_DENIED", codes.PermissionDenied, "Permission denied."}
	case errors.Is(err, database.ErrNotFound), errors.Is(err, auth.ErrProjectAccessDenied):
		return Failure{404, "NOT_FOUND", codes.NotFound, "Resource not found."}
	case errors.Is(err, database.ErrStaleVersion):
		return Failure{412, "ABORTED", codes.Aborted, "Record version has changed."}
	case errors.Is(err, database.ErrConflict):
		return Failure{409, "ABORTED", codes.Aborted, "Resource conflict."}
	case errors.Is(err, ErrBodySize):
		return Failure{413, "RESOURCE_EXHAUSTED", codes.ResourceExhausted, "Request body too large."}
	case errors.Is(err, ErrCredentialLimit):
		return Failure{429, "RESOURCE_EXHAUSTED", codes.ResourceExhausted, "Too many credential attempts."}
	}

	return Failure{503, "UNAVAILABLE", codes.Unavailable, "Service unavailable."}
}
