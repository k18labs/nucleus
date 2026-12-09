package admin

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"math"
	"time"

	"github.com/k18labs/nucleus/internal/audit"
	"github.com/k18labs/nucleus/internal/auth"
	"github.com/k18labs/nucleus/internal/identity"
	"github.com/k18labs/nucleus/internal/persistence/dbx"
	"github.com/k18labs/nucleus/internal/policy"
	"github.com/k18labs/nucleus/internal/storage"
)

type BucketPolicyRule struct {
	Action     string          `json:"action"`
	Effect     policy.Effect   `json:"effect"`
	Expression json.RawMessage `json:"expression"`
}

type BucketPolicySet struct {
	Version int64              `json:"version"`
	Rules   []BucketPolicyRule `json:"rules"`
}

func validBucketRule(r BucketPolicyRule) bool {
	switch r.Action {
	case "object.read", "object.create", "object.delete":
	default:
		return false
	}
	return validatePolicyRule(PolicyRule{Effect: r.Effect, Expression: r.Expression}, policy.WithProjectFields(nil)) == nil
}

func bucketPolicyVersion(ctx context.Context, tx *dbx.Tx, scope identity.ProjectScope, id string) (int64, error) {
	if _, err := auth.RequireProjectPermissionTx(ctx, tx, scope, "policy.manage"); err != nil {
		return 0, projectAdministrationError(err)
	}
	var v int64
	err := tx.QueryRowContext(ctx, "SELECT policy_version FROM buckets WHERE project_id=? AND id=?", scope.ProjectID(), id).Scan(&v)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, ErrNotFound
	}
	return v, err
}

func (s *Service) ListBucketPolicies(ctx context.Context, scope identity.ProjectScope, id string) (BucketPolicySet, error) {
	if !scope.HasPermission("policy.manage") {
		return BucketPolicySet{}, ErrDenied
	}
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return BucketPolicySet{}, err
	}
	defer tx.Rollback()
	version, err := bucketPolicyVersion(ctx, tx, scope, id)
	if err != nil {
		return BucketPolicySet{}, err
	}
	rows, err := tx.QueryContext(ctx, `SELECT action,`+policy.StoredRuleColumns+` FROM policies WHERE project_id=? AND resource_type='object' AND resource_id=? AND collection_id IS NULL AND action IN ('object.create','object.read','object.delete') ORDER BY rowid LIMIT ?`, policy.MaxPolicyBytes, scope.ProjectID(), id, policy.MaxRules+1)
	if err != nil {
		return BucketPolicySet{}, err
	}
	defer rows.Close()
	set := BucketPolicySet{Version: version, Rules: []BucketPolicyRule{}}
	for rows.Next() {
		var r BucketPolicyRule
		var raw []byte
		var v int64
		if err = rows.Scan(&r.Action, &r.Effect, &raw, &v); err != nil {
			return BucketPolicySet{}, err
		}
		r.Expression = raw
		if len(set.Rules) >= policy.MaxRules || v != version || !validBucketRule(r) {
			return BucketPolicySet{}, policy.ErrInvalidRules
		}
		set.Rules = append(set.Rules, r)
	}
	if err = rows.Err(); err != nil {
		return BucketPolicySet{}, err
	}
	return set, nil
}

func (s *Service) ReplaceBucketPolicies(ctx context.Context, actor auth.AuthenticatedPrincipal, scope identity.ProjectScope, id string, expected int64, rules []BucketPolicyRule) (BucketPolicySet, error) {
	if s.auth == nil || !scope.HasPermission("policy.manage") || actor.Principal() != scope.Principal() || actor.ProjectID() != "" && actor.ProjectID() != scope.ProjectID() {
		return BucketPolicySet{}, ErrDenied
	}
	if expected < 1 || expected == math.MaxInt64 || len(rules) > policy.MaxRules {
		return BucketPolicySet{}, storage.ErrInvalid
	}
	for _, r := range rules {
		if !validBucketRule(r) {
			return BucketPolicySet{}, storage.ErrInvalid
		}
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return BucketPolicySet{}, err
	}
	defer tx.Rollback()
	// Take the writer lock before checking session proof, role, and version.
	if _, err = tx.ExecContext(ctx, "UPDATE buckets SET policy_version=policy_version WHERE 0"); err != nil {
		return BucketPolicySet{}, err
	}
	if err = s.auth.RequireRecentPasswordTx(ctx, tx, actor); err != nil {
		return BucketPolicySet{}, err
	}
	version, err := bucketPolicyVersion(ctx, tx, scope, id)
	if err != nil {
		return BucketPolicySet{}, err
	}
	if expected != version {
		return BucketPolicySet{}, storage.ErrConflict
	}
	if _, err = tx.ExecContext(ctx, "UPDATE buckets SET policy_version=policy_version+1 WHERE project_id=? AND id=?", scope.ProjectID(), id); err != nil {
		return BucketPolicySet{}, err
	}
	if _, err = tx.ExecContext(ctx, `DELETE FROM policies WHERE project_id=? AND resource_type='object' AND resource_id=? AND collection_id IS NULL AND action IN ('object.create','object.delete','object.read')`, scope.ProjectID(), id); err != nil {
		return BucketPolicySet{}, err
	}
	now := time.Now().UTC().Format(time.RFC3339Nano)
	for _, r := range rules {
		if _, err = tx.ExecContext(ctx, `INSERT INTO policies(project_id,id,resource_type,resource_id,action,effect,expression_json,version,created_at) VALUES (?,lower(hex(randomblob(16))),'object',?,?,?,?,?,?)`, scope.ProjectID(), id, r.Action, r.Effect, string(r.Expression), version+1, now); err != nil {
			return BucketPolicySet{}, err
		}
	}
	requestID, err := audit.RequestID(ctx)
	if err != nil {
		return BucketPolicySet{}, err
	}
	if _, err = s.audit.AppendProjectTx(ctx, tx, scope, audit.Metadata{Action: "policy.replace", TargetType: "bucket", TargetID: id, Outcome: "success", RequestID: requestID}); err != nil {
		return BucketPolicySet{}, err
	}
	if err = tx.Commit(); err != nil {
		return BucketPolicySet{}, err
	}
	if rules == nil {
		rules = []BucketPolicyRule{}
	}
	return BucketPolicySet{Version: version + 1, Rules: rules}, nil
}
