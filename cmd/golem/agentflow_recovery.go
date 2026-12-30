package main

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"

	"github.com/kstruzzieri/go-llm/agentflow"
)

type recoveryAction uint8

const (
	failClosed recoveryAction = iota
	resumeSerial
	reportComplete
)

// recoveryDisposition is what status and resume do with a next-action state.
// description is golem's fixed sentence; blockErr, when set, is the check that
// refused recovery, which a fail-closed report shows through the failure view
// (#917 F49).
type recoveryDisposition struct {
	action      recoveryAction
	exitCode    int
	description string
	blockErr    error
}

func resumeDisposition(state string) recoveryDisposition {
	switch state {
	case "uninitialized":
		return recoveryDisposition{action: failClosed, exitCode: 3, description: "setup required; initialize Agentflow explicitly"}
	case "plan_unlocked":
		return recoveryDisposition{action: failClosed, exitCode: 3, description: "setup required; lock the plan explicitly"}
	case "execution_uninitialized":
		return recoveryDisposition{action: failClosed, exitCode: 3, description: "setup required; initialize execution explicitly"}
	case "state_invalid":
		return recoveryDisposition{action: failClosed, exitCode: 3, description: "blocked by invalid Agentflow state"}
	case "step_unclaimed":
		return recoveryDisposition{action: resumeSerial, exitCode: 2, description: "enter the serial step loop"}
	case "step_amendment_needed":
		return recoveryDisposition{action: resumeSerial, exitCode: 2, description: "amend the completed step, then continue serially"}
	case "attempt_timed_out":
		return recoveryDisposition{action: resumeSerial, exitCode: 2, description: "block the timed-out attempt, then re-run the step serially"}
	case "file_receipts_missing":
		return recoveryDisposition{action: failClosed, exitCode: 3, description: "blocked by missing file receipts"}
	case "validation_missing":
		return recoveryDisposition{action: resumeSerial, exitCode: 2, description: "settle missing command gates, then continue serially"}
	case "step_unverified":
		return recoveryDisposition{action: resumeSerial, exitCode: 2, description: "verify the owned attempt, then continue serially"}
	case "step_uncompleted":
		return recoveryDisposition{action: resumeSerial, exitCode: 2, description: "complete the verified owned attempt, then continue serially"}
	case "drift_failing":
		return recoveryDisposition{action: failClosed, exitCode: 3, description: "blocked by drift findings"}
	case "run_unverified":
		return recoveryDisposition{action: resumeSerial, exitCode: 2, description: "run terminal gates and generate proof"}
	case "proof_missing":
		return recoveryDisposition{action: resumeSerial, exitCode: 2, description: "generate and verify proof"}
	case "proof_stale":
		return recoveryDisposition{action: failClosed, exitCode: 3, description: "blocked by stale proof"}
	case "proof_failing":
		return recoveryDisposition{action: failClosed, exitCode: 3, description: "blocked by failing proof"}
	case "complete":
		return recoveryDisposition{action: reportComplete, exitCode: 0, description: "report verified proof without mutation"}
	default:
		return recoveryDisposition{action: failClosed, exitCode: 3, description: unknownStateDescription}
	}
}

// unknownStateDescription is resumeDisposition's words for a state it does
// not know.
const unknownStateDescription = "unknown Agentflow state; update Golem before recovery"

// agentflowStateText is a next-action state for a human line (#917): the
// state when resumeDisposition knows it, else golem's words, since the state
// is AgentFlow's text.
func agentflowStateText(state string) string {
	if resumeDisposition(state).description == unknownStateDescription {
		return "an unrecognized state"
	}
	return state
}

// agentflowStatusExit carries a status exit code. diagnostic, when set, is the
// one stderr line main prints before exiting; stdout stays the JSON contract.
// err, when set, preserves the underlying error text and unwrap chain (e.g.
// for a failed status write, which still exits 3 per the status contract).
type agentflowStatusExit struct {
	code       int
	diagnostic string
	err        error
}

func (e *agentflowStatusExit) Error() string {
	if e.err != nil {
		return e.err.Error()
	}
	return fmt.Sprintf("agentflow status exit %d", e.code)
}
func (e *agentflowStatusExit) Unwrap() error { return e.err }
func (e *agentflowStatusExit) ExitCode() int { return e.code }
func (e *agentflowStatusExit) humanFacts() []string {
	if e.diagnostic == "" {
		return nil
	}
	return []string{e.diagnostic}
}

func runAgentflowStatus(ctx context.Context, out io.Writer, root, source string, envNames []string, jsonOutput bool) error {
	source, err := resolveTaskAgentflowSource(root, source)
	if err != nil {
		return err
	}
	return runAgentflowStatusWithRunner(ctx, out, root, jsonOutput, mustAgentflowRunner(root, source, envNames))
}

// writeAgentflowStatusJSON relays the original bytes even for a malformed
// projection. On stdout, catch SIGPIPE only during the write so a closed
// reader yields EPIPE and the status command can still report exit 3.
func writeAgentflowStatusJSON(out io.Writer, payload []byte, code int) error {
	if out == os.Stdout {
		brokenPipe := make(chan os.Signal, 1)
		signal.Notify(brokenPipe, syscall.SIGPIPE)
		defer signal.Stop(brokenPipe)
	}
	if _, err := out.Write(payload); err != nil {
		return &agentflowStatusExit{
			code:       3,
			diagnostic: withErrno("golem could not write the AgentFlow status", err),
			err:        fmt.Errorf("write Agentflow status: %w", err),
		}
	}
	return statusExit(code)
}

