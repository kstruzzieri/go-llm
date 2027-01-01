package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/kstruzzieri/go-llm/agent"
	agenttools "github.com/kstruzzieri/go-llm/agent/tools"
	"github.com/kstruzzieri/go-llm/agentflow"
	"github.com/kstruzzieri/go-llm/provider"
)

// errAgentflowTaskFailed signals a task-mode run that already reported its
// failure on stderr; main exits non-zero without printing a second message.
var errAgentflowTaskFailed = errors.New("agentflow task failed")

// afClient is the driver's view of agentflow (satisfied by *agentflow.Client).
type afClient interface {
	Probe(context.Context) error
	ProbeParallel(context.Context) error
	ProbeWorkflow(context.Context) error
	RecommendWorkflow(context.Context, agentflow.TaskBrief, string, string) (agentflow.WorkflowRecommendation, error)
	ProbeReview(context.Context) error
	Init(context.Context) error
	LockPlan(context.Context, string) error
	MaterializeWorkflowContract(context.Context, agentflow.WorkflowRecommendation) error
	InitExecution(context.Context) error
	Doctor(context.Context) error
	ExplainNextStep(context.Context) (agentflow.NextStepExplanation, error)
	ClaimStep(context.Context, string) (string, error)
	RecordReview(context.Context, string) (agentflow.ReviewRun, error)
	AmendStep(context.Context, string, []string) (string, error)
	AmendCompletedStep(context.Context, string, string) (string, error)
	RunGate(context.Context, string, string, string, []string) error
	FinishStep(context.Context, string, string) error
	CompleteStep(context.Context, string, string) error
	BlockStep(context.Context, string, string, string) error
	VerifyProof(context.Context) error
	FinishRun(context.Context) (string, error)
	RecordFileChange(context.Context, string, string, string) error
	RecordEvidence(context.Context, agentflow.EvidenceEntry) error
	NextAction(context.Context) (agentflow.NextActionState, error)
}

// runStepFunc runs the agent loop for one claimed step. Injected so the state
// machine is testable without a model; production wiring (runAgentflowTask)
// builds the step-scoped Request and calls sess.orch.Run.
type runStepFunc func(ctx context.Context, step agentflow.Step, attempt, goal string) error

// runStoppedError is an agent run that returned without error but stopped
// before completing: agent.Orchestrator.Run reports loop caps only through
// Result.StopReason (#611).
type runStoppedError struct{ reason agent.StopReason }

func (e *runStoppedError) Error() string { return "agent run stopped: " + e.reason.String() }

// unreceiptedEditError is a run the journal aborted because AgentFlow did not
// record an edit the model made. It wins over the run's own error.
type unreceiptedEditError struct{ err error }

func (e *unreceiptedEditError) Error() string {
	return "unreceipted edit aborted the run: " + e.err.Error()
}
func (e *unreceiptedEditError) Unwrap() error { return e.err }

// blockStepTimeout bounds the block-step call that closes a failed attempt
// (#642 A3). ponytail: fixed budget, no flag.
const blockStepTimeout = 30 * time.Second

// gateBlockReason is the one ledger reason for any RunGate error (#642 A2). A
// CommandError only means the CLI exited nonzero, and a gate label can be a
// full argv, so neither the outcome nor the label is recorded.
const gateBlockReason = "golem: gate execution failed"

// stepRunBlockReason is the fixed ledger reason for a failed step run (#642
// A1), checked in this order. Raw error text never reaches the ledger; the
// returned error keeps it.
func stepRunBlockReason(err error) string {
	var fatal *unreceiptedEditError
	var stopped *runStoppedError
	switch {
	case errors.As(err, &fatal):
		return "golem: unreceipted edit aborted the run"
	case errors.As(err, &stopped):
		return "golem: " + stopped.Error()
	case errors.Is(err, context.Canceled):
		return "golem: agent run cancelled"
	case errors.Is(err, agent.ErrContextExhausted):
		return "golem: agent run exhausted its context"
	default:
		return "golem: agent run failed"
	}
}

// recordBlocked closes an open attempt with reason, so recovery runs a new
// attempt instead of settling this one on its gates (#611, #642, #652). It
// returns nil once AgentFlow recorded the block. AgentFlow 1.1 refuses to block
// an attempt that is already closed (an operator's break-glass fail-step, say)
// and appends nothing (agentflow#61), so the refusal is the error. The block
// runs on a fresh bounded context: by now the caller's context may be cancelled
// by an interrupt, a sibling worker's failure, or the journal's fatal-receipt
// cancel.
func recordBlocked(ctx context.Context, af afClient, step, attempt, reason string) error {
	bctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), blockStepTimeout)
	defer cancel()
	if err := af.BlockStep(bctx, step, attempt, reason); err != nil {
		return fmt.Errorf("record blocked attempt: %w", err)
	}
	return nil
}

// blockAttempt closes the attempt a failure ended and returns that failure
// with the block's outcome appended. It never returns nil. A gate that timed
// out needs nothing more: AgentFlow 1.1 supersedes its receipt once a later
// attempt of the step completes (agentflow#60).
func blockAttempt(ctx context.Context, af afClient, step, attempt, reason string, cause error) error {
	inner := fmt.Errorf("step %s attempt %s: %w", step, attempt, cause)
	if berr := recordBlocked(ctx, af, step, attempt, reason); berr != nil {
		return &attemptBlockFailedError{inner: inner, blockErr: berr}
	}
	return &attemptBlockedError{inner: inner}
}

// attemptBlockedError is a failed attempt AgentFlow recorded as blocked: the
// "%w; attempt recorded as blocked" text it replaced, unwrapping to the
// attempt's failure alone. agentflowTaskFailureText renders it (#917).
type attemptBlockedError struct{ inner error }

func (e *attemptBlockedError) Error() string {
	return e.inner.Error() + "; attempt recorded as blocked"
}

func (e *attemptBlockedError) Unwrap() error { return e.inner }

// attemptBlockFailedError is a failed attempt whose block golem could not
// confirm: the "%w; %w" text it replaced, unwrapping to the attempt's failure
// and then the block's. AgentFlow may have recorded the block before it failed
// (agentflow/client.go BlockStep), so neither outcome is claimed.
type attemptBlockFailedError struct{ inner, blockErr error }

func (e *attemptBlockFailedError) Error() string { return e.inner.Error() + "; " + e.blockErr.Error() }

func (e *attemptBlockFailedError) Unwrap() []error { return []error{e.inner, e.blockErr} }

// agentflowUnavailableError marks a failed version gate or capability probe.
// A refused AgentFlow is not asked for recovery advice (#612 R10).
type agentflowUnavailableError struct{ err error }

func (e *agentflowUnavailableError) Error() string { return e.err.Error() }
func (e *agentflowUnavailableError) Unwrap() error { return e.err }

// beforeGatesFunc is a resume-only, read-only safety check invoked after the
// model has recorded file receipts and immediately before any command gate.
// Fresh execution leaves it nil and preserves the existing driver sequence.
type beforeGatesFunc func(ctx context.Context, step agentflow.Step, attempt string) error

// beforeRunFunc is a resume-only read invoked after a claim and before the
// model runs. It returns text appended to the attempt's goal (#774). Fresh
// execution leaves it nil.
type beforeRunFunc func(ctx context.Context, step agentflow.Step, attempt string) (string, error)

type driver struct {
	af              afClient
	root            string
	plan            *agentflow.Plan
	planPath        string
	reviewManifest  string
	taskBrief       agentflow.TaskBrief
	workflowProfile string
	workflowReason  string
	recommendation  agentflow.WorkflowRecommendation
	// approvedRecommendation is the exact route approved and materialized by
	// planning mode. When present, task mode verifies it before constructing the
	// client and must neither recommend nor materialize a replacement.
	approvedRecommendation *agentflow.WorkflowRecommendation
	// preserveWorkflowContract is true for a same-plan -review-manifest round
	// over retained execution history (#679). When set and no planning handoff
	// binds the route, run verifies the complete existing
	// .agent/workflow.contract.json against the candidate recommendation before
	// any AgentFlow mutation and skips re-materialization.
	preserveWorkflowContract bool
	evidence                 []agentflow.EvidenceEntry
	runStep                  runStepFunc
	beforeRun                beforeRunFunc
	beforeGates              beforeGatesFunc
	parallelCohort           func(context.Context) error
	out                      io.Writer
}

