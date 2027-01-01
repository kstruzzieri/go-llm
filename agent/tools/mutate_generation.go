package tools

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"

	"github.com/kstruzzieri/go-llm/agent"
	"github.com/kstruzzieri/go-llm/agent/internal/plancleanup"
)

// errWorkspaceChangedSinceApproval is the retryable fail-closed launch error
// returned when the session's WorkspaceGeneration advanced between execution
// planning and launch (ADR 0006 §1b).
var errWorkspaceChangedSinceApproval = errors.New("workspace changed since approval; retry")

// WorkspaceGeneration is an in-memory, concurrency-safe monotonic counter
// tracking Golem's journaled workspace writes within one session (ADR 0006 §1b).
// It never decrements or repeats a value.
//
// Every method is safe on a nil receiver: a nil WorkspaceGeneration disables
// generation tracking (writes advance nothing and launches skip the freshness
// check), preserving legacy behavior for hosts without reusable approvals.
type WorkspaceGeneration struct {
	val atomic.Uint64

	mu        sync.Mutex
	onAdvance func(uint64)

	callsMu  sync.Mutex
	callGens map[string]uint64
}

// NewWorkspaceGeneration returns a fresh monotonic WorkspaceGeneration counter.
func NewWorkspaceGeneration() *WorkspaceGeneration {
	return &WorkspaceGeneration{}
}

// Current returns the current workspace mutation generation, or 0 on a nil
// receiver. Lock-free and safe to call under any other lock.
func (g *WorkspaceGeneration) Current() uint64 {
	if g == nil {
		return 0
	}
	return g.val.Load()
}

// Advance monotonically increments the generation and returns the new value,
// invoking any registered SetOnAdvance callback outside all internal locks.
// On a nil receiver it is a no-op returning 0.
func (g *WorkspaceGeneration) Advance() uint64 {
	if g == nil {
		return 0
	}
	next := g.val.Add(1)
	g.mu.Lock()
	fn := g.onAdvance
	g.mu.Unlock()
	if fn != nil {
		fn(next)
	}
	return next
}

// SetOnAdvance registers an optional callback invoked outside all internal
// locks whenever Advance increments the generation. Safe on a nil receiver.
func (g *WorkspaceGeneration) SetOnAdvance(fn func(uint64)) {
	if g == nil {
		return
	}
	g.mu.Lock()
	g.onAdvance = fn
	g.mu.Unlock()
}

// recordCall records the generation observed during Plan for ctx's dispatch
// call scope and registers cleanup when dispatch ends.
func (g *WorkspaceGeneration) recordCall(ctx context.Context, gen uint64) {
	if g == nil {
		return
	}
	scope := agent.ToolCallScope(ctx)
	if scope == "" {
		return
	}
	g.callsMu.Lock()
	if g.callGens == nil {
		g.callGens = make(map[string]uint64)
	}
	g.callGens[scope] = gen
	g.callsMu.Unlock()
	plancleanup.Register(ctx, func() {
		g.callsMu.Lock()
		delete(g.callGens, scope)
		g.callsMu.Unlock()
	})
}

// CallGeneration returns the generation recorded by Plan for ctx's active
// dispatch call scope, if any. Safe on a nil receiver.
func (g *WorkspaceGeneration) CallGeneration(ctx context.Context) (uint64, bool) {
	if g == nil {
		return 0, false
	}
	scope := agent.ToolCallScope(ctx)
	if scope == "" {
		return 0, false
	}
	g.callsMu.Lock()
	gen, ok := g.callGens[scope]
	g.callsMu.Unlock()
	return gen, ok
}

func checkGenerationFresh(gen *WorkspaceGeneration, pp execPending) error {
	if gen == nil {
		return nil
	}
	if !pp.hasGeneration || pp.generation != gen.Current() {
		return errWorkspaceChangedSinceApproval
	}
	return nil
}
