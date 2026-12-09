package rest

import (
	"net/http"

	"github.com/k18labs/nucleus/internal/auth"
	"github.com/k18labs/nucleus/internal/database"
	"github.com/k18labs/nucleus/internal/gateway"
	"github.com/k18labs/nucleus/internal/realtime"
)

func (h *Handler) realtimeTicket(w http.ResponseWriter, r request) error {
	if h.tickets == nil {
		return database.ErrUnavailable
	}
	if err := emptyBody(r.body); err != nil {
		return err
	}
	ticket, err := h.tickets.Issue(r.Context(), r.token, r.PathValue("project_id"))
	if err != nil {
		if err == realtime.ErrTicketLimit {
			return gateway.ErrCredentialLimit
		}
		if err == realtime.ErrInvalidTicket || err == auth.ErrInvalidCredentials || err == auth.ErrProjectAccessDenied {
			return auth.ErrInvalidCredentials
		}
		return err
	}
	w.Header().Set("Cache-Control", "no-store")
	respond(w, http.StatusCreated, ticket)
	return nil
}
