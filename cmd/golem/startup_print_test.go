package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/kstruzzieri/go-llm/provider"
	"github.com/kstruzzieri/go-llm/rag"
)

// These tests cover the startup view (#857 PR 2b): the golem section, the -v
// details and notes, and the one transition each mode prints them at.

// viewArgs is a REPL run on a local role with every optional subsystem off;
// extra flags follow.
func viewArgs(cfg, root string, extra ...string) []string {
	return append([]string{"-config", cfg, "-root", root, "-no-probe", "-no-cap-probe", "-no-memory", "-no-rag",
		"-no-git-context", "-no-auto-index", "-no-session", "-no-project-context", "-no-editor"}, extra...)
}

// dropFlags returns args without the named boolean flags.
func dropFlags(args []string, names ...string) []string {
	var out []string
	for _, a := range args {
		drop := false
		for _, n := range names {
			drop = drop || a == n
		}
		if !drop {
			out = append(out, a)
		}
	}
	return out
}

// runView runs golem in process with stdin holding input, to its end (a REPL
// ends on the input's EOF), and returns stdout, stderr and the error.
func runView(t *testing.T, input string, hooks runHooks, args ...string) (stdout, stderr string, err error) {
	t.Helper()
	in, out, errf := runTestFiles(t)
	if _, werr := in.WriteString(input); werr != nil {
		t.Fatal(werr)
	}
	if _, serr := in.Seek(0, io.SeekStart); serr != nil {
		t.Fatal(serr)
	}
	err = run(args, in, out, errf, hooks)
	return readRunTestFile(t, out), readRunTestFile(t, errf), err
}

// blockKind names a stderr block by its first line.
func blockKind(block string) string {
	first, _, _ := strings.Cut(strings.TrimLeft(block, "\n"), "\n")
	switch {
	case strings.HasPrefix(first, "── golem"):
		return "golem"
	case strings.HasPrefix(first, "── details"):
		return "details"
	case strings.HasPrefix(first, "── model servers"):
		return "servers"
	case strings.HasPrefix(first, "commands: "), strings.HasPrefix(first, "note: "):
		return "headless"
	}
	return "batch"
}

// placements lists the kind of block holding each line re matches. A golem
// row wrapped onto indented lines is matched as one line, its pieces joined
// by one space, so row patterns separate the label with " +".
func placements(stderr string, re *regexp.Regexp) []string {
	var got []string
	for _, b := range strings.Split(stderr, "\n\n") {
		kind := blockKind(b)
		var lines []string
		for _, l := range strings.Split(b, "\n") {
			if kind == "golem" && len(lines) > 1 && (strings.HasPrefix(l, " ") || !strings.Contains(lines[len(lines)-1], " ")) {
				lines[len(lines)-1] += " " + strings.TrimLeft(l, " ")
				continue
			}
			lines = append(lines, l)
		}
		for _, l := range lines {
			if re.MatchString(l) {
				got = append(got, kind)
			}
		}
	}
	return got
}

// toEOF runs the fixture's REPL with withSession's flags to its scripted EOF,
// past the transition, and returns stderr.
func (fx modelSwitchFixture) toEOF(t *testing.T, extra []string) string {
	t.Helper()
	args := append([]string{"-config", fx.configPath, "-root", fx.root, "-no-probe", "-no-cap-probe", "-no-memory", "-no-rag",
		"-no-project-context", "-no-git-context", "-no-auto-index", "-no-editor", "-no-session"}, extra...)
	_, stderr, err := runView(t, "", runHooks{startAutoIndex: func() func() { return func() {} }}, args...)
	if err != nil {
		t.Fatalf("run = %v\nstderr:\n%s", err, stderr)
	}
	return stderr
}

// pricedSharedConfig is a local agent role that also serves summarize, with a
// price, so the shared-summarizer note applies.
func pricedSharedConfig(t *testing.T, url string) string {
	return cfg857(t, prov857("local", url),
		`"agent":{"name":"agent-model","provider":"local","type":"dense","context_window":32768,"capabilities":`+full857+`,"price":{"input":1,"output":2}}`,
		`"agent":"agent","summarize":"agent"`)
}

// stageInterruptedUndo leaves one checkpoint group of root in the undoing
// state, as a crashed /undo would.
func stageInterruptedUndo(t *testing.T, root string) {
	t.Helper()
	ctx := context.Background()
	staged, err := openCheckpointStore(ctx, os.Getenv, root)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "u.txt"), []byte("U0"), 0o600); err != nil {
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
		t.Fatal(err)
	}
	groups, err := staged.newestCompleted(ctx, 1)
	if err != nil || len(groups) != 1 {
		t.Fatalf("newestCompleted: %v (%d groups)", err, len(groups))
	}
	if err := staged.markUndoing(ctx, []int64{groups[0].id}); err != nil {
		t.Fatal(err)
	}
	if err := staged.Close(); err != nil {
		t.Fatal(err)
	}
}

