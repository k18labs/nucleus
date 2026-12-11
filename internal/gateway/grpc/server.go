// Package grpc adapts the nucleus.v1 contract to the shared project services.
package grpc

import (
	"context"
	"crypto/tls"
	"errors"
	"log/slog"
	"math"
	"time"

	"github.com/google/uuid"
	v1 "github.com/k18labs/nucleus/api/proto/nucleus/v1"
	"github.com/k18labs/nucleus/internal/admin"
	"github.com/k18labs/nucleus/internal/audit"
	"github.com/k18labs/nucleus/internal/auth"
	"github.com/k18labs/nucleus/internal/database"
	functionservice "github.com/k18labs/nucleus/internal/functions"
	"github.com/k18labs/nucleus/internal/gateway"
	"github.com/k18labs/nucleus/internal/identity"
	"github.com/k18labs/nucleus/internal/observability"
	secretservice "github.com/k18labs/nucleus/internal/secrets"
	"github.com/k18labs/nucleus/internal/storage"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/peer"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
)

type service struct {
	v1.UnimplementedAdminServiceServer
	v1.UnimplementedAuthServiceServer
	v1.UnimplementedDatabaseServiceServer
	v1.UnimplementedStorageServiceServer
	v1.UnimplementedFunctionServiceServer
	v1.UnimplementedSecretServiceServer
	admin       *admin.Service
	origin      string
	auth        *auth.Service
	operatorMFA auth.OperatorFactorVerifier
	data        *database.Service
	files       *storage.Service
	functions   *functionservice.Service
	secrets     *secretservice.Service
	cursors     *gateway.Cursors
	limiter     *gateway.CredentialLimiter
	maxBytes    int64
	logger      *slog.Logger
	metrics     *observability.Metrics
}

func New(a *auth.Service, d *database.Service, c *gateway.Cursors, l *gateway.CredentialLimiter, maxBytes int64, tlsConfig *tls.Config, logger *slog.Logger, administration *admin.Service, origin string, files ...*storage.Service) *grpc.Server {
	var fileService *storage.Service
	if len(files) > 0 {
		fileService = files[0]
	}
	return newServer(a, d, c, l, maxBytes, tlsConfig, logger, administration, origin, fileService, nil, nil, nil)
}

// NewWithFunctions registers the same project function service on gRPC as REST.
// Invocation is intentionally absent from the protocol until isolation passes.
func NewWithFunctions(a *auth.Service, d *database.Service, c *gateway.Cursors, l *gateway.CredentialLimiter, maxBytes int64, tlsConfig *tls.Config, logger *slog.Logger, administration *admin.Service, origin string, files *storage.Service, functions *functionservice.Service, operatorMFA ...auth.OperatorFactorVerifier) *grpc.Server {
	return newServer(a, d, c, l, maxBytes, tlsConfig, logger, administration, origin, files, functions, nil, operatorMFA, nil)
}

func NewWithServices(a *auth.Service, d *database.Service, c *gateway.Cursors, l *gateway.CredentialLimiter, maxBytes int64, tlsConfig *tls.Config, logger *slog.Logger, administration *admin.Service, origin string, files *storage.Service, functions *functionservice.Service, secrets *secretservice.Service, operatorMFA ...auth.OperatorFactorVerifier) *grpc.Server {
	return newServer(a, d, c, l, maxBytes, tlsConfig, logger, administration, origin, files, functions, secrets, operatorMFA, nil)
}

// NewWithServicesAndMetrics registers the same services as NewWithServices
// and records aggregate gRPC call metrics in the supplied collector.
func NewWithServicesAndMetrics(a *auth.Service, d *database.Service, c *gateway.Cursors, l *gateway.CredentialLimiter, maxBytes int64, tlsConfig *tls.Config, logger *slog.Logger, administration *admin.Service, origin string, files *storage.Service, functions *functionservice.Service, secrets *secretservice.Service, metrics *observability.Metrics, operatorMFA ...auth.OperatorFactorVerifier) *grpc.Server {
	return newServer(a, d, c, l, maxBytes, tlsConfig, logger, administration, origin, files, functions, secrets, operatorMFA, metrics)
}

