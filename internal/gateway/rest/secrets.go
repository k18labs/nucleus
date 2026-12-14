package rest

import (
	"encoding/json"
	"net/http"

	"github.com/k18labs/nucleus/internal/database"
	"github.com/k18labs/nucleus/internal/gateway"
)

func (h *Handler) secretRoutes() {
	if h.secrets == nil {
		return
	}
	h.route("GET", base+"/secrets", true, h.listSecrets)
	stepUp := func(w http.ResponseWriter, r request, call endpoint) error {
		if err := h.auth.RequireRecentPassword(r.Context(), r.principal); err != nil {
			return err
		}
		return call(w, r)
	}
	h.register("POST", base+"/secrets", projectRoute, func(w http.ResponseWriter, r request) error { return stepUp(w, r, h.createSecret) })
	h.register("PUT", base+"/secrets/{secret_id}/versions", projectRoute, func(w http.ResponseWriter, r request) error { return stepUp(w, r, h.addSecretVersion) })
	h.register("DELETE", base+"/secrets/{secret_id}", projectRoute, func(w http.ResponseWriter, r request) error { return stepUp(w, r, h.revokeSecret) })
}

func (h *Handler) listSecrets(w http.ResponseWriter, r request) error {
	p, err := h.page(r, false)
	if err != nil {
		return err
	}
	items, afterName, afterID, more, err := h.secrets.ListPage(r.Context(), r.scope, p.SortKey, p.ID, p.Query.Limit)
	if err != nil {
		return err
	}
	next, err := h.cursors.NextKey(p, afterName, afterID, more)
	if err != nil {
		return err
	}
	respond(w, http.StatusOK, map[string]any{"items": items, "next_cursor": next})
	return nil
}

func (h *Handler) createSecret(w http.ResponseWriter, r request) error {
	fields, err := gateway.Object(r.body, "name", "value")
	if err != nil {
		return err
	}
	var name, value string
	if json.Unmarshal(fields["name"], &name) != nil || json.Unmarshal(fields["value"], &value) != nil {
		return database.ErrInvalid
	}
	item, err := h.secrets.Create(r.Context(), r.principal, r.scope, name, []byte(value))
	if err != nil {
		return err
	}
	respond(w, http.StatusCreated, item)
	return nil
}

func (h *Handler) addSecretVersion(w http.ResponseWriter, r request) error {
	fields, err := gateway.Object(r.body, "value")
	if err != nil {
		return err
	}
	var value string
	if json.Unmarshal(fields["value"], &value) != nil {
		return database.ErrInvalid
	}
	item, err := h.secrets.AddVersion(r.Context(), r.principal, r.scope, r.PathValue("secret_id"), []byte(value))
	if err != nil {
		return err
	}
	respond(w, http.StatusOK, item)
	return nil
}

func (h *Handler) revokeSecret(w http.ResponseWriter, r request) error {
	if err := h.secrets.Revoke(r.Context(), r.principal, r.scope, r.PathValue("secret_id")); err != nil {
		return err
	}
	w.WriteHeader(http.StatusNoContent)
	return nil
}