func runAgentflowStatusWithRunner(ctx context.Context, out io.Writer, root string, jsonOutput bool, runner agentflow.Runner) error {
	client := agentflow.NewOwnedClient(runner, root, "golem")
	// #612 R6: refuse an unsupported AgentFlow before relaying anything it says.
	var state agentflow.NextActionState
	err := client.CheckVersion(ctx)
	if err == nil {
		state, err = client.NextAction(ctx)
	}
	if err != nil {
		if state.RawJSON != nil {
			if jsonOutput {
				return writeAgentflowStatusJSON(out, state.RawJSON, 3)
			}
			disposition := recoveryDisposition{action: failClosed, exitCode: 3, description: "blocked by malformed Agentflow projection",
				blockErr: golemText("agentflow's next-action projection is malformed")}
			renderAgentflowStatus(out, state, nil, disposition, true)
			return statusExit(3)
		}
		if !jsonOutput {
			// An interrupt, not a deadline (#917 F3, R1).
			_, _ = fmt.Fprintf(out, "agentflow status unavailable: %s\n", agentflowFailureText(err, "agentflow could not be reached", interruptedCtx(ctx)))
			return statusExit(3)
		}
		// JSON mode: only golem's words reach stderr (printed by main): an
		// unset approved name or a rejected version. Other runner errors
		// stay silent.
		var unset *agentflow.EnvNotSetError
		var versionErr *agentflow.VersionError
		switch {
		case errors.As(err, &unset):
			text, _ := sentinelText(unset)
			return &agentflowStatusExit{code: 3, diagnostic: text}
		case errors.As(err, &versionErr):
			return &agentflowStatusExit{code: 3, diagnostic: agentflowTypedCause(versionErr)}
		}
		return statusExit(3)
	}
	disposition := resumeDisposition(state.State)
	if disposition.action != failClosed {
		if err := validateStatusRecovery(root, state); err != nil {
			disposition = recoveryCheckRefused(err)
		} else if hasFailedCommandGate(state) {
			disposition.description = "block the attempt whose gate failed, then re-run the step serially" // #652 A6
		}
	}
	// #642 A9: after validateStatusRecovery, so earlier projection refusals keep precedence (D9).
	if disposition.action == resumeSerial {
		if err := refuseReviewAmendmentReplacement(root, state); err != nil {
			disposition = recoveryCheckRefused(err)
		} else if err := refuseUnrecoverableTimeout(root); err != nil {
			disposition = recoveryCheckRefused(err)
		}
	}
	if disposition.action == resumeSerial {
		if _, err := newResumeProofGuard(ctx, client, root); err != nil {
			disposition = recoveryCheckRefused(err)
		}
	}
	var proof *agentflow.ProofSummary
	if disposition.action == reportComplete {
		summary, err := verifiedAgentflowProofSummary(ctx, client)
		if err != nil {
			disposition = recoveryDisposition{action: failClosed, exitCode: 3, description: "blocked by inconsistent proof summary",
				blockErr: newIndexRefusal([]string{"the proof summary is inconsistent with the complete state", proofSummaryText(err)}, "%w", err)}
		} else {
			proof = &summary
		}
	}
	if jsonOutput {
		return writeAgentflowStatusJSON(out, state.RawJSON, disposition.exitCode)
	}
	renderAgentflowStatus(out, state, proof, disposition, true)
	return statusExit(disposition.exitCode)
}

// recoveryCheckRefused is status's disposition when a recovery check refuses:
// the report shows the check's own facts (#917 F49).
func recoveryCheckRefused(err error) recoveryDisposition {
	return recoveryDisposition{action: failClosed, exitCode: 3, description: "blocked by a recovery check", blockErr: err}
}

// verifiedAgentflowProofSummary returns the proof summary, refusing one with
// failed checks. The shared summary error comes back as it is; each writer
// adds its own words (proofSummaryText).
func verifiedAgentflowProofSummary(ctx context.Context, client *agentflow.Client) (agentflow.ProofSummary, error) {
	summary, err := client.ProofSummary(ctx)
	if err != nil {
		return agentflow.ProofSummary{}, err
	}
	if summary.Failed != 0 {
		return agentflow.ProofSummary{}, newIndexRefusal([]string{"the proof has " + plural(summary.Failed, "failed check", "failed checks")},
			"proof summary contains %d failed checks", summary.Failed)
	}
	return summary, nil
}

// proofSummaryText is a proof-summary failure's human words: golem's own facts
// (the failed-check count), else the phase and whatever the failure view
// names, so a bare errno never replaces the phase (#917).
func proofSummaryText(err error) string {
	if v := describeFailure(err); v.recognized() {
		return v.line("")
	}
	return phaseFailureText(err, "the proof summary could not be read")
}

func statusExit(code int) error {
	if code == 0 {
		return nil
	}
	return &agentflowStatusExit{code: code}
}

