package main

import (
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"

	"github.com/kstruzzieri/go-llm/agent"
	"github.com/kstruzzieri/go-llm/config"
	"github.com/kstruzzieri/go-llm/provider"
)

const (
	unknownBucket  = "unknown"           // a step or side task with no model
	childrenBucket = "dispatch children" // Result.DescendantUsage
)

// modelUsage is the clamped token usage of one bucket. CachedReportedRequests
// counts requests whose usage reported a cached count, keeping "reported on
// some requests" apart from "reported on all". UnreliableRequests counts
// requests whose RAW usage had no prompt or needed a clamp (ruling P4-j, see
// add): billing-weighted, missing or inconsistent counts that pricing cannot
// trust.
// ChildCacheReported records a cached report from the dispatch-children
// aggregate, which has no requests to count.
type modelUsage struct {
	Prompt, Cached, CacheWrite, Completion                       int
	Requests, CachedReportedRequests, CacheWriteReportedRequests int
	UnreliableRequests                                           int
	ChildCacheReported                                           bool
}

// clampTokens is the one clamp display and pricing share: a negative counter
// counts as 0, cached is at most prompt, and cache-write at most the prompt
// left after cached. Providers pass oversized counters through raw.
func clampTokens(prompt, cached, write int) (int, int, int) {
	prompt = max(prompt, 0)
	cached = min(max(cached, 0), prompt)
	write = min(max(write, 0), prompt-cached)
	return prompt, cached, write
}

// add folds one usage report in, clamped. A report with no prompt, or one
// that any clamp changes (a negative counter, cached above prompt,
// cache-write above the prompt left after cached), is unreliable. request is
// false for the dispatch-children aggregate, which adds tokens but no
// requests.
func (m *modelUsage) add(u provider.Usage, request bool) {
	p, c, w := clampTokens(u.PromptTokens, u.CachedPromptTokens, u.CacheWriteTokens)
	if u.PromptTokens <= 0 || c != u.CachedPromptTokens || w != u.CacheWriteTokens || u.CompletionTokens < 0 {
		m.UnreliableRequests++
	}
	m.Prompt += p
	m.Cached += c
	m.CacheWrite += w
	m.Completion += max(u.CompletionTokens, 0)
	if !request {
		m.ChildCacheReported = m.ChildCacheReported || u.CachedPromptTokensReported
		return
	}
	m.Requests++
	if u.CachedPromptTokensReported {
		m.CachedReportedRequests++
	}
	if u.CacheWriteTokensReported {
		m.CacheWriteReportedRequests++
	}
}

func (m *modelUsage) merge(o modelUsage) {
	m.Prompt += o.Prompt
	m.Cached += o.Cached
	m.CacheWrite += o.CacheWrite
	m.Completion += o.Completion
	m.Requests += o.Requests
	m.CachedReportedRequests += o.CachedReportedRequests
	m.CacheWriteReportedRequests += o.CacheWriteReportedRequests
	m.UnreliableRequests += o.UnreliableRequests
	m.ChildCacheReported = m.ChildCacheReported || o.ChildCacheReported
}

// costUSD prices u at p (USD per 1,000,000 tokens). A nil cached or
// cache-write rate bills those tokens at Input.
func costUSD(u modelUsage, p *config.ModelPrice) float64 {
	if p == nil {
		return 0
	}
	prompt, cached, write := clampTokens(u.Prompt, u.Cached, u.CacheWrite)
	cachedRate, writeRate := p.Input, p.Input
	if p.CachedInput != nil {
		cachedRate = *p.CachedInput
	}
	if p.CacheWrite != nil {
		writeRate = *p.CacheWrite
	}
	return (float64(prompt-cached-write)*p.Input + float64(cached)*cachedRate +
		float64(write)*writeRate + float64(max(u.Completion, 0))*p.Output) / 1e6
}

type sideKey struct{ task, model string }

// A usageLedger binds callers to one profile's prices, including background
// calls that finish during a switch. Only the process totals are shared.
type usageLedger struct {
	*usageTotals
	prices map[string]*config.ModelPrice
}

