package database

import (
	"context"
	"errors"

	"github.com/k18labs/nucleus/internal/identity"
	"github.com/k18labs/nucleus/internal/policy"
)

// AuthorizeRecordEvent returns only whether the current principal may receive
// metadata for this change. It never returns record contents.
func (s *Service) AuthorizeRecordEvent(ctx context.Context, scope identity.ProjectScope, collectionID, recordID string, eventType string, filter *policy.Expression) (bool, error) {
	if !scope.Valid() || collectionID == "" || recordID == "" {
		return false, ErrDenied
	}
	if eventType == "record.deleted" {
		if filter != nil {
			return false, nil
		}
		op, _, err := s.recordOperation(ctx, scope, collectionID, "record.read", resourceSelector{id: recordID})
		if errors.Is(err, ErrDenied) || errors.Is(err, ErrNotFound) {
			return false, nil
		}
		if err != nil {
			return false, err
		}
		return op.allowed(recordID, nil)
	}
	if eventType != "record.created" && eventType != "record.updated" {
		return false, ErrInvalid
	}
	record, err := s.GetRecord(ctx, scope, collectionID, recordID)
	if errors.Is(err, ErrDenied) || errors.Is(err, ErrNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if filter == nil {
		return true, nil
	}
	collection, err := s.records.GetCollection(ctx, scope, collectionID)
	if err != nil {
		return false, err
	}
	fields := recordFields(collection.Schema)
	if err := policy.Validate(*filter, fields); err != nil {
		return false, ErrDenied
	}
	values := make(map[string]policy.Value)
	if err := collectValues(*filter, fields, record.Data, values); err != nil {
		return false, ErrDenied
	}
	request := policy.Request{Scope: scope, CollectionID: collectionID, ResourceType: "record", ResourceID: recordID, Action: "record.read", AllowedFields: fields, Values: values}
	return request.EvaluateCondition(*filter)
}
