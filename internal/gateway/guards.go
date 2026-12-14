// Package gateway provides transport-independent request guards.
package gateway

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/netip"
	"strings"
	"sync"
	"sync/atomic"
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
	SortKey   string    `json:"sort_key,omitempty"`
	ID        string    `json:"id"`
	Expires   time.Time `json:"expires"`
}

// NewGCMWithRandomNonce limits a key to 2^32 encryptions.
const maxCursorSeals = 1 << 32

type Cursors struct {
	aead  cipher.AEAD
	seals atomic.Uint64
}

func NewCursors() (*Cursors, error) {
	var key [32]byte
	if _, err := rand.Read(key[:]); err != nil {
		return nil, err
	}
	block, err := aes.NewCipher(key[:])
	if err != nil {
		return nil, err
	}
	aead, err := cipher.NewGCMWithRandomNonce(block)
	if err != nil {
		return nil, err
	}
	return &Cursors{aead: aead}, nil
}

func (c *Cursors) Encode(q PageQuery, at time.Time, id string, now time.Time) (string, error) {
	raw, err := json.Marshal(position{Query: q, CreatedAt: at.UTC(), ID: id, Expires: now.UTC().Add(15 * time.Minute)})
	if err != nil {
		return "", err
	}
	return c.seal(raw)
}

func (c *Cursors) seal(raw []byte) (string, error) {
	enc := base64.RawURLEncoding
	if enc.EncodedLen(len(raw)+c.aead.Overhead()) > MaxCursorBytes {
		return "", errors.New("page position exceeds cursor size")
	}
	for {
		n := c.seals.Load()
		if n >= maxCursorSeals {
			return "", errors.New("cursor encryption key exhausted")
		}
		if c.seals.CompareAndSwap(n, n+1) {
			break
		}
	}
	return enc.EncodeToString(c.aead.Seal(nil, nil, raw, nil)), nil
}

func (c *Cursors) Decode(token string, q PageQuery, now time.Time) (time.Time, string, error) {
	at, _, id, err := c.DecodePosition(token, q, now)
	return at, id, err
}

func (c *Cursors) EncodeKey(q PageQuery, sortKey, id string, now time.Time) (string, error) {
	raw, err := json.Marshal(position{Query: q, SortKey: sortKey, ID: id, Expires: now.UTC().Add(15 * time.Minute)})
	if err != nil {
		return "", err
	}
	return c.seal(raw)
}

func (c *Cursors) DecodePosition(token string, q PageQuery, now time.Time) (time.Time, string, string, error) {
	raw, err := c.open(token)
	if err != nil {
		return time.Time{}, "", "", err
	}
	invalid := errors.New("invalid cursor")
	var p position
	if json.Unmarshal(raw, &p) != nil || p.Query != q || !p.Expires.After(now) || (p.CreatedAt.IsZero() && p.SortKey == "") || p.ID == "" {
		return time.Time{}, "", "", invalid
	}
	return p.CreatedAt, p.SortKey, p.ID, nil
}

// CredentialLimiter maintains independent login and refresh budgets shared
// across transports. Each window bounds both attempts per peer and tracked peers.
type CredentialLimiter struct {
	Login   attemptBudget
	Factor  attemptBudget
	Refresh attemptBudget
}

type attemptBudget struct {
	now    func() time.Time
	mu     sync.Mutex
	window int64
	counts map[netip.Addr]uint8
}

func NewCredentialLimiter(now func() time.Time) *CredentialLimiter {
	return &CredentialLimiter{Login: attemptBudget{now: now}, Factor: attemptBudget{now: now}, Refresh: attemptBudget{now: now}}
}

func (l *attemptBudget) Allow(peer string) bool {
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

func (c *Cursors) open(token string) ([]byte, error) {
	if len(token) > MaxCursorBytes || strings.ContainsAny(token, "\r\n") {
		return nil, errors.New("invalid cursor")
	}
	sealed, err := base64.RawURLEncoding.Strict().DecodeString(token)
	if err != nil {
		return nil, err
	}
	if len(sealed) < c.aead.Overhead() {
		return nil, errors.New("invalid cursor")
	}
	return c.aead.Open(nil, nil, sealed, nil)
}
