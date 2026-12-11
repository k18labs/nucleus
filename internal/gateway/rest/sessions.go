package rest

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/k18labs/nucleus/internal/auth"
	"github.com/k18labs/nucleus/internal/database"
	"github.com/k18labs/nucleus/internal/gateway"
	"github.com/k18labs/nucleus/internal/identity"
)

const (
	browserBase     = "/v1/auth/browser"
	operatorBase    = "/v1/auth/operator"
	userBrowser     = base + "/auth/browser/session"
	operatorBrowser = browserBase + "/operator"
	csrfPath        = browserBase + "/csrf"
	accessCookie    = "__Host-nucleus-access"
	refreshCookie   = "__Host-nucleus-refresh"
	preauthCookie   = "__Host-nucleus-login"
	mfaCookie       = "__Host-nucleus-mfa"
	csrfHeader      = "X-Nucleus-CSRF"
)

func (h *Handler) sessionRoutes() {
	h.register("GET", csrfPath, publicRoute, h.csrf)
	h.register("POST", operatorBase+"/login", publicRoute, h.login)
	h.register("POST", operatorBase+"/login/complete", publicRoute, h.completeOperatorLogin)
	h.register("POST", operatorBase+"/enrollment/begin", publicRoute, h.beginOperatorEnrollment)
	h.register("POST", operatorBase+"/enrollment/confirm", publicRoute, h.confirmOperatorEnrollment)
	h.register("POST", operatorBase+"/refresh", publicRoute, h.refresh)
	h.register("POST", operatorBase+"/logout", operatorRoute, h.logout)
	h.register("GET", operatorBase+"/me", operatorRoute, h.me)
	h.register("POST", operatorBase+"/step-up", operatorRoute, h.stepUp)
	h.register("POST", operatorBase+"/recovery-codes/regenerate", operatorRoute, h.regenerateOperatorRecoveryCodes)
	h.register("POST", base+"/auth/step-up", userSessionRoute, h.stepUp)
	for _, group := range []struct {
		login, path string
		mode        accessMode
	}{
		{userBrowser, userBrowser, userSessionRoute}, {operatorBrowser + "/session", operatorBrowser, operatorRoute},
	} {
		h.register("POST", group.login, publicRoute, h.login)
		h.register("POST", group.path+"/refresh", publicRoute, h.refresh)
		h.register("POST", group.path+"/logout", publicRoute, h.browserLogout)
		h.register("POST", group.path+"/step-up", group.mode, h.stepUp)
	}
	h.register("POST", operatorBrowser+"/session/complete", publicRoute, h.completeOperatorLogin)
	h.register("POST", operatorBrowser+"/enrollment/begin", publicRoute, h.beginOperatorEnrollment)
	h.register("POST", operatorBrowser+"/enrollment/confirm", publicRoute, h.confirmOperatorEnrollment)
	h.register("POST", operatorBrowser+"/recovery-codes/regenerate", operatorRoute, h.regenerateOperatorRecoveryCodes)
}

func (h *Handler) regenerateOperatorRecoveryCodes(w http.ResponseWriter, r request) error {
	fields, err := gateway.Object(r.body, "password", "code")
	if err != nil {
		return err
	}
	var password, code string
	if json.Unmarshal(fields["password"], &password) != nil || password == "" || json.Unmarshal(fields["code"], &code) != nil || code == "" {
		return database.ErrInvalid
	}
	codes, err := h.auth.RegenerateOperatorRecoveryCodes(r.Context(), r.principal, password, code, h.operatorMFA)
	if err != nil {
		return err
	}
	respond(w, http.StatusOK, map[string]any{"recovery_codes": codes})
	return nil
}

// Session cookies always travel together so the browser can refresh after the
// access credential expires. The auth service owns both credential lifetimes.
func cookieValue(r *http.Request, name string) string {
	values := r.CookiesNamed(name)
	if len(values) == 1 {
		return values[0].Value
	}
	return ""
}

func sessionCSRF(access, refresh string) string {
	if access == "" || refresh == "" {
		return ""
	}
	mac := hmac.New(sha256.New, []byte(refresh))
	mac.Write([]byte("nucleus/browser/csrf/v1\x00" + access))
	return base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
}

func setCookie(w http.ResponseWriter, name, value string, expiry time.Time, age int) {
	http.SetCookie(w, &http.Cookie{Name: name, Value: value, Path: "/", Secure: true, HttpOnly: true, SameSite: http.SameSiteStrictMode, Expires: expiry.UTC(), MaxAge: age})
}
func clearSession(w http.ResponseWriter) {
	for _, name := range []string{accessCookie, refreshCookie, preauthCookie, mfaCookie} {
		setCookie(w, name, "", time.Unix(1, 0), -1)
	}
}
func (h *Handler) csrf(w http.ResponseWriter, r request) error {
	access, refresh := cookieValue(r.Request, accessCookie), cookieValue(r.Request, refreshCookie)
	token := sessionCSRF(access, refresh)
	if token == "" {
		var nonce [32]byte
		if _, err := rand.Read(nonce[:]); err != nil {
			return err
		}
		token = base64.RawURLEncoding.EncodeToString(nonce[:])
		setCookie(w, preauthCookie, token, time.Now().Add(10*time.Minute), 600)
	}
	reply := map[string]any{"csrf_token": token, "access_current": false, "recent_password": false}
	if access != "" && refresh != "" {
		state, err := h.auth.ProbeBrowserSession(r.Context(), access, refresh)
		if err == nil {
			reply["session_id"] = state.ID
			if state.ProjectID != "" {
				reply["project_id"] = state.ProjectID
			}
			reply["access_current"] = state.AccessCurrent
			reply["recent_password"] = state.RecentPassword
		} else if !errors.Is(err, auth.ErrInvalidCredentials) {
			return err
		}
	}
	respond(w, 200, reply)
	return nil
}

