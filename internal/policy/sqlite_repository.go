package policy

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"github.com/k18labs/nucleus/internal/identity"
)

// ErrInvalidRules means stored rules cannot form a valid authorization decision.
var ErrInvalidRules = errors.New("invalid stored policy rules")

// Repository loads the current rules once per scoped operation. Invalid rule
// data returns ErrInvalidRules. Storage failures preserve their cause. An empty
// collection ID requests the legacy project rules only.
type Repository interface {
	ListRules(ctx context.Context, scope identity.ProjectScope, resourceType, action, collectionID string) ([]Rule, error)
}

type sqliteRepository struct{ db *sql.DB }

func NewSQLiteRepository(db *sql.DB) Repository { return &sqliteRepository{db: db} }

func (r *sqliteRepository) ListRules(ctx context.Context, scope identity.ProjectScope, resourceType, action, collectionID string) ([]Rule, error) {
	if !scope.Valid() || resourceType == "" || action == "" {
		return nil, errors.New("policy lookup requires a project scope, resource type and action")
	}
	// Keep an invalid row in the result so the entire rule set fails closed,
	// while bounding the bytes SQLite returns to the application. Two keyed
	// index seeks cover the legacy NULL scope and the requested collection.
	rows, err := r.db.QueryContext(ctx, `WITH scopes(id) AS (VALUES(NULL),(?))
		SELECT coalesce(collection_id,''), coalesce(resource_id,''), effect,
		CASE WHEN length(CAST(expression_json AS BLOB)) BETWEEN 1 AND ? THEN expression_json END,
		typeof(version) = 'integer' AND version > 0
		FROM scopes CROSS JOIN policies WHERE collection_id IS scopes.id
		AND project_id=? AND resource_type=? AND action=? LIMIT ?`,
		collectionID, MaxPolicyBytes, scope.ProjectID(), resourceType, action, MaxRules+1)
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
		var validVersion bool
		if err := rows.Scan(&rule.CollectionID, &rule.ResourceID, &rule.Effect, &expression, &validVersion); err != nil {
			return nil, fmt.Errorf("read policy rule: %w", err)
		}
		if expression == nil {
			return nil, fmt.Errorf("%w: invalid expression size", ErrInvalidRules)
		}
		if !validVersion || (rule.Effect != EffectAllow && rule.Effect != EffectDeny) {
			return nil, fmt.Errorf("%w: invalid metadata", ErrInvalidRules)
		}
		rule.Condition, err = decode(expression, fieldSet{unbound: true})
		if err != nil {
			return nil, fmt.Errorf("%w: %w", ErrInvalidRules, err)
		}
		rules = append(rules, rule)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("read policy rules: %w", err)
	}
	return rules, nil
}
