package websocket

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"github.com/k18labs/nucleus/internal/testauth"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	ws "github.com/coder/websocket"
	"github.com/k18labs/nucleus/internal/admin"
	"github.com/k18labs/nucleus/internal/auth"
	"github.com/k18labs/nucleus/internal/bootstrap"
	"github.com/k18labs/nucleus/internal/database"
	"github.com/k18labs/nucleus/internal/identity"
	"github.com/k18labs/nucleus/internal/outbox"
	"github.com/k18labs/nucleus/internal/persistence/dbx"
	"github.com/k18labs/nucleus/internal/persistence/sqlite"
	"github.com/k18labs/nucleus/internal/policy"
	"github.com/k18labs/nucleus/internal/projects"
	"github.com/k18labs/nucleus/internal/realtime"
)

type wireFixture struct {
	db         *sql.DB
	data       *database.Service
	tickets    *realtime.Tickets
	hub        *realtime.Hub
	handler    *Handler
	server     *httptest.Server
	scope      identity.ProjectScope
	projectID  string
	collection database.Collection
	token      string
}

func newWireFixture(t *testing.T) *wireFixture {
	return newWireFixtureWithQueue(t, 32)
}

func newWireFixtureWithQueue(t *testing.T, queue int) *wireFixture {
	t.Helper()
	ctx := context.Background()
	db, err := sqlite.Open(ctx, filepath.Join(t.TempDir(), "wire.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if err := sqlite.Migrate(ctx, db); err != nil {
		t.Fatal(err)
	}
	passwords, err := auth.NewPasswordManager(auth.PasswordParams{MemoryKiB: 8 * 1024, Iterations: 1, Threads: 1}, 1)
	if err != nil {
		t.Fatal(err)
	}
	login, err := auth.NewService(dbx.New(db, dbx.SQLite), passwords)
	if err != nil {
		t.Fatal(err)
	}
	bootstrapPath := filepath.Join(t.TempDir(), "bootstrap.token")
	if _, err := bootstrap.Ensure(ctx, dbx.New(db, dbx.SQLite), bootstrapPath, time.Hour); err != nil {
		t.Fatal(err)
	}
	bootstrapToken, err := os.ReadFile(bootstrapPath)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := login.EnrollOperator(ctx, string(bootstrapToken), "wire@example.test", "a long passphrase for websocket tests"); err != nil {
		t.Fatal(err)
	}
	credentials, err := testauth.AuthenticateOperator(ctx, login, "wire@example.test", "a long passphrase for websocket tests")
	if err != nil {
		t.Fatal(err)
	}
	principal, err := login.ValidateAccess(ctx, credentials.AccessToken)
	if err != nil {
		t.Fatal(err)
	}
	platform, err := login.ResolvePlatformScope(ctx, principal)
	if err != nil {
		t.Fatal(err)
	}
	project, err := admin.NewService(dbx.New(db, dbx.SQLite), login).CreateProject(ctx, platform, "Wire test", "wire-test")
	if err != nil {
		t.Fatal(err)
	}
	scope, err := login.ResolveProjectScope(ctx, principal, project.ID)
	if err != nil {
		t.Fatal(err)
	}
	records := database.NewSQLiteRepository(dbx.New(db, dbx.SQLite))
	collection, err := records.CreateCollection(ctx, scope, "wire-records", database.CollectionSchema{Fields: map[string]database.Field{"label": {Type: database.FieldTypeString, Required: true}}})
	if err != nil {
		t.Fatal(err)
	}
	_, err = db.ExecContext(ctx, `INSERT INTO policies(project_id,id,collection_id,resource_type,action,effect,expression_json,version,created_at) VALUES(?,hex(randomblob(16)),?,'record','record.read','allow','{"op":"true"}',1,?),(?,hex(randomblob(16)),?,'record','record.write','allow','{"op":"true"}',1,?)`, project.ID, collection.ID, time.Now().UTC().Format(time.RFC3339Nano), project.ID, collection.ID, time.Now().UTC().Format(time.RFC3339Nano))
	if err != nil {
		t.Fatal(err)
	}
	data := database.NewService(records, policy.NewSQLiteRepository(dbx.New(db, dbx.SQLite)))
	tickets, err := realtime.NewTickets(login, realtime.TicketConfig{TTL: 30 * time.Second, GlobalLimit: 8, PerSessionLimit: 2})
	if err != nil {
		t.Fatal(err)
	}
	cfg := realtime.DefaultConfig()
	cfg.QueueEvents = queue
	hub, err := realtime.NewHub(login, data, outbox.NewSQLiteRepository(dbx.New(db, dbx.SQLite)), projects.NewSQLiteRepository(dbx.New(db, dbx.SQLite)), tickets, cfg, nil)
	if err != nil {
		t.Fatal(err)
	}
	runCtx, cancel := context.WithCancel(ctx)
	go func() { _ = hub.Run(runCtx) }()
	handler, err := New(tickets, hub, "https://wire.example.test", 16<<10, 32)
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(handler)
	t.Cleanup(func() {
		cancel()
		_ = handler.Close(context.Background())
		server.Close()
	})
	return &wireFixture{db: db, data: data, tickets: tickets, hub: hub, handler: handler, server: server, scope: scope, projectID: project.ID, collection: collection, token: credentials.AccessToken}
}

func (f *wireFixture) connect(t *testing.T) *ws.Conn {
	t.Helper()
	ticket, err := f.tickets.Issue(t.Context(), f.token, f.projectID)
	if err != nil {
		t.Fatal(err)
	}
	conn, _, err := ws.Dial(t.Context(), "ws"+strings.TrimPrefix(f.server.URL, "http"), &ws.DialOptions{
		HTTPHeader:   http.Header{"Origin": []string{"https://wire.example.test"}},
		Subprotocols: []string{"nucleus.v1", "nucleus.auth." + ticket.Value},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close(ws.StatusNormalClosure, "test complete") })
	return conn
}

func TestOrdinaryPolicyDowngradeIsSerializedAsEventlessWebSocketFrame(t *testing.T) {
	f := newWireFixture(t)
	created, err := f.data.CreateRecord(t.Context(), f.scope, f.collection.ID, map[string]json.RawMessage{"label": json.RawMessage(`"private"`)})
	if err != nil {
		t.Fatal(err)
	}
	var eventID string
	if err := f.db.QueryRowContext(t.Context(), `SELECT event_id FROM outbox WHERE project_id=? AND resource_id=? AND event_type='record.created'`, f.projectID, created.ID).Scan(&eventID); err != nil {
		t.Fatal(err)
	}
	entered, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	var releaseOnce sync.Once
	defer releaseOnce.Do(func() { close(release) })
	f.handler.SetBeforeHubWriteForTesting(func(m realtime.Message) {
		if m.EventID != "" {
			once.Do(func() { close(entered); <-release })
		}
	})
	conn := f.connect(t)
	if err := conn.Write(t.Context(), ws.MessageText, []byte(`{"type":"subscribe","request_id":"wire-request","subscription_id":"wire-sub","collection_id":"`+f.collection.ID+`","cursor":"`+eventID+`"}`)); err != nil {
		t.Fatal(err)
	}
	select {
	case <-entered:
	case <-time.After(3 * time.Second):
		t.Fatal("event frame did not reach the writer barrier")
	}
	_, err = f.db.ExecContext(t.Context(), `INSERT INTO policies(project_id,id,resource_type,resource_id,action,effect,expression_json,version,created_at) VALUES(?,hex(randomblob(16)),'record',?,'record.read','deny','{"op":"true"}',1,?)`, f.projectID, created.ID, time.Now().UTC().Format(time.RFC3339Nano))
	if err != nil {
		t.Fatal(err)
	}
	if allowed, authErr := f.data.AuthorizeRecordEvent(t.Context(), f.scope, f.collection.ID, created.ID, "record.created", nil); authErr != nil || allowed {
		t.Fatalf("installed row deny not effective: allowed=%v err=%v", allowed, authErr)
	}
	releaseOnce.Do(func() { close(release) })
	frame := readWireJSON(t, conn)
	if got, _ := frame["event_id"].(string); got != "" {
		t.Fatalf("decoded websocket frame leaked denied event_id %q (expected %q to remain private): %#v", got, eventID, frame)
	}
	if got, _ := frame["sequence"].(float64); got != 0 {
		t.Fatalf("decoded websocket frame leaked denied sequence %v", got)
	}
	if frame["type"] != "resync_required" {
		t.Fatalf("decoded websocket frame type = %v, want resync_required", frame["type"])
	}
	if err := conn.Write(t.Context(), ws.MessageText, []byte(`{"type":"ping","request_id":"still-open"}`)); err != nil {
		t.Fatalf("ordinary policy downgrade closed websocket: %v", err)
	}
	if pong := readWireJSON(t, conn); pong["type"] != "pong" || pong["request_id"] != "still-open" {
		t.Fatalf("ordinary policy downgrade removed the legitimate connection: %v", pong)
	}
}

func TestIdlePongsKeepWebSocketAliveAndDeliverEvents(t *testing.T) {
	f := newWireFixture(t)
	f.handler.pingEvery = 20 * time.Millisecond
	f.handler.idleAfter = 75 * time.Millisecond
	f.handler.messageAfter = 50 * time.Millisecond
	conn := f.connect(t)
	if err := conn.Write(t.Context(), ws.MessageText, []byte(`{"type":"subscribe","request_id":"idle-request","subscription_id":"idle-sub","collection_id":"`+f.collection.ID+`","cursor":""}`)); err != nil {
		t.Fatal(err)
	}
	if frame := readWireJSON(t, conn); frame["type"] != "subscribed" {
		t.Fatalf("subscription response=%v, want subscribed", frame)
	}
	frames := make(chan map[string]any, 8)
	readErr := make(chan error, 1)
	go func() {
		for {
			_, body, err := conn.Read(t.Context())
			if err != nil {
				readErr <- err
				return
			}
			var frame map[string]any
			if err := json.Unmarshal(body, &frame); err != nil {
				readErr <- err
				return
			}
			frames <- frame
		}
	}()
	// Keep the client control-frame reader active across several server pings.
	time.Sleep(5 * f.handler.idleAfter)
	created, err := f.data.CreateRecord(t.Context(), f.scope, f.collection.ID, map[string]json.RawMessage{"label": json.RawMessage(`"after-idle"`)})
	if err != nil {
		t.Fatal(err)
	}
	deadline := time.NewTimer(time.Second)
	defer deadline.Stop()
	for {
		select {
		case frame := <-frames:
			if frame["type"] == "event" && frame["resource_id"] == created.ID {
				return
			}
		case err := <-readErr:
			t.Fatalf("connection did not survive idle pongs: %v", err)
		case <-deadline.C:
			t.Fatal("event was not delivered after multiple idle heartbeats")
		}
	}
}

func TestWebSocketClosesPeerThatMissesPongs(t *testing.T) {
	f := newWireFixture(t)
	f.handler.pingEvery = 15 * time.Millisecond
	f.handler.idleAfter = 50 * time.Millisecond
	conn := f.connect(t)
	// Deliberately do not call Read: coder/websocket cannot process server
	// pings or send pongs until the client runs its control-frame read loop.
	time.Sleep(5 * f.handler.pingEvery)
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	if _, _, err := conn.Read(ctx); err == nil || errors.Is(err, context.DeadlineExceeded) {
		t.Fatal("connection remained open after the peer missed multiple pongs")
	}
}

func TestWebSocketBoundsIncompleteDataFrameRead(t *testing.T) {
	f := newWireFixture(t)
	f.handler.pingEvery = 15 * time.Millisecond
	f.handler.idleAfter = 2 * time.Second
	f.handler.messageAfter = 75 * time.Millisecond
	f.handler.limit = 2 << 20
	conn := f.connect(t)
	readerDone := make(chan error, 1)
	go func() {
		for {
			if _, _, err := conn.Read(t.Context()); err != nil {
				readerDone <- err
				return
			}
		}
	}()
	writer, err := conn.Writer(t.Context(), ws.MessageText)
	if err != nil {
		t.Fatal(err)
	}
	// Fill the client's frame buffer with a non-final fragment well below
	// the server's size limit. Leave the message writer open for the test.
	const fragmentSize = 16 << 10
	if n, err := writer.Write(make([]byte, fragmentSize)); err != nil || n != fragmentSize {
		t.Fatalf("write incomplete message fragment: n=%d err=%v", n, err)
	}
	// The client read loop answers server pings. The assertion deadline is
	// well before an idle-heartbeat timeout.
	select {
	case err := <-readerDone:
		if err == nil || errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("server did not close the incomplete message: %v", err)
		}
	case <-time.After(200 * time.Millisecond):
		t.Fatal("server left the pong-responsive incomplete message open")
	}
	_ = writer.Close()
}

