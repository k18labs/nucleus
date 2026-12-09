package realtime

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/k18labs/nucleus/internal/auth"
	appconfig "github.com/k18labs/nucleus/internal/config"
	"github.com/k18labs/nucleus/internal/database"
	"github.com/k18labs/nucleus/internal/identity"
	"github.com/k18labs/nucleus/internal/outbox"
	"github.com/k18labs/nucleus/internal/policy"
	"github.com/k18labs/nucleus/internal/projects"
)

type Config struct {
	MaxConnections, MaxSubscriptionsPerConnection, QueueEvents, MaxFrameBytes, ReplayPageSize int
	PollInterval, Retention, TicketCleanupInterval, IdentityCheckInterval                     time.Duration
}

func DefaultConfig() Config {
	return Config{256, 8, 64, 16 << 10, 100, 250 * time.Millisecond, 7 * 24 * time.Hour, time.Minute, 5 * time.Second}
}
func ConfigFrom(c appconfig.RealtimeConfig) Config {
	return Config{MaxConnections: c.MaxConnections, MaxSubscriptionsPerConnection: c.MaxSubscriptionsPerConnection, QueueEvents: c.QueueEvents, MaxFrameBytes: c.MaxFrameBytes, ReplayPageSize: c.ReplayPageSize, PollInterval: c.PollInterval, Retention: c.Retention, TicketCleanupInterval: c.TicketCleanupInterval, IdentityCheckInterval: c.IdentityCheckInterval}
}
func (c Config) valid() bool {
	return c.MaxConnections > 0 && c.MaxSubscriptionsPerConnection > 0 && c.QueueEvents > 0 && c.MaxFrameBytes >= 256 && c.ReplayPageSize > 0 && c.ReplayPageSize <= outbox.MaxPageSize && c.PollInterval > 0 && c.Retention > 0 && c.TicketCleanupInterval > 0 && c.IdentityCheckInterval > 0
}

type Message struct {
	Type           string `json:"type"`
	SubscriptionID string `json:"subscription_id,omitempty"`
	EventID        string `json:"event_id,omitempty"`
	Sequence       int64  `json:"sequence,omitempty"`
	CollectionID   string `json:"collection_id,omitempty"`
	ResourceID     string `json:"resource_id,omitempty"`
	Version        int64  `json:"version,omitempty"`
}
type Stats struct {
	Connections        int
	Subscriptions      int
	QueuedEvents       int
	DroppedConnections uint64
	PollLag            time.Duration
}
type authHub interface {
	ValidateAccess(context.Context, string) (auth.AuthenticatedPrincipal, error)
	ResolveProjectScope(context.Context, auth.AuthenticatedPrincipal, string) (identity.ProjectScope, error)
}
type Hub struct {
	mu       sync.Mutex
	auth     authHub
	db       *database.Service
	events   outbox.Repository
	projects projects.Repository
	tickets  *Tickets
	cfg      Config
	logger   *slog.Logger
	conns    map[*Connection]struct{}
	closed   bool
	drops    uint64
	pollLag  time.Duration
}
type Connection struct {
	mu       sync.Mutex
	hub      *Hub
	id       ConnectionIdentity
	messages chan Message
	subs     map[string]*subscription
	closed   bool
}
type subscription struct {
	id, collection string
	filter         *policy.Expression
	after          int64
	lastSent       int64
	ack            int64
	ackEventID     string
	sent           map[string]int64
	sentOrder      []string
}

