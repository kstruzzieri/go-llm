package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/kstruzzieri/go-llm/agent"
	agenttools "github.com/kstruzzieri/go-llm/agent/tools"
	"github.com/kstruzzieri/go-llm/conversation"
	golemruntime "github.com/kstruzzieri/go-llm/golem"
	"github.com/kstruzzieri/go-llm/provider"
)

func TestValidateFlagsRuntimeProfileAndMode(t *testing.T) {
	cases := []struct {
		name string
		args []string
		want string // "" means valid
	}{
		{"runtime-profile inspect", []string{"-runtime-profile", "inspect"}, ""},
		{"runtime-profile trusted", []string{"-runtime-profile", "trusted"}, ""},
		{"runtime-profile preview", []string{"-runtime-profile", "preview"}, "golem: Preview unavailable: staged-workspace runtime requires #388/#389"},
		{"matching alias trusted", []string{"-runtime-profile", "trusted", "-profile", "trusted"}, ""},
		{"matching alias inspect", []string{"-runtime-profile", "inspect", "-profile", "inspect"}, ""},
		{"conflicting alias inspect vs trusted", []string{"-runtime-profile", "inspect", "-profile", "trusted"}, "golem: -runtime-profile and -profile conflict; pass only -runtime-profile"},
		{"conflicting alias trusted vs inspect", []string{"-runtime-profile", "trusted", "-profile", "inspect"}, "golem: -runtime-profile and -profile conflict; pass only -runtime-profile"},
		{"invalid runtime-profile value-free", []string{"-runtime-profile", "sk-secret-token-value"}, "golem: -runtime-profile must be inspect, preview, or trusted"},
		{"invalid mode value-free", []string{"-mode", "sk-secret-mode-value"}, "golem: -mode must be plan, ask, edit, or auto"},
		{"mode plan", []string{"-mode", "plan"}, ""},
		{"mode ask", []string{"-mode", "ask"}, ""},
		{"mode edit", []string{"-mode", "edit"}, ""},
		{"mode auto", []string{"-mode", "auto"}, ""},
		{"inspect with mode plan", []string{"-runtime-profile", "inspect", "-mode", "plan"}, ""},
		{"inspect with mode ask", []string{"-runtime-profile", "inspect", "-mode", "ask"}, ""},
		{"inspect conflicts with mode edit", []string{"-runtime-profile", "inspect", "-mode", "edit"}, "golem: -runtime-profile inspect conflicts with -mode edit"},
		{"inspect conflicts with mode auto", []string{"-runtime-profile", "inspect", "-mode", "auto"}, "golem: -runtime-profile inspect conflicts with -mode auto"},
		{"profile alias inspect conflicts with mode edit", []string{"-profile", "inspect", "-mode", "edit"}, "golem: -profile inspect conflicts with -mode edit"},
		{"headless rejects mode edit", []string{"-p", "hi", "-mode", "edit"}, "golem: -mode edit is not allowed with -p; use -allow-tool for headless mutations"},
		{"headless rejects mode auto", []string{"-p", "hi", "-mode", "auto"}, "golem: -mode auto is not allowed with -p; use -allow-tool for headless mutations"},
		{"headless allows mode plan", []string{"-p", "hi", "-mode", "plan"}, ""},
		{"headless mode plan conflicts with allow-tool", []string{"-p", "hi", "-mode", "plan", "-allow-tool", "write_file"}, "golem: -mode plan conflicts with -allow-tool"},
		{"headless mode ask keeps allow-tool", []string{"-p", "hi", "-mode", "ask", "-allow-tool", "write_file"}, ""},
		{"runtime-profile rejected in agentflow goal", []string{"-runtime-profile", "trusted", "-goal", "g"}, "golem: -runtime-profile does not apply to AgentFlow modes (-plan, -goal, -agentflow-status, -agentflow-resume)"},
		{"mode rejected in agentflow goal", []string{"-mode", "plan", "-goal", "g"}, "golem: -mode does not apply to AgentFlow modes (-plan, -goal, -agentflow-status, -agentflow-resume)"},
		{"mode rejected in agentflow plan", []string{"-mode", "ask", "-plan", "p.json", "-approve-plan-edits", "-approve-plan-gates"}, "golem: -mode does not apply to AgentFlow modes (-plan, -goal, -agentflow-status, -agentflow-resume)"},
		{"mode rejected in agentflow status", []string{"-mode", "plan", "-agentflow-status"}, "golem: -mode does not apply to AgentFlow modes (-plan, -goal, -agentflow-status, -agentflow-resume)"},
		{"mode rejected in agentflow resume", []string{"-mode", "plan", "-plan", "p.json", "-agentflow-resume", "-approve-plan-edits", "-approve-plan-gates"}, "golem: -mode does not apply to AgentFlow modes (-plan, -goal, -agentflow-status, -agentflow-resume)"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := validateArgs(t, tc.args...)
			if tc.want == "" {
				if err != nil {
					t.Fatalf("validateFlags(%q) = %v, want nil", tc.args, err)
				}
				return
			}
			if err == nil || err.Error() != tc.want {
				t.Fatalf("validateFlags(%q) = %v, want %q", tc.args, err, tc.want)
			}
			if strings.Contains(err.Error(), "sk-secret") {
				t.Fatalf("error echoed secret flag value: %q", err.Error())
			}
		})
	}
}

func TestResolveProfileAndModeMatrix(t *testing.T) {
	cases := []struct {
		name           string
		args           []string
		interactiveTTY bool
		wantProfile    golemruntime.Profile
		wantMode       permissionMode
		wantReason     string
	}{
		{"bare interactive TTY defaults to Trusted + ask", nil, true, golemruntime.ProfileTrusted, modeAsk, "(default)"},
		{"bare piped non-TTY defaults to Inspect + plan", nil, false, golemruntime.ProfileInspect, modePlan, "(default)"},
		{"headless -p defaults to Inspect + plan", []string{"-p", "hi"}, false, golemruntime.ProfileInspect, modePlan, "(default)"},
		{"interactive TTY -mode plan stays Trusted (reversible)", []string{"-mode", "plan"}, true, golemruntime.ProfileTrusted, modePlan, "(default)"},
		{"interactive TTY -mode ask stays Trusted + ask", []string{"-mode", "ask"}, true, golemruntime.ProfileTrusted, modeAsk, "(default)"},
		{"interactive TTY -runtime-profile inspect stays Inspect + plan", []string{"-runtime-profile", "inspect"}, true, golemruntime.ProfileInspect, modePlan, "(-runtime-profile)"},
		{"interactive TTY -profile inspect stays Inspect + plan", []string{"-profile", "inspect"}, true, golemruntime.ProfileInspect, modePlan, "(-profile)"},
		{"piped -mode edit promotes to Trusted + edit", []string{"-mode", "edit"}, false, golemruntime.ProfileTrusted, modeEdit, "(-mode edit)"},
		{"headless -allow-tool write_file promotes to Trusted + ask", []string{"-p", "hi", "-allow-tool", "write_file"}, false, golemruntime.ProfileTrusted, modeAsk, "(-allow-tool)"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f, err := parseFlags(tc.args)
			if err != nil {
				t.Fatalf("parseFlags: %v", err)
			}
			f, _, _ = normalizeFlags(f)
			p, _, reason := resolveProfileFor(f, tc.interactiveTTY)
			m := resolveMode(f, p)
			if p != tc.wantProfile || m != tc.wantMode || reason != tc.wantReason {
				t.Fatalf("got (profile=%s, mode=%s, reason=%q), want (%s, %s, %q)", p, m, reason, tc.wantProfile, tc.wantMode, tc.wantReason)
			}
		})
	}
}

