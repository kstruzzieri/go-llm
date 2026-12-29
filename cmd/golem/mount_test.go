package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"runtime/debug"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/kstruzzieri/go-llm/agent"
	agenttools "github.com/kstruzzieri/go-llm/agent/tools"
	golemruntime "github.com/kstruzzieri/go-llm/golem"
	"github.com/kstruzzieri/go-llm/internal/agenttrace"
	"github.com/kstruzzieri/go-llm/memory"
	"github.com/kstruzzieri/go-llm/provider"
	"github.com/kstruzzieri/go-llm/signing"
)

// Pins fragment ORDER and separators against the real fragment functions.
// Every fragment is asserted non-empty first so the order pin cannot be
// vacuous.
func TestComposeSystemFragmentOrder(t *testing.T) {
	in := systemInputs{allowWrite: true, allowExec: true, delegate: true, dispatch: true, memory: true,
		projectContext: "<<<PROJECT>>>", gitContext: "<<<GIT>>>", agentMemory: true, sessionUp: true}
	want := []string{
		buildSystemPrompt(true, true),
		delegateSystemFragment(true, true),
		dispatchSystemFragment(true),
		memorySystemFragment(true),
		"\n\n<<<PROJECT>>>",
		"\n\n<<<GIT>>>",
		"\n\n" + strings.TrimPrefix(agentMemorySystemFragment(true, true), " "),
	}
	for i, w := range want {
		if w == "" {
			t.Fatalf("fragment %d is empty; the order pin would be vacuous", i)
		}
	}
	if got := composeSystem(in); got != strings.Join(want, "") {
		t.Fatalf("composeSystem order/separators changed:\n got=%q\nwant=%q", got, strings.Join(want, ""))
	}
}

func TestComposeSystemDisabledInputsAreByteIdenticalToBasePrompt(t *testing.T) {
	if got := composeSystem(systemInputs{}); got != buildSystemPrompt(false, false) {
		t.Fatalf("zero inputs = %q, want the bare read-only prompt", got)
	}
}

func TestComposeSystemAgentMemorySeparation(t *testing.T) {
	for _, tc := range []struct {
		name      string
		in        systemInputs
		separator string
	}{
		{"none", systemInputs{}, " "},
		{"project", systemInputs{projectContext: projectContextClose}, "\n\n"},
		{"git", systemInputs{gitContext: gitContextClose}, "\n\n"},
		{"both", systemInputs{projectContext: projectContextClose, gitContext: gitContextClose}, "\n\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			for _, mode := range []struct {
				name               string
				enabled, sessionUp bool
			}{
				{"disabled", false, false},
				{"full", true, true},
				{"degraded", true, false},
			} {
				in := tc.in
				in.agentMemory, in.sessionUp = mode.enabled, mode.sessionUp
				want := buildSystemPrompt(false, false) + injectedContext(tc.in)
				if mode.enabled {
					want += tc.separator + strings.TrimPrefix(agentMemorySystemFragment(true, mode.sessionUp), " ")
				}
				if got := composeSystem(in); got != want {
					t.Errorf("composeSystem(%s, %s) = %q, want %q", tc.name, mode.name, got, want)
				}
			}
		})
	}
}

// Headless (-allow-tool) uses the exact-set prompt and derives the delegate
// fragment's write-awareness from the mounted caps, as startup's buildWrite
// did; a nil headless pointer (every REPL session) must not panic.
func TestComposeSystemHeadlessDerivesWriteAwareness(t *testing.T) {
	for _, tc := range []struct {
		name      string
		caps      golemruntime.HeadlessToolCaps
		wantWrite bool
	}{
		{"write_file", golemruntime.HeadlessToolCaps{WriteFile: true}, true},
		{"edit_file", golemruntime.HeadlessToolCaps{EditFile: true}, true},
		{"exec only", golemruntime.HeadlessToolCaps{RunCommand: true}, false},
	} {
		caps := tc.caps
		got := composeSystem(systemInputs{headless: &caps, delegate: true})
		if !strings.HasPrefix(got, golemruntime.SystemPromptHeadless(caps)) {
			t.Fatalf("%s: headless prompt not used: %q", tc.name, got)
		}
		if !strings.HasSuffix(got, delegateSystemFragment(true, tc.wantWrite)) {
			t.Fatalf("%s: delegate write-awareness = %v not honored: %q", tc.name, tc.wantWrite, got)
		}
	}
	if got := composeSystem(systemInputs{delegate: true}); !strings.HasSuffix(got, delegateSystemFragment(true, false)) {
		t.Fatalf("nil headless with delegate: %q", got)
	}
}

// Flipping one input changes exactly that fragment: everything after the
// base+delegate pair is byte-identical before and after.
func TestComposeSystemFlipChangesOnlyThatFragment(t *testing.T) {
	base := systemInputs{delegate: true, dispatch: true, memory: true, projectContext: "P", gitContext: "G", agentMemory: true, sessionUp: true}
	before := composeSystem(base)
	flipped := base
	flipped.allowWrite = true
	after := composeSystem(flipped)
	tailBefore := strings.TrimPrefix(before, buildSystemPrompt(false, false)+delegateSystemFragment(true, false))
	tailAfter := strings.TrimPrefix(after, buildSystemPrompt(true, false)+delegateSystemFragment(true, true))
	if tailBefore == before || tailAfter == after {
		t.Fatal("prefix did not match; the composition head changed")
	}
	if tailBefore != tailAfter {
		t.Fatalf("flipping allowWrite changed more than the write fragment:\n before=%q\n after=%q", tailBefore, tailAfter)
	}
}

// injectedContext is the one owner of the untrusted-data suffix: project
// context then Git context (#354 D10), each behind the blank-line separator,
// and nothing at all when both are absent.
func TestInjectedContextOrderAndSeparators(t *testing.T) {
	for _, tc := range []struct {
		name string
		in   systemInputs
		want string
	}{
		{"none", systemInputs{}, ""},
		{"project only", systemInputs{projectContext: "P"}, "\n\nP"},
		{"git only", systemInputs{gitContext: "G"}, "\n\nG"},
		{"both, project first", systemInputs{projectContext: "P", gitContext: "G"}, "\n\nP\n\nG"},
	} {
		if got := injectedContext(tc.in); got != tc.want {
			t.Fatalf("%s: injectedContext = %q, want %q", tc.name, got, tc.want)
		}
	}
}

// Headless -allow-tool prompts take the exact-set base prompt and still carry
// the Git block: selective-tool runs are a request surface like any other
// (D10), with no extra branch in production.
func TestComposeSystemHeadlessCarriesGitContext(t *testing.T) {
	caps := golemruntime.HeadlessToolCaps{WriteFile: true}
	got := composeSystem(systemInputs{headless: &caps, projectContext: "P", gitContext: "<<<GIT>>>"})
	if !strings.HasPrefix(got, golemruntime.SystemPromptHeadless(caps)) || !strings.HasSuffix(got, "\n\nP\n\n<<<GIT>>>") {
		t.Fatalf("headless composition lost the injected context: %q", got)
	}
}

// newMountSession mirrors main.go's REPL session: file tools first, then
// any host tools the test injects (the runtime receives the same extras),
// the #372 bookkeeping fields, a host VerifierSlot wired into the orchestrator,
// and checkpoint/trace data isolated under a temp XDG_DATA_HOME. Tool order
// is read with the existing order-preserving names() helper.
func newMountSession(t *testing.T, caller agent.ModelCaller, root string, host ...agent.Tool) *replSession {
	t.Helper()
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	fileTools, err := buildTools(root, nil)
	if err != nil {
		t.Fatalf("buildTools: %v", err)
	}
	var in systemInputs
	system := composeSystem(in)
	slot := newTestVerifierSlot(t, root)
	orch := agent.New(caller, agent.ContextManager{}, agent.WithVerifier(slot))
	sess := &replSession{
		// Late mounts are Trusted-only (#387); the runtime below is Trusted
		// too (newTestRuntime), so the session profile matches it.
		profile:       golemruntime.ProfileTrusted,
		orch:          orch,
		runtime:       newTestRuntime(t, root, system, orch, host),
		tools:         append(append([]agent.Tool(nil), fileTools...), host...),
		baseSystem:    system,
		stdinTerminal: true,
		sysInputs:     in,
		root:          root,
		readToolCount: len(fileTools),
		mountAt:       len(fileTools),
		maxSteps:      16,
		clock:         func() time.Time { return time.Unix(0, 0) },
		grants:        newApprovalGrants(),
		verifier:      slot,
	}
	t.Cleanup(func() { _ = sess.closeLateMounts() })
	return sess
}

// newTestVerifierSlot is the slot main.go builds for a REPL session: bound to
// root and the host policy every session uses until -sandbox threads one.
func newTestVerifierSlot(t *testing.T, root string) *agenttools.VerifierSlot {
	t.Helper()
	slot, err := agenttools.NewVerifierSlot(root, agenttools.SandboxConfig{})
	if err != nil {
		t.Fatalf("NewVerifierSlot: %v", err)
	}
	return slot
}

