package core

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	ws "github.com/coder/websocket"
	"github.com/k18labs/nucleus/internal/identity"
	"github.com/k18labs/nucleus/internal/outbox"
	"github.com/k18labs/nucleus/internal/persistence/dbx"
	"github.com/k18labs/nucleus/internal/realtime"
)

func TestRealtimeTicketAuthAndWebSocketProtocol(t *testing.T) {
	f := newRESTFixture(t)
	f.call("POST", projectPath+"/realtime/tickets", "", nil, 401, "UNAUTHENTICATED")
	f.login()
	f.grant()
	f.call("POST", "/v1/projects/beta/realtime/tickets", "", nil, 404, "NOT_FOUND")
	collection := f.call("POST", projectPath+"/collections", `{"name":"live","schema":{"fields":{"n":{"type":"integer"}}}}`, nil, 201, "")["id"].(string)

	issue := func(project string) string {
		out := f.call("POST", "/v1/projects/"+project+"/realtime/tickets", "", nil, 201, "")
		return out["ticket"].(string)
	}
	ticket := issue("alpha")
	queryTicket := issue("alpha")
	setupFailureTicket := issue("alpha")
	serveCtx, cancel := context.WithCancel(context.Background())
	serveDone := make(chan error, 1)
	go func() { serveDone <- f.app.Serve(serveCtx) }()
	defer func() {
		cancel()
		select {
		case <-serveDone:
		case <-time.After(7 * time.Second):
			t.Error("server did not stop")
		}
	}()
	if _, err := dialSocket(t, f.app.Addr().String(), queryTicket, map[string]string{"Origin": "http://localhost:8080", "Authorization": "Bearer " + f.token}); err == nil {
		t.Fatal("websocket accepted Authorization header")
	}
	cookieSocket, err := dialSocket(t, f.app.Addr().String(), queryTicket, map[string]string{"Origin": "http://localhost:8080", "Cookie": "__Host-nucleus-access=unrelated"})
	if err != nil {
		t.Fatalf("ticket-authenticated websocket rejected ambient browser cookie: %v", err)
	}
	ctxCookie, stopCookie := context.WithTimeout(context.Background(), 3*time.Second)
	defer stopCookie()
	if err := cookieSocket.Write(ctxCookie, ws.MessageText, []byte(`{"type":"subscribe","request_id":"cookie-r1","subscription_id":"cookie-s","collection_id":"`+collection+`"}`)); err != nil {
		t.Fatal(err)
	}
	if _, _, err := cookieSocket.Read(ctxCookie); err != nil {
		t.Fatalf("ticket-authenticated browser subscription failed: %v", err)
	}
	_ = f.call("POST", projectPath+"/collections/"+collection+"/records", `{"data":{"n":5}}`, nil, 201, "")
	if _, _, err := cookieSocket.Read(ctxCookie); err != nil {
		t.Fatalf("ticket-authenticated browser event failed: %v", err)
	}
	_ = cookieSocket.Close(ws.StatusNormalClosure, "test complete")
	if _, err := dialSocketURL(t, "ws://"+f.app.Addr().String()+"/v1/realtime?ticket=secret", queryTicket, map[string]string{"Origin": "http://localhost:8080"}); err == nil {
		t.Fatal("websocket accepted query credentials")
	}
	if _, err := dialSocket(t, f.app.Addr().String(), queryTicket, map[string]string{"Origin": "http://evil.example"}); err == nil {
		t.Fatal("websocket accepted hostile Origin")
	}
	// Rejected handshakes do not consume a ticket because checks precede Consume.
	failedRequest := httptest.NewRequest(http.MethodGet, "/v1/realtime", nil)
	failedRequest.Header.Set("Upgrade", "websocket")
	failedRequest.Header.Set("Connection", "Upgrade")
	failedRequest.Header.Set("Sec-WebSocket-Version", "13")
	failedRequest.Header.Set("Sec-WebSocket-Key", "dGhlIHNhbXBsZSBub25jZQ==")
	failedRequest.Header.Set("Sec-WebSocket-Protocol", "nucleus.v1, nucleus.auth."+setupFailureTicket)
	failedRequest.Header.Set("Origin", "http://localhost:8080")
	f.app.wsHandler.ServeHTTP(httptest.NewRecorder(), failedRequest)
	if _, err := dialSocket(t, f.app.Addr().String(), setupFailureTicket, map[string]string{"Origin": "http://localhost:8080"}); err == nil {
		t.Fatal("ticket remained usable after connection setup failure")
	}
	conn, err := dialSocket(t, f.app.Addr().String(), ticket, map[string]string{"Origin": "http://localhost:8080"})
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close(ws.StatusNormalClosure, "test complete")
	ctx, stop := context.WithTimeout(context.Background(), 3*time.Second)
	defer stop()
	write := func(v any) {
		t.Helper()
		raw, _ := json.Marshal(v)
		if err := conn.Write(ctx, ws.MessageText, raw); err != nil {
			t.Fatal(err)
		}
	}
	read := func() map[string]any {
		t.Helper()
		_, raw, err := conn.Read(ctx)
		if err != nil {
			t.Fatal(err)
		}
		var out map[string]any
		if err := json.Unmarshal(raw, &out); err != nil {
			t.Fatal(err)
		}
		return out
	}
	write(map[string]any{"type": "subscribe", "request_id": "req-1", "subscription_id": "s1", "collection_id": collection})
	if got := read(); got["type"] != "subscribed" || got["subscription_id"] != "s1" {
		t.Fatalf("subscribe response = %v", got)
	}
	row := f.call("POST", projectPath+"/collections/"+collection+"/records", `{"data":{"n":1}}`, nil, 201, "")
	event := read()
	if event["type"] != "event" || event["event_type"] != "record.created" || event["resource_id"] != row["id"] {
		t.Fatalf("event = %v", event)
	}
	write(map[string]any{"type": "ack", "request_id": "ack-1", "subscription_id": "s1", "event_id": event["event_id"]})
	write(map[string]any{"type": "ping", "request_id": "p1"})
	if got := read(); got["type"] != "pong" || got["request_id"] != "p1" {
		t.Fatalf("ping response = %v", got)
	}
	write(map[string]any{"type": "unsubscribe", "request_id": "u1", "subscription_id": "s1"})
	if got := read(); got["type"] != "unsubscribed" {
		t.Fatalf("unsubscribe response = %v", got)
	}
	write(map[string]any{"type": "subscribe", "request_id": "r2", "subscription_id": "s2", "collection_id": collection, "cursor": "foreign-cursor"})
	if got := read(); got["type"] != "resync_required" || got["subscription_id"] != "s2" {
		t.Fatalf("resync response = %v", got)
	}
	conn.Close(ws.StatusNormalClosure, "done")
	if _, err := dialSocket(t, f.app.Addr().String(), ticket, nil); err == nil {
		t.Fatal("replayed websocket ticket succeeded")
	}
}

