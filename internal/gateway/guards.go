// Package gateway provides transport-independent request guards.
package gateway

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/netip"
	"strings"
	"sync"
	"time"
)

const HandlerTimeout = 30 * time.Second
const MaxCursorBytes = 4096

type PageQuery struct {
	Project    string `json:"project"`
	Principal  string `json:"principal"`
	Path       string `json:"path"`
	FilterHash string `json:"filter_hash"`
	Limit      int    `json:"limit"`
}

type position struct {
	Query     PageQuery `json:"query"`
	CreatedAt time.Time `json:"created_at"`
	ID        string    `json:"id"`
	Expires   time.Time `json:"expires"`
}

type Cursors struct{ key [32]byte }

func NewCursors() (*Cursors, error) {
	c := new(Cursors)
	_, err := rand.Read(c.key[:])
	return c, err
}

func (c *Cursors) signature(raw []byte) []byte {
	mac := hmac.New(sha256.New, c.key[:])
	mac.Write(raw)
	return mac.Sum(nil)
}

func (c *Cursors) Encode(q PageQuery, at time.Time, id string, now time.Time) (string, error) {
	raw, err := json.Marshal(position{Query: q, CreatedAt: at.UTC(), ID: id, Expires: now.UTC().Add(15 * time.Minute)})
	if err != nil {
		return "", err
	}
	enc := base64.RawURLEncoding
	token := enc.EncodeToString(raw) + "." + enc.EncodeToString(c.signature(raw))
	if len(token) > MaxCursorBytes {
		return "", errors.New("page position exceeds cursor size")
	}
	return token, nil
}

func (c *Cursors) Decode(token string, q PageQuery, now time.Time) (time.Time, string, error) {
	invalid := errors.New("invalid cursor")
	if len(token) > MaxCursorBytes || strings.ContainsAny(token, "\r\n") {
		return time.Time{}, "", invalid
	}
	payload, signature, ok := strings.Cut(token, ".")
	if !ok {
		return time.Time{}, "", invalid
	}
	enc := base64.RawURLEncoding.Strict()
	raw, err := enc.DecodeString(payload)
	if err != nil {
		return time.Time{}, "", invalid
	}
	sig, err := enc.DecodeString(signature)
	if err != nil || !hmac.Equal(sig, c.signature(raw)) {
		return time.Time{}, "", invalid
	}
	var p position
	if json.Unmarshal(raw, &p) != nil || p.Query != q || !p.Expires.After(now) || p.CreatedAt.IsZero() || p.ID == "" {
		return time.Time{}, "", invalid
	}
	return p.CreatedAt, p.ID, nil
}

// LoginLimiter uses a shared fixed minute window. At capacity it rejects
// unknown sources until the next window, preserving existing attempt counts.
type LoginLimiter struct {
	now    func() time.Time
	mu     sync.Mutex
	window int64
	counts map[netip.Addr]uint8
}

func NewLoginLimiter(now func() time.Time) *LoginLimiter {
	return &LoginLimiter{now: now}
}

func (l *LoginLimiter) Allow(peer string) bool {
	address, err := netip.ParseAddrPort(peer)
	if err != nil {
		return false
	}
	ip := address.Addr().Unmap().WithZone("")
	l.mu.Lock()
	defer l.mu.Unlock()
	now := l.now
	if now == nil {
		now = time.Now
	}
	minute := now().Unix() / 60
	if l.counts == nil || l.window != minute {
		l.counts = make(map[netip.Addr]uint8)
		l.window = minute
	}
	count, known := l.counts[ip]
	if count >= 5 || (!known && len(l.counts) >= 4096) {
		return false
	}
	l.counts[ip] = count + 1
	return true
}

// Authorization accepts one credential in the indicated authorization scheme.
func Authorization(values []string, scheme string) (string, bool) {
	if len(values) != 1 {
		return "", false
	}
	actual, token, found := strings.Cut(values[0], " ")
	if !found || !strings.EqualFold(scheme, actual) || token == "" || strings.ContainsAny(token, " \t,\r\n") {
		return "", false
	}
	return token, true
}
