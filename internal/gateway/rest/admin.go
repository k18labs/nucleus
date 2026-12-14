package rest

import (
	"encoding/json"
	"net/http"
	"net/url"
	"strconv"

	"github.com/k18labs/nucleus/internal/admin"
	"github.com/k18labs/nucleus/internal/audit"
	"github.com/k18labs/nucleus/internal/database"
	"github.com/k18labs/nucleus/internal/gateway"
	"github.com/k18labs/nucleus/internal/identity"
	"github.com/k18labs/nucleus/internal/projects"
)

func (h *Handler) adminRoutes() {
	sensitive := func(method, path string, mode accessMode, call endpoint) {
		h.register(method, path, mode, func(w http.ResponseWriter, r request) error {
			if err := h.auth.RequireRecentPassword(r.Context(), r.principal); err != nil {
				return err
			}
			return call(w, r)
		})
	}
	h.register("GET", "/v1/projects", principalRoute, h.listProjects)
	sensitive("POST", "/v1/projects", operatorRoute, h.createProject)
	sensitive("POST", base+"/adopt-starter", operatorRoute, h.adopt)
	h.register("GET", base+"/users", projectRoute, h.listUsers)
	sensitive("POST", base+"/invitations", projectRoute, h.invite)
	h.register("POST", base+"/auth/invitations/complete", publicRoute, h.completeInvitation)
	sensitive("POST", base+"/users/{user_id}/disable", projectRoute, h.disable)
	h.register("GET", base+"/memberships", projectRoute, h.listMemberships)
	for _, verb := range []string{"grant", "revoke"} {
		sensitive("POST", base+"/memberships/"+verb, projectRoute, h.role(verb == "grant"))
	}
	h.register("GET", base+"/sessions", projectRoute, h.listSessions)
	sensitive("POST", base+"/sessions/{session_id}/revoke", projectRoute, h.revokeSession)
	policyPath := base + "/collections/{id}/policies/{action}"
	h.register("GET", policyPath, projectRoute, h.policies)
	sensitive("PUT", policyPath, projectRoute, h.replacePolicy)
	h.register("POST", policyPath+"/preview", projectRoute, h.preview)
	h.register("GET", base+"/audit", projectRoute, h.projectAudit)
	h.register("GET", "/v1/audit", operatorRoute, h.platformAudit)
}