// validateRecoveryProjection checks only authoritative next-action fields. It
// is read-only and shared by status and resume; resume adds local digest and
// materialized-workflow checks before any mutation.
func validateRecoveryProjection(state agentflow.NextActionState) error {
	projection := state.Resumability
	if projection == nil {
		return golemText("agentflow resumability projection is missing")
	}
	if projection.Contract == nil {
		return golemText("agentflow resumability contract is missing")
	}
	if !projection.Contract.Locked {
		return golemText("agentflow resumability contract is not locked")
	}
	if projection.Contract.PlanSHA256 == "" || projection.Contract.ExecutionContractSHA256 == "" {
		return golemText("agentflow resumability contract digests are incomplete")
	}
	if projection.AgentID != "golem" {
		return newIndexRefusal([]string{"agentflow resumability agent is not golem"}, "agentflow resumability agent is %q, want %q", projection.AgentID, "golem")
	}
	if !projection.HasAttemptField() {
		return golemText("agentflow resumability attempt is missing")
	}
	if !projection.HasLeaseField() || projection.Lease == nil {
		return golemText("agentflow resumability lease is missing")
	}
	if !projection.HasGatesField() {
		return golemText("agentflow resumability gates are missing")
	}
	if !projection.HasRecoveryActionsField() {
		return golemText("agentflow resumability recovery actions are missing")
	}
	if !projection.HasDiagnosticsField() {
		return golemText("agentflow resumability diagnostics are missing")
	}
	if len(projection.Diagnostics) != 0 {
		return golemText("agentflow resumability reports diagnostics")
	}
	if projection.Step != nil {
		if strings.TrimSpace(projection.Step.ID) == "" || strings.TrimSpace(projection.Step.State) == "" || projection.Step.Completed == nil {
			return golemText("agentflow resumability step is incomplete")
		}
		if state.StepID != nil && *state.StepID != projection.Step.ID {
			return newIndexRefusal([]string{"agentflow next-action step does not match the resumability step"},
				"agentflow next-action step %q does not match resumability step %q", *state.StepID, projection.Step.ID)
		}
	}

	lease := projection.Lease
	if lease.Policy == nil || (*lease.Policy != "advisory" && *lease.Policy != "enforce") {
		return golemText("agentflow resumability lease policy is missing or unknown")
	}
	if lease.TTLMinutes == nil || *lease.TTLMinutes <= 0 || lease.GraceSeconds == nil || *lease.GraceSeconds < 0 {
		return golemText("agentflow resumability lease settings are missing or invalid")
	}
	if lease.Exclusive != (*lease.Policy == "enforce") {
		return golemText("agentflow resumability lease exclusivity is inconsistent")
	}

	attempt := projection.Attempt
	if attempt == nil {
		switch state.State {
		case "file_receipts_missing", "validation_missing", "step_unverified", "step_uncompleted", "attempt_timed_out":
			return newIndexRefusal([]string{"agentflow state " + state.State + " requires an open attempt"}, "agentflow state %q requires an open attempt", state.State)
		case "step_unclaimed":
			if projection.Step == nil || *projection.Step.Completed || !isEligibleUnclaimedStepState(projection.Step.State) {
				return golemText("agentflow step_unclaimed projection has ineligible step state")
			}
			if err := validateAutomaticRecoveryAction(state, "claim"); err != nil {
				return err
			}
		case "step_amendment_needed":
			// AgentFlow 1.1 (agentflow#70): a completed step needs a
			// replacement attempt, which only amend-step opens.
			if projection.Step == nil || !*projection.Step.Completed {
				return golemText("agentflow step_amendment_needed projection has no completed step")
			}
			if err := validateAutomaticRecoveryAction(state, "amend"); err != nil {
				return err
			}
		case "run_unverified", "drift_failing", "proof_missing", "proof_stale", "proof_failing", "complete":
			if projection.Step != nil {
				return newIndexRefusal([]string{"agentflow state " + state.State + " unexpectedly projects a step"}, "agentflow state %q unexpectedly projects a step", state.State)
			}
			// No recovery-action requirement here: Agentflow's action
			// vocabulary (claim/continue/renew/reclaim/fail/block/amend) covers
			// attempt lifecycle only and projects every action as not allowed
			// in these terminal phases. FinishRun re-enters Agentflow's own
			// terminal gates, which enforce their own policy.
		}
		if lease.State != "not_applicable" || lease.ExpiresAt != nil {
			return golemText("agentflow resumability lease is inconsistent without an attempt")
		}
		return nil
	}
	if projection.Step == nil {
		return golemText("agentflow resumability attempt has no step")
	}
	switch state.State {
	case "validation_missing", "step_unverified", "step_uncompleted", "attempt_timed_out":
		// These are the only resumable states backed by an existing attempt.
	default:
		return newIndexRefusal([]string{"agentflow state " + agentflowStateText(state.State) + " unexpectedly projects an open attempt"},
			"agentflow state %q unexpectedly projects an open attempt", state.State)
	}
	if strings.TrimSpace(attempt.ID) == "" || strings.TrimSpace(attempt.State) == "" {
		return golemText("agentflow resumability attempt identity is incomplete")
	}
	if projection.Step.State != attempt.State {
		return newIndexRefusal([]string{"agentflow resumability step state does not match the attempt state"},
			"agentflow resumability step state %q does not match attempt state %q", projection.Step.State, attempt.State)
	}
	switch state.State {
	case "step_uncompleted":
		if attempt.State != "verified" {
			return newIndexRefusal([]string{"agentflow step_uncompleted attempt is not verified"}, "agentflow step_uncompleted attempt has state %q, want verified", attempt.State)
		}
	case "validation_missing", "step_unverified":
		if attempt.State != "claimed" && attempt.State != "amendment_started" && attempt.State != "in_progress" {
			return newIndexRefusal([]string{"agentflow " + state.State + " attempt has a state recovery cannot continue"}, "agentflow %s attempt has state %q", state.State, attempt.State)
		}
	case "attempt_timed_out":
		// A verified attempt is still open (execution.py OPEN_EVENTS); a later
		// command in it can time out.
		if attempt.State != "claimed" && attempt.State != "amendment_started" && attempt.State != "in_progress" && attempt.State != "verified" {
			return newIndexRefusal([]string{"agentflow " + state.State + " attempt has a state recovery cannot continue"}, "agentflow %s attempt has state %q", state.State, attempt.State)
		}
	}
	if !attempt.Open {
		return newIndexRefusal([]string{"agentflow resumability attempt is not open"}, "agentflow resumability attempt %q is not open", attempt.ID)
	}
	if attempt.Owner != "golem" {
		return newIndexRefusal([]string{"agentflow resumability attempt is not owned by golem"},
			"agentflow resumability attempt %q is owned by %q, want %q", attempt.ID, attempt.Owner, "golem")
	}
	switch lease.State {
	case "live":
		if lease.ExpiresAt == nil || strings.TrimSpace(*lease.ExpiresAt) == "" {
			return golemText("agentflow live lease has no deadline")
		}
	case "no_deadline":
		if lease.ExpiresAt != nil {
			return golemText("agentflow no-deadline lease has a deadline")
		}
	case "expired":
		// AgentFlow lets a timed-out advisory attempt be blocked whatever its
		// lease (porcelain.py _timeout_close); an expired enforced one is
		// reclaim-only, which Golem never does.
		if state.State != "attempt_timed_out" || *lease.Policy != "advisory" || lease.ExpiresAt == nil || strings.TrimSpace(*lease.ExpiresAt) == "" {
			return newIndexRefusal([]string{"agentflow resumability lease state is not recoverable"}, "agentflow resumability lease state %q is not recoverable", lease.State)
		}
	default:
		return newIndexRefusal([]string{"agentflow resumability lease state is not recoverable"}, "agentflow resumability lease state %q is not recoverable", lease.State)
	}
	if state.State == "attempt_timed_out" {
		// The attempt can never complete; block-step is the close AgentFlow
		// allows this caller (agentflow#70). Golem never reclaims: AgentFlow
		// offers that only for an expired enforced lease, refused above.
		return validateAutomaticRecoveryAction(state, "block")
	}
	return validateAutomaticRecoveryAction(state, "continue")
}

// refuseCompletedStepAttempt refuses an open attempt on a step AgentFlow
// already counts completed: an amendment, such as a review amendment, that
// settlement would finish on its gates alone, without the work it was opened
// for (#652 D1). Status and resume run it on the projection they start from,
// not on an amendment resume opens itself. A timed-out one is only blocked, so
// it passes. So does an amendment an operator opened and recorded an edit in:
// the edit is the work, and settlement gates it (agentflow#103). If one of its
// gates failed, settlement would block the operator's attempt, so that stays
// refused.
func refuseCompletedStepAttempt(root string, state agentflow.NextActionState) error {
	projection := state.Resumability
	if projection == nil || projection.Attempt == nil || projection.Step == nil || projection.Step.Completed == nil ||
		!*projection.Step.Completed || state.State == "attempt_timed_out" {
		return nil
	}
	settleable, err := operatorAmendmentWithEdit(root, projection.Step.ID, projection.Attempt.ID)
	if err != nil {
		return err
	}
	if settleable && !hasFailedCommandGate(state) {
		return nil
	}
	return golemText("agentflow resumability open attempt belongs to a completed step")
}

// refuseReviewAmendmentReplacement refuses to replace an attempt of a step
// whose review-linked amendment never completed. Resume replaces an attempt
// with the step's own goal, so the review findings would go unaddressed while
// the replacement supersedes the amendment (agentflow#70; golem-integration.md
// review cycle). Read-only; it runs before resume blocks or amends anything.
func refuseReviewAmendmentReplacement(root string, state agentflow.NextActionState) error {
	if state.State != "attempt_timed_out" && state.State != "step_amendment_needed" {
		return nil
	}
	if state.Resumability == nil || state.Resumability.Step == nil {
		return newIndexRefusal([]string{"agentflow " + state.State + " projection has no step"}, "agentflow %s projection has no step", state.State)
	}
	step := state.Resumability.Step.ID
	review, err := unfinishedReviewAmendment(root, step)
	if err != nil || !review {
		return err
	}
	return newIndexRefusal([]string{
		"the step (resumability.step.id in golem -agentflow-status -json) has an unfinished review amendment",
		"resume would replace it with the step's own goal and drop the review findings, so it changes nothing",
		"block the attempt if it is still open, then address the findings in a new -review-manifest round over the same plan",
	}, "step %s has an unfinished review amendment; resume would replace it with the step's own goal and drop the review findings, so it changes nothing; block the attempt if it is still open, then address the findings in a new -review-manifest round over the same plan", step)
}

