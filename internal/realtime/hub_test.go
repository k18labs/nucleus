package realtime

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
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

func newHubHarness(t *testing.T, cfg Config) *hubHarness {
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

func (h *hubHarness) open(t *testing.T) *Connection {
	t.Helper()
	c, err := h.hub.Open(t.Context(), h.id)
	if err != nil {
		t.Fatal(err)
	}
	return c
}
func (h *hubHarness) record(t *testing.T, label string) database.Record {
	t.Helper()
	r, err := h.records.CreateRecord(t.Context(), h.scope, h.collection.ID, map[string]json.RawMessage{"label": json.RawMessage(`"` + label + `"`)})
	if err != nil {
		t.Fatal(err)
	}
	return r
}
func (h *hubHarness) append(t *testing.T, record database.Record, eventType outbox.EventType) outbox.Event {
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
func (h *hubHarness) subscribe(t *testing.T, c *Connection, id, cursor string, filter *policy.Expression) Message {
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
func readMessage(t *testing.T, c *Connection) Message {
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

func TestHubPollsOneBoundedProjectPageAndFansOutInOrder(t *testing.T) {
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
		t.Fatalf("ListAfter queries=%d for %d same-project clients, want 1", got, clients)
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
	if got := h.hub.Stats(); got.PollLag <= 0 || got.Connections != clients || got.Subscriptions != clients {
		t.Fatalf("stats after dispatch=%+v", got)
	}
	if err := h.hub.poll(t.Context()); err != nil {
		t.Fatal(err)
	}
	if got := h.events.listAfterCalls.Load(); got != 2 {
		t.Fatalf("ListAfter queries after second bounded page=%d, want 2", got)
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
	select {
	case m := <-c.Messages():
		t.Fatalf("revoked current policy delivered %+v", m)
	default:
	}
	if _, err := h.f.db.ExecContext(t.Context(), `DELETE FROM memberships WHERE project_id=? AND principal_type=? AND principal_id=?`, h.scope.ProjectID(), h.id.principal.Principal().Type(), h.id.principal.Principal().ID()); err != nil {
		t.Fatal(err)
	}
	h.hub.checkIdentities(t.Context())
	if got := h.hub.Stats().Connections; got != 0 {
		t.Fatalf("connections after membership revoke=%d", got)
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
