package policy

import (
	"context"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"github.com/k18labs/nucleus/internal/identity"
	"github.com/k18labs/nucleus/internal/persistence/dbx"
)

// ErrInvalidRules means stored rules cannot form a valid authorization decision.
var ErrInvalidRules = errors.New("invalid stored policy rules")

// StoredRuleColumns projects bounded effect, expression and version values
// for DecodeStoredRule. Bind MaxPolicyBytes to the expression-size parameter.
const StoredRuleColumns = `CASE WHEN effect IN ('allow','deny') THEN effect ELSE '' END,
	CASE WHEN length(CAST(expression_json AS BLOB)) BETWEEN 1 AND ? THEN expression_json END,
	CASE WHEN typeof(version)='integer' AND version>0 THEN version ELSE 0 END`

// PostgresStoredRuleColumns projects the same values as StoredRuleColumns
// using PostgreSQL's JSON and bigint types.
const PostgresStoredRuleColumns = `CASE WHEN effect IN ('allow','deny') THEN effect ELSE '' END,
	CASE WHEN octet_length(expression_json::text) BETWEEN 1 AND ? THEN expression_json::text END,
	CASE WHEN version>0 THEN version ELSE 0 END`

// DecodeStoredRule checks a persisted row before any resource selection or
// schema binding. Callers can report ErrInvalidRules without exposing its
// underlying diagnostic to a caller who cannot see the offending rule.
func DecodeStoredRule(effect Effect, expression []byte, version int64) (Expression, error) {
	if version < 1 || (effect != EffectAllow && effect != EffectDeny) {
		return Expression{}, fmt.Errorf("%w: invalid metadata", ErrInvalidRules)
	}
	condition, err := DecodeUnbound(expression)
	if err != nil {
		return Expression{}, fmt.Errorf("%w: %w", ErrInvalidRules, err)
	}
	return condition, nil
}

// Repository loads the current rules once per scoped operation. Invalid rule
// data returns ErrInvalidRules. Storage failures preserve their cause. For record
// actions the optional container ID selects collection rules alongside legacy
// project rules. Object actions require the concrete bucket ID.
type Repository interface {
	ListRules(ctx context.Context, scope identity.ProjectScope, resourceType, action, containerID string) ([]Rule, error)
}

type repository struct{ db *dbx.DB }

// NewRepository loads policies using the database's dialect.
func NewRepository(db *dbx.DB) Repository { return &repository{db: db} }

// NewSQLiteRepository preserves the existing constructor for SQLite callers.
func NewSQLiteRepository(db *dbx.DB) Repository { return NewRepository(db) }

func (r *repository) ListRules(ctx context.Context, scope identity.ProjectScope, resourceType, action, containerID string) ([]Rule, error) {
	if !scope.Valid() || resourceType == "" || action == "" {
		return nil, errors.New("policy lookup requires a project scope, resource type and action")
	}
	var query string
	var args []any
	postgres := r.db.Dialect() == dbx.Postgres
	columns := StoredRuleColumns
	if postgres {
		columns = PostgresStoredRuleColumns
	}
	switch {
	case resourceType == "object":
		// Bound the lookup to the target so unrelated buckets never consume its budget.
		if containerID == "" {
			return nil, errors.New("object rules require a bucket ID")
		}
		query = `SELECT '', resource_id, ` + columns + ` FROM policies WHERE project_id=? AND resource_type='object' AND action=? AND resource_id=? AND collection_id IS NULL LIMIT ?`
		args = []any{MaxPolicyBytes, scope.ProjectID(), action, containerID, MaxRules + 1}
	case postgres:
		// A noncanonical collection identifier can only load legacy project rules.
		collectionID := containerID
		if id, err := uuid.Parse(collectionID); err != nil || id.String() != collectionID {
			collectionID = ""
		}
		query = `SELECT coalesce(collection_id::text,''), coalesce(resource_id,''), ` + columns + `
			FROM policies WHERE project_id=? AND resource_type=? AND action=?
			AND (collection_id IS NULL OR collection_id = NULLIF(?, '')::uuid) LIMIT ?`
		args = []any{MaxPolicyBytes, scope.ProjectID(), resourceType, action, collectionID, MaxRules + 1}
	default:
		// Two keyed index seeks cover the legacy NULL scope and the requested collection.
		query = `WITH scopes(id) AS (VALUES(NULL),(?))
		SELECT coalesce(collection_id,''), coalesce(resource_id,''), ` + columns + `
		FROM scopes CROSS JOIN policies WHERE collection_id IS scopes.id
		AND project_id=? AND resource_type=? AND action=? LIMIT ?`
		args = []any{containerID, MaxPolicyBytes, scope.ProjectID(), resourceType, action, MaxRules + 1}
	}
	rows, err := r.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("load policy rules: %w", err)
	}
	defer rows.Close()
	var rules []Rule
	for rows.Next() {
		if len(rules) == MaxRules {
			return nil, fmt.Errorf("%w: project action exceeds policy rule limit", ErrInvalidRules)
		}
		rule := Rule{ProjectID: scope.ProjectID(), ResourceType: resourceType, Action: action}
		var expression []byte
		var version int64
		if err := rows.Scan(&rule.CollectionID, &rule.ResourceID, &rule.Effect, &expression, &version); err != nil {
			return nil, fmt.Errorf("read policy rule: %w", err)
		}
		rule.Condition, err = DecodeStoredRule(rule.Effect, expression, version)
		if err != nil {
			return nil, err
		}
		rules = append(rules, rule)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("read policy rules: %w", err)
	}
	return rules, nil
}
