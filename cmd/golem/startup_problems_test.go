package main

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"syscall"
	"testing"

	"github.com/kstruzzieri/go-llm/fingerprint"
	"github.com/kstruzzieri/go-llm/internal/pathguard"
	"github.com/kstruzzieri/go-llm/internal/sqlitedsn"
	"github.com/kstruzzieri/go-llm/internal/sqlitetest"
)

// These cover the ignored-flag problems (#857 PR 3, rows A1-A10): each names
// only the flags the user passed and says what golem does instead.

// problemText is e as headline | consequence | fix.
func problemText(e attentionEntry) string {
	return partsText(e.headline) + " | " + e.consequence + " | " + partsText(e.fix)
}

// entryFlat is an entry as one line of a needs-attention block (flat):
// headline, consequence, then the Fix: line.
func entryFlat(headline, consequence, fix string) string {
	return flat(headline + " " + consequence + " Fix: " + fix)
}

// ignoredFor parses and validates args, normalizes them with run's
// normalizeFlags, and renders the ignored flags under the resolved policy.
func ignoredFor(t *testing.T, args ...string) []string {
	t.Helper()
	f, err := parseFlags(args)
	if err != nil {
		t.Fatalf("parseFlags(%q) = %v", args, err)
	}
	if err := validateFlags(f); err != nil {
		t.Fatalf("validateFlags(%q) = %v", args, err)
	}
	f, ignored, _ := normalizeFlags(f)
	var out []string
	for _, ig := range ignored {
		out = append(out, problemText(ig.problem()))
	}
	profile, _, _ := resolveProfile(f)
	if p := feedbackNoRagProblem(applyProfileGates(f, profile, resolveSandbox(f))); p != nil {
		out = append(out, problemText(*p))
	}
	return out
}

var (
	taskModeArgs     = []string{"-plan", "p.json", "-approve-plan-edits", "-approve-plan-gates"}
	planningModeArgs = []string{"-goal", "fix it"}
)

func withArgs(base []string, extra ...string) []string {
	return append(append([]string(nil), base...), extra...)
}

// Every row's copy, and only the flags the user passed: -plan with -fresh
// names -fresh, never -session.
func TestIgnoredFlagsNameOnlyAsked(t *testing.T) {
	const (
		a7Fix = "name tools with -allow-tool (for example -allow-tool write_file), or run golem interactively with "
	)
	for _, tc := range []struct {
		name string
		args []string
		want []string
	}{
		{"A1 task -fresh", withArgs(taskModeArgs, "-fresh"), []string{
			"-fresh was ignored: task mode keeps no session | Task mode records its work in its proof pack, not a session. | drop -fresh"}},
		{"A1 planning -session", withArgs(planningModeArgs, "-session", "chat"), []string{
			"-session was ignored: planning mode keeps no session | Planning mode records its work in the locked plan, not a session. | drop -session"}},
		{"A2 task -feedback", withArgs(taskModeArgs, "-feedback"), []string{
			"-feedback was ignored: task mode does not rank retrieval | Golem works without feedback ranking. | drop -feedback"}},
		{"A2 planning -feedback -feedback-db", withArgs(planningModeArgs, "-feedback", "-feedback-db", "fb.db"), []string{
			"-feedback was ignored: planning mode does not rank retrieval | Golem works without feedback ranking. | drop -feedback and -feedback-db"}},
		{"A3 task -trace -telemetry", withArgs(taskModeArgs, "-trace", "-telemetry"), []string{
			"-trace and -telemetry were ignored for task mode's work | The trace and telemetry sinks open, but task activity is not recorded there. | drop -trace and -telemetry"}},
		{"A4 task -grounding", withArgs(taskModeArgs, "-grounding"), []string{
			"-grounding was ignored: task mode runs no answer turns | Nothing is checked against retrieved evidence. | drop -grounding"}},
		{"A4 planning -grounding", withArgs(planningModeArgs, "-grounding"), []string{
			"-grounding was ignored: planning mode runs no answer turns | Nothing is checked against retrieved evidence. | drop -grounding"}},
		{"A5 planning -think", withArgs(planningModeArgs, "-think", "high"), []string{
			"-think was ignored: the planner turns thinking off | The plan is written without extended thinking. | drop -think"}},
		{"A5 task -think is not ignored", withArgs(taskModeArgs, "-think", "high"), nil},
		{"A6 task -agent-memory", withArgs(taskModeArgs, "-agent-memory"), []string{
			"-agent-memory was ignored: task mode keeps no memory | Golem works without agent memory. | drop -agent-memory"}},
		{"A6 planning -agent-memory -no-session is one entry", withArgs(planningModeArgs, "-agent-memory", "-no-session"), []string{
			"-agent-memory was ignored: planning mode keeps no memory | Golem works without agent memory. | drop -agent-memory"}},
		{"A7 -allow-exec", []string{"-p", "x", "-allow-exec"}, []string{
			"-allow-exec was ignored: -p cannot ask for approval | Read tools stay mounted; no command tools are. | name tools with -allow-tool (for example -allow-tool start_command), or run golem interactively with -allow-exec"}},
		{"A7 -allow-write", []string{"-p", "x", "-allow-write"}, []string{
			"-allow-write was ignored: -p cannot ask for approval | Read tools stay mounted; no write tools are. | " + a7Fix + "-allow-write"}},
		{"A7 and A8", []string{"-p", "x", "-allow-write", "-allow-exec", "-scratch"}, []string{
			"-allow-write and -allow-exec were ignored: -p cannot ask for approval | Read tools stay mounted; no write or command tools are. | " + a7Fix + "-allow-write and -allow-exec",
			"-scratch was ignored: it needs an interactive -allow-exec | Command output is not kept as scratch artifacts. | run golem interactively with -allow-exec -scratch"}},
		{"A8 with -allow-exec", []string{"-p", "x", "-allow-exec", "-scratch"}, []string{
			"-allow-exec was ignored: -p cannot ask for approval | Read tools stay mounted; no command tools are. | name tools with -allow-tool (for example -allow-tool start_command), or run golem interactively with -allow-exec",
			"-scratch was ignored: it needs an interactive -allow-exec | Command output is not kept as scratch artifacts. | run golem interactively with -allow-exec -scratch"}},
		{"A9 -p", []string{"-p", "x", "-agent-memory"}, []string{
			"-agent-memory was ignored: -p keeps no session | Golem works without agent memory. | run golem interactively with -agent-memory, or drop it"}},
		{"A9 -p -no-session", []string{"-p", "x", "-no-session", "-agent-memory"}, []string{
			"-agent-memory was ignored: -p keeps no session | Golem works without agent memory. | run golem interactively with -agent-memory, or drop it"}},
		{"A9 -no-session", []string{"-no-session", "-agent-memory"}, []string{
			"-agent-memory was ignored: -no-session turns sessions off | Golem works without agent memory. | drop -no-session, or drop -agent-memory"}},
		{"A10 REPL", []string{"-feedback", "-no-rag"}, []string{
			"-feedback was ignored: -no-rag turns off the retrieval it ranks | Golem works without feedback ranking. | drop -feedback"}},
		{"A10 -p -feedback-db", []string{"-p", "x", "-feedback", "-feedback-db", "fb.db", "-no-rag"}, []string{
			"-feedback was ignored: -no-rag turns off the retrieval it ranks | Golem works without feedback ranking. | drop -feedback and -feedback-db"}},
		{"A10 not in task mode, which has A2", withArgs(taskModeArgs, "-feedback", "-no-rag"), []string{
			"-feedback was ignored: task mode does not rank retrieval | Golem works without feedback ranking. | drop -feedback"}},
		{"recorded in row order", withArgs(taskModeArgs, "-agent-memory", "-grounding", "-trace", "-session", "s"), []string{
			"-session was ignored: task mode keeps no session | Task mode records its work in its proof pack, not a session. | drop -session",
			"-trace was ignored for task mode's work | The trace sink opens, but task activity is not recorded there. | drop -trace",
			"-grounding was ignored: task mode runs no answer turns | Nothing is checked against retrieved evidence. | drop -grounding",
			"-agent-memory was ignored: task mode keeps no memory | Golem works without agent memory. | drop -agent-memory"}},
		{"A10 native sandbox", []string{"-sandbox", "seatbelt", "-feedback", "-no-rag"}, []string{
			"-feedback was ignored: -no-rag turns off the retrieval it ranks | Golem works without feedback ranking. | drop -feedback"}},
		{"A10 trusted without auto-index", []string{"-profile", "trusted", "-feedback", "-no-rag", "-no-auto-index"}, []string{
			"-feedback was ignored: -no-rag turns off the retrieval it ranks | Golem works without feedback ranking. | drop -no-rag to rank results when a compatible index is available, or drop -feedback"}},
		{"A9 before A10", []string{"-no-session", "-agent-memory", "-feedback", "-no-rag"}, []string{
			"-agent-memory was ignored: -no-session turns sessions off | Golem works without agent memory. | drop -no-session, or drop -agent-memory",
			"-feedback was ignored: -no-rag turns off the retrieval it ranks | Golem works without feedback ranking. | drop -feedback"}},
		{"task mode alone", taskModeArgs, nil},
		{"planning mode alone", planningModeArgs, nil},
		{"REPL flags that apply", []string{"-trace", "-feedback", "-agent-memory", "-allow-write"}, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := ignoredFor(t, tc.args...)
			if strings.Join(got, "\n") != strings.Join(tc.want, "\n") {
				t.Errorf("ignored for %q =\n%s\nwant\n%s", tc.args, strings.Join(got, "\n"), strings.Join(tc.want, "\n"))
			}
		})
	}

	// The run prints the entry in needs attention, never the old line.
	spacingEnv(t)
	cfg, _ := spacingConfig(t)
	root := t.TempDir()
	_, stderr, _ := runView(t, "", runHooks{}, viewArgs(cfg, root, "-plan", filepath.Join(root, "missing-plan"),
		"-approve-plan-edits", "-approve-plan-gates", "-fresh")...)
	att := flat(attentionOf(stderr))
	want := entryFlat("-fresh was ignored: task mode keeps no session", "Task mode records its work in its proof pack, not a session.", "drop -fresh")
	if !strings.Contains(att, "golem: 1 needs attention 1 "+want) {
		t.Errorf("needs attention lacks %q:\n%s", want, stderr)
	}
	if strings.Contains(stderr, "-session") || strings.Contains(stderr, "task mode: ") {
		t.Errorf("stderr names -session or carries the old line:\n%s", stderr)
	}
}

