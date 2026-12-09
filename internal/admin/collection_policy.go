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
	"github.com/k18labs/nucleus/internal/persistence/dbx"
	"github.com/k18labs/nucleus/internal/policy"
)

// Legacy target IDs in administration responses accommodate generated UUIDs
// and older opaque identifiers while bounding the metadata of each rule.
const maxInheritedTargetBytes = 256

// PolicyRule retains the wire expression so duplicate keys and other
// ambiguous input are rejected by the strict policy decoder.
type PolicyRule struct {
	Effect     policy.Effect   `json:"effect"`
	Expression json.RawMessage `json:"expression"`
}

// InheritedPolicyRule describes a legacy rule that still applies to this
// collection. Scope is "project" for wildcards or "record" for a concrete ID.
type InheritedPolicyRule struct {
	PolicyRule
	Scope      string `json:"scope"`
	ResourceID string `json:"resource_id,omitempty"`
	Version    int64  `json:"version"`
}

// Rules and Version describe the editable collection policy. ListPolicies
// also returns read-only InheritedRules, including an empty array when none
// apply. ReplacePolicy returns only the edit acknowledgement.
type PolicySet struct {
	Action         string                `json:"action"`
	Version        int64                 `json:"version"`
	Rules          []PolicyRule          `json:"rules"`
	InheritedRules []InheritedPolicyRule `json:"inherited_rules,omitzero"`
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

func policyCollection(ctx context.Context, tx *dbx.Tx, scope identity.ProjectScope, collectionID string) (database.Collection, error) {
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
	tx, err := s.db.BeginReadTx(ctx)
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
	query := `SELECT effect,
		CASE WHEN length(CAST(expression_json AS BLOB)) BETWEEN 1 AND ? THEN expression_json END,version
		FROM policies WHERE project_id=? AND resource_type='record' AND collection_id=? AND action=? ORDER BY rowid LIMIT ?`
	if tx.Dialect() == dbx.Postgres {
		query = `SELECT ` + policy.PostgresStoredRuleColumns + `
			FROM policies WHERE project_id=? AND resource_type='record' AND collection_id=? AND action=? ORDER BY insertion_order LIMIT ?`
	}
	rows, err := tx.QueryContext(ctx, query, policy.MaxPolicyBytes, scope.ProjectID(), collectionID, action, policy.MaxRules+1)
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
	set.InheritedRules, err = inheritedPolicies(ctx, tx, scope.ProjectID(), collectionID, action, fields, len(set.Rules))
	if err != nil {
		return PolicySet{}, err
	}
	return set, nil
}

func countLegacyRules(ctx context.Context, tx *dbx.Tx, projectID, action string) (int, error) {
	var count int
	err := tx.QueryRowContext(ctx, `SELECT count(*) FROM (SELECT 1 FROM policies
		WHERE project_id=? AND resource_type='record' AND collection_id IS NULL AND action=? LIMIT ?) AS legacy`, projectID, action, policy.MaxRules+1).Scan(&count)
	return count, err
}

func inheritedPolicies(ctx context.Context, tx *dbx.Tx, projectID, collectionID, action string, fields map[string]policy.Kind, editableCount int) ([]InheritedPolicyRule, error) {
	// Visibility is a projected flag, not a SQL filter: CRUD decodes every
	// legacy row for this project/action before deciding which targets match.
	remaining := policy.MaxRules - editableCount
	query := `SELECT
		CASE WHEN length(CAST(coalesce(p.resource_id,'') AS BLOB))<=? THEN coalesce(p.resource_id,'') END,
		coalesce(p.resource_id,'')='' OR EXISTS (SELECT 1 FROM records r
			WHERE r.project_id=p.project_id AND r.collection_id=? AND r.id=p.resource_id),
		` + policy.StoredRuleColumns + `
		FROM policies p WHERE p.project_id=? AND p.resource_type='record' AND p.collection_id IS NULL AND p.action=?
		ORDER BY p.rowid LIMIT ?`
	if tx.Dialect() == dbx.Postgres {
		query = `SELECT
			CASE WHEN octet_length(coalesce(p.resource_id,''))<=? THEN coalesce(p.resource_id,'') END,
			coalesce(p.resource_id,'')='' OR EXISTS (SELECT 1 FROM records r
				WHERE r.project_id=p.project_id AND r.collection_id=? AND r.id::text=p.resource_id),
			` + policy.PostgresStoredRuleColumns + `
			FROM policies p WHERE p.project_id=? AND p.resource_type='record' AND p.collection_id IS NULL AND p.action=?
			ORDER BY p.insertion_order LIMIT ?`
	}
	rows, err := tx.QueryContext(ctx, query, maxInheritedTargetBytes, collectionID, policy.MaxPolicyBytes, projectID, action, remaining+1)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	inherited := make([]InheritedPolicyRule, 0)
	for rows.Next() {
		if remaining == 0 {
			return nil, policy.ErrInvalidRules
		}
		remaining--
		var visible bool
		var target sql.NullString
		var expression []byte
		var rule InheritedPolicyRule
		if err := rows.Scan(&target, &visible, &rule.Effect, &expression, &rule.Version); err != nil {
			return nil, err
		}
		condition, err := policy.DecodeStoredRule(rule.Effect, expression, rule.Version)
		if err != nil {
			return nil, policy.ErrInvalidRules
		}
		if !visible {
			continue
		}
		if !target.Valid {
			return nil, policy.ErrInvalidRules
		}
		rule.ResourceID = target.String
		rule.Scope = "project"
		if target.String != "" {
			rule.Scope = "record"
		}
		rule.Expression = expression
		if err := policy.Validate(condition, fields); err != nil {
			return nil, fmt.Errorf("%w: %v", policy.ErrInvalidRules, err)
		}
		inherited = append(inherited, rule)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return inherited, nil
}

// ReplaceSessionPolicy revalidates the current session after taking the writer lock.
func (s *Service) ReplaceSessionPolicy(ctx context.Context, actor auth.AuthenticatedPrincipal, scope identity.ProjectScope, collectionID, action string, expectedVersion int64, rules []PolicyRule) (PolicySet, error) {
	if actor.Principal() != scope.Principal() || actor.ProjectID() != "" && actor.ProjectID() != scope.ProjectID() {
		return PolicySet{}, ErrDenied
	}
	return s.replacePolicy(ctx, scope, collectionID, action, expectedVersion, rules, &actor)
}

func (s *Service) ReplacePolicy(ctx context.Context, scope identity.ProjectScope, collectionID, action string, expectedVersion int64, rules []PolicyRule) (PolicySet, error) {
	return s.replacePolicy(ctx, scope, collectionID, action, expectedVersion, rules, nil)
}
func (s *Service) replacePolicy(ctx context.Context, scope identity.ProjectScope, collectionID, action string, expectedVersion int64, rules []PolicyRule, actor *auth.AuthenticatedPrincipal) (PolicySet, error) {
	if err := checkPolicyTarget(scope, collectionID, action); err != nil {
		return PolicySet{}, err
	}
	if expectedVersion < 0 || expectedVersion == math.MaxInt64 || len(rules) > policy.MaxRules {
		return PolicySet{}, fmt.Errorf("%w: invalid policy version or rule count", database.ErrInvalid)
	}
	tx, err := s.db.BeginWriteTx(ctx)
	if err != nil {
		return PolicySet{}, err
	}
	defer tx.Rollback()
	// Reserve the writer before rechecking live authorization and the version.
	if tx.Dialect() == dbx.Postgres {
		if err := auth.LockProjectWritesTx(ctx, tx, scope.ProjectID()); err != nil {
			return PolicySet{}, err
		}
	}
	if validAdminID(tx.Dialect(), scope.ProjectID()) && validAdminID(tx.Dialect(), collectionID) {
		_, err = tx.ExecContext(ctx, `INSERT INTO collection_policy_versions(project_id,collection_id,action,version)
			SELECT project_id,id,?,0 FROM collections WHERE project_id=? AND id=?
			ON CONFLICT(project_id,collection_id,action) DO NOTHING`, action, scope.ProjectID(), collectionID)
		if err != nil {
			return PolicySet{}, err
		}
	}
	if actor != nil {
		if err := s.auth.RequireRecentPasswordTx(ctx, tx, *actor); err != nil {
			return PolicySet{}, err
		}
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
		legacy, err := countLegacyRules(ctx, tx, scope.ProjectID(), action)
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
	insertRule := `INSERT INTO policies(project_id,collection_id,id,resource_type,action,effect,expression_json,version,created_at)
		VALUES (?,?,lower(hex(randomblob(16))),'record',?,?,?,?,?)`
	if tx.Dialect() == dbx.Postgres {
		insertRule = `INSERT INTO policies(project_id,collection_id,id,resource_type,action,effect,expression_json,version,created_at)
			VALUES (?,?,gen_random_uuid()::text,'record',?,?,?,?,?)`
	}
	for _, rule := range rules {
		if _, err = tx.ExecContext(ctx, insertRule, scope.ProjectID(), collectionID, action, rule.Effect, string(rule.Expression), next, created); err != nil {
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
	tx, err := s.db.BeginReadTx(ctx)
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
