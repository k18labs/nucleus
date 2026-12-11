package realtime

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sort"
	"sync"
	"time"

	"github.com/k18labs/nucleus/internal/auth"
	appconfig "github.com/k18labs/nucleus/internal/config"
	"github.com/k18labs/nucleus/internal/database"
	"github.com/k18labs/nucleus/internal/identity"
	"github.com/k18labs/nucleus/internal/outbox"
	"github.com/k18labs/nucleus/internal/persistence/postgres"
	"github.com/k18labs/nucleus/internal/policy"
	"github.com/k18labs/nucleus/internal/projects"
)

type Config struct {
	MaxConnections, MaxSubscriptionsPerConnection, QueueEvents, MaxFrameBytes, ReplayPageSize int
	PollInterval, Retention, TicketCleanupInterval, IdentityCheckInterval                     time.Duration
}

func DefaultConfig() Config {
	return Config{256, 8, 64, 16 << 10, 100, 50 * time.Millisecond, 7 * 24 * time.Hour, time.Minute, 5 * time.Second}
}
func ConfigFrom(c appconfig.RealtimeConfig) Config {
	return Config{MaxConnections: c.MaxConnections, MaxSubscriptionsPerConnection: c.MaxSubscriptionsPerConnection, QueueEvents: c.QueueEvents, MaxFrameBytes: c.MaxFrameBytes, ReplayPageSize: c.ReplayPageSize, PollInterval: c.PollInterval, Retention: c.Retention, TicketCleanupInterval: c.TicketCleanupInterval, IdentityCheckInterval: c.IdentityCheckInterval}
}
func (c Config) valid() bool {
	return c.MaxConnections > 0 && c.MaxSubscriptionsPerConnection > 0 && c.QueueEvents > 0 && c.MaxFrameBytes >= 256 && c.ReplayPageSize > 0 && c.ReplayPageSize <= outbox.MaxPageSize && c.PollInterval > 0 && c.Retention > 0 && c.TicketCleanupInterval > 0 && c.IdentityCheckInterval > 0
}

type Message struct {
	Type           string `json:"type"`
	RequestID      string `json:"-"`
	Generation     uint64 `json:"-"`
	SubscriptionID string `json:"subscription_id,omitempty"`
	EventID        string `json:"event_id,omitempty"`
	Sequence       int64  `json:"sequence,omitempty"`
	CollectionID   string `json:"collection_id,omitempty"`
	ResourceID     string `json:"resource_id,omitempty"`
	Version        int64  `json:"version,omitempty"`
}
type Stats struct {
	Connections         int
	Subscriptions       int
	QueuedEvents        int
	DroppedConnections  uint64
	PollLag             time.Duration
	RetentionRowsPruned uint64
	RetentionFailures   uint64
}
type authHub interface {
	ValidateAccess(context.Context, string) (auth.AuthenticatedPrincipal, error)
	ResolveProjectScope(context.Context, auth.AuthenticatedPrincipal, string) (identity.ProjectScope, error)
}
type accessScopeAuth interface {
	ValidateAccessAndResolveProjectScope(context.Context, string, string) (auth.AuthenticatedPrincipal, identity.ProjectScope, error)
}
type Hub struct {
	mu            sync.Mutex
	auth          authHub
	db            *database.Service
	events        outbox.Repository
	projects      projects.Repository
	tickets       *Tickets
	cfg           Config
	logger        *slog.Logger
	conns         map[*Connection]struct{}
	closed        bool
	drops         uint64
	pollLag       time.Duration
	pruneAfter    string
	prunedRows    uint64
	pruneFailures uint64
}
type Connection struct {
	mu                 sync.Mutex
	writeMu            sync.Mutex
	hub                *Hub
	id                 ConnectionIdentity
	messages           chan Message
	subs               map[string]*subscription
	terminal           map[Message]struct{}
	closeReason        connectionCloseReason
	overflowFrames     map[Message]struct{}
	admittedFrame      *Message
	revoked            chan struct{}
	revokedClosed      bool
	closed             bool
	channelClosed      bool
	dropped            bool
	beforeAdmission    func()
	afterAdmission     func()
	lastSequenceQueued int64
	nextGeneration     uint64
}

type connectionCloseReason uint8

const (
	closeReasonRevoked connectionCloseReason = iota + 1
	closeReasonOverflow
)

type subscription struct {
	id, collection string
	requestID      string
	generation     uint64
	filter         *policy.Expression
	after          int64
	lastSent       int64
	ack            int64
	ackEventID     string
	sent           map[string]int64
	sentOrder      []string
}

const maxFanoutWorkers = 4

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
	// Reserve one terminal marker slot per subscription beyond the normal queue.
	c := &Connection{hub: h, id: id, messages: make(chan Message, h.cfg.QueueEvents+h.cfg.MaxSubscriptionsPerConnection), subs: map[string]*subscription{}, terminal: map[Message]struct{}{}, overflowFrames: map[Message]struct{}{}, revoked: make(chan struct{})}
	h.conns[c] = struct{}{}
	return c, nil
}
func (h *Hub) currentScope(ctx context.Context, id ConnectionIdentity) (identity.ProjectScope, error) {
	var p auth.AuthenticatedPrincipal
	var s identity.ProjectScope
	var err error
	if combined, ok := h.auth.(accessScopeAuth); ok {
		p, s, err = combined.ValidateAccessAndResolveProjectScope(ctx, id.accessToken, id.scope.ProjectID())
	} else {
		p, err = h.auth.ValidateAccess(ctx, id.accessToken)
		if err == nil {
			s, err = h.auth.ResolveProjectScope(ctx, p, id.scope.ProjectID())
		}
	}
	if err != nil {
		if errors.Is(err, auth.ErrInvalidCredentials) || errors.Is(err, auth.ErrProjectAccessDenied) {
			return identity.ProjectScope{}, ErrInvalidTicket
		}
		return identity.ProjectScope{}, fmt.Errorf("revalidate realtime access: %w", err)
	}
	if p.SessionID() != id.principal.SessionID() || p.Principal() != id.principal.Principal() {
		return identity.ProjectScope{}, ErrInvalidTicket
	}
	if !s.Valid() || s.ProjectID() != id.scope.ProjectID() || s.Principal() != id.scope.Principal() {
		return identity.ProjectScope{}, ErrInvalidTicket
	}
	return s, nil
}
func (c *Connection) Messages() <-chan Message { return c.messages }