// Review Focus 5: the A7 consequence names the gated tools both filters
// mounted, else the asked kind that stayed unmounted.
func TestOneShotIgnoredWriteNamesMountedTools(t *testing.T) {
	for _, tc := range []struct {
		name  string
		extra []string
		want  string
	}{
		{"-allow-write with -allow-tool start_command", []string{"-allow-write", "-allow-tool", "start_command"}, entryFlat(
			"-allow-write was ignored: -p cannot ask for approval",
			"Read tools stay mounted, plus the tools named by -allow-tool: start_command, command_status, command_tail.",
			"name tools with -allow-tool (for example -allow-tool write_file), or run golem interactively with -allow-write")},
		{"-allow-exec alone", []string{"-allow-exec"}, entryFlat(
			"-allow-exec was ignored: -p cannot ask for approval",
			"Read tools stay mounted; no command tools are.",
			"name tools with -allow-tool (for example -allow-tool start_command), or run golem interactively with -allow-exec")},
		{"both with -allow-tool write_file", []string{"-allow-write", "-allow-exec", "-allow-tool", "write_file"}, entryFlat(
			"-allow-write and -allow-exec were ignored: -p cannot ask for approval",
			"Read tools stay mounted, plus the tools named by -allow-tool: write_file.",
			"name tools with -allow-tool (for example -allow-tool write_file), or run golem interactively with -allow-write and -allow-exec")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			spacingEnv(t)
			cfg, _ := spacingConfig(t)
			_, stderr, err := runView(t, "", runHooks{}, viewArgs(cfg, t.TempDir(), append([]string{"-p", "say done"}, tc.extra...)...)...)
			if err != nil {
				t.Fatalf("run: %v\n%s", err, stderr)
			}
			if att := flat(attentionOf(stderr)); !strings.Contains(att, "golem: 1 needs attention 1 "+tc.want) {
				t.Errorf("needs attention lacks\n%s\nstderr:\n%s", tc.want, stderr)
			}
			if strings.Contains(stderr, "one-shot:") {
				t.Errorf("stderr carries the old line:\n%s", stderr)
			}
		})
	}
}

// A9's repair fits the mode: -p never says drop -no-session, which would not
// give it a session.
func TestAgentMemoryIgnoredRepairFitsMode(t *testing.T) {
	for _, tc := range []struct {
		name  string
		extra []string
		want  string
	}{
		{"-p -no-session", []string{"-p", "say done", "-agent-memory"}, entryFlat(
			"-agent-memory was ignored: -p keeps no session", "Golem works without agent memory.",
			"run golem interactively with -agent-memory, or drop it")},
		{"REPL -no-session", []string{"-agent-memory"}, entryFlat(
			"-agent-memory was ignored: -no-session turns sessions off", "Golem works without agent memory.",
			"drop -no-session, or drop -agent-memory")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			spacingEnv(t)
			cfg, _ := spacingConfig(t)
			// viewArgs passes -no-session.
			_, stderr, err := runView(t, "", runHooks{}, viewArgs(cfg, t.TempDir(), tc.extra...)...)
			if err != nil {
				t.Fatalf("run: %v\n%s", err, stderr)
			}
			att := flat(attentionOf(stderr))
			if !strings.Contains(att, tc.want) || strings.Count(att, "-agent-memory was ignored") != 1 {
				t.Errorf("needs attention lacks exactly one\n%s\nstderr:\n%s", tc.want, stderr)
			}
			if strings.Contains(stderr, "requires a session") {
				t.Errorf("stderr carries the old line:\n%s", stderr)
			}
			if tc.extra[0] == "-p" && strings.Contains(flat(stderr), "drop -no-session") {
				t.Errorf("-p repair says drop -no-session:\n%s", stderr)
			}
		})
	}
}

// A6: planning mode drops -agent-memory (silently before #857).
func TestGoalModeAgentMemoryIgnored(t *testing.T) {
	spacingEnv(t)
	cfg, _ := spacingConfig(t)
	_, stderr, _ := runView(t, "", runHooks{}, viewArgs(cfg, t.TempDir(), "-goal", "fix it", "-approve-plan-lock", "-agent-memory")...)
	want := entryFlat("-agent-memory was ignored: planning mode keeps no memory", "Golem works without agent memory.", "drop -agent-memory")
	if att := flat(attentionOf(stderr)); !strings.Contains(att, "golem: 1 needs attention 1 "+want) {
		t.Errorf("needs attention lacks\n%s\nstderr:\n%s", want, stderr)
	}
}