func TestReplApproverPermissionModesAndHardBoundaries(t *testing.T) {
	makeCall := func(name string) provider.ToolCall {
		return provider.ToolCall{
			ID:       "c1",
			Type:     "function",
			Function: provider.ToolCallFunction{Name: name, Arguments: json.RawMessage(`{"path":"a.go"}`)},
		}
	}

	t.Run("edit mode auto-approves keyed write/edit with sanitized preview and ViaGrant=false, prompts verify/exec", func(t *testing.T) {
		for _, toolName := range []string{"write_file", "edit_file"} {
			var out bytes.Buffer
			grants := newApprovalGrants()
			ap := newReplApprover(newScannerSource(strings.NewReader(""), &out), &out, false)
			ap.grants = grants
			ap.mode = modeEdit

			// Preview contains an ANSI escape to prove SanitizePreview runs.
			d, err := ap.ApproveWithRisk(context.Background(), makeCall(toolName), "+hello\x1b[31mred\x1b[0m", agenttools.WriteClassApprovalKey, agent.RiskReport{})
			if err != nil {
				t.Fatalf("%s: err = %v", toolName, err)
			}
			if !d.Approved || d.ViaGrant || d.ViaMode != "edit" {
				t.Fatalf("%s: decision = %+v, want Approved=true ViaGrant=false ViaMode=edit", toolName, d)
			}
			if grants.count() != 0 {
				t.Fatalf("%s: mode approval minted %d grant(s), want 0", toolName, grants.count())
			}
			got := out.String()
			if strings.Contains(got, "\x1b[31m") || !strings.Contains(got, "auto-approved (mode: edit)") {
				t.Fatalf("%s: output = %q, want sanitized preview + mode notice", toolName, got)
			}
		}

		// verify_command, run_command, start_command MUST prompt in edit mode.
		for _, tc := range []struct {
			tool string
			key  string
		}{
			{verifyToolName, "verify:v2:abc"},
			{"run_command", "exec:v3:abc"},
			{"start_command", "exec-bg:v2:abc"},
		} {
			var out bytes.Buffer
			ap := newReplApprover(newScannerSource(strings.NewReader("n\n"), &out), &out, false)
			ap.grants = newApprovalGrants()
			ap.mode = modeEdit
			d, err := ap.ApproveWithRisk(context.Background(), makeCall(tc.tool), "cmd preview", tc.key, agent.RiskReport{})
			if err != nil {
				t.Fatalf("%s: err = %v", tc.tool, err)
			}
			if d.Approved || d.ViaGrant || d.ViaMode != "" {
				t.Fatalf("%s in edit mode should prompt and deny on n, got %+v", tc.tool, d)
			}
		}
	})

	t.Run("auto mode auto-approves keyed write/edit/run/start/verify with ViaGrant=false", func(t *testing.T) {
		for _, tc := range []struct {
			tool string
			key  string
		}{
			{"write_file", agenttools.WriteClassApprovalKey},
			{"edit_file", agenttools.WriteClassApprovalKey},
			{"run_command", "exec:v3:abc"},
			{"start_command", "exec-bg:v2:abc"},
			{verifyToolName, "verify:v2:abc"},
		} {
			var out bytes.Buffer
			grants := newApprovalGrants()
			ap := newReplApprover(newScannerSource(strings.NewReader(""), &out), &out, false)
			ap.grants = grants
			ap.mode = modeAuto
			d, err := ap.ApproveWithRisk(context.Background(), makeCall(tc.tool), "preview", tc.key, agent.RiskReport{})
			if err != nil {
				t.Fatalf("%s: err = %v", tc.tool, err)
			}
			if !d.Approved || d.ViaGrant || d.ViaMode != "auto" {
				t.Fatalf("%s: decision = %+v, want Approved=true ViaGrant=false ViaMode=auto", tc.tool, d)
			}
			if grants.count() != 0 {
				t.Fatalf("%s: auto mode minted %d grant(s), want 0", tc.tool, grants.count())
			}
		}
	})

	t.Run("hard boundaries never bypassed by edit or auto", func(t *testing.T) {
		boundaries := []struct {
			name string
			tool string
			key  string
		}{
			{"harness write_file empty key", "write_file", ""},
			{"harness edit_file empty key", "edit_file", ""},
			{"stop_command", "stop_command", ""},
			{"stop_command even with synthetic key", "stop_command", "k"},
			{"promote_artifact", "promote_artifact", ""},
			{"promote_artifact even with synthetic key", "promote_artifact", "k"},
			{"mcp tool", "mcp__docs__fetch", ""},
			{"mcp tool even with synthetic key", "mcp__docs__fetch", "k"},
		}
		for _, m := range []permissionMode{modeEdit, modeAuto} {
			for _, tc := range boundaries {
				t.Run(string(m)+"/"+tc.name, func(t *testing.T) {
					var out bytes.Buffer
					ap := newReplApprover(newScannerSource(strings.NewReader("n\n"), &out), &out, false)
					ap.grants = newApprovalGrants()
					ap.mode = m
					d, err := ap.ApproveWithRisk(context.Background(), makeCall(tc.tool), "preview", tc.key, agent.RiskReport{})
					if err != nil {
						t.Fatalf("err = %v", err)
					}
					if d.Approved || d.ViaGrant || d.ViaMode != "" {
						t.Fatalf("boundary %s bypassed in %s mode: %+v", tc.name, m, d)
					}
					if strings.Contains(out.String(), "auto-approved") {
						t.Fatalf("boundary %s printed auto-approved: %q", tc.name, out.String())
					}
				})
			}
		}
	})

	t.Run("exposed strict-approval ApproveFresh never uses mode auto-approval", func(t *testing.T) {
		var out bytes.Buffer
		ap := newReplApprover(newScannerSource(strings.NewReader("n\n"), &out), &out, false)
		ap.grants = newApprovalGrants()
		ap.mode = modeAuto
		ok, err := ap.ApproveFresh(context.Background(), makeCall("write_file"), "diff", true, agent.RiskReport{}, agent.Exposure{Recorded: true, Foreign: true, First: "mcp__docs__fetch"})
		if err != nil {
			t.Fatalf("ApproveFresh = %v", err)
		}
		if ok {
			t.Fatal("ApproveFresh must prompt and deny on n even in auto mode")
		}
		if !strings.Contains(out.String(), "reusable approvals suspended") {
			t.Fatalf("expected suspension notice, got %q", out.String())
		}
	})
}

