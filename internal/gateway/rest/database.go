package rest

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/k18labs/nucleus/internal/database"
	"github.com/k18labs/nucleus/internal/gateway"
	"github.com/k18labs/nucleus/internal/policy"
)

func (h *Handler) createCollection(w http.ResponseWriter, r request) error {
	fields, err := object(r.body, "name", "schema")
	if err != nil {
		return err
	}
	var name string
	if json.Unmarshal(fields["name"], &name) != nil {
		return database.ErrInvalid
	}
	schema, err := database.DecodeCollectionSchema(fields["schema"])
	if err != nil {
		return err
	}
	c, err := h.data.CreateCollection(r.Context(), r.scope, name, schema)
	if err != nil {
		return err
	}
	respond(w, 201, c)
	return nil
}

func recordData(body []byte) (map[string]json.RawMessage, error) {
	fields, err := object(body, "data")
	if err != nil {
		return nil, err
	}
	return object(fields["data"])
}

func (h *Handler) createRecord(w http.ResponseWriter, r request) error {
	data, err := recordData(r.body)
	if err != nil {
		return err
	}
	row, err := h.data.CreateRecord(r.Context(), r.scope, r.PathValue("id"), data)
	if err != nil {
		return err
	}
	return sendRecord(w, 201, row)
}

func (h *Handler) getRecord(w http.ResponseWriter, r request) error {
	row, err := h.data.GetRecord(r.Context(), r.scope, r.PathValue("id"), r.PathValue("record_id"))
	if err != nil {
		return err
	}
	return sendRecord(w, 200, row)
}

func sendRecord(w http.ResponseWriter, status int, row database.Record) error {
	w.Header().Set("ETag", strconv.Quote(strconv.FormatInt(row.Version, 10)))
	respond(w, status, row)
	return nil
}

func expectedVersion(h http.Header) (int64, error) {
	values := h.Values("If-Match")
	if len(values) != 1 {
		return 0, database.ErrInvalid
	}
	raw := strings.Trim(values[0], " \t")
	if len(raw) < 3 || raw[0] != '"' || raw[len(raw)-1] != '"' {
		return 0, database.ErrInvalid
	}
	digits := raw[1 : len(raw)-1]
	if digits[0] < '1' || digits[0] > '9' {
		return 0, database.ErrInvalid
	}
	v, err := strconv.ParseInt(digits, 10, 64)
	if err != nil {
		return 0, database.ErrInvalid
	}
	return v, nil
}

func (h *Handler) updateRecord(w http.ResponseWriter, r request) error {
	version, err := expectedVersion(r.Header)
	if err != nil {
		return err
	}
	data, err := recordData(r.body)
	if err != nil {
		return err
	}
	row, err := h.data.UpdateRecord(r.Context(), r.scope, r.PathValue("id"), r.PathValue("record_id"), version, data)
	if err != nil {
		return err
	}
	return sendRecord(w, 200, row)
}

func (h *Handler) deleteRecord(w http.ResponseWriter, r request) error {
	version, err := expectedVersion(r.Header)
	if err != nil {
		return err
	}
	if err := h.data.DeleteRecord(r.Context(), r.scope, r.PathValue("id"), r.PathValue("record_id"), version); err != nil {
		return err
	}
	w.WriteHeader(204)
	return nil
}

type pageRequest struct {
	query  gateway.PageQuery
	filter *policy.Expression
	after  time.Time
	id     string
}

func (h *Handler) page(r request, records bool) (pageRequest, error) {
	var p pageRequest
	enc := base64.RawURLEncoding.Strict()
	if len(r.URL.RawQuery) > enc.EncodedLen(policy.MaxPolicyBytes)+gateway.MaxCursorBytes+128 {
		return p, database.ErrInvalid
	}
	params, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil {
		return p, database.ErrInvalid
	}
	for name, values := range params {
		if len(values) != 1 || values[0] == "" || (name != "limit" && name != "cursor" && !(records && name == "filter")) {
			return p, database.ErrInvalid
		}
	}
	limit := 50
	if v := params.Get("limit"); v != "" {
		n, err := strconv.ParseUint(v, 10, 63)
		if err != nil || n == 0 {
			return p, database.ErrInvalid
		}
		limit = int(min(n, database.MaxListLimit))
	}
	var raw []byte
	if v := params.Get("filter"); v != "" {
		if len(v) > enc.EncodedLen(policy.MaxPolicyBytes) || strings.ContainsAny(v, "\r\n") {
			return p, database.ErrInvalid
		}
		raw, err = enc.DecodeString(v)
		if err != nil {
			return p, database.ErrInvalid
		}
		expr, err := policy.DecodeUnbound(raw)
		if err != nil {
			return p, database.ErrInvalid
		}
		p.filter = &expr
	}
	sum := sha256.Sum256(raw)
	principal := r.scope.Principal()
	p.query = gateway.PageQuery{
		Project:    r.scope.ProjectID(),
		Principal:  string(principal.Type()) + "/" + principal.ID(),
		Path:       r.URL.EscapedPath(),
		FilterHash: hex.EncodeToString(sum[:]),
		Limit:      limit,
	}
	if token := params.Get("cursor"); token != "" {
		p.after, p.id, err = h.cursors.Decode(token, p.query, time.Now())
		if err != nil {
			return p, database.ErrInvalid
		}
	}
	return p, nil
}

func (h *Handler) listCollections(w http.ResponseWriter, r request) error {
	p, err := h.page(r, false)
	if err != nil {
		return err
	}
	items, at, id, more, err := h.data.ListCollectionsPage(r.Context(), r.scope, p.after, p.id, p.query.Limit)
	if err != nil {
		return err
	}
	return h.sendPage(w, p, items, at, id, more)
}

func (h *Handler) listRecords(w http.ResponseWriter, r request) error {
	p, err := h.page(r, true)
	if err != nil {
		return err
	}
	items, at, id, more, err := h.data.ListRecords(r.Context(), r.scope, r.PathValue("id"), p.filter, p.after, p.id, p.query.Limit)
	if err != nil {
		return err
	}
	return h.sendPage(w, p, items, at, id, more)
}

func (h *Handler) sendPage(w http.ResponseWriter, p pageRequest, items any, at time.Time, id string, more bool) error {
	var next *string
	if more {
		token, err := h.cursors.Encode(p.query, at, id, time.Now())
		if err != nil {
			return err
		}
		next = &token
	}
	respond(w, 200, map[string]any{"items": items, "next_cursor": next})
	return nil
}