// validateFreshWorkerProjection rejects copied worktrees that have begun or
// cannot authoritatively prove execution is still fresh.
func validateFreshWorkerProjection(state agentflow.NextActionState, agentID string) error {
	projection := state.Resumability
	if projection == nil {
		return errors.New("agentflow resumability projection is missing")
	}
	if projection.Contract == nil {
		return errors.New("agentflow resumability contract is missing")
	}
	if !projection.Contract.Locked {
		return errors.New("agentflow resumability contract is not locked")
	}
	if strings.TrimSpace(projection.Contract.PlanSHA256) == "" ||
		strings.TrimSpace(projection.Contract.ExecutionContractSHA256) == "" {
		return errors.New("agentflow resumability contract is missing digests")
	}
	if projection.AgentID != agentID {
		return fmt.Errorf("agentflow resumability agent is %q, want %q", projection.AgentID, agentID)
	}
	if projection.Step == nil || strings.TrimSpace(projection.Step.ID) == "" {
		return errors.New("agentflow resumability step is missing")
	}
	if projection.Step.Completed == nil {
		return errors.New("agentflow resumability step completed state is missing")
	}
	if projection.Step.State != "pending" || *projection.Step.Completed {
		return fmt.Errorf("agentflow resumability step %q has prior execution state %q", projection.Step.ID, projection.Step.State)
	}
	if !projection.HasAttemptField() {
		return errors.New("agentflow resumability attempt is missing")
	}
	if projection.Attempt != nil {
		return fmt.Errorf("agentflow resumability reports present attempt %q", projection.Attempt.ID)
	}
	if !projection.HasDiagnosticsField() {
		return errors.New("agentflow resumability diagnostics are missing")
	}
	if len(projection.Diagnostics) != 0 {
		return errors.New("agentflow resumability reports diagnostics")
	}
	return nil
}

// run drives the P0 sequence and returns the proof-pack path on success.
func (d *driver) run(ctx context.Context) (string, error) {
	if err := d.af.Probe(ctx); err != nil {
		return "", &agentflowUnavailableError{fmt.Errorf("agentflow unavailable: %w", err)}
	}
	if d.parallelCohort != nil {
		if err := d.af.ProbeParallel(ctx); err != nil {
			return "", &agentflowUnavailableError{fmt.Errorf("agentflow parallel runtime unavailable: %w", err)}
		}
	}
	if err := d.af.ProbeWorkflow(ctx); err != nil {
		return "", &agentflowUnavailableError{fmt.Errorf("agentflow workflow routing unavailable: %w", err)}
	}
	var recommendation agentflow.WorkflowRecommendation
	if d.approvedRecommendation != nil {
		recommendation = *d.approvedRecommendation
	} else {
		var err error
		recommendation, err = d.af.RecommendWorkflow(ctx, d.taskBrief, d.workflowProfile, d.workflowReason)
		if err != nil {
			return "", fmt.Errorf("recommend Agentflow workflow: %w", err)
		}
		if d.preserveWorkflowContract {
			if err := verifyPreservedWorkflowContract(d.root, recommendation); err != nil {
				return "", err
			}
		}
	}
	d.recommendation = recommendation
	if d.out != nil {
		_, _ = fmt.Fprintln(d.out, "Agentflow workflow route at task startup")
		_, _ = fmt.Fprint(d.out, renderWorkflowPreview(recommendation))
	}
	if d.reviewManifest != "" {
		if err := d.af.ProbeReview(ctx); err != nil {
			return "", &agentflowUnavailableError{fmt.Errorf("agentflow review unavailable: %w", err)}
		}
	}
	if err := d.af.Init(ctx); err != nil {
		return "", err
	}
	for _, evidence := range d.evidence {
		if err := d.af.RecordEvidence(ctx, evidence); err != nil {
			return "", fmt.Errorf("record evidence %s: %w", evidence.ID, err)
		}
	}
	if err := d.af.LockPlan(ctx, d.planPath); err != nil {
		return "", err // *CommandError carries the structured validation errors
	}
	if d.approvedRecommendation == nil && !d.preserveWorkflowContract {
		if err := d.af.MaterializeWorkflowContract(ctx, recommendation); err != nil {
			return "", fmt.Errorf("materialize Agentflow workflow contract: %w", err)
		}
	}
	if err := d.af.InitExecution(ctx); err != nil {
		return "", err
	}
	if err := d.af.Doctor(ctx); err != nil {
		return "", err
	}
	if d.parallelCohort != nil {
		if err := d.parallelCohort(ctx); err != nil {
			return "", fmt.Errorf("run parallel cohort: %w", err)
		}
	}
	if err := d.runSerialSteps(ctx); err != nil {
		return "", err
	}
	if d.reviewManifest != "" {
		if err := d.runReviewAmendments(ctx); err != nil {
			return "", err
		}
	}
	return d.finishRun(ctx, nil)
}

// finishRun runs AgentFlow's finish-run once next-action reports no step or
// attempt work. Fresh runs and resume reach finish-run only through it, so
// neither can skip the check (#651, #688), and both refuse an exposed
// proof_failing state (#689). Resume also guards its pre-verified proof.
func (d *driver) finishRun(ctx context.Context, proof *resumeProofGuard) (string, error) {
	if err := d.requireNoStepWork(ctx); err != nil {
		return "", err
	}
	if proof != nil {
		if err := proof.checkUnchanged(); err != nil {
			return "", err
		}
	}
	return d.af.FinishRun(ctx)
}

// requireNoStepWork refuses finish-run while AgentFlow still reports step or
// attempt work (#651). next-step --explain stops the serial loop on open
// attempts (#731), but its steps_complete does not decide whether a completed
// step needs amend-step, a writer can open an attempt after the loop, and
// non-strict finish-run does not require completed steps; only next-action's
// run-phase states prove that every step completed and no attempt is open. It
// also refuses proof_failing, which finish-run would overwrite (#689).
func (d *driver) requireNoStepWork(ctx context.Context) error {
	state, err := d.af.NextAction(ctx)
	if err != nil {
		return newIndexRefusal([]string{agentflowProbeSentence(ctx, "golem could not check for step work before finish-run", err)},
			"check step work before finish-run: %w", err)
	}
	switch state.State {
	case "run_unverified", "drift_failing", "proof_missing", "proof_stale", "complete":
		return nil
	case "proof_failing":
		// #689: Golem's own ledger writes leave an older proof proof_stale
		// (AgentFlow reports any hash or mismatch error as stale), so a
		// failing proof here is malformed, from a newer AgentFlow, or failing
		// for reasons Golem did not cause. finish-run would overwrite it.
		return golemText("agentflow reports a failing proof before finish-run; finish-run would replace it, so no proof was built; inspect .agent/proof-pack.json, move it out of the workspace, then run -agentflow-status to see whether -agentflow-resume can build a new proof")
	}
	where := fmt.Sprintf("state %q", state.State)
	if state.StepID != nil {
		where += fmt.Sprintf(" step %q", *state.StepID)
	}
	// Resume's verdict needs more than this state: the owned projection's
	// agent identity and recovery actions (a fresh run's query is unowned) and
	// resume's lease, mutation-safety and timeout checks. So the refusal defers
	// it to -agentflow-status rather than predicting it. The step id is
	// AgentFlow's text, so the human words name the state only (#917).
	return newIndexRefusal([]string{
		"agentflow still reports step work before finish-run (" + agentflowStateText(state.State) + ")",
		"no proof was built",
		"run -agentflow-status to see whether -agentflow-resume can recover it",
	}, "agentflow still reports step work before finish-run: %s; no proof was built; run -agentflow-status to see whether -agentflow-resume can recover it", where)
}