// slotState reads the verifier slot's state; target is checked where the
// test cares about it.
func slotState(sess *replSession) string {
	state, _ := sess.verifier.State()
	return state
}

// countLateMountConstructions wraps the two late-mount construction seams
// with counters and restores them on cleanup. Tests using it must not run in
// parallel.
func countLateMountConstructions(t *testing.T) (stores, execs *int) {
	t.Helper()
	origStore, origExec := openCheckpointStoreFn, buildExecMountFn
	stores, execs = new(int), new(int)
	openCheckpointStoreFn = func(ctx context.Context, getenv func(string) string, root string) (*checkpointStore, error) {
		*stores++
		return origStore(ctx, getenv, root)
	}
	buildExecMountFn = func(root string, sandbox agenttools.SandboxConfig, opts agenttools.ExecToolsOptions) (*agenttools.BackgroundManager, []agent.Tool, error) {
		*execs++
		return origExec(root, sandbox, opts)
	}
	t.Cleanup(func() { openCheckpointStoreFn, buildExecMountFn = origStore, origExec })
	return stores, execs
}

// Under any profile but Trusted (Inspect, and fail-closed Preview and unknown
// values) a late mount is refused before anything is opened: the
// refusal is the first check (ahead of usage, already-enabled and the
// terminal requirement), no store or signing key is created, and the session
// is untouched. The XDG data dir is fresh per session, so it staying empty
// proves no checkpoint directory or key was created either.
func TestAllowWriteRefusedInInspect(t *testing.T) {
	const inspect = "/allow-write is unavailable in profile inspect: restart with -runtime-profile trusted -allow-write\n"
	for _, tc := range []struct {
		name    string
		profile golemruntime.Profile
		command string
		mutate  func(*replSession)
		want    string
	}{
		{"plain", golemruntime.ProfileInspect, "/allow-write", func(*replSession) {}, inspect},
		{"extra argument", golemruntime.ProfileInspect, "/allow-write now", func(*replSession) {}, inspect},
		{"already enabled", golemruntime.ProfileInspect, "/allow-write", func(s *replSession) { s.allowWrite = true }, inspect},
		{"non-interactive stdin", golemruntime.ProfileInspect, "/allow-write", func(s *replSession) { s.stdinTerminal = false }, inspect},
		// Fail closed: the refusal is "anything but Trusted", so an
		// unconstructible Preview and an unknown value are refused too, and the
		// message names the profile it saw. A check written as "== Inspect"
		// would let both through.
		{"preview", golemruntime.ProfilePreview, "/allow-write", func(*replSession) {},
			"/allow-write is unavailable in profile preview: restart with -runtime-profile trusted -allow-write\n"},
		{"unknown profile", golemruntime.Profile(200), "/allow-write", func(*replSession) {},
			"/allow-write is unavailable in profile profile(200): restart with -runtime-profile trusted -allow-write\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stores, _ := countLateMountConstructions(t)
			sess := newMountSession(t, &captureCaller{answer: "ok"}, t.TempDir())
			sess.profile = tc.profile
			tc.mutate(sess)
			tools, system, allowWrite := strings.Join(names(sess.tools), ","), sess.baseSystem, sess.allowWrite
			var out strings.Builder
			_, _ = dispatchSlash(context.Background(), &out, sess, tc.command)
			// Errorf, not Fatalf: the counter below is asserted independently of
			// the refusal line, so a missing check trips both.
			if out.String() != tc.want {
				t.Errorf("out = %q, want %q", out.String(), tc.want)
			}
			if *stores != 0 {
				t.Errorf("checkpoint store opened %d time(s) under a non-Trusted profile", *stores)
			}
			if entries, err := os.ReadDir(os.Getenv("XDG_DATA_HOME")); err != nil || len(entries) != 0 {
				t.Errorf("data dir not empty after a refused mount: %v (err %v)", entries, err)
			}
			if got := strings.Join(names(sess.tools), ","); got != tools || sess.baseSystem != system || sess.allowWrite != allowWrite ||
				sess.journal != nil || sess.lateStore != nil || sess.writeToolCount != 0 {
				t.Fatal("a refused mount changed the session")
			}
		})
	}
}

// The exec twin: the refusal comes before the manager is built, so no
// BackgroundManager (and no goroutine) exists to shut down.
func TestAllowExecRefusedInInspect(t *testing.T) {
	const inspect = "/allow-exec is unavailable in profile inspect: restart with -runtime-profile trusted -allow-exec\n"
	for _, tc := range []struct {
		name    string
		profile golemruntime.Profile
		command string
		mutate  func(*replSession)
		want    string
	}{
		{"plain", golemruntime.ProfileInspect, "/allow-exec", func(*replSession) {}, inspect},
		{"extra argument", golemruntime.ProfileInspect, "/allow-exec x", func(*replSession) {}, inspect},
		{"already enabled", golemruntime.ProfileInspect, "/allow-exec", func(s *replSession) { s.allowExec = true }, inspect},
		{"non-interactive stdin", golemruntime.ProfileInspect, "/allow-exec", func(s *replSession) { s.stdinTerminal = false }, inspect},
		// Fail closed, exec twin of the write table above.
		{"preview", golemruntime.ProfilePreview, "/allow-exec", func(*replSession) {},
			"/allow-exec is unavailable in profile preview: restart with -runtime-profile trusted -allow-exec\n"},
		{"unknown profile", golemruntime.Profile(200), "/allow-exec", func(*replSession) {},
			"/allow-exec is unavailable in profile profile(200): restart with -runtime-profile trusted -allow-exec\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, execs := countLateMountConstructions(t)
			sess := newMountSession(t, &captureCaller{answer: "ok"}, t.TempDir())
			sess.profile = tc.profile
			tc.mutate(sess)
			tools, system, allowExec := strings.Join(names(sess.tools), ","), sess.baseSystem, sess.allowExec
			var out strings.Builder
			_, _ = dispatchSlash(context.Background(), &out, sess, tc.command)
			if out.String() != tc.want {
				t.Errorf("out = %q, want %q", out.String(), tc.want)
			}
			if *execs != 0 {
				t.Errorf("exec mount built %d time(s) under a non-Trusted profile", *execs)
			}
			if got := strings.Join(names(sess.tools), ","); got != tools || sess.baseSystem != system || sess.allowExec != allowExec ||
				sess.bgManager != nil || sess.lateManager != nil {
				t.Fatal("a refused mount changed the session")
			}
		})
	}
}

// Trusted is unchanged: the late mount proceeds and constructs exactly once.
func TestAllowWriteTrustedUnchanged(t *testing.T) {
	stores, _ := countLateMountConstructions(t)
	sess := newMountSession(t, &captureCaller{answer: "ok"}, t.TempDir())
	sess.profile = golemruntime.ProfileTrusted
	var out strings.Builder
	_, _ = dispatchSlash(context.Background(), &out, sess, "/allow-write")
	// The first mount also announces the new signing identity, so match anywhere.
	if !strings.Contains(out.String(), "writes enabled") || !sess.allowWrite {
		t.Fatalf("out = %q, allowWrite = %v", out.String(), sess.allowWrite)
	}
	if *stores != 1 {
		t.Fatalf("checkpoint store opened %d time(s), want 1", *stores)
	}
}

func TestAllowExecTrustedUnchanged(t *testing.T) {
	_, execs := countLateMountConstructions(t)
	sess := newMountSession(t, &captureCaller{answer: "ok"}, t.TempDir())
	sess.profile = golemruntime.ProfileTrusted
	var out strings.Builder
	_, _ = dispatchSlash(context.Background(), &out, sess, "/allow-exec")
	if !strings.HasPrefix(out.String(), "exec enabled") || !sess.allowExec {
		t.Fatalf("out = %q, allowExec = %v", out.String(), sess.allowExec)
	}
	if *execs != 1 {
		t.Fatalf("exec mount built %d time(s), want 1", *execs)
	}
}

func TestAllowWriteMountsWriteToolsAndPrompt(t *testing.T) {
	root := t.TempDir()
	caller := &captureCaller{answer: "ok"}
	sess := newMountSession(t, caller, root)
	var out strings.Builder
	_, _ = dispatchSlash(context.Background(), &out, sess, "/allow-write")
	if !strings.Contains(out.String(), "writes enabled") {
		t.Fatalf("out = %q", out.String())
	}
	want := append(names(sess.tools[:sess.readToolCount]), "write_file", "edit_file")
	if got := names(sess.tools); strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("tools = %v, want %v", got, want)
	}
	if !sess.allowWrite || sess.journal == nil || sess.lateStore == nil || sess.writeToolCount != 2 {
		t.Fatalf("session not committed: allowWrite=%v journal=%v store=%v count=%d", sess.allowWrite, sess.journal != nil, sess.lateStore != nil, sess.writeToolCount)
	}
	if sess.baseSystem != composeSystem(sess.sysInputs) || !strings.HasPrefix(sess.baseSystem, buildSystemPrompt(true, false)) {
		t.Fatalf("baseSystem not recomposed for writes: %q", sess.baseSystem)
	}
	if _, err := runOnce(context.Background(), &out, nil, sess, "hello", nil); err != nil {
		t.Fatalf("runOnce: %v", err)
	}
	if caller.system != sess.baseSystem {
		t.Fatalf("runtime sent %q, session holds %q", caller.system, sess.baseSystem)
	}
	if got := strings.Join(caller.tools, ","); got != strings.Join(names(sess.tools), ",") {
		t.Fatalf("provider received tools %s, session holds %s", got, strings.Join(names(sess.tools), ","))
	}
	// The REPL surfaces follow the mount: /tools lists the new tools and the
	// auto-edits line, /checkpoints is live instead of the disabled message.
	out.Reset()
	_, _ = dispatchSlash(context.Background(), &out, sess, "/tools")
	if !strings.Contains(out.String(), "write_file (write)") || !strings.Contains(out.String(), "edit_file (write)") || !strings.Contains(out.String(), "auto-edits: off") {
		t.Fatalf("/tools after mount = %q", out.String())
	}
	out.Reset()
	_, _ = dispatchSlash(context.Background(), &out, sess, "/checkpoints")
	if strings.Contains(out.String(), "writes disabled") {
		t.Fatalf("/checkpoints still disabled after mount: %q", out.String())
	}
}

