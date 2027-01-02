package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"time"
	"unicode/utf8"

	"github.com/kstruzzieri/go-llm/agent/internal/plancleanup"
	"github.com/kstruzzieri/go-llm/provider"
)

// runToolCalls routes a batch to the parallel path when every call is read-only
// and independent (canRunParallel); otherwise to the serial path. Single-call
// batches always go serial (no benefit, zero behavior change).
//
// It also owns the post-batch policy (#347). The hook lives HERE, at the shared
// boundary, rather than at the bottom of the serial runner: mutating batches
// are serial today only because parallelSafe demands a strictly-Read effect and
// canRunParallel rejects planning tools, and write effect and planning
// capability are separate concepts.
func (o *Orchestrator) runToolCalls(ctx context.Context, res *Result, state *State,
	reg *toolRegistry, calls []provider.ToolCall, approver Approver, obs Observer, step int,
	gov *restraintGovernor, ic *interceptorRun, verifier Verifier) error {

	b := newBatch()
	assistantIndex := len(state.Messages) - 1
	var err error
	if len(calls) >= 2 && canRunParallel(reg, calls) && gov.parallelUncapped(calls) {
		err = o.runToolCallsParallel(ctx, res, state, reg, calls, approver, obs, step, gov, &b, ic)
	} else {
		err = o.runToolCallsSerial(ctx, res, state, reg, calls, approver, obs, step, gov, &b, ic)
	}
	if err == nil && runBudgetStopped(ctx) {
		err = errRunBudgetExhausted // a nested run spent the allowance during this batch
	}
	if errors.Is(err, errRunBudgetExhausted) {
		if cerr := ctx.Err(); cerr != nil {
			return cerr // cancellation takes precedence over a budget stop only
		}
		// Retain completed observations, but remove unexecuted calls from the
		// assistant message so the returned transcript has no dangling calls.
		msg := &state.Messages[assistantIndex]
		kept := make([]provider.ToolCall, 0, len(b.completed))
		for _, index := range b.completed {
			kept = append(kept, msg.ToolCalls[index])
		}
		msg.ToolCalls = kept
		if len(kept) == 0 && msg.Content == "" {
			state.Messages = state.Messages[:assistantIndex]
		}
		if res.StopReason == Completed {
			res.StopReason = BudgetReached // keep a governor stop recorded by this batch
		}
		// Like a governor stop, the run ends here, so verification is skipped.
		return nil
	}
	if err != nil {
		return err
	}
	if res.StopReason != Completed {
		// The governor tripped mid-batch: the run is stopping and the model
		// gets no further turn, so the observation would never be read.
		return nil
	}
	return verifyBatch(ctx, state, approver, &b, obs, step, ic, verifier)
}

func (o *Orchestrator) runToolCallsSerial(ctx context.Context, res *Result, state *State,
	reg *toolRegistry, calls []provider.ToolCall, approver Approver, obs Observer, step int,
	gov *restraintGovernor, b *batch, ic *interceptorRun) error {

	for i, call := range calls {
		res.Events = append(res.Events, EventRecord{Step: step, Kind: "tool_call"})
		out, effect, rec, inspectResult, startedAt, err := o.dispatch(ctx, reg, call, approver, obs, step, gov, ic)
		if err != nil {
			if errors.Is(err, errRunBudgetExhausted) {
				res.Events = res.Events[:len(res.Events)-1] // budget refused this call before invocation
			}
			appendInvokedToolCallRecord(res, step, rec, out.RouteOutcome)
			return err // hard abort: preserve post-Invoke metadata, but publish no observation or OnToolResult
		}
		stop, err := o.recordResultWithStart(ctx, res, state, obs, gov, step, call, effect, rec, out, inspectResult, startedAt, b, ic)
		if err != nil {
			return err
		}
		b.completed = append(b.completed, i)
		if stop {
			return nil
		}
	}
	return nil
}

// recordResult appends one completed tool call's record, result event, optional
// observer callback, state observation, and governor update — the shared tail used
// by BOTH the serial and parallel paths so their model-visible semantics cannot
// drift. `out` is the capped canonical fallback immediately after execution
// (synthetic failures are short and uncapped). The observer sees it before its
// Context is cloned onto State and before mixed assembly, so it is not promised
// byte-identical to the model's later input. It returns stop=true (and sets
// res.StopReason) when the governor trips, or an error to hard-abort the run.
// It is a method so the mixed-assembly flag is read from o.ctxMgr in ONE place:
// a flag threaded from each caller could drift between the two paths. For the
// same reason b (the post-batch policy accumulator, #347) is updated here and
// not in either runner.
func (o *Orchestrator) recordResult(ctx context.Context, res *Result, state *State, obs Observer,
	gov *restraintGovernor, step int, call provider.ToolCall, effect Effect, rec ToolCallRecord,
	out ToolResult, inspectResult bool, b *batch, ic *interceptorRun) (stop bool, err error) {
	return o.recordResultWithStart(ctx, res, state, obs, gov, step, call, effect, rec, out, inspectResult, time.Time{}, b, ic)
}

