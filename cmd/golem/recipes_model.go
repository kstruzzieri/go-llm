package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"slices"

	golemruntime "github.com/kstruzzieri/go-llm/golem"
	"github.com/kstruzzieri/go-llm/internal/providerbootstrap"
)

var (
	errRecipeHintRefused  = errors.New("recipe model hint refused")
	errModelRestoreFailed = errors.New("recipe model restoration failed")
)

// recipeHintRefusedError is a refused recipe model hint. Error keeps the
// "recipe model hint refused: <cause>" bytes, and errors.Is and errors.As reach
// both the sentinel and every cause. grantRetained says a new remote grant was
// taken before the refusal, so the REPL prints the retained-grant line after
// the diagnostic.
type recipeHintRefusedError struct {
	err           error
	grantRetained bool
}

func (e *recipeHintRefusedError) Error() string {
	return errRecipeHintRefused.Error() + ": " + e.err.Error()
}
func (e *recipeHintRefusedError) Unwrap() []error { return []error{errRecipeHintRefused, e.err} }

// applyRecipeModelHint returns cleanup only after publishing the complete tuple.
// Pure lookup failure is advisory; every failure after resolution refuses the goal.
func applyRecipeModelHint(ctx context.Context, out io.Writer, sess *replSession, invocation recipeInvocationHint) (func(context.Context) error, error) {
	refused := func(err error, grantRetained bool) (func(context.Context) error, error) {
		return nil, &recipeHintRefusedError{err: err, grantRetained: grantRetained}
	}
	if sess.runtime == nil {
		return refused(errors.New("runtime unavailable"), false)
	}
	sel := sess.selection
	role, arm, key := invocation.hint.Role, "role", invocation.hint.Role
	var route providerbootstrap.PlannedRoute
	var err error
	if invocation.hint.UseCase != "" {
		arm, key = "use_case", invocation.hint.UseCase
	}
	if sel.effective != nil {
		cfg := sel.effective.Config()
		if arm == "use_case" {
			var ok bool
			// Same resolution the router and -goal planning use: an explicit
			// default wins, then the side-task fallback table (planning ->
			// reasoning -> analysis -> agent). Only a use case neither names
			// is advisory.
			role, ok = cfg.RoleForUseCase(key)
			if !ok {
				err = errors.New("use case has no configured default")
			}
		}
		if err == nil {
			route, err = providerbootstrap.PlanRoleRoute(cfg, role, modelSetUseCase)
		}
	} else {
		err = errors.New("no effective configuration")
	}
	if err != nil {
		_, _ = fmt.Fprintf(out, "recipes: %s: model hint %s %s unavailable; using current model\n", gitContextText(invocation.command), arm, quotedField(key))
		return nil, nil
	}
	if !sel.useRecommend && slices.Equal(sel.chain, route.Chain) && sel.useCase == route.UseCase {
		return nil, nil
	}
	// A recipe model override can switch from a remote model onto a contended
	// local host mid-turn: update contention and drain any in-flight background
	// work before prepareModelRoute sends probes (#946).
	sess.recomputeTurnGateContention(route.Chain)
	if derr := sess.turnGate.DrainBackground(ctx); derr != nil {
		sess.recomputeTurnGateContention()
		return refused(derr, false)
	}
	sw, admitted, err := prepareModelRoute(ctx, sess, route, role, selectorRole)
	if err != nil {
		sess.recomputeTurnGateContention()
		return refused(err, admitted)
	}
	saved := modelSwitch{selection: sel, tools: slices.Clone(sess.tools), orch: sess.orch, newOrch: sess.newOrchestrator, options: sess.runtime.ModelOptions(), budget: sess.runtime.Budget()}
	if err := sw.publishRecipeModel(ctx, sess); err != nil {
		sess.recomputeTurnGateContention()
		return refused(err, admitted)
	}
	if sw.thinkNotice != "" {
		_, _ = fmt.Fprintln(out, sw.thinkNotice)
	}
	lead := "recipes: model hint " + displayField(role) + ": "
	if report := renderSwitchOutcomes(responseStyle(sess.stdoutFile, sess.noColor), lead, sw.selection.checkOutcomes, sess.repairFacts(), callerRecipeWarned); report != "" {
		_, _ = fmt.Fprintln(out, report)
	}
	return func(ctx context.Context) error { return saved.publishRecipeModel(ctx, sess) }, nil
}

func (sw modelSwitch) publishRecipeModel(ctx context.Context, sess *replSession) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := sess.runtime.ReplaceConfiguration(ctx, golemruntime.Configuration{
		System: sess.baseSystem, Tools: sw.tools[sess.readToolCount:], ModelOptions: sw.options, Orchestrator: sw.orch, Budget: sw.budget,
	}); err != nil {
		return err
	}
	sess.selection, sess.tools, sess.orch, sess.newOrchestrator = sw.selection, sw.tools, sw.orch, sw.newOrch
	sess.recomputeTurnGateContention()
	return nil
}