func TestRealtimeReplaysMutationFromExplicitEmptyWatermarkAfterRestart(t *testing.T) {
	f := newRESTFixture(t)
	f.login()
	f.grant()
	collection := f.call("POST", projectPath+"/collections", `{"name":"empty-watermark","schema":{"fields":{"n":{"type":"integer"}}}}`, nil, 201, "")["id"].(string)
	serve := func() (context.CancelFunc, chan error) {
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan error, 1)
		go func() { done <- f.app.Serve(ctx) }()
		return cancel, done
	}
	read := func(conn *ws.Conn, timeout time.Duration) map[string]any {
		t.Helper()
		ctx, cancel := context.WithTimeout(context.Background(), timeout)
		defer cancel()
		_, raw, err := conn.Read(ctx)
		if err != nil {
			t.Fatal(err)
		}
		var message map[string]any
		if err := json.Unmarshal(raw, &message); err != nil {
			t.Fatal(err)
		}
		return message
	}
	write := func(conn *ws.Conn, frame any) {
		t.Helper()
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		raw, _ := json.Marshal(frame)
		if err := conn.Write(ctx, ws.MessageText, raw); err != nil {
			t.Fatal(err)
		}
	}

	cancel, done := serve()
	ticket := f.call("POST", projectPath+"/realtime/tickets", "", nil, 201, "")["ticket"].(string)
	conn, err := dialSocket(t, f.app.Addr().String(), ticket, nil)
	if err != nil {
		t.Fatal(err)
	}
	write(conn, map[string]any{"type": "subscribe", "request_id": "initial", "subscription_id": "s0", "collection_id": collection})
	initial := read(conn, time.Second)
	if initial["type"] != "subscribed" || initial["event_id"] != nil || initial["sequence"] != nil {
		t.Fatalf("empty-project watermark = %v, want subscribed without event_id/sequence", initial)
	}
	snapshot := f.call("GET", projectPath+"/collections/"+collection+"/records?limit=10", "", nil, 200, "")
	if got := len(snapshot["items"].([]any)); got != 0 {
		t.Fatalf("snapshot items=%d before first mutation, want zero", got)
	}
	row := f.call("POST", projectPath+"/collections/"+collection+"/records", `{"data":{"n":7}}`, nil, 201, "")
	if err := conn.Close(ws.StatusNormalClosure, "reconnect with empty watermark"); err != nil {
		t.Fatal(err)
	}
	cancel()
	select {
	case <-done:
	case <-time.After(6 * time.Second):
		t.Fatal("server did not stop before restart")
	}

	app, err := Start(context.Background(), f.cfg, discardLogger())
	if err != nil {
		t.Fatal(err)
	}
	f.app = app
	restartCancel, restartDone := serve()
	defer func() {
		restartCancel()
		select {
		case <-restartDone:
		case <-time.After(6 * time.Second):
			t.Error("restarted server did not stop")
		}
	}()
	ticket = f.call("POST", projectPath+"/realtime/tickets", "", nil, 201, "")["ticket"].(string)
	conn, err = dialSocket(t, f.app.Addr().String(), ticket, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close(ws.StatusNormalClosure, "test complete")
	write(conn, map[string]any{"type": "subscribe", "request_id": "resume", "subscription_id": "s1", "collection_id": collection, "cursor": ""})
	if got := read(conn, time.Second); got["type"] != "subscribed" {
		t.Fatalf("resume watermark = %v", got)
	}
	event := read(conn, 2*time.Second)
	if event["type"] != "event" || event["event_type"] != "record.created" || event["resource_id"] != row["id"] {
		t.Fatalf("empty-cursor replay = %v; want mutation for record %v", event, row["id"])
	}
	firstEventID := event["event_id"]
	if err := conn.Close(ws.StatusNormalClosure, "replay same cursor"); err != nil {
		t.Fatal(err)
	}
	ticket = f.call("POST", projectPath+"/realtime/tickets", "", nil, 201, "")["ticket"].(string)
	conn, err = dialSocket(t, f.app.Addr().String(), ticket, nil)
	if err != nil {
		t.Fatal(err)
	}
	write(conn, map[string]any{"type": "subscribe", "request_id": "duplicate", "subscription_id": "s2", "collection_id": collection, "cursor": ""})
	_ = read(conn, time.Second)
	duplicate := read(conn, 2*time.Second)
	if duplicate["type"] != "event" || duplicate["event_id"] != firstEventID {
		t.Fatalf("replaying the same cursor = %v, want duplicate event_id %v", duplicate, firstEventID)
	}
	_ = conn.Close(ws.StatusNormalClosure, "done")
}