func TestAllowWriteIsIdempotent(t *testing.T) {
	root := t.TempDir()
	sess := newMountSession(t, &captureCaller{answer: "ok"}, root)
	var out strings.Builder
	_, _ = dispatchSlash(context.Background(), &out, sess, "/allow-write")
	store, journal, n, system := sess.lateStore, sess.journal, len(sess.tools), sess.baseSystem
	out.Reset()
	_, _ = dispatchSlash(context.Background(), &out, sess, "/allow-write")
	if out.String() != "writes already enabled\n" {
		t.Fatalf("second = %q", out.String())
	}
	if sess.lateStore != store || sess.journal != journal || len(sess.tools) != n || sess.baseSystem != system {
		t.Fatal("a repeated /allow-write changed session state")
	}
	out.Reset()
	_, _ = dispatchSlash(context.Background(), &out, sess, "/allow-write now")
	if out.String() != "usage: /allow-write\n" {
		t.Fatalf("usage = %q", out.String())
	}
}

// Mounting never grants: the write-class grant stays absent and the first
// write prompts, so a scripted "n" denies it.
func TestAllowWriteDoesNotGrantApproval(t *testing.T) {
	root := t.TempDir()
	caller := &scriptCaller{responses: []agent.ModelResult{
		writeToolCallResponse("w1", "w.txt", "W\n"),
		{Response: provider.ChatResponse{Content: "done"}},
	}}
	sess := newMountSession(t, caller, root)
	var out strings.Builder
	_, _ = dispatchSlash(context.Background(), &out, sess, "/allow-write")
	if sess.grants.count() != 0 || autoEditState(sess) != "off" {
		t.Fatalf("mount granted approval: grants=%d auto-edits=%s", sess.grants.count(), autoEditState(sess))
	}
	src := &stubAnswerSource{line: "n", ok: true}
	_, _ = runOnce(context.Background(), &out, nil, sess, "write w", src)
	if _, err := os.Stat(filepath.Join(root, "w.txt")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("a denied write landed (stat err=%v); output:\n%s", err, out.String())
	}
}

// A mid-session write goes through the same journal as a startup one, so
// /undo restores the pre-turn content.
func TestAllowWriteMidSessionWritesAreUndoable(t *testing.T) {
	root := t.TempDir()
	target := filepath.Join(root, "w.txt")
	if err := os.WriteFile(target, []byte("OLD\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	caller := &scriptCaller{responses: []agent.ModelResult{
		writeToolCallResponse("w1", "w.txt", "NEW\n"),
		{Response: provider.ChatResponse{Content: "done"}},
	}}
	sess := newMountSession(t, caller, root)
	var out strings.Builder
	_, _ = dispatchSlash(context.Background(), &out, sess, "/allow-write")
	src := &stubAnswerSource{line: "y", ok: true}
	if _, err := runOnce(context.Background(), &out, nil, sess, "write w", src); err != nil {
		t.Fatalf("runOnce: %v\n%s", err, out.String())
	}
	if got, _ := os.ReadFile(target); string(got) != "NEW\n" {
		t.Fatalf("write did not land: %q", got)
	}
	out.Reset()
	_, _ = dispatchSlash(context.Background(), &out, sess, "/undo")
	if got, _ := os.ReadFile(target); string(got) != "OLD\n" {
		t.Fatalf("/undo left %q (out=%q)", got, out.String())
	}
}

// The checkpoint lease is exclusive per workspace; holding it first makes
// the mount fail closed before anything is built, with the session,
// runtime snapshot, and approval state untouched.
func TestAllowWriteFailsClosedBeforeConstruction(t *testing.T) {
	root := t.TempDir()
	caller := &captureCaller{answer: "ok"}
	sess := newMountSession(t, caller, root)
	held, err := openCheckpointStore(context.Background(), os.Getenv, root)
	if err != nil {
		t.Fatalf("hold lease: %v", err)
	}
	defer func() { _ = held.Close() }()
	before, system := strings.Join(names(sess.tools), ","), sess.baseSystem
	var out strings.Builder
	_, _ = dispatchSlash(context.Background(), &out, sess, "/allow-write")
	want := "writes not enabled: " + checkpointLeaseHeldText + " (lock " + dataPathFact(held.dbPath+".lock") + ")\n"
	if out.String() != want {
		t.Fatalf("out = %q, want %q", out.String(), want)
	}
	if sess.allowWrite || sess.journal != nil || sess.lateStore != nil || sess.baseSystem != system || strings.Join(names(sess.tools), ",") != before {
		t.Fatal("a failed mount changed the session")
	}
	if _, err := runOnce(context.Background(), &out, nil, sess, "hello", nil); err != nil {
		t.Fatalf("runOnce: %v", err)
	}
	if caller.system != system {
		t.Fatalf("runtime snapshot changed on a failed mount: %q", caller.system)
	}
}

// Store, journal and write tools are all built, then Replace rejects the
// mount because a host tool already owns the name edit_file. Every session
// field, the verifier slot, the approval state, and the runtime snapshot
// stay unchanged, and the checkpoint lease is released.
func TestAllowWriteFailsClosedAfterConstruction(t *testing.T) {
	// A leaked store is unreachable once the handler returns, and the
	// os.File finalizer would release its flock at the next GC, making a
	// leak look like a release. No GC, no finalizer: the lease check below
	// observes the handler's own Close, or its absence.
	defer debug.SetGCPercent(debug.SetGCPercent(-1))
	if _, err := os.Stat("/bin/sh"); err != nil {
		t.Skip("needs /bin/sh")
	}
	root := t.TempDir()
	// A real verifier config makes the slot assertion live: a stray set()
	// before the failed mount would install a runner here.
	writeGolemJSON(t, root, `{"verify":{"argv":["/bin/sh","-c","true"]}}`)
	caller := &captureCaller{answer: "ok"}
	sess := newMountSession(t, caller, root, fakeNamedTool{name: "edit_file"})
	before, system := strings.Join(names(sess.tools), ","), sess.baseSystem
	var out strings.Builder
	_, _ = dispatchSlash(context.Background(), &out, sess, "/allow-write")
	if !strings.HasSuffix(out.String(), "writes not enabled: runtime: the write tools could not be installed\n") {
		t.Fatalf("out = %q", out.String())
	}
	if sess.allowWrite || sess.journal != nil || sess.lateStore != nil || sess.writeToolCount != 0 ||
		sess.baseSystem != system || strings.Join(names(sess.tools), ",") != before ||
		slotState(sess) != "absent" || sess.grants.count() != 0 {
		t.Fatal("a rejected replacement changed the session")
	}
	store, err := openCheckpointStore(context.Background(), os.Getenv, root)
	if err != nil {
		t.Fatalf("checkpoint lease not released after the failed mount: %v", err)
	}
	_ = store.Close()
	if _, err := runOnce(context.Background(), &out, nil, sess, "hello", nil); err != nil {
		t.Fatalf("runOnce: %v", err)
	}
	if caller.system != system {
		t.Fatalf("runtime snapshot changed on a rejected replacement: %q", caller.system)
	}
}

func TestCloseLateMountsReleasesTheCheckpointLease(t *testing.T) {
	root := t.TempDir()
	sess := newMountSession(t, &captureCaller{answer: "ok"}, root)
	var out strings.Builder
	_, _ = dispatchSlash(context.Background(), &out, sess, "/allow-write")
	if _, err := openCheckpointStore(context.Background(), os.Getenv, root); err == nil {
		t.Fatal("lease must be held while the mount is live")
	}
	if err := sess.closeLateMounts(); err != nil {
		t.Fatalf("closeLateMounts: %v", err)
	}
	if sess.lateStore != nil {
		t.Fatal("lateStore not cleared")
	}
	store, err := openCheckpointStore(context.Background(), os.Getenv, root)
	if err != nil {
		t.Fatalf("lease still held after closeLateMounts: %v", err)
	}
	_ = store.Close()
	if err := sess.closeLateMounts(); err != nil {
		t.Fatalf("second closeLateMounts: %v", err)
	}
}

