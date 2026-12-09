package admin

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"time"

	"github.com/k18labs/nucleus/internal/audit"
	"github.com/k18labs/nucleus/internal/auth"
	"github.com/k18labs/nucleus/internal/database"
	"github.com/k18labs/nucleus/internal/identity"
	"github.com/k18labs/nucleus/internal/policy"
)

// PolicyRule retains the wire expression so duplicate keys and other
// ambiguous input are rejected by the strict policy decoder.
type PolicyRule struct {
	Effect     policy.Effect   `json:"effect"`
	Expression json.RawMessage `json:"expression"`
}

// PolicySet is the editable rule set for one collection and record action.
type PolicySet struct {
	Action  string       `json:"action"`
	Version int64        `json:"version"`
	Rules   []PolicyRule `json:"rules"`
}

func checkPolicyTarget(scope identity.ProjectScope, collectionID, action string) error {
	if !scope.Valid() || !scope.HasPermission("policy.manage") {
		return ErrDenied
	}
	if collectionID == "" {
		return fmt.Errorf("%w: collection ID is required", database.ErrInvalid)
	}
	switch action {
	case "record.read", "record.write", "record.delete":
		return nil
	default:
		return fmt.Errorf("%w: unsupported record policy action", database.ErrInvalid)
	}
}

func policyCollection(ctx context.Context, tx *sql.Tx, scope identity.ProjectScope, collectionID string) (database.Collection, error) {
	if _, err := auth.RequireProjectPermissionTx(ctx, tx, scope, "policy.manage"); err != nil {
		return database.Collection{}, projectAdministrationError(err)
	}
	collection, err := database.GetCollectionTx(ctx, tx, scope, collectionID)
	if errors.Is(err, database.ErrNotFound) {
		return database.Collection{}, ErrNotFound
	}
	return collection, err
}

func validatePolicyRule(rule PolicyRule, fields map[string]policy.Kind) error {
	if rule.Effect != policy.EffectAllow && rule.Effect != policy.EffectDeny {
		return fmt.Errorf("unsupported policy effect")
	}
	_, err := policy.Decode(rule.Expression, fields)
	return err
}

func (s *Service) ListPolicies(ctx context.Context, scope identity.ProjectScope, collectionID, action string) (PolicySet, error) {
	if err := checkPolicyTarget(scope, collectionID, action); err != nil {
		return PolicySet{}, err
	}
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return PolicySet{}, err
	}
	defer tx.Rollback()
	collection, err := policyCollection(ctx, tx, scope, collectionID)
	if err != nil {
		return PolicySet{}, err
	}
	fields := database.PolicyFields(collection.Schema)
	set := PolicySet{Action: action, Rules: []PolicyRule{}}
	err = tx.QueryRowContext(ctx, `SELECT version FROM collection_policy_versions WHERE project_id=? AND collection_id=? AND action=?`, scope.ProjectID(), collectionID, action).Scan(&set.Version)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return PolicySet{}, err
	}
	rows, err := tx.QueryContext(ctx, `SELECT effect,
		CASE WHEN length(CAST(expression_json AS BLOB)) BETWEEN 1 AND ? THEN expression_json END,version
		FROM policies WHERE project_id=? AND resource_type='record' AND collection_id=? AND action=? ORDER BY rowid LIMIT ?`, policy.MaxPolicyBytes, scope.ProjectID(), collectionID, action, policy.MaxRules+1)
	if err != nil {
		return PolicySet{}, err
	}
	defer rows.Close()
	for rows.Next() {
		var rule PolicyRule
		var version int64
		var expression []byte
		if err := rows.Scan(&rule.Effect, &expression, &version); err != nil {
			return PolicySet{}, err
		}
		rule.Expression = expression
		if len(set.Rules) == policy.MaxRules || version != set.Version {
			return PolicySet{}, policy.ErrInvalidRules
		}
		if err := validatePolicyRule(rule, fields); err != nil {
			return PolicySet{}, fmt.Errorf("%w: %v", policy.ErrInvalidRules, err)
		}
		set.Rules = append(set.Rules, rule)
	}
	if err := rows.Err(); err != nil {
		return PolicySet{}, err
	}
	return set, nil
}