func (o *Orchestrator) recordResultWithStart(ctx context.Context, res *Result, state *State, obs Observer,
	gov *restraintGovernor, step int, call provider.ToolCall, effect Effect, rec ToolCallRecord,
	out ToolResult, inspectResult bool, startedAt time.Time, b *batch, ic *interceptorRun) (stop bool, err error) {
	provenance := bytes.Clone(out.Provenance)

	if o.ctxMgr.Mixed {
		if err := validateContextSetCardinality(call.ID, out.Context); err != nil {
			appendToolCallRecord(res, step, rec, out.RouteOutcome)
			return false, err
		}
		// #436 spec D6: freeze the set into the canonical copy State will own.
		// The structured payload is deep-copied only when mixed assembly is on:
		// with Mixed off nothing reads it, so cloning would make State retain a
		// guaranteed-dead copy of every alternative for the rest of the run.
		out.Context = out.Context.clone() // clone is nil-safe
	}
	out.Attrib = cloneAttrib(out.Attrib)
	outputCap := effect.OutputCap
	// #436 spec D7: inspect tool-authored and model-derived observations at
	// ingress, BEFORE the observer, State, the batch policy and the governor.
	// Fixed orchestrator-authored outcomes (bad JSON, denial, blocked call) carry
	// no uncontrolled content and skip the hook. Alternatives are model-visible
	// only under mixed assembly, so legacy runs inspect the fallback alone.
	if rec.Invoked || inspectResult {
		msg := InspectedMessage{
			StateIndex: len(state.Messages), Role: "tool", Origin: out.Origin,
			ToolName: call.Function.Name, ToolCallID: call.ID, Content: out.Content,
			ChildScopeDenials: out.ChildScopeDenials,
		}
		if o.ctxMgr.Mixed {
			msg.Alternatives = alternativesOf(out.Context)
		}
		tags, block, _, err := ic.inspectObservation(ctx, obs, step, msg)
		if err != nil {
			var blocked *BlockedError
			if errors.As(err, &blocked) {
				rec.IsError, rec.Blocked = true, true
			}
			appendToolCallRecord(res, step, rec, out.RouteOutcome)
			return false, err
		}
		if block != nil {
			out = ToolResult{IsError: true, Content: blockedResultContent(*block), Origin: out.Origin, RouteOutcome: out.RouteOutcome}
			rec.IsError, rec.Blocked = true, true
		} else if len(tags) > 0 {
			var args json.RawMessage
			if rec.Invoked && !out.IsError {
				args = call.Function.Arguments
			}
			exposureFrom(ctx).admitWorkspace(tags, call.Function.Name, args)
			outputCap = addSaturating(outputCap, annotateResult(&out, tags, o.ctxMgr.Mixed))
		}
	}

	// #582: a result the model will see admits its origin. Fixed
	// orchestrator text (denial, malformed arguments) and blocked
	// observations carry no outside content and admit nothing.
	if (rec.Invoked || inspectResult) && !rec.Blocked {
		exposureFrom(ctx).admit(out.Origin, call.Function.Name)
	}
	if !rec.Blocked {
		rec.Provenance = provenance
	}
	appendToolCallRecord(res, step, rec, out.RouteOutcome)
	if tro, ok := obs.(ToolResultObserver); ok {
		// The observer gets its own copy of the final result. The set is cloned
		// only under mixed assembly, where State owns the canonical clone; in
		// legacy mode nothing reads the set, the cardinality guard did not run,
		// and a deep copy would let an untrusted tool make this path
		// arbitrarily expensive.
		published := out
		published.ChildScopeDenials = slices.Clone(out.ChildScopeDenials)
		published.Provenance = bytes.Clone(rec.Provenance)
		published.Attrib = cloneAttrib(out.Attrib)
		published.RouteOutcome = cloneRouteOutcome(out.RouteOutcome)
		if o.ctxMgr.Mixed {
			published.Context = out.Context.clone()
		}
		if err := tro.OnToolResult(ctx, ToolResultEvent{
			Step: step, Call: cloneToolCall(call), Effect: cloneEffect(effect), Result: published,
			Denied: rec.Denied, Invoked: rec.Invoked, Latency: rec.Latency,
			AutoApproved: rec.AutoApproved, ApprovalMode: rec.ApprovalMode, Blocked: rec.Blocked, StartedAt: startedAt,
		}); err != nil {
			return false, err
		}
	}
	msg := toolObservation(call, out)
	msg.OutputCap = outputCap
	if o.ctxMgr.Mixed {
		msg.Context = out.Context // the canonical clone; State owns it now
	}
	state.Messages = append(state.Messages, msg)
	b.note(state, call, rec, out)
	gov.observe(call, out)
	if sr, tripped := gov.stopReason(); tripped {
		res.StopReason = sr
		return true, nil
	}
	return false, nil
}

