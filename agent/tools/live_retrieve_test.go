package tools

import (
	"context"
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	"github.com/kstruzzieri/go-llm/agent"
	"github.com/kstruzzieri/go-llm/rag"
)

func TestLiveRetrieveStaticMetadataMirrorsRetrieve(t *testing.T) {
	lr := NewLiveRetrieve(nil)
	if !reflect.DeepEqual(lr.Spec(), Retrieve{}.Spec()) {
		t.Fatalf("Spec() = %+v, want %+v", lr.Spec(), Retrieve{}.Spec())
	}
	if !reflect.DeepEqual(lr.Effect(), Retrieve{}.Effect()) {
		t.Fatalf("Effect() = %+v, want %+v", lr.Effect(), Retrieve{}.Effect())
	}
	if got := lr.Origin(); got != (Retrieve{}).Origin() {
		t.Fatalf("Origin() = %s, want %s", got, Retrieve{}.Origin())
	}
	var tool agent.Tool = lr
	if _, planning := tool.(agent.PlanningTool); planning {
		t.Fatal("LiveRetrieve must not implement agent.PlanningTool")
	}
}

func TestLiveRetrieveNilAndFallbackObservations(t *testing.T) {
	assertFileToolHints := func(t *testing.T, content string) {
		t.Helper()
		for _, name := range []string{"read_file", "search", "glob", "list"} {
			if !strings.Contains(content, name) {
				t.Fatalf("content %q missing fallback tool %q", content, name)
			}
		}
	}

	t.Run("nil receiver", func(t *testing.T) {
		var lr *LiveRetrieve
		res, err := lr.Invoke(t.Context(), json.RawMessage(`{"query":"q"}`))
		if err != nil || res.IsError {
			t.Fatalf("Invoke = %+v, %v; want non-error observation", res, err)
		}
		if res.Content != liveRetrieveUnavailableMessage {
			t.Fatalf("content = %q, want %q", res.Content, liveRetrieveUnavailableMessage)
		}
		assertFileToolHints(t, res.Content)
	})

	t.Run("nil acquire callback", func(t *testing.T) {
		lr := NewLiveRetrieve(nil)
		res, err := lr.Invoke(t.Context(), json.RawMessage(`{"query":"q"}`))
		if err != nil || res.IsError {
			t.Fatalf("Invoke = %+v, %v; want non-error observation", res, err)
		}
		if res.Content != liveRetrieveUnavailableMessage {
			t.Fatalf("content = %q, want %q", res.Content, liveRetrieveUnavailableMessage)
		}
	})

	t.Run("warming releases callback if non-nil", func(t *testing.T) {
		var acquires, releases int
		lr := NewLiveRetrieve(func(context.Context) (*Retrieve, func(), bool) {
			acquires++
			return nil, func() { releases++ }, true
		})
		res, err := lr.Invoke(t.Context(), json.RawMessage(`{"query":"q"}`))
		if err != nil || res.IsError {
			t.Fatalf("Invoke = %+v, %v; want non-error warming observation", res, err)
		}
		if res.Content != liveRetrieveWarmingMessage || !strings.Contains(res.Content, "warming") {
			t.Fatalf("content = %q, want warming message", res.Content)
		}
		assertFileToolHints(t, res.Content)
		if acquires != 1 || releases != 1 {
			t.Fatalf("acquires=%d releases=%d, want 1/1", acquires, releases)
		}
	})

	t.Run("unavailable releases callback if non-nil", func(t *testing.T) {
		var acquires, releases int
		lr := NewLiveRetrieve(func(context.Context) (*Retrieve, func(), bool) {
			acquires++
			return nil, func() { releases++ }, false
		})
		res, err := lr.Invoke(t.Context(), json.RawMessage(`{"query":"q"}`))
		if err != nil || res.IsError {
			t.Fatalf("Invoke = %+v, %v; want non-error unavailable observation", res, err)
		}
		if res.Content != liveRetrieveUnavailableMessage || !strings.Contains(res.Content, "unavailable") {
			t.Fatalf("content = %q, want unavailable message", res.Content)
		}
		assertFileToolHints(t, res.Content)
		if acquires != 1 || releases != 1 {
			t.Fatalf("acquires=%d releases=%d, want 1/1", acquires, releases)
		}
	})
}

func TestLiveRetrieveDelegatesAndDefersRelease(t *testing.T) {
	fr := fakeRetriever{results: []rag.SearchResult{
		{Chunk: rag.Chunk{StableKey: "k1", Source: "a.go", StartLine: 1, EndLine: 5, Content: "hello"}, Score: 0.9},
	}}
	inner := &Retrieve{R: fr, K: 4, MaxTokens: 1000}

	var acquires, releases int
	lr := NewLiveRetrieve(func(context.Context) (*Retrieve, func(), bool) {
		acquires++
		return inner, func() { releases++ }, false
	})

	want, err := inner.Invoke(t.Context(), json.RawMessage(`{"query":"hello"}`))
	if err != nil {
		t.Fatalf("inner.Invoke: %v", err)
	}
	got, err := lr.Invoke(t.Context(), json.RawMessage(`{"query":"hello"}`))
	if err != nil {
		t.Fatalf("lr.Invoke: %v", err)
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("lr.Invoke = %+v, want %+v", got, want)
	}
	if acquires != 1 || releases != 1 {
		t.Fatalf("acquires=%d releases=%d, want 1/1", acquires, releases)
	}

	// Delegate error propagation (progressive without progressiveRetriever) also runs release.
	bad := &Retrieve{R: fr, Progressive: true}
	var errReleases int
	lrErr := NewLiveRetrieve(func(context.Context) (*Retrieve, func(), bool) {
		return bad, func() { errReleases++ }, false
	})
	if _, err := lrErr.Invoke(t.Context(), json.RawMessage(`{"query":"hello"}`)); err == nil {
		t.Fatal("expected misconfigured progressive delegate error")
	}
	if errReleases != 1 {
		t.Fatalf("errReleases = %d, want 1", errReleases)
	}
}
