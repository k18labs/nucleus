// Package rest adapts the project-scoped v1 API to net/http.
package rest

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/k18labs/nucleus/internal/auth"
	"github.com/k18labs/nucleus/internal/database"
	"github.com/k18labs/nucleus/internal/gateway"
	"github.com/k18labs/nucleus/internal/identity"
)

type Handler struct {
	auth     *auth.Service
	data     *database.Service
	cursors  *gateway.Cursors
	limiter  *gateway.LoginLimiter
	maxBytes int64
	mux      *http.ServeMux
}

type request struct {
	*http.Request
	body  []byte
	token string
	scope identity.ProjectScope
}

type endpoint func(http.ResponseWriter, request) error

const base = "/v1/projects/{project_id}"
const loginPath = base + "/auth/login"

func New(a *auth.Service, d *database.Service, c *gateway.Cursors, l *gateway.LoginLimiter, maxBytes int64) *Handler {
	h := &Handler{auth: a, data: d, cursors: c, limiter: l, maxBytes: maxBytes, mux: http.NewServeMux()}
	h.route("POST", loginPath, false, h.login)
	h.route("POST", base+"/auth/refresh", false, h.refresh)
	h.route("POST", base+"/auth/logout", true, h.logout)
	h.route("GET", base+"/auth/me", true, h.me)
	collections := base + "/collections"
	records := collections + "/{id}/records"
	record := records + "/{record_id}"
	h.route("POST", collections, true, h.createCollection)
	h.route("GET", collections, true, h.listCollections)
	h.route("POST", records, true, h.createRecord)
	h.route("GET", records, true, h.listRecords)
	h.route("GET", record, true, h.getRecord)
	h.route("PATCH", record, true, h.updateRecord)
	h.route("DELETE", record, true, h.deleteRecord)
	// net/http's default errors are plain text. Keep the v1 error contract
	// for disabled routes and unsupported methods as well.
	h.mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) { writeError(w, database.ErrNotFound) })
	return h
}

func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), gateway.HandlerTimeout)
	defer cancel()
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Request-ID", uuid.NewString())
	h.mux.ServeHTTP(w, r.WithContext(ctx))
}

func (h *Handler) route(method, path string, protected bool, call endpoint) {
	h.mux.HandleFunc(method+" "+path, func(w http.ResponseWriter, r *http.Request) {
		if r.Method != method {
			writeError(w, database.ErrNotFound)
			return
		}
		if path == loginPath && !h.limiter.Allow(r.RemoteAddr, time.Now()) {
			writeError(w, errLoginLimit)
			return
		}
		if r.ContentLength > h.maxBytes {
			writeError(w, errBodySize)
			return
		}
		body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, h.maxBytes))
		if err != nil {
			var tooLarge *http.MaxBytesError
			if errors.As(err, &tooLarge) {
				err = errBodySize
			} else {
				err = database.ErrInvalid
			}
			writeError(w, err)
			return
		}
		req := request{Request: r, body: body}
		if protected {
			if err := h.authenticate(&req); err != nil {
				writeError(w, err)
				return
			}
		}
		if err := call(w, req); err != nil {
			writeError(w, err)
		}
	})
}

func (h *Handler) authenticate(r *request) error {
	headers := r.Header.Values("Authorization")
	if len(headers) != 1 {
		return auth.ErrInvalidCredentials
	}
	scheme, token, ok := strings.Cut(headers[0], " ")
	if !ok || !strings.EqualFold(scheme, "Bearer") || token == "" || strings.ContainsAny(token, " \t,") {
		return auth.ErrInvalidCredentials
	}
	p, err := h.auth.ValidateAccess(r.Context(), token)
	if err != nil {
		return err
	}
	scope, err := h.auth.ResolveProjectScope(r.Context(), p, r.PathValue("project_id"))
	if err != nil {
		return err
	}
	r.scope, r.token = scope, token
	return nil
}

