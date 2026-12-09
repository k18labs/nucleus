// Package websocket adapts the authenticated realtime service to WebSocket.
package websocket

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	ws "github.com/coder/websocket"
	"github.com/k18labs/nucleus/internal/policy"
	"github.com/k18labs/nucleus/internal/realtime"
)

const (
	protocol       = "nucleus.v1"
	authProtocol   = "nucleus.auth."
	writeTimeout   = 10 * time.Second
	pingInterval   = 25 * time.Second
	idleTimeout    = 3 * pingInterval
	messageTimeout = 2 * time.Minute
	maxIdentifier  = 128
)

type Handler struct {
	tickets      *realtime.Tickets
	hub          *realtime.Hub
	origin       string
	limit        int64
	queue        int
	pingEvery    time.Duration
	idleAfter    time.Duration
	messageAfter time.Duration

	mu                    sync.Mutex
	active                map[*ws.Conn]struct{}
	done                  sync.WaitGroup
	closed                bool
	beforeHubWriteForTest func(realtime.Message)
}

func New(tickets *realtime.Tickets, hub *realtime.Hub, origin string, maxFrameBytes, queueEvents int) (*Handler, error) {
	if tickets == nil || hub == nil || origin == "" || maxFrameBytes < 256 || queueEvents < 1 {
		return nil, fmt.Errorf("create websocket handler: invalid dependency or configuration")
	}
	return &Handler{tickets: tickets, hub: hub, origin: origin, limit: int64(maxFrameBytes), queue: queueEvents, pingEvery: pingInterval, idleAfter: idleTimeout, messageAfter: messageTimeout, active: make(map[*ws.Conn]struct{})}, nil
}

// SetBeforeHubWriteForTesting installs a narrow synchronization hook for
// deterministic transport tests. Production callers should leave it unset.
func (h *Handler) SetBeforeHubWriteForTesting(hook func(realtime.Message)) {
	h.mu.Lock()
	h.beforeHubWriteForTest = hook
	h.mu.Unlock()
}

func (h *Handler) beforeHubWrite(m realtime.Message) {
	h.mu.Lock()
	hook := h.beforeHubWriteForTest
	h.mu.Unlock()
	if hook != nil {
		hook(m)
	}
}

