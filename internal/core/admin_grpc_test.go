package core

import (
	"context"
	"encoding/base64"
	"fmt"
	"net/url"
	"testing"
	"time"

	v1 "github.com/k18labs/nucleus/api/proto/nucleus/v1"
	"github.com/pquerna/otp"
	"github.com/pquerna/otp/totp"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/emptypb"
)

func grpcBearer(ctx context.Context, token string) context.Context {
	return metadata.AppendToOutgoingContext(ctx, "authorization", "Bearer "+token)
}
func grpcBasic(ctx context.Context, email string) context.Context {
	return metadata.AppendToOutgoingContext(ctx, "authorization", "Basic "+base64.StdEncoding.EncodeToString([]byte(email+":a long test password")))
}
func grpcProof(ctx context.Context) context.Context {
	return metadata.AppendToOutgoingContext(ctx, "nucleus-password-bin", "a long test password")
}

type enrolledGRPCOperator struct {
	*v1.Credentials
	OperatorSecret string
}

func enrollGRPCOperator(t *testing.T, ctx context.Context, client v1.AuthServiceClient, challenge *v1.Credentials) (*enrolledGRPCOperator, error) {
	t.Helper()
	provision, err := client.BeginOperatorEnrollment(ctx, &v1.OperatorChallenge{ChallengeToken: challenge.LoginChallenge})
	if err != nil {
		return nil, err
	}
	parsed, err := url.Parse(provision.ProvisioningUri)
	if err != nil {
		return nil, err
	}
	secret := parsed.Query().Get("secret")
	code := generateOperatorCode(t, secret, time.Now().UTC(), 1)
	credentials, err := client.CompleteOperatorEnrollment(ctx, &v1.OperatorEnrollmentConfirmation{ChallengeToken: challenge.LoginChallenge, Code: code})
	if err != nil {
		return nil, err
	}
	return &enrolledGRPCOperator{Credentials: credentials, OperatorSecret: secret}, nil
}

func generateOperatorCode(t *testing.T, secret string, now time.Time, skew uint) string {
	t.Helper()
	code, err := totp.GenerateCodeCustom(secret, now, totp.ValidateOpts{Period: 30, Skew: skew, Digits: otp.DigitsSix, Algorithm: otp.AlgorithmSHA1})
	if err != nil {
		t.Fatal(err)
	}
	return code
}