func newUsageLedger(prices map[string]*config.ModelPrice) *usageLedger {
	return &usageLedger{usageTotals: &usageTotals{}, prices: prices}
}

func (l *usageLedger) forProfile(prices map[string]*config.ModelPrice) *usageLedger {
	if l == nil {
		return nil
	}
	return &usageLedger{usageTotals: l.usageTotals, prices: prices}
}

func (l *usageLedger) rates() map[string]*config.ModelPrice {
	if l == nil {
		return nil
	}
	return l.prices
}

// usageTotals is the process-local record /context prints. A blank task in
// costs identifies an agent run. All access is under mu.
type usageTotals struct {
	mu               sync.Mutex
	byModel, lastRun map[string]*modelUsage
	side             map[sideKey]*modelUsage
	costs            map[sideKey]usageCost
	hasPrices        bool
}

type usageCost struct {
	usd                  float64
	unpriced, unreliable bool
}

// addCost prices only the new usage. The same selector can have a different
// rate or no rate in another profile. Keep one subtotal per model and task,
// so an unreliable priced request can still exclude that whole subtotal.
func (l *usageLedger) addCost(k sideKey, u modelUsage) {
	if l.costs == nil {
		l.costs = make(map[sideKey]usageCost)
	}
	l.hasPrices = l.hasPrices || len(l.prices) > 0
	c := l.costs[k]
	p := l.prices[k.model]
	switch {
	case p == nil:
		c.unpriced = true
	case u.UnreliableRequests > 0:
		c.unreliable = true
	default:
		c.usd += costUSD(u, p)
	}
	l.costs[k] = c
}

func bucket[K comparable](m map[K]*modelUsage, k K) *modelUsage {
	u := m[k]
	if u == nil {
		u = &modelUsage{}
		m[k] = u
	}
	return u
}

// routedModel is the "provider/model" that served a call, or "" when the
// call reported no route.
func routedModel(oc *provider.RouteOutcome) string {
	if oc == nil || oc.ActualModel == (provider.ModelKey{}) {
		return ""
	}
	return oc.ActualModel.String()
}

// collectTurnUsageBuckets folds one turn's parent steps and optional
// descendant usage into per-model buckets using the same clamping and
// reliability rules shared by /context and per-turn footers (#946).
func collectTurnUsageBuckets(steps []agent.StepRecord, descendants *provider.Usage) map[string]*modelUsage {
	run := make(map[string]*modelUsage)
	for _, st := range steps {
		model := routedModel(st.RouteOutcome)
		if model == "" {
			model = unknownBucket
		}
		bucket(run, model).add(st.Response.Usage, true)
	}
	if descendants != nil {
		bucket(run, childrenBucket).add(*descendants, false)
	}
	return run
}

// addRun records one finished agent run on any exit path.
func (l *usageLedger) addRun(res agent.Result) {
	if l == nil {
		return
	}
	run := collectTurnUsageBuckets(res.Steps, res.DescendantUsage)
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.byModel == nil {
		l.byModel = make(map[string]*modelUsage)
	}
	for model, u := range run {
		bucket(l.byModel, model).merge(*u)
		l.addCost(sideKey{model: model}, *u)
	}
	l.lastRun = run
}

