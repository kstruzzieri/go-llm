package tools

import (
	"context"
	"sync"
	"time"

	"github.com/kstruzzieri/go-llm/agent"
	"github.com/kstruzzieri/go-llm/agent/internal/plancleanup"
)

const (
	// defaultPlanCacheCap bounds how many pending plans one shared tool
	// instance retains concurrently (#822). Generous enough for concurrent
	// threads/runs sharing a tool while bounding abandoned direct plans.
	defaultPlanCacheCap = 64

	// defaultPlanCacheTTL expires abandoned pending plans after a bounded
	// wait while remaining long enough for a person reading an approval prompt.
	defaultPlanCacheTTL = 10 * time.Minute
)

type planCacheKey struct {
	scope    string
	argsHash string
}

type planCacheEntry[T any] struct {
	plan      T
	createdAt time.Time
	seq       uint64
}

// pendingPlanCache stores pending plans computed in Plan and consumed once in
// Invoke, keyed by (agent.ToolCallScope(ctx), argsHash) with a bounded entry
// count and TTL expiry (#822). A dispatch releases its entry even if Invoke
// never consumes it. Scope, argument and expiry mismatches fail closed.
type pendingPlanCache[T any] struct {
	mu         sync.Mutex
	entries    map[planCacheKey]planCacheEntry[T]
	seq        uint64
	maxEntries int
	ttl        time.Duration
	now        func() time.Time
}

func (c *pendingPlanCache[T]) nowTime() time.Time {
	if c.now != nil {
		return c.now()
	}
	return time.Now()
}

func (c *pendingPlanCache[T]) capacity() int {
	if c.maxEntries > 0 {
		return c.maxEntries
	}
	return defaultPlanCacheCap
}

func (c *pendingPlanCache[T]) entryTTL() time.Duration {
	if c.ttl > 0 {
		return c.ttl
	}
	return defaultPlanCacheTTL
}

// pruneLocked removes entries older than TTL. Caller must hold c.mu.
func (c *pendingPlanCache[T]) pruneLocked(now time.Time) {
	if len(c.entries) == 0 {
		return
	}
	ttl := c.entryTTL()
	for k, e := range c.entries {
		if now.Sub(e.createdAt) > ttl {
			delete(c.entries, k)
		}
	}
}

// evictOldestLocked drops the lowest-seq entry to keep the cache bounded.
// Caller must hold c.mu.
func (c *pendingPlanCache[T]) evictOldestLocked() {
	var oldestKey planCacheKey
	var oldestSeq uint64
	first := true
	for k, e := range c.entries {
		if first || e.seq < oldestSeq {
			oldestKey, oldestSeq, first = k, e.seq, false
		}
	}
	if !first {
		delete(c.entries, oldestKey)
	}
}

func (c *pendingPlanCache[T]) store(ctx context.Context, argsHash string, p T) {
	scope := agent.ToolCallScope(ctx)
	c.storeScoped(scope, argsHash, p)
	if scope != "" {
		// Delete only this call's entry. A successful consume already removed it.
		plancleanup.Register(ctx, func() {
			c.mu.Lock()
			delete(c.entries, planCacheKey{scope: scope, argsHash: argsHash})
			c.mu.Unlock()
		})
	}
}

func (c *pendingPlanCache[T]) storeScoped(scope, argsHash string, p T) {
	c.mu.Lock()
	defer c.mu.Unlock()
	now := c.nowTime()
	c.pruneLocked(now)
	if c.entries == nil {
		c.entries = make(map[planCacheKey]planCacheEntry[T])
	}
	k := planCacheKey{scope: scope, argsHash: argsHash}
	if _, exists := c.entries[k]; !exists {
		for len(c.entries) >= c.capacity() {
			c.evictOldestLocked()
		}
	}
	c.seq++
	c.entries[k] = planCacheEntry[T]{
		plan:      p,
		createdAt: now,
		seq:       c.seq,
	}
}

func (c *pendingPlanCache[T]) consume(ctx context.Context, argsHash string) (T, bool) {
	return c.consumeScoped(agent.ToolCallScope(ctx), argsHash)
}

func (c *pendingPlanCache[T]) consumeScoped(scope, argsHash string) (T, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	now := c.nowTime()
	c.pruneLocked(now)
	k := planCacheKey{scope: scope, argsHash: argsHash}
	e, ok := c.entries[k]
	if !ok {
		var zero T
		return zero, false
	}
	delete(c.entries, k)
	return e.plan, true
}

func (c *pendingPlanCache[T]) peek(ctx context.Context, argsHash string) (T, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	now := c.nowTime()
	c.pruneLocked(now)
	k := planCacheKey{scope: agent.ToolCallScope(ctx), argsHash: argsHash}
	e, ok := c.entries[k]
	if !ok {
		var zero T
		return zero, false
	}
	return e.plan, true
}
