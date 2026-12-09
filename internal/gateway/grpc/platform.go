package grpc

import (
	"context"
	v1 "github.com/k18labs/nucleus/api/proto/nucleus/v1"
	"github.com/k18labs/nucleus/internal/auth"
	"github.com/k18labs/nucleus/internal/gateway"
	"google.golang.org/grpc/metadata"
	"google.golang.org/protobuf/types/known/emptypb"
)

func (s *service) OperatorLogin(ctx context.Context, _ *emptypb.Empty) (*v1.Credentials, error) {
	email, password, err := basicLogin(ctx)
	if err != nil {
		return nil, err
	}
	c, err := s.auth.AuthenticateOperator(ctx, email, password)
	return credentialsResponse(ctx, c, err)
}
func (s *service) OperatorRefresh(ctx context.Context, _ *emptypb.Empty) (*v1.Credentials, error) {
	token, ok := gateway.Authorization(metadata.ValueFromIncomingContext(ctx, "authorization"), "Bearer")
	if !ok {
		return nil, auth.ErrInvalidCredentials
	}
	c, err := s.auth.RefreshOperator(ctx, token)
	return credentialsResponse(ctx, c, err)
}
func (s *service) OperatorLogout(ctx context.Context, _ *emptypb.Empty) (*emptypb.Empty, error) {
	return s.logoutAccess(ctx, "")
}
func (s *service) OperatorGetMe(ctx context.Context, _ *emptypb.Empty) (*v1.PlatformIdentity, error) {
	scope := state(ctx).platform
	p := scope.Principal()
	return &v1.PlatformIdentity{PrincipalId: p.ID(), PrincipalType: string(p.Type()), PlatformRole: string(scope.Role())}, nil
}
func passwordMetadata(ctx context.Context) (string, error) {
	values := metadata.ValueFromIncomingContext(ctx, "nucleus-password-bin")
	if len(values) != 1 || values[0] == "" {
		return "", auth.ErrInvalidCredentials
	}
	return values[0], nil
}
func (s *service) OperatorStepUp(ctx context.Context, _ *emptypb.Empty) (*emptypb.Empty, error) {
	return s.StepUp(ctx, nil)
}
func (s *service) StepUp(ctx context.Context, _ *v1.ProjectRequest) (*emptypb.Empty, error) {
	password, err := passwordMetadata(ctx)
	if err != nil {
		return nil, err
	}
	return empty(s.auth.StepUp(ctx, state(ctx).principal, password))
}
func (s *service) CompleteInvitation(ctx context.Context, r *v1.ProjectRequest) (*emptypb.Empty, error) {
	token, ok := gateway.Authorization(metadata.ValueFromIncomingContext(ctx, "authorization"), "Bearer")
	if !ok {
		return nil, auth.ErrInvalidCredentials
	}
	password, err := passwordMetadata(ctx)
	if err != nil {
		return nil, err
	}
	return empty(s.auth.CompleteInvitation(ctx, r.ProjectId, token, password))
}
func empty(err error) (*emptypb.Empty, error) {
	if err != nil {
		return nil, err
	}
	return &emptypb.Empty{}, nil
}