func validateAutomaticRecoveryAction(state agentflow.NextActionState, action string) error {
	projection := state.Resumability
	var matched *agentflow.ResumabilityRecoveryAction
	for i := range projection.RecoveryActions {
		if projection.RecoveryActions[i].Action != action {
			continue
		}
		if matched != nil {
			return newIndexRefusal([]string{"agentflow resumability has duplicate " + action + " actions"}, "agentflow resumability has duplicate %s actions", action)
		}
		matched = &projection.RecoveryActions[i]
	}
	// AgentFlow leaves amend to an operator when it cannot say whose an edit is,
	// or when a stopped attempt's edit was never verified (agentflow#73, #103).
	// That is a decision to surface, not a fault in the projection.
	if action == "amend" && matched != nil && matched.Allowed && !matched.Automatic && matched.BreakGlass != nil && !*matched.BreakGlass {
		amend := "to replace the attempt, run agentflow amend-step on the step from this workspace, record the edit in the new attempt, then resume"
		if advises(state, "amend-step") {
			amend = "to replace the attempt, run the amend-step AgentFlow advises with your AgentFlow executable from this workspace (" + advisoryFields(state) + " in golem -agentflow-status -json), record the edit in the new attempt, then resume"
		}
		return newIndexRefusal([]string{
			"an operator must decide whether to amend the step (resumability.step.id in golem -agentflow-status -json): AgentFlow does not allow it unattended",
			amend,
		}, "an operator must decide whether to amend step %s: AgentFlow does not allow it unattended; to replace the attempt, run its advised amend-step, record the edit in the new attempt, then resume", projection.Step.ID)
	}
	if matched == nil || !matched.Allowed || !matched.Automatic || matched.BreakGlass == nil || *matched.BreakGlass {
		return newIndexRefusal([]string{"agentflow resumability does not allow automatic non-break-glass " + action}, "agentflow resumability does not allow automatic non-break-glass %s", action)
	}
	return nil
}

func isEligibleUnclaimedStepState(state string) bool {
	switch state {
	case "pending", "blocked", "failed", "abandoned":
		return true
	default:
		return false
	}
}

func validateStatusRecovery(root string, state agentflow.NextActionState) error {
	if err := validateRecoveryProjection(state); err != nil {
		return err
	}
	if err := refuseCompletedStepAttempt(root, state); err != nil {
		return err
	}
	if resumeDisposition(state.State).action == resumeSerial {
		planBytes, err := os.ReadFile(filepath.Join(root, ".agent", "plan.lock.json"))
		if err != nil {
			return newIndexRefusal([]string{withErrno("golem could not read the locked plan .agent/plan.lock.json", err)}, "read Agentflow locked plan for recovery status: %w", err)
		}
		var plan agentflow.Plan
		if err := decodeAgentflowPlanJSON(planBytes, &plan); err != nil {
			return newIndexRefusal([]string{"golem could not parse the locked plan .agent/plan.lock.json"}, "parse Agentflow locked plan for recovery status: %w", err)
		}
		if err := agentflow.PreflightP0(&plan); err != nil {
			return newIndexRefusal([]string{"the locked plan .agent/plan.lock.json is not valid"}, "preflight Agentflow locked plan for recovery status: %w", err)
		}
		if err := validateTraceability(plan); err != nil {
			return err
		}
		if state.State == "validation_missing" {
			if _, _, err := projectedCommandGates(&plan, state); err != nil {
				return err
			}
		}
	}
	return validateRecoveryMutationSafety(state)
}

func validateResumeProjection(root string, planJSON []byte, state agentflow.NextActionState, approved *agentflow.WorkflowRecommendation) error {
	if err := validateRecoveryProjection(state); err != nil {
		return err
	}
	projection := state.Resumability
	planDigest, err := canonicalPlanJSONSHA256(planJSON)
	if err != nil {
		return newIndexRefusal([]string{"golem could not digest the task plan"}, "digest task plan for Agentflow resume: %w", err)
	}
	if projection.Contract.PlanSHA256 == "" || projection.Contract.PlanSHA256 != planDigest {
		return newIndexRefusal([]string{"the task plan does not match the plan in AgentFlow's resumability contract"}, "task plan does not match Agentflow resumability contract")
	}
	execution, err := os.ReadFile(filepath.Join(root, ".agent", "execution.contract.json"))
	if err != nil {
		return newIndexRefusal([]string{withErrno("golem could not read the execution contract .agent/execution.contract.json", err)}, "read Agentflow execution contract: %w", err)
	}
	executionDigest := fmt.Sprintf("%x", sha256.Sum256(execution))
	if projection.Contract.ExecutionContractSHA256 == "" || projection.Contract.ExecutionContractSHA256 != executionDigest {
		return newIndexRefusal([]string{"the execution contract .agent/execution.contract.json does not match AgentFlow's resumability contract"},
			"agentflow execution contract digest does not match resumability projection")
	}
	workflow, err := os.ReadFile(filepath.Join(root, ".agent", "workflow.contract.json"))
	if err != nil {
		return newIndexRefusal([]string{withErrno("golem could not read the workflow contract .agent/workflow.contract.json", err)}, "read Agentflow workflow contract: %w", err)
	}
	if err := agentflow.ValidateMaterializedWorkflowContract(workflow); err != nil {
		return newIndexRefusal([]string{"the workflow contract .agent/workflow.contract.json is not valid"}, "validate Agentflow workflow contract: %w", err)
	}
	if approved != nil {
		if err := approved.VerifyMaterializedWorkflowContract(workflow); err != nil {
			return newIndexRefusal([]string{"the workflow contract .agent/workflow.contract.json does not match the approved workflow handoff"}, "verify approved workflow handoff for resume: %w", err)
		}
	}
	return nil
}

func projectedCommandGates(plan *agentflow.Plan, state agentflow.NextActionState) ([]agentflow.CommandGate, []agentflow.ResumabilityGate, error) {
	if state.Resumability == nil || state.Resumability.Step == nil {
		return nil, nil, golemText("agentflow command-gate recovery requires a projected step")
	}
	step, ok := findStep(plan, state.Resumability.Step.ID)
	if !ok {
		return nil, nil, newIndexRefusal([]string{"agentflow returned a step the plan does not have"}, "agentflow returned unknown step %q", state.Resumability.Step.ID)
	}
	commands, err := agentflow.ExtractCommandGates(step)
	if err != nil {
		return nil, nil, err
	}
	// Positional pairing is proven by the joined-argv label check below, which
	// cannot distinguish two gates with identical argv. If Agentflow ever
	// reordered such twins with mixed satisfied/missing statuses, recovery
	// could re-run a satisfied receipt, so ambiguous duplicates fail closed.
	joined := make(map[string]struct{}, len(commands))
	for _, command := range commands {
		key := strings.Join(command.Argv, " ")
		if _, dup := joined[key]; dup {
			return nil, nil, newIndexRefusal([]string{"a plan step has two command gates with the same argv, so recovery cannot pair them with AgentFlow's gates"},
				"agentflow step %q has duplicate command-gate argv %q; positional recovery pairing would be ambiguous", step.ID, key)
		}
		joined[key] = struct{}{}
	}
	projected := make([]agentflow.ResumabilityGate, 0, len(state.Resumability.Gates))
	for _, gate := range state.Resumability.Gates {
		switch gate.Status {
		case "missing", "satisfied", "failed": // AgentFlow 1.0 verify_step's vocabulary (#652)
		default:
			return nil, nil, newIndexRefusal([]string{"agentflow reports a gate status golem does not know"}, "agentflow gate %q has unknown status %q", gate.Label, gate.Status)
		}
		switch gate.Kind {
		case "command":
			projected = append(projected, gate)
		case "inspection", "legacy":
			// Known non-command projections do not participate in argv pairing.
		default:
			return nil, nil, newIndexRefusal([]string{"agentflow reports a gate kind golem does not know"}, "agentflow gate %q has unknown kind %q", gate.Label, gate.Kind)
		}
	}
	if len(projected) != len(commands) {
		return nil, nil, newIndexRefusal([]string{fmt.Sprintf("agentflow projected %d command gates for %d plan gates", len(projected), len(commands))},
			"agentflow projected %d command gates for %d plan gates", len(projected), len(commands))
	}
	for i, command := range commands {
		if projected[i].Label != strings.Join(command.Argv, " ") {
			return nil, nil, newIndexRefusal([]string{fmt.Sprintf("agentflow command gate %d's label does not match the plan's argv", i)},
				"agentflow command gate %d label %q does not match plan argv", i, projected[i].Label)
		}
	}
	return commands, projected, nil
}