// runSerialSteps runs eligible steps until next-step --explain reports none
// (#731). steps_complete hands over to finishRun's next-action check; open
// attempts or unmet dependencies stop the run here, before a review round
// records anything and before finish-run.
func (d *driver) runSerialSteps(ctx context.Context) error {
	for {
		next, err := d.af.ExplainNextStep(ctx)
		if err != nil {
			return err
		}
		switch next.ReasonCode {
		case agentflow.NextStepEligible:
			if err := d.runOneStep(ctx, next.StepID); err != nil {
				return err
			}
		case agentflow.NextStepStepsComplete:
			return nil
		case agentflow.NextStepOpenAttempts, agentflow.NextStepDependenciesUnmet:
			return stepWorkRemainsError(next)
		default: // the client already refuses unknown codes
			return newIndexRefusal([]string{agentflowUnknownReasonSentence},
				"agentflow next-step reported unknown reason_code %q; update Golem", next.ReasonCode)
		}
	}
}

// stepWorkRemainsError is the serial loop's refusal when AgentFlow reports
// step work but no eligible step. Error() carries AgentFlow's raw diagnostics
// on one line; the human words name the reason in golem's words and count the
// diagnostics, whose text names AgentFlow's step and attempt ids (#917).
// next.ReasonCode is open_attempts or dependencies_unmet: runSerialSteps calls
// it for no other.
func stepWorkRemainsError(next agentflow.NextStepExplanation) error {
	why := ""
	if len(next.Diagnostics) > 0 {
		why = " (" + strings.Join(next.Diagnostics, "; ") + ")"
	}
	facts := []string{"agentflow reports open attempts and no eligible step"}
	if next.ReasonCode == agentflow.NextStepDependenciesUnmet {
		facts[0] = "agentflow reports unmet step dependencies and no eligible step"
	}
	if len(next.Diagnostics) > 0 {
		facts = append(facts, fmt.Sprintf("agentflow diagnostics: %d", len(next.Diagnostics)))
	}
	facts = append(facts, "no proof was built", "run -agentflow-status to see whether -agentflow-resume can recover it")
	return newIndexRefusal(facts, "agentflow reports no eligible step while step work remains: reason_code %q%s; no proof was built; run -agentflow-status to see whether -agentflow-resume can recover it", next.ReasonCode, why)
}

func (d *driver) runOneStep(ctx context.Context, id string) error {
	step, ok := findStep(d.plan, id)
	if !ok {
		return fmt.Errorf("agentflow returned unknown step %q", id)
	}
	goal, err := stepGoal(d.plan, step)
	if err != nil {
		return err
	}
	attempt, err := d.af.ClaimStep(ctx, id)
	if err != nil {
		return err
	}
	return d.runAttempt(ctx, step, attempt, goal)
}

func (d *driver) runAttempt(ctx context.Context, step agentflow.Step, attempt, goal string) error {
	var err error
	if d.beforeRun != nil {
		var extra string
		extra, err = d.beforeRun(ctx, step, attempt)
		goal += extra
	}
	if err == nil {
		err = d.runStep(ctx, step, attempt, goal)
	}
	if err != nil {
		// #611, #642: every failed run closes its attempt.
		return blockAttempt(ctx, d.af, step.ID, attempt, stepRunBlockReason(err), err)
	}
	if d.beforeGates != nil {
		if err := d.beforeGates(ctx, step, attempt); err != nil {
			return err // #642 A4: a binding, ownership or receipt-safety refusal; no mutation
		}
	}
	gates, err := agentflow.ExtractCommandGates(step)
	if err != nil {
		return err
	}
	for _, g := range gates {
		if err := d.af.RunGate(ctx, step.ID, attempt, g.Label, g.Argv); err != nil {
			return blockAttempt(ctx, d.af, step.ID, attempt, gateBlockReason, fmt.Errorf("gate %q failed: %w", g.Label, err))
		}
	}
	return d.af.FinishStep(ctx, step.ID, attempt) // #642 A4: not blocked: finish-step can fail after closing the attempt
}

type reviewAmendment struct {
	step     agentflow.Step
	findings []agentflow.ReviewFinding
}

var reviewRunIDPattern = regexp.MustCompile(`^RR-[0-9]{8}T[0-9]{6}Z-[0-9a-f]{8}$`)

func (d *driver) runReviewAmendments(ctx context.Context) error {
	if d.out != nil {
		_, _ = fmt.Fprintln(d.out, "Workflow route before review ingestion")
		_, _ = fmt.Fprint(d.out, renderWorkflowPreview(d.recommendation))
	}
	run, err := d.af.RecordReview(ctx, d.reviewManifest)
	if err != nil {
		return fmt.Errorf("record review: %w", err)
	}
	amendments, err := reviewAmendments(d.plan, run)
	if err != nil {
		return fmt.Errorf("invalid Agentflow review projection: %w", err)
	}
	if d.out != nil {
		// The review run id and gate status are already checked
		// (reviewAmendments, RecordReview); the ids and statuses below are
		// AgentFlow's text, escaped once here and never for amend-step (#917).
		blocking := "none"
		if len(run.ActiveBlocking) > 0 {
			ids := make([]string, len(run.ActiveBlocking))
			for i, id := range run.ActiveBlocking {
				ids[i] = displayField(id)
			}
			blocking = strings.Join(ids, ", ")
		}
		_, _ = fmt.Fprintf(d.out, "review %s gate=%s amendment_ready=%t active_blocking=%s\n",
			run.ReviewRunID, run.GateStatus, run.AmendmentReady, blocking)
		for _, finding := range run.Findings.Index {
			mode := "display-only"
			if run.AmendmentReady && activeReviewFinding(finding.Status) {
				mode = "queued"
			}
			_, _ = fmt.Fprintf(d.out, "review finding %s#%s status=%s amendment=%s\n",
				run.ReviewRunID, displayField(finding.FindingID), displayField(finding.Status), mode)
		}
	}
	for _, amendment := range amendments {
		refs := make([]string, len(amendment.findings))
		for i, finding := range amendment.findings {
			refs[i] = run.ReviewRunID + "#" + finding.FindingID
		}
		goal, err := amendmentGoal(d.plan, amendment.step, run.ReviewRunID, amendment.findings)
		if err != nil {
			return err
		}
		attempt, err := d.af.AmendStep(ctx, amendment.step.ID, refs)
		if err != nil {
			return err
		}
		if err := d.runAttempt(ctx, amendment.step, attempt, goal); err != nil {
			return err
		}
	}
	return nil
}

func reviewAmendments(plan *agentflow.Plan, run agentflow.ReviewRun) ([]reviewAmendment, error) {
	if !reviewRunIDPattern.MatchString(run.ReviewRunID) {
		return nil, fmt.Errorf("invalid review_run_id %q", run.ReviewRunID)
	}
	byStep := make(map[string][]agentflow.ReviewFinding)
	seen := make(map[string]bool)
	for _, finding := range run.Findings.Index {
		if strings.TrimSpace(finding.FindingID) == "" {
			return nil, errors.New("finding_id must be non-empty")
		}
		if run.AmendmentReady {
			if seen[finding.FindingID] {
				return nil, fmt.Errorf("duplicate finding_id %q", finding.FindingID)
			}
			seen[finding.FindingID] = true
		}
		// Display-only findings (legacy amendment_ready=false runs, or inactive
		// statuses) are surfaced but never amended, and their severity and
		// location are never consumed. Tolerate unrecognized vocabulary there so
		// one forward-compat finding cannot abort a fully completed run; only
		// findings we are about to turn into work are strictly validated.
		if !run.AmendmentReady || !activeReviewFinding(finding.Status) {
			continue
		}
		if !validReviewSeverity(finding.Severity) {
			return nil, fmt.Errorf("finding %s has invalid severity %q", finding.FindingID, finding.Severity)
		}
		if finding.Location != nil {
			loc := finding.Location
			if strings.TrimSpace(loc.Path) == "" || loc.Line < 0 || loc.LineEnd < 0 ||
				(loc.LineEnd > 0 && loc.Line == 0) || (loc.LineEnd > 0 && loc.LineEnd < loc.Line) {
				return nil, fmt.Errorf("finding %s has invalid location", finding.FindingID)
			}
		}
		if strings.TrimSpace(finding.OwningStep) == "" || strings.TrimSpace(finding.Claim) == "" || strings.TrimSpace(finding.SuggestedFix) == "" {
			return nil, fmt.Errorf("finding %s requires owning_step, claim, and suggested_fix", finding.FindingID)
		}
		if _, ok := findStep(plan, finding.OwningStep); !ok {
			return nil, fmt.Errorf("finding %s has unknown owning_step %q", finding.FindingID, finding.OwningStep)
		}
		byStep[finding.OwningStep] = append(byStep[finding.OwningStep], finding)
	}

	var amendments []reviewAmendment
	for _, step := range plan.Steps {
		if findings := byStep[step.ID]; len(findings) > 0 {
			amendments = append(amendments, reviewAmendment{step: step, findings: findings})
		}
	}
	return amendments, nil
}

