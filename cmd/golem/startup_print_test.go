package main

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/kstruzzieri/go-llm/config"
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

// serveViewHTTP runs the CLI's provider requests against a handler in memory.
func serveViewHTTP(t *testing.T, handler http.HandlerFunc) {
	t.Helper()
	old := http.DefaultTransport
	t.Cleanup(func() { http.DefaultTransport = old })
	http.DefaultTransport = &http.Transport{DisableKeepAlives: true, DialContext: func(context.Context, string, string) (net.Conn, error) {
		client, server := net.Pipe()
		go func() {
			defer func() { _ = server.Close() }()
			req, err := http.ReadRequest(bufio.NewReader(server))
			if err != nil {
				return
			}
			defer func() { _ = req.Body.Close() }()
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, req)
			resp := rec.Result()
			defer func() { _ = resp.Body.Close() }()
			_ = resp.Write(server)
		}()
		return client, nil
	}}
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
	case attentionTitle.MatchString(first):
		return "attention"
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
	stageCheckpoint(t, root, true)
}

// stageCheckpoint leaves one completed checkpoint group of root, marked
// undoing when undoing is set.
func stageCheckpoint(t *testing.T, root string, undoing bool) {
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
	if undoing {
		if err := staged.markUndoing(ctx, []int64{groups[0].id}); err != nil {
			t.Fatal(err)
		}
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
		// fails marks a run meant to end in an error after the view; every
		// other run must succeed, so an absent line is never a run that
		// stopped before the view.
		fails bool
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
		}, re: `^2  ` + regexp.QuoteMeta(notesProblem) + `$`, dflt: "attention", verbose: "attention"},
		{name: "agent memory, working notes disabled, detail", args: func(t *testing.T, cfg, root, _ string) []string {
			brokenSessionStore(t)
			return dropFlags(viewArgs(cfg, root, "-agent-memory"), "-no-session")
		}, re: `^agent memory: enabled$`, verbose: "details"},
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
		}, re: `^project context: no documents$`, verbose: "details", fails: true},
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
		}, re: `^1  the input ceiling fell back to 8192 tokens: model context metadata`, dflt: "attention", verbose: "attention"},
		{name: "think ignored", args: func(t *testing.T, _, root, url string) []string {
			cfg := cfg857(t, prov857("local", url), `"agent":{"name":"agent-model","provider":"local","type":"dense","context_window":32768,"think_mode":"none","capabilities":`+full857+`}`, `"agent":"agent"`)
			return viewArgs(cfg, root, "-think", "high")
		}, re: `^1  ` + regexp.QuoteMeta(thinkProblem) + `$`, dflt: "attention", verbose: "attention"},
		{name: "auto index partial", args: func(t *testing.T, _, root, _ string) []string {
			m := newMock857(t, "agent-model", "qwen3-embedding:8b")
			seedAutoIndex(t, root, 2)
			return producerArgs(partialCfg(t, m.URL, `,"context_window":32768`), root)
		}, re: `^1  ` + regexp.QuoteMeta(partialProblem) + `$`, dflt: "attention", verbose: "attention"},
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
		}, re: `^note: an interrupted undo exists; run golem interactively with -allow-write and use /undo$`, dflt: "headless", verbose: "headless", fails: true},
		{name: "profile", args: repl("-allow-exec"), re: `^profile +trusted \(-allow-exec\)$`, dflt: "golem", verbose: "golem"},
		{name: "profile line in the REPL", args: repl("-allow-exec"), re: `^profile: `},
		{name: "profile headless", args: headless("-allow-tool", "run_command"), re: `^profile: trusted \(selected by -allow-tool\)$`, verbose: "details"},
		{name: "permissions", args: repl(), re: `^permissions: profile=inspect `, verbose: "details"},
		{name: "permissions headless", args: headless("-allow-tool", "run_command"), re: `^permissions: profile=trusted `, verbose: "details"},
		{name: "commands", args: repl(), re: `^commands +none \(inspect profile\)$`, dflt: "golem", verbose: "golem"},
		{name: "commands headless", args: headless("-allow-tool", "run_command"), re: `^commands: not sandboxed: commands run with your files and network$`, dflt: "headless", verbose: "headless"},
		{name: "commands headless, inspect", args: headless(), re: `^commands: `},
		{name: "commands headless, trusted without commands", args: headless("-profile", "trusted"), re: `^commands: `},
		{name: "planning route", args: func(_ *testing.T, cfg, root, _ string) []string {
			return viewArgs(cfg, root, "-goal", "fix it", "-approve-plan-lock")
		}, re: `^planning route: using defaults.agent$`, verbose: "details", fails: true},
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
				_, stderr, err := runView(t, r.input, runHooks{startAutoIndex: func() func() { return func() {} }}, args...)
				if err != nil && !r.fails {
					t.Fatalf("%s: run = %v, want success; stderr:\n%s", r.name, err, stderr)
				}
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
	// fixed details and the start details (#857 PR 3 retired the batch). (The consult row's run is
	// consult_test.go's, which needs a Unix fixture.) The degraded forms are
	// recorded as problems where golem decides them, so no classifier sees
	// them; the rows above run them.
	const (
		consult = "consult: 1 consultant"
		mcp     = "mcp: attached 1 tool(s) from 1 configured server(s)"
		healthy = "retrieve: auto index, 3 sources, ollama/nomic, updated 2026-01-01; refresh in background"
		warming = "retrieve: auto-index warming in background"
	)
	for _, tc := range []struct {
		name, line, want string
		info             startupInfo
	}{
		{"consult", consult, "fixed", startupInfo{consultLine: consult}},
		{"mcp", mcp, "fixed", startupInfo{mcpLine: mcp}},
		{"retrieve unavailable", "retrieve unavailable: no RAG index configured", "start", startupInfo{retrieveOmitted: true}},
		{"retrieve healthy", healthy, "start", startupInfo{retrieveLine: healthy}},
		{"retrieve warming", warming, "start", startupInfo{retrieveLine: warming}},
	} {
		t.Run("classifier/"+tc.name, func(t *testing.T) {
			got := map[string][]string{"fixed": startupFixedDetails(tc.info), "start": startupStartDetails(tc.info)}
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
			t.Fatalf("explicit index not admitted: %+v", got.issue)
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
// the model-server section, the golem section, the needs-attention block (the
// summarize provider at opencode.invalid fails its model list, #857 C5), the
// /status hint one block below it, one blank line, then the stdout prompt; the
// auto-index job starts after the golem section.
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
	section := out[golem:prompt]
	if !strings.HasSuffix(section, "\n\n"+hintText+"\n\n") || strings.Count(section, "\n\n") != 3 || strings.Contains(section, "\n\n\n") {
		t.Errorf("golem section is not followed by one attention block, the hint, then exactly one blank line before the prompt:\n%q", section)
	}
	if a := attentionOf(section); !strings.HasPrefix(a, "── 1 needs attention") || !strings.Contains(a, "opencode") || !strings.Contains(a, "Requests for summaries may fail.") {
		t.Errorf("attention block:\n%s", a)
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
// above their permissions line. On the host runtime the row is the
// emphasized disclosure, yellow bold in the stderr style the startup view
// stored, and plain before any was stored.
func TestLateMountCommandsRow(t *testing.T) {
	const (
		verifierOnly = "post-write verifier only · not sandboxed: commands run with your files and network"
		host         = "not sandboxed: commands run with your files and network"
	)
	for _, tc := range []struct {
		name        string
		style       consoleStyle
		write, exec string
	}{
		{"colored stderr", consoleStyle{color: true, width: 80}, "commands: \x1b[1;33m" + verifierOnly + "\x1b[0m", "commands: \x1b[1;33m" + host + "\x1b[0m"},
		{"no style stored", consoleStyle{}, "commands: " + verifierOnly, "commands: " + host},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			// An armed verifier, so /allow-write alone runs commands on the host.
			writeGolemJSON(t, root, `{"verify":{"argv":["/bin/sh","-c","true"]}}`)
			sess := newMountSession(t, &captureCaller{answer: "ok"}, root)
			sess.noticeStyle = tc.style
			var notices []string
			sess.notice = func(line string) { notices = append(notices, line) }
			for _, step := range []struct{ cmd, want string }{{"/allow-write", tc.write}, {"/allow-exec", tc.exec}} {
				notices = nil
				_ = slash(t, sess, step.cmd)
				if len(notices) != 2 || notices[0] != step.want || !strings.HasPrefix(notices[1], "permissions: ") {
					t.Errorf("%s notices = %q, want %q then permissions:", step.cmd, notices, step.want)
				}
			}
		})
	}
}

// The capability, auto-index and feedback stores, once batch warnings, are
// problems (#857 PR 3): each its own entry, nothing left in the batch.
func TestStoreWarnsAreProblems(t *testing.T) {
	if runtime.GOOS == "windows" {
		// The order below needs the automatic index's path refused before
		// admission, by the path guard's error for a path through a regular
		// file. Windows reports that path as not found, which the guard walks
		// past, so the index fails later, at its open.
		t.Skip("a path through a regular file is not a path-guard error on Windows")
	}
	spacingEnv(t)
	cfg, _ := spacingConfig(t)
	// A data directory that is a file: the capability store degrades and the
	// feedback store cannot open.
	data := t.TempDir()
	if err := os.WriteFile(filepath.Join(data, "golem"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("XDG_DATA_HOME", data)
	root := t.TempDir()
	_, stderr, err := runView(t, "", runHooks{}, dropFlags(viewArgs(cfg, root, "-feedback", "-profile", "trusted"), "-no-cap-probe", "-no-rag")...)
	if err != nil {
		t.Fatalf("run: %v\n%s", err, stderr)
	}
	// The stores are keyed by the canonical workspace.
	canonical, err := filepath.EvalSymlinks(root)
	if err != nil {
		t.Fatal(err)
	}
	fb, err := feedbackDBPath(func(string) string { return data }, canonical)
	if err != nil {
		t.Fatal(err)
	}
	index, _, err := indexDBPath(func(string) string { return data }, canonical)
	if err != nil {
		t.Fatal(err)
	}
	block := flat(attentionOf(stderr))
	for _, want := range []string{
		"── 3 need attention",
		// The automatic index's path is settled before admission, so its
		// entry is recorded first.
		entryFlat("1  the automatic workspace index is off: "+index+" could not be opened", "Golem uses file and search tools instead.",
			"check that "+filepath.Dir(index)+" is writable, then restart golem"),
		entryFlat("2  capability check results last for this run only: "+filepath.Join(data, "golem", "fingerprints.db")+" could not be opened",
			"Check results are not kept after this run.", "check that "+filepath.Join(data, "golem")+" is writable, then restart golem"),
		entryFlat("3  behavioral feedback is off: "+fb+" could not be opened", "Golem works without feedback ranking.", "check "+fb+", or drop -feedback"),
	} {
		if !strings.Contains(block, flat(want)) {
			t.Errorf("needs attention lacks %q:\n%s", want, stderr)
		}
	}
	for _, old := range []string{"warning: fingerprint cache", "warning: retrieve auto-index", "warning: automatic workspace index", "warning: behavioral feedback"} {
		if strings.Contains(stderr, old) {
			t.Errorf("%q still prints:\n%s", old, stderr)
		}
	}
}

// These cover the problems (#857 PR 2b): needs attention, the startup
// chain outcomes, the split producers and the failure flush.

// attentionTitle matches the first line of a needs-attention block, REPL or
// headless.
var attentionTitle = regexp.MustCompile(`(?m)^(── \d+ needs? attention|golem: \d+ needs? attention)`)

// attentionOf is stderr's needs-attention block, its title to the next blank
// line; "" when there is none.
func attentionOf(stderr string) string {
	loc := attentionTitle.FindStringIndex(stderr)
	if loc == nil {
		return ""
	}
	block := stderr[loc[0]:]
	if i := strings.Index(block, "\n\n"); i >= 0 {
		block = block[:i+1]
	}
	return block
}

// detailsOf is stderr's -v details block; "" when there is none.
func detailsOf(stderr string) string {
	i := strings.Index(stderr, "── details")
	if i < 0 {
		return ""
	}
	block := stderr[i:]
	if j := strings.Index(block, "\n\n"); j >= 0 {
		block = block[:j+1]
	}
	return block
}

// missingFallbackCfg is a local agent role on agent-model whose fallback
// roles fb1, fb2, ... name the given models, which the mock does not list.
func missingFallbackCfg(t *testing.T, url string, missing ...string) string {
	t.Helper()
	var roles, models []string
	for i, m := range missing {
		role := fmt.Sprintf("fb%d", i+1)
		roles = append(roles, role)
		models = append(models, model857(role, m, "local", full857))
	}
	agent := fallbacks857(model857("agent", "agent-model", "local", full857), roles...)
	return cfg857(t, prov857("local", url), strings.Join(append([]string{agent}, models...), ","), `"agent":"agent"`)
}

// noHooks runs past the transition without an auto-index job.
var noHooks = runHooks{startAutoIndex: func() func() { return func() {} }}

func TestCleanChainNoAttention(t *testing.T) {
	for _, extra := range [][]string{nil, {"-v"}, {"-p", "say done"}, {"-p", "say done", "-v"}} {
		spacingEnv(t)
		cfg, _ := spacingConfig(t)
		_, stderr, err := runView(t, "", noHooks, viewArgs(cfg, t.TempDir(), extra...)...)
		if err != nil {
			t.Fatalf("%v: run: %v\n%s", extra, err, stderr)
		}
		if strings.Contains(stderr, "attention") {
			t.Errorf("%v: a clean config printed a needs-attention section:\n%s", extra, stderr)
		}
	}
}

// Spec section 6's case: two fallbacks the provider does not list are one
// entry.
func TestMissingFallbacksOneEntry(t *testing.T) {
	spacingEnv(t)
	m := newMock857(t, "agent-model")
	_, stderr, err := runView(t, "", noHooks, viewArgs(missingFallbackCfg(t, m.URL, "gone-a", "gone-b"), t.TempDir())...)
	if err != nil {
		t.Fatalf("run: %v\n%s", err, stderr)
	}
	block := attentionOf(stderr)
	if !strings.HasPrefix(block, "── 1 needs attention ") {
		t.Fatalf("no one-entry section:\n%s", stderr)
	}
	if want := "1 local doesn't list 2 fallback models: gone-a, gone-b Golem works without them. Fix: in "; !strings.Contains(flat(block), want) ||
		!strings.HasSuffix(flat(block), ", set fb1 and fb2 to model names local lists, or remove them from the fallback lists") ||
		!strings.Contains(block, "\n1  local doesn't list") {
		t.Errorf("entry:\n%s", block)
	}
	if strings.Count(stderr, "doesn't list") != 1 || strings.Contains(stderr, "agent fallback") {
		t.Errorf("the missing fallbacks are not reported once, as the entry:\n%s", stderr)
	}
	golem := strings.Index(stderr, "── golem")
	if at := strings.Index(stderr, block); golem < 0 || at < golem {
		t.Errorf("the section is not after the golem section:\n%s", stderr)
	}
}

// A missing primary with a passing fallback: the primary row still names the
// configured head, and the entry says golem works without it.
func TestMissingPrimaryPassingFallback(t *testing.T) {
	spacingEnv(t)
	m := newMock857(t, "agent-model")
	agent := fallbacks857(model857("agent", "gone-model", "local", full857), "fb1")
	cfg := cfg857(t, prov857("local", m.URL), agent+","+model857("fb1", "agent-model", "local", full857), `"agent":"agent"`)
	_, stderr, err := runView(t, "", noHooks, viewArgs(cfg, t.TempDir())...)
	if err != nil {
		t.Fatalf("run: %v\n%s", err, stderr)
	}
	if !regexp.MustCompile(`(?m)^primary +agent · gone-model on local \(local\)$`).MatchString(stderr) {
		t.Errorf("the primary row does not name the configured head:\n%s", stderr)
	}
	if block := attentionOf(stderr); !strings.Contains(flat(block), "1 local doesn't list the primary model gone-model Golem works without it. Fix: in ") ||
		!strings.HasSuffix(flat(block), ", set agent to a model name local lists") {
		t.Errorf("entry:\n%s", block)
	}
}

// deferredCfg is a capable head with a listed fallback that declares no
// tool_call: with capability checks on, its check is deferred.
func deferredCfg(t *testing.T, url string) string {
	agent := fallbacks857(model857("agent", "agent-model", "local", full857), "fb1")
	return cfg857(t, prov857("local", url), agent+","+model857("fb1", "fb-model", "local", weak857), `"agent":"agent"`)
}

// A deferred fallback is a note, listed as deferred under -v, never counted.
func TestDeferredStartupEntryIsNote(t *testing.T) {
	const note = "local/fb-model (fallback 1) will be checked before golem first routes to it"
	for _, tc := range []struct {
		name, kind string
		extra      []string
		want       string
	}{
		{"repl", "golem", nil, `^note +` + regexp.QuoteMeta(note) + `$`},
		{"headless", "headless", []string{"-p", "say done"}, `^note: ` + regexp.QuoteMeta(note) + `$`},
	} {
		for _, verbose := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/v=%v", tc.name, verbose), func(t *testing.T) {
				spacingEnv(t)
				m := newMock857(t, "agent-model", "fb-model")
				args := dropFlags(viewArgs(deferredCfg(t, m.URL), t.TempDir(), tc.extra...), "-no-cap-probe")
				if verbose {
					args = append(args, "-v")
				}
				_, stderr, err := runView(t, "", noHooks, args...)
				if err != nil {
					t.Fatalf("run: %v\n%s", err, stderr)
				}
				if got := placements(stderr, regexp.MustCompile(tc.want)); len(got) != 1 || got[0] != tc.kind {
					t.Errorf("deferred note in %v, want [%s]:\n%s", got, tc.kind, stderr)
				}
				if strings.Contains(stderr, "attention") || strings.Contains(stderr, "probed on first use") {
					t.Errorf("the deferred entry is counted or printed as a warning:\n%s", stderr)
				}
				if d := detailsOf(stderr); verbose != strings.Contains(d, "tool-capability check at startup\n  primary    agent · local/agent-model  passed\n  fallback 1 fb1 · local/fb-model  deferred\n") {
					t.Errorf("-v chain listing (verbose=%v):\n%s", verbose, d)
				}
			})
		}
	}
}

// dispatchCfg is an agent role whose fallback fb1 names gone-model and an
// analysis role on dispatch-model whose fallback dfb names gone-d.
func dispatchCfg(t *testing.T, url string) string {
	analysis := fallbacks857(model857("analysis", "dispatch-model", "local", full857), "dfb")
	return cfg857(t, prov857("local", url), strings.Join([]string{
		fallbacks857(model857("agent", "agent-model", "local", full857), "fb1"), model857("fb1", "gone-model", "local", full857),
		analysis, model857("dfb", "gone-d", "local", full857)}, ","), `"agent":"agent","analysis":"analysis"`)
}

// A passing -dispatch-role chain with a missing fallback is a counted entry
// worded for dispatched children, after the agent chain's; -v lists both
// checks.
func TestDispatchEntryAtSuccessfulStartup(t *testing.T) {
	spacingEnv(t)
	m := newMock857(t, "agent-model", "dispatch-model")
	_, stderr, err := runView(t, "", noHooks, viewArgs(dispatchCfg(t, m.URL), t.TempDir(), "-dispatch", "-dispatch-role", "analysis", "-v")...)
	if err != nil {
		t.Fatalf("run: %v\n%s", err, stderr)
	}
	block := flat(attentionOf(stderr))
	agent, dispatch := strings.Index(block, "1 local doesn't list fallback model gone-model Golem works without it."), strings.Index(block, "2 local doesn't list fallback model gone-d Dispatched children work without it.")
	if !strings.HasPrefix(block, "── 2 need attention") || agent < 0 || dispatch < agent {
		t.Errorf("entries:\n%s", attentionOf(stderr))
	}
	if d := detailsOf(stderr); !strings.Contains(d, "tool-capability check at startup\n  primary    agent · local/agent-model  passed\n  fallback 1 fb1 · local/gone-model  not listed\n"+
		"tool-capability check at startup (dispatch)\n  primary    analysis · local/dispatch-model  passed\n  fallback 1 dfb · local/gone-d  not listed\n") {
		t.Errorf("-v chain listing:\n%s", d)
	}
	// Spec section 6 step 5: golem section, details, needs attention, hint.
	inOrder(t, stderr, "── golem", "── details", "── 2 need attention", hintText)
}

// inOrder fails unless each of firsts starts a line of s, each after the
// one before it.
func inOrder(t *testing.T, s string, firsts ...string) {
	t.Helper()
	prev := -1
	for _, f := range firsts {
		i := strings.Index("\n"+s, "\n"+f)
		if i <= prev {
			t.Errorf("%q starts no line after the one before it (want %q in order):\n%s", f, firsts, s)
			return
		}
		prev = i
	}
}

// Review Focus 2: the agent chain passes with a missing fallback, then the
// dispatch chain fails. The agent entry prints once, through the flush, then
// main's dispatch fatal once, a blank line below it.
func TestDispatchFatalAfterAgentProblems(t *testing.T) {
	m := newMock857(t, "agent-model", "dispatch-model")
	cfg := cfg857(t, prov857("local", m.URL), strings.Join([]string{
		fallbacks857(model857("agent", "agent-model", "local", full857), "fb1"), model857("fb1", "gone-model", "local", full857),
		model857("analysis", "dispatch-model", "local", weak857)}, ","), `"agent":"agent","analysis":"analysis"`)
	exit, _, stderr := runMainOutputs(t, headless857(t, cfg, "-no-cap-probe", "-dispatch", "-dispatch-role", "analysis")...)
	if exit != 2 {
		t.Errorf("exit = %d, want 2 (a dispatch capability gap)", exit)
	}
	const entry = "golem: 1 needs attention\n   1  local doesn't list fallback model gone-model\n      Golem works without it.\n"
	const fatal = "\n\ngolem: the dispatch chain failed its tool-capability check\n"
	if strings.Count(stderr, entry) != 1 || strings.Count(stderr, "gone-model") != 1 {
		t.Errorf("the agent entry is not printed once:\n%s", stderr)
	}
	if strings.Count(stderr, "the dispatch chain failed") != 1 || strings.Count(stderr, "Golem does not start.") != 1 {
		t.Errorf("the dispatch fatal is not printed once:\n%s", stderr)
	}
	if a, f := strings.Index(stderr, entry), strings.Index(stderr, fatal); a < 0 || f < a {
		t.Errorf("want the entry, then a blank line and main's fatal:\n%s", stderr)
	}
	if strings.Contains(stderr, "── golem") || strings.Contains(stderr, "commands: ") {
		t.Errorf("a failed startup printed the golem section or its headless lines:\n%s", stderr)
	}
}

// Review Focus 2: a missing fallback, then a real late setup failure through
// main (the trace directory is a file): the entries once, no golem section,
// main's fatal line once, a blank line below them.
func TestFailureAfterAdmissionPrintsProblems(t *testing.T) {
	m := newMock857(t, "agent-model")
	cfg := missingFallbackCfg(t, m.URL, "gone-model")
	data := t.TempDir()
	if err := os.MkdirAll(filepath.Join(data, "golem"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(data, "golem", "traces"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	in, err := os.Open(os.DevNull)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = in.Close() }()
	_, out, errOut := runTestFiles(t)
	exit := runGolemMainFiles(t, in, out, errOut, []string{"XDG_DATA_HOME=" + data}, viewArgs(cfg, t.TempDir(), "-trace")...)
	stderr := readRunTestFile(t, errOut)
	if exit != 1 {
		t.Errorf("exit = %d, want 1", exit)
	}
	block := attentionOf(stderr)
	if strings.Count(stderr, "── 1 needs attention") != 1 || !strings.Contains(block, "\n1  local doesn't list fallback model gone-model\n   Golem works without it.\n") {
		t.Errorf("the entry is not printed once:\n%s", stderr)
	}
	if strings.Contains(stderr, "── golem") {
		t.Errorf("a failed startup printed the golem section:\n%s", stderr)
	}
	fatal := strings.Index(stderr, "\ngolem: observability setup: ") + 1 // one prefix (#896)
	if strings.Count(stderr, "observability setup") != 1 || strings.Contains(stderr, "golem: golem: ") || fatal < strings.Index(stderr, block)+len(block) || !strings.HasSuffix(stderr[:fatal], block+"\n") {
		t.Errorf("want the section, one blank line, then main's fatal line once:\n%q", stderr)
	}
}

// failingTurnServer lists agent-model and fails every turn with a 500.
func failingTurnServer(t *testing.T) string {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/models" {
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"data":[{"id":"agent-model"}]}`)
			return
		}
		http.Error(w, "down", http.StatusInternalServerError)
	}))
	t.Cleanup(srv.Close)
	return srv.URL
}

// A -p turn that fails after the transition does not print the problems a
// second time.
func TestFailingTurnPrintsProblemsOnce(t *testing.T) {
	spacingEnv(t)
	_, stderr, err := runView(t, "", runHooks{}, viewArgs(missingFallbackCfg(t, failingTurnServer(t), "gone-model"), t.TempDir(), "-p", "say done")...)
	if err == nil {
		t.Fatalf("the turn did not fail:\n%s", stderr)
	}
	if n := strings.Count(stderr, "golem: 1 needs attention"); n != 1 {
		t.Errorf("the section printed %d times, want once:\n%s", n, stderr)
	}
}

// partialCfg is a local agent role (agentExtra spliced into its entry) and a
// local embedding model, so root's auto index can be seeded and found.
func partialCfg(t *testing.T, url, agentExtra string) string {
	return cfg857(t, prov857("local", url),
		`"agent":{"name":"agent-model","provider":"local","type":"dense"`+agentExtra+`,"capabilities":`+full857+`},`+
			`"embedding":{"name":"qwen3-embedding:8b","provider":"local","type":"embedding","dimensions":768,"capabilities":["embed"]}`,
		`"agent":"agent","embedding":"embedding"`)
}

// seedAutoIndex seeds root's auto index for the local embedding model and,
// when errs > 0, records its last run as partial with errs errors.
func seedAutoIndex(t *testing.T, root string, errs int) {
	t.Helper()
	canonical, err := filepath.EvalSymlinks(root)
	if err != nil {
		t.Fatal(err)
	}
	dbPath, wsID, err := indexDBPathForWorkspace(os.Getenv, canonical)
	if err != nil {
		t.Fatal(err)
	}
	seedIndex(t, dbPath, wsID, "local/qwen3-embedding:8b")
	if errs == 0 {
		return
	}
	sc, err := readSidecar(sidecarPath(dbPath))
	if err != nil {
		t.Fatal(err)
	}
	sc.Status, sc.ErrorCount = "partial", errs
	if err := writeSidecar(sidecarPath(dbPath), sc); err != nil {
		t.Fatal(err)
	}
}

// producerArgs is a REPL on root with retrieval, the auto index, sessions
// and memory on, under the trusted profile; extra flags follow.
func producerArgs(cfg, root string, extra ...string) []string {
	return dropFlags(viewArgs(cfg, root, append([]string{"-profile", "trusted"}, extra...)...), "-no-rag", "-no-auto-index", "-no-session", "-no-memory")
}

const (
	thinkProblem    = "-think was ignored: local/agent-model does not support thinking"
	ceilingProblem  = "the input ceiling fell back to 8192 tokens: model context metadata unavailable for local/agent-model"
	partialProblem  = "the auto index is partial: 1 source, 2 errors in the last run"
	notesProblem    = "agent memory can't save working notes: the session store did not open"
	partialRepair   = "Fix: rerun golem index for this workspace (see docs/golem.md, Workspace RAG index)"
	thinkDegraded   = "-think ignored"
	notesDegraded   = "working notes disabled"
	partialDegraded = "retrieve: auto index is partial"
)

// degradedRun is a REPL in a fresh root whose every degraded producer fires:
// a ThinkNone model under -think, no context window, a partial auto index and
// a session store that cannot open under -agent-memory.
func degradedRun(t *testing.T, root string, extra ...string) string {
	t.Helper()
	spacingEnv(t)
	brokenSessionStore(t)
	m := newMock857(t, "agent-model", "qwen3-embedding:8b")
	seedAutoIndex(t, root, 2)
	args := producerArgs(partialCfg(t, m.URL, `,"think_mode":"none"`), root, append([]string{"-think", "high", "-agent-memory"}, extra...)...)
	_, stderr, err := runView(t, "", noHooks, args...)
	if err != nil {
		t.Fatalf("run: %v\n%s", err, stderr)
	}
	return stderr
}

// C11-4: each of the four degraded forms is now a counted entry, still
// visible by default and printed exactly once, in recorded order; none stays
// in the batch in its old text. The session store that working notes need is
// its own entry, before them (#857 PR 3).
func TestDegradedLinesStayVisible(t *testing.T) {
	stderr := degradedRun(t, t.TempDir())
	block := attentionOf(stderr)
	if !strings.HasPrefix(block, "── 5 need attention ") {
		t.Fatalf("want five counted entries:\n%s", stderr)
	}
	at := -1
	for i, h := range []string{thinkProblem, ceilingProblem, partialProblem, "saved sessions are off:", notesProblem} {
		n := fmt.Sprintf("%d  ", i+1)
		j := strings.Index(flat(block), flat(n+h))
		if j < at || strings.Count(flat(stderr), flat(h)) != 1 {
			t.Errorf("entry %d %q missing, out of order or repeated:\n%s", i+1, h, block)
		}
		at = j
	}
	for _, old := range []string{thinkDegraded, notesDegraded, partialDegraded, "safe fallback", "session disabled"} {
		if strings.Contains(stderr, old) {
			t.Errorf("the degraded line %q still prints:\n%s", old, stderr)
		}
	}
}

// The mixed producers are split: the think ignore, a partial index and
// working notes disabled each give a problem and leave the batch, while their
// healthy forms give -v details only.
func TestMixedProducersSplit(t *testing.T) {
	stderr := degradedRun(t, t.TempDir(), "-v")
	for _, h := range []string{thinkProblem, partialProblem, notesProblem} {
		if got := placements(stderr, regexp.MustCompile(regexp.QuoteMeta(h))); len(got) != 1 || got[0] != "attention" {
			t.Errorf("%q in %v, want [attention]:\n%s", h, got, stderr)
		}
	}
	if d := detailsOf(stderr); !strings.Contains(d, "\nagent memory: enabled\n") || strings.Contains(d, "retrieve: ") {
		t.Errorf("degraded details: want agent memory enabled and no retrieve line:\n%s", d)
	}

	// Healthy: thinking on a model that supports it, a complete index and a
	// session that opens give details and no problem.
	spacingEnv(t)
	m := newMock857(t, "agent-model", "qwen3-embedding:8b")
	root := t.TempDir()
	seedAutoIndex(t, root, 0)
	_, healthy, err := runView(t, "", noHooks, producerArgs(partialCfg(t, m.URL, `,"context_window":32768,"think_mode":"toggle"`), root, "-think", "high", "-agent-memory", "-v")...)
	if err != nil {
		t.Fatalf("run: %v\n%s", err, healthy)
	}
	if strings.Contains(healthy, "attention") {
		t.Errorf("a healthy run printed problems:\n%s", healthy)
	}
	d := detailsOf(healthy)
	for _, re := range []string{`(?m)^agent memory: enabled$`, `(?m)^retrieve: auto index, 1 sources, local/qwen3-embedding:8b, updated \S+; refresh in background$`, `(?m)^input ceiling: \d+ tokens \(chain minimum\)$`} {
		if !regexp.MustCompile(re).MatchString(d) {
			t.Errorf("details lack %s:\n%s", re, d)
		}
	}

	// The producers decide where golem does: typed, beside today's text.
	_, ignored, err := resolveThinkOptions(context.Background(), &thinkFakeReg{byKey: map[provider.ModelKey]provider.ThinkMode{{Provider: "p", Model: "m"}: provider.ThinkNone}}, []string{"p/m"}, "on")
	if err != nil || ignored == nil || ignored.model != "p/m" || ignored.notice() != "think: model p/m does not support thinking; -think ignored" {
		t.Errorf("think ignore = %+v", ignored)
	}
	if line, disabled := agentMemoryNotice(true, false); line != "agent memory: enabled" || !disabled {
		t.Errorf("agentMemoryNotice(true, false) = %q, %v", line, disabled)
	}
}

// Decision 4: the partial-index repair names golem index and the docs, and
// never the workspace path or a flag, even for a root a shell would split or
// run.
func TestPartialIndexRepairHasNoPath(t *testing.T) {
	root := filepath.Join(t.TempDir(), "a b $(x)")
	if err := os.Mkdir(root, 0o700); err != nil {
		t.Fatal(err)
	}
	spacingEnv(t)
	m := newMock857(t, "agent-model", "qwen3-embedding:8b")
	seedAutoIndex(t, root, 2)
	_, stderr, err := runView(t, "", noHooks, producerArgs(partialCfg(t, m.URL, `,"context_window":32768`), root)...)
	if err != nil {
		t.Fatalf("run: %v\n%s", err, stderr)
	}
	block := attentionOf(stderr)
	if !strings.Contains(flat(block), "1 "+partialProblem+" Retrieval uses the partial index. "+partialRepair) {
		t.Fatalf("entry:\n%s", block)
	}
	for _, bad := range []string{"a b", "$(x)", "-rag-db", "-root"} {
		if strings.Contains(block, bad) {
			t.Errorf("the entry names %q:\n%s", bad, block)
		}
	}
	b, err := os.ReadFile(filepath.Join("..", "..", "docs", "golem.md"))
	if err != nil || !regexp.MustCompile(`(?m)^#+ Workspace RAG index$`).Match(b) {
		t.Errorf("docs/golem.md has no Workspace RAG index heading (%v)", err)
	}
}

// An explicit -input-ceiling is a -v detail, never a problem, even where the
// derived one would fall back.
func TestExplicitCeilingIsDetail(t *testing.T) {
	spacingEnv(t)
	m := newMock857(t, "agent-model")
	cfg := cfg857(t, prov857("local", m.URL), `"agent":{"name":"agent-model","provider":"local","type":"dense","capabilities":`+full857+`}`, `"agent":"agent"`)
	_, stderr, err := runView(t, "", noHooks, viewArgs(cfg, t.TempDir(), "-input-ceiling", "4096", "-v")...)
	if err != nil {
		t.Fatalf("run: %v\n%s", err, stderr)
	}
	if strings.Contains(stderr, "attention") || !strings.Contains(detailsOf(stderr), "\ninput ceiling: 4096 tokens (explicit)\n") {
		t.Errorf("stderr:\n%s", stderr)
	}
}

// /edit without a data directory is a counted problem, its cause never the
// dataDirBase error text.
func TestEditUnavailableProblem(t *testing.T) {
	spacingEnv(t)
	t.Setenv("HOME", "")
	t.Setenv("XDG_DATA_HOME", "")
	cfg, _ := spacingConfig(t)
	// Recipes from a folder of their own: without HOME, macOS has no config
	// folder, which is a problem of its own (B16).
	_, stderr, err := runView(t, "", storeHooks(t), viewArgs(cfg, t.TempDir(), "-input-ceiling", "4096")...)
	if err != nil {
		t.Fatalf("run: %v\n%s", err, stderr)
	}
	block := attentionOf(stderr)
	if want := "── 1 needs attention"; !strings.HasPrefix(block, want) ||
		!strings.Contains(block, "\n1  golem could not find its data directory\n   Off: /edit drafts.\n   Golem works without them.\n   Fix: set HOME or XDG_DATA_HOME to an absolute path, then restart golem\n") {
		t.Errorf("entry:\n%s", stderr)
	}
	if strings.Contains(stderr, "cannot locate") || strings.Contains(stderr, "/edit unavailable") {
		t.Errorf("the data-directory error text is printed:\n%s", stderr)
	}
}

// recipesRun runs a REPL whose commands directory is dir, with input, and
// returns stdout and stderr.
func recipesRun(t *testing.T, dir, input string) (stdout, stderr string) {
	t.Helper()
	cfg, _ := spacingConfig(t)
	stdout, stderr, err := runView(t, input, runHooks{afterSessionReady: func(s *replSession) error {
		s.commandsDir = dir
		return nil
	}}, viewArgs(cfg, t.TempDir())...)
	if err != nil {
		t.Fatalf("run: %v\n%s", err, stderr)
	}
	return stdout, stderr
}

// A recipe named like a built-in command is a counted problem whose repair
// names the recipe file, shortened and cleaned; no recipes: line prints.
func TestReservedRecipeNameProblem(t *testing.T) {
	spacingEnv(t)
	dir := filepath.Join(os.Getenv("HOME"), "cmds\u202e")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	r := reviewRecipe()
	r.Name = "help"
	writeRecipe(t, dir, "help.recipe.json", r)
	_, stderr := recipesRun(t, dir, "")
	block := attentionOf(stderr)
	if !strings.Contains(flat(block), `1 recipe /help clashes with a built-in command Golem works; the recipe cannot run. Fix: change "name" in ~/cmds\u202e/help.recipe.json, then run /recipes reload`) {
		t.Errorf("entry:\n%s", stderr)
	}
	if strings.Contains(stderr, "recipes: ") || strings.Contains(stderr, "\u202e") {
		t.Errorf("a recipes: line or a raw control printed:\n%s", stderr)
	}
}

// C10-G3, R12-6: two files claiming one reserved name both give collisions,
// with no duplicate recipes: line outside the section; /recipes reload keeps
// today's diagnostics for both.
func TestTwoRecipesSameReservedName(t *testing.T) {
	spacingEnv(t)
	dir := t.TempDir()
	for _, file := range []string{"a.recipe.json", "b.recipe.json"} {
		r := reviewRecipe()
		r.Name = "help"
		writeRecipe(t, dir, file, r)
	}
	stdout, stderr := recipesRun(t, dir, "/recipes reload\n")
	block := flat(attentionOf(stderr))
	if !strings.HasPrefix(block, "── 2 need attention") || !strings.Contains(block, "1 recipe /help clashes with a built-in command") ||
		!strings.Contains(block, "2 recipe /help clashes with a built-in command") || !strings.Contains(block, "a.recipe.json") || !strings.Contains(block, "b.recipe.json") {
		t.Errorf("entries:\n%s", stderr)
	}
	if strings.Contains(stderr, "recipes: ") {
		t.Errorf("a recipes: line printed at startup:\n%s", stderr)
	}
	for _, want := range []string{`recipes: recipe /help clashes with a built-in command (a.recipe.json)`, `recipes: recipe /help clashes with a built-in command (b.recipe.json)`} {
		if strings.Count(stdout, want+"\n") != 1 {
			t.Errorf("/recipes reload lacks %q:\n%s", want, stdout)
		}
	}
}

// Review Focus 5: hostile names reach the primary row, an entry and the -v
// chain listing as one escaped line each.
func TestStartupViewHostileNames(t *testing.T) {
	t.Run("bidi provider, full run", func(t *testing.T) {
		spacingEnv(t)
		m := newMock857(t, "agent-model")
		const prov = "lo\u202ecal"
		agent := fallbacks857(model857("agent", "agent-model", prov, full857), "fb1")
		cfg := cfg857(t, prov857(prov, m.URL), agent+","+model857("fb1", "gone-model", prov, full857), `"agent":"agent"`)
		_, stderr, err := runView(t, "", noHooks, viewArgs(cfg, t.TempDir(), "-v")...)
		if err != nil {
			t.Fatalf("run: %v\n%s", err, stderr)
		}
		if strings.Contains(stderr, "\u202e") {
			t.Errorf("a raw bidi control reached stderr:\n%q", stderr)
		}
		const esc = `lo\u202ecal`
		if !regexp.MustCompile(`(?m)^primary +agent · agent-model on ` + regexp.QuoteMeta(esc) + ` \(local\)$`).MatchString(stderr) {
			t.Errorf("primary row:\n%s", stderr)
		}
		// field quotes a name holding a rune it would show escaped.
		if !strings.Contains(attentionOf(stderr), "1  \""+esc+"\" doesn't list fallback model gone-model\n") {
			t.Errorf("entry:\n%s", attentionOf(stderr))
		}
		if !strings.Contains(detailsOf(stderr), "  fallback 1 fb1 · "+esc+"/gone-model  not listed\n") {
			t.Errorf("-v chain listing:\n%s", detailsOf(stderr))
		}
	})
	t.Run("newline and invalid UTF-8 at the renderer", func(t *testing.T) {
		const role, model = "r\nx", "m\n\xff"
		o := chainOutcome{chain: chainAgent, selector: "p/" + model, key: provider.ModelKey{Provider: "p", Model: model}, position: 1, chainLen: 2, roles: []string{role}, cause: outcomeNotListed}
		rf := copyFacts(t, true, false, false)
		section := renderNeedsAttention(consoleStyle{false, 200}, outcomeEntries(groupOutcomes([]chainOutcome{o}, rf, false), callerStartup, rf), true, "")
		sess := &replSession{selection: modelSelection{requested: role, requestedKind: selectorRole, chain: []string{"p/" + model}}}
		for name, text := range map[string]string{
			"section": section, "chain line": outcomeChainLine(o, time.Time{}), "primary row": partsText(primaryParts(sess)),
			"headless": renderHeadlessAttention(consoleStyle{false, 200}, outcomeEntries(groupOutcomes([]chainOutcome{o}, rf, false), callerStartup, rf), true),
		} {
			if !utf8.ValidString(text) || strings.Contains(text, "m\n") || strings.Contains(text, "r\nx") || !strings.Contains(text, `\n`) {
				t.Errorf("%s = %q, want the names on one escaped line", name, text)
			}
		}
	})
	// A provider name with a line break is refused before the view (the
	// destination check). Invalid UTF-8 in models.json is refused at config
	// parse (#899), while a genuine U+FFFD still loads and reaches the view.
	t.Run("such provider names never reach the view raw", func(t *testing.T) {
		raw := func(s string) string { return strings.ReplaceAll(s, `\xff`, "\xff") } // %q writes \xff, which JSON has not got
		run := func(prov string) (string, error) {
			spacingEnv(t)
			m := newMock857(t, "agent-model")
			cfg := cfg857(t, raw(prov857(prov, m.URL)), raw(model857("agent", "agent-model", prov, full857)), `"agent":"agent"`)
			_, stderr, err := runView(t, "", noHooks, viewArgs(cfg, t.TempDir())...)
			return stderr, err
		}
		if stderr, err := run("lo\ncal"); err == nil || !strings.Contains(err.Error(), "must not contain line-breaking or control characters") || strings.Contains(stderr, "── golem") {
			t.Errorf("a line break in a provider name: run = %v, stderr:\n%s", err, stderr)
		}
		if stderr, err := run("lo\xffcal"); err == nil || strings.Contains(stderr, "── golem") {
			t.Errorf("invalid UTF-8 in a provider name: run = %v, stderr:\n%q", err, stderr)
		} else if d, ok := config.DiagnosticOf(err); !ok || d.Code != config.CodeParseError || !strings.Contains(err.Error(), "invalid UTF-8 at byte offset") {
			t.Errorf("invalid UTF-8 in a provider name: diag = %+v (ok=%v) err = %v", d, ok, err)
		}
		if stderr, err := run("lo\ufffdcal"); err != nil || !utf8.ValidString(stderr) || !strings.Contains(stderr, "agent-model on lo\ufffdcal (local)") {
			t.Errorf("genuine U+FFFD in a provider name: run = %v, stderr:\n%q", err, stderr)
		}
	})
}

// Decision 11: a fatal preflight shows its entries' Detail: lines with -v,
// never the server's own text. Each of 2a's markers (C10-12: a reason phrase
// and body, a redirect's query and fragment, a malformed redirect URL) is
// answered by the only agent model's server, and none reaches the fatal
// output, with or without -v.
func TestFatalPreflightVerboseDetail(t *testing.T) {
	for _, tc := range []struct {
		name    string
		reply   func(w http.ResponseWriter, r *http.Request, n int64)
		markers []string
	}{
		{"reason phrase and body", func(w http.ResponseWriter, _ *http.Request, _ int64) {
			markerReply(w, "HTTP/1.1 500 MARKREASON\r\nContent-Type: text/plain\r\nContent-Length: 8\r\nConnection: close\r\n\r\nMARKBODY")
		}, []string{"MARKREASON", "MARKBODY"}},
		{"query and fragment", func(w http.ResponseWriter, r *http.Request, n int64) {
			if n == 1 { // the bootstrap refresh
				http.Error(w, "down", http.StatusInternalServerError)
				return
			}
			http.Redirect(w, r, "/v1/models?MARKQUERY=1#MARKFRAG", http.StatusTemporaryRedirect)
		}, []string{"MARKQUERY", "MARKFRAG"}},
		{"malformed URL", func(w http.ResponseWriter, _ *http.Request, _ int64) {
			markerReply(w, "HTTP/1.1 307 Temporary Redirect\r\nLocation: http://[MARKMALFORMED\r\nContent-Length: 0\r\nConnection: close\r\n\r\n")
		}, []string{"MARKMALFORMED"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// One server per run, so each run's first request is its refresh.
			fatal := func(extra ...string) string {
				srv, hits := markedServer(t, tc.reply)
				cfg := cfg857(t, prov857("local", srv.URL), model857("agent", "agent-model", "local", full857), `"agent":"agent"`)
				exit, stdout, stderr := runMainOutputs(t, headless857(t, cfg, append([]string{"-no-cap-probe"}, extra...)...)...)
				if tc.name == "query and fragment" {
					checkMarkedRedirectFatal(t, exit, stdout, stderr, hits.Load(), slices.Contains(extra, "-v"))
					return stderr
				}
				if exit != 1 || hits.Load() < 2 {
					t.Fatalf("exit %d after %d requests, want 1 after the refresh and the check's:\n%s", exit, hits.Load(), stderr)
				}
				fatalFrom(t, stderr, "the agent chain failed its tool-capability check")
				return stderr
			}
			plain, verbose := fatal(), fatal("-v")
			if strings.Contains(plain, "Detail:") {
				t.Errorf("Detail: without -v:\n%s", plain)
			}
			if tc.name == "reason phrase and body" && !regexp.MustCompile(`\n   Detail: model list \(GET /v1/models\) at http://127\.0\.0\.1:\d+: HTTP 500 Internal Server Error\n`).MatchString(verbose) {
				t.Errorf("no Detail: line with -v:\n%s", verbose)
			}
			for _, marker := range tc.markers {
				if strings.Contains(plain, marker) || strings.Contains(verbose, marker) {
					t.Errorf("a fatal rendering carries %s:\n%s\n----\n%s", marker, plain, verbose)
				}
			}
		})
	}
}

// bad500Cfg is a local agent role on agent-model whose fallback fb-model is
// on the provider bad, whose every request answers 500 with marked text.
func bad500Cfg(t *testing.T) string {
	t.Helper()
	bad, _ := markerServer(t)
	m := newMock857(t, "agent-model")
	agent := fallbacks857(model857("agent", "agent-model", "local", full857), "fb1")
	return cfg857(t, prov857("local", m.URL)+","+prov857("bad", bad.URL), agent+","+model857("fb1", "fb-model", "bad", full857), `"agent":"agent"`)
}

// C1: a late setup failure's flush, not the transition, shows the failed
// fallback's Detail: line with -v and none without it. The run is headless,
// so the flush's headless branch is the one pinned (the REPL branch is
// TestSafeTextMarkersConverted's).
func TestFailureFlushVerboseDetail(t *testing.T) {
	cfg := bad500Cfg(t)
	for _, verbose := range []bool{false, true} {
		t.Run(fmt.Sprintf("v=%v", verbose), func(t *testing.T) {
			data := t.TempDir()
			if err := os.MkdirAll(filepath.Join(data, "golem"), 0o700); err != nil {
				t.Fatal(err)
			}
			// The trace directory is a file: setup fails after admission.
			if err := os.WriteFile(filepath.Join(data, "golem", "traces"), nil, 0o600); err != nil {
				t.Fatal(err)
			}
			// run_command makes a transition print a commands: line, which
			// the flush never does: its absence proves the flush printed.
			args := viewArgs(cfg, t.TempDir(), "-p", "say done", "-trace", "-allow-tool", "run_command")
			if verbose {
				args = append(args, "-v")
			}
			in, out, errOut := runTestFiles(t)
			exit := runGolemMainFiles(t, in, out, errOut, []string{"XDG_DATA_HOME=" + data}, args...)
			stderr := readRunTestFile(t, errOut)
			block := attentionOf(stderr)
			if exit != 1 || !strings.HasPrefix(block, "golem: ") || !strings.Contains(stderr, "observability setup") || strings.Contains(stderr, "commands: ") {
				t.Fatalf("exit %d, want the flush and then the setup failure:\n%s", exit, stderr)
			}
			if got := lookup500Detail.MatchString(flat(block)); got != verbose {
				t.Errorf("Detail: line in the flush = %v, want %v:\n%s", got, verbose, block)
			}
		})
	}
}

// C1: /status draws its needs attention with the Detail: lines whether or
// not -v was given; startup without -v shows none.
func TestStatusDetailWithoutV(t *testing.T) {
	spacingEnv(t)
	stdout, stderr, err := runView(t, "/status\n", noHooks, viewArgs(bad500Cfg(t), t.TempDir())...)
	if err != nil {
		t.Fatalf("run: %v\n%s", err, stderr)
	}
	if strings.Contains(stderr, "Detail:") || attentionOf(stderr) == "" {
		t.Errorf("startup without -v: want needs attention and no Detail: line:\n%s", stderr)
	}
	if block := attentionOf(stdout); !lookup500Detail.MatchString(flat(block)) {
		t.Errorf("no Detail: line in /status's needs attention:\n%s", stdout)
	}
}

// lookup500Detail is the Detail: line of a fallback whose model list
// answered 500, as flat reads it.
var lookup500Detail = regexp.MustCompile(`Detail: model list \(GET /v1/models\) at http://127\.0\.0\.1:\d+: HTTP 500 Internal Server Error`)

// C10-12: 2a's markers (a reason phrase and body, a redirect's query and
// fragment, a malformed redirect URL) in a failure the view converts: the
// server was reached, the bounded entry is present, and no marker reaches the
// converted blocks, with or without -v. The query and fragment arrive after
// bootstrap: a refused redirect stops startup even with a healthy primary.
func TestSafeTextMarkersConverted(t *testing.T) {
	for _, tc := range []struct {
		name    string
		reply   func(w http.ResponseWriter, r *http.Request, n int64)
		markers []string
	}{
		{"reason phrase and body", func(w http.ResponseWriter, r *http.Request, _ int64) {
			markerReply(w, "HTTP/1.1 500 MARKREASON\r\nContent-Type: text/plain\r\nContent-Length: 8\r\nConnection: close\r\n\r\nMARKBODY")
		}, []string{"MARKREASON", "MARKBODY"}},
		{"query and fragment", func(w http.ResponseWriter, r *http.Request, n int64) {
			if n == 1 { // the bootstrap refresh
				http.Error(w, "down", http.StatusInternalServerError)
				return
			}
			http.Redirect(w, r, "/v1/models?MARKQUERY=1#MARKFRAG", http.StatusTemporaryRedirect)
		}, []string{"MARKQUERY", "MARKFRAG"}},
		{"malformed URL", func(w http.ResponseWriter, r *http.Request, _ int64) {
			markerReply(w, "HTTP/1.1 307 Temporary Redirect\r\nLocation: http://[MARKMALFORMED\r\nContent-Length: 0\r\nConnection: close\r\n\r\n")
		}, []string{"MARKMALFORMED"}},
	} {
		for _, verbose := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/v=%v", tc.name, verbose), func(t *testing.T) {
				spacingEnv(t)
				bad, hits := markedServer(t, tc.reply)
				if tc.name == "query and fragment" {
					exit, stdout, stderr := runMainOutputs(t, markedArgs(t, bad.URL, verbose)...)
					checkMarkedRedirectFatal(t, exit, stdout, stderr, hits.Load(), verbose)
					return
				}
				stderr := markedRun(t, bad.URL, verbose)
				if hits.Load() < 2 {
					t.Fatalf("the marker server answered %d requests, want the refresh and the check's:\n%s", hits.Load(), stderr)
				}
				block := attentionOf(stderr)
				if !strings.Contains(flat(block), " bad/fb-model ") || !strings.Contains(block, "Golem works without it.") {
					t.Errorf("no bounded entry:\n%s", stderr)
				}
				converted := stderr[strings.Index(stderr, "── golem"):]
				for _, marker := range tc.markers {
					if strings.Contains(converted, marker) {
						t.Errorf("%s reached a converted block:\n%s", marker, converted)
					}
				}
				// The entry's Detail: line is a -v line (C1).
				if !verbose && strings.Contains(stderr, "Detail:") {
					t.Errorf("Detail: without -v:\n%s", stderr)
				}
				if verbose && tc.name == "reason phrase and body" && !lookup500Detail.MatchString(flat(block)) {
					t.Errorf("no Detail: line under the entry with -v:\n%s", block)
				}
			})
		}
	}
}