func TestHostAutoStartupConfirmation(t *testing.T) {
	t.Run("non-TTY unsandboxed host fails closed", func(t *testing.T) {
		isolateRunEnv(t)
		configPath, root := writeRunLifecycleConfig(t)
		stdin, stdout, stderr := runTestFiles(t)
		err := run([]string{"-config", configPath, "-root", root, "-no-probe", "-no-cap-probe", "-no-session", "-no-memory", "-no-rag", "-no-project-context", "-mode", "auto"}, stdin, stdout, stderr)
		if err == nil || !strings.Contains(err.Error(), "requires an interactive terminal") {
			t.Fatalf("non-TTY -mode auto err = %v, want interactive terminal refusal", err)
		}
	})

	t.Run("redirected stderr fails closed even when stdin is a terminal", func(t *testing.T) {
		isolateRunEnv(t)
		configPath, root := writeRunLifecycleConfig(t)
		stdin, stdout, stderr := runTestFiles(t)
		prompted := false
		err := run([]string{"-config", configPath, "-root", root, "-no-probe", "-no-cap-probe", "-no-session", "-no-memory", "-no-rag", "-no-project-context", "-mode", "auto"}, stdin, stdout, stderr,
			runHooks{
				stdinTerminal:  boolPtr(true),
				stderrTerminal: boolPtr(false),
				confirmHostAuto: func(context.Context, string) (bool, error) {
					prompted = true
					return true, nil
				},
			})
		if prompted {
			t.Fatal("confirmHostAuto prompted when stderr was not a terminal")
		}
		if err == nil || !strings.Contains(err.Error(), "requires an interactive terminal") {
			t.Fatalf("redirected stderr -mode auto err = %v, want interactive terminal refusal", err)
		}
	})

	t.Run("interactive TTY decline refuses startup without acquiring checkpoint lease", func(t *testing.T) {
		isolateRunEnv(t)
		configPath, root := writeRunLifecycleConfig(t)
		stdin, stdout, stderr := runTestFiles(t)
		prompted := false
		err := run([]string{"-config", configPath, "-root", root, "-no-probe", "-no-cap-probe", "-no-session", "-no-memory", "-no-rag", "-no-project-context", "-mode", "auto"}, stdin, stdout, stderr,
			runHooks{
				stdinTerminal:  boolPtr(true),
				stderrTerminal: boolPtr(true),
				confirmHostAuto: func(context.Context, string) (bool, error) {
					prompted = true
					return false, nil
				},
			})
		if !prompted {
			t.Fatal("expected host auto startup confirmation prompt")
		}
		if err == nil || !strings.Contains(err.Error(), "declined") {
			t.Fatalf("declined -mode auto err = %v, want declined error", err)
		}
		cpPath, cerr := checkpointDBPath(os.Getenv, root)
		if cerr != nil {
			t.Fatal(cerr)
		}
		if _, serr := os.Stat(cpPath + ".lock"); !os.IsNotExist(serr) {
			t.Fatalf("declined -mode auto created checkpoint lock: %v", serr)
		}
	})

	t.Run("interactive TTY confirm activates auto and acquires checkpoint lease eagerly", func(t *testing.T) {
		isolateRunEnv(t)
		configPath, root := writeRunLifecycleConfig(t)
		stdin, stdout, stderr := runTestFiles(t)
		var gotMode permissionMode
		var acquiredAtStartup bool
		err := run([]string{"-config", configPath, "-root", root, "-no-probe", "-no-cap-probe", "-no-session", "-no-memory", "-no-rag", "-no-project-context", "-mode", "auto"}, stdin, stdout, stderr,
			runHooks{
				stdinTerminal:  boolPtr(true),
				stderrTerminal: boolPtr(true),
				confirmHostAuto: func(context.Context, string) (bool, error) {
					return true, nil
				},
				afterSessionReady: func(s *replSession) error {
					gotMode = s.mode
					acquiredAtStartup = s.journal != nil && s.journal.acquired()
					return nil
				},
			})
		if err != nil {
			t.Fatalf("confirmed -mode auto err = %v\nstderr:\n%s", err, readRunTestFile(t, stderr))
		}
		if gotMode != modeAuto || !acquiredAtStartup {
			t.Fatalf("mode=%s acquiredAtStartup=%v, want auto/true", gotMode, acquiredAtStartup)
		}
	})
}

func TestInteractiveTTYDefaultPostureAndLazyCheckpointLease(t *testing.T) {
	t.Run("bare interactive TTY defaults to Trusted + ask with lazy unacquired journal and no lock file", func(t *testing.T) {
		isolateRunEnv(t)
		configPath, root := writeRunLifecycleConfig(t)
		stdin, stdout, stderr := runTestFiles(t)
		var (
			gotProfile   golemruntime.Profile
			gotMode      permissionMode
			hasWrite     bool
			hasExec      bool
			hasGitStatus bool
			acquired     bool
		)
		err := run([]string{"-config", configPath, "-root", root, "-no-probe", "-no-cap-probe", "-no-session", "-no-memory", "-no-rag", "-no-project-context"}, stdin, stdout, stderr,
			runHooks{
				stdinTerminal: boolPtr(true),
				afterSessionReady: func(s *replSession) error {
					gotProfile = s.profile
					gotMode = s.mode
					acquired = s.journal != nil && s.journal.acquired()
					for _, tool := range s.tools {
						switch tool.Spec().Name {
						case "write_file":
							hasWrite = true
						case "run_command":
							hasExec = true
						case "git_status":
							hasGitStatus = true
						}
					}
					return nil
				},
			})
		if err != nil {
			t.Fatalf("bare TTY run = %v\nstderr:\n%s", err, readRunTestFile(t, stderr))
		}
		if gotProfile != golemruntime.ProfileTrusted || gotMode != modeAsk {
			t.Fatalf("posture = (%s, %s), want (trusted, ask)", gotProfile, gotMode)
		}
		if !hasWrite || !hasExec || !hasGitStatus {
			t.Fatalf("tools: write=%v exec=%v git_status=%v, want all true", hasWrite, hasExec, hasGitStatus)
		}
		if acquired {
			t.Fatal("bare TTY startup acquired checkpoint lease eagerly; must be lazy")
		}
		cpPath, err := checkpointDBPath(os.Getenv, root)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := os.Stat(cpPath + ".lock"); !os.IsNotExist(err) {
			t.Fatalf("bare TTY startup created checkpoint lock file: %v", err)
		}
	})

	t.Run("interactive TTY -mode plan is Trusted and reversible with lazy lease", func(t *testing.T) {
		isolateRunEnv(t)
		configPath, root := writeRunLifecycleConfig(t)
		stdin, stdout, stderr := runTestFiles(t)
		var (
			gotProfile  golemruntime.Profile
			gotMode     permissionMode
			acquired    bool
			roToolNames []string
		)
		err := run([]string{"-config", configPath, "-root", root, "-no-probe", "-no-cap-probe", "-no-session", "-no-memory", "-no-rag", "-no-project-context", "-mode", "plan"}, stdin, stdout, stderr,
			runHooks{
				stdinTerminal: boolPtr(true),
				afterSessionReady: func(s *replSession) error {
					gotProfile = s.profile
					gotMode = s.mode
					acquired = s.journal != nil && s.journal.acquired()
					for _, tool := range s.runtime.ReadOnlyTurnTools() {
						roToolNames = append(roToolNames, tool.Spec().Name)
					}
					return nil
				},
			})
		if err != nil {
			t.Fatalf("TTY -mode plan run = %v", err)
		}
		if gotProfile != golemruntime.ProfileTrusted || gotMode != modePlan || acquired {
			t.Fatalf("got (profile=%s, mode=%s, acquired=%v), want (trusted, plan, false)", gotProfile, gotMode, acquired)
		}
		if !slices.Contains(roToolNames, "git_status") || slices.Contains(roToolNames, "write_file") || slices.Contains(roToolNames, "run_command") {
			t.Fatalf("plan read-only tools = %v, want git_status retained and write/exec excluded", roToolNames)
		}
	})

	t.Run("eager -mode edit refuses startup when checkpoint lease is held", func(t *testing.T) {
		isolateRunEnv(t)
		configPath, root := writeRunLifecycleConfig(t)
		holder, err := openCheckpointStore(context.Background(), os.Getenv, root)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = holder.Close() }()

		stdin, stdout, stderr := runTestFiles(t)
		err = run([]string{"-config", configPath, "-root", root, "-no-probe", "-no-cap-probe", "-no-session", "-no-memory", "-no-rag", "-no-project-context", "-mode", "edit"}, stdin, stdout, stderr,
			runHooks{stdinTerminal: boolPtr(true)})
		if !errors.Is(err, errCheckpointLeaseHeld) {
			t.Fatalf("contended -mode edit err = %v, want errCheckpointLeaseHeld", err)
		}
	})
}

