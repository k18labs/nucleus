package realtime

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/k18labs/nucleus/internal/admin"
	"github.com/k18labs/nucleus/internal/auth"
	"github.com/k18labs/nucleus/internal/database"
	"github.com/k18labs/nucleus/internal/identity"
	"github.com/k18labs/nucleus/internal/outbox"
	"github.com/k18labs/nucleus/internal/persistence/dbx"
	"github.com/k18labs/nucleus/internal/policy"
	"github.com/k18labs/nucleus/internal/projects"
)

type countingOutbox struct {
	outbox.Repository
	listAfterCalls atomic.Int64
}

type countingAuthHub struct {
	authHub
	validations atomic.Int64
	combined    atomic.Int64
}

func (a *countingAuthHub) ValidateAccess(ctx context.Context, token string) (auth.AuthenticatedPrincipal, error) {
	a.validations.Add(1)
	return a.authHub.ValidateAccess(ctx, token)
}

func (a *countingAuthHub) ValidateAccessAndResolveProjectScope(ctx context.Context, token, projectID string) (auth.AuthenticatedPrincipal, identity.ProjectScope, error) {
	a.combined.Add(1)
	principal, err := a.authHub.ValidateAccess(ctx, token)
	if err != nil {
		return auth.AuthenticatedPrincipal{}, identity.ProjectScope{}, err
	}
	scope, err := a.authHub.ResolveProjectScope(ctx, principal, projectID)
	return principal, scope, err
}

type failOncePolicyRepository struct {
	base           policy.Repository
	fail           atomic.Bool
	failCollection string
}

func (r *failOncePolicyRepository) ListRules(ctx context.Context, scope identity.ProjectScope, resourceType, action, collectionID string) ([]policy.Rule, error) {
	if (r.failCollection == "" || collectionID == r.failCollection) && r.fail.Swap(false) {
		return nil, errors.New("temporary policy store failure")
	}
	return r.base.ListRules(ctx, scope, resourceType, action, collectionID)
}

func (r *countingOutbox) ListAfter(ctx context.Context, scope identity.ProjectScope, after int64, limit int) ([]outbox.Event, error) {
	r.listAfterCalls.Add(1)
	return r.Repository.ListAfter(ctx, scope, after, limit)
}

func (r *countingOutbox) ReadReplayPage(ctx context.Context, scope identity.ProjectScope, after int64, limit int) (int64, []outbox.Event, error) {
	r.listAfterCalls.Add(1)
	return r.Repository.ReadReplayPage(ctx, scope, after, limit)
}

type hubHarness struct {
	f          ticketFixture
	hub        *Hub
	id         ConnectionIdentity
	scope      identity.ProjectScope
	dbService  *database.Service
	records    database.Repository
	events     *countingOutbox
	collection database.Collection
}

func newHubHarness(t testing.TB, cfg Config) *hubHarness {
	t.Helper()
	f := newTicketFixture(t)
	principal, err := f.auth.ValidateAccess(t.Context(), f.accessToken)
	if err != nil {
		t.Fatal(err)
	}
	scope, err := f.auth.ResolveProjectScope(t.Context(), principal, f.projectID)
	if err != nil {
		t.Fatal(err)
	}
	if !scope.HasPermission("record.read") {
		t.Fatalf("test principal lacks record.read: scope=%v", scope)
	}
	records := database.NewSQLiteRepository(dbx.New(f.db, dbx.SQLite))
	coll, err := records.CreateCollection(t.Context(), scope, "realtime-hub-test", database.CollectionSchema{Fields: map[string]database.Field{"label": {Type: database.FieldTypeString, Required: true}}})
	if err != nil {
		t.Fatal(err)
	}
	_, err = f.db.ExecContext(t.Context(), `INSERT INTO policies(project_id,id,collection_id,resource_type,action,effect,expression_json,version,created_at) VALUES(?,hex(randomblob(16)),?,'record','record.read','allow','{"op":"true"}',1,?)`, f.projectID, coll.ID, time.Now().UTC().Format(time.RFC3339Nano))
	if err != nil {
		t.Fatal(err)
	}
	tickets, err := NewTickets(f.auth, TicketConfig{TTL: 30 * time.Second, GlobalLimit: 64, PerSessionLimit: 16})
	if err != nil {
		t.Fatal(err)
	}
	events := &countingOutbox{Repository: outbox.NewSQLiteRepository(dbx.New(f.db, dbx.SQLite))}
	dbService := database.NewService(records, policy.NewSQLiteRepository(dbx.New(f.db, dbx.SQLite)))
	hub, err := NewHub(f.auth, dbService, events, projects.NewSQLiteRepository(dbx.New(f.db, dbx.SQLite)), tickets, cfg, nil)
	if err != nil {
		t.Fatal(err)
	}
	id := ConnectionIdentity{accessToken: f.accessToken, principal: principal, scope: scope}
	return &hubHarness{f: f, hub: hub, id: id, scope: scope, dbService: dbService, records: records, events: events, collection: coll}
}

func (h *hubHarness) open(t testing.TB) *Connection {
	t.Helper()
	c, err := h.hub.Open(t.Context(), h.id)
	if err != nil {
		t.Fatal(err)
	}
	return c
}
func (h *hubHarness) record(t testing.TB, label string) database.Record {
	t.Helper()
	r, err := h.records.CreateRecord(t.Context(), h.scope, h.collection.ID, map[string]json.RawMessage{"label": json.RawMessage(`"` + label + `"`)})
	if err != nil {
		t.Fatal(err)
	}
	return r
}
func (h *hubHarness) append(t testing.TB, record database.Record, eventType outbox.EventType) outbox.Event {
	t.Helper()
	_ = eventType // The SQLite record repository appends the outbox event in the mutation transaction.
	e, ok, err := h.events.Latest(t.Context(), h.scope)
	if err != nil || !ok {
		t.Fatalf("latest event = %+v, %v, %v", e, ok, err)
	}
	if e.ResourceID != record.ID {
		t.Fatalf("latest event resource=%s, want %s", e.ResourceID, record.ID)
	}
	return e
}
func (h *hubHarness) subscribe(t testing.TB, c *Connection, id, cursor string, filter *policy.Expression) Message {
	t.Helper()
	if err := c.Subscribe(t.Context(), id, h.collection.ID, cursor, filter); err != nil {
		t.Fatal(err)
	}
	select {
	case m := <-c.Messages():
		return m
	case <-time.After(time.Second):
		t.Fatal("subscription marker timed out")
	}
	return Message{}
}
func insertTestCollection(t *testing.T, db *sql.DB, projectID string) database.Collection {
	t.Helper()
	id := uuid.NewString()
	created := time.Now().UTC().Format(time.RFC3339Nano)
	if _, err := db.ExecContext(t.Context(), `INSERT INTO collections(id,project_id,name,schema_json,schema_version,created_at) VALUES(?,?,?,'{"fields":{}}',1,?)`, id, projectID, "hub-"+id[:8], created); err != nil {
		t.Fatal(err)
	}
	return database.Collection{ID: id, ProjectID: projectID}
}
func readMessage(t testing.TB, c *Connection) Message {
	t.Helper()
	select {
	case m, ok := <-c.Messages():
		if !ok {
			t.Fatal("connection closed before message")
		}
		return m
	case <-time.After(time.Second):
		t.Fatal("message timed out")
	}
	return Message{}
}

func TestHubPollsOneBoundedPagePerCursorAndFansOutInOrder(t *testing.T) {
	cfg := DefaultConfig()
	cfg.MaxConnections = 24
	cfg.MaxSubscriptionsPerConnection = 1
	cfg.ReplayPageSize = 1
	h := newHubHarness(t, cfg)
	const clients = 12
	connections := make([]*Connection, 0, clients)
	for i := 0; i < clients; i++ {
		c := h.open(t)
		connections = append(connections, c)
		if m := h.subscribe(t, c, "s", "", nil); m.Type != "subscribed" {
			t.Fatalf("subscription marker=%+v", m)
		}
	}
	first := h.record(t, "first")
	e1 := h.append(t, first, outbox.EventRecordCreated)
	second := h.record(t, "second")
	e2 := h.append(t, second, outbox.EventRecordCreated)
	h.events.listAfterCalls.Store(0)
	if err := h.hub.poll(t.Context()); err != nil {
		t.Fatal(err)
	}
	if got := h.events.listAfterCalls.Load(); got != 1 {
		t.Fatalf("ReadReplayPage queries=%d for %d same-project subscriptions at one cursor; want 1", got, clients)
	}
	if got := h.hub.Stats(); got.QueuedEvents != clients {
		t.Fatalf("queued event stat=%d, want %d", got.QueuedEvents, clients)
	}
	for i, c := range connections {
		m1 := readMessage(t, c)
		if m1.EventID != e1.EventID {
			t.Fatalf("client %d first event=%+v, want stable ID %s", i, m1, e1.EventID)
		}
	}
	if got := h.hub.Stats(); got.Connections != clients || got.Subscriptions != clients {
		t.Fatalf("stats after dispatch=%+v", got)
	}
	if err := h.hub.poll(t.Context()); err != nil {
		t.Fatal(err)
	}
	if got := h.events.listAfterCalls.Load(); got != 2 {
		t.Fatalf("ReadReplayPage queries after second bounded page=%d, want 2 total", got)
	}
	for i, c := range connections {
		m2 := readMessage(t, c)
		if m2.EventID != e2.EventID || m2.Sequence <= e1.Sequence {
			t.Fatalf("client %d second event=%+v, want ordered ID %s", i, m2, e2.EventID)
		}
	}
	if err := h.hub.poll(t.Context()); err != nil {
		t.Fatal(err)
	}
	if got := h.hub.Stats().PollLag; got != 0 {
		t.Fatalf("poll lag with no pending events=%s, want 0", got)
	}
	for i, c := range connections {
		select {
		case m := <-c.Messages():
			t.Fatalf("client %d received duplicate event after cursor advance: %+v", i, m)
		default:
		}
	}
}

