package provider

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
)

func TestOpenAICompatSlotSource_ProbeGateSuppressesWithoutCachingFailSafe(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"total_slots":4}`))
	}))
	defer srv.Close()

	var allow atomic.Bool
	var released atomic.Int32
	ss := NewOpenAICompatSlotSource(
		map[string]SlotBackend{"local": {BaseURL: srv.URL}},
		WithSlotProbeGate(func(_ context.Context, _ ModelKey) (func(), bool) {
			if !allow.Load() {
				return nil, false
			}
			return func() { released.Add(1) }, true
		}),
	)
	// Synchronous launcher for deterministic test execution.
	ss.launch = func(fn func()) { fn() }
	defer func() { _ = ss.Close() }()

	key := ModelKey{Provider: "local", Model: "embed-model"}

	// First RecordUse is suppressed by probeGate: zero HTTP hits, no fail-safe cached.
	ss.RecordUse(key)
	if hits.Load() != 0 {
		t.Fatalf("suppressed probe sent %d HTTP requests, want 0", hits.Load())
	}
	if capN, ok := ss.Capacity(key); !ok || capN != 1 {
		t.Fatalf("Capacity before probe = (%d, %v), want (1, true)", capN, ok)
	}

	// Once gate admits probes, the next RecordUse probes cleanly and caches capacity=4.
	allow.Store(true)
	ss.RecordUse(key)
	if hits.Load() != 1 {
		t.Fatalf("admitted probe sent %d HTTP requests, want 1", hits.Load())
	}
	if released.Load() != 1 {
		t.Fatalf("probe gate release called %d times, want 1", released.Load())
	}
	if capN, ok := ss.Capacity(key); !ok || capN != 4 {
		t.Fatalf("Capacity after admitted probe = (%d, %v), want (4, true)", capN, ok)
	}
}