func TestRealtimeExpiredCursorResyncsBeforeSnapshot(t *testing.T) {
	f := newRESTFixture(t)
	f.login()
	f.grant()
	collection := f.call("POST", projectPath+"/collections", `{"name":"expired-cursor","schema":{"fields":{"n":{"type":"integer"}}}}`, nil, 201, "")["id"].(string)
	first := f.call("POST", projectPath+"/collections/"+collection+"/records", `{"data":{"n":1}}`, nil, 201, "")
	_, err := f.app.db.Exec(`UPDATE outbox SET created_at=? WHERE project_id='alpha'`, time.Now().Add(-2*time.Hour).UTC().Format(time.RFC3339Nano))
	if err != nil {
		t.Fatal(err)
	}
	second := f.call("POST", projectPath+"/collections/"+collection+"/records", `{"data":{"n":2}}`, nil, 201, "")
	_, err = f.app.db.Exec(`UPDATE outbox SET created_at=? WHERE project_id='alpha' AND resource_id=?`, time.Now().Add(-2*time.Hour).UTC().Format(time.RFC3339Nano), second["id"])
	if err != nil {
		t.Fatal(err)
	}
	var expiredCursor string
	if err := f.app.db.QueryRow(`SELECT event_id FROM outbox WHERE project_id='alpha' AND resource_id=?`, first["id"]).Scan(&expiredCursor); err != nil {
		t.Fatal(err)
	}
	serviceScope, err := identity.NewServiceScope("realtime-integration-retention", "alpha")
	if err != nil {
		t.Fatal(err)
	}
	if n, err := outbox.NewSQLiteRepository(dbx.New(f.app.db, dbx.SQLite)).Prune(t.Context(), serviceScope, time.Now().Add(-time.Hour), outbox.MaxPruneBatch); err != nil || n != 2 {
		t.Fatalf("pruned=%d, err=%v; want both old events removed", n, err)
	}
	third := f.call("POST", projectPath+"/collections/"+collection+"/records", `{"data":{"n":3}}`, nil, 201, "")
	var watermark string
	if err := f.app.db.QueryRow(`SELECT event_id FROM outbox WHERE project_id='alpha' AND resource_id=?`, third["id"]).Scan(&watermark); err != nil {
		t.Fatal(err)
	}
	ticket := f.call("POST", projectPath+"/realtime/tickets", "", nil, 201, "")["ticket"].(string)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- f.app.Serve(ctx) }()
	defer func() {
		cancel()
		select {
		case <-done:
		case <-time.After(6 * time.Second):
			t.Error("server did not stop")
		}
	}()
	conn, err := dialSocket(t, f.app.Addr().String(), ticket, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close(ws.StatusNormalClosure, "done")
	ctxRead, cancelRead := context.WithTimeout(ctx, time.Second)
	defer cancelRead()
	if err := conn.Write(ctxRead, ws.MessageText, []byte(`{"type":"subscribe","request_id":"expired","subscription_id":"s","collection_id":"`+collection+`","cursor":"`+expiredCursor+`"}`)); err != nil {
		t.Fatal(err)
	}
	read := func() map[string]any {
		t.Helper()
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_, raw, err := conn.Read(ctx)
		if err != nil {
			t.Fatal(err)
		}
		var frame map[string]any
		if err := json.Unmarshal(raw, &frame); err != nil {
			t.Fatal(err)
		}
		return frame
	}
	resync := read()
	if resync["type"] != "resync_required" || resync["event_id"] != watermark {
		t.Fatalf("expired cursor resync = %v", resync)
	}
	snapshot := f.call("GET", projectPath+"/collections/"+collection+"/records?limit=10", "", nil, 200, "")
	if got := len(snapshot["items"].([]any)); got != 3 {
		t.Fatalf("post-resync snapshot rows=%d, want 3", got)
	}
}

