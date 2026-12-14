package gateway

import (
	"errors"

	"github.com/k18labs/nucleus/internal/admin"
	"github.com/k18labs/nucleus/internal/auth"
	"github.com/k18labs/nucleus/internal/database"
	"github.com/k18labs/nucleus/internal/functions"
	"github.com/k18labs/nucleus/internal/projects"
	"github.com/k18labs/nucleus/internal/secrets"
	"github.com/k18labs/nucleus/internal/storage"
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
	case errors.Is(err, database.ErrInvalid), errors.Is(err, storage.ErrInvalid), errors.Is(err, secrets.ErrInvalidService), errors.Is(err, functions.ErrInvalid), errors.Is(err, storage.ErrDigestMismatch), errors.Is(err, storage.ErrSizeMismatch), errors.Is(err, projects.ErrInvalidProject), errors.Is(err, projects.ErrInvalidPage), errors.Is(err, auth.ErrInvalidProjectRole), errors.Is(err, auth.ErrInvalidVerification), errors.Is(err, auth.ErrInvalidPassword), errors.Is(err, auth.ErrInvalidEmail):
		return Failure{400, "INVALID_ARGUMENT", codes.InvalidArgument, "Invalid request."}
	case errors.Is(err, auth.ErrInvalidCredentials):
		return Failure{401, "UNAUTHENTICATED", codes.Unauthenticated, "Authentication required."}
	case errors.Is(err, auth.ErrMFARequired):
		return Failure{401, "MFA_REQUIRED", codes.Unauthenticated, "Operator second-factor verification is required."}
	case errors.Is(err, auth.ErrInvalidOperatorChallenge):
		return Failure{401, "MFA_CHALLENGE_INVALID", codes.Unauthenticated, "Operator second-factor challenge is invalid or expired."}
	case errors.Is(err, auth.ErrRecentPasswordRequired):
		return Failure{403, "STEP_UP_REQUIRED", codes.PermissionDenied, "A recent password verification is required."}
	case errors.Is(err, database.ErrDenied), errors.Is(err, admin.ErrDenied), errors.Is(err, storage.ErrDenied), errors.Is(err, secrets.ErrDenied), errors.Is(err, functions.ErrDenied), errors.Is(err, auth.ErrPlatformAccessDenied):
		return Failure{403, "PERMISSION_DENIED", codes.PermissionDenied, "Permission denied."}
	case errors.Is(err, database.ErrNotFound), errors.Is(err, storage.ErrNotFound), errors.Is(err, secrets.ErrNotFound), errors.Is(err, functions.ErrNotFound), errors.Is(err, auth.ErrProjectAccessDenied), errors.Is(err, admin.ErrNotFound):
		return Failure{404, "NOT_FOUND", codes.NotFound, "Resource not found."}
	case errors.Is(err, database.ErrStaleVersion):
		return Failure{412, "ABORTED", codes.Aborted, "Record version has changed."}
	case errors.Is(err, database.ErrConflict), errors.Is(err, storage.ErrConflict), errors.Is(err, secrets.ErrConflict), errors.Is(err, functions.ErrConflict), errors.Is(err, storage.ErrUploadExpired), errors.Is(err, projects.ErrSlugExists), errors.Is(err, admin.ErrStarterUnavailable), errors.Is(err, admin.ErrStarterSeedConflict), errors.Is(err, auth.ErrLastActiveOwner), errors.Is(err, auth.ErrMembershipExists), errors.Is(err, auth.ErrConflictingProjectRole), errors.Is(err, auth.ErrInvitationUnavailable), errors.Is(err, auth.ErrRegistrationUnavailable):
		return Failure{409, "ABORTED", codes.Aborted, "Resource conflict."}
	case errors.Is(err, ErrBodySize):
		return Failure{413, "RESOURCE_EXHAUSTED", codes.ResourceExhausted, "Request body too large."}
	case errors.Is(err, storage.ErrObjectTooLarge):
		return Failure{413, "RESOURCE_EXHAUSTED", codes.ResourceExhausted, "Object exceeds the configured size limit."}
	case errors.Is(err, storage.ErrBucketQuota), errors.Is(err, storage.ErrProjectQuota), errors.Is(err, storage.ErrConcurrentUploads):
		return Failure{429, "RESOURCE_EXHAUSTED", codes.ResourceExhausted, "Storage quota or concurrency limit exceeded."}
	case errors.Is(err, functions.ErrQuota):
		return Failure{429, "RESOURCE_EXHAUSTED", codes.ResourceExhausted, "Function storage quota exceeded."}
	case errors.Is(err, storage.ErrUnavailable), errors.Is(err, secrets.ErrUnavailable), errors.Is(err, functions.ErrUnavailable):
		return Failure{503, "UNAVAILABLE", codes.Unavailable, "Service is temporarily unavailable."}
	case errors.Is(err, ErrCredentialLimit):
		return Failure{429, "RESOURCE_EXHAUSTED", codes.ResourceExhausted, "Too many credential attempts."}
	}

	return Failure{503, "UNAVAILABLE", codes.Unavailable, "Service unavailable."}
}
