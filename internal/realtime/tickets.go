package realtime

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"sync"
	"time"

	"github.com/k18labs/nucleus/internal/auth"
	"github.com/k18labs/nucleus/internal/identity"
)

var (
	ErrInvalidTicket = errors.New("invalid realtime connection ticket")
	ErrTicketLimit   = errors.New("realtime connection ticket limit exceeded")
)

const ticketBytes = 32

type TicketConfig struct {
	TTL             time.Duration
	GlobalLimit     int
	PerSessionLimit int
}

type Ticket struct {
	Value     string    `json:"ticket"`
	ExpiresAt time.Time `json:"expires_at"`
}

func (Ticket) String() string   { return "realtime.Ticket{Value:[redacted]}" }
func (Ticket) GoString() string { return "realtime.Ticket{Value:[redacted]}" }

type accessValidator interface {
	ValidateAccess(context.Context, string) (auth.AuthenticatedPrincipal, error)
	ResolveProjectScope(context.Context, auth.AuthenticatedPrincipal, string) (identity.ProjectScope, error)
}

type ticketEntry struct {
	accessToken string
	sessionID   string
	principal   identity.Principal
	projectID   string
	expiresAt   time.Time
}

// ConnectionIdentity is created only after consuming a ticket and rechecking
// its access session and project membership. The access token is deliberately
// private and must never be formatted or logged.
type ConnectionIdentity struct {
	accessToken string
	principal   auth.AuthenticatedPrincipal
	scope       identity.ProjectScope
}

func (i ConnectionIdentity) ProjectScope() identity.ProjectScope { return i.scope }
func (i ConnectionIdentity) Principal() auth.AuthenticatedPrincipal {
	return i.principal
}
func (i ConnectionIdentity) Valid() bool {
	return i.accessToken != "" && i.scope.Valid() && i.principal.SessionID() != ""
}
func (i ConnectionIdentity) String() string {
	return fmt.Sprintf("realtime.ConnectionIdentity{session:%q, project:%q}", i.principal.SessionID(), i.scope.ProjectID())
}
func (i ConnectionIdentity) GoString() string { return i.String() }

type Tickets struct {
	mu      sync.Mutex
	entries map[[sha256.Size]byte]ticketEntry
	auth    accessValidator
	config  TicketConfig
	now     func() time.Time
	random  io.Reader
}

func (*Tickets) String() string   { return "realtime.Tickets{entries:[redacted]}" }
func (*Tickets) GoString() string { return "realtime.Tickets{entries:[redacted]}" }

func NewTickets(authService accessValidator, config TicketConfig) (*Tickets, error) {
	if authService == nil {
		return nil, fmt.Errorf("create realtime tickets: auth service is unavailable")
	}
	if config.TTL < time.Second || config.TTL > 60*time.Second {
		return nil, fmt.Errorf("create realtime tickets: TTL must be between 1s and 60s")
	}
	if config.GlobalLimit < 1 || config.GlobalLimit > 4096 {
		return nil, fmt.Errorf("create realtime tickets: global limit must be between 1 and 4096")
	}
	if config.PerSessionLimit < 1 || config.PerSessionLimit > 16 || config.PerSessionLimit > config.GlobalLimit {
		return nil, fmt.Errorf("create realtime tickets: per-session limit must be between 1 and 16 and no greater than global limit")
	}
	return &Tickets{
		entries: make(map[[sha256.Size]byte]ticketEntry),
		auth:    authService,
		config:  config,
		now:     time.Now,
		random:  rand.Reader,
	}, nil
}

