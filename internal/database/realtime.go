package database

import (
	"context"
	"errors"
	"fmt"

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
		if errors.Is(err, ErrDenied) {
			return s.classifyRealtimeRecordDenial(ctx, scope, collectionID)
		}
		if errors.Is(err, ErrNotFound) {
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
	if errors.Is(err, ErrDenied) {
		return s.classifyRealtimeRecordDenial(ctx, scope, collectionID)
	}
	if errors.Is(err, ErrNotFound) {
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
	matches, err := policy.Evaluate(*filter, fields, values)
	if errors.Is(err, policy.ErrMissingValue) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("%w: evaluate realtime filter: %w", ErrUnavailable, err)
	}
	return matches, nil
}

// Collection-level denial revokes the subscription. A record-specific denial
// only hides that row's event and must not reveal policy changes as activity.
func (s *Service) classifyRealtimeRecordDenial(ctx context.Context, scope identity.ProjectScope, collectionID string) (bool, error) {
	op, err := s.operation(ctx, scope, "record", "record.read", collectionID, resourceSelector{list: true})
	if errors.Is(err, ErrDenied) {
		return false, ErrDenied
	}
	if err != nil {
		return false, err
	}
	var baseline []policy.Rule
	for _, rule := range op.rules {
		if rule.ResourceID == "" {
			baseline = append(baseline, rule)
		}
	}
	if len(baseline) > 0 {
		allowed, err := policy.Authorize(policy.Request{Scope: scope, CollectionID: collectionID, ResourceType: "record", Action: "record.read", ResourceID: "realtime-baseline"}, baseline)
		if err != nil {
			return false, ErrDenied
		}
		if !allowed {
			return false, ErrDenied
		}
	}
	return false, nil
}
