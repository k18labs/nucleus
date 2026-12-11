package grpc

import (
	"context"
	"encoding/json"

	v1 "github.com/k18labs/nucleus/api/proto/nucleus/v1"
	functionservice "github.com/k18labs/nucleus/internal/functions"
	"google.golang.org/protobuf/types/known/timestamppb"
)

func functionProto(item functionservice.Function) *v1.Function {
	return &v1.Function{Id: item.ID, ProjectId: item.ProjectID, Name: item.Name, ActiveRevisionId: item.ActiveRevisionID, CreatedAt: timestamppb.New(item.CreatedAt), UpdatedAt: timestamppb.New(item.UpdatedAt)}
}

func revisionProto(item functionservice.Revision) *v1.FunctionRevision {
	manifest, _ := json.Marshal(item.Manifest)
	return &v1.FunctionRevision{Id: item.ID, FunctionId: item.FunctionID, Version: item.Version, ArtifactDigest: item.ArtifactDigest, ManifestJson: manifest, CreatedAt: timestamppb.New(item.CreatedAt)}
}

func (s *service) ListFunctions(ctx context.Context, r *v1.ListFunctionsRequest) (*v1.ListFunctionsResponse, error) {
	limit := int(r.Limit)
	if limit == 0 {
		limit = 50
	}
	items, err := s.functions.List(ctx, state(ctx).scope, limit)
	if err != nil {
		return nil, err
	}
	response := &v1.ListFunctionsResponse{}
	for _, item := range items {
		response.Items = append(response.Items, functionProto(item))
	}
	return response, nil
}

func (s *service) CreateFunction(ctx context.Context, r *v1.CreateFunctionRequest) (*v1.Function, error) {
	item, err := s.functions.Create(ctx, state(ctx).principal, state(ctx).scope, r.Name, r.Artifact, r.ManifestJson)
	if err != nil {
		return nil, err
	}
	return functionProto(item), nil
}

func (s *service) ListRevisions(ctx context.Context, r *v1.ListRevisionsRequest) (*v1.ListRevisionsResponse, error) {
	limit := int(r.Limit)
	if limit == 0 {
		limit = 50
	}
	items, err := s.functions.ListRevisions(ctx, state(ctx).scope, r.FunctionId, limit)
	if err != nil {
		return nil, err
	}
	response := &v1.ListRevisionsResponse{}
	for _, item := range items {
		response.Items = append(response.Items, revisionProto(item))
	}
	return response, nil
}

func (s *service) AddRevision(ctx context.Context, r *v1.AddFunctionRevisionRequest) (*v1.FunctionRevision, error) {
	item, err := s.functions.AddRevision(ctx, state(ctx).principal, state(ctx).scope, r.FunctionId, r.Artifact, r.ManifestJson)
	if err != nil {
		return nil, err
	}
	return revisionProto(item), nil
}

func (s *service) SetActiveRevision(ctx context.Context, r *v1.SetActiveRevisionRequest) (*v1.Function, error) {
	item, err := s.functions.SetActive(ctx, state(ctx).principal, state(ctx).scope, r.FunctionId, r.RevisionId)
	if err != nil {
		return nil, err
	}
	return functionProto(item), nil
}
