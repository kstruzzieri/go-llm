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
	"strings"
	"syscall"
	"testing"

	"github.com/kstruzzieri/go-llm/agent"
	"github.com/kstruzzieri/go-llm/agentflow"
)

// Golem's fixed words for status and resume reports (#917), written out so a
// test never derives its expectation from the code under test.
const (
	unrecordedKeepText    = "to keep the files as they are, record each one with agentflow record-file-change, then resume"
	unrecordedDiscardText = "to discard them, block the open attempt with agentflow block-step (step and attempt: resumability.step.id and resumability.attempt.id in golem -agentflow-status -json), then restore them, then resume; restoring first would settle the attempt on its gates without running the model"
	// The discard way past with only the ids the state holds (#917 F2).
	unrecordedDiscardStepText = "to discard them, block the open attempt with agentflow block-step (step: resumability.step.id in golem -agentflow-status -json), then restore them, then resume; restoring first would settle the attempt on its gates without running the model"
	unrecordedDiscardNoIDText = "to discard them, block the open attempt with agentflow block-step, then restore them, then resume; restoring first would settle the attempt on its gates without running the model"
	unrecordedRecordText      = "the exact record command is in golem -agentflow-status -json, fields command and args; run it from this workspace or with the same -root"
	// The record pointer when AgentFlow set args and no command (#917 R2).
	unrecordedRecordArgsText = "the exact record command is in golem -agentflow-status -json, field args; run it from this workspace or with the same -root"
	timeoutRepairText        = "preserve the complete .agent/ directory by archiving it outside the working tree, then initialize and validate a new run; do not delete individual receipts"
	historyRepairText        = "run -agentflow-status to see whether -agentflow-resume can continue it, or move .agent/ aside to start over"
	incompatibleRepair       = "finish that run, or build its proof, with the AgentFlow version that wrote it, then move .agent/ aside before starting an AgentFlow 1.x run"
	stepWorkRepairText       = "no proof was built; run -agentflow-status to see whether -agentflow-resume can recover it"
	operatorAmendLead        = "an operator must decide whether to amend the step (resumability.step.id in golem -agentflow-status -json): AgentFlow does not allow it unattended"
	// operatorAmendFacts is the refusal when next-action advises amend-step,
	// as AgentFlow does; operatorAmendManualFacts names no JSON field, for an
	// advisory that is absent or another command (#917 F2).
	operatorAmendFacts       = operatorAmendLead + "; to replace the attempt, run the amend-step AgentFlow advises with your AgentFlow executable from this workspace (fields command and args in golem -agentflow-status -json), record the edit in the new attempt, then resume"
	operatorAmendArgsFacts   = operatorAmendLead + "; to replace the attempt, run the amend-step AgentFlow advises with your AgentFlow executable from this workspace (field args in golem -agentflow-status -json), record the edit in the new attempt, then resume"
	operatorAmendManualFacts = operatorAmendLead + "; to replace the attempt, run agentflow amend-step on the step from this workspace, record the edit in the new attempt, then resume"
	reviewAmendmentFacts     = "the step (resumability.step.id in golem -agentflow-status -json) has an unfinished review amendment; resume would replace it with the step's own goal and drop the review findings, so it changes nothing; block the attempt if it is still open, then address the findings in a new -review-manifest round over the same plan"
)

// projectionLine is the fail-closed report's counts line.
func projectionLine(steps, attempts, gates, diagnostics, blockers int) string {
	return fmt.Sprintf("projection: steps=%d attempts=%d gates=%d diagnostics=%d recorded_blockers=%d (see golem -agentflow-status -json)\n",
		steps, attempts, gates, diagnostics, blockers)
}

// timeoutReceiptText is the human words for an unrecoverable timeout receipt
// on line of .agent/command-receipts.jsonl.
func timeoutReceiptText(line int) string {
	return fmt.Sprintf("the retained timeout receipt at .agent/command-receipts.jsonl line %d in this workspace cannot be superseded by a later attempt, so this workspace's ledger cannot pass AgentFlow run verification; ", line) + timeoutRepairText
}

// nativeErrnoWords is the OS's own words for the errno in err, which a real
// call made, so an expectation holds on every platform (#917 F6).
func nativeErrnoWords(t *testing.T, err error) string {
	t.Helper()
	var errno syscall.Errno
	if !errors.As(err, &errno) {
		t.Fatalf("fixture: %v carries no errno", err)
	}
	return errno.Error()
}

// missingWords stands in a row's wanted line for missingPathWords, and
// dirWords for dirReadWords.
const (
	missingWords = "<missing path words>"
	dirWords     = "<directory read words>"
)

// dirReadWords is the OS's words for reading a folder as a file. Darwin's
// words for a missing path are the spelling a hard-coded errno would use, so
// a row that reads a folder is the one that tells the two apart there
// (#917 R6).
func dirReadWords(t *testing.T) string {
	t.Helper()
	return nativeErrnoWords(t, nativeReadError(t, t.TempDir()))
}

// errnoWordsIn replaces want's errno placeholders with the OS's words.
func errnoWordsIn(t *testing.T, want string) string {
	t.Helper()
	if strings.Contains(want, missingWords) {
		want = strings.ReplaceAll(want, missingWords, missingPathWords(t))
	}
	if strings.Contains(want, dirWords) {
		want = strings.ReplaceAll(want, dirWords, dirReadWords(t))
	}
	return want
}

// replaceWithDir swaps the file at path for an empty folder.
func replaceWithDir(t *testing.T, path string) {
	t.Helper()
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(path, 0o700); err != nil {
		t.Fatal(err)
	}
}

// nativeReadError is the OS's error for reading path, which must fail.
func nativeReadError(t *testing.T, path string) error {
	t.Helper()
	_, err := os.ReadFile(path)
	if err == nil {
		t.Fatalf("fixture: %s is readable", path)
	}
	return err
}

// missingPathWords is the OS's words for a path that does not exist.
func missingPathWords(t *testing.T) string {
	t.Helper()
	_, err := os.Stat(filepath.Join(t.TempDir(), "missing"))
	return nativeErrnoWords(t, err)
}

// nonEmptyDirWords is the OS's words for removing a folder that holds a file.
func nonEmptyDirWords(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "stray"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	return nativeErrnoWords(t, os.Remove(dir))
}