// brokenSessionStore makes the session database a directory, so the session
// cannot open while the memory stores beside it still can.
func brokenSessionStore(t *testing.T) {
	t.Helper()
	if err := os.MkdirAll(filepath.Join(os.Getenv("XDG_DATA_HOME"), "golem", "sessions.db"), 0o700); err != nil {
		t.Fatal(err)
	}
}

// TestClassification runs one case per row of the plan's table: each run
// produces the row's line, which must appear in the block the table names and
// nowhere else, both by default and with -v. Rows whose producer needs a
// fixture no run here can build (an MCP server, a partial index, a consultant
// on every OS) are checked on the pure classifiers instead.
func TestClassification(t *testing.T) {
	type row struct {
		name          string
		args          func(t *testing.T, cfg, root, url string) []string
		re            string
		dflt, verbose string // block kind; "" means the line is absent
		input         string // the REPL's scripted input before EOF
	}
	repl := func(extra ...string) func(*testing.T, string, string, string) []string {
		return func(_ *testing.T, cfg, root, _ string) []string { return viewArgs(cfg, root, extra...) }
	}
	headless := func(extra ...string) func(*testing.T, string, string, string) []string {
		return func(_ *testing.T, cfg, root, _ string) []string {
			return viewArgs(cfg, root, append([]string{"-p", "say done"}, extra...)...)
		}
	}
	rows := []row{
		{name: "workspace", args: repl(), re: `^workspace +\S+ +\(persistence off\)$`, dflt: "golem", verbose: "golem"},
		{name: "workspace headless", args: headless(), re: `^workspace`, verbose: "details"},
		{name: "agentflow state", args: func(t *testing.T, cfg, root, _ string) []string {
			if err := os.Mkdir(filepath.Join(root, ".agent"), 0o700); err != nil {
				t.Fatal(err)
			}
			return viewArgs(cfg, root)
		}, re: `^note +agentflow state detected: inspect with -agentflow-status; resume with -agentflow-resume -plan <plan>$`, dflt: "golem", verbose: "golem"},
		{name: "agentflow state headless", args: func(t *testing.T, cfg, root, _ string) []string {
			if err := os.Mkdir(filepath.Join(root, ".agent"), 0o700); err != nil {
				t.Fatal(err)
			}
			return viewArgs(cfg, root, "-p", "say done")
		}, re: `agentflow state detected`},
		{name: "backend", args: func(_ *testing.T, cfg, root, url string) []string { return viewArgs(cfg, root, "-base-url", url) },
			re: `^openai-compat backend: using `, verbose: "details"},
		{name: "session", args: func(_ *testing.T, cfg, root, _ string) []string { return dropFlags(viewArgs(cfg, root), "-no-session") },
			re: `^session: workspace:\S+ \(new\)$`, verbose: "details"},
		{name: "session state", args: func(_ *testing.T, cfg, root, _ string) []string { return dropFlags(viewArgs(cfg, root), "-no-session") },
			re: `^workspace +\S+ +\(new session\)$`, dflt: "golem", verbose: "golem"},
		{name: "memory", args: func(_ *testing.T, cfg, root, _ string) []string { return dropFlags(viewArgs(cfg, root), "-no-memory") },
			re: `^memory: enabled$`, verbose: "details"},
		{name: "agent memory", args: func(_ *testing.T, cfg, root, _ string) []string {
			return dropFlags(viewArgs(cfg, root, "-agent-memory"), "-no-session")
		}, re: `^agent memory: enabled$`, verbose: "details"},
		{name: "agent memory, working notes disabled", args: func(t *testing.T, cfg, root, _ string) []string {
			brokenSessionStore(t)
			return dropFlags(viewArgs(cfg, root, "-agent-memory"), "-no-session")
		}, re: `^agent memory: enabled \(session unavailable; working notes disabled\)$`, dflt: "batch", verbose: "batch"},
		{name: "delegate", args: repl("-delegate", "-delegate-role", "agent"), re: `^delegate: enabled -> local/agent-model$`, verbose: "details"},
		{name: "scratch", args: repl("-allow-exec", "-scratch"), re: `^scratch: commands run in a disposable snapshot`, verbose: "details"},
		{name: "guards", args: repl(), re: `^guards: invariants, egress, child_scope_denials`, verbose: "details"},
		{name: "git context", args: func(t *testing.T, cfg, _, _ string) []string {
			repo := gitContextTestRepo(t)
			gitContextTestCommit(t, repo, "a.go", "package a\n", "base")
			return dropFlags(viewArgs(cfg, repo), "-no-git-context")
		}, re: `^git context: main, clean, 1 recent commit$`, verbose: "details"},
		{name: "project context, no documents", args: func(_ *testing.T, cfg, root, _ string) []string {
			return dropFlags(viewArgs(cfg, root), "-no-project-context")
		}, re: `^project context: no documents$`, verbose: "details"},
		{name: "project context, no documents, one-shot", args: func(_ *testing.T, cfg, root, _ string) []string {
			return dropFlags(viewArgs(cfg, root, "-p", "say done"), "-no-project-context")
		}, re: `^project context: no documents$`, verbose: "details"},
		{name: "project context, no documents, REPL turn", args: func(_ *testing.T, cfg, root, _ string) []string {
			return dropFlags(viewArgs(cfg, root), "-no-project-context")
		}, input: "say done\n", re: `^project context: no documents$`, verbose: "details"},
		{name: "project context, no documents, AgentFlow", args: func(_ *testing.T, cfg, root, _ string) []string {
			return dropFlags(viewArgs(cfg, root, "-plan", filepath.Join(root, "missing-plan"), "-approve-plan-edits", "-approve-plan-gates"), "-no-project-context")
		}, re: `^project context: no documents$`, verbose: "details"},
		{name: "dispatch by role", args: repl("-dispatch", "-dispatch-role", "agent"), re: `^dispatch: enabled -> local/agent-model$`, verbose: "details"},
		{name: "dispatch following the parent", args: repl("-dispatch"), re: `^dispatch: enabled -> local/agent-model$`, verbose: "details"},
		{name: "retrieve unavailable", args: func(_ *testing.T, cfg, root, _ string) []string {
			return dropFlags(viewArgs(cfg, root, "-profile", "trusted"), "-no-rag")
		}, re: `^retrieve unavailable: no RAG index configured; using file/search tools$`, verbose: "details"},
		{name: "input ceiling", args: repl(), re: `^input ceiling: \d+ tokens \(chain minimum\)$`, verbose: "details"},
		{name: "input ceiling explicit", args: repl("-input-ceiling", "4096"), re: `^input ceiling: 4096 tokens \(explicit\)$`, verbose: "details"},
		{name: "input ceiling safe fallback", args: func(t *testing.T, _, root, url string) []string {
			cfg := cfg857(t, prov857("local", url), `"agent":{"name":"agent-model","provider":"local","type":"dense","capabilities":`+full857+`}`, `"agent":"agent"`)
			return viewArgs(cfg, root)
		}, re: `^input ceiling: \d+ tokens \(safe fallback; `, dflt: "batch", verbose: "batch"},
		{name: "think ignored", args: func(t *testing.T, _, root, url string) []string {
			cfg := cfg857(t, prov857("local", url), `"agent":{"name":"agent-model","provider":"local","type":"dense","context_window":32768,"think_mode":"none","capabilities":`+full857+`}`, `"agent":"agent"`)
			return viewArgs(cfg, root, "-think", "high")
		}, re: `^think: model local/agent-model does not support thinking; -think ignored$`, dflt: "batch", verbose: "batch"},
		{name: "summarize note", args: func(t *testing.T, _, root, url string) []string {
			return viewArgs(pricedSharedConfig(t, url), root)
		}, re: `^note +summarize uses the same model as chat \(local/agent-model\); set defaults.summarize to a cheaper model to lower compression cost$`, dflt: "golem", verbose: "golem"},
		{name: "interrupted undo", args: func(t *testing.T, cfg, root, _ string) []string {
			stageInterruptedUndo(t, root)
			return viewArgs(cfg, root, "-allow-write")
		}, re: `^note +an interrupted undo exists \(1 checkpoint\(s\)\); /undo resumes it$`, dflt: "golem", verbose: "golem"},
		{name: "interrupted undo headless", args: func(t *testing.T, cfg, root, _ string) []string {
			stageInterruptedUndo(t, root)
			return viewArgs(cfg, root, "-p", "say done", "-allow-tool", "write_file")
		}, re: `^note: an interrupted undo exists; run golem interactively with -allow-write and use /undo$`, dflt: "headless", verbose: "headless"},
		{name: "profile", args: repl("-allow-exec"), re: `^profile +trusted \(-allow-exec\)$`, dflt: "golem", verbose: "golem"},
		{name: "profile line in the REPL", args: repl("-allow-exec"), re: `^profile: `},
		{name: "profile headless", args: headless("-allow-tool", "run_command"), re: `^profile: trusted \(selected by -allow-tool\)$`, verbose: "details"},
		{name: "permissions", args: repl(), re: `^permissions: profile=inspect `, verbose: "details"},
		{name: "permissions headless", args: headless("-allow-tool", "run_command"), re: `^permissions: profile=trusted `, verbose: "details"},
		{name: "commands", args: repl(), re: `^commands +none \(inspect profile\)$`, dflt: "golem", verbose: "golem"},
		{name: "commands headless", args: headless("-allow-tool", "run_command"), re: `^commands: not sandboxed: commands run with your files and network$`, dflt: "headless", verbose: "headless"},
		{name: "planning route", args: func(_ *testing.T, cfg, root, _ string) []string {
			return viewArgs(cfg, root, "-goal", "fix it", "-approve-plan-lock")
		}, re: `^planning route: using defaults.agent$`, verbose: "details"},
		{name: "recommendation", args: func(t *testing.T, _, root, url string) []string {
			cfg := cfg857(t, prov857("local", url), model857("agent", "agent-model", "local", full857), ``)
			return viewArgs(cfg, root)
		}, re: `^no defaults.agent configured; using model recommendation`, verbose: "details"},
	}
	for _, r := range rows {
		for _, verbose := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/v=%v", r.name, verbose), func(t *testing.T) {
				spacingEnv(t)
				m := newMock857(t, "agent-model")
				cfg := cfg857(t, prov857("local", m.URL), model857("agent", "agent-model", "local", full857), `"agent":"agent"`)
				args := r.args(t, cfg, t.TempDir(), m.URL)
				if verbose {
					args = append(args, "-v")
				}
				_, stderr, _ := runView(t, r.input, runHooks{startAutoIndex: func() func() { return func() {} }}, args...)
				want := r.dflt
				if verbose {
					want = r.verbose
				}
				got := placements(stderr, regexp.MustCompile(r.re))
				if want == "" && len(got) != 0 || want != "" && (len(got) != 1 || got[0] != want) {
					t.Errorf("%s: line %q in blocks %v, want [%s]; stderr:\n%s", r.name, r.re, got, want, stderr)
				}
			})
		}
	}

	// An explicit /trust still shows that discovery found no documents (R12-1).
	t.Run("project context, no documents, /trust", func(t *testing.T) {
		spacingEnv(t)
		cfg, _ := spacingConfig(t)
		stdout, stderr, err := runView(t, "/trust\n", runHooks{}, dropFlags(viewArgs(cfg, t.TempDir()), "-no-project-context")...)
		if err != nil || strings.Count(stdout, "project context: no documents\n") != 1 || strings.Contains(stderr, "project context: no documents") {
			t.Errorf("/trust: err %v, stdout:\n%s\nstderr:\n%s", err, stdout, stderr)
		}
	})

	// The rows checked on the classifiers: each line goes to exactly one of the
	// batch, the fixed details and the start details. (The consult row's run is
	// consult_test.go's, which needs a Unix fixture.)
	const (
		consult   = "consult: 1 consultant"
		mcp       = "mcp: attached 1 tool(s) from 1 configured server(s)"
		healthy   = "retrieve: auto index, 3 sources, ollama/nomic, updated 2026-01-01; refresh in background"
		warming   = "retrieve: auto-index warming in background"
		partial   = `retrieve: auto index is partial, 3 sources, 1 errors from last run; rerun "golem index"`
		ignored   = "think: model x does not support thinking; -think ignored"
		fallback  = "input ceiling: 8192 tokens (safe fallback; model context metadata unavailable)"
		bootstrap = "warning: provider lab: refresh models failed"
		preflight = `warning: agent fallback "ollama/m1" is not tool-capable`
	)
	for _, tc := range []struct {
		name, line, want string
		info             startupInfo
	}{
		{"consult", consult, "fixed", startupInfo{consultLine: consult}},
		{"mcp", mcp, "fixed", startupInfo{mcpLine: mcp}},
		{"retrieve healthy", healthy, "start", startupInfo{retrieveLine: healthy}},
		{"retrieve warming", warming, "start", startupInfo{retrieveLine: warming}},
		{"retrieve partial", partial, "batch", startupInfo{retrieveLine: partial, retrievePartial: true}},
		{"think ignored", ignored, "batch", startupInfo{thinkLine: ignored}},
		{"input ceiling safe fallback", fallback, "batch", startupInfo{inputCeilingLine: fallback, inputCeilingFallback: true}},
		{"bootstrap warning", bootstrap, "batch", startupInfo{bootstrapWarns: []error{errors.New("provider lab: refresh models failed")}}},
		{"preflight warning", preflight, "batch", startupInfo{preflightWarns: []string{`agent fallback "ollama/m1" is not tool-capable`}}},
	} {
		t.Run("classifier/"+tc.name, func(t *testing.T) {
			got := map[string][]string{"batch": startupNotices(tc.info), "fixed": startupFixedDetails(tc.info), "start": startupStartDetails(tc.info)}
			for kind, lines := range got {
				n := 0
				for _, l := range lines {
					if strings.HasPrefix(l, tc.line) {
						n++
					}
				}
				if want := map[bool]int{true: 1, false: 0}[kind == tc.want]; n != want {
					t.Errorf("%q appears %d times in %s, want %d: %q", tc.line, n, kind, want, lines)
				}
			}
		})
	}
}