func newServer(a *auth.Service, d *database.Service, c *gateway.Cursors, l *gateway.CredentialLimiter, maxBytes int64, tlsConfig *tls.Config, logger *slog.Logger, administration *admin.Service, origin string, files *storage.Service, functions *functionservice.Service, secrets *secretservice.Service, operatorMFA []auth.OperatorFactorVerifier, metrics ...*observability.Metrics) *grpc.Server {
	s := &service{admin: administration, origin: origin, auth: a, data: d, cursors: c, limiter: l, maxBytes: maxBytes, logger: logger, files: files, functions: functions, secrets: secrets}
	if len(operatorMFA) > 0 {
		s.operatorMFA = operatorMFA[0]
	}
	if len(metrics) > 0 {
		s.metrics = metrics[0]
	}
	opts := []grpc.ServerOption{
		grpc.WaitForHandlers(true),
		grpc.MaxRecvMsgSize(int(min(maxBytes, int64(math.MaxInt)))),
		grpc.MaxHeaderListSize(16 * 1024),
		grpc.ConnectionTimeout(5 * time.Second),
		grpc.ChainUnaryInterceptor(s.observe, s.guard, s.authorize),
		grpc.ChainStreamInterceptor(s.observeStream),
	}
	if tlsConfig != nil {
		opts = append(opts, grpc.Creds(credentials.NewTLS(tlsConfig)))
	}
	server := grpc.NewServer(opts...)
	v1.RegisterAuthServiceServer(server, s)
	v1.RegisterDatabaseServiceServer(server, s)
	v1.RegisterAdminServiceServer(server, s)
	if s.files != nil {
		v1.RegisterStorageServiceServer(server, s)
	}
	if s.functions != nil {
		v1.RegisterFunctionServiceServer(server, s)
	}
	if s.secrets != nil {
		v1.RegisterSecretServiceServer(server, s)
	}
	return server
}

type callKey struct{}
type callState struct {
	principal         auth.AuthenticatedPrincipal
	platform          identity.PlatformScope
	credentialProject string
	scope             identity.ProjectScope
	token             string
}

func state(ctx context.Context) *callState { return ctx.Value(callKey{}).(*callState) }

func (s *service) observe(ctx context.Context, req any, info *grpc.UnaryServerInfo, next grpc.UnaryHandler) (any, error) {
	start := time.Now()
	id := uuid.NewString()
	if err := grpc.SetHeader(ctx, metadata.Pairs("x-request-id", id)); err != nil {
		return nil, safeError(err)
	}
	ctx = audit.WithRequestID(ctx, id)
	call := new(callState)
	res, err := next(context.WithValue(ctx, callKey{}, call), req)
	err = safeError(err)
	if s.metrics != nil {
		s.metrics.ObserveGRPC(info.FullMethod, status.Code(err).String(), time.Since(start))
	}
	attrs := []slog.Attr{slog.String("request_id", id), slog.String("operation", info.FullMethod), slog.String("outcome", status.Code(err).String()), slog.Duration("duration", time.Since(start))}
	if call.scope.Valid() {
		attrs = append(attrs, slog.String("project_id", call.scope.ProjectID()))
	} else if err == nil && call.credentialProject != "" {
		attrs = append(attrs, slog.String("project_id", call.credentialProject))
	}
	s.logger.LogAttrs(ctx, slog.LevelInfo, "gRPC request", attrs...)
	return res, err
}

type contextualServerStream struct {
	grpc.ServerStream
	ctx context.Context
}

func (s contextualServerStream) Context() context.Context { return s.ctx }

func (s *service) observeStream(srv any, stream grpc.ServerStream, info *grpc.StreamServerInfo, next grpc.StreamHandler) error {
	start := time.Now()
	id := uuid.NewString()
	if err := grpc.SetHeader(stream.Context(), metadata.Pairs("x-request-id", id)); err != nil {
		return safeError(err)
	}
	call := new(callState)
	ctx := context.WithValue(audit.WithRequestID(stream.Context(), id), callKey{}, call)
	err := safeError(next(srv, contextualServerStream{ServerStream: stream, ctx: ctx}))
	if s.metrics != nil {
		s.metrics.ObserveGRPC(info.FullMethod, status.Code(err).String(), time.Since(start))
	}
	attrs := []slog.Attr{slog.String("request_id", id), slog.String("operation", info.FullMethod), slog.String("outcome", status.Code(err).String()), slog.Duration("duration", time.Since(start))}
	if call.scope.Valid() {
		attrs = append(attrs, slog.String("project_id", call.scope.ProjectID()))
	}
	s.logger.LogAttrs(ctx, slog.LevelInfo, "gRPC stream", attrs...)
	return err
}

func safeError(err error) error {
	if err == nil {
		return nil
	}
	if _, ok := status.FromError(err); ok {
		return err
	}
	for _, cause := range []error{context.Canceled, context.DeadlineExceeded} {
		if errors.Is(err, cause) {
			return status.FromContextError(cause).Err()
		}
	}
	f := gateway.ClassifyError(err)
	return status.Error(f.GRPCCode, f.Message)
}