func mustJSON(t *testing.T, v any) []byte {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// statusOver runs -agentflow-status over payload at root and returns its
// stdout, exit code and stderr diagnostic.
func statusOver(t *testing.T, root string, payload []byte, jsonOutput bool) (string, int, string) {
	t.Helper()
	var out bytes.Buffer
	err := runAgentflowStatusWithRunner(context.Background(), &out, root, jsonOutput, &recoveryRunner{payload: payload})
	diagnostic := ""
	if exit := (*agentflowStatusExit)(nil); errors.As(err, &exit) {
		diagnostic = exit.diagnostic
	}
	return out.String(), statusExitCode(t, err), diagnostic
}

// hostileBlocker is one current recorded blocker whose every string field
// holds the marker (#917 R4): the parser takes any non-empty step_id,
// attempt_id and event, and any string reason, recorded_at and owner.
func hostileBlocker() []any {
	return []any{map[string]any{"step_id": hostileText, "attempt_id": hostileText, "event": hostileText, "reason": hostileText,
		"recorded_at": hostileText, "attempt_owner": hostileText, "superseded_by": nil}}
}

// withHostileFreeText puts the marker in every next-action field no status
// route validates: reason, gate, command, args after the first, top-level
// diagnostics, recorded blockers.
func withHostileFreeText(payload map[string]any, args []any, diagnostics []any) {
	payload["reason"], payload["gate"], payload["command"] = hostileText, hostileText, hostileText
	payload["args"], payload["diagnostics"], payload["recorded_blockers"] = args, diagnostics, hostileBlocker()
}

// withHostileProjection puts the marker in every free-text field of f's
// projection: the step and attempt identity and states, the lease, the agent,
// the contract digests, one gate, the recovery actions and one diagnostic.
func withHostileProjection(f *resumeFixture) {
	f.payload["step_id"] = hostileText
	projection := f.projection()
	projection["agent_id"] = hostileText
	contract := projection["contract"].(map[string]any)
	contract["plan_sha256"], contract["execution_contract_sha256"] = hostileText, hostileText
	step := projection["step"].(map[string]any)
	step["id"], step["state"] = hostileText, hostileText
	attempt := projection["attempt"].(map[string]any)
	attempt["id"], attempt["owner"], attempt["state"] = hostileText, hostileText, hostileText
	lease := projection["lease"].(map[string]any)
	lease["policy"], lease["state"], lease["expires_at"] = hostileText, hostileText, hostileText
	projection["gates"] = []any{map[string]any{"kind": hostileText, "label": hostileText, "status": hostileText}}
	projection["recovery_actions"] = []any{map[string]any{"action": hostileText, "allowed": true, "automatic": true, "break_glass": false, "reason": hostileText}}
	projection["diagnostics"] = []any{map[string]any{"code": hostileText, "message": hostileText, "artifact": hostileText}}
}

// TestFailClosedRoutes: a fail-closed status report is built from golem's
// words and counts, never a field AgentFlow wrote (#917 F49, F53); JSON mode
// still relays AgentFlow's exact bytes.
func TestFailClosedRoutes(t *testing.T) {
	missingDiagnostics := []any{"unrecorded: " + hostileText, "unrecorded: src/b" + hostileText, "lease: " + hostileText}
	// missingReceipts holds the marker in every free-text field it carries
	// (#917 M55); edit, when set, then changes the projection.
	missingReceipts := func(args []any, edit func(f *resumeFixture)) func(t *testing.T) (string, []byte) {
		return func(t *testing.T) (string, []byte) {
			f := newResumeFixture(t)
			_ = f.attemptState(t, "file_receipts_missing", nil)
			withHostileFreeText(f.payload, args, missingDiagnostics)
			withHostileProjection(&f)
			if edit != nil {
				edit(&f)
			}
			return f.root, mustJSON(t, f.payload)
		}
	}
	missingWays := "resume: blocked by missing file receipts\nunrecorded files: 2\n" + unrecordedKeepText + "\n"
	missingHead := "state: file_receipts_missing\nblocking: true\n" + projectionLine(1, 1, 1, 4, 1) + missingWays + unrecordedDiscardText + "\n"
	for _, tt := range []struct {
		name  string
		setup func(t *testing.T) (root string, payload []byte)
		want  string
	}{
		{name: "malformed projection", setup: func(t *testing.T) (string, []byte) {
			payload := map[string]any{"state": "file_receipts_missing", "blocking": "bad", "step_id": hostileText}
			withHostileFreeText(payload, []any{"record-file-change", hostileText}, missingDiagnostics)
			return t.TempDir(), mustJSON(t, payload)
		}, want: "state: file_receipts_missing\nblocking: true\n" + projectionLine(1, 0, 0, 3, 1) +
			"resume: blocked: agentflow's next-action projection is malformed\n"},
		{name: "inconsistent proof", setup: func(t *testing.T) (string, []byte) {
			f := newResumeFixture(t)
			f.useAdvisoryLease()
			_ = f.noAttemptState(t, "complete", false)
			withHostileFreeText(f.payload, []any{hostileText}, []any{hostileText})
			writeAgentFile(t, f.root, "proof-pack.json", `{"checks":[{"status":"failed"},{"status":"passed"}]}`)
			return f.root, mustJSON(t, f.payload)
		}, want: "state: complete\nblocking: true\n" + projectionLine(0, 0, 0, 1, 1) +
			"resume: blocked: the proof summary is inconsistent with the complete state; the proof has 1 failed check\n"},
		{name: "unknown state", setup: func(t *testing.T) (string, []byte) {
			f := newResumeFixture(t)
			_ = f.attemptState(t, "validation_missing", nil)
			withHostileFreeText(f.payload, []any{"record-file-change", hostileText}, []any{"unrecorded: " + hostileText})
			withHostileProjection(&f)
			f.payload["state"] = hostileText
			return f.root, mustJSON(t, f.payload)
		}, want: "state: an unrecognized state\nblocking: true\n" + projectionLine(1, 1, 1, 2, 1) +
			"resume: unknown Agentflow state; update Golem before recovery\n"},
		{name: "missing receipts with a record advisory", setup: missingReceipts([]any{"record-file-change", "--step", hostileText}, nil),
			want: missingHead + unrecordedRecordText + "\n"},
		// The pointer names only the fields AgentFlow set (#917 R2); with no
		// args there is no record advisory to point to (the row below).
		{name: "missing receipts with a record advisory in args only", setup: missingReceipts([]any{"record-file-change", "--step", hostileText}, func(f *resumeFixture) {
			delete(f.payload, "command")
		}), want: missingHead + unrecordedRecordArgsText + "\n"},
		{name: "missing receipts without args", setup: missingReceipts([]any{}, nil), want: missingHead},
		{name: "missing receipts with record-file-change later", setup: missingReceipts([]any{"block-step", "record-file-change"}, nil), want: missingHead},
		// The discard way past points only to the ids the state holds (#917 F2).
		{name: "missing receipts without an attempt", setup: missingReceipts([]any{}, func(f *resumeFixture) {
			f.projection()["attempt"] = nil
		}), want: "state: file_receipts_missing\nblocking: true\n" + projectionLine(1, 0, 1, 4, 1) + missingWays + unrecordedDiscardStepText + "\n"},
		{name: "missing receipts with blank ids", setup: missingReceipts([]any{}, func(f *resumeFixture) {
			f.projection()["step"].(map[string]any)["id"] = " "
			f.projection()["attempt"].(map[string]any)["id"] = ""
		}), want: "state: file_receipts_missing\nblocking: true\n" + projectionLine(1, 1, 1, 4, 1) + missingWays + unrecordedDiscardNoIDText + "\n"},
		{name: "missing receipts without a resumability object", setup: func(t *testing.T) (string, []byte) {
			payload := map[string]any{"state": "file_receipts_missing", "blocking": true, "step_id": hostileText, "resumability": nil}
			withHostileFreeText(payload, []any{"record-file-change", hostileText}, missingDiagnostics)
			return t.TempDir(), mustJSON(t, payload)
		}, want: "state: file_receipts_missing\nblocking: true\n" + projectionLine(1, 0, 0, 3, 1) + missingWays + unrecordedDiscardNoIDText + "\n" + unrecordedRecordText + "\n"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			root, payload := tt.setup(t)
			human, code, diagnostic := statusOver(t, root, payload, false)
			if code != 3 || diagnostic != "" || human != tt.want {
				t.Fatalf("exit %d diagnostic %q, human:\n%s\nwant exit 3 and:\n%s", code, diagnostic, human, tt.want)
			}
			assertNoHostile(t, human)
			relayed, code, diagnostic := statusOver(t, root, payload, true)
			if code != 3 || diagnostic != "" || relayed != string(payload) {
				t.Fatalf("JSON exit %d diagnostic %q output %q; want 3, none and the payload", code, diagnostic, relayed)
			}
		})
	}
}

// TestStatusNonFailClosedUnchanged: a resumable and a verified-complete status
// keep their layout byte for byte (bytes captured before #917 PR B).
func TestStatusNonFailClosedUnchanged(t *testing.T) {
	t.Run("resumable", func(t *testing.T) {
		f := newResumeFixture(t)
		f.useAdvisoryLease()
		_ = f.attemptState(t, "validation_missing", []agentflow.ResumabilityGate{
			{Kind: "command", Label: "go test ./...", Status: "missing"},
			{Kind: "command", Label: "go vet ./...", Status: "satisfied"},
		})
		f.payload["gate"] = "unit-tests"
		f.payload["diagnostics"] = []string{"lease: renewed", "note: kept"}
		f.payload["recorded_blockers"] = json.RawMessage("[" + currentBlockerJSON + "]")
		human, code, _ := statusOver(t, f.root, mustJSON(t, f.payload), false)
		const want = "state: validation_missing\nreason: validation_missing\nblocking: true\nstep: P1\ncurrent gate: unit-tests\nattempt: A1 owner=golem open=true\nlease: policy=advisory state=no_deadline\ngate: command go test ./... (missing)\ngate: command go vet ./... (satisfied)\ndiagnostic: lease: renewed\ndiagnostic: note: kept\nrecorded blocker: P1/A1 blocked at 2026-10-31T15:30:06+00:00 (owner golem): golem: gate execution failed\nadvisory (display only): command=\"sh\" args=[\"-c\" \"touch /tmp/advisory-must-not-run\"]\nresume: settle missing command gates, then continue serially\n"
		if code != 2 || human != want {
			t.Fatalf("exit %d, human:\n%q\nwant exit 2 and:\n%q", code, human, want)
		}
	})
	t.Run("verified complete", func(t *testing.T) {
		f := newResumeFixture(t)
		f.useAdvisoryLease()
		_ = f.noAttemptState(t, "complete", false)
		writeAgentFile(t, f.root, "proof-pack.json", `{"checks":[{"status":"passed"},{"status":"warning"},{"status":"not_run"}]}`)
		human, code, _ := statusOver(t, f.root, mustJSON(t, f.payload), false)
		want := "state: complete\nreason: complete\nblocking: true\nlease: policy=advisory state=not_applicable\nresume: report verified proof without mutation\nproof: verified\nartifact: " +
			filepath.Join(f.root, ".agent", "proof-pack.json") + "\nchecks: passed=1 warning=1 failed=0 not_run=1 skipped=0 not_applicable=0 total=3\n"
		if code != 0 || human != want {
			t.Fatalf("exit %d, human:\n%q\nwant exit 0 and:\n%q", code, human, want)
		}
	})
}