func TestRealtimeActiveConnectionClosesAfterSessionOrMembershipRevocation(t *testing.T) {
	for _, revoke := range []string{"session", "membership"} {
		t.Run(revoke, func(t *testing.T) {
			f := newRESTFixture(t)
			f.login()
			f.grant()
			collection := f.call("POST", projectPath+"/collections", `{"name":"revocation-`+revoke+`","schema":{"fields":{}}}`, nil, 201, "")["id"].(string)
			if err := f.app.Close(); err != nil {
				t.Fatal(err)
			}
			f.cfg.Realtime.IdentityCheckInterval = time.Second
			app, err := Start(context.Background(), f.cfg, discardLogger())
			if err != nil {
				t.Fatal(err)
			}
			f.app = app
			ticket := f.call("POST", projectPath+"/realtime/tickets", "", nil, 201, "")["ticket"].(string)
			ctx, cancel := context.WithCancel(context.Background())
			done := make(chan error, 1)
			go func() { done <- f.app.Serve(ctx) }()
			defer func() {
				cancel()
				select {
				case <-done:
				case <-time.After(6 * time.Second):
					t.Error("server did not stop")
				}
			}()
			conn, err := dialSocket(t, f.app.Addr().String(), ticket, nil)
			if err != nil {
				t.Fatal(err)
			}
			defer conn.Close(ws.StatusNormalClosure, "done")
			ctxWrite, cancelWrite := context.WithTimeout(ctx, time.Second)
			defer cancelWrite()
			frame := `{"type":"subscribe","request_id":"revoke","subscription_id":"s","collection_id":"` + collection + `"}`
			if err := conn.Write(ctxWrite, ws.MessageText, []byte(frame)); err != nil {
				t.Fatal(err)
			}
			ctxRead, cancelRead := context.WithTimeout(ctx, time.Second)
			_, _, err = conn.Read(ctxRead)
			cancelRead()
			if err != nil {
				t.Fatal(err)
			}
			if revoke == "session" {
				f.call("POST", projectPath+"/auth/logout", "", nil, 204, "")
			} else {
				f.exec(`DELETE FROM memberships WHERE project_id='alpha' AND principal_type='user' AND principal_id='reader'`)
			}
			ctxRead, cancelRead = context.WithTimeout(ctx, 3*time.Second)
			defer cancelRead()
			if _, _, err := conn.Read(ctxRead); err == nil {
				t.Fatalf("websocket remained open after %s revocation", revoke)
			} else if code := ws.CloseStatus(err); code != ws.StatusGoingAway && code != ws.StatusNormalClosure && !errors.Is(err, io.EOF) {
				t.Fatalf("peer did not observe a server close after %s revocation: close status=%v err=%v", revoke, code, err)
			}
		})
	}
}

