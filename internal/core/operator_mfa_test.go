package core

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/k18labs/nucleus/internal/auth"
	"github.com/pquerna/otp"
	"github.com/pquerna/otp/totp"
)

func TestRESTOperatorMandatoryTOTPEnrollmentAndChallengeCompletion(t *testing.T) {
	f := newRESTFixture(t)
	manager, err := auth.NewPasswordManager(auth.PasswordParams{MemoryKiB: 8192, Iterations: 1, Threads: 1}, 1)
	if err != nil {
		t.Fatal(err)
	}
	hash, err := manager.Hash(t.Context(), "a long operator password")
	if err != nil {
		t.Fatal(err)
	}
	f.exec(`INSERT INTO operators(id,normalized_email,password_hash,status,created_at,platform_role) VALUES('first-operator','first@example.test',?,'active','2026-12-10T00:00:00Z','operator')`, hash)
	login := f.request("POST", "/v1/auth/operator/login", `{"email":"first@example.test","password":"a long operator password"}`, nil)
	if login.Code != 200 {
		t.Fatalf("operator password challenge: %d %s", login.Code, login.Body.String())
	}
	var challenge struct {
		Token      string `json:"challenge_token"`
		Enrollment bool   `json:"enrollment_required"`
	}
	if err := json.Unmarshal(login.Body.Bytes(), &challenge); err != nil {
		t.Fatal(err)
	}
	if len(challenge.Token) != 43 || !challenge.Enrollment {
		t.Fatalf("challenge response = %#v", challenge)
	}
	var before int
	if err := f.app.db.QueryRow(`SELECT count(*) FROM sessions WHERE principal_type='operator'`).Scan(&before); err != nil {
		t.Fatal(err)
	}
	if before != 0 {
		t.Fatalf("password challenge issued %d operator sessions", before)
	}
	challengeAuth := map[string]string{"Authorization": "Bearer " + challenge.Token}
	for _, route := range []struct {
		method string
		path   string
		body   string
	}{
		{http.MethodGet, "/v1/auth/operator/me", ""},
		{http.MethodGet, projectPath + "/collections", ""},
		{http.MethodPost, "/v1/auth/operator/recovery-codes/regenerate", `{"password":"a long operator password","code":"123456"}`},
	} {
		response := f.request(route.method, route.path, route.body, challengeAuth)
		if response.Code != http.StatusUnauthorized {
			t.Fatalf("enrollment challenge accessed protected route %s %s: %d %s", route.method, route.path, response.Code, response.Body.String())
		}
		if strings.Contains(response.Body.String(), challenge.Token) {
			t.Fatalf("protected-route error echoed challenge token for %s", route.path)
		}
	}
	begin := f.request("POST", "/v1/auth/operator/enrollment/begin", `{"challenge_token":"`+challenge.Token+`"}`, nil)
	if begin.Code != 200 {
		t.Fatalf("begin enrollment: %d %s", begin.Code, begin.Body.String())
	}
	var provisioning struct {
		URI string `json:"provisioning_uri"`
	}
	if err := json.Unmarshal(begin.Body.Bytes(), &provisioning); err != nil {
		t.Fatal(err)
	}
	parsed, err := url.Parse(provisioning.URI)
	if err != nil || parsed.Scheme != "otpauth" {
		t.Fatalf("provisioning URI = %q, %v", provisioning.URI, err)
	}
	secret := parsed.Query().Get("secret")
	if secret == "" {
		t.Fatal("provisioning URI has no secret")
	}
	code, err := totp.GenerateCodeCustom(secret, time.Now().UTC(), totp.ValidateOpts{Period: 30, Skew: 1, Digits: otp.DigitsSix, Algorithm: otp.AlgorithmSHA1})
	if err != nil {
		t.Fatal(err)
	}
	confirm := f.request("POST", "/v1/auth/operator/enrollment/confirm", `{"challenge_token":"`+challenge.Token+`","code":"`+code+`"}`, nil)
	if confirm.Code != 200 {
		t.Fatalf("confirm enrollment: %d %s", confirm.Code, confirm.Body.String())
	}
	var credentials map[string]any
	if err := json.Unmarshal(confirm.Body.Bytes(), &credentials); err != nil {
		t.Fatal(err)
	}
	token, ok := credentials["access_token"].(string)
	if !ok || token == "" {
		t.Fatalf("enrollment response omitted access token: %s", confirm.Body.String())
	}
	me := f.request("GET", "/v1/auth/operator/me", "", map[string]string{"Authorization": "Bearer " + token})
	if me.Code != 200 {
		t.Fatalf("operator protected route after TOTP: %d %s", me.Code, me.Body.String())
	}
	if strings.Contains(confirm.Body.String(), secret) {
		t.Fatal("confirmation response exposed TOTP secret")
	}
	loginCode, err := totp.GenerateCodeCustom(secret, time.Now().UTC().Add(30*time.Second), totp.ValidateOpts{Period: 30, Skew: 0, Digits: otp.DigitsSix, Algorithm: otp.AlgorithmSHA1})
	if err != nil {
		t.Fatal(err)
	}
	second := f.request("POST", "/v1/auth/operator/login", `{"email":"first@example.test","password":"a long operator password"}`, nil)
	if second.Code != 200 {
		t.Fatalf("second-factor challenge: %d %s", second.Code, second.Body.String())
	}
	var secondChallenge struct {
		Token      string `json:"challenge_token"`
		Enrollment bool   `json:"enrollment_required"`
	}
	if err := json.Unmarshal(second.Body.Bytes(), &secondChallenge); err != nil {
		t.Fatal(err)
	}
	if secondChallenge.Enrollment || len(secondChallenge.Token) != 43 {
		t.Fatalf("active-factor challenge = %#v", secondChallenge)
	}
	badProof := "987654"
	if badProof == loginCode {
		badProof = "123456"
	}
	var sessionsBeforeDenied int
	if err := f.app.db.QueryRow(`SELECT count(*) FROM sessions WHERE principal_type='operator'`).Scan(&sessionsBeforeDenied); err != nil {
		t.Fatal(err)
	}
	denied := f.request("POST", "/v1/auth/operator/login/complete", `{"challenge_token":"`+secondChallenge.Token+`","code":"`+badProof+`"}`, nil)
	if denied.Code != http.StatusUnauthorized || !strings.Contains(denied.Body.String(), `"code":"MFA_CHALLENGE_INVALID"`) {
		t.Fatalf("invalid second-factor proof response: %d %s", denied.Code, denied.Body.String())
	}
	for _, sensitive := range []string{secondChallenge.Token, badProof, "access_token", "refresh_token", "a long operator password"} {
		if strings.Contains(denied.Body.String(), sensitive) {
			t.Fatalf("invalid second-factor response exposed %q: %s", sensitive, denied.Body.String())
		}
	}
	var deniedSessions int
	if err := f.app.db.QueryRow(`SELECT count(*) FROM sessions WHERE principal_type='operator'`).Scan(&deniedSessions); err != nil {
		t.Fatal(err)
	}
	if deniedSessions != sessionsBeforeDenied {
		t.Fatalf("invalid second-factor proof created operator sessions: before=%d after=%d", sessionsBeforeDenied, deniedSessions)
	}
	complete := f.request("POST", "/v1/auth/operator/login/complete", `{"challenge_token":"`+secondChallenge.Token+`","code":"`+loginCode+`"}`, nil)
	if complete.Code != 200 {
		t.Fatalf("TOTP login completion: %d %s", complete.Code, complete.Body.String())
	}
	var secondCredentials map[string]any
	if err := json.Unmarshal(complete.Body.Bytes(), &secondCredentials); err != nil {
		t.Fatal(err)
	}
	if secondCredentials["access_token"] == nil {
		t.Fatalf("second-factor completion omitted credentials: %s", complete.Body.String())
	}
}