func NewHub(a authHub, db *database.Service, events outbox.Repository, projectRepo projects.Repository, tickets *Tickets, cfg Config, logger *slog.Logger) (*Hub, error) {
	if a == nil || db == nil || events == nil || projectRepo == nil || tickets == nil || !cfg.valid() {
		return nil, fmt.Errorf("create realtime hub: invalid dependency or configuration")
	}
	if logger == nil {
		logger = slog.Default()
	}
	return &Hub{auth: a, db: db, events: events, projects: projectRepo, tickets: tickets, cfg: cfg, logger: logger, conns: map[*Connection]struct{}{}}, nil
}
func (h *Hub) Open(ctx context.Context, id ConnectionIdentity) (*Connection, error) {
	if !id.Valid() {
		return nil, ErrInvalidTicket
	}
	scope, err := h.currentScope(ctx, id)
	if err != nil {
		return nil, err
	}
	id.scope = scope
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.closed || len(h.conns) >= h.cfg.MaxConnections {
		return nil, ErrTicketLimit
	}
	c := &Connection{hub: h, id: id, messages: make(chan Message, h.cfg.QueueEvents), subs: map[string]*subscription{}}
	h.conns[c] = struct{}{}
	return c, nil
}
func (h *Hub) currentScope(ctx context.Context, id ConnectionIdentity) (identity.ProjectScope, error) {
	p, err := h.auth.ValidateAccess(ctx, id.accessToken)
	if err != nil {
		if errors.Is(err, auth.ErrInvalidCredentials) {
			return identity.ProjectScope{}, ErrInvalidTicket
		}
		return identity.ProjectScope{}, fmt.Errorf("revalidate realtime access: %w", err)
	}
	if p.SessionID() != id.principal.SessionID() || p.Principal() != id.principal.Principal() {
		return identity.ProjectScope{}, ErrInvalidTicket
	}
	s, err := h.auth.ResolveProjectScope(ctx, p, id.scope.ProjectID())
	if err != nil {
		if errors.Is(err, auth.ErrInvalidCredentials) || errors.Is(err, auth.ErrProjectAccessDenied) {
			return identity.ProjectScope{}, ErrInvalidTicket
		}
		return identity.ProjectScope{}, fmt.Errorf("revalidate realtime project membership: %w", err)
	}
	if !s.Valid() || s.ProjectID() != id.scope.ProjectID() || s.Principal() != id.scope.Principal() {
		return identity.ProjectScope{}, ErrInvalidTicket
	}
	return s, nil
}
func (c *Connection) Messages() <-chan Message { return c.messages }
func (c *Connection) identitySnapshot() ConnectionIdentity {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.id
}
func validID(s string) bool { return len(s) > 0 && len(s) <= 128 }
func (c *Connection) Subscribe(ctx context.Context, id, collection, cursor string, filter *policy.Expression) error {
	if cursor == "" {
		return c.SubscribeCursor(ctx, id, collection, nil, filter)
	}
	return c.SubscribeCursor(ctx, id, collection, &cursor, filter)
}

