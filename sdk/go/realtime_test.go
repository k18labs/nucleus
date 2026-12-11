package nucleus

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	ws "github.com/coder/websocket"
)

func TestConnectRealtimeUsesSingleUseSubprotocolAndTypedMessages(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/realtime" {
			conn, err := ws.Accept(w, r, &ws.AcceptOptions{Subprotocols: []string{"nucleus.v1"}, InsecureSkipVerify: true, CompressionMode: ws.CompressionDisabled})
			if err != nil {
				t.Errorf("accept websocket: %v", err)
				return
			}
			_, payload, err := conn.Read(r.Context())
			if err != nil {
				t.Errorf("read subscribe: %v", err)
				return
			}
			var request map[string]any
			if err := json.Unmarshal(payload, &request); err != nil {
				t.Errorf("decode subscribe: %v", err)
				return
			}
			if request["type"] != "subscribe" || request["cursor"] != "e0" || strings.Contains(string(payload), "single-use-secret") {
				t.Errorf("subscribe payload=%s", payload)
			}
			if err := conn.Write(r.Context(), ws.MessageText, []byte(`{"type":"event","event_type":"record.updated","subscription_id":"s1","event_id":"ev1","sequence":3,"collection_id":"c1","resource_id":"r1","version":2}`)); err != nil {
				t.Errorf("write event: %v", err)
			}
			return
		}
		if r.URL.Path != "/v1/projects/project-1/realtime/tickets" || r.Header.Get("Authorization") != "Bearer access" || r.URL.RawQuery != "" {
			t.Fatalf("ticket request %s %s auth=%q", r.Method, r.URL.String(), r.Header.Get("Authorization"))
		}
		if values := r.Header.Values("Cache-Control"); len(values) != 1 || values[0] != "no-store" {
			t.Errorf("ticket cache control=%v", values)
		}
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ticket":"single-use-secret","expires_at":"2026-12-11T12:00:00Z"}`))
	}))
	defer server.Close()
	client, err := NewClient(server.URL, "project-1", AllowInsecureLoopback())
	if err != nil {
		t.Fatal(err)
	}
	conn, err := client.ConnectRealtime(context.Background(), "access", RealtimeOptions{MaxDeduplicatedEvents: 4})
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if conn.conn.Subprotocol() != "nucleus.v1" {
		t.Fatalf("protocol=%q", conn.conn.Subprotocol())
	}
	if err := conn.Subscribe(SubscribeOptions{SubscriptionID: "s1", CollectionID: "c1", Cursor: &RealtimeCursor{ProjectID: "project-1", CollectionID: "c1", EventID: "e0"}}); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	message, err := conn.Read(ctx)
	if err != nil || message.Type != "event" || message.Sequence != 3 || message.Version != 2 {
		t.Fatalf("Read() = %+v, %v", message, err)
	}
}

func TestRealtimeRejectsUnscopedCursorAndOversizedMessage(t *testing.T) {
	conn := &RealtimeConnection{projectID: "p", maxFrameBytes: 32}
	if err := conn.Subscribe(SubscribeOptions{SubscriptionID: "s", CollectionID: "c", Cursor: &RealtimeCursor{ProjectID: "other", CollectionID: "c", EventID: "e"}}); err == nil {
		t.Fatal("accepted cursor from another project")
	}
	if _, err := decodeRealtimeMessage([]byte(`{"type":"ping","request_id":"r"}`), 8); err == nil {
		t.Fatal("accepted oversized server message")
	}
	if _, err := decodeRealtimeMessage([]byte(`{"type":"pong","request_id":"r","request_id":"duplicate"}`), 256); err == nil {
		t.Fatal("accepted duplicate JSON field")
	}
	if _, err := decodeRealtimeMessage([]byte(`{"type":"unknown"}`), 256); err == nil {
		t.Fatal("accepted unknown realtime message type")
	}
}

func TestRealtimeIteratorUsesCallerCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	iterator := (&RealtimeConnection{}).Iterator(ctx)
	if _, ok, err := iterator.Next(); err == nil || ok {
		t.Fatalf("Next() = ok %v, err %v", ok, err)
	}
}

func TestRealtimeControlMessagesAndEmptyReplayCursor(t *testing.T) {
	client, serverConn := realtimeTestConnection(t)
	defer client.Close()
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	operations := []struct {
		call func() error
		want map[string]any
	}{
		{func() error {
			return client.Subscribe(SubscribeOptions{SubscriptionID: "s", CollectionID: "c", Cursor: &RealtimeCursor{ProjectID: "p", CollectionID: "c", EventID: ""}})
		}, map[string]any{"type": "subscribe", "request_id": "1", "subscription_id": "s", "collection_id": "c", "cursor": ""}},
		{func() error { return client.Ack("s", "e") }, map[string]any{"type": "ack", "request_id": "2", "subscription_id": "s", "event_id": "e"}},
		{func() error { return client.Unsubscribe("s") }, map[string]any{"type": "unsubscribe", "request_id": "3", "subscription_id": "s"}},
		{func() error { return client.Ping() }, map[string]any{"type": "ping", "request_id": "4"}},
	}
	for _, operation := range operations {
		if err := operation.call(); err != nil {
			t.Fatal(err)
		}
		_, raw, err := serverConn.Read(ctx)
		if err != nil {
			t.Fatal(err)
		}
		var got map[string]any
		if err := json.Unmarshal(raw, &got); err != nil {
			t.Fatal(err)
		}
		for key, value := range operation.want {
			if got[key] != value {
				t.Fatalf("message=%s, %s=%v want %v", raw, key, got[key], value)
			}
		}
	}
}

func realtimeTestConnection(t *testing.T) (*RealtimeConnection, *ws.Conn) {
	t.Helper()
	serverConnCh := make(chan *ws.Conn, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := ws.Accept(w, r, &ws.AcceptOptions{Subprotocols: []string{"nucleus.v1"}, InsecureSkipVerify: true, CompressionMode: ws.CompressionDisabled})
		if err != nil {
			t.Errorf("accept websocket: %v", err)
			return
		}
		serverConnCh <- conn
		<-r.Context().Done()
	}))
	t.Cleanup(server.Close)
	client, _, err := websocketDial(context.Background(), "ws"+strings.TrimPrefix(server.URL, "http")+"/v1/realtime", &ws.DialOptions{Subprotocols: []string{"nucleus.v1", "nucleus.auth.test-ticket"}, CompressionMode: ws.CompressionDisabled})
	if err != nil {
		t.Fatal(err)
	}
	select {
	case serverConn := <-serverConnCh:
		return &RealtimeConnection{conn: client, projectID: "p", maxFrameBytes: defaultRealtimeMessageBytes, maxDedupe: 8, seen: make(map[string]struct{})}, serverConn
	case <-time.After(time.Second):
		t.Fatal("websocket server did not accept connection")
		return nil, nil
	}
}