// A10: -feedback with -no-rag (silent before #857), REPL and -p; with
// -feedback-db the repair names both flags.
func TestFeedbackNoRagIgnored(t *testing.T) {
	const head = "-feedback was ignored: -no-rag turns off the retrieval it ranks"
	const cons = "Golem works without feedback ranking."
	for _, tc := range []struct {
		name  string
		extra func(t *testing.T) []string
		want  string
	}{
		{"REPL", func(*testing.T) []string { return []string{"-feedback"} },
			entryFlat(head, cons, "drop -feedback")},
		{"-p", func(*testing.T) []string { return []string{"-p", "say done", "-feedback"} },
			entryFlat(head, cons, "drop -feedback")},
		{"trusted -p", func(*testing.T) []string { return []string{"-profile", "trusted", "-p", "say done", "-feedback"} },
			entryFlat(head, cons, "drop -no-rag to rank results when a compatible index is available, or drop -feedback")},
		{"REPL -feedback-db", func(t *testing.T) []string {
			return []string{"-feedback", "-feedback-db", filepath.Join(t.TempDir(), "fb.db")}
		}, entryFlat(head, cons, "drop -feedback and -feedback-db")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			spacingEnv(t)
			cfg, _ := spacingConfig(t)
			// viewArgs passes -no-rag.
			_, stderr, err := runView(t, "", runHooks{}, viewArgs(cfg, t.TempDir(), tc.extra(t)...)...)
			if err != nil {
				t.Fatalf("run: %v\n%s", err, stderr)
			}
			if att := flat(attentionOf(stderr)); !strings.Contains(att, " 1 needs attention") || !strings.Contains(att, tc.want) {
				t.Errorf("needs attention lacks\n%s\nstderr:\n%s", tc.want, stderr)
			}
		})
	}
}

// A3's wording names each asked sink and the mode's activity.
func TestTaskTraceIgnoredWording(t *testing.T) {
	for _, tc := range []struct {
		args []string
		want string
	}{
		{withArgs(taskModeArgs, "-trace"), "-trace was ignored for task mode's work | The trace sink opens, but task activity is not recorded there. | drop -trace"},
		{withArgs(taskModeArgs, "-telemetry"), "-telemetry was ignored for task mode's work | The telemetry sink opens, but task activity is not recorded there. | drop -telemetry"},
		{withArgs(taskModeArgs, "-trace", "-telemetry"), "-trace and -telemetry were ignored for task mode's work | The trace and telemetry sinks open, but task activity is not recorded there. | drop -trace and -telemetry"},
		{withArgs(planningModeArgs, "-trace"), "-trace was ignored for planning mode's work | The trace sink opens, but planning activity is not recorded there. | drop -trace"},
	} {
		if got := ignoredFor(t, tc.args...); len(got) != 1 || got[0] != tc.want {
			t.Errorf("ignored for %q = %q, want [%q]", tc.args, got, tc.want)
		}
	}

	spacingEnv(t)
	cfg, _ := spacingConfig(t)
	root := t.TempDir()
	_, stderr, _ := runView(t, "", runHooks{}, viewArgs(cfg, root, "-plan", filepath.Join(root, "missing-plan"),
		"-approve-plan-edits", "-approve-plan-gates", "-trace")...)
	want := entryFlat("-trace was ignored for task mode's work", "The trace sink opens, but task activity is not recorded there.", "drop -trace")
	if att := flat(attentionOf(stderr)); !strings.Contains(att, "golem: 1 needs attention 1 "+want) {
		t.Errorf("needs attention lacks\n%s\nstderr:\n%s", want, stderr)
	}
	if strings.Contains(stderr, "not wired for") || strings.Contains(stderr, "-telemetry") {
		t.Errorf("stderr carries the old line or names -telemetry:\n%s", stderr)
	}
}

// -p -allow-write: stderr has the entry and no old line; stdout is Task 0's
// pin (TestMachineBytes857c_OneShotAllowWriteStdout), byte for byte.
func TestIgnoredFlagsHeadlessStderr(t *testing.T) {
	m := newMock857(t, "agent-model")
	cfg := cfg857(t, prov857("local", m.URL), model857("agent", "agent-model", "local", full857), `"agent":"agent"`)
	dir := t.TempDir()
	in, err := os.Open(os.DevNull)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = in.Close() }()
	out, errOut := filepath.Join(dir, "stdout"), filepath.Join(dir, "stderr")
	files := make([]*os.File, 2)
	for i, p := range []string{out, errOut} {
		if files[i], err = os.Create(p); err != nil {
			t.Fatal(err)
		}
		defer func(f *os.File) { _ = f.Close() }(files[i])
	}
	exit := runGolemMainFiles(t, in, files[0], files[1], nil, headless857(t, cfg, "-no-cap-probe", "-allow-write", "-output-format", "json")...)
	stdout, _ := os.ReadFile(out)
	stderr, _ := os.ReadFile(errOut)
	if exit != 0 || m.turns.Load() != 1 {
		t.Fatalf("exit = %d, turns = %d; want 0, 1\nstderr:\n%s", exit, m.turns.Load(), stderr)
	}
	const pin = `{"schema":"golem.result.v1","status":"completed","answer":"done","stopReason":"completed","model":"local/agent-model","error":null,"grounding":null}` + "\n"
	if got := string(normalize857(stdout, m.subs())); got != pin {
		t.Errorf("stdout =\n%q\nwant\n%q", got, pin)
	}
	want := entryFlat("-allow-write was ignored: -p cannot ask for approval", "Read tools stay mounted; no write tools are.",
		"name tools with -allow-tool (for example -allow-tool write_file), or run golem interactively with -allow-write")
	if att := flat(attentionOf(string(stderr))); !strings.Contains(att, "golem: 1 needs attention 1 "+want) {
		t.Errorf("needs attention lacks\n%s\nstderr:\n%s", want, stderr)
	}
	if strings.Contains(string(stderr), "warning: one-shot:") {
		t.Errorf("stderr carries the old line:\n%s", stderr)
	}
}

// These cover the store problems (#857 PR 3, rows B1-B11): a failed local
// store is one entry with a working repair, grouped only with failures that
// share its resource and its repair, and no raw error reaches the line.

// storeArgs is a trusted REPL run with sessions, memory, agent memory,
// feedback and retrieval on (no index, so the auto index only resolves its
// path) and the capability store opened; extra flags follow.
func storeArgs(cfg, root string, extra ...string) []string {
	return dropFlags(viewArgs(cfg, root, append([]string{"-profile", "trusted", "-agent-memory", "-feedback"}, extra...)...),
		"-no-session", "-no-memory", "-no-cap-probe", "-no-rag")
}

// storeHooks runs past the transition with no auto-index job and recipes
// from an empty folder, so no recipe problem depends on the test's HOME.
func storeHooks(t *testing.T) runHooks {
	dir := t.TempDir()
	return runHooks{startAutoIndex: noHooks.startAutoIndex, afterSessionReady: func(s *replSession) error {
		s.commandsDir = dir
		return nil
	}}
}