// C10-3: until Task 3 turns them into problems, the four degraded forms keep
// printing in the default batch in today's text.
func TestDegradedLinesStayVisible(t *testing.T) {
	const (
		partial  = `retrieve: auto index is partial, 3 sources, 1 errors from last run; rerun "golem index"; refresh in background`
		ignored  = "think: model x does not support thinking; -think ignored"
		notes    = "agent memory: enabled (session unavailable; working notes disabled)"
		fallback = "input ceiling: 8192 tokens (safe fallback; model context metadata unavailable for x)"
	)
	got := startupNotices(startupInfo{
		retrieveLine: partial, retrievePartial: true,
		thinkLine:       ignored,
		agentMemoryLine: notes, agentMemoryDegraded: true,
		inputCeilingLine: fallback, inputCeilingFallback: true,
	})
	want := []string{notes, partial, ignored, fallback}
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Errorf("batch = %q, want %q", got, want)
	}
	// The producers' degraded forms reach the batch through a real run.
	spacingEnv(t)
	m := newMock857(t, "agent-model")
	brokenSessionStore(t)
	cfg := cfg857(t, prov857("local", m.URL), `"agent":{"name":"agent-model","provider":"local","type":"dense","think_mode":"none","capabilities":`+full857+`}`, `"agent":"agent"`)
	_, stderr, err := runView(t, "", runHooks{}, dropFlags(viewArgs(cfg, t.TempDir(), "-agent-memory", "-think", "high"), "-no-session")...)
	if err != nil {
		t.Fatalf("run: %v\n%s", err, stderr)
	}
	for _, re := range []string{`^agent memory: enabled \(session unavailable; working notes disabled\)$`, `-think ignored$`, `^input ceiling: \d+ tokens \(safe fallback; `} {
		if got := placements(stderr, regexp.MustCompile(re)); len(got) != 1 || got[0] != "batch" {
			t.Errorf("%s in %v, want [batch]:\n%s", re, got, stderr)
		}
	}
}