// checkMarkedRedirectFatal checks the executable's output after the guard
// refuses the second listing. The fixed line has no response-controlled
// details, even with -v.
func checkMarkedRedirectFatal(t *testing.T, exit int, stdout, stderr string, hits int64, verbose bool) {
	t.Helper()
	if exit != 1 || hits != 2 || stdout != "" {
		t.Fatalf("exit=%d listings=%d stdout=%q, want exit 1 after two listings with empty stdout", exit, hits, stdout)
	}
	if !verbose && strings.Contains(stderr, "Detail:") {
		t.Errorf("Detail: without -v:\n%s", stderr)
	}
	want := "golem: " + redirectRefusedText + "\n"
	if !strings.HasSuffix(stderr, want) || strings.Count(stderr, want) != 1 ||
		strings.Contains(stderr, "MARKQUERY") || strings.Contains(stderr, "MARKFRAG") {
		t.Errorf("want one final redirect diagnostic without the query or fragment:\n%s", stderr)
	}
}

// markerReply writes raw as the whole HTTP response.
func markerReply(w http.ResponseWriter, raw string) {
	conn, buf, err := w.(http.Hijacker).Hijack()
	if err != nil {
		return
	}
	defer func() { _ = conn.Close() }()
	_, _ = buf.WriteString(raw)
	_ = buf.Flush()
}

