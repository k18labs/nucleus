package core

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	v1 "github.com/k18labs/nucleus/api/proto/nucleus/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
)

func grpcClient(t *testing.T, f *restFixture) *grpc.ClientConn {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- f.app.Serve(ctx) }()
	t.Cleanup(func() {
		cancel()
		if err := <-done; err != nil {
			t.Error(err)
		}
	})
	conn, err := grpc.NewClient(f.app.GRPCAddr().String(), grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })
	return conn
}

func requireCode(t *testing.T, err error, code codes.Code) {
	t.Helper()
	if status.Code(err) != code {
		t.Fatalf("got %v, want %s", err, code)
	}
}

func TestGRPCProjectAuthAndRecords(t *testing.T) {
	f := newRESTFixture(t)
	conn := grpcClient(t, f)
	a, d := v1.NewAuthServiceClient(conn), v1.NewDatabaseServiceClient(conn)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	project := &v1.ProjectRequest{ProjectId: "alpha"}
	_, err := a.GetMe(ctx, project)
	requireCode(t, err, codes.Unauthenticated)
	basic := base64.StdEncoding.EncodeToString([]byte("reader@example.test:a long test password"))
	creds, err := a.Login(metadata.AppendToOutgoingContext(ctx, "authorization", "Basic "+basic), project)
	requireCode(t, err, codes.OK)
	withToken := func(token string) context.Context {
		return metadata.AppendToOutgoingContext(ctx, "authorization", "Bearer "+token)
	}
	access := withToken(creds.AccessToken)
	_, err = a.GetMe(access, &v1.ProjectRequest{ProjectId: "beta"})
	requireCode(t, err, codes.NotFound)
	_, err = a.Refresh(withToken(creds.RefreshToken), &v1.ProjectRequest{ProjectId: "beta"})
	requireCode(t, err, codes.NotFound)
	creds, err = a.Refresh(withToken(creds.RefreshToken), project)
	requireCode(t, err, codes.OK)
	_, err = a.GetMe(access, project)
	requireCode(t, err, codes.Unauthenticated)
	access = withToken(creds.AccessToken)
	me, err := a.GetMe(access, project)
	requireCode(t, err, codes.OK)
	if me.PrincipalId != "reader" || me.ProjectId != "alpha" {
		t.Fatal(me)
	}
	create := &v1.CreateCollectionRequest{ProjectId: "alpha", Name: "notes", SchemaJson: []byte(`{"fields":{"count":{"type":"integer"}}}`)}
	_, err = d.CreateCollection(access, create)
	requireCode(t, err, codes.PermissionDenied)
	f.grant()
	c, err := d.CreateCollection(access, create)
	requireCode(t, err, codes.OK)
	req := &v1.CreateRecordRequest{ProjectId: "alpha", CollectionId: c.Id, DataJson: []byte(`{"count":"bad"}`)}
	_, err = d.CreateRecord(access, req)
	requireCode(t, err, codes.InvalidArgument)
	req.DataJson = []byte(`{"count":9007199254740993}`)
	row, err := d.CreateRecord(access, req)
	requireCode(t, err, codes.OK)
	if string(row.DataJson) != string(req.DataJson) || row.CreatedAt.CheckValid() != nil {
		t.Fatal(row)
	}
	_, err = d.GetRecord(access, &v1.GetRecordRequest{ProjectId: "alpha", CollectionId: c.Id, RecordId: "absent"})
	requireCode(t, err, codes.NotFound)
	_, err = d.UpdateRecord(access, &v1.UpdateRecordRequest{ProjectId: "alpha", CollectionId: c.Id, RecordId: row.Id, ExpectedVersion: proto.Int64(1), DataJson: []byte("{}")})
	requireCode(t, err, codes.OK)
	_, err = d.DeleteRecord(access, &v1.DeleteRecordRequest{ProjectId: "alpha", CollectionId: c.Id, RecordId: row.Id, ExpectedVersion: proto.Int64(1)})
	requireCode(t, err, codes.Aborted)
	_, err = a.Logout(access, project)
	requireCode(t, err, codes.OK)
	_, err = d.GetRecord(access, &v1.GetRecordRequest{ProjectId: "alpha", CollectionId: c.Id, RecordId: row.Id})
	requireCode(t, err, codes.Unauthenticated)
}