// noRawStoreLines fails when stderr carries an old store line or a raw
// data-directory or path-guard error.
func noRawStoreLines(t *testing.T, stderr string) {
	t.Helper()
	for _, old := range []string{"disabled:", "cannot locate", "pathguard:", "fingerprint cache", "degraded to in-memory"} {
		if strings.Contains(stderr, old) {
			t.Errorf("stderr carries %q:\n%s", old, stderr)
		}
	}
}

// B1: with no data directory every store that tried is one entry, the
// capability store a sentence in it, never a member that is "off".
func TestNoDataDirOneEntry(t *testing.T) {
	for _, verbose := range []bool{false, true} {
		t.Run(fmt.Sprintf("v=%t", verbose), func(t *testing.T) {
			spacingEnv(t)
			t.Setenv("HOME", "")
			t.Setenv("XDG_DATA_HOME", "")
			cfg, _ := spacingConfig(t)
			args := storeArgs(cfg, t.TempDir())
			if verbose {
				args = append(args, "-v")
			}
			_, stderr, err := runView(t, "", storeHooks(t), args...)
			if err != nil {
				t.Fatalf("run: %v\n%s", err, stderr)
			}
			want := flat("1  golem could not find its data directory " +
				"Off: saved sessions, memory, agent memory, behavioral feedback, the automatic workspace index and /edit drafts. " +
				"Capability check results last for this run only. Golem works without them. " +
				"Fix: set HOME or XDG_DATA_HOME to an absolute path, then restart golem")
			if got := flat(attentionOf(stderr)); !strings.HasPrefix(got, flat("── 1 needs attention")) || !strings.Contains(got, want) {
				t.Errorf("needs attention:\n%s\nwant the entry\n%s", attentionOf(stderr), want)
			}
			if strings.Contains(stderr, "Detail:") {
				t.Errorf("a data-directory entry has a detail:\n%s", stderr)
			}
			noRawStoreLines(t, stderr)
		})
	}
}

// B2b, a symlinked folder: when a folder between the golem folder and the
// store file resolves inside the workspace, that folder is what to move.
func TestSymlinkedStoreFolderIsNamed(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	data := t.TempDir()
	getenv := func(k string) string {
		if k == "XDG_DATA_HOME" {
			return data
		}
		return ""
	}
	dir := filepath.Join(data, "golem")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(root, "hist"), 0o700); err != nil {
		t.Fatal(err)
	}
	folder := filepath.Join(dir, "history")
	if err := os.Symlink(filepath.Join(root, "hist"), folder); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	file := filepath.Join(folder, "ws")
	guard := validatePathOutsideWorkspace(file, root)
	if !errors.Is(guard, pathguard.ErrInsideRoot) {
		t.Fatalf("fixture: %v, want the file inside the workspace", guard)
	}
	want := storeIssue{feature: featureHistory, cause: storeFileInside, resource: folder}
	if got := storeIssueFor(getenv, root, featureHistory, file, guard); got != want {
		t.Fatalf("storeIssueFor = %+v, want %+v", got, want)
	}
}

// B2b: a store file that resolves inside the workspace, while the data
// directory does not, is that store's own entry, never the data-directory
// group.
func TestSymlinkedStoreFileIsItsOwnEntry(t *testing.T) {
	spacingEnv(t)
	cfg, _ := spacingConfig(t)
	root := t.TempDir()
	target := filepath.Join(root, "sessions-here.db")
	if err := os.WriteFile(target, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(os.Getenv("XDG_DATA_HOME"), "golem")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "sessions.db")
	if err := os.Symlink(target, link); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	_, stderr, err := runView(t, "", storeHooks(t), dropFlags(viewArgs(cfg, root, "-input-ceiling", "4096"), "-no-session", "-no-memory")...)
	if err != nil {
		t.Fatalf("run: %v\n%s", err, stderr)
	}
	want := entryFlat("1  saved sessions are off: "+link+" resolves inside this workspace", "Golem works; this session is not saved.",
		"move "+link+" outside the workspace, then restart golem")
	if got := flat(attentionOf(stderr)); !strings.HasPrefix(got, flat("── 1 needs attention")) || !strings.Contains(got, want) {
		t.Errorf("needs attention:\n%s\nwant\n%s", attentionOf(stderr), want)
	}
	if strings.Contains(stderr, "data directory is inside") {
		t.Errorf("one store file joined the data-directory group:\n%s", stderr)
	}
	noRawStoreLines(t, stderr)
}

// B5: a memories.db that is not a database fails both features that share
// it, in one entry naming both.
func TestMemoriesDBOneEntryBothFeatures(t *testing.T) {
	spacingEnv(t)
	cfg, _ := spacingConfig(t)
	dir := filepath.Join(os.Getenv("XDG_DATA_HOME"), "golem")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	db := filepath.Join(dir, "memories.db")
	if err := os.WriteFile(db, []byte(strings.Repeat("not a database ", 512)), 0o600); err != nil {
		t.Fatal(err)
	}
	_, stderr, err := runView(t, "", storeHooks(t), dropFlags(viewArgs(cfg, t.TempDir(), "-agent-memory", "-input-ceiling", "4096", "-v"), "-no-session", "-no-memory")...)
	if err != nil {
		t.Fatalf("run: %v\n%s", err, stderr)
	}
	block := attentionOf(stderr)
	if !strings.HasPrefix(block, "── 1 needs attention") || !strings.Contains(flat(block), flat("1  memory and agent memory are off: "+db)) ||
		!strings.Contains(flat(block), flat("/remember and memory_search are unavailable. Golem works without agent memory. Fix: check that "+dir+" is writable, then restart golem")) {
		t.Errorf("needs attention:\n%s", stderr)
	}
	// A SQLite failure has no safe text: no Detail line, even under -v.
	if strings.Contains(block, "Detail:") {
		t.Errorf("a SQLite failure has a detail:\n%s", block)
	}
	noRawStoreLines(t, stderr)
}