// C10-4, R12-1, R12-2: every untrusted field in a moved line is escaped, and a
// project-context discovery error is never reported as "no documents".
func TestDetailFieldsCleaned(t *testing.T) {
	const hostile = "x\x1b[2J\u202ey"
	const escaped = `x\x1b[2J\u202ey`
	flood := "b" + strings.Repeat("\u0301", 40)

	t.Run("rag-db path", func(t *testing.T) {
		dir := filepath.Join(t.TempDir(), hostile)
		db := filepath.Join(dir, "explicit.db")
		seedIndex(t, db, "workspace:ignored", "ollama/nomic")
		got := enableRetrieve(context.Background(), embedCfg(), &provider.Router{}, retrieveOpts{ragDB: db})
		if got.reader == nil {
			t.Fatalf("explicit index not admitted: %v", got.warns)
		}
		t.Cleanup(func() { _ = got.reader.closeAfterDrain() })
		if strings.ContainsAny(got.line, "\x1b\u202e") || !strings.Contains(got.line, escaped) {
			t.Errorf("rag-db line = %q", got.line)
		}
	})
	t.Run("sidecar fields", func(t *testing.T) {
		line := autoGenerationLine(generationMetadata{VectorSpaceID: hostile, IndexedAt: "2026\n" + hostile}, rag.StoreStats{TotalSources: 1})
		if strings.ContainsAny(line, "\x1b\u202e\n") || strings.Count(line, escaped) != 2 {
			t.Errorf("auto line = %q", line)
		}
	})
	t.Run("selectors and aliases", func(t *testing.T) {
		info := startupInfo{
			dispatchLine: startupDispatchLine([]string{hostile + "/m"}),
			delegateLine: startupDelegateLine(hostile + "/d"),
			mcpLine:      startupMCPLine(1, 1, []string{hostile + " (catalog_changed)"}),
		}
		for _, l := range startupFixedDetails(info) {
			if strings.ContainsAny(l, "\x1b\u202e") {
				t.Errorf("fixed detail not escaped: %q", l)
			}
		}
		sess := &replSession{selection: modelSelection{chain: []string{hostile + "/m"}, flags: flags{dispatch: true}}}
		for _, l := range liveDetails(sess, false) {
			if strings.ContainsAny(l, "\x1b\u202e") || !strings.Contains(l, escaped) {
				t.Errorf("live dispatch detail = %q", l)
			}
		}
	})
	t.Run("git branch mark flood", func(t *testing.T) {
		notice := gitContextNotice(gitState{Branch: flood})
		if strings.Contains(notice, flood) || notice != displayField(flood)+", clean, 0 recent commits" {
			t.Errorf("git notice = %q", notice)
		}
	})
	t.Run("shared summarizer model", func(t *testing.T) {
		sess := &replSession{summarizeModel: hostile + "/m", summarizePriced: true, selection: modelSelection{chain: []string{hostile + "/m"}}}
		notes := liveNotes(sess, &startupView{}, false)
		if len(notes) != 1 || strings.ContainsAny(notes[0], "\x1b\u202e") || !strings.Contains(notes[0], escaped) {
			t.Errorf("notes = %q", notes)
		}
	})
	t.Run("workspace root", func(t *testing.T) {
		if got := partsText(workspaceParts("/r/"+hostile, "new session")); strings.ContainsAny(got, "\x1b\u202e") || !strings.Contains(got, escaped) {
			t.Errorf("workspace row = %q", got)
		}
		spacingEnv(t)
		m := newMock857(t, "agent-model")
		cfg := cfg857(t, prov857("local", m.URL), model857("agent", "agent-model", "local", full857), `"agent":"agent"`)
		root := filepath.Join(t.TempDir(), hostile)
		if err := os.Mkdir(root, 0o700); err != nil {
			t.Fatal(err)
		}
		for _, args := range [][]string{viewArgs(cfg, root, "-v"), viewArgs(cfg, root, "-v", "-p", "say done")} {
			_, stderr, err := runView(t, "", runHooks{}, args...)
			if err != nil {
				t.Fatalf("run: %v\n%s", err, stderr)
			}
			if strings.ContainsAny(stderr, "\x1b\u202e") || !strings.Contains(stderr, escaped) {
				t.Errorf("stderr shows the root raw or not at all:\n%q", stderr)
			}
		}
	})
	t.Run("project context discovery error", func(t *testing.T) {
		spacingEnv(t)
		m := newMock857(t, "agent-model")
		cfg := cfg857(t, prov857("local", m.URL), model857("agent", "agent-model", "local", full857), `"agent":"agent"`)
		// A file where the user config directory should be fails discovery.
		file := filepath.Join(t.TempDir(), "file")
		if err := os.WriteFile(file, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
		t.Setenv("XDG_CONFIG_HOME", file)
		_, stderr, _ := runView(t, "", runHooks{}, dropFlags(viewArgs(cfg, t.TempDir(), "-v"), "-no-project-context")...)
		if !strings.Contains(stderr, "project context unavailable: ") || strings.Contains(stderr, "project context: no documents") {
			t.Errorf("discovery error stderr:\n%s", stderr)
		}
	})
}

// Notes are worded for the mode: the undo note in the REPL and -p, the
// AgentFlow note only in the REPL.
func TestNotesWordedPerMode(t *testing.T) {
	v := &startupView{agentflowNote: true}
	sess := &replSession{undoPending: 2}
	if got, want := liveNotes(sess, v, false), []string{
		"agentflow state detected: inspect with -agentflow-status; resume with -agentflow-resume -plan <plan>",
		"an interrupted undo exists (2 checkpoint(s)); /undo resumes it",
	}; strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Errorf("REPL notes = %q, want %q", got, want)
	}
	// The AgentFlow note is recorded only for the REPL (shouldShowAgentflowHint),
	// so a headless view never carries it.
	if got, want := liveNotes(sess, &startupView{}, true), []string{
		"an interrupted undo exists; run golem interactively with -allow-write and use /undo",
	}; strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Errorf("headless notes = %q, want %q", got, want)
	}
	if got := liveNotes(&replSession{undoPending: -1}, &startupView{}, false); len(got) != 1 || got[0] != "an interrupted undo may exist; /undo resumes it" {
		t.Errorf("unknown undo notes = %q", got)
	}
}