// activeReviewFinding reports whether a finding is amendment work. Agentflow's
// other statuses (fixed, rejected, superseded) are inactive and stay
// display-only; any status outside "open"/"accepted" degrades to display-only
// rather than being rejected. The severity/status vocabulary this adapter is
// coupled to is pinned by agentflow/review_contract_test.go (AGENTFLOW_SRC).
func activeReviewFinding(status string) bool { return status == "open" || status == "accepted" }

func validReviewSeverity(severity string) bool {
	return severity == "critical" || severity == "high" || severity == "medium" || severity == "low"
}

func amendmentGoal(plan *agentflow.Plan, step agentflow.Step, reviewRunID string, findings []agentflow.ReviewFinding) (string, error) {
	base, err := stepGoal(plan, step)
	if err != nil {
		return "", err
	}
	var b strings.Builder
	b.WriteString(base)
	b.WriteString("\n\nReview amendment context (authoritative Agentflow projection):")
	for _, finding := range findings {
		fmt.Fprintf(&b, "\n- Reference: %s#%s\n  Claim: %s", reviewRunID, finding.FindingID, finding.Claim)
		if finding.Location != nil {
			fmt.Fprintf(&b, "\n  Location: %s", formatReviewLocation(*finding.Location))
		}
		fmt.Fprintf(&b, "\n  Suggested fix: %s", finding.SuggestedFix)
	}
	return b.String(), nil
}

func formatReviewLocation(location agentflow.ReviewLocation) string {
	if location.Line == 0 {
		return location.Path
	}
	if location.LineEnd > 0 {
		return fmt.Sprintf("%s:%d-%d", location.Path, location.Line, location.LineEnd)
	}
	return fmt.Sprintf("%s:%d", location.Path, location.Line)
}

func findStep(p *agentflow.Plan, id string) (agentflow.Step, bool) {
	for _, s := range p.Steps {
		if s.ID == id {
			return s, true
		}
	}
	return agentflow.Step{}, false
}

// newTaskStepRunner builds the model/tool runtime bound to one workspace root.
func newTaskStepRunner(root string, plan *agentflow.Plan, af afClient, orch *agent.Orchestrator, sess *replSession, approveEdits bool, out io.Writer, interrupts <-chan struct{}, cancel context.CancelFunc) (runStepFunc, error) {
	if orch == nil {
		return nil, errors.New("task orchestrator is nil")
	}
	if sess == nil {
		return nil, errors.New("task session is nil")
	}
	if cancel == nil {
		return nil, errors.New("task cancel function is nil")
	}
	ws, err := agenttools.NewWorkspace(root)
	if err != nil {
		return nil, newIndexRefusal([]string{withErrno("golem could not open the workspace for the task", err)}, "%w", err)
	}
	undo := newMutationJournal(ws)
	afJournal := newAgentflowJournal(af.RecordFileChange, cancel)
	journal := compositeJournal{sinks: []agenttools.Journal{undo, afJournal}}

	return func(sctx context.Context, step agentflow.Step, attempt, goal string) error {
		stepCtx, stepCancel := context.WithCancel(sctx)
		defer stepCancel()
		done := make(chan struct{})
		defer close(done)
		if interrupts != nil {
			select {
			case <-interrupts:
			default:
			}
			go func() {
				select {
				case <-interrupts:
					stepCancel()
				case <-done:
				}
			}()
		}

		ws.SetScopeGuard(stepScopeGuard(plan, step.ID))
		defer ws.SetScopeGuard(nil)
		afJournal.setStep(step.ID, attempt)

		readTools := agenttools.NewFileToolsForWorkspace(ws)
		writeTools := agenttools.NewMutatingTools(ws, journal)
		tools := append(readTools, writeTools...)
		req := agent.Request{
			Goal:     goal,
			System:   sess.baseSystem,
			Tools:    tools,
			MaxSteps: sess.maxSteps,
			Budget:   sess.startupBudget,
			Approver: taskApprover{edits: approveEdits, notices: out},
			Options:  sess.startupModelOptions,
			// Rotated per step only: steps may run in parallel, so none
			// writes the shared session.
			SystemKeys: sess.sysInputs.systemKeys(),
		}
		observer := sess.observeHeadlessDenials(out, newRenderer(out, false, sess.maxSteps, sess.clock, sess.mixed))
		res, runErr := orch.Run(stepCtx, req, observer)
		if fatal := afJournal.fatalErr(); fatal != nil {
			return &unreceiptedEditError{err: fatal}
		}
		if runErr != nil {
			return runErr
		}
		if res.StopReason != agent.Completed {
			// #611: loop caps return a nil error; StopReason is the only signal.
			return &runStoppedError{reason: res.StopReason}
		}
		return nil
	}, nil
}

func runTaskDriver(ctx context.Context, d *driver, coordinator *parallelCoordinator, stderr io.Writer) (string, error) {
	proof, err := d.run(ctx)
	if err != nil {
		if coordinator != nil && stderr != nil {
			for _, root := range coordinator.preservedRoots() {
				_, _ = fmt.Fprintf(stderr, "parallel worktree preserved: %s\n", root)
			}
		}
		return "", err
	}
	if coordinator != nil {
		if err := coordinator.cleanup(ctx); err != nil && stderr != nil {
			// git's output spans lines and names the worktrees: one line of
			// golem's words and the view's cause instead (#917 F50).
			// cleanup removes the temporary parent only once every worktree
			// is gone, so no worktree left means only the parent failed (F4).
			phase := "some parallel worktrees were not cleaned up"
			if len(coordinator.preservedRoots()) == 0 {
				phase = "the parallel worktrees were removed, but golem could not remove their temporary folder"
			}
			_, _ = fmt.Fprintln(stderr, "warning: "+phaseFailureText(err, phase))
		}
	}
	return proof, nil
}

