package main

import (
	"context"
	"fmt"
	"net/netip"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/kstruzzieri/go-llm/config"
	"github.com/kstruzzieri/go-llm/provider"
	"github.com/kstruzzieri/go-llm/rag"
)

const (
	// defaultTurnGateQuietWindow defers initial auto-indexing on contended
	// local hosts until the user has been idle in the line editor (#946).
	defaultTurnGateQuietWindow = 10 * time.Second
	// defaultTurnGateCooldown delays resuming background indexing on contended
	// local hosts after a foreground model-bearing turn completes (#946).
	defaultTurnGateCooldown = 15 * time.Second
	// backgroundEmbedSubBatchSize bounds each background embedding call so
	// foreground turns drain quickly without waiting on a large batch (#946).
	backgroundEmbedSubBatchSize = 8
)

// autoIndexPhase reports the background auto-index runner's live scheduling
// state for /status (#946).
type autoIndexPhase int

const (
	autoIndexPhaseNone autoIndexPhase = iota
	autoIndexPhaseActive
	autoIndexPhaseDeferred
	autoIndexPhasePaused
)

// loopbackContentionKey returns a scheduling-only key collapsing localhost,
// 127.0.0.1, [::1], and any other loopback IP onto one bucket with the
// effective port (ignoring URL paths, queries, and fragments) (#946).
// Non-loopback or unparseable URLs return ("", false).
func loopbackContentionKey(rawURL string) (string, bool) {
	rawURL = strings.TrimSpace(rawURL)
	if rawURL == "" {
		return "", false
	}
	u, err := url.Parse(rawURL)
	if err != nil {
		return "", false
	}
	scheme := strings.ToLower(u.Scheme)
	var defaultPort string
	switch scheme {
	case "http":
		defaultPort = "80"
	case "https":
		defaultPort = "443"
	default:
		return "", false
	}
	host := strings.ToLower(strings.TrimSuffix(u.Hostname(), "."))
	if host == "" {
		return "", false
	}
	isLoopback := host == "localhost"
	if !isLoopback {
		if addr, err := netip.ParseAddr(host); err == nil {
			isLoopback = addr.Unmap().IsLoopback()
		}
	}
	if !isLoopback {
		return "", false
	}
	port := u.Port()
	if port == "" {
		port = defaultPort
	}
	return "loopback:" + port, true
}

// chainProviderKeys resolves the configured provider keys reachable by chain.
// An empty chain (recommend mode) includes every configured provider.
func chainProviderKeys(cfg *config.Config, chain []string) []string {
	if cfg == nil {
		return nil
	}
	seen := make(map[string]struct{})
	var out []string
	add := func(p string) {
		if p == "" {
			return
		}
		if _, exists := cfg.Providers[p]; !exists {
			return
		}
		if _, dup := seen[p]; dup {
			return
		}
		seen[p] = struct{}{}
		out = append(out, p)
	}
	if len(chain) == 0 {
		for p := range cfg.Providers {
			add(p)
		}
		return out
	}
	for _, sel := range chain {
		sel = strings.TrimSpace(sel)
		if sel == "" {
			continue
		}
		if key, ok := parseSelector(sel); ok {
			add(key.Provider)
			continue
		}
		if mc, ok := cfg.Models[sel]; ok {
			p := mc.Provider
			if p == "" {
				p = "ollama"
			}
			add(p)
			continue
		}
		matched := false
		for _, mc := range cfg.Models {
			if mc.Name == sel {
				p := mc.Provider
				if p == "" {
					p = "ollama"
				}
				add(p)
				matched = true
			}
		}
		if !matched && len(cfg.Providers) == 1 {
			for p := range cfg.Providers {
				add(p)
			}
		}
	}
	return out
}

