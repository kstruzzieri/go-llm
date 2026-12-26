package tools

import (
	"context"
	"encoding/json"

	"github.com/kstruzzieri/go-llm/agent"
)

const (
	// liveRetrieveWarmingMessage steers the model to the file tools while a
	// host-managed workspace index is warming. Non-error by design: an index
	// that is not ready yet is a normal observation, not a malformed call.
	liveRetrieveWarmingMessage = "retrieve: the workspace index is warming in the background; " +
		"use read_file, search, glob, and list for now and retry retrieve later in this session."

	// liveRetrieveUnavailableMessage steers the model to the file tools when
	// no active Retrieve delegate is currently available. Detailed indexing
	// failure diagnostics stay in host notices, never in model-facing output.
	liveRetrieveUnavailableMessage = "retrieve: the workspace index is unavailable; " +
		"use read_file, search, glob, and list instead; reopen retrieval after indexing completes."
)

// LiveRetrieve is a read-only retrieval built-in that resolves an active
// *Retrieve delegate per invocation via a host-supplied acquire callback. It
// mirrors Retrieve's static Spec, Effect, and Origin so the runtime can
// recognize it as a concrete library read-only tool without exposing mutable
// lifecycle state or allowing arbitrary non-Retrieve delegates.
type LiveRetrieve struct {
	acquire func(context.Context) (tool *Retrieve, release func(), warming bool)
}

var (
	_ agent.Tool       = (*LiveRetrieve)(nil)
	_ agent.OriginTool = (*LiveRetrieve)(nil)
)

// NewLiveRetrieve builds a LiveRetrieve that delegates each Invoke call to the
// *Retrieve returned by acquire. acquire is called once per Invoke; if release
// is non-nil it is deferred before returning. When acquire is nil or returns a
// nil tool, Invoke returns a library-owned non-error warming or unavailable
// observation.
func NewLiveRetrieve(acquire func(context.Context) (tool *Retrieve, release func(), warming bool)) *LiveRetrieve {
	return &LiveRetrieve{acquire: acquire}
}

// Spec mirrors Retrieve.Spec so the model-facing schema is identical across
// warming, ready, and replacement states.
func (*LiveRetrieve) Spec() agent.ToolSpec { return Retrieve{}.Spec() }

// Effect mirrors Retrieve.Effect.
func (*LiveRetrieve) Effect() agent.Effect { return Retrieve{}.Effect() }

// Origin mirrors Retrieve.Origin (workspace-local provenance).
func (*LiveRetrieve) Origin() agent.Origin { return Retrieve{}.Origin() }

// Invoke acquires the active *Retrieve delegate once, defers release if
// non-nil, and forwards the result unchanged. When no delegate is available it
// returns a library-owned non-error warming or unavailable observation.
func (l *LiveRetrieve) Invoke(ctx context.Context, raw json.RawMessage) (agent.ToolResult, error) {
	if l == nil || l.acquire == nil {
		return agent.ToolResult{Content: liveRetrieveUnavailableMessage}, nil
	}
	tool, release, warming := l.acquire(ctx)
	if release != nil {
		defer release()
	}
	if tool == nil {
		if warming {
			return agent.ToolResult{Content: liveRetrieveWarmingMessage}, nil
		}
		return agent.ToolResult{Content: liveRetrieveUnavailableMessage}, nil
	}
	return tool.Invoke(ctx, raw)
}
