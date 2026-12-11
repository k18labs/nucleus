// Package rest adapts the project-scoped v1 API to net/http.
package rest

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/k18labs/nucleus/internal/admin"
	"github.com/k18labs/nucleus/internal/audit"
	"github.com/k18labs/nucleus/internal/auth"
	"github.com/k18labs/nucleus/internal/database"
	functionservice "github.com/k18labs/nucleus/internal/functions"
	"github.com/k18labs/nucleus/internal/gateway"
	"github.com/k18labs/nucleus/internal/identity"
	"github.com/k18labs/nucleus/internal/observability"
	"github.com/k18labs/nucleus/internal/realtime"
	"github.com/k18labs/nucleus/internal/secrets"
	"github.com/k18labs/nucleus/internal/storage"
)

type Handler struct {
	admin       *admin.Service
	origin      string
	auth        *auth.Service
	operatorMFA auth.OperatorFactorVerifier
	data        *database.Service
	files       *storage.Service
	secrets     *secrets.Service
	functions   *functionservice.Service
	tickets     *realtime.Tickets
	cursors     *gateway.Cursors
	limiter     *gateway.CredentialLimiter
	maxBytes    int64
	mux         *http.ServeMux
	metrics     *observability.Metrics
}

func (h *Handler) SetOperatorMFA(verifier auth.OperatorFactorVerifier) { h.operatorMFA = verifier }

// SetMetrics replaces the request collector with the runtime-wide collector.
// Wire it before serving requests so all protocols share the same totals.
func (h *Handler) SetMetrics(metrics *observability.Metrics) {
	if metrics != nil {
		h.metrics = metrics
	}
}

type request struct {
	*http.Request
	body      []byte
	token     string
	scope     identity.ProjectScope
	principal auth.AuthenticatedPrincipal
	platform  identity.PlatformScope
	browser   bool
}

type endpoint func(http.ResponseWriter, request) error

const base = "/v1/projects/{project_id}"
const loginPath = base + "/auth/login"
const refreshPath = base + "/auth/refresh"

func New(a *auth.Service, d *database.Service, c *gateway.Cursors, l *gateway.CredentialLimiter, maxBytes int64, administration *admin.Service, publicOrigin string, files ...*storage.Service) *Handler {

	h := &Handler{admin: administration, origin: publicOrigin, auth: a, data: d, cursors: c, limiter: l, maxBytes: maxBytes, mux: http.NewServeMux(), metrics: observability.New()}
	if len(files) > 0 {
		h.files = files[0]
	}
	h.route("POST", loginPath, false, h.login)
	h.route("POST", refreshPath, false, h.refresh)
	h.register("POST", base+"/auth/logout", userSessionRoute, h.logout)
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
	h.sessionRoutes()
	h.adminRoutes()
	h.storageRoutes()
	h.functionRoutes()
	h.register("POST", base+"/realtime/tickets", projectRoute, h.realtimeTicket)
	// net/http's default errors are plain text. Keep the v1 error contract
	// for disabled routes and unsupported methods as well.
	h.mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) { writeError(w, database.ErrNotFound) })
	h.mux.HandleFunc("GET /metrics", func(w http.ResponseWriter, r *http.Request) {
		req := request{Request: r}
		if err := h.authorize(&req, "/metrics", operatorRoute); err != nil {
			writeError(w, err)
			return
		}
		if req.platform.Role() != identity.PlatformRoleOperator {
			writeError(w, auth.ErrPlatformAccessDenied)
			return
		}
		var output bytes.Buffer
		if err := h.metrics.RenderHTTPContext(r.Context(), &output); err != nil {
			writeError(w, err)
			return
		}
		w.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
		_, _ = w.Write(output.Bytes())
	})
	return h
}

// SetRealtimeTickets installs the process-local, single-use ticket issuer.
// The route remains unavailable until the realtime service is wired.
func (h *Handler) SetRealtimeTickets(tickets *realtime.Tickets) { h.tickets = tickets }

// SetSecrets installs the project-scoped secret metadata and write service.
func (h *Handler) SetSecrets(service *secrets.Service) {
	if h.secrets != nil || service == nil {
		return
	}
	h.secrets = service
	h.secretRoutes()
}

// SetFunctions installs project-scoped function metadata management. It does
// not enable invocation, which remains gated on worker isolation review.
func (h *Handler) SetFunctions(service *functionservice.Service) {
	if h.functions != nil || service == nil {
		return
	}
	h.functions = service
	h.functionRoutes()
}