func (t *Tickets) Issue(ctx context.Context, accessToken, projectID string) (Ticket, error) {
	if t == nil || t.auth == nil || accessToken == "" || projectID == "" {
		return Ticket{}, ErrInvalidTicket
	}
	principal, err := t.auth.ValidateAccess(ctx, accessToken)
	if err != nil {
		return Ticket{}, err
	}
	scope, err := t.auth.ResolveProjectScope(ctx, principal, projectID)
	if err != nil {
		return Ticket{}, err
	}
	if !scope.Valid() || scope.ProjectID() != projectID || scope.Principal() != principal.Principal() {
		return Ticket{}, ErrInvalidTicket
	}
	now := t.now().UTC()
	var raw [ticketBytes]byte
	if _, err := io.ReadFull(t.random, raw[:]); err != nil {
		return Ticket{}, fmt.Errorf("create realtime connection ticket: generate random token: %w", err)
	}
	value := base64.RawURLEncoding.EncodeToString(raw[:])
	digest := sha256.Sum256([]byte(value))
	expires := now.Add(t.config.TTL)
	entry := ticketEntry{
		accessToken: accessToken,
		sessionID:   principal.SessionID(),
		principal:   principal.Principal(),
		projectID:   projectID,
		expiresAt:   expires,
	}

	t.mu.Lock()
	defer t.mu.Unlock()
	t.cleanupLocked(now)
	if len(t.entries) >= t.config.GlobalLimit {
		return Ticket{}, ErrTicketLimit
	}
	sessionCount := 0
	for _, issued := range t.entries {
		if issued.sessionID == entry.sessionID {
			sessionCount++
		}
	}
	if sessionCount >= t.config.PerSessionLimit {
		return Ticket{}, ErrTicketLimit
	}
	if _, exists := t.entries[digest]; exists {
		// A cryptographic collision is extraordinarily unlikely, but never
		// overwrite a live ticket if the random source repeats bytes.
		return Ticket{}, fmt.Errorf("create realtime connection ticket: random token collision")
	}
	t.entries[digest] = entry
	return Ticket{Value: value, ExpiresAt: expires}, nil
}

func (t *Tickets) Consume(ctx context.Context, raw string) (ConnectionIdentity, error) {
	if t == nil || t.auth == nil || !canonicalTicket(raw) {
		return ConnectionIdentity{}, ErrInvalidTicket
	}
	digest := sha256.Sum256([]byte(raw))
	now := t.now().UTC()
	t.mu.Lock()
	entry, ok := t.entries[digest]
	if ok {
		delete(t.entries, digest)
	}
	t.mu.Unlock()
	if !ok || !entry.expiresAt.After(now) {
		return ConnectionIdentity{}, ErrInvalidTicket
	}

	principal, err := t.auth.ValidateAccess(ctx, entry.accessToken)
	if errors.Is(err, auth.ErrInvalidCredentials) {
		return ConnectionIdentity{}, ErrInvalidTicket
	}
	if err != nil {
		return ConnectionIdentity{}, fmt.Errorf("validate realtime connection ticket: %w", err)
	}
	if principal.SessionID() != entry.sessionID || principal.Principal() != entry.principal {
		return ConnectionIdentity{}, ErrInvalidTicket
	}
	scope, err := t.auth.ResolveProjectScope(ctx, principal, entry.projectID)
	if errors.Is(err, auth.ErrInvalidCredentials) || errors.Is(err, auth.ErrProjectAccessDenied) {
		return ConnectionIdentity{}, ErrInvalidTicket
	}
	if err != nil {
		return ConnectionIdentity{}, fmt.Errorf("resolve realtime ticket project: %w", err)
	}
	if !scope.Valid() || scope.ProjectID() != entry.projectID || scope.Principal() != entry.principal {
		return ConnectionIdentity{}, ErrInvalidTicket
	}
	return ConnectionIdentity{accessToken: entry.accessToken, principal: principal, scope: scope}, nil
}

func canonicalTicket(raw string) bool {
	if len(raw) != base64.RawURLEncoding.EncodedLen(ticketBytes) {
		return false
	}
	decoded, err := base64.RawURLEncoding.DecodeString(raw)
	return err == nil && len(decoded) == ticketBytes && base64.RawURLEncoding.EncodeToString(decoded) == raw
}

// Cleanup removes expired tickets and reports how many entries it deleted.
func (t *Tickets) Cleanup(now time.Time) int {
	if t == nil {
		return 0
	}
	if now.IsZero() {
		now = t.now()
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.cleanupLocked(now.UTC())
}

func (t *Tickets) cleanupLocked(now time.Time) int {
	removed := 0
	for digest, entry := range t.entries {
		if !entry.expiresAt.After(now) {
			delete(t.entries, digest)
			removed++
		}
	}
	return removed
}