func TestBrowserOperatorEnrollmentKeepsChallengeOutOfJSONAndRequiresCSRF(t *testing.T) {
	f := newRESTFixture(t)
	manager, err := auth.NewPasswordManager(auth.PasswordParams{MemoryKiB: 8192, Iterations: 1, Threads: 1}, 1)
	if err != nil {
		t.Fatal(err)
	}
	hash, err := manager.Hash(t.Context(), "a long operator password")
	if err != nil {
		t.Fatal(err)
	}
	f.exec(`INSERT INTO operators(id,normalized_email,password_hash,status,created_at,platform_role) VALUES('browser-operator','browser@example.test',?,'active','2026-12-10T00:00:00Z','operator')`, hash)
	csrf := f.request("GET", "/v1/auth/browser/csrf", "", nil)
	var csrfBody struct {
		Token string `json:"csrf_token"`
	}
	if csrf.Code != 200 || json.Unmarshal(csrf.Body.Bytes(), &csrfBody) != nil {
		t.Fatalf("csrf response: %d %s", csrf.Code, csrf.Body.String())
	}
	preCookie := csrf.Result().Cookies()[0]
	call := func(path, body string, cookies []*http.Cookie) *httptest.ResponseRecorder {
		req := httptest.NewRequest("POST", path, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Origin", "http://localhost:8080")
		req.Header.Set("X-Nucleus-CSRF", csrfBody.Token)
		for _, cookie := range cookies {
			req.AddCookie(cookie)
		}
		w := httptest.NewRecorder()
		f.app.server.Handler.ServeHTTP(w, req)
		return w
	}
	login := call("/v1/auth/browser/operator/session", `{"email":"browser@example.test","password":"a long operator password"}`, []*http.Cookie{preCookie})
	if login.Code != 200 {
		t.Fatalf("browser login: %d %s", login.Code, login.Body.String())
	}
	var challenge map[string]any
	if err := json.Unmarshal(login.Body.Bytes(), &challenge); err != nil {
		t.Fatal(err)
	}
	if challenge["challenge_token"] != nil {
		t.Fatal("browser response exposed raw challenge token")
	}
	var mfaCookie *http.Cookie
	for _, cookie := range login.Result().Cookies() {
		if cookie.Name == mfaCookieNameForTest() {
			mfaCookie = cookie
		}
	}
	if mfaCookie == nil || !mfaCookie.HttpOnly || !mfaCookie.Secure || mfaCookie.SameSite != http.SameSiteStrictMode {
		t.Fatal("browser login did not set protected MFA challenge cookie")
	}
	protected := httptest.NewRequest("GET", "/v1/auth/operator/me", nil)
	protected.AddCookie(mfaCookie)
	protectedResponse := httptest.NewRecorder()
	f.app.server.Handler.ServeHTTP(protectedResponse, protected)
	if protectedResponse.Code != http.StatusUnauthorized {
		t.Fatalf("MFA challenge cookie accessed operator identity: %d %s", protectedResponse.Code, protectedResponse.Body.String())
	}
	var operatorSessions int
	if err := f.app.db.QueryRow(`SELECT count(*) FROM sessions WHERE principal_type='operator'`).Scan(&operatorSessions); err != nil {
		t.Fatal(err)
	}
	if operatorSessions != 0 {
		t.Fatalf("browser MFA challenge created %d operator sessions", operatorSessions)
	}
	withoutCSRF := httptest.NewRequest("POST", "/v1/auth/browser/operator/enrollment/begin", strings.NewReader(`{}`))
	withoutCSRF.AddCookie(preCookie)
	withoutCSRF.AddCookie(mfaCookie)
	w := httptest.NewRecorder()
	f.app.server.Handler.ServeHTTP(w, withoutCSRF)
	if w.Code != 403 {
		t.Fatalf("enrollment without CSRF returned %d", w.Code)
	}
}

func mfaCookieNameForTest() string { return "__Host-nucleus-mfa" }
