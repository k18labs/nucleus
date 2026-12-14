package core

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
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
		Token     string `json:"csrf_token"`
		SessionID string `json:"session_id"`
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
	probe := func(id string, current bool) {
		t.Helper()
		info := f.call("GET", "/v1/auth/browser/csrf", "", headers, 200, "")
		expected := any(id)
		if id == "" {
			expected = nil
		}
		if info["session_id"] != expected || info["access_current"] != current {
			t.Fatalf("incorrect browser session probe: session present=%t, current=%v", info["session_id"] != nil, info["access_current"])
		}
	}
	probe(reply.SessionID, true)
	headers["X-Nucleus-Session"] = "another-session"
	f.call("GET", projectPath+"/auth/me", "", headers, 401, "UNAUTHENTICATED")
	headers["X-Nucleus-Session"] = reply.SessionID
	f.call("GET", projectPath+"/auth/me", "", headers, 200, "")
	delete(headers, "X-Nucleus-Session")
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
	probe(reply.SessionID, false)
	f.call("POST", login+"/logout", "{}", headers, 204, "")
	probe("", false)
	f.call("POST", login+"/logout", "{}", headers, 204, "")
	f.call("GET", projectPath+"/auth/me", "", headers, 401, "UNAUTHENTICATED")
}

func TestBrowserLoginUsesCanonicalConfiguredOrigin(t *testing.T) {
	cfg := testConfig(t)
	cfg.Server.PublicURL = "https://Console.Example:443/"
	app, err := Start(t.Context(), cfg, discardLogger())
	if err != nil {
		t.Fatal(err)
	}
	defer app.Close()
	f := restFixture{t: t, app: app}
	csrf := f.request("GET", "/v1/auth/browser/csrf", "", nil)
	var reply struct {
		Token string `json:"csrf_token"`
	}
	if err := json.Unmarshal(csrf.Body.Bytes(), &reply); err != nil {
		t.Fatal(err)
	}
	cookies := csrf.Result().Cookies()
	if len(cookies) != 1 {
		t.Fatal("expected bootstrap cookie")
	}
	headers := map[string]string{"Origin": "https://Console.Example:443", "Cookie": cookies[0].Name + "=" + cookies[0].Value, "X-Nucleus-CSRF": reply.Token}
	const login = "/v1/auth/browser/operator/session"
	f.call("POST", login, operatorLogin, headers, 403, "PERMISSION_DENIED")
	headers["Origin"] = "https://console.example"
	// The canonical origin reaches password verification for the absent account.
	f.call("POST", login, operatorLogin, headers, 401, "UNAUTHENTICATED")
}

func TestBrowserRefreshReplayRevokesRotatedCookies(t *testing.T) {
	f := newRESTFixture(t)
	const login = projectPath + "/auth/browser/session"
	headersFrom := func(w *httptest.ResponseRecorder, count int) map[string]string {
		t.Helper()
		var body struct {
			Token string `json:"csrf_token"`
		}
		if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &body) != nil || body.Token == "" {
			t.Fatalf("expected cookie and CSRF response, received status %d", w.Code)
		}
		var pairs []string
		for _, cookie := range w.Result().Cookies() {
			if cookie.MaxAge >= 0 {
				pairs = append(pairs, cookie.Name+"="+cookie.Value)
			}
		}
		if len(pairs) != count {
			t.Fatalf("received %d cookies, want %d", len(pairs), count)
		}
		return map[string]string{"Origin": "http://localhost:8080", "Cookie": strings.Join(pairs, "; "), "X-Nucleus-CSRF": body.Token}
	}
	pre := headersFrom(f.request("GET", "/v1/auth/browser/csrf", "", nil), 1)
	first := headersFrom(f.request("POST", login, loginBody, pre), 2)
	next := headersFrom(f.request("POST", login+"/refresh", "{}", first), 2)
	if next["Cookie"] == first["Cookie"] || next["X-Nucleus-CSRF"] == first["X-Nucleus-CSRF"] {
		t.Fatal("refresh did not rotate the credentials and CSRF token")
	}
	f.call("GET", projectPath+"/auth/me", "", next, 200, "")
	f.call("POST", login+"/refresh", "{}", first, 401, "UNAUTHENTICATED")
	f.call("GET", projectPath+"/auth/me", "", next, 401, "UNAUTHENTICATED")
	f.call("POST", login+"/refresh", "{}", next, 401, "UNAUTHENTICATED")
}