// The details rule and permissions: print only with -v, in the REPL and -p;
// AgentFlow -plan -v shows details without profile: or permissions:.
func TestVerboseDetailsOnlyWithV(t *testing.T) {
	for _, mode := range []string{"repl", "p"} {
		for _, verbose := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/v=%v", mode, verbose), func(t *testing.T) {
				spacingEnv(t)
				cfg, _ := spacingConfig(t)
				args := viewArgs(cfg, t.TempDir())
				if mode == "p" {
					args = append(args, "-p", "say done", "-allow-tool", "run_command")
				}
				if verbose {
					args = append(args, "-v")
				}
				_, stderr, err := runView(t, "", runHooks{}, args...)
				if err != nil {
					t.Fatalf("run: %v\n%s", err, stderr)
				}
				if has := strings.Contains(stderr, "── details"); has != verbose {
					t.Errorf("details rule present = %v, want %v:\n%s", has, verbose, stderr)
				}
				if has := regexp.MustCompile(`(?m)^permissions: `).MatchString(stderr); has != verbose {
					t.Errorf("permissions: present = %v, want %v:\n%s", has, verbose, stderr)
				}
			})
		}
	}
	t.Run("plan", func(t *testing.T) {
		spacingEnv(t)
		cfg, _ := spacingConfig(t)
		root := t.TempDir()
		_, stderr, _ := runView(t, "", runHooks{}, viewArgs(cfg, root, "-v", "-plan", filepath.Join(root, "missing-plan"), "-approve-plan-edits", "-approve-plan-gates")...)
		if !strings.Contains(stderr, "── details") || regexp.MustCompile(`(?m)^(profile|permissions): `).MatchString(stderr) {
			t.Errorf("-plan -v stderr:\n%s", stderr)
		}
	})
}