func TestLazyCheckpointLeasePrepareContentionRetryAndD5(t *testing.T) {
	t.Run("lazy journal acquires inside Prepare, retries after contention, and never mutates on contention", func(t *testing.T) {
		root := t.TempDir()
		data := t.TempDir()
		getenv := func(k string) string {
			if k == "XDG_DATA_HOME" {
				return data
			}
			return os.Getenv(k)
		}
		ws, err := agenttools.NewWorkspace(root)
		if err != nil {
			t.Fatal(err)
		}
		target := filepath.Join(root, "note.txt")
		if err := os.WriteFile(target, []byte("before\n"), 0o600); err != nil {
			t.Fatal(err)
		}

		// Hold exclusive checkpoint lease in another owner.
		holder, err := openCheckpointStore(context.Background(), getenv, root)
		if err != nil {
			t.Fatal(err)
		}

		j := newLazyCheckpointJournal(ws, root, getenv, nil)
		defer func() { _ = j.Close() }()

		// 1. beginTurn must NOT acquire the lease.
		turnCtx, cancelTurn := context.WithCancel(context.Background())
		if err := j.beginTurn(turnCtx, "edit note", cancelTurn); err != nil {
			t.Fatalf("beginTurn on lazy journal: %v", err)
		}
		if j.acquired() {
			t.Fatal("beginTurn acquired lazy lease")
		}

		// 2. Contended Prepare fails closed without mutating or latching fatal.
		_, prepErr := j.Prepare(agenttools.MutationRecord{
			Path:         "note.txt",
			Existed:      true,
			PriorContent: []byte("before\n"),
			AfterHash:    agenttools.ContentHash([]byte("after\n")),
			Summary:      "edit",
		})
		if !errors.Is(prepErr, errCheckpointLeaseHeld) {
			t.Fatalf("contended Prepare = %v, want errCheckpointLeaseHeld", prepErr)
		}
		if j.fatalErr() != nil {
			t.Fatalf("contended Prepare latched fatal: %v", j.fatalErr())
		}
		if j.acquired() {
			t.Fatal("contended Prepare left journal acquired")
		}
		_, sealErr := j.sealTurn(context.Background())
		if !errors.Is(sealErr, errCheckpointLeaseHeld) {
			t.Fatalf("sealTurn after contended Prepare = %v, want errCheckpointLeaseHeld", sealErr)
		}
		if j.fatalErr() != nil {
			t.Fatalf("sealTurn after contention latched fatal: %v", j.fatalErr())
		}

		// 3. Release contention -> retry succeeds and persists checkpoint!
		if err := holder.Close(); err != nil {
			t.Fatal(err)
		}
		turnCtx2, cancelTurn2 := context.WithCancel(context.Background())
		defer cancelTurn2()
		if err := j.beginTurn(turnCtx2, "edit note retry", cancelTurn2); err != nil {
			t.Fatalf("beginTurn retry = %v", err)
		}
		p, err := j.Prepare(agenttools.MutationRecord{
			Path:         "note.txt",
			Existed:      true,
			PriorContent: []byte("before\n"),
			AfterHash:    agenttools.ContentHash([]byte("after\n")),
			Summary:      "edit",
		})
		if err != nil {
			t.Fatalf("Prepare retry = %v", err)
		}
		if !j.acquired() {
			t.Fatal("Prepare retry did not acquire lazy journal")
		}
		if err := os.WriteFile(target, []byte("after\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := p.Commit(); err != nil {
			t.Fatalf("Commit = %v", err)
		}
		sealed, err := j.sealTurn(context.Background())
		if err != nil {
			t.Fatalf("sealTurn = %v", err)
		}
		if sealed.id == 0 || sealed.files != 1 {
			t.Fatalf("sealed = %+v, want id>0 files=1", sealed)
		}

		// 4. Lease remains held until Close.
		if _, err := openCheckpointStore(context.Background(), getenv, root); !errors.Is(err, errCheckpointLeaseHeld) {
			t.Fatalf("second open while lazy journal alive = %v, want errCheckpointLeaseHeld", err)
		}
		if err := j.Close(); err != nil {
			t.Fatalf("Close = %v", err)
		}
		reopened, err := openCheckpointStore(context.Background(), getenv, root)
		if err != nil {
			t.Fatalf("open after Close = %v", err)
		}
		_ = reopened.Close()
	})

	t.Run("D5 interrupted undo allows plan Turn.ReadOnly while blocking mutating turns", func(t *testing.T) {
		root := t.TempDir()
		data := t.TempDir()
		t.Setenv("XDG_DATA_HOME", data)
		stageInterruptedUndo(t, root)

		ws, err := agenttools.NewWorkspace(root)
		if err != nil {
			t.Fatal(err)
		}
		j := newLazyCheckpointJournal(ws, root, os.Getenv, nil)
		defer func() { _ = j.Close() }()

		caller := &scriptCaller{responses: []agent.ModelResult{
			{Response: provider.ChatResponse{Content: "plan answer"}},
		}}
		sess := newTestSession(t, caller, root)
		sess.profile = golemruntime.ProfileTrusted
		sess.allowWrite = true
		sess.journal = j
		sess.mode = modePlan

		// Plan turn MUST succeed while interrupted undo is pending.
		var out bytes.Buffer
		res, err := runOnce(context.Background(), &out, nil, sess, "inspect state", nil)
		if err != nil {
			t.Fatalf("plan turn blocked by interrupted undo: %v (out=%q)", err, out.String())
		}
		if res.Answer != "plan answer" {
			t.Fatalf("plan answer = %q, want plan answer", res.Answer)
		}
		if j.acquired() {
			t.Fatal("plan turn acquired lazy checkpoint lease")
		}

		// Mutating (ask) turn MUST be blocked by D5 before model call.
		sess.mode = modeAsk
		out.Reset()
		_, err = runOnce(context.Background(), &out, nil, sess, "edit something", nil)
		if !errors.Is(err, errInterruptedUndoPending) {
			t.Fatalf("ask turn err = %v, want errInterruptedUndoPending", err)
		}
	})
}

func TestSlashModeTransitionsResetsAndHelp(t *testing.T) {
	if !strings.Contains(golemHelp, "/mode [plan|ask|edit|auto]") {
		t.Fatalf("golemHelp missing /mode documentation:\n%s", golemHelp)
	}

	t.Run("inspect rejects mutating /mode transitions", func(t *testing.T) {
		sess := newTestSession(t, &scriptCaller{}, t.TempDir())
		sess.profile = golemruntime.ProfileInspect
		sess.mode = modePlan
		for _, target := range []string{"edit", "auto"} {
			var out bytes.Buffer
			dispatchSlash(context.Background(), &out, sess, "/mode "+target)
			if sess.mode != modePlan {
				t.Fatalf("/mode %s changed inspect mode to %s", target, sess.mode)
			}
			if !strings.Contains(out.String(), "cannot switch to "+target+" in runtime profile inspect") {
				t.Fatalf("unexpected refusal for /mode %s: %q", target, out.String())
			}
		}
	})

	t.Run("mid-session /mode auto requires host confirmation and acquires lease eagerly only on confirm", func(t *testing.T) {
		root := t.TempDir()
		data := t.TempDir()
		t.Setenv("XDG_DATA_HOME", data)

		ws, err := agenttools.NewWorkspace(root)
		if err != nil {
			t.Fatal(err)
		}
		j := newLazyCheckpointJournal(ws, root, os.Getenv, nil)
		defer func() { _ = j.Close() }()

		sess := newTestSession(t, &scriptCaller{}, root)
		sess.profile = golemruntime.ProfileTrusted
		sess.allowWrite = true
		sess.allowExec = true
		sess.stdinTerminal = true
		sess.journal = j
		sess.mode = modeAsk

		// Decline host auto -> stays in ask, lease NOT acquired.
		var out bytes.Buffer
		sess.input = newScannerSource(strings.NewReader("n\n"), &out)
		dispatchSlash(context.Background(), &out, sess, "/mode auto")
		if sess.mode != modeAsk || j.acquired() {
			t.Fatalf("after decline: mode=%s acquired=%v, want ask/false (out=%q)", sess.mode, j.acquired(), out.String())
		}

		// Confirm host auto -> transitions to auto and acquires lease eagerly.
		out.Reset()
		sess.input = newScannerSource(strings.NewReader("y\n"), &out)
		dispatchSlash(context.Background(), &out, sess, "/mode auto")
		if sess.mode != modeAuto || !j.acquired() {
			t.Fatalf("after confirm: mode=%s acquired=%v, want auto/true (out=%q)", sess.mode, j.acquired(), out.String())
		}

		// /grants clear does NOT change Permission Mode (independence).
		out.Reset()
		dispatchSlash(context.Background(), &out, sess, "/grants clear")
		if sess.mode != modeAuto {
			t.Fatalf("/grants clear mutated mode to %s, want auto", sess.mode)
		}

		// /clear resets auto -> ask.
		out.Reset()
		dispatchSlash(context.Background(), &out, sess, "/clear")
		if sess.mode != modeAsk {
			t.Fatalf("/clear left mode=%s, want ask", sess.mode)
		}

		// /mode edit -> /new resets edit -> ask.
		out.Reset()
		dispatchSlash(context.Background(), &out, sess, "/mode edit")
		if sess.mode != modeEdit {
			t.Fatalf("/mode edit left mode=%s", sess.mode)
		}
		out.Reset()
		dispatchSlash(context.Background(), &out, sess, "/new")
		if sess.mode != modeAsk {
			t.Fatalf("/new left mode=%s, want ask", sess.mode)
		}

		// /mode plan is preserved across /new and /clear.
		out.Reset()
		dispatchSlash(context.Background(), &out, sess, "/mode plan")
		dispatchSlash(context.Background(), &out, sess, "/new")
		dispatchSlash(context.Background(), &out, sess, "/clear")
		if sess.mode != modePlan {
			t.Fatalf("plan mode changed across /new+/clear: %s", sess.mode)
		}
	})

	t.Run("/mode edit refuses cleanly on checkpoint lease contention", func(t *testing.T) {
		root := t.TempDir()
		data := t.TempDir()
		t.Setenv("XDG_DATA_HOME", data)

		holder, err := openCheckpointStore(context.Background(), os.Getenv, root)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = holder.Close() }()

		ws, err := agenttools.NewWorkspace(root)
		if err != nil {
			t.Fatal(err)
		}
		j := newLazyCheckpointJournal(ws, root, os.Getenv, nil)
		defer func() { _ = j.Close() }()

		sess := newTestSession(t, &scriptCaller{}, root)
		sess.profile = golemruntime.ProfileTrusted
		sess.allowWrite = true
		sess.stdinTerminal = true
		sess.journal = j
		sess.mode = modeAsk

		var out bytes.Buffer
		dispatchSlash(context.Background(), &out, sess, "/mode edit")
		if sess.mode != modeAsk || j.acquired() {
			t.Fatalf("contended /mode edit: mode=%s acquired=%v, want ask/false (out=%q)", sess.mode, j.acquired(), out.String())
		}
		if !strings.Contains(out.String(), "mode not changed") {
			t.Fatalf("expected refusal notice, got %q", out.String())
		}
	})

	t.Run("/checkpoints reads lazily without acquiring exclusive lease; /undo acquires lazily", func(t *testing.T) {
		root := t.TempDir()
		data := t.TempDir()
		t.Setenv("XDG_DATA_HOME", data)

		ws, err := agenttools.NewWorkspace(root)
		if err != nil {
			t.Fatal(err)
		}
		j := newLazyCheckpointJournal(ws, root, os.Getenv, nil)
		defer func() { _ = j.Close() }()

		sess := newTestSession(t, &scriptCaller{}, root)
		sess.root = root
		sess.profile = golemruntime.ProfileTrusted
		sess.allowWrite = true
		sess.journal = j
		sess.mode = modeAsk

		var out bytes.Buffer
		dispatchSlash(context.Background(), &out, sess, "/checkpoints")
		if j.acquired() {
			t.Fatal("/checkpoints acquired lazy lease; must remain read-only")
		}
		if !strings.Contains(out.String(), "no checkpoints") {
			t.Fatalf("/checkpoints out = %q", out.String())
		}

		// Invalid /undo usage must NOT acquire the lease.
		out.Reset()
		dispatchSlash(context.Background(), &out, sess, "/undo bogus")
		if j.acquired() {
			t.Fatal("invalid /undo acquired lazy lease")
		}

		// Valid /undo acquires the lease lazily and runs cleanly.
		out.Reset()
		dispatchSlash(context.Background(), &out, sess, "/undo")
		if !j.acquired() {
			t.Fatal("/undo did not acquire lazy checkpoint lease")
		}
		if !strings.Contains(out.String(), "nothing to undo") {
			t.Fatalf("/undo out = %q", out.String())
		}
	})

	t.Run("successful /resume resets edit -> ask; failed /resume keeps edit", func(t *testing.T) {
		root := t.TempDir()
		dbPath := filepath.Join(t.TempDir(), "sessions.db")
		s, _, err := openSession(context.Background(), dbPath, "workspace:s1")
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = s.Close() }()
		if _, err := s.store.Save(context.Background(), conversation.Conversation{
			ID:       "workspace:s1",
			Messages: []conversation.Message{{Role: "user", Content: "hi"}},
		}); err != nil {
			t.Fatal(err)
		}

		sess := newTestSession(t, &scriptCaller{}, root)
		sess.profile = golemruntime.ProfileTrusted
		sess.session = s
		sess.mode = modeEdit

		// Failed /resume (missing ID) must preserve modeEdit.
		var out bytes.Buffer
		dispatchSlash(context.Background(), &out, sess, "/resume user:nonexistent")
		if sess.mode != modeEdit {
			t.Fatalf("failed /resume changed mode to %s, want edit", sess.mode)
		}

		// Successful /resume must reset modeEdit -> modeAsk.
		out.Reset()
		dispatchSlash(context.Background(), &out, sess, "/resume workspace:s1")
		if sess.mode != modeAsk {
			t.Fatalf("successful /resume left mode=%s, want ask (out=%q)", sess.mode, out.String())
		}
		if !strings.Contains(out.String(), "mode reset to ask") {
			t.Fatalf("expected mode reset notice, got %q", out.String())
		}
	})
}