func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	started := time.Now()
	status := http.StatusOK
	wrapped := &statusWriter{ResponseWriter: w, status: &status}
	ctx, cancel := context.WithTimeout(r.Context(), gateway.HandlerTimeout)
	defer cancel()
	w.Header().Set("Cache-Control", "no-store")
	id := uuid.NewString()
	w.Header().Set("X-Request-ID", id)
	h.mux.ServeHTTP(wrapped, r.WithContext(audit.WithRequestID(ctx, id)))
	if h.metrics != nil && r.URL.Path != "/metrics" {
		h.metrics.ObserveHTTP(r.Method, status, time.Since(started))
	}
}

type statusWriter struct {
	http.ResponseWriter
	status      *int
	wroteHeader bool
}

func (w *statusWriter) WriteHeader(status int) {
	if w.wroteHeader {
		return
	}
	w.wroteHeader = true
	*w.status = status
	w.ResponseWriter.WriteHeader(status)
}

func (w *statusWriter) Write(data []byte) (int, error) {
	if !w.wroteHeader {
		w.WriteHeader(http.StatusOK)
	}
	return w.ResponseWriter.Write(data)
}

func (w *statusWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

func (w *statusWriter) Flush() {
	if !w.wroteHeader {
		w.WriteHeader(http.StatusOK)
	}
	if flusher, ok := w.ResponseWriter.(http.Flusher); ok {
		flusher.Flush()
	}
}

func (w *statusWriter) ReadFrom(src io.Reader) (int64, error) {
	if !w.wroteHeader {
		w.WriteHeader(http.StatusOK)
	}
	if readerFrom, ok := w.ResponseWriter.(io.ReaderFrom); ok {
		return readerFrom.ReadFrom(src)
	}
	return io.Copy(struct{ io.Writer }{w.ResponseWriter}, src)
}

func (w *statusWriter) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	hijacker, ok := w.ResponseWriter.(http.Hijacker)
	if !ok {
		return nil, nil, errors.New("underlying ResponseWriter does not support hijacking")
	}
	return hijacker.Hijack()
}

func (h *Handler) route(method, path string, protected bool, call endpoint) {
	mode := publicRoute
	if protected {
		mode = projectRoute
	}
	h.register(method, path, mode, call)
}

type accessMode int

const (
	publicRoute accessMode = iota
	principalRoute
	projectRoute
	operatorRoute
	userSessionRoute
)

func (h *Handler) register(method, path string, mode accessMode, call endpoint) {
	h.mux.HandleFunc(method+" "+path, func(w http.ResponseWriter, r *http.Request) {
		if r.Method != method {
			writeError(w, database.ErrNotFound)
			return
		}
		if method == "POST" {
			passwordAttempt := strings.HasSuffix(path, "/login") || strings.HasSuffix(path, "/session") || strings.HasSuffix(path, "/invitations/complete")
			factorAttempt := strings.HasSuffix(path, "/step-up") || strings.HasSuffix(path, "/recovery-codes/regenerate") || strings.HasSuffix(path, "/login/complete") || strings.HasSuffix(path, "/session/complete") || strings.HasSuffix(path, "/enrollment/begin") || strings.HasSuffix(path, "/enrollment/confirm")
			refreshAttempt := strings.HasSuffix(path, "/refresh")
			limited := passwordAttempt && !h.limiter.Login.Allow(r.RemoteAddr) || factorAttempt && !h.limiter.Factor.Allow(r.RemoteAddr) || refreshAttempt && !h.limiter.Refresh.Allow(r.RemoteAddr)
			if limited {
				writeError(w, gateway.ErrCredentialLimit)
				return
			}
		}
		streaming := strings.HasSuffix(path, "/uploads") || strings.Contains(path, "/storage/signed/")
		if !streaming && r.ContentLength > h.maxBytes {
			writeError(w, gateway.ErrBodySize)
			return
		}
		var body []byte
		var err error
		if !streaming {
			body, err = io.ReadAll(http.MaxBytesReader(w, r.Body, h.maxBytes))
			if err != nil {
				var tooLarge *http.MaxBytesError
				if errors.As(err, &tooLarge) {
					err = gateway.ErrBodySize
				} else {
					err = database.ErrInvalid
				}
				writeError(w, err)
				return
			}
		}
		req := request{Request: r, body: body}
		if err := h.authorize(&req, path, mode); err != nil {
			writeError(w, err)
			return
		}
		if err := call(w, req); err != nil {
			writeError(w, err)
		}
	})
}

