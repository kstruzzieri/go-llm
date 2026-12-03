package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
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
// normalizeFlags, and returns each ignored-flag problem as problemText.
func ignoredFor(t *testing.T, args ...string) []string {
	t.Helper()
	f, err := parseFlags(args)
	if err != nil {
		t.Fatalf("parseFlags(%q) = %v", args, err)
	}
	if err := validateFlags(f); err != nil {
		t.Fatalf("validateFlags(%q) = %v", args, err)
	}
	_, ignored, _ := normalizeFlags(f)
	var out []string
	for _, ig := range ignored {
		out = append(out, problemText(ig.problem()))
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
			"-feedback was ignored: -no-rag turns off the retrieval it ranks | Golem works without feedback ranking. | drop -no-rag, or drop -feedback"}},
		{"A10 -p -feedback-db", []string{"-p", "x", "-feedback", "-feedback-db", "fb.db", "-no-rag"}, []string{
			"-feedback was ignored: -no-rag turns off the retrieval it ranks | Golem works without feedback ranking. | drop -no-rag, or drop -feedback and -feedback-db"}},
		{"A10 not in task mode, which has A2", withArgs(taskModeArgs, "-feedback", "-no-rag"), []string{
			"-feedback was ignored: task mode does not rank retrieval | Golem works without feedback ranking. | drop -feedback"}},
		{"recorded in row order", withArgs(taskModeArgs, "-agent-memory", "-grounding", "-trace", "-session", "s"), []string{
			"-session was ignored: task mode keeps no session | Task mode records its work in its proof pack, not a session. | drop -session",
			"-trace was ignored for task mode's work | The trace sink opens, but task activity is not recorded there. | drop -trace",
			"-grounding was ignored: task mode runs no answer turns | Nothing is checked against retrieved evidence. | drop -grounding",
			"-agent-memory was ignored: task mode keeps no memory | Golem works without agent memory. | drop -agent-memory"}},
		{"A9 before A10", []string{"-no-session", "-agent-memory", "-feedback", "-no-rag"}, []string{
			"-agent-memory was ignored: -no-session turns sessions off | Golem works without agent memory. | drop -no-session, or drop -agent-memory",
			"-feedback was ignored: -no-rag turns off the retrieval it ranks | Golem works without feedback ranking. | drop -no-rag, or drop -feedback"}},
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
			entryFlat(head, cons, "drop -no-rag, or drop -feedback")},
		{"-p", func(*testing.T) []string { return []string{"-p", "say done", "-feedback"} },
			entryFlat(head, cons, "drop -no-rag, or drop -feedback")},
		{"REPL -feedback-db", func(t *testing.T) []string {
			return []string{"-feedback", "-feedback-db", filepath.Join(t.TempDir(), "fb.db")}
		}, entryFlat(head, cons, "drop -no-rag, or drop -feedback and -feedback-db")},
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
