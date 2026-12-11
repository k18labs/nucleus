package grpc

import (
	"context"
	"encoding/base64"
	"strings"

	v1 "github.com/k18labs/nucleus/api/proto/nucleus/v1"
	"github.com/k18labs/nucleus/internal/auth"
	"github.com/k18labs/nucleus/internal/gateway"
	"google.golang.org/grpc/metadata"
	"google.golang.org/protobuf/types/known/emptypb"
	"google.golang.org/protobuf/types/known/timestamppb"
)

func (s *service) Login(ctx context.Context, r *v1.ProjectRequest) (*v1.Credentials, error) {
	email, password, err := basicLogin(ctx)
	if err != nil {
		return nil, err
	}
	c, err := s.auth.AuthenticateUser(ctx, r.ProjectId, email, password)
	return credentialsResponse(ctx, c, err)
}

func basicLogin(ctx context.Context) (string, string, error) {
	value, ok := gateway.Authorization(metadata.ValueFromIncomingContext(ctx, "authorization"), "Basic")
	if !ok {
		return "", "", auth.ErrInvalidCredentials
	}
	raw, err := base64.StdEncoding.Strict().DecodeString(value)
	if err != nil {
		return "", "", auth.ErrInvalidCredentials
	}
	email, password, ok := strings.Cut(string(raw), ":")
	if !ok || email == "" || password == "" {
		return "", "", auth.ErrInvalidCredentials
	}
	return email, password, nil
}

func (s *service) Refresh(ctx context.Context, r *v1.ProjectRequest) (*v1.Credentials, error) {
	token, ok := gateway.Authorization(metadata.ValueFromIncomingContext(ctx, "authorization"), "Bearer")
	if !ok {
		return nil, auth.ErrInvalidCredentials
	}
	c, err := s.auth.RefreshProject(ctx, r.ProjectId, token)
	return credentialsResponse(ctx, c, err)
}

func credentialsResponse(ctx context.Context, c auth.Credentials, err error) (*v1.Credentials, error) {
	if err != nil {
		return nil, err
	}
	state(ctx).credentialProject = c.ProjectID
	return &v1.Credentials{AccessToken: c.AccessToken, RefreshToken: c.RefreshToken, AccessExpiresAt: timestamppb.New(c.AccessExpiresAt), RefreshExpiresAt: timestamppb.New(c.ExpiresAt), TokenType: "Bearer"}, nil
}

func credentialsResponseWithRecovery(ctx context.Context, result auth.OperatorLoginResult) (*v1.Credentials, error) {
	if result.Credentials == nil {
		return nil, auth.ErrInvalidOperatorChallenge
	}
	response, err := credentialsResponse(ctx, *result.Credentials, nil)
	if err != nil {
		return nil, err
	}
	response.RecoveryCodes = append([]string(nil), result.RecoveryCodes...)
	return response, nil
}

func (s *service) Logout(ctx context.Context, r *v1.ProjectRequest) (*emptypb.Empty, error) {
	return s.logoutAccess(ctx, r.GetProjectId())
}

func (s *service) logoutAccess(ctx context.Context, projectID string) (*emptypb.Empty, error) {
	if err := s.auth.LogoutAccess(ctx, projectID, state(ctx).token); err != nil {
		return nil, err
	}
	return &emptypb.Empty{}, nil
}

func (s *service) GetMe(ctx context.Context, _ *v1.ProjectRequest) (*v1.Identity, error) {
	scope := state(ctx).scope
	p := scope.Principal()
	return &v1.Identity{ProjectId: scope.ProjectID(), PrincipalId: p.ID(), PrincipalType: string(p.Type()), RoleIds: scope.RoleIDs()}, nil
}