func TestDeniedRowIsOmittedWithoutEndingCollectionStream(t *testing.T) {
	f := newWireFixture(t)
	hidden, err := f.data.CreateRecord(t.Context(), f.scope, f.collection.ID, map[string]json.RawMessage{"label": json.RawMessage(`"hidden"`)})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.db.ExecContext(t.Context(), `INSERT INTO policies(project_id,id,resource_type,resource_id,action,effect,expression_json,version,created_at) VALUES(?,hex(randomblob(16)),'record',?,'record.read','deny','{"op":"true"}',1,?)`, f.projectID, hidden.ID, time.Now().UTC().Format(time.RFC3339Nano)); err != nil {
		t.Fatal(err)
	}
	conn := f.connect(t)
	if err := conn.Write(t.Context(), ws.MessageText, []byte(`{"type":"subscribe","request_id":"rows-request","subscription_id":"rows-sub","collection_id":"`+f.collection.ID+`","cursor":""}`)); err != nil {
		t.Fatal(err)
	}
	if frame := readWireJSON(t, conn); frame["type"] != "subscribed" {
		t.Fatalf("subscription response=%v, want subscribed", frame)
	}
	visible, err := f.data.CreateRecord(t.Context(), f.scope, f.collection.ID, map[string]json.RawMessage{"label": json.RawMessage(`"visible"`)})
	if err != nil {
		t.Fatal(err)
	}
	frame := readWireJSON(t, conn)
	if frame["type"] != "event" || frame["resource_id"] != visible.ID {
		t.Fatalf("row-restricted stream frame=%v, want only visible row %s", frame, visible.ID)
	}
	if frame["resource_id"] == hidden.ID {
		t.Fatalf("stream disclosed denied row %s", hidden.ID)
	}
}