func (s *service) guard(ctx context.Context, req any, info *grpc.UnaryServerInfo, next grpc.UnaryHandler) (any, error) {
	ctx, cancel := context.WithTimeout(ctx, gateway.HandlerTimeout)
	defer cancel()
	var budget interface{ Allow(string) bool }
	switch info.FullMethod {
	case v1.AuthService_Refresh_FullMethodName, v1.AuthService_OperatorRefresh_FullMethodName:
		budget = &s.limiter.Refresh
	case v1.AuthService_CompleteOperatorLogin_FullMethodName, v1.AuthService_BeginOperatorEnrollment_FullMethodName, v1.AuthService_CompleteOperatorEnrollment_FullMethodName, v1.AuthService_OperatorStepUp_FullMethodName, v1.AuthService_OperatorStepUpWithMFA_FullMethodName, v1.AuthService_RegenerateOperatorRecoveryCodes_FullMethodName:
		budget = &s.limiter.Factor
	case v1.AuthService_Login_FullMethodName, v1.AuthService_OperatorLogin_FullMethodName, v1.AuthService_StepUp_FullMethodName, v1.AuthService_CompleteInvitation_FullMethodName:
		budget = &s.limiter.Login
	}
	if budget != nil {
		p, ok := peer.FromContext(ctx)
		if !ok || p.Addr == nil || !budget.Allow(p.Addr.String()) {
			return nil, gateway.ErrCredentialLimit
		}
	}
	if int64(proto.Size(req.(proto.Message))) > s.maxBytes {
		return nil, gateway.ErrBodySize
	}
	result, err := next(ctx, req)
	if err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return result, nil
}

func (s *service) authorize(ctx context.Context, req any, info *grpc.UnaryServerInfo, next grpc.UnaryHandler) (any, error) {
	if len(metadata.ValueFromIncomingContext(ctx, "cookie")) != 0 {
		return nil, auth.ErrInvalidCredentials
	}
	method := info.FullMethod
	project := ""
	if p, ok := req.(interface{ GetProjectId() string }); ok {
		project = p.GetProjectId()
		if project == "" {
			return nil, database.ErrInvalid
		}
	}
	switch method {
	case v1.AuthService_Login_FullMethodName, v1.AuthService_Refresh_FullMethodName, v1.AuthService_OperatorLogin_FullMethodName, v1.AuthService_OperatorRefresh_FullMethodName, v1.AuthService_CompleteOperatorLogin_FullMethodName, v1.AuthService_BeginOperatorEnrollment_FullMethodName, v1.AuthService_CompleteOperatorEnrollment_FullMethodName, v1.AuthService_CompleteInvitation_FullMethodName:
		return next(ctx, req)
	}
	token, ok := gateway.Authorization(metadata.ValueFromIncomingContext(ctx, "authorization"), "Bearer")
	if !ok {
		return nil, auth.ErrInvalidCredentials
	}
	p, err := s.auth.ValidateAccess(ctx, token)
	if err != nil {
		return nil, err
	}
	call := state(ctx)
	call.principal, call.token = p, token
	switch method {
	case v1.AuthService_OperatorGetMe_FullMethodName, v1.AuthService_OperatorStepUp_FullMethodName, v1.AuthService_OperatorStepUpWithMFA_FullMethodName, v1.AuthService_RegenerateOperatorRecoveryCodes_FullMethodName, v1.AuthService_OperatorLogout_FullMethodName, v1.AdminService_CreateProject_FullMethodName, v1.AdminService_AdoptStarter_FullMethodName, v1.AdminService_ListPlatformAudit_FullMethodName:
		call.platform, err = s.auth.ResolvePlatformScope(ctx, p)
	case v1.AdminService_ListProjects_FullMethodName:
	case v1.AuthService_StepUp_FullMethodName, v1.AuthService_Logout_FullMethodName:
		if p.Principal().Type() != identity.PrincipalUser || p.ProjectID() != project {
			return nil, auth.ErrProjectAccessDenied
		}
	default:
		call.scope, err = s.auth.ResolveProjectScope(ctx, p, project)
	}
	if err != nil {
		return nil, err
	}
	switch method {
	case v1.AdminService_CreateProject_FullMethodName, v1.AdminService_AdoptStarter_FullMethodName, v1.AdminService_CreateInvitation_FullMethodName, v1.AdminService_DisableUser_FullMethodName, v1.AdminService_GrantRole_FullMethodName, v1.AdminService_RevokeRole_FullMethodName, v1.AdminService_RevokeSession_FullMethodName, v1.AdminService_ReplacePolicy_FullMethodName, v1.AdminService_ReplaceBucketPolicies_FullMethodName, v1.FunctionService_CreateFunction_FullMethodName, v1.FunctionService_AddRevision_FullMethodName, v1.FunctionService_SetActiveRevision_FullMethodName, v1.SecretService_Create_FullMethodName, v1.SecretService_Rotate_FullMethodName:
		if err := s.auth.RequireRecentPassword(ctx, p); err != nil {
			return nil, err
		}
	}
	if c, ok := req.(interface{ GetCollectionId() string }); ok && c.GetCollectionId() == "" {
		return nil, database.ErrInvalid
	}
	if r, ok := req.(interface{ GetRecordId() string }); ok && r.GetRecordId() == "" {
		return nil, database.ErrInvalid
	}
	return next(ctx, req)
}