// Revoked is closed when session, membership, or subscription access is revoked.
func (c *Connection) Revoked() <-chan struct{} { return c.revoked }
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
	return c.SubscribeCursorRequest(ctx, id, collection, cursor, filter, "")
}

func (c *Connection) SubscribeCursorRequest(ctx context.Context, id, collection string, cursor *string, filter *policy.Expression, requestID string) error {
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
	latestEventID, latestSequence, hasLatest, err := c.hub.events.Watermark(ctx, scope)
	if err != nil {
		return err
	}
	prunedThrough, err := c.hub.events.PrunedThrough(ctx, scope)
	if err != nil {
		return err
	}
	after := int64(0)
	watermark := Message{Type: "subscribed", SubscriptionID: id}
	resolveLatest := func() (cursorAuthorization, error) {
		if !hasLatest {
			return cursorAuthorization{}, nil
		}
		resolved, resolveErr := c.hub.events.ResolveCursor(ctx, scope, latestEventID)
		if errors.Is(resolveErr, outbox.ErrNotFound) {
			return cursorAuthorization{}, nil
		}
		if resolveErr != nil {
			return cursorAuthorization{}, resolveErr
		}
		return c.hub.authorizeResolvedCursor(ctx, scope, collection, filter, latestEventID, latestSequence, resolved)
	}
	resyncAtLatest := func() error {
		watermark.Type = "resync_required"
		after = latestSequence
		result, resolveErr := resolveLatest()
		if resolveErr != nil {
			return resolveErr
		}
		if result.allowed && result.eventBearing {
			watermark.EventID, watermark.Sequence = latestEventID, latestSequence
		}
		return nil
	}
	if cursor != nil {
		if *cursor == "" {
			if prunedThrough > 0 {
				if err := resyncAtLatest(); err != nil {
					return err
				}
			}
		} else {
			resolved, resolveErr := c.hub.events.ResolveCursor(ctx, scope, *cursor)
			if errors.Is(resolveErr, outbox.ErrNotFound) || (resolveErr == nil && resolved.Sequence < prunedThrough) {
				if err := resyncAtLatest(); err != nil {
					return err
				}
			} else if resolveErr != nil {
				return resolveErr
			} else {
				result, authErr := c.hub.authorizeResolvedCursor(ctx, scope, collection, filter, *cursor, resolved.Sequence, resolved)
				if authErr != nil {
					return authErr
				}
				if !result.allowed {
					if err := resyncAtLatest(); err != nil {
						return err
					}
				} else {
					after = resolved.Sequence
					if result.eventBearing {
						watermark.EventID, watermark.Sequence = *cursor, resolved.Sequence
					} else if resolved.Kind != outbox.CursorWatermarkAlias || (resolved.EventType == outbox.EventRecordDeleted && filter != nil) {
						watermark.Type = "resync_required"
					}
				}
			}
		}
	} else if hasLatest {
		after = latestSequence
		result, resolveErr := resolveLatest()
		if resolveErr != nil {
			return resolveErr
		}
		if result.allowed && result.eventBearing {
			watermark.EventID, watermark.Sequence = latestEventID, latestSequence
		} else if result.allowed || prunedThrough > 0 {
			watermark.Type = "resync_required"
		}
	}
	if err := c.hub.db.AuthorizeCollectionResync(ctx, scope, collection); err != nil {
		return err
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
	if watermark.Sequence > 0 && watermark.Sequence < c.lastSequenceQueued {
		watermark = Message{Type: "resync_required", SubscriptionID: id}
		after = c.lastSequenceQueued
	}
	c.subs[id] = &subscription{id: id, collection: collection, filter: filter, after: after, lastSent: after, ack: after, sent: make(map[string]int64)}
	for terminal := range c.terminal {
		if terminal.SubscriptionID == id {
			delete(c.terminal, terminal)
		}
	}
	c.nextGeneration++
	sub := c.subs[id]
	sub.generation = c.nextGeneration
	sub.requestID = requestID
	watermark.RequestID = requestID
	watermark.Generation = sub.generation
	if len(c.messages) >= c.hub.cfg.QueueEvents {
		delete(c.subs, id)
		return ErrTicketLimit
	}
	select {
	case c.messages <- watermark:
		if watermark.Sequence > 0 && after > c.lastSequenceQueued {
			c.lastSequenceQueued = after
		}
		return nil
	default:
		delete(c.subs, id)
		go c.hub.drop(c)
		return ErrTicketLimit
	}
}

// authorizeEventCursor verifies that an event cursor belongs to this
// subscription's collection and that the current principal may see its row.
func (h *Hub) authorizeEventCursor(ctx context.Context, scope identity.ProjectScope, collectionID string, filter *policy.Expression, eventID string, sequence int64) (bool, error) {
	result, err := h.authorizeEventCursorDetails(ctx, scope, collectionID, filter, eventID, sequence)
	return result.allowed && result.eventBearing, err
}

type cursorAuthorization struct{ allowed, eventBearing bool }

func (h *Hub) authorizeEventCursorDetails(ctx context.Context, scope identity.ProjectScope, collectionID string, filter *policy.Expression, eventID string, sequence int64) (cursorAuthorization, error) {
	if eventID == "" || sequence < 1 {
		return cursorAuthorization{}, nil
	}
	cursor, err := h.events.ResolveCursor(ctx, scope, eventID)
	if errors.Is(err, outbox.ErrNotFound) {
		return cursorAuthorization{}, nil
	}
	if err != nil {
		return cursorAuthorization{}, err
	}
	return h.authorizeResolvedCursor(ctx, scope, collectionID, filter, eventID, sequence, cursor)
}

func (h *Hub) authorizeResolvedCursor(ctx context.Context, scope identity.ProjectScope, collectionID string, filter *policy.Expression, eventID string, sequence int64, cursor outbox.CursorResolution) (cursorAuthorization, error) {
	if cursor.Sequence != sequence {
		return cursorAuthorization{}, nil
	}
	if cursor.Kind == outbox.CursorWatermarkAlias {
		if cursor.CollectionID == collectionID && cursor.ResourceID != "" && cursor.EventType != "" {
			allowed, err := h.db.AuthorizeRecordEvent(ctx, scope, collectionID, cursor.ResourceID, string(cursor.EventType), filter)
			if errors.Is(err, database.ErrDenied) || errors.Is(err, database.ErrNotFound) {
				allowed = false
			} else if err != nil {
				return cursorAuthorization{}, err
			}
			if !allowed {
				if authErr := h.db.AuthorizeCollectionResync(ctx, scope, collectionID); authErr != nil {
					if errors.Is(authErr, database.ErrDenied) || errors.Is(authErr, database.ErrNotFound) {
						return cursorAuthorization{}, nil
					}
					return cursorAuthorization{}, authErr
				}
				return cursorAuthorization{allowed: true}, nil
			}
			return cursorAuthorization{allowed: true, eventBearing: !(cursor.EventType == outbox.EventRecordDeleted && filter != nil)}, nil
		}
		if cursor.CollectionID != "" {
			return cursorAuthorization{}, nil
		}
		if err := h.db.AuthorizeCollectionResync(ctx, scope, collectionID); err != nil {
			if errors.Is(err, database.ErrDenied) || errors.Is(err, database.ErrNotFound) {
				return cursorAuthorization{}, nil
			}
			return cursorAuthorization{}, err
		}
		return cursorAuthorization{allowed: true}, nil
	}
	events, err := h.events.ListAfter(ctx, scope, sequence-1, 1)
	if err != nil {
		return cursorAuthorization{}, err
	}
	if len(events) != 1 || events[0].Sequence != sequence || events[0].EventID != eventID || events[0].CollectionID != collectionID {
		return cursorAuthorization{}, nil
	}
	allowed, err := h.authorizeOutboxEvent(ctx, scope, events[0], filter)
	if errors.Is(err, database.ErrDenied) || errors.Is(err, database.ErrNotFound) {
		return cursorAuthorization{}, nil
	}
	if err != nil {
		return cursorAuthorization{}, err
	}
	return cursorAuthorization{allowed: allowed, eventBearing: allowed && !(events[0].Type == outbox.EventRecordDeleted && filter != nil)}, nil
}

func (h *Hub) authorizeOutboxEvent(ctx context.Context, scope identity.ProjectScope, event outbox.Event, filter *policy.Expression) (bool, error) {
	if event.Type == outbox.EventRecordDeleted {
		return h.db.AuthorizeRecordDeleteSnapshot(ctx, scope, event.CollectionID, event.ResourceID, event.DeleteSnapshot, filter)
	}
	return h.db.AuthorizeRecordEvent(ctx, scope, event.CollectionID, event.ResourceID, string(event.Type), filter)
}

func (c *Connection) Unsubscribe(id string) error {
	c.mu.Lock()
	if _, ok := c.subs[id]; !ok {
		c.mu.Unlock()
		return outbox.ErrNotFound
	}
	delete(c.subs, id)
	for marker := range c.overflowFrames {
		if marker.SubscriptionID == id {
			delete(c.overflowFrames, marker)
		}
	}
	c.mu.Unlock()
	c.writeMu.Lock()
	c.writeMu.Unlock()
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
func (h *Hub) dropAsync(c *Connection) {
	countDrop := h.markConnectionRevoked(c, true)
	go h.finishConnectionClose(c, countDrop)
}
func (h *Hub) markConnectionRevoked(c *Connection, dropped bool) bool {
	c.mu.Lock()
	countDrop := dropped && !c.dropped
	if countDrop {
		c.dropped = true
	}
	// Revocation supersedes overflow even if its resync frames are pending.
	c.closed = true
	c.closeReason = closeReasonRevoked
	c.overflowFrames = map[Message]struct{}{}
	c.terminal = map[Message]struct{}{}
	if !c.channelClosed {
		c.channelClosed = true
		close(c.messages)
	}
	if !c.revokedClosed {
		close(c.revoked)
		c.revokedClosed = true
	}
	c.mu.Unlock()
	return countDrop
}
func (h *Hub) finishConnectionClose(c *Connection, countDrop bool) {
	// Mark state before waiting: writers queued behind the gate will observe
	// revocation and skip output. The gate wait holds neither state nor hub lock.
	c.writeMu.Lock()
	c.writeMu.Unlock()

	// Do not hold the hub registry lock while waiting for a write or doing I/O.
	h.mu.Lock()
	if countDrop {
		h.drops++
	}
	delete(h.conns, c)
	h.mu.Unlock()
}
func (h *Hub) closeConnection(c *Connection, dropped bool) {
	h.finishConnectionClose(c, h.markConnectionRevoked(c, dropped))
}
func (h *Hub) Stats() Stats {
	h.mu.Lock()
	defer h.mu.Unlock()
	s := Stats{Connections: len(h.conns), DroppedConnections: h.drops, PollLag: h.pollLag, RetentionRowsPruned: h.prunedRows, RetentionFailures: h.pruneFailures}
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
	retention := time.NewTicker(h.retentionInterval())
	defer poll.Stop()
	defer cleanup.Stop()
	defer identityTick.Stop()
	defer retention.Stop()
	retentionDone := make(chan error, 1)
	retentionRunning := false
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-poll.C:
			if err := h.poll(ctx); err != nil {
				h.logger.Error("realtime poll failed", "error", postgres.RedactServerError(err))
			}
		case <-cleanup.C:
			h.tickets.Cleanup(time.Now())
		case <-identityTick.C:
			h.checkIdentities(ctx)
		case <-retention.C:
			if !retentionRunning {
				retentionRunning = true
				go func() {
					var firstErr error
					for {
						more, err := h.pruneStep(ctx)
						if err != nil {
							firstErr = err
							break
						}
						if !more {
							break
						}
						timer := time.NewTimer(100 * time.Millisecond)
						select {
						case <-ctx.Done():
							timer.Stop()
							firstErr = ctx.Err()
							break
						case <-timer.C:
						}
						if firstErr != nil {
							break
						}
					}
					retentionDone <- firstErr
				}()
			}
		case err := <-retentionDone:
			retentionRunning = false
			if err != nil && !errors.Is(err, context.Canceled) {
				h.logger.Error("realtime outbox retention cleanup failed", "error", postgres.RedactServerError(err))
			}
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
		blockedReplay := make(map[*subscription]bool)
		migrationCheckpoint, hasMigrationCheckpoint, checkpointErr := h.events.ReplayCheckpoint(ctx, serviceScope)
		if checkpointErr != nil {
			for _, item := range targets {
				blockedReplay[item.sub] = true
			}
		} else if hasMigrationCheckpoint {
			for _, item := range targets {
				c, s := item.conn, item.sub
				c.mu.Lock()
				live, after := c.subs[s.id] == s && !c.closed, s.after
				c.mu.Unlock()
				if !live || after >= migrationCheckpoint {
					continue
				}
				currentScope, scopeErr := h.currentScope(ctx, c.identitySnapshot())
				if scopeErr != nil {
					if errors.Is(scopeErr, ErrInvalidTicket) {
						h.dropAsync(c)
					} else {
						blockedReplay[s] = true
					}
					continue
				}
				needsSnapshotCue, authErr := h.db.LegacyDeleteNeedsSnapshotCue(ctx, currentScope, s.collection)
				if errors.Is(authErr, database.ErrDenied) || errors.Is(authErr, database.ErrNotFound) {
					h.stopSubscription(c, s, outbox.Event{})
					continue
				}
				if authErr != nil {
					blockedReplay[s] = true
					continue
				}
				if !needsSnapshotCue {
					continue
				}
				marker := Message{Type: "resync_required", SubscriptionID: s.id}
				queued, current := h.enqueueSubscription(c, s, marker, func() { s.after = migrationCheckpoint })
				if current {
					blockedReplay[s] = true
				}
				if current && !queued {
					h.overflowWithMarker(c, s, marker)
				}
			}
		}
		type replayPage struct {
			floor  int64
			after  int64
			events []outbox.Event
		}
		pages := make(map[*subscription]replayPage, len(targets))
		pagesByCursor := make(map[int64]replayPage)
		pageErrorsByCursor := make(map[int64]error)
		for _, t := range targets {
			c, s := t.conn, t.sub
			c.mu.Lock()
			live, after := c.subs[s.id] == s && !c.closed, s.after
			c.mu.Unlock()
			if !live {
				continue
			}
			if _, cached := pageErrorsByCursor[after]; cached {
				blockedReplay[s] = true
				continue
			}
			page, cached := pagesByCursor[after]
			if !cached {
				floor, events, pageErr := h.events.ReadReplayPage(ctx, serviceScope, after, h.cfg.ReplayPageSize)
				if pageErr != nil {
					pageErrorsByCursor[after] = pageErr
					blockedReplay[s] = true
					continue
				}
				page = replayPage{floor: floor, after: after, events: events}
				pagesByCursor[after] = page
			}
			pages[s] = page
		}
		hasGap := false
		for _, t := range targets {
			if page, ok := pages[t.sub]; ok && page.floor > page.after {
				hasGap = true
				break
			}
		}
		if hasGap {
			watermarkID, watermarkSequence, hasWatermark, err := h.events.Watermark(ctx, serviceScope)
			if err != nil {
				continue
			}
			for _, t := range targets {
				c, s := t.conn, t.sub
				c.mu.Lock()
				page, pageOK := pages[s]
				needsResync := pageOK && !c.closed && c.subs[s.id] == s && s.after < page.floor
				c.mu.Unlock()
				if !needsResync {
					continue
				}
				currentScope, scopeErr := h.currentScope(ctx, c.identitySnapshot())
				if scopeErr != nil {
					if errors.Is(scopeErr, ErrInvalidTicket) {
						h.dropAsync(c)
					} else {
						blockedReplay[s] = true
					}
					continue
				}
				m := Message{Type: "resync_required", SubscriptionID: s.id}
				if hasWatermark {
					cursor, lookupErr := h.events.ResolveCursor(ctx, currentScope, watermarkID)
					if lookupErr == nil {
						result, authErr := h.authorizeResolvedCursor(ctx, currentScope, s.collection, s.filter, watermarkID, cursor.Sequence, cursor)
						if authErr != nil {
							blockedReplay[s] = true
							continue
						}
						if result.allowed && result.eventBearing && cursor.Sequence == watermarkSequence {
							m.EventID, m.Sequence = watermarkID, watermarkSequence
						}
					} else if !errors.Is(lookupErr, outbox.ErrNotFound) {
						blockedReplay[s] = true
						continue
					}
				}
				if m.EventID == "" {
					if authErr := h.db.AuthorizeCollectionResync(ctx, currentScope, s.collection); authErr != nil {
						if errors.Is(authErr, database.ErrDenied) || errors.Is(authErr, database.ErrNotFound) {
							h.stopSubscription(c, s, outbox.Event{})
						} else {
							blockedReplay[s] = true
						}
						continue
					}
				} else if authErr := h.db.AuthorizeCollectionResync(ctx, currentScope, s.collection); authErr != nil {
					if errors.Is(authErr, database.ErrDenied) || errors.Is(authErr, database.ErrNotFound) {
						h.stopSubscription(c, s, outbox.Event{})
						continue
					}
					blockedReplay[s] = true
					continue
				}
				queued, current := h.enqueueSubscription(c, s, m, func() { s.after = watermarkSequence })
				if !current {
					continue
				}
				if !queued {
					h.overflowWithMarker(c, s, m)
				}
			}
		}
		type replayItem struct {
			target target
			event  outbox.Event
		}
		items := make([]replayItem, 0)
		for _, t := range targets {
			if page, ok := pages[t.sub]; ok {
				for _, ev := range page.events {
					items = append(items, replayItem{target: t, event: ev})
				}
			}
		}
		sort.SliceStable(items, func(i, j int) bool { return items[i].event.Sequence < items[j].event.Sequence })
		groups := make(map[*Connection][]replayItem)
		for _, item := range items {
			if !blockedReplay[item.target.sub] {
				groups[item.target.conn] = append(groups[item.target.conn], item)
			}
		}
		groupQueue := make(chan []replayItem)
		var dispatchers sync.WaitGroup
		var lagMu sync.Mutex
		workers := min(maxFanoutWorkers, len(groups))
		for i := 0; i < workers; i++ {
			dispatchers.Add(1)
			go func() {
				defer dispatchers.Done()
				for group := range groupQueue {
					blocked := make(map[*subscription]bool)
					groupLag := time.Duration(0)
					for _, item := range group {
						if blocked[item.target.sub] {
							continue
						}
						lag := time.Since(item.event.CreatedAt)
						if lag < 0 {
							lag = 0
						}
						if lag > groupLag {
							groupLag = lag
						}
						if h.dispatchSubscriptionEvent(ctx, item.target.conn, item.target.sub, item.event) {
							blocked[item.target.sub] = true
						}
					}
					lagMu.Lock()
					if groupLag > latestLag {
						latestLag = groupLag
					}
					lagMu.Unlock()
				}
			}()
		}
		for _, group := range groups {
			groupQueue <- group
		}
		close(groupQueue)
		dispatchers.Wait()
	}
	h.mu.Lock()
	h.pollLag = latestLag
	h.mu.Unlock()
	return nil
}

// dispatchSubscriptionEvent returns true when a transient failure requires
// retrying this subscription from its current cursor on a later poll.
func (h *Hub) dispatchSubscriptionEvent(ctx context.Context, c *Connection, s *subscription, ev outbox.Event) bool {
	c.mu.Lock()
	live := c.subs[s.id] == s && !c.closed
	alreadyAdvanced := ev.Sequence <= s.after
	c.mu.Unlock()
	if !live || alreadyAdvanced {
		return false
	}
	scope, err := h.currentScope(ctx, c.identitySnapshot())
	if err != nil {
		if errors.Is(err, ErrInvalidTicket) {
			h.dropAsync(c)
		} else {
			return true
		}
		return true
	}
	c.mu.Lock()
	if !c.closed {
		c.id.scope = scope
	}
	c.mu.Unlock()
	if ev.CollectionID == s.collection {
		legacyDelete := ev.Type == outbox.EventRecordDeleted && len(ev.DeleteSnapshot) == 0
		if ev.Type == outbox.EventRecordDeleted && (s.filter != nil || legacyDelete) {
			// The old row cannot be tested against the filter. Authorize its actual
			// resource when a tombstone exists, then send only an eventless cue. For
			// a legacy delete without a tombstone, require unconditional collection
			// read access before sending a generic eventless cue.
			allowed := false
			var err error
			if legacyDelete {
				err = h.db.AuthorizeLegacyDeleteResync(ctx, scope, s.collection, ev.ResourceID)
				allowed = err == nil
			} else {
				allowed, err = h.authorizeOutboxEvent(ctx, scope, ev, s.filter)
			}
			if errors.Is(err, database.ErrLegacyDeleteHidden) {
				h.advanceSubscription(c, s, ev.Sequence)
				return false
			} else if errors.Is(err, database.ErrDenied) {
				h.stopSubscription(c, s, ev)
				return false
			} else if err != nil && !errors.Is(err, database.ErrNotFound) {
				return true
			}
			if !allowed || errors.Is(err, database.ErrNotFound) {
				h.advanceSubscription(c, s, ev.Sequence)
				return false
			}
			if authErr := h.db.AuthorizeCollectionResync(ctx, scope, s.collection); authErr != nil {
				if errors.Is(authErr, database.ErrDenied) || errors.Is(authErr, database.ErrNotFound) {
					h.stopSubscription(c, s, outbox.Event{})
					return false
				}
				return true
			}
			m := Message{Type: "resync_required", SubscriptionID: s.id}
			queued, current := h.enqueueSubscription(c, s, m, func() { s.after = ev.Sequence })
			if current && !queued {
				h.overflowWithMarker(c, s, m)
				return false
			}
		} else {
			var allowed bool
			var err error
			if ev.Type == outbox.EventRecordDeleted {
				allowed, err = h.authorizeOutboxEvent(ctx, scope, ev, s.filter)
			} else {
				allowed, err = h.db.AuthorizeRealtimeRecordEvent(ctx, scope, ev.CollectionID, ev.ResourceID, string(ev.Type), s.filter)
			}
			if errors.Is(err, database.ErrDenied) {
				h.stopSubscription(c, s, ev)
				return false
			} else if err != nil && !errors.Is(err, database.ErrNotFound) {
				return true
			} else if err == nil && allowed {
				if ev.Type == outbox.EventRecordDeleted {
					resyncErr := h.db.AuthorizeCollectionResync(ctx, scope, s.collection)
					if resyncErr == nil {
						// Continue with the authorized invalidation event.
					} else {
						if errors.Is(resyncErr, database.ErrDenied) || errors.Is(resyncErr, database.ErrNotFound) {
							h.stopSubscription(c, s, outbox.Event{})
							return false
						}
						return true
					}
				}
				m := Message{Type: string(ev.Type), SubscriptionID: s.id, EventID: ev.EventID, Sequence: ev.Sequence, CollectionID: ev.CollectionID, ResourceID: ev.ResourceID, Version: ev.Version}
				queued, current, regressed := h.enqueueOrderedEvent(c, s, m, ev)
				if regressed {
					if !queued && current {
						h.overflowWithMarker(c, s, Message{Type: "resync_required", SubscriptionID: s.id})
					}
					return false
				}
				if current && !queued {
					h.overflow(c, s, ev)
					return false
				}
			}
		}
	}
	h.advanceSubscription(c, s, ev.Sequence)
	return false
}

// enqueueOrderedEvent decides whether a replay event would regress the
// connection stream while holding the same lock used to enqueue it.
func (h *Hub) enqueueOrderedEvent(c *Connection, s *subscription, m Message, ev outbox.Event) (queued, current, regressed bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed || c.subs[s.id] != s {
		return false, false, false
	}
	if len(c.messages) >= c.hub.cfg.QueueEvents {
		return false, true, false
	}
	if ev.Sequence < c.lastSequenceQueued {
		m = Message{Type: "resync_required", SubscriptionID: s.id, RequestID: s.requestID, Generation: s.generation}
		s.after = c.lastSequenceQueued
		regressed = true
	} else {
		m.RequestID, m.Generation = s.requestID, s.generation
		h.markSentLocked(s, ev.EventID, ev.Sequence)
	}
	select {
	case c.messages <- m:
		if !regressed && ev.Sequence > c.lastSequenceQueued {
			c.lastSequenceQueued = ev.Sequence
		}
		return true, true, regressed
	default:
		return false, true, regressed
	}
}

// enqueueSubscription validates the exact subscription generation and sends
// under the same lock used by unsubscribe and connection close. Authorization
// is intentionally done before this method, outside the connection lock.
func (h *Hub) enqueueSubscription(c *Connection, s *subscription, m Message, after func()) (queued, current bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed || c.subs[s.id] != s {
		return false, false
	}
	m.Generation = s.generation
	m.RequestID = s.requestID
	if m.Sequence > 0 && m.Sequence < c.lastSequenceQueued {
		m = Message{Type: "resync_required", SubscriptionID: s.id, RequestID: s.requestID, Generation: s.generation}
		fence := c.lastSequenceQueued
		after = func() { s.after = fence }
	}
	if len(c.messages) >= h.cfg.QueueEvents {
		return false, true
	}
	select {
	case c.messages <- m:
		if m.Sequence > c.lastSequenceQueued {
			c.lastSequenceQueued = m.Sequence
		}
		if after != nil {
			after()
		}
		return true, true
	default:
		return false, true
	}
}

func (h *Hub) advanceSubscription(c *Connection, s *subscription, sequence int64) {
	c.mu.Lock()
	if !c.closed && c.subs[s.id] == s && sequence > s.after {
		s.after = sequence
	}
	c.mu.Unlock()
}

func (c *Connection) IsClosed() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.closed
}