func TestGRPCWireGuards(t *testing.T) {
	var seconds atomic.Int64
	seconds.Store(59)
	f := newRESTFixtureWith(t, discardLogger(), func() time.Time { return time.Unix(seconds.Load(), 0) })
	conn := grpcClient(t, f)
	a := v1.NewAuthServiceClient(conn)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	req := &v1.ProjectRequest{ProjectId: "alpha"}
	_, err := a.GetMe(ctx, &v1.ProjectRequest{ProjectId: strings.Repeat("x", 1025)})
	requireCode(t, err, codes.ResourceExhausted)
	f.login()
	for _, headers := range [][]string{
		{"authorization", "Bearer " + f.token, "authorization", "Bearer " + f.token},
		{"authorization", "Basic " + f.token}, {"authorization", "Bearer " + f.token + ",other"},
	} {
		_, err = a.GetMe(metadata.AppendToOutgoingContext(ctx, headers...), req)
		requireCode(t, err, codes.Unauthenticated)
	}
	// Count the actual TCP peer across both listeners, ignoring forwarded IPs.
	for i := 0; i < 4; i++ {
		_, err = a.Login(metadata.AppendToOutgoingContext(ctx, "x-forwarded-for", fmt.Sprintf("192.0.2.%d", i)), req)
		requireCode(t, err, codes.Unauthenticated)
	}
	client := &http.Client{Timeout: 3 * time.Second}
	response, err := client.Post("http://"+f.app.Addr().String()+projectPath+"/auth/login", "application/json", strings.NewReader("{"))
	if err != nil {
		t.Fatal(err)
	}
	response.Body.Close()
	if response.StatusCode != 400 {
		t.Fatal(response.StatusCode)
	}
	_, err = a.Login(ctx, req)
	requireCode(t, err, codes.ResourceExhausted)
	seconds.Store(60)
	_, err = a.Login(ctx, req)
	requireCode(t, err, codes.Unauthenticated)
}

func TestGRPCPaginationAndExactJSON(t *testing.T) {
	f := newRESTFixture(t)
	conn := grpcClient(t, f)
	f.login()
	f.grant()
	ctx := metadata.AppendToOutgoingContext(t.Context(), "authorization", "Bearer "+f.token)
	d := v1.NewDatabaseServiceClient(conn)
	collection := f.call("POST", projectPath+"/collections", `{"name":"notes","schema":{"fields":{"n":{"type":"integer"}}}}`, nil, 201, "")["id"].(string)
	path := projectPath + "/collections/" + collection + "/records"
	for i := 0; i < 3; i++ {
		row := f.call("POST", path, fmt.Sprintf(`{"data":{"n":%d}}`, i), nil, 201, "")
		f.setRecordPosition(collection, row["id"].(string), i)
	}
	raw := []byte(`{"op":"gt","field":"record.n","value":{"kind":"integer","integer":0}}`)
	page := f.call("GET", path+"?limit=1&filter="+base64.RawURLEncoding.EncodeToString(raw), "", nil, 200, "")
	req := &v1.ListRecordsRequest{ProjectId: "alpha", CollectionId: collection, Limit: proto.Int64(1), Cursor: proto.String(page["next_cursor"].(string)), FilterJson: raw}
	next, err := d.ListRecords(ctx, req)
	requireCode(t, err, codes.OK)
	if len(next.Items) != 1 || !bytes.Equal(next.Items[0].DataJson, []byte(`{"n":2}`)) || next.NextCursor != nil {
		t.Fatal(next)
	}
	req.FilterJson = nil
	_, err = d.ListRecords(ctx, req)
	requireCode(t, err, codes.InvalidArgument)
	for _, raw := range []string{"null", `{"n":1,"n":2}`, "{}{}"} {
		_, err = d.CreateRecord(ctx, &v1.CreateRecordRequest{ProjectId: "alpha", CollectionId: collection, DataJson: []byte(raw)})
		requireCode(t, err, codes.InvalidArgument)
	}
	for _, req := range []*v1.ListRecordsRequest{
		{ProjectId: "alpha", CollectionId: collection, Cursor: proto.String("")},
		{ProjectId: "alpha", CollectionId: collection, Limit: proto.Int64(0)},
		{ProjectId: "alpha", CollectionId: collection, FilterJson: []byte{}},
	} {
		_, err = d.ListRecords(ctx, req)
		requireCode(t, err, codes.InvalidArgument)
	}
}

func TestCredentialRPCTelemetryUsesVerifiedProject(t *testing.T) {
	path := filepath.Join(t.TempDir(), "events")
	file, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { file.Close() })
	f := newRESTFixtureWith(t, slog.New(slog.NewJSONHandler(file, nil)), time.Now)
	client := v1.NewAuthServiceClient(grpcClient(t, f))
	own := &v1.ProjectRequest{ProjectId: "alpha"}
	foreign := &v1.ProjectRequest{ProjectId: "beta"}
	basic := "Basic " + base64.StdEncoding.EncodeToString([]byte("reader@example.test:a long test password"))
	ctx := metadata.AppendToOutgoingContext(t.Context(), "authorization", basic)
	_, err = client.Login(ctx, foreign)
	requireCode(t, err, codes.Unauthenticated)
	credentials, err := client.Login(ctx, own)
	requireCode(t, err, codes.OK)
	refresh := metadata.AppendToOutgoingContext(t.Context(), "authorization", "Bearer "+credentials.RefreshToken)
	_, err = client.Refresh(refresh, foreign)
	requireCode(t, err, codes.NotFound)
	rotated, err := client.Refresh(refresh, own)
	requireCode(t, err, codes.OK)
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	for _, secret := range []string{basic, credentials.AccessToken, credentials.RefreshToken, rotated.AccessToken, rotated.RefreshToken, "reader@example.test", "a long test password", "beta"} {
		if bytes.Contains(raw, []byte(secret)) {
			t.Fatal("unverified or sensitive input in telemetry")
		}
	}
	want := map[string]string{
		v1.AuthService_Login_FullMethodName + " OK":              "alpha",
		v1.AuthService_Refresh_FullMethodName + " OK":            "alpha",
		v1.AuthService_Login_FullMethodName + " Unauthenticated": "",
		v1.AuthService_Refresh_FullMethodName + " NotFound":      "",
	}
	for line := range bytes.SplitSeq(bytes.TrimSpace(raw), []byte("\n")) {
		var event struct {
			Message            string `json:"msg"`
			Operation, Outcome string
			Project            *string `json:"project_id"`
		}
		if err := json.Unmarshal(line, &event); err != nil {
			t.Fatal(err)
		}
		if event.Message != "gRPC request" {
			continue
		}
		key := event.Operation + " " + event.Outcome
		project, ok := want[key]
		if !ok || project == "" && event.Project != nil || project != "" && (event.Project == nil || *event.Project != project) {
			t.Fatalf("unexpected attribution for %s", key)
		}
		delete(want, key)
	}
	if len(want) != 0 {
		t.Fatalf("missing events %v", want)
	}
}

