package core

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/k18labs/nucleus/internal/auth"
	"github.com/k18labs/nucleus/internal/config"
	"github.com/k18labs/nucleus/internal/gateway"
)

const projectPath = "/v1/projects/alpha"
const loginBody = `{"email":"reader@example.test","password":"a long test password"}`

type restFixture struct {
	t           *testing.T
	app         *App
	token       string
	cfg         config.Config
	storagePath string
}

func newRESTFixture(t *testing.T) *restFixture {
	return newRESTFixtureWith(t, discardLogger(), func() time.Time { return time.Unix(59, 0) })
}

func newRESTFixtureWith(t *testing.T, logger *slog.Logger, now func() time.Time) *restFixture {
	t.Helper()
	return newRESTFixtureAt(t, logger, now, "")
}

func newRESTFixtureAt(t *testing.T, logger *slog.Logger, now func() time.Time, origin string) *restFixture {
	t.Helper()
	cfg := testConfig(t)
	if origin != "" {
		cfg.Server.PublicURL = origin
	}
	cfg.Limits.RequestBytes = 1024
	app, err := start(context.Background(), cfg, logger, gateway.NewCredentialLimiter(now), builtInQueueHandlers())
	if err != nil {
		t.Fatal(err)
	}
	f := &restFixture{t: t, app: app, cfg: cfg, storagePath: cfg.Storage.Path}
	t.Cleanup(func() { _ = f.app.Close() })
	f.exec(`INSERT INTO projects(id,slug,name,status,created_at) VALUES('alpha','alpha','Alpha','active','now'),('beta','beta','Beta','active','now')`)
	mgr, err := auth.NewPasswordManager(auth.PasswordParams{MemoryKiB: 8192, Iterations: 1, Threads: 1}, 1)
	if err != nil {
		t.Fatal(err)
	}
	hash, err := mgr.Hash(context.Background(), "a long test password")
	if err != nil {
		t.Fatal(err)
	}
	f.exec(`INSERT INTO users(project_id,id,email_normalized,password_hash,verified_at,status,created_at) VALUES('alpha','reader','reader@example.test',?,'now','active','now')`, hash)
	f.exec(`INSERT INTO roles(project_id,id,name,permissions_json,version) VALUES('alpha','editor','editor','["collection.create","collection.read","record.read","record.write","record.delete"]',1)`)
	f.exec(`INSERT INTO memberships(project_id,principal_type,principal_id,role_id,created_at) VALUES('alpha','user','reader','editor','now')`)
	return f
}

func (f *restFixture) exec(q string, args ...any) {
	f.t.Helper()
	if _, err := f.app.db.Exec(q, args...); err != nil {
		f.t.Fatal(err)
	}
}

func (f *restFixture) request(method, path, body string, headers map[string]string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	if strings.Contains(path, "/auth/operator/") || strings.Contains(path, "/auth/browser/operator/") {
		req.RemoteAddr = "192.0.2.44:4567"
	}
	req.Header.Set("Content-Type", "application/json")
	if f.token != "" && (headers == nil || headers["Authorization"] == "") {
		req.Header.Set("Authorization", "Bearer "+f.token)
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	w := httptest.NewRecorder()
	f.app.server.Handler.ServeHTTP(w, req)
	return w
}

func (f *restFixture) call(method, path, body string, headers map[string]string, status int, code string) map[string]any {
	f.t.Helper()
	w := f.request(method, path, body, headers)
	if w.Code != status {
		f.t.Fatalf("%s %s returned %d, want %d", method, path, w.Code, status)
	}
	if status == 204 {
		if w.Body.Len() != 0 {
			f.t.Fatal("204 returned body")
		}
		return nil
	}
	var out map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
		f.t.Fatal(err)
	}
	if code != "" && (out["code"] != code || out["message"] == "" || out["message"] == nil || out["request_id"] == nil || out["request_id"] == "") {
		f.t.Fatalf("wrong error envelope: %v", out)
	}
	return out
}

func (f *restFixture) setRecordPosition(collection, id string, second int) {
	f.t.Helper()
	f.exec(`UPDATE records SET created_at=? WHERE project_id='alpha' AND collection_id=? AND id=?`, fmt.Sprintf("2026-01-01T00:00:%02d.000000000Z", second), collection, id)
}

func (f *restFixture) login() map[string]any {
	f.t.Helper()
	creds := f.call("POST", projectPath+"/auth/login", loginBody, nil, 200, "")
	f.token = creds["access_token"].(string)
	return creds
}

func (f *restFixture) grant() {
	for _, action := range []string{"collection.create", "collection.read", "record.read", "record.write", "record.delete"} {
		f.exec(`INSERT INTO policies(project_id,id,resource_type,action,resource_id,effect,expression_json,version,created_at) VALUES('alpha',?,?,?,'','allow','{"op":"true"}',1,'now')`, action, strings.Split(action, ".")[0], action)
	}
}