// addSide records one successful side-task model call (summarizer, probes,
// embeddings, grounding, source summaries). An empty model prices as
// "unknown".
func (l *usageLedger) addSide(task, model string, u provider.Usage) {
	if l == nil {
		return
	}
	if model == "" {
		model = unknownBucket
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.side == nil {
		l.side = make(map[sideKey]*modelUsage)
	}
	k := sideKey{task, model}
	var call modelUsage
	call.add(u, true)
	bucket(l.side, k).merge(call)
	l.addCost(k, call)
}

func sumUsage(m map[string]*modelUsage) modelUsage {
	var total modelUsage
	for _, u := range m {
		total.merge(*u)
	}
	return total
}

// scopeUsage totals one scope of agent-run buckets (the process or the last
// run) for lines 1 and 2. reported is false when no request, and not the
// children aggregate, reported a cached count (the line then reads
// "cached n/a"). suffix holds the qualifiers both lines share, in this fixed
// order:
//  1. "; cache reported on X of Y requests": a cached figure is shown but not
//     every request reported one;
//  2. "; dispatch children: N input tok, cache coverage unknown": children
//     contributed input without per-request detail;
//  3. "; unreliable usage on N requests": raw counts had no prompt or needed
//     a clamp (ruling P4-j); the children aggregate counts as one.
func scopeUsage(scope map[string]*modelUsage) (total modelUsage, reported bool, suffix string) {
	total = sumUsage(scope)
	reported = total.CachedReportedRequests > 0 || total.ChildCacheReported
	if reported && total.CachedReportedRequests < total.Requests {
		suffix += fmt.Sprintf("; cache reported on %d of %d requests", total.CachedReportedRequests, total.Requests)
	}
	unreliable := total.UnreliableRequests
	if c := scope[childrenBucket]; c != nil {
		if c.Prompt > 0 {
			suffix += fmt.Sprintf("; dispatch children: %d input tok, cache coverage unknown", c.Prompt)
		}
		unreliable += min(c.UnreliableRequests, 1) - c.UnreliableRequests
	}
	if unreliable > 0 {
		suffix += fmt.Sprintf("; unreliable usage on %d requests", unreliable)
	}
	return total, reported, suffix
}

// render returns the /context usage lines. Lines 1-2 cover agent runs only;
// line 3 prices agent runs and side tasks, each by its own model, and names
// each excluded bucket: a run bucket by its model, a side-task bucket as
// "model (task)" ("unknown" stays bare); one line per side task follows,
// sorted by name, naming its unreliable calls (ruling P4-l).
func (l *usageLedger) render() []string {
	if l == nil {
		return nil
	}
	l.mu.Lock()
	defer l.mu.Unlock()

	total, reported, suffix := scopeUsage(l.byModel)
	cached := "cached n/a"
	if reported {
		pct := 0
		if total.Prompt > 0 {
			pct = total.Cached * 100 / total.Prompt
		}
		cached = fmt.Sprintf("%d cached, %d%%", total.Cached, pct)
	}
	lines := []string{fmt.Sprintf("usage (this process): input %d tok (%s), output %d tok, %d requests", total.Prompt, cached, total.Completion, total.Requests) + suffix}

	if l.lastRun == nil {
		lines = append(lines, "last run: none")
	} else {
		last, reported, suffix := scopeUsage(l.lastRun)
		cached := "cached n/a"
		if reported {
			cached = fmt.Sprintf("%d cached", last.Cached)
		}
		lines = append(lines, fmt.Sprintf("last run: input %d tok (%s), output %d tok", last.Prompt, cached, last.Completion)+suffix)
	}

	if !l.hasPrices && len(l.prices) == 0 {
		lines = append(lines, "est. cost: unavailable (no prices set)")
	} else {
		var cost float64
		var unpriced, unreliable []string
		for k, c := range l.costs {
			label := k.model
			if k.task != "" && label != unknownBucket {
				label += " (" + k.task + ")"
			}
			if c.unpriced {
				unpriced = append(unpriced, label)
			}
			if c.unreliable {
				unreliable = append(unreliable, label)
			} else {
				cost += c.usd
			}
		}
		var clauses []string
		for _, c := range []struct {
			label string
			names []string
		}{{"excludes unpriced: ", unpriced}, {"excludes unreliable usage: ", unreliable}} {
			if len(c.names) > 0 {
				slices.Sort(c.names)
				clauses = append(clauses, c.label+strings.Join(slices.Compact(c.names), ", "))
			}
		}
		line := fmt.Sprintf("est. cost: $%.4f", cost)
		if len(clauses) > 0 {
			line += " (" + strings.Join(clauses, "; ") + ")"
		}
		lines = append(lines, line)
	}

	tasks := make(map[string]*modelUsage)
	for k, u := range l.side {
		bucket(tasks, k.task).merge(*u)
	}
	for _, name := range slices.Sorted(maps.Keys(tasks)) {
		u := tasks[name]
		line := fmt.Sprintf("side task %s: input %d tok, output %d tok, %d calls", name, u.Prompt, u.Completion, u.Requests)
		if u.UnreliableRequests > 0 {
			line += fmt.Sprintf("; unreliable usage on %d calls", u.UnreliableRequests)
		}
		lines = append(lines, line)
	}
	return lines
}

// priceLookup keys a bundle's prices by ModelKey.String() ("provider/model"),
// the form RouteOutcome.ActualModel renders to. The values alias the
// bundle's read-only rate pointers and are never mutated.
func priceLookup(in map[provider.ModelKey]config.ModelPrice) map[string]*config.ModelPrice {
	out := make(map[string]*config.ModelPrice, len(in))
	for k, p := range in {
		out[k.String()] = &p
	}
	return out
}

// formatCompactTokens formats a non-negative token count concisely for
// per-turn footers and guardrail notices (for example "42", "324k", "1.2M").
func formatCompactTokens(n int) string {
	if n < 0 {
		n = 0
	}
	switch {
	case n >= 999_500:
		if n%1_000_000 == 0 {
			return fmt.Sprintf("%dM", n/1_000_000)
		}
		if n < 1_000_000 {
			return "1M"
		}
		return fmt.Sprintf("%.1fM", float64(n)/1e6)
	case n >= 9_950:
		return fmt.Sprintf("%dk", (n+500)/1000)
	case n >= 1_000:
		if n%1000 == 0 {
			return fmt.Sprintf("%dk", n/1000)
		}
		return fmt.Sprintf("%.1fk", float64(n)/1e3)
	default:
		return fmt.Sprintf("%d", n)
	}
}

// formatTurnFooterMetrics renders the per-turn token, cache, cost, and
// reliability metrics segment ("324k tok · cache 78% · ~$0.42") using the same
// clamping, reporting, child-coverage, reliability, and pricing rules as
// usageLedger (/context) (#946).
func formatTurnFooterMetrics(res agent.Result, prices map[string]*config.ModelPrice) string {
	run := collectTurnUsageBuckets(res.Steps, res.DescendantUsage)
	total := sumUsage(run)

	tokSegment := formatCompactTokens(total.Prompt+total.Completion) + " tok"

	reported := total.CachedReportedRequests > 0 || total.ChildCacheReported
	cacheSegment := "cache n/a"
	if reported {
		pct := 0
		if total.Prompt > 0 {
			pct = total.Cached * 100 / total.Prompt
		}
		cacheSegment = fmt.Sprintf("cache %d%%", pct)
		if total.CachedReportedRequests < total.Requests {
			cacheSegment += fmt.Sprintf(" (%d/%d reported)", total.CachedReportedRequests, total.Requests)
		}
	}
	unreliable := total.UnreliableRequests
	if c := run[childrenBucket]; c != nil {
		if c.Prompt > 0 {
			cacheSegment += " (child coverage unknown)"
		}
		unreliable += min(c.UnreliableRequests, 1) - c.UnreliableRequests
	}

	var (
		cost          float64
		hasPriced     bool
		hasUnpriced   bool
		hasUnreliable bool
	)
	for model, u := range run {
		p := prices[model]
		switch {
		case p == nil:
			hasUnpriced = true
		case u.UnreliableRequests > 0:
			hasUnreliable = true
		default:
			cost += costUSD(*u, p)
			hasPriced = true
		}
	}
	costSegment := "cost n/a"
	if hasPriced {
		costSegment = "~" + formatUSD(cost)
		if hasUnpriced || hasUnreliable {
			costSegment += " (partial)"
		}
	}

	parts := []string{tokSegment, cacheSegment, costSegment}
	if unreliable > 0 {
		parts = append(parts, fmt.Sprintf("usage unreliable (%d)", unreliable))
	}
	return strings.Join(parts, " · ")
}
