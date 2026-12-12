// Package plancleanup binds pending plan cleanup to a single dispatch.
package plancleanup

import (
	"context"
	"sync"
)

type key struct{}

type cleanup struct {
	mu       sync.Mutex
	closed   bool
	discards []func()
}

// With returns a dispatch context and a function that synchronously discards
// any plans left behind when the call ends, including on early returns.
func With(ctx context.Context) (context.Context, func()) {
	c := new(cleanup)
	return context.WithValue(ctx, key{}, c), func() {
		c.mu.Lock()
		c.closed = true
		discards := c.discards
		c.discards = nil
		c.mu.Unlock()
		for _, discard := range discards {
			discard()
		}
	}
}

// Register arranges to discard a plan when its dispatch ends. A retained
// context cannot register a live plan after cleanup has already run.
func Register(ctx context.Context, discard func()) {
	c, _ := ctx.Value(key{}).(*cleanup)
	if c == nil {
		return
	}
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		discard()
		return
	}
	c.discards = append(c.discards, discard)
	c.mu.Unlock()
}
