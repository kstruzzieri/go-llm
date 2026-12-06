package workbenchhttp

import (
	"bytes"
	"encoding/base64"
	"errors"
	"io"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type fakeClock struct {
	mu  sync.Mutex
	now time.Time
}

func newFakeClock() *fakeClock {
	return &fakeClock{now: time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC)}
}

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *fakeClock) Advance(d time.Duration) {
	c.mu.Lock()
	c.now = c.now.Add(d)
	c.mu.Unlock()
}

type failingReader struct{ err error }

func (f failingReader) Read([]byte) (int, error) { return 0, f.err }

func TestSessionStoreMintRedeemAndSingleUse(t *testing.T) {
	clk := newFakeClock()
	s := NewSessionStore(clk.Now, nil)

	secret, err := s.MintLaunchSecret()
	if err != nil {
		t.Fatalf("MintLaunchSecret: %v", err)
	}
	raw, err := base64.RawURLEncoding.DecodeString(secret)
	if err != nil || len(raw) != 32 {
		t.Fatalf("launch secret decoded len=%d err=%v, want 32 raw base64url bytes", len(raw), err)
	}

	tok, err := s.Redeem(secret)
	if err != nil {
		t.Fatalf("Redeem valid secret: %v", err)
	}
	if tok == "" || tok == secret {
		t.Fatalf("unexpected session token %q", tok)
	}
	if !s.Validate(tok) {
		t.Fatal("Validate(redeemed token) = false, want true")
	}

	// Single-use: second redemption of the same secret must fail.
	if tok2, err := s.Redeem(secret); !errors.Is(err, ErrInvalidLaunchSecret) || tok2 != "" {
		t.Fatalf("second Redeem = (%q, %v), want (\"\", ErrInvalidLaunchSecret)", tok2, err)
	}
}

func TestSessionStoreConcurrentRedemptionSingleWinner(t *testing.T) {
	clk := newFakeClock()
	s := NewSessionStore(clk.Now, nil)
	secret, err := s.MintLaunchSecret()
	if err != nil {
		t.Fatal(err)
	}

	const contenders = 16
	start := make(chan struct{})
	var winners atomic.Int32
	var tokens sync.Map
	var wg sync.WaitGroup
	for i := range contenders {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			<-start
			tok, rerr := s.Redeem(secret)
			if rerr == nil {
				winners.Add(1)
				tokens.Store(id, tok)
			} else if !errors.Is(rerr, ErrInvalidLaunchSecret) {
				t.Errorf("contender %d unexpected err: %v", id, rerr)
			}
		}(i)
	}
	close(start)
	wg.Wait()

	if got := winners.Load(); got != 1 {
		t.Fatalf("concurrent redemption winners = %d, want 1", got)
	}
	tokens.Range(func(_, v any) bool {
		if !s.Validate(v.(string)) {
			t.Fatal("winner token failed Validate")
		}
		return true
	})
}

func TestSessionStoreWrongGuessPreservesValidSecret(t *testing.T) {
	clk := newFakeClock()
	s := NewSessionStore(clk.Now, nil)
	secret, err := s.MintLaunchSecret()
	if err != nil {
		t.Fatal(err)
	}

	for _, bad := range []string{"", "wrong-secret", secret[:len(secret)-1] + "X"} {
		if bad == secret {
			bad = secret[:len(secret)-1] + "Y"
		}
		if tok, err := s.Redeem(bad); !errors.Is(err, ErrInvalidLaunchSecret) || tok != "" {
			t.Fatalf("Redeem(%q) = (%q, %v), want ErrInvalidLaunchSecret", bad, tok, err)
		}
	}

	tok, err := s.Redeem(secret)
	if err != nil || !s.Validate(tok) {
		t.Fatalf("valid secret did not survive wrong guesses: tok=%q err=%v", tok, err)
	}
}

