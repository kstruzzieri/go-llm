//go:build linux || darwin

package main

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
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
	r := startBannerRun(t, p, p.slave, p.slave, p.slave, bannerEnv, replArgs(cfg, t.TempDir())...)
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
	r := startBannerRun(t, p, p.slave, stdout, p.slave, bannerEnv, replArgs(cfg, t.TempDir())...)
	r.waitFor("the banner", r.hasBanner)
	if out := sgrSeq.ReplaceAllString(r.norm(), ""); !strings.HasPrefix(out, colorFirstLine+"\n") {
		t.Errorf("first stderr bytes = %q, want the colored layout's first line", out)
	}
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
	args := append(replArgs(cfg, t.TempDir()), "-base-url", "http://127.0.0.1:1/?q=1")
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
	args := append(replArgs(cfg, t.TempDir()), "-base-url", "http://127.0.0.1:1/?q=1")
	r := startBannerRun(t, p, p.slave, p.slave, p.slave, bannerEnv, args...)
	r.wait()
	out := sgrSeq.ReplaceAllString(r.norm(), "")
	tag := taglineRE.FindString(out)
	if tag == "" || !strings.Contains(out, tag+"\n\ngolem: ") {
		t.Errorf("terminal = %q, want the banner, one blank line, then the failure line", out)
	}
}

// statusJSONWant is what a JSON status run prints: AgentFlow's projection of
// the uninitialized root, or Golem's own version refusal (main prints a
// VersionError as "golem: ..."). With no agentflow to launch, a JSON status
// prints nothing at all (runAgentflowStatusWithRunner keeps other runner
// errors silent), so nil wants a terminal that holds only the end marker. A
// broken agentflow on PATH (one whose --version fails) is silent too. The
// probe runs agentflow the way Golem launches it: a fresh HOME and only PATH,
// USER, TMPDIR and LANG from this environment, under a timeout, so a shim that
// needs the real HOME, or waits for input, counts as broken here as it does
// for Golem.
func statusJSONWant(t *testing.T) []string {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "agentflow", "--version")
	cmd.Env = []string{"HOME=" + t.TempDir()}
	for _, k := range []string{"PATH", "USER", "TMPDIR", "LANG"} {
		if v, ok := os.LookupEnv(k); ok {
			cmd.Env = append(cmd.Env, k+"="+v)
		}
	}
	if err := cmd.Run(); err != nil {
		return nil
	}
	return []string{`"state": "uninitialized"`, "golem: agentflow ", "golem: cannot parse agentflow version"}
}

func TestBannerAbsentHeadlessAndSubcommands(t *testing.T) {
	cfg := bannerBackend(t)
	root := t.TempDir()
	cases := map[string]struct {
		args     []string
		wantExit int
		wantAny  []string // the output holds one of these: proof it got past startup (Agentflow is installed on some hosts only)
	}{
		"prompt":       {[]string{"-config", cfg, "-root", root, "-no-probe", "-no-cap-probe", "-p", "hi"}, 0, []string{"done"}},
		"models":       {[]string{"models", "-config", cfg}, 0, []string{"agent-model"}},
		"status":       {[]string{"-config", cfg, "-root", root, "-agentflow-status"}, 3, []string{"state: uninitialized", "agentflow status unavailable"}},
		"status json":  {[]string{"-config", cfg, "-root", root, "-agentflow-status", "-json"}, 3, statusJSONWant(t)},
		"goal approve": {[]string{"-config", cfg, "-root", root, "-no-probe", "-no-cap-probe", "-goal", "g", "-approve-plan-lock"}, 1, []string{"the planner did not submit a plan", "golem: agentflow unavailable"}},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			p := openPTY(t)
			r := startBannerRun(t, p, p.slave, p.slave, p.slave, bannerEnv, c.args...)
			code := r.wait()
			if code != c.wantExit {
				t.Errorf("exit = %d, want %d", code, c.wantExit)
			}
			// nil: a run that prints nothing before wait's end marker. The
			// marker's trailing newline can arrive in a later PTY read than
			// the marker, so only that trailing end is trimmed.
			found := c.wantAny == nil && strings.TrimRight(r.norm(), "\r\n") == "\nEND-OF-RUN"
			for _, w := range c.wantAny {
				found = found || strings.Contains(r.norm(), w)
			}
			if !found {
				t.Errorf("terminal lacks any of %q (the run did not get past startup): %q", c.wantAny, r.norm())
			}
			if out := r.norm(); strings.Contains(out, "coding agent") || strings.Contains(out, bannerO) {
				t.Errorf("headless or subcommand run printed the banner: %q", out)
			}
		})
	}
}

func TestBannerWithAgentflowFlagsOnly(t *testing.T) {
	cfg := bannerBackend(t)
	for _, extra := range [][]string{{"-agentflow-src", "x"}, {"-agentflow-env", "GOLEM_857_TEST"}} {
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
		return append([]string{"-config", cfg, "-root", t.TempDir(), "-no-probe", "-no-cap-probe", "-no-memory", "-no-rag",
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
		if !strings.Contains(out, "nosuchsession") {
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
		r := startBannerRun(t, p, p.slave, stdout, pw, bannerEnv, replArgs(cfg, t.TempDir())...)
		r.send("/exit\n")
		if code := r.wait(); code != 0 {
			t.Errorf("exit = %d, want 0", code)
		}
		_ = pw.Close()
		got, _ := io.ReadAll(pr)
		if strings.Contains(string(got), "coding agent") || strings.Contains(r.norm(), "coding agent") {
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
		r := startBannerRun(t, p, p.slave, pw, p.slave, bannerEnv, replArgs(cfg, t.TempDir())...)
		r.waitFor("the banner", r.hasBanner)
		r.send("/exit\n")
		if code := r.wait(); code != 0 {
			t.Errorf("exit = %d, want 0", code)
		}
		_ = pw.Close()
		got, _ := io.ReadAll(pr)
		noBannerIn(t, "stdout pipe", string(got))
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
			args := append(replArgs(cfg, t.TempDir()), c.extra...)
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
