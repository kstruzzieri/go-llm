//go:build linux || darwin

package main

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"
)

// The banner is printed by run, so its ordering claims are checked on real
// terminals through main in a subprocess (runGolemMainFiles): only a PTY slave
// is a terminal to the child, and the master sees exactly what a user sees.

const bannerO = "▄▀▀▀█" // the g's top row: in the banner, never in a usage error

// bannerBackend serves a minimal local backend and returns a config for it.
func bannerBackend(t *testing.T) (configPath string) {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/models":
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"data":[{"id":"agent-model"}]}`)
		case "/v1/chat/completions":
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, `data: {"model":"agent-model","choices":[{"delta":{"content":"done"},"finish_reason":null}]}`+"\n\n")
			_, _ = io.WriteString(w, `data: {"model":"agent-model","choices":[{"delta":{},"finish_reason":"stop"}],"usage":{"prompt_tokens":1,"completion_tokens":1,"total_tokens":2}}`+"\n\n")
			_, _ = io.WriteString(w, "data: [DONE]\n\n")
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	configPath = filepath.Join(t.TempDir(), "models.json")
	cfg := fmt.Sprintf(`{
  "providers": {"local": {"base_url": %q, "api_format": "openai-compat", "timeout": "5s"}},
  "models": {"agent": {"name": "agent-model", "provider": "local", "type": "dense", "context_window": 32768,
    "capabilities": ["chat", "generate", "stream", "tool_call"]}},
  "defaults": {"agent": "agent"}
}`, srv.URL)
	if err := os.WriteFile(configPath, []byte(cfg), 0o600); err != nil {
		t.Fatal(err)
	}
	return configPath
}

// bannerRun is one golem subprocess whose terminal ends are on p.
type bannerRun struct {
	t    *testing.T
	p    *ptyPair
	seen *lockedBuffer
	done chan int
}

func startBannerRun(t *testing.T, p *ptyPair, stdin, stdout, stderr *os.File, env []string, args ...string) *bannerRun {
	t.Helper()
	r := &bannerRun{t: t, p: p, seen: drainMaster(p), done: make(chan int, 1)}
	go func() { r.done <- runGolemMainFiles(t, stdin, stdout, stderr, env, args...) }()
	return r
}

func (r *bannerRun) norm() string { return strings.ReplaceAll(r.seen.String(), "\r\n", "\n") }

// waitFor polls cond until it holds; it fails if the process exits first.
func (r *bannerRun) waitFor(what string, cond func() bool) {
	r.t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for !cond() {
		select {
		case code := <-r.done:
			r.done <- code
			r.t.Fatalf("golem exited (%d) before %s\nterminal: %q", code, what, r.seen.String())
		default:
		}
		if time.Now().After(deadline) {
			r.p.close()
			r.t.Fatalf("timed out waiting for %s\nterminal: %q", what, r.seen.String())
		}
		time.Sleep(2 * time.Millisecond)
	}
}

// wait returns the exit code once the process is gone and every byte it wrote
// has reached the master: a sentinel written to the slave afterwards queues
// behind them.
func (r *bannerRun) wait() int {
	r.t.Helper()
	var code int
	select {
	case code = <-r.done:
	case <-time.After(30 * time.Second):
		r.p.close()
		r.t.Fatalf("golem did not exit\nterminal: %q", r.seen.String())
	}
	if _, err := r.p.slave.WriteString("\nEND-OF-RUN\n"); err != nil {
		r.t.Fatal(err)
	}
	r.waitFor("the end marker", func() bool { return strings.Contains(r.seen.String(), "END-OF-RUN") })
	return code
}

// waitPromptIn waits until the prompt reaches the file stdout went to: input
// goes only to a prompt that is up, since a line written earlier can reach
// the REPL before its reader does.
func (r *bannerRun) waitPromptIn(stdout *os.File) {
	r.t.Helper()
	r.waitFor("the prompt on stdout", func() bool {
		b, err := os.ReadFile(stdout.Name())
		return err == nil && strings.Contains(string(b), promptText)
	})
}

func (r *bannerRun) send(s string) {
	r.t.Helper()
	writeMaster(r.t, r.p, s)
}

func (r *bannerRun) hasBanner() bool { return strings.Contains(r.norm(), "coding agent · ") }

// noBannerIn fails when s (a stream that must not carry the banner) holds any
// of its glyph rows or its tagline.
func noBannerIn(t *testing.T, stream, s string) {
	t.Helper()
	for _, bad := range []string{bannerO, "coding agent ·", "█████▀▀▀█████"} {
		if strings.Contains(s, bad) {
			t.Errorf("%s carries the banner (%q): %q", stream, bad, s)
		}
	}
}

var taglineRE = regexp.MustCompile(`coding agent · \S+`)

var bannerEnv = []string{"TERM=xterm", "NO_COLOR="}

// goldenFor is the no-color golden with this run's own version tagline.
func goldenFor(t *testing.T, out string) string {
	t.Helper()
	tag := taglineRE.FindString(out)
	if tag == "" {
		t.Fatalf("no tagline in %q", out)
	}
	return strings.Replace(bannerNoColorGolden, "coding agent · v0.9.0", tag, 1)
}

const colorFirstLine = "   ▄▀▀▀▀▀▄                  █"

func TestBannerFirstBytesOrdinaryTerminal(t *testing.T) {
	cfg := bannerBackend(t)
	p := openPTY(t)
	r := startBannerRun(t, p, p.slave, p.slave, p.slave, bannerEnv, append(replArgs(cfg, t.TempDir()), "-v")...)
	r.waitFor("the first prompt", func() bool { return strings.Contains(r.norm(), promptText) })
	out := sgrSeq.ReplaceAllString(r.norm(), "")
	if !strings.HasPrefix(out, colorFirstLine+"\n") {
		t.Errorf("first terminal bytes = %q, want the banner's first line", out)
	}
	if strings.Index(out, "coding agent") > strings.Index(out, promptText) {
		t.Errorf("the prompt came before the banner: %q", out)
	}
	r.send("/exit\r")
	if code := r.wait(); code != 0 {
		t.Errorf("exit = %d, want 0", code)
	}
}

func TestBannerFirstStderrBytes(t *testing.T) {
	cfg := bannerBackend(t)
	p := openPTY(t)
	stdout, err := os.CreateTemp(t.TempDir(), "stdout")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = stdout.Close() })
	// Cooked scanner: the prompt is on stdout, so nothing but /exit is sent.
	r := startBannerRun(t, p, p.slave, stdout, p.slave, bannerEnv, append(replArgs(cfg, t.TempDir()), "-v")...)
	r.waitFor("the banner", r.hasBanner)
	if out := sgrSeq.ReplaceAllString(r.norm(), ""); !strings.HasPrefix(out, colorFirstLine+"\n") {
		t.Errorf("first stderr bytes = %q, want the colored layout's first line", out)
	}
	r.waitPromptIn(stdout)
	r.send("/exit\n")
	if code := r.wait(); code != 0 {
		t.Errorf("exit = %d, want 0", code)
	}
	noBannerIn(t, "stdout", readRunTestFile(t, stdout))
}

func TestBannerAbsentOnEarlyValidationError(t *testing.T) {
	p := openPTY(t)
	r := startBannerRun(t, p, p.slave, p.slave, p.slave, bannerEnv, "-p", "x", "-goal", "y")
	if code := r.wait(); code == 0 {
		t.Error("exit = 0, want a usage failure")
	}
	if out := r.norm(); strings.Contains(out, bannerO) || !strings.Contains(out, "golem: ") {
		t.Errorf("terminal = %q, want the usage error and no banner", out)
	}
}

func TestBannerAboveLaterSetupFailure(t *testing.T) {
	cfg := bannerBackend(t)
	p := openPTY(t)
	args := append(replArgs(cfg, t.TempDir()), "-v", "-base-url", "http://127.0.0.1:1/?q=1")
	r := startBannerRun(t, p, p.slave, p.slave, p.slave, bannerEnv, args...)
	if code := r.wait(); code == 0 {
		t.Error("exit = 0, want a failure")
	}
	out := r.norm()
	b, f := strings.Index(out, "coding agent"), strings.Index(out, "golem: ")
	if b < 0 || f < b {
		t.Errorf("terminal = %q, want the banner, then the golem: failure line", out)
	}
}

func TestBannerThenSetupFailureSeparator(t *testing.T) {
	cfg := bannerBackend(t)
	p := openPTY(t)
	args := append(replArgs(cfg, t.TempDir()), "-v", "-base-url", "http://127.0.0.1:1/?q=1")
	r := startBannerRun(t, p, p.slave, p.slave, p.slave, bannerEnv, args...)
	r.wait()
	out := sgrSeq.ReplaceAllString(r.norm(), "")
	tag := taglineRE.FindString(out)
	if tag == "" || !strings.Contains(out, tag+"\n\ngolem: ") {
		t.Errorf("terminal = %q, want the banner, one blank line, then the failure line", out)
	}
}

// stubAgentflowPath is a PATH holding only a stub agentflow that answers
// Golem's version check and next-action call with fixed output, so a status
// run does not depend on the host's AgentFlow.
func stubAgentflowPath(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	script := "#!/bin/sh\n" +
		"case \"$1\" in\n" +
		"--version) echo 'agentflow 1.3.0' ;;\n" +
		"next-action) echo '" + stubNextAction + "' ;;\n" +
		"*) exit 2 ;;\n" +
		"esac\n"
	if err := os.WriteFile(filepath.Join(dir, "agentflow"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return "PATH=" + dir
}

// stubNextAction is the stub's projection of an uninitialized root.
const stubNextAction = `{"state": "uninitialized", "reason": "stub"}`

func TestBannerAbsentHeadlessAndSubcommands(t *testing.T) {
	cfg := bannerBackend(t)
	root := t.TempDir()
	stub := stubAgentflowPath(t)
	cases := map[string]struct {
		args     []string
		env      []string // added to bannerEnv
		wantExit int
		wantAny  []string // the output holds one of these: proof it got past startup (Agentflow is installed on some hosts only)
		want     string   // when set, the whole terminal before wait's end marker
	}{
		"prompt":       {args: []string{"-config", cfg, "-root", root, "-no-probe", "-no-cap-probe", "-p", "hi"}, wantAny: []string{"done"}},
		"models":       {args: []string{"models", "-config", cfg}, wantAny: []string{"agent-model"}},
		"status":       {args: []string{"-config", cfg, "-root", root, "-agentflow-status"}, env: []string{stub}, wantExit: 3, wantAny: []string{"state: uninitialized"}},
		"status json":  {args: []string{"-config", cfg, "-root", root, "-agentflow-status", "-json"}, env: []string{stub}, wantExit: 3, want: stubNextAction + "\n"},
		"goal approve": {args: []string{"-config", cfg, "-root", root, "-no-probe", "-no-cap-probe", "-goal", "g", "-approve-plan-lock"}, wantExit: 1, wantAny: []string{"the planner did not submit a plan", "golem: agentflow is unavailable"}},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			p := openPTY(t)
			r := startBannerRun(t, p, p.slave, p.slave, p.slave, append(append([]string(nil), bannerEnv...), c.env...), c.args...)
			code := r.wait()
			if code != c.wantExit {
				t.Errorf("exit = %d, want %d", code, c.wantExit)
			}
			// The marker's trailing newline can arrive in a later PTY read
			// than the marker, so only that trailing end is trimmed.
			found := c.want != "" && strings.TrimRight(r.norm(), "\r\n") == c.want+"\nEND-OF-RUN"
			for _, w := range c.wantAny {
				found = found || strings.Contains(r.norm(), w)
			}
			if !found {
				t.Errorf("terminal = %q; want %q or any of %q (the run did not get past startup)", r.norm(), c.want, c.wantAny)
			}
			if out := r.norm(); strings.Contains(out, "coding agent") || strings.Contains(out, bannerO) {
				t.Errorf("headless or subcommand run printed the banner: %q", out)
			}
		})
	}
}

func TestBannerWithAgentflowFlagsOnly(t *testing.T) {
	cfg := bannerBackend(t)
	for _, extra := range [][]string{{"-agentflow-src", "x", "-v"}, {"-agentflow-env", "GOLEM_857_TEST", "-v"}} {
		t.Run(extra[0], func(t *testing.T) {
			p := openPTY(t)
			r := startBannerRun(t, p, p.slave, p.slave, p.slave, bannerEnv, append(replArgs(cfg, t.TempDir()), extra...)...)
			r.waitFor("the banner", r.hasBanner)
			r.waitFor("the prompt", func() bool { return strings.Contains(r.norm(), promptText) })
			r.send("/exit\r")
			r.wait()
		})
	}
}

func TestBannerOnce(t *testing.T) {
	cfg := bannerBackend(t)
	dataHome := t.TempDir()
	env := append([]string{"XDG_DATA_HOME=" + dataHome}, bannerEnv...)
	sessArgs := func(extra ...string) []string {
		return append([]string{"-v", "-config", cfg, "-root", t.TempDir(), "-no-probe", "-no-cap-probe", "-no-memory", "-no-rag",
			"-no-project-context", "-no-git-context", "-no-auto-index"}, extra...)
	}
	run := func(t *testing.T, input string, args []string) (terminal, stdoutText string) {
		t.Helper()
		p := openPTY(t)
		stdout, err := os.CreateTemp(t.TempDir(), "stdout")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = stdout.Close() })
		r := startBannerRun(t, p, p.slave, stdout, p.slave, env, args...)
		r.waitFor("the banner", r.hasBanner)
		r.waitPromptIn(stdout)
		r.send(input)
		if code := r.wait(); code != 0 {
			t.Errorf("exit = %d, want 0", code)
		}
		return r.norm(), readRunTestFile(t, stdout)
	}
	count := func(out string) int { return strings.Count(out, "coding agent") }

	t.Run("new and failed resume", func(t *testing.T) {
		term, out := run(t, "/new\n/resume nosuchsession\n/exit\n", sessArgs("-session", "banner-a"))
		if n := count(term); n != 1 {
			t.Errorf("banners = %d, want 1", n)
		}
		if !strings.Contains(out, "resume failed: no saved session matches") {
			t.Errorf("the failed /resume did not run: %q", out)
		}
	})
	t.Run("successful resume", func(t *testing.T) {
		// Create the session by running one goal in it.
		run(t, "hello\n/exit\n", sessArgs("-session", "banner-b"))
		term, out := run(t, "/resume banner-b\n/exit\n", sessArgs("-session", "banner-c"))
		if n := count(term); n != 1 {
			t.Errorf("banners = %d, want 1", n)
		}
		if !strings.Contains(out, "session: user:banner-b resumed") {
			t.Errorf("the /resume did not succeed: %q", out)
		}
	})
}

func TestBannerFollowsStderrOnly(t *testing.T) {
	cfg := bannerBackend(t)
	t.Run("stderr a pipe", func(t *testing.T) {
		p := openPTY(t)
		stdout, err := os.CreateTemp(t.TempDir(), "stdout")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = stdout.Close() })
		pr, pw, err := os.Pipe()
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = pr.Close() })
		r := startBannerRun(t, p, p.slave, stdout, pw, bannerEnv, append(replArgs(cfg, t.TempDir()), "-v")...)
		// The pipe must be drained while golem runs, or a full pipe stalls it.
		var stderr lockedBuffer
		drained := make(chan struct{})
		go func() { _, _ = io.Copy(&stderr, pr); close(drained) }()
		r.waitPromptIn(stdout)
		r.send("/exit\n")
		if code := r.wait(); code != 0 {
			t.Errorf("exit = %d, want 0", code)
		}
		_ = pw.Close()
		<-drained
		if got := stderr.String(); strings.Contains(got, "coding agent") || strings.Contains(r.norm(), "coding agent") {
			t.Errorf("banner reached a non-terminal stderr: pipe %q terminal %q", got, r.norm())
		}
	})
	t.Run("stdout a pipe", func(t *testing.T) {
		p := openPTY(t)
		pr, pw, err := os.Pipe()
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = pr.Close(); _ = pw.Close() })
		r := startBannerRun(t, p, p.slave, pw, p.slave, bannerEnv, append(replArgs(cfg, t.TempDir()), "-v")...)
		var stdout lockedBuffer
		drained := make(chan struct{})
		go func() { _, _ = io.Copy(&stdout, pr); close(drained) }()
		r.waitFor("the banner", r.hasBanner)
		r.waitFor("the prompt on stdout", func() bool { return strings.Contains(stdout.String(), promptText) })
		r.send("/exit\n")
		if code := r.wait(); code != 0 {
			t.Errorf("exit = %d, want 0", code)
		}
		_ = pw.Close()
		<-drained
		noBannerIn(t, "stdout pipe", stdout.String())
	})
}

func TestBannerNoColor(t *testing.T) {
	cfg := bannerBackend(t)
	for _, c := range []struct {
		name  string
		env   []string
		extra []string
	}{
		{"flag", []string{"TERM=xterm", "NO_COLOR="}, []string{"-no-color"}},
		{"NO_COLOR", []string{"TERM=xterm", "NO_COLOR=1"}, nil},
		{"TERM=dumb", []string{"TERM=dumb", "NO_COLOR="}, nil},
	} {
		t.Run(c.name, func(t *testing.T) {
			p := openPTY(t)
			args := append(replArgs(cfg, t.TempDir()), append([]string{"-v"}, c.extra...)...)
			r := startBannerRun(t, p, p.slave, p.slave, p.slave, c.env, args...)
			r.waitFor("the banner", r.hasBanner)
			r.waitFor("the prompt", func() bool { return strings.Contains(r.norm(), promptText) })
			out := r.norm()
			want := goldenFor(t, out)
			if !strings.HasPrefix(out, want) {
				t.Fatalf("banner bytes = %q, want the no-color golden %q", out, want)
			}
			if strings.Contains(out[:len(want)], "\x1b") {
				t.Error("no-color banner contains ESC")
			}
			r.send("/exit\r")
			r.wait()
		})
	}
}