// resumeFailedGateBlockReason is the ledger reason when resume blocks an open
// attempt whose command gate AgentFlow reports failed (#652 A6). As with
// gateBlockReason, the gate's label stays out of the ledger.
const resumeFailedGateBlockReason = "golem: resume found failed command gate"

// resumeTimedOutBlockReason is the ledger reason when resume blocks an open
// attempt AgentFlow reports attempt_timed_out (agentflow#70).
const resumeTimedOutBlockReason = "golem: resume found timed-out gate"

// resumeAmendReason is the ledger reason when resume opens the replacement
// attempt AgentFlow reports step_amendment_needed for (agentflow#70).
const resumeAmendReason = "golem: resume replaces the step's attempt"

// hasFailedCommandGate reports whether a validation_missing projection holds a
// command gate AgentFlow reports failed: a nonzero exit, a run that
// risk_policy: block refused (exit_code null, decision "blocked"), or an
// attested receipt under strict policy (execution_coverage.py verify_step). An
// attempt with a timed-out gate reports attempt_timed_out instead (agentflow#70).
// AgentFlow credits an attempt's first matching receipt, so neither re-running
// the gate nor finish-step can settle that attempt (#652 A6).
func hasFailedCommandGate(state agentflow.NextActionState) bool {
	if state.State != "validation_missing" || state.Resumability == nil {
		return false
	}
	for _, gate := range state.Resumability.Gates {
		if gate.Kind == "command" && gate.Status == "failed" {
			return true
		}
	}
	return false
}

// validateRecoveryMutationSafety rejects finite enforced recovery when the
// fixed Agentflow operation is not atomic with its final lease check. A time
// estimate cannot prove safety: run may append lease_renewed after a pause,
// finish-step records verification before rechecking expiry, and complete-step
// checks expiry before taking the separate close lock. Advisory and no-deadline
// attempts do not have these races. It also rejects, under any enforce policy, a
// failed-gate attempt whose block would leave step_unclaimed (#652 A6).
func validateRecoveryMutationSafety(state agentflow.NextActionState) error {
	projection := state.Resumability
	if projection == nil || projection.Lease == nil || projection.Lease.Policy == nil || *projection.Lease.Policy != "enforce" {
		return nil
	}
	switch state.State {
	case "step_unclaimed":
		return golemText("agentflow resume blocks step_unclaimed under an enforced lease because claiming would enter non-atomic gate recovery")
	case "step_amendment_needed":
		return golemText("agentflow resume blocks step_amendment_needed under an enforced lease because amending would enter non-atomic gate recovery")
	case "attempt_timed_out":
		// Blocking leaves step_unclaimed or step_amendment_needed, which an
		// enforced lease refuses above, so refuse before the block.
		return golemText("agentflow resume blocks attempt_timed_out under an enforced lease because blocking the attempt would leave a step to claim or amend, which an enforced lease refuses")
	}
	if projection.Lease.State == "live" && projection.Lease.ExpiresAt != nil {
		switch state.State {
		case "validation_missing", "step_unverified", "step_uncompleted":
			return newIndexRefusal([]string{"agentflow resume blocks " + state.State + " under a finite enforced lease because Agentflow cannot guarantee duplicate-free, no-renew recovery"},
				"agentflow resume blocks %s under a finite enforced lease because Agentflow cannot guarantee duplicate-free, no-renew recovery", state.State)
		}
	}
	// #652 A6: blocking a failed-gate attempt leaves step_unclaimed, which the
	// first check refuses under any enforce policy, so refuse before the block.
	if hasFailedCommandGate(state) {
		return golemText("agentflow resume blocks validation_missing with a failed command gate under an enforced lease because blocking the attempt would leave step_unclaimed, which an enforced lease refuses")
	}
	return nil
}

func settleAgentflowAttempt(ctx context.Context, client afClient, plan *agentflow.Plan, state agentflow.NextActionState) (bool, error) {
	switch state.State {
	case "step_unclaimed", "step_amendment_needed", "run_unverified", "proof_missing", "complete":
		return false, nil
	case "validation_missing", "step_unverified", "step_uncompleted", "attempt_timed_out":
		// Settled below with fixed adapter methods.
	default:
		return false, fmt.Errorf("agentflow state %q has no automatic settlement", state.State)
	}
	if state.Resumability == nil || state.Resumability.Step == nil || state.Resumability.Attempt == nil {
		return false, fmt.Errorf("agentflow settlement requires a projected step and attempt")
	}
	stepID := state.Resumability.Step.ID
	attemptID := state.Resumability.Attempt.ID
	if state.StepID != nil && *state.StepID != stepID {
		return false, fmt.Errorf("agentflow settlement step %q does not match projection %q", *state.StepID, stepID)
	}

	switch state.State {
	case "attempt_timed_out":
		// AgentFlow 1.1 refuses to complete the attempt; blocking it lets a
		// replacement supersede its timed-out receipt (agentflow#60, #70).
		if err := recordBlocked(ctx, client, stepID, attemptID, resumeTimedOutBlockReason); err != nil {
			return true, newIndexRefusal(append([]string{"the attempt's command gate timed out"}, unconfirmedBlockFacts(err)...),
				"step %s attempt %s: gate timed out; %w", stepID, attemptID, err)
		}
	case "step_unverified":
		if err := client.FinishStep(ctx, stepID, attemptID); err != nil {
			return true, err
		}
	case "step_uncompleted":
		if err := client.CompleteStep(ctx, stepID, attemptID); err != nil {
			return true, err
		}
	case "validation_missing":
		commands, projected, err := projectedCommandGates(plan, state)
		if err != nil {
			return false, err
		}
		// #652 A6: a failed gate's receipt stays this attempt's (AgentFlow
		// credits the first matching one), so no gate run or finish-step can
		// settle it. Block it and run no gate, not even a missing one; the
		// serial loop then claims a new attempt and runs the model again.
		for i, command := range commands {
			if projected[i].Status != "failed" {
				continue
			}
			if err := recordBlocked(ctx, client, stepID, attemptID, resumeFailedGateBlockReason); err != nil {
				return true, newIndexRefusal(append([]string{"the attempt's command gate had already failed"}, unconfirmedBlockFacts(err)...),
					"step %s attempt %s: gate %q already failed; %w", stepID, attemptID, command.Label, err)
			}
			return true, nil
		}
		for i, command := range commands {
			if projected[i].Status != "missing" {
				continue
			}
			if err := client.RunGate(ctx, stepID, attemptID, command.Label, command.Argv); err != nil {
				return true, blockAttempt(ctx, client, stepID, attemptID, gateBlockReason, fmt.Errorf("gate %q failed: %w", command.Label, err))
			}
		}
		if err := client.FinishStep(ctx, stepID, attemptID); err != nil {
			return true, err
		}
	}
	return true, nil
}

