package policy

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"github.com/k18labs/nucleus/internal/identity"
)

// Repository loads the current rules once per scoped operation.
type Repository interface {
	ListRules(context.Context, identity.ProjectScope, string, string) ([]Rule, error)
}

type sqliteRepository struct{ db *sql.DB }

func NewSQLiteRepository(db *sql.DB) Repository { return &sqliteRepository{db: db} }

func (r *sqliteRepository) ListRules(ctx context.Context, scope identity.ProjectScope, resourceType, action string) ([]Rule, error) {
	if !scope.Valid() || resourceType == "" || action == "" {
		return nil, errors.New("policy lookup requires a project scope, resource type and action")
	}
	// Keep an invalid row in the result so the entire rule set fails closed,
	// while bounding the bytes SQLite returns to the application.
	rows, err := r.db.QueryContext(ctx, `SELECT coalesce(resource_id,''), effect,
		CASE WHEN length(CAST(expression_json AS BLOB)) BETWEEN 1 AND ? THEN expression_json END, version
		FROM policies WHERE project_id=? AND resource_type=? AND action=? LIMIT ?`,
		MaxPolicyBytes, scope.ProjectID(), resourceType, action, MaxRules+1)
	if err != nil {
		return nil, fmt.Errorf("load policy rules: %w", err)
	}
	defer rows.Close()
	var rules []Rule
	for rows.Next() {
		if len(rules) == MaxRules {
			return nil, errors.New("project action exceeds policy rule limit")
		}
		rule := Rule{ProjectID: scope.ProjectID(), ResourceType: resourceType, Action: action}
		var expression []byte
		var version int64
		if err := rows.Scan(&rule.ResourceID, &rule.Effect, &expression, &version); err != nil {
			return nil, fmt.Errorf("read policy rule: %w", err)
		}
		if expression == nil {
			return nil, errors.New("invalid persisted policy expression size")
		}
		if version < 1 || (rule.Effect != EffectAllow && rule.Effect != EffectDeny) {
			return nil, errors.New("invalid persisted policy metadata")
		}
		rule.Condition, err = decode(expression, fieldSet{unbound: true})
		if err != nil {
			return nil, fmt.Errorf("invalid persisted policy: %w", err)
		}
		rules = append(rules, rule)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("read policy rules: %w", err)
	}
	return rules, nil
}