// Every cause's rendered copy, and the standalone MCP-pins and capability
// entries (B9-B11): headline, reason, consequence and Fix exactly. A data
// directory entry says "it" or "them" by the feature noun's number.
func TestStoreEntryCopy(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home) // only the rows built from home are shortened to ~
	t.Setenv("USERPROFILE", home)
	const (
		dir  = "/d/golem"
		mem  = dir + "/memories.db"
		keys = mem + ".keys"
		sess = dir + "/sessions.db"
		fb   = "/f/feedback.db"
		fp   = dir + "/fingerprints.db"
		ws   = "/w/.local/share/golem"
	)
	is := func(f storeFeature, c storeCause, resource string) storeIssue {
		return storeIssue{feature: f, cause: c, resource: resource}
	}
	const (
		noDir     = "golem could not find its data directory"
		noDirFix  = "set HOME or XDG_DATA_HOME to an absolute path, then restart golem"
		inside    = "golem's data directory is inside this workspace: " + ws
		insideFix = "run golem from a project folder, or set XDG_DATA_HOME to a folder outside it, then restart golem"
		memOff    = "/remember and memory_search are unavailable."
		writable  = "check that " + dir + " is writable, then restart golem"
	)
	for _, tc := range []struct {
		name                               string
		g                                  []storeIssue
		headline, reason, consequence, fix string
	}{
		{"open", []storeIssue{is(featureMemory, storeOpen, mem)},
			"memory is off: " + mem + " could not be opened", "", memOff, writable},
		{"open, sessions", []storeIssue{is(featureSessions, storeOpen, sess)},
			"saved sessions are off: " + sess + " could not be opened", "", "Golem works; this session is not saved.",
			"check that " + dir + " is writable, or pass -no-session"},
		{"open, feedback", []storeIssue{is(featureFeedback, storeOpen, fb)},
			"behavioral feedback is off: " + fb + " could not be opened", "", "Golem works without feedback ranking.",
			"check " + fb + ", or drop -feedback"},
		{"no data directory, one singular", []storeIssue{is(featureMemory, storeNoDataDir, "")},
			noDir, "Off: memory.", "Golem works without it.", noDirFix},
		{"no data directory, one plural", []storeIssue{is(featureSessions, storeNoDataDir, "")},
			noDir, "Off: saved sessions.", "Golem works without them.", noDirFix},
		{"no data directory, several", []storeIssue{is(featureCapMemoryOnly, storeNoDataDir, ""), is(featureFeedback, storeNoDataDir, ""), is(featureMemory, storeNoDataDir, "")},
			noDir, "Off: memory and behavioral feedback. Capability check results last for this run only.", "Golem works without them.", noDirFix},
		{"no data directory, capability store only", []storeIssue{is(featureCapDisabled, storeNoDataDir, "")},
			noDir, "Capability checks are not saved; golem relies on declared capabilities.", "Golem works.", noDirFix},
		{"data directory inside, /edit drafts", []storeIssue{is(featureEditDrafts, storeDataDirInside, ws)},
			inside, "Off: /edit drafts.", "Golem works without them.", insideFix},
		{"data directory inside, MCP server pins", []storeIssue{is(featureMCPPins, storeDataDirInside, ws)},
			inside, "Off: MCP server pins.", "Golem works without them.", insideFix},
		{"data directory inside, goal history", []storeIssue{is(featureHistory, storeDataDirInside, ws)},
			inside, "Off: saved goal history.", "Golem works without it.", insideFix},
		{"read", []storeIssue{is(featureHistory, storeRead, dir+"/history/ws")},
			"saved goal history is off: " + dir + "/history/ws could not be read", "", "Arrow-key recall keeps this session's goals only.",
			"check " + dir + "/history/ws, then restart golem"},
		{"load", []storeIssue{is(featureSessions, storeLoad, sess)},
			"saved sessions are off: the saved session in " + sess + " could not be read", "", "Golem works; this session is not saved.",
			"pass -fresh to start a new session (the saved one is kept), or pass -no-session"},
		{"file inside", []storeIssue{is(featureSessions, storeFileInside, sess)},
			"saved sessions are off: " + sess + " resolves inside this workspace", "", "Golem works; this session is not saved.",
			"move " + sess + " outside the workspace, then restart golem"},
		{"schema", []storeIssue{is(featureMemory, storeSchema, mem), is(featureAgentMemory, storeSchema, mem)},
			"memory and agent memory are off: " + mem + " opened, but its schema could not be updated", "",
			memOff + " Golem works without agent memory.", writable},
		{"secure", []storeIssue{is(featureMemory, storeSecure, mem)},
			"memory is off: " + mem + " opened, but its permissions could not be secured", "", memOff, writable},
		{"keys", []storeIssue{is(featureAgentMemory, storeKeys, keys)},
			"agent memory is off: its signing keys in " + keys + " could not be opened", "", "Golem works without agent memory.",
			"check " + keys + ", then restart golem"},
		{"keys create", []storeIssue{is(featureAgentMemory, storeKeysCreate, keys)},
			"agent memory is off: its signing keys in " + keys + " could not be created", "", "Golem works without agent memory.",
			"check " + keys + ", then restart golem"},
		{"keys in the legacy folder", []storeIssue{{feature: featureAgentMemory, cause: storeKeysLegacy, resource: keys, dest: "/r/my memories.db.keys"}},
			"agent memory is off: its signing keys are still in " + keys, "", "Golem works without agent memory.",
			"move " + keys + " to /r/my memories.db.keys, then restart golem"},
		{"keys in the legacy folder, under home", []storeIssue{{feature: featureAgentMemory, cause: storeKeysLegacy,
			resource: filepath.Join(home, "g", "m.db.keys"), dest: filepath.Join(home, "t", "m.db.keys")}},
			"agent memory is off: its signing keys are still in ~/g/m.db.keys", "", "Golem works without agent memory.",
			"move ~/g/m.db.keys to ~/t/m.db.keys, then restart golem"},
		{"flag unusable", []storeIssue{{feature: featureFeedback, cause: storeFlagUnusable, explicit: true}},
			"behavioral feedback is off: -feedback-db could not be used", "", "Golem works without feedback ranking.",
			"check -feedback-db, or drop -feedback and -feedback-db"},
		{"flag inside", []storeIssue{is(featureFeedback, storeFlagInside, "")},
			"-feedback-db must name a file outside the workspace", "", "Golem works without feedback ranking.",
			"point -feedback-db at a file outside the workspace"},
		{"MCP server pins", []storeIssue{is(featureMCPPins, storeOpen, "")},
			"MCP server pins are off: the pin store could not be opened", "", "Golem works without MCP servers.",
			"check -root and the user data directory (golem/mcp-pins, including connection-hmac.pem), then restart golem"},
		{"B9 memory-only", []storeIssue{is(featureCapMemoryOnly, storeOpen, fp)},
			"capability check results last for this run only: " + fp + " could not be opened", "", "Check results are not kept after this run.", writable},
		{"B10 disabled", []storeIssue{is(featureCapDisabled, storeOpen, fp)},
			"capability checks are not saved: " + fp + " could not be opened", "", "Golem relies on declared capabilities.", writable},
		{"B11 prune", []storeIssue{is(featureCapPrune, storeOpen, fp)},
			"the capability store " + fp + " could not be pruned and may be damaged", "", "Golem keeps using it.",
			"if checks misbehave, move " + fp + " aside; golem starts a new store"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := storeEntry(tc.g)
			got := []string{partsText(e.headline), partsText(e.reason), e.consequence, partsText(e.fix)}
			if want := []string{tc.headline, tc.reason, tc.consequence, tc.fix}; !slices.Equal(got, want) {
				t.Errorf("entry\n got %q\nwant %q", got, want)
			}
		})
	}
}

// Following the drop instruction should disable feedback and leave a valid
// command, both with the default database and with an explicit value.
func TestFeedbackStoreDropRepair(t *testing.T) {
	root := t.TempDir()
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	failOpen := func(context.Context, string, sqlitedsn.Target, string, func(string)) (*feedbackService, error) {
		return nil, fs.ErrPermission
	}
	for _, db := range []string{"", ":memory:", filepath.Join(t.TempDir(), "feedback.db")} {
		args := []string{"-v", "-feedback"}
		if db != "" {
			args = append(args, "-feedback-db="+db)
		}
		_, issue := openConfiguredFeedback(t.Context(), true, root, db, os.Getenv, nil, failOpen)
		fix := partsText(storeEntry([]storeIssue{issue}).fix)
		_, drop, ok := strings.Cut(fix, ", or drop ")
		if !ok {
			t.Fatalf("missing drop instruction in %q", fix)
		}
		flagsToDrop := strings.Split(drop, " and ")
		repaired := slices.DeleteFunc(args, func(arg string) bool {
			flagName, _, _ := strings.Cut(arg, "=")
			return slices.Contains(flagsToDrop, flagName)
		})
		f, err := parseFlags(repaired)
		if err != nil {
			t.Fatal(err)
		}
		if err := validateFlags(f); err != nil || f.feedback || f.feedbackDB != "" || !f.verbose {
			t.Errorf("database %q, repair %q leaves %q: %v", db, drop, repaired, err)
		}
	}
}