// markedServer answers with reply, numbering the requests from 1.
func markedServer(t *testing.T, reply func(http.ResponseWriter, *http.Request, int64)) (*httptest.Server, *atomic.Int64) {
	t.Helper()
	var hits atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		reply(w, r, hits.Add(1))
	}))
	t.Cleanup(srv.Close)
	return srv, &hits
}

// markedRun is a REPL whose agent role falls back to fb-model on the provider
// bad at url, to its scripted EOF; it returns stderr.
func markedRun(t *testing.T, url string, verbose bool) string {
	t.Helper()
	_, stderr, err := runView(t, "", noHooks, markedArgs(t, url, verbose)...)
	if err != nil {
		t.Fatalf("run: %v\n%s", err, stderr)
	}
	return stderr
}

func markedArgs(t *testing.T, url string, verbose bool) []string {
	t.Helper()
	m := newMock857(t, "agent-model")
	agent := fallbacks857(model857("agent", "agent-model", "local", full857), "fb1")
	cfg := cfg857(t, prov857("local", m.URL)+","+prov857("bad", url), agent+","+model857("fb1", "fb-model", "bad", full857), `"agent":"agent"`)
	args := viewArgs(cfg, t.TempDir())
	if verbose {
		args = append(args, "-v")
	}
	return args
}