func TestSharedRefreshBudgetBoundsAuditWrites(t *testing.T) {
	var seconds atomic.Int64
	f := newRESTFixtureWith(t, discardLogger(), func() time.Time { return time.Unix(seconds.Load(), 0) })
	conn := grpcClient(t, f)
	client := v1.NewAuthServiceClient(conn)
	project := &v1.ProjectRequest{ProjectId: "alpha"}
	refresh := func(token string) (*v1.Credentials, error) {
		return client.Refresh(metadata.AppendToOutgoingContext(t.Context(), "authorization", "Bearer "+token, "x-forwarded-for", "203.0.113.1"), project)
	}
	httpClient := &http.Client{Transport: &http.Transport{DisableKeepAlives: true}, Timeout: 3 * time.Second}
	post := func(token string, want int) {
		t.Helper()
		req, err := http.NewRequestWithContext(t.Context(), "POST", "http://"+f.app.Addr().String()+projectPath+"/auth/refresh", strings.NewReader(fmt.Sprintf(`{"refresh_token":%q}`, token)))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("X-Forwarded-For", "203.0.113.2")
		res, err := httpClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		res.Body.Close()
		if res.StatusCode != want {
			t.Errorf("REST refresh status %d, want %d", res.StatusCode, want)
		}
	}
	old := f.login()["refresh_token"].(string)
	for i := 0; i < 3; i++ {
		post("invalid", 401)
	}
	for i := 0; i < 2; i++ {
		_, err := refresh(strings.Repeat("A", 43))
		requireCode(t, err, codes.Unauthenticated)
	}
	post("invalid", 429)
	_, err := refresh("invalid")
	requireCode(t, err, codes.ResourceExhausted)
	var n int
	if err := f.app.db.QueryRow("SELECT count(*) FROM audit_events WHERE action='auth.refresh'").Scan(&n); err != nil || n != 5 {
		t.Fatalf("refresh audit count %d: %v", n, err)
	}
	seconds.Store(60)
	creds, err := refresh(old)
	requireCode(t, err, codes.OK)
	post(old, 401)
	_, err = client.GetMe(metadata.AppendToOutgoingContext(t.Context(), "authorization", "Bearer "+creds.AccessToken), project)
	requireCode(t, err, codes.Unauthenticated)
}

func TestCollectionAuditUsesTransportRequestID(t *testing.T) {
	f := newRESTFixture(t)
	conn := grpcClient(t, f)
	f.login()
	f.grant()
	resp := f.request("POST", projectPath+"/collections", `{"name":"rest","schema":{"fields":{}}}`, nil)
	if resp.Code != 201 {
		t.Fatal(resp.Code)
	}
	var collection struct{ ID string }
	if err := json.Unmarshal(resp.Body.Bytes(), &collection); err != nil {
		t.Fatal(err)
	}
	check := func(id, requestID string) {
		t.Helper()
		var stored string
		err := f.app.db.QueryRow(`SELECT request_id FROM audit_events WHERE project_id='alpha' AND target_id=? AND action='collection.create'`, id).Scan(&stored)
		if err != nil || requestID == "" || stored != requestID {
			t.Errorf("stored request id %q, transport %q: %v", stored, requestID, err)
		}
	}
	check(collection.ID, resp.Header().Get("X-Request-ID"))
	var header metadata.MD
	c, err := v1.NewDatabaseServiceClient(conn).CreateCollection(metadata.AppendToOutgoingContext(t.Context(), "authorization", "Bearer "+f.token), &v1.CreateCollectionRequest{ProjectId: "alpha", Name: "grpc", SchemaJson: []byte(`{"fields":{}}`)}, grpc.Header(&header))
	requireCode(t, err, codes.OK)
	ids := header.Get("x-request-id")
	if len(ids) != 1 {
		t.Fatal("expected one gRPC request ID")
	}
	check(c.Id, ids[0])
}