func TestRealtimeOverflowMarkerIsReauthorizedBeforePeerWrite(t *testing.T) {
	f := newRESTFixture(t)
	f.login()
	f.grant()
	collection := f.call("POST", projectPath+"/collections", `{"name":"overflow-policy-revoke","schema":{"fields":{"n":{"type":"integer"}}}}`, nil, 201, "")["id"].(string)
	if err := f.app.Close(); err != nil {
		t.Fatal(err)
	}
	f.cfg.Realtime.QueueEvents = 1
	f.cfg.Realtime.PollInterval = 10 * time.Millisecond
	f.cfg.Realtime.IdentityCheckInterval = 20 * time.Millisecond
	app, err := Start(context.Background(), f.cfg, discardLogger())
	if err != nil {
		t.Fatal(err)
	}
	f.app = app
	eventHeld, markerHeld := make(chan struct{}), make(chan struct{})
	releaseEvent, releaseMarker := make(chan struct{}, 1), make(chan struct{}, 1)
	var eventOnce, markerOnce sync.Once
	f.app.wsHandler.SetBeforeHubWriteForTesting(func(m realtime.Message) {
		if m.Type == string(outbox.EventRecordCreated) {
			eventOnce.Do(func() { close(eventHeld); <-releaseEvent })
		}
		if m.Type == "resync_required" {
			markerOnce.Do(func() { close(markerHeld); <-releaseMarker })
		}
	})
	defer func() {
		select {
		case releaseEvent <- struct{}{}:
		default:
		}
		select {
		case releaseMarker <- struct{}{}:
		default:
		}
	}()
	ticket := f.call("POST", projectPath+"/realtime/tickets", "", nil, 201, "")["ticket"].(string)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- f.app.Serve(ctx) }()
	defer func() {
		cancel()
		select {
		case <-done:
		case <-time.After(6 * time.Second):
			t.Error("server did not stop")
		}
	}()
	conn, err := dialSocket(t, f.app.Addr().String(), ticket, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close(ws.StatusNormalClosure, "done")
	ctxWrite, cancelWrite := context.WithTimeout(ctx, time.Second)
	if err := conn.Write(ctxWrite, ws.MessageText, []byte(`{"type":"subscribe","request_id":"overflow","subscription_id":"s","collection_id":"`+collection+`"}`)); err != nil {
		cancelWrite()
		t.Fatal(err)
	}
	cancelWrite()
	ctxRead, cancelRead := context.WithTimeout(ctx, time.Second)
	_, _, err = conn.Read(ctxRead)
	cancelRead()
	if err != nil {
		t.Fatal(err)
	}
	f.call("POST", projectPath+"/collections/"+collection+"/records", `{"data":{"n":1}}`, nil, 201, "")
	select {
	case <-eventHeld:
	case <-time.After(2 * time.Second):
		t.Fatal("writer did not pause on first realtime event")
	}
	f.call("POST", projectPath+"/collections/"+collection+"/records", `{"data":{"n":2}}`, nil, 201, "")
	queuedDeadline := time.After(2 * time.Second)
	for f.app.realtimeHub.Stats().QueuedEvents == 0 {
		select {
		case <-queuedDeadline:
			t.Fatal("second event did not fill the bounded queue")
		case <-time.After(time.Millisecond):
		}
	}
	f.call("POST", projectPath+"/collections/"+collection+"/records", `{"data":{"n":3}}`, nil, 201, "")
	dropDeadline := time.After(2 * time.Second)
	for f.app.realtimeHub.Stats().DroppedConnections == 0 {
		select {
		case <-dropDeadline:
			t.Fatal("third event did not overflow the connection")
		case <-time.After(time.Millisecond):
		}
	}
	releaseEvent <- struct{}{}
	select {
	case <-markerHeld:
	case <-time.After(2 * time.Second):
		t.Fatal("writer did not pause on queued overflow watermark")
	}
	f.exec(`INSERT INTO policies(project_id,id,resource_type,action,resource_id,effect,expression_json,version,created_at) VALUES('alpha','overflow-policy-revoke','record','record.read','','deny','{"op":"true"}',1,'now')`)
	releaseMarker <- struct{}{}
	ctxRead, cancelRead = context.WithTimeout(context.Background(), 3*time.Second)
	defer cancelRead()
	if _, raw, readErr := conn.Read(ctxRead); readErr == nil {
		t.Fatalf("peer received a frame after collection-policy revocation: %s", string(raw))
	} else if code := ws.CloseStatus(readErr); code != ws.StatusGoingAway && code != ws.StatusNormalClosure && !errors.Is(readErr, io.EOF) {
		t.Fatalf("peer did not observe closure after policy revocation: status=%v err=%v", code, readErr)
	}
}

func TestRealtimeLiveHubDropsBoundedSlowConsumer(t *testing.T) {
	f := newRESTFixture(t)
	f.login()
	f.grant()
	collection := f.call("POST", projectPath+"/collections", `{"name":"bounded-slow","schema":{"fields":{"n":{"type":"integer"}}}}`, nil, 201, "")["id"].(string)
	if err := f.app.Close(); err != nil {
		t.Fatal(err)
	}
	f.cfg.Realtime.QueueEvents = 1
	f.cfg.Realtime.PollInterval = 10 * time.Millisecond
	app, err := Start(context.Background(), f.cfg, discardLogger())
	if err != nil {
		t.Fatal(err)
	}
	f.app = app
	ticket := f.call("POST", projectPath+"/realtime/tickets", "", nil, 201, "")["ticket"].(string)
	connectionID, err := f.app.tickets.Consume(t.Context(), ticket)
	if err != nil {
		t.Fatal(err)
	}
	connection, err := f.app.realtimeHub.Open(t.Context(), connectionID)
	if err != nil {
		t.Fatal(err)
	}
	if err := connection.Subscribe(t.Context(), "slow", collection, "", nil); err != nil {
		t.Fatal(err)
	}
	if marker := <-connection.Messages(); marker.Type != "subscribed" {
		t.Fatalf("subscription marker=%+v", marker)
	}
	for i := 0; i < 4; i++ {
		f.call("POST", projectPath+"/collections/"+collection+"/records", `{"data":{"n":`+fmt.Sprint(i)+`}}`, nil, 201, "")
	}
	deadline := time.After(2 * time.Second)
	for f.app.realtimeHub.Stats().DroppedConnections == 0 {
		select {
		case <-deadline:
			t.Fatal("hub did not drop a consumer whose one-event queue filled")
		case <-time.After(10 * time.Millisecond):
		}
	}
	if got := f.app.realtimeHub.Stats().Connections; got != 1 {
		t.Fatalf("connection disappeared before its terminal marker drained: connections=%d", got)
	}
	marker, ok := <-connection.Messages()
	if !ok || marker.Type != "resync_required" {
		t.Fatalf("slow-consumer marker=%+v, open=%t; want bounded resync marker", marker, ok)
	}
	connection.Close()
	if got := f.app.realtimeHub.Stats().Connections; got != 0 {
		t.Fatalf("connections after terminal marker drained and close=%d, want zero", got)
	}
}

func dialSocket(t *testing.T, addr, ticket string, headers map[string]string) (*ws.Conn, error) {
	t.Helper()
	return dialSocketURL(t, "ws://"+addr+"/v1/realtime", ticket, headers)
}