func TestAllowExecMountsExecToolsAndPrompt(t *testing.T) {
	root := t.TempDir()
	caller := &captureCaller{answer: "ok"}
	sess := newMountSession(t, caller, root)
	var out strings.Builder
	_, _ = dispatchSlash(context.Background(), &out, sess, "/jobs")
	if !strings.Contains(out.String(), "exec disabled") {
		t.Fatalf("precondition: %q", out.String())
	}
	out.Reset()
	_, _ = dispatchSlash(context.Background(), &out, sess, "/allow-exec")
	if !strings.HasPrefix(out.String(), "exec enabled") {
		t.Fatalf("out = %q", out.String())
	}
	want := append(names(sess.tools[:sess.readToolCount]), "run_command", "start_command", "command_status", "command_tail", "stop_command")
	if got := strings.Join(names(sess.tools), ","); got != strings.Join(want, ",") {
		t.Fatalf("tools = %s, want %s", got, strings.Join(want, ","))
	}
	if !sess.allowExec || sess.bgManager == nil {
		t.Fatal("session not committed")
	}
	if sess.grants.count() != 0 {
		t.Fatalf("mount granted approval: grants=%d", sess.grants.count())
	}
	if sess.baseSystem != composeSystem(sess.sysInputs) || !strings.HasPrefix(sess.baseSystem, buildSystemPrompt(false, true)) {
		t.Fatalf("baseSystem not recomposed for exec: %q", sess.baseSystem)
	}
	out.Reset()
	_, _ = dispatchSlash(context.Background(), &out, sess, "/jobs")
	if out.String() != "no background jobs\n" {
		t.Fatalf("/jobs after mount = %q", out.String())
	}
	if _, err := runOnce(context.Background(), &out, nil, sess, "hello", nil); err != nil {
		t.Fatalf("runOnce: %v", err)
	}
	if caller.system != sess.baseSystem {
		t.Fatalf("runtime sent %q, session holds %q", caller.system, sess.baseSystem)
	}
	if got := strings.Join(caller.tools, ","); got != strings.Join(names(sess.tools), ",") {
		t.Fatalf("provider received tools %s, session holds %s", got, strings.Join(names(sess.tools), ","))
	}
}

func TestAllowExecIsIdempotent(t *testing.T) {
	root := t.TempDir()
	sess := newMountSession(t, &captureCaller{answer: "ok"}, root)
	var out strings.Builder
	_, _ = dispatchSlash(context.Background(), &out, sess, "/allow-exec")
	mgr, n, system := sess.bgManager, len(sess.tools), sess.baseSystem
	out.Reset()
	_, _ = dispatchSlash(context.Background(), &out, sess, "/allow-exec")
	if out.String() != "exec already enabled\n" || sess.bgManager != mgr || len(sess.tools) != n || sess.baseSystem != system {
		t.Fatalf("repeat changed state: %q", out.String())
	}
	out.Reset()
	_, _ = dispatchSlash(context.Background(), &out, sess, "/allow-exec x")
	if out.String() != "usage: /allow-exec\n" {
		t.Fatalf("usage = %q", out.String())
	}
}

// The manager and exec set are built, then Replace rejects the mount because
// a host tool already owns the name run_command. Session, approval state,
// and the runtime snapshot stay unchanged; the unpublished manager is shut
// down by the handler (not observed here: no test-only manager factory).
func TestAllowExecFailsClosedAfterConstruction(t *testing.T) {
	root := t.TempDir()
	caller := &captureCaller{answer: "ok"}
	sess := newMountSession(t, caller, root, fakeNamedTool{name: "run_command"})
	before, system := strings.Join(names(sess.tools), ","), sess.baseSystem
	var out strings.Builder
	_, _ = dispatchSlash(context.Background(), &out, sess, "/allow-exec")
	if out.String() != "exec not enabled: runtime: the command tools could not be installed\n" {
		t.Fatalf("out = %q", out.String())
	}
	if sess.allowExec || sess.bgManager != nil || sess.baseSystem != system || strings.Join(names(sess.tools), ",") != before ||
		sess.grants.count() != 0 || sess.lateStore != nil || sess.journal != nil || sess.allowWrite {
		t.Fatal("a rejected replacement changed the session")
	}
	if _, err := runOnce(context.Background(), &out, nil, sess, "hello", nil); err != nil {
		t.Fatalf("runOnce: %v", err)
	}
	if caller.system != system {
		t.Fatalf("runtime snapshot changed on a rejected replacement: %q", caller.system)
	}
}

// Exec after write and write after exec both end in the startup order:
// [file tools][write_file edit_file][run_command ... stop_command].
func TestAllowCommandsKeepStartupOrderInEitherSequence(t *testing.T) {
	want := "write_file,edit_file,run_command,start_command,command_status,command_tail,stop_command"
	for _, order := range [][]string{{"/allow-write", "/allow-exec"}, {"/allow-exec", "/allow-write"}} {
		t.Run(strings.Join(order, " then "), func(t *testing.T) {
			sess := newMountSession(t, &captureCaller{answer: "ok"}, t.TempDir())
			var out strings.Builder
			for _, c := range order {
				_, _ = dispatchSlash(context.Background(), &out, sess, c)
			}
			got := strings.Join(names(sess.tools[sess.readToolCount:]), ",")
			if got != want {
				t.Fatalf("gated order = %s, want %s (out=%q)", got, want, out.String())
			}
			if !strings.HasPrefix(sess.baseSystem, buildSystemPrompt(true, true)) {
				t.Fatalf("prompt = %q", sess.baseSystem)
			}
		})
	}
}

// Runtime System and trace metadata are byte-identical after a replacement:
// what the provider received is what the trace file records.
func TestAllowWriteRuntimeSystemMatchesTrace(t *testing.T) {
	root := t.TempDir()
	caller := &captureCaller{answer: "ok"}
	sess := newMountSession(t, caller, root)
	obs, err := newObserv(os.Getenv, root, true, false, time.Now)
	if err != nil {
		t.Fatalf("newObserv: %v", err)
	}
	sess.obs = obs
	before := sess.baseSystem
	var out strings.Builder
	_, _ = dispatchSlash(context.Background(), &out, sess, "/allow-write")
	if _, err := runOnce(context.Background(), &out, nil, sess, "hello", nil); err != nil {
		t.Fatalf("runOnce: %v", err)
	}
	sent := caller.system
	if sent == before {
		t.Fatal("the runtime prompt did not change after /allow-write")
	}
	// The hash below is computed from sess.tools on both sides, so the
	// provider-received names are what actually pin the mounted set.
	if got := strings.Join(caller.tools, ","); got != strings.Join(names(sess.tools), ",") {
		t.Fatalf("provider received tools %s, session holds %s", got, strings.Join(names(sess.tools), ","))
	}
	files, _ := filepath.Glob(filepath.Join(obs.traceDir, "*.json"))
	if len(files) == 0 {
		t.Fatalf("no trace written under %s", obs.traceDir)
	}
	for _, f := range files {
		raw, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		var rec agenttrace.TraceRecord
		if err := json.Unmarshal(raw, &rec); err != nil {
			t.Fatalf("%s: %v", f, err)
		}
		if rec.Request.System != sent {
			t.Fatalf("%s records a different System than the runtime sent:\n trace=%q\n sent=%q", f, rec.Request.System, sent)
		}
		if rec.Request.ToolSchemaHash != toolSchemaHash(sess.tools) {
			t.Fatalf("%s tool hash %q != mounted set %q", f, rec.Request.ToolSchemaHash, toolSchemaHash(sess.tools))
		}
	}
}

// After a mid-session mount, #347 verification runs: the .golem.json command
// leaves a marker file, which only a wired verifier can produce.
func TestAllowWriteInstallsPostWriteVerifier(t *testing.T) {
	if _, err := os.Stat("/bin/sh"); err != nil {
		t.Skip("needs /bin/sh")
	}
	root := t.TempDir()
	writeGolemJSON(t, root, `{"verify":{"argv":["/bin/sh","-c","echo ran > verified.txt"]}}`)
	caller := &scriptCaller{responses: []agent.ModelResult{
		writeToolCallResponse("w1", "w.txt", "W\n"),
		{Response: provider.ChatResponse{Content: "done"}},
	}}
	sess := newMountSession(t, caller, root)
	var out strings.Builder
	_, _ = dispatchSlash(context.Background(), &out, sess, "/allow-write")
	if strings.Contains(out.String(), "verification disabled") {
		t.Fatalf("verifier not built: %q", out.String())
	}
	if got := slotState(sess); got != "armed" {
		t.Fatalf("slot state after /allow-write = %q, want armed", got)
	}
	src := &stubAnswerSource{line: "y", ok: true} // approves the write and the verify prompt
	if _, err := runOnce(context.Background(), &out, nil, sess, "write w", src); err != nil {
		t.Fatalf("runOnce: %v\n%s", err, out.String())
	}
	if _, err := os.Stat(filepath.Join(root, "verified.txt")); err != nil {
		t.Fatalf("post-write verification did not run after the mid-session mount: %v\n%s", err, out.String())
	}
}

