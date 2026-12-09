package core

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	ws "github.com/coder/websocket"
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
	if _, err := dialSocket(t, f.app.Addr().String(), queryTicket, map[string]string{"Origin": "http://localhost:8080", "Cookie": "access_token=ignored"}); err == nil {
		t.Fatal("websocket accepted Cookie")
	}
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
	f.exec(`INSERT INTO policies(project_id,id,resource_type,action,resource_id,effect,expression_json,version,created_at) VALUES('alpha','revoke-live','record','record.read',?,'deny','{"op":"true"}',1,'now')`, row["id"])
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
	readCtx, readCancel = context.WithTimeout(ctx, time.Second)
	defer readCancel()
	if _, _, err := conn.Read(readCtx); err == nil {
		t.Fatal("websocket reader stayed open after hub dropped its connection")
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