// Two features that fail on one file but repair differently are two
// entries, each with its own Fix: -feedback-db naming memory's file.
func TestSharedFileDifferentRepairsSeparate(t *testing.T) {
	spacingEnv(t)
	cfg, _ := spacingConfig(t)
	dir := filepath.Join(os.Getenv("XDG_DATA_HOME"), "golem")
	db := filepath.Join(dir, "memories.db")
	if err := os.MkdirAll(db, 0o700); err != nil { // a folder: neither store opens it
		t.Fatal(err)
	}
	_, stderr, err := runView(t, "", storeHooks(t), storeArgs(cfg, t.TempDir(), "-feedback-db", db, "-input-ceiling", "4096")...)
	if err != nil {
		t.Fatalf("run: %v\n%s", err, stderr)
	}
	block := flat(attentionOf(stderr))
	// -feedback-db's entry names the file its value resolves to (X1).
	shown := resolvedDisk(t, db, sqlitedsn.Options{Form: sqlitedsn.Lexical, Policy: sqlitedsn.ReadWrite})
	for _, want := range []string{
		flat("── 2 need attention"),
		entryFlat("1  behavioral feedback is off: "+shown+" could not be opened", "Golem works without feedback ranking.",
			"check "+shown+", or drop -feedback and -feedback-db"),
		entryFlat("2  memory and agent memory are off: "+db+" could not be opened",
			"/remember and memory_search are unavailable. Golem works without agent memory.", "check that "+dir+" is writable, then restart golem"),
	} {
		if !strings.Contains(block, want) {
			t.Errorf("needs attention lacks %q:\n%s", want, stderr)
		}
	}
	noRawStoreLines(t, stderr)
}

// A group's later members join it in its first member's slot across a
// problem recorded between them (the capability store, then -think ignored,
// then the other stores); /status numbers the entries the same.
func TestStoreGroupKeepsSlotAcrossGap(t *testing.T) {
	spacingEnv(t)
	t.Setenv("HOME", "")
	t.Setenv("XDG_DATA_HOME", "")
	m := newMock857(t, "agent-model")
	cfg := cfg857(t, prov857("local", m.URL),
		`"agent":{"name":"agent-model","provider":"local","type":"dense","think_mode":"none","context_window":32768,"capabilities":`+full857+`}`, `"agent":"agent"`)
	stdout, stderr, err := runView(t, "/status\n", storeHooks(t), storeArgs(cfg, t.TempDir(), "-think", "high")...)
	if err != nil {
		t.Fatalf("run: %v\n%s", err, stderr)
	}
	group := flat("1  golem could not find its data directory " +
		"Off: saved sessions, memory, agent memory, behavioral feedback, the automatic workspace index and /edit drafts. " +
		"Capability check results last for this run only. Golem works without them. " +
		"Fix: set HOME or XDG_DATA_HOME to an absolute path, then restart golem")
	think := flat("2  " + thinkProblem)
	for name, block := range map[string]string{"startup": attentionOf(stderr), "/status": attentionOf(stdout)} {
		got := flat(block)
		if !strings.HasPrefix(got, flat("── 2 need attention")) || !strings.Contains(got, group) || !strings.Contains(got, think) {
			t.Errorf("%s:\n%s\nwant\n%s\n%s", name, block, group, think)
		}
	}
	numbered := regexp.MustCompile(`(?m)^\d+ +\S.*$`)
	if startup, status := numbered.FindAllString(attentionOf(stderr), -1), numbered.FindAllString(attentionOf(stdout), -1); !slices.Equal(startup, status) {
		t.Errorf("/status numbers the problems differently:\nstartup: %q\n/status: %q", startup, status)
	}
	noRawStoreLines(t, stderr)
}

// B4: an invalid -session value is its own problem, the value escaped; the
// repair keeps the session flag's purpose (-fresh), never "drop -session".
func TestInvalidSessionIDProblem(t *testing.T) {
	spacingEnv(t)
	cfg, _ := spacingConfig(t)
	_, stderr, err := runView(t, "", storeHooks(t), dropFlags(viewArgs(cfg, t.TempDir(), "-session", "bad\u202eid"), "-no-session")...)
	if err != nil {
		t.Fatalf("run: %v\n%s", err, stderr)
	}
	want := entryFlat(`1  -session "bad\u202eid" is not a valid session id`, "Golem works; this session is not saved.",
		"fix the -session value (a printed id, or a name using A-Z a-z 0-9 . _ -), or replace -session <id> with -fresh for a new session")
	if got := flat(attentionOf(stderr)); !strings.HasPrefix(got, flat("── 1 needs attention")) || !strings.Contains(got, want) {
		t.Errorf("needs attention:\n%s\nwant\n%s", attentionOf(stderr), want)
	}
	if strings.Contains(stderr, "\u202e") || strings.Contains(stderr, "drop -session") || strings.Contains(stderr, "invalid -session") {
		t.Errorf("a raw value, the old line or a drop repair printed:\n%s", stderr)
	}
}

// B7: working notes point at the saved-sessions problem, which is now an
// entry above them, not a stderr line.
func TestWorkingNotesPointsAtSession(t *testing.T) {
	spacingEnv(t)
	brokenSessionStore(t)
	cfg, _ := spacingConfig(t)
	_, stderr, err := runView(t, "", storeHooks(t), dropFlags(viewArgs(cfg, t.TempDir(), "-agent-memory", "-input-ceiling", "4096"), "-no-session", "-no-memory")...)
	if err != nil {
		t.Fatalf("run: %v\n%s", err, stderr)
	}
	session := filepath.Join(os.Getenv("XDG_DATA_HOME"), "golem", "sessions.db")
	block := flat(attentionOf(stderr))
	for _, want := range []string{
		"── 2 need attention",
		entryFlat("1  saved sessions are off: "+session+" could not be opened", "Golem works; this session is not saved.",
			"check that "+filepath.Dir(session)+" is writable, or pass -no-session"),
		entryFlat("2  "+notesProblem, "Golem works without working notes.", "fix the saved-sessions problem above, or drop -agent-memory"),
	} {
		if !strings.Contains(block, flat(want)) {
			t.Errorf("needs attention lacks %q:\n%s", want, stderr)
		}
	}
	noRawStoreLines(t, stderr)
}