// Recovery is durable and one-shot: the interrupted turn is sealed into a
// checkpoint by recoverStartup itself. Its notice must therefore reach the
// user even when a later step of the mount fails, or the recovered work
// becomes invisible (a retry finds nothing left to recover).
func TestAllowWriteReportsRecoveryEvenWhenTheMountFails(t *testing.T) {
	root := t.TempDir()
	sess := newMountSession(t, &captureCaller{answer: "ok"}, root, fakeNamedTool{name: "edit_file"})
	ctx := context.Background()
	staged, err := openCheckpointStore(ctx, os.Getenv, root)
	if err != nil {
		t.Fatalf("stage store: %v", err)
	}
	target := filepath.Join(root, "c.txt")
	if err := os.WriteFile(target, []byte("C0"), 0o600); err != nil {
		t.Fatal(err)
	}
	wt, journal, err := buildWriteTools(root, staged, os.Getenv, nil)
	if err != nil {
		t.Fatal(err)
	}
	beginTestTurn(t, journal, "crashed")
	if res := applyTool(t, wt, "write_file", map[string]any{"path": "c.txt", "content": "C1"}); res.IsError {
		t.Fatal(res.Content)
	}
	if err := staged.Close(); err != nil {
		t.Fatalf("release staged lease: %v", err)
	}
	var out strings.Builder
	_, _ = dispatchSlash(ctx, &out, sess, "/allow-write")
	if !strings.Contains(out.String(), "recovered an interrupted turn") {
		t.Fatalf("recovery notice lost behind the failed mount:\n%s", out.String())
	}
	if !strings.Contains(out.String(), "writes not enabled: runtime:") {
		t.Fatalf("mount must still fail on the collision:\n%s", out.String())
	}
}

func TestNonNilVerifierNormalizesTypedNils(t *testing.T) {
	if got := nonNilVerifier((*agenttools.VerifierSlot)(nil)); got != nil {
		t.Fatalf("typed-nil *agenttools.VerifierSlot leaked as %#v", got)
	}
	slot := newTestVerifierSlot(t, t.TempDir())
	if got := nonNilVerifier(slot); got != agent.Verifier(slot) {
		t.Fatal("a real verifier must pass through unchanged")
	}
	if got := nonNilVerifier(nil); got != nil {
		t.Fatal("nil must stay nil")
	}
}

// Reachable D9 state: startup was -allow-exec -scratch without -allow-write,
// so the exec set carries scratch tools and no promotion. A later
// /allow-write keeps that set and its manager exactly, inserts the write
// tools before it, and says promotion stays startup-bound.
func TestAllowWriteKeepsStartupScratchExecSet(t *testing.T) {
	root := t.TempDir()
	caller := &captureCaller{answer: "ok"}
	opts, _ := scratchExecOptions(true, nil)
	mgr, execTools, err := buildExecMount(root, agenttools.SandboxConfig{}, opts)
	if err != nil {
		t.Fatalf("scratch exec set: %v", err)
	}
	t.Cleanup(mgr.Shutdown)
	sess := newMountSession(t, caller, root, execTools...)
	sess.allowExec, sess.bgManager, sess.scratch = true, mgr, true
	sess.sysInputs.allowExec = true
	sess.baseSystem = composeSystem(sess.sysInputs)
	before := strings.Join(names(execTools), ",")
	if !strings.Contains(before, "scratch_changes") || strings.Contains(before, "promote_artifact") {
		t.Fatalf("precondition: scratch set without promotion expected, got %s", before)
	}
	var out strings.Builder
	_, _ = dispatchSlash(context.Background(), &out, sess, "/allow-write")
	if !strings.Contains(out.String(), "writes enabled") || !strings.Contains(out.String(), "scratch: promote_artifact stays unavailable") {
		t.Fatalf("out = %q", out.String())
	}
	if sess.bgManager != mgr {
		t.Fatal("/allow-write replaced the startup background manager")
	}
	got := strings.Join(names(sess.tools[sess.readToolCount:]), ",")
	if got != "write_file,edit_file,"+before {
		t.Fatalf("gated tools = %s, want write tools inserted before the untouched scratch exec set", got)
	}
	if !strings.HasPrefix(sess.baseSystem, buildSystemPrompt(true, true)) {
		t.Fatalf("prompt = %q", sess.baseSystem)
	}
}

// An interrupted undo left by a previous process is reported by /allow-write
// exactly as startup -allow-write reports it.
func TestAllowWriteReportsInterruptedUndo(t *testing.T) {
	root := t.TempDir()
	sess := newMountSession(t, &captureCaller{answer: "ok"}, root)
	ctx := context.Background()
	staged, err := openCheckpointStore(ctx, os.Getenv, root)
	if err != nil {
		t.Fatalf("stage store: %v", err)
	}
	target := filepath.Join(root, "u.txt")
	if err := os.WriteFile(target, []byte("U0"), 0o600); err != nil {
		t.Fatal(err)
	}
	wt, journal, err := buildWriteTools(root, staged, os.Getenv, nil)
	if err != nil {
		t.Fatal(err)
	}
	beginTestTurn(t, journal, "crashed")
	if res := applyTool(t, wt, "write_file", map[string]any{"path": "u.txt", "content": "U1"}); res.IsError {
		t.Fatal(res.Content)
	}
	if err := journal.recoverStartup(ctx, nil); err != nil {
		t.Fatalf("recover: %v", err)
	}
	groups, err := staged.newestCompleted(ctx, 1)
	if err != nil || len(groups) != 1 {
		t.Fatalf("newestCompleted: %v (%d groups)", err, len(groups))
	}
	if err := staged.markUndoing(ctx, []int64{groups[0].id}); err != nil {
		t.Fatalf("markUndoing: %v", err)
	}
	if err := staged.Close(); err != nil {
		t.Fatalf("release staged lease: %v", err)
	}
	var out strings.Builder
	_, _ = dispatchSlash(ctx, &out, sess, "/allow-write")
	if !strings.Contains(out.String(), "an interrupted undo exists (1 checkpoint(s)); /undo resumes it") {
		t.Fatalf("interrupted undo not reported:\n%s", out.String())
	}
}

// A workspace verifier that cannot be armed is reported, and the slot stays
// empty, so the user never believes verification is active when it is not.
func TestAllowWriteReportsVerifierWarning(t *testing.T) {
	root := t.TempDir()
	writeGolemJSON(t, root, `{"verify":{"argv":[]}}`)
	sess := newMountSession(t, &captureCaller{answer: "ok"}, root)
	var out strings.Builder
	_, _ = dispatchSlash(context.Background(), &out, sess, "/allow-write")
	if !strings.Contains(out.String(), "writes enabled") || !strings.Contains(out.String(), "post-write verification is off: .golem.json is not valid\n") {
		t.Fatalf("out = %q", out.String())
	}
	if got := slotState(sess); got != "disabled" {
		t.Fatalf("slot state = %q; a verifier that could not be armed must read disabled, never armed", got)
	}
}

// otherOSBackend is a sandbox runtime this OS never supports, so selecting it
// always fails backend construction with ErrSandboxPolicy.
func otherOSBackend() agenttools.SandboxConfig {
	if runtime.GOOS == "linux" {
		return agenttools.SandboxConfig{Runtime: agenttools.SandboxRuntimeSeatbelt}
	}
	return agenttools.SandboxConfig{Runtime: agenttools.SandboxRuntimeBwrap}
}

