package database

import (
	"context"
	"encoding/json"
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
		reader, ok := s.records.(interface {
			GetDeletedRecord(context.Context, identity.ProjectScope, string, string) (Record, error)
		})
		if !ok {
			return false, nil
		}
		record, err := reader.GetDeletedRecord(ctx, scope, collectionID, recordID)
		if errors.Is(err, ErrNotFound) {
			return false, nil
		}
		if err != nil {
			return false, err
		}
		return s.authorizeDeletedRecord(ctx, scope, collectionID, recordID, record.Data, filter)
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

// AuthorizeRealtimeRecordEvent authorizes a created or updated event and the
// collection resync fallback using one current policy/schema read. It avoids
// repeating those reads while keeping both decisions tied to the same policy
// snapshot. Deleted events continue to use AuthorizeRecordEvent so their
// captured authorization snapshot remains authoritative.
func (s *Service) AuthorizeRealtimeRecordEvent(ctx context.Context, scope identity.ProjectScope, collectionID, recordID, eventType string, filter *policy.Expression) (bool, error) {
	if eventType == "record.deleted" {
		return s.AuthorizeRecordEvent(ctx, scope, collectionID, recordID, eventType, filter)
	}
	if eventType != "record.created" && eventType != "record.updated" {
		return false, ErrInvalid
	}
	op, schema, err := s.recordOperation(ctx, scope, collectionID, "record.read", resourceSelector{id: recordID})
	if err != nil {
		return false, err
	}
	record, err := s.records.GetRecord(ctx, scope, collectionID, recordID)
	if errors.Is(err, ErrDenied) {
		return classifyRealtimeRecordDenialWithRules(scope, collectionID, op.rules)
	}
	if errors.Is(err, ErrNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if err := validateStoredRecord(schema, record.Data); err != nil {
		return false, err
	}
	if err := op.require(recordID, record.Data); err != nil {
		if errors.Is(err, ErrDenied) {
			return classifyRealtimeRecordDenialWithRules(scope, collectionID, op.rules)
		}
		return false, err
	}
	if filter != nil {
		if err := policy.Validate(*filter, recordFields(schema)); err != nil {
			return false, ErrDenied
		}
		fields := recordFields(schema)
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
		if !matches {
			return false, nil
		}
	}
	if err := authorizeCollectionResyncWithOperation(op); err != nil {
		return false, err
	}
	return true, nil
}

// AuthorizeRecordDeleteSnapshot evaluates a deleted event from the minimal
// policy-field snapshot captured in the same transaction as the outbox row.
func (s *Service) AuthorizeRecordDeleteSnapshot(ctx context.Context, scope identity.ProjectScope, collectionID, recordID string, raw json.RawMessage, filter *policy.Expression) (bool, error) {
	if len(raw) == 0 {
		return s.AuthorizeRecordEvent(ctx, scope, collectionID, recordID, "record.deleted", filter)
	}
	var data map[string]json.RawMessage
	if err := json.Unmarshal(raw, &data); err != nil {
		return false, fmt.Errorf("%w: decode deleted event authorization fields: %v", ErrUnavailable, err)
	}
	return s.authorizeDeletedRecord(ctx, scope, collectionID, recordID, data, filter)
}

// AuthorizeLegacyDeleteResync permits only a generic recovery cue for a
// pre-tombstone delete when current rules prove an unconditional collection
// read or an unconditional allow for the exact deleted resource. Row-dependent
// decisions cannot authorize it without the historical record values.
func (s *Service) AuthorizeLegacyDeleteResync(ctx context.Context, scope identity.ProjectScope, collectionID, recordID string) error {
	if !scope.Valid() || collectionID == "" || recordID == "" || !scope.HasPermission("record.read") {
		return ErrDenied
	}
	rules, err := s.policies.ListRules(ctx, scope, "record", "record.read", collectionID)
	if err != nil {
		if errors.Is(err, policy.ErrInvalidRules) {
			return ErrDenied
		}
		return fmt.Errorf("%w: load legacy delete policy: %w", ErrUnavailable, err)
	}
	allowed := false
	for _, rule := range rules {
		if rule.CollectionID != "" && rule.CollectionID != collectionID {
			continue
		}
		if rule.ResourceID != "" && rule.ResourceID != recordID {
			continue
		}
		fields := make(map[string]struct{})
		collectPolicyRecordFields(rule.Condition, fields)
		if len(fields) != 0 {
			if rule.Effect == policy.EffectDeny {
				return ErrLegacyDeleteHidden
			}
			continue
		}
		request := policy.Request{Scope: scope, CollectionID: collectionID, ResourceType: "record", Action: "record.read", ResourceID: recordID}
		matches, evalErr := request.EvaluateCondition(rule.Condition)
		if errors.Is(evalErr, policy.ErrMissingValue) {
			continue
		}
		if evalErr != nil {
			return fmt.Errorf("%w: evaluate legacy delete authorization: %w", ErrUnavailable, evalErr)
		}
		if !matches {
			continue
		}
		if rule.Effect == policy.EffectDeny {
			if rule.ResourceID != "" {
				return ErrLegacyDeleteHidden
			}
			return ErrDenied
		}
		if rule.Effect == policy.EffectAllow {
			allowed = true
		}
	}
	if !allowed {
		return ErrLegacyDeleteHidden
	}
	return nil
}

// LegacyDeleteNeedsSnapshotCue reports whether row-specific read policy can
// make a pre-tombstone snapshot stale. It also verifies that the principal can
// read the current authorized collection snapshot before a cue is permitted.
func (s *Service) LegacyDeleteNeedsSnapshotCue(ctx context.Context, scope identity.ProjectScope, collectionID string) (bool, error) {
	if !scope.Valid() || collectionID == "" || !scope.HasPermission("record.read") {
		return false, ErrDenied
	}
	rules, err := s.policies.ListRules(ctx, scope, "record", "record.read", collectionID)
	if err != nil {
		if errors.Is(err, policy.ErrInvalidRules) {
			return false, ErrDenied
		}
		return false, fmt.Errorf("%w: load legacy snapshot policy: %w", ErrUnavailable, err)
	}
	rowPolicy := false
	for _, rule := range rules {
		if rule.CollectionID != "" && rule.CollectionID != collectionID {
			continue
		}
		fields := make(map[string]struct{})
		collectPolicyRecordFields(rule.Condition, fields)
		if rule.ResourceID != "" || len(fields) > 0 {
			rowPolicy = true
			break
		}
	}
	if !rowPolicy {
		return false, nil
	}
	if err := s.AuthorizeCollectionResync(ctx, scope, collectionID); err != nil {
		return true, err
	}
	return true, nil
}

func (s *Service) authorizeDeletedRecord(ctx context.Context, scope identity.ProjectScope, collectionID, recordID string, data map[string]json.RawMessage, filter *policy.Expression) (bool, error) {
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
	allowed, err := op.allowed(recordID, data)
	if err != nil || !allowed || filter == nil {
		return allowed, err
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
	if err := collectValues(*filter, fields, data, values); err != nil {
		return false, ErrDenied
	}
	matches, err := policy.Evaluate(*filter, fields, values)
	if errors.Is(err, policy.ErrMissingValue) {
		return true, nil
	}
	if err != nil {
		return false, fmt.Errorf("%w: evaluate deleted record filter: %w", ErrUnavailable, err)
	}
	return matches, nil
}

// AuthorizeCollectionResync authorizes a watermark that has no associated
// event. Row-dependent allows remain eligible because the subsequent snapshot
// filters rows individually; unconditional collection denial still fails.
func (s *Service) AuthorizeCollectionResync(ctx context.Context, scope identity.ProjectScope, collectionID string) error {
	op, _, err := s.recordOperation(ctx, scope, collectionID, "record.read", resourceSelector{list: true})
	if err != nil {
		return err
	}
	return authorizeCollectionResyncWithOperation(op)
}

func authorizeCollectionResyncWithOperation(op operation) error {
	potentialAllow := false
	for _, rule := range op.rules {
		if rule.ResourceID != "" && rule.Effect != policy.EffectAllow {
			continue
		}
		// Evaluate trusted principal fields through the same request binding used
		// by ordinary record authorization. Only record operands may be missing.
		matches, evalErr := op.request.EvaluateCondition(rule.Condition)
		if errors.Is(evalErr, policy.ErrMissingValue) {
			if rule.Effect == policy.EffectAllow {
				potentialAllow = true
			}
			continue
		}
		if evalErr != nil {
			return ErrDenied
		}
		if matches && rule.Effect == policy.EffectDeny {
			return ErrDenied
		}
		if matches && rule.Effect == policy.EffectAllow {
			potentialAllow = true
		}
	}
	if !potentialAllow {
		return ErrDenied
	}
	return nil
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
	return classifyRealtimeRecordDenialWithRules(scope, collectionID, op.rules)
}

func classifyRealtimeRecordDenialWithRules(scope identity.ProjectScope, collectionID string, rules []policy.Rule) (bool, error) {
	var baseline []policy.Rule
	for _, rule := range rules {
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
