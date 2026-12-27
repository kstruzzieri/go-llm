//go:build darwin || linux

package main

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/kstruzzieri/go-llm/agent"
	agenttools "github.com/kstruzzieri/go-llm/agent/tools"
	golemruntime "github.com/kstruzzieri/go-llm/golem"
	"github.com/kstruzzieri/go-llm/provider"
)

// TestNativeSandboxShutdownDeliversGitCheckNoticeWithoutPrompt exercises the
// real Seatbelt/bwrap post-run git check when a running background job is torn
// down at REPL exit: the recovery notice must be delivered before Shutdown
// returns and must not print a spurious "golem> " prompt after exit.
func TestNativeSandboxShutdownDeliversGitCheckNoticeWithoutPrompt(t *testing.T) {
	requireBinary(t, "sh")
	requireBinary(t, "sleep")

	for _, tc := range []struct {
		name      string
		lateMount bool
	}{
		{"startup bgManager shutdown", false},
		{"late /allow-exec closeLateMounts", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("XDG_DATA_HOME", t.TempDir())
			root := canonicalDir(t, t.TempDir())
			policy := nativePolicyForTest(t, root)
			startCall := provider.ToolCall{
				ID:   "bg1",
				Type: "function",
				Function: provider.ToolCallFunction{
					Name:      "start_command",
					Arguments: json.RawMessage(`{"argv":["sh","-c","mkdir -p sub/objects sub/refs && printf 'ref: refs/heads/main\n' > sub/HEAD && : > sub/ready && sleep 30"]}`),
				},
			}
			caller := &scriptCaller{responses: []agent.ModelResult{
				{Response: provider.ChatResponse{ToolCalls: []provider.ToolCall{startCall}}},
				{Response: provider.ChatResponse{Content: "started", Done: true}},
			}}

			fileTools, err := buildTools(root, nil)
			if err != nil {
				t.Fatalf("buildTools: %v", err)
			}
			var (
				mgr       *agenttools.BackgroundManager
				execTools []agent.Tool
			)
			if !tc.lateMount {
				mgr, execTools, err = buildExecMount(root, policy, agenttools.ExecToolsOptions{})
				if err != nil {
					t.Fatalf("buildExecMount: %v", err)
				}
				t.Cleanup(mgr.Shutdown)
			}

			out, errOut := &lockedBuffer{}, &lockedBuffer{}
			interrupts := make(chan struct{}, 1)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			ctrl := newReplControl(out, errOut, interrupts, cancel)

			var in systemInputs
			system := composeSystem(in)
			slot, err := agenttools.NewVerifierSlot(root, policy)
			if err != nil {
				t.Fatalf("NewVerifierSlot: %v", err)
			}
			orch := agent.New(caller, agent.ContextManager{}, agent.WithVerifier(slot))
			rt, err := golemruntime.New(ctx, golemruntime.Options{
				Root:           root,
				System:         system,
				Profile:        golemruntime.ProfileTrusted,
				Sandbox:        policy,
				Tools:          execTools,
				MaxSteps:       16,
				Orchestrator:   orch,
				FailureMessage: runFailureMessage,
			})
			if err != nil {
				t.Fatalf("runtime.New: %v", err)
			}
			t.Cleanup(func() { _ = rt.Close() })

			sess := &replSession{
				profile:       golemruntime.ProfileTrusted,
				mode:          modeAsk,
				orch:          orch,
				runtime:       rt,
				tools:         append(append([]agent.Tool(nil), fileTools...), execTools...),
				baseSystem:    system,
				stdinTerminal: true,
				sysInputs:     in,
				root:          root,
				readToolCount: len(fileTools),
				mountAt:       len(fileTools),
				sandbox:       policy,
				allowExec:     !tc.lateMount,
				bgManager:     mgr,
				grants:        newApprovalGrants(),
				verifier:      slot,
				maxSteps:      4,
				clock:         time.Now,
				control:       ctrl,
				notice:        ctrl.notice,
			}
			t.Cleanup(func() { _ = sess.closeLateMounts() })

			pr, pw := ioPipeForTest(t)
			src := newScannerSource(pr, out)
			ctrl.setIdleDisplay(src.IdleDisplay)

			replDone := make(chan error, 1)
			go func() {
				replDone <- runREPL(ctx, src, out, interrupts, sess)
			}()

			writeLine := func(s string) {
				t.Helper()
				if _, werr := pw.Write([]byte(s)); werr != nil {
					t.Fatalf("write %q: %v", s, werr)
				}
			}
			waitDiag := func(desc string, cond func() bool) {
				t.Helper()
				deadline := time.Now().Add(10 * time.Second)
				for time.Now().Before(deadline) {
					if cond() {
						return
					}
					time.Sleep(5 * time.Millisecond)
				}
				t.Fatalf("timed out waiting for %s\nout=%q\nerrOut=%q", desc, out.String(), errOut.String())
			}

			if tc.lateMount {
				writeLine("/allow-exec\n")
				waitDiag("late /allow-exec mount", func() bool { return strings.Contains(out.String(), "exec enabled") })
			}
			writeLine("start fixture\ny\n")
			waitDiag("sub/ready marker", func() bool {
				_, serr := os.Stat(filepath.Join(root, "sub", "ready"))
				return serr == nil
			})
			waitDiag("turn answer", func() bool { return strings.Contains(out.String(), "started") })
			_ = pw.Close()

			if err := <-replDone; err != nil {
				t.Fatalf("runREPL: %v", err)
			}
			ctrl.leavePrompt()
			ctrl.setIdleDisplay(nil)
			outBeforeShutdown := out.String()

			if tc.lateMount {
				if err := sess.closeLateMounts(); err != nil {
					t.Fatalf("closeLateMounts: %v", err)
				}
			} else {
				mgr.Shutdown()
			}

			entries, err := os.ReadDir(filepath.Join(root, "sub"))
			if err != nil {
				t.Fatalf("ReadDir(sub): %v", err)
			}
			var held string
			for _, e := range entries {
				if strings.HasPrefix(e.Name(), "HEAD.golem-held-") {
					held = e.Name()
				}
			}
			if held == "" {
				t.Fatalf("post-run git check did not hold sub/HEAD; entries=%v", entries)
			}

			wantNote := "note: held back new git metadata: sub/HEAD → sub/" + held + " (rename it back to restore)\n"
			if got := errOut.String(); !strings.Contains(got, wantNote) {
				t.Fatalf("errOut missing shutdown git-check note %q:\nerrOut=%q\nout=%q", wantNote, got, out.String())
			}
			if strings.Contains(errOut.String(), promptText) {
				t.Fatalf("errOut printed spurious prompt: %q", errOut.String())
			}
			if after := strings.TrimPrefix(out.String(), outBeforeShutdown); after != "" {
				t.Fatalf("stdout received unexpected post-exit output (spurious prompt?): %q", after)
			}
		})
	}
}

func ioPipeForTest(t *testing.T) (*os.File, *os.File) {
	t.Helper()
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatalf("os.Pipe: %v", err)
	}
	t.Cleanup(func() {
		_ = r.Close()
		_ = w.Close()
	})
	return r, w
}