// The bootstrap refresh failure of a provider whose chain entry is itself a
// lookup failure (#857 Decision 4) is that entry's -v detail: no batch line,
// no second entry, and no server text in either block.
func TestSafeTextMarkersBootstrapDetail(t *testing.T) {
	spacingEnv(t)
	bad, _ := markedServer(t, func(w http.ResponseWriter, _ *http.Request, _ int64) {
		markerReply(w, "HTTP/1.1 500 MARKREASON\r\nContent-Type: text/plain\r\nContent-Length: 8\r\nConnection: close\r\n\r\nMARKBODY")
	})
	for _, verbose := range []bool{false, true} {
		stderr := markedRun(t, bad.URL, verbose)
		re := regexp.MustCompile(`^bootstrap: bad: model list \(GET /v1/models\) at http://127\.0\.0\.1:\d+: HTTP 500 Internal Server Error$`)
		want := map[bool][]string{false: nil, true: {"details"}}[verbose]
		if got := placements(stderr, re); !slices.Equal(got, want) {
			t.Errorf("v=%v: the bootstrap detail is in %v, want %v:\n%s", verbose, got, want, stderr)
		}
		if strings.Contains(stderr, "providerbootstrap") || strings.Contains(stderr, "MARK") || !strings.HasPrefix(attentionOf(stderr), "── 2 need attention") {
			t.Errorf("v=%v: a legacy line, server text, or a third entry:\n%s", verbose, stderr)
		}
	}
}

