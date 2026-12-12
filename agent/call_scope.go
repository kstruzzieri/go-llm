package agent

import (
	"context"
	"crypto/rand"
)

type toolCallScopeKey struct{}

// ToolCallScope returns the opaque per-call scope token bound to ctx for the
// current dispatched tool call (shared by its Plan and Invoke), or "" when ctx
// is nil or outside an orchestrator tool dispatch (#822). Planning tools key
// their pending plan caches by (ToolCallScope(ctx), argsHash) so concurrent
// runs sharing one tool instance cannot evict or consume each other's plans.
func ToolCallScope(ctx context.Context) string {
	if ctx == nil {
		return ""
	}
	s, _ := ctx.Value(toolCallScopeKey{}).(string)
	return s
}

// withToolCallScope attaches a fresh opaque per-call scope token to ctx.
func withToolCallScope(ctx context.Context) (context.Context, string) {
	scope := rand.Text()
	return context.WithValue(ctx, toolCallScopeKey{}, scope), scope
}

// withExistingToolCallScope re-attaches a scope token created in Phase 1
// (prepareCall) onto the errgroup child context in Phase 2 (invokeCall).
func withExistingToolCallScope(ctx context.Context, scope string) context.Context {
	if scope == "" {
		return ctx
	}
	return context.WithValue(ctx, toolCallScopeKey{}, scope)
}