func stringsBody(raw []byte, fields ...string) (map[string]string, error) {
	obj, err := gateway.Object(raw, fields...)
	if err != nil {
		return nil, err
	}
	values := make(map[string]string, len(fields))
	for _, name := range fields {
		var value string
		if json.Unmarshal(obj[name], &value) != nil || value == "" {
			return nil, database.ErrInvalid
		}
		values[name] = value
	}
	return values, nil
}
func send(w http.ResponseWriter, status int, value any, err error) error {
	if err != nil {
		return err
	}
	respond(w, status, value)
	return nil
}
func done(w http.ResponseWriter, err error) error {
	if err != nil {
		return err
	}
	w.WriteHeader(204)
	return nil
}
func (h *Handler) createProject(w http.ResponseWriter, r request) error {
	body, err := stringsBody(r.body, "name", "slug")
	if err != nil {
		return err
	}
	p, err := h.admin.ForSession(r.principal).CreateProject(r.Context(), r.platform, body["name"], body["slug"])
	return send(w, 201, p, err)
}
func (h *Handler) adopt(w http.ResponseWriter, r request) error {
	if err := emptyBody(r.body); err != nil {
		return err
	}
	p, err := h.admin.ForSession(r.principal).AdoptStarter(r.Context(), r.platform, r.PathValue("project_id"))
	return send(w, 200, p, err)
}
func (h *Handler) invite(w http.ResponseWriter, r request) error {
	b, err := stringsBody(r.body, "email")
	if err != nil {
		return err
	}
	c, err := h.admin.ForSession(r.principal).CreateInvitation(r.Context(), r.scope, b["email"])
	if err != nil {
		return err
	}
	respond(w, 201, map[string]any{"user_id": c.UserID, "verification_url": gateway.InvitationURL(h.origin, r.scope.ProjectID(), c.Token), "expires_at": c.ExpiresAt.UTC()})
	return nil
}
func (h *Handler) completeInvitation(w http.ResponseWriter, r request) error {
	b, err := stringsBody(r.body, "token", "password")
	if err != nil {
		return err
	}
	return done(w, h.auth.CompleteInvitation(r.Context(), r.PathValue("project_id"), b["token"], b["password"]))
}
func (h *Handler) disable(w http.ResponseWriter, r request) error {
	if err := emptyBody(r.body); err != nil {
		return err
	}
	return done(w, h.admin.ForSession(r.principal).DisableUser(r.Context(), r.scope, r.PathValue("user_id")))
}
func (h *Handler) revokeSession(w http.ResponseWriter, r request) error {
	if err := emptyBody(r.body); err != nil {
		return err
	}
	return done(w, h.admin.ForSession(r.principal).RevokeSession(r.Context(), r.scope, r.PathValue("session_id")))
}
func (h *Handler) role(grant bool) endpoint {
	return func(w http.ResponseWriter, r request) error {
		b, err := stringsBody(r.body, "principal_type", "principal_id", "role_name")
		if err != nil {
			return err
		}
		writer := h.admin.ForSession(r.principal)
		op := writer.RevokeRole
		if grant {
			op = writer.GrantRole
		}
		return done(w, op(r.Context(), r.scope, identity.PrincipalType(b["principal_type"]), b["principal_id"], b["role_name"]))
	}
}
func (h *Handler) policies(w http.ResponseWriter, r request) error {
	p, err := h.admin.ListPolicies(r.Context(), r.scope, r.PathValue("id"), r.PathValue("action"))
	return send(w, 200, p, err)
}
func (h *Handler) replacePolicy(w http.ResponseWriter, r request) error {
	obj, err := gateway.Object(r.body, "expected_version", "rules")
	if err != nil {
		return err
	}
	var version *int64
	var raw []json.RawMessage
	if json.Unmarshal(obj["expected_version"], &version) != nil || version == nil || json.Unmarshal(obj["rules"], &raw) != nil || raw == nil {
		return database.ErrInvalid
	}
	rules := make([]admin.PolicyRule, 0, len(raw))
	for _, item := range raw {
		fields, err := gateway.Object(item, "effect", "expression")
		if err != nil {
			return err
		}
		var rule admin.PolicyRule
		if json.Unmarshal(fields["effect"], &rule.Effect) != nil {
			return database.ErrInvalid
		}
		rule.Expression = fields["expression"]
		rules = append(rules, rule)
	}
	p, err := h.admin.ReplaceSessionPolicy(r.Context(), r.principal, r.scope, r.PathValue("id"), r.PathValue("action"), *version, rules)
	return send(w, 200, p, err)
}
func (h *Handler) preview(w http.ResponseWriter, r request) error {
	obj, err := gateway.Object(r.body, "expression", "sample_data")
	if err != nil {
		return err
	}
	data, err := gateway.Object(obj["sample_data"])
	if err != nil {
		return err
	}
	allowed, err := h.admin.PreviewPolicy(r.Context(), r.scope, r.PathValue("id"), r.PathValue("action"), obj["expression"], data)
	return send(w, 200, map[string]bool{"matches": allowed}, err)
}
func sendAdminPage[T any, P comparable](w http.ResponseWriter, r request, h *Handler, operation string, fetch func(P, int) (admin.Page[T, P], error)) error {
	params, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil {
		return database.ErrInvalid
	}
	var limit *int64
	var cursor *string
	for key, vals := range params {
		if len(vals) != 1 || vals[0] == "" {
			return database.ErrInvalid
		}
		switch key {
		case "limit":
			n, err := strconv.ParseUint(vals[0], 10, 63)
			if err != nil {
				return database.ErrInvalid
			}
			v := int64(n)
			limit = &v
		case "cursor":
			cursor = &vals[0]
		default:
			return database.ErrInvalid
		}
	}
	q, err := gateway.AdminQuery(r.principal, r.PathValue("project_id"), operation, limit)
	if err != nil {
		return err
	}
	rows, err := gateway.FetchAdminPage(h.cursors, q, cursor, fetch)
	return send(w, 200, rows, err)
}
func (h *Handler) listProjects(w http.ResponseWriter, r request) error {
	return sendAdminPage(w, r, h, "projects", func(a projects.PagePosition, n int) (admin.Page[projects.Project, projects.PagePosition], error) {
		return gateway.ProjectPage(h.admin.ListProjects(r.Context(), r.principal, a, n))
	})
}
func (h *Handler) listUsers(w http.ResponseWriter, r request) error {
	return sendAdminPage(w, r, h, "users", func(a string, n int) (admin.Page[admin.ProjectUser, string], error) {
		return h.admin.ListUsers(r.Context(), r.scope, a, n)
	})
}
func (h *Handler) listSessions(w http.ResponseWriter, r request) error {
	return sendAdminPage(w, r, h, "sessions", func(a string, n int) (admin.Page[admin.ProjectSession, string], error) {
		return h.admin.ListSessions(r.Context(), r.scope, a, n)
	})
}
func (h *Handler) listMemberships(w http.ResponseWriter, r request) error {
	return sendAdminPage(w, r, h, "memberships", func(a admin.MembershipPosition, n int) (admin.Page[admin.Membership, admin.MembershipPosition], error) {
		return h.admin.ListMemberships(r.Context(), r.scope, a, n)
	})
}
func (h *Handler) projectAudit(w http.ResponseWriter, r request) error {
	return sendAdminPage(w, r, h, "project-audit", func(a audit.Position, n int) (admin.Page[admin.AuditEvent, audit.Position], error) {
		return h.admin.ListProjectAudit(r.Context(), r.scope, a, n)
	})
}
func (h *Handler) platformAudit(w http.ResponseWriter, r request) error {
	return sendAdminPage(w, r, h, "platform-audit", func(a audit.Position, n int) (admin.Page[admin.AuditEvent, audit.Position], error) {
		return h.admin.ListPlatformAudit(r.Context(), r.platform, a, n)
	})
}