// A verifier that cannot be bound to the session (#576) refuses the whole
// mount: a backend the policy cannot honor, or a command bound to another root
// than the slot, is detected after the store, journal and write tools are
// built but before anything publishes. The session, its slot and the runtime
// are unchanged, and the handler closed the store it opened.
func TestAllowWritePolicyFailurePublishesNothing(t *testing.T) {
	// No GC, so a leaked store's finalizer cannot release the lease for it.
	defer debug.SetGCPercent(debug.SetGCPercent(-1))
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	valid := `{"verify":{"argv":["` + self + `","__golem_exec_helper__","echo","ok"]}}`
	for _, tc := range []struct {
		name  string
		build func(t *testing.T, root string, policy agenttools.SandboxConfig) (*agenttools.VerifyCommand, verifierNotice, error)
		want  string
	}{
		{
			name: "unsupported backend",
			build: func(_ *testing.T, root string, _ agenttools.SandboxConfig) (*agenttools.VerifyCommand, verifierNotice, error) {
				return buildVerifier(root, otherOSBackend(), 0)
			},
			want: "writes not enabled: verifier: the sandbox policy is unavailable\n",
		},
		{
			name: "command bound to another root",
			build: func(t *testing.T, _ string, policy agenttools.SandboxConfig) (*agenttools.VerifyCommand, verifierNotice, error) {
				other := t.TempDir()
				writeGolemJSON(t, other, valid)
				return buildVerifier(other, policy, 0)
			},
			want: "writes not enabled: verifier: the verify command does not match the session root or sandbox policy\n",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			writeGolemJSON(t, root, valid)
			caller := &captureCaller{answer: "ok"}
			sess := newMountSession(t, caller, root)
			orig := buildVerifierFn
			t.Cleanup(func() { buildVerifierFn = orig })
			calls := 0
			buildVerifierFn = func(r string, p agenttools.SandboxConfig, _ time.Duration) (*agenttools.VerifyCommand, verifierNotice, error) {
				calls++
				return tc.build(t, r, p)
			}
			before, system := strings.Join(names(sess.tools), ","), sess.baseSystem
			var out strings.Builder
			_, _ = dispatchSlash(context.Background(), &out, sess, "/allow-write")
			if calls != 1 {
				t.Fatalf("buildVerifierFn calls = %d, want 1", calls)
			}
			// The new-signing-identity notice may precede it: the write tools
			// are built before the verifier.
			if !strings.Contains(out.String(), tc.want) {
				t.Fatalf("out = %q, want it to contain %q", out.String(), tc.want)
			}
			if strings.Contains(out.String(), "writes enabled") {
				t.Fatalf("a refused verifier still reported writes enabled: %q", out.String())
			}
			if sess.allowWrite || sess.journal != nil || sess.lateStore != nil || sess.writeToolCount != 0 ||
				sess.baseSystem != system || strings.Join(names(sess.tools), ",") != before {
				t.Fatal("a refused verifier published the write mount")
			}
			if state, _ := sess.verifier.State(); state != "absent" {
				t.Fatalf("slot state = %q, want absent", state)
			}
			store, err := openCheckpointStore(context.Background(), os.Getenv, root)
			if err != nil {
				t.Fatalf("checkpoint lease not released after the refused mount: %v", err)
			}
			_ = store.Close()
			if _, err := runOnce(context.Background(), &out, nil, sess, "hello", nil); err != nil {
				t.Fatalf("runOnce: %v", err)
			}
			if caller.system != system {
				t.Fatalf("runtime snapshot changed on a refused mount: %q", caller.system)
			}
		})
	}
}

// A repository verification mistake is not a policy failure (#576): writes
// still mount, the bounded notice is printed, and the slot reads disabled,
// never armed. Today's behavior, pinned for the config and the command-prep
// failure classes.
func TestAllowWriteDisabledVerifierStillMounts(t *testing.T) {
	for _, tc := range []struct{ name, body, notice string }{
		{"malformed config", `{"verify":`,
			"post-write verification is off: .golem.json is not valid\n"},
		{"missing executable", `{"verify":{"argv":["definitely-not-on-path-347"]}}`,
			"post-write verification is off: its command could not be prepared\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			writeGolemJSON(t, root, tc.body)
			sess := newMountSession(t, &captureCaller{answer: "ok"}, root)
			var out strings.Builder
			_, _ = dispatchSlash(context.Background(), &out, sess, "/allow-write")
			for _, want := range []string{
				"writes enabled (approval per change; /auto-edits, /undo, /checkpoints available)\n",
				tc.notice,
			} {
				if !strings.Contains(out.String(), want) {
					t.Fatalf("out = %q, want it to contain %q", out.String(), want)
				}
			}
			if !sess.allowWrite || !slices.Contains(names(sess.tools), "write_file") || !slices.Contains(names(sess.tools), "edit_file") {
				t.Fatalf("writes not mounted: allowWrite=%t tools=%v", sess.allowWrite, names(sess.tools))
			}
			if got := slotState(sess); got != "disabled" {
				t.Fatalf("slot state = %q, want disabled", got)
			}
		})
	}
}

func TestBuildExecMountFailsClosedOnBadRoot(t *testing.T) {
	mgr, tools, err := buildExecMount(filepath.Join(t.TempDir(), "missing"), agenttools.SandboxConfig{}, agenttools.ExecToolsOptions{})
	if err == nil || mgr != nil || tools != nil {
		t.Fatalf("buildExecMount on a missing root = %v, %v, %v; want nil, nil, error", mgr, tools, err)
	}
}

// buildExecMount resolves the manager from the policy it is given (#576): a
// backend this OS cannot provide fails closed with no manager, never a host
// set.
func TestBuildExecMountFailsClosedOnUnavailableBackend(t *testing.T) {
	mgr, tools, err := buildExecMount(t.TempDir(), otherOSBackend(), agenttools.ExecToolsOptions{})
	if err == nil || mgr != nil || tools != nil {
		t.Fatalf("buildExecMount(%+v) = %v, %v, %v; want nil, nil, error", otherOSBackend(), mgr, tools, err)
	}
}

// /allow-exec builds its manager under the session's frozen policy, never a
// fresh host one (#576).
func TestLateExecUsesSessionPolicy(t *testing.T) {
	root := t.TempDir()
	sess := newMountSession(t, &captureCaller{answer: "ok"}, root)
	sess.sandbox = agenttools.SandboxConfig{Runtime: agenttools.SandboxRuntimeBwrap, AllowNetwork: true}
	orig := buildExecMountFn
	t.Cleanup(func() { buildExecMountFn = orig })
	var got []agenttools.SandboxConfig
	buildExecMountFn = func(_ string, sandbox agenttools.SandboxConfig, _ agenttools.ExecToolsOptions) (*agenttools.BackgroundManager, []agent.Tool, error) {
		got = append(got, sandbox)
		return nil, nil, errors.New("stub: no backend")
	}
	var out strings.Builder
	_, _ = dispatchSlash(context.Background(), &out, sess, "/allow-exec")
	want := []agenttools.SandboxConfig{{Runtime: agenttools.SandboxRuntimeBwrap, AllowNetwork: true}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("buildExecMountFn sandbox = %+v, want %+v", got, want)
	}
	if out.String() != "exec not enabled: the command tools could not be built\n" || sess.allowExec {
		t.Fatalf("out = %q allowExec = %t", out.String(), sess.allowExec)
	}
}

// A verifier the slot refuses after the writes are published is never
// silently dropped (#576): the slot is disabled with a visible notice, and
// the permissions line reads disabled, not absent.
func TestAllowWriteLateSetFailureDisablesVisibly(t *testing.T) {
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	writeGolemJSON(t, root, `{"verify":{"argv":["`+self+`","__golem_exec_helper__","echo","ok"]}}`)
	sess := newMountSession(t, &captureCaller{answer: "ok"}, root)
	var notices []string
	sess.notice = func(line string) { notices = append(notices, line) }
	orig := setVerifierFn
	t.Cleanup(func() { setVerifierFn = orig })
	calls := 0
	setVerifierFn = func(*agenttools.VerifierSlot, *agenttools.VerifyCommand) error {
		calls++
		return errors.New("stub refusal")
	}
	var out strings.Builder
	_, _ = dispatchSlash(context.Background(), &out, sess, "/allow-write")
	if calls != 1 || !sess.allowWrite {
		t.Fatalf("setVerifierFn calls = %d, allowWrite = %t; want 1, true", calls, sess.allowWrite)
	}
	if !strings.Contains(out.String(), "write access is on; post-write verification is off for this session\n") {
		t.Fatalf("out = %q, want the disabled notice", out.String())
	}
	if got := slotState(sess); got != "disabled" {
		t.Fatalf("slot state = %q, want disabled", got)
	}
	// #857: the commands row precedes the permissions line; a disabled
	// verifier runs nothing, so no commands are mounted.
	if len(notices) != 2 || notices[0] != "commands: none mounted (/allow-exec enables them)" || !strings.HasSuffix(notices[1], " verification=disabled") {
		t.Fatalf("notices = %q, want the commands row, then permissions ending verification=disabled", notices)
	}
}

func TestHelpListsAllowCommands(t *testing.T) {
	for _, want := range []string{"/allow-write", "/allow-exec"} {
		if !strings.Contains(golemHelp, want) {
			t.Fatalf("help must document %s:\n%s", want, golemHelp)
		}
	}
}

