package websocket

import (
	"testing"

	"github.com/k18labs/nucleus/internal/realtime"
)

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