// writeLockedPlan replaces root's .agent/plan.lock.json with plan.
func writeLockedPlan(t *testing.T, root string, plan *agentflow.Plan) {
	t.Helper()
	writeAgentFile(t, root, "plan.lock.json", string(mustJSON(t, plan)))
}

// TestStatusCheckReasons: each recovery check status runs names its reason in
// golem's words, through the status report, while its Error() keeps today's
// text with AgentFlow's and the ledger's values (#917 g2).
func TestStatusCheckReasons(t *testing.T) {
	missingGates := []agentflow.ResumabilityGate{
		{Kind: "command", Label: "go test ./...", Status: "missing"},
		{Kind: "command", Label: "go vet ./...", Status: "missing"},
	}
	setGates := func(gates ...map[string]any) func(*testing.T, *resumeFixture) {
		return func(_ *testing.T, f *resumeFixture) {
			list := make([]any, len(gates))
			for i, g := range gates {
				list[i] = g
			}
			f.projection()["gates"] = list
		}
	}
	gate := func(kind, label, status string) map[string]any {
		return map[string]any{"kind": kind, "label": label, "status": status}
	}
	attempt := func(f *resumeFixture) map[string]any { return f.projection()["attempt"].(map[string]any) }
	step := func(f *resumeFixture) map[string]any { return f.projection()["step"].(map[string]any) }
	timeoutRows := func(t *testing.T, f *resumeFixture) {
		receipt := mustJSON(t, map[string]any{"schema_version": "1.0.0", "id": "CR1", "step_id": "P1", "attempt_id": hostileText, "decision": "timeout", "timed_out": true})
		writeAgentFile(t, f.root, "command-receipts.jsonl", string(receipt)+"\n")
		claimed := mustJSON(t, map[string]any{"schema_version": "1.0.0", "step_id": "P1", "attempt_id": hostileText, "event": "claimed"})
		unknown := mustJSON(t, map[string]any{"schema_version": "1.0.0", "step_id": "P1", "attempt_id": hostileText, "event": hostileText})
		writeAgentFile(t, f.root, "step-runs.jsonl", string(claimed)+"\n"+string(unknown)+"\n")
	}
	type row struct {
		name     string
		enforce  bool
		setup    func(t *testing.T, f *resumeFixture)
		producer func(t *testing.T, f resumeFixture) error // nil: validateStatusRecovery
		wantErr  func(t *testing.T, f resumeFixture) string
		want     string
	}
	fixed := func(s string) func(*testing.T, resumeFixture) string {
		return func(*testing.T, resumeFixture) string { return s }
	}
	rows := []row{
		{name: "unlocked contract", setup: func(_ *testing.T, f *resumeFixture) {
			f.projection()["contract"].(map[string]any)["locked"] = false
		}, wantErr: fixed("agentflow resumability contract is not locked"), want: "agentflow resumability contract is not locked"},
		{name: "foreign agent", setup: func(_ *testing.T, f *resumeFixture) { f.projection()["agent_id"] = hostileText },
			wantErr: fixed(fmt.Sprintf("agentflow resumability agent is %q, want %q", hostileText, "golem")),
			want:    "agentflow resumability agent is not golem"},
		{name: "step mismatch", setup: func(_ *testing.T, f *resumeFixture) { f.payload["step_id"] = hostileText },
			wantErr: fixed(fmt.Sprintf("agentflow next-action step %q does not match resumability step %q", hostileText, "P1")),
			want:    "agentflow next-action step does not match the resumability step"},
		{name: "attempt required", setup: func(_ *testing.T, f *resumeFixture) { f.projection()["attempt"] = nil },
			wantErr: fixed(`agentflow state "validation_missing" requires an open attempt`),
			want:    "agentflow state validation_missing requires an open attempt"},
		{name: "step and attempt states differ", setup: func(_ *testing.T, f *resumeFixture) { step(f)["state"] = hostileText },
			wantErr: fixed(fmt.Sprintf("agentflow resumability step state %q does not match attempt state %q", hostileText, "claimed")),
			want:    "agentflow resumability step state does not match the attempt state"},
		{name: "attempt state", setup: func(_ *testing.T, f *resumeFixture) { step(f)["state"], attempt(f)["state"] = hostileText, hostileText },
			wantErr: fixed(fmt.Sprintf("agentflow validation_missing attempt has state %q", hostileText)),
			want:    "agentflow validation_missing attempt has a state recovery cannot continue"},
		{name: "closed attempt", setup: func(_ *testing.T, f *resumeFixture) { attempt(f)["id"], attempt(f)["open"] = hostileText, false },
			wantErr: fixed(fmt.Sprintf("agentflow resumability attempt %q is not open", hostileText)),
			want:    "agentflow resumability attempt is not open"},
		{name: "foreign owner", setup: func(_ *testing.T, f *resumeFixture) { attempt(f)["id"], attempt(f)["owner"] = hostileText, hostileText },
			wantErr: fixed(fmt.Sprintf("agentflow resumability attempt %q is owned by %q, want %q", hostileText, hostileText, "golem")),
			want:    "agentflow resumability attempt is not owned by golem"},
		{name: "lease state", setup: func(_ *testing.T, f *resumeFixture) { f.projection()["lease"].(map[string]any)["state"] = hostileText },
			wantErr: fixed(fmt.Sprintf("agentflow resumability lease state %q is not recoverable", hostileText)),
			want:    "agentflow resumability lease state is not recoverable"},
		{name: "duplicate continue", setup: func(_ *testing.T, f *resumeFixture) {
			actions := f.projection()["recovery_actions"].([]any)
			f.projection()["recovery_actions"] = append(actions, actions[0])
		}, wantErr: fixed("agentflow resumability has duplicate continue actions"), want: "agentflow resumability has duplicate continue actions"},
		{name: "continue not allowed", setup: func(_ *testing.T, f *resumeFixture) {
			f.projection()["recovery_actions"].([]any)[0].(map[string]any)["allowed"] = false
		}, wantErr: fixed("agentflow resumability does not allow automatic non-break-glass continue"),
			want: "agentflow resumability does not allow automatic non-break-glass continue"},
		{name: "completed step", setup: func(_ *testing.T, f *resumeFixture) {
			f.payload["step_id"], step(f)["id"], step(f)["completed"] = hostileText, hostileText, true
		}, wantErr: fixed("agentflow resumability open attempt belongs to a completed step"),
			want: "agentflow resumability open attempt belongs to a completed step"},
		{name: "plan read", setup: func(t *testing.T, f *resumeFixture) {
			if err := os.Remove(filepath.Join(f.root, ".agent", "plan.lock.json")); err != nil {
				t.Fatal(err)
			}
		}, wantErr: func(t *testing.T, f resumeFixture) string {
			return "read Agentflow locked plan for recovery status: " + nativeReadError(t, filepath.Join(f.root, ".agent", "plan.lock.json")).Error()
		}, want: "golem could not read the locked plan .agent/plan.lock.json (" + missingWords + ")"},
		{name: "plan is a folder", setup: func(t *testing.T, f *resumeFixture) {
			replaceWithDir(t, filepath.Join(f.root, ".agent", "plan.lock.json"))
		}, wantErr: func(t *testing.T, f resumeFixture) string {
			return "read Agentflow locked plan for recovery status: " + nativeReadError(t, filepath.Join(f.root, ".agent", "plan.lock.json")).Error()
		}, want: "golem could not read the locked plan .agent/plan.lock.json (" + dirWords + ")"},
		{name: "plan parse", setup: func(t *testing.T, f *resumeFixture) {
			writeAgentFile(t, f.root, "plan.lock.json", `{"objective":"`+hostileMarker)
		}, wantErr: func(t *testing.T, _ resumeFixture) string {
			var plan agentflow.Plan
			err := decodeAgentflowPlanJSON([]byte(`{"objective":"`+hostileMarker), &plan)
			if err == nil {
				t.Fatal("malformed plan decoded")
			}
			return "parse Agentflow locked plan for recovery status: " + err.Error()
		}, want: "golem could not parse the locked plan .agent/plan.lock.json"},
		{name: "plan preflight", setup: func(t *testing.T, f *resumeFixture) {
			plan := recoveryPlan()
			plan.Steps[0].ID = hostileText
			plan.Steps[0].Gates[0].Kind = "inspection"
			writeLockedPlan(t, f.root, plan)
		}, wantErr: func(t *testing.T, _ resumeFixture) string {
			plan := recoveryPlan()
			plan.Steps[0].ID = hostileText
			plan.Steps[0].Gates[0].Kind = "inspection"
			err := agentflow.PreflightP0(plan)
			if err == nil || !strings.Contains(err.Error(), hostileMarker) {
				t.Fatalf("preflight err = %v, want one naming the hostile step", err)
			}
			return "preflight Agentflow locked plan for recovery status: " + err.Error()
		}, want: "the locked plan .agent/plan.lock.json is not valid"},
		{name: "traceability", setup: func(t *testing.T, f *resumeFixture) {
			plan := recoveryPlan()
			plan.Steps[0].CriterionIDs = []string{hostileText}
			writeLockedPlan(t, f.root, plan)
		}, wantErr: func(t *testing.T, _ resumeFixture) string {
			plan := recoveryPlan()
			plan.Steps[0].CriterionIDs = []string{hostileText}
			ds := agentflow.TraceabilityDiagnostics(*plan)
			if len(ds) != 1 || !strings.Contains(ds[0].Message, hostileMarker) {
				t.Fatalf("traceability diagnostics = %v, want one naming the marker", ds)
			}
			return "invalid locked plan traceability; [" + ds[0].Code + "] " + ds[0].Message
		}, want: "the plan's traceability is not valid; traceability diagnostics: 1"},
		{name: "unknown plan step", setup: func(_ *testing.T, f *resumeFixture) {
			f.payload["step_id"], step(f)["id"] = hostileText, hostileText
		}, wantErr: fixed(fmt.Sprintf("agentflow returned unknown step %q", hostileText)),
			want: "agentflow returned a step the plan does not have"},
		{name: "unknown gate status", setup: setGates(gate("command", "go test ./...", "missing"), gate("command", hostileText, hostileText)),
			wantErr: fixed(fmt.Sprintf("agentflow gate %q has unknown status %q", hostileText, hostileText)),
			want:    "agentflow reports a gate status golem does not know"},
		{name: "unknown gate kind", setup: setGates(gate(hostileText, hostileText, "missing")),
			wantErr: fixed(fmt.Sprintf("agentflow gate %q has unknown kind %q", hostileText, hostileText)),
			want:    "agentflow reports a gate kind golem does not know"},
		{name: "gate count", setup: setGates(gate("command", "go test ./...", "missing")),
			wantErr: fixed("agentflow projected 1 command gates for 2 plan gates"), want: "agentflow projected 1 command gates for 2 plan gates"},
		{name: "gate label", setup: setGates(gate("command", hostileText, "missing"), gate("command", "go vet ./...", "missing")),
			wantErr: fixed(fmt.Sprintf("agentflow command gate 0 label %q does not match plan argv", hostileText)),
			want:    "agentflow command gate 0's label does not match the plan's argv"},
		// #917 F5, M54: the duplicate-argv refusal's Error() names the step and
		// the argv; the formatted projection refusals name AgentFlow's states.
		{name: "duplicate gate argv", setup: func(t *testing.T, f *resumeFixture) {
			plan := recoveryPlan()
			plan.Steps[0].ID = hostileText
			plan.Steps[0].Gates[0].Run = []string{"echo", hostileText}
			plan.Steps[0].Gates[1].Run = []string{"echo", hostileText}
			writeLockedPlan(t, f.root, plan)
			f.payload["step_id"], step(f)["id"] = hostileText, hostileText
			setGates(gate("command", "echo "+hostileText, "missing"), gate("command", "echo "+hostileText, "missing"))(t, f)
		}, wantErr: fixed(fmt.Sprintf("agentflow step %q has duplicate command-gate argv %q; positional recovery pairing would be ambiguous", hostileText, "echo "+hostileText)),
			want: "a plan step has two command gates with the same argv, so recovery cannot pair them with AgentFlow's gates"},
		{name: "run state projects a step", setup: func(t *testing.T, f *resumeFixture) {
			_ = f.noAttemptState(t, "run_unverified", true)
			f.payload["step_id"], step(f)["id"] = hostileText, hostileText
		}, wantErr: fixed(`agentflow state "run_unverified" unexpectedly projects a step`),
			want: "agentflow state run_unverified unexpectedly projects a step"},
		{name: "unclaimed state projects an open attempt", setup: func(_ *testing.T, f *resumeFixture) {
			f.payload["state"] = "step_unclaimed"
			attempt(f)["id"], attempt(f)["owner"] = hostileText, hostileText
		}, wantErr: fixed(`agentflow state "step_unclaimed" unexpectedly projects an open attempt`),
			want: "agentflow state step_unclaimed unexpectedly projects an open attempt"},
		{name: "uncompleted attempt not verified", setup: func(_ *testing.T, f *resumeFixture) {
			f.payload["state"] = "step_uncompleted"
			step(f)["state"], attempt(f)["state"] = hostileText, hostileText
		}, wantErr: fixed(fmt.Sprintf("agentflow step_uncompleted attempt has state %q, want verified", hostileText)),
			want: "agentflow step_uncompleted attempt is not verified"},
		{name: "timed-out attempt state", setup: func(_ *testing.T, f *resumeFixture) {
			f.payload["state"] = "attempt_timed_out"
			step(f)["state"], attempt(f)["state"] = hostileText, hostileText
		}, wantErr: fixed(fmt.Sprintf("agentflow attempt_timed_out attempt has state %q", hostileText)),
			want: "agentflow attempt_timed_out attempt has a state recovery cannot continue"},
		{name: "expired lease", setup: func(_ *testing.T, f *resumeFixture) {
			lease := f.projection()["lease"].(map[string]any)
			lease["state"], lease["expires_at"] = "expired", "2000-01-01T00:00:00Z"
		}, wantErr: fixed(`agentflow resumability lease state "expired" is not recoverable`),
			want: "agentflow resumability lease state is not recoverable"},
		{name: "finite enforced lease", enforce: true,
			wantErr: fixed("agentflow resume blocks validation_missing under a finite enforced lease because Agentflow cannot guarantee duplicate-free, no-renew recovery"),
			want:    "agentflow resume blocks validation_missing under a finite enforced lease because Agentflow cannot guarantee duplicate-free, no-renew recovery"},
		{name: "unknown ledger event", setup: timeoutRows,
			producer: func(_ *testing.T, f resumeFixture) error { return refuseUnrecoverableTimeout(f.root) },
			wantErr:  fixed(fmt.Sprintf("attempt %q has an event this Golem does not know (%q)", hostileText, hostileText)),
			want:     "the step-run ledger .agent/step-runs.jsonl records an attempt event this Golem does not know; update Golem"},
		{name: "proof check status", setup: func(t *testing.T, f *resumeFixture) {
			_ = f.noAttemptState(t, "complete", false)
			writeAgentFile(t, f.root, "proof-pack.json", string(mustJSON(t, map[string]any{"checks": []any{map[string]any{"status": hostileText}}})))
		}, producer: func(_ *testing.T, f resumeFixture) error {
			_, err := verifiedAgentflowProofSummary(context.Background(), agentflow.NewOwnedClient(&recoveryRunner{}, f.root, "golem"))
			return err
		}, wantErr: fixed(fmt.Sprintf("parse Agentflow proof summary: unknown check status %q", hostileText)),
			want: "the proof summary is inconsistent with the complete state; the proof summary could not be read"},
	}
	for _, tt := range rows {
		t.Run(tt.name, func(t *testing.T) {
			f := newResumeFixture(t)
			if !tt.enforce {
				f.useAdvisoryLease()
			}
			_ = f.attemptState(t, "validation_missing", missingGates)
			if tt.setup != nil {
				tt.setup(t, &f)
			}
			var err error
			if tt.producer != nil {
				err = tt.producer(t, f)
			} else {
				err = validateStatusRecovery(f.root, f.state(t))
			}
			if want := tt.wantErr(t, f); err == nil || err.Error() != want {
				t.Fatalf("producer err = %v\nwant %s", err, want)
			}
			human, code, _ := statusOver(t, f.root, mustJSON(t, f.payload), false)
			if want := "\nresume: blocked: " + errnoWordsIn(t, tt.want) + "\n"; code != 3 || !strings.Contains(human, want) {
				t.Fatalf("exit %d, human:\n%s\nwant exit 3 and line %q", code, human, want)
			}
			assertNoHostile(t, human)
			if strings.Contains(human, f.root) {
				t.Fatalf("status names the root:\n%s", human)
			}
		})
	}
}