func dialSocketURL(t *testing.T, target, ticket string, headers map[string]string) (*ws.Conn, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	h := make(http.Header)
	for key, value := range headers {
		h.Set(key, value)
	}
	conn, _, err := ws.Dial(ctx, target, &ws.DialOptions{Subprotocols: []string{"nucleus.v1", "nucleus.auth." + ticket}, HTTPHeader: h})
	return conn, err
}

func TestRealtimeTicketRejectsUnknownProjectWithoutCreatingTicket(t *testing.T) {
	f := newRESTFixture(t)
	f.login()
	f.call("POST", "/v1/projects/missing/realtime/tickets", "", nil, 404, "NOT_FOUND")
}

func TestRealtimeWebSocketSurvivesHTTPTimeouts(t *testing.T) {
	f := newRESTFixture(t)
	f.login()
	f.grant()
	collection := f.call("POST", projectPath+"/collections", `{"name":"timeout-live","schema":{"fields":{}}}`, nil, 201, "")["id"].(string)
	ticket := f.call("POST", projectPath+"/realtime/tickets", "", nil, 201, "")["ticket"].(string)
	f.app.server.ReadTimeout = 100 * time.Millisecond
	f.app.server.WriteTimeout = 100 * time.Millisecond
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- f.app.Serve(ctx) }()
	defer func() {
		cancel()
		select {
		case <-done:
		case <-time.After(7 * time.Second):
			t.Error("server did not stop")
		}
	}()
	conn, err := dialSocket(t, f.app.Addr().String(), ticket, map[string]string{"Origin": "http://localhost:8080"})
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close(ws.StatusNormalClosure, "done")
	time.Sleep(500 * time.Millisecond)
	request, _ := json.Marshal(map[string]any{"type": "subscribe", "request_id": "timeout-sub", "subscription_id": "s", "collection_id": collection})
	writeCtx, writeCancel := context.WithTimeout(ctx, time.Second)
	defer writeCancel()
	if err := conn.Write(writeCtx, ws.MessageText, request); err != nil {
		t.Fatalf("write after HTTP deadlines: %v", err)
	}
	readCtx, readCancel := context.WithTimeout(ctx, 2*time.Second)
	defer readCancel()
	_, frame, err := conn.Read(readCtx)
	if err != nil {
		t.Fatalf("read after HTTP deadlines: %v", err)
	}
	var response map[string]any
	if err := json.Unmarshal(frame, &response); err != nil {
		t.Fatal(err)
	}
	if response["type"] != "subscribed" {
		t.Fatalf("response = %v", response)
	}
	// Keep the native client's read loop active so it handles control pings,
	// while sending no application frames for multiple server ping intervals.
	// The next mutation proves the quiet connection stayed usable.
	type receivedFrame struct {
		frame []byte
		err   error
	}
	frames := make(chan receivedFrame, 1)
	eventCtx, eventCancel := context.WithTimeout(ctx, 75*time.Second)
	defer eventCancel()
	go func() {
		_, frame, err := conn.Read(eventCtx)
		frames <- receivedFrame{frame: frame, err: err}
	}()
	time.Sleep(65 * time.Second)
	f.call("POST", projectPath+"/collections/"+collection+"/records", `{"data":{}}`, nil, 201, "")
	var eventFrame []byte
	select {
	case received := <-frames:
		if received.err != nil {
			t.Fatalf("quiet websocket did not survive multiple heartbeat intervals: %v", received.err)
		}
		eventFrame = received.frame
	case <-eventCtx.Done():
		t.Fatalf("quiet websocket produced no event after idle period: %v", eventCtx.Err())
	}
	var event map[string]any
	if err := json.Unmarshal(eventFrame, &event); err != nil {
		t.Fatal(err)
	}
	if event["type"] != "event" || event["event_type"] != "record.created" {
		t.Fatalf("event after quiet interval = %v", event)
	}
	started := time.Now()
	pipeReader, pipeWriter := io.Pipe()
	req, _ := http.NewRequest(http.MethodPost, "http://"+f.app.Addr().String()+projectPath+"/auth/login", pipeReader)
	req.Header.Set("Content-Type", "application/json")
	writeDone := make(chan struct{})
	go func() {
		defer close(writeDone)
		_, _ = pipeWriter.Write([]byte(`{"email":`))
		time.Sleep(300 * time.Millisecond)
		_, _ = pipeWriter.Write([]byte(`"reader@example.test","password":"a long test password"}`))
		_ = pipeWriter.Close()
	}()
	responseBody, httpErr := http.DefaultClient.Do(req)
	if responseBody != nil {
		_ = responseBody.Body.Close()
	}
	if httpErr == nil && responseBody.StatusCode < http.StatusBadRequest {
		t.Fatalf("slow ordinary HTTP request returned %d despite the configured read timeout", responseBody.StatusCode)
	}
	if time.Since(started) > 2*time.Second {
		t.Fatal("ordinary HTTP request did not remain time bounded")
	}
	<-writeDone
}

