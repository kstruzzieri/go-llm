package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/kstruzzieri/go-llm/agent"
	golemruntime "github.com/kstruzzieri/go-llm/golem"
	"github.com/kstruzzieri/go-llm/provider"
)

type rewindFuncCaller func(context.Context, provider.ChatRequest, func(provider.ChatResponse) error) (agent.ModelResult, error)

func (f rewindFuncCaller) Chat(ctx context.Context, req provider.ChatRequest, onToken func(provider.ChatResponse) error) (agent.ModelResult, error) {
	return f(ctx, req, onToken)
}

// scriptedRewindSource serves scripted answers to ReadAnswer and optionally
// invokes onPrompt before returning each answer (used to inject concurrent
// checkpoint changes between browse and confirmation).
type scriptedRewindSource struct {
	answers  []string
	onPrompt func(idx int, prompt string)
	idx      int
	prompts  []string
	errAt    int
	err      error
}

func (s *scriptedRewindSource) ReadGoal(context.Context, string) (string, bool, error) {
	return "", false, nil
}
func (s *scriptedRewindSource) RecordGoal(string)  {}
func (s *scriptedRewindSource) IdleDisplay(string) {}
func (s *scriptedRewindSource) Close() error       { return nil }
func (s *scriptedRewindSource) ReadAnswer(_ context.Context, prompt string) (string, bool, error) {
	cur := s.idx
	s.idx++
	s.prompts = append(s.prompts, prompt)
	if s.onPrompt != nil {
		s.onPrompt(cur, prompt)
	}
	if s.err != nil && cur == s.errAt {
		return "", false, s.err
	}
	if cur >= len(s.answers) {
		return "", false, nil
	}
	return s.answers[cur], true, nil
}

