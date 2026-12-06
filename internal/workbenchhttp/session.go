// Package workbenchhttp implements the loopback HTTP host, capability-link
// session store, strict HTTP boundary middleware, and embedded zero-build
// static frontend for Golem Workbench (ADR-0001, ADR-0002).
package workbenchhttp

import (
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"sync"
	"time"
)

const (
	// LaunchSecretTTL is how long a minted #k= launch secret remains redeemable.
	LaunchSecretTTL = 2 * time.Minute
	// SessionInactivityTTL is the sliding request-inactivity expiry for active
	// browser session tokens.
	SessionInactivityTTL = 12 * time.Hour
	// MaxSessions caps the number of concurrently active session tokens per
	// server instance.
	MaxSessions = 8

	secretByteLen = 32
)

// Sentinel errors returned by SessionStore.Redeem.
var (
	// ErrInvalidLaunchSecret reports an empty, unknown, expired, or already-used
	// launch secret.
	ErrInvalidLaunchSecret = errors.New("workbenchhttp: invalid or expired launch secret")
	// ErrSessionLimit reports that MaxSessions active tokens are already held
	// after pruning inactivity-expired entries.
	ErrSessionLimit = errors.New("workbenchhttp: active session limit reached")
)

// Check both clocks: system sleep can pause monotonic time and a wall-clock
// correction can move wall time backwards. Neither should extend a TTL.
type sessionTime struct {
	wall time.Time
	mono time.Duration
}

func (now sessionTime) expired(since sessionTime, ttl time.Duration) bool {
	return now.wall.Sub(since.wall) >= ttl || now.mono-since.mono >= ttl
}

type sessionEntry struct {
	token    string
	lastSeen sessionTime
}

// SessionStore manages one outstanding single-use launch secret and up to
// MaxSessions active in-memory session tokens bound to a single Workbench
// server instance. All methods are safe for concurrent use.
type SessionStore struct {
	mu         sync.Mutex
	now        func() sessionTime
	randReader io.Reader
	pending    string
	mintedAt   sessionTime
	sessions   []sessionEntry
}

// NewSessionStore constructs a SessionStore using now (defaulting to time.Now)
// and randReader (defaulting to crypto/rand.Reader).
func NewSessionStore(now func() time.Time, randReader io.Reader) *SessionStore {
	if now == nil {
		now = time.Now
	}
	if randReader == nil {
		randReader = rand.Reader
	}
	start := now()
	return &SessionStore{
		now: func() sessionTime {
			t := now()
			return sessionTime{wall: t.Round(0), mono: t.Sub(start)}
		},
		randReader: randReader,
	}
}

func (s *SessionStore) randomToken() (string, error) {
	var buf [secretByteLen]byte
	if _, err := io.ReadFull(s.randReader, buf[:]); err != nil {
		return "", fmt.Errorf("workbenchhttp: read entropy: %w", err)
	}
	return base64.RawURLEncoding.EncodeToString(buf[:]), nil
}

// MintLaunchSecret generates a fresh 256-bit raw base64url launch secret valid
// for LaunchSecretTTL, replacing any prior unredeemed secret.
func (s *SessionStore) MintLaunchSecret() (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	secret, err := s.randomToken()
	if err != nil {
		return "", err
	}
	s.pending = secret
	s.mintedAt = s.now()
	return secret, nil
}

// Redeem atomically validates secret against the current unredeemed launch
// secret, checks session capacity after pruning inactivity-expired tokens,
// consumes the secret, and inserts a new 256-bit session token.
// A wrong guess or a full session table never consumes a valid pending secret.
func (s *SessionStore) Redeem(secret string) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	now := s.now()
	if s.pending == "" || now.expired(s.mintedAt, LaunchSecretTTL) {
		s.pending = ""
		s.mintedAt = sessionTime{}
		return "", ErrInvalidLaunchSecret
	}
	if secret == "" || subtle.ConstantTimeCompare([]byte(secret), []byte(s.pending)) != 1 {
		return "", ErrInvalidLaunchSecret
	}

	s.pruneLocked(now)
	if len(s.sessions) >= MaxSessions {
		return "", ErrSessionLimit
	}

	token, err := s.randomToken()
	if err != nil {
		return "", err
	}
	s.pending = ""
	s.mintedAt = sessionTime{}
	s.sessions = append(s.sessions, sessionEntry{token: token, lastSeen: now})
	return token, nil
}

// Validate reports whether token matches an active, non-expired session token
// and updates its last-seen timestamp on match.
func (s *SessionStore) Validate(token string) bool {
	if token == "" {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	now := s.now()
	s.pruneLocked(now)

	matched := -1
	for i := range s.sessions {
		if subtle.ConstantTimeCompare([]byte(s.sessions[i].token), []byte(token)) == 1 {
			matched = i
		}
	}
	if matched < 0 {
		return false
	}
	s.sessions[matched].lastSeen = now
	return true
}

// RevokeAll clears every active session token and any unredeemed launch secret.
func (s *SessionStore) RevokeAll() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.pending = ""
	s.mintedAt = sessionTime{}
	s.sessions = nil
}

func (s *SessionStore) pruneLocked(now sessionTime) {
	kept := s.sessions[:0]
	for _, entry := range s.sessions {
		if !now.expired(entry.lastSeen, SessionInactivityTTL) {
			kept = append(kept, entry)
		}
	}
	// Clear trailing references so old tokens are eligible for GC.
	for i := len(kept); i < len(s.sessions); i++ {
		s.sessions[i] = sessionEntry{}
	}
	s.sessions = kept
}
