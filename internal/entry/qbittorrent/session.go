package qbittorrent

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"sync"
	"time"
)

const (
	defaultSessionTTL  = 24 * time.Hour
	defaultMaxSessions = 1024
	sessionTokenBytes  = 32
)

type sessionStore struct {
	mu         sync.Mutex
	ttl        time.Duration
	maxEntries int
	clock      func() time.Time
	entries    map[[32]byte]time.Time
}

func newSessionStore(ttl time.Duration, maxEntries int, clock func() time.Time) *sessionStore {
	if ttl <= 0 {
		ttl = defaultSessionTTL
	}
	if maxEntries <= 0 {
		maxEntries = defaultMaxSessions
	}
	if clock == nil {
		clock = time.Now
	}
	return &sessionStore{ttl: ttl, maxEntries: maxEntries, clock: clock, entries: make(map[[32]byte]time.Time)}
}

func (s *sessionStore) Issue() (string, error) {
	var raw [sessionTokenBytes]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", err
	}
	sid := hex.EncodeToString(raw[:])
	key := sha256.Sum256([]byte(sid))

	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.clock()
	if len(s.entries) >= s.maxEntries {
		s.evictLocked(now)
	}
	s.entries[key] = now.Add(s.ttl)
	return sid, nil
}

func (s *sessionStore) Validate(sid string) bool {
	if sid == "" {
		return false
	}
	key := sha256.Sum256([]byte(sid))
	s.mu.Lock()
	defer s.mu.Unlock()
	if exp, ok := s.entries[key]; ok {
		now := s.clock()
		if now.Before(exp) {
			s.entries[key] = now.Add(s.ttl)
			return true
		}
		delete(s.entries, key)
	}
	return false
}

func (s *sessionStore) Delete(sid string) {
	if sid == "" {
		return
	}
	s.mu.Lock()
	delete(s.entries, sha256.Sum256([]byte(sid)))
	s.mu.Unlock()
}

func (s *sessionStore) ClearAll() {
	s.mu.Lock()
	clear(s.entries)
	s.mu.Unlock()
}

func (s *sessionStore) evictLocked(now time.Time) {
	var oldestKey [32]byte
	var oldestExp time.Time
	for k, exp := range s.entries {
		if !now.Before(exp) {
			delete(s.entries, k)
			continue
		}
		if oldestExp.IsZero() || exp.Before(oldestExp) {
			oldestKey, oldestExp = k, exp
		}
	}
	if len(s.entries) >= s.maxEntries && !oldestExp.IsZero() {
		delete(s.entries, oldestKey)
	}
}
