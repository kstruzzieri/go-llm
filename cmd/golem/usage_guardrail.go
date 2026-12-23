package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"strings"

	"github.com/kstruzzieri/go-llm/agent"
	"github.com/kstruzzieri/go-llm/config"
)

const (
	// defaultWarnTokens is the built-in soft per-turn token guardrail (#946).
	defaultWarnTokens = 1_000_000
	// defaultWarnCostUSD is the built-in soft per-turn cost guardrail in USD (#946).
	defaultWarnCostUSD = 2.00
)

// resolveUsageGuardrails computes the effective soft per-turn token and cost
// thresholds using the locked precedence: explicit CLI > effective Model
// Profile (config.GolemDefaults) > built-in defaults (#946). A resolved value
// of 0 disables that respective threshold.
//
// Also serves as the clean seam for future /escalate (PR 8) to resolve against
// an escalation profile before falling back to built-in defaults.
func resolveUsageGuardrails(cli flags, cfg *config.Config) (warnTokens int, warnCostUSD float64) {
	warnTokens = defaultWarnTokens
	warnCostUSD = defaultWarnCostUSD
	if cfg != nil && cfg.Golem != nil {
		if cfg.Golem.WarnTokens != nil {
			warnTokens = *cfg.Golem.WarnTokens
		}
		if cfg.Golem.WarnCostUSD != nil {
			warnCostUSD = *cfg.Golem.WarnCostUSD
		}
	}
	if cli.warnTokensSet {
		warnTokens = cli.warnTokens
	}
	if cli.warnCostSet {
		warnCostUSD = cli.warnCostUSD
	}
	return warnTokens, warnCostUSD
}

// evaluateTurnGuardrailUsage computes the live per-turn clamped token total
// (Prompt + Completion across parent steps + DescendantUsage) and the reliable
// priced subtotal in USD, never fabricating unpriced or unreliable cost (#946).
func evaluateTurnGuardrailUsage(ev agent.BeforeNextCallEvent, prices map[string]*config.ModelPrice) (tokens int, pricedCostUSD float64, hasReliablePriced bool) {
	run := collectTurnUsageBuckets(ev.Steps, ev.DescendantUsage)
	total := sumUsage(run)
	tokens = total.Prompt + total.Completion
	if len(prices) == 0 {
		return tokens, 0, false
	}
	for model, u := range run {
		p := prices[model]
		if p == nil || u.UnreliableRequests > 0 {
			continue
		}
		pricedCostUSD += costUSD(*u, p)
		hasReliablePriced = true
	}
	return tokens, pricedCostUSD, hasReliablePriced
}

// turnUsageGuardrail enforces soft per-turn token and cost thresholds via
// agent.Request.OnBeforeNextCall (#946).
type turnUsageGuardrail struct {
	tokenStep   int
	costStep    float64
	nextTokens  int
	nextCostUSD float64
	prices      map[string]*config.ModelPrice
	interactive bool
	src         lineSource
	promptOut   io.Writer
	warnOut     io.Writer
	beforeWrite func() error
	tokenWarned bool
	costWarned  bool
}

func newTurnUsageGuardrail(
	warnTokens int,
	warnCostUSD float64,
	prices map[string]*config.ModelPrice,
	interactive bool,
	src lineSource,
	promptOut io.Writer,
	warnOut io.Writer,
	beforeWrite func() error,
) *turnUsageGuardrail {
	if warnTokens <= 0 && warnCostUSD <= 0 {
		return nil
	}
	return &turnUsageGuardrail{
		tokenStep:   warnTokens,
		costStep:    warnCostUSD,
		nextTokens:  warnTokens,
		nextCostUSD: warnCostUSD,
		prices:      prices,
		interactive: interactive && src != nil,
		src:         src,
		promptOut:   promptOut,
		warnOut:     warnOut,
		beforeWrite: beforeWrite,
	}
}

