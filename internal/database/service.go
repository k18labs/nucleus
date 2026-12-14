package database

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"strings"
	"time"

	"github.com/k18labs/nucleus/internal/identity"
	"github.com/k18labs/nucleus/internal/policy"
	"github.com/k18labs/nucleus/internal/scalar"
)

var (
	ErrDenied             = errors.New("database access denied")
	ErrUnavailable        = errors.New("database service dependency unavailable")
	ErrLegacyDeleteHidden = errors.New("legacy delete authorization inputs unavailable")
)

const maxScanCandidates = 1000

// Service accepts the project scope resolved by authentication for this request.
type Service struct {
	records  Repository
	policies policy.Repository
}

func NewService(records Repository, policies policy.Repository) *Service {
	return &Service{records: records, policies: policies}
}

type operation struct {
	request policy.Request
	rules   []policy.Rule
}

// A create has no ID yet, so only a wildcard rule can authorize it.
// A list can encounter any ID. Other operations require a concrete ID.
type resourceSelector struct {
	id   string
	list bool
}

func (s *Service) operation(ctx context.Context, scope identity.ProjectScope, resourceType, action, collectionID string, selector resourceSelector) (operation, error) {
	if !scope.Valid() || !scope.HasPermission(action) {
		return operation{}, ErrDenied
	}
	rules, err := s.policies.ListRules(ctx, scope, resourceType, action, collectionID)
	if err != nil && !errors.Is(err, policy.ErrInvalidRules) {
		return operation{}, fmt.Errorf("%w: %w", ErrUnavailable, err)
	}
	if err != nil || len(rules) > policy.MaxRules {
		return operation{}, ErrDenied
	}
	for _, rule := range rules {
		if rule.CollectionID != "" && rule.CollectionID != collectionID {
			continue
		}
		if !selector.list && rule.ResourceID != "" && rule.ResourceID != selector.id {
			continue
		}
		if rule.Effect == policy.EffectAllow && rule.ProjectID == scope.ProjectID() && rule.ResourceType == resourceType && rule.Action == action {
			return operation{request: policy.Request{Scope: scope, CollectionID: collectionID, ResourceType: resourceType, Action: action}, rules: rules}, nil
		}
	}
	return operation{}, ErrDenied
}

func (op operation) wildcard() operation {
	op.request.Wildcard = true
	return op
}

func (op operation) allowed(id string, data map[string]json.RawMessage) (bool, error) {
	req := op.request
	req.ResourceID = id
	if data != nil {
		req.Values = make(map[string]policy.Value)
		for _, rule := range op.rules {
			if (rule.CollectionID != "" && rule.CollectionID != req.CollectionID) || (rule.ResourceID != "" && rule.ResourceID != id) {
				continue
			}
			if err := collectValues(rule.Condition, req.AllowedFields, data, req.Values); err != nil {
				return false, fmt.Errorf("%w: invalid record operand: %v", ErrUnavailable, err)
			}
		}
	}
	allowed, err := policy.Authorize(req, op.rules)
	if errors.Is(err, policy.ErrMissingValue) {
		return false, nil
	}
	if err != nil {
		return false, ErrDenied
	}
	return allowed, nil
}

func (op operation) require(id string, data map[string]json.RawMessage) error {
	allowed, err := op.allowed(id, data)
	if err != nil {
		return err
	}
	if !allowed {
		return ErrDenied
	}
	return nil
}

func (s *Service) CreateCollection(ctx context.Context, scope identity.ProjectScope, name string, schema CollectionSchema) (Collection, error) {
	op, err := s.operation(ctx, scope, "collection", "collection.create", "", resourceSelector{})
	if err != nil {
		return Collection{}, err
	}
	if err := op.wildcard().require("", nil); err != nil {
		return Collection{}, err
	}
	return s.records.CreateCollection(ctx, scope, name, schema)
}

func (s *Service) ListCollections(ctx context.Context, scope identity.ProjectScope, limit int) ([]Collection, error) {
	items, _, _, _, err := s.ListCollectionsPage(ctx, scope, time.Time{}, "", limit)
	return items, err
}

