package gateway

import (
	"encoding/base64"
	"fmt"
	"strings"
	"testing"
	"time"
)

func TestCursorAuthenticatesQueryPositionAndExpiry(t *testing.T) {
	c, err := NewCursors()
	if err != nil {
		t.Fatal(err)
	}
	now := time.Unix(1700000000, 500000000).UTC()
	q := PageQuery{Project: "alpha", Principal: "user/alex", Path: "/collections", FilterHash: "123", Limit: 50}
	token, err := c.Encode(q, now, "last", now)
	if err != nil {
		t.Fatal(err)
	}
	at, id, err := c.Decode(token, q, now.Add(15*time.Minute-time.Nanosecond))
	if err != nil || !at.Equal(now) || id != "last" {
		t.Fatalf("resume %v %q %v", at, id, err)
	}
	for _, change := range []func(*PageQuery){
		func(p *PageQuery) { p.Project = "beta" },
		func(p *PageQuery) { p.Principal = "operator/alex" },
		func(p *PageQuery) { p.Path += "/records" },
		func(p *PageQuery) { p.FilterHash = "" },
		func(p *PageQuery) { p.Limit++ },
	} {
		other := q
		change(&other)
		if _, _, err := c.Decode(token, other, now); err == nil {
			t.Fatal("replayed across query")
		}
	}
	same, err := c.Encode(q, now, "last", now)
	if err != nil || same == token {
		t.Fatal("expected independently randomized cursors")
	}
	sealed, err := base64.RawURLEncoding.DecodeString(token)
	if err != nil {
		t.Fatal(err)
	}
	for _, i := range []int{0, len(sealed) / 2, len(sealed) - 1} {
		sealed[i] ^= 1
		tampered := base64.RawURLEncoding.EncodeToString(sealed)
		if _, _, err := c.Decode(tampered, q, now); err == nil {
			t.Fatal("modified nonce, ciphertext or tag accepted")
		}
		sealed[i] ^= 1
	}
	for _, bad := range []string{token + "A", strings.Repeat("a", 4097), "garbage", "", token[:8], token + "\\n", "e30.signature"} {
		if _, _, err := c.Decode(bad, q, now); err == nil {
			t.Fatal("invalid token accepted")
		}
	}
	if _, err := c.Encode(q, now, strings.Repeat("a", MaxCursorBytes), now); err == nil {
		t.Fatal("oversized cursor issued")
	}
	if _, _, err := c.Decode(token, q, now.Add(15*time.Minute)); err == nil {
		t.Fatal("expired cursor accepted")
	}
	restarted, err := NewCursors()
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := restarted.Decode(token, q, now); err == nil {
		t.Fatal("cursor survived a new key")
	}
}

func TestCredentialLimiterBoundsMemoryAndOpensNextWindow(t *testing.T) {
	now := time.Unix(1800, 0)
	l := NewCredentialLimiter(func() time.Time { return now })
	for i := 0; i < 5; i++ {
		if !l.Login.Allow("192.0.2.1:123") {
			t.Fatal("too few allowed attempts")
		}
	}
	if l.Login.Allow("[::ffff:192.0.2.1]:32") {
		t.Fatal("port or mapped-IP bypass")
	}
	for i := 1; i < 4096; i++ {
		if !l.Login.Allow(fmt.Sprintf("10.0.%d.%d:123", i/256, i%256)) {
			t.Fatal(i)
		}
	}
	if l.Login.Allow("203.0.113.12:12") {
		t.Fatal("source table exceeded cap")
	}
	now = now.Add(time.Minute)
	if !l.Login.Allow("203.0.113.12:12") {
		t.Fatal("next window stayed full")
	}
}

func TestCursorKeyUsageLimit(t *testing.T) {
	c, err := NewCursors()
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	q := PageQuery{Project: "alpha"}
	c.seals.Store(maxCursorSeals - 1)
	token, err := c.Encode(q, now, "last", now)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.Encode(q, now, "last", now); err == nil {
		t.Fatal("used exhausted AES-GCM key")
	}
	if _, id, err := c.Decode(token, q, now); err != nil || id != "last" {
		t.Fatalf("existing cursor near key limit: id=%q, err=%v", id, err)
	}
}