// runAgentflowTask assembles the real pieces (plan, evidence, agentflow client,
// composite journal, step-scoped tools) and drives the P0 sequence. Task mode is
// always headless: both approval classes must be opted in up front.
func runAgentflowTask(ctx context.Context, stdout, stderr io.Writer, interrupts <-chan struct{}, sess *replSession, f flags, root string) error {
	// 1. Read + parse the plan document, preflight P0 gates.
	planPath, err := resolveTaskPlanPath(f.planPath)
	if err != nil {
		return newIndexRefusal([]string{withErrno(taskInputFact("-plan", f.planPath, "could not be resolved"), err)}, "resolve plan: %w", err)
	}
	planBytes, err := os.ReadFile(planPath)
	if err != nil {
		return newIndexRefusal([]string{withErrno(taskInputFact("-plan", f.planPath, "could not be read"), err)}, "read plan: %w", err)
	}
	var plan agentflow.Plan
	if err := decodeAgentflowPlanJSON(planBytes, &plan); err != nil {
		return newIndexRefusal([]string{taskInputFact("-plan", f.planPath, "is not valid plan JSON")}, "parse plan: %w", err)
	}
	if err := agentflow.PreflightP0(&plan); err != nil {
		return newIndexRefusal(planPreflightFacts(plan), "%w", err)
	}
	if err := validateTraceability(plan); err != nil {
		return err
	}
	// #612 R5: refuse retained non-1.x AgentFlow state before any AgentFlow call.
	if err := checkAgentflowStateMajor(root); err != nil {
		return err
	}
	// #643: a fresh run must not relock over retained execution state; resume
	// is the recovery path for it. The exception is a -review-manifest run with
	// the same plan as the locked one, which is how review is ingested over
	// existing work (resume rejects review manifests): its relock rewrites an
	// identical plan, so the ledgers and the execution contract stay
	// consistent. #679: when that round runs over retained execution history,
	// Golem verifies that the candidate route matches the existing
	// .agent/workflow.contract.json in full before any AgentFlow mutation and
	// skips re-materializing it.
	reviewOfLockedPlan := f.reviewManifest != "" && lockedPlanMatches(root, planBytes)
	preserveWorkflowContract := false
	if !f.agentflowResume {
		history, err := agentflowExecutionHistory(root)
		if err != nil {
			return err
		}
		if history != "" && !reviewOfLockedPlan {
			err := executionHistoryRefusal("refusing a fresh -plan run", history)
			if f.reviewManifest != "" {
				return newIndexRefusal(slices.Concat(firstHumanFacts(err), []string{"a -review-manifest round over this history needs the same plan as .agent/plan.lock.json"}),
					"%w; a -review-manifest round over this history needs the same plan as .agent/plan.lock.json", err)
			}
			return err
		}
		preserveWorkflowContract = history != "" && reviewOfLockedPlan
	}
	if !f.agentflowResume && reviewOfLockedPlan {
		// #642 A9: the same-plan review exception above skips the history
		// guard, so it must not mutate a ledger that can never verify.
		if err := refuseUnrecoverableTimeout(root); err != nil {
			return newIndexRefusal(slices.Concat(firstHumanFacts(err), []string{"the -review-manifest round was refused"}),
				"refusing a -review-manifest round: %w", err)
		}
	}
	evidence, err := readEvidenceSidecar(f.evidencePath)
	if err != nil {
		return err
	}

	// Resolve the optional review manifest against the process cwd (like the
	// plan) and preflight it, so a relative path never resolves against
	// agentflow's --root and a bad path fails before the step loop runs.
	reviewManifest, err := resolveReviewManifest(f.reviewManifest)
	if err != nil {
		return err
	}

	// 2. Approval-class preflight: headless task mode needs both opt-ins before
	// any AgentFlow call. ponytail: task mode has no TTY approver, so it is always
	// headless; both classes are hard-required.
	if !f.approveEdits {
		return errors.New("task mode needs -approve-plan-edits to run step edits headlessly")
	}
	if !f.approveGates {
		return errors.New("task mode needs -approve-plan-gates to run validation gates headlessly")
	}
	taskBrief, err := readExternalTaskBrief(f.taskBriefPath, plan)
	if err != nil {
		return err
	}
	approvedRecommendation, err := readApprovedWorkflowHandoff(f.workflowHandoffPath, root, planBytes, taskBrief)
	if err != nil {
		return err
	}
	if f.planWorkers > 1 && (sess == nil || sess.newOrchestrator == nil) {
		return errors.New("parallel orchestrator factory is nil")
	}
	agentflowSrc, err := resolveTaskAgentflowSource(root, f.agentflowSrc)
	if err != nil {
		return fmt.Errorf("resolve Agentflow source: %w", err)
	}

	// 3. Build root-specific Agentflow runners for the canonical and optional
	// worker roots.
	runnerForRoot := agentflowRunnerForRoot(agentflowSrc, f.agentflowEnv)
	rootRunner := runnerForRoot(root)
	client := agentflow.NewClient(rootRunner, root)
	if f.agentflowResume {
		client = agentflow.NewOwnedClient(rootRunner, root, "golem")
	}

	// 4. Run context we can cancel on a fatal record failure.
	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	// 5. Canonical root step runtime. Serial rendering and interrupt behavior
	// remain unchanged.
	runStep, err := newTaskStepRunner(root, &plan, client, sess.orch, sess, f.approveEdits, stderr, interrupts, cancel)
	if err != nil {
		return err
	}

	// 6. Drive.
	d := &driver{
		af: client, root: root, plan: &plan, planPath: planPath, reviewManifest: reviewManifest,
		taskBrief: taskBrief, workflowProfile: f.workflowProfile, workflowReason: f.workflowReason,
		approvedRecommendation:   approvedRecommendation,
		preserveWorkflowContract: preserveWorkflowContract,
		evidence:                 evidence, runStep: runStep, out: stdout,
	}
	if f.agentflowResume {
		final, err := d.resume(runCtx, root, planBytes, approvedRecommendation)
		if err != nil {
			reportAgentflowResumeError(ctx, stderr, err)
			reportAgentflowRecovery(ctx, stderr, client, err)
			return errAgentflowTaskFailed
		}
		summary, err := verifiedAgentflowProofSummary(runCtx, client)
		if err != nil {
			reportResumeProofSummaryError(stderr, err)
			return errAgentflowTaskFailed
		}
		renderResumeResult(stdout, final, summary)
		return nil
	}
	var coordinator *parallelCoordinator
	if f.planWorkers > 1 {
		workerOut := &synchronizedWriter{out: stderr, terminal: isTerminalOutput(stderr)}
		coordinator = newParallelCoordinator(root, &plan, f.planWorkers,
			newAssignedParallelWorker(&plan, sess, f.approveEdits, workerOut, runnerForRoot))
		coordinator.interrupts = interrupts
		coordinator.aggregate = newParallelAggregate(runnerForRoot)
		d.parallelCohort = func(ctx context.Context) error {
			ran, err := coordinator.runCohort(ctx)
			if err == nil && !ran {
				_, _ = fmt.Fprintln(stdout, "no safe parallel cohort; continuing serially")
			}
			return err
		}
	}
	return finishAgentflowTask(ctx, runCtx, d, coordinator, client, stdout, stderr)
}

// finishAgentflowTask drives a fresh task under runCtx and writes its
// outcome: any cleanup warning on stderr and the proof pack on stdout, or the
// failure line and the recovery follow-up on stderr. ctx is the task's own
// context, which the failure line reads.
func finishAgentflowTask(ctx, runCtx context.Context, d *driver, coordinator *parallelCoordinator, client *agentflow.Client, stdout, stderr io.Writer) error {
	proof, err := runTaskDriver(runCtx, d, coordinator, stderr)
	if err != nil {
		reportAgentflowTaskError(ctx, stderr, err)
		reportAgentflowRecovery(ctx, stderr, client, err)
		return errAgentflowTaskFailed
	}
	_, _ = fmt.Fprintf(stdout, "proof pack: %s\n", proof)
	return nil
}

// planPreflightFacts are golem's words for a -plan PreflightP0 refused: the
// migration remedy when the schema check is the cause, else a fixed sentence,
// since the other reasons name a step the plan chose (#917 change 10).
func planPreflightFacts(plan agentflow.Plan) []string {
	if !agentflow.SupportedSchemaVersion(plan.SchemaVersion) {
		return []string{"the plan is not an AgentFlow 1.x plan",
			"migrate it to schema_version " + agentflow.PlanSchemaVersion + " and review it again, or re-plan with -goal after moving any existing .agent/ aside"}
	}
	return []string{"the plan is not valid"}
}

// reportAgentflowTaskError prints a failed task's one human line: golem's
// facts about the failure, never the error's text (#917). ctx is the task's
// own context: when an interrupt cancelled it, the line says interrupted, not
// the exit of an AgentFlow command the cancel killed (F3), unless the failure
// is an AgentFlow command error carrying its own exit, which it keeps (R1,
// interruptedCause). A deadline is not an interrupt.
func reportAgentflowTaskError(ctx context.Context, out io.Writer, err error) {
	_, _ = fmt.Fprintln(out, "agentflow task failed: "+agentflowTaskFailureText(err, "the task did not finish", interruptedCtx(ctx)))
}

// reportAgentflowResumeError prints a failed resume's one human line, as
// reportAgentflowTaskError does.
func reportAgentflowResumeError(ctx context.Context, out io.Writer, err error) {
	_, _ = fmt.Fprintln(out, "agentflow resume failed: "+agentflowTaskFailureText(err, "the resume did not finish", interruptedCtx(ctx)))
}

// reportResumeProofSummaryError prints a finished resume's proof-summary
// failure: the failed-check count, else the phase and the view's cause
// (#917).
func reportResumeProofSummaryError(out io.Writer, err error) {
	_, _ = fmt.Fprintln(out, "agentflow resume failed: "+proofSummaryText(err))
}