// stageSignedCheckpoints writes N sealed, Ed25519-authenticated checkpoints
// for root under dataDir, then closes the store cleanly so no writer lease
// remains held. Returns the checkpoint IDs in oldest-to-newest order.
func stageSignedCheckpoints(t *testing.T, root, dataDir string, turns []struct {
	goal    string
	path    string
	content string
}) []int64 {
	t.Helper()
	ctx := context.Background()
	getenv := testGetenv(dataDir)
	store, err := openCheckpointStore(ctx, getenv, root)
	if err != nil {
		t.Fatal(err)
	}
	wt, journal, err := buildWriteTools(root, store, getenv, nil)
	if err != nil {
		_ = store.Close()
		t.Fatal(err)
	}
	var ids []int64
	for _, turn := range turns {
		_, _ = beginTestTurn(t, journal, turn.goal)
		if res := applyTool(t, wt, "write_file", map[string]any{"path": turn.path, "content": turn.content}); res.IsError {
			_ = store.Close()
			t.Fatalf("write %s: %s", turn.path, res.Content)
		}
		sealed, serr := journal.sealTurn(ctx)
		if serr != nil || sealed.id == 0 {
			_ = store.Close()
			t.Fatalf("sealTurn: (%+v, %v)", sealed, serr)
		}
		ids = append(ids, sealed.id)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	return ids
}

func TestSurfacedUndoFooterOnNormalCanceledAndPartialTurns(t *testing.T) {
	t.Run("normal mutating turn surfaces distinct file count and checkpoint ID", func(t *testing.T) {
		root := t.TempDir()
		caller := &scriptCaller{responses: []agent.ModelResult{
			toolStep("w1", "write_file", `{"path":"a.txt","content":"A1\n"}`),
			toolStep("w2", "write_file", `{"path":"a.txt","content":"A2\n"}`),
			toolStep("w3", "write_file", `{"path":"b.txt","content":"B1\n"}`),
			answerStep("done editing"),
		}}
		sess, _ := newCheckpointWriteSession(t, caller, root)
		var out strings.Builder
		src := &stubAnswerSource{line: "y", ok: true}
		if _, err := runOnce(context.Background(), &out, nil, sess, "edit two files", src); err != nil {
			t.Fatalf("runOnce: %v\n%s", err, out.String())
		}
		got := out.String()
		if !strings.Contains(got, "2 files changed · checkpoint #1 saved · /undo to revert\n") {
			t.Fatalf("output missing surfaced undo footer:\n%s", got)
		}
		if strings.Contains(got, "/undo 1") {
			t.Fatalf("footer must never suggest /undo <ID>:\n%s", got)
		}
		if sess.checkpoints.state != checkpointSummaryAvailable || sess.checkpoints.completed != 1 {
			t.Fatalf("sess.checkpoints = %+v, want available completed=1", sess.checkpoints)
		}
	})

	t.Run("non-mutating turn omits checkpoint hint", func(t *testing.T) {
		root := t.TempDir()
		caller := &scriptCaller{responses: []agent.ModelResult{answerStep("nothing changed")}}
		sess, _ := newCheckpointWriteSession(t, caller, root)
		var out strings.Builder
		if _, err := runOnce(context.Background(), &out, nil, sess, "just answer", &promptFatalSource{t: t}); err != nil {
			t.Fatalf("runOnce: %v", err)
		}
		if strings.Contains(out.String(), "checkpoint #") || strings.Contains(out.String(), "/undo to revert") {
			t.Fatalf("read-only turn emitted checkpoint hint:\n%s", out.String())
		}
	})

	t.Run("canceled turn after applied write emits canceled and checkpoint hint", func(t *testing.T) {
		root := t.TempDir()
		interrupts := make(chan struct{}, 1)
		step := 0
		caller := rewindFuncCaller(func(ctx context.Context, _ provider.ChatRequest, _ func(provider.ChatResponse) error) (agent.ModelResult, error) {
			step++
			if step == 1 {
				return toolStep("w1", "write_file", `{"path":"a.txt","content":"partial\n"}`), nil
			}
			interrupts <- struct{}{}
			<-ctx.Done()
			return agent.ModelResult{}, ctx.Err()
		})
		sess, _ := newCheckpointWriteSession(t, caller, root)
		var out strings.Builder
		src := &stubAnswerSource{line: "y", ok: true}
		_, err := runOnce(context.Background(), &out, interrupts, sess, "write then cancel", src)
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("err = %v, want context.Canceled", err)
		}
		got := out.String()
		if !strings.Contains(got, "canceled\n") {
			t.Fatalf("expected canceled line:\n%s", got)
		}
		if !strings.Contains(got, "1 file changed · checkpoint #1 saved · /undo to revert\n") {
			t.Fatalf("canceled exit missing saved-checkpoint hint:\n%s", got)
		}
		if strings.Contains(got, "/undo 1") {
			t.Fatalf("canceled exit must never suggest /undo <ID>:\n%s", got)
		}
	})

	t.Run("partial-turn provider error after applied write emits checkpoint hint", func(t *testing.T) {
		root := t.TempDir()
		step := 0
		caller := rewindFuncCaller(func(_ context.Context, _ provider.ChatRequest, _ func(provider.ChatResponse) error) (agent.ModelResult, error) {
			step++
			if step == 1 {
				return toolStep("w1", "write_file", `{"path":"a.txt","content":"partial\n"}`), nil
			}
			return agent.ModelResult{}, errors.New("provider boom")
		})
		sess, _ := newCheckpointWriteSession(t, caller, root)
		var out strings.Builder
		src := &stubAnswerSource{line: "y", ok: true}
		if _, err := runOnce(context.Background(), &out, nil, sess, "write then fail", src); err == nil {
			t.Fatal("expected provider error")
		}
		got := out.String()
		if !strings.Contains(got, "1 file changed · checkpoint #1 saved · /undo to revert\n") {
			t.Fatalf("error exit missing saved-checkpoint hint:\n%s", got)
		}
	})
}