// SubscribeCursor distinguishes an omitted cursor from an explicit empty
// watermark. An omitted cursor starts after the latest outbox event, while an
// empty cursor resumes at sequence zero and replays all retained events.
func (c *Connection) SubscribeCursor(ctx context.Context, id, collection string, cursor *string, filter *policy.Expression) error {
	if !validID(id) || !validID(collection) || (cursor != nil && len(*cursor) > 64) {
		return outbox.ErrInvalid
	}
	scope, err := c.hub.currentScope(ctx, c.identitySnapshot())
	if err != nil {
		return err
	}
	if _, _, _, _, err := c.hub.db.ListRecords(ctx, scope, collection, filter, time.Time{}, "", 1); err != nil {
		return err
	}
	latest, hasLatest, err := c.hub.events.Latest(ctx, scope)
	if err != nil {
		return err
	}
	after := int64(0)
	watermark := Message{Type: "subscribed", SubscriptionID: id}
	if cursor != nil {
		if *cursor != "" {
			seq, e := c.hub.events.FindSequence(ctx, scope, *cursor)
			if e == nil {
				after = seq
			} else {
				watermark = Message{Type: "resync_required", SubscriptionID: id}
				if hasLatest {
					after = latest.Sequence
					watermark.EventID = latest.EventID
					watermark.Sequence = latest.Sequence
				}
			}
		}
	} else if hasLatest {
		after = latest.Sequence
		watermark.EventID = latest.EventID
		watermark.Sequence = latest.Sequence
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return errors.New("connection closed")
	}
	if _, ok := c.subs[id]; ok {
		return outbox.ErrInvalid
	}
	if len(c.subs) >= c.hub.cfg.MaxSubscriptionsPerConnection {
		return ErrTicketLimit
	}
	c.subs[id] = &subscription{id: id, collection: collection, filter: filter, after: after, lastSent: after, ack: after, sent: make(map[string]int64)}
	select {
	case c.messages <- watermark:
		return nil
	default:
		delete(c.subs, id)
		go c.hub.drop(c)
		return ErrTicketLimit
	}
}
func (c *Connection) Unsubscribe(id string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if _, ok := c.subs[id]; !ok {
		return outbox.ErrNotFound
	}
	delete(c.subs, id)
	return nil
}
func (c *Connection) Ack(id, eventID string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	s := c.subs[id]
	if s == nil {
		return outbox.ErrNotFound
	}
	seq, delivered := s.sent[eventID]
	if !delivered {
		if eventID == s.ackEventID {
			return nil
		}
		return outbox.ErrInvalid
	}
	if seq < s.ack || seq > s.lastSent {
		return outbox.ErrInvalid
	}
	s.ack = seq
	s.ackEventID = eventID
	for id, sentSeq := range s.sent {
		if sentSeq <= seq {
			delete(s.sent, id)
		}
	}
	kept := s.sentOrder[:0]
	for _, sentID := range s.sentOrder {
		if _, ok := s.sent[sentID]; ok {
			kept = append(kept, sentID)
		}
	}
	s.sentOrder = kept
	return nil
}
func (c *Connection) Close() { c.hub.closeConnection(c, false) }
func (h *Hub) drop(c *Connection) {
	h.closeConnection(c, true)
}
func (h *Hub) closeConnection(c *Connection, dropped bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return
	}
	c.closed = true
	delete(h.conns, c)
	if dropped {
		h.drops++
	}
	close(c.messages)
}
func (h *Hub) Stats() Stats {
	h.mu.Lock()
	defer h.mu.Unlock()
	s := Stats{Connections: len(h.conns), DroppedConnections: h.drops, PollLag: h.pollLag}
	for c := range h.conns {
		c.mu.Lock()
		s.Subscriptions += len(c.subs)
		s.QueuedEvents += len(c.messages)
		c.mu.Unlock()
	}
	return s
}
func (h *Hub) Run(ctx context.Context) error {
	poll := time.NewTicker(h.cfg.PollInterval)
	cleanup := time.NewTicker(h.cfg.TicketCleanupInterval)
	identityTick := time.NewTicker(h.cfg.IdentityCheckInterval)
	retention := time.NewTicker(h.cfg.Retention / 24)
	defer poll.Stop()
	defer cleanup.Stop()
	defer identityTick.Stop()
	defer retention.Stop()
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-poll.C:
			if err := h.poll(ctx); err != nil {
				h.logger.Error("realtime poll failed", "error", err)
			}
		case <-cleanup.C:
			h.tickets.Cleanup(time.Now())
		case <-identityTick.C:
			h.checkIdentities(ctx)
		case <-retention.C:
			h.prune(ctx)
		}
	}
}
func (h *Hub) poll(ctx context.Context) error {
	h.mu.Lock()
	conns := make([]*Connection, 0, len(h.conns))
	for c := range h.conns {
		conns = append(conns, c)
	}
	h.mu.Unlock()
	type target struct {
		conn *Connection
		sub  *subscription
	}
	byProject := make(map[string][]target)
	for _, c := range conns {
		c.mu.Lock()
		for _, s := range c.subs {
			byProject[c.id.scope.ProjectID()] = append(byProject[c.id.scope.ProjectID()], target{c, s})
		}
		c.mu.Unlock()
	}
	var latestLag time.Duration
	for projectID, targets := range byProject {
		serviceScope, err := identity.NewServiceScope("realtime-poller", projectID)
		if err != nil {
			continue
		}
		minAfter := targets[0].sub.after
		for _, t := range targets[1:] {
			if t.sub.after < minAfter {
				minAfter = t.sub.after
			}
		}
		events, err := h.events.ListAfter(ctx, serviceScope, minAfter, h.cfg.ReplayPageSize)
		if err != nil {
			continue
		}
		blocked := make(map[*subscription]bool, len(targets))
		for _, ev := range events {
			lag := time.Since(ev.CreatedAt)
			if lag < 0 {
				lag = 0
			}
			if lag > latestLag {
				latestLag = lag
			}
			for _, t := range targets {
				c, s := t.conn, t.sub
				if blocked[s] {
					continue
				}
				c.mu.Lock()
				live := c.subs[s.id] == s && !c.closed
				alreadyAdvanced := ev.Sequence <= s.after
				c.mu.Unlock()
				if !live || alreadyAdvanced {
					continue
				}
				scope, err := h.currentScope(ctx, c.identitySnapshot())
				if err != nil {
					if errors.Is(err, ErrInvalidTicket) {
						h.drop(c)
					} else {
						blocked[s] = true
					}
					continue
				}
				c.mu.Lock()
				c.id.scope = scope
				c.mu.Unlock()
				if ev.CollectionID == s.collection {
					if ev.Type == outbox.EventRecordDeleted && s.filter != nil {
						// A filter depends on the deleted row, so its match cannot be
						// proven. Recheck list access and ask the client to resnapshot.
						if _, _, _, _, e := h.db.ListRecords(ctx, scope, s.collection, s.filter, time.Time{}, "", 1); e == nil {
							m := Message{Type: "resync_required", SubscriptionID: s.id, EventID: ev.EventID, Sequence: ev.Sequence}
							c.mu.Lock()
							select {
							case c.messages <- m:
								h.markSentLocked(s, ev.EventID, ev.Sequence)
							default:
								c.mu.Unlock()
								h.overflow(c, s.id, ev)
								continue
							}
							c.mu.Unlock()
						} else if errors.Is(e, database.ErrDenied) || errors.Is(e, database.ErrNotFound) {
							h.stopSubscription(c, s, ev)
						} else {
							blocked[s] = true
						}
					} else {
						ok, e := h.db.AuthorizeRecordEvent(ctx, scope, ev.CollectionID, ev.ResourceID, string(ev.Type), s.filter)
						if errors.Is(e, database.ErrDenied) {
							h.stopSubscription(c, s, ev)
						} else if e != nil && !errors.Is(e, database.ErrNotFound) {
							blocked[s] = true
						} else if e == nil && ok {
							m := Message{Type: string(ev.Type), SubscriptionID: s.id, EventID: ev.EventID, Sequence: ev.Sequence, CollectionID: ev.CollectionID, ResourceID: ev.ResourceID, Version: ev.Version}
							c.mu.Lock()
							select {
							case c.messages <- m:
								h.markSentLocked(s, ev.EventID, ev.Sequence)
							default:
								c.mu.Unlock()
								h.overflow(c, s.id, ev)
								continue
							}
							c.mu.Unlock()
						}
					}
				}
				if blocked[s] {
					continue
				}
				c.mu.Lock()
				if ev.Sequence > s.after {
					s.after = ev.Sequence
				}
				c.mu.Unlock()
			}
		}
	}
	h.mu.Lock()
	h.pollLag = latestLag
	h.mu.Unlock()
	return nil
}
func (h *Hub) stopSubscription(c *Connection, s *subscription, ev outbox.Event) {
	c.mu.Lock()
	if c.closed || c.subs[s.id] != s {
		c.mu.Unlock()
		return
	}
	select {
	case c.messages <- Message{Type: "error", SubscriptionID: s.id}:
		delete(c.subs, s.id)
		c.mu.Unlock()
	default:
		c.mu.Unlock()
		h.overflow(c, s.id, ev)
	}
}
func (h *Hub) markSentLocked(s *subscription, eventID string, sequence int64) {
	if _, exists := s.sent[eventID]; !exists {
		s.sentOrder = append(s.sentOrder, eventID)
	}
	s.sent[eventID] = sequence
	s.lastSent = sequence
	// ACK bookkeeping stays bounded even if a client never acknowledges.
	// An ACK older than this retained window is rejected and the client can resync.
	for len(s.sentOrder) > outbox.MaxPageSize {
		oldest := s.sentOrder[0]
		s.sentOrder = s.sentOrder[1:]
		delete(s.sent, oldest)
	}
}
func (h *Hub) overflow(c *Connection, id string, ev outbox.Event) {
	c.mu.Lock()
	select {
	case <-c.messages:
	default:
	}
	select {
	case c.messages <- Message{Type: "resync_required", SubscriptionID: id, EventID: ev.EventID, Sequence: ev.Sequence}:
	default:
	}
	c.mu.Unlock()
	h.drop(c)
}
func (h *Hub) checkIdentities(ctx context.Context) {
	h.mu.Lock()
	cs := make([]*Connection, 0, len(h.conns))
	for c := range h.conns {
		cs = append(cs, c)
	}
	h.mu.Unlock()
	for _, c := range cs {
		scope, err := h.currentScope(ctx, c.identitySnapshot())
		if err != nil {
			if errors.Is(err, ErrInvalidTicket) {
				h.drop(c)
			}
		} else {
			c.mu.Lock()
			c.id.scope = scope
			c.mu.Unlock()
		}
	}
}
func (h *Hub) prune(ctx context.Context) {
	after := ""
	for {
		ids, err := h.projects.ListIDs(ctx, after, 100)
		if err != nil {
			return
		}
		if len(ids) == 0 {
			return
		}
		for _, id := range ids {
			scope, err := identity.NewServiceScope("realtime-retention", id)
			if err == nil {
				_, _ = h.events.Prune(ctx, scope, time.Now().Add(-h.cfg.Retention), outbox.MaxPruneBatch)
			}
		}
		after = ids[len(ids)-1]
		if len(ids) < 100 {
			return
		}
	}
}
func (h *Hub) Close(ctx context.Context) error {
	h.mu.Lock()
	h.closed = true
	cs := make([]*Connection, 0, len(h.conns))
	for c := range h.conns {
		cs = append(cs, c)
	}
	h.mu.Unlock()
	for _, c := range cs {
		select {
		case <-ctx.Done():
			return ctx.Err()
		default:
			h.closeConnection(c, false)
		}
	}
	return nil
}