func TestHubReplaySequencesAreMonotonicAcrossSubscriptions(t *testing.T) {
	h := newHubHarness(t, DefaultConfig())
	other, err := h.records.CreateCollection(t.Context(), h.scope, "realtime-other", database.CollectionSchema{Fields: map[string]database.Field{"label": {Type: database.FieldTypeString, Required: true}}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.f.db.ExecContext(t.Context(), `INSERT INTO policies(project_id,id,collection_id,resource_type,action,effect,expression_json,version,created_at) VALUES(?,hex(randomblob(16)),?,'record','record.read','allow','{"op":"true"}',1,?)`, h.scope.ProjectID(), other.ID, time.Now().UTC().Format(time.RFC3339Nano)); err != nil {
		t.Fatal(err)
	}
	first := h.record(t, "first")
	second, err := h.records.CreateRecord(t.Context(), h.scope, other.ID, map[string]json.RawMessage{"label": json.RawMessage(`"second"`)})
	if err != nil {
		t.Fatal(err)
	}
	c := h.open(t)
	zero := ""
	if err := c.SubscribeCursorRequest(t.Context(), "one", h.collection.ID, &zero, nil, "r1"); err != nil {
		t.Fatal(err)
	}
	if err := c.SubscribeCursorRequest(t.Context(), "two", other.ID, &zero, nil, "r2"); err != nil {
		t.Fatal(err)
	}
	_ = readMessage(t, c)
	_ = readMessage(t, c)
	if err := h.hub.poll(t.Context()); err != nil {
		t.Fatal(err)
	}
	m1, m2 := readMessage(t, c), readMessage(t, c)
	if m1.Sequence != 1 || m2.Sequence != 2 || m1.ResourceID != first.ID || m2.ResourceID != second.ID {
		t.Fatalf("cross-subscription replay order = (%d,%s), (%d,%s)", m1.Sequence, m1.ResourceID, m2.Sequence, m2.ResourceID)
	}
	c.Close()
}

func TestLaggingReplayRetryResyncsInsteadOfRegressingConnectionSequence(t *testing.T) {
	h := newHubHarness(t, DefaultConfig())
	h.hub.cfg.ReplayPageSize = 2
	other, err := h.records.CreateCollection(t.Context(), h.scope, "replay-lag-target", database.CollectionSchema{Fields: map[string]database.Field{"label": {Type: database.FieldTypeString}}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.f.db.ExecContext(t.Context(), `INSERT INTO policies(project_id,id,collection_id,resource_type,action,effect,expression_json,version,created_at) VALUES(?,hex(randomblob(16)),?,'record','record.read','allow','{"op":"true"}',1,?)`, h.scope.ProjectID(), other.ID, time.Now().UTC().Format(time.RFC3339Nano)); err != nil {
		t.Fatal(err)
	}
	first := h.record(t, "sequence-one")
	second, err := h.records.CreateRecord(t.Context(), h.scope, other.ID, map[string]json.RawMessage{"label": json.RawMessage(`"sequence-two"`)})
	if err != nil {
		t.Fatal(err)
	}
	c := h.open(t)
	zero := ""
	if err := c.SubscribeCursorRequest(t.Context(), "lagging", h.collection.ID, &zero, nil, "lag-r1"); err != nil {
		t.Fatal(err)
	}
	if err := c.SubscribeCursorRequest(t.Context(), "advancing", other.ID, &zero, nil, "lag-r2"); err != nil {
		t.Fatal(err)
	}
	_ = readMessage(t, c)
	_ = readMessage(t, c)
	policies := &failOncePolicyRepository{base: policy.NewSQLiteRepository(dbx.New(h.f.db, dbx.SQLite)), failCollection: h.collection.ID}
	policies.fail.Store(true)
	h.hub.db = database.NewService(h.records, policies)
	if err := h.hub.poll(t.Context()); err != nil {
		t.Fatal(err)
	}
	newer := readMessage(t, c)
	if newer.Sequence != 2 || newer.ResourceID != second.ID {
		t.Fatalf("first poll event=%+v, want seq2 row %s", newer, second.ID)
	}
	if err := h.hub.poll(t.Context()); err != nil {
		t.Fatal(err)
	}
	resync := readMessage(t, c)
	if resync.Type != "resync_required" || resync.EventID != "" || resync.Sequence != 0 {
		t.Fatalf("lagging replay regressed sequence instead of resyncing: %+v", resync)
	}
	c.mu.Lock()
	after := c.subs["lagging"].after
	c.mu.Unlock()
	if after != 2 {
		t.Fatalf("lagging subscription cursor=%d, want connection fence 2", after)
	}
	_ = first
	c.Close()
}

func TestSubscribeNeverExposesProjectWideOrForeignCollectionCursor(t *testing.T) {
	h := newHubHarness(t, DefaultConfig())
	event := h.append(t, h.record(t, "private-to-source"), outbox.EventRecordCreated)
	other, err := h.records.CreateCollection(t.Context(), h.scope, "cursor-target", database.CollectionSchema{Fields: map[string]database.Field{"label": {Type: database.FieldTypeString}}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.f.db.ExecContext(t.Context(), `INSERT INTO policies(project_id,id,collection_id,resource_type,action,effect,expression_json,version,created_at) VALUES(?,hex(randomblob(16)),?,'record','record.read','allow','{"op":"true"}',1,?)`, h.scope.ProjectID(), other.ID, time.Now().UTC().Format(time.RFC3339Nano)); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name   string
		cursor *string
		want   string
	}{
		{name: "omitted-project-watermark", cursor: nil, want: "subscribed"},
		{name: "same-project-other-collection", cursor: &event.EventID, want: "resync_required"},
	} {
		c := h.open(t)
		if err := c.SubscribeCursorRequest(t.Context(), tc.name, other.ID, tc.cursor, nil, tc.name); err != nil {
			t.Fatalf("subscribe %s: %v", tc.name, err)
		}
		m := readMessage(t, c)
		if m.Type != tc.want || m.EventID != "" || m.Sequence != 0 {
			t.Errorf("%s response disclosed outbox metadata: %+v", tc.name, m)
		}
		c.Close()
	}
}

type failingCursorOutbox struct {
	outbox.Repository
	err error
}

func (r failingCursorOutbox) ResolveCursor(context.Context, identity.ProjectScope, string) (outbox.CursorResolution, error) {
	return outbox.CursorResolution{}, r.err
}

type failOnceCursorOutbox struct {
	outbox.Repository
	fail atomic.Bool
	err  error
}

func (r *failOnceCursorOutbox) ResolveCursor(ctx context.Context, scope identity.ProjectScope, eventID string) (outbox.CursorResolution, error) {
	if r.fail.Swap(false) {
		return outbox.CursorResolution{}, r.err
	}
	return r.Repository.ResolveCursor(ctx, scope, eventID)
}

func TestQueuedMarkersRetryTransientCursorAndCollectionStorageFailures(t *testing.T) {
	for _, overflow := range []bool{false, true} {
		for _, failure := range []string{"cursor", "collection"} {
			name := "ordinary"
			if overflow {
				name = "overflow"
			}
			t.Run(name+"/"+failure, func(t *testing.T) {
				h := newHubHarness(t, DefaultConfig())
				c := h.open(t)
				if err := c.SubscribeCursorRequest(t.Context(), "retry-marker", h.collection.ID, nil, nil, "retry-request"); err != nil {
					t.Fatal(err)
				}
				subMarker := readMessage(t, c)
				if subMarker.Type != "subscribed" {
					t.Fatalf("subscribe marker = %+v", subMarker)
				}
				record := h.record(t, "retry-marker")
				event := h.append(t, record, outbox.EventRecordCreated)
				var marker Message
				if failure == "collection" {
					marker = Message{Type: "resync_required", SubscriptionID: "retry-marker", RequestID: "retry-request", Generation: c.subs["retry-marker"].generation}
					failing := &failOncePolicyRepository{base: policy.NewSQLiteRepository(dbx.New(h.f.db, dbx.SQLite)), failCollection: h.collection.ID}
					failing.fail.Store(true)
					h.hub.db = database.NewService(h.records, failing)
				} else {
					marker = Message{Type: "resync_required", SubscriptionID: "retry-marker", RequestID: "retry-request", Generation: c.subs["retry-marker"].generation, EventID: event.EventID, Sequence: event.Sequence}
					failed := &failOnceCursorOutbox{Repository: h.events, err: errors.New("temporary cursor store failure")}
					failed.fail.Store(true)
					h.hub.events = failed
				}
				if overflow {
					if failure == "collection" {
						h.hub.overflow(c, c.subs["retry-marker"], outbox.Event{})
					} else {
						h.hub.overflow(c, c.subs["retry-marker"], event)
					}
					marker = readMessage(t, c)
				}
				wrote := false
				written, err := c.WriteAuthorizedMessageIfCurrentContext(context.Background(), marker, func(_ Message) error { wrote = true; return nil })
				if err != nil || !written || !wrote {
					t.Fatalf("transient %s failure prevented %s marker delivery: written=%v callback=%v err=%v", failure, name, written, wrote, err)
				}
				c.Close()
			})
		}
	}
}

func TestSubscribeCursorStorageErrorFailsWithoutCreatingSubscription(t *testing.T) {
	h := newHubHarness(t, DefaultConfig())
	event := h.append(t, h.record(t, "cursor-storage"), outbox.EventRecordCreated)
	c := h.open(t)
	storageErr := errors.New("simulated cursor database failure")
	h.hub.events = failingCursorOutbox{Repository: h.events, err: storageErr}
	if err := c.SubscribeCursorRequest(t.Context(), "storage-error", h.collection.ID, &event.EventID, nil, "storage-error-request"); !errors.Is(err, storageErr) {
		t.Fatalf("subscribe cursor storage error=%v, want injected failure", err)
	}
	c.mu.Lock()
	subs, queued := len(c.subs), len(c.messages)
	c.mu.Unlock()
	if subs != 0 || queued != 0 {
		t.Fatalf("storage error created subscription or watermark: subscriptions=%d queued=%d", subs, queued)
	}
	c.Close()
	c2 := h.open(t)
	if err := c2.SubscribeCursorRequest(t.Context(), "storage-error-omitted", h.collection.ID, nil, nil, "storage-error-omitted-request"); !errors.Is(err, storageErr) {
		t.Fatalf("omitted cursor lookup error=%v, want injected failure", err)
	}
	c2.mu.Lock()
	subs, queued = len(c2.subs), len(c2.messages)
	c2.mu.Unlock()
	if subs != 0 || queued != 0 {
		t.Fatalf("omitted cursor storage error created subscription or marker: subscriptions=%d queued=%d", subs, queued)
	}
	c2.Close()
}

func TestHubLiveSubscriptionDoesNotWaitForAnotherSubscriptionsReplayBacklog(t *testing.T) {
	cfg := DefaultConfig()
	cfg.ReplayPageSize = 1
	h := newHubHarness(t, cfg)
	for i := 0; i < 3; i++ {
		r := h.record(t, fmt.Sprintf("backlog-%d", i))
		h.append(t, r, outbox.EventRecordCreated)
	}
	latest, ok, err := h.events.Latest(t.Context(), h.scope)
	if err != nil || !ok {
		t.Fatalf("latest backlog event = %+v, %v, %v", latest, ok, err)
	}
	c := h.open(t)
	emptyCursor := ""
	if err := c.SubscribeCursor(t.Context(), "replay", h.collection.ID, &emptyCursor, nil); err != nil {
		t.Fatal(err)
	}
	_ = readMessage(t, c)
	liveCollection, err := h.records.CreateCollection(t.Context(), h.scope, "realtime-live-only", database.CollectionSchema{Fields: map[string]database.Field{"label": {Type: database.FieldTypeString, Required: true}}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.f.db.ExecContext(t.Context(), `INSERT INTO policies(project_id,id,collection_id,resource_type,action,effect,expression_json,version,created_at) VALUES(?,hex(randomblob(16)),?,'record','record.read','allow','{"op":"true"}',1,?)`, h.scope.ProjectID(), liveCollection.ID, time.Now().UTC().Format(time.RFC3339Nano)); err != nil {
		t.Fatal(err)
	}
	if err := c.Subscribe(t.Context(), "live", liveCollection.ID, latest.EventID, nil); err != nil {
		t.Fatal(err)
	}
	_ = readMessage(t, c)
	r, err := h.records.CreateRecord(t.Context(), h.scope, liveCollection.ID, map[string]json.RawMessage{"label": json.RawMessage(`"live-after-backlog"`)})
	if err != nil {
		t.Fatal(err)
	}
	live := h.append(t, r, outbox.EventRecordCreated)
	failing := &failOncePolicyRepository{base: policy.NewSQLiteRepository(dbx.New(h.f.db, dbx.SQLite)), failCollection: h.collection.ID}
	h.hub.db = database.NewService(h.records, failing)
	failing.fail.Store(true)
	if err := h.hub.poll(t.Context()); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ {
		m := readMessage(t, c)
		if m.SubscriptionID == "live" {
			if m.EventID != live.EventID {
				t.Fatalf("live event=%+v; want %s", m, live.EventID)
			}
			return
		}
	}
	t.Fatal("live subscription waited behind another subscription's replay page")
}

func TestHubAckRequiresSentCursorAndIsCumulative(t *testing.T) {
	h := newHubHarness(t, DefaultConfig())
	c := h.open(t)
	h.subscribe(t, c, "one", "", nil)
	r1 := h.record(t, "one")
	e1 := h.append(t, r1, outbox.EventRecordCreated)
	h.hub.poll(t.Context())
	_ = readMessage(t, c)
	if err := c.Ack("one", e1.EventID); err != nil {
		t.Fatalf("Ack(sent)=%v", err)
	}
	r2 := h.record(t, "two")
	e2 := h.append(t, r2, outbox.EventRecordCreated)
	h.hub.poll(t.Context())
	_ = readMessage(t, c)
	if err := c.Ack("one", e2.EventID); err != nil {
		t.Fatalf("Ack(second sent)=%v", err)
	}
	if err := c.Ack("one", e2.EventID); err != nil {
		t.Fatalf("duplicate cumulative Ack=%v", err)
	}
	if err := c.Ack("one", e1.EventID); !errors.Is(err, outbox.ErrInvalid) {
		t.Fatalf("Ack before cumulative watermark=%v, want ErrInvalid", err)
	}
	otherCollection, err := h.records.CreateCollection(t.Context(), h.scope, "second-collection", database.CollectionSchema{})
	if err != nil {
		t.Fatal(err)
	}
	_, err = h.records.CreateRecord(t.Context(), h.scope, otherCollection.ID, nil)
	if err != nil {
		t.Fatal(err)
	}
	foreign, _, err := h.events.Latest(t.Context(), h.scope)
	if err != nil {
		t.Fatal(err)
	}
	if err := c.Ack("one", foreign.EventID); !errors.Is(err, outbox.ErrInvalid) {
		t.Fatalf("Ack for undelivered cross-collection cursor=%v, want ErrInvalid", err)
	}
	if err := c.Ack("one", "00000000-0000-4000-8000-000000000001"); !errors.Is(err, outbox.ErrInvalid) {
		t.Fatalf("Ack unseen cursor=%v, want ErrInvalid", err)
	}
}

func TestEnqueueRejectsReusedSubscriptionGeneration(t *testing.T) {
	h := newHubHarness(t, DefaultConfig())
	c := h.open(t)
	if err := c.SubscribeCursorRequest(t.Context(), "same", h.collection.ID, nil, nil, "old-request"); err != nil {
		t.Fatal(err)
	}
	<-c.Messages()
	c.mu.Lock()
	old := c.subs["same"]
	c.mu.Unlock()
	if err := c.Unsubscribe("same"); err != nil {
		t.Fatal(err)
	}
	if err := c.SubscribeCursorRequest(t.Context(), "same", h.collection.ID, nil, nil, "new-request"); err != nil {
		t.Fatal(err)
	}
	marker := <-c.Messages()
	if marker.RequestID != "new-request" || marker.Generation == old.generation {
		t.Fatalf("replacement marker = %#v; old generation %d", marker, old.generation)
	}
	queued, current := h.hub.enqueueSubscription(c, old, Message{Type: "record.updated", SubscriptionID: "same", EventID: "stale"}, nil)
	if queued || current {
		t.Fatalf("stale generation enqueue = queued %t, current %t; want both false", queued, current)
	}
	select {
	case m := <-c.Messages():
		t.Fatalf("stale frame reached replacement subscription: %#v", m)
	default:
	}
	c.Close()
}

func TestRevocationErrorCannotTargetReusedSubscription(t *testing.T) {
	h := newHubHarness(t, DefaultConfig())
	c := h.open(t)
	if err := c.SubscribeCursorRequest(t.Context(), "reuse-terminal", h.collection.ID, nil, nil, "old-request"); err != nil {
		t.Fatal(err)
	}
	_ = readMessage(t, c)
	c.mu.Lock()
	old := c.subs["reuse-terminal"]
	c.mu.Unlock()
	h.hub.stopSubscription(c, old, outbox.Event{})
	if err := c.SubscribeCursorRequest(t.Context(), "reuse-terminal", h.collection.ID, nil, nil, "new-request"); err != nil {
		t.Fatal(err)
	}
	terminal := readMessage(t, c)
	if terminal.Type != "error" || terminal.RequestID != "old-request" {
		t.Fatalf("queued revocation notification = %+v", terminal)
	}
	if c.IsMessageCurrent(terminal) {
		t.Fatalf("old revocation notification remained current after reuse: %+v", terminal)
	}
	if marker := readMessage(t, c); marker.Type != "subscribed" || marker.RequestID != "new-request" {
		t.Fatalf("replacement subscription marker = %+v", marker)
	}
	h.hub.drop(c) // Session and membership revocation use the drop path.
}

func TestRevocationInvalidatesQueuedResyncButOverflowAllowsExactTerminal(t *testing.T) {
	h := newHubHarness(t, DefaultConfig())
	c := h.open(t)
	if err := c.SubscribeCursorRequest(t.Context(), "queued-resync", h.collection.ID, nil, nil, "request-r"); err != nil {
		t.Fatal(err)
	}
	_ = readMessage(t, c)
	c.mu.Lock()
	s := c.subs["queued-resync"]
	c.mu.Unlock()
	queued := Message{Type: "resync_required", SubscriptionID: s.id, RequestID: s.requestID, Generation: s.generation, EventID: "cursor-event", Sequence: 9}
	if ok, current := h.hub.enqueueSubscription(c, s, queued, nil); !ok || !current {
		t.Fatal("could not queue resync frame")
	}
	h.hub.drop(c)
	if c.IsMessageCurrent(queued) {
		t.Fatalf("revocation accepted queued cursor metadata: %+v", queued)
	}

	c2 := h.open(t)
	if err := c2.SubscribeCursorRequest(t.Context(), "overflow-terminal", h.collection.ID, nil, nil, "overflow-request"); err != nil {
		t.Fatal(err)
	}
	_ = readMessage(t, c2)
	c2.mu.Lock()
	s2 := c2.subs["overflow-terminal"]
	c2.mu.Unlock()
	h.hub.overflow(c2, s2, outbox.Event{EventID: "overflow-event", Sequence: 10})
	marker := readMessage(t, c2)
	if marker.Type != "resync_required" || !c2.IsMessageCurrent(marker) {
		t.Fatalf("exact overflow marker not accepted: %+v", marker)
	}
	forged := marker
	forged.EventID = "different-event"
	if c2.IsMessageCurrent(forged) {
		t.Fatalf("forged overflow metadata accepted: %+v", forged)
	}
	c2.Close()
	// The overflow connection remains identity-checkable while a marker is pending.
	c3 := h.open(t)
	if err := c3.SubscribeCursorRequest(t.Context(), "overflow-then-revoke", h.collection.ID, nil, nil, "overflow-request"); err != nil {
		t.Fatal(err)
	}
	_ = readMessage(t, c3)
	c3.mu.Lock()
	s3 := c3.subs["overflow-then-revoke"]
	c3.mu.Unlock()
	h.hub.overflow(c3, s3, outbox.Event{EventID: "private-watermark", Sequence: 11})
	pending := Message{Type: "resync_required", SubscriptionID: s3.id, RequestID: s3.requestID, Generation: s3.generation, EventID: "private-watermark", Sequence: 11}
	h.hub.mu.Lock()
	_, tracked := h.hub.conns[c3]
	h.hub.mu.Unlock()
	if !tracked {
		t.Fatal("overflow connection was removed before pending marker delivery")
	}
	// Hold the writer gate so the overflow marker is definitely queued, then let
	// identity revocation mark the connection before the writer can validate it.
	c3.writeMu.Lock()
	dropDone := make(chan struct{})
	go func() { defer close(dropDone); h.hub.drop(c3) }()
	deadline := time.After(time.Second)
	for c3.IsMessageCurrent(pending) {
		select {
		case <-deadline:
			t.Fatal("revocation did not invalidate the pending overflow watermark")
		default:
			time.Sleep(time.Millisecond)
		}
	}
	peer := make(chan Message, 1)
	writerDone := make(chan struct{})
	go func() {
		defer close(writerDone)
		for queuedFrame := range c3.Messages() {
			_, _ = c3.WriteAuthorizedMessageIfCurrentContext(context.Background(), queuedFrame, func(admitted Message) error { peer <- admitted; return nil })
		}
	}()
	c3.writeMu.Unlock()
	select {
	case <-dropDone:
	case <-time.After(time.Second):
		t.Fatal("identity revocation remained blocked after releasing writer gate")
	}
	select {
	case <-writerDone:
	case <-time.After(time.Second):
		t.Fatal("writer did not observe revoked overflow connection closure")
	}
	select {
	case leaked := <-peer:
		t.Fatalf("peer sink received revoked overflow metadata: %+v", leaked)
	default:
	}

	// Policy revocation uses stopSubscription; it must also supersede pending
	// overflow markers even though the connection is already closed.
	c4 := h.open(t)
	if err := c4.SubscribeCursorRequest(t.Context(), "overflow-policy-revoke", h.collection.ID, nil, nil, "policy-request"); err != nil {
		t.Fatal(err)
	}
	_ = readMessage(t, c4)
	c4.mu.Lock()
	s4 := c4.subs["overflow-policy-revoke"]
	c4.mu.Unlock()
	h.hub.overflow(c4, s4, outbox.Event{EventID: "policy-watermark", Sequence: 12})
	policyMarker := Message{Type: "resync_required", SubscriptionID: s4.id, RequestID: s4.requestID, Generation: s4.generation, EventID: "policy-watermark", Sequence: 12}
	h.hub.stopSubscription(c4, s4, outbox.Event{})
	if c4.IsMessageCurrent(policyMarker) {
		t.Fatalf("policy revocation left overflow watermark writable: %+v", policyMarker)
	}
	c4.Close()
}

func TestRevocationDoesNotReorderUnaffectedQueuedFrames(t *testing.T) {
	h := newHubHarness(t, DefaultConfig())
	c := h.open(t)
	h.subscribe(t, c, "first", "", nil)
	h.subscribe(t, c, "second", "", nil)
	c.mu.Lock()
	first, second := c.subs["first"], c.subs["second"]
	c.mu.Unlock()
	firstFrame := Message{Type: "record.updated", SubscriptionID: first.id, RequestID: first.requestID, Generation: first.generation}
	secondFrame := Message{Type: "record.updated", SubscriptionID: second.id, RequestID: second.requestID, Generation: second.generation}
	for _, item := range []struct {
		s *subscription
		m Message
	}{{first, firstFrame}, {second, secondFrame}} {
		if ok, current := h.hub.enqueueSubscription(c, item.s, item.m, nil); !ok || !current {
			t.Fatal("failed to queue ordered frame")
		}
	}
	h.hub.stopSubscription(c, first, outbox.Event{})
	gotFirst := readMessage(t, c)
	gotSecond := readMessage(t, c)
	if gotFirst.SubscriptionID != first.id || gotSecond.SubscriptionID != second.id {
		t.Fatalf("queue order changed during revocation: first=%+v second=%+v", gotFirst, gotSecond)
	}
	if c.IsMessageCurrent(gotFirst) || !c.IsMessageCurrent(gotSecond) {
		t.Fatalf("revocation validity mismatch: first=%+v second=%+v", gotFirst, gotSecond)
	}
	c.Close()
}

func TestWriterAndRevocationHaveSingleLinearizationBoundary(t *testing.T) {
	h := newHubHarness(t, DefaultConfig())
	c := h.open(t)
	if err := c.SubscribeCursorRequest(t.Context(), "paused-writer", h.collection.ID, nil, nil, "pause-request"); err != nil {
		t.Fatal(err)
	}
	_ = readMessage(t, c)
	c.mu.Lock()
	s := c.subs["paused-writer"]
	c.mu.Unlock()
	m := Message{Type: "record.updated", SubscriptionID: s.id, RequestID: s.requestID, Generation: s.generation}
	entered, release := make(chan struct{}), make(chan struct{})
	writeDone := make(chan struct{})
	go func() {
		defer close(writeDone)
		written, err := c.WriteAuthorizedMessageIfCurrentContext(context.Background(), m, func(_ Message) error {
			close(entered)
			<-release
			return nil
		})
		if err != nil || !written {
			t.Errorf("paused writer result: written=%v err=%v", written, err)
		}
	}()
	<-entered
	revokeDone := make(chan struct{})
	go func() { defer close(revokeDone); h.hub.stopSubscription(c, s, outbox.Event{}) }()
	select {
	case <-revokeDone:
	case <-time.After(time.Second):
		t.Fatal("shared policy dispatcher waited for an in-flight socket write")
	}
	if c.IsMessageCurrent(m) {
		t.Fatal("revocation did not invalidate queued generation before returning")
	}
	close(release)
	<-writeDone
	if written, err := c.WriteAuthorizedMessageIfCurrentContext(context.Background(), m, func(_ Message) error { return nil }); err != nil || written {
		t.Fatalf("revoked frame passed writer boundary: written=%v err=%v", written, err)
	}
	if terminal := readMessage(t, c); terminal.Type != "error" {
		t.Fatalf("policy revoke terminal frame = %+v", terminal)
	}
	c.Close()
}

func TestWriterRevokedBeforeAdmissionNeverStartsSocketWrite(t *testing.T) {
	h := newHubHarness(t, DefaultConfig())
	c := h.open(t)
	h.subscribe(t, c, "pre-admission", "", nil)
	c.mu.Lock()
	s := c.subs["pre-admission"]
	c.mu.Unlock()
	m := Message{Type: "record.updated", SubscriptionID: s.id, RequestID: s.requestID, Generation: s.generation}
	// Occupy the per-connection gate so the writer is paused before final state
	// validation/admission. Revocation must invalidate the generation first.
	c.writeMu.Lock()
	started := make(chan struct{})
	writeStarted := make(chan struct{}, 1)
	type writeResult struct {
		written bool
		err     error
	}
	result := make(chan writeResult, 1)
	go func() {
		close(started)
		written, err := c.WriteAuthorizedMessageIfCurrentContext(context.Background(), m, func(_ Message) error { writeStarted <- struct{}{}; return nil })
		result <- writeResult{written: written, err: err}
	}()
	<-started
	h.hub.stopSubscription(c, s, outbox.Event{})
	c.writeMu.Unlock()
	select {
	case res := <-result:
		if res.err != nil || res.written {
			t.Fatalf("writer result after pre-admission revoke: %+v", res)
		}
	case <-time.After(time.Second):
		t.Fatal("writer did not leave pre-admission barrier")
	}
	select {
	case <-writeStarted:
		t.Fatal("socket write callback started after revocation")
	default:
	}
	if terminal := readMessage(t, c); terminal.Type != "error" {
		t.Fatalf("revocation terminal frame=%+v", terminal)
	}
	c.Close()
}

func TestWriterAdmissionWinsRevocationBeforeSocketCallback(t *testing.T) {
	h := newHubHarness(t, DefaultConfig())
	c := h.open(t)
	h.subscribe(t, c, "admitted", "", nil)
	c.mu.Lock()
	s := c.subs["admitted"]
	c.mu.Unlock()
	m := Message{Type: "record.updated", SubscriptionID: s.id, RequestID: s.requestID, Generation: s.generation}
	entered, release := make(chan struct{}), make(chan struct{})
	c.afterAdmission = func() { close(entered); <-release }
	result := make(chan bool, 1)
	callbackStarted := make(chan struct{}, 1)
	go func() {
		written, _ := c.WriteAuthorizedMessageIfCurrentContext(context.Background(), m, func(_ Message) error { callbackStarted <- struct{}{}; result <- true; return nil })
		if !written {
			result <- false
		}
	}()
	<-entered // admittedFrame is set; socket callback has not started yet.
	c.mu.Lock()
	admitted := c.admittedFrame != nil && *c.admittedFrame == m
	c.mu.Unlock()
	if !admitted {
		t.Fatal("ordinary writer did not record admission before callback")
	}
	select {
	case <-callbackStarted:
		t.Fatal("socket callback started before admission barrier release")
	default:
	}
	h.hub.stopSubscription(c, s, outbox.Event{})
	close(release)
	select {
	case wrote := <-result:
		if !wrote {
			t.Fatal("revocation invalidated a frame already admitted before callback")
		}
	case <-time.After(time.Second):
		t.Fatal("admitted writer did not reach socket callback")
	}
	c.afterAdmission = nil
	c.Close()
}

func TestOverflowAdmissionAndRevocationRaceHasOneWinner(t *testing.T) {
	h := newHubHarness(t, DefaultConfig())
	event := h.append(t, h.record(t, "overflow-admission"), outbox.EventRecordCreated)
	newOverflow := func(id string) (*Connection, *subscription, Message) {
		c := h.open(t)
		h.subscribe(t, c, id, "", nil)
		c.mu.Lock()
		sub := c.subs[id]
		c.mu.Unlock()
		h.hub.overflow(c, sub, event)
		return c, sub, readMessage(t, c)
	}
	// Revoke before the overflow marker's final admission transition.
	c, _, marker := newOverflow("overflow-before")
	entered, release := make(chan struct{}), make(chan struct{})
	c.beforeAdmission = func() { close(entered); <-release }
	called := false
	result := make(chan bool, 1)
	go func() {
		ok, _ := c.WriteAuthorizedMessageIfCurrentContext(t.Context(), marker, func(_ Message) error { called = true; return nil })
		result <- ok
	}()
	<-entered
	h.hub.markConnectionRevoked(c, true)
	close(release)
	if ok := <-result; ok || called {
		t.Fatalf("overflow callback ran after revoke won admission: admitted=%v called=%v", ok, called)
	}

	// Revoke after the token is recorded but before the callback. Admission wins.
	c2, _, marker2 := newOverflow("overflow-after")
	entered2, release2 := make(chan struct{}), make(chan struct{})
	c2.afterAdmission = func() { close(entered2); <-release2 }
	called2 := false
	result2 := make(chan bool, 1)
	go func() {
		ok, _ := c2.WriteAuthorizedMessageIfCurrentContext(t.Context(), marker2, func(_ Message) error { called2 = true; return nil })
		result2 <- ok
	}()
	<-entered2
	c2.mu.Lock()
	admitted := c2.admittedFrame != nil && *c2.admittedFrame == marker2
	c2.mu.Unlock()
	if !admitted {
		t.Fatal("overflow marker did not record admission before callback")
	}
	h.hub.markConnectionRevoked(c2, true)
	close(release2)
	if ok := <-result2; !ok || !called2 {
		t.Fatalf("revocation undid admitted overflow callback: admitted=%v called=%v", ok, called2)
	}
	c.Close()
	c2.Close()
}

func TestOverflowMarkerUsesActualEventPolicyAndOwnerCollectionAccess(t *testing.T) {
	h := newHubHarness(t, DefaultConfig())
	c := h.open(t)
	h.subscribe(t, c, "record-deny", "", nil)
	deniedRecord := h.record(t, "owner-protected")
	deniedEvent := h.append(t, deniedRecord, outbox.EventRecordCreated)
	c.mu.Lock()
	deniedSub := c.subs["record-deny"]
	c.mu.Unlock()
	h.hub.overflow(c, deniedSub, deniedEvent)
	if _, err := h.f.db.ExecContext(t.Context(), `INSERT INTO policies(project_id,id,resource_type,action,resource_id,effect,expression_json,version,created_at) VALUES(?,?,'record','record.read',?,'deny','{"op":"true"}',1,?)`, h.scope.ProjectID(), uuid.NewString(), deniedRecord.ID, time.Now().UTC().Format(time.RFC3339Nano)); err != nil {
		t.Fatal(err)
	}
	deniedMarker := Message{Type: "resync_required", SubscriptionID: deniedSub.id, RequestID: deniedSub.requestID, Generation: deniedSub.generation, EventID: deniedEvent.EventID, Sequence: deniedEvent.Sequence}
	wrote, sanitized := false, false
	if written, err := c.WriteAuthorizedMessageIfCurrentContext(context.Background(), deniedMarker, func(admitted Message) error {
		wrote = true
		sanitized = admitted.Type == "resync_required" && admitted.EventID == "" && admitted.Sequence == 0
		return nil
	}); err != nil || !written || !wrote || !sanitized {
		t.Fatalf("actual-record denial did not fall back to eventless overflow marker: written=%v callback=%v sanitized=%v err=%v", written, wrote, sanitized, err)
	}
	c.Close()

	c2 := h.open(t)
	ownerCollection, err := h.records.CreateCollection(t.Context(), h.scope, "owner-resync", database.CollectionSchema{Fields: map[string]database.Field{"owner": {Type: database.FieldTypeString, Required: true}}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.f.db.ExecContext(t.Context(), `INSERT INTO policies(project_id,id,collection_id,resource_type,action,effect,expression_json,version,created_at) VALUES(?,?,?,'record','record.read','allow','{"op":"eq","field":"record.owner","compare_field":"principal.id"}',1,?)`, h.scope.ProjectID(), uuid.NewString(), ownerCollection.ID, time.Now().UTC().Format(time.RFC3339Nano)); err != nil {
		t.Fatal(err)
	}
	if err := c2.SubscribeCursorRequest(t.Context(), "owner-resync", ownerCollection.ID, nil, nil, "owner-request"); err != nil {
		t.Fatal(err)
	}
	_ = readMessage(t, c2)
	currentScope, err := h.hub.currentScope(t.Context(), c2.identitySnapshot())
	if err != nil {
		t.Fatal(err)
	}
	if err := h.hub.db.AuthorizeCollectionResync(t.Context(), currentScope, ownerCollection.ID); err != nil {
		rules, _ := policy.NewSQLiteRepository(dbx.New(h.f.db, dbx.SQLite)).ListRules(t.Context(), currentScope, "record", "record.read", ownerCollection.ID)
		t.Fatalf("owner collection resync authorization: %v; rules=%+v", err, rules)
	}
	c2.mu.Lock()
	ownerSub := c2.subs["owner-resync"]
	c2.mu.Unlock()
	h.hub.overflow(c2, ownerSub, outbox.Event{})
	ownerMarker := Message{Type: "resync_required", SubscriptionID: ownerSub.id, RequestID: ownerSub.requestID, Generation: ownerSub.generation}
	wroteOwner := false
	if written, err := c2.WriteAuthorizedMessageIfCurrentContext(context.Background(), ownerMarker, func(_ Message) error { wroteOwner = true; return nil }); err != nil || !written || !wroteOwner {
		t.Fatalf("row-dependent owner rule suppressed collection resync: written=%v callback=%v err=%v", written, wroteOwner, err)
	}
	c2.Close()
}

func TestPausedWriterDoesNotBlockOtherConnectionsOrHubState(t *testing.T) {
	cfg := DefaultConfig()
	cfg.QueueEvents = 1
	h := newHubHarness(t, cfg)
	a, b := h.open(t), h.open(t)
	h.subscribe(t, a, "writer-a", "", nil)
	h.subscribe(t, b, "writer-b", "", nil)
	a.mu.Lock()
	sa := a.subs["writer-a"]
	a.mu.Unlock()
	ma := Message{Type: "record.updated", SubscriptionID: sa.id, RequestID: sa.requestID, Generation: sa.generation}
	entered, release := make(chan struct{}), make(chan struct{})
	writerDone := make(chan struct{})
	go func() {
		defer close(writerDone)
		_, _ = a.WriteAuthorizedMessageIfCurrentContext(context.Background(), ma, func(_ Message) error { close(entered); <-release; return nil })
	}()
	<-entered
	h.hub.overflow(a, sa, outbox.Event{EventID: "writer-a-overflow", Sequence: 9})
	h.hub.dropAsync(a)
	r := h.record(t, "dispatcher-progress")
	ev := h.append(t, r, outbox.EventRecordCreated)
	pollDone := make(chan error, 1)
	go func() { pollDone <- h.hub.poll(t.Context()) }()
	select {
	case err := <-pollDone:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(time.Second):
		t.Fatal("overflow/revocation on connection A stalled the shared dispatcher")
	}
	bEvent := readMessage(t, b)
	if bEvent.EventID != ev.EventID {
		t.Fatalf("connection B did not receive its polled event: %+v", bEvent)
	}
	progress := make(chan error, 1)
	go func() {
		written, err := b.WriteAuthorizedMessageIfCurrentContext(context.Background(), bEvent, func(_ Message) error { return nil })
		if err == nil && !written {
			err = errors.New("second connection frame was not written")
		}
		progress <- err
	}()
	select {
	case err := <-progress:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(time.Second):
		t.Fatal("blocked writer on connection A stalled delivery on connection B")
	}
	statsDone := make(chan struct{})
	go func() { _ = h.hub.Stats(); close(statsDone) }()
	select {
	case <-statsDone:
	case <-time.After(time.Second):
		t.Fatal("blocked writer on connection A stalled hub Stats")
	}
	identityDone := make(chan struct{})
	go func() { h.hub.checkIdentities(t.Context()); close(identityDone) }()
	select {
	case <-identityDone:
	case <-time.After(time.Second):
		t.Fatal("blocked writer on connection A stalled identity checks")
	}
	dropDone := make(chan struct{})
	go func() { h.hub.drop(b); close(dropDone) }()
	select {
	case <-dropDone:
	case <-time.After(time.Second):
		t.Fatal("blocked writer on connection A stalled revoke/close on connection B")
	}
	close(release)
	select {
	case <-writerDone:
	case <-time.After(time.Second):
		t.Fatal("connection A writer did not finish")
	}
	select {
	case <-func() <-chan struct{} {
		done := make(chan struct{})
		go func() { h.hub.drop(a); close(done) }()
		return done
	}():
	case <-time.After(time.Second):
		t.Fatal("connection A did not finish cleanup after writer release")
	}
}

func TestOverflowForOldGenerationDoesNotDisconnectReplacement(t *testing.T) {
	h := newHubHarness(t, DefaultConfig())
	c := h.open(t)
	if err := c.SubscribeCursorRequest(t.Context(), "overflow-reuse", h.collection.ID, nil, nil, "old"); err != nil {
		t.Fatal(err)
	}
	_ = readMessage(t, c)
	c.mu.Lock()
	old := c.subs["overflow-reuse"]
	c.mu.Unlock()
	if err := c.Unsubscribe(old.id); err != nil {
		t.Fatal(err)
	}
	if err := c.SubscribeCursorRequest(t.Context(), "overflow-reuse", h.collection.ID, nil, nil, "new"); err != nil {
		t.Fatal(err)
	}
	_ = readMessage(t, c)
	h.hub.overflow(c, old, outbox.Event{EventID: "old-event", Sequence: 99})
	if c.IsClosed() {
		t.Fatal("stale overflow closed replacement subscription")
	}
	select {
	case m := <-c.Messages():
		t.Fatalf("stale overflow installed marker: %+v", m)
	default:
	}
	c.Close()
}

func TestConcurrentCloseAndSubscriptionEnqueueDoesNotPanic(t *testing.T) {
	h := newHubHarness(t, DefaultConfig())
	c := h.open(t)
	if err := c.SubscribeCursorRequest(t.Context(), "s", h.collection.ID, nil, nil, "r"); err != nil {
		t.Fatal(err)
	}
	<-c.Messages()
	c.mu.Lock()
	sub := c.subs["s"]
	c.mu.Unlock()
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i := 0; i < 32; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			for j := 0; j < 100; j++ {
				h.hub.enqueueSubscription(c, sub, Message{Type: "record.updated", SubscriptionID: "s"}, nil)
			}
		}()
	}
	wg.Add(1)
	go func() { defer wg.Done(); <-start; c.Close() }()
	close(start)
	wg.Wait()
	if !c.IsClosed() {
		t.Fatal("connection remained open")
	}
}

func TestRevocationDrainRacesWriterTakingLastQueuedFrame(t *testing.T) {
	cfg := DefaultConfig()
	cfg.QueueEvents = 1
	h := newHubHarness(t, cfg)
	c := h.open(t)
	if err := c.SubscribeCursorRequest(t.Context(), "writer-drain", h.collection.ID, nil, nil, "writer-request"); err != nil {
		t.Fatal(err)
	}
	_ = readMessage(t, c)
	c.mu.Lock()
	sub := c.subs["writer-drain"]
	c.mu.Unlock()
	queued, current := h.hub.enqueueSubscription(c, sub, Message{Type: "record.updated", SubscriptionID: sub.id}, nil)
	if !queued || !current {
		t.Fatal("could not seed queue for concurrent writer")
	}
	start := make(chan struct{})
	writerDone := make(chan struct{})
	go func() {
		defer close(writerDone)
		<-start
		for m := range c.Messages() {
			_ = c.IsMessageCurrent(m)
		}
	}()
	drainDone := make(chan struct{})
	go func() {
		defer close(drainDone)
		<-start
		h.hub.stopSubscription(c, sub, outbox.Event{})
	}()
	close(start)
	select {
	case <-drainDone:
	case <-time.After(time.Second):
		t.Fatal("revocation drain deadlocked against writer")
	}
	c.Close()
	select {
	case <-writerDone:
	case <-time.After(time.Second):
		t.Fatal("writer did not observe connection close")
	}
}

func TestHubResyncsForForeignAndPrunedCursors(t *testing.T) {
	h := newHubHarness(t, DefaultConfig())
	c := h.open(t)
	err := c.Subscribe(t.Context(), "foreign", h.collection.ID, "00000000-0000-4000-8000-000000000002", nil)
	if err != nil {
		t.Fatal(err)
	}
	if m := readMessage(t, c); m.Type != "resync_required" {
		t.Fatalf("invalid/foreign cursor marker=%+v", m)
	}
	old := h.append(t, h.record(t, "old"), outbox.EventRecordCreated)
	serviceScope, err := identity.NewServiceScope("hub-test-retention", h.scope.ProjectID())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.events.Prune(t.Context(), serviceScope, time.Now().Add(time.Hour), outbox.MaxPruneBatch); err != nil {
		t.Fatal(err)
	}
	if err := c.Unsubscribe("foreign"); err != nil {
		t.Fatal(err)
	}
	if err := c.Subscribe(t.Context(), "pruned", h.collection.ID, old.EventID, nil); err != nil {
		t.Fatal(err)
	}
	if m := readMessage(t, c); m.Type != "resync_required" {
		t.Fatalf("pruned cursor marker=%+v", m)
	}
}

func TestRetentionBoundaryCursorResumesAfterAppendOnNewConnection(t *testing.T) {
	h := newHubHarness(t, DefaultConfig())
	oldRecord := h.record(t, "old")
	old := h.append(t, oldRecord, outbox.EventRecordCreated)
	serviceScope, err := identity.NewServiceScope("retention-resume", h.scope.ProjectID())
	if err != nil {
		t.Fatal(err)
	}
	if n, err := h.events.Prune(t.Context(), serviceScope, time.Now().Add(time.Hour), outbox.MaxPruneBatch); err != nil || n != 1 {
		t.Fatalf("prune = %d %v", n, err)
	}
	firstClient := h.open(t)
	if err := firstClient.SubscribeCursorRequest(t.Context(), "get-boundary", h.collection.ID, nil, nil, "boundary-request"); err != nil {
		t.Fatal(err)
	}
	issued := readMessage(t, firstClient)
	if issued.Type != "subscribed" || issued.EventID == "" || issued.Sequence != old.Sequence {
		t.Fatalf("server did not issue the safe retention cursor: %+v", issued)
	}
	firstClient.Close()
	newRecord := h.record(t, "new")
	newEvent := h.append(t, newRecord, outbox.EventRecordCreated)
	c := h.open(t)
	if err := c.SubscribeCursorRequest(t.Context(), "resume-after-restart", h.collection.ID, &issued.EventID, nil, "resume-request"); err != nil {
		t.Fatalf("subscribe at durable boundary: %v", err)
	}
	initial := readMessage(t, c)
	if initial.Type != "subscribed" || initial.Sequence != issued.Sequence || initial.EventID != issued.EventID {
		t.Fatalf("boundary cursor response did not preserve accepted alias: %+v", initial)
	}
	if err := h.hub.poll(t.Context()); err != nil {
		t.Fatal(err)
	}
	got := readMessage(t, c)
	if got.EventID != newEvent.EventID || got.Sequence != newEvent.Sequence {
		t.Fatalf("resumed event=%+v, want %+v", got, newEvent)
	}
	c.Close()
}

func TestMetadataFreeLegacyAliasResumesAfterAppendWithoutEcho(t *testing.T) {
	h := newHubHarness(t, DefaultConfig())
	oldRecord := h.record(t, "legacy-pruned-head")
	old := h.append(t, oldRecord, outbox.EventRecordCreated)
	legacyAlias := "f2a5ab15-0d7e-4a0c-bcf1-8744e2b5ed19"
	if _, err := h.f.db.ExecContext(t.Context(), `INSERT INTO outbox_cursor_alias(project_id,event_id,sequence) VALUES(?,?,?)`, h.scope.ProjectID(), legacyAlias, old.Sequence); err != nil {
		t.Fatal(err)
	}
	if _, err := h.f.db.ExecContext(t.Context(), `UPDATE outbox_sequence SET pruned_through=? WHERE project_id=?`, old.Sequence, h.scope.ProjectID()); err != nil {
		t.Fatal(err)
	}
	if _, err := h.f.db.ExecContext(t.Context(), `DELETE FROM outbox WHERE project_id=? AND event_id=?`, h.scope.ProjectID(), old.EventID); err != nil {
		t.Fatal(err)
	}
	newRecord := h.record(t, "after-legacy-head")
	newEvent := h.append(t, newRecord, outbox.EventRecordCreated)
	c := h.open(t)
	if err := c.SubscribeCursorRequest(t.Context(), "legacy-resume", h.collection.ID, &legacyAlias, nil, "legacy-resume-request"); err != nil {
		t.Fatal(err)
	}
	ack := readMessage(t, c)
	if ack.Type != "subscribed" || ack.EventID != "" || ack.Sequence != 0 {
		t.Fatalf("legacy continuation echoed an unscoped cursor or forced resync: %+v", ack)
	}
	if err := h.hub.poll(t.Context()); err != nil {
		t.Fatal(err)
	}
	got := readMessage(t, c)
	if got.EventID != newEvent.EventID || got.Sequence != newEvent.Sequence {
		t.Fatalf("legacy cursor did not resume retained event: got=%+v want=%+v", got, newEvent)
	}
	c.Close()
}

func TestQueuedEventBearingWatermarkRechecksCurrentPolicyBeforeWrite(t *testing.T) {
	h := newHubHarness(t, DefaultConfig())
	record := h.record(t, "policy-revoked-before-write")
	event := h.append(t, record, outbox.EventRecordCreated)
	c := h.open(t)
	if err := c.SubscribeCursorRequest(t.Context(), "queued-policy-marker", h.collection.ID, &event.EventID, nil, "queued-policy-request"); err != nil {
		t.Fatal(err)
	}
	queued := readMessage(t, c)
	if queued.EventID != event.EventID {
		t.Fatalf("initial cursor marker=%+v", queued)
	}
	h.subscribe(t, c, "unrelated-subscription", "", nil)
	if _, err := h.f.db.ExecContext(t.Context(), `INSERT INTO policies(project_id,id,resource_type,action,resource_id,effect,expression_json,version,created_at) VALUES(?,hex(randomblob(16)),'record','record.read',?,'deny','{"op":"true"}',1,?)`, h.scope.ProjectID(), record.ID, time.Now().UTC().Format(time.RFC3339Nano)); err != nil {
		t.Fatal(err)
	}
	wrote, sanitized := false, false
	valid, err := c.WriteAuthorizedMessageIfCurrentContext(t.Context(), queued, func(admitted Message) error {
		wrote = true
		sanitized = admitted.Type == "resync_required" && admitted.EventID == "" && admitted.Sequence == 0
		return nil
	})
	if err != nil || !valid || !wrote || !sanitized {
		t.Fatalf("queued marker was not sanitized after policy revocation: valid=%v wrote=%v sanitized=%v err=%v", valid, wrote, sanitized, err)
	}
	deadline := time.Now().Add(time.Second)
	for c.IsClosed() && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	if c.IsClosed() {
		t.Fatal("row-specific cursor denial closed unrelated subscriptions")
	}
	other := h.record(t, "still-subscribed")
	otherEvent := h.append(t, other, outbox.EventRecordCreated)
	if err := h.hub.poll(t.Context()); err != nil {
		t.Fatal(err)
	}
	notification := readMessage(t, c)
	if notification.EventID != otherEvent.EventID {
		t.Fatalf("unrelated subscription stopped after cursor denial: %+v", notification)
	}
	c.Close()
}

func TestEventlessSubscribeDoesNotAdvanceConnectionOrderingFence(t *testing.T) {
	h := newHubHarness(t, DefaultConfig())
	other, err := h.records.CreateCollection(t.Context(), h.scope, "fence-other", database.CollectionSchema{Fields: map[string]database.Field{}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.f.db.ExecContext(t.Context(), `INSERT INTO policies(project_id,id,collection_id,resource_type,action,effect,expression_json,version,created_at) VALUES(?,?,?,'record','record.read','allow','{"op":"true"}',1,?)`, h.scope.ProjectID(), uuid.NewString(), other.ID, time.Now().UTC().Format(time.RFC3339Nano)); err != nil {
		t.Fatal(err)
	}
	record := h.record(t, "fence-visible")
	event := h.append(t, record, outbox.EventRecordCreated)
	c := h.open(t)
	if err := c.SubscribeCursorRequest(t.Context(), "foreign-eventless", other.ID, nil, nil, "foreign-eventless-request"); err != nil {
		t.Fatal(err)
	}
	foreign := readMessage(t, c)
	if foreign.EventID != "" || foreign.Sequence != 0 {
		t.Fatalf("foreign watermark disclosed sequence: %+v", foreign)
	}
	c.mu.Lock()
	fence := c.lastSequenceQueued
	c.mu.Unlock()
	if fence != 0 {
		t.Fatalf("eventless subscribed frame advanced fence to %d", fence)
	}
	if err := c.SubscribeCursorRequest(t.Context(), "visible-event", h.collection.ID, &event.EventID, nil, "visible-event-request"); err != nil {
		t.Fatal(err)
	}
	visible := readMessage(t, c)
	if visible.EventID != event.EventID || visible.Sequence != event.Sequence || visible.Type != "subscribed" {
		t.Fatalf("older authorized cursor was spuriously resynced: %+v", visible)
	}
	c.Close()
}

func TestRetentionMarkerAuthorizationFailureDoesNotAdvanceReplayCursor(t *testing.T) {
	h := newHubHarness(t, DefaultConfig())
	first := h.record(t, "old-before-prune")
	_ = h.append(t, first, outbox.EventRecordCreated)
	second := h.record(t, "retained-after-prune")
	_ = h.append(t, second, outbox.EventRecordCreated)
	old := time.Now().UTC().Add(-48 * time.Hour).Format(time.RFC3339Nano)
	if _, err := h.f.db.ExecContext(t.Context(), `UPDATE outbox SET created_at=? WHERE resource_id=?`, old, first.ID); err != nil {
		t.Fatal(err)
	}
	c := h.open(t)
	zero := ""
	if err := c.SubscribeCursorRequest(t.Context(), "retention-failure", h.collection.ID, &zero, nil, "retention-failure-request"); err != nil {
		t.Fatal(err)
	}
	_ = readMessage(t, c)
	scope, err := identity.NewServiceScope("retention-failure", h.scope.ProjectID())
	if err != nil {
		t.Fatal(err)
	}
	if n, err := h.events.Prune(t.Context(), scope, time.Now().UTC().Add(-time.Hour), outbox.MaxPruneBatch); err != nil || n != 1 {
		t.Fatalf("prune = %d %v, want 1", n, err)
	}
	policies := &failOncePolicyRepository{base: policy.NewSQLiteRepository(dbx.New(h.f.db, dbx.SQLite)), failCollection: h.collection.ID}
	policies.fail.Store(true)
	h.hub.db = database.NewService(h.records, policies)
	if err := h.hub.poll(t.Context()); err != nil {
		t.Fatal(err)
	}
	c.mu.Lock()
	after := c.subs["retention-failure"].after
	c.mu.Unlock()
	if after != 0 {
		t.Fatalf("replay advanced to %d after marker authorization failed", after)
	}
	select {
	case m := <-c.Messages():
		t.Fatalf("event delivered without resync marker authorization: %+v", m)
	default:
	}
	c.Close()
}

func TestRetentionResyncAllowsOwnerScopedCollectionGrantWithoutForeignWatermark(t *testing.T) {
	h := newHubHarness(t, DefaultConfig())
	ownerCollection, err := h.records.CreateCollection(t.Context(), h.scope, "retention-owner", database.CollectionSchema{Fields: map[string]database.Field{"owner": {Type: database.FieldTypeString, Required: true}}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.f.db.ExecContext(t.Context(), `INSERT INTO policies(project_id,id,collection_id,resource_type,action,effect,expression_json,version,created_at) VALUES(?,?,?,'record','record.read','allow','{"op":"eq","field":"record.owner","compare_field":"principal.id"}',1,?)`, h.scope.ProjectID(), uuid.NewString(), ownerCollection.ID, time.Now().UTC().Format(time.RFC3339Nano)); err != nil {
		t.Fatal(err)
	}
	_ = h.record(t, "pruned-from-another-collection")
	c := h.open(t)
	zero := ""
	if err := c.SubscribeCursorRequest(t.Context(), "owner-retention", ownerCollection.ID, &zero, nil, "owner-retention-request"); err != nil {
		t.Fatal(err)
	}
	_ = readMessage(t, c)
	serviceScope, err := identity.NewServiceScope("retention-test", h.scope.ProjectID())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.events.Prune(t.Context(), serviceScope, time.Now().Add(time.Hour), outbox.MaxPruneBatch); err != nil {
		t.Fatal(err)
	}
	if err := h.hub.poll(t.Context()); err != nil {
		t.Fatal(err)
	}
	marker := readMessage(t, c)
	if marker.Type != "resync_required" || marker.EventID != "" || marker.Sequence != 0 {
		t.Fatalf("retention resync leaked foreign watermark: %+v", marker)
	}
	if c.IsClosed() {
		t.Fatal("authorized owner-scoped subscriber was closed during retention resync")
	}
	c.Close()
}

func TestRetentionOverflowKeepsAuthorizedEventlessMarker(t *testing.T) {
	cfg := DefaultConfig()
	cfg.QueueEvents = 1
	h := newHubHarness(t, cfg)
	other, err := h.records.CreateCollection(t.Context(), h.scope, "overflow-retention-target", database.CollectionSchema{Fields: map[string]database.Field{}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.f.db.ExecContext(t.Context(), `INSERT INTO policies(project_id,id,collection_id,resource_type,action,effect,expression_json,version,created_at) VALUES(?,hex(randomblob(16)),?,'record','record.read','allow','{"op":"true"}',1,?)`, h.scope.ProjectID(), other.ID, time.Now().UTC().Format(time.RFC3339Nano)); err != nil {
		t.Fatal(err)
	}
	_ = h.record(t, "retained-from-another-collection")
	c := h.open(t)
	zero := ""
	if err := c.SubscribeCursorRequest(t.Context(), "retention-overflow", other.ID, &zero, nil, "retention-overflow-request"); err != nil {
		t.Fatal(err)
	}
	_ = readMessage(t, c)
	c.mu.Lock()
	sub := c.subs["retention-overflow"]
	c.mu.Unlock()
	if queued, current := h.hub.enqueueSubscription(c, sub, Message{Type: "queued-fill", SubscriptionID: sub.id}, nil); !queued || !current {
		t.Fatal("could not fill test queue")
	}
	service, err := identity.NewServiceScope("retention-overflow", h.scope.ProjectID())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.events.Prune(t.Context(), service, time.Now().Add(time.Hour), outbox.MaxPruneBatch); err != nil {
		t.Fatal(err)
	}
	if err := h.hub.poll(t.Context()); err != nil {
		t.Fatal(err)
	}
	marker := readMessage(t, c)
	if marker.Type != "resync_required" || marker.EventID != "" || marker.Sequence != 0 {
		t.Fatalf("overflow replaced safe marker with project watermark: %+v", marker)
	}
	written := false
	ok, err := c.WriteAuthorizedMessageIfCurrentContext(t.Context(), marker, func(_ Message) error { written = true; return nil })
	if err != nil || !ok || !written {
		t.Fatalf("authorized eventless overflow marker rejected: admitted=%v written=%v err=%v", ok, written, err)
	}
	c.Close()
}

func TestHubUsesCurrentPolicyFilterAndMembership(t *testing.T) {
	h := newHubHarness(t, DefaultConfig())
	c := h.open(t)
	show := policy.String("show")
	filter := policy.Expression{Op: policy.OpEqual, Field: "record.label", Value: &show}
	h.subscribe(t, c, "filtered", "", &filter)
	r := h.record(t, "hide")
	h.append(t, r, outbox.EventRecordCreated)
	h.hub.poll(t.Context())
	select {
	case m := <-c.Messages():
		t.Fatalf("filter mismatch delivered %+v", m)
	default:
	}
	updated, err := h.records.UpdateRecord(t.Context(), h.scope, h.collection.ID, r.ID, r.Version, map[string]json.RawMessage{"label": json.RawMessage(`"show"`)})
	if err != nil {
		t.Fatal(err)
	}
	e := h.append(t, updated, outbox.EventRecordUpdated)
	h.hub.poll(t.Context())
	if m := readMessage(t, c); m.EventID != e.EventID {
		t.Fatalf("filtered message=%+v, want %s", m, e.EventID)
	}
	if _, err := h.f.db.ExecContext(t.Context(), `UPDATE policies SET effect='deny' WHERE project_id=? AND collection_id=? AND action='record.read'`, h.scope.ProjectID(), h.collection.ID); err != nil {
		t.Fatal(err)
	}
	latest, err := h.records.UpdateRecord(t.Context(), h.scope, h.collection.ID, r.ID, updated.Version, map[string]json.RawMessage{"label": json.RawMessage(`"show"`)})
	if err != nil {
		t.Fatal(err)
	}
	h.append(t, latest, outbox.EventRecordUpdated)
	h.hub.poll(t.Context())
	if m := readMessage(t, c); m.Type != "error" || m.SubscriptionID != "filtered" || m.EventID != "" || m.ResourceID != "" || m.CollectionID != "" {
		t.Fatalf("revoked policy should stop its subscription: %+v", m)
	}
	if got := h.hub.Stats().Subscriptions; got != 0 {
		t.Fatalf("subscriptions after policy denial=%d", got)
	}
	if _, err := h.f.db.ExecContext(t.Context(), `DELETE FROM memberships WHERE project_id=? AND principal_type=? AND principal_id=?`, h.scope.ProjectID(), h.id.principal.Principal().Type(), h.id.principal.Principal().ID()); err != nil {
		t.Fatal(err)
	}
	h.hub.checkIdentities(t.Context())
	deadline := time.After(time.Second)
	for h.hub.Stats().Connections != 0 {
		select {
		case <-deadline:
			t.Fatalf("connections after membership revoke=%d", h.hub.Stats().Connections)
		case <-time.After(time.Millisecond):
		}
	}
}

func TestFilteredDeleteNeverExposesDeniedResourceCursor(t *testing.T) {
	h := newHubHarness(t, DefaultConfig())
	show := policy.String("show")
	filter := policy.Expression{Op: policy.OpEqual, Field: "record.label", Value: &show}
	c := h.open(t)
	h.subscribe(t, c, "filtered-delete", "", &filter)
	hidden := h.record(t, "hidden")
	if err := h.records.DeleteRecord(t.Context(), h.scope, h.collection.ID, hidden.ID, hidden.Version); err != nil {
		t.Fatal(err)
	}
	if _, err := h.f.db.ExecContext(t.Context(), `INSERT INTO policies(project_id,id,resource_type,action,resource_id,effect,expression_json,version,created_at) VALUES(?,hex(randomblob(16)),'record','record.read',?,'deny','{"op":"true"}',1,?)`, h.scope.ProjectID(), hidden.ID, time.Now().UTC().Format(time.RFC3339Nano)); err != nil {
		t.Fatal(err)
	}
	if err := h.hub.poll(t.Context()); err != nil {
		t.Fatal(err)
	}
	select {
	case marker := <-c.messages:
		t.Fatalf("denied filtered delete caused notification: %+v", marker)
	case <-time.After(20 * time.Millisecond):
	}
	c.Close()
}

func TestFilteredOwnerDeleteInvalidatesOnlyPreviouslyVisibleOwnerSnapshot(t *testing.T) {
	h := newHubHarness(t, DefaultConfig())
	collection, err := h.records.CreateCollection(t.Context(), h.scope, "owner-delete", database.CollectionSchema{Fields: map[string]database.Field{
		"label": {Type: database.FieldTypeString, Required: true},
		"owner": {Type: database.FieldTypeString, Required: true},
	}})
	if err != nil {
		t.Fatal(err)
	}
	ownerID := h.id.principal.Principal().ID()
	if _, err := h.f.db.ExecContext(t.Context(), `INSERT INTO policies(project_id,id,collection_id,resource_type,action,effect,expression_json,version,created_at) VALUES(?,?,?,'record','record.read','allow','{"op":"eq","field":"record.owner","compare_field":"principal.id"}',1,?)`, h.scope.ProjectID(), uuid.NewString(), collection.ID, time.Now().UTC().Format(time.RFC3339Nano)); err != nil {
		t.Fatal(err)
	}
	if _, err := h.f.db.ExecContext(t.Context(), `INSERT INTO policies(project_id,id,collection_id,resource_type,action,effect,expression_json,version,created_at) VALUES(?,?,?,'record','record.delete','allow','{"op":"true"}',1,?)`, h.scope.ProjectID(), uuid.NewString(), collection.ID, time.Now().UTC().Format(time.RFC3339Nano)); err != nil {
		t.Fatal(err)
	}
	owned, err := h.records.CreateRecord(t.Context(), h.scope, collection.ID, map[string]json.RawMessage{"label": json.RawMessage(`"show"`), "owner": json.RawMessage(`"` + ownerID + `"`)})
	if err != nil {
		t.Fatal(err)
	}
	other, err := h.records.CreateRecord(t.Context(), h.scope, collection.ID, map[string]json.RawMessage{"label": json.RawMessage(`"show"`), "owner": json.RawMessage(`"another-owner"`)})
	if err != nil {
		t.Fatal(err)
	}
	show := policy.String("show")
	filter := policy.Expression{Op: policy.OpEqual, Field: "record.label", Value: &show}
	latest, ok, err := h.events.Latest(t.Context(), h.scope)
	if err != nil || !ok {
		t.Fatalf("latest owner event=%+v ok=%v err=%v", latest, ok, err)
	}
	c := h.open(t)
	if err := c.SubscribeCursorRequest(t.Context(), "owner-delete", collection.ID, &latest.EventID, &filter, "owner-delete-request"); err != nil {
		t.Fatal(err)
	}
	_ = readMessage(t, c)
	if err := h.dbService.DeleteRecord(t.Context(), h.scope, collection.ID, owned.ID, owned.Version); err != nil {
		t.Fatal(err)
	}
	var tombstoneJSON string
	if err := h.f.db.QueryRowContext(t.Context(), `SELECT data_json FROM record_tombstones WHERE project_id=? AND collection_id=? AND record_id=?`, h.scope.ProjectID(), collection.ID, owned.ID).Scan(&tombstoneJSON); err != nil {
		t.Fatal(err)
	}
	var snapshot map[string]json.RawMessage
	if err := json.Unmarshal([]byte(tombstoneJSON), &snapshot); err != nil {
		t.Fatal(err)
	}
	if len(snapshot) != 1 || len(snapshot["owner"]) == 0 || len(snapshot["label"]) != 0 {
		t.Fatalf("delete tombstone retained fields outside policy authorization: %s", tombstoneJSON)
	}
	if err := h.hub.poll(t.Context()); err != nil {
		t.Fatal(err)
	}
	ownerDelete := readMessage(t, c)
	if ownerDelete.Type != "resync_required" || ownerDelete.EventID != "" || ownerDelete.ResourceID != "" {
		t.Fatalf("owner delete should cause eventless snapshot invalidation: %+v", ownerDelete)
	}
	if err := h.dbService.DeleteRecord(t.Context(), h.scope, collection.ID, other.ID, other.Version); err != nil {
		t.Fatal(err)
	}
	if err := h.hub.poll(t.Context()); err != nil {
		t.Fatal(err)
	}
	select {
	case m := <-c.Messages():
		t.Fatalf("other-owner deletion leaked activity: %+v", m)
	case <-time.After(20 * time.Millisecond):
	}
	serviceScope, err := identity.NewServiceScope("delete-retention-test", h.scope.ProjectID())
	if err != nil {
		t.Fatal(err)
	}
	if removed, err := h.events.Prune(t.Context(), serviceScope, time.Now().Add(time.Hour), 1); err != nil || removed != 1 {
		t.Fatalf("prune create event batch=%d err=%v", removed, err)
	}
	var remaining int
	if err := h.f.db.QueryRowContext(t.Context(), `SELECT count(*) FROM record_tombstones WHERE project_id=?`, h.scope.ProjectID()).Scan(&remaining); err != nil {
		t.Fatal(err)
	}
	if remaining != 2 {
		t.Fatalf("pruning a create event removed unrelated tombstones: %d remain, want 2", remaining)
	}
	if _, err := h.events.Prune(t.Context(), serviceScope, time.Now().Add(time.Hour), 1); err != nil {
		t.Fatal(err)
	}
	if _, err := h.events.Prune(t.Context(), serviceScope, time.Now().Add(time.Hour), 1); err != nil {
		t.Fatal(err)
	}
	if err := h.f.db.QueryRowContext(t.Context(), `SELECT count(*) FROM record_tombstones WHERE project_id=?`, h.scope.ProjectID()).Scan(&remaining); err != nil {
		t.Fatal(err)
	}
	if remaining != 1 {
		t.Fatalf("pruning first delete event left %d tombstones, want one", remaining)
	}
	if _, err := h.events.Prune(t.Context(), serviceScope, time.Now().Add(time.Hour), 1); err != nil {
		t.Fatal(err)
	}
	if err := h.f.db.QueryRowContext(t.Context(), `SELECT count(*) FROM record_tombstones WHERE project_id=?`, h.scope.ProjectID()).Scan(&remaining); err != nil {
		t.Fatal(err)
	}
	if remaining != 0 {
		t.Fatalf("pruning matching delete events left %d authorization tombstones", remaining)
	}
	c.Close()
}

func TestLegacyDeleteWithoutTombstoneProducesSafeReplayCue(t *testing.T) {
	h := newHubHarness(t, DefaultConfig())
	record := h.record(t, "legacy-delete")
	created := h.append(t, record, outbox.EventRecordCreated)
	c := h.open(t)
	if err := c.SubscribeCursorRequest(t.Context(), "legacy-delete-sub", h.collection.ID, &created.EventID, nil, "legacy-delete-request"); err != nil {
		t.Fatal(err)
	}
	if marker := readMessage(t, c); marker.Type != "subscribed" {
		t.Fatalf("initial cursor marker = %+v", marker)
	}
	if err := h.records.DeleteRecord(t.Context(), h.scope, h.collection.ID, record.ID, record.Version); err != nil {
		t.Fatal(err)
	}
	if _, err := h.f.db.ExecContext(t.Context(), `DELETE FROM record_tombstones WHERE project_id=? AND collection_id=? AND record_id=?`, h.scope.ProjectID(), h.collection.ID, record.ID); err != nil {
		t.Fatal(err)
	}
	if err := h.hub.poll(t.Context()); err != nil {
		t.Fatal(err)
	}
	cue := readMessage(t, c)
	if cue.Type != "resync_required" || cue.EventID != "" || cue.Sequence != 0 || cue.ResourceID != "" {
		t.Fatalf("legacy delete replay exposed no safe eventless cue: %+v", cue)
	}
	c.mu.Lock()
	active := c.subs["legacy-delete-sub"] != nil
	c.mu.Unlock()
	if !active {
		t.Fatal("legacy delete metadata absence removed the authorized subscription")
	}
	c.Close()
}

func TestLegacyDeleteWithoutUnconditionalReadDoesNotCue(t *testing.T) {
	h := newHubHarness(t, DefaultConfig())
	record := h.record(t, "legacy-delete-row-policy")
	created := h.append(t, record, outbox.EventRecordCreated)
	c := h.open(t)
	if err := c.SubscribeCursorRequest(t.Context(), "legacy-delete-row-sub", h.collection.ID, &created.EventID, nil, "legacy-delete-row-request"); err != nil {
		t.Fatal(err)
	}
	_ = readMessage(t, c)
	if err := h.records.DeleteRecord(t.Context(), h.scope, h.collection.ID, record.ID, record.Version); err != nil {
		t.Fatal(err)
	}
	if _, err := h.f.db.ExecContext(t.Context(), `DELETE FROM record_tombstones WHERE project_id=? AND collection_id=? AND record_id=?`, h.scope.ProjectID(), h.collection.ID, record.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := h.f.db.ExecContext(t.Context(), `DELETE FROM policies WHERE project_id=? AND collection_id=? AND action='record.read'`, h.scope.ProjectID(), h.collection.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := h.f.db.ExecContext(t.Context(), `INSERT INTO policies(project_id,id,collection_id,resource_type,action,effect,expression_json,version,created_at) VALUES(?,hex(randomblob(16)),?,'record','record.read','allow','{"op":"eq","field":"record.label","compare_field":"principal.id"}',1,?)`, h.scope.ProjectID(), h.collection.ID, time.Now().UTC().Format(time.RFC3339Nano)); err != nil {
		t.Fatal(err)
	}
	if err := h.hub.db.AuthorizeLegacyDeleteResync(t.Context(), h.scope, h.collection.ID, record.ID); !errors.Is(err, database.ErrLegacyDeleteHidden) {
		t.Fatalf("row-dependent legacy authorization = %v", err)
	}
	if err := h.hub.poll(t.Context()); err != nil {
		t.Fatal(err)
	}
	select {
	case message := <-c.Messages():
		t.Fatalf("row-dependent legacy delete produced activity cue: %+v", message)
	case <-time.After(50 * time.Millisecond):
	}
	c.mu.Lock()
	active := c.subs["legacy-delete-row-sub"] != nil
	c.mu.Unlock()
	if !active {
		t.Fatal("unavailable legacy row policy dropped the subscription")
	}
	c.Close()
}

func TestLegacyReplayCheckpointRefreshesOwnerSnapshotsWithoutRowActivity(t *testing.T) {
	h := newHubHarness(t, DefaultConfig())
	ctx := t.Context()
	adminService := admin.NewService(dbx.New(h.f.db, dbx.SQLite), h.f.auth)
	invitation, err := adminService.CreateInvitation(ctx, h.scope, "unrelated-owner@example.test")
	if err != nil {
		t.Fatal(err)
	}
	if err := h.f.auth.CompleteInvitation(ctx, h.scope.ProjectID(), invitation.Token, ticketPassword); err != nil {
		t.Fatal(err)
	}
	if err := adminService.GrantRole(ctx, h.scope, identity.PrincipalUser, invitation.UserID, "application user"); err != nil {
		t.Fatal(err)
	}
	credentials, err := h.f.auth.AuthenticateUser(ctx, h.scope.ProjectID(), "unrelated-owner@example.test", ticketPassword)
	if err != nil {
		t.Fatal(err)
	}
	principal, err := h.f.auth.ValidateAccess(ctx, credentials.AccessToken)
	if err != nil {
		t.Fatal(err)
	}
	otherScope, err := h.f.auth.ResolveProjectScope(ctx, principal, h.scope.ProjectID())
	if err != nil {
		t.Fatal(err)
	}
	otherTicket, err := h.hub.tickets.Issue(ctx, credentials.AccessToken, h.scope.ProjectID())
	if err != nil {
		t.Fatal(err)
	}
	otherIdentity, err := h.hub.tickets.Consume(ctx, otherTicket.Value)
	if err != nil {
		t.Fatal(err)
	}
	collection, err := h.records.CreateCollection(ctx, h.scope, "legacy-owner-cutover", database.CollectionSchema{Fields: map[string]database.Field{
		"owner": {Type: database.FieldTypeString, Required: true}, "label": {Type: database.FieldTypeString, Required: true},
	}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.f.db.ExecContext(ctx, `INSERT INTO policies(project_id,id,collection_id,resource_type,action,effect,expression_json,version,created_at) VALUES(?,hex(randomblob(16)),?,'record','record.read','allow','{"op":"eq","field":"record.owner","compare_field":"principal.id"}',1,?)`, h.scope.ProjectID(), collection.ID, time.Now().UTC().Format(time.RFC3339Nano)); err != nil {
		t.Fatal(err)
	}
	ownerID := h.scope.Principal().ID()
	otherOwnerID := otherScope.Principal().ID()
	create := func(owner, label string) database.Record {
		t.Helper()
		record, createErr := h.records.CreateRecord(ctx, h.scope, collection.ID, map[string]json.RawMessage{
			"owner": json.RawMessage(`"` + owner + `"`), "label": json.RawMessage(`"` + label + `"`),
		})
		if createErr != nil {
			t.Fatal(createErr)
		}
		return record
	}
	deletedOwnerRow := create(ownerID, "deleted-before-tombstones")
	_ = h.append(t, deletedOwnerRow, outbox.EventRecordCreated)
	otherOwnerRow := create(otherOwnerID, "unrelated-owner-row")
	otherCursor := h.append(t, otherOwnerRow, outbox.EventRecordCreated)
	ownerAnchor := create(ownerID, "owner-anchor")
	ownerCursor := h.append(t, ownerAnchor, outbox.EventRecordCreated)
	if err := h.records.DeleteRecord(ctx, h.scope, collection.ID, deletedOwnerRow.ID, deletedOwnerRow.Version); err != nil {
		t.Fatal(err)
	}
	deleteEvent := h.append(t, deletedOwnerRow, outbox.EventRecordDeleted)
	if _, err := h.f.db.ExecContext(ctx, `DELETE FROM record_tombstones WHERE project_id=? AND collection_id=? AND record_id=?`, h.scope.ProjectID(), collection.ID, deletedOwnerRow.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := h.f.db.ExecContext(ctx, `INSERT INTO outbox_replay_checkpoints(project_id,sequence) VALUES(?,?)`, h.scope.ProjectID(), deleteEvent.Sequence); err != nil {
		t.Fatal(err)
	}

	ownerClient := h.open(t)
	otherClient, err := h.hub.Open(ctx, otherIdentity)
	if err != nil {
		t.Fatal(err)
	}
	if err := ownerClient.SubscribeCursorRequest(ctx, "cutover-owner", collection.ID, &ownerCursor.EventID, nil, "owner-request"); err != nil {
		t.Fatal(err)
	}
	if err := otherClient.SubscribeCursorRequest(ctx, "cutover-other", collection.ID, &otherCursor.EventID, nil, "other-request"); err != nil {
		t.Fatal(err)
	}
	if ownerAck, otherAck := readMessage(t, ownerClient), readMessage(t, otherClient); ownerAck.EventID != ownerCursor.EventID || otherAck.EventID != otherCursor.EventID {
		t.Fatalf("valid pre-cutover cursors were not accepted: owner=%+v unrelated=%+v", ownerAck, otherAck)
	}
	if err := h.hub.poll(ctx); err != nil {
		t.Fatal(err)
	}
	for name, client := range map[string]*Connection{"row-owner": ownerClient, "unrelated-owner": otherClient} {
		cue := readMessage(t, client)
		if cue.Type != "resync_required" || cue.EventID != "" || cue.Sequence != 0 || cue.CollectionID != "" || cue.ResourceID != "" {
			t.Fatalf("%s received row-specific legacy activity instead of a generic migration cue: %+v", name, cue)
		}
		client.mu.Lock()
		after := client.subs["cutover-"+map[string]string{"row-owner": "owner", "unrelated-owner": "other"}[name]].after
		client.mu.Unlock()
		if after != deleteEvent.Sequence {
			t.Fatalf("%s replay offset=%d, want cutover %d", name, after, deleteEvent.Sequence)
		}
	}
	if err := h.hub.poll(ctx); err != nil {
		t.Fatal(err)
	}
	for name, client := range map[string]*Connection{"row-owner": ownerClient, "unrelated-owner": otherClient} {
		select {
		case message := <-client.Messages():
			t.Fatalf("%s received a second legacy-cutover cue: %+v", name, message)
		case <-time.After(20 * time.Millisecond):
		}
	}

	postCutover := create(ownerID, "post-cutover")
	postEvent := h.append(t, postCutover, outbox.EventRecordCreated)
	fresh := h.open(t)
	if err := fresh.SubscribeCursorRequest(ctx, "fresh-after-cutover", collection.ID, &postEvent.EventID, nil, "fresh-request"); err != nil {
		t.Fatal(err)
	}
	freshAck := readMessage(t, fresh)
	if freshAck.Type != "subscribed" || freshAck.EventID != postEvent.EventID {
		t.Fatalf("post-cutover cursor did not use ordinary replay semantics: %+v", freshAck)
	}
	ownerClient.Close()
	otherClient.Close()
	fresh.Close()
}

func TestSchema16TombstonedDeleteReplaysWithoutMigrationCue(t *testing.T) {
	h := newHubHarness(t, DefaultConfig())
	ctx := t.Context()
	collection, err := h.records.CreateCollection(ctx, h.scope, "schema16-replay", database.CollectionSchema{Fields: map[string]database.Field{
		"owner": {Type: database.FieldTypeString, Required: true},
	}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.f.db.ExecContext(ctx, `INSERT INTO policies(project_id,id,collection_id,resource_type,action,effect,expression_json,version,created_at) VALUES(?,hex(randomblob(16)),?,'record','record.read','allow','{"op":"eq","field":"record.owner","compare_field":"principal.id"}',1,?)`, h.scope.ProjectID(), collection.ID, time.Now().UTC().Format(time.RFC3339Nano)); err != nil {
		t.Fatal(err)
	}
	anchor, err := h.records.CreateRecord(ctx, h.scope, collection.ID, map[string]json.RawMessage{"owner": json.RawMessage(`"` + h.scope.Principal().ID() + `"`)})
	if err != nil {
		t.Fatal(err)
	}
	created := h.append(t, anchor, outbox.EventRecordCreated)
	record, err := h.records.CreateRecord(ctx, h.scope, collection.ID, map[string]json.RawMessage{"owner": json.RawMessage(`"` + h.scope.Principal().ID() + `"`)})
	if err != nil {
		t.Fatal(err)
	}
	_ = h.append(t, record, outbox.EventRecordCreated)
	deleteWithSnapshot, ok := h.records.(interface {
		DeleteRecordWithSnapshot(context.Context, identity.ProjectScope, string, string, int64, map[string]json.RawMessage) error
	})
	if !ok {
		t.Fatal("test repository does not support tombstone snapshots")
	}
	if err := deleteWithSnapshot.DeleteRecordWithSnapshot(ctx, h.scope, collection.ID, record.ID, record.Version, map[string]json.RawMessage{
		"owner": json.RawMessage(`"` + h.scope.Principal().ID() + `"`),
	}); err != nil {
		t.Fatal(err)
	}
	deleted := h.append(t, record, outbox.EventRecordDeleted)
	if len(deleted.DeleteSnapshot) == 0 {
		t.Fatal("schema-16-style delete has no authorization tombstone")
	}
	allowedDelete, authErr := h.dbService.AuthorizeRecordDeleteSnapshot(ctx, h.scope, collection.ID, record.ID, deleted.DeleteSnapshot, nil)
	if authErr != nil || !allowedDelete {
		t.Fatalf("tombstoned delete authorization = %v, %v; snapshot=%s principal=%s", allowedDelete, authErr, deleted.DeleteSnapshot, h.scope.Principal().ID())
	}
	events, err := h.events.ListAfter(ctx, h.scope, created.Sequence, 10)
	if err != nil || len(events) != 2 || events[1].Sequence != deleted.Sequence {
		t.Fatalf("schema-16 replay page=%+v err=%v, want both post-cursor events", events, err)
	}
	client := h.open(t)
	cursor := created.EventID
	if err := client.SubscribeCursorRequest(ctx, "schema16-sub", collection.ID, &cursor, nil, "schema16-request"); err != nil {
		t.Fatal(err)
	}
	ack := readMessage(t, client)
	if ack.Type != "subscribed" || ack.Sequence != created.Sequence {
		t.Fatalf("schema-16 cursor was not accepted: %+v", ack)
	}
	if err := h.hub.poll(ctx); err != nil {
		t.Fatal(err)
	}
	replayed := readMessage(t, client)
	if replayed.Type != string(outbox.EventRecordDeleted) || replayed.EventID != deleted.EventID || replayed.Sequence != deleted.Sequence {
		t.Fatalf("tombstone-backed schema-16 delete did not replay normally: %+v, want event %s at %d", replayed, deleted.EventID, deleted.Sequence)
	}
	client.Close()
}

func TestMigrationCheckpointHidesPrivateUpdateVersusDeleteWireTrace(t *testing.T) {
	trace := func(t *testing.T, privateEvent outbox.EventType) []Message {
		t.Helper()
		h := newHubHarness(t, DefaultConfig())
		ctx := t.Context()
		collection, err := h.records.CreateCollection(ctx, h.scope, "migration-privacy", database.CollectionSchema{Fields: map[string]database.Field{
			"owner": {Type: database.FieldTypeString, Required: true},
		}})
		if err != nil {
			t.Fatal(err)
		}
		visible, err := h.records.CreateRecord(ctx, h.scope, collection.ID, map[string]json.RawMessage{
			"owner": json.RawMessage(`"` + h.scope.Principal().ID() + `"`),
		})
		if err != nil {
			t.Fatal(err)
		}
		first := h.append(t, visible, outbox.EventRecordCreated)
		const sharedCursor = "11111111-1111-4111-8111-111111111111"
		if _, err := h.f.db.ExecContext(ctx, `UPDATE outbox SET event_id=? WHERE project_id=? AND sequence=1`, sharedCursor, h.scope.ProjectID()); err != nil {
			t.Fatal(err)
		}
		if _, err := h.f.db.ExecContext(ctx, `UPDATE outbox_sequence SET last_event_id=? WHERE project_id=?`, sharedCursor, h.scope.ProjectID()); err != nil {
			t.Fatal(err)
		}
		if _, err := h.f.db.ExecContext(ctx, `INSERT INTO policies(project_id,id,collection_id,resource_type,action,effect,expression_json,version,created_at) VALUES(?,hex(randomblob(16)),?,'record','record.read','allow','{"op":"eq","field":"record.owner","compare_field":"principal.id"}',1,?)`, h.scope.ProjectID(), collection.ID, time.Now().UTC().Format(time.RFC3339Nano)); err != nil {
			t.Fatal(err)
		}
		if _, err := h.f.db.ExecContext(ctx, `UPDATE outbox_sequence SET last_sequence=2,last_event_id='shared-private-two' WHERE project_id=?`, h.scope.ProjectID()); err != nil {
			t.Fatal(err)
		}
		if _, err := h.f.db.ExecContext(ctx, `INSERT INTO outbox(project_id,sequence,event_id,event_type,collection_id,resource_id,record_version,created_at) VALUES(?,2,'shared-private-two',?,?, 'private-row',2,?)`, h.scope.ProjectID(), privateEvent, collection.ID, time.Now().UTC().Format(time.RFC3339Nano)); err != nil {
			t.Fatal(err)
		}
		if _, err := h.f.db.ExecContext(ctx, `UPDATE outbox_sequence SET last_sequence=3,last_event_id='shared-visible-three' WHERE project_id=?`, h.scope.ProjectID()); err != nil {
			t.Fatal(err)
		}
		if _, err := h.f.db.ExecContext(ctx, `INSERT INTO outbox(project_id,sequence,event_id,event_type,collection_id,resource_id,record_version,created_at) VALUES(?,3,'shared-visible-three','record.updated',?,? ,2,?)`, h.scope.ProjectID(), collection.ID, visible.ID, time.Now().UTC().Format(time.RFC3339Nano)); err != nil {
			t.Fatal(err)
		}
		if _, err := h.f.db.ExecContext(ctx, `INSERT INTO outbox_replay_checkpoints(project_id,sequence) VALUES(?,3)`, h.scope.ProjectID()); err != nil {
			t.Fatal(err)
		}
		client := h.open(t)
		cursor := sharedCursor
		if err := client.SubscribeCursorRequest(ctx, "same-sub", collection.ID, &cursor, nil, "same-request"); err != nil {
			t.Fatal(err)
		}
		ack := readMessage(t, client)
		if ack.Type != "subscribed" || ack.EventID != sharedCursor || ack.Sequence != first.Sequence {
			t.Fatalf("valid cursor ack = %+v", ack)
		}
		if err := h.hub.poll(ctx); err != nil {
			t.Fatal(err)
		}
		cue := readMessage(t, client)
		if cue.Type != "resync_required" || cue.EventID != "" || cue.Sequence != 0 || cue.CollectionID != "" || cue.ResourceID != "" {
			t.Fatalf("checkpoint cue exposed private activity: %+v", cue)
		}
		client.Close()
		return []Message{ack, cue}
	}

	updateTrace := trace(t, outbox.EventRecordUpdated)
	deleteTrace := trace(t, outbox.EventRecordDeleted)
	if !reflect.DeepEqual(updateTrace, deleteTrace) {
		t.Fatalf("row-restricted peer-visible trace differs for private update versus delete:\nupdate: %+v\ndelete: %+v", updateTrace, deleteTrace)
	}
}

type pageBarrierOutbox struct {
	*countingOutbox
	started chan struct{}
	release chan struct{}
	once    sync.Once
}

func (r *pageBarrierOutbox) ReadReplayPage(ctx context.Context, scope identity.ProjectScope, after int64, limit int) (int64, []outbox.Event, error) {
	floor, events, err := r.countingOutbox.ReadReplayPage(ctx, scope, after, limit)
	r.once.Do(func() { close(r.started); <-r.release })
	return floor, events, err
}

func TestRetentionBetweenCoverageAndReplayPageCannotSkipGap(t *testing.T) {
	h := newHubHarness(t, DefaultConfig())
	c := h.open(t)
	h.subscribe(t, c, "prune-page-race", "", nil)
	r1 := h.record(t, "during-page-race")
	first := h.append(t, r1, outbox.EventRecordCreated)
	if _, err := h.f.db.ExecContext(t.Context(), `UPDATE outbox SET created_at=? WHERE event_id=?`, time.Now().Add(-48*time.Hour).UTC().Format(time.RFC3339Nano), first.EventID); err != nil {
		t.Fatal(err)
	}
	barrier := &pageBarrierOutbox{countingOutbox: h.events, started: make(chan struct{}), release: make(chan struct{})}
	h.hub.events = barrier
	done := make(chan error, 1)
	go func() { done <- h.hub.poll(t.Context()) }()
	select {
	case <-barrier.started:
	case <-time.After(time.Second):
		t.Fatal("poll did not reach replay page")
	}
	pruned := make(chan error, 1)
	go func() { pruned <- h.hub.prune(t.Context()) }()
	time.Sleep(30 * time.Millisecond)
	close(barrier.release)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if err := <-pruned; err != nil {
		t.Fatal(err)
	}
	msg := readMessage(t, c)
	if msg.EventID != first.EventID || msg.Sequence != first.Sequence {
		t.Fatalf("concurrent prune removed an event before replay delivered it: %+v, want %s/%d", msg, first.EventID, first.Sequence)
	}
}

func TestHubRetriesTransientRecordAuthorizationFailureWithoutAdvancing(t *testing.T) {
	h := newHubHarness(t, DefaultConfig())
	c := h.open(t)
	h.subscribe(t, c, "retry-auth", "", nil)
	r := h.record(t, "visible")
	event := h.append(t, r, outbox.EventRecordCreated)
	r2 := h.record(t, "also-visible")
	event2 := h.append(t, r2, outbox.EventRecordCreated)
	failing := &failOncePolicyRepository{base: policy.NewSQLiteRepository(dbx.New(h.f.db, dbx.SQLite))}
	failing.fail.Store(true)
	h.hub.db = database.NewService(h.records, failing)
	h.hub.poll(t.Context())
	c.mu.Lock()
	sub := c.subs["retry-auth"]
	after := sub.after
	c.mu.Unlock()
	if after >= event.Sequence {
		t.Fatalf("authorization failure advanced cursor to %d for event %d", after, event.Sequence)
	}
	select {
	case m := <-c.Messages():
		t.Fatalf("transient authorization failure emitted %+v", m)
	default:
	}
	h.hub.poll(t.Context())
	if m := readMessage(t, c); m.EventID != event.EventID {
		t.Fatalf("retried event=%+v, want %s", m, event.EventID)
	}
	if m := readMessage(t, c); m.EventID != event2.EventID || m.Sequence <= event.Sequence {
		t.Fatalf("later event after retry=%+v, want ordered ID %s", m, event2.EventID)
	}
}

func TestHubRetriesTransientFilteredDeleteListFailure(t *testing.T) {
	h := newHubHarness(t, DefaultConfig())
	r := h.record(t, "visible")
	c := h.open(t)
	value := policy.String("visible")
	filter := policy.Expression{Op: policy.OpEqual, Field: "record.label", Value: &value}
	h.subscribe(t, c, "retry-delete", "", &filter)
	if err := h.records.DeleteRecord(t.Context(), h.scope, h.collection.ID, r.ID, r.Version); err != nil {
		t.Fatal(err)
	}
	event, ok, err := h.events.Latest(t.Context(), h.scope)
	if err != nil || !ok {
		t.Fatalf("latest delete event=%+v %v %v", event, ok, err)
	}
	failing := &failOncePolicyRepository{base: policy.NewSQLiteRepository(dbx.New(h.f.db, dbx.SQLite))}
	failing.fail.Store(true)
	h.hub.db = database.NewService(h.records, failing)
	h.hub.poll(t.Context())
	c.mu.Lock()
	sub := c.subs["retry-delete"]
	after := sub.after
	c.mu.Unlock()
	if after >= event.Sequence {
		t.Fatalf("delete list failure advanced cursor to %d for event %d", after, event.Sequence)
	}
	select {
	case m := <-c.Messages():
		t.Fatalf("transient delete list failure emitted %+v", m)
	default:
	}
	h.hub.poll(t.Context())
	if m := readMessage(t, c); m.Type != "resync_required" || m.EventID != "" || m.Sequence != 0 {
		t.Fatalf("retried delete resync exposed event metadata: %+v", m)
	}
}

func TestHubConcurrentSubscriptionAckDispatchAndClose(t *testing.T) {
	cfg := DefaultConfig()
	cfg.MaxSubscriptionsPerConnection = 64
	cfg.QueueEvents = 256
	h := newHubHarness(t, cfg)
	c := h.open(t)
	h.subscribe(t, c, "seed", "", nil)
	start := make(chan struct{})
	var wg sync.WaitGroup
	launch := func(fn func()) { wg.Add(1); go func() { defer wg.Done(); <-start; fn() }() }
	launch(func() {
		for i := 0; i < 20; i++ {
			id := fmt.Sprintf("sub-%d", i)
			if err := c.Subscribe(context.Background(), id, h.collection.ID, "", nil); err == nil {
				_ = c.Unsubscribe(id)
			}
		}
	})
	launch(func() {
		for i := 0; i < 40; i++ {
			_ = c.Ack("seed", "00000000-0000-4000-8000-000000000010")
		}
	})
	launch(func() {
		for i := 0; i < 20; i++ {
			_ = h.hub.poll(context.Background())
		}
	})
	launch(func() {
		for i := 0; i < 20; i++ {
			_ = c.Unsubscribe("seed")
		}
	})
	launch(func() {
		for i := 0; i < 4; i++ {
			c.Close()
		}
	})
	launch(func() { _ = h.hub.Close(context.Background()) })
	close(start)
	wg.Wait()
	if got := h.hub.Stats().Connections; got != 0 {
		t.Fatalf("connections after concurrent close=%d", got)
	}
}

func TestHubSlowConsumerGetsResyncAndCountsDrop(t *testing.T) {
	cfg := DefaultConfig()
	cfg.QueueEvents = 2
	h := newHubHarness(t, cfg)
	c := h.open(t)
	if err := c.Subscribe(t.Context(), "slow", h.collection.ID, "", nil); err != nil {
		t.Fatal(err)
	}
	r1 := h.record(t, "one")
	h.append(t, r1, outbox.EventRecordCreated)
	r2 := h.record(t, "two")
	h.append(t, r2, outbox.EventRecordCreated)
	h.hub.poll(t.Context())
	found := false
drain:
	for {
		select {
		case m, ok := <-c.Messages():
			if !ok {
				break drain
			}
			if m.Type == "resync_required" {
				found = true
			}
		default:
			break drain
		}
	}
	if !found {
		t.Fatal("slow consumer did not receive a resync marker")
	}
	if got := h.hub.Stats().DroppedConnections; got != 1 {
		t.Fatalf("drop counter=%d, want 1", got)
	}
}

func TestHubOverflowResyncsEverySubscriptionOnConnection(t *testing.T) {
	cfg := DefaultConfig()
	cfg.QueueEvents = 1
	h := newHubHarness(t, cfg)
	c := h.open(t)
	h.subscribe(t, c, "one", "", nil)
	h.subscribe(t, c, "two", "", nil)
	r := h.record(t, "overflow")
	h.append(t, r, outbox.EventRecordCreated)
	if err := h.hub.poll(t.Context()); err != nil {
		t.Fatal(err)
	}
	seen := map[string]bool{}
	for m := range c.Messages() {
		if m.Type != "resync_required" {
			t.Fatalf("overflow retained a non-resync frame: %#v", m)
		}
		seen[m.SubscriptionID] = true
	}
	if !seen["one"] || !seen["two"] {
		t.Fatalf("overflow markers covered subscriptions %v; want both", seen)
	}
}

func TestPolicyRevocationInvalidatesQueuedAuthorizedEvent(t *testing.T) {
	h := newHubHarness(t, DefaultConfig())
	c := h.open(t)
	if err := c.SubscribeCursorRequest(t.Context(), "revoked", h.collection.ID, nil, nil, "revocation-req"); err != nil {
		t.Fatal(err)
	}
	_ = readMessage(t, c)
	c.mu.Lock()
	sub := c.subs["revoked"]
	c.mu.Unlock()
	r := h.record(t, "queued")
	ev := h.append(t, r, outbox.EventRecordCreated)
	queued, current := h.hub.enqueueSubscription(c, sub, Message{Type: string(ev.Type), SubscriptionID: sub.id, EventID: ev.EventID}, nil)
	if !queued || !current {
		t.Fatal("failed to queue pre-revocation authorized event")
	}
	h.hub.stopSubscription(c, sub, ev)
	stale := readMessage(t, c)
	if stale.Type != string(ev.Type) || c.IsMessageCurrent(stale) {
		t.Fatalf("queued authorized event was not invalidated: %#v", stale)
	}
	if m := readMessage(t, c); m.Type != "error" || m.RequestID != "revocation-req" {
		t.Fatalf("revocation terminal frame = %#v", m)
	}
	select {
	case m := <-c.Messages():
		t.Fatalf("queued event survived policy revocation: %#v", m)
	default:
	}
}

func TestHubGracefulCloseDoesNotCountAsDrop(t *testing.T) {
	h := newHubHarness(t, DefaultConfig())
	c := h.open(t)
	c.Close()
	if got := h.hub.Stats().DroppedConnections; got != 0 {
		t.Fatalf("graceful drop counter=%d, want 0", got)
	}
	c2 := h.open(t)
	if err := h.hub.Close(t.Context()); err != nil {
		t.Fatal(err)
	}
	if got := h.hub.Stats().DroppedConnections; got != 0 {
		t.Fatalf("hub close drop counter=%d, want 0", got)
	}
	select {
	case _, ok := <-c2.Messages():
		if ok {
			t.Fatal("gracefully closed channel remains open")
		}
	default:
		t.Fatal("graceful close did not close message channel")
	}
}

func TestHubPruneEnumeratesProjectScopes(t *testing.T) {
	h := newHubHarness(t, DefaultConfig())
	projectsRepo := projects.NewSQLiteRepository(dbx.New(h.f.db, dbx.SQLite))
	other, err := projectsRepo.Create(t.Context(), "Second realtime project", "second-realtime-project")
	if err != nil {
		t.Fatal(err)
	}
	otherScope, err := identity.NewServiceScope("test-retention", other.ID)
	if err != nil {
		t.Fatal(err)
	}
	otherCollection := insertTestCollection(t, h.f.db, otherScope.ProjectID())
	for _, tc := range []struct {
		scope      identity.ProjectScope
		collection string
		resource   string
	}{{h.scope, h.collection.ID, "a"}, {otherScope, otherCollection.ID, "b"}} {
		tx, err := dbx.New(h.f.db, dbx.SQLite).BeginTx(t.Context(), nil)
		if err != nil {
			t.Fatal(err)
		}
		if err := outbox.AppendRecordTx(t.Context(), tx, tc.scope, tc.collection, tc.resource, outbox.EventRecordCreated, 1); err != nil {
			t.Fatal(err)
		}
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := h.f.db.ExecContext(t.Context(), `UPDATE outbox SET created_at=?`, time.Now().UTC().Add(-10*24*time.Hour).Format(time.RFC3339Nano)); err != nil {
		t.Fatal(err)
	}
	h.hub.prune(t.Context())
	for _, scope := range []identity.ProjectScope{h.scope, otherScope} {
		if _, ok, err := h.events.Latest(t.Context(), scope); err != nil || ok {
			t.Fatalf("latest after prune for %s = exists:%v err:%v", scope.ProjectID(), ok, err)
		}
	}
}

func TestHubPruneProcessesMoreThanOneBatchAndReportsMetrics(t *testing.T) {
	h := newHubHarness(t, DefaultConfig())
	h.hub.cfg.Retention = time.Hour
	h.hub.cfg.PollInterval = 20 * time.Millisecond
	tx, err := dbx.New(h.f.db, dbx.SQLite).BeginTx(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	createdAt := time.Now().UTC().Add(-48 * time.Hour).Format(time.RFC3339Nano)
	insert := `INSERT INTO outbox(project_id,sequence,event_id,event_type,collection_id,resource_id,record_version,created_at) VALUES(?,?,?,?,?,?,?,?)`
	for i := 1; i <= outbox.MaxPruneBatch+1; i++ {
		eventID := fmt.Sprintf("%08x-0000-4000-8000-%012x", i, i)
		if _, err := tx.ExecContext(t.Context(), insert, h.scope.ProjectID(), i, eventID, string(outbox.EventRecordCreated), h.collection.ID, "resource", 1, createdAt); err != nil {
			t.Fatal(err)
		}
	}
	lastID := fmt.Sprintf("%08x-0000-4000-8000-%012x", outbox.MaxPruneBatch+1, outbox.MaxPruneBatch+1)
	if _, err := tx.ExecContext(t.Context(), `INSERT INTO outbox_sequence(project_id,last_sequence,last_event_id) VALUES(?,?,?)`, h.scope.ProjectID(), outbox.MaxPruneBatch+1, lastID); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- h.hub.Run(ctx) }()
	// Deleting the first SQLite batch can take several seconds under the
	// race detector when other test packages are running.
	deadline := time.Now().Add(15 * time.Second)
	for h.hub.Stats().RetentionRowsPruned < outbox.MaxPruneBatch+1 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	cancel()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("hub did not stop after retention continuation")
	}
	if got := h.hub.Stats(); got.RetentionRowsPruned != outbox.MaxPruneBatch+1 || got.RetentionFailures != 0 {
		t.Fatalf("scheduler did not continue full-batch backlog promptly: %+v", got)
	}
}

type failingPruneOutbox struct {
	outbox.Repository
	err    error
	cancel context.CancelFunc
}

type blockingPruneOutbox struct {
	*countingOutbox
	started chan struct{}
	release chan struct{}
	once    sync.Once
}

func (r *blockingPruneOutbox) Prune(ctx context.Context, scope identity.ProjectScope, before time.Time, batch int) (int, error) {
	r.once.Do(func() { close(r.started) })
	select {
	case <-ctx.Done():
		return 0, ctx.Err()
	case <-r.release:
		return 0, nil
	}
}

func (r failingPruneOutbox) Prune(context.Context, identity.ProjectScope, time.Time, int) (int, error) {
	if r.cancel != nil {
		r.cancel()
	}
	return 0, r.err
}

func TestHubRetentionFailureIsReturnedAndCounted(t *testing.T) {
	h := newHubHarness(t, DefaultConfig())
	h.hub.events = failingPruneOutbox{Repository: h.events, err: errors.New("simulated prune failure")}
	if err := h.hub.prune(t.Context()); err == nil {
		t.Fatal("prune swallowed the repository failure")
	}
	if got := h.hub.Stats().RetentionFailures; got != 1 {
		t.Fatalf("retention failure metric=%d; want 1", got)
	}
}

func TestHubRetentionCancellationDoesNotCountAsFailure(t *testing.T) {
	h := newHubHarness(t, DefaultConfig())
	blocked := &blockingPruneOutbox{countingOutbox: h.events, started: make(chan struct{}), release: make(chan struct{})}
	h.hub.events = blocked
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- h.hub.prune(ctx) }()
	select {
	case <-blocked.started:
		cancel()
	case <-ctx.Done():
		t.Fatal("retention did not start")
	}
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatalf("retention returned %v, want cancellation", err)
	}
	if got := h.hub.Stats().RetentionFailures; got != 0 {
		t.Fatalf("orderly retention cancellation counted as a failure: %d", got)
	}
}

func TestHubRetentionKeepsFailureBeforeCancellation(t *testing.T) {
	h := newHubHarness(t, DefaultConfig())
	if _, err := projects.NewRepository(dbx.New(h.f.db, dbx.SQLite)).Create(t.Context(), "Another project", "retention-other"); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	failure := errors.New("simulated prune failure before shutdown")
	h.hub.events = failingPruneOutbox{Repository: h.events, err: failure, cancel: cancel}
	if err := h.hub.prune(ctx); !errors.Is(err, failure) {
		t.Errorf("retention returned %v, want the repository failure", err)
	}
	if got := h.hub.Stats().RetentionFailures; got != 1 {
		t.Fatalf("retention failure was lost during shutdown: %d", got)
	}
}

type realtimeLogLines chan string

func (lines realtimeLogLines) Write(p []byte) (int, error) {
	select {
	case lines <- string(p):
	default:
	}
	return len(p), nil
}

func TestHubRetentionLogRedactsPostgresServerErrors(t *testing.T) {
	h := newHubHarness(t, DefaultConfig())
	h.hub.cfg.PollInterval = 20 * time.Millisecond
	const privateMarker = "private-retention-server-marker"
	h.hub.events = failingPruneOutbox{Repository: h.events, err: fmt.Errorf("prune: %w", &pgconn.PgError{
		Code: "P0001", Message: privateMarker, Detail: privateMarker,
	})}
	lines := make(realtimeLogLines, 8)
	h.hub.logger = slog.New(slog.NewTextHandler(lines, nil))
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	done := make(chan error, 1)
	go func() { done <- h.hub.Run(ctx) }()
	defer func() { cancel(); <-done }()
	for {
		select {
		case line := <-lines:
			if !strings.Contains(line, "realtime outbox retention cleanup failed") {
				continue
			}
			if strings.Contains(line, privateMarker) || !strings.Contains(line, "PostgreSQL operation failed") {
				t.Fatal("retention log did not replace PostgreSQL server error details")
			}
			return
		case <-ctx.Done():
			t.Fatal("realtime retention failure was not logged")
		}
	}
}

func TestRetentionCleanupDoesNotBlockRealtimePolling(t *testing.T) {
	h := newHubHarness(t, DefaultConfig())
	h.hub.cfg.PollInterval = 20 * time.Millisecond
	h.hub.cfg.IdentityCheckInterval = 20 * time.Millisecond
	c := h.open(t)
	h.subscribe(t, c, "cleanup-responsive", "", nil)
	countingAuth := &countingAuthHub{authHub: h.hub.auth}
	h.hub.auth = countingAuth
	blocking := &blockingPruneOutbox{countingOutbox: h.events, started: make(chan struct{}), release: make(chan struct{})}
	h.hub.events = blocking
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- h.hub.Run(ctx) }()
	select {
	case <-blocking.started:
	case <-time.After(3 * time.Second):
		t.Fatal("retention worker did not start")
	}
	priorPages := blocking.listAfterCalls.Load()
	priorValidations := countingAuth.combined.Load()
	fresh := h.record(t, "after-prune-barrier")
	freshEvent := h.append(t, fresh, outbox.EventRecordCreated)
	deadline := time.Now().Add(time.Second)
	for (blocking.listAfterCalls.Load() <= priorPages || countingAuth.combined.Load() <= priorValidations) && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if blocking.listAfterCalls.Load() <= priorPages {
		t.Fatal("fresh poll did not run while retention prune was blocked")
	}
	if countingAuth.combined.Load() <= priorValidations {
		t.Fatal("identity refresh did not run while retention prune was blocked")
	}
	msg := readMessage(t, c)
	if msg.EventID != freshEvent.EventID {
		t.Fatalf("fresh event was not delivered during blocked prune: %+v", msg)
	}
	close(blocking.release)
	cancel()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("hub Run did not stop after cleanup release")
	}
	c.Close()
}

func TestHubCursorLookupDoesNotLeakForeignProjectEvent(t *testing.T) {
	h := newHubHarness(t, DefaultConfig())
	other, err := projects.NewSQLiteRepository(dbx.New(h.f.db, dbx.SQLite)).Create(t.Context(), "Cursor source", "cursor-source")
	if err != nil {
		t.Fatal(err)
	}
	otherScope, err := identity.NewServiceScope("cursor-source", other.ID)
	if err != nil {
		t.Fatal(err)
	}
	otherCollection := insertTestCollection(t, h.f.db, otherScope.ProjectID())
	tx, err := dbx.New(h.f.db, dbx.SQLite).BeginTx(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := outbox.AppendRecordTx(t.Context(), tx, otherScope, otherCollection.ID, "resource", outbox.EventRecordCreated, 1); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	foreign, _, err := h.events.Latest(t.Context(), otherScope)
	if err != nil {
		t.Fatal(err)
	}
	c := h.open(t)
	m := h.subscribe(t, c, "foreign", foreign.EventID, nil)
	if m.Type != "resync_required" || m.EventID != "" {
		t.Fatalf("foreign cursor response=%+v", m)
	}
}