func TestSessionStoreLaunchSecretExpiryAtBoundary(t *testing.T) {
	clk := newFakeClock()
	s := NewSessionStore(clk.Now, nil)

	// Just before 2 min: succeeds.
	sec1, err := s.MintLaunchSecret()
	if err != nil {
		t.Fatal(err)
	}
	clk.Advance(LaunchSecretTTL - time.Nanosecond)
	if _, err := s.Redeem(sec1); err != nil {
		t.Fatalf("Redeem at TTL-1ns failed: %v", err)
	}

	// Exact boundary (2 min): expired.
	sec2, err := s.MintLaunchSecret()
	if err != nil {
		t.Fatal(err)
	}
	clk.Advance(LaunchSecretTTL)
	if _, err := s.Redeem(sec2); !errors.Is(err, ErrInvalidLaunchSecret) {
		t.Fatalf("Redeem at exact TTL = %v, want ErrInvalidLaunchSecret", err)
	}
}

func TestSessionStoreExpiryAcrossClockChanges(t *testing.T) {
	// A time.Now value carries a monotonic reading. Check the production clock
	// splits it correctly before varying the readings independently below.
	instant := time.Now()
	store := NewSessionStore(func() time.Time { return instant }, nil)
	instant = instant.Add(time.Second)
	start := store.now()
	if start.wall != instant.Round(0) || start.mono != time.Second {
		t.Fatal("expected a wall-only timestamp and one second of monotonic elapsed time")
	}
	for _, tc := range []struct {
		name                     string
		launchWall, launchMono   time.Duration
		sessionWall, sessionMono time.Duration
	}{
		{"sleep", LaunchSecretTTL, time.Second, SessionInactivityTTL, time.Minute},
		{"wall clock rollback", -time.Minute, LaunchSecretTTL, -time.Hour, SessionInactivityTTL},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := NewSessionStore(nil, nil)
			now := start
			store.now = func() sessionTime { return now }

			link, err := store.MintLaunchSecret()
			if err != nil {
				t.Fatal(err)
			}
			token, err := store.Redeem(link)
			if err != nil {
				t.Fatal(err)
			}
			pending, err := store.MintLaunchSecret()
			if err != nil {
				t.Fatal(err)
			}
			now = sessionTime{wall: start.wall.Add(tc.launchWall), mono: start.mono + tc.launchMono}
			if _, err := store.Redeem(pending); !errors.Is(err, ErrInvalidLaunchSecret) {
				t.Errorf("Redeem after clock change: got %v, want ErrInvalidLaunchSecret", err)
			}
			now = sessionTime{wall: start.wall.Add(tc.sessionWall), mono: start.mono + tc.sessionMono}
			if store.Validate(token) {
				t.Error("inactive session still valid after clock change")
			}
		})
	}
}

func TestSessionStoreRotationInvalidatesPriorSecret(t *testing.T) {
	clk := newFakeClock()
	s := NewSessionStore(clk.Now, nil)

	sec1, err := s.MintLaunchSecret()
	if err != nil {
		t.Fatal(err)
	}
	sec2, err := s.MintLaunchSecret()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Redeem(sec1); !errors.Is(err, ErrInvalidLaunchSecret) {
		t.Fatalf("rotated-out secret redeemed: err=%v", err)
	}
	tok, err := s.Redeem(sec2)
	if err != nil || !s.Validate(tok) {
		t.Fatalf("new secret failed: tok=%q err=%v", tok, err)
	}
}