// chainModelKeys collects explicit provider/model keys and recommend-mode
// wildcard providers for chains using the same selector resolution rules as
// chainProviderKeys (including bare mc.Name matches across multiple providers).
func chainModelKeys(cfg *config.Config, chains [][]string) (map[provider.ModelKey]bool, map[string]bool) {
	keys := make(map[provider.ModelKey]bool)
	wildcards := make(map[string]bool)
	if cfg == nil {
		return keys, wildcards
	}
	for _, chain := range chains {
		if len(chain) == 0 {
			for p := range cfg.Providers {
				wildcards[p] = true
			}
			continue
		}
		for _, sel := range chain {
			sel = strings.TrimSpace(sel)
			if sel == "" {
				continue
			}
			if key, ok := parseSelector(sel); ok {
				keys[key] = true
				continue
			}
			if mc, ok := cfg.Models[sel]; ok {
				p := mc.Provider
				if p == "" {
					p = "ollama"
				}
				if mc.Name != "" {
					keys[provider.ModelKey{Provider: p, Model: mc.Name}] = true
				}
				continue
			}
			matched := false
			for _, mc := range cfg.Models {
				if mc.Name == sel {
					p := mc.Provider
					if p == "" {
						p = "ollama"
					}
					keys[provider.ModelKey{Provider: p, Model: mc.Name}] = true
					matched = true
				}
			}
			if !matched && len(cfg.Providers) == 1 {
				for p := range cfg.Providers {
					keys[provider.ModelKey{Provider: p, Model: sel}] = true
				}
			}
		}
	}
	return keys, wildcards
}

// foregroundModelKeys collects explicit provider/model keys and recommend-mode
// wildcard providers for the foreground chains so /props probe coordination
// knows which models belong to foreground turns.
func foregroundModelKeys(cfg *config.Config, fgChains [][]string) (map[provider.ModelKey]bool, map[string]bool) {
	return chainModelKeys(cfg, fgChains)
}

// backgroundModelKeys collects explicit provider/model keys for background
// auto-index chains so recommend-mode wildcards never admit background /props
// probes during active foreground turns (#946).
func backgroundModelKeys(cfg *config.Config, bgChains [][]string) map[provider.ModelKey]bool {
	keys, _ := chainModelKeys(cfg, bgChains)
	return keys
}

// providerContentionKey returns the loopback contention key for a configured
// ollama or openai-compat (including llama-swap) provider.
func providerContentionKey(pc config.ProviderConfig) (string, bool) {
	format := pc.APIFormat
	if format == "" {
		format = "ollama"
	}
	if format != "ollama" && format != "openai-compat" {
		return "", false
	}
	return loopbackContentionKey(pc.BaseURL)
}

// detectSameHostContention reports whether any provider reachable by fgChains
// shares a normalized loopback host+port with any provider reachable by
// bgChains within cfg (#946). Covers both llama-swap (openai-compat) and
// Ollama backends.
func detectSameHostContention(cfg *config.Config, fgChains [][]string, bgChains [][]string) bool {
	return detectSameHostContentionConfigs(cfg, fgChains, cfg, bgChains)
}

// detectSameHostContentionConfigs reports whether any provider reachable by
// fgChains in fgCfg shares a normalized loopback host+port with any provider
// reachable by bgChains in bgCfg (#946, #943). Used when a temporary foreground
// profile (such as /escalate) runs while background auto-indexing remains bound
// to the primary profile's config.
func detectSameHostContentionConfigs(fgCfg *config.Config, fgChains [][]string, bgCfg *config.Config, bgChains [][]string) bool {
	if fgCfg == nil || bgCfg == nil || len(fgChains) == 0 || len(bgChains) == 0 {
		return false
	}
	fgBuckets := make(map[string]struct{})
	for _, chain := range fgChains {
		for _, pName := range chainProviderKeys(fgCfg, chain) {
			if bucket, ok := providerContentionKey(fgCfg.Providers[pName]); ok {
				fgBuckets[bucket] = struct{}{}
			}
		}
	}
	if len(fgBuckets) == 0 {
		return false
	}
	for _, chain := range bgChains {
		for _, pName := range chainProviderKeys(bgCfg, chain) {
			if bucket, ok := providerContentionKey(bgCfg.Providers[pName]); ok {
				if _, match := fgBuckets[bucket]; match {
					return true
				}
			}
		}
	}
	return false
}

// turnGateOption customizes a turnGate (primarily for deterministic tests).
type turnGateOption func(*turnGate)

func withTurnGateQuietWindow(d time.Duration) turnGateOption {
	return func(g *turnGate) { g.quietWindow = d }
}

func withTurnGateCooldown(d time.Duration) turnGateOption {
	return func(g *turnGate) { g.cooldown = d }
}