// The -v chain listing in recommendation mode with no outcomes says a
// candidate was found and never names one as serving.
func TestRecommendationChainDetail(t *testing.T) {
	spacingEnv(t)
	m := newMock857(t, "agent-model")
	cfg := cfg857(t, prov857("local", m.URL), model857("agent", "agent-model", "local", full857), ``)
	_, stderr, err := runView(t, "", noHooks, viewArgs(cfg, t.TempDir(), "-v")...)
	if err != nil {
		t.Fatalf("run: %v\n%s", err, stderr)
	}
	if d := detailsOf(stderr); !strings.Contains(d, "\ntool-capability check at startup\n  model recommendation (use case: agent): a candidate was found; its tool calls were not checked at startup\n") || strings.Contains(d, "serving") {
		t.Errorf("-v chain listing:\n%s", d)
	}
}

func TestRecommendationDetailsIncludeNegativeCandidates(t *testing.T) {
	spacingEnv(t)
	srv := &mcServer{ids: []string{"a", "a2", "b"}, checks: map[string]int{}}
	serveViewHTTP(t, srv.serve)
	cfg := cfg857(t, prov857("lc", "http://127.0.0.1"), model857("first", "a", "lc", weak857)+","+
		model857("second", "a2", "lc", weak857)+","+model857("third", "b", "lc", ""), "")
	stdout, stderr, err := runView(t, "/status\n", noHooks, dropFlags(viewArgs(cfg, t.TempDir(), "-v"), "-no-cap-probe")...)
	if err != nil {
		t.Fatalf("run: %v\n%s", err, stderr)
	}
	for _, out := range []string{stderr, stdout} {
		d := detailsOf(out)
		// Each candidate keeps its line; each names the provider, never the
		// listed model (#917).
		for row, n := range map[string]int{"recommended model on lc  no tool call": 2, "recommended model on lc  passed": 1} {
			if got := strings.Count(d+"\n", "  "+row+"\n"); got != n {
				t.Errorf("%d %q lines in details, want %d:\n%s", got, row, n, d)
			}
		}
		if attentionOf(out) != "" {
			t.Errorf("skipped recommendations counted:\n%s", attentionOf(out))
		}
	}
}

