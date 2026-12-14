package nucleus

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"

	ws "github.com/coder/websocket"
)

const defaultRealtimeMessageBytes = 16 << 10

type RealtimeOptions struct {
	MaxDeduplicatedEvents int
	MaxMessageBytes       int
}

type RealtimeCursor struct {
	ProjectID    string
	CollectionID string
	EventID      string
}

type SubscribeOptions struct {
	SubscriptionID string
	CollectionID   string
	Cursor         *RealtimeCursor
	Filter         json.RawMessage
}

type RealtimeIterator struct {
	connection *RealtimeConnection
	ctx        context.Context
	closed     bool
}

type RealtimeMessage struct {
	Type           string `json:"type"`
	RequestID      string `json:"request_id,omitempty"`
	SubscriptionID string `json:"subscription_id,omitempty"`
	EventType      string `json:"event_type,omitempty"`
	EventID        string `json:"event_id,omitempty"`
	Sequence       int64  `json:"sequence,omitempty"`
	CollectionID   string `json:"collection_id,omitempty"`
	ResourceID     string `json:"resource_id,omitempty"`
	Version        int64  `json:"version,omitempty"`
	Code           string `json:"code,omitempty"`
	Message        string `json:"message,omitempty"`
}

type realtimeTicket struct {
	Ticket string `json:"ticket"`
}

type RealtimeConnection struct {
	conn          *ws.Conn
	projectID     string
	maxFrameBytes int64
	maxDedupe     int
	nextRequest   atomic.Uint64
	writeMu       sync.Mutex
	readMu        sync.Mutex
	seenMu        sync.Mutex
	seen          map[string]struct{}
}

type realtimeRequest struct {
	Type           string          `json:"type"`
	RequestID      string          `json:"request_id"`
	SubscriptionID string          `json:"subscription_id,omitempty"`
	CollectionID   string          `json:"collection_id,omitempty"`
	Cursor         *string         `json:"cursor,omitempty"`
	EventID        string          `json:"event_id,omitempty"`
	Filter         json.RawMessage `json:"filter,omitempty"`
}

func (c *Client) ConnectRealtime(ctx context.Context, accessToken string, options RealtimeOptions) (*RealtimeConnection, error) {
	if accessToken == "" || strings.ContainsAny(accessToken, "\r\n") {
		return nil, errors.New("nucleus: valid bearer token is required")
	}
	max := options.MaxMessageBytes
	if max == 0 {
		max = defaultRealtimeMessageBytes
	}
	dedupe := options.MaxDeduplicatedEvents
	if dedupe == 0 {
		dedupe = 512
	}
	if max < 256 || max > 1<<20 || dedupe < 1 || dedupe > 16384 {
		return nil, errors.New("nucleus: realtime message or buffer limit is outside supported bounds")
	}
	var ticket realtimeTicket
	if err := c.doWithHeaders(ctx, http.MethodPost, "/realtime/tickets", accessToken, map[string]string{"Cache-Control": "no-store"}, nil, &ticket); err != nil {
		return nil, err
	}
	if ticket.Ticket == "" || len(ticket.Ticket) > 512 || strings.ContainsAny(ticket.Ticket, "., \t\r\n") {
		return nil, errors.New("nucleus: server returned an invalid realtime ticket")
	}
	u := *c.origin
	if u.Scheme == "https" {
		u.Scheme = "wss"
	} else {
		u.Scheme = "ws"
	}
	u.Path = "/v1/realtime"
	u.RawPath = ""
	u.RawQuery = ""
	u.Fragment = ""
	header := http.Header{}
	httpClient := *c.http
	httpClient.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	conn, response, err := websocketDial(ctx, u.String(), &ws.DialOptions{
		HTTPClient:      &httpClient,
		HTTPHeader:      header,
		Subprotocols:    []string{"nucleus.v1", "nucleus.auth." + ticket.Ticket},
		CompressionMode: ws.CompressionDisabled,
	})
	if err != nil {
		if response != nil && response.Body != nil {
			response.Body.Close()
			return nil, &APIError{StatusCode: response.StatusCode, RequestID: response.Header.Get("X-Request-ID")}
		}
		return nil, errors.New("nucleus: realtime websocket connection failed")
	}
	if conn.Subprotocol() != "nucleus.v1" {
		_ = conn.Close(ws.StatusProtocolError, "unsupported protocol")
		return nil, errors.New("nucleus: server did not negotiate nucleus.v1")
	}
	conn.SetReadLimit(int64(max))
	return &RealtimeConnection{conn: conn, projectID: c.projectID, maxFrameBytes: int64(max), maxDedupe: dedupe, seen: make(map[string]struct{})}, nil
}