// A status line about edits or grants must not read as "you will be asked
// again" while the Permission Mode still auto-approves, and "writes enabled"
// must not read as usable while mode plan withholds them.
func TestApprovalLinesNameTheActiveMode(t *testing.T) {
	newSess := func(t *testing.T, m permissionMode) *replSession {
		sess := newTestSession(t, &scriptCaller{}, t.TempDir())
		sess.profile = golemruntime.ProfileTrusted
		sess.allowWrite, sess.stdinTerminal, sess.mode = true, true, m
		return sess
	}
	run := func(t *testing.T, sess *replSession, line string) string {
		t.Helper()
		var out bytes.Buffer
		dispatchSlash(context.Background(), &out, sess, line)
		return out.String()
	}
	for _, m := range []permissionMode{modeEdit, modeAuto} {
		note := "mode " + string(m) + " still auto-approves; /mode ask stops it"
		for _, line := range []string{"/auto-edits off", "/auto-edits", "/grants", "/tools"} {
			if got := run(t, newSess(t, m), line); !strings.Contains(got, "auto-edits: off ("+note+")\n") {
				t.Errorf("%s in mode %s = %q, want the mode note", line, m, got)
			}
		}
		if got := run(t, newSess(t, m), "/grants clear"); !strings.Contains(got, "session grants cleared\n"+note+"\n") {
			t.Errorf("/grants clear in mode %s = %q, want the mode note", m, got)
		}
		sess := newSess(t, m)
		if got := autoEditLine(sess, true); got != "auto-edits: off ("+note+"; suspended: this conversation is exposed)" {
			t.Errorf("exposed strict line in mode %s = %q", m, got)
		}
		if got := run(t, sess, "/auto-edits on"); got != "auto-edits: on\n" {
			t.Errorf("/auto-edits on in mode %s = %q", m, got)
		}
	}
	for _, m := range []permissionMode{modePlan, modeAsk} {
		if got := run(t, newSess(t, m), "/auto-edits off"); got != "auto-edits: off\n" {
			t.Errorf("/auto-edits off in mode %s = %q, want the plain line", m, got)
		}
	}

	const withheld = "mode plan still withholds them; /mode ask to use them\n"
	if got := run(t, newSess(t, modePlan), "/allow-write"); got != "writes already enabled\n"+withheld {
		t.Errorf("/allow-write in mode plan = %q", got)
	}
	if got := run(t, newSess(t, modeAsk), "/allow-write"); got != "writes already enabled\n" {
		t.Errorf("/allow-write in mode ask = %q", got)
	}
	root := t.TempDir()
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	ws, err := agenttools.NewWorkspace(root)
	if err != nil {
		t.Fatal(err)
	}
	sess := newSess(t, modePlan)
	sess.journal = newLazyCheckpointJournal(ws, root, os.Getenv, nil)
	defer func() { _ = sess.journal.Close() }()
	if got := run(t, sess, "/allow-write"); !strings.Contains(got, "writes enabled (checkpoint lease acquired") || !strings.HasSuffix(got, withheld) {
		t.Errorf("/allow-write acquiring in mode plan = %q", got)
	}
}