func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet || !isUpgrade(r) {
		http.Error(w, "websocket upgrade required", http.StatusUpgradeRequired)
		return
	}
	if r.URL.RawQuery != "" || len(r.Header.Values("Authorization")) != 0 {
		http.Error(w, "invalid websocket request", http.StatusBadRequest)
		return
	}
	origins := r.Header.Values("Origin")
	if len(origins) > 1 || len(origins) == 1 && (origins[0] == "null" || origins[0] != h.origin) {
		http.Error(w, "invalid websocket origin", http.StatusForbidden)
		return
	}
	ticket, ok := offeredTicket(r.Header.Values("Sec-WebSocket-Protocol"))
	if !ok {
		http.Error(w, "invalid websocket subprotocol", http.StatusBadRequest)
		return
	}
	identity, err := h.tickets.Consume(r.Context(), ticket)
	if err != nil {
		status := http.StatusServiceUnavailable
		if errors.Is(err, realtime.ErrInvalidTicket) {
			status = http.StatusUnauthorized
		}
		http.Error(w, "invalid websocket credentials", status)
		return
	}
	connection, err := h.hub.Open(r.Context(), identity)
	if err != nil {
		http.Error(w, "websocket unavailable", http.StatusServiceUnavailable)
		return
	}
	controller := http.NewResponseController(w)
	if err := controller.SetReadDeadline(time.Time{}); err != nil {
		connection.Close()
		http.Error(w, "websocket unavailable", http.StatusServiceUnavailable)
		return
	}
	if err := controller.SetWriteDeadline(time.Time{}); err != nil {
		connection.Close()
		http.Error(w, "websocket unavailable", http.StatusServiceUnavailable)
		return
	}
	var lastPong atomic.Pointer[time.Time]
	lastPongAt := time.Now()
	lastPong.Store(&lastPongAt)
	conn, err := ws.Accept(w, r, &ws.AcceptOptions{
		Subprotocols:       []string{protocol},
		InsecureSkipVerify: true, // Origin was checked exactly above.
		CompressionMode:    ws.CompressionDisabled,
		OnPongReceived: func(context.Context, []byte) {
			pongAt := time.Now()
			lastPong.Store(&pongAt)
		},
	})
	if err != nil {
		connection.Close()
		return
	}
	if conn.Subprotocol() != protocol {
		_ = conn.Close(ws.StatusPolicyViolation, "unsupported protocol")
		connection.Close()
		return
	}
	conn.SetReadLimit(h.limit)
	h.mu.Lock()
	if h.closed {
		h.mu.Unlock()
		_ = conn.Close(ws.StatusGoingAway, "server shutdown")
		connection.Close()
		return
	}
	h.active[conn] = struct{}{}
	h.done.Add(1)
	h.mu.Unlock()
	defer func() {
		connection.Close()
		_ = conn.Close(ws.StatusNormalClosure, "closed")
		h.mu.Lock()
		delete(h.active, conn)
		h.mu.Unlock()
		h.done.Done()
	}()

	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()
	out := make(chan serverFrame, h.queue+8)
	writerDone := make(chan struct{})
	go func() {
		defer close(writerDone)
		h.writeLoop(ctx, conn, connection, out)
	}()
	go func() {
		ticker := time.NewTicker(h.pingEvery)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				if time.Since(*lastPong.Load()) >= h.idleAfter {
					cancel()
					_ = conn.CloseNow()
					return
				}
			}
		}
	}()
	readDone := make(chan error, 1)
	go func() { readDone <- h.readLoop(ctx, conn, connection, out) }()
	var readErr error
	select {
	case readErr = <-readDone:
	case <-connection.Revoked():
		// Revoke the transport context immediately so an in-flight socket write
		// cannot hold up the hub dispatcher or keep the peer open.
		cancel()
		_ = conn.CloseNow()
		readErr = <-readDone
	case <-writerDone:
		// The hub closes the message channel when it drops a slow consumer or
		// revokes the connection. Do not leave the peer's reader alive until
		// its idle deadline after the writer has stopped.
		cancel()
		_ = conn.CloseNow()
		readErr = <-readDone
	}
	cancel()
	_ = conn.CloseNow()
	<-writerDone
	if readErr != nil && !errors.Is(readErr, context.Canceled) {
		_ = conn.Close(ws.StatusPolicyViolation, "invalid message")
	}
}

type serverFrame struct {
	Type           string `json:"type"`
	EventType      string `json:"event_type,omitempty"`
	RequestID      string `json:"request_id,omitempty"`
	SubscriptionID string `json:"subscription_id,omitempty"`
	EventID        string `json:"event_id,omitempty"`
	Sequence       int64  `json:"sequence,omitempty"`
	CollectionID   string `json:"collection_id,omitempty"`
	ResourceID     string `json:"resource_id,omitempty"`
	Version        int64  `json:"version,omitempty"`
	Code           string `json:"code,omitempty"`
	Message        string `json:"message,omitempty"`
	written        chan struct{}
}

func (h *Handler) readLoop(ctx context.Context, conn *ws.Conn, c *realtime.Connection, out chan<- serverFrame) error {
	for {
		// coder/websocket closes the connection when a Read context is
		// canceled. Keep one connection-scoped context; heartbeat expiry below
		// bounds quiet or stalled reads without expiring responsive idle peers.
		kind, reader, err := conn.Reader(ctx)
		if err != nil {
			return err
		}
		// Reader returns after a data-frame header. Bound completion of the
		// entire (possibly fragmented) message from that point, while the
		// connection-scoped read can still process pongs during idle waits.
		messageTimer := time.AfterFunc(h.messageAfter, func() { _ = conn.CloseNow() })
		raw, err := io.ReadAll(reader)
		messageTimer.Stop()
		if err != nil {
			return err
		}
		if kind != ws.MessageText || int64(len(raw)) > h.limit {
			h.enqueueError(ctx, out, "", "invalid_message", "invalid message")
			return fmt.Errorf("unsupported or oversized websocket frame")
		}
		msg, err := decodeClientFrame(raw)
		if err != nil {
			h.enqueueError(ctx, out, "", "invalid_message", "invalid message")
			return err
		}
		if err := h.handleMessage(ctx, c, msg, out); err != nil {
			h.enqueueError(ctx, out, msg.RequestID, "invalid_message", "request could not be processed")
			return err
		}
	}
}