func withTurnGateClock(fn func() time.Time) turnGateOption {
	return func(g *turnGate) {
		if fn != nil {
			g.now = fn
		}
	}
}

// turnGate coordinates background auto-indexing (and background /props probes)
// against foreground model-bearing turns when both share a local loopback
// backend (#946). All methods are nil-safe and concurrency-safe.
type turnGate struct {
	mu                  sync.Mutex
	notify              chan struct{}
	contended           bool
	fgKeys              map[provider.ModelKey]bool
	fgWildcardProviders map[string]bool
	bgKeys              map[provider.ModelKey]bool

	quietWindow  time.Duration
	cooldown     time.Duration
	now          func() time.Time
	quietUntil   time.Time
	quietCleared bool

	turnsActive   int
	cooldownUntil time.Time
	bgInflight    int
	bgRunning     bool
}

func newTurnGate(contended bool, fgKeys map[provider.ModelKey]bool, fgWildcards map[string]bool, bgKeys map[provider.ModelKey]bool, opts ...turnGateOption) *turnGate {
	g := &turnGate{
		notify:              make(chan struct{}),
		contended:           contended,
		fgKeys:              fgKeys,
		fgWildcardProviders: fgWildcards,
		bgKeys:              bgKeys,
		quietWindow:         defaultTurnGateQuietWindow,
		cooldown:            defaultTurnGateCooldown,
		now:                 time.Now,
	}
	for _, opt := range opts {
		opt(g)
	}
	if g.quietWindow > 0 {
		g.quietUntil = g.now().Add(g.quietWindow)
	} else {
		g.quietCleared = true
	}
	return g
}

func (g *turnGate) broadcastLocked() {
	close(g.notify)
	g.notify = make(chan struct{})
}

