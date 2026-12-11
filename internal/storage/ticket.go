package storage

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/url"
	"strings"
	"time"

	"github.com/k18labs/nucleus/internal/identity"
)

const ticketLifetime = 5 * time.Minute
const maxTicketBytes = 4096

type downloadTicket struct {
	Project   string                 `json:"project"`
	Bucket    string                 `json:"bucket"`
	Object    string                 `json:"object"`
	Actor     string                 `json:"actor"`
	ActorType identity.PrincipalType `json:"actor_type"`
	Method    string                 `json:"method"`
	Expiry    int64                  `json:"expiry"`
}

func (s *Service) sign(ticket downloadTicket) (string, error) {
	payload, err := json.Marshal(ticket)
	if err != nil {
		return "", err
	}
	mac := hmac.New(sha256.New, s.key[:])
	mac.Write(payload)
	token := base64.RawURLEncoding.EncodeToString(payload) + "." + base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
	if len(token) > maxTicketBytes {
		return "", ErrInvalid
	}
	return token, nil
}

func (s *Service) verify(project, token string) (downloadTicket, error) {
	if len(token) > maxTicketBytes || strings.ContainsAny(token, "\r\n") {
		return downloadTicket{}, ErrDenied
	}
	msg, sig, ok := strings.Cut(token, ".")
	if !ok {
		return downloadTicket{}, ErrDenied
	}
	encoding := base64.RawURLEncoding.Strict()
	payload, err := encoding.DecodeString(msg)
	if err != nil {
		return downloadTicket{}, ErrDenied
	}
	provided, err := encoding.DecodeString(sig)
	if err != nil {
		return downloadTicket{}, ErrDenied
	}
	mac := hmac.New(sha256.New, s.key[:])
	mac.Write(payload)
	if !hmac.Equal(provided, mac.Sum(nil)) {
		return downloadTicket{}, ErrDenied
	}
	var ticket downloadTicket
	now := s.now()
	if json.Unmarshal(payload, &ticket) != nil || ticket.Project != project || ticket.Method != "GET" || ticket.Bucket == "" || ticket.Object == "" || ticket.Expiry <= now.Unix() || ticket.Expiry > now.Add(ticketLifetime).Unix() {
		return downloadTicket{}, ErrDenied
	}
	return ticket, nil
}

func (s *Service) CreateDownloadURL(ctx context.Context, scope identity.ProjectScope, bucket, id string) (string, error) {
	o, err := s.object(ctx, scope, "object.read", bucket, id)
	if err != nil {
		return "", err
	}
	actor := scope.Principal()
	token, err := s.sign(downloadTicket{Project: scope.ProjectID(), Bucket: o.BucketID, Object: o.ID, Actor: actor.ID(), ActorType: actor.Type(), Method: "GET", Expiry: s.now().Add(ticketLifetime).Unix()})
	if err != nil {
		return "", err
	}
	if err = s.auditRead(ctx, scope, o.ID, "object.download_url"); err != nil {
		return "", err
	}
	return s.origin + "/v1/projects/" + url.PathEscape(scope.ProjectID()) + "/storage/signed/" + token, nil
}

func (s *Service) GetSignedObject(ctx context.Context, project, token string) (Object, io.ReadCloser, error) {
	ticket, err := s.verify(project, token)
	if err != nil {
		return Object{}, nil, err
	}
	actor, err := identity.NewPrincipal(ticket.Actor, ticket.ActorType)
	if err != nil {
		return Object{}, nil, ErrDenied
	}
	// The capability carries only its issuance-time read grant. GetObject still
	// evaluates the live policy for this exact bucket and audits the signed actor.
	scope, err := identity.NewProjectScope(actor, project, "download-ticket", []string{"object.read"})
	if err != nil {
		return Object{}, nil, ErrDenied
	}
	return s.GetObject(ctx, scope, ticket.Bucket, ticket.Object)
}