func (s *Service) ListCollectionsPage(ctx context.Context, scope identity.ProjectScope, afterCreatedAt time.Time, afterID string, limit int) ([]Collection, time.Time, string, bool, error) {
	op, err := s.operation(ctx, scope, "collection", "collection.read", "", resourceSelector{list: true})
	if err != nil {
		return nil, time.Time{}, "", false, err
	}
	limit, err = pageLimit(limit)
	if err != nil {
		return nil, time.Time{}, "", false, err
	}
	// Collection rules depend only on the trusted scope and resource ID.
	// Their wildcard decision and bounded list of exceptions let storage
	// apply authorization before the page limit, regardless of project size.
	wildcard, err := op.wildcard().allowed("", nil)
	if err != nil {
		return nil, time.Time{}, "", false, err
	}
	seen := make(map[string]bool)
	var exceptions []string
	for _, rule := range op.rules {
		id := rule.ResourceID
		if id == "" || seen[id] {
			continue
		}
		seen[id] = true
		allowed, err := op.allowed(id, nil)
		if err != nil {
			return nil, time.Time{}, "", false, err
		}
		if allowed != wildcard {
			exceptions = append(exceptions, id)
		}
	}
	items, more, err := s.records.ListCollectionsPage(ctx, scope, exceptions, wildcard, afterCreatedAt, afterID, limit)
	if len(items) > 0 {
		last := items[len(items)-1]
		afterCreatedAt, afterID = last.CreatedAt, last.ID
	}
	return items, afterCreatedAt, afterID, more, err
}

func (s *Service) recordOperation(ctx context.Context, scope identity.ProjectScope, collectionID, action string, selector resourceSelector) (operation, CollectionSchema, error) {
	op, err := s.operation(ctx, scope, "record", action, collectionID, selector)
	if err != nil {
		return operation{}, CollectionSchema{}, err
	}
	c, err := s.records.GetCollection(ctx, scope, collectionID)
	if err != nil {
		return operation{}, CollectionSchema{}, err
	}
	op.request.AllowedFields = recordFields(c.Schema)
	return op, c.Schema, nil
}

func (s *Service) CreateRecord(ctx context.Context, scope identity.ProjectScope, collectionID string, data map[string]json.RawMessage) (Record, error) {
	op, schema, err := s.recordOperation(ctx, scope, collectionID, "record.write", resourceSelector{})
	if err != nil {
		return Record{}, err
	}
	proposed, err := NormalizeRecordData(schema, data)
	if err != nil {
		return Record{}, err
	}
	if err := op.wildcard().require("", proposed); err != nil {
		return Record{}, err
	}
	return s.records.CreateRecord(ctx, scope, collectionID, proposed)
}

func (s *Service) existingRecord(ctx context.Context, scope identity.ProjectScope, collectionID, recordID, action string) (Record, operation, CollectionSchema, error) {
	if recordID == "" {
		return Record{}, operation{}, CollectionSchema{}, ErrDenied
	}
	op, schema, err := s.recordOperation(ctx, scope, collectionID, action, resourceSelector{id: recordID})
	if err != nil {
		return Record{}, operation{}, CollectionSchema{}, err
	}
	r, err := s.records.GetRecord(ctx, scope, collectionID, recordID)
	if err != nil {
		return Record{}, operation{}, CollectionSchema{}, err
	}
	if err := validateStoredRecord(schema, r.Data); err != nil {
		return Record{}, operation{}, CollectionSchema{}, err
	}
	if err := op.require(r.ID, r.Data); err != nil {
		return Record{}, operation{}, CollectionSchema{}, err
	}
	return r, op, schema, nil
}

func (s *Service) GetRecord(ctx context.Context, scope identity.ProjectScope, collectionID, recordID string) (Record, error) {
	r, _, _, err := s.existingRecord(ctx, scope, collectionID, recordID, "record.read")
	return r, err
}