func TestRealtimeShutdownClosesActiveConnectionBeforeDatabase(t *testing.T) {
	f := newRESTFixture(t)
	f.login()
	f.grant()
	collection := f.call("POST", projectPath+"/collections", `{"name":"shutdown-live","schema":{"fields":{}}}`, nil, 201, "")["id"].(string)
	ticket := f.call("POST", projectPath+"/realtime/tickets", "", nil, 201, "")["ticket"].(string)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	serveDone := make(chan error, 1)
	go func() { serveDone <- f.app.Serve(ctx) }()
	conn, err := dialSocket(t, f.app.Addr().String(), ticket, map[string]string{"Origin": "http://localhost:8080"})
	if err != nil {
		t.Fatal(err)
	}
	writeCtx, stop := context.WithTimeout(ctx, time.Second)
	if err := conn.Write(writeCtx, ws.MessageText, []byte(`{"type":"subscribe","request_id":"shutdown-sub","subscription_id":"s","collection_id":"`+collection+`"}`)); err != nil {
		t.Fatal(err)
	}
	stop()
	readCtx, readCancel := context.WithTimeout(ctx, time.Second)
	_, _, err = conn.Read(readCtx)
	readCancel()
	if err != nil {
		t.Fatal(err)
	}
	if err := f.app.Close(); err != nil {
		t.Fatal(err)
	}
	readCtx, readCancel = context.WithTimeout(context.Background(), time.Second)
	defer readCancel()
	if _, _, err := conn.Read(readCtx); err == nil {
		t.Fatal("active websocket remained open after shutdown")
	}
	select {
	case <-serveDone:
	case <-time.After(time.Second):
		t.Fatal("Serve did not return after shutdown")
	}
}

func TestRealtimePolicyDenialReturnsSafeSubscriptionError(t *testing.T) {
	f := newRESTFixture(t)
	f.login()
	f.grant()
	collection := f.call("POST", projectPath+"/collections", `{"name":"policy-live","schema":{"fields":{"n":{"type":"integer"}}}}`, nil, 201, "")["id"].(string)
	row := f.call("POST", projectPath+"/collections/"+collection+"/records", `{"data":{"n":1}}`, nil, 201, "")
	ticket := f.call("POST", projectPath+"/realtime/tickets", "", nil, 201, "")["ticket"].(string)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- f.app.Serve(ctx) }()
	defer func() {
		cancel()
		select {
		case <-done:
		case <-time.After(7 * time.Second):
			t.Error("server did not stop")
		}
	}()
	conn, err := dialSocket(t, f.app.Addr().String(), ticket, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close(ws.StatusNormalClosure, "done")
	writeCtx, writeCancel := context.WithTimeout(ctx, time.Second)
	err = conn.Write(writeCtx, ws.MessageText, []byte(`{"type":"subscribe","request_id":"sub-1","subscription_id":"s","collection_id":"`+collection+`"}`))
	writeCancel()
	if err != nil {
		t.Fatal(err)
	}
	readCtx, readCancel := context.WithTimeout(ctx, time.Second)
	_, _, err = conn.Read(readCtx)
	readCancel()
	if err != nil {
		t.Fatal(err)
	}
	f.exec(`INSERT INTO policies(project_id,id,resource_type,action,resource_id,effect,expression_json,version,created_at) VALUES('alpha','revoke-live','record','record.read','','deny','{"op":"true"}',1,'now')`)
	f.call("PATCH", projectPath+"/collections/"+collection+"/records/"+row["id"].(string), `{"data":{"n":2}}`, map[string]string{"If-Match": "\"1\""}, 200, "")
	readCtx, readCancel = context.WithTimeout(ctx, 2*time.Second)
	_, raw, err := conn.Read(readCtx)
	readCancel()
	if err != nil {
		t.Fatal(err)
	}
	var response map[string]any
	if err := json.Unmarshal(raw, &response); err != nil {
		t.Fatal(err)
	}
	if response["type"] != "error" || response["code"] != "permission_denied" || response["subscription_id"] != "s" || response["message"] != "subscription access changed" {
		t.Fatalf("unsafe or unexpected policy denial response: %v", response)
	}
}

func TestRealtimeHubDropClosesWebSocketReaderPromptly(t *testing.T) {
	f := newRESTFixture(t)
	f.login()
	f.grant()
	collection := f.call("POST", projectPath+"/collections", `{"name":"drop-live","schema":{"fields":{}}}`, nil, 201, "")["id"].(string)
	ticket := f.call("POST", projectPath+"/realtime/tickets", "", nil, 201, "")["ticket"].(string)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- f.app.Serve(ctx) }()
	conn, err := dialSocket(t, f.app.Addr().String(), ticket, nil)
	if err != nil {
		t.Fatal(err)
	}
	writeCtx, stop := context.WithTimeout(ctx, time.Second)
	err = conn.Write(writeCtx, ws.MessageText, []byte(`{"type":"subscribe","request_id":"sub","subscription_id":"s","collection_id":"`+collection+`"}`))
	stop()
	if err != nil {
		t.Fatal(err)
	}
	readCtx, readCancel := context.WithTimeout(ctx, time.Second)
	_, _, err = conn.Read(readCtx)
	readCancel()
	if err != nil {
		t.Fatal(err)
	}
	dropCtx, dropCancel := context.WithTimeout(ctx, time.Second)
	err = f.app.realtimeHub.Close(dropCtx)
	dropCancel()
	if err != nil {
		t.Fatal(err)
	}
	closedAt := time.Now()
	readCtx, readCancel = context.WithTimeout(ctx, time.Second)
	defer readCancel()
	if _, _, err := conn.Read(readCtx); err == nil {
		t.Fatal("websocket reader stayed open after hub dropped its connection")
	}
	if elapsed := time.Since(closedAt); elapsed > 500*time.Millisecond {
		t.Fatalf("hub drop took %s to close websocket read, want under 500ms", elapsed)
	}
	_ = conn.Close(ws.StatusNormalClosure, "done")
}