func TestReadOnlyCheckpointsWithoutWriterLease(t *testing.T) {
	t.Run("empty workspace in Inspect and Trusted creates no files", func(t *testing.T) {
		for _, prof := range []golemruntime.Profile{golemruntime.ProfileInspect, golemruntime.ProfileTrusted} {
			root := t.TempDir()
			dataDir := t.TempDir()
			sess := &replSession{profile: prof, root: root, getenv: testGetenv(dataDir)}
			var out strings.Builder
			_, _ = dispatchSlash(context.Background(), &out, sess, "/checkpoints")
			if got := strings.TrimSpace(out.String()); got != "no checkpoints" {
				t.Fatalf("%s /checkpoints = %q, want %q", prof, got, "no checkpoints")
			}
			if _, err := os.Lstat(filepath.Join(dataDir, "golem")); !os.IsNotExist(err) {
				t.Fatalf("%s /checkpoints created files: %v", prof, err)
			}
		}
	})

	t.Run("authenticates signed checkpoints read-only in Inspect without acquiring writer lease", func(t *testing.T) {
		root := t.TempDir()
		dataDir := t.TempDir()
		stageSignedCheckpoints(t, root, dataDir, []struct {
			goal, path, content string
		}{
			{"first turn", "a.txt", "A1\n"},
			{"second turn", "b.txt", "B1\n"},
		})
		sess := &replSession{profile: golemruntime.ProfileInspect, root: root, getenv: testGetenv(dataDir)}
		var out strings.Builder
		_, _ = dispatchSlash(context.Background(), &out, sess, "/checkpoints")
		got := out.String()
		if !strings.Contains(got, "second turn [receipts verified]") || !strings.Contains(got, "first turn [receipts verified]") {
			t.Fatalf("read-only /checkpoints output:\n%s", got)
		}
		if sess.journal != nil || sess.lateStore != nil {
			t.Fatal("read-only /checkpoints acquired a writer lease")
		}
	})

	t.Run("reports unavailable when another process holds lock", func(t *testing.T) {
		root := t.TempDir()
		dataDir := t.TempDir()
		stageSignedCheckpoints(t, root, dataDir, []struct {
			goal, path, content string
		}{{"turn 1", "a.txt", "A1\n"}})
		holder, err := openCheckpointStore(context.Background(), testGetenv(dataDir), root)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = holder.Close() }()

		sess := &replSession{profile: golemruntime.ProfileTrusted, root: root, getenv: testGetenv(dataDir)}
		var out strings.Builder
		_, _ = dispatchSlash(context.Background(), &out, sess, "/checkpoints")
		if got := strings.TrimSpace(out.String()); got != "checkpoints unavailable" {
			t.Fatalf("locked /checkpoints = %q, want %q", got, "checkpoints unavailable")
		}
	})

	t.Run("reports unverifiable when signing key is missing", func(t *testing.T) {
		root := t.TempDir()
		dataDir := t.TempDir()
		stageSignedCheckpoints(t, root, dataDir, []struct {
			goal, path, content string
		}{{"turn 1", "a.txt", "A1\n"}})
		keyPath := filepath.Join(dataDir, "golem", "signing", "agent-ed25519.pem")
		if err := os.Remove(keyPath); err != nil {
			t.Fatal(err)
		}

		sess := &replSession{profile: golemruntime.ProfileTrusted, root: root, getenv: testGetenv(dataDir)}
		var out strings.Builder
		_, _ = dispatchSlash(context.Background(), &out, sess, "/checkpoints")
		if got := strings.TrimSpace(out.String()); got != "receipt history unverifiable; evidence labels unavailable" {
			t.Fatalf("missing-key /checkpoints = %q", got)
		}
		if _, err := os.Lstat(keyPath); !os.IsNotExist(err) {
			t.Fatalf("read-only /checkpoints recreated signing key: %v", err)
		}
	})
}

