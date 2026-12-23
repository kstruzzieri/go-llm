package main

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/kstruzzieri/go-llm/agent"
	"github.com/kstruzzieri/go-llm/fingerprint"
	"github.com/kstruzzieri/go-llm/provider"
)

type inputCeilingSource string

const (
	inputCeilingExplicit     inputCeilingSource = "explicit"
	inputCeilingChainMinimum inputCeilingSource = "chain minimum"
	inputCeilingDefault      inputCeilingSource = "default"
	// inputCeilingPending is an interactive session's ceiling before its
	// deferred preflight has read the model's context window (#946).
	inputCeilingPending inputCeilingSource = "pending"
)

type inputCeilingResolution struct {
	ceiling      int
	source       inputCeilingSource
	fallbackFrom string // the chain entries that put the default ceiling in, comma-separated
	// The default ceiling's cause: why the default binds, the entries that put
	// it in (unjoined), whether another eligible model has a usable window,
	// and whether -output-reserve was passed.
	fallbackReason    fallbackReason
	fallbackSelectors []string // resolved models without a usable window
	failedLookups     []string // selectors whose profiles could not be read
	hasUsableWindow   bool     // another eligible candidate in the chain/recommendation has a usable window
	explicitReserve   bool
}

// fallbackReason is why the default input ceiling binds.
type fallbackReason uint8

const (
	fallbackNamed     fallbackReason = iota // configured entries have unknown windows or failed lookup
	fallbackRecommend                       // recommendation candidates have unknown windows
	fallbackReserve                         // the output reserve consumes every known window
)

// problem is the startup needs-attention entry for a default input ceiling,
// its repair named from rf.
func (r inputCeilingResolution) problem(rf repairFacts) attentionEntry {
	head := fmt.Sprintf("the input ceiling defaulted to %d tokens: ", r.ceiling)
	e := attentionEntry{
		consequence: "Golem starts, but the router refuses models without a known context_window; goals on this route will be refused.",
		fix:         parts("choose a model with a known context window, or configure a role with ", keep("context_window"), " and select it"),
	}
	switch {
	case r.fallbackReason == fallbackRecommend:
		if r.hasUsableWindow {
			e.headline = parts(head, "some recommended models have no known ", keep("context_window"))
			e.consequence = fmt.Sprintf("Golem starts capped at %d tokens; recommended models with a known context_window can route, and the router refuses any model without one.", r.ceiling)
		} else {
			e.headline = parts(head, "no recommended model has a known ", keep("context_window"))
		}
	case r.fallbackReason == fallbackReserve:
		// Raising -input-ceiling cannot make these models routable.
		e.headline = parts(head + "the output reserve uses every model's whole context window")
		e.consequence = "Golem starts, but goals on this route are refused until the reserve or the models change."
		e.fix = parts("use models with larger context windows, or set a smaller ", keep("-output-reserve"))
		if r.explicitReserve {
			e.fix = parts("lower ", keep("-output-reserve"), ", or use models with larger context windows")
		}
	case len(r.fallbackSelectors) == 0 && len(r.failedLookups) == 0:
		e.headline = parts(head, "no eligible model has a known ", keep("context_window"))
	default:
		e.headline = parts(head)
		if len(r.fallbackSelectors) > 0 {
			sels := selectorParts(r.fallbackSelectors)
			e.headline = parts(e.headline, "no ", keep("context_window"), " known for ", sels)
			if rf.edits() {
				e.fix = parts(`set "context_window" for `, sels, " in ", cleanPart(rf.configPath))
			}
		}
		if len(r.failedLookups) > 0 {
			sels := selectorParts(r.failedLookups)
			if len(r.fallbackSelectors) > 0 {
				e.headline = parts(e.headline, ", and ")
				e.fix = parts(e.fix, ", and ")
			} else {
				e.fix = nil
			}
			e.headline = parts(e.headline, "the context size could not be read because the model lookup failed for ", sels)
			e.fix = parts(e.fix, "fix the model lookup for ", sels, ", then restart golem")
		}
		switch {
		case r.hasUsableWindow:
			e.consequence = fmt.Sprintf("Golem starts capped at %d tokens; models with a known context_window can route, and the router refuses any model without one.", r.ceiling)
		case len(r.fallbackSelectors) == 0:
			e.consequence = "Golem starts, but no eligible model has a known context_window; goals will be refused unless a lookup succeeds with one."
		case len(r.failedLookups) > 0:
			e.consequence = "Golem starts, but no eligible model has a known context_window; the router refuses models without one, so goals on this route will be refused."
		}
	}
	return e
}

func selectorParts(selectors []string) []textPart {
	var out []textPart
	for i, s := range selectors {
		if i > 0 {
			out = append(out, plain(", "))
		}
		out = append(out, cappedNamePart(s))
	}
	return out
}

type toolCallExplainer interface {
	ExplainToolCall(context.Context, provider.ModelKey) (provider.ToolCallExplanation, error)
}