func appendToolCallRecord(res *Result, step int, rec ToolCallRecord, routeOutcome *provider.RouteOutcome) {
	rec.RouteOutcome = routeOutcome
	res.ToolCalls = append(res.ToolCalls, rec)
	res.Events = append(res.Events, EventRecord{Step: step, Kind: "tool_result"})
}

func appendInvokedToolCallRecord(res *Result, step int, rec ToolCallRecord, routeOutcome *provider.RouteOutcome) {
	if rec.Invoked {
		appendToolCallRecord(res, step, rec, routeOutcome)
	}
}

// preparedCall is the outcome of the serial, observer/approval phase of one tool
// call. When prepareCall returns a nil error, exactly one of two states holds:
//   - result != nil: a synthetic outcome (unknown tool / bad JSON / interceptor
//     block / plan failure / approval denied / invocation budget exhausted). The
//     caller must NOT Invoke; use result directly.
//   - result == nil: tool and effect are populated; the caller runs invokeCall.
type preparedCall struct {
	call      provider.ToolCall
	tool      Tool
	effect    Effect
	rec       ToolCallRecord
	result    *ToolResult
	callScope string
	// inspectResult marks a non-invoked diagnostic that includes model- or
	// tool-derived text rather than a fixed orchestrator message.
	inspectResult bool
}

// prepareCall runs everything that must stay on the main goroutine and in loop
// order: lookup, JSON validation, the interceptor gate, per-call effect/Plan,
// approval, and OnToolCall. It NEVER appends EventRecords (callers own event
// ordering) and NEVER Invokes. A non-nil error is a hard abort (ctx cancel /
// approver failure / observer error / interceptor abort); p.rec is still
// returned so the caller can record it.
func (o *Orchestrator) prepareCall(ctx context.Context, reg *toolRegistry, call provider.ToolCall,
	approver Approver, obs Observer, step int, gov *restraintGovernor, ic *interceptorRun) (preparedCall, error) {
	if err := checkRunBudget(ctx); err != nil {
		return preparedCall{}, err
	}

	// #436 spec D6: one canonical copy for inspection and invocation. Every
	// callback below (Plan, approver, OnToolCall) receives its own clone, so
	// nothing can change the bytes between inspection and Invoke.
	call = cloneToolCall(call)
	name := call.Function.Name
	p := preparedCall{call: call, rec: ToolCallRecord{Step: step, Name: name}}

	tool, ok := reg.lookup(name)
	if !ok {
		p.rec.IsError = true
		p.result = &ToolResult{IsError: true, Content: "unknown tool: " + name, Origin: OriginModel}
		p.inspectResult = true
		return p, nil
	}
	if !json.Valid(call.Function.Arguments) {
		p.rec.IsError = true
		p.result = &ToolResult{IsError: true, Content: "malformed tool arguments (not valid JSON)"}
		return p, nil
	}

	// #436: capture the static effect BEFORE the gate so a blocked call still
	// records the effect it was dispatched under, as a denial does, then
	// inspect in this single serial prepare phase shared by both dispatch
	// paths, BEFORE Plan and approval: a blocked call never plans, never
	// prompts, and never invokes.
	p.effect = normalizeEffect(tool.Effect())
	blockedCall, err := ic.inspectToolCall(ctx, obs, step, call, p.effect)
	if err != nil {
		return p, err
	}
	if blockedCall != nil {
		p.rec.IsError, p.rec.Blocked = true, true
		p.result = blockedCall
		return p, nil
	}

	effect := tool.Effect()
	var preview, approvalKey string
	var prefixGrant, fileGrant *ApprovalCandidate
	if pt, ok := tool.(PlanningTool); ok {
		plan, err := pt.Plan(ctx, cloneToolCall(call).Function.Arguments)
		if err != nil {
			p.rec.IsError = true
			p.result = &ToolResult{IsError: true, Content: "plan failed: " + err.Error(), Origin: staticOrigin(tool)}
			p.inspectResult = true
			return p, nil
		}
		effect, preview, approvalKey = plan.Effect, plan.Preview, plan.ApprovalKey
		prefixGrant = cloneApprovalCandidate(plan.PrefixGrant)
		fileGrant = cloneApprovalCandidate(plan.FileGrant)
	}
	effect = normalizeEffect(effect)
	p.effect = effect // capture now so a denial (which returns before invoke) still carries the effect

	// #584: while approvals are suspended, a call that would skip approval
	// is raised to it unless it is plain Read or exempt by name. Checked
	// after Plan, so a per-call effect cannot lower it.
	if needsApproval(effect.Approval, effect.Class) || (ApprovalsSuspended(ctx) && effect.Class != Read && !strictExempt(ctx, name)) {
		d, err := approve(ctx, approver, cloneToolCall(call), preview, approvalKey, prefixGrant, fileGrant, ic.snapshot())
		if err != nil {
			return p, err // ctx cancel / approver failure propagates
		}
		if !d.Approved {
			p.rec.IsError, p.rec.Denied = true, true
			p.result = &ToolResult{IsError: true, Content: "tool call denied by approver"}
			return p, nil
		}
		p.rec.AutoApproved = d.ViaGrant
		if !d.ViaGrant {
			p.rec.ApprovalMode = d.ViaMode
		}
	}
	if limit, ok := gov.reserveInvocation(name); !ok {
		p.rec.IsError = true
		p.result = &ToolResult{IsError: true, Content: fmt.Sprintf("tool invocation budget reached for %s (%d per run)", name, limit)}
		return p, nil
	}

	if err := obs.OnToolCall(ctx, ToolCallEvent{Step: step, Call: cloneToolCall(call), Effect: cloneEffect(effect), Preview: preview}); err != nil {
		return p, err
	}

	p.tool = tool
	return p, nil
}

