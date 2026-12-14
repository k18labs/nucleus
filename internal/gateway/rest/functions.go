package rest

import (
	"encoding/json"
	"net/http"

	"github.com/k18labs/nucleus/internal/database"
	"github.com/k18labs/nucleus/internal/gateway"
)

func (h *Handler) functionRoutes() {
	if h.functions == nil {
		return
	}
	h.route("GET", base+"/functions", true, h.listFunctions)
	h.route("GET", base+"/functions/{function_id}/revisions", true, h.listFunctionRevisions)
	stepUp := func(w http.ResponseWriter, r request, call endpoint) error {
		if err := h.auth.RequireRecentPassword(r.Context(), r.principal); err != nil {
			return err
		}
		return call(w, r)
	}
	h.register("POST", base+"/functions", projectRoute, func(w http.ResponseWriter, r request) error { return stepUp(w, r, h.createFunction) })
	h.register("POST", base+"/functions/{function_id}/revisions", projectRoute, func(w http.ResponseWriter, r request) error { return stepUp(w, r, h.addFunctionRevision) })
	h.register("POST", base+"/functions/{function_id}/activate", projectRoute, func(w http.ResponseWriter, r request) error { return stepUp(w, r, h.activateFunctionRevision) })
}

func (h *Handler) listFunctions(w http.ResponseWriter, r request) error {
	p, err := h.page(r, false)
	if err != nil {
		return err
	}
	items, err := h.functions.List(r.Context(), r.scope, p.Query.Limit)
	if err != nil {
		return err
	}
	respond(w, http.StatusOK, map[string]any{"items": items})
	return nil
}

func (h *Handler) listFunctionRevisions(w http.ResponseWriter, r request) error {
	p, err := h.page(r, false)
	if err != nil {
		return err
	}
	items, err := h.functions.ListRevisions(r.Context(), r.scope, r.PathValue("function_id"), p.Query.Limit)
	if err != nil {
		return err
	}
	respond(w, http.StatusOK, map[string]any{"items": items})
	return nil
}

func (h *Handler) createFunction(w http.ResponseWriter, r request) error {
	fields, err := gateway.Object(r.body, "name", "artifact", "manifest")
	if err != nil {
		return err
	}
	var name string
	var artifact []byte
	if json.Unmarshal(fields["name"], &name) != nil || json.Unmarshal(fields["artifact"], &artifact) != nil {
		return database.ErrInvalid
	}
	item, err := h.functions.Create(r.Context(), r.principal, r.scope, name, artifact, fields["manifest"])
	if err != nil {
		return err
	}
	respond(w, http.StatusCreated, item)
	return nil
}

func (h *Handler) addFunctionRevision(w http.ResponseWriter, r request) error {
	fields, err := gateway.Object(r.body, "artifact", "manifest")
	if err != nil {
		return err
	}
	var artifact []byte
	if json.Unmarshal(fields["artifact"], &artifact) != nil {
		return database.ErrInvalid
	}
	item, err := h.functions.AddRevision(r.Context(), r.principal, r.scope, r.PathValue("function_id"), artifact, fields["manifest"])
	if err != nil {
		return err
	}
	respond(w, http.StatusCreated, item)
	return nil
}

func (h *Handler) activateFunctionRevision(w http.ResponseWriter, r request) error {
	fields, err := gateway.Object(r.body, "revision_id")
	if err != nil {
		return err
	}
	var revisionID string
	if json.Unmarshal(fields["revision_id"], &revisionID) != nil {
		return database.ErrInvalid
	}
	item, err := h.functions.SetActive(r.Context(), r.principal, r.scope, r.PathValue("function_id"), revisionID)
	if err != nil {
		return err
	}
	respond(w, http.StatusOK, item)
	return nil
}
