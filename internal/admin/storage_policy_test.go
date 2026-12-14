package admin_test

import (
	"encoding/json"
	"errors"
	"github.com/k18labs/nucleus/internal/testauth"
	"testing"

	"github.com/k18labs/nucleus/internal/admin"
	"github.com/k18labs/nucleus/internal/auth"
	"github.com/k18labs/nucleus/internal/persistence/dbx"
	"github.com/k18labs/nucleus/internal/policy"
)

func TestBucketPolicySessionAndVersion(t *testing.T) {
	db, service, login, owner, a := prepareProjectIdentity(t)
	ctx := t.Context()
	execSQL(t, db, "INSERT INTO buckets VALUES (?,'bucket','files',42,1,'now')", owner.ProjectID())
	rules := []admin.BucketPolicyRule{{Action: "object.read", Effect: policy.EffectAllow, Expression: json.RawMessage(`{"op":"true"}`)}}
	credentials, err := testauth.AuthenticateOperator(ctx, login, "project-creator@example.test", "a long test passphrase")
	if err != nil {
		t.Fatal(err)
	}
	second, err := login.ValidateAccess(ctx, credentials.AccessToken)
	if err != nil {
		t.Fatal(err)
	}
	for _, proof := range []any{nil, "2000-01-01T00:00:00.000000000Z"} {
		execSQL(t, db, "UPDATE sessions SET password_verified_at=? WHERE id=?", proof, second.SessionID())
		if _, err := service.ReplaceBucketPolicies(ctx, second, owner, "bucket", 1, rules); !errors.Is(err, auth.ErrRecentPasswordRequired) {
			t.Fatal(err)
		}
	}
	if _, err := admin.NewService(dbx.New(db, dbx.SQLite), nil).ReplaceBucketPolicies(ctx, a, owner, "bucket", 1, rules); !errors.Is(err, admin.ErrDenied) {
		t.Fatal(err)
	}
	set, err := service.ReplaceBucketPolicies(ctx, a, owner, "bucket", 1, rules)
	if err != nil || set.Version != 2 {
		t.Fatal(set, err)
	}
	if _, err = service.ReplaceBucketPolicies(ctx, a, owner, "bucket", 1, nil); err == nil {
		t.Fatal("stale replacement")
	}
	execSQL(t, db, "CREATE TRIGGER reject BEFORE INSERT ON audit_events WHEN NEW.action='policy.replace' BEGIN SELECT RAISE(ABORT,'audit fault'); END")
	if _, err = service.ReplaceBucketPolicies(ctx, a, owner, "bucket", 2, nil); err == nil {
		t.Fatal("unaudited replacement")
	}
	set, err = service.ListBucketPolicies(ctx, owner, "bucket")
	if err != nil || set.Version != 2 || len(set.Rules) != 1 || set.Rules[0].Action != "object.read" {
		t.Fatal(set, err)
	}
}