func TestSessionStoreCapAndInactivityExpiry(t *testing.T) {
	clk := newFakeClock()
	s := NewSessionStore(clk.Now, nil)

	tokens := make([]string, 0, MaxSessions)
	for i := range MaxSessions {
		sec, err := s.MintLaunchSecret()
		if err != nil {
			t.Fatal(err)
		}
		tok, err := s.Redeem(sec)
		if err != nil {
			t.Fatalf("session %d: %v", i, err)
		}
		tokens = append(tokens, tok)
	}

	// 9th session hits cap WITHOUT consuming the pending secret.
	sec9, err := s.MintLaunchSecret()
	if err != nil {
		t.Fatal(err)
	}
	if tok, err := s.Redeem(sec9); !errors.Is(err, ErrSessionLimit) || tok != "" {
		t.Fatalf("9th Redeem = (%q, %v), want ErrSessionLimit", tok, err)
	}

	// Refresh sessions 1..7 at 11h so only session 0 expires at 12h.
	clk.Advance(11 * time.Hour)
	for i := 1; i < len(tokens); i++ {
		if !s.Validate(tokens[i]) {
			t.Fatalf("token[%d] unexpectedly invalid at 11h", i)
		}
	}
	// Advance 1h more: token[0] is at exact 12h inactivity boundary -> expired.
	clk.Advance(time.Hour)
	if s.Validate(tokens[0]) {
		t.Fatal("token[0] still valid at exact 12h inactivity boundary")
	}
	for i := 1; i < len(tokens); i++ {
		if !s.Validate(tokens[i]) {
			t.Fatalf("refreshed token[%d] expired early", i)
		}
	}

	// Fresh launch secret now succeeds because token[0] was pruned.
	sec10, err := s.MintLaunchSecret()
	if err != nil {
		t.Fatal(err)
	}
	tok10, err := s.Redeem(sec10)
	if err != nil || !s.Validate(tok10) {
		t.Fatalf("Redeem after inactivity eviction failed: tok=%q err=%v", tok10, err)
	}
}

func TestSessionStoreCapPreservesSecretOnLimit(t *testing.T) {
	clk := newFakeClock()
	s := NewSessionStore(clk.Now, nil)
	for range MaxSessions {
		sec, _ := s.MintLaunchSecret()
		if _, err := s.Redeem(sec); err != nil {
			t.Fatal(err)
		}
		clk.Advance(time.Second)
	}
	secPending, err := s.MintLaunchSecret()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Redeem(secPending); !errors.Is(err, ErrSessionLimit) {
		t.Fatalf("expected ErrSessionLimit, got %v", err)
	}
	// Because the secret is still unconsumed, another attempt while full still
	// reports ErrSessionLimit rather than ErrInvalidLaunchSecret.
	if _, err := s.Redeem(secPending); !errors.Is(err, ErrSessionLimit) {
		t.Fatalf("second attempt while full = %v, want ErrSessionLimit (secret must not be consumed on 503)", err)
	}
}

func TestSessionStoreRevokeAllAndCrossInstanceIsolation(t *testing.T) {
	clk := newFakeClock()
	s1 := NewSessionStore(clk.Now, nil)
	s2 := NewSessionStore(clk.Now, nil)

	sec1, _ := s1.MintLaunchSecret()
	tok1, err := s1.Redeem(sec1)
	if err != nil {
		t.Fatal(err)
	}
	if s2.Validate(tok1) {
		t.Fatal("cross-instance token validated on s2")
	}
	if s1.Validate("") {
		t.Fatal("empty token validated")
	}

	pending, _ := s1.MintLaunchSecret()
	s1.RevokeAll()
	if s1.Validate(tok1) {
		t.Fatal("token remained valid after RevokeAll")
	}
	if _, err := s1.Redeem(pending); !errors.Is(err, ErrInvalidLaunchSecret) {
		t.Fatalf("pending secret survived RevokeAll: %v", err)
	}
}

func TestSessionStoreEntropyFailure(t *testing.T) {
	clk := newFakeClock()
	boom := errors.New("entropy exhausted")
	s := NewSessionStore(clk.Now, failingReader{err: boom})
	if sec, err := s.MintLaunchSecret(); err == nil || sec != "" {
		t.Fatalf("MintLaunchSecret with failing entropy = (%q, %v), want error", sec, err)
	}

	// Succeed on Mint (32 bytes), fail on Redeem (short reader).
	short := bytes.NewReader(make([]byte, 32))
	s2 := NewSessionStore(clk.Now, short)
	sec, err := s2.MintLaunchSecret()
	if err != nil {
		t.Fatalf("MintLaunchSecret with 32 bytes: %v", err)
	}
	if tok, err := s2.Redeem(sec); !errors.Is(err, io.EOF) || tok != "" {
		t.Fatalf("Redeem with exhausted entropy = (%q, %v), want io.EOF", tok, err)
	}
}