func TestModeEndToEndTurnLazyLeaseAndProvenance(t *testing.T) {
	root := t.TempDir()
	data := t.TempDir()
	t.Setenv("XDG_DATA_HOME", data)

	ws, err := agenttools.NewWorkspace(root)
	if err != nil {
		t.Fatal(err)
	}
	j := newLazyCheckpointJournal(ws, root, os.Getenv, nil)
	defer func() { _ = j.Close() }()

	writeTools := agenttools.NewMutatingTools(ws, j)
	gitTools := agenttools.NewGitReadTools(ws)
	extraTools := append(append([]agent.Tool{}, gitTools...), writeTools...)

	writeCall := provider.ToolCall{
		ID:   "w1",
		Type: "function",
		Function: provider.ToolCallFunction{
			Name:      "write_file",
			Arguments: json.RawMessage(`{"path":"hello.txt","content":"hi\n"}`),
		},
	}

	caller := &scriptCaller{responses: []agent.ModelResult{
		// Turn 1 (ask, denied): proposes write_file -> denied -> model finishes
		{Response: provider.ChatResponse{ToolCalls: []provider.ToolCall{writeCall}}},
		{Response: provider.ChatResponse{Content: "denied ok"}},
		// Turn 2 (edit, auto-approved): proposes write_file -> auto-approved by mode -> model finishes
		{Response: provider.ChatResponse{ToolCalls: []provider.ToolCall{writeCall}}},
		{Response: provider.ChatResponse{Content: "wrote ok"}},
	}}
	rt, err := golemruntime.New(context.Background(), golemruntime.Options{
		Root:         root,
		Profile:      golemruntime.ProfileTrusted,
		Tools:        extraTools,
		Orchestrator: agent.New(caller, agent.ContextManager{}),
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rt.Close() }()

	sess := &replSession{
		profile:       golemruntime.ProfileTrusted,
		mode:          modeAsk,
		runtime:       rt,
		tools:         extraTools,
		root:          root,
		stdinTerminal: true,
		allowWrite:    true,
		journal:       j,
		grants:        newApprovalGrants(),
		maxSteps:      16,
	}

	// Turn 1: denied write in ask mode must NOT acquire lazy checkpoint lease.
	var out bytes.Buffer
	src1 := newScannerSource(strings.NewReader("n\n"), &out)
	res1, err := runOnce(context.Background(), &out, nil, sess, "write hello", src1)
	if err != nil {
		t.Fatalf("turn 1 err = %v", err)
	}
	if !res1.ToolCalls[0].Denied {
		t.Fatalf("turn 1 call should be denied: %+v", res1.ToolCalls[0])
	}
	if j.acquired() {
		t.Fatal("denied write acquired lazy checkpoint lease")
	}
	if _, serr := os.Stat(filepath.Join(root, "hello.txt")); !os.IsNotExist(serr) {
		t.Fatalf("denied write created hello.txt: %v", serr)
	}

	// Turn 2: edit mode auto-approves keyed write_file, acquires lazy lease
	// post-approval / pre-mutation, keeps ViaGrant=false, sets ApprovalMode=edit,
	// mints zero grants, and seals a checkpoint.
	sess.mode = modeEdit
	out.Reset()
	src2 := newScannerSource(strings.NewReader(""), &out)
	res2, err := runOnce(context.Background(), &out, nil, sess, "write hello", src2)
	if err != nil {
		t.Fatalf("turn 2 err = %v (out=%q)", err, out.String())
	}
	if len(res2.ToolCalls) != 1 {
		t.Fatalf("turn 2 tool calls = %d, want 1", len(res2.ToolCalls))
	}
	rec := res2.ToolCalls[0]
	if !rec.Invoked || rec.Denied || rec.AutoApproved || rec.ApprovalMode != "edit" {
		t.Fatalf("turn 2 record = %+v, want Invoked=true Denied=false AutoApproved=false ApprovalMode=edit", rec)
	}
	if sess.grants.count() != 0 {
		t.Fatalf("edit mode minted %d grant(s), want 0", sess.grants.count())
	}
	if !j.acquired() {
		t.Fatal("approved write did not acquire lazy checkpoint lease")
	}
	if sess.checkpoints.completed != 1 {
		t.Fatalf("completed checkpoints = %d, want 1", sess.checkpoints.completed)
	}
	if !strings.Contains(out.String(), "auto-approved (mode: edit)") {
		t.Fatalf("turn 2 output missing mode auto-approval line:\n%s", out.String())
	}
}

type modeFailWriter struct{ err error }

func (w modeFailWriter) Write([]byte) (int, error) { return 0, w.err }

func TestHostAutoConsentNotShown(t *testing.T) {
	t.Run("startup fails closed when warning write fails", func(t *testing.T) {
		promptCalled := false
		err := confirmHostAutoStartup(
			context.Background(),
			strings.NewReader("y\n"),
			modeFailWriter{err: errors.New("broken pipe")},
			true,
			true,
			func(context.Context, string) (bool, error) {
				promptCalled = true
				return true, nil
			},
		)
		if !errors.Is(err, errConsentNotShown) {
			t.Fatalf("err = %v, want errConsentNotShown", err)
		}
		if promptCalled {
			t.Fatal("promptYN called after warning write failure")
		}
	})

	t.Run("mid-session /mode auto fails closed when warning write fails", func(t *testing.T) {
		root := t.TempDir()
		data := t.TempDir()
		t.Setenv("XDG_DATA_HOME", data)

		ws, err := agenttools.NewWorkspace(root)
		if err != nil {
			t.Fatal(err)
		}
		j := newLazyCheckpointJournal(ws, root, os.Getenv, nil)
		defer func() { _ = j.Close() }()

		sess := newTestSession(t, &scriptCaller{}, root)
		sess.profile = golemruntime.ProfileTrusted
		sess.allowWrite = true
		sess.allowExec = true
		sess.stdinTerminal = true
		sess.journal = j
		sess.mode = modeAsk
		sess.input = newScannerSource(strings.NewReader("y\n"), &bytes.Buffer{})

		dispatchSlash(context.Background(), modeFailWriter{err: errors.New("broken pipe")}, sess, "/mode auto")
		if !errors.Is(sess.consentNotShown, errConsentNotShown) {
			t.Fatalf("sess.consentNotShown = %v, want errConsentNotShown", sess.consentNotShown)
		}
		var cmdErr *commandConsentError
		if !errors.As(sess.consentNotShown, &cmdErr) || cmdErr.command != "/mode" {
			t.Fatalf("sess.consentNotShown = %T (%v), want *commandConsentError for /mode", sess.consentNotShown, sess.consentNotShown)
		}
		if sess.mode != modeAsk {
			t.Fatalf("sess.mode = %s, want ask", sess.mode)
		}
		if j.acquired() {
			t.Fatal("failed warning write acquired lazy checkpoint lease")
		}
	})

	t.Run("mid-session /mode auto wraps ReadAnswer errConsentNotShown", func(t *testing.T) {
		root := t.TempDir()
		sess := newTestSession(t, &scriptCaller{}, root)
		sess.profile = golemruntime.ProfileTrusted
		sess.allowWrite = true
		sess.allowExec = true
		sess.stdinTerminal = true
		sess.mode = modeAsk
		sess.input = &scriptedRewindSource{errAt: 0, err: questionNotShown(errors.New("broken pipe"))}

		var out bytes.Buffer
		dispatchSlash(context.Background(), &out, sess, "/mode auto")
		if !errors.Is(sess.consentNotShown, errConsentNotShown) {
			t.Fatalf("sess.consentNotShown = %v, want errConsentNotShown", sess.consentNotShown)
		}
		var cmdErr *commandConsentError
		if !errors.As(sess.consentNotShown, &cmdErr) || cmdErr.command != "/mode" {
			t.Fatalf("sess.consentNotShown = %T (%v), want *commandConsentError for /mode", sess.consentNotShown, sess.consentNotShown)
		}
		if sess.mode != modeAsk {
			t.Fatalf("sess.mode = %s, want ask", sess.mode)
		}
	})
}

func TestSandboxedAutoSkipsHostConfirmation(t *testing.T) {
	t.Run("non-TTY sandboxed -mode auto flags resolve Trusted + auto without host confirmation", func(t *testing.T) {
		f, err := parseFlags([]string{"-mode", "auto", "-sandbox", "seatbelt"})
		if err != nil {
			t.Fatalf("parseFlags: %v", err)
		}
		if err := validateFlags(f); err != nil {
			t.Fatalf("validateFlags: %v", err)
		}
		f, _, _ = normalizeFlags(f)
		p, _, _ := resolveProfileFor(f, false)
		m := resolveMode(f, p)
		sb := resolveSandbox(f)
		if p != golemruntime.ProfileTrusted || m != modeAuto || !nativeSandbox(sb) {
			t.Fatalf("got (profile=%s, mode=%s, nativeSandbox=%v), want (trusted, auto, true)", p, m, nativeSandbox(sb))
		}
	})

	t.Run("mid-session sandboxed /mode auto skips host prompt even without terminal", func(t *testing.T) {
		root := t.TempDir()
		data := t.TempDir()
		t.Setenv("XDG_DATA_HOME", data)

		ws, err := agenttools.NewWorkspace(root)
		if err != nil {
			t.Fatal(err)
		}
		j := newLazyCheckpointJournal(ws, root, os.Getenv, nil)
		defer func() { _ = j.Close() }()

		sess := newTestSession(t, &scriptCaller{}, root)
		sess.profile = golemruntime.ProfileTrusted
		sess.sandbox = agenttools.SandboxConfig{Runtime: agenttools.SandboxRuntimeSeatbelt}
		sess.allowWrite = true
		sess.allowExec = true
		sess.stdinTerminal = false
		sess.journal = j
		sess.mode = modeAsk

		var out bytes.Buffer
		dispatchSlash(context.Background(), &out, sess, "/mode auto")
		if sess.mode != modeAuto {
			t.Fatalf("sess.mode = %s, want auto (out=%q)", sess.mode, out.String())
		}
		if !j.acquired() {
			t.Fatal("sandboxed /mode auto did not acquire lazy checkpoint lease eagerly")
		}
		if strings.Contains(out.String(), hostAutoPrompt) {
			t.Fatalf("sandboxed /mode auto should not prompt for unsandboxed host consent: %q", out.String())
		}
	})
}

func TestLazyCheckpointJournalPrepareRechecksInterruptedUndo(t *testing.T) {
	root := t.TempDir()
	data := t.TempDir()
	t.Setenv("XDG_DATA_HOME", data)

	ws, err := agenttools.NewWorkspace(root)
	if err != nil {
		t.Fatal(err)
	}
	j := newLazyCheckpointJournal(ws, root, os.Getenv, nil)
	defer func() { _ = j.Close() }()

	// Begin turn while no store exists yet: snapshot peek sees undoing == 0.
	turnCtx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := j.beginTurn(turnCtx, "edit after hidden undoing", cancel); err != nil {
		t.Fatalf("beginTurn: %v", err)
	}
	if j.acquired() {
		t.Fatal("beginTurn acquired lazy lease")
	}

	// Another process writes a checkpoint, marks it undoing (simulating a
	// crashed undo), and releases the workspace lease before Prepare runs.
	holderStore, err := openCheckpointStore(context.Background(), os.Getenv, root)
	if err != nil {
		t.Fatalf("openCheckpointStore: %v", err)
	}
	holderTools, holderJ, err := buildWriteTools(root, holderStore, os.Getenv, nil)
	if err != nil {
		_ = holderStore.Close()
		t.Fatalf("buildWriteTools: %v", err)
	}
	if err := holderJ.beginTurn(context.Background(), "seed", func() {}); err != nil {
		_ = holderStore.Close()
		t.Fatalf("holder beginTurn: %v", err)
	}
	applyTool(t, holderTools, "write_file", map[string]any{"path": "seed.txt", "content": "v1\n"})
	mustSealTurn(t, holderJ)
	groups, err := holderStore.newestCompleted(context.Background(), 1)
	if err != nil || len(groups) != 1 {
		_ = holderStore.Close()
		t.Fatalf("newestCompleted: %v, len=%d", err, len(groups))
	}
	if err := holderStore.markUndoing(context.Background(), []int64{groups[0].id}); err != nil {
		_ = holderStore.Close()
		t.Fatalf("markUndoing: %v", err)
	}
	if err := holderStore.Close(); err != nil {
		t.Fatalf("holderStore.Close: %v", err)
	}

	// Now Prepare runs on j: it lazily acquires the lease, rechecks D5 under
	// the live store, refuses with errInterruptedUndoPending, cancels the turn,
	// and does NOT latch fatal.
	_, err = j.Prepare(agenttools.MutationRecord{
		Path:      "other.txt",
		AfterHash: agenttools.ContentHash([]byte("new\n")),
	})
	if !errors.Is(err, errInterruptedUndoPending) {
		t.Fatalf("Prepare err = %v, want errInterruptedUndoPending", err)
	}
	if turnCtx.Err() == nil {
		t.Fatal("Prepare did not cancel turn context on interrupted undo")
	}
	if j.fatalErr() != nil {
		t.Fatalf("Prepare latched fatal on interrupted undo: %v", j.fatalErr())
	}
	if _, sealErr := j.sealTurn(context.Background()); !errors.Is(sealErr, errInterruptedUndoPending) {
		t.Fatalf("sealTurn err = %v, want errInterruptedUndoPending", sealErr)
	}
}

func TestHandleModeAutoAtomicDualMountFailureAndInspectModeDisplay(t *testing.T) {
	t.Run("/mode auto failing exec build does not leave partial write mount or checkpoint lock", func(t *testing.T) {
		root := t.TempDir()
		data := t.TempDir()
		t.Setenv("XDG_DATA_HOME", data)

		origExec := buildExecMountFn
		buildExecMountFn = func(string, agenttools.SandboxConfig, agenttools.ExecToolsOptions) (*agenttools.BackgroundManager, []agent.Tool, error) {
			return nil, nil, errors.New("injected exec build failure")
		}
		t.Cleanup(func() { buildExecMountFn = origExec })

		sess := newMountSession(t, &captureCaller{answer: "ok"}, root)
		sess.profile = golemruntime.ProfileTrusted
		sess.stdinTerminal = true
		sess.mode = modeAsk
		sess.input = newScannerSource(strings.NewReader("y\n"), &bytes.Buffer{})

		var out bytes.Buffer
		dispatchSlash(context.Background(), &out, sess, "/mode auto")
		if sess.mode != modeAsk || sess.allowWrite || sess.allowExec || sess.journal != nil {
			t.Fatalf("failed atomic /mode auto mutated session: mode=%s allowWrite=%v allowExec=%v journal=%v out=%q",
				sess.mode, sess.allowWrite, sess.allowExec, sess.journal != nil, out.String())
		}
		if !strings.Contains(out.String(), "mode not changed") {
			t.Fatalf("expected 'mode not changed' line, got %q", out.String())
		}
		cpPath, err := checkpointDBPath(os.Getenv, root)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := os.Stat(cpPath + ".lock"); !os.IsNotExist(err) {
			t.Fatalf("failed atomic /mode auto created checkpoint lock: %v", err)
		}
	})

	t.Run("modeStatusSummary clarifies ask under inspect", func(t *testing.T) {
		cases := []struct {
			profile golemruntime.Profile
			mode    permissionMode
			want    string
		}{
			{golemruntime.ProfileInspect, modePlan, "plan"},
			{golemruntime.ProfileInspect, modeAsk, "ask (read-only under inspect)"},
			{golemruntime.ProfileTrusted, modeAsk, "ask"},
			{golemruntime.ProfileTrusted, modePlan, "plan"},
			{golemruntime.ProfileTrusted, modeEdit, "edit"},
			{golemruntime.ProfileTrusted, modeAuto, "auto"},
		}
		for _, tc := range cases {
			got := modeStatusSummary(&replSession{profile: tc.profile, mode: tc.mode})
			if got != tc.want {
				t.Errorf("modeStatusSummary(%s, %s) = %q, want %q", tc.profile, tc.mode, got, tc.want)
			}
		}
	})
}