func TestRESTGuards(t *testing.T) {
	f := newRESTFixture(t)
	f.call("GET", projectPath+"/auth/me", "", nil, 401, "UNAUTHENTICATED")
	f.call("POST", projectPath+"/auth/register", "{}", nil, 404, "NOT_FOUND")
	f.call("POST", projectPath+"/auth/login", strings.Repeat("x", 1025), nil, 413, "RESOURCE_EXHAUSTED")
	for i := 0; i < 4; i++ {
		f.call("POST", projectPath+"/auth/login", "{", map[string]string{"X-Forwarded-For": fmt.Sprintf("192.0.2.%d", i)}, 400, "INVALID_ARGUMENT")
	}
	f.call("POST", projectPath+"/auth/login", loginBody, nil, 429, "RESOURCE_EXHAUSTED")
}

func TestRESTAuthAndIsolation(t *testing.T) {
	f := newRESTFixture(t)
	creds := f.login()
	refresh := `{"refresh_token":"` + creds["refresh_token"].(string) + `"}`
	me := f.call("GET", projectPath+"/auth/me", "", nil, 200, "")
	if me["principal_id"] != "reader" || me["project_id"] != "alpha" {
		t.Fatal(me)
	}
	f.call("GET", "/v1/projects/beta/auth/me", "", nil, 404, "NOT_FOUND")
	f.call("POST", "/v1/projects/beta/auth/refresh", refresh, nil, 404, "NOT_FOUND")
	rotated := f.call("POST", projectPath+"/auth/refresh", refresh, nil, 200, "")
	f.call("POST", "/v1/projects/beta/auth/refresh", refresh, nil, 404, "NOT_FOUND")
	f.call("GET", projectPath+"/auth/me", "", nil, 401, "UNAUTHENTICATED")
	f.token = rotated["access_token"].(string)
	f.call("GET", projectPath+"/collections", "", nil, 403, "PERMISSION_DENIED")
	f.grant()
	f.exec(`INSERT INTO collections(project_id,id,name,schema_json,schema_version,created_at) VALUES('beta','private','private','{"fields":{}}',1,'2026-01-01T00:00:00.000000000Z')`)
	f.call("GET", projectPath+"/collections/private/records", "", nil, 404, "NOT_FOUND")
	f.call("POST", projectPath+"/auth/logout", "", nil, 204, "")
	f.call("GET", projectPath+"/auth/me", "", nil, 401, "UNAUTHENTICATED")
}

func TestRESTRecordContractAndPaging(t *testing.T) {
	f := newRESTFixture(t)
	f.login()
	f.grant()
	collections := projectPath + "/collections"
	collection := func(name string) string {
		t.Helper()
		v := f.call("POST", collections, `{"name":"`+name+`","schema":{"fields":{"n":{"type":"integer"}}}}`, nil, 201, "")
		return v["id"].(string)
	}
	first := collection("first")
	hidden := collection("hidden")
	last := collection("last")
	// Pin the order because multiple writes can share a clock tick.
	f.exec(`UPDATE collections SET created_at=CASE id WHEN ? THEN '2026-01-01T00:00:00.000000000Z' WHEN ? THEN '2026-01-01T00:00:01.000000000Z' ELSE '2026-01-01T00:00:02.000000000Z' END WHERE project_id='alpha'`, first, hidden)
	f.exec(`INSERT INTO policies(project_id,id,resource_type,action,resource_id,effect,expression_json,version,created_at) VALUES('alpha','hide','collection','collection.read',?,'deny','{"op":"true"}',1,'now')`, hidden)
	page := f.call("GET", collections+"?limit=1", "", nil, 200, "")
	cursor := page["next_cursor"].(string)
	next := f.call("GET", collections+"?limit=1&cursor="+cursor, "", nil, 200, "")
	if next["items"].([]any)[0].(map[string]any)["id"] != last || next["next_cursor"] != nil {
		t.Fatal(next)
	}
	f.call("GET", collections+"?limit=2&cursor="+cursor, "", nil, 400, "INVALID_ARGUMENT")
	f.call("POST", collections, `{"name":"first","schema":{"fields":{}}}`, nil, 409, "ABORTED")
	records := collections + "/" + first + "/records"
	var id string
	for i := 0; i < 3; i++ {
		row := f.call("POST", records, `{"data":{"n":`+strconv.Itoa(i)+`}}`, nil, 201, "")
		id = row["id"].(string)
		f.setRecordPosition(first, id, i)
	}
	filter := base64.RawURLEncoding.EncodeToString([]byte(`{"op":"gt","field":"record.n","value":{"kind":"integer","integer":0}}`))
	page = f.call("GET", records+"?filter="+filter+"&limit=1", "", nil, 200, "")
	if page["items"].([]any)[0].(map[string]any)["data"].(map[string]any)["n"] != float64(1) {
		t.Fatal(page)
	}
	cursor = page["next_cursor"].(string)
	f.call("GET", records+"?limit=1&cursor="+cursor, "", nil, 400, "INVALID_ARGUMENT")
	next = f.call("GET", records+"?filter="+filter+"&limit=1&cursor="+cursor, "", nil, 200, "")
	if next["items"].([]any)[0].(map[string]any)["id"] != id {
		t.Fatal(next)
	}
	for _, bad := range []string{"*", "-", "1", `W/"1"`, `"0"`, `"1","2"`} {
		f.call("PATCH", records+"/"+id, `{"data":{"n":3}}`, map[string]string{"If-Match": bad}, 400, "INVALID_ARGUMENT")
	}
	target := records + "/" + id
	f.call("GET", target, "", nil, 200, "")
	row := f.call("PATCH", target, `{"data":{"n":3}}`, map[string]string{"If-Match": `"1"`}, 200, "")
	if row["version"] != float64(2) {
		t.Fatal(row)
	}
	f.call("DELETE", target, "", map[string]string{"If-Match": `"1"`}, 412, "ABORTED")
	f.call("DELETE", target, "", map[string]string{"If-Match": `"2"`}, 204, "")
	f.call("GET", target, "", nil, 404, "NOT_FOUND")
	f.exec(`DELETE FROM memberships WHERE project_id='alpha'`)
	f.call("GET", collections, "", nil, 404, "NOT_FOUND")
}

