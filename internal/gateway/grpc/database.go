package grpc

import (
	"context"
	"encoding/json"
	"net/url"

	v1 "github.com/k18labs/nucleus/api/proto/nucleus/v1"
	"github.com/k18labs/nucleus/internal/database"
	"github.com/k18labs/nucleus/internal/gateway"
	"google.golang.org/protobuf/types/known/emptypb"
	"google.golang.org/protobuf/types/known/timestamppb"
)

func collectionResponse(c database.Collection, err error) (*v1.Collection, error) {
	if err != nil {
		return nil, err
	}
	raw, err := json.Marshal(c.Schema)
	if err != nil {
		return nil, err
	}
	return &v1.Collection{Id: c.ID, ProjectId: c.ProjectID, Name: c.Name, SchemaJson: raw, SchemaVersion: c.SchemaVersion, CreatedAt: timestamppb.New(c.CreatedAt)}, nil
}

func recordResponse(r database.Record, err error) (*v1.Record, error) {
	if err != nil {
		return nil, err
	}
	raw, err := json.Marshal(r.Data)
	if err != nil {
		return nil, err
	}
	return &v1.Record{Id: r.ID, ProjectId: r.ProjectID, CollectionId: r.CollectionID, DataJson: raw, Version: r.Version, CreatedAt: timestamppb.New(r.CreatedAt), UpdatedAt: timestamppb.New(r.UpdatedAt)}, nil
}

func (s *service) CreateCollection(ctx context.Context, r *v1.CreateCollectionRequest) (*v1.Collection, error) {
	schema, err := database.DecodeCollectionSchema(r.SchemaJson)
	if err != nil {
		return nil, err
	}
	return collectionResponse(s.data.CreateCollection(ctx, state(ctx).scope, r.Name, schema))
}

func (s *service) ListCollections(ctx context.Context, r *v1.ListCollectionsRequest) (*v1.ListCollectionsResponse, error) {
	scope := state(ctx).scope
	path := "/v1/projects/" + url.PathEscape(scope.ProjectID()) + "/collections"
	p, err := s.cursors.Page(scope, path, r.Limit, r.Cursor, nil)
	if err != nil {
		return nil, err
	}
	items, at, id, more, err := s.data.ListCollectionsPage(ctx, scope, p.After, p.ID, p.Query.Limit)
	if err != nil {
		return nil, err
	}
	next, err := s.cursors.Next(p, at, id, more)
	if err != nil {
		return nil, err
	}
	out := &v1.ListCollectionsResponse{NextCursor: next}
	for _, item := range items {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		entry, err := collectionResponse(item, nil)
		if err != nil {
			return nil, err
		}
		out.Items = append(out.Items, entry)
	}
	return out, nil
}

func (s *service) ListRecords(ctx context.Context, r *v1.ListRecordsRequest) (*v1.ListRecordsResponse, error) {
	scope := state(ctx).scope
	path := "/v1/projects/" + url.PathEscape(scope.ProjectID()) + "/collections/" + url.PathEscape(r.CollectionId) + "/records"
	p, err := s.cursors.Page(scope, path, r.Limit, r.Cursor, r.FilterJson)
	if err != nil {
		return nil, err
	}
	items, at, id, more, err := s.data.ListRecords(ctx, scope, r.CollectionId, p.Filter, p.After, p.ID, p.Query.Limit)
	if err != nil {
		return nil, err
	}
	next, err := s.cursors.Next(p, at, id, more)
	if err != nil {
		return nil, err
	}
	out := &v1.ListRecordsResponse{NextCursor: next}
	for _, item := range items {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		entry, err := recordResponse(item, nil)
		if err != nil {
			return nil, err
		}
		out.Items = append(out.Items, entry)
	}
	return out, nil
}

func (s *service) GetRecord(ctx context.Context, r *v1.GetRecordRequest) (*v1.Record, error) {
	return recordResponse(s.data.GetRecord(ctx, state(ctx).scope, r.CollectionId, r.RecordId))
}

func (s *service) CreateRecord(ctx context.Context, r *v1.CreateRecordRequest) (*v1.Record, error) {
	data, err := gateway.Object(r.DataJson)
	if err != nil {
		return nil, err
	}
	return recordResponse(s.data.CreateRecord(ctx, state(ctx).scope, r.CollectionId, data))
}

func (s *service) UpdateRecord(ctx context.Context, r *v1.UpdateRecordRequest) (*v1.Record, error) {
	if r.GetExpectedVersion() < 1 {
		return nil, database.ErrInvalid
	}
	data, err := gateway.Object(r.DataJson)
	if err != nil {
		return nil, err
	}
	return recordResponse(s.data.UpdateRecord(ctx, state(ctx).scope, r.CollectionId, r.RecordId, r.GetExpectedVersion(), data))
}

func (s *service) DeleteRecord(ctx context.Context, r *v1.DeleteRecordRequest) (*emptypb.Empty, error) {
	if r.GetExpectedVersion() < 1 {
		return nil, database.ErrInvalid
	}
	if err := s.data.DeleteRecord(ctx, state(ctx).scope, r.CollectionId, r.RecordId, r.GetExpectedVersion()); err != nil {
		return nil, err
	}
	return &emptypb.Empty{}, nil
}