// K2: a store failure's Detail is the OS file error only (op, path, errno
// words), shown under -v and in /status, never by default.
func TestStoreDetailIsPathErrorOnly(t *testing.T) {
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("the failure is injected with Unix directory permissions, which root ignores")
	}
	spacingEnv(t)
	cfg, _ := spacingConfig(t)
	dir := filepath.Join(os.Getenv("XDG_DATA_HOME"), "golem")
	if err := os.MkdirAll(dir, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })
	session := filepath.Join(dir, "sessions.db")
	// The OS error names the file SQLite opens: the resolved path.
	disk, err := filepath.EvalSymlinks(dir)
	if err != nil {
		t.Fatal(err)
	}
	detail := flat("Detail: open " + filepath.Join(disk, "sessions.db") + ": permission denied")
	args := dropFlags(viewArgs(cfg, t.TempDir(), "-input-ceiling", "4096"), "-no-session")
	for _, tc := range []struct {
		name       string
		extra      []string
		input      string
		wantDetail bool
	}{
		{"default", nil, "", false},
		{"-v", []string{"-v"}, "", true},
		{"/status", nil, "/status\n", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stdout, stderr, err := runView(t, tc.input, storeHooks(t), append(slices.Clone(args), tc.extra...)...)
			if err != nil {
				t.Fatalf("run: %v\n%s", err, stderr)
			}
			startup := flat(attentionOf(stderr))
			if !strings.Contains(startup, flat("1  saved sessions are off: "+session+" could not be opened")) {
				t.Fatalf("no session entry:\n%s", stderr)
			}
			got := startup
			if tc.input != "" {
				got = flat(attentionOf(stdout))
			}
			if strings.Contains(got, detail) != tc.wantDetail || strings.Contains(startup, "Detail:") != (tc.wantDetail && tc.input == "") {
				t.Errorf("Detail %q shown = %t, want %t\nstderr:\n%s\nstdout:\n%s", detail, strings.Contains(got, detail), tc.wantDetail, stderr, stdout)
			}
			noRawStoreLines(t, stderr)
		})
	}
}

// B9-B11: each capability-store disposition says its consequence once, in
// its own entry, through run and through golem models.
func TestCapStoreDispositions(t *testing.T) {
	path := filepath.Join(t.TempDir(), "data", "golem", "fingerprints.db")
	getenv := func(k string) string {
		if k == "XDG_DATA_HOME" {
			return filepath.Dir(filepath.Dir(path))
		}
		return ""
	}
	denied := &fs.PathError{Op: "open", Path: path, Err: syscall.EACCES}
	dir := filepath.Dir(path)
	for _, tc := range []struct {
		name   string
		status fingerprint.StoreStatus
		cause  error
		issue  storeIssue
		want   string
	}{
		{"memory-only", fingerprint.StoreMemoryOnly, denied,
			storeIssue{feature: featureCapMemoryOnly, cause: storeOpen, resource: path, detail: "open " + path + ": permission denied"},
			entryFlat("capability check results last for this run only: "+path+" could not be opened", "Check results are not kept after this run.",
				"check that "+dir+" is writable, then restart golem")},
		{"disabled", fingerprint.StoreDisabled, denied,
			storeIssue{feature: featureCapDisabled, cause: storeOpen, resource: path, detail: "open " + path + ": permission denied"},
			entryFlat("capability checks are not saved: "+path+" could not be opened", "Golem relies on declared capabilities.",
				"check that "+dir+" is writable, then restart golem")},
		{"prune-only", fingerprint.StoreFile, errors.New("database disk image is malformed"),
			storeIssue{feature: featureCapPrune, cause: storeOpen, resource: path},
			entryFlat("the capability store "+path+" could not be pruned and may be damaged", "Golem keeps using it.",
				"if checks misbehave, move "+path+" aside; golem starts a new store")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			si := capStoreOutcome(tc.status, tc.cause, getenv, t.TempDir())
			e := storeEntry([]storeIssue{si})
			if got := entryFlat(partsText(e.headline), e.consequence, partsText(e.fix)); si != tc.issue || got != tc.want {
				t.Errorf("issue %+v, entry %q; want %+v, %q", si, got, tc.issue, tc.want)
			}
			if e.detail != tc.issue.detail {
				t.Errorf("detail = %q, want %q", e.detail, tc.issue.detail)
			}
			if strings.Contains(partsText(e.reason)+e.consequence+partsText(e.headline), " off") {
				t.Errorf("the capability store is never off: %+v", e)
			}
		})
	}
	if si := capStoreOutcome(fingerprint.StoreFile, nil, getenv, t.TempDir()); si != (storeIssue{}) {
		t.Errorf("a healthy store = %+v; want no issue", si)
	}

	t.Run("run, memory-only", func(t *testing.T) {
		spacingEnv(t)
		cfg, _ := spacingConfig(t)
		data := filepath.Join(t.TempDir(), "file")
		if err := os.WriteFile(data, nil, 0o600); err != nil {
			t.Fatal(err)
		}
		t.Setenv("XDG_DATA_HOME", data)
		_, stderr, err := runView(t, "", storeHooks(t), viewArgs(cfg, t.TempDir())...)
		if err != nil {
			t.Fatalf("run: %v\n%s", err, stderr)
		}
		fp := filepath.Join(data, "golem", "fingerprints.db")
		want := entryFlat("1  capability check results last for this run only: "+fp+" could not be opened", "Check results are not kept after this run.",
			"check that "+filepath.Dir(fp)+" is writable, then restart golem")
		if got := flat(attentionOf(stderr)); !strings.HasPrefix(got, flat("── 1 needs attention")) || !strings.Contains(got, want) {
			t.Errorf("needs attention:\n%s\nwant\n%s", attentionOf(stderr), want)
		}
		noRawStoreLines(t, stderr)
	})

	// A headless run has no session to restart: the same repair says to
	// run again.
	t.Run("-p, memory-only", func(t *testing.T) {
		spacingEnv(t)
		cfg, _ := spacingConfig(t)
		data := filepath.Join(t.TempDir(), "file")
		if err := os.WriteFile(data, nil, 0o600); err != nil {
			t.Fatal(err)
		}
		t.Setenv("XDG_DATA_HOME", data)
		_, stderr, _ := runView(t, "", storeHooks(t), viewArgs(cfg, t.TempDir(), "-p", "hi")...)
		fp := filepath.Join(data, "golem", "fingerprints.db")
		want := flat("golem: 1 needs attention 1  capability check results last for this run only: " + fp + " could not be opened " +
			"Check results are not kept after this run. Fix: check that " + filepath.Dir(fp) + " is writable, then run again")
		if got := flat(attentionOf(stderr)); !strings.HasPrefix(got, want) || strings.Contains(stderr, "restart golem") {
			t.Errorf("needs attention:\n%s\nwant\n%s", attentionOf(stderr), want)
		}
	})

	t.Run("golem models", func(t *testing.T) {
		srv := newMCServer(t)
		srv.ids = []string{"mystery"}
		for _, tc := range []struct {
			name string
			si   storeIssue
			want string
		}{
			{"memory-only", storeIssue{feature: featureCapMemoryOnly, cause: storeOpen, resource: path},
				"warning: capability check results last for this run only: " + path + " could not be opened\n" +
					"   Check results are not kept after this run.\n   Fix: check that " + dir + " is writable, then run golem models again\n"},
			{"disabled", storeIssue{feature: featureCapDisabled, cause: storeOpen, resource: path},
				"warning: capability checks are not saved: " + path + " could not be opened\n" +
					"   Golem relies on declared capabilities.\n   Fix: check that " + dir + " is writable, then run golem models again\n"},
			{"prune-only", storeIssue{feature: featureCapPrune, cause: storeOpen, resource: path},
				"warning: the capability store " + path + " could not be pruned and may be damaged\n" +
					"   Golem keeps using it.\n   Fix: if checks misbehave, move " + path + " aside; golem starts a new store\n"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				// Only a disabled store is nil: the others open for real.
				disabled := tc.si.feature == featureCapDisabled
				old := openModelsStore
				openModelsStore = func(ctx context.Context, getenv func(string) string, root string) (*fingerprint.SharedStore, storeIssue) {
					if disabled {
						return nil, tc.si
					}
					s, _ := old(ctx, getenv, root)
					return s, tc.si
				}
				t.Cleanup(func() { openModelsStore = old })
				e := newMCEnv(t, mcConfig(srv.URL, "openai-compat", "mystery"))
				_, stderr := e.mustRun(t, srv, "-probe-all")
				if !strings.Contains(stderr.String(), tc.want) || strings.Contains(stderr.String(), "fingerprint cache") {
					t.Errorf("stderr:\n%s\nwant %q", stderr, tc.want)
				}
				if cannot := strings.Contains(stderr.String(), "cannot probe: capability-probe store unavailable; showing cached provenance only"); cannot != disabled {
					t.Errorf("cannot-probe line = %t, want %t:\n%s", cannot, disabled, stderr)
				}
			})
		}
	})
}

