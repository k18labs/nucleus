package core

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
)

func TestBrowserLoginAndSessionGuards(t *testing.T) {
	f := newRESTFixture(t)
	login := projectPath + "/auth/browser/session"
	f.call("POST", login, loginBody, nil, 403, "PERMISSION_DENIED")
	csrf := f.request("GET", "/v1/auth/browser/csrf", "", nil)
	if csrf.Code != 200 {
		t.Fatalf("bootstrap status %d", csrf.Code)
	}
	var reply struct {
		Token string `json:"csrf_token"`
	}
	if err := json.Unmarshal(csrf.Body.Bytes(), &reply); err != nil || reply.Token == "" {
		t.Fatal("missing bootstrap token")
	}
	pre := csrf.Result().Cookies()
	if len(pre) != 1 {
		t.Fatal("missing pre-session cookie")
	}
	headers := map[string]string{"Origin": "https://other.example", "Cookie": pre[0].Name + "=" + pre[0].Value, "X-Nucleus-CSRF": reply.Token}
	f.call("POST", login, loginBody, headers, 403, "PERMISSION_DENIED")
	headers["Origin"] = "http://localhost:8080"
	session := f.request("POST", login, loginBody, headers)
	if session.Code != 200 {
		t.Fatalf("browser login %d %s", session.Code, session.Body.String())
	}
	var jar []string
	for _, c := range session.Result().Cookies() {
		if c.MaxAge < 0 {
			continue
		}
		if !c.Secure || !c.HttpOnly || c.SameSite != http.SameSiteStrictMode || c.Path != "/" || c.Domain != "" {
			t.Fatal("unsafe session cookie")
		}
		if strings.Contains(session.Body.String(), c.Value) {
			t.Fatal("browser response contains credential")
		}
		jar = append(jar, c.Name+"="+c.Value)
	}
	if len(jar) != 2 {
		t.Fatal("expected access and refresh cookies")
	}
	if err := json.Unmarshal(session.Body.Bytes(), &reply); err != nil || reply.Token == "" {
		t.Fatal("missing session CSRF token")
	}
	headers["Cookie"] = strings.Join(jar, "; ")
	for _, op := range []string{"refresh", "logout", "step-up"} {
		f.call("POST", login+"/"+op, "{}", headers, 403, "PERMISSION_DENIED")
	}
	// Apply the same guard to ordinary database and administration mutations.
	f.call("POST", projectPath+"/collections", `{"name":"notes","schema":{"fields":{}}}`, headers, 403, "PERMISSION_DENIED")
	f.call("POST", projectPath+"/invitations", `{"email":"someone@example.test"}`, headers, 403, "PERMISSION_DENIED")
	headers["X-Nucleus-CSRF"] = reply.Token
	headers["Origin"] = "http://localhost:8080.evil.example"
	f.call("POST", projectPath+"/collections", `{"name":"notes","schema":{"fields":{}}}`, headers, 403, "PERMISSION_DENIED")
	headers["Origin"] = "http://localhost:8080"
	f.grant()
	f.call("POST", projectPath+"/collections", `{"name":"notes","schema":{"fields":{}}}`, headers, 201, "")
	f.call("POST", login+"/step-up", `{"password":"a long test password"}`, headers, 204, "")
	f.call("GET", projectPath+"/auth/me", "", headers, 200, "")
	headers["Authorization"] = "Bearer other"
	f.call("GET", projectPath+"/auth/me", "", headers, 401, "UNAUTHENTICATED")
	delete(headers, "Authorization")
	f.exec(`UPDATE sessions SET access_expires_at='2000-01-01T00:00:00.000000000Z' WHERE principal_id='reader'`)
	f.call("POST", login+"/logout", "{}", headers, 204, "")
	f.call("POST", login+"/logout", "{}", headers, 204, "")
	f.call("GET", projectPath+"/auth/me", "", headers, 401, "UNAUTHENTICATED")
}