// C10-14: with stdout and stderr on one file, a REPL on scripted EOF prints
// the model-server section, the golem section, one blank line, then the
// stdout prompt; the auto-index job starts after the golem section.
func TestSuccessPrintOrder(t *testing.T) {
	spacingEnv(t)
	configPath, root, _ := admissionHarness(t, "https://opencode.invalid/zen/go")
	in, shared, _ := runTestFiles(t)
	var atStart int64 = -1
	err := run(dropFlags(append(admissionArgs(configPath, root), "-allow-destination", "opencode/https://opencode.invalid/zen/go", "-no-editor"), "-p", "say done"),
		in, shared, shared, runHooks{startAutoIndex: func() func() {
			atStart, _ = shared.Seek(0, io.SeekCurrent)
			return func() {}
		}})
	out := readRunTestFile(t, shared)
	if err != nil {
		t.Fatalf("run: %v\n%s", err, out)
	}
	servers, golem, prompt := strings.Index(out, "── model servers"), strings.Index(out, "── golem"), strings.Index(out, promptText)
	if servers < 0 || golem < servers || prompt < golem {
		t.Fatalf("order servers=%d golem=%d prompt=%d:\n%s", servers, golem, prompt, out)
	}
	if section := out[golem:prompt]; !strings.HasSuffix(section, "\n\n") || strings.HasSuffix(section, "\n\n\n") || strings.Contains(section, "\n\n") && strings.Index(section, "\n\n") != len(section)-2 {
		t.Errorf("golem section is not followed by exactly one blank line before the prompt:\n%q", section)
	}
	if atStart < int64(golem) || atStart > int64(prompt) {
		t.Errorf("auto-index started at byte %d, want after the golem section (%d) and before the prompt (%d)", atStart, golem, prompt)
	}
}

