package database

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/k18labs/nucleus/internal/identity"
)

const (
	MaxRecordBytes = 256 * 1024
	MaxListLimit   = 200
)

var (
	ErrInvalid      = errors.New("invalid database input")
	ErrNotFound     = errors.New("database resource not found")
	ErrConflict     = errors.New("database resource conflict")
	ErrStaleVersion = fmt.Errorf("%w: stale record version", ErrConflict)
)

type Collection struct {
	ID            string           `json:"id"`
	ProjectID     string           `json:"project_id"`
	Name          string           `json:"name"`
	Schema        CollectionSchema `json:"schema"`
	SchemaVersion int64            `json:"schema_version"`
	CreatedAt     time.Time        `json:"created_at"`
}

type Record struct {
	ID           string                     `json:"id"`
	ProjectID    string                     `json:"project_id"`
	CollectionID string                     `json:"collection_id"`
	Data         map[string]json.RawMessage `json:"data"`
	Version      int64                      `json:"version"`
	CreatedAt    time.Time                  `json:"created_at"`
	UpdatedAt    time.Time                  `json:"updated_at"`
}

// Repository stores tenant data under a scope already resolved by the caller.
type Repository interface {
	CreateCollection(ctx context.Context, scope identity.ProjectScope, name string, schema CollectionSchema) (Collection, error)
	ListCollections(ctx context.Context, scope identity.ProjectScope, limit int) ([]Collection, error)
	// ListCollectionsByID includes or excludes the supplied IDs before applying the limit.
	ListCollectionsByID(ctx context.Context, scope identity.ProjectScope, ids []string, exclude bool, limit int) ([]Collection, error)
	ListCollectionsPage(ctx context.Context, scope identity.ProjectScope, ids []string, exclude bool, afterCreatedAt time.Time, afterID string, limit int) ([]Collection, bool, error)
	GetCollection(ctx context.Context, scope identity.ProjectScope, collectionID string) (Collection, error)
	CreateRecord(ctx context.Context, scope identity.ProjectScope, collectionID string, data map[string]json.RawMessage) (Record, error)
	GetRecord(ctx context.Context, scope identity.ProjectScope, collectionID, recordID string) (Record, error)
	ListRecordCandidates(ctx context.Context, scope identity.ProjectScope, collectionID string, afterCreatedAt time.Time, afterID string, limit int) ([]Record, bool, error)
	UpdateRecord(ctx context.Context, scope identity.ProjectScope, collectionID, recordID string, expectedVersion int64, data map[string]json.RawMessage) (Record, error)
	DeleteRecord(ctx context.Context, scope identity.ProjectScope, collectionID, recordID string, expectedVersion int64) error
}

// NormalizeRecordData validates a complete record against a validated schema,
// fills absent defaults, and returns an independent copy. Explicit null
// values are accepted only for nullable fields.
func NormalizeRecordData(schema CollectionSchema, data map[string]json.RawMessage) (map[string]json.RawMessage, error) {
	normalized, _, err := prepareRecordData(schema, data)
	return normalized, err
}

func prepareRecordData(schema CollectionSchema, data map[string]json.RawMessage) (map[string]json.RawMessage, []byte, error) {
	if len(data) > maxSchemaFields {
		return nil, nil, fmt.Errorf("%w: too many record fields", ErrInvalid)
	}
	size := 0
	for name, raw := range data {
		if _, ok := schema.Fields[name]; !ok {
			return nil, nil, fmt.Errorf("%w: unknown record field %q", ErrInvalid, boundedName(name))
		}
		if len(raw) > MaxRecordBytes-size {
			return nil, nil, fmt.Errorf("%w: record exceeds %d bytes", ErrInvalid, MaxRecordBytes)
		}
		size += len(raw)
	}

	normalized := make(map[string]json.RawMessage, len(data))
	for name, field := range schema.Fields {
		raw, present := data[name]
		if !present {
			raw = field.Default
		}
		if raw == nil && !present {
			if field.Required {
				return nil, nil, fmt.Errorf("%w: required field %q is missing", ErrInvalid, name)
			}
			continue
		}
		value, err := validateFieldValue(field, raw)
		if err != nil {
			return nil, nil, fmt.Errorf("%w: field %q: %v", ErrInvalid, name, err)
		}
		normalized[name] = bytes.Clone(value.raw)
	}

	encoded, err := json.Marshal(normalized)
	if err != nil {
		return nil, nil, fmt.Errorf("encode normalized record: %w", err)
	}
	if len(encoded) > MaxRecordBytes {
		return nil, nil, fmt.Errorf("%w: record exceeds %d bytes", ErrInvalid, MaxRecordBytes)
	}
	if err := checkJSONDepth(encoded); err != nil {
		return nil, nil, fmt.Errorf("%w: %v", ErrInvalid, err)
	}
	return normalized, encoded, nil
}