// Signing fails after the checkpoint lease is acquired. The live mount and
// grants must remain usable, and the handler itself must release that lease.
func TestAllowWriteSigningFailurePreservesRuntime(t *testing.T) {
	defer debug.SetGCPercent(debug.SetGCPercent(-1))
	root := t.TempDir()
	writeGolemJSON(t, root, `{"verify":{"argv":["/bin/sh","-c","true"]}}`)
	caller := &captureCaller{answer: "still read-only"}
	sess := newMountSession(t, caller, root)
	store, err := openCheckpointStore(context.Background(), os.Getenv, root)
	if err != nil {
		t.Fatal(err)
	}
	tools, journal, err := buildWriteTools(root, store, os.Getenv, nil)
	if err != nil {
		t.Fatal(err)
	}
	beginTestTurn(t, journal, "retained history")
	if result := applyTool(t, tools, "write_file", map[string]any{"path": "a.txt", "content": "abc"}); result.IsError {
		t.Fatal(result.Content)
	}
	mustSealTurn(t, journal)
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	keyPath := filepath.Join(os.Getenv("XDG_DATA_HOME"), "golem", "signing", "agent-ed25519.pem")
	if err := os.Remove(keyPath); err != nil {
		t.Fatal(err)
	}
	before, system, runtime := strings.Join(names(sess.tools), ","), sess.baseSystem, sess.runtime
	sess.grants.grant(grantScopeFiles, agenttools.WriteClassApprovalKey)
	var out strings.Builder
	_, _ = dispatchSlash(context.Background(), &out, sess, "/allow-write")
	// #917: the repair prints in golem's words (TestLateMountKeepsRepairs pins the line).
	if !strings.HasPrefix(out.String(), "writes not enabled: signing key file "+dataPathFact(keyPath)+" is missing; ") ||
		!strings.HasSuffix(out.String(), "; restore the matching key from backup\n") || strings.Count(out.String(), "\n") != 1 {
		t.Fatalf("missing-key mount output = %q", out.String())
	}
	if sess.allowWrite || sess.journal != nil || sess.lateStore != nil || sess.writeToolCount != 0 ||
		sess.runtime != runtime || sess.baseSystem != system || strings.Join(names(sess.tools), ",") != before ||
		slotState(sess) != "absent" || sess.grants.count() != 1 || !sess.grants.granted(grantScopeFiles, agenttools.WriteClassApprovalKey) {
		t.Fatal("signing failure changed the active runtime, verifier or approval state")
	}
	if _, err := os.Lstat(keyPath); !os.IsNotExist(err) {
		t.Fatalf("failed mount created a replacement key: %v", err)
	}
	store, err = openCheckpointStore(context.Background(), os.Getenv, root)
	if err != nil {
		t.Fatalf("signing failure leaked checkpoint lease: %v", err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := runOnce(context.Background(), &out, nil, sess, "hello", nil); err != nil {
		t.Fatalf("unchanged runtime after signing failure: %v", err)
	}
	if caller.system != system || strings.Join(caller.tools, ",") != before {
		t.Fatal("signing failure changed the runtime's provider request")
	}
}

// viewOr is a corpus line with fallback in place of the corpus's "x"
// fallback, so a mount site's own fallback reads where no fact matched.
func viewOr(want, fallback string) string {
	if rest, ok := strings.CutPrefix(want, "x"); ok {
		return fallback + rest
	}
	return want
}

// Every /allow-write and /allow-exec failure line is golem's sentence plus
// the failure view (#917): a cause golem cannot vouch for never prints, the
// sentence keeps its step, and the line prints once, where it did.
func TestLateMountLinesCorpus(t *testing.T) {
	seams := []struct {
		name, command, lead, fallback string
		inject                        func(err error)
	}{
		{"checkpoint store", "/allow-write", "writes not enabled: ", "the checkpoint store could not be opened", func(err error) {
			openCheckpointStoreFn = func(context.Context, func(string) string, string) (*checkpointStore, error) { return nil, err }
		}},
		{"verifier", "/allow-write", "writes not enabled: verifier: ", "the post-write verifier could not be set up", func(err error) {
			buildVerifierFn = func(string, agenttools.SandboxConfig, time.Duration) (*agenttools.VerifyCommand, verifierNotice, error) {
				return nil, verifierNotice{}, err
			}
		}},
		{"exec tools", "/allow-exec", "exec not enabled: ", "the command tools could not be built", func(err error) {
			buildExecMountFn = func(string, agenttools.SandboxConfig, agenttools.ExecToolsOptions) (*agenttools.BackgroundManager, []agent.Tool, error) {
				return nil, nil, err
			}
		}},
	}
	for _, site := range seams {
		for _, c := range hostileCorpus() {
			t.Run(site.name+"/"+c.name, func(t *testing.T) {
				origStore, origVerifier, origExec := openCheckpointStoreFn, buildVerifierFn, buildExecMountFn
				t.Cleanup(func() { openCheckpointStoreFn, buildVerifierFn, buildExecMountFn = origStore, origVerifier, origExec })
				sess := newMountSession(t, &captureCaller{answer: "ok"}, t.TempDir())
				site.inject(c.err)
				var out strings.Builder
				_, _ = dispatchSlash(context.Background(), &out, sess, site.command)
				want := site.lead + viewOr(c.want, site.fallback) + "\n"
				// The verifier is built after the write tools, whose new
				// signing identity receipt may come first.
				if !strings.HasSuffix(out.String(), want) || strings.Count(out.String(), site.lead) != 1 {
					t.Fatalf("out = %q, want it to end in %q", out.String(), want)
				}
				assertNoHostile(t, out.String())
				if sess.allowWrite || sess.allowExec {
					t.Fatal("a failed mount enabled a capability")
				}
			})
		}
	}

	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	valid := `{"verify":{"argv":["` + self + `","__golem_exec_helper__","echo","ok"]}}`
	for _, tc := range []struct {
		name, command, golemJSON, want string
		host                           []agent.Tool
		setup                          func(t *testing.T)
	}{
		{name: "write runtime", command: "/allow-write", host: []agent.Tool{fakeNamedTool{name: "edit_file"}},
			want: "writes not enabled: runtime: the write tools could not be installed\n"},
		{name: "exec runtime", command: "/allow-exec", host: []agent.Tool{fakeNamedTool{name: "run_command"}},
			want: "exec not enabled: runtime: the command tools could not be installed\n"},
		{name: "verifier binding", command: "/allow-write", golemJSON: valid, setup: func(t *testing.T) {
			orig := buildVerifierFn
			t.Cleanup(func() { buildVerifierFn = orig })
			buildVerifierFn = func(_ string, p agenttools.SandboxConfig, _ time.Duration) (*agenttools.VerifyCommand, verifierNotice, error) {
				other := t.TempDir()
				writeGolemJSON(t, other, valid)
				return orig(other, p, 0)
			}
		}, want: "writes not enabled: verifier: the verify command does not match the session root or sandbox policy\n"},
		// A repository mistake is a notice, not a failure: writes mount and
		// the notice is the startup headline, never the resolver's words.
		{name: "verifier notice", command: "/allow-write", golemJSON: `{"verify":{"argv":["` + hostileMarker + `"]}}`,
			want: "post-write verification is off: its command could not be prepared\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			if tc.golemJSON != "" {
				writeGolemJSON(t, root, tc.golemJSON)
			}
			sess := newMountSession(t, &captureCaller{answer: "ok"}, root, tc.host...)
			if tc.setup != nil {
				tc.setup(t)
			}
			var out strings.Builder
			_, _ = dispatchSlash(context.Background(), &out, sess, tc.command)
			if !strings.Contains(out.String(), tc.want) || strings.Count(out.String(), strings.SplitN(tc.want, ":", 2)[0]) != 1 {
				t.Fatalf("out = %q, want one %q", out.String(), tc.want)
			}
			assertNoHostile(t, out.String())
		})
	}
}

// A checkpoint count that fails after the store opened prints golem's step
// line (#917), and the store is still released: when that release also
// fails, it is a second line of its own, in golem's words, never dropped.
func TestAllowWriteCheckpointStateLines(t *testing.T) {
	const state = "writes not enabled: checkpoint state: it could not be read\n"
	for _, tc := range []struct {
		name      string
		failClose bool
		want      string
	}{
		{"count fails", false, state},
		{"count and close fail", true, state + "close checkpoint store: bad file descriptor\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.failClose && runtime.GOOS == "windows" {
				t.Skip("the lease is released by handle on Windows; the unix flock path is the one this case breaks")
			}
			orig, origObserver := openCheckpointStoreFn, checkpointQueryObserver
			t.Cleanup(func() { openCheckpointStoreFn, checkpointQueryObserver = orig, origObserver })
			var store *checkpointStore
			openCheckpointStoreFn = func(ctx context.Context, getenv func(string) string, root string) (*checkpointStore, error) {
				s, err := orig(ctx, getenv, root)
				store = s
				return s, err
			}
			checkpointQueryObserver = func(op string) {
				if op != "count "+string(checkpointUndoing) || store == nil {
					return
				}
				if _, err := store.db.Exec(`ALTER TABLE checkpoints RENAME TO checkpoints_gone`); err != nil {
					t.Errorf("break the count: %v", err)
				}
				if tc.failClose {
					// The lease's own file closed underneath it: unlocking
					// and closing it at release both fail.
					_ = store.lease.file.Close()
				}
			}
			sess := newMountSession(t, &captureCaller{answer: "ok"}, t.TempDir())
			var out strings.Builder
			_, _ = dispatchSlash(context.Background(), &out, sess, "/allow-write")
			// The first mount announces the new signing identity, then the
			// failure lines: the whole output, nothing before or between.
			keyPath := filepath.Join(os.Getenv("XDG_DATA_HOME"), "golem", "signing", "agent-ed25519.pem")
			signer, err := signing.LoadEd25519(keyPath)
			if err != nil {
				t.Fatal(err)
			}
			identity := "new signing identity: kid " + signer.KeyID() + " (key file " + keyPath + ")\n" +
				"Back up this shared key securely; losing it disables writes and authenticated undo for existing workspace receipt history.\n"
			if got, want := out.String(), identity+tc.want; got != want {
				t.Fatalf("out =\n%q\nwant\n%q", got, want)
			}
			if sess.allowWrite {
				t.Fatal("a failed mount enabled writes")
			}
		})
	}
}