func TestRealtimeFrameLimitAndMalformedFrames(t *testing.T) {
	f := newRESTFixture(t)
	f.login()
	validTicket := f.call("POST", projectPath+"/realtime/tickets", "", nil, 201, "")["ticket"].(string)
	oversizedTicket := f.call("POST", projectPath+"/realtime/tickets", "", nil, 201, "")["ticket"].(string)
	malformedTicket := f.call("POST", projectPath+"/realtime/tickets", "", nil, 201, "")["ticket"].(string)
	binaryTicket := f.call("POST", projectPath+"/realtime/tickets", "", nil, 201, "")["ticket"].(string)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- f.app.Serve(ctx) }()
	defer func() {
		cancel()
		select {
		case <-done:
		case <-time.After(7 * time.Second):
			t.Error("server did not stop")
		}
	}()
	valid, err := dialSocket(t, f.app.Addr().String(), validTicket, nil)
	if err != nil {
		t.Fatal(err)
	}
	boundary := []byte(`{"type":"ping","request_id":"b"}`)
	boundary = append(boundary, bytes.Repeat([]byte(" "), (16<<10)-len(boundary))...)
	if err := valid.Write(ctx, ws.MessageText, boundary); err != nil {
		t.Fatalf("exact 16 KiB frame rejected: %v", err)
	}
	readCtx, readCancel := context.WithTimeout(ctx, time.Second)
	_, response, err := valid.Read(readCtx)
	readCancel()
	if err != nil {
		t.Fatalf("read exact-boundary response: %v", err)
	}
	var pong map[string]any
	if err := json.Unmarshal(response, &pong); err != nil || pong["type"] != "pong" {
		t.Fatalf("exact-boundary response = %s, %v", response, err)
	}
	_ = valid.Close(ws.StatusNormalClosure, "done")

	oversized, err := dialSocket(t, f.app.Addr().String(), oversizedTicket, nil)
	if err != nil {
		t.Fatal(err)
	}
	tooBig := append(append([]byte(nil), boundary...), ' ')
	if err := oversized.Write(ctx, ws.MessageText, tooBig); err != nil {
		t.Fatalf("write oversized test frame: %v", err)
	}
	readCtx, readCancel = context.WithTimeout(ctx, time.Second)
	_, _, err = oversized.Read(readCtx)
	readCancel()
	if err == nil {
		t.Fatal("oversized frame did not close websocket")
	}
	_ = oversized.Close(ws.StatusNormalClosure, "done")

	malformed, err := dialSocket(t, f.app.Addr().String(), malformedTicket, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := malformed.Write(ctx, ws.MessageText, []byte(`{"type":"ping","type":"ack"}`)); err != nil {
		t.Fatal(err)
	}
	readCtx, readCancel = context.WithTimeout(ctx, time.Second)
	_, malformedFrame, err := malformed.Read(readCtx)
	readCancel()
	if err != nil {
		t.Fatalf("duplicate JSON safe error response: %v", err)
	}
	var malformedError map[string]any
	if err := json.Unmarshal(malformedFrame, &malformedError); err != nil || malformedError["type"] != "error" {
		t.Fatalf("duplicate JSON response = %s (%v)", malformedFrame, err)
	}
	readCtx, readCancel = context.WithTimeout(ctx, time.Second)
	_, _, err = malformed.Read(readCtx)
	readCancel()
	if err == nil {
		t.Fatal("duplicate JSON fields did not close websocket after error")
	}
	_ = malformed.Close(ws.StatusNormalClosure, "done")

	binary, err := dialSocket(t, f.app.Addr().String(), binaryTicket, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := binary.Write(ctx, ws.MessageBinary, []byte("not-json")); err != nil {
		t.Fatal(err)
	}
	readCtx, readCancel = context.WithTimeout(ctx, time.Second)
	_, frame, err := binary.Read(readCtx)
	readCancel()
	if err != nil {
		t.Fatalf("binary-frame error response: %v", err)
	}
	var protocolError map[string]any
	if err := json.Unmarshal(frame, &protocolError); err != nil || protocolError["type"] != "error" {
		t.Fatalf("binary frame response = %s (%v)", frame, err)
	}
	_ = binary.Close(ws.StatusNormalClosure, "done")
}