// The eligibility filter reaches ExplainToolCall through a runtime type
// assertion that silently reports "not implemented" on signature drift; pin
// the production registry to it at compile time so drift breaks the build
// instead of quietly disabling every exclusion.
var _ toolCallExplainer = (*provider.ModelRegistry)(nil)

func (r inputCeilingResolution) line() string {
	if r.source == inputCeilingPending {
		// No number: the placeholder budget is not this model's ceiling.
		return "input ceiling: not checked yet; golem reads it from the model before the first goal"
	}
	source := string(r.source)
	if r.source == inputCeilingDefault {
		// Entry names come from models.json, possibly the working directory's:
		// render every name list through rawArgsLine so the result stays one
		// inert display line.
		switch {
		case r.fallbackReason == fallbackReserve:
			source += "; output reserve consumes every known context window; router will refuse goals"
		case r.fallbackReason == fallbackRecommend:
			if r.hasUsableWindow {
				source += "; some recommended models lack context_window; router refuses models without context_window"
			} else {
				source += "; no recommended model has a known context_window; router will refuse goals"
			}
		case len(r.fallbackSelectors) > 0 && len(r.failedLookups) > 0:
			source += "; no context_window for " + rawArgsLine(strings.Join(r.fallbackSelectors, ", ")) +
				", model lookup failed for " + rawArgsLine(strings.Join(r.failedLookups, ", ")) +
				"; router refuses models without context_window"
		case len(r.fallbackSelectors) > 0:
			source += "; no context_window for " + rawArgsLine(strings.Join(r.fallbackSelectors, ", "))
			if r.hasUsableWindow {
				source += "; router refuses models without context_window"
			} else {
				source += "; router will refuse goals"
			}
		case len(r.failedLookups) > 0:
			source += "; model lookup failed for " + rawArgsLine(strings.Join(r.failedLookups, ", "))
			if !r.hasUsableWindow {
				source += "; no usable context_window known"
			}
		case r.fallbackFrom != "":
			source += "; no context_window for " + rawArgsLine(r.fallbackFrom) + "; router refuses models without context_window"
		default:
			source += "; no usable context_window known; router refuses models without context_window"
		}
	}
	return fmt.Sprintf("input ceiling: %d tokens (%s)", r.ceiling, source)
}