func TestOverflowPolicyDowngradeIsSerializedAsEventlessWebSocketFrame(t *testing.T) {
	f := newWireFixtureWithQueue(t, 1)
	ackEntered, releaseAck := make(chan struct{}), make(chan struct{})
	markerEntered, releaseMarker := make(chan struct{}), make(chan struct{})
	var ackOnce, markerOnce, releaseOnce sync.Once
	defer releaseOnce.Do(func() { close(releaseAck); close(releaseMarker) })
	f.handler.SetBeforeHubWriteForTesting(func(m realtime.Message) {
		switch {
		case m.Type == "subscribed":
			ackOnce.Do(func() { close(ackEntered); <-releaseAck })
		case m.Type == "resync_required" && m.EventID != "":
			markerOnce.Do(func() { close(markerEntered); <-releaseMarker })
		}
	})
	conn := f.connect(t)
	if err := conn.Write(t.Context(), ws.MessageText, []byte(`{"type":"subscribe","request_id":"overflow-request","subscription_id":"overflow-sub","collection_id":"`+f.collection.ID+`","cursor":""}`)); err != nil {
		t.Fatal(err)
	}
	select {
	case <-ackEntered:
	case <-time.After(3 * time.Second):
		t.Fatal("initial subscribe frame did not reach the writer barrier")
	}
	if _, err := f.data.CreateRecord(t.Context(), f.scope, f.collection.ID, map[string]json.RawMessage{"label": json.RawMessage(`"first"`)}); err != nil {
		t.Fatal(err)
	}
	third, err := f.data.CreateRecord(t.Context(), f.scope, f.collection.ID, map[string]json.RawMessage{"label": json.RawMessage(`"third"`)})
	if err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(3 * time.Second)
	for f.hub.Stats().DroppedConnections == 0 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if f.hub.Stats().DroppedConnections == 0 {
		t.Fatal("dispatcher did not enter overflow")
	}
	releaseOnce.Do(func() { close(releaseAck) })
	select {
	case <-markerEntered:
	case <-time.After(3 * time.Second):
		t.Fatalf("overflow marker did not reach the writer barrier; stats=%+v", f.hub.Stats())
	}
	_, err = f.db.ExecContext(t.Context(), `INSERT INTO policies(project_id,id,resource_type,resource_id,action,effect,expression_json,version,created_at) VALUES(?,hex(randomblob(16)),'record',?,'record.read','deny','{"op":"true"}',1,?)`, f.projectID, third.ID, time.Now().UTC().Format(time.RFC3339Nano))
	if err != nil {
		t.Fatal(err)
	}
	close(releaseMarker)
	frame := readWireJSON(t, conn)
	if got, _ := frame["event_id"].(string); got != "" {
		t.Fatalf("decoded overflow websocket frame leaked denied event_id %q", got)
	}
	if got, _ := frame["sequence"].(float64); got != 0 {
		t.Fatalf("decoded overflow websocket frame leaked denied sequence %v", got)
	}
	if frame["type"] != "resync_required" {
		t.Fatalf("decoded overflow websocket frame type = %v, want resync_required", frame["type"])
	}
}