// Headless stderr: commands, then notes, one blank line between blocks, no
// golem section and no REPL-only advice; -plan prints no commands line.
func TestHeadlessStderrShape(t *testing.T) {
	spacingEnv(t)
	cfg, _ := spacingConfig(t)
	root := t.TempDir()
	stageInterruptedUndo(t, root)
	_, stderr, _ := runView(t, "", runHooks{}, viewArgs(cfg, root, "-p", "say done", "-allow-tool", "run_command", "-allow-tool", "write_file")...)
	c, n := strings.Index(stderr, "\ncommands: "), strings.Index(stderr, "\nnote: ")
	if c < 0 || n < c {
		t.Fatalf("commands then notes, got commands=%d note=%d:\n%s", c, n, stderr)
	}
	if !strings.Contains(stderr, "\n\ncommands: ") || strings.Contains(stderr, "\n\n\n") {
		t.Errorf("commands block is not one blank line below the previous block:\n%q", stderr)
	}
	if strings.Contains(stderr, "── golem") || strings.Contains(stderr, "/allow-exec") {
		t.Errorf("headless stderr carries the golem section or REPL-only advice:\n%s", stderr)
	}

	spacingEnv(t)
	cfg, _ = spacingConfig(t)
	root = t.TempDir()
	_, stderr, _ = runView(t, "", runHooks{}, viewArgs(cfg, root, "-plan", filepath.Join(root, "missing-plan"), "-approve-plan-edits", "-approve-plan-gates")...)
	if strings.Contains(stderr, "commands: ") || strings.Contains(stderr, "── golem") {
		t.Errorf("-plan stderr:\n%s", stderr)
	}
}

