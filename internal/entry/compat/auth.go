package compat

import (
	"crypto/subtle"
	"net"
	"net/netip"
	"strings"
	"sync"
	"time"

	"github.com/wentf9/kakera/core/domain/secret"
)

const (
	DefaultMaxAuthFailures = 5
	DefaultAuthBanDuration = 5 * time.Minute
	DefaultMaxBanEntries   = 4096
)

// Credentials holds compat-layer auth settings with optional fallback to server.rpc_secret.
type Credentials struct {
	Username       string
	Password       secret.Box
	FallbackSecret secret.Box
}

func (c Credentials) effectiveSecret() secret.Box {
	if c.Password.IsValid() {
		return c.Password
	}
	return c.FallbackSecret
}

func (c Credentials) AuthRequired() bool { return c.effectiveSecret().IsValid() }

func (c Credentials) Verify(user, pass string) bool {
	expected := c.effectiveSecret()
	if !expected.IsValid() {
		return true
	}
	// Evaluate both comparisons before combining to avoid short-circuit timing leaks.
	userMatch := c.Username != "" && subtle.ConstantTimeCompare([]byte(c.Username), []byte(user)) == 1
	passMatch := expected.EqualString(pass)
	return userMatch && passMatch
}

func (c Credentials) Equal(other Credentials) bool {
	return c.Username == other.Username &&
		secretBoxesEqual(c.Password, other.Password) &&
		secretBoxesEqual(c.FallbackSecret, other.FallbackSecret)
}

func secretBoxesEqual(a, b secret.Box) bool { return (!a.IsValid() && !b.IsValid()) || a.Equal(b) }

type ipBanEntry struct {
	failures    int
	bannedUntil time.Time
	lastSeen    time.Time
}

func (e ipBanEntry) isBanned(now time.Time) bool {
	return !e.bannedUntil.IsZero() && now.Before(e.bannedUntil)
}

func (e ipBanEntry) isExpired(now time.Time, dur time.Duration) bool {
	if !e.bannedUntil.IsZero() {
		return !now.Before(e.bannedUntil)
	}
	return now.Sub(e.lastSeen) >= dur
}

//kakera:opaque
//kakera:failclosed
type IPBanTracker struct {
	mu          sync.Mutex
	valid       bool
	maxFailures int
	banDuration time.Duration
	maxEntries  int
	clock       func() time.Time
	entries     map[string]ipBanEntry
}

func NewIPBanTracker(maxFailures int, banDuration time.Duration, maxEntries int, clock func() time.Time) *IPBanTracker {
	if maxFailures <= 0 {
		maxFailures = DefaultMaxAuthFailures
	}
	if banDuration <= 0 {
		banDuration = DefaultAuthBanDuration
	}
	if maxEntries <= 0 {
		maxEntries = DefaultMaxBanEntries
	}
	if clock == nil {
		clock = time.Now
	}
	return &IPBanTracker{
		valid: true, maxFailures: maxFailures, banDuration: banDuration,
		maxEntries: maxEntries, clock: clock, entries: make(map[string]ipBanEntry),
	}
}

func (t *IPBanTracker) IsValid() bool { return t != nil && t.valid }

func (t *IPBanTracker) IsBanned(ip string) bool {
	if !t.IsValid() {
		return true
	}
	if ip == "" {
		return false
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if e, ok := t.entries[ip]; ok {
		now := t.clock()
		if e.isBanned(now) {
			return true
		}
		if e.isExpired(now, t.banDuration) {
			delete(t.entries, ip)
		}
	}
	return false
}

func (t *IPBanTracker) RecordFailure(ip string) bool {
	if !t.IsValid() {
		return true
	}
	if ip == "" {
		return false
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	now := t.clock()
	e, exists := t.entries[ip]
	switch {
	case exists && e.isBanned(now):
		e.lastSeen = now
		t.entries[ip] = e
		return true
	case exists && e.isExpired(now, t.banDuration):
		e = ipBanEntry{}
	case !exists && len(t.entries) >= t.maxEntries:
		t.evictForInsertLocked(now)
	}
	e.failures++
	e.lastSeen = now
	banned := e.failures >= t.maxFailures
	if banned {
		e.bannedUntil = now.Add(t.banDuration)
	}
	t.entries[ip] = e
	return banned
}

func (t *IPBanTracker) RecordSuccess(ip string) {
	if !t.IsValid() || ip == "" {
		return
	}
	t.mu.Lock()
	delete(t.entries, ip)
	t.mu.Unlock()
}

func (t *IPBanTracker) Clear() {
	if !t.IsValid() {
		return
	}
	t.mu.Lock()
	clear(t.entries)
	t.mu.Unlock()
}

func (t *IPBanTracker) evictForInsertLocked(now time.Time) {
	// Sweep expired entries and track the oldest non-banned victim in one pass so IP-flooding cannot evict active bans.
	var victimIP string
	var victimTime time.Time
	victimBanned := true
	for ip, e := range t.entries {
		if e.isExpired(now, t.banDuration) {
			delete(t.entries, ip)
			continue
		}
		isBanned := e.isBanned(now)
		if victimIP == "" || (victimBanned && !isBanned) || (victimBanned == isBanned && e.lastSeen.Before(victimTime)) {
			victimIP, victimTime, victimBanned = ip, e.lastSeen, isBanned
		}
	}
	if len(t.entries) >= t.maxEntries && victimIP != "" {
		delete(t.entries, victimIP)
	}
}

func ClientIP(remoteAddr string) string {
	host := strings.TrimSpace(remoteAddr)
	if parsed, _, err := net.SplitHostPort(host); err == nil {
		host = parsed
	}
	if addr, err := netip.ParseAddr(host); err == nil {
		return addr.WithZone("").Unmap().String()
	}
	return host
}
