package core

import (
	"encoding/json"
	"fmt"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/k18labs/nucleus/internal/auth"
)

const operatorLogin = `{"email":"operator@example.test","password":"a long test password"}`
const proofBody = `{"password":"a long test password"}`

func adminFixture(t *testing.T) *restFixture {
	var windows atomic.Int64
	f := newRESTFixtureWith(t, discardLogger(), func() time.Time { return time.Unix(windows.Add(60), 0) })
	mgr, err := auth.NewPasswordManager(auth.PasswordParams{MemoryKiB: 8192, Iterations: 1, Threads: 1}, 1)
	if err != nil {
		t.Fatal(err)
	}
	hash, err := mgr.Hash(t.Context(), "a long test password")
	if err != nil {
		t.Fatal(err)
	}
	for _, role := range []string{"operator", "auditor"} {
		f.exec(`INSERT INTO operators(id,normalized_email,password_hash,status,created_at,platform_role) VALUES(?,?,?,'active',?,?)`, role, role+"@example.test", hash, time.Now().UTC().Format(time.RFC3339Nano), role)
	}
	return f
}

func exerciseAdminContracts(t *testing.T, c *contract, checked map[string]bool) {
	t.Helper()
	f := adminFixture(t)
	const base = "/v1/projects/{project_id}"
	var project, col, user, session string
	var headers map[string]string
	var jar = map[string]string{}
	call := func(method, path, body string, expected int) map[string]any {
		t.Helper()
		actual := strings.NewReplacer("{project_id}", project, "{id}", col, "{action}", "record.read", "{user_id}", user, "{session_id}", session).Replace(path)
		w := f.request(method, actual, body, headers)
		if w.Code != expected {
			t.Fatalf("%s %s: %d %s", method, path, w.Code, w.Body.String())
		}
		if body != "" {
			op := c.Paths[path][strings.ToLower(method)]
			schema := op.RequestBody.Content["application/json"].Schema
			var data any
			if err := json.Unmarshal([]byte(body), &data); err != nil {
				t.Fatal(err)
			}
			c.check(t, schema, data)
		}
		c.assertResponse(t, method, path, w)
		checked[method+" "+path] = true
		var result map[string]any
		if w.Body.Len() > 0 {
			if err := json.Unmarshal(w.Body.Bytes(), &result); err != nil {
				t.Fatal(err)
			}
		}
		for _, cookie := range w.Result().Cookies() {
			if cookie.MaxAge < 0 {
				delete(jar, cookie.Name)
			} else {
				jar[cookie.Name] = cookie.Value
			}
		}
		return result
	}
	op := "/v1/auth/operator"
	creds := call("POST", op+"/login", operatorLogin, 200)
	creds = call("POST", op+"/refresh", fmt.Sprintf(`{"refresh_token":%q}`, creds["refresh_token"]), 200)
	f.token = creds["access_token"].(string)
	call("GET", op+"/me", "", 200)
	call("POST", op+"/step-up", proofBody, 204)
	project = call("POST", "/v1/projects", `{"name":"Contract","slug":"contract"}`, 201)["id"].(string)
	call("GET", "/v1/projects", "", 200)
	call("GET", "/v1/audit", "", 200)
	// Reserve an existing ownerless starter with a valid persisted timestamp.
	f.exec(`UPDATE projects SET slug='starter',created_at='2025-01-01T00:00:00Z' WHERE id='beta'`)
	f.exec(`INSERT INTO starter_project(slot,project_id,state) VALUES(1,'beta','unowned')`)
	created := project
	project = "beta"
	call("POST", base+"/adopt-starter", "", 200)
	project = created
	col = call("POST", base+"/collections", `{"name":"notes","schema":{"fields":{}}}`, 201)["id"].(string)
	policies := base + "/collections/{id}/policies/{action}"
	call("GET", policies, "", 200)
	call("PUT", policies, `{"expected_version":0,"rules":[{"effect":"allow","expression":{"op":"true"}}]}`, 200)
	call("POST", policies+"/preview", `{"expression":{"op":"true"},"sample_data":{}}`, 200)
	invite := call("POST", base+"/invitations", `{"email":"invited@example.test"}`, 201)
	user = invite["user_id"].(string)
	link, err := url.Parse(invite["verification_url"].(string))
	if err != nil {
		t.Fatal(err)
	}
	fragment, err := url.ParseQuery(link.Fragment)
	if err != nil || link.RawQuery != "" || fragment.Get("project_id") != project {
		t.Fatal("invalid invitation link")
	}
	owner := f.token
	f.token = ""
	call("POST", base+"/auth/invitations/complete", fmt.Sprintf(`{"token":%q,"password":"a long test password"}`, fragment.Get("token")), 204)
	f.token = owner
	role := fmt.Sprintf(`{"principal_type":"user","principal_id":%q,"role_name":"developer"}`, user)
	call("POST", base+"/memberships/grant", role, 204)
	call("GET", base+"/memberships", "", 200)
	call("GET", base+"/users", "", 200)
	f.token = ""
	invitedLogin := `{"email":"invited@example.test","password":"a long test password"}`
	invited := call("POST", base+"/auth/login", invitedLogin, 200)
	f.token = invited["access_token"].(string)
	call("POST", base+"/auth/step-up", proofBody, 204)
	f.token = owner
	sessions := call("GET", base+"/sessions", "", 200)["items"].([]any)
	session = sessions[0].(map[string]any)["id"].(string)
	call("POST", base+"/sessions/{session_id}/revoke", "", 204)
	call("POST", base+"/memberships/revoke", role, 204)
	call("POST", base+"/users/{user_id}/disable", "", 204)
	call("GET", base+"/audit", "", 200)
	call("POST", op+"/logout", "", 204)
	f.token = ""
	cookieHeaders := func(token string) {
		var cookies []string
		for k, v := range jar {
			cookies = append(cookies, k+"="+v)
		}
		headers = map[string]string{"Cookie": strings.Join(cookies, "; "), "Origin": "http://localhost:8080", "X-Nucleus-CSRF": token}
	}
	project = "alpha"
	for _, g := range []struct{ login, root, body string }{{"/v1/auth/browser/operator/session", "/v1/auth/browser/operator", operatorLogin}, {base + "/auth/browser/session", base + "/auth/browser/session", loginBody}} {
		headers = nil
		csrf := call("GET", "/v1/auth/browser/csrf", "", 200)
		cookieHeaders(csrf["csrf_token"].(string))
		current := call("POST", g.login, g.body, 200)
		cookieHeaders(current["csrf_token"].(string))
		rotated := call("POST", g.root+"/refresh", "", 200)
		cookieHeaders(rotated["csrf_token"].(string))
		call("POST", g.root+"/step-up", proofBody, 204)
		call("POST", g.root+"/logout", "", 204)
	}
}