// C10-14: AgentFlow refreshes project context before the transition, so a
// trusted AGENTS.md changed after setup fails the run without a details block,
// and the failure is reported once.
func TestAgentflowTrustRefreshBeforeTransition(t *testing.T) {
	spacingEnv(t)
	cfg, _ := spacingConfig(t)
	root := t.TempDir()
	writeTrustDocument(t, root, "agentflow-A")
	args := dropFlags(viewArgs(cfg, root, "-v", "-trust-project-context", trustFixtureDigest(t, root),
		"-plan", filepath.Join(root, "missing-plan"), "-approve-plan-edits", "-approve-plan-gates"), "-no-project-context")
	_, stderr, err := runView(t, "", runHooks{afterSessionReady: func(*replSession) error { writeTrustDocument(t, root, "agentflow-B"); return nil }}, args...)
	if err == nil || !strings.Contains(err.Error(), "project context untrusted") {
		t.Fatalf("run = %v, want the trust failure:\n%s", err, stderr)
	}
	if !strings.Contains(stderr, "not injected") || strings.Contains(stderr, "── details") {
		t.Errorf("want the changed manifest and no details block:\n%s", stderr)
	}
	if all := stderr + fatalLine(err, repairFacts{}, consoleStyle{false, 80}); strings.Count(all, "project context untrusted") != 1 {
		t.Errorf("the trust failure is reported %d times:\n%s", strings.Count(all, "project context untrusted"), all)
	}
}

// The auto-index job of -plan starts after the details block printed.
func TestIndexerAfterTransition(t *testing.T) {
	spacingEnv(t)
	cfg, _ := spacingConfig(t)
	root := t.TempDir()
	in, out, errf := runTestFiles(t)
	var atStart string
	_ = run(viewArgs(cfg, root, "-v", "-plan", filepath.Join(root, "missing-plan"), "-approve-plan-edits", "-approve-plan-gates"),
		in, out, errf, runHooks{startAutoIndex: func() func() {
			atStart = readRunTestFile(t, errf)
			return func() {}
		}})
	if !strings.Contains(atStart, "── details") {
		t.Errorf("auto-index started before the details block; stderr then:\n%s", atStart)
	}
}

// /allow-write and /allow-exec on a terminal REPL print the commands row
// above their permissions line.
func TestLateMountCommandsRow(t *testing.T) {
	sess := newMountSession(t, &captureCaller{answer: "ok"}, t.TempDir())
	var notices []string
	sess.notice = func(line string) { notices = append(notices, line) }
	for _, cmd := range []string{"/allow-write", "/allow-exec"} {
		notices = nil
		_ = slash(t, sess, cmd)
		if len(notices) != 2 || !strings.HasPrefix(notices[0], "commands: ") || !strings.HasPrefix(notices[1], "permissions: ") {
			t.Fatalf("%s notices = %q, want commands: then permissions:", cmd, notices)
		}
		text, _ := commandsRow(sess.runtime.EffectivePermissions(), true)
		if notices[0] != "commands: "+text {
			t.Errorf("%s commands notice = %q, want %q", cmd, notices[0], "commands: "+text)
		}
	}
	if notices[0] != "commands: not sandboxed: commands run with your files and network" {
		t.Errorf("after /allow-exec: %q", notices[0])
	}
}

// Lines this task does not convert keep printing as "warning: …" in the
// batch, before the golem section.
func TestUnconvertedWarnsUnchanged(t *testing.T) {
	spacingEnv(t)
	cfg, _ := spacingConfig(t)
	// A data directory that is a file: the capability store degrades
	// (capStoreWarn) and the feedback store cannot open (feedbackWarning).
	data := t.TempDir()
	if err := os.WriteFile(filepath.Join(data, "golem"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("XDG_DATA_HOME", data)
	_, stderr, err := runView(t, "", runHooks{}, dropFlags(viewArgs(cfg, t.TempDir(), "-feedback", "-profile", "trusted"), "-no-cap-probe", "-no-rag")...)
	if err != nil {
		t.Fatalf("run: %v\n%s", err, stderr)
	}
	golem := strings.Index(stderr, "── golem")
	for _, re := range []string{`^warning: fingerprint cache degraded`, `^warning: behavioral feedback disabled`} {
		loc := regexp.MustCompile(`(?m)` + re).FindStringIndex(stderr)
		if loc == nil || golem < 0 || loc[0] > golem {
			t.Errorf("%s not in the batch before the golem section:\n%s", re, stderr)
			continue
		}
		if got := placements(stderr, regexp.MustCompile(re)); len(got) != 1 || got[0] != "batch" {
			t.Errorf("%s in %v, want [batch]", re, got)
		}
	}
}