type failure struct {
	Code      string `json:"code"`
	Message   string `json:"message"`
	RequestID string `json:"request_id"`
}

func writeError(w http.ResponseWriter, err error) {
	f := gateway.ClassifyError(err)
	if f.HTTPStatus == 401 {
		w.Header().Set("WWW-Authenticate", "Bearer")
	}
	respond(w, f.HTTPStatus, failure{f.Code, f.Message, w.Header().Get("X-Request-ID")})
}

func respond(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func (h *Handler) login(w http.ResponseWriter, r request) error {
	fields, err := gateway.Object(r.body, "email", "password")
	if err != nil {
		return err
	}
	var email, password string
	if json.Unmarshal(fields["email"], &email) != nil || json.Unmarshal(fields["password"], &password) != nil || email == "" || password == "" {
		return database.ErrInvalid
	}
	var result auth.Credentials
	if id := r.PathValue("project_id"); id != "" {
		result, err = h.auth.AuthenticateUser(r.Context(), id, email, password)
	} else {
		login, loginErr := h.auth.AuthenticateOperatorWithMFA(r.Context(), email, password, h.operatorMFA)
		err = loginErr
		if err == nil && login.Challenge != nil {
			if r.browser {
				http.SetCookie(w, &http.Cookie{Name: mfaCookie, Value: login.Challenge.Token, Path: "/", Secure: true, HttpOnly: true, SameSite: http.SameSiteStrictMode, Expires: login.Challenge.ExpiresAt.UTC()})
				respond(w, http.StatusOK, map[string]any{"challenge_expires_at": login.Challenge.ExpiresAt, "enrollment_required": login.Challenge.Enrollment})
			} else {
				respond(w, http.StatusOK, map[string]any{"challenge_token": login.Challenge.Token, "challenge_expires_at": login.Challenge.ExpiresAt, "enrollment_required": login.Challenge.Enrollment})
			}
			return nil
		}
		if err == nil && login.Credentials != nil {
			result = *login.Credentials
		}
	}
	if err != nil {
		return err
	}
	return h.sendCredentials(w, r, result)
}

func (h *Handler) refresh(w http.ResponseWriter, r request) error {
	var token string
	if r.browser {
		if err := emptyBody(r.body); err != nil {
			return err
		}
		token = cookieValue(r.Request, refreshCookie)
	} else {
		fields, err := gateway.Object(r.body, "refresh_token")
		if err != nil {
			return err
		}
		if json.Unmarshal(fields["refresh_token"], &token) != nil || token == "" {
			return database.ErrInvalid
		}
	}
	var result auth.Credentials
	var err error
	if id := r.PathValue("project_id"); id != "" {
		result, err = h.auth.RefreshProject(r.Context(), id, token)
	} else {
		result, err = h.auth.RefreshOperator(r.Context(), token)
	}
	if err != nil {
		return err
	}
	return h.sendCredentials(w, r, result)
}

func credentials(w http.ResponseWriter, c auth.Credentials) error {
	respond(w, 200, map[string]any{"access_token": c.AccessToken, "refresh_token": c.RefreshToken, "access_expires_at": c.AccessExpiresAt.UTC(), "refresh_expires_at": c.ExpiresAt.UTC(), "token_type": "Bearer"})
	return nil
}

func (h *Handler) logout(w http.ResponseWriter, r request) error {
	if err := emptyBody(r.body); err != nil {
		return err
	}
	if err := h.auth.LogoutAccess(r.Context(), r.PathValue("project_id"), r.token); err != nil {
		return err
	}
	w.WriteHeader(204)
	return nil
}

func (h *Handler) me(w http.ResponseWriter, r request) error {
	if r.platform.Valid() {
		p := r.principal.Principal()
		respond(w, 200, map[string]any{"principal_id": p.ID(), "principal_type": p.Type(), "platform_role": r.platform.Role()})
		return nil
	}
	p := r.scope.Principal()
	respond(w, 200, map[string]any{"principal_id": p.ID(), "principal_type": p.Type(), "project_id": r.scope.ProjectID(), "role_ids": r.scope.RoleIDs()})
	return nil
}