func (c *Connection) IsMessageCurrent(m Message) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		_, ok := c.overflowFrames[m]
		return c.closeReason == closeReasonOverflow && ok
	}
	s := c.subs[m.SubscriptionID]
	if s != nil && s.generation == m.Generation && s.requestID == m.RequestID {
		return true
	}
	if m.Type == "error" {
		_, ok := c.terminal[m]
		return ok
	}
	return false
}

// WriteAuthorizedMessageIfCurrentContext validates identity and collection
// access as one connection-state operation, then passes the exact message admitted
// after identity and policy revalidation to the transport writer. A queued
// marker can be downgraded during validation, so transports must serialize the
// callback argument rather than a value captured before authorization.
func (c *Connection) WriteAuthorizedMessageIfCurrentContext(ctx context.Context, m Message, write func(Message) error) (bool, error) {
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	queuedMessage := m
	c.mu.Lock()
	valid := false
	overflowMarker := false
	ordinaryMarker := false
	var sub *subscription
	var id ConnectionIdentity
	if c.closed {
		_, valid = c.overflowFrames[m]
		valid = valid && c.closeReason == closeReasonOverflow
		if valid {
			overflowMarker = true
			sub = c.subs[m.SubscriptionID]
			id = c.id
		}
	} else {
		s := c.subs[m.SubscriptionID]
		valid = s != nil && s.generation == m.Generation && s.requestID == m.RequestID
		if valid && (m.Type == "subscribed" || m.Type == "resync_required") {
			ordinaryMarker = true
			sub = s
			id = c.id
		}
		if !valid && m.Type == "error" {
			_, valid = c.terminal[m]
			if valid {
				delete(c.terminal, m)
			}
		}
		if valid && !ordinaryMarker {
			admitted := m
			c.admittedFrame = &admitted
		}
	}
	c.mu.Unlock()
	if !valid {
		return false, nil
	}
	if overflowMarker {
		// Access can change after overflow queued this marker. Resolve any
		// event-bearing watermark and authorize the actual resource before output.
		_, admitted, err := c.hub.revalidateQueuedMarker(ctx, id, sub, m)
		if err != nil {
			if errors.Is(err, database.ErrDenied) || errors.Is(err, database.ErrNotFound) || errors.Is(err, ErrInvalidTicket) {
				c.hub.dropAsync(c)
			}
			return false, err
		}
		if c.beforeAdmission != nil {
			c.beforeAdmission()
		}
		c.mu.Lock()
		valid = c.closed && c.closeReason == closeReasonOverflow
		if _, ok := c.overflowFrames[queuedMessage]; !ok {
			valid = false
		}
		if valid {
			m = admitted
			c.admittedFrame = &admitted
		}
		c.mu.Unlock()
		if !valid {
			return false, nil
		}
	} else if ordinaryMarker {
		scope, admitted, err := c.hub.revalidateQueuedMarker(ctx, id, sub, m)
		if err != nil {
			if errors.Is(err, ErrInvalidTicket) {
				c.hub.dropAsync(c)
				return false, nil
			}
			if errors.Is(err, database.ErrDenied) || errors.Is(err, database.ErrNotFound) {
				c.hub.stopSubscription(c, sub, outbox.Event{})
				return false, nil
			}
			return false, err
		}
		c.mu.Lock()
		valid = !c.closed && c.subs[m.SubscriptionID] == sub && sub.generation == m.Generation && sub.requestID == m.RequestID
		if valid {
			m = admitted
			c.id.scope = scope
			c.admittedFrame = &admitted
		}
		c.mu.Unlock()
		if !valid {
			return false, nil
		}
	}
	if c.afterAdmission != nil {
		c.afterAdmission()
	}
	err := write(m)
	c.mu.Lock()
	if c.admittedFrame != nil && *c.admittedFrame == m {
		c.admittedFrame = nil
	}
	if err == nil && overflowMarker {
		delete(c.overflowFrames, queuedMessage)
	}
	c.mu.Unlock()
	return true, err
}