// invokeCall runs the tool body: per-call timeout, Invoke, output cap. Any tool
// error (including the per-call timeout) becomes a model-visible IsError result.
// A non-nil error means the run's cancellation or budget prevented invocation.
// Callers also check parent cancellation after an admitted invocation returns.
func (o *Orchestrator) invokeCall(ctx context.Context, tool Tool, effect Effect, args json.RawMessage) (ToolResult, error) {
	if err := checkRunBudget(ctx); err != nil {
		return ToolResult{}, err
	}
	cctx, cancel := context.WithTimeout(ctx, effect.Timeout)
	defer cancel()
	out, err := tool.Invoke(cctx, args)
	if err != nil {
		return ToolResult{IsError: true, Content: err.Error(), Origin: staticOrigin(tool)}, nil
	}
	out.ChildScopeDenials = slices.Clone(out.ChildScopeDenials)
	out = capOutput(out, effect.OutputCap)
	// #436 spec D4: an unset per-invocation origin defers to the static
	// declaration; a set but invalid one is unknown provenance, never the
	// declaration (a tool emitting garbage earns no trust). A per-invocation
	// value may only move toward LESS trust: a tool declared foreign or
	// undeclared cannot promote its own output into the tagged class.
	static := staticOrigin(tool)
	switch {
	case out.Origin == OriginUnknown:
		out.Origin = static
	case !trusted(static) && trusted(normalizeOrigin(out.Origin)):
		out.Origin = static
	default:
		out.Origin = normalizeOrigin(out.Origin)
	}
	return out, nil
}

// dispatch is the serial composition: prepare on the main goroutine, then invoke.
// A cancelled PARENT context after invoke is a hard abort (distinct from a tool's
// own per-call timeout, which stays a model-visible IsError observation).
func (o *Orchestrator) dispatch(ctx context.Context, reg *toolRegistry, call provider.ToolCall,
	approver Approver, obs Observer, step int, gov *restraintGovernor, ic *interceptorRun) (ToolResult, Effect, ToolCallRecord, bool, time.Time, error) {

	callCtx, _ := withToolCallScope(ctx)
	// Planning tools always dispatch serially. Release their pending plans on
	// every exit, even when approval, the budget or an observer prevents Invoke.
	callCtx, cleanup := plancleanup.With(callCtx)
	defer cleanup()
	p, err := o.prepareCall(callCtx, reg, call, approver, obs, step, gov, ic)
	if err != nil {
		return ToolResult{}, p.effect, p.rec, p.inspectResult, time.Time{}, err
	}
	if p.result != nil {
		return *p.result, p.effect, p.rec, p.inspectResult, o.now(), nil
	}
	start := o.now()
	out, err := o.invokeCall(callCtx, p.tool, p.effect, p.call.Function.Arguments) // the canonical, inspected bytes
	if err != nil {
		return out, p.effect, p.rec, false, start, err
	}
	p.rec.Invoked = true
	p.rec.Latency = o.now().Sub(start)
	p.rec.IsError = out.IsError
	if ctx.Err() != nil {
		return out, p.effect, p.rec, false, start, ctx.Err() // parent cancelled -> hard abort
	}
	return out, p.effect, p.rec, false, start, nil
}