func readWireJSON(t *testing.T, conn *ws.Conn) map[string]any {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	_, body, err := conn.Read(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var frame map[string]any
	if err := json.Unmarshal(body, &frame); err != nil {
		t.Fatalf("decode websocket frame %q: %v", body, err)
	}
	return frame
}

func TestOfferedTicketRequiresExactSupportedProtocols(t *testing.T) {
	tests := []struct {
		name   string
		values []string
		want   string
		ok     bool
	}{
		{"valid", []string{"nucleus.v1, nucleus.auth.ABC"}, "ABC", true},
		{"missing auth", []string{"nucleus.v1"}, "", false},
		{"missing version", []string{"nucleus.auth.ABC"}, "", false},
		{"duplicate version", []string{"nucleus.v1", "nucleus.v1", "nucleus.auth.ABC"}, "", false},
		{"duplicate auth", []string{"nucleus.v1", "nucleus.auth.ABC", "nucleus.auth.DEF"}, "", false},
		{"unknown protocol", []string{"nucleus.v1", "other", "nucleus.auth.ABC"}, "", false},
		{"empty protocol", []string{"nucleus.v1,,nucleus.auth.ABC"}, "", false},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			got, ok := offeredTicket(test.values)
			if got != test.want || ok != test.ok {
				t.Fatalf("offeredTicket() = %q, %t; want %q, %t", got, ok, test.want, test.ok)
			}
		})
	}
}

