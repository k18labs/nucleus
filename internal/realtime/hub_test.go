package realtime

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/k18labs/nucleus/internal/database"
	"github.com/k18labs/nucleus/internal/identity"
	"github.com/k18labs/nucleus/internal/outbox"
	"github.com/k18labs/nucleus/internal/policy"
	"github.com/k18labs/nucleus/internal/projects"
)

type countingOutbox struct {
	outbox.Repository
	listAfterCalls atomic.Int64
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
	records := database.NewSQLiteRepository(f.db)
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
	events := &countingOutbox{Repository: outbox.NewSQLiteRepository(f.db)}
	dbService := database.NewService(records, policy.NewSQLiteRepository(f.db))
	hub, err := NewHub(f.auth, dbService, events, projects.NewSQLiteRepository(f.db), tickets, cfg, nil)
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

func TestHubPollsOneBoundedPagePerSubscriptionAndFansOutInOrder(t *testing.T) {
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
	if got := h.events.listAfterCalls.Load(); got != clients {
		t.Fatalf("ListAfter queries=%d for %d same-project clients, want one per subscription", got, clients)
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
	if got := h.events.listAfterCalls.Load(); got != clients*2 {
		t.Fatalf("ListAfter queries after second bounded page=%d, want %d", got, clients*2)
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
	failing := &failOncePolicyRepository{base: policy.NewSQLiteRepository(h.f.db), failCollection: h.collection.ID}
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
			_, _ = c3.WriteMessageIfCurrent(queuedFrame, func() error { peer <- queuedFrame; return nil })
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
		written, err := c.WriteMessageIfCurrent(m, func() error {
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
	if written, err := c.WriteMessageIfCurrent(m, func() error { return nil }); err != nil || written {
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
		written, err := c.WriteMessageIfCurrent(m, func() error { writeStarted <- struct{}{}; return nil })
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
	c.beforeWrite = func() { close(entered); <-release }
	result := make(chan bool, 1)
	go func() {
		written, _ := c.WriteMessageIfCurrent(m, func() error { result <- true; return nil })
		if !written {
			result <- false
		}
	}()
	<-entered // admittedFrame is set; socket callback has not started yet.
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
	c.beforeWrite = nil
	c.Close()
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
	wrote := false
	if written, err := c.WriteMessageIfCurrent(deniedMarker, func() error { wrote = true; return nil }); err != nil || written || wrote {
		t.Fatalf("actual-record denial allowed overflow marker: written=%v callback=%v err=%v", written, wrote, err)
	}
	select {
	case <-c.Revoked():
	case <-time.After(time.Second):
		t.Fatal("record denial did not revoke the overflow connection")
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
		rules, _ := policy.NewSQLiteRepository(h.f.db).ListRules(t.Context(), currentScope, "record", "record.read", ownerCollection.ID)
		t.Fatalf("owner collection resync authorization: %v; rules=%+v", err, rules)
	}
	c2.mu.Lock()
	ownerSub := c2.subs["owner-resync"]
	c2.mu.Unlock()
	h.hub.overflow(c2, ownerSub, outbox.Event{})
	ownerMarker := Message{Type: "resync_required", SubscriptionID: ownerSub.id, RequestID: ownerSub.requestID, Generation: ownerSub.generation}
	wroteOwner := false
	if written, err := c2.WriteMessageIfCurrent(ownerMarker, func() error { wroteOwner = true; return nil }); err != nil || !written || !wroteOwner {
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
		_, _ = a.WriteMessageIfCurrent(ma, func() error { close(entered); <-release; return nil })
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
		written, err := b.WriteMessageIfCurrent(bEvent, func() error { return nil })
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

func TestHubRetriesTransientRecordAuthorizationFailureWithoutAdvancing(t *testing.T) {
	h := newHubHarness(t, DefaultConfig())
	c := h.open(t)
	h.subscribe(t, c, "retry-auth", "", nil)
	r := h.record(t, "visible")
	event := h.append(t, r, outbox.EventRecordCreated)
	r2 := h.record(t, "also-visible")
	event2 := h.append(t, r2, outbox.EventRecordCreated)
	failing := &failOncePolicyRepository{base: policy.NewSQLiteRepository(h.f.db)}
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
	failing := &failOncePolicyRepository{base: policy.NewSQLiteRepository(h.f.db)}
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
	if m := readMessage(t, c); m.Type != "resync_required" || m.EventID != event.EventID {
		t.Fatalf("retried delete resync=%+v, want event %s", m, event.EventID)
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
	projectsRepo := projects.NewSQLiteRepository(h.f.db)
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
		tx, err := h.f.db.BeginTx(t.Context(), nil)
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
	tx, err := h.f.db.BeginTx(t.Context(), nil)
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
	if err := h.hub.prune(t.Context()); err != nil {
		t.Fatal(err)
	}
	if got := h.hub.Stats(); got.RetentionRowsPruned != outbox.MaxPruneBatch+1 || got.RetentionFailures != 0 {
		t.Fatalf("retention metrics after bounded multi-batch pass = %+v", got)
	}
}

type failingPruneOutbox struct {
	outbox.Repository
	err error
}

func (r failingPruneOutbox) Prune(context.Context, identity.ProjectScope, time.Time, int) (int, error) {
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

func TestHubCursorLookupDoesNotLeakForeignProjectEvent(t *testing.T) {
	h := newHubHarness(t, DefaultConfig())
	other, err := projects.NewSQLiteRepository(h.f.db).Create(t.Context(), "Cursor source", "cursor-source")
	if err != nil {
		t.Fatal(err)
	}
	otherScope, err := identity.NewServiceScope("cursor-source", other.ID)
	if err != nil {
		t.Fatal(err)
	}
	otherCollection := insertTestCollection(t, h.f.db, otherScope.ProjectID())
	tx, err := h.f.db.BeginTx(t.Context(), nil)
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