func (s *Service) ReplacePolicy(ctx context.Context, scope identity.ProjectScope, collectionID, action string, expectedVersion int64, rules []PolicyRule) (PolicySet, error) {
	if err := checkPolicyTarget(scope, collectionID, action); err != nil {
		return PolicySet{}, err
	}
	if expectedVersion < 0 || expectedVersion == math.MaxInt64 || len(rules) > policy.MaxRules {
		return PolicySet{}, fmt.Errorf("%w: invalid policy version or rule count", database.ErrInvalid)
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return PolicySet{}, err
	}
	defer tx.Rollback()
	// The first statement takes the SQLite writer lock before reading the schema
	// or version. Competing editors therefore observe the committed winner.
	_, err = tx.ExecContext(ctx, `INSERT INTO collection_policy_versions(project_id,collection_id,action,version)
		SELECT project_id,id,?,0 FROM collections WHERE project_id=? AND id=?
		ON CONFLICT(project_id,collection_id,action) DO NOTHING`, action, scope.ProjectID(), collectionID)
	if err != nil {
		return PolicySet{}, err
	}
	collection, err := policyCollection(ctx, tx, scope, collectionID)
	if err != nil {
		return PolicySet{}, err
	}
	fields := database.PolicyFields(collection.Schema)
	for _, rule := range rules {
		if err := validatePolicyRule(rule, fields); err != nil {
			return PolicySet{}, fmt.Errorf("%w: %v", database.ErrInvalid, err)
		}
	}
	var next int64
	err = tx.QueryRowContext(ctx, `UPDATE collection_policy_versions SET version=version+1
		WHERE project_id=? AND collection_id=? AND action=? AND version=? RETURNING version`, scope.ProjectID(), collectionID, action, expectedVersion).Scan(&next)
	if errors.Is(err, sql.ErrNoRows) {
		return PolicySet{}, fmt.Errorf("%w: stale policy version", database.ErrConflict)
	}
	if err != nil {
		return PolicySet{}, err
	}
	// The live evaluator also loads legacy wildcard and per-record policies.
	// Keep the resulting effective set within its per-operation rule budget.
	if len(rules) > 0 {
		var legacy int
		err = tx.QueryRowContext(ctx, `SELECT count(*) FROM (SELECT 1 FROM policies
			WHERE project_id=? AND resource_type='record' AND collection_id IS NULL AND action=? LIMIT ?)`, scope.ProjectID(), action, policy.MaxRules+1).Scan(&legacy)
		if err != nil {
			return PolicySet{}, err
		}
		if legacy+len(rules) > policy.MaxRules {
			return PolicySet{}, fmt.Errorf("%w: effective rule count exceeds limit", database.ErrInvalid)
		}
	}
	if _, err = tx.ExecContext(ctx, `DELETE FROM policies WHERE project_id=? AND collection_id=? AND resource_type='record' AND action=?`, scope.ProjectID(), collectionID, action); err != nil {
		return PolicySet{}, err
	}
	created := time.Now().UTC().Format(time.RFC3339Nano)
	for _, rule := range rules {
		if _, err = tx.ExecContext(ctx, `INSERT INTO policies(project_id,collection_id,id,resource_type,action,effect,expression_json,version,created_at)
			VALUES (?,?,lower(hex(randomblob(16))),'record',?,?,?,?,?)`, scope.ProjectID(), collectionID, action, rule.Effect, string(rule.Expression), next, created); err != nil {
			return PolicySet{}, err
		}
	}
	requestID, err := audit.RequestID(ctx)
	if err != nil {
		return PolicySet{}, err
	}
	_, err = s.audit.AppendProjectTx(ctx, tx, scope, audit.Metadata{Action: "policy.replace", TargetType: "collection", TargetID: collectionID, Outcome: "success", RequestID: requestID})
	if err != nil {
		return PolicySet{}, err
	}
	if err := tx.Commit(); err != nil {
		return PolicySet{}, err
	}
	if rules == nil {
		rules = []PolicyRule{}
	}
	return PolicySet{Action: action, Version: next, Rules: rules}, nil
}

func (s *Service) PreviewPolicy(ctx context.Context, scope identity.ProjectScope, collectionID, action string, expression json.RawMessage, sampleData map[string]json.RawMessage) (bool, error) {
	if err := checkPolicyTarget(scope, collectionID, action); err != nil {
		return false, err
	}
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	collection, err := policyCollection(ctx, tx, scope, collectionID)
	if err != nil {
		return false, err
	}
	condition, err := policy.Decode(expression, database.PolicyFields(collection.Schema))
	if err != nil {
		return false, fmt.Errorf("%w: %v", database.ErrInvalid, err)
	}
	return database.PreviewRecordCondition(scope, collection.Schema, condition, sampleData)
}