// cloneApprovalCandidate returns a fresh copy of c, or nil when c is nil or
// carries an empty Key (structurally ungrantable).
func cloneApprovalCandidate(c *ApprovalCandidate) *ApprovalCandidate {
	if c == nil || c.Key == "" {
		return nil
	}
	return &ApprovalCandidate{Key: c.Key, Label: c.Label}
}

// sanitizeApprovalCandidate returns a fresh copy of c with Label passed
// through SanitizePreview and Key unchanged, or nil when c is nil or carries
// an empty Key.
func sanitizeApprovalCandidate(c *ApprovalCandidate) *ApprovalCandidate {
	if c == nil || c.Key == "" {
		return nil
	}
	return &ApprovalCandidate{
		Key:   c.Key,
		Label: SanitizePreview(c.Label),
	}
}

// approve applies the fail-safe: a nil approver denies any call that reaches it
// (read-only tools never reach it because needsApproval is false for them).
// An empty ApprovalKey suppresses every alternative grant candidate
// (PrefixGrant and FileGrant alike, ADR 0006 §3b). A FileApprover receives an
// exact-file ApprovalCandidate; a PrefixApprover receives an optional
// prefix-scoped ApprovalCandidate alongside the exact ApprovalKey and
// cumulative RiskReport (ADR 0004); a RiskApprover receives the run's
// cumulative RiskReport snapshot (#436); a KeyedApprover receives the plan's
// structural ApprovalKey and returns the full decision; a plain Approver keeps
// its existing signature, its bare bool lifted into a decision with no grant
// provenance. The preview and any candidate Label are display data: every tier
// receives SanitizePreview (#387), so an embedded approver sees the same inert
// text as the CLI. The keys, the call and the planned arguments pass through
// byte-identical.
func approve(ctx context.Context, approver Approver, call provider.ToolCall, preview, approvalKey string, prefixGrant, fileGrant *ApprovalCandidate, risk RiskReport) (ApprovalDecision, error) {
	if approver == nil {
		return ApprovalDecision{}, nil
	}
	preview = SanitizePreview(preview)
	var prefixCandidate, fileCandidate *ApprovalCandidate
	if approvalKey != "" {
		prefixCandidate = sanitizeApprovalCandidate(prefixGrant)
		fileCandidate = sanitizeApprovalCandidate(fileGrant)
	}
	if fileCandidate != nil {
		if fa, ok := approver.(FileApprover); ok {
			return fa.ApproveWithFile(ctx, call, preview, approvalKey, fileCandidate, risk)
		}
	}
	if prefixCandidate != nil {
		if pa, ok := approver.(PrefixApprover); ok {
			return pa.ApproveWithPrefix(ctx, call, preview, approvalKey, prefixCandidate, risk)
		}
	}
	if pa, ok := approver.(PrefixApprover); ok {
		return pa.ApproveWithPrefix(ctx, call, preview, approvalKey, nil, risk)
	}
	if fa, ok := approver.(FileApprover); ok {
		return fa.ApproveWithFile(ctx, call, preview, approvalKey, nil, risk)
	}
	if ra, ok := approver.(RiskApprover); ok {
		return ra.ApproveWithRisk(ctx, call, preview, approvalKey, risk)
	}
	if ka, ok := approver.(KeyedApprover); ok {
		return ka.ApproveKeyed(ctx, call, preview, approvalKey)
	}
	ok, err := approver.Approve(ctx, call, preview)
	return ApprovalDecision{Approved: ok}, err
}

func capOutput(r ToolResult, limit int) ToolResult {
	if limit > 0 && len(r.Content) > limit {
		end := limit
		// back up to a UTF-8 rune boundary so we never emit a split rune
		for end > 0 && !utf8.RuneStart(r.Content[end]) {
			end--
		}
		r.Content = r.Content[:end]
		r.Truncated = true
	}
	return r
}

func toolObservation(call provider.ToolCall, r ToolResult) Message {
	return Message{
		ChatMessage: provider.ChatMessage{
			Role:       "tool",
			Content:    r.Content,
			ToolName:   call.Function.Name,
			ToolCallID: call.ID,
		},
		Segment: Elastic,
		Attrib:  r.Attrib,
	}
}