// readApprovedWorkflowHandoff verifies that the durable route report still
// matches Agentflow's already-materialized contract before task mode makes any
// Agentflow call. A changed handoff, contract, or planning/execution pairing
// therefore fails closed instead of silently re-routing the approved plan.
func readApprovedWorkflowHandoff(path, root string, planJSON []byte, brief agentflow.TaskBrief) (*agentflow.WorkflowRecommendation, error) {
	if path == "" {
		return nil, nil
	}
	abs, err := filepath.Abs(path)
	if err != nil {
		return nil, newIndexRefusal([]string{withErrno(taskInputFact("-workflow-handoff", path, "could not be resolved"), err)},
			"resolve approved workflow handoff: %w", err)
	}
	b, err := os.ReadFile(abs)
	if err != nil {
		return nil, newIndexRefusal([]string{withErrno(taskInputFact("-workflow-handoff", path, "could not be read"), err)},
			"read approved workflow handoff: %w", err)
	}
	var handoff approvedWorkflowHandoff
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&handoff); err != nil {
		return nil, newIndexRefusal([]string{taskInputFact("-workflow-handoff", path, "is not valid JSON")}, "parse approved workflow handoff: %w", err)
	}
	// Each refusal below keeps its Error(); its human words show the
	// user-named handoff's typed field capped, else golem's words (#917 K3).
	if err := dec.Decode(&struct{}{}); err != io.EOF {
		return nil, newIndexRefusal([]string{"the approved workflow handoff has trailing JSON"}, "parse approved workflow handoff: trailing JSON")
	}
	if handoff.SchemaVersion != approvedWorkflowHandoffSchemaVersion {
		return nil, newIndexRefusal([]string{"approved workflow handoff schema_version " + cappedQuotedField(handoff.SchemaVersion) + " is incompatible; want " + approvedWorkflowHandoffSchemaVersion},
			"approved workflow handoff schema_version %q is incompatible; want %s", handoff.SchemaVersion, approvedWorkflowHandoffSchemaVersion)
	}
	planSHA256, err := canonicalPlanJSONSHA256(planJSON)
	if err != nil {
		return nil, newIndexRefusal([]string{"golem could not digest the task plan for the approved workflow handoff"}, "digest task plan for approved workflow handoff: %w", err)
	}
	if handoff.PlanSHA256 != planSHA256 {
		return nil, newIndexRefusal([]string{"the task plan does not match the approved workflow handoff"}, "task plan does not match approved workflow handoff")
	}
	taskBriefSHA256, err := canonicalJSONSHA256(brief)
	if err != nil {
		return nil, newIndexRefusal([]string{"golem could not digest the task brief for the approved workflow handoff"}, "digest task brief for approved workflow handoff: %w", err)
	}
	if handoff.TaskBriefSHA256 != taskBriefSHA256 {
		return nil, newIndexRefusal([]string{"the task brief does not match the approved workflow handoff"}, "task brief does not match approved workflow handoff")
	}
	materialized, err := os.ReadFile(filepath.Join(root, ".agent", "workflow.contract.json"))
	if err != nil {
		return nil, newIndexRefusal([]string{withErrno("golem could not read AgentFlow's workflow contract .agent/workflow.contract.json", err)},
			"read Agentflow contract for approved workflow handoff: %w", err)
	}
	if err := handoff.Recommendation.VerifyMaterializedWorkflowContract(materialized); err != nil {
		return nil, newIndexRefusal([]string{"AgentFlow's workflow contract .agent/workflow.contract.json does not verify against the approved workflow handoff"},
			"verify approved workflow handoff: %w", err)
	}
	return &handoff.Recommendation, nil
}

// verifyPreservedWorkflowContract verifies that a workspace's existing
// .agent/workflow.contract.json exists, is a valid regular-file workflow
// contract, and matches candidate in full before a same-plan -review-manifest
// round over retained execution history mutates any AgentFlow state (#679).
func verifyPreservedWorkflowContract(root string, candidate agentflow.WorkflowRecommendation) error {
	materialized, err := readPreservedWorkflowContract(root)
	if err != nil {
		return newIndexRefusal([]string{
			withErrno("golem could not read the existing workflow contract .agent/workflow.contract.json before the -review-manifest round", err),
			"a -review-manifest round over retained execution history requires a valid existing workflow contract; move .agent/ aside to start a new run",
		}, "read existing Agentflow workflow contract for -review-manifest round: %w", err)
	}
	if err := agentflow.ValidateMaterializedWorkflowContract(materialized); err != nil {
		return newIndexRefusal([]string{
			"the existing workflow contract .agent/workflow.contract.json is malformed and cannot be preserved for this -review-manifest round",
			"inspect .agent/workflow.contract.json or move .agent/ aside to start a new run",
		}, "existing Agentflow workflow contract is malformed for -review-manifest round: %w", err)
	}
	if err := candidate.VerifyMaterializedWorkflowContract(materialized); err != nil {
		return newIndexRefusal([]string{
			"the requested workflow route does not match the existing workflow contract .agent/workflow.contract.json",
			"repeat the original -task-brief, -workflow-profile and -workflow-reason, or -workflow-handoff flags so the -review-manifest round preserves the existing proof policy",
		}, "requested workflow route does not match existing .agent/workflow.contract.json for -review-manifest round; repeat the original -task-brief, -workflow-profile and -workflow-reason, or -workflow-handoff flags")
	}
	return nil
}

// readPreservedWorkflowContract reads .agent/workflow.contract.json as a
// regular file without blocking on a FIFO.
func readPreservedWorkflowContract(root string) ([]byte, error) {
	if strings.TrimSpace(root) == "" {
		return nil, errors.New("workspace root is empty")
	}
	path := filepath.Join(root, ".agent", "workflow.contract.json")
	f, err := openAgentflowStateFile(path)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	info, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if info.IsDir() {
		return nil, errors.New("is a directory")
	}
	if !info.Mode().IsRegular() {
		return nil, errors.New("not a regular file")
	}
	return io.ReadAll(f)
}

// readExternalTaskBrief resolves and strictly decodes an optional caller brief.
// Exact file/gate facts from the locked plan are always unioned into an explicit
// brief, so caller-supplied routing hints can add context but cannot conceal
// scope. All other missing signals remain unknown. Without a brief,
// task_type=feature is the conservative compatibility floor—Golem does not
// infer a lighter task class from prose.
func readExternalTaskBrief(path string, plan agentflow.Plan) (agentflow.TaskBrief, error) {
	if path == "" {
		brief := agentflow.TaskBriefFromPlan(plan, "feature")
		if err := validateExternalTaskBrief(brief, plan.RiskLevel); err != nil {
			return agentflow.TaskBrief{}, err
		}
		return brief, nil
	}
	abs, err := filepath.Abs(path)
	if err != nil {
		return agentflow.TaskBrief{}, newIndexRefusal([]string{withErrno(taskInputFact("-task-brief", path, "could not be resolved"), err)},
			"resolve task brief: %w", err)
	}
	b, err := os.ReadFile(abs)
	if err != nil {
		return agentflow.TaskBrief{}, newIndexRefusal([]string{withErrno(taskInputFact("-task-brief", path, "could not be read"), err)},
			"read task brief: %w", err)
	}
	var brief agentflow.TaskBrief
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&brief); err != nil {
		return agentflow.TaskBrief{}, newIndexRefusal([]string{taskInputFact("-task-brief", path, "is not valid JSON")}, "parse task brief: %w", err)
	}
	if err := dec.Decode(&struct{}{}); err != io.EOF {
		return agentflow.TaskBrief{}, newIndexRefusal([]string{taskInputFact("-task-brief", path, "has trailing JSON")}, "parse task brief: trailing JSON")
	}
	if err := validateExternalTaskBrief(brief, plan.RiskLevel); err != nil {
		return agentflow.TaskBrief{}, err
	}
	facts := agentflow.TaskBriefFromPlan(plan, brief.TaskType)
	brief.CandidateFiles = unionTaskBriefFacts(facts.CandidateFiles, brief.CandidateFiles)
	brief.ValidationNeeds = unionTaskBriefFacts(facts.ValidationNeeds, brief.ValidationNeeds)
	return brief, nil
}

func unionTaskBriefFacts(exact, supplied *[]string) *[]string {
	if exact == nil && supplied == nil {
		return nil
	}
	length := 0
	if exact != nil {
		length += len(*exact)
	}
	if supplied != nil {
		length += len(*supplied)
	}
	out := make([]string, 0, length)
	seen := make(map[string]struct{}, length)
	if exact != nil {
		for _, value := range *exact {
			seen[value] = struct{}{}
			out = append(out, value)
		}
	}
	if supplied != nil {
		for _, value := range *supplied {
			if _, ok := seen[value]; ok {
				continue
			}
			seen[value] = struct{}{}
			out = append(out, value)
		}
	}
	return &out
}