func TestAdminGRPCAndRESTSessionProofParity(t *testing.T) {
	f := adminFixture(t)
	conn := grpcClient(t, f)
	login, adm, data := v1.NewAuthServiceClient(conn), v1.NewAdminServiceClient(conn), v1.NewDatabaseServiceClient(conn)
	ctx := t.Context()
	empty := &emptypb.Empty{}
	auditor, err := login.OperatorLogin(grpcBasic(ctx, "auditor@example.test"), empty)
	requireCode(t, err, codes.OK)
	auditorEnrollment, err := enrollGRPCOperator(t, ctx, login, auditor)
	if err != nil {
		t.Fatal(err)
	}
	auditor = auditorEnrollment.Credentials
	readOnly := grpcBearer(ctx, auditor.AccessToken)
	_, err = adm.CreateProject(readOnly, &v1.CreateProjectRequest{Name: "Blocked", Slug: "blocked"})
	requireCode(t, err, codes.PermissionDenied)
	f.token = auditor.AccessToken
	f.call("POST", "/v1/projects", `{"name":"Blocked","slug":"blocked"}`, nil, 403, "PERMISSION_DENIED")
	_, err = adm.ListPlatformAudit(readOnly, &v1.PageRequest{})
	requireCode(t, err, codes.OK)
	me, err := login.OperatorGetMe(readOnly, empty)
	requireCode(t, err, codes.OK)
	if me.PlatformRole != "auditor" {
		t.Fatal("incorrect platform role")
	}
	owner, err := login.OperatorLogin(grpcBasic(ctx, "operator@example.test"), empty)
	requireCode(t, err, codes.OK)
	ownerEnrollment, err := enrollGRPCOperator(t, ctx, login, owner)
	if err != nil {
		t.Fatal(err)
	}
	owner = ownerEnrollment.Credentials
	ownerCtx := grpcBearer(ctx, owner.AccessToken)
	_, err = adm.ListUsers(ownerCtx, &v1.ProjectPageRequest{ProjectId: "alpha"})
	requireCode(t, err, codes.NotFound)
	p, err := adm.CreateProject(ownerCtx, &v1.CreateProjectRequest{Name: "Shared", Slug: "shared"})
	requireCode(t, err, codes.OK)
	project := &v1.ProjectRequest{ProjectId: p.Id}
	list := &v1.ProjectPageRequest{ProjectId: p.Id}
	f.exec(`UPDATE projects SET slug='starter',created_at='2026-01-01T00:00:00Z' WHERE id='beta'`)
	f.exec(`INSERT INTO starter_project(slot,project_id,state) VALUES(1,'beta','unowned')`)
	_, err = adm.AdoptStarter(ownerCtx, &v1.ProjectRequest{ProjectId: "beta"})
	requireCode(t, err, codes.OK)
	// The lexicographic key contains a timezone offset. Normalizing the key to
	// UTC before resume would sort after the second project and drop that row.
	f.exec(`UPDATE projects SET created_at='2026-01-01T01:00:00-05:00' WHERE id='beta'`)
	f.exec(`UPDATE projects SET created_at='2026-01-01T03:00:00Z' WHERE id=?`, p.Id)
	pp, err := adm.ListProjects(ownerCtx, &v1.PageRequest{Limit: proto.Int64(1)})
	requireCode(t, err, codes.OK)
	if len(pp.Items) != 1 || pp.NextCursor == nil {
		t.Fatal("missing project page")
	}
	f.token = owner.AccessToken
	second := f.call("GET", "/v1/projects?limit=1&cursor="+url.QueryEscape(*pp.NextCursor), "", nil, 200, "")["items"].([]any)
	if len(second) != 1 || second[0].(map[string]any)["id"] == pp.Items[0].Id {
		t.Fatal("cross-transport project continuation did not advance")
	}
	_, err = adm.ListProjects(readOnly, &v1.PageRequest{Limit: proto.Int64(1), Cursor: pp.NextCursor})
	requireCode(t, err, codes.InvalidArgument)
	_, err = adm.ListProjects(ownerCtx, &v1.PageRequest{Limit: proto.Int64(2), Cursor: pp.NextCursor})
	requireCode(t, err, codes.InvalidArgument)
	collection, err := data.CreateCollection(ownerCtx, &v1.CreateCollectionRequest{ProjectId: p.Id, Name: "notes", SchemaJson: []byte(`{"fields":{}}`)})
	requireCode(t, err, codes.OK)
	policy := &v1.PolicyRequest{ProjectId: p.Id, CollectionId: collection.Id, Action: "record.read"}
	replace := &v1.ReplacePolicyRequest{ProjectId: p.Id, CollectionId: collection.Id, Action: "record.read", ExpectedVersion: proto.Int64(0)}
	policyPath := fmt.Sprintf("/v1/projects/%s/collections/%s/policies/record.read", p.Id, collection.Id)
	invite, err := adm.CreateInvitation(ownerCtx, &v1.InviteRequest{ProjectId: p.Id, Email: "member@example.test"})
	requireCode(t, err, codes.OK)
	link, err := url.Parse(invite.VerificationUrl)
	if err != nil {
		t.Fatal(err)
	}
	fragment, err := url.ParseQuery(link.Fragment)
	if err != nil {
		t.Fatal(err)
	}
	_, err = login.CompleteInvitation(grpcProof(grpcBearer(ctx, fragment.Get("token"))), project)
	requireCode(t, err, codes.OK)
	role := &v1.RoleRequest{ProjectId: p.Id, PrincipalType: "user", PrincipalId: invite.UserId, RoleName: "administrator"}
	_, err = adm.GrantRole(ownerCtx, role)
	requireCode(t, err, codes.OK)
	_, err = adm.ListUsers(ownerCtx, list)
	requireCode(t, err, codes.OK)
	_, err = adm.ListMemberships(ownerCtx, list)
	requireCode(t, err, codes.OK)
	secondRole := &v1.RoleRequest{ProjectId: p.Id, PrincipalType: "user", PrincipalId: invite.UserId, RoleName: "developer"}
	_, err = adm.GrantRole(ownerCtx, secondRole)
	requireCode(t, err, codes.OK)
	membershipPage := &v1.ProjectPageRequest{ProjectId: p.Id, Limit: proto.Int64(1)}
	roles := map[string]bool{}
	for range 3 {
		page, err := adm.ListMemberships(ownerCtx, membershipPage)
		requireCode(t, err, codes.OK)
		if len(page.Items) != 1 || roles[page.Items[0].RoleName] {
			t.Fatal("duplicate or missing membership position")
		}
		roles[page.Items[0].RoleName] = true
		membershipPage.Cursor = page.NextCursor
		if membershipPage.Cursor == nil {
			break
		}
	}
	if len(roles) != 3 || membershipPage.Cursor != nil {
		t.Fatal("incomplete membership continuation")
	}
	user, err := login.Login(grpcBasic(ctx, "member@example.test"), project)
	requireCode(t, err, codes.OK)
	_, err = login.OperatorRefresh(grpcBearer(ctx, user.RefreshToken), empty)
	requireCode(t, err, codes.Unauthenticated)
	user, err = login.Refresh(grpcBearer(ctx, user.RefreshToken), project)
	requireCode(t, err, codes.OK)
	userCtx := grpcBearer(ctx, user.AccessToken)
	_, err = login.StepUp(grpcProof(userCtx), &v1.ProjectRequest{ProjectId: "alpha"})
	requireCode(t, err, codes.NotFound)
	other, err := login.Login(grpcBasic(ctx, "member@example.test"), project)
	requireCode(t, err, codes.OK)
	for _, proof := range []any{nil, time.Now().UTC().Add(-6 * time.Minute).Format(time.RFC3339Nano)} {
		f.exec(`UPDATE sessions SET password_verified_at=? WHERE access_hash=(SELECT access_hash FROM sessions WHERE principal_type='user' AND principal_id=? ORDER BY created_at LIMIT 1)`, proof, invite.UserId)
		// The other session proves the same user's password. Its freshness must not
		// authorize a write on the tested session.
		_, err = login.StepUp(grpcProof(grpcBearer(ctx, other.AccessToken)), project)
		requireCode(t, err, codes.OK)
		_, err = adm.ReplacePolicy(userCtx, replace)
		requireCode(t, err, codes.PermissionDenied)
		f.token = user.AccessToken
		f.call("PUT", policyPath, `{"expected_version":0,"rules":[]}`, nil, 403, "STEP_UP_REQUIRED")
	}
	_, err = login.StepUp(grpcProof(userCtx), project)
	requireCode(t, err, codes.OK)
	edited, err := adm.ReplacePolicy(userCtx, replace)
	requireCode(t, err, codes.OK)
	if edited.Version != 1 {
		t.Fatal(edited.Version)
	}
	_, err = adm.ReplacePolicy(userCtx, replace)
	requireCode(t, err, codes.Aborted)
	_, err = adm.ListPolicies(userCtx, policy)
	requireCode(t, err, codes.OK)
	preview, err := adm.PreviewPolicy(userCtx, &v1.PreviewPolicyRequest{ProjectId: p.Id, CollectionId: collection.Id, Action: "record.read", ExpressionJson: []byte(`{"op":"true"}`), SampleDataJson: []byte("{}")})
	requireCode(t, err, codes.OK)
	if !preview.Matches {
		t.Fatal("preview mismatch")
	}
	_, err = adm.ListProjectAudit(ownerCtx, list)
	requireCode(t, err, codes.OK)
	sessions, err := adm.ListSessions(ownerCtx, list)
	requireCode(t, err, codes.OK)
	if len(sessions.Items) != 2 {
		t.Fatal(len(sessions.Items))
	}
	_, err = adm.RevokeSession(ownerCtx, &v1.SessionRequest{ProjectId: p.Id, SessionId: sessions.Items[0].Id})
	requireCode(t, err, codes.OK)
	_, err = adm.RevokeRole(ownerCtx, role)
	requireCode(t, err, codes.OK)
	_, err = adm.DisableUser(ownerCtx, &v1.UserRequest{ProjectId: p.Id, UserId: invite.UserId})
	requireCode(t, err, codes.OK)
	rotated, err := login.OperatorRefresh(grpcBearer(ctx, owner.RefreshToken), empty)
	requireCode(t, err, codes.OK)
	rotatedCtx := grpcBearer(ctx, rotated.AccessToken)
	_, err = adm.ReplacePolicy(rotatedCtx, replace)
	requireCode(t, err, codes.PermissionDenied)
	stepCode := generateOperatorCode(t, ownerEnrollment.OperatorSecret, time.Now().UTC().Add(30*time.Second), 0)
	_, err = login.OperatorStepUpWithMFA(rotatedCtx, &v1.OperatorStepUpRequest{Password: "a long test password", Code: stepCode})
	requireCode(t, err, codes.OK)
	f.token = rotated.AccessToken
	f.call("PUT", policyPath, `{"expected_version":1,"rules":[]}`, nil, 200, "")
	_, err = adm.ListPlatformAudit(metadata.AppendToOutgoingContext(rotatedCtx, "cookie", "name=value"), &v1.PageRequest{})
	requireCode(t, err, codes.Unauthenticated)
	_, err = login.OperatorLogout(rotatedCtx, empty)
	requireCode(t, err, codes.OK)
	_, err = adm.ListProjects(rotatedCtx, &v1.PageRequest{})
	requireCode(t, err, codes.Unauthenticated)
}