// object rejects duplicate and unknown property names before decoding values.
// An empty allowed list accepts arbitrary keys (the record's schema owns them).
func object(raw []byte, allowed ...string) (map[string]json.RawMessage, error) {
	if !utf8.Valid(raw) {
		return nil, database.ErrInvalid
	}
	d := json.NewDecoder(bytes.NewReader(raw))
	first, err := d.Token()
	if err != nil || first != json.Delim('{') {
		return nil, database.ErrInvalid
	}
	result := make(map[string]json.RawMessage)
	for d.More() {
		key, err := d.Token()
		name, ok := key.(string)
		if err != nil || !ok {
			return nil, database.ErrInvalid
		}
		if _, exists := result[name]; exists {
			return nil, database.ErrInvalid
		}
		if len(allowed) != 0 && !slices.Contains(allowed, name) {
			return nil, database.ErrInvalid
		}
		var value json.RawMessage
		if d.Decode(&value) != nil {
			return nil, database.ErrInvalid
		}
		result[name] = value
	}
	end, err := d.Token()
	if err != nil || end != json.Delim('}') {
		return nil, database.ErrInvalid
	}
	if _, err := d.Token(); err != io.EOF {
		return nil, database.ErrInvalid
	}
	return result, nil
}

var errBodySize = errors.New("request too large")
var errLoginLimit = errors.New("too many login attempts")

type failure struct {
	Code      string `json:"code"`
	Message   string `json:"message"`
	RequestID string `json:"request_id"`
}

func writeError(w http.ResponseWriter, err error) {
	status, code, message := 503, "UNAVAILABLE", "Service unavailable."
	switch {
	case errors.Is(err, database.ErrInvalid):
		status, code, message = 400, "INVALID_ARGUMENT", "Invalid request."
	case errors.Is(err, auth.ErrInvalidCredentials):
		status, code, message = 401, "UNAUTHENTICATED", "Authentication required."
	case errors.Is(err, database.ErrDenied):
		status, code, message = 403, "PERMISSION_DENIED", "Permission denied."
	case errors.Is(err, database.ErrNotFound), errors.Is(err, auth.ErrProjectAccessDenied):
		status, code, message = 404, "NOT_FOUND", "Resource not found."
	case errors.Is(err, database.ErrStaleVersion):
		status, code, message = 412, "ABORTED", "Record version has changed."
	case errors.Is(err, database.ErrConflict):
		status, code, message = 409, "ABORTED", "Resource conflict."
	case errors.Is(err, errBodySize):
		status, code, message = 413, "RESOURCE_EXHAUSTED", "Request body too large."
	case errors.Is(err, errLoginLimit):
		status, code, message = 429, "RESOURCE_EXHAUSTED", "Too many login attempts."
	}
	if status == 401 {
		w.Header().Set("WWW-Authenticate", "Bearer")
	}
	respond(w, status, failure{code, message, w.Header().Get("X-Request-ID")})
}

func respond(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func (h *Handler) login(w http.ResponseWriter, r request) error {
	fields, err := object(r.body, "email", "password")
	if err != nil {
		return err
	}
	var email, password string
	if json.Unmarshal(fields["email"], &email) != nil || json.Unmarshal(fields["password"], &password) != nil || email == "" || password == "" {
		return database.ErrInvalid
	}
	result, err := h.auth.AuthenticateUser(r.Context(), r.PathValue("project_id"), email, password)
	if err != nil {
		return err
	}
	return credentials(w, result)
}

func (h *Handler) refresh(w http.ResponseWriter, r request) error {
	fields, err := object(r.body, "refresh_token")
	if err != nil {
		return err
	}
	var token string
	if json.Unmarshal(fields["refresh_token"], &token) != nil || token == "" {
		return database.ErrInvalid
	}
	result, err := h.auth.RefreshProject(r.Context(), r.PathValue("project_id"), token)
	if err != nil {
		return err
	}
	return credentials(w, result)
}

func credentials(w http.ResponseWriter, c auth.Credentials) error {
	respond(w, 200, map[string]any{"access_token": c.AccessToken, "refresh_token": c.RefreshToken, "access_expires_at": c.AccessExpiresAt.UTC(), "refresh_expires_at": c.ExpiresAt.UTC(), "token_type": "Bearer"})
	return nil
}

func (h *Handler) logout(w http.ResponseWriter, r request) error {
	if err := h.auth.Revoke(r.Context(), r.token); err != nil {
		return err
	}
	w.WriteHeader(204)
	return nil
}

func (h *Handler) me(w http.ResponseWriter, r request) error {
	p := r.scope.Principal()
	respond(w, 200, map[string]any{"principal_id": p.ID(), "principal_type": p.Type(), "project_id": r.scope.ProjectID(), "role_ids": r.scope.RoleIDs()})
	return nil
}