func (h *Handler) authorize(r *request, path string, mode accessMode) error {
	access, refresh := cookieValue(r.Request, accessCookie), cookieValue(r.Request, refreshCookie)
	authHeader := r.Header.Values("Authorization")
	cookieSession := len(r.CookiesNamed(accessCookie))+len(r.CookiesNamed(refreshCookie)) > 0
	for _, name := range []string{accessCookie, refreshCookie, preauthCookie, mfaCookie} {
		if len(r.CookiesNamed(name)) > 1 {
			return auth.ErrInvalidCredentials
		}
	}
	browserRoute := strings.Contains(path, "/auth/browser/")
	loginRoute := path == userBrowser || path == operatorBrowser+"/session" || path == operatorBrowser+"/session/complete" || strings.HasPrefix(path, operatorBrowser+"/enrollment/")
	if len(authHeader) > 0 && (cookieSession || browserRoute) {
		return auth.ErrInvalidCredentials
	}
	if browserRoute && path == csrfPath {
		return nil
	}
	if !browserRoute && cookieSession && (mode == publicRoute || strings.HasPrefix(path, operatorBase) && r.Method != "GET" || strings.HasSuffix(path, "/auth/logout") || strings.HasSuffix(path, "/auth/step-up")) {
		return auth.ErrInvalidCredentials
	}
	r.browser = browserRoute || cookieSession
	if r.browser && r.Method != "GET" {
		expected := sessionCSRF(access, refresh)
		if loginRoute {
			if access != "" && refresh != "" {
				_, err := h.auth.ProbeBrowserSession(r.Context(), access, refresh)
				if err == nil {
					return auth.ErrInvalidCredentials
				}
				if !errors.Is(err, auth.ErrInvalidCredentials) {
					return err
				}
				// The CSRF token for this stale pair permits explicit sign-in
				// after revocation without requiring a manual cookie reset.
			} else {
				expected = cookieValue(r.Request, preauthCookie)
			}
		}
		origins, tokens := r.Header.Values("Origin"), r.Header.Values(csrfHeader)
		if len(origins) != 1 || origins[0] != h.origin || expected == "" || len(tokens) != 1 || subtle.ConstantTimeCompare([]byte(expected), []byte(tokens[0])) != 1 {
			return database.ErrDenied
		}
	}
	if mode == publicRoute {
		return nil
	}
	token := access
	if !r.browser {
		var ok bool
		token, ok = gateway.Authorization(authHeader, "Bearer")
		if !ok {
			return auth.ErrInvalidCredentials
		}
	}
	p, err := h.auth.ValidateAccess(r.Context(), token)
	if err != nil {
		return err
	}
	r.principal, r.token = p, token
	// A console tab can outlive a sign-in change in a second tab. Bind reads
	// to the selected live session as well as binding writes through CSRF.
	if values := r.Header.Values("X-Nucleus-Session"); len(values) != 0 && (!r.browser || len(values) != 1 || values[0] != p.SessionID()) {
		return auth.ErrInvalidCredentials
	}
	switch mode {
	case operatorRoute:
		r.platform, err = h.auth.ResolvePlatformScope(r.Context(), p)
	case userSessionRoute:
		if p.Principal().Type() != identity.PrincipalUser || p.ProjectID() != r.PathValue("project_id") {
			return auth.ErrProjectAccessDenied
		}
	case projectRoute:
		r.scope, err = h.auth.ResolveProjectScope(r.Context(), p, r.PathValue("project_id"))
	}
	return err
}
func (h *Handler) sendCredentials(w http.ResponseWriter, r request, c auth.Credentials) error {
	if !r.browser {
		return credentials(w, c)
	}
	setCookie(w, accessCookie, c.AccessToken, c.ExpiresAt, 0)
	setCookie(w, refreshCookie, c.RefreshToken, c.ExpiresAt, 0)
	setCookie(w, preauthCookie, "", time.Unix(1, 0), -1)
	setCookie(w, mfaCookie, "", time.Unix(1, 0), -1)
	respond(w, 200, map[string]any{"csrf_token": sessionCSRF(c.AccessToken, c.RefreshToken), "session_id": c.SessionID, "access_expires_at": c.AccessExpiresAt.UTC(), "refresh_expires_at": c.ExpiresAt.UTC()})
	return nil
}