func isUpgrade(r *http.Request) bool {
	if !strings.EqualFold(strings.TrimSpace(r.Header.Get("Upgrade")), "websocket") {
		return false
	}
	for _, value := range r.Header.Values("Connection") {
		for _, token := range strings.Split(value, ",") {
			if strings.EqualFold(strings.TrimSpace(token), "upgrade") {
				return true
			}
		}
	}
	return false
}

type clientFrame struct {
	Type           string          `json:"type"`
	RequestID      string          `json:"request_id,omitempty"`
	SubscriptionID string          `json:"subscription_id,omitempty"`
	CollectionID   string          `json:"collection_id,omitempty"`
	Cursor         *string         `json:"cursor,omitempty"`
	Filter         json.RawMessage `json:"filter,omitempty"`
	EventID        string          `json:"event_id,omitempty"`
}

func decodeClientFrame(raw []byte) (clientFrame, error) {
	if len(raw) == 0 || !json.Valid(raw) || duplicateJSONKeys(raw) {
		return clientFrame{}, fmt.Errorf("invalid message")
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil || fields == nil {
		return clientFrame{}, fmt.Errorf("invalid message")
	}
	var frame clientFrame
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&frame); err != nil {
		return clientFrame{}, fmt.Errorf("invalid message")
	}
	allowed := map[string]map[string]bool{
		"subscribe":   {"type": true, "request_id": true, "subscription_id": true, "collection_id": true, "cursor": true, "filter": true},
		"unsubscribe": {"type": true, "request_id": true, "subscription_id": true},
		"ping":        {"type": true, "request_id": true},
		"ack":         {"type": true, "request_id": true, "subscription_id": true, "event_id": true},
	}
	keys := allowed[frame.Type]
	if keys == nil {
		return clientFrame{}, fmt.Errorf("unsupported message")
	}
	for key := range fields {
		if !keys[key] {
			return clientFrame{}, fmt.Errorf("unexpected message field")
		}
	}
	if frame.RequestID == "" || !validOptionalID(frame.RequestID) || !validOptionalID(frame.SubscriptionID) || !validOptionalID(frame.CollectionID) || (frame.Cursor != nil && len(*frame.Cursor) > 64) || len(frame.EventID) > 64 {
		return clientFrame{}, fmt.Errorf("invalid identifier")
	}
	switch frame.Type {
	case "subscribe":
		if frame.SubscriptionID == "" || frame.CollectionID == "" {
			return clientFrame{}, fmt.Errorf("missing subscription fields")
		}
	case "unsubscribe":
		if frame.SubscriptionID == "" {
			return clientFrame{}, fmt.Errorf("missing subscription")
		}
	case "ack":
		if frame.SubscriptionID == "" || frame.EventID == "" {
			return clientFrame{}, fmt.Errorf("missing acknowledgment fields")
		}
	}
	return frame, nil
}

func validOptionalID(s string) bool { return len(s) <= maxIdentifier }

func (h *Handler) handleMessage(ctx context.Context, c *realtime.Connection, m clientFrame, out chan<- serverFrame) error {
	switch m.Type {
	case "subscribe":
		var filter *policy.Expression
		if len(m.Filter) > 0 {
			decoded, err := policy.DecodeUnbound(m.Filter)
			if err != nil {
				return err
			}
			filter = &decoded
		}
		if err := c.SubscribeCursorRequest(ctx, m.SubscriptionID, m.CollectionID, m.Cursor, filter, m.RequestID); err != nil {
			return err
		}
		return nil
	case "unsubscribe":
		if err := c.Unsubscribe(m.SubscriptionID); err != nil {
			return err
		}
		return enqueue(ctx, out, serverFrame{Type: "unsubscribed", RequestID: m.RequestID, SubscriptionID: m.SubscriptionID})
	case "ping":
		return enqueue(ctx, out, serverFrame{Type: "pong", RequestID: m.RequestID})
	case "ack":
		return c.Ack(m.SubscriptionID, m.EventID)
	default:
		return fmt.Errorf("unsupported message")
	}
}

func (h *Handler) enqueueError(ctx context.Context, out chan<- serverFrame, requestID, code, message string) {
	written := make(chan struct{})
	if enqueue(ctx, out, serverFrame{Type: "error", RequestID: requestID, Code: code, Message: message, written: written}) != nil {
		return
	}
	timer := time.NewTimer(writeTimeout)
	defer timer.Stop()
	select {
	case <-written:
	case <-ctx.Done():
	case <-timer.C:
	}
}

