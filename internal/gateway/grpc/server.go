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
	"github.com/k18labs/nucleus/internal/audit"
	"github.com/k18labs/nucleus/internal/auth"
	"github.com/k18labs/nucleus/internal/database"
	"github.com/k18labs/nucleus/internal/gateway"
	"github.com/k18labs/nucleus/internal/identity"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/peer"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
)

type service struct {
	v1.UnimplementedAuthServiceServer
	v1.UnimplementedDatabaseServiceServer
	auth     *auth.Service
	data     *database.Service
	cursors  *gateway.Cursors
	limiter  *gateway.CredentialLimiter
	maxBytes int64
	logger   *slog.Logger
}

func New(a *auth.Service, d *database.Service, c *gateway.Cursors, l *gateway.CredentialLimiter, maxBytes int64, tlsConfig *tls.Config, logger *slog.Logger) *grpc.Server {
	s := &service{auth: a, data: d, cursors: c, limiter: l, maxBytes: maxBytes, logger: logger}
	opts := []grpc.ServerOption{
		grpc.MaxRecvMsgSize(int(min(maxBytes, int64(math.MaxInt)))),
		grpc.MaxHeaderListSize(16 * 1024),
		grpc.ConnectionTimeout(5 * time.Second),
		grpc.ChainUnaryInterceptor(s.observe, s.guard, s.authorize),
	}
	if tlsConfig != nil {
		opts = append(opts, grpc.Creds(credentials.NewTLS(tlsConfig)))
	}
	server := grpc.NewServer(opts...)
	v1.RegisterAuthServiceServer(server, s)
	v1.RegisterDatabaseServiceServer(server, s)
	return server
}

type callKey struct{}
type callState struct {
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
	attrs := []slog.Attr{slog.String("request_id", id), slog.String("operation", info.FullMethod), slog.String("outcome", status.Code(err).String()), slog.Duration("duration", time.Since(start))}
	if call.scope.Valid() {
		attrs = append(attrs, slog.String("project_id", call.scope.ProjectID()))
	} else if err == nil && call.credentialProject != "" {
		attrs = append(attrs, slog.String("project_id", call.credentialProject))
	}
	s.logger.LogAttrs(ctx, slog.LevelInfo, "gRPC request", attrs...)
	return res, err
}

func safeError(err error) error {
	if err == nil {
		return nil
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
	if info.FullMethod == v1.AuthService_Login_FullMethodName || info.FullMethod == v1.AuthService_Refresh_FullMethodName {
		budget := &s.limiter.Login
		if info.FullMethod == v1.AuthService_Refresh_FullMethodName {
			budget = &s.limiter.Refresh
		}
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
	project := req.(interface{ GetProjectId() string }).GetProjectId()
	if project == "" {
		return nil, database.ErrInvalid
	}
	switch info.FullMethod {
	case v1.AuthService_Login_FullMethodName, v1.AuthService_Refresh_FullMethodName:
		return next(ctx, req)
	}
	token, ok := gateway.Authorization(metadata.ValueFromIncomingContext(ctx, "authorization"), "Bearer")
	if !ok {
		return nil, auth.ErrInvalidCredentials
	}
	principal, err := s.auth.ValidateAccess(ctx, token)
	if err != nil {
		return nil, err
	}
	scope, err := s.auth.ResolveProjectScope(ctx, principal, project)
	if err != nil {
		return nil, err
	}
	if c, ok := req.(interface{ GetCollectionId() string }); ok && c.GetCollectionId() == "" {
		return nil, database.ErrInvalid
	}
	if r, ok := req.(interface{ GetRecordId() string }); ok && r.GetRecordId() == "" {
		return nil, database.ErrInvalid
	}
	call := state(ctx)
	call.scope, call.token = scope, token
	return next(ctx, req)
}
