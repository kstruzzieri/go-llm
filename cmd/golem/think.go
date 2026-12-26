package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"

	"github.com/kstruzzieri/go-llm/provider"
)

func handleThink(ctx context.Context, out io.Writer, sess *replSession, fields []string) {
	if len(fields) == 1 {
		if sess.runtime == nil {
			_, _ = fmt.Fprintln(out, "think: runtime unavailable")
			return
		}
		_, _ = fmt.Fprintln(out, formatThinkOptions(sess.runtime.ModelOptions()))
		return
	}
	if len(fields) != 2 {
		_, _ = fmt.Fprintln(out, "usage: /think [off|on|low|medium|high|default]")
		return
	}
	value := strings.ToLower(fields[1])
	switch value {
	case "off", "on", "low", "medium", "high", "default":
	default:
		_, _ = fmt.Fprintln(out, "usage: /think [off|on|low|medium|high|default]")
		return
	}
	if sess.runtime == nil {
		_, _ = fmt.Fprintln(out, "think: runtime unavailable")
		return
	}
	if err := ctx.Err(); err != nil {
		_, _ = fmt.Fprintln(out, "think: "+describeFailure(err).line("the thinking setting was not changed"))
		return
	}
	opCtx, cancel := interruptContext(ctx, sess.interrupts)
	defer cancel()
	resolveValue := value
	if value == "default" {
		resolveValue = ""
	} else {
		endTurn, gateErr := sess.turnGate.BeginTurn(opCtx)
		if gateErr != nil {
			_, _ = fmt.Fprintln(out, "think: "+describeFailure(gateErr).line("the thinking setting was not changed"))
			return
		}
		defer endTurn()
		if err := sess.ensurePreflight(opCtx, out); err != nil {
			reportLazyPreflightError(opCtx, out, sess, err)
			return
		}
		if sess.thinkModels == nil {
			_, _ = fmt.Fprintln(out, "think: model configuration unavailable")
			return
		}
	}
	resolved, ignored, err := resolveThinkOptions(opCtx, sess.thinkModels, sess.selection.chain, resolveValue)
	if err := opCtx.Err(); err != nil {
		_, _ = fmt.Fprintln(out, "think: "+describeFailure(err).line("the thinking setting was not changed"))
		return
	}
	if err != nil {
		_, _ = fmt.Fprintln(out, "think: "+redirectRefusedText)
		return
	}
	if ignored != nil {
		_, _ = fmt.Fprintln(out, ignored.notice())
		return
	}
	current := sess.runtime.ModelOptions()
	candidate := applyThinkOptions(current, resolved)
	if sameThinkOptions(current, candidate) {
		_, _ = fmt.Fprintln(out, formatThinkOptions(candidate))
		return
	}
	if err := ctx.Err(); err != nil {
		_, _ = fmt.Fprintln(out, "think: "+describeFailure(err).line("the thinking setting was not changed"))
		return
	}
	if err := sess.runtime.Replace(sess.baseSystem, sess.tools[sess.readToolCount:], candidate); err != nil {
		_, _ = fmt.Fprintln(out, "think: "+describeFailure(err).line("the thinking setting could not be applied"))
		return
	}
	_, _ = fmt.Fprintln(out, formatThinkOptions(candidate))
}

func sameThinkOptions(a, b provider.ModelOptions) bool {
	if a.ThinkEffort != b.ThinkEffort || (a.Think == nil) != (b.Think == nil) {
		return false
	}
	return a.Think == nil || *a.Think == *b.Think
}

func formatThinkOptions(opts provider.ModelOptions) string {
	if opts.Think != nil && !*opts.Think {
		return "think: off"
	}
	if opts.ThinkEffort != "" {
		return "think: " + opts.ThinkEffort
	}
	if opts.Think != nil {
		return "think: on"
	}
	return "think: default (model decides)"
}

// thinkModelOptions maps the validated -think value to per-run model options.
// Empty input returns zero options (model decides; no wire fields sent).
func thinkModelOptions(v string) provider.ModelOptions {
	switch v {
	case "":
		return provider.ModelOptions{}
	case "off":
		off := false
		return provider.ModelOptions{Think: &off}
	case "on":
		on := true
		return provider.ModelOptions{Think: &on}
	default: // low, medium, high — validated at the flag boundary
		on := true
		return provider.ModelOptions{Think: &on, ThinkEffort: v}
	}
}