func (h *Hub) authorizeQueuedMarker(ctx context.Context, scope identity.ProjectScope, sub *subscription, m Message) (Message, error) {
	if sub == nil {
		return Message{}, database.ErrDenied
	}
	if m.EventID == "" {
		if m.Sequence != 0 {
			return Message{}, outbox.ErrInvalid
		}
		return m, h.db.AuthorizeCollectionResync(ctx, scope, sub.collection)
	}
	result, err := h.authorizeEventCursorDetails(ctx, scope, sub.collection, sub.filter, m.EventID, m.Sequence)
	if err != nil && !errors.Is(err, database.ErrDenied) && !errors.Is(err, database.ErrNotFound) {
		return Message{}, err
	}
	if err == nil && result.allowed && result.eventBearing {
		return m, nil
	}
	if err := h.db.AuthorizeCollectionResync(ctx, scope, sub.collection); err != nil {
		return Message{}, err
	}
	m.Type = "resync_required"
	m.EventID, m.Sequence, m.CollectionID, m.ResourceID, m.Version = "", 0, "", "", 0
	return m, nil
}

func (h *Hub) revalidateQueuedMarker(ctx context.Context, id ConnectionIdentity, sub *subscription, m Message) (identity.ProjectScope, Message, error) {
	for attempt := 0; attempt < 3; attempt++ {
		scope, err := h.currentScope(ctx, id)
		if err == nil && sub == nil {
			err = database.ErrDenied
		}
		admitted := m
		if err == nil {
			admitted, err = h.authorizeQueuedMarker(ctx, scope, sub, m)
		}
		if err == nil || errors.Is(err, database.ErrDenied) || errors.Is(err, database.ErrNotFound) || errors.Is(err, ErrInvalidTicket) || errors.Is(err, outbox.ErrInvalid) {
			return scope, admitted, err
		}
		if attempt == 2 {
			return identity.ProjectScope{}, Message{}, err
		}
		timer := time.NewTimer(time.Duration(attempt+1) * 10 * time.Millisecond)
		select {
		case <-ctx.Done():
			timer.Stop()
			return identity.ProjectScope{}, Message{}, ctx.Err()
		case <-timer.C:
		}
	}
	return identity.ProjectScope{}, Message{}, errors.New("unreachable queued marker authorization retry")
}
func (h *Hub) stopSubscription(c *Connection, s *subscription, ev outbox.Event) {
	c.mu.Lock()
	if c.closed {
		// A policy revoke may arrive after overflow has closed the connection
		// but before its queued resync markers are written. Revoke the whole
		// overflow terminal set so none of those markers can expose a watermark.
		supersedeOverflow := c.closeReason == closeReasonOverflow && c.subs[s.id] == s
		if supersedeOverflow {
			c.closeReason = closeReasonRevoked
			c.overflowFrames = map[Message]struct{}{}
			delete(c.subs, s.id)
		}
		c.mu.Unlock()
		if supersedeOverflow {
			h.dropAsync(c)
		}
		return
	}
	if c.subs[s.id] != s {
		c.mu.Unlock()
		return
	}
	// Leave the FIFO intact. Generation validation discards revoked frames when
	// they reach the writer, while unaffected subscriptions retain their order.
	m := Message{Type: "error", SubscriptionID: s.id, RequestID: s.requestID, Generation: s.generation}
	select {
	case c.messages <- m:
		c.terminal[m] = struct{}{}
		delete(c.subs, s.id)
		c.mu.Unlock()
	default:
		c.mu.Unlock()
		h.overflow(c, s, outbox.Event{})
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
func (h *Hub) overflow(c *Connection, s *subscription, ev outbox.Event) {
	m := Message{Type: "resync_required", SubscriptionID: s.id, EventID: ev.EventID, Sequence: ev.Sequence}
	h.overflowWithMarker(c, s, m)
}

func (h *Hub) overflowWithMarker(c *Connection, s *subscription, safeMarker Message) {
	c.mu.Lock()
	if c.closed || c.subs[s.id] != s {
		c.mu.Unlock()
		return
	}
	for {
		select {
		case <-c.messages:
		default:
			goto drained
		}
	}
drained:
	c.overflowFrames = make(map[Message]struct{}, len(c.subs))
	for subID, sub := range c.subs {
		m := Message{Type: "resync_required", SubscriptionID: subID, RequestID: sub.requestID, Generation: sub.generation}
		if sub == s && (safeMarker.Sequence == 0 || safeMarker.Sequence >= c.lastSequenceQueued) {
			m.EventID, m.Sequence = safeMarker.EventID, safeMarker.Sequence
		}
		c.overflowFrames[m] = struct{}{}
		c.messages <- m
	}
	c.closed = true
	c.closeReason = closeReasonOverflow
	countDrop := !c.dropped
	c.dropped = true
	if !c.channelClosed {
		c.channelClosed = true
		close(c.messages)
	}
	c.mu.Unlock()
	// Keep the connection in the identity-check registry while resync markers
	// remain pending so later session, membership, or policy revocation can clear them.
	h.mu.Lock()
	if countDrop {
		h.drops++
	}
	h.mu.Unlock()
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
				h.dropAsync(c)
			}
		} else {
			c.mu.Lock()
			c.id.scope = scope
			c.mu.Unlock()
		}
	}
}
func (h *Hub) retentionInterval() time.Duration {
	interval := h.cfg.PollInterval * 4
	if interval < 100*time.Millisecond {
		return 100 * time.Millisecond
	}
	if interval > 5*time.Second {
		return 5 * time.Second
	}
	return interval
}