// resolveInputCeiling derives the per-turn input ceiling for the chain that
// will actually serve, under the use case it will actually be routed as.
// A refused redirect stops preparation; unavailable metadata uses the default ceiling.
//
// useCase is a parameter rather than a literal because both inputs below are
// use-case dependent, and the router applies the CALLER's use case, not
// "agent": EffectiveContextWindow honors a model's QualityCtxCeiling only for
// quality-sensitive use cases, and DefaultExpectedOutput varies per use case.
// A ceiling derived under one use case and spent under another sizes context
// against a budget the router never applies (#476 D4).
func resolveInputCeiling(ctx context.Context, reg capChecker, chain []string, useCase string, explicit, outputReserve int, canResolveToolCall bool) (inputCeilingResolution, error) {
	if explicit > 0 {
		return inputCeilingResolution{ceiling: explicit, source: inputCeilingExplicit}, nil
	}

	ceiling := 0
	knownMin := 0 // smallest window with real metadata; 0 when none
	usedFallback := false
	reserveConsumed := false // a known window the output reserve used up
	var fallbackFrom, missingWindows, failedLookups []string
	appendName := func(names []string, name string) []string {
		if slices.Contains(names, name) {
			return names
		}
		return append(names, name)
	}
	// entry names the chain entry in the line when it falls back; "" when
	// no single entry is to blame.
	add := func(profile *provider.ModelProfile, entry string, lookupErr error) {
		window := agent.DefaultInputCeiling
		eff := 0
		if profile != nil {
			eff = profile.EffectiveContextWindow(useCase)
		}
		if eff > 0 {
			// Mirror the router's admission budget: it validates input against
			// EffectiveContextWindow(useCase) minus the request's expected
			// output, and a zero -output-reserve leaves ExpectedOutput unset,
			// so the router reserves DefaultExpectedOutput(useCase) implicitly.
			// Without that reserve here, a long session assembles past the
			// router budget and routing fails with ErrBudgetAdaptationRequired
			// instead of compacting. A nonzero -output-reserve is already
			// subtracted on both sides (turnBudget and ExpectedOutput), so the
			// full window is correct then. The guard is the effective window,
			// not ContextWindow: with an unknown served window a configured
			// QualityCtxCeiling is the router's budget for a quality-sensitive
			// use case (#479), so Golem must size against it too.
			window = eff
			reserve := outputReserve
			if reserve <= 0 {
				reserve = provider.DefaultExpectedOutput(useCase)
			}
			if window <= reserve {
				// The router's budget for this model is zero: it can never be
				// admitted, so routing always serves from other chain entries.
				// Letting it set the chain minimum would crush the ceiling for
				// the models that actually carry the session.
				reserveConsumed = true
				return
			}
			if outputReserve <= 0 {
				window -= reserve
			}
			if knownMin == 0 || window < knownMin {
				knownMin = window
			}
		} else {
			usedFallback = true
			if entry != "" {
				fallbackFrom = appendName(fallbackFrom, entry)
				if profile == nil {
					var detail *provider.ModelDetailError
					if errors.As(lookupErr, &detail) && detail.Key.Provider != "" {
						entry = detail.Key.String()
					}
					failedLookups = appendName(failedLookups, entry)
				} else {
					missingWindows = appendName(missingWindows, entry)
				}
			}
		}
		if ceiling == 0 || window < ceiling {
			ceiling = window
		}
	}
	eligible := func(profile *provider.ModelProfile) (bool, error) {
		if profile == nil {
			return true, nil
		}
		if !profile.Caps.Has(agent.ModelCallCapabilities(false)) {
			return false, nil
		}
		if profileToolCapable(profile) {
			return true, nil
		}
		if !canResolveToolCall {
			return false, nil
		}
		explainer, ok := reg.(toolCallExplainer)
		if !ok {
			return true, nil
		}
		explanation, err := explainer.ExplainToolCall(ctx, profile.Key)
		if errors.Is(err, provider.ErrRedirectRefused) {
			return false, provider.ErrRedirectRefused
		}
		if err != nil {
			return true, nil
		}
		if explanation.Source == "explicit" {
			return explanation.Has, nil
		}
		if explanation.Source == "probe" && explanation.Valid {
			return explanation.State == fingerprint.CapProbeYes, nil
		}
		if explanation.Source == "runtime" && !explanation.Has {
			return false, nil // the provider said no, stored or live: routing rejects it
		}
		return true, nil
	}
	addEligible := func(profile *provider.ModelProfile, entry string) error {
		ok, err := eligible(profile)
		if ok {
			add(profile, entry, nil)
		}
		return err
	}

	if reg == nil {
		add(nil, "", nil)
	} else if len(chain) == 0 {
		requiredCaps := agent.ModelCallCapabilities(true)
		if canResolveToolCall {
			requiredCaps &^= provider.CapToolCall
		}
		profiles, err := reg.Recommend(ctx, provider.RecommendOpts{RequiredCaps: requiredCaps})
		if errors.Is(err, provider.ErrRedirectRefused) {
			return inputCeilingResolution{}, provider.ErrRedirectRefused
		}
		if err != nil || len(profiles) == 0 {
			add(nil, "", nil)
		} else {
			for _, profile := range profiles {
				// Recommendation has no configured entry to name.
				if err := addEligible(profile, ""); err != nil {
					return inputCeilingResolution{}, err
				}
			}
		}
	} else {
		for _, selector := range chain {
			var profiles []*provider.ModelProfile
			var err error
			if key, qualified := parseSelector(selector); qualified {
				var profile *provider.ModelProfile
				profile, err = reg.Lookup(ctx, key)
				profiles = []*provider.ModelProfile{profile}
			} else {
				profiles, err = reg.LookupAny(ctx, selector)
			}
			switch {
			case errors.Is(err, provider.ErrRedirectRefused):
				return inputCeilingResolution{}, provider.ErrRedirectRefused
			case errors.Is(err, provider.ErrModelNotFound):
				// The provider answered and does not list it, so routing
				// cannot pick it while that stays true: like a window the
				// reserve consumes, it must not set the chain minimum (#856).
				// Any other lookup error keeps the safe default below, since
				// an unreachable provider may come back mid-session.
			case err != nil || len(profiles) == 0:
				add(nil, selector, err)
			default:
				for _, profile := range profiles {
					entry := selector
					if profile != nil {
						entry = profile.Key.String()
					}
					if err := addEligible(profile, entry); err != nil {
						return inputCeilingResolution{}, err
					}
				}
			}
		}
	}
	nothingAdmitted := ceiling == 0
	if nothingAdmitted {
		add(nil, "", nil)
	}

	// The default ceiling is the reason only when it binds: a known window at
	// or below it sets the ceiling whatever the other entries do, and naming
	// them would point at a fix that cannot raise the budget.
	if usedFallback && (knownMin == 0 || knownMin > agent.DefaultInputCeiling) {
		res := inputCeilingResolution{
			ceiling:           ceiling,
			source:            inputCeilingDefault,
			fallbackFrom:      strings.Join(fallbackFrom, ", "),
			fallbackSelectors: missingWindows,
			failedLookups:     failedLookups,
			hasUsableWindow:   knownMin > 0,
			explicitReserve:   outputReserve > 0,
		}
		switch {
		case len(fallbackFrom) > 0: // named entries are the fix, whatever else applies
		case nothingAdmitted && reserveConsumed:
			res.fallbackReason = fallbackReserve
		case len(chain) == 0:
			res.fallbackReason = fallbackRecommend
		}
		return res, nil
	}
	return inputCeilingResolution{ceiling: ceiling, source: inputCeilingChainMinimum}, nil
}