// Check implements the OnBeforeNextCall callback contract (#946).
func (g *turnUsageGuardrail) Check(ctx context.Context, ev agent.BeforeNextCallEvent) (agent.BeforeNextCallDecision, error) {
	if g == nil || (g.nextTokens <= 0 && g.nextCostUSD <= 0) {
		return agent.BeforeNextCallDecision{Action: agent.BeforeNextCallContinue}, nil
	}
	tokens, pricedCost, hasPriced := evaluateTurnGuardrailUsage(ev, g.prices)
	tokenCrossed := g.nextTokens > 0 && tokens >= g.nextTokens
	costCrossed := g.nextCostUSD > 0 && hasPriced && pricedCost >= g.nextCostUSD
	if !tokenCrossed && !costCrossed {
		return agent.BeforeNextCallDecision{Action: agent.BeforeNextCallContinue}, nil
	}

	if !g.interactive {
		// Headless -p and piped REPL: emit one advisory stderr warning per
		// threshold and continue without blocking or aborting.
		if tokenCrossed && !g.tokenWarned {
			g.tokenWarned = true
			g.nextTokens = 0
			if g.warnOut != nil {
				_, _ = fmt.Fprintf(g.warnOut, "warning: turn reached %s tokens (soft limit %s); continuing\n",
					formatCompactTokens(tokens), formatCompactTokens(g.tokenStep))
			}
		}
		if costCrossed && !g.costWarned {
			g.costWarned = true
			g.nextCostUSD = 0
			if g.warnOut != nil {
				_, _ = fmt.Fprintf(g.warnOut, "warning: turn reached ~%s estimated cost (soft limit %s); continuing\n",
					formatUSD(pricedCost), formatUSD(g.costStep))
			}
		}
		return agent.BeforeNextCallDecision{Action: agent.BeforeNextCallContinue}, nil
	}

	if g.beforeWrite != nil {
		if err := g.beforeWrite(); err != nil {
			return agent.BeforeNextCallDecision{}, questionNotShown(err)
		}
	}
	prompt := formatGuardrailPrompt(tokenCrossed, costCrossed, tokens, g.nextTokens, pricedCost, g.nextCostUSD)
	line, ok, err := g.src.ReadAnswer(ctx, prompt)
	if errors.Is(err, errInterrupted) {
		_, _ = fmt.Fprintln(g.promptOut)
		return agent.BeforeNextCallDecision{}, context.Canceled
	}
	if err != nil {
		_, _ = fmt.Fprintln(g.promptOut)
		return agent.BeforeNextCallDecision{}, err
	}
	if !ok {
		_, _ = fmt.Fprintln(g.promptOut)
		return agent.BeforeNextCallDecision{Action: agent.BeforeNextCallStop}, nil
	}
	switch strings.ToLower(strings.TrimSpace(line)) {
	case "y", "yes":
		if tokenCrossed && g.tokenStep > 0 {
			if g.tokenStep > math.MaxInt-g.nextTokens {
				g.nextTokens = math.MaxInt
			} else {
				g.nextTokens += g.tokenStep
			}
		}
		if costCrossed && g.costStep > 0 {
			g.nextCostUSD += g.costStep
		}
		return agent.BeforeNextCallDecision{Action: agent.BeforeNextCallContinue}, nil
	default:
		return agent.BeforeNextCallDecision{Action: agent.BeforeNextCallStop}, nil
	}
}

func formatGuardrailPrompt(tokenCrossed, costCrossed bool, tokens, tokenLimit int, cost, costLimit float64) string {
	switch {
	case tokenCrossed && costCrossed:
		return fmt.Sprintf("Turn reached %s tokens and ~%s estimated cost (limits %s / %s) — continue? [y/N] ",
			formatCompactTokens(tokens), formatUSD(cost), formatCompactTokens(tokenLimit), formatUSD(costLimit))
	case tokenCrossed:
		return fmt.Sprintf("Turn reached %s tokens (limit %s) — continue? [y/N] ",
			formatCompactTokens(tokens), formatCompactTokens(tokenLimit))
	default:
		return fmt.Sprintf("Turn reached ~%s estimated cost (limit %s) — continue? [y/N] ",
			formatUSD(cost), formatUSD(costLimit))
	}
}

func formatUSD(v float64) string {
	if v > 0 && v < 0.01 {
		return fmt.Sprintf("$%.4f", v)
	}
	return fmt.Sprintf("$%.2f", v)
}