// blockedDetail is resume's text for a state it refuses. Only
// file_receipts_missing has a way out to name (#774).
func blockedDetail(state agentflow.NextActionState, disposition recoveryDisposition) string {
	if state.State != "file_receipts_missing" {
		return disposition.description
	}
	return disposition.description + unrecordedFilesAdvice(state.Diagnostics)
}

// unrecordedFilesAdvice lists the files next-action reports unrecorded, then the
// operator's two ways past them (#774). A model that finds a stopped attempt's
// edit already right and writes nothing ends here.
func unrecordedFilesAdvice(diagnostics []string) string {
	files := ""
	if len(diagnostics) > 0 {
		files = " (" + strings.Join(diagnostics, "; ") + ")"
	}
	return files + ". To keep the files as they are, run the record-file-change command -agentflow-status shows for each one, then resume. To discard them, block the open attempt with agentflow block-step, then restore them, then resume; restoring first would settle the attempt on its gates without running the model"
}

// advises reports next-action advising the AgentFlow subcommand cmd: only then
// do its command and args fields hold that command (#917 R6, F2).
func advises(state agentflow.NextActionState, cmd string) bool {
	return len(state.Args) > 0 && state.Args[0] == cmd
}

// advisoryFields names the -json fields that hold next-action's advised
// command, each only when AgentFlow set it (#917 R2): "" when neither is.
func advisoryFields(state agentflow.NextActionState) string {
	switch command, args := state.Command != "", len(state.Args) > 0; {
	case command && args:
		return "fields command and args"
	case command:
		return "field command"
	case args:
		return "field args"
	}
	return ""
}

// attemptIDFields names the -json fields that hold the step and attempt ids
// to block, each only when the state golem holds has it (#917 F2): "" when
// neither is there.
func attemptIDFields(state agentflow.NextActionState) string {
	var step, attempt bool
	if p := state.Resumability; p != nil {
		step = p.Step != nil && strings.TrimSpace(p.Step.ID) != ""
		attempt = p.Attempt != nil && strings.TrimSpace(p.Attempt.ID) != ""
	}
	switch {
	case step && attempt:
		return " (step and attempt: resumability.step.id and resumability.attempt.id in golem -agentflow-status -json)"
	case step:
		return " (step: resumability.step.id in golem -agentflow-status -json)"
	case attempt:
		return " (attempt: resumability.attempt.id in golem -agentflow-status -json)"
	}
	return ""
}

// unrecordedFilesFacts is unrecordedFilesAdvice in golem's words (#917): the
// count of files next-action reports unrecorded, never their paths, then both
// ways past in the same order. Only an advisory that is record-file-change
// points at the exact command, which -json shows with its paths, and only ids
// the state holds are pointed to.
func unrecordedFilesFacts(state agentflow.NextActionState) []string {
	files := 0
	for _, diagnostic := range state.Diagnostics {
		if strings.HasPrefix(diagnostic, "unrecorded: ") {
			files++
		}
	}
	facts := []string{
		fmt.Sprintf("unrecorded files: %d", files),
		"to keep the files as they are, record each one with agentflow record-file-change, then resume",
		"to discard them, block the open attempt with agentflow block-step" + attemptIDFields(state) + ", then restore them, then resume; restoring first would settle the attempt on its gates without running the model",
	}
	if advises(state, "record-file-change") {
		facts = append(facts, "the exact record command is in golem -agentflow-status -json, "+advisoryFields(state)+"; run it from this workspace or with the same -root")
	}
	return facts
}

// resumeBlockedError is resume's refusal of a fail-closed state: lead names
// when it stopped, then the state and golem's disposition sentence, and for
// file_receipts_missing the ways past. Error() keeps format's text.
func resumeBlockedError(lead string, state agentflow.NextActionState, disposition recoveryDisposition, format string) error {
	facts := []string{lead + ": agentflow reports " + agentflowStateText(state.State), disposition.description}
	if state.State == "file_receipts_missing" {
		facts = append(facts, unrecordedFilesFacts(state)...)
	}
	return newIndexRefusal(facts, format, state.State, blockedDetail(state, disposition))
}

// retryContext tells a just-claimed attempt which in-scope files a stopped
// attempt left changed (#774). Without it, a model that finds the content
// already right writes nothing and the attempt stops before its gates. Paths
// are quoted, so a file name cannot add lines to the prompt.
func retryContext(state agentflow.NextActionState) string {
	if state.State != "file_receipts_missing" {
		return ""
	}
	var files []string
	for _, diagnostic := range state.Diagnostics {
		if path, ok := strings.CutPrefix(diagnostic, "unrecorded: "); ok {
			files = append(files, strconv.Quote(path))
		}
	}
	if len(files) == 0 {
		return ""
	}
	return "\n\nRetry context (authoritative Agentflow projection):\n" +
		"An earlier attempt of this step stopped after changing these in-scope files, and this attempt has not recorded them: " + strings.Join(files, ", ") + ".\n" +
		"Review each one. If it is wrong, fix it. If it is already right, confirm it with edit_file, giving the same unique text as old_string and new_string; that records the file without changing it. Write an empty file again with write_file. A file you leave untouched stops the step before its gates."
}