// NotifyInput resets the startup quiet window whenever the user interacts with
// the line editor before background indexing begins (#946).
func (g *turnGate) NotifyInput() {
	if g == nil {
		return
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.quietCleared || g.quietWindow <= 0 {
		return
	}
	g.quietUntil = g.now().Add(g.quietWindow)
	g.broadcastLocked()
}

// SetContended updates same-host contention and foreground/background model
// ownership (for example across /use, /model set, recipe overrides, lazy
// discovery, or /escalate) and wakes any waiting goroutines (#946).
func (g *turnGate) SetContended(contended bool, fgKeys map[provider.ModelKey]bool, fgWildcards map[string]bool, bgKeys map[provider.ModelKey]bool) {
	if g == nil {
		return
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	g.contended = contended
	g.fgKeys = fgKeys
	g.fgWildcardProviders = fgWildcards
	g.bgKeys = bgKeys
	g.broadcastLocked()
}

// DrainBackground waits until any currently in-flight background request
// finishes when contended is true, or until ctx is cancelled. Call this when
// contention flips from false to true mid-turn (for example after lazy
// discovery or a recipe model override) (#946).
func (g *turnGate) DrainBackground(ctx context.Context) error {
	if g == nil {
		return ctx.Err()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	g.mu.Lock()
	for g.contended && g.bgInflight > 0 {
		ch := g.notify
		g.mu.Unlock()
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ch:
		}
		g.mu.Lock()
	}
	g.mu.Unlock()
	return nil
}

// Contended reports whether same-host contention gating is currently active.
func (g *turnGate) Contended() bool {
	if g == nil {
		return false
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.contended
}

// SetBackgroundRunning records whether an auto-index job is currently active
// so /status can distinguish idle ready from refreshing or refresh deferred.
func (g *turnGate) SetBackgroundRunning(running bool) {
	if g == nil {
		return
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	g.bgRunning = running
	g.broadcastLocked()
}

// WaitStartupQuiet blocks until the initial startup quiet window (and any
// active turn or post-turn cooldown) clears on a contended host, or until ctx
// is cancelled. Runs before acquiring the writer lease or starting the 30s
// embed probe timeout (#946).
func (g *turnGate) WaitStartupQuiet(ctx context.Context) error {
	if g == nil {
		return ctx.Err()
	}
	for {
		g.mu.Lock()
		if err := ctx.Err(); err != nil {
			g.mu.Unlock()
			return err
		}
		if !g.contended {
			g.quietCleared = true
			g.mu.Unlock()
			return nil
		}
		now := g.now()
		waitUntil := g.quietUntil
		if g.cooldownUntil.After(waitUntil) {
			waitUntil = g.cooldownUntil
		}
		if g.turnsActive == 0 && !now.Before(waitUntil) {
			g.quietCleared = true
			g.mu.Unlock()
			return nil
		}
		ch := g.notify
		var waitDur time.Duration
		if g.turnsActive == 0 && waitUntil.After(now) {
			waitDur = waitUntil.Sub(now)
		}
		g.mu.Unlock()

		if err := waitGateSignal(ctx, ch, waitDur); err != nil {
			return err
		}
	}
}

// BeginTurn marks a foreground model-bearing turn active (immediately pausing
// new background work) and, when contended, waits for any single admitted
// background request to drain before returning (#946). The returned release
// function ends the turn and arms the post-turn cooldown.
func (g *turnGate) BeginTurn(ctx context.Context) (func(), error) {
	if g == nil {
		return func() {}, nil
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	g.mu.Lock()
	g.turnsActive++
	g.broadcastLocked()
	for g.contended && g.bgInflight > 0 {
		ch := g.notify
		g.mu.Unlock()
		select {
		case <-ctx.Done():
			g.mu.Lock()
			g.turnsActive--
			g.broadcastLocked()
			g.mu.Unlock()
			return nil, ctx.Err()
		case <-ch:
		}
		g.mu.Lock()
	}
	g.mu.Unlock()

	var once sync.Once
	return func() {
		once.Do(func() {
			g.mu.Lock()
			g.turnsActive--
			if g.turnsActive == 0 && g.cooldown > 0 {
				g.cooldownUntil = g.now().Add(g.cooldown)
			}
			g.broadcastLocked()
			g.mu.Unlock()
		})
	}, nil
}

// AcquireBackground admits at most one background inference/embed request at a
// time on contended hosts, pausing immediately during foreground turns and
// waiting out the post-turn cooldown before resuming (#946). Always tracks
// bgInflight so a mid-session switch to contended still drains cleanly.
func (g *turnGate) AcquireBackground(ctx context.Context) (func(), error) {
	if g == nil {
		return func() {}, ctx.Err()
	}
	for {
		g.mu.Lock()
		if err := ctx.Err(); err != nil {
			g.mu.Unlock()
			return nil, err
		}
		if !g.contended {
			g.bgInflight++
			g.mu.Unlock()
			return g.releaseBackgroundFunc(), nil
		}
		now := g.now()
		waitUntil := g.cooldownUntil
		if !g.quietCleared && g.quietUntil.After(waitUntil) {
			waitUntil = g.quietUntil
		}
		if g.turnsActive == 0 && g.bgInflight == 0 && !now.Before(waitUntil) {
			g.bgInflight++
			g.mu.Unlock()
			return g.releaseBackgroundFunc(), nil
		}
		ch := g.notify
		var waitDur time.Duration
		if g.turnsActive == 0 && g.bgInflight == 0 && waitUntil.After(now) {
			waitDur = waitUntil.Sub(now)
		}
		g.mu.Unlock()

		if err := waitGateSignal(ctx, ch, waitDur); err != nil {
			return nil, err
		}
	}
}

func (g *turnGate) releaseBackgroundFunc() func() {
	var once sync.Once
	return func() {
		once.Do(func() {
			g.mu.Lock()
			g.bgInflight--
			g.broadcastLocked()
			g.mu.Unlock()
		})
	}
}

// TryAcquireProbe coordinates async OpenAICompatSlotSource /props probes
// against foreground turns on contended hosts (#946). Non-foreground probes
// are suppressed while a foreground turn is active or cooling down, and
// admitted probes are tracked in bgInflight so BeginTurn drains them before
// foreground inference begins.
func (g *turnGate) TryAcquireProbe(ctx context.Context, key provider.ModelKey) (func(), bool) {
	if g == nil {
		return func() {}, true
	}
	if ctx.Err() != nil {
		return nil, false
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if !g.contended {
		return func() {}, true
	}
	// Explicit background models (embeddings, progressive summaries) NEVER take
	// the foreground fast path, even when recommend mode sets a provider-wide
	// wildcard (#946).
	if !g.bgKeys[key] && g.turnsActive > 0 && (g.fgKeys[key] || g.fgWildcardProviders[key.Provider]) {
		// Foreground model is already resident during the active turn.
		return func() {}, true
	}
	now := g.now()
	if g.turnsActive > 0 || g.bgInflight > 0 || now.Before(g.cooldownUntil) || (!g.quietCleared && now.Before(g.quietUntil)) {
		return nil, false
	}
	g.bgInflight++
	return g.releaseBackgroundFunc(), true
}

// Phase reports the live scheduling state of the background auto-index job
// for /status rendering (#946). It reads what holds the job back, never
// whether a request is waiting: the indexer embeds several files at once, so
// one request is usually queued behind another while the job makes progress.
func (g *turnGate) Phase() autoIndexPhase {
	if g == nil {
		return autoIndexPhaseNone
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if !g.bgRunning {
		return autoIndexPhaseNone
	}
	if g.contended {
		if g.turnsActive > 0 {
			return autoIndexPhasePaused
		}
		now := g.now()
		if (!g.quietCleared && now.Before(g.quietUntil)) || now.Before(g.cooldownUntil) {
			return autoIndexPhaseDeferred
		}
	}
	return autoIndexPhaseActive
}

func waitGateSignal(ctx context.Context, ch <-chan struct{}, waitDur time.Duration) error {
	if waitDur > 0 {
		timer := time.NewTimer(waitDur)
		defer timer.Stop()
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ch:
			return nil
		case <-timer.C:
			return nil
		}
	}
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-ch:
		return nil
	}
}

// wrapBackgroundEmbedder gates and sub-batches ONLY background indexing embeds
// through gate, keeping at most one small sub-batch in flight so foreground
// turns drain promptly without overlapping background work (#946). Foreground
// query retrieval never uses this wrapper.
func wrapBackgroundEmbedder(inner rag.Embedder, gate *turnGate) rag.Embedder {
	if inner == nil || gate == nil {
		return inner
	}
	return rag.EmbedderFunc(func(ctx context.Context, model string, inputs []string) (rag.EmbedResult, error) {
		if len(inputs) == 0 {
			return inner.Embed(ctx, model, inputs)
		}
		var combined rag.EmbedResult
		combined.Embeddings = make([][]float64, 0, len(inputs))
		for start := 0; start < len(inputs); start += backgroundEmbedSubBatchSize {
			end := min(start+backgroundEmbedSubBatchSize, len(inputs))
			release, err := gate.AcquireBackground(ctx)
			if err != nil {
				return rag.EmbedResult{}, err
			}
			sub, err := inner.Embed(ctx, model, inputs[start:end])
			release()
			if err != nil {
				return rag.EmbedResult{}, err
			}
			if len(sub.Embeddings) != end-start {
				return rag.EmbedResult{}, fmt.Errorf("golem: background embed returned %d vector(s) for %d input(s)", len(sub.Embeddings), end-start)
			}
			vsid := sub.VectorSpaceID
			if vsid == "" && sub.Provider != "" && sub.Model != "" {
				vsid = sub.Provider + "/" + sub.Model
			}
			if start == 0 {
				combined.Provider = sub.Provider
				combined.Model = sub.Model
				combined.VectorSpaceID = vsid
			} else if vsid != combined.VectorSpaceID || (sub.Provider != "" && combined.Provider != "" && sub.Provider != combined.Provider) {
				return rag.EmbedResult{}, fmt.Errorf("golem: background embed vector-space changed mid-batch (%s -> %s)", combined.VectorSpaceID, vsid)
			}
			combined.Embeddings = append(combined.Embeddings, sub.Embeddings...)
		}
		return combined, nil
	})
}

// wrapBackgroundSummarizer gates progressive source summary generation through
// gate so background summaries never overlap foreground turns on contended
// hosts (#946).
func wrapBackgroundSummarizer(inner rag.SourceSummaryGenerator, gate *turnGate) rag.SourceSummaryGenerator {
	if inner == nil || gate == nil {
		return inner
	}
	return func(ctx context.Context, in rag.SourceSummaryInput) (rag.GeneratedSourceSummary, error) {
		release, err := gate.AcquireBackground(ctx)
		if err != nil {
			return rag.GeneratedSourceSummary{}, err
		}
		defer release()
		return inner(ctx, in)
	}
}