// TestReviewAmendmentNoStep: refuseReviewAmendmentReplacement's "projection
// has no step" refusal, which validateRecoveryProjection keeps any writer
// from reaching, names only the state it checked (#917 M54).
func TestReviewAmendmentNoStep(t *testing.T) {
	for _, state := range []string{"attempt_timed_out", "step_amendment_needed"} {
		for _, projection := range []*agentflow.ResumabilityProjection{nil, {}} {
			err := refuseReviewAmendmentReplacement(t.TempDir(), agentflow.NextActionState{State: state, Resumability: projection})
			if want := "agentflow " + state + " projection has no step"; err == nil || err.Error() != want {
				t.Fatalf("err = %v, want %q", err, want)
			}
			if got, want := describeFailure(err).line("golem could not confirm the run can resume"), "agentflow "+state+" projection has no step"; got != want {
				t.Fatalf("human words = %q, want %q", got, want)
			}
		}
	}
}

// TestResumeContractMismatch: resume names which contract failed, never a
// digest (#917).
func TestResumeContractMismatch(t *testing.T) {
	for _, tt := range []struct {
		name     string
		mutate   func(t *testing.T, f *resumeFixture)
		approved bool
		wantErr  func(t *testing.T, f resumeFixture) string
		want     string
	}{
		{name: "task plan", mutate: func(_ *testing.T, f *resumeFixture) {
			f.projection()["contract"].(map[string]any)["plan_sha256"] = strings.Repeat("0", 64)
		}, wantErr: func(*testing.T, resumeFixture) string {
			return "task plan does not match Agentflow resumability contract"
		},
			want: "the task plan does not match the plan in AgentFlow's resumability contract"},
		{name: "execution contract", mutate: func(_ *testing.T, f *resumeFixture) {
			f.projection()["contract"].(map[string]any)["execution_contract_sha256"] = strings.Repeat("0", 64)
		}, wantErr: func(*testing.T, resumeFixture) string {
			return "agentflow execution contract digest does not match resumability projection"
		}, want: "the execution contract .agent/execution.contract.json does not match AgentFlow's resumability contract"},
		// #917 F6, M59: a missing contract's Error() and errno words come from
		// the OS's own error for the same path, never a hard-coded spelling.
		{name: "missing execution contract", mutate: func(t *testing.T, f *resumeFixture) {
			if err := os.Remove(filepath.Join(f.root, ".agent", "execution.contract.json")); err != nil {
				t.Fatal(err)
			}
		}, wantErr: func(t *testing.T, f resumeFixture) string {
			return "read Agentflow execution contract: " + nativeReadError(t, filepath.Join(f.root, ".agent", "execution.contract.json")).Error()
		}, want: "golem could not read the execution contract .agent/execution.contract.json (" + missingWords + ")"},
		{name: "missing workflow contract", mutate: func(t *testing.T, f *resumeFixture) {
			if err := os.Remove(filepath.Join(f.root, ".agent", "workflow.contract.json")); err != nil {
				t.Fatal(err)
			}
		}, wantErr: func(t *testing.T, f resumeFixture) string {
			return "read Agentflow workflow contract: " + nativeReadError(t, filepath.Join(f.root, ".agent", "workflow.contract.json")).Error()
		}, want: "golem could not read the workflow contract .agent/workflow.contract.json (" + missingWords + ")"},
		// A folder at the contract path gives words a hard-coded errno
		// cannot match on any platform (#917 R6).
		{name: "execution contract is a folder", mutate: func(t *testing.T, f *resumeFixture) {
			replaceWithDir(t, filepath.Join(f.root, ".agent", "execution.contract.json"))
		}, wantErr: func(t *testing.T, f resumeFixture) string {
			return "read Agentflow execution contract: " + nativeReadError(t, filepath.Join(f.root, ".agent", "execution.contract.json")).Error()
		}, want: "golem could not read the execution contract .agent/execution.contract.json (" + dirWords + ")"},
		{name: "workflow contract is a folder", mutate: func(t *testing.T, f *resumeFixture) {
			replaceWithDir(t, filepath.Join(f.root, ".agent", "workflow.contract.json"))
		}, wantErr: func(t *testing.T, f resumeFixture) string {
			return "read Agentflow workflow contract: " + nativeReadError(t, filepath.Join(f.root, ".agent", "workflow.contract.json")).Error()
		}, want: "golem could not read the workflow contract .agent/workflow.contract.json (" + dirWords + ")"},
		{name: "task plan digest", mutate: func(t *testing.T, f *resumeFixture) {
			f.planJSON = mustJSON(t, []string{hostileText})
		}, wantErr: func(*testing.T, resumeFixture) string {
			return "digest task plan for Agentflow resume: plan must be a JSON object"
		}, want: "golem could not digest the task plan"},
		{name: "malformed workflow contract", mutate: func(t *testing.T, f *resumeFixture) {
			writeAgentFile(t, f.root, "workflow.contract.json", `{`)
		}, wantErr: func(t *testing.T, _ resumeFixture) string {
			err := agentflow.ValidateMaterializedWorkflowContract([]byte(`{`))
			if err == nil {
				t.Fatal("malformed workflow contract validated")
			}
			return "validate Agentflow workflow contract: " + err.Error()
		}, want: "the workflow contract .agent/workflow.contract.json is not valid"},
		{name: "approved handoff", approved: true, wantErr: func(t *testing.T, f resumeFixture) string {
			workflow, err := os.ReadFile(filepath.Join(f.root, ".agent", "workflow.contract.json"))
			if err != nil {
				t.Fatal(err)
			}
			recommendation := defaultWorkflowRecommendation()
			recommendation.Contract.ReviewDepth = "deep"
			err = recommendation.VerifyMaterializedWorkflowContract(workflow)
			if err == nil {
				t.Fatal("mismatched handoff verified")
			}
			return "verify approved workflow handoff for resume: " + err.Error()
		}, want: "the workflow contract .agent/workflow.contract.json does not match the approved workflow handoff"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			f := newResumeFixture(t)
			f.useAdvisoryLease()
			_ = f.attemptState(t, "validation_missing", []agentflow.ResumabilityGate{
				{Kind: "command", Label: "go test ./...", Status: "missing"},
				{Kind: "command", Label: "go vet ./...", Status: "missing"},
			})
			contract := f.projection()["contract"].(map[string]any)
			digests := []string{contract["plan_sha256"].(string), contract["execution_contract_sha256"].(string), strings.Repeat("0", 64)}
			if tt.mutate != nil {
				tt.mutate(t, &f)
			}
			var approved *agentflow.WorkflowRecommendation
			if tt.approved {
				recommendation := defaultWorkflowRecommendation()
				recommendation.Contract.ReviewDepth = "deep"
				approved = &recommendation
			}
			d := &driver{af: &fakeAF{nextActions: []agentflow.NextActionState{f.state(t)}}, plan: recoveryPlan()}
			_, err := d.resume(context.Background(), f.root, f.planJSON, approved)
			if want := tt.wantErr(t, f); err == nil || err.Error() != want {
				t.Fatalf("resume err = %v\nwant %s", err, want)
			}
			line := resumeLine(err)
			want := "agentflow resume failed: " + errnoWordsIn(t, tt.want) + "\n"
			if line != want {
				t.Fatalf("resume line = %q\nwant %q", line, want)
			}
			if strings.Contains(line, hostileMarker) {
				t.Fatalf("resume line shows the marker: %q", line)
			}
			for _, digest := range digests {
				if strings.Contains(line, digest) {
					t.Fatalf("resume line shows a digest: %q", line)
				}
			}
		})
	}
}