func TestDecodeClientFrameIsStrictAndBounded(t *testing.T) {
	valid := []byte(`{"type":"subscribe","request_id":"r1","subscription_id":"s1","collection_id":"c1","filter":{"op":"true"}}`)
	if frame, err := decodeClientFrame(valid); err != nil || frame.SubscriptionID != "s1" {
		t.Fatalf("valid frame = %#v, %v", frame, err)
	}
	for _, raw := range []string{
		`{"type":"ping","type":"ack"}`,
		`{"type":"ping","extra":true}`,
		`{"type":"unknown"}`,
		`{"type":"subscribe","subscription_id":"s"}`,
		`{"type":"ack","subscription_id":"s","event_id":"e","unknown":1}`,
	} {
		if _, err := decodeClientFrame([]byte(raw)); err == nil {
			t.Fatalf("decodeClientFrame(%s) succeeded", raw)
		}
	}
}

func TestQueuedFramesRetainSubscriptionGenerationRequestID(t *testing.T) {
	old := frameForHubMessage(realtime.Message{Type: "record.updated", SubscriptionID: "reused", RequestID: "old-request", Generation: 1})
	current := frameForHubMessage(realtime.Message{Type: "record.updated", SubscriptionID: "reused", RequestID: "new-request", Generation: 2})
	if old.RequestID != "old-request" || current.RequestID != "new-request" {
		t.Fatalf("frames for reused subscription ID got request IDs %q and %q", old.RequestID, current.RequestID)
	}
}