func (d *driver) resume(ctx context.Context, root string, planJSON []byte, approved *agentflow.WorkflowRecommendation) (agentflow.NextActionState, error) {
	// #612 R6: resume mutates, so it runs the base probe (version gate and the
	// base capability probes, including #611's block-step) before its first
	// next-action. It does not probe every command resume later uses.
	if err := d.af.Probe(ctx); err != nil {
		return agentflow.NextActionState{}, &agentflowUnavailableError{fmt.Errorf("agentflow unavailable: %w", err)}
	}
	state, err := d.af.NextAction(ctx)
	if err != nil {
		return agentflow.NextActionState{}, err
	}
	disposition := resumeDisposition(state.State)
	if disposition.action == failClosed {
		return agentflow.NextActionState{}, resumeBlockedError("resume stopped", state, disposition, "agentflow resume blocked in state %q: %s")
	}
	if err := validateResumeProjection(root, planJSON, state, approved); err != nil {
		return agentflow.NextActionState{}, err
	}
	if err := refuseCompletedStepAttempt(root, state); err != nil {
		return agentflow.NextActionState{}, err
	}
	if err := validateRecoveryMutationSafety(state); err != nil {
		return agentflow.NextActionState{}, err
	}
	if disposition.action == reportComplete {
		return state, nil
	}
	if err := refuseReviewAmendmentReplacement(root, state); err != nil {
		return agentflow.NextActionState{}, err
	}
	// #642 A9: no recovery of a root that retains a timed-out receipt no
	// attempt can supersede passes run verification, so refuse before any
	// mutation.
	if err := refuseUnrecoverableTimeout(root); err != nil {
		return agentflow.NextActionState{}, err
	}
	proof, err := newResumeProofGuard(ctx, d.af, root)
	if err != nil {
		return agentflow.NextActionState{}, err
	}

	settled, err := settleAgentflowAttempt(ctx, d.af, d.plan, state)
	if err != nil {
		return agentflow.NextActionState{}, err
	}
	if settled {
		progressed, err := d.af.NextAction(ctx)
		if err != nil {
			return agentflow.NextActionState{}, err
		}
		if progressed.State == state.State {
			return agentflow.NextActionState{}, fmt.Errorf("agentflow state %q did not progress after settlement", state.State)
		}
		if err := validateResumeProjection(root, planJSON, progressed, approved); err != nil {
			return agentflow.NextActionState{}, err
		}
		if err := validateRecoveryMutationSafety(progressed); err != nil {
			return agentflow.NextActionState{}, err
		}
		state = progressed
		switch state.State {
		case "complete":
			return state, nil
		case "step_unclaimed", "step_amendment_needed", "run_unverified", "proof_missing":
		case "proof_stale":
			// #689: the retained proof verified before settlement. The tail
			// also checks its bytes have not changed before replacing it;
			// proof_stale alone cannot establish either fact.
		default:
			disposition = resumeDisposition(state.State)
			if disposition.action == failClosed {
				return agentflow.NextActionState{}, resumeBlockedError("resume stopped after settlement", state, disposition, "agentflow resume blocked after settlement in state %q: %s")
			}
			return agentflow.NextActionState{}, fmt.Errorf("agentflow settlement progressed to unsupported in-flight state %q", state.State)
		}
	}

	previousBeforeRun := d.beforeRun
	d.beforeRun = func(ctx context.Context, _ agentflow.Step, _ string) (string, error) {
		claimed, err := d.af.NextAction(ctx)
		if err != nil {
			return "", err
		}
		return retryContext(claimed), nil
	}
	defer func() { d.beforeRun = previousBeforeRun }()
	previousBeforeGates := d.beforeGates
	d.beforeGates = func(ctx context.Context, step agentflow.Step, attempt string) error {
		projected, err := d.af.NextAction(ctx)
		if err != nil {
			return err
		}
		if projected.State == "file_receipts_missing" {
			return newIndexRefusal(append([]string{"the attempt ended without recording its changed files, so no gate ran and the attempt stays open"}, unrecordedFilesFacts(projected)...),
				"step %s attempt %s ended without recording its changed files, so no gate ran and the attempt stays open%s", step.ID, attempt, unrecordedFilesAdvice(projected.Diagnostics))
		}
		if projected.State != "validation_missing" {
			return fmt.Errorf("agentflow resumed step %q reached state %q before gates, want validation_missing", step.ID, projected.State)
		}
		if err := validateResumeProjection(root, planJSON, projected, approved); err != nil {
			return err
		}
		if projected.Resumability.Step.ID != step.ID || projected.Resumability.Attempt.ID != attempt {
			return fmt.Errorf("agentflow resumed gate projection identifies step %q attempt %q, want step %q attempt %q",
				projected.Resumability.Step.ID, projected.Resumability.Attempt.ID, step.ID, attempt)
		}
		_, gates, err := projectedCommandGates(d.plan, projected)
		if err != nil {
			return err
		}
		for _, gate := range gates {
			if gate.Status != "missing" {
				return fmt.Errorf("agentflow resumed step %q already has %s command gate %q; refusing duplicate execution", step.ID, gate.Status, gate.Label)
			}
		}
		return validateRecoveryMutationSafety(projected)
	}
	defer func() { d.beforeGates = previousBeforeGates }()
	if state.State == "step_amendment_needed" {
		// The serial loop never selects a completed step, so resume opens its
		// replacement attempt and runs the model for it here (agentflow#70).
		if err := d.amendCompletedStep(ctx, root, state); err != nil {
			return agentflow.NextActionState{}, err
		}
	}
	if err := d.runSerialSteps(ctx); err != nil {
		return agentflow.NextActionState{}, err
	}
	if _, err := d.finishRun(ctx, proof); err != nil {
		return agentflow.NextActionState{}, err
	}
	final, err := d.af.NextAction(ctx)
	if err != nil {
		return agentflow.NextActionState{}, err
	}
	if err := validateResumeProjection(root, planJSON, final, approved); err != nil {
		return agentflow.NextActionState{}, err
	}
	if final.State != "complete" {
		return agentflow.NextActionState{}, fmt.Errorf("agentflow resume finished in state %q, want complete", final.State)
	}
	return final, nil
}

// amendCompletedStep opens a replacement attempt for the completed step a
// step_amendment_needed state projects and runs it as the serial loop runs a
// claimed one: the step's own goal, then its gates and finish-step. It refuses
// a step with an unfinished review amendment first, also when settlement led
// here. validateRecoveryProjection has checked the step and that AgentFlow
// allows the amend. One amendment per resume: a second step that needs one
// stops resume at the step-work check before finish-run, and the next resume
// amends it.
func (d *driver) amendCompletedStep(ctx context.Context, root string, state agentflow.NextActionState) error {
	if err := refuseReviewAmendmentReplacement(root, state); err != nil {
		return err
	}
	stepID := state.Resumability.Step.ID
	step, ok := findStep(d.plan, stepID)
	if !ok {
		return fmt.Errorf("agentflow returned unknown step %q", stepID)
	}
	goal, err := stepGoal(d.plan, step)
	if err != nil {
		return err
	}
	attempt, err := d.af.AmendCompletedStep(ctx, stepID, resumeAmendReason)
	if err != nil {
		return err
	}
	return d.runAttempt(ctx, step, attempt, goal)
}