func (s *Service) UpdateRecord(ctx context.Context, scope identity.ProjectScope, collectionID, recordID string, expectedVersion int64, data map[string]json.RawMessage) (Record, error) {
	current, op, schema, err := s.existingRecord(ctx, scope, collectionID, recordID, "record.write")
	if err != nil {
		return Record{}, err
	}
	if err := checkVersion(expectedVersion, current.Version); err != nil {
		return Record{}, err
	}
	if len(data) > len(schema.Fields) {
		return Record{}, fmt.Errorf("%w: too many patch fields", ErrInvalid)
	}
	merged := make(map[string]json.RawMessage, len(current.Data))
	maps.Copy(merged, current.Data)
	maps.Copy(merged, data)
	proposed, err := NormalizeRecordData(schema, merged)
	if err != nil {
		return Record{}, err
	}
	if err := op.require(recordID, proposed); err != nil {
		return Record{}, err
	}
	return s.records.UpdateRecord(ctx, scope, collectionID, recordID, expectedVersion, proposed)
}

func (s *Service) DeleteRecord(ctx context.Context, scope identity.ProjectScope, collectionID, recordID string, expectedVersion int64) error {
	current, _, _, err := s.existingRecord(ctx, scope, collectionID, recordID, "record.delete")
	if err != nil {
		return err
	}
	if err := checkVersion(expectedVersion, current.Version); err != nil {
		return err
	}
	if writer, ok := s.records.(interface {
		DeleteRecordWithSnapshot(context.Context, identity.ProjectScope, string, string, int64, map[string]json.RawMessage) error
	}); ok {
		rules, err := s.policies.ListRules(ctx, scope, "record", "record.read", collectionID)
		if err != nil {
			return fmt.Errorf("%w: load read policy for delete snapshot: %w", ErrUnavailable, err)
		}
		needed := make(map[string]struct{})
		for _, rule := range rules {
			collectPolicyRecordFields(rule.Condition, needed)
		}
		minimal := make(map[string]json.RawMessage, len(needed))
		for field := range needed {
			if value, ok := current.Data[field]; ok {
				minimal[field] = append(json.RawMessage(nil), value...)
			}
		}
		return writer.DeleteRecordWithSnapshot(ctx, scope, collectionID, recordID, expectedVersion, minimal)
	}
	return s.records.DeleteRecord(ctx, scope, collectionID, recordID, expectedVersion)
}

func collectPolicyRecordFields(expr policy.Expression, fields map[string]struct{}) {
	for _, operand := range []string{expr.Field, expr.CompareField} {
		if strings.HasPrefix(operand, "record.") {
			fields[strings.TrimPrefix(operand, "record.")] = struct{}{}
		}
	}
	for _, child := range expr.Children {
		collectPolicyRecordFields(child, fields)
	}
}

// Verify that the mutation predicate names the exact row version authorized
// above. The repository checks it again atomically when it performs the write.
func checkVersion(expected, current int64) error {
	if expected < 1 {
		return fmt.Errorf("%w: expected version must be positive", ErrInvalid)
	}
	if expected != current {
		return ErrStaleVersion
	}
	return nil
}

func pageLimit(limit int) (int, error) {
	if limit < 0 {
		return 0, fmt.Errorf("%w: negative page limit", ErrInvalid)
	}
	if limit == 0 {
		return 50, nil
	}
	return min(limit, MaxListLimit), nil
}