// thinkFlagValue is the inverse of thinkModelOptions: it maps ACCEPTED model
// options back to the resolver input that would produce them, so a chain
// change can re-gate the thinking state the session actually runs with
// instead of the startup -think flag (#376 M4 step 4). A value the user asked
// for but that was never accepted -- suppressed by an all-ThinkNone chain, or
// simply never set -- leaves no trace in the options, so it can never be
// resurrected here.
//
// The branch order is formatThinkOptions': explicit false outranks an effort
// hint. The two are kept in step by construction rather than by parsing that
// function's display string.
func thinkFlagValue(opts provider.ModelOptions) string {
	if opts.Think != nil && !*opts.Think {
		return "off"
	}
	if opts.ThinkEffort != "" {
		return opts.ThinkEffort // an accepted effort: low, medium, or high
	}
	if opts.Think != nil {
		return "on"
	}
	return ""
}

// applyThinkOptions returns current with ONLY the resolved thinking controls
// replaced. Everything else the options carry -- temperature, num_ctx, stop
// sequences -- belongs to the session, not to the thinking gate, so a
// re-resolution must never overwrite it with the gate's zero value.
func applyThinkOptions(current, resolved provider.ModelOptions) provider.ModelOptions {
	current.Think = resolved.Think
	current.ThinkEffort = resolved.ThinkEffort
	return current
}

// thinkIgnored is -think dropped because no model in the chain supports
// thinking. model is the chain head it names, as configured (uncleaned).
type thinkIgnored struct{ model string }

// notice is the one-line text /think and /model set print; "" for nil.
func (t *thinkIgnored) notice() string {
	if t == nil {
		return ""
	}
	return fmt.Sprintf("think: model %s does not support thinking; -think ignored", capCleaned(t.model, rawArgsLine))
}

// problem is the startup needs-attention entry for t.
func (t thinkIgnored) problem() attentionEntry {
	return attentionEntry{
		headline:    parts("-think was ignored: ", cappedNamePart(t.model), " does not support thinking"),
		consequence: "Golem works without thinking.",
		fix:         parts("drop ", keep("-think"), ", or pick a model that supports thinking"),
	}
}

// resolveThinkOptions gates -think on the configured agent chain's effective
// ThinkMode. Empty chain = recommend mode => fail open (selection happens at
// routing). If every resolved configured candidate is ThinkNone => zero
// options + the typed ignore. Refused redirects stop the operation. Mixed
// chains and other lookup failures leave the requested options in place;
// RoutePlan clears wire controls for a selected ThinkNone fallback. Keys off
// ThinkMode, not CapThinking (openai-compat never advertises CapThinking).
// Selector semantics match the tool-capability preflight: provider/model via
// Lookup, bare model via LookupAny.
func resolveThinkOptions(ctx context.Context, src capChecker, chain []string, flagVal string) (provider.ModelOptions, *thinkIgnored, error) {
	if flagVal == "" {
		return provider.ModelOptions{}, nil, nil
	}
	opts := thinkModelOptions(flagVal)
	if len(chain) == 0 {
		return opts, nil, nil
	}
	for _, sel := range chain {
		if key, parsed := parseSelector(sel); parsed {
			p, err := src.Lookup(ctx, key)
			if errors.Is(err, provider.ErrRedirectRefused) {
				return provider.ModelOptions{}, nil, provider.ErrRedirectRefused
			}
			if err != nil || p == nil {
				return opts, nil, nil // fail open: diagnostics must not make startup brittle
			}
			if p.ThinkMode != provider.ThinkNone {
				return opts, nil, nil // mixed chain: routing may select a thinking model
			}
			continue
		}
		// Bare model name: resolve across providers; the candidate counts as
		// ThinkNone only when every matching profile is ThinkNone.
		profs, err := src.LookupAny(ctx, sel)
		if errors.Is(err, provider.ErrRedirectRefused) {
			return provider.ModelOptions{}, nil, provider.ErrRedirectRefused
		}
		if err != nil || len(profs) == 0 {
			return opts, nil, nil // fail open (error or unknown selector)
		}
		for _, p := range profs {
			if p == nil || p.ThinkMode != provider.ThinkNone {
				return opts, nil, nil
			}
		}
	}
	// Every configured candidate resolved and none supports thinking: suppress
	// the options and tell the user once. chain[0] is a ThinkNone example.
	return provider.ModelOptions{}, &thinkIgnored{model: chain[0]}, nil
}