// A verifier the slot refuses after a clean build (#917): the writes are
// already published, so the line says so in golem's words, never the
// refusal's, and the slot is disabled with a reason.
func TestAllowWriteVerifierFnFails(t *testing.T) {
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	writeGolemJSON(t, root, `{"verify":{"argv":["`+self+`","__golem_exec_helper__","echo","ok"]}}`)
	sess := newMountSession(t, &captureCaller{answer: "ok"}, root)
	origSet, origDisable := setVerifierFn, disableVerifierFn
	t.Cleanup(func() { setVerifierFn, disableVerifierFn = origSet, origDisable })
	setVerifierFn = func(*agenttools.VerifierSlot, *agenttools.VerifyCommand) error { return errors.New(hostileText) }
	var reasons []string
	disableVerifierFn = func(s *agenttools.VerifierSlot, reason string) {
		reasons = append(reasons, reason)
		origDisable(s, reason)
	}
	var out strings.Builder
	_, _ = dispatchSlash(context.Background(), &out, sess, "/allow-write")
	const want = "write access is on; post-write verification is off for this session\n"
	if !sess.allowWrite || strings.Count(out.String(), want) != 1 {
		t.Fatalf("allowWrite = %t, out = %q; want one %q", sess.allowWrite, out.String(), want)
	}
	assertNoHostile(t, out.String())
	if len(reasons) != 1 || reasons[0] == "" || slotState(sess) != "disabled" {
		t.Fatalf("disable reasons = %q, slot = %s; want one nonempty reason and a disabled slot", reasons, slotState(sess))
	}
}

// TestLateMountKeepsRepairs: a late mount step that fails with one of golem's
// repairs prints that repair in golem's words (#917), from the real producer:
// the data directory (missing, or inside the workspace), the checkpoint
// schema (newer, or an upgrade over unfinished checkpoints) and the signing
// key (missing, another key, or its folder inside the workspace). The data
// directory's name carries an escape, which prints cleaned, and a receipt ID
// a database row holds never prints. Startup's fatal line keeps the repair.
func TestLateMountKeepsRepairs(t *testing.T) {
	const (
		insideFix = "set XDG_DATA_HOME to a folder outside it, or remove the link that leads into it, then run golem again"
		restore   = "restore the matching key from backup"
	)
	// history writes one signed receipt through the real write tools and
	// returns the key file, its kid and the receipt's ID.
	history := func(t *testing.T, root string) (string, string, string) {
		t.Helper()
		store, err := openCheckpointStore(context.Background(), os.Getenv, root)
		if err != nil {
			t.Fatal(err)
		}
		tools, journal, err := buildWriteTools(root, store, os.Getenv, nil)
		if err != nil {
			t.Fatal(err)
		}
		beginTestTurn(t, journal, "history")
		if result := applyTool(t, tools, "write_file", map[string]any{"path": "a.txt", "content": "abc"}); result.IsError {
			t.Fatal(result.Content)
		}
		mustSealTurn(t, journal)
		if err := store.Close(); err != nil {
			t.Fatal(err)
		}
		data := os.Getenv("XDG_DATA_HOME")
		keyPath := filepath.Join(data, "golem", "signing", "agent-ed25519.pem")
		signer, err := signing.LoadEd25519(keyPath)
		if err != nil {
			t.Fatal(err)
		}
		return keyPath, signer.KeyID(), readHostMutationReceipts(t, data, root)[0].Body.MutationID
	}
	for _, tc := range []struct {
		name  string
		store bool // the store step's failure ("checkpoint store: "), else the write tools'
		setup func(t *testing.T, root string) (facts, hidden string)
	}{
		{"no data directory", true, func(t *testing.T, _ string) (string, string) {
			t.Setenv("XDG_DATA_HOME", "")
			t.Setenv("HOME", "")
			return "the data directory could not be found; set HOME or XDG_DATA_HOME to an absolute path, then run golem again", ""
		}},
		{"data directory inside the workspace", true, func(t *testing.T, root string) (string, string) {
			t.Setenv("XDG_DATA_HOME", filepath.Join(root, "d\x1b[31m"))
			path, err := checkpointDBPath(os.Getenv, root)
			if err != nil {
				t.Fatal(err)
			}
			return dataPathFact(path) + " resolves inside this workspace; " + insideFix, ""
		}},
		{"newer schema", true, func(t *testing.T, root string) (string, string) {
			s, err := openCheckpointStore(context.Background(), os.Getenv, root)
			if err != nil {
				t.Fatal(err)
			}
			checkpointSQL(t, s.db, "PRAGMA user_version = 99")
			if err := s.Close(); err != nil {
				t.Fatal(err)
			}
			return fmt.Sprintf("checkpoint database %s is schema v99; this golem supports up to v%d; upgrade golem to open it",
				dataPathFact(s.dbPath), checkpointSchemaVersion), ""
		}},
		{"upgrade over unfinished checkpoints", true, func(t *testing.T, root string) (string, string) {
			path := buildV1CheckpointDB(t, os.Getenv, root)
			db, err := memory.OpenHardenedDB(context.Background(), path)
			if err != nil {
				t.Fatal(err)
			}
			checkpointSQL(t, db, `UPDATE checkpoints SET state = 'open'`)
			if err := db.Close(); err != nil {
				t.Fatal(err)
			}
			return "the checkpoint database holds unfinished checkpoints from an older golem; finish their recovery or undo with that golem before upgrading", ""
		}},
		{"store path blocked by file", true, func(t *testing.T, root string) (string, string) {
			data := os.Getenv("XDG_DATA_HOME")
			if err := os.MkdirAll(data, 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(data, "golem"), nil, 0o600); err != nil {
				t.Fatal(err)
			}
			path, err := checkpointDBPath(os.Getenv, root)
			if err != nil {
				t.Fatal(err)
			}
			return "the checkpoint store at " + dataPathFact(path) + " could not be opened (" + syscall.ENOTDIR.Error() + ")", ""
		}},
		{"corrupt checkpoint database", true, func(t *testing.T, root string) (string, string) {
			path, err := checkpointDBPath(os.Getenv, root)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(path, []byte("not a sqlite database "+hostileMarker), 0o600); err != nil {
				t.Fatal(err)
			}
			return "the checkpoint store at " + dataPathFact(path) + " could not be opened (file is not a database)", ""
		}},
		{"signing key missing", false, func(t *testing.T, root string) (string, string) {
			keyPath, kid, receipt := history(t, root)
			if err := os.Remove(keyPath); err != nil {
				t.Fatal(err)
			}
			return "signing key file " + dataPathFact(keyPath) + " is missing; a receipt claims kid " + kid + "; " + restore, receipt
		}},
		{"another signing key", false, func(t *testing.T, root string) (string, string) {
			keyPath, kid, receipt := history(t, root)
			if err := os.Remove(keyPath); err != nil {
				t.Fatal(err)
			}
			other, _, err := signing.LoadOrCreateEd25519(keyPath)
			if err != nil {
				t.Fatal(err)
			}
			return "signing key file " + dataPathFact(keyPath) + " has kid " + other.KeyID() + ", but a receipt names kid " + kid + "; " + restore, receipt
		}},
		{"signing folder inside the workspace", false, func(t *testing.T, root string) (string, string) {
			data := os.Getenv("XDG_DATA_HOME")
			keys := filepath.Join(root, "keys")
			for _, dir := range []string{keys, filepath.Join(data, "golem")} {
				if err := os.MkdirAll(dir, 0o700); err != nil {
					t.Fatal(err)
				}
			}
			if err := os.Symlink(keys, filepath.Join(data, "golem", "signing")); err != nil {
				t.Fatal(err)
			}
			keyPath := filepath.Join(data, "golem", "signing", "agent-ed25519.pem")
			return dataPathFact(keyPath) + " resolves inside this workspace; " + insideFix, ""
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			sess := newMountSession(t, &captureCaller{answer: "ok"}, root)
			t.Setenv("XDG_DATA_HOME", filepath.Join(t.TempDir(), "d\x1b[31m"))
			facts, hidden := tc.setup(t, root)
			var out strings.Builder
			_, _ = dispatchSlash(context.Background(), &out, sess, "/allow-write")
			if want := "writes not enabled: " + facts + "\n"; out.String() != want || sess.allowWrite {
				t.Errorf("/allow-write = %q, want %q and no writes", out.String(), want)
			}
			assertNoHostile(t, out.String())
			if hidden != "" && strings.Contains(out.String(), hidden) {
				t.Errorf("/allow-write printed the receipt ID %s", hidden)
			}
			// Startup returns the same producer's error, wrapped as main wraps it.
			store, err := openCheckpointStore(context.Background(), os.Getenv, root)
			if tc.store {
				if store != nil {
					_ = store.Close()
				}
				err = fmt.Errorf("golem: checkpoint store: %w", err)
			} else {
				if err != nil {
					t.Fatal(err)
				}
				_, _, err = buildWriteTools(root, store, os.Getenv, nil)
				_ = store.Close()
			}
			if got, want := fatalText(err, repairFacts{}, consoleStyle{}, false, false), "golem: "+facts+"\n"; got != want {
				t.Errorf("startup = %q, want %q", got, want)
			}
		})
	}
}