func (s *Service) ListRecords(ctx context.Context, scope identity.ProjectScope, collectionID string, filter *policy.Expression, afterCreatedAt time.Time, afterID string, limit int) ([]Record, time.Time, string, bool, error) {
	op, schema, err := s.recordOperation(ctx, scope, collectionID, "record.read", resourceSelector{list: true})
	if err != nil {
		return nil, time.Time{}, "", false, err
	}
	limit, err = pageLimit(limit)
	if err != nil {
		return nil, time.Time{}, "", false, err
	}
	fields := op.request.AllowedFields
	if filter != nil {
		if err := policy.Validate(*filter, fields); err != nil {
			return nil, time.Time{}, "", false, fmt.Errorf("%w: %v", ErrInvalid, err)
		}
		raw, err := json.Marshal(filter)
		if err != nil || len(raw) > policy.MaxPolicyBytes {
			return nil, time.Time{}, "", false, fmt.Errorf("%w: filter too large", ErrInvalid)
		}
	}
	result := make([]Record, 0, limit)
	for scanned := 0; scanned < maxScanCandidates; {
		batch, more, err := s.records.ListRecordCandidates(ctx, scope, collectionID, afterCreatedAt, afterID, min(MaxListLimit, maxScanCandidates-scanned))
		if err != nil {
			return nil, time.Time{}, "", false, err
		}
		for i, r := range batch {
			scanned++
			afterCreatedAt, afterID = r.CreatedAt, r.ID
			if err := validateStoredRecord(schema, r.Data); err != nil {
				return nil, time.Time{}, "", false, err
			}
			allowed, err := op.allowed(r.ID, r.Data)
			if err != nil {
				return nil, time.Time{}, "", false, err
			}
			if !allowed {
				continue
			}
			if filter != nil {
				values := make(map[string]policy.Value)
				if err := collectValues(*filter, fields, r.Data, values); err != nil {
					return nil, time.Time{}, "", false, err
				}
				matches, err := policy.Evaluate(*filter, fields, values)
				// A missing or null optional field cannot satisfy a typed comparison.
				if err != nil && !errors.Is(err, policy.ErrMissingValue) {
					return nil, time.Time{}, "", false, fmt.Errorf("%w: evaluate filter: %v", ErrUnavailable, err)
				}
				if err != nil || !matches {
					continue
				}
			}
			result = append(result, r)
			if len(result) == limit {
				return result, afterCreatedAt, afterID, more || i+1 < len(batch), nil
			}
		}
		if !more || len(batch) == 0 {
			return result, afterCreatedAt, afterID, false, nil
		}
	}
	return result, afterCreatedAt, afterID, true, nil
}

// Validate persisted values before any policy decision or serialization.
func validateStoredRecord(schema CollectionSchema, data map[string]json.RawMessage) error {
	normalized, err := NormalizeRecordData(schema, data)
	if err != nil {
		return fmt.Errorf("%w: invalid stored record: %v", ErrUnavailable, err)
	}
	if len(normalized) != len(data) {
		return fmt.Errorf("%w: missing stored default", ErrUnavailable)
	}
	return nil
}

func recordFields(schema CollectionSchema) map[string]policy.Kind {
	fields := make(map[string]policy.Kind, len(schema.Fields))
	for name, field := range schema.Fields {
		var kind policy.Kind
		switch field.Type {
		case FieldTypeTimestamp:
			kind = policy.KindTimestamp
		case FieldTypeString, FieldTypeUUID, FieldTypeReference:
			kind = policy.KindString
		case FieldTypeInteger:
			kind = policy.KindInteger
		case FieldTypeBoolean:
			kind = policy.KindBoolean
		default:
			continue // JSON and fixed-point decimals have no policy scalar kind.
		}
		fields["record."+name] = kind
	}
	return fields
}

// Read only operands used by this expression. Unrelated large strings and
// JSON documents are ordinary record data outside the bounded policy AST.
func collectValues(expr policy.Expression, fields map[string]policy.Kind, data map[string]json.RawMessage, values map[string]policy.Value) error {
	for _, field := range []string{expr.Field, expr.CompareField} {
		kind, ok := fields[field]
		if !ok {
			continue
		}
		if _, exists := values[field]; exists {
			continue
		}
		raw := data[strings.TrimPrefix(field, "record.")]
		if len(raw) == 0 || bytes.Equal(bytes.TrimSpace(raw), []byte("null")) {
			continue
		}
		switch kind {
		case policy.KindString, policy.KindTimestamp:
			var v string
			if err := json.Unmarshal(raw, &v); err != nil {
				return err
			}
			if kind == policy.KindTimestamp {
				instant, err := scalar.ParseTimestamp(v)
				if err != nil {
					return err
				}
				values[field] = policy.Timestamp(instant)
			} else {
				values[field] = policy.String(v)
			}
		case policy.KindInteger:
			var v int64
			if err := json.Unmarshal(raw, &v); err != nil {
				return err
			}
			values[field] = policy.Integer(v)
		case policy.KindBoolean:
			var v bool
			if err := json.Unmarshal(raw, &v); err != nil {
				return err
			}
			values[field] = policy.Boolean(v)
		}
	}
	for _, child := range expr.Children {
		if err := collectValues(child, fields, data, values); err != nil {
			return err
		}
	}
	return nil
}