// validateExternalTaskBrief's refusals keep their Error(); their human words
// show the user-named brief's (or plan's) typed field capped, so the remedy
// after it prints whole (#917 K3).
func validateExternalTaskBrief(brief agentflow.TaskBrief, planRisk string) error {
	if brief.SchemaVersion != agentflow.TaskBriefSchemaVersion {
		return newIndexRefusal([]string{"task brief schema_version " + cappedQuotedField(brief.SchemaVersion) + " is incompatible; want " + agentflow.TaskBriefSchemaVersion},
			"task brief schema_version %q is incompatible; want %s", brief.SchemaVersion, agentflow.TaskBriefSchemaVersion)
	}
	switch brief.TaskType {
	case "docs", "bugfix", "feature", "refactor":
	default:
		return newIndexRefusal([]string{"task brief task_type " + cappedQuotedField(brief.TaskType) + " must be docs, bugfix, feature, or refactor"},
			"task brief task_type %q must be docs, bugfix, feature, or refactor", brief.TaskType)
	}
	if brief.DeclaredRisk != "low" && brief.DeclaredRisk != "medium" && brief.DeclaredRisk != "high" {
		return newIndexRefusal([]string{"task brief declared_risk " + cappedQuotedField(brief.DeclaredRisk) + " must be low, medium, or high"},
			"task brief declared_risk %q must be low, medium, or high", brief.DeclaredRisk)
	}
	if brief.DeclaredRisk != planRisk {
		return newIndexRefusal([]string{"task brief declared_risk " + cappedQuotedField(brief.DeclaredRisk) + " does not match plan risk " + cappedQuotedField(planRisk)},
			"task brief declared_risk %q does not match plan risk %q", brief.DeclaredRisk, planRisk)
	}
	if brief.BlastRadius != nil && *brief.BlastRadius != "isolated" && *brief.BlastRadius != "local" && *brief.BlastRadius != "cross_cutting" {
		return newIndexRefusal([]string{"task brief blast_radius " + cappedQuotedField(*brief.BlastRadius) + " must be isolated, local, or cross_cutting"},
			"task brief blast_radius %q is invalid", *brief.BlastRadius)
	}
	if brief.DeclaredSize != nil && *brief.DeclaredSize != "xs" && *brief.DeclaredSize != "s" && *brief.DeclaredSize != "m" && *brief.DeclaredSize != "l" && *brief.DeclaredSize != "xl" {
		return newIndexRefusal([]string{"task brief declared_size " + cappedQuotedField(*brief.DeclaredSize) + " must be xs, s, m, l, or xl"},
			"task brief declared_size %q is invalid", *brief.DeclaredSize)
	}
	for field, values := range map[string]*[]string{"candidate_files": brief.CandidateFiles, "validation_needs": brief.ValidationNeeds} {
		if values == nil {
			continue
		}
		for _, value := range *values {
			if strings.TrimSpace(value) == "" {
				return newIndexRefusal([]string{"task brief " + field + " must contain non-empty strings"}, "task brief %s must contain non-empty strings", field)
			}
		}
	}
	return nil
}

func validateTraceability(plan agentflow.Plan) error {
	ds := agentflow.TraceabilityDiagnostics(plan)
	if len(ds) == 0 {
		return nil
	}
	var b strings.Builder
	b.WriteString("invalid locked plan traceability")
	for _, diag := range ds {
		fmt.Fprintf(&b, "; [%s] %s", diag.Code, diag.Message)
	}
	// The messages name the plan's own ids, so the human words count them.
	return newIndexRefusal([]string{"the plan's traceability is not valid", fmt.Sprintf("traceability diagnostics: %d", len(ds))}, "%s", b.String())
}

func resolveTaskPlanPath(path string) (string, error) {
	if filepath.IsAbs(path) {
		return path, nil
	}
	return filepath.Abs(path)
}

func resolveTaskAgentflowSource(root, source string) (string, error) {
	if source == "" {
		return "", nil
	}
	if !filepath.IsAbs(source) {
		source = filepath.Join(root, source)
	}
	return filepath.Abs(source)
}

// mustAgentflowRunner builds the Agentflow runner for root: the installed
// binary, or `python3 -P -m agentflow` when source is set. envNames are the
// -agentflow-env names; flag validation has already accepted them, so a
// failure here is a wiring bug. The panic message carries the validator's
// position-only text, never the rejected input.
func mustAgentflowRunner(root, source string, envNames []string) *agentflow.ExecRunner {
	r := agentflow.NewExecRunner(root)
	if source != "" {
		r = agentflow.NewSrcExecRunner(root, source)
	}
	if err := r.AllowEnv(envNames...); err != nil {
		panic(fmt.Sprintf("golem: unvalidated -agentflow-env reached a runner: %v", err))
	}
	return r
}

// agentflowRunnerForRoot is the one constructor the driver uses for the
// canonical root and every worker root, so all share one environment policy.
func agentflowRunnerForRoot(source string, envNames []string) func(root string) agentflow.Runner {
	return func(root string) agentflow.Runner { return mustAgentflowRunner(root, source, envNames) }
}

// resolveReviewManifest absolutizes an optional review manifest against the
// process cwd and confirms it exists. Returning early on "" keeps task mode
// review-free by default. Absolutizing here is load-bearing: the agentflow
// runner's Cmd.Dir is the workspace root, so a relative --manifest would
// otherwise resolve against -root rather than the caller's cwd.
func resolveReviewManifest(path string) (string, error) {
	if path == "" {
		return "", nil
	}
	abs, err := filepath.Abs(path)
	if err != nil {
		return "", newIndexRefusal([]string{withErrno(taskInputFact("-review-manifest", path, "could not be resolved"), err)},
			"resolve review manifest: %w", err)
	}
	if _, err := os.Stat(abs); err != nil {
		return "", newIndexRefusal([]string{withErrno(taskInputFact("-review-manifest", path, "could not be read"), err)}, "review manifest: %w", err)
	}
	return abs, nil
}