func enqueue(ctx context.Context, out chan<- serverFrame, f serverFrame) error {
	select {
	case out <- f:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	default:
		return fmt.Errorf("websocket response queue full")
	}
}

func (h *Handler) writeLoop(ctx context.Context, conn *ws.Conn, connection *realtime.Connection, out <-chan serverFrame) {
	ticker := time.NewTicker(h.pingEvery)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			writeCtx, cancel := context.WithTimeout(ctx, writeTimeout)
			err := conn.Ping(writeCtx)
			cancel()
			if err != nil {
				return
			}
		case m, ok := <-connection.Messages():
			if !ok {
				return
			}
			h.beforeHubWrite(m)
			_, err := connection.WriteAuthorizedMessageIfCurrentContext(ctx, m, func(admitted realtime.Message) error {
				return h.writeJSON(ctx, conn, frameForHubMessage(admitted))
			})
			if err != nil {
				return
			}
		case f := <-out:
			if h.writeJSON(ctx, conn, f) != nil {
				return
			}
			if f.written != nil {
				close(f.written)
			}
		}
	}
}

func frameForHubMessage(m realtime.Message) serverFrame {
	frameType, eventType := m.Type, ""
	if strings.HasPrefix(m.Type, "record.") {
		frameType, eventType = "event", m.Type
	}
	frame := serverFrame{Type: frameType, EventType: eventType, RequestID: m.RequestID, SubscriptionID: m.SubscriptionID, EventID: m.EventID, Sequence: m.Sequence, CollectionID: m.CollectionID, ResourceID: m.ResourceID, Version: m.Version}
	if m.Type == "error" {
		frame.Code, frame.Message = "permission_denied", "subscription access changed"
	}
	return frame
}

func (h *Handler) writeJSON(ctx context.Context, conn *ws.Conn, frame serverFrame) error {
	body, err := json.Marshal(frame)
	if err != nil {
		return err
	}
	writeCtx, cancel := context.WithTimeout(ctx, writeTimeout)
	defer cancel()
	return conn.Write(writeCtx, ws.MessageText, body)
}

func offeredTicket(values []string) (string, bool) {
	var ticket string
	seen := map[string]bool{}
	for _, value := range values {
		for _, item := range strings.Split(value, ",") {
			item = strings.TrimSpace(item)
			if item == "" || seen[item] {
				return "", false
			}
			seen[item] = true
			if item == protocol {
				continue
			}
			if strings.HasPrefix(item, authProtocol) && len(item) > len(authProtocol) && ticket == "" {
				ticket = strings.TrimPrefix(item, authProtocol)
				continue
			}
			return "", false
		}
	}
	if !seen[protocol] || ticket == "" {
		return "", false
	}
	return ticket, true
}

// Close sends shutdown close frames to upgraded sockets and waits for their
// handlers to exit before the database is closed.
func (h *Handler) Close(ctx context.Context) error {
	h.mu.Lock()
	h.closed = true
	conns := make([]*ws.Conn, 0, len(h.active))
	for conn := range h.active {
		conns = append(conns, conn)
	}
	h.mu.Unlock()
	for _, conn := range conns {
		// CloseNow does not wait for the peer to read or answer a close frame;
		// shutdown must be able to release the database even with a stalled client.
		_ = conn.CloseNow()
	}
	done := make(chan struct{})
	go func() { h.done.Wait(); close(done) }()
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// duplicateJSONKeys rejects repeated object keys at any nesting level.
func duplicateJSONKeys(raw []byte) bool {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	if !consumeValue(dec) {
		return true
	}
	var extra any
	return dec.Decode(&extra) == nil
}

func consumeValue(dec *json.Decoder) bool {
	tok, err := dec.Token()
	if err != nil {
		return false
	}
	delim, ok := tok.(json.Delim)
	if !ok {
		return true
	}
	switch delim {
	case '{':
		seen := map[string]bool{}
		for dec.More() {
			key, err := dec.Token()
			if err != nil {
				return false
			}
			name, ok := key.(string)
			if !ok || seen[name] {
				return false
			}
			seen[name] = true
			if !consumeValue(dec) {
				return false
			}
		}
		end, err := dec.Token()
		return err == nil && end == json.Delim('}')
	case '[':
		for dec.More() {
			if !consumeValue(dec) {
				return false
			}
		}
		end, err := dec.Token()
		return err == nil && end == json.Delim(']')
	default:
		return false
	}
}
