package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"testing"

	"github.com/kstruzzieri/go-llm/agentflow"
)

// These tests freeze the AgentFlow machine bytes and model-facing text that
// #917 PR B keeps while it rewords the human failure lines. Every expectation
// is a literal captured from the unchanged tree, never derived from the code
// under test. Each fixture carries hostileMarker, so a pin shows the surface
// does relay what AgentFlow or the model chose.

// TestMachineBytes917PlannerRetryMessage pins the tool result a rejected plan
// returns to the model.
func TestMachineBytes917PlannerRetryMessage(t *testing.T) {
	as := &authorSession{client: &stubLocker{}, root: "/root", cancel: func() {}}
	res, err := newSubmitPlanTool(as).reject([]agentflow.Diagnostic{
		{Code: "scope_gap", Message: "step " + hostileMarker + hostileEscape + " has no scope"},
		{Code: "dependency_cycle", Message: "cycle through " + hostileMarker},
	})
	if err != nil {
		t.Fatal(err)
	}
	if !res.IsError {
		t.Error("IsError = false, want true")
	}
	pin917(t, "content", res.Content, "plan rejected; fix these and resubmit:\n- [scope_gap] step SECRET-MARKER-917\x1b[31m has no scope\n- [dependency_cycle] cycle through SECRET-MARKER-917\n")
}

// TestMachineBytes917AgentflowStatusJSON pins -agentflow-status -json: the
// version gate's stdout and diagnostic, and the exact RawJSON relay with its
// exit code.
func TestMachineBytes917AgentflowStatusJSON(t *testing.T) {
	for _, tt := range []struct{ name, version, diagnostic string }{
		{"malformed", "agentflow " + hostileMarker + "\n", "cannot parse agentflow version \"SECRET-MARKER-917\""},
		{"too old", "agentflow 1.2.2\n", "agentflow 1.2 is too old; need >= 1.3"},
		{"too new", "agentflow 2.0.0\n", "agentflow 2.0 is newer than this Golem supports; need 1.x"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var out bytes.Buffer
			err := runAgentflowStatusWithRunner(context.Background(), &out, t.TempDir(), true, &recoveryRunner{version: tt.version, payload: []byte(`{"state":"complete"}`)})
			var exit *agentflowStatusExit
			if !errors.As(err, &exit) {
				t.Fatalf("err = %v, want status exit", err)
			}
			if exit.ExitCode() != 3 {
				t.Errorf("exit = %d, want 3", exit.ExitCode())
			}
			pin917(t, "stdout", out.String(), "")
			pin917(t, "diagnostic", exit.diagnostic, tt.diagnostic)
		})
	}

	t.Run("raw projection", func(t *testing.T) {
		payload := "{\"state\":\"uninitialized\",\"reason\":\"" + hostileMarker + "\\u001b[31m\",\"unknown\":{\"kept\":true}}\n"
		var out bytes.Buffer
		err := runAgentflowStatusWithRunner(context.Background(), &out, t.TempDir(), true, &recoveryRunner{payload: []byte(payload)})
		var exit *agentflowStatusExit
		if !errors.As(err, &exit) {
			t.Fatalf("err = %v, want status exit", err)
		}
		if exit.ExitCode() != 3 {
			t.Errorf("exit = %d, want 3", exit.ExitCode())
		}
		pin917(t, "stdout", out.String(), "{\"state\":\"uninitialized\",\"reason\":\"SECRET-MARKER-917\\u001b[31m\",\"unknown\":{\"kept\":true}}\n")
	})

	t.Run("malformed projection", func(t *testing.T) {
		fixture := newResumeFixture(t)
		fixture.useAdvisoryLease()
		_ = fixture.noAttemptState(t, "step_unclaimed", true)
		fixture.projection()["gates"] = nil
		fixture.payload["reason"] = hostileMarker
		payload, err := json.Marshal(fixture.payload)
		if err != nil {
			t.Fatal(err)
		}
		var out bytes.Buffer
		err = runAgentflowStatusWithRunner(context.Background(), &out, fixture.root, true, &recoveryRunner{payload: payload})
		var exit *agentflowStatusExit
		if !errors.As(err, &exit) {
			t.Fatalf("err = %v, want status exit", err)
		}
		if exit.ExitCode() != 3 {
			t.Errorf("exit = %d, want 3", exit.ExitCode())
		}
		pin917(t, "stdout", out.String(), `{"blocking":true,"reason":"SECRET-MARKER-917","resumability":{"agent_id":"golem","attempt":null,"contract":{"execution_contract_sha256":"b1ec45f3320263b128f7cc8b1b545f2f14b203d1e632451884be250781ca0c33","locked":true,"plan_sha256":"9c2fb61b52c82863e9aa8fd466fa52c9a8259727cfca6e035a4e812e06c541ad"},"diagnostics":[],"gates":null,"lease":{"exclusive":false,"expires_at":null,"grace_seconds":0,"policy":"advisory","state":"not_applicable","ttl_minutes":30},"recovery_actions":[{"action":"claim","allowed":true,"automatic":true,"break_glass":false,"reason":"eligible"}],"step":{"completed":false,"id":"P1","state":"pending"}},"state":"step_unclaimed","step_id":"P1"}`)
	})
}

// TestMachineBytes917ResumeRendering pins the successful resume output and the
// retry context a stopped attempt's file list adds to the model's prompt.
func TestMachineBytes917ResumeRendering(t *testing.T) {
	var out bytes.Buffer
	renderResumeResult(&out, agentflow.NextActionState{State: "complete", Reason: hostileMarker, Blocking: false},
		agentflow.ProofSummary{Path: ".agent/proof-pack.json", Total: 3, Passed: 2, Warning: 1})
	pin917(t, "resume output", out.String(), "state: complete\nreason: SECRET-MARKER-917\nblocking: false\nresume: report verified proof without mutation\nproof: verified\nartifact: .agent/proof-pack.json\nchecks: passed=2 warning=1 failed=0 not_run=0 skipped=0 not_applicable=0 total=3\n")

	pin917(t, "retryContext", retryContext(agentflow.NextActionState{
		State:       "file_receipts_missing",
		Diagnostics: []string{"unrecorded: a/" + hostileMarker + ".go", "unrecorded: b\n" + hostileEscape, "other: ignored"},
	}), "\n\nRetry context (authoritative Agentflow projection):\nAn earlier attempt of this step stopped after changing these in-scope files, and this attempt has not recorded them: \"a/SECRET-MARKER-917.go\", \"b\\n\\x1b[31m\".\nReview each one. If it is wrong, fix it. If it is already right, confirm it with edit_file, giving the same unique text as old_string and new_string; that records the file without changing it. Write an empty file again with write_file. A file you leave untouched stops the step before its gates.")
	pin917(t, "retryContext other state", retryContext(agentflow.NextActionState{
		State:       "validation_missing",
		Diagnostics: []string{"unrecorded: a.go"},
	}), "")
}