// A SQLite URI given to -feedback-db or -rag-db can carry credentials in its
// user information or query. No entry, detail or /status line prints the
// value: each names the file SQLite opens, or the flag alone when the value
// names none golem can resolve. Both a value the resolver rejects and one
// that resolves but then fails to open, at default verbosity and -v.
func TestDBFlagValueNeverPrinted(t *testing.T) {
	const secret = "SYNTHSECRET"
	spacingEnv(t)
	m := newMock857(t, "agent-model", "embed-model")
	cfg := cfg857(t, prov857("local", m.URL), model857("agent", "agent-model", "local", full857)+
		`,"embedding":{"name":"embed-model","provider":"local","type":"embedding","dimensions":768,"capabilities":["embed"]}`,
		`"agent":"agent","embedding":"embedding"`)
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	folder := filepath.Join(dir, "a-folder.db") // a folder: resolves, then fails to open
	if err := os.Mkdir(folder, 0o700); err != nil {
		t.Fatal(err)
	}
	// A URI path starts with a slash on every OS (/C:/... on Windows), its
	// bytes escaped.
	uriPath := func(p string) string { return strings.TrimPrefix(golemFileURI(p), "file:") }
	uri := "file:" + uriPath(folder)
	for _, tc := range []struct {
		name, flag, value, entry string
	}{
		{"feedback rejected", "-feedback-db", "file://user:" + secret + "@localhost" + uriPath(filepath.Join(dir, "f.db")),
			"behavioral feedback is off: -feedback-db could not be used Golem works without feedback ranking. Fix: check -feedback-db, or drop -feedback and -feedback-db"},
		{"feedback open fails", "-feedback-db", uri + "?cache=private&" + secret,
			"behavioral feedback is off: " + folder + " could not be opened Golem works without feedback ranking. Fix: check " + folder + ", or drop -feedback and -feedback-db"},
		{"rag-db rejected", "-rag-db", "file://user:" + secret + "@localhost" + uriPath(filepath.Join(dir, "r.db")),
			"retrieval is off: -rag-db could not be opened"},
		{"rag-db open fails", "-rag-db", uri + "?cache=private&" + secret,
			"retrieval is off: -rag-db " + partsText([]textPart{field(folder)}) + " could not be opened"},
	} {
		for _, verbose := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s verbose=%v", tc.name, verbose), func(t *testing.T) {
				extra := []string{"-profile", "trusted", tc.flag, tc.value}
				if tc.flag == "-feedback-db" {
					extra = append(extra, "-feedback")
				}
				if verbose {
					extra = append(extra, "-v")
				}
				stdout, stderr, err := runView(t, "/status\n", storeHooks(t), dropFlags(viewArgs(cfg, t.TempDir(), extra...), "-no-rag")...)
				if err != nil {
					t.Fatalf("run: %v\n%s", err, stderr)
				}
				if strings.Contains(stderr+stdout, secret) {
					t.Errorf("the value's secret is printed:\nstderr:\n%s\nstdout:\n%s", stderr, stdout)
				}
				if a := flat(attentionOf(stderr)); !strings.Contains(a, tc.entry) {
					t.Errorf("needs attention lacks %q:\n%s", tc.entry, stderr)
				}
			})
		}
	}
}

// One saved conversation that cannot be decoded is that session's problem,
// not the database's: the entry offers -fresh, which opens the same database,
// keeps the stored row, and has no detail (a decode error has no safe text).
func TestSavedSessionUnreadable(t *testing.T) {
	spacingEnv(t)
	cfg, _ := spacingConfig(t)
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	dbPath, err := sessionDBPathForWorkspace(os.Getenv, root)
	if err != nil {
		t.Fatal(err)
	}
	s, _, err := openSession(t.Context(), dbPath, workspaceID(root))
	if err != nil {
		t.Fatal(err)
	}
	if err := s.record(t.Context(), "hi", "there"); err != nil {
		t.Fatal(err)
	}
	const broken = `[{"role":`
	if _, err := s.db.Exec(`UPDATE conversations SET messages = ? WHERE id = ?`, broken, workspaceID(root)); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	args := func(extra ...string) []string {
		return dropFlags(viewArgs(cfg, root, extra...), "-no-session")
	}
	_, stderr, err := runView(t, "", storeHooks(t), args("-v")...)
	if err != nil {
		t.Fatalf("run: %v\n%s", err, stderr)
	}
	want := entryFlat("1  saved sessions are off: the saved session in "+shortHome(dbPath)+" could not be read",
		"Golem works; this session is not saved.", "pass -fresh to start a new session (the saved one is kept), or pass -no-session")
	if a := flat(attentionOf(stderr)); !strings.Contains(a, flat(want)) || strings.Contains(a, "Detail:") {
		t.Errorf("needs attention lacks %q, or has a detail:\n%s", want, stderr)
	}
	// Select the very same row by its printed ID: adding -fresh to that
	// command would fail flag validation, so the repair must replace -session.
	_, stderr, err = runView(t, "", storeHooks(t), args("-session", workspaceID(root))...)
	if err != nil {
		t.Fatal(err)
	}
	if got := flat(attentionOf(stderr)); !strings.Contains(got, "replace -session <id> with -fresh to start a new session") {
		t.Errorf("named session repair:\n%s", got)
	}
	// -fresh persists a new session in the same database: a run that skipped
	// persistence would print no problem either, so the session is checked.
	hooks := storeHooks(t)
	setCommandsDir := hooks.afterSessionReady
	var fresh *session
	hooks.afterSessionReady = func(s *replSession) error {
		fresh = s.session
		return setCommandsDir(s)
	}
	_, stderr, err = runView(t, "", hooks, args("-fresh")...)
	if err != nil {
		t.Fatalf("run -fresh: %v\n%s", err, stderr)
	}
	if strings.Contains(stderr, "saved sessions are off") {
		t.Errorf("-fresh does not open the same database:\n%s", stderr)
	}
	if disk := resolvedDisk(t, dbPath, sqlitedsn.Options{Form: sqlitedsn.Lexical, Policy: sqlitedsn.ReadWrite}); fresh == nil || fresh.id == workspaceID(root) || fresh.dbPath != disk {
		t.Errorf("-fresh session = %+v; want a new session in %s", fresh, disk)
	}
	db, err := sql.Open("sqlite", sqlitetest.FileURI(t, dbPath, ""))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	var kept string
	if err := db.QueryRow(`SELECT messages FROM conversations WHERE id = ?`, workspaceID(root)).Scan(&kept); err != nil || kept != broken {
		t.Errorf("the stored row = %q, %v; want it kept", kept, err)
	}
}