func (r *RealtimeConnection) Subscribe(options SubscribeOptions) error {
	if !validRealtimeID(options.SubscriptionID) || !validRealtimeID(options.CollectionID) {
		return errors.New("nucleus: invalid realtime subscription or collection ID")
	}
	if options.Cursor != nil && (options.Cursor.ProjectID != r.projectID || options.Cursor.CollectionID != options.CollectionID || len(options.Cursor.EventID) > 128) {
		return errors.New("nucleus: realtime cursor does not match the active project and collection")
	}
	if options.Cursor != nil && options.Cursor.EventID != "" && !validRealtimeID(options.Cursor.EventID) {
		return errors.New("nucleus: invalid realtime cursor event ID")
	}
	var filter json.RawMessage
	if len(options.Filter) != 0 {
		if len(options.Filter) > 4096 || !json.Valid(options.Filter) {
			return errors.New("nucleus: invalid or oversized realtime filter")
		}
		filter = options.Filter
	}
	message := realtimeRequest{Type: "subscribe", RequestID: r.requestID(), SubscriptionID: options.SubscriptionID, CollectionID: options.CollectionID}
	if options.Cursor != nil {
		cursor := options.Cursor.EventID
		message.Cursor = &cursor
	}
	if filter != nil {
		message.Filter = filter
	}
	return r.write(message)
}

func (r *RealtimeConnection) Unsubscribe(subscriptionID string) error {
	if !validRealtimeID(subscriptionID) {
		return errors.New("nucleus: invalid subscription ID")
	}
	return r.write(realtimeRequest{Type: "unsubscribe", RequestID: r.requestID(), SubscriptionID: subscriptionID})
}

func (r *RealtimeConnection) Ack(subscriptionID, eventID string) error {
	if !validRealtimeID(subscriptionID) || !validRealtimeID(eventID) {
		return errors.New("nucleus: invalid acknowledgement ID")
	}
	return r.write(realtimeRequest{Type: "ack", RequestID: r.requestID(), SubscriptionID: subscriptionID, EventID: eventID})
}

func (r *RealtimeConnection) Ping() error {
	return r.write(realtimeRequest{Type: "ping", RequestID: r.requestID()})
}

func (r *RealtimeConnection) Read(ctx context.Context) (RealtimeMessage, error) {
	if err := ctx.Err(); err != nil {
		return RealtimeMessage{}, err
	}
	if r == nil || r.conn == nil {
		return RealtimeMessage{}, errors.New("nucleus: realtime connection is closed")
	}
	r.readMu.Lock()
	defer r.readMu.Unlock()
	for {
		typ, data, err := r.conn.Read(ctx)
		if err != nil {
			return RealtimeMessage{}, err
		}
		if typ != ws.MessageText {
			return RealtimeMessage{}, errors.New("nucleus: realtime server sent a non-text message")
		}
		message, err := decodeRealtimeMessage(data, int(r.maxFrameBytes))
		if err != nil {
			_ = r.conn.Close(ws.StatusProtocolError, "invalid message")
			return RealtimeMessage{}, err
		}
		if message.Type == "event" {
			key := message.SubscriptionID + "\x00" + message.EventID
			r.seenMu.Lock()
			if _, duplicate := r.seen[key]; duplicate {
				r.seenMu.Unlock()
				continue
			}
			r.seen[key] = struct{}{}
			if len(r.seen) > r.maxDedupe {
				for old := range r.seen {
					delete(r.seen, old)
					break
				}
			}
			r.seenMu.Unlock()
		}
		return message, nil
	}
}

func (r *RealtimeConnection) Iterator(ctx context.Context) *RealtimeIterator {
	return &RealtimeIterator{connection: r, ctx: ctx}
}

func (i *RealtimeIterator) Next() (RealtimeMessage, bool, error) {
	if i.closed {
		return RealtimeMessage{}, false, nil
	}
	if i.ctx == nil {
		return RealtimeMessage{}, false, errors.New("nucleus: realtime iterator requires a context")
	}
	if err := i.ctx.Err(); err != nil {
		i.closed = true
		return RealtimeMessage{}, false, err
	}
	message, err := i.connection.Read(i.ctx)
	if err != nil {
		if errors.Is(err, io.EOF) {
			i.closed = true
			return RealtimeMessage{}, false, nil
		}
		i.closed = true
		return RealtimeMessage{}, false, err
	}
	return message, true, nil
}

func (r *RealtimeConnection) Close() error {
	return r.conn.Close(ws.StatusNormalClosure, "client closed")
}

func (r *RealtimeConnection) requestID() string { return fmt.Sprintf("%d", r.nextRequest.Add(1)) }

