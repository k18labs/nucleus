package grpc

import (
	"context"
	v1 "github.com/k18labs/nucleus/api/proto/nucleus/v1"
	"github.com/k18labs/nucleus/internal/auth"
	"github.com/k18labs/nucleus/internal/gateway"
	"google.golang.org/grpc/metadata"
	"google.golang.org/protobuf/types/known/emptypb"
	"google.golang.org/protobuf/types/known/timestamppb"
)

func (s *service) OperatorLogin(ctx context.Context, _ *emptypb.Empty) (*v1.Credentials, error) {
	email, password, err := basicLogin(ctx)
	if err != nil {
		return nil, err
	}
	login, err := s.auth.AuthenticateOperatorWithMFA(ctx, email, password, s.operatorMFA)
	if err != nil {
		return credentialsResponse(ctx, auth.Credentials{}, err)
	}
	if login.Challenge != nil {
		return &v1.Credentials{MfaRequired: true, MfaEnrollmentRequired: login.Challenge.Enrollment, LoginChallenge: login.Challenge.Token, LoginChallengeExpiresAt: timestamppb.New(login.Challenge.ExpiresAt)}, nil
	}
	if login.Credentials != nil {
		return credentialsResponse(ctx, *login.Credentials, nil)
	}
	return nil, auth.ErrInvalidCredentials
}

func (s *service) CompleteOperatorLogin(ctx context.Context, r *v1.OperatorLoginCompletion) (*v1.Credentials, error) {
	if r == nil {
		return nil, auth.ErrInvalidCredentials
	}
	c, err := s.auth.CompleteOperatorLogin(ctx, s.operatorMFA, r.ChallengeToken, r.Code)
	return credentialsResponse(ctx, c, err)
}
func (s *service) BeginOperatorEnrollment(ctx context.Context, r *v1.OperatorChallenge) (*v1.OperatorProvisioning, error) {
	if r == nil {
		return nil, auth.ErrInvalidCredentials
	}
	uri, err := s.auth.BeginOperatorEnrollment(ctx, s.operatorMFA, r.ChallengeToken)
	if err != nil {
		return nil, err
	}
	return &v1.OperatorProvisioning{ProvisioningUri: uri}, nil
}
func (s *service) CompleteOperatorEnrollment(ctx context.Context, r *v1.OperatorEnrollmentConfirmation) (*v1.Credentials, error) {
	if r == nil {
		return nil, auth.ErrInvalidCredentials
	}
	result, err := s.auth.CompleteOperatorEnrollment(ctx, s.operatorMFA, r.ChallengeToken, r.Code)
	if err != nil {
		return credentialsResponse(ctx, auth.Credentials{}, err)
	}
	return credentialsResponseWithRecovery(ctx, result)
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
	return nil, auth.ErrMFARequired
}
func (s *service) OperatorStepUpWithMFA(ctx context.Context, r *v1.OperatorStepUpRequest) (*emptypb.Empty, error) {
	if r == nil || r.Password == "" || r.Code == "" {
		return nil, auth.ErrInvalidCredentials
	}
	return empty(s.auth.StepUpOperator(ctx, state(ctx).principal, r.Password, r.Code, s.operatorMFA))
}
func (s *service) RegenerateOperatorRecoveryCodes(ctx context.Context, r *v1.OperatorStepUpRequest) (*v1.OperatorRecoveryCodes, error) {
	if r == nil || r.Password == "" || r.Code == "" {
		return nil, auth.ErrInvalidCredentials
	}
	codes, err := s.auth.RegenerateOperatorRecoveryCodes(ctx, state(ctx).principal, r.Password, r.Code, s.operatorMFA)
	if err != nil {
		return nil, err
	}
	return &v1.OperatorRecoveryCodes{Codes: codes}, nil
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
