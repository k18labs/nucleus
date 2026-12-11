package grpc

import (
	"context"

	v1 "github.com/k18labs/nucleus/api/proto/nucleus/v1"
	"github.com/k18labs/nucleus/internal/database"
	"github.com/k18labs/nucleus/internal/gateway"
	"github.com/k18labs/nucleus/internal/secrets"
	"google.golang.org/protobuf/types/known/emptypb"
	"google.golang.org/protobuf/types/known/timestamppb"
)

func secretProto(item secrets.Secret) *v1.SecretMetadata {
	return &v1.SecretMetadata{
		Id: item.ID, ProjectId: item.ProjectID, Name: item.Name,
		ActiveVersion: item.ActiveVersion,
		CreatedAt:     timestamppb.New(item.CreatedAt), UpdatedAt: timestamppb.New(item.UpdatedAt),
	}
}

func (s *service) ListMetadata(ctx context.Context, request *v1.ListSecretMetadataRequest) (*v1.ListSecretMetadataResponse, error) {
	limit := int64(50)
	if request.Limit != nil {
		limit = *request.Limit
	}
	if limit < 1 || limit > secrets.MaxListLimit {
		return nil, secrets.ErrInvalidService
	}
	if len(request.Cursor) > gateway.MaxCursorBytes {
		return nil, database.ErrInvalid
	}
	call := state(ctx)
	principal := call.principal.Principal()
	afterName, afterID, err := gateway.SecretAfter(s.cursors, call.scope.ProjectID(), principal.ID(), string(principal.Type()), int(limit), request.Cursor)
	if err != nil {
		return nil, err
	}
	items, nextName, nextID, more, err := s.secrets.ListPage(ctx, call.scope, afterName, afterID, int(limit))
	if err != nil {
		return nil, err
	}
	next, err := gateway.SecretNext(s.cursors, call.scope.ProjectID(), principal.ID(), string(principal.Type()), int(limit), nextName, nextID, more)
	if err != nil {
		return nil, secrets.ErrUnavailable
	}
	response := &v1.ListSecretMetadataResponse{Items: make([]*v1.SecretMetadata, 0, len(items)), NextCursor: next}
	for _, item := range items {
		response.Items = append(response.Items, secretProto(item))
	}
	return response, nil
}

func (s *service) Create(ctx context.Context, request *v1.CreateSecretRequest) (*v1.SecretMetadata, error) {
	if len(request.Value) > secrets.MaxSecretValueBytes {
		return nil, secrets.ErrInvalidService
	}
	if err := s.auth.RequireRecentPassword(ctx, state(ctx).principal); err != nil {
		return nil, err
	}
	item, err := s.secrets.Create(ctx, state(ctx).principal, state(ctx).scope, request.Name, request.Value)
	if err != nil {
		return nil, err
	}
	return secretProto(item), nil
}

func (s *service) Rotate(ctx context.Context, request *v1.RotateSecretRequest) (*v1.SecretMetadata, error) {
	if len(request.Value) > secrets.MaxSecretValueBytes {
		return nil, secrets.ErrInvalidService
	}
	if err := s.auth.RequireRecentPassword(ctx, state(ctx).principal); err != nil {
		return nil, err
	}
	item, err := s.secrets.AddVersion(ctx, state(ctx).principal, state(ctx).scope, request.SecretId, request.Value)
	if err != nil {
		return nil, err
	}
	return secretProto(item), nil
}

func (s *service) Revoke(ctx context.Context, request *v1.RevokeSecretRequest) (*emptypb.Empty, error) {
	if err := s.auth.RequireRecentPassword(ctx, state(ctx).principal); err != nil {
		return nil, err
	}
	if err := s.secrets.Revoke(ctx, state(ctx).principal, state(ctx).scope, request.SecretId); err != nil {
		return nil, err
	}
	return &emptypb.Empty{}, nil
}