func TestRewindInteractiveFlow(t *testing.T) {
	t.Run("refuses outside Trusted and rejects extra args and non-TTY", func(t *testing.T) {
		for _, prof := range []golemruntime.Profile{golemruntime.ProfileInspect, golemruntime.ProfilePreview} {
			sess := &replSession{profile: prof, root: t.TempDir(), stdinTerminal: true, input: &scriptedRewindSource{}}
			var out strings.Builder
			_, _ = dispatchSlash(context.Background(), &out, sess, "/rewind")
			if !strings.Contains(out.String(), "writes disabled in profile "+prof.String()) {
				t.Fatalf("%s /rewind = %q", prof, out.String())
			}
		}
		sess := &replSession{profile: golemruntime.ProfileTrusted, root: t.TempDir(), stdinTerminal: true, input: &scriptedRewindSource{}}
		var out strings.Builder
		_, _ = dispatchSlash(context.Background(), &out, sess, "/rewind 1")
		if got := strings.TrimSpace(out.String()); got != "usage: /rewind" {
			t.Fatalf("extra arg = %q, want usage: /rewind", got)
		}
		out.Reset()
		sess.stdinTerminal = false
		_, _ = dispatchSlash(context.Background(), &out, sess, "/rewind")
		if !strings.Contains(out.String(), "/rewind requires an interactive terminal") {
			t.Fatalf("non-TTY = %q", out.String())
		}
	})

	t.Run("browse and cancel acquires no writer lease", func(t *testing.T) {
		root := t.TempDir()
		dataDir := t.TempDir()
		stageSignedCheckpoints(t, root, dataDir, []struct {
			goal, path, content string
		}{
			{"turn 1", "a.txt", "A1\n"},
			{"turn 2", "b.txt", "B1\n"},
		})
		for _, answers := range [][]string{{""}, {"q"}, {"1", "n"}} {
			src := &scriptedRewindSource{answers: answers}
			sess := &replSession{
				profile:       golemruntime.ProfileTrusted,
				root:          root,
				getenv:        testGetenv(dataDir),
				stdinTerminal: true,
				input:         src,
			}
			var out strings.Builder
			_, _ = dispatchSlash(context.Background(), &out, sess, "/rewind")
			if !strings.Contains(out.String(), "rewind canceled") {
				t.Fatalf("answers %v output = %q, want rewind canceled", answers, out.String())
			}
			if sess.journal != nil || sess.lateStore != nil {
				t.Fatalf("answers %v acquired writer lease despite cancel", answers)
			}
		}
	})

	t.Run("confirm acquires lease, restores selected checkpoints, and allows later /allow-write", func(t *testing.T) {
		root := t.TempDir()
		sess := newMountSession(t, &captureCaller{answer: "ok"}, root)
		dataDir := os.Getenv("XDG_DATA_HOME")
		stageSignedCheckpoints(t, root, dataDir, []struct {
			goal, path, content string
		}{
			{"turn 1", "a.txt", "A1\n"},
			{"turn 2", "b.txt", "B1\n"},
		})
		src := &scriptedRewindSource{answers: []string{"2", "y"}}
		sess.input = src
		var out strings.Builder
		_, _ = dispatchSlash(context.Background(), &out, sess, "/rewind")
		got := out.String()
		if !strings.Contains(got, "undid b.txt") || !strings.Contains(got, "undid a.txt") {
			t.Fatalf("/rewind output = %q", got)
		}
		if sess.journal == nil || sess.lateStore == nil {
			t.Fatal("confirmed /rewind did not retain checkpoint journal/lateStore")
		}
		if _, err := os.Stat(filepath.Join(root, "a.txt")); !os.IsNotExist(err) {
			t.Fatalf("a.txt survived rewind: %v", err)
		}
		if _, err := os.Stat(filepath.Join(root, "b.txt")); !os.IsNotExist(err) {
			t.Fatalf("b.txt survived rewind: %v", err)
		}
		if sess.checkpoints.state != checkpointSummaryAvailable || sess.checkpoints.completed != 0 {
			t.Fatalf("sess.checkpoints = %+v, want available completed=0", sess.checkpoints)
		}

		// Subsequent /allow-write must reuse the already-owned checkpoint store
		// instead of colliding with our own exclusive flock.
		out.Reset()
		_, _ = dispatchSlash(context.Background(), &out, sess, "/allow-write")
		if !sess.allowWrite || !strings.Contains(out.String(), "writes enabled") {
			t.Fatalf("/allow-write after /rewind failed: allowWrite=%v out=%q", sess.allowWrite, out.String())
		}
		if err := sess.closeLateMounts(); err != nil {
			t.Fatalf("closeLateMounts: %v", err)
		}
	})

	t.Run("revalidation aborts when checkpoints change between browse and confirm", func(t *testing.T) {
		root := t.TempDir()
		dataDir := t.TempDir()
		stageSignedCheckpoints(t, root, dataDir, []struct {
			goal, path, content string
		}{
			{"turn 1", "a.txt", "A1\n"},
		})
		src := &scriptedRewindSource{
			answers: []string{"1", "y"},
			onPrompt: func(idx int, _ string) {
				if idx == 1 {
					// Another process commits a newer checkpoint before confirmation.
					stageSignedCheckpoints(t, root, dataDir, []struct {
						goal, path, content string
					}{
						{"concurrent turn 2", "c.txt", "C1\n"},
					})
				}
			},
		}
		sess := &replSession{
			profile:       golemruntime.ProfileTrusted,
			root:          root,
			getenv:        testGetenv(dataDir),
			stdinTerminal: true,
			input:         src,
		}
		defer func() { _ = sess.closeLateMounts() }()
		var out strings.Builder
		_, _ = dispatchSlash(context.Background(), &out, sess, "/rewind")
		if !strings.Contains(out.String(), "rewind aborted: checkpoints changed since listing; run /rewind again") {
			t.Fatalf("expected revalidation abort, got:\n%s", out.String())
		}
		if _, err := os.Stat(filepath.Join(root, "a.txt")); err != nil {
			t.Fatalf("a.txt was modified despite abort: %v", err)
		}
		if _, err := os.Stat(filepath.Join(root, "c.txt")); err != nil {
			t.Fatalf("c.txt was modified despite abort: %v", err)
		}
	})

	t.Run("contention on confirm fails cleanly and is retryable after lock release", func(t *testing.T) {
		root := t.TempDir()
		dataDir := t.TempDir()
		stageSignedCheckpoints(t, root, dataDir, []struct {
			goal, path, content string
		}{
			{"turn 1", "a.txt", "A1\n"},
		})
		var holder *checkpointStore
		src := &scriptedRewindSource{
			answers: []string{"1", "y"},
			onPrompt: func(idx int, _ string) {
				if idx == 1 {
					var err error
					holder, err = openCheckpointStore(context.Background(), testGetenv(dataDir), root)
					if err != nil {
						t.Errorf("open holder: %v", err)
					}
				}
			},
		}
		sess := &replSession{
			profile:       golemruntime.ProfileTrusted,
			root:          root,
			getenv:        testGetenv(dataDir),
			stdinTerminal: true,
			input:         src,
		}
		defer func() { _ = sess.closeLateMounts() }()
		var out strings.Builder
		_, _ = dispatchSlash(context.Background(), &out, sess, "/rewind")
		if !strings.Contains(out.String(), "rewind failed:") || sess.journal != nil {
			t.Fatalf("expected contention failure with nil journal, got journal=%v out=%q", sess.journal != nil, out.String())
		}
		if err := holder.Close(); err != nil {
			t.Fatal(err)
		}

		// Retry after lock release succeeds cleanly.
		sess.input = &scriptedRewindSource{answers: []string{"1", "y"}}
		out.Reset()
		_, _ = dispatchSlash(context.Background(), &out, sess, "/rewind")
		if !strings.Contains(out.String(), "undid a.txt") {
			t.Fatalf("retry /rewind failed:\n%s", out.String())
		}
	})

	for _, resume := range []bool{false, true} {
		name := "new interrupted undo during selection"
		if resume {
			name = "interrupted undo expands during resume"
		}
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			root, data := t.TempDir(), t.TempDir()
			ids := stageSignedCheckpoints(t, root, data, []struct{ goal, path, content string }{
				{"older", "a.txt", "A"}, {"newer", "b.txt", "B"},
			})
			mark := func(id ...int64) {
				store, err := openCheckpointStore(ctx, testGetenv(data), root)
				if err != nil {
					t.Fatal(err)
				}
				defer func() {
					if err := store.Close(); err != nil {
						t.Fatal(err)
					}
				}()
				if err := store.markUndoing(ctx, id); err != nil {
					t.Fatal(err)
				}
			}
			answers := []string{"1", "y"}
			if resume {
				mark(ids[1])
				answers = []string{"y"}
			}
			src := &scriptedRewindSource{answers: answers, onPrompt: func(idx int, _ string) {
				if idx == len(answers)-1 {
					if resume {
						mark(ids[0])
					} else {
						mark(ids[1], ids[0])
					}
				}
			}}
			sess := &replSession{profile: golemruntime.ProfileTrusted, root: root, getenv: testGetenv(data), stdinTerminal: true, input: src}
			defer func() { _ = sess.closeLateMounts() }()
			var out strings.Builder
			_, _ = dispatchSlash(ctx, &out, sess, "/rewind")
			if !strings.Contains(out.String(), "rewind aborted") || sess.undoPending != 2 {
				t.Fatalf("pending = %d, output = %q", sess.undoPending, out.String())
			}
			for path, want := range map[string]string{"a.txt": "A", "b.txt": "B"} {
				if got, err := os.ReadFile(filepath.Join(root, path)); err != nil || string(got) != want {
					t.Fatalf("%s after abort = %q, %v", path, got, err)
				}
			}
			sess.input = &scriptedRewindSource{answers: []string{"y"}}
			out.Reset()
			_, _ = dispatchSlash(ctx, &out, sess, "/rewind")
			if !strings.Contains(out.String(), "resumed interrupted undo") || sess.undoPending != 0 {
				t.Fatalf("fresh confirmation = %q", out.String())
			}
		})
	}

	t.Run("resumes interrupted undo first", func(t *testing.T) {
		root := t.TempDir()
		dataDir := t.TempDir()
		ids := stageSignedCheckpoints(t, root, dataDir, []struct {
			goal, path, content string
		}{
			{"turn 1", "a.txt", "A1\n"},
			{"turn 2", "b.txt", "B1\n"},
		})
		s, err := openCheckpointStore(context.Background(), testGetenv(dataDir), root)
		if err != nil {
			t.Fatal(err)
		}
		if err := s.markUndoing(context.Background(), []int64{ids[1]}); err != nil {
			_ = s.Close()
			t.Fatal(err)
		}
		if err := s.Close(); err != nil {
			t.Fatal(err)
		}

		// Declining resume acquires no lease.
		sess := &replSession{
			profile:       golemruntime.ProfileTrusted,
			root:          root,
			getenv:        testGetenv(dataDir),
			stdinTerminal: true,
			input:         &scriptedRewindSource{answers: []string{"n"}},
		}
		var out strings.Builder
		_, _ = dispatchSlash(context.Background(), &out, sess, "/rewind")
		if !strings.Contains(out.String(), "an interrupted undo exists") || !strings.Contains(out.String(), "rewind canceled") || sess.journal != nil {
			t.Fatalf("decline interrupted undo = journal:%v out:%q", sess.journal != nil, out.String())
		}

		// Confirming resume restores only the interrupted undo checkpoint first.
		sess.input = &scriptedRewindSource{answers: []string{"y"}}
		out.Reset()
		defer func() { _ = sess.closeLateMounts() }()
		_, _ = dispatchSlash(context.Background(), &out, sess, "/rewind")
		if !strings.Contains(out.String(), "resumed interrupted undo; run /rewind again to select a checkpoint") {
			t.Fatalf("resume output = %q", out.String())
		}
		if _, err := os.Stat(filepath.Join(root, "b.txt")); !os.IsNotExist(err) {
			t.Fatalf("b.txt was not restored by interrupted undo: %v", err)
		}
		if _, err := os.Stat(filepath.Join(root, "a.txt")); err != nil {
			t.Fatalf("a.txt should remain until a second /rewind: %v", err)
		}
		if sess.undoPending != 0 || sess.checkpoints.completed != 1 {
			t.Fatalf("post-resume counts = undoPending:%d checkpoints:%+v", sess.undoPending, sess.checkpoints)
		}
	})

	t.Run("recovers unrecovered open turn on confirmation", func(t *testing.T) {
		root := t.TempDir()
		dataDir := t.TempDir()
		ctx := context.Background()
		s, err := openCheckpointStore(ctx, testGetenv(dataDir), root)
		if err != nil {
			t.Fatal(err)
		}
		wt, j, err := buildWriteTools(root, s, testGetenv(dataDir), nil)
		if err != nil {
			_ = s.Close()
			t.Fatal(err)
		}
		_, _ = beginTestTurn(t, j, "crashed turn")
		if res := applyTool(t, wt, "write_file", map[string]any{"path": "a.txt", "content": "A1\n"}); res.IsError {
			_ = s.Close()
			t.Fatal(res.Content)
		}
		// Close without sealing to leave an unrecovered open checkpoint.
		if err := s.Close(); err != nil {
			t.Fatal(err)
		}

		sess := &replSession{
			profile:       golemruntime.ProfileTrusted,
			root:          root,
			getenv:        testGetenv(dataDir),
			stdinTerminal: true,
			input:         &scriptedRewindSource{answers: []string{"y"}},
		}
		defer func() { _ = sess.closeLateMounts() }()
		var out strings.Builder
		_, _ = dispatchSlash(ctx, &out, sess, "/rewind")
		if !strings.Contains(out.String(), "recovery finished; run /rewind again to select a checkpoint") {
			t.Fatalf("open-turn recovery output = %q", out.String())
		}
		if sess.checkpoints.completed != 1 {
			t.Fatalf("post-recovery checkpoints = %+v, want completed=1", sess.checkpoints)
		}
	})

	t.Run("recovers open turn when session already holds journal", func(t *testing.T) {
		ctx := context.Background()
		root := t.TempDir()
		dataDir := t.TempDir()
		s, err := openCheckpointStore(ctx, testGetenv(dataDir), root)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = s.Close() }()
		wt, j, err := buildWriteTools(root, s, testGetenv(dataDir), nil)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = beginTestTurn(t, j, "unsealed turn")
		if res := applyTool(t, wt, "write_file", map[string]any{"path": "a.txt", "content": "A1\n"}); res.IsError {
			t.Fatal(res.Content)
		}

		sess := &replSession{
			profile:       golemruntime.ProfileTrusted,
			root:          root,
			getenv:        testGetenv(dataDir),
			stdinTerminal: true,
			journal:       j,
			allowWrite:    true,
			input:         &scriptedRewindSource{answers: []string{"y"}},
		}
		var out strings.Builder
		_, _ = dispatchSlash(ctx, &out, sess, "/rewind")
		if !strings.Contains(out.String(), "recovery finished; run /rewind again to select a checkpoint") {
			t.Fatalf("live-journal recovery output = %q", out.String())
		}
		if sess.checkpoints.open != 0 || sess.checkpoints.completed != 1 {
			t.Fatalf("post-recovery checkpoints = %+v, want open=0 completed=1", sess.checkpoints)
		}

		// A second /rewind must now list and restore the recovered checkpoint instead of looping on recovery.
		sess.input = &scriptedRewindSource{answers: []string{"1", "y"}}
		out.Reset()
		_, _ = dispatchSlash(ctx, &out, sess, "/rewind")
		if !strings.Contains(out.String(), "undid a.txt") {
			t.Fatalf("post-recovery /rewind did not restore a.txt:\n%s", out.String())
		}
		if _, err := os.Stat(filepath.Join(root, "a.txt")); !os.IsNotExist(err) {
			t.Fatalf("a.txt survived rewind after recovery: %v", err)
		}
	})

	t.Run("reports recovery failure when live journal cannot recover open turn", func(t *testing.T) {
		ctx := context.Background()
		root := t.TempDir()
		dataDir := t.TempDir()
		s, err := openCheckpointStore(ctx, testGetenv(dataDir), root)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = s.Close() }()
		_, j, err := buildWriteTools(root, s, testGetenv(dataDir), nil)
		if err != nil {
			t.Fatal(err)
		}
		// Insert an unsigned open checkpoint row so recoverStartup fails closed.
		if _, err := s.db.ExecContext(ctx, `INSERT INTO checkpoints (created_at, goal, state) VALUES ('2026-01-01T00:00:00Z', 'broken', 'open')`); err != nil {
			t.Fatal(err)
		}
		if _, err := s.db.ExecContext(ctx, `INSERT INTO checkpoint_files (checkpoint_id, path, prior_content, prior_hash, existed, after_hash, summary, at, applied, restored) VALUES (1, 'a.txt', NULL, '', 0, 'abc', 'write', '2026-01-01T00:00:00Z', 0, 0)`); err != nil {
			t.Fatal(err)
		}

		sess := &replSession{
			profile:       golemruntime.ProfileTrusted,
			root:          root,
			getenv:        testGetenv(dataDir),
			stdinTerminal: true,
			journal:       j,
			allowWrite:    true,
			input:         &scriptedRewindSource{answers: []string{"y"}},
		}
		var out strings.Builder
		_, _ = dispatchSlash(ctx, &out, sess, "/rewind")
		got := out.String()
		if !strings.Contains(got, "rewind failed:") || strings.Contains(got, "recovery finished") {
			t.Fatalf("expected recovery failure without false success, got:\n%s", got)
		}
		if sess.checkpoints.state != checkpointSummaryAvailable || sess.checkpoints.open != 1 {
			t.Fatalf("counts after failed recovery = %+v, want the store's open=1", sess.checkpoints)
		}
	})

	t.Run("rewind-only journal does not block subsequent read-only turns", func(t *testing.T) {
		ctx := context.Background()
		root := t.TempDir()
		sess := newMountSession(t, &captureCaller{answer: "read-only ok"}, root)
		defer func() { _ = sess.closeLateMounts() }()
		dataDir := os.Getenv("XDG_DATA_HOME")
		ids := stageSignedCheckpoints(t, root, dataDir, []struct {
			goal, path, content string
		}{
			{"turn 1", "a.txt", "A1\n"},
			{"turn 2", "b.txt", "B1\n"},
		})
		// Trigger a /rewind that acquires sess.journal (without mounting writes) and leaves an interrupted undo.
		src := &scriptedRewindSource{
			answers: []string{"1", "y"},
			onPrompt: func(idx int, _ string) {
				if idx == 1 {
					store, err := openCheckpointStore(ctx, testGetenv(dataDir), root)
					if err != nil {
						t.Errorf("open store: %v", err)
						return
					}
					defer func() { _ = store.Close() }()
					if err := store.markUndoing(ctx, []int64{ids[1]}); err != nil {
						t.Errorf("markUndoing: %v", err)
					}
				}
			},
		}
		sess.input = src
		var out strings.Builder
		_, _ = dispatchSlash(ctx, &out, sess, "/rewind")
		if sess.journal == nil || !sess.rewindOnlyJournal || sess.allowWrite {
			t.Fatalf("post-rewind state = journal:%v rewindOnly:%v allowWrite:%v", sess.journal != nil, sess.rewindOnlyJournal, sess.allowWrite)
		}

		// Even with an interrupted undo and a latched journal error, read-only turns must still run while write tools are unmounted.
		sess.journal.latch(fmt.Errorf("latched failure: %w", syscall.EACCES))
		out.Reset()
		res, err := runOnce(ctx, &out, nil, sess, "just inspect", nil)
		if err != nil || res.Answer != "read-only ok" {
			t.Fatalf("read-only turn after /rewind failed: res=%+v err=%v out=%q", res, err, out.String())
		}

		// A latched journal would block every turn once writes mount, so
		// /allow-write refuses it and read-only chat keeps working. The refusal
		// names the cause: restarting without fixing it only fails again.
		out.Reset()
		_, _ = dispatchSlash(ctx, &out, sess, "/allow-write")
		wantRefusal := "writes not enabled: the checkpoint journal stopped after an earlier failure: " + syscall.EACCES.Error() +
			"; fix the cause, then restart golem to enable writes\n"
		if sess.allowWrite || !sess.rewindOnlyJournal || out.String() != wantRefusal {
			t.Fatalf("/allow-write on a latched journal: allowWrite=%v rewindOnly=%v out=%q", sess.allowWrite, sess.rewindOnlyJournal, out.String())
		}
		out.Reset()
		if res, err := runOnce(ctx, &out, nil, sess, "still inspect", nil); err != nil || res.Answer != "read-only ok" {
			t.Fatalf("read-only turn after refused /allow-write: res=%+v err=%v out=%q", res, err, out.String())
		}

		// On a healthy journal /allow-write mounts write tools and arms it for
		// turns again, so the interrupted undo blocks the next one.
		sess.journal.mu.Lock()
		sess.journal.fatal = nil
		sess.journal.mu.Unlock()
		out.Reset()
		_, _ = dispatchSlash(ctx, &out, sess, "/allow-write")
		if !sess.allowWrite || sess.rewindOnlyJournal {
			t.Fatalf("after /allow-write: allowWrite=%v rewindOnly=%v out=%q", sess.allowWrite, sess.rewindOnlyJournal, out.String())
		}
		out.Reset()
		if _, err := runOnce(ctx, &out, nil, sess, "write turn", nil); !errors.Is(err, errInterruptedUndoPending) {
			t.Fatalf("write turn with an interrupted undo: err=%v, want errInterruptedUndoPending", err)
		}
	})

	t.Run("errConsentNotShown records sess.consentNotShown", func(t *testing.T) {
		root := t.TempDir()
		dataDir := t.TempDir()
		stageSignedCheckpoints(t, root, dataDir, []struct {
			goal, path, content string
		}{{"turn 1", "a.txt", "A1\n"}})
		sess := &replSession{
			profile:       golemruntime.ProfileTrusted,
			root:          root,
			getenv:        testGetenv(dataDir),
			stdinTerminal: true,
			input:         &scriptedRewindSource{errAt: 0, err: questionNotShown(errors.New("broken pipe"))},
		}
		var out strings.Builder
		_, _ = dispatchSlash(context.Background(), &out, sess, "/rewind")
		if !errors.Is(sess.consentNotShown, errConsentNotShown) {
			t.Fatalf("sess.consentNotShown = %v, want errConsentNotShown", sess.consentNotShown)
		}
	})
}