func (h *Handler) completeOperatorLogin(w http.ResponseWriter, r request) error {
	fields, err := gateway.Object(r.body, "challenge_token", "code")
	if err != nil {
		return err
	}
	var token, code string
	if json.Unmarshal(fields["code"], &code) != nil || code == "" || len(code) > 128 {
		return database.ErrInvalid
	}
	if r.browser {
		token = cookieValue(r.Request, mfaCookie)
	} else if json.Unmarshal(fields["challenge_token"], &token) != nil || token == "" {
		return database.ErrInvalid
	}
	credentials, err := h.auth.CompleteOperatorLogin(r.Context(), h.operatorMFA, token, code)
	if err != nil {
		return err
	}
	if r.browser {
		setCookie(w, mfaCookie, "", time.Unix(1, 0), -1)
	}
	return h.sendCredentials(w, r, credentials)
}

func operatorChallengeToken(r request, fields map[string]json.RawMessage) (string, error) {
	if r.browser {
		token := cookieValue(r.Request, mfaCookie)
		if token == "" {
			return "", auth.ErrInvalidOperatorChallenge
		}
		return token, nil
	}
	var token string
	if json.Unmarshal(fields["challenge_token"], &token) != nil || token == "" {
		return "", database.ErrInvalid
	}
	return token, nil
}

func (h *Handler) beginOperatorEnrollment(w http.ResponseWriter, r request) error {
	fields, err := gateway.Object(r.body, "challenge_token")
	if err != nil {
		return err
	}
	token, err := operatorChallengeToken(r, fields)
	if err != nil {
		return err
	}
	uri, err := h.auth.BeginOperatorEnrollment(r.Context(), h.operatorMFA, token)
	if err != nil {
		return err
	}
	respond(w, http.StatusOK, map[string]any{"provisioning_uri": uri})
	return nil
}

func (h *Handler) confirmOperatorEnrollment(w http.ResponseWriter, r request) error {
	fields, err := gateway.Object(r.body, "challenge_token", "code")
	if err != nil {
		return err
	}
	token, err := operatorChallengeToken(r, fields)
	if err != nil {
		return err
	}
	var code string
	if json.Unmarshal(fields["code"], &code) != nil || code == "" || len(code) > 128 {
		return database.ErrInvalid
	}
	result, err := h.auth.CompleteOperatorEnrollment(r.Context(), h.operatorMFA, token, code)
	if err != nil {
		return err
	}
	if result.Credentials == nil {
		return auth.ErrInvalidOperatorChallenge
	}
	if r.browser {
		c := result.Credentials
		setCookie(w, accessCookie, c.AccessToken, c.ExpiresAt, 0)
		setCookie(w, refreshCookie, c.RefreshToken, c.ExpiresAt, 0)
		setCookie(w, preauthCookie, "", time.Unix(1, 0), -1)
		setCookie(w, mfaCookie, "", time.Unix(1, 0), -1)
		respond(w, http.StatusOK, map[string]any{"csrf_token": sessionCSRF(c.AccessToken, c.RefreshToken), "session_id": c.SessionID, "access_expires_at": c.AccessExpiresAt.UTC(), "refresh_expires_at": c.ExpiresAt.UTC(), "recovery_codes": result.RecoveryCodes})
		return nil
	}
	c := result.Credentials
	respond(w, http.StatusOK, map[string]any{"access_token": c.AccessToken, "refresh_token": c.RefreshToken, "access_expires_at": c.AccessExpiresAt.UTC(), "refresh_expires_at": c.ExpiresAt.UTC(), "token_type": "Bearer", "recovery_codes": result.RecoveryCodes})
	return nil
}

func emptyBody(raw []byte) error {
	if len(raw) == 0 {
		return nil
	}
	obj, err := gateway.Object(raw)
	if err != nil || len(obj) != 0 {
		return database.ErrInvalid
	}
	return nil
}

func (h *Handler) stepUp(w http.ResponseWriter, r request) error {
	obj, err := gateway.Object(r.body, "password", "code")
	if err != nil {
		return err
	}
	var password string
	if json.Unmarshal(obj["password"], &password) != nil || password == "" {
		return database.ErrInvalid
	}
	if r.principal.Principal().Type() == identity.PrincipalOperator {
		var code string
		if json.Unmarshal(obj["code"], &code) != nil || code == "" {
			return auth.ErrMFARequired
		}
		if err := h.auth.StepUpOperator(r.Context(), r.principal, password, code, h.operatorMFA); err != nil {
			return err
		}
		w.WriteHeader(http.StatusNoContent)
		return nil
	}
	if _, exists := obj["code"]; exists {
		return database.ErrInvalid
	}
	if err := h.auth.StepUp(r.Context(), r.principal, password); err != nil {
		return err
	}
	w.WriteHeader(204)
	return nil
}

func (h *Handler) browserLogout(w http.ResponseWriter, r request) error {
	if err := emptyBody(r.body); err != nil {
		return err
	}
	if err := h.auth.LogoutBrowser(r.Context(), r.PathValue("project_id"), cookieValue(r.Request, refreshCookie)); err != nil {
		return err
	}
	clearSession(w)
	w.WriteHeader(204)
	return nil
}