// Spec section 5: in recommendation mode the user configured no chain, so a
// candidate the check skipped before one passed is not a problem. A failed
// check of a (a 500) spends the run's allowance, so the first run fails; the
// next runs leave a on its cooldown, check b and start. Default output counts
// nothing; -v lists the skipped candidate as recommended with its short cause.
func TestRecommendationSkipsAreNotProblems(t *testing.T) {
	srv := newMCServer(t)
	srv.ids = []string{"a", "b"}
	srv.reply = failChecks("a", http.StatusInternalServerError)
	cfg := strings.Replace(mcConfig(srv.URL, "openai-compat", "a", "b"), `"defaults": {"agent": "r0"}`, `"defaults": {}`, 1)
	e := newMCEnv(t, cfg)
	toEOF := func(*replSession) error { return nil }
	if stderr, err := autoRun(t, e, nil, stopWhenReady); err == nil || errors.Is(err, errAutoReady) {
		t.Fatalf("first run = %v; want the spent allowance to fail it\nstderr:\n%s", err, stderr)
	}
	stderr, err := autoRun(t, e, []string{"-v"}, toEOF)
	if err != nil {
		t.Fatalf("second run = %v\nstderr:\n%s", err, stderr)
	}
	if srv.checksOf("b") == 0 {
		t.Fatalf("b was never checked:\n%s", stderr)
	}
	// A reported candidate's headline names it by its provider (#917 §7.2).
	if strings.Contains(stderr, "attention") || strings.Contains(stderr, "lc's recommended model") {
		t.Errorf("-v: a skipped recommendation candidate is counted:\n%s", stderr)
	}
	d := detailsOf(stderr)
	if strings.Count(d, "\n  recommended model on lc  ") != 2 || !strings.Contains(d, "\n  recommended model on lc  passed\n") || strings.Contains(d, "serving") {
		t.Errorf("-v chain listing:\n%s", d)
	}
	stderr, err = autoRun(t, e, nil, toEOF)
	if err != nil {
		t.Fatalf("third run = %v\nstderr:\n%s", err, stderr)
	}
	if strings.Contains(stderr, "attention") || strings.Contains(stderr, "lc's recommended model") || strings.Contains(stderr, "recommended model on lc") {
		t.Errorf("default: a skipped recommendation candidate is reported:\n%s", stderr)
	}
}