func stepGoal(p *agentflow.Plan, s agentflow.Step) (string, error) {
	usesDesignDecisions := agentflow.UsesDesignDecisions(*p) || s.DesignDecisionIDs != nil
	if len(p.Requirements) == 0 && !usesDesignDecisions {
		return fmt.Sprintf("Make exactly the change described. Action: %s\nTarget files: %s\nExpected diff:\n%s",
			s.Action, strings.Join(s.Files, ", "), strings.Join(s.ExpectedDiff, "\n")), nil
	}

	var b strings.Builder
	b.WriteString("Locked specification slice\n\nObjective:\n")
	b.WriteString(p.Objective)
	b.WriteString("\n\nInvariants:\n")
	writeStepGoalList(&b, p.Invariants)
	b.WriteString("\n\nNon-goals:\n")
	writeStepGoalList(&b, p.NonGoals)
	fmt.Fprintf(&b, "\n\nStep %s\nPreconditions:\n", s.ID)
	writeStepGoalList(&b, s.Preconditions)
	b.WriteString("\nAction:\n")
	b.WriteString(s.Action)
	b.WriteString("\nTarget files:\n")
	writeStepGoalList(&b, s.Files)
	b.WriteString("\nExpected diff:\n")
	writeStepGoalList(&b, s.ExpectedDiff)
	gates, err := agentflow.ExtractCommandGates(s)
	if err != nil {
		return "", err
	}
	labels := make([]string, len(gates))
	for i, gate := range gates {
		labels[i] = gate.Label
	}
	b.WriteString("\nValidation intent:\n")
	writeStepGoalList(&b, labels)
	b.WriteString("\nStructured gates:\n")
	if len(gates) == 0 {
		b.WriteString("(none)")
	}
	for i, gate := range gates {
		if i > 0 {
			b.WriteByte('\n')
		}
		argv := make([]string, len(gate.Argv))
		for j, arg := range gate.Argv {
			argv[j] = strconv.Quote(arg)
		}
		fmt.Fprintf(&b, "- %s: [%s]", gate.Label, strings.Join(argv, ", "))
		if len(gate.CriterionIDs) > 0 {
			fmt.Fprintf(&b, " (criteria: %s)", strings.Join(gate.CriterionIDs, ", "))
		}
	}

	b.WriteString("\nRequirements and acceptance criteria:\n")
	selected := make(map[string]bool, len(s.CriterionIDs))
	for _, id := range s.CriterionIDs {
		selected[id] = true
	}
	emitted := false
	for _, requirement := range p.Requirements {
		var criteria []agentflow.Criterion
		for _, criterion := range requirement.AcceptanceCriteria {
			if selected[criterion.ID] {
				criteria = append(criteria, criterion)
			}
		}
		if len(criteria) == 0 {
			continue
		}
		if emitted {
			b.WriteByte('\n')
		}
		emitted = true
		fmt.Fprintf(&b, "- %s: %s", requirement.ID, requirement.Text)
		for _, criterion := range criteria {
			fmt.Fprintf(&b, "\n  - %s: %s", criterion.ID, criterion.Text)
			if criterion.Review != nil {
				fmt.Fprintf(&b, " (review minimum depth: %s)", criterion.Review.MinimumDepth)
			}
		}
	}
	if !emitted {
		b.WriteString("(none)")
	}
	if usesDesignDecisions {
		b.WriteString("\nDesign decisions:\n")
		selectedDecisions := map[string]bool{}
		if s.DesignDecisionIDs != nil {
			for _, id := range *s.DesignDecisionIDs {
				selectedDecisions[id] = true
			}
		}
		emitted = false
		if p.DesignDecisions != nil {
			for _, decision := range *p.DesignDecisions {
				if !selectedDecisions[decision.ID] {
					continue
				}
				if emitted {
					b.WriteByte('\n')
				}
				emitted = true
				fmt.Fprintf(&b, "- %s: %s", decision.ID, decision.Text)
				if decision.References != nil {
					for _, reference := range *decision.References {
						fmt.Fprintf(&b, "\n  - reference: %s", reference)
					}
				}
			}
		}
		if !emitted {
			b.WriteString("(none)")
		}
	}
	return b.String(), nil
}

func writeStepGoalList(b *strings.Builder, values []string) {
	if len(values) == 0 {
		b.WriteString("(none)")
		return
	}
	for i, value := range values {
		if i > 0 {
			b.WriteByte('\n')
		}
		b.WriteString("- ")
		b.WriteString(value)
	}
}

// reportAgentflowRecovery prints the AgentFlow recovery follow-up after a
// failed run, in golem's closed lines (#917): the next-action state when golem
// knows it, that an advisory command exists, one counted line per diagnostic,
// and where to read the status. AgentFlow's reason, command, diagnostics and
// status text stay in golem -agentflow-status. next-action is advisory only:
// its command is never executed, so proof state stays adapter-driven. cause
// is the failure being reported: when AgentFlow itself was unavailable
// (version gate or capability probe) the binary is not asked for advice (#612
// R10).
func reportAgentflowRecovery(ctx context.Context, out io.Writer, client *agentflow.Client, cause error) {
	var unavailable *agentflowUnavailableError
	if errors.As(cause, &unavailable) {
		return // #612 R10: a refused AgentFlow gives no recovery advice
	}
	if st, err := client.NextAction(ctx); err == nil {
		_, _ = fmt.Fprintln(out, "agentflow next-action: "+agentflowStateText(st.State))
		if fields := advisoryFields(st); fields != "" {
			_, _ = fmt.Fprintln(out, "agentflow advisory (display only): the command is in golem -agentflow-status -json, "+fields)
		}
		for i := range st.Diagnostics {
			_, _ = fmt.Fprintf(out, "  agentflow reported a diagnostic (%d of %d)\n", i+1, len(st.Diagnostics))
		}
	}
	if b, err := client.Status(ctx); err == nil && len(bytes.TrimSpace(b)) > 0 {
		_, _ = fmt.Fprintln(out, "agentflow status is available with golem -agentflow-status")
	}
}

// taskInputFact names a -plan run input golem could not use (#917
// I3-C1..C6): its flag, the path as the user typed it (quoted and capped),
// never the path golem resolved, then what went wrong. A parser's text, which
// can quote the file, never prints.
func taskInputFact(flag, typed, what string) string {
	return flag + " " + cappedQuotedField(typed) + " " + what
}

// readEvidenceSidecar parses an optional evidence sidecar: either one object or
// an array of objects. id, claim, and source are required before any AgentFlow
// call (they are the CLI's own record-evidence requirements).
func readEvidenceSidecar(path string) ([]agentflow.EvidenceEntry, error) {
	if path == "" {
		return nil, nil
	}
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, newIndexRefusal([]string{withErrno(taskInputFact("-evidence", path, "could not be read"), err)}, "read evidence sidecar: %w", err)
	}
	trimmed := strings.TrimSpace(string(b))
	var entries []agentflow.EvidenceEntry
	if strings.HasPrefix(trimmed, "[") {
		err = json.Unmarshal(b, &entries)
	} else {
		var one agentflow.EvidenceEntry
		err = json.Unmarshal(b, &one)
		entries = []agentflow.EvidenceEntry{one}
	}
	if err != nil {
		return nil, newIndexRefusal([]string{taskInputFact("-evidence", path, "is not valid JSON")}, "parse evidence sidecar: %w", err)
	}
	for i, e := range entries {
		if e.ID == "" || e.Claim == "" || e.Source == "" {
			// The human line counts from one, as golem's other entry and
			// value positions do; Error() keeps its zero-based index.
			return nil, newIndexRefusal([]string{taskInputFact("-evidence", path, "entry "+strconv.Itoa(i+1)+" requires id, claim, and source")},
				"evidence sidecar entry %d requires id, claim, and source", i)
		}
	}
	return entries, nil
}

// taskApprover auto-approves tool calls when edits are opted in. Scope is enforced
// structurally by the step-scope guard, not the human; gates never flow through
// here (they run via RunGate, gated by -approve-plan-gates in the preflight).
// A write_file or edit_file plans with the empty key, which means "always ask
// a human", when its target is an agent instruction or harness configuration
// file or its spelling could not be verified; task mode has no human, so it is
// denied even with edits opted in (#725).
//
// notices receives one line per denial, naming the tool and why.
type taskApprover struct {
	edits   bool
	notices io.Writer
}

var _ agent.KeyedApprover = taskApprover{}

// harnessReasonNotice is the unattended approvers' second denial line when a
// file-tool preview opens with agenttools.HarnessReferenceReasonPrefix (#784).
// The reason itself names paths a repository file chose, such as a CLAUDE.md
// import, so the line is golem's own words (#917 F1). The model's tool result
// is the dispatcher's "tool call denied by approver", which carries neither.
const harnessReasonNotice = "golem: the harness check needs interactive approval for this write"

// hasHarnessReason reports a file-tool preview whose first line carries
// agenttools.HarnessReferenceReasonPrefix. Approvers print harnessReasonNotice
// for it and never decide on it.
func hasHarnessReason(preview string) bool {
	return strings.HasPrefix(preview, agenttools.HarnessReferenceReasonPrefix)
}

// Approve delegates with no key, so a file-tool call reaching the plain entry
// point fails closed.
func (a taskApprover) Approve(ctx context.Context, call provider.ToolCall, preview string) (bool, error) {
	d, err := a.ApproveKeyed(ctx, call, preview, "")
	return d.Approved, err
}

// ApproveKeyed denies a harness file write, saying why to the notices writer,
// and otherwise returns the opt-in.
func (a taskApprover) ApproveKeyed(_ context.Context, call provider.ToolCall, preview, key string) (agent.ApprovalDecision, error) {
	if harnessFileCall(call.Function.Name, key) {
		if a.notices != nil {
			_, _ = fmt.Fprintf(a.notices, "golem: task step denied %s: harness file (%s)\n",
				call.Function.Name, agenttools.HarnessApprovalNotice)
			if hasHarnessReason(preview) {
				_, _ = fmt.Fprintln(a.notices, harnessReasonNotice)
			}
		}
		return agent.ApprovalDecision{}, nil
	}
	return agent.ApprovalDecision{Approved: a.edits}, nil
}