func (r *RealtimeConnection) write(value any) error {
	data, err := json.Marshal(value)
	if err != nil {
		return fmt.Errorf("nucleus: encode realtime message: %w", err)
	}
	if int64(len(data)) > r.maxFrameBytes {
		return errors.New("nucleus: realtime client message exceeds configured limit")
	}
	r.writeMu.Lock()
	defer r.writeMu.Unlock()
	return r.conn.Write(context.Background(), ws.MessageText, data)
}

func validRealtimeID(value string) bool { return value != "" && len(value) <= 128 }

func decodeRealtimeMessage(data []byte, maximum int) (RealtimeMessage, error) {
	if len(data) > maximum {
		return RealtimeMessage{}, errors.New("nucleus: realtime server message exceeds configured limit")
	}
	if err := rejectDuplicateJSONKeys(data); err != nil {
		return RealtimeMessage{}, errors.New("nucleus: invalid realtime server message")
	}
	decoder := json.NewDecoder(strings.NewReader(string(data)))
	decoder.DisallowUnknownFields()
	var message RealtimeMessage
	if err := decoder.Decode(&message); err != nil {
		return RealtimeMessage{}, errors.New("nucleus: invalid realtime server message")
	}
	if message.Type == "" || !validRealtimeID(message.RequestID) && message.RequestID != "" || !validRealtimeID(message.SubscriptionID) && message.SubscriptionID != "" {
		return RealtimeMessage{}, errors.New("nucleus: invalid realtime server message")
	}
	var extra any
	if err := decoder.Decode(&extra); err != io.EOF {
		return RealtimeMessage{}, errors.New("nucleus: invalid realtime server message")
	}
	valid := false
	switch message.Type {
	case "subscribed", "resync_required", "unsubscribed":
		valid = validRealtimeID(message.SubscriptionID) && message.EventType == "" && message.ResourceID == "" && message.Version == 0
	case "event":
		valid = validRealtimeID(message.SubscriptionID) && validRealtimeID(message.EventID) && validRealtimeID(message.CollectionID) && validRealtimeID(message.ResourceID) && message.Sequence > 0 && message.Version > 0 && message.EventType != ""
	case "pong":
		valid = validRealtimeID(message.RequestID)
	case "error":
		valid = message.Code != "" && message.Message != ""
	}
	if !valid {
		return RealtimeMessage{}, errors.New("nucleus: invalid realtime server message")
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(data, &fields); err != nil {
		return RealtimeMessage{}, errors.New("nucleus: invalid realtime server message")
	}
	allowed := map[string]map[string]bool{
		"subscribed":      {"type": true, "request_id": true, "subscription_id": true, "event_id": true, "sequence": true},
		"resync_required": {"type": true, "request_id": true, "subscription_id": true, "event_id": true, "sequence": true},
		"unsubscribed":    {"type": true, "request_id": true, "subscription_id": true},
		"event":           {"type": true, "event_type": true, "request_id": true, "subscription_id": true, "event_id": true, "sequence": true, "collection_id": true, "resource_id": true, "version": true},
		"pong":            {"type": true, "request_id": true},
		"error":           {"type": true, "request_id": true, "subscription_id": true, "code": true, "message": true},
	}[message.Type]
	for key := range fields {
		if !allowed[key] {
			return RealtimeMessage{}, errors.New("nucleus: invalid realtime server message")
		}
	}
	return message, nil
}

func rejectDuplicateJSONKeys(data []byte) error {
	decoder := json.NewDecoder(strings.NewReader(string(data)))
	var value func() error
	value = func() error {
		token, err := decoder.Token()
		if err != nil {
			return err
		}
		delim, ok := token.(json.Delim)
		if !ok {
			return nil
		}
		switch delim {
		case '{':
			seen := make(map[string]struct{})
			for decoder.More() {
				keyToken, err := decoder.Token()
				if err != nil {
					return err
				}
				key, ok := keyToken.(string)
				if !ok {
					return errors.New("nucleus: invalid JSON object key")
				}
				if _, exists := seen[key]; exists {
					return errors.New("nucleus: duplicate JSON object key")
				}
				seen[key] = struct{}{}
				if err := value(); err != nil {
					return err
				}
			}
			closeToken, err := decoder.Token()
			if err != nil || closeToken != json.Delim('}') {
				return errors.New("nucleus: malformed JSON object")
			}
		case '[':
			for decoder.More() {
				if err := value(); err != nil {
					return err
				}
			}
			closeToken, err := decoder.Token()
			if err != nil || closeToken != json.Delim(']') {
				return errors.New("nucleus: malformed JSON array")
			}
		default:
			return errors.New("nucleus: unexpected JSON delimiter")
		}
		return nil
	}
	if err := value(); err != nil {
		return err
	}
	if _, err := decoder.Token(); err != io.EOF {
		return errors.New("nucleus: trailing JSON data")
	}
	return nil
}
