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

// StoredRuleColumns projects bounded effect, expression and version values
// for DecodeStoredRule. Bind MaxPolicyBytes to the expression-size parameter.
const StoredRuleColumns = `CASE WHEN effect IN ('allow','deny') THEN effect ELSE '' END,
	CASE WHEN length(CAST(expression_json AS BLOB)) BETWEEN 1 AND ? THEN expression_json END,
	CASE WHEN typeof(version)='integer' AND version>0 THEN version ELSE 0 END`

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
		SELECT coalesce(collection_id,''), coalesce(resource_id,''), `+StoredRuleColumns+`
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