func TestRESTLoginUnknownProjectAndSafeServiceError(t *testing.T) {
	f := newRESTFixture(t)
	f.call("POST", "/v1/projects/absent/auth/login", loginBody, nil, 401, "UNAUTHENTICATED")
	f.call("POST", "/v1/projects/beta/auth/login", loginBody, nil, 401, "UNAUTHENTICATED")
	f.login()
	if err := f.app.db.Close(); err != nil {
		t.Fatal(err)
	}
	res := f.call("GET", projectPath+"/auth/me", "", nil, 503, "UNAVAILABLE")
	if len(res) != 3 || strings.Contains(strings.ToLower(res["message"].(string)), "database") {
		t.Fatalf("internal detail in response %v", res)
	}
}

func TestRESTPolicyStoreOutageAfterAuthentication(t *testing.T) {
	f := newRESTFixture(t)
	f.login()
	f.grant()
	f.call("GET", projectPath+"/collections", "", nil, 200, "")
	f.exec("ALTER TABLE policies RENAME TO offline_policies")
	f.call("GET", projectPath+"/auth/me", "", nil, 200, "")
	res := f.call("POST", projectPath+"/collections", `{"name":"blocked","schema":{"fields":{}}}`, nil, 503, "UNAVAILABLE")
	if len(res) != 3 || res["message"] != "Service unavailable." {
		t.Fatalf("unexpected dependency error response: %v", res)
	}
	f.exec("ALTER TABLE offline_policies RENAME TO policies")
	items := f.call("GET", projectPath+"/collections", "", nil, 200, "")["items"].([]any)
	if len(items) != 0 {
		t.Fatal("collection created while policy store was unavailable")
	}
}

func TestRESTListBoundsAndStrictFilters(t *testing.T) {
	f := newRESTFixture(t)
	f.login()
	f.grant()
	f.exec(`WITH RECURSIVE seq(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM seq WHERE i<201)
 INSERT INTO collections(project_id,id,name,schema_json,schema_version,created_at)
 SELECT 'alpha',printf('%03d',i), printf('collection_%d',i),'{"fields":{}}',1,'2026-01-01T00:00:00.000000000Z' FROM seq`)
	path := projectPath + "/collections"
	for _, row := range []struct {
		query string
		limit int
	}{{"", 50}, {"?limit=201", 200}} {
		result := f.call("GET", path+row.query, "", nil, 200, "")
		if len(result["items"].([]any)) != row.limit || result["next_cursor"] == nil {
			t.Fatal("unexpected page bounds")
		}
	}
	for _, query := range []string{"?cursor=", "?limit=-1", "?limit=0", "?limit=1&limit=1", "?filter=e30", "?sort=name"} {
		f.call("GET", path+query, "", nil, 400, "INVALID_ARGUMENT")
	}
	records := path + "/001/records"
	for _, raw := range []string{`{"op":"raw_sql"}`, `{"op":"regex"}`, `{"op":"true","op":"false"}`, `{"op":"eq","field":"unknown","value":{"kind":"integer","integer":1}}`, strings.Repeat(" ", 16385)} {
		f.call("GET", records+"?filter="+base64.RawURLEncoding.EncodeToString([]byte(raw)), "", nil, 400, "INVALID_ARGUMENT")
	}
	for _, body := range []string{`null`, `{"data":null}`, `{"DATA":{}}`, `{"data":{},"data":{}}`, `{"data":{}}{}`} {
		f.call("POST", records, body, nil, 400, "INVALID_ARGUMENT")
	}
}
