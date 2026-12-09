package websocket

import (
	"strconv"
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

func TestDeniedSubscriptionRequestIDsAreRemoved(t *testing.T) {
	requests := &requestIDs{bySub: make(map[string]string)}
	for i := 0; i < 10_000; i++ {
		subscriptionID := "sub-" + strconv.Itoa(i)
		requestID := "request-" + strconv.Itoa(i)
		requests.set(subscriptionID, requestID)
		frame := frameForHubMessage(realtime.Message{Type: "error", SubscriptionID: subscriptionID}, requests)
		if frame.Type != "error" || frame.RequestID != requestID || frame.Code != "permission_denied" {
			t.Fatalf("denial frame = %#v", frame)
		}
		if _, ok := requests.bySub[subscriptionID]; ok {
			t.Fatalf("request ID for denied subscription %q was retained", subscriptionID)
		}
		if len(requests.bySub) != 0 {
			t.Fatalf("request-ID map grew to %d entries after denied subscription %d", len(requests.bySub), i)
		}
	}
}