// lockedReviewRoot is a root holding plan locked, an execution contract and one
// step-run row: execution history a same-plan -review-manifest round may run
// over.
func lockedReviewRoot(t *testing.T, plan agentflow.Plan) string {
	t.Helper()
	root := t.TempDir()
	var locked map[string]any
	if err := json.Unmarshal(mustJSON(t, plan), &locked); err != nil {
		t.Fatal(err)
	}
	locked["locked"], locked["locked_at"] = true, "2026-10-10T00:00:00+00:00"
	writeAgentFile(t, root, "plan.lock.json", string(mustJSON(t, locked)))
	writeAgentFile(t, root, "execution.contract.json", v1Contract)
	writeAgentFile(t, root, "step-runs.jsonl", v1Row+"\n")
	return root
}

// reviewFlags is a -plan run of plan with a -review-manifest.
func reviewFlags(t *testing.T, plan agentflow.Plan) flags {
	t.Helper()
	f := flags{planPath: filepath.Join(t.TempDir(), "plan.json"), reviewManifest: filepath.Join(t.TempDir(), "review-manifest.json")}
	if err := os.WriteFile(f.planPath, mustJSON(t, plan), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(f.reviewManifest, []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	return f
}

// mainFatalLine is main's final stderr for err, and its exit code.
func mainFatalLine(t *testing.T, err error) string {
	t.Helper()
	var stderr bytes.Buffer
	if code := finishCLI(err, fatalContext{}, &stderr); code != 1 {
		t.Fatalf("exit = %d, want 1", code)
	}
	if !describeFailure(err).recognized() {
		t.Fatalf("err %v carries no golem facts", err)
	}
	return stderr.String()
}

// TestAgentflowRepairsKept: each repair golem names survives as golem's own
// words through its real writer, with no step id, receipt id or root, while
// Error() keeps today's text (#917 F51).
func TestAgentflowRepairsKept(t *testing.T) {
	hostileStep := func(f *resumeFixture) {
		f.payload["step_id"] = hostileText
		f.projection()["step"].(map[string]any)["id"] = hostileText
	}
	operatorState := func(args ...any) func(t *testing.T, f *resumeFixture) {
		return func(t *testing.T, f *resumeFixture) {
			_ = amendmentNeededState(t, f)
			hostileStep(f)
			f.projection()["recovery_actions"].([]any)[1].(map[string]any)["automatic"] = false
			if len(args) > 0 {
				f.payload["command"], f.payload["args"] = "agentflow "+hostileText, args
			}
		}
	}
	// argsOnly is operatorState's advisory with no command (#917 R2).
	argsOnly := func(args ...any) func(t *testing.T, f *resumeFixture) {
		return func(t *testing.T, f *resumeFixture) {
			operatorState(args...)(t, f)
			delete(f.payload, "command")
		}
	}
	// commandOnly advises amend-step in command alone: args, which names the
	// subcommand, is empty, so golem gives the manual words (#917 R2).
	commandOnly := func(t *testing.T, f *resumeFixture) {
		operatorState()(t, f)
		f.payload["command"], f.payload["args"] = "agentflow amend-step "+hostileText, []any{}
	}
	operatorErr := "an operator must decide whether to amend step " + hostileText + ": AgentFlow does not allow it unattended; to replace the attempt, run its advised amend-step, record the edit in the new attempt, then resume"
	reviewState := func(t *testing.T, f *resumeFixture) {
		_ = amendmentNeededState(t, f)
		hostileStep(f)
		writeAgentFile(t, f.root, "step-runs.jsonl", strings.ReplaceAll(reviewAmendmentRows, `"step_id":"P1"`, `"step_id":`+string(mustJSON(t, hostileText))))
	}
	reviewErr := "step " + hostileText + " has an unfinished review amendment; resume would replace it with the step's own goal and drop the review findings, so it changes nothing; block the attempt if it is still open, then address the findings in a new -review-manifest round over the same plan"
	for _, tt := range []struct {
		name    string
		state   func(t *testing.T, f *resumeFixture)
		wantErr string
		want    string
	}{
		{"operator decision without an advisory", operatorState(), operatorErr, operatorAmendManualFacts},
		{"operator decision advising amend-step", operatorState("amend-step", hostileText, "--reason", hostileText), operatorErr, operatorAmendFacts},
		{"operator decision advising another command", operatorState("claim-step", hostileText), operatorErr, operatorAmendManualFacts},
		{"operator decision advising amend-step later", operatorState("block-step", "amend-step"), operatorErr, operatorAmendManualFacts},
		{"operator decision advising amend-step in args only", argsOnly("amend-step", hostileText), operatorErr, operatorAmendArgsFacts},
		{"operator decision advising amend-step in command only", commandOnly, operatorErr, operatorAmendManualFacts},
		{"review amendment", reviewState, reviewErr, reviewAmendmentFacts},
	} {
		t.Run(tt.name+"/status", func(t *testing.T) {
			f := newResumeFixture(t)
			f.useAdvisoryLease()
			tt.state(t, &f)
			human, code, _ := statusOver(t, f.root, mustJSON(t, f.payload), false)
			if want := "\nresume: blocked: " + tt.want + "\n"; code != 3 || !strings.Contains(human, want) {
				t.Fatalf("exit %d, human:\n%s\nwant exit 3 and line %q", code, human, want)
			}
			assertNoHostile(t, human)
		})
		t.Run(tt.name+"/resume", func(t *testing.T) {
			f := newResumeFixture(t)
			f.useAdvisoryLease()
			tt.state(t, &f)
			d := &driver{af: &fakeAF{nextActions: []agentflow.NextActionState{f.state(t)}}, plan: recoveryPlan()}
			_, err := d.resume(context.Background(), f.root, f.planJSON, nil)
			if err == nil || err.Error() != tt.wantErr {
				t.Fatalf("resume err = %v\nwant %s", err, tt.wantErr)
			}
			if line, want := resumeLine(err), "agentflow resume failed: "+tt.want+"\n"; line != want {
				t.Fatalf("resume line = %q\nwant %q", line, want)
			}
		})
	}

	// The receipt id passes receiptIDPattern and the root is reached through a
	// symlink: the report names neither, only golem's file and line.
	timeoutRoot := func(t *testing.T) (resumeFixture, string) {
		f := newResumeFixture(t)
		f.useAdvisoryLease()
		_ = f.attemptState(t, "validation_missing", []agentflow.ResumabilityGate{
			{Kind: "command", Label: "go test ./...", Status: "missing"},
			{Kind: "command", Label: "go vet ./...", Status: "missing"},
		})
		receipt := strings.ReplaceAll(timeoutReceiptCR1, `"id":"CR1"`, `"id":"`+hostileMarker+`"`)
		writeAgentFile(t, f.root, "command-receipts.jsonl", exitOneReceiptCR1+"\n"+receipt+"\n")
		link := filepath.Join(t.TempDir(), "link-"+hostileMarker)
		if err := os.Symlink(f.root, link); err != nil {
			t.Fatal(err)
		}
		return f, link
	}
	t.Run("retained timeout/status", func(t *testing.T) {
		f, link := timeoutRoot(t)
		if err := refuseUnrecoverableTimeout(link); err == nil || err.Error() != wantTimeoutReport(link, hostileMarker) {
			t.Fatalf("err = %v\nwant %s", err, wantTimeoutReport(link, hostileMarker))
		}
		human, code, _ := statusOver(t, link, mustJSON(t, f.payload), false)
		if want := "\nresume: blocked: " + timeoutReceiptText(2) + "\n"; code != 3 || !strings.Contains(human, want) {
			t.Fatalf("exit %d, human:\n%s\nwant exit 3 and line %q", code, human, want)
		}
		assertNoHostile(t, human)
		if strings.Contains(human, f.root) || strings.Contains(human, link) {
			t.Fatalf("status names the root:\n%s", human)
		}
	})
	t.Run("retained timeout/resume", func(t *testing.T) {
		f, link := timeoutRoot(t)
		d := &driver{af: &fakeAF{nextActions: []agentflow.NextActionState{f.state(t)}}, plan: recoveryPlan()}
		_, err := d.resume(context.Background(), link, f.planJSON, nil)
		if err == nil || err.Error() != wantTimeoutReport(link, hostileMarker) {
			t.Fatalf("resume err = %v\nwant %s", err, wantTimeoutReport(link, hostileMarker))
		}
		if line, want := resumeLine(err), "agentflow resume failed: "+timeoutReceiptText(2)+"\n"; line != want {
			t.Fatalf("resume line = %q\nwant %q", line, want)
		}
	})

	t.Run("execution history/-plan", func(t *testing.T) {
		root := t.TempDir()
		writeAgentFile(t, root, "plan.lock.json", v1Lock)
		writeAgentFile(t, root, "execution.contract.json", v1Contract)
		_, err := runFreshTaskOverFixture(t, root, flags{})
		const want = "refusing a fresh -plan run: .agent/ holds AgentFlow execution history (.agent/execution.contract.json); " + historyRepairText
		if err == nil || err.Error() != want {
			t.Fatalf("err = %v\nwant %s", err, want)
		}
		if line := mainFatalLine(t, err); line != "golem: "+want+"\n" {
			t.Fatalf("fatal line = %q", line)
		}
	})
	t.Run("execution history/-goal", func(t *testing.T) {
		root := t.TempDir()
		writeAgentFile(t, root, "step-runs.jsonl", v1Row+"\n")
		caller := &scriptCaller{responses: []agent.ModelResult{submitPlanCall(validIRJSON(t))}}
		err := runAgentflowAuthorWithClient(context.Background(), &bytes.Buffer{}, &bytes.Buffer{}, nil, newTestSession(t, caller, root), flags{goal: "x", goalSet: true}, root, &stubLocker{}, nil)
		const want = "refusing to plan: .agent/ holds AgentFlow execution history (.agent/step-runs.jsonl has 1 entries); " + historyRepairText
		if err == nil || err.Error() != want {
			t.Fatalf("err = %v\nwant %s", err, want)
		}
		if line := mainFatalLine(t, err); line != "golem: "+want+"\n" {
			t.Fatalf("fatal line = %q", line)
		}
	})
	t.Run("incompatible schema_version", func(t *testing.T) {
		root := t.TempDir()
		writeAgentFile(t, root, "execution.contract.json", string(mustJSON(t, map[string]any{"schema_version": hostileText})))
		_, err := runFreshTaskOverFixture(t, root, flags{})
		want := fmt.Sprintf("this workspace holds incompatible AgentFlow state (.agent/execution.contract.json schema_version %q); ", hostileText) + incompatibleRepair
		if err == nil || err.Error() != want {
			t.Fatalf("err = %v\nwant %s", err, want)
		}
		line := mainFatalLine(t, err)
		if want := "golem: this workspace holds incompatible AgentFlow state (.agent/execution.contract.json with an unsupported schema_version); " + incompatibleRepair + "\n"; line != want {
			t.Fatalf("fatal line = %q\nwant %q", line, want)
		}
		assertNoHostile(t, line)
	})
	plan := agentflow.Compile(validTraceableIR())
	t.Run("review round over a different plan", func(t *testing.T) {
		other := plan
		other.Objective = "a different plan"
		root := lockedReviewRoot(t, plan)
		_, err := runFreshTaskOverFixture(t, root, reviewFlags(t, other))
		const history = "refusing a fresh -plan run: .agent/ holds AgentFlow execution history (.agent/execution.contract.json); " + historyRepairText
		const hint = "; a -review-manifest round over this history needs the same plan as .agent/plan.lock.json"
		if err == nil || err.Error() != history+hint {
			t.Fatalf("err = %v\nwant %s", err, history+hint)
		}
		if line := mainFatalLine(t, err); line != "golem: "+history+hint+"\n" {
			t.Fatalf("fatal line = %q", line)
		}
	})
	t.Run("review round over an unrecoverable timeout", func(t *testing.T) {
		root := lockedReviewRoot(t, plan)
		writeAgentFile(t, root, "command-receipts.jsonl", strings.ReplaceAll(timeoutReceiptCR1, `"id":"CR1"`, `"id":"`+hostileMarker+`"`)+"\n")
		_, err := runFreshTaskOverFixture(t, root, reviewFlags(t, plan))
		if want := "refusing a -review-manifest round: " + wantTimeoutReport(root, hostileMarker); err == nil || err.Error() != want {
			t.Fatalf("err = %v\nwant %s", err, want)
		}
		line := mainFatalLine(t, err)
		if want := "golem: " + timeoutReceiptText(1) + "; the -review-manifest round was refused\n"; line != want {
			t.Fatalf("fatal line = %q\nwant %q", line, want)
		}
		assertNoHostile(t, line)
	})

	t.Run("step work remains", func(t *testing.T) {
		for _, tt := range []struct {
			next agentflow.NextStepExplanation
			want string
		}{
			{agentflow.NextStepExplanation{ReasonCode: agentflow.NextStepOpenAttempts, Diagnostics: []string{"step " + hostileText + " has open attempt A1"}},
				"agentflow reports open attempts and no eligible step; agentflow diagnostics: 1; " + stepWorkRepairText},
			{agentflow.NextStepExplanation{ReasonCode: agentflow.NextStepDependenciesUnmet},
				"agentflow reports unmet step dependencies and no eligible step; " + stepWorkRepairText},
		} {
			af := &fakeAF{explanations: []agentflow.NextStepExplanation{tt.next}}
			d := &driver{af: af, plan: reviewPlan(), planPath: "plan.json", out: io.Discard}
			_, err := d.run(context.Background())
			why := ""
			if len(tt.next.Diagnostics) > 0 {
				why = " (" + strings.Join(tt.next.Diagnostics, "; ") + ")"
			}
			if want := fmt.Sprintf("agentflow reports no eligible step while step work remains: reason_code %q%s; ", tt.next.ReasonCode, why) + stepWorkRepairText; err == nil || err.Error() != want {
				t.Fatalf("err = %v\nwant %s", err, want)
			}
			if line, want := taskLine(err), "agentflow task failed: "+tt.want+"\n"; line != want {
				t.Fatalf("task line = %q\nwant %q", line, want)
			}
		}
	})
	t.Run("before finish-run", func(t *testing.T) {
		stepID := hostileText
		check := &agentflow.CommandError{Cmd: "next-action", Exit: 1, Stderr: hostileText}
		for _, tt := range []struct {
			name    string
			af      *fakeAF
			wantErr string
			want    string
		}{
			{"step work", &fakeAF{nextActions: []agentflow.NextActionState{{State: "validation_missing", StepID: &stepID}}},
				fmt.Sprintf("agentflow still reports step work before finish-run: state %q step %q; ", "validation_missing", hostileText) + stepWorkRepairText,
				"agentflow still reports step work before finish-run (validation_missing); " + stepWorkRepairText},
			{"unknown state", &fakeAF{nextActions: []agentflow.NextActionState{{State: hostileText}}},
				fmt.Sprintf("agentflow still reports step work before finish-run: state %q; ", hostileText) + stepWorkRepairText,
				"agentflow still reports step work before finish-run (an unrecognized state); " + stepWorkRepairText},
			{"failing proof", &fakeAF{nextActions: []agentflow.NextActionState{{State: "proof_failing"}}},
				"agentflow reports a failing proof before finish-run; finish-run would replace it, so no proof was built; inspect .agent/proof-pack.json, move it out of the workspace, then run -agentflow-status to see whether -agentflow-resume can build a new proof",
				"agentflow reports a failing proof before finish-run; finish-run would replace it, so no proof was built; inspect .agent/proof-pack.json, move it out of the workspace, then run -agentflow-status to see whether -agentflow-resume can build a new proof"},
			{"check failed", &fakeAF{nextActions: []agentflow.NextActionState{{State: "run_unverified"}}, failAt: map[string]error{"next-action": check}},
				"check step work before finish-run: " + check.Error(),
				"golem could not check for step work before finish-run: agentflow next-action exited 1"},
		} {
			t.Run(tt.name, func(t *testing.T) {
				d := &driver{af: tt.af, plan: reviewPlan(), planPath: "plan.json", out: io.Discard,
					runStep: func(context.Context, agentflow.Step, string, string) error { return nil }}
				_, err := d.run(context.Background())
				if err == nil || err.Error() != tt.wantErr {
					t.Fatalf("err = %v\nwant %s", err, tt.wantErr)
				}
				line := taskLine(err)
				if want := "agentflow task failed: " + tt.want + "\n"; line != want {
					t.Fatalf("task line = %q\nwant %q", line, want)
				}
				assertNoHostile(t, line)
			})
		}
		// Its immediate child is next-action's error itself: errors.Is would
		// also accept an extra wrapper between them (#917 F5).
		d := &driver{af: &fakeAF{nextActions: []agentflow.NextActionState{{State: "run_unverified"}}, failAt: map[string]error{"next-action": check}},
			plan: reviewPlan(), planPath: "plan.json", out: io.Discard, runStep: func(context.Context, agentflow.Step, string, string) error { return nil }}
		if _, err := d.run(context.Background()); errors.Unwrap(err) != error(check) {
			t.Fatalf("the step-work check unwraps to %v (%T), want next-action's error itself", errors.Unwrap(err), errors.Unwrap(err))
		}
	})

	t.Run("proof repairs", func(t *testing.T) {
		resumeWithProof := func(t *testing.T, proof func(root string), af *fakeAF) error {
			f := newResumeFixture(t)
			f.useAdvisoryLease()
			_ = f.attemptState(t, "validation_missing", []agentflow.ResumabilityGate{
				{Kind: "command", Label: "go test ./...", Status: "missing"},
				{Kind: "command", Label: "go vet ./...", Status: "missing"},
			})
			proof(f.root)
			af.nextActions = []agentflow.NextActionState{f.state(t)}
			_, err := (&driver{af: af, plan: recoveryPlan()}).resume(context.Background(), f.root, f.planJSON, nil)
			return err
		}
		verify := &agentflow.CommandError{Cmd: "verify-proof", Exit: 1, Stderr: hostileText}
		err := resumeWithProof(t, func(root string) { writeAgentFile(t, root, "proof-pack.json", `{"checks":[]}`) },
			&fakeAF{failAt: map[string]error{"verify-proof": verify}})
		if want := "verify existing proof before resume: " + verify.Error() + "; no recovery work was performed; inspect .agent/proof-pack.json and move it out of the workspace before retrying -agentflow-resume"; err == nil || err.Error() != want || !errors.Is(err, verify) {
			t.Fatalf("err = %v\nwant %s", err, want)
		}
		if line, want := resumeLine(err), "agentflow resume failed: the existing proof .agent/proof-pack.json did not verify before resume: agentflow verify-proof exited 1; no recovery work was performed; inspect .agent/proof-pack.json and move it out of the workspace before retrying -agentflow-resume\n"; line != want {
			t.Fatalf("resume line = %q\nwant %q", line, want)
		}

		err = resumeWithProof(t, func(root string) {
			if err := os.Mkdir(filepath.Join(root, ".agent", "proof-pack.json"), 0o700); err != nil {
				t.Fatal(err)
			}
		}, &fakeAF{})
		if want := "existing proof before resume must be a regular file"; err == nil || err.Error() != want {
			t.Fatalf("err = %v\nwant %s", err, want)
		}
		if line, want := resumeLine(err), "agentflow resume failed: the existing proof .agent/proof-pack.json is not a regular file\n"; line != want {
			t.Fatalf("resume line = %q\nwant %q", line, want)
		}

		root := t.TempDir()
		writeAgentFile(t, root, "proof-pack.json", `{"checks":[]}`)
		err = (&resumeProofGuard{path: filepath.Join(root, ".agent", "proof-pack.json"), present: true}).checkUnchanged()
		const changed = "agentflow proof changed during resume; no replacement proof was built; inspect .agent/proof-pack.json and run -agentflow-status"
		if err == nil || err.Error() != changed {
			t.Fatalf("err = %v\nwant %s", err, changed)
		}
		if line := resumeLine(err); line != "agentflow resume failed: "+changed+"\n" {
			t.Fatalf("resume line = %q", line)
		}

		for _, tt := range []struct{ proof, wantErr, want string }{
			{`{"checks":[{"status":"failed"},{"status":"passed"}]}`, "proof summary contains 1 failed checks", "the proof has 1 failed check"},
			{`{"checks":[{"status":"failed"},{"status":"failed"}]}`, "proof summary contains 2 failed checks", "the proof has 2 failed checks"},
			{`{`, "parse Agentflow proof summary: unexpected end of JSON input", "the proof summary could not be read"},
		} {
			root := t.TempDir()
			writeAgentFile(t, root, "proof-pack.json", tt.proof)
			_, err := verifiedAgentflowProofSummary(context.Background(), agentflow.NewOwnedClient(&recoveryRunner{}, root, "golem"))
			if err == nil || err.Error() != tt.wantErr {
				t.Fatalf("proof summary err = %v\nwant %s", err, tt.wantErr)
			}
			var line bytes.Buffer
			reportResumeProofSummaryError(&line, err)
			if want := "agentflow resume failed: " + tt.want + "\n"; line.String() != want {
				t.Fatalf("resume proof line = %q\nwant %q", line.String(), want)
			}
		}
	})
}

// TestResumeErrorsWithUnrecordedFiles: resume's refusals in a fail-closed
// state name golem's facts and the ways past, never a path, a step id or an
// attempt id; Error() keeps today's text (#917; #774).
func TestResumeErrorsWithUnrecordedFiles(t *testing.T) {
	diagnostics := []string{"unrecorded: " + hostileText, "unrecorded: src/b" + hostileText, "lease: " + hostileText}
	args := []string{"record-file-change", "--step", hostileText}
	ways := "unrecorded files: 2; " + unrecordedKeepText + "; " + unrecordedDiscardText + "; " + unrecordedRecordText
	// A projected state with no resumability object has no ids to point to,
	// and the one below sets args and no command, so the record pointer
	// names only args (#917 R2).
	waysNoIDsArgs := "unrecorded files: 2; " + unrecordedKeepText + "; " + unrecordedDiscardNoIDText + "; " + unrecordedRecordArgsText
	listed := " (" + strings.Join(diagnostics, "; ") + "). "
	t.Run("entry", func(t *testing.T) {
		f := newResumeFixture(t)
		state := f.attemptState(t, "file_receipts_missing", nil)
		state.Diagnostics, state.Args = diagnostics, args
		_, err := (&driver{af: &fakeAF{nextActions: []agentflow.NextActionState{state}}, plan: recoveryPlan()}).resume(context.Background(), f.root, f.planJSON, nil)
		if want := `agentflow resume blocked in state "file_receipts_missing": blocked by missing file receipts` + listed + missingReceiptsWayOut; err == nil || err.Error() != want {
			t.Fatalf("err = %v\nwant %s", err, want)
		}
		line := resumeLine(err)
		if want := "agentflow resume failed: resume stopped: agentflow reports file_receipts_missing; blocked by missing file receipts; " + ways + "\n"; line != want {
			t.Fatalf("resume line = %q\nwant %q", line, want)
		}
		assertNoHostile(t, line)
	})
	t.Run("entry in another fail-closed state", func(t *testing.T) {
		f := newResumeFixture(t)
		state := f.attemptState(t, hostileText, nil)
		_, err := (&driver{af: &fakeAF{nextActions: []agentflow.NextActionState{state}}, plan: recoveryPlan()}).resume(context.Background(), f.root, f.planJSON, nil)
		if want := fmt.Sprintf("agentflow resume blocked in state %q: unknown Agentflow state; update Golem before recovery", hostileText); err == nil || err.Error() != want {
			t.Fatalf("err = %v\nwant %s", err, want)
		}
		line := resumeLine(err)
		if want := "agentflow resume failed: resume stopped: agentflow reports an unrecognized state; unknown Agentflow state; update Golem before recovery\n"; line != want {
			t.Fatalf("resume line = %q\nwant %q", line, want)
		}
	})
	t.Run("before gates", func(t *testing.T) {
		f := newResumeFixture(t)
		f.useAdvisoryLease()
		start := f.noAttemptState(t, "step_unclaimed", true)
		missing := agentflow.NextActionState{State: "file_receipts_missing", Diagnostics: diagnostics, Args: args}
		af := &fakeAF{nextSteps: []string{"P1"}, nextActions: []agentflow.NextActionState{start, missing, missing}}
		d := &driver{af: af, plan: recoveryPlan(), runStep: func(context.Context, agentflow.Step, string, string) error { return nil }}
		_, err := d.resume(context.Background(), f.root, f.planJSON, nil)
		if want := "step P1 attempt A-P1 ended without recording its changed files, so no gate ran and the attempt stays open" + listed + missingReceiptsWayOut; err == nil || err.Error() != want {
			t.Fatalf("err = %v\nwant %s", err, want)
		}
		line := resumeLine(err)
		if want := "agentflow resume failed: the attempt ended without recording its changed files, so no gate ran and the attempt stays open; " + waysNoIDsArgs + "\n"; line != want {
			t.Fatalf("resume line = %q\nwant %q", line, want)
		}
		assertNoHostile(t, line)
	})
	t.Run("after settlement", func(t *testing.T) {
		f := newResumeFixture(t)
		f.useAdvisoryLease()
		initial := f.attemptState(t, "step_uncompleted", nil)
		failing := f.noAttemptState(t, "proof_failing", false)
		_, err := (&driver{af: &fakeAF{nextActions: []agentflow.NextActionState{initial, failing}}, plan: recoveryPlan()}).resume(context.Background(), f.root, f.planJSON, nil)
		if want := `agentflow resume blocked after settlement in state "proof_failing": blocked by failing proof`; err == nil || err.Error() != want {
			t.Fatalf("err = %v\nwant %s", err, want)
		}
		if line, want := resumeLine(err), "agentflow resume failed: resume stopped after settlement: agentflow reports proof_failing; blocked by failing proof\n"; line != want {
			t.Fatalf("resume line = %q\nwant %q", line, want)
		}
	})
}