// renderAgentflowStatus prints the human status layout. showBlockers adds the
// current recorded blockers; only -agentflow-status passes it (#731 B5). A
// fail-closed disposition gets renderFailClosedStatus instead.
func renderAgentflowStatus(out io.Writer, state agentflow.NextActionState, proof *agentflow.ProofSummary, disposition recoveryDisposition, showBlockers bool) {
	if disposition.action == failClosed {
		renderFailClosedStatus(out, state, disposition)
		return
	}
	_, _ = fmt.Fprintf(out, "state: %s\nreason: %s\nblocking: %t\n", recoveryDisplayText(state.State), recoveryDisplayText(state.Reason), state.Blocking)
	if state.StepID != nil {
		_, _ = fmt.Fprintf(out, "step: %s\n", recoveryDisplayText(*state.StepID))
	}
	if state.Gate != nil {
		_, _ = fmt.Fprintf(out, "current gate: %s\n", recoveryDisplayText(*state.Gate))
	}
	if projection := state.Resumability; projection != nil {
		if state.StepID == nil && projection.Step != nil {
			_, _ = fmt.Fprintf(out, "step: %s\n", recoveryDisplayText(projection.Step.ID))
		}
		if projection.Attempt != nil {
			_, _ = fmt.Fprintf(out, "attempt: %s owner=%s open=%t\n", recoveryDisplayText(projection.Attempt.ID), recoveryDisplayText(projection.Attempt.Owner), projection.Attempt.Open)
		}
		if projection.Lease != nil {
			policy := "unknown"
			if projection.Lease.Policy != nil {
				policy = *projection.Lease.Policy
			}
			_, _ = fmt.Fprintf(out, "lease: policy=%s state=%s", recoveryDisplayText(policy), recoveryDisplayText(projection.Lease.State))
			if projection.Lease.ExpiresAt != nil {
				_, _ = fmt.Fprintf(out, " expires=%s", recoveryDisplayText(*projection.Lease.ExpiresAt))
			}
			_, _ = fmt.Fprintln(out)
		}
		for _, gate := range projection.Gates {
			_, _ = fmt.Fprintf(out, "gate: %s %s (%s)\n", recoveryDisplayText(gate.Kind), recoveryDisplayText(gate.Label), recoveryDisplayText(gate.Status))
		}
		for _, diagnostic := range projection.Diagnostics {
			_, _ = fmt.Fprintf(out, "diagnostic: [%s] %s", recoveryDisplayText(diagnostic.Code), recoveryDisplayText(diagnostic.Message))
			if diagnostic.Artifact != "" {
				_, _ = fmt.Fprintf(out, " (%s)", recoveryDisplayText(diagnostic.Artifact))
			}
			_, _ = fmt.Fprintln(out)
		}
	}
	for _, diagnostic := range state.Diagnostics {
		_, _ = fmt.Fprintf(out, "diagnostic: %s\n", recoveryDisplayText(diagnostic))
	}
	if showBlockers {
		renderRecordedBlockers(out, state.RecordedBlockers)
	}
	if state.Command != "" || len(state.Args) > 0 {
		_, _ = fmt.Fprintf(out, "advisory (display only): command=%q args=%q\n", state.Command, state.Args)
	}
	_, _ = fmt.Fprintf(out, "resume: %s\n", recoveryDisplayText(disposition.description))
	if proof != nil {
		_, _ = fmt.Fprintf(out, "proof: verified\nartifact: %s\nchecks: passed=%d warning=%d failed=%d not_run=%d skipped=%d not_applicable=%d total=%d\n",
			recoveryDisplayText(proof.Path), proof.Passed, proof.Warning, proof.Failed, proof.NotRun, proof.Skipped, proof.NotApplicable, proof.Total)
	}
}

// renderFailClosedStatus is the fail-closed status report (#917 F49, F53). It
// is built from golem's words only: the state when resumeDisposition knows
// it, counts of what the projection holds, and the refusing check's facts or
// the state's own disposition sentence; never a field AgentFlow wrote, and
// never d.description, which a refusing check does not set. For
// file_receipts_missing it adds the ways past.
func renderFailClosedStatus(out io.Writer, state agentflow.NextActionState, d recoveryDisposition) {
	steps, attempts, gates, diagnostics := 0, 0, 0, len(state.Diagnostics)
	if state.StepID != nil {
		steps = 1
	}
	if projection := state.Resumability; projection != nil {
		if projection.Step != nil {
			steps = 1
		}
		if projection.Attempt != nil {
			attempts = 1
		}
		gates, diagnostics = len(projection.Gates), diagnostics+len(projection.Diagnostics)
	}
	_, _ = fmt.Fprintf(out, "state: %s\nblocking: true\n", agentflowStateText(state.State))
	_, _ = fmt.Fprintf(out, "projection: steps=%d attempts=%d gates=%d diagnostics=%d recorded_blockers=%d (see golem -agentflow-status -json)\n",
		steps, attempts, gates, diagnostics, len(agentflow.ParseRecordedBlockers(state.RecordedBlockers).Current))
	own := resumeDisposition(state.State)
	switch {
	case d.blockErr != nil:
		_, _ = fmt.Fprintf(out, "resume: blocked: %s\n", describeFailure(d.blockErr).line("golem could not confirm the run can resume"))
	case own.action == failClosed:
		_, _ = fmt.Fprintf(out, "resume: %s\n", own.description)
		if state.State == "file_receipts_missing" {
			for _, fact := range unrecordedFilesFacts(state) {
				_, _ = fmt.Fprintln(out, fact)
			}
		}
	default:
		_, _ = fmt.Fprintln(out, "resume: blocked: golem could not confirm the run can resume")
	}
}

// renderResumeResult prints a successful resume's final state. It shares the
// status layout but not the recorded blockers, which belong to
// -agentflow-status (#731 B5).
func renderResumeResult(out io.Writer, final agentflow.NextActionState, summary agentflow.ProofSummary) {
	renderAgentflowStatus(out, final, &summary, resumeDisposition(final.State), false)
}

// recordedBlockerReasonRunes caps a blocker reason before escaping, so an
// escape sequence is never split (#731 B3).
const recordedBlockerReasonRunes = 200

// renderRecordedBlockers prints next-action's current recorded blockers, one
// line each, then one line for any entries it could not read (#731 B2-B3).
// Display only: nothing branches on them.
func renderRecordedBlockers(out io.Writer, raw json.RawMessage) {
	blockers := agentflow.ParseRecordedBlockers(raw)
	if blockers.NotAnArray {
		_, _ = fmt.Fprintln(out, "recorded blockers: not shown (recorded_blockers is not an array); see -agentflow-status -json")
		return
	}
	for _, b := range blockers.Current {
		at := ""
		if b.RecordedAt != nil {
			at = " at " + recoveryDisplayText(*b.RecordedAt)
		}
		owner := "no owner"
		if b.AttemptOwner != nil {
			owner = "owner " + recoveryDisplayText(*b.AttemptOwner)
		}
		reason := "(no reason)"
		if b.Reason != nil {
			reason = *b.Reason
			if runes := []rune(reason); len(runes) > recordedBlockerReasonRunes {
				reason = string(runes[:recordedBlockerReasonRunes]) + "..."
			}
			reason = recoveryDisplayText(reason)
		}
		_, _ = fmt.Fprintf(out, "recorded blocker: %s/%s %s%s (%s): %s\n",
			recoveryDisplayText(b.StepID), recoveryDisplayText(b.AttemptID), recoveryDisplayText(b.Event), at, owner, reason)
	}
	if blockers.Malformed > 0 {
		_, _ = fmt.Fprintf(out, "recorded blockers: %d malformed entries not shown; see -agentflow-status -json\n", blockers.Malformed)
	}
}

func recoveryDisplayText(value string) string {
	quoted := previewText(value)
	return quoted[1 : len(quoted)-1]
}