// prune performs one bounded cleanup step. Run continues full batches promptly
// on its worker while rotating the project cursor and yielding to realtime work.
func (h *Hub) prune(ctx context.Context) error {
	_, err := h.pruneStep(ctx)
	return err
}

func (h *Hub) pruneStep(ctx context.Context) (bool, error) {
	h.mu.Lock()
	after := h.pruneAfter
	h.mu.Unlock()
	ids, err := h.projects.ListIDs(ctx, after, 100)
	if err != nil {
		h.recordPruneResult(0, err)
		return false, err
	}
	if len(ids) == 0 && after != "" {
		ids, err = h.projects.ListIDs(ctx, "", 100)
		if err != nil {
			h.recordPruneResult(0, err)
			return false, err
		}
	}
	var removedTotal uint64
	var firstErr error
	const maxBatchesPerStep = 4
	processed := 0
	more := len(ids) == 100
	for _, id := range ids {
		if processed >= maxBatchesPerStep {
			more = true
			break
		}
		if err := ctx.Err(); err != nil {
			if firstErr == nil {
				firstErr = err
			}
			break
		}
		scope, err := identity.NewServiceScope("realtime-retention", id)
		if err != nil {
			if firstErr == nil {
				firstErr = err
			}
			continue
		}
		removed, err := h.events.Prune(ctx, scope, time.Now().Add(-h.cfg.Retention), outbox.MaxPruneBatch)
		processed++
		removedTotal += uint64(removed)
		if err != nil {
			if firstErr == nil {
				firstErr = fmt.Errorf("prune project %s outbox: %w", id, err)
			}
		} else if removed == outbox.MaxPruneBatch {
			more = true
		}
		h.mu.Lock()
		h.pruneAfter = id
		h.mu.Unlock()
	}
	h.recordPruneResult(removedTotal, firstErr)
	return more, firstErr
}

func (h *Hub) recordPruneResult(removed uint64, err error) {
	h.mu.Lock()
	h.prunedRows += removed
	if err != nil && !errors.Is(err, context.Canceled) {
		h.pruneFailures++
	}
	h.mu.Unlock()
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
