package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/kstruzzieri/go-llm/agent"
	agenttools "github.com/kstruzzieri/go-llm/agent/tools"
	"github.com/kstruzzieri/go-llm/config"
	"github.com/kstruzzieri/go-llm/fingerprint"
	"github.com/kstruzzieri/go-llm/internal/sqlitedsn"
	"github.com/kstruzzieri/go-llm/internal/testtemp"
	"github.com/kstruzzieri/go-llm/provider"
	"github.com/kstruzzieri/go-llm/rag"
)

// testDataHome is the data directory TestMain gave this process; empty in a
// helper child, whose data directory its parent chose.
var testDataHome string

// dataHomeChosenEnv tells a child of this test binary that its parent already
// chose XDG_DATA_HOME, so a value a test set for that child stands.
const dataHomeChosenEnv = "GOLEM_TEST_DATA_HOME_CHOSEN"

// TestMain keeps every test off the developer's data directory: run() opens its
// stores with os.Getenv, and a store it finds under the real one gets migrated.
// Helpers golem launches with a scrubbed environment skip it, because none of
// them touches the data directory: two report exactly what they inherit, and
// three end in os.Exit, which would strand a temp dir made here.
func TestMain(m *testing.M) {
	// Helpers report exactly what they inherit, and every child inherits the
	// environment cleaned below, so nothing is changed before this exit.
	scrubbed := slices.ContainsFunc([]string{"TestContainmentHelper", "TestMCPEnvProbeProcess", "TestMCPTrustStdioProcess", "TestProjectTrustAgentflowProcess", "TestEnvReportHelper"}, func(name string) bool {
		return slices.Contains(os.Args, "-test.run=^"+name+"$")
	})
	if scrubbed || os.Getenv(dataHomeChosenEnv) != "" {
		os.Exit(m.Run())
	}
	// Subprocess tests re-enter main with production hooks. Keep them off
	// the developer's keyring even when a mock server uses a familiar port.
	if err := os.Setenv("GO_LLM_NO_CREDENTIAL_STORE", "1"); err != nil {
		panic(err)
	}
	// The developer's backend, config and proxies never reach a test: every
	// in-process run and every child that inherits this environment sees
	// none. A test that wants a backend or config sets it with t.Setenv.
	// Proxies are cleared here or not at all: http.ProxyFromEnvironment reads
	// them once per process, so a t.Setenv never reaches it, and a remote test
	// endpoint would otherwise be worded as the proxy's failure.
	for _, name := range []string{sourceEnvBaseURL, "GO_LLM_CONFIG",
		"HTTP_PROXY", "HTTPS_PROXY", "NO_PROXY", "http_proxy", "https_proxy", "no_proxy"} {
		if err := os.Unsetenv(name); err != nil {
			panic(err)
		}
	}
	// Strip an ambient urlmaxqueryparams limit so SQLite DSN opens in
	// parallel tests do not need per-test t.Setenv("GODEBUG", ...), while
	// keeping unrelated GODEBUG entries and letting limit tests override it.
	if raw, ok := os.LookupEnv("GODEBUG"); ok {
		stripped := stripGodebugKey(raw, "urlmaxqueryparams")
		var err error
		if stripped == "" {
			err = os.Unsetenv("GODEBUG")
		} else {
			err = os.Setenv("GODEBUG", stripped)
		}
		if err != nil {
			panic(err)
		}
	}
	removeTemp := testtemp.Use()
	dir, err := os.MkdirTemp("", "golem-test-data-*")
	if err != nil {
		panic(err)
	}
	testDataHome = dir
	if err := os.Setenv("XDG_DATA_HOME", dir); err != nil {
		panic(err)
	}
	if err := os.Setenv(dataHomeChosenEnv, "1"); err != nil {
		panic(err)
	}
	// E1's parent is launched with an exact environment and checks that its
	// exec child gets that HOME: it brings its own home.
	if !slices.Contains(os.Args, "-test.run=^TestContainmentE1Parent$") {
		isolateTestHome(filepath.Join(dir, "home"))
	}
	// A race-built child sleeps 1s at exit (GORACE atexit_sleep_ms), and these
	// tests start over a hundred of them. Children inherit this; races are still
	// reported while they run, and this process keeps its own exit sleep.
	if err := os.Setenv("GORACE", strings.TrimSpace(os.Getenv("GORACE")+" atexit_sleep_ms=0")); err != nil {
		panic(err)
	}
	code := m.Run()
	_ = os.RemoveAll(dir)
	removeTemp()
	os.Exit(code)
}

func stripGodebugKey(val, key string) string {
	if val == "" || key == "" {
		return val
	}
	prefix := key + "="
	parts := strings.Split(val, ",")
	kept := parts[:0]
	for _, part := range parts {
		if part == key || strings.HasPrefix(part, prefix) {
			continue
		}
		kept = append(kept, part)
	}
	return strings.Join(kept, ",")
}

func TestStripGodebugKey(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		val  string
		want string
	}{
		{name: "empty", val: "", want: ""},
		{name: "single key", val: "urlmaxqueryparams=1", want: ""},
		{name: "bare key", val: "urlmaxqueryparams", want: ""},
		{name: "absent key", val: "http2debug=2,x509sha1=1", want: "http2debug=2,x509sha1=1"},
		{name: "multiple preserving order", val: "http2debug=2,urlmaxqueryparams=1,x509sha1=1", want: "http2debug=2,x509sha1=1"},
		{name: "duplicate and bare", val: "urlmaxqueryparams=1,http2debug=2,urlmaxqueryparams", want: "http2debug=2"},
		{name: "prefix mismatch kept", val: "urlmaxqueryparams2=1,urlmaxqueryparams=0", want: "urlmaxqueryparams2=1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := stripGodebugKey(tc.val, "urlmaxqueryparams"); got != tc.want {
				t.Fatalf("stripGodebugKey(%q) = %q, want %q", tc.val, got, tc.want)
			}
		})
	}
}

// TestEnvReportHelper is not a test. Re-executed with GOLEM_ENV_REPORT set,
// as a scrubbed helper, it prints the cleaned names it inherited.
func TestEnvReportHelper(t *testing.T) {
	if os.Getenv("GOLEM_ENV_REPORT") == "" {
		return
	}
	for _, name := range []string{"HTTPS_PROXY", "GO_LLM_CONFIG"} {
		if v, ok := os.LookupEnv(name); ok {
			fmt.Printf("%s=%s\n", name, v)
		}
	}
	os.Exit(0)
}

// TestScrubbedHelpersSeeWhatTheyInherit pins that TestMain changes nothing
// before a scrubbed helper runs: a helper that reports its environment must
// report what it was launched with, a proxy or a config included.
func TestScrubbedHelpersSeeWhatTheyInherit(t *testing.T) {
	cmd := exec.Command(os.Args[0], "-test.run=^TestEnvReportHelper$")
	cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "GOLEM_ENV_REPORT=1",
		"HTTPS_PROXY=http://canary.invalid:1", "GO_LLM_CONFIG=/canary/models.json"}
	out, err := cmd.Output()
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"HTTPS_PROXY=http://canary.invalid:1", "GO_LLM_CONFIG=/canary/models.json"} {
		if !strings.Contains(string(out), want) {
			t.Errorf("the helper did not inherit %s; it reported %q", want, out)
		}
	}
}

// TestHomeIsUnderTempDir pins that an in-process run, or a child inheriting
// this process's environment, finds no developer home: HOME and
// XDG_CONFIG_HOME on POSIX, USERPROFILE, APPDATA and LOCALAPPDATA on Windows
// all point under TestMain's temp dir, while go keeps its own caches.
func TestHomeIsUnderTempDir(t *testing.T) {
	for _, name := range []string{"HOME", "USERPROFILE", "XDG_CONFIG_HOME", "APPDATA", "LOCALAPPDATA"} {
		v := os.Getenv(name)
		if rel, err := filepath.Rel(testDataHome, v); v == "" || err != nil || !filepath.IsLocal(rel) {
			t.Errorf("%s = %q; want it under %q", name, v, testDataHome)
		}
	}
	for _, name := range []string{"GOCACHE", "GOPATH", "GOMODCACHE"} {
		if v := os.Getenv(name); v == "" || strings.HasPrefix(v, testDataHome) {
			t.Errorf("%s = %q; want it pinned where go had it, outside the test home", name, v)
		}
	}
	for _, f := range []func() (string, error){os.UserHomeDir, os.UserConfigDir} {
		if d, err := f(); err != nil || !strings.HasPrefix(d, testDataHome) {
			t.Errorf("user dir = %q, %v; want it under %q", d, err, testDataHome)
		}
	}
}

// isolateTestHome points the test process's home at home, so an in-process
// run, and every child inheriting this environment, reads no developer
// config, recipes or consultants: HOME and XDG_CONFIG_HOME on POSIX,
// USERPROFILE, APPDATA and LOCALAPPDATA on Windows. go keeps its caches,
// toolchains and settings: GOCACHE, GOPATH, GOMODCACHE and GOENV are pinned
// first to what `go env` reports. A test that wants a home of its own sets it
// with t.Setenv.
func isolateTestHome(home string) {
	// What go itself resolves, `go env -w` settings included; the platform
	// defaults only when go cannot be run.
	names := []string{"GOCACHE", "GOPATH", "GOMODCACHE", "GOENV"}
	values := make([]string, len(names))
	if out, err := exec.Command("go", append([]string{"env"}, names...)...).Output(); err == nil {
		if lines := strings.Split(strings.TrimRight(string(out), "\r\n"), "\n"); len(lines) == len(names) {
			for i, l := range lines {
				values[i] = strings.TrimRight(l, "\r")
			}
		}
	}
	defaults := []func() (string, error){
		func() (string, error) { d, err := os.UserCacheDir(); return filepath.Join(d, "go-build"), err },
		func() (string, error) { d, err := os.UserHomeDir(); return filepath.Join(d, "go"), err },
		func() (string, error) { d, err := os.UserHomeDir(); return filepath.Join(d, "go", "pkg", "mod"), err },
		func() (string, error) { d, err := os.UserConfigDir(); return filepath.Join(d, "go", "env"), err },
	}
	for i, name := range names {
		if _, set := os.LookupEnv(name); set {
			continue
		}
		v := values[i]
		if v == "" {
			d, err := defaults[i]()
			if err != nil {
				continue
			}
			v = d
		}
		if err := os.Setenv(name, v); err != nil {
			panic(err)
		}
	}
	for name, v := range map[string]string{
		"HOME": home, "USERPROFILE": home, "XDG_CONFIG_HOME": filepath.Join(home, ".config"),
		"APPDATA": filepath.Join(home, "AppData", "Roaming"), "LOCALAPPDATA": filepath.Join(home, "AppData", "Local"),
	} {
		if err := os.MkdirAll(v, 0o700); err != nil {
			panic(err)
		}
		if err := os.Setenv(name, v); err != nil {
			panic(err)
		}
	}
}

func TestDataHomeIsUnderTempDir(t *testing.T) {
	got := os.Getenv("XDG_DATA_HOME")
	rel, err := filepath.Rel(os.TempDir(), got)
	if got == "" || got != testDataHome || err != nil || !filepath.IsLocal(rel) || rel == "." {
		t.Fatalf("XDG_DATA_HOME = %q, TestMain chose %q, temp dir %q", got, testDataHome, os.TempDir())
	}
	if info, err := os.Stat(got); err != nil || !info.IsDir() {
		t.Fatalf("data home is not a directory: %v", err)
	}
}

// TestDeveloperEnvScrubbed pins that no in-process run and no child that
// inherits this process's environment sees the developer's GO_LLM_BASE_URL or
// GO_LLM_CONFIG: either would point golem at a real server or config.
func TestDeveloperEnvScrubbed(t *testing.T) {
	for _, name := range []string{sourceEnvBaseURL, "GO_LLM_CONFIG"} {
		if v, ok := os.LookupEnv(name); ok {
			t.Errorf("%s is set in the test process (%d bytes)", name, len(v))
		}
	}
}

func TestParseFlagsAllowWrite(t *testing.T) {
	f, err := parseFlags([]string{"-allow-write"})
	if err != nil {
		t.Fatalf("parseFlags: %v", err)
	}
	if !f.allowWrite {
		t.Fatal("-allow-write should set allowWrite")
	}
	f2, _ := parseFlags(nil)
	if f2.allowWrite {
		t.Fatal("allowWrite must default to false")
	}
}

func TestColorPermittedTruthTable(t *testing.T) {
	for _, tc := range []struct {
		name    string
		noColor bool
		env     map[string]string
		want    bool
	}{
		{name: "default", env: map[string]string{"NO_COLOR": "", "TERM": "xterm-256color"}, want: true},
		{name: "no-color flag", noColor: true, env: map[string]string{"NO_COLOR": "", "TERM": "xterm-256color"}, want: false},
		{name: "NO_COLOR env", env: map[string]string{"NO_COLOR": "1", "TERM": "xterm-256color"}, want: false},
		{name: "TERM dumb", env: map[string]string{"NO_COLOR": "", "TERM": "dumb"}, want: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for k, v := range tc.env {
				t.Setenv(k, v)
			}
			if got := colorPermitted(tc.noColor); got != tc.want {
				t.Fatalf("colorPermitted(%v) = %v, want %v", tc.noColor, got, tc.want)
			}
		})
	}
}

func TestColorEnabledHonorsTerminalAndEnvironment(t *testing.T) {
	t.Setenv("NO_COLOR", "")
	t.Setenv("TERM", "xterm-256color")
	null, err := os.Open(os.DevNull)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = null.Close() }()
	if colorEnabled(null, false) {
		t.Fatal("character device without a terminal must disable ANSI")
	}

	if runtime.GOOS != "windows" {
		t.Run("pty", func(t *testing.T) {
			terminal := openTestTerminal(t)

			if !colorEnabled(terminal, false) {
				t.Fatal("PTY should enable ANSI by default")
			}
			if colorEnabled(terminal, true) {
				t.Fatal("-no-color must disable ANSI")
			}
			t.Setenv("NO_COLOR", "1")
			if colorEnabled(terminal, false) {
				t.Fatal("NO_COLOR must disable ANSI")
			}
			t.Setenv("NO_COLOR", "")
			t.Setenv("TERM", "dumb")
			if colorEnabled(terminal, false) {
				t.Fatal("TERM=dumb must disable ANSI")
			}
		})
	}

	regular, err := os.CreateTemp(t.TempDir(), "stdout")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = regular.Close() }()
	t.Setenv("TERM", "xterm-256color")
	if colorEnabled(regular, false) {
		t.Fatal("non-terminal output must disable ANSI")
	}
}

// openTestTerminal opens the controlling terminal, skipping in non-interactive
// runs. Legacy /dev/pty?? nodes are dead on modern Darwin (open returns
// EAGAIN), so only interactive runs exercise the TTY-true branch; the flag and
// environment gates are pinned terminal-free by TestColorPermittedTruthTable.
func openTestTerminal(t *testing.T) *os.File {
	t.Helper()
	terminal, err := os.OpenFile("/dev/tty", os.O_RDWR, 0)
	if err != nil {
		t.Skipf("open terminal: %v", err)
	}
	t.Cleanup(func() { _ = terminal.Close() })
	return terminal
}

// #857: the no-index line is a start -v detail, the recommendation notice a
// live one, and the workspace a golem row. PR 3 retired the batch: its
// warnings are problems or details (TestNoLegacyBatchMatrix).
func TestStartupNotices(t *testing.T) {
	info := startupInfo{retrieveOmitted: true}
	sess := &replSession{selection: modelSelection{useRecommend: true, useCase: "agent"}}
	for _, tc := range []struct {
		where string
		lines []string
		want  []string
	}{
		{"start details", startupStartDetails(info), []string{"retrieve unavailable: no RAG index configured; using file/search tools"}},
		{"live details", liveDetails(sess, false), []string{"no defaults.agent configured; using model recommendation"}},
		{"workspace row", []string{partsText(workspaceParts("/abs/root", "new session"))}, []string{"/abs/root  (new session)"}},
	} {
		joined := strings.Join(tc.lines, "\n")
		for _, want := range tc.want {
			if !strings.Contains(joined, want) {
				t.Errorf("%s missing %q in:\n%s", tc.where, want, joined)
			}
		}
	}
}

func TestStartupNotices_PlanningFallbackSource(t *testing.T) {
	// #857: a fixed -v detail.
	got := startupFixedDetails(startupInfo{
		activeUseCase:     config.UseCasePlanning,
		suppliedByUseCase: "analysis",
	})
	if joined := strings.Join(got, "\n"); !strings.Contains(joined, "planning route: using defaults.analysis") {
		t.Fatalf("startup details missing planning fallback source:\n%s", joined)
	}

	got = startupFixedDetails(startupInfo{
		activeUseCase:     config.UseCasePlanning,
		suppliedByUseCase: config.UseCasePlanning,
	})
	if joined := strings.Join(got, "\n"); strings.Contains(joined, "planning route: using defaults.") {
		t.Fatalf("explicit planning default reported as a fallback:\n%s", joined)
	}
}

func TestStartupNotices_RequestedRetrieveSuppressesGenericLine(t *testing.T) {
	// #857: the specific reason is a problem (TestRetrieveStartupStages); the
	// generic line, a detail, is suppressed only when retrieval was requested.
	for _, requested := range []bool{false, true} {
		info := startupInfo{retrieveOmitted: true, retrieveRequested: requested}
		joined := strings.Join(slices.Concat(startupFixedDetails(info), startupStartDetails(info)), "\n")
		if got := strings.Contains(joined, "no RAG index configured"); got == requested {
			t.Errorf("requested=%v: generic no-index line shown=%v:\n%s", requested, got, joined)
		}
	}
}

// summarizeSharedNotice is the exact note (ruling in the Task 4.4 brief, as a
// #857 note without its old "notice: " prefix) that names the shared model.
func summarizeSharedNotice(sel string) string {
	return "summarize uses the same model as chat (" + sel + "); set defaults.summarize to a cheaper model to lower compression cost"
}

// The note shows only when all three hold: a summarize model exists, it is
// the current chain head, and it has a price to lower. Each row isolates one
// conjunct so dropping any of them turns a row red.
func TestStartupNotices_SummarizeSharesChatModel(t *testing.T) {
	type in struct {
		summarize string
		chain     []string
		priced    bool
	}
	for _, tc := range []struct {
		name string
		in   in
		want bool
	}{
		{name: "same model and priced", in: in{"primary/m", []string{"primary/m"}, true}, want: true},
		{name: "same model and unpriced", in: in{"primary/m", []string{"primary/m"}, false}},
		{name: "different models", in: in{"alt/m", []string{"primary/m"}, true}},
		{name: "no summarize route", in: in{"", []string{"primary/m"}, true}},
		{name: "recommendation mode: no active chain", in: in{"primary/m", nil, true}},
		{name: "neither side has a model", in: in{"", nil, true}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sess := &replSession{summarizeModel: tc.in.summarize, summarizePriced: tc.in.priced, selection: modelSelection{chain: tc.in.chain}}
			notes := liveNotes(sess, &startupView{}, false)
			got := strings.Join(notes, "\n")
			if has := strings.Contains(got, "summarize uses the same model"); has != tc.want {
				t.Fatalf("note present = %v, want %v:\n%s", has, tc.want, got)
			}
			if tc.want && !slices.Contains(notes, summarizeSharedNotice(tc.in.summarize)) {
				t.Fatalf("note not exact:\n%s", got)
			}
		})
	}
}

// summarizeNoticeInputs turns the planned chains and the bundle's prices into
// the three startupInfo fields. An empty chain (recommendation mode, or no
// summarize route) gives "" and never panics; a $0 price is not priced (there
// is no cost to lower); a price under another provider does not count.
func TestSummarizeNoticeInputs(t *testing.T) {
	price := func(in, out float64) config.ModelPrice { return config.ModelPrice{Input: in, Output: out} }
	pk := func(prov, model string) provider.ModelKey { return provider.ModelKey{Provider: prov, Model: model} }
	for _, tc := range []struct {
		name                      string
		summarize, active         []string
		prices                    map[provider.ModelKey]config.ModelPrice
		wantSummarize, wantActive string
		wantPriced                bool
	}{
		{name: "same model priced", summarize: []string{"p/m", "p/fb"}, active: []string{"p/m"},
			prices:        map[provider.ModelKey]config.ModelPrice{pk("p", "m"): price(3, 15)},
			wantSummarize: "p/m", wantActive: "p/m", wantPriced: true},
		{name: "input only", summarize: []string{"p/m"}, active: []string{"p/m"},
			prices:        map[provider.ModelKey]config.ModelPrice{pk("p", "m"): price(3, 0)},
			wantSummarize: "p/m", wantActive: "p/m", wantPriced: true},
		{name: "output only", summarize: []string{"p/m"}, active: []string{"p/m"},
			prices:        map[provider.ModelKey]config.ModelPrice{pk("p", "m"): price(0, 15)},
			wantSummarize: "p/m", wantActive: "p/m", wantPriced: true},
		{name: "zero price is not priced", summarize: []string{"p/m"}, active: []string{"p/m"},
			prices:        map[provider.ModelKey]config.ModelPrice{pk("p", "m"): price(0, 0)},
			wantSummarize: "p/m", wantActive: "p/m"},
		{name: "no price entry", summarize: []string{"p/m"}, active: []string{"p/m"},
			prices:        map[provider.ModelKey]config.ModelPrice{pk("p", "other"): price(3, 15)},
			wantSummarize: "p/m", wantActive: "p/m"},
		{name: "same model name under another provider", summarize: []string{"p/m"}, active: []string{"p/m"},
			prices:        map[provider.ModelKey]config.ModelPrice{pk("q", "m"): price(3, 15)},
			wantSummarize: "p/m", wantActive: "p/m"},
		{name: "model name with a slash keys at the first slash", summarize: []string{"ollama/lib/m"}, active: []string{"ollama/lib/m"},
			prices:        map[provider.ModelKey]config.ModelPrice{pk("ollama", "lib/m"): price(3, 15)},
			wantSummarize: "ollama/lib/m", wantActive: "ollama/lib/m", wantPriced: true},
		{name: "recommendation mode: empty active chain", summarize: []string{"p/m"}, active: nil,
			prices:        map[provider.ModelKey]config.ModelPrice{pk("p", "m"): price(3, 15)},
			wantSummarize: "p/m", wantPriced: true},
		{name: "no summarize route", summarize: nil, active: []string{"p/m"},
			prices:     map[provider.ModelKey]config.ModelPrice{pk("p", "m"): price(3, 15)},
			wantActive: "p/m"},
		{name: "both empty, nil prices"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			gotS, gotA, gotP := summarizeNoticeInputs(tc.summarize, tc.active, tc.prices)
			if gotS != tc.wantSummarize || gotA != tc.wantActive || gotP != tc.wantPriced {
				t.Fatalf("summarizeNoticeInputs = (%q, %q, %v), want (%q, %q, %v)",
					gotS, gotA, gotP, tc.wantSummarize, tc.wantActive, tc.wantPriced)
			}
		})
	}
}

// Through run(): the note reaches stderr only when the summarize route and
// the active route resolve to the same priced model. #857: it is a golem
// section note drawn at the transition, so each run goes to its scripted EOF.
func TestRunStartupNoticeSummarizeSharesChat(t *testing.T) {
	for _, tc := range []struct {
		name  string
		edit  func(string) string
		extra []string
		want  bool
		also  string // a golem row the run must also print, proving the mode under test
	}{
		{name: "shared and priced", edit: priceAgentRole, want: true},
		{name: "shared and unpriced", edit: func(s string) string { return s }},
		// Both models are priced, so only the model mismatch can keep the
		// notice away.
		{name: "both priced but summarize is another model", edit: func(s string) string {
			s = strings.Replace(priceAgentRole(s), `"summarize": "agent"`, `"summarize": "swap"`, 1)
			return strings.Replace(s, `"think_mode": "none",`, `"think_mode": "none", `+pricedAgentRole+`,`, 1)
		}},
		{name: "priced but compression off", edit: priceAgentRole, extra: []string{"-no-compress"}},
		// No defaults.agent: the active chain is empty, so there is no active
		// model to share. Building the notice inputs must not index it.
		{name: "priced in recommendation mode", edit: func(s string) string {
			return strings.Replace(priceAgentRole(s), `"agent": "agent", `, "", 1)
		}, also: `^primary +model recommendation \(use case: agent\)$`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fx := newModelSwitchFixture(t, "")
			raw, err := os.ReadFile(fx.configPath)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(fx.configPath, []byte(tc.edit(string(raw))), 0o600); err != nil {
				t.Fatal(err)
			}
			stderr := fx.toEOF(t, tc.extra)
			// Absent rows look for the prefix, not one exact line: a note
			// that named any other model must fail them too.
			if has := strings.Contains(stderr, "summarize uses the same model"); has != tc.want {
				t.Fatalf("note present = %v, want %v; stderr:\n%s", has, tc.want, stderr)
			}
			exact := regexp.MustCompile(`^note +` + regexp.QuoteMeta(summarizeSharedNotice("primary/agent-model")) + `$`)
			if got := placements(stderr, exact); tc.want && (len(got) != 1 || got[0] != "golem") {
				t.Fatalf("note row not exact (in %v); stderr:\n%s", got, stderr)
			}
			if tc.also != "" && len(placements(stderr, regexp.MustCompile(tc.also))) != 1 {
				t.Fatalf("stderr missing %q:\n%s", tc.also, stderr)
			}
		})
	}
}

// priceAgentRole prices the fixture's agent role (primary/agent-model).
func priceAgentRole(raw string) string {
	return strings.Replace(raw, `"context_window": 32768,`, `"context_window": 32768, `+pricedAgentRole+`,`, 1)
}

func TestParseFlags_RejectsPositionalArguments(t *testing.T) {
	// A stray positional stops flag.Parse, silently dropping every later flag
	// (`golem -agentflow-status status -json` would emit human output with
	// machine exit codes), so leftovers are an error rather than ignored.
	if _, err := parseFlags([]string{"-agentflow-status", "status", "-json"}); err == nil || !strings.Contains(err.Error(), "positional") {
		t.Fatalf("parseFlags = %v, want positional-argument rejection", err)
	}
}

func TestParseFlags_Defaults(t *testing.T) {
	f, err := parseFlags([]string{})
	if err != nil {
		t.Fatalf("parseFlags: %v", err)
	}
	if f.root != "." {
		t.Errorf("root = %q, want \".\"", f.root)
	}
}

func TestMainFeedbackConstructionGate(t *testing.T) {
	root := t.TempDir()
	paths, opens := 0, 0
	getenv := func(string) string { paths++; return t.TempDir() }
	opener := func(context.Context, string, sqlitedsn.Target, string, func(string)) (*feedbackService, error) {
		opens++
		return nil, errors.New("open failed")
	}

	service, issue := openConfiguredFeedback(context.Background(), false, root, "", getenv, func(string) {}, opener)
	if service != nil || issue != (storeIssue{}) || paths != 0 || opens != 0 {
		t.Fatalf("flag-off gate: service=%v issue=%+v paths=%d opens=%d", service, issue, paths, opens)
	}
	db := filepath.Join(t.TempDir(), "feedback.db")
	service, issue = openConfiguredFeedback(context.Background(), true, root, db, getenv, func(string) {}, opener)
	if want := (storeIssue{feature: featureFeedback, cause: storeOpen, resource: resolvedDisk(t, db, sqlitedsn.Options{Form: sqlitedsn.Lexical, Policy: sqlitedsn.ReadWrite}), explicit: true}); service != nil || opens != 1 || issue != want {
		t.Fatalf("open failure: service=%v issue=%+v opens=%d; want %+v", service, issue, opens, want)
	}
}

func TestRunFeedbackConstructionGate(t *testing.T) {
	configPath, root := writeRunLifecycleConfig(t)
	baseArgs := []string{"-config", configPath, "-root", root, "-p", "done", "-no-probe", "-no-cap-probe", "-no-session", "-no-memory", "-no-project-context"}
	errStop := errors.New("stop after startup")

	for _, tc := range []struct {
		name         string
		args         []string
		wantOpens    int
		wantWarnings int
		openSucceeds bool
	}{
		{name: "flag off", wantOpens: 0},
		{name: "no rag", args: []string{"-feedback", "-no-rag"}, wantOpens: 0},
		{name: "open failure", args: []string{"-feedback"}, wantOpens: 1, wantWarnings: 1},
		{name: "empty report", args: []string{"-feedback"}, wantOpens: 1, openSucceeds: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stdin, stdout, stderr := runTestFiles(t)
			opens := 0
			var svc *feedbackService
			if tc.openSucceeds {
				svc = feedbackServiceForStore(root, &feedbackBlockingStore{}, feedbackTestWarn(t))
			}
			err := run(append(append([]string{}, baseArgs...), tc.args...), stdin, stdout, stderr, runHooks{
				openFeedback: func(context.Context, string, sqlitedsn.Target, string, func(string)) (*feedbackService, error) {
					opens++
					if svc != nil {
						return svc, nil
					}
					return nil, errors.New("open failed")
				},
				startAutoIndex: func() func() { return func() {} },
				afterAutoIndexStart: func(lineSourceMode, *readyRetrieve, *feedbackService) error {
					return errStop
				},
			})
			if !errors.Is(err, errStop) {
				t.Fatalf("run error = %v, want test stop", err)
			}
			if opens != tc.wantOpens {
				t.Fatalf("feedback opens = %d, want %d", opens, tc.wantOpens)
			}
			warningText := readRunTestFile(t, stderr)
			if got := strings.Count(warningText, "behavioral feedback is off:"); got != tc.wantWarnings {
				t.Fatalf("feedback warnings = %d, want %d; stderr:\n%s", got, tc.wantWarnings, warningText)
			}
			if strings.Contains(warningText, "behavioral feedback: attempted=") {
				t.Fatalf("empty or disabled feedback printed a shutdown report:\n%s", warningText)
			}
		})
	}
}

func TestRunReturnsCheckpointStoreCloseError(t *testing.T) {
	configPath, root := writeRunLifecycleConfig(t)
	stdin, stdout, stderr := runTestFiles(t)
	errStop := errors.New("stop after checkpoint open")

	err := run([]string{"-config", configPath, "-root", root, "-allow-write", "-no-probe", "-no-cap-probe", "-no-session", "-no-memory", "-no-project-context", "-no-auto-index"}, stdin, stdout, stderr, runHooks{
		afterCheckpointOpen: func(store *checkpointStore) error {
			if err := store.lease.file.Close(); err != nil {
				t.Fatalf("close checkpoint lease early: %v", err)
			}
			return errStop
		},
	})
	if !errors.Is(err, errStop) {
		t.Fatalf("run error = %v, want test stop", err)
	}
	if !errors.Is(err, os.ErrClosed) {
		t.Fatalf("run error = %v, want checkpoint close error", err)
	}
}

func TestRunReportsDerivedInputCeilingFromConfig(t *testing.T) {
	configPath, root := writeRunLifecycleConfig(t)
	stdin, stdout, stderr := runTestFiles(t)
	errStop := errors.New("stop after startup")
	// #857: -v, where the ceiling line is now; the details print before the
	// auto-index hook this run stops at.
	err := run([]string{"-config", configPath, "-root", root, "-no-probe", "-no-cap-probe", "-no-session", "-no-memory", "-no-project-context", "-no-auto-index", "-v"}, stdin, stdout, stderr, runHooks{
		startAutoIndex: func() func() { return func() {} },
		afterAutoIndexStart: func(lineSourceMode, *readyRetrieve, *feedbackService) error {
			return errStop
		},
	})
	if !errors.Is(err, errStop) {
		t.Fatalf("run error = %v, want test stop", err)
	}
	got := readRunTestFile(t, stderr)
	if !strings.Contains(got, "input ceiling: 30720 tokens (chain minimum)") {
		t.Fatalf("stderr missing derived input ceiling:\n%s", got)
	}
}

func TestRunReportsDerivedInputCeilingFromFingerprint(t *testing.T) {
	configPath, root := writeRunLifecycleConfig(t) // isolates XDG_DATA_HOME
	raw, err := os.ReadFile(configPath)
	if err != nil {
		t.Fatal(err)
	}
	withoutContext := strings.Replace(string(raw), `, "context_window": 32768`, "", 1)
	if withoutContext == string(raw) {
		t.Fatal("test config did not contain context_window")
	}
	if err := os.WriteFile(configPath, []byte(withoutContext), 0o600); err != nil {
		t.Fatal(err)
	}

	handle, issue := openCapProbeStore(context.Background(), os.Getenv, root)
	if handle == nil || issue != (storeIssue{}) {
		t.Fatalf("open fingerprint store = %v, issue %+v", handle, issue)
	}
	if err := handle.Profiles().Save(context.Background(), fingerprint.Profile{
		BackendID:        "test",
		ModelName:        "agent-model",
		ModelDigest:      "config-caps:chat,stream,tool_call",
		ProfileVersion:   fingerprint.CurrentProfileVersion,
		EffectiveContext: 24_576,
		TestedAt:         time.Now(),
	}); err != nil {
		t.Fatalf("save fingerprint profile: %v", err)
	}
	if err := handle.Close(); err != nil {
		t.Fatalf("close fingerprint store: %v", err)
	}

	stdin, stdout, stderr := runTestFiles(t)
	errStop := errors.New("stop after startup")
	err = run([]string{"-config", configPath, "-root", root, "-no-probe", "-no-cap-probe", "-no-session", "-no-memory", "-no-project-context", "-no-auto-index", "-v"}, stdin, stdout, stderr, runHooks{
		startAutoIndex: func() func() { return func() {} },
		afterAutoIndexStart: func(lineSourceMode, *readyRetrieve, *feedbackService) error {
			return errStop
		},
	})
	if !errors.Is(err, errStop) {
		t.Fatalf("run error = %v, want test stop", err)
	}
	got := readRunTestFile(t, stderr)
	if !strings.Contains(got, "input ceiling: 22528 tokens (chain minimum)") {
		t.Fatalf("stderr missing fingerprint-derived input ceiling:\n%s", got)
	}
}

func TestRunWarnsWhenFingerprintCacheDegradesWithCapProbeDisabled(t *testing.T) {
	blocker := filepath.Join(t.TempDir(), "blocker")
	if err := os.WriteFile(blocker, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	configPath, root := writeRunLifecycleConfig(t)
	// Override the helper's isolated XDG_DATA_HOME with a non-directory so the
	// store open fails and degrades.
	t.Setenv("XDG_DATA_HOME", blocker)
	stdin, stdout, stderr := runTestFiles(t)
	errStop := errors.New("stop after startup")
	err := run([]string{"-config", configPath, "-root", root, "-no-probe", "-no-cap-probe", "-no-session", "-no-memory", "-no-project-context", "-no-auto-index"}, stdin, stdout, stderr, runHooks{
		startAutoIndex: func() func() { return func() {} },
		afterAutoIndexStart: func(lineSourceMode, *readyRetrieve, *feedbackService) error {
			return errStop
		},
	})
	if !errors.Is(err, errStop) {
		t.Fatalf("run error = %v, want test stop", err)
	}
	if got := readRunTestFile(t, stderr); !strings.Contains(flat(got), "capability check results last for this run only: "+filepath.Join(blocker, "golem", "fingerprints.db")+" could not be opened") {
		t.Fatalf("stderr missing fingerprint degradation warning:\n%s", got)
	}
}

func TestRunStopsAutoIndexInEveryDispatchBranch(t *testing.T) {
	configPath, root := writeRunLifecycleConfig(t)
	baseArgs := []string{"-config", configPath, "-root", root, "-no-probe", "-no-cap-probe", "-no-session", "-no-memory", "-no-project-context", "-no-auto-index"}
	errStop := errors.New("stop after auto-index start")

	for _, tc := range []struct {
		name string
		args []string
		mode lineSourceMode
	}{
		{name: "answer only", args: []string{"-goal", "plan it"}, mode: sourceAnswerOnly},
		{name: "noninteractive", args: []string{"-p", "done"}, mode: sourceNone},
		{name: "repl", mode: sourceREPL},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stdin, stdout, stderr := runTestFiles(t)
			var events []string
			err := run(append(append([]string{}, baseArgs...), tc.args...), stdin, stdout, stderr, runHooks{
				startAutoIndex: func() func() {
					return func() { events = append(events, "auto-index") }
				},
				afterAutoIndexStart: func(got lineSourceMode, _ *readyRetrieve, _ *feedbackService) error {
					if got != tc.mode {
						t.Fatalf("dispatch mode = %v, want %v", got, tc.mode)
					}
					return errStop
				},
				closed: func(name string) { events = append(events, name) },
			})
			if !errors.Is(err, errStop) {
				t.Fatalf("run error = %v, want test stop", err)
			}
			if len(events) == 0 || events[0] != "auto-index" {
				t.Fatalf("shutdown events = %v, want branch-local auto-index stop first", events)
			}
			if got := strings.Count(strings.Join(events, ","), "auto-index"); got != 1 {
				t.Fatalf("auto-index stop count = %d, events = %v", got, events)
			}
		})
	}
}

func TestRunRendersCumulativeFeedbackShutdownReport(t *testing.T) {
	configPath, root := writeRunLifecycleConfig(t)
	stdin, stdout, stderr := runTestFiles(t)
	svc := feedbackServiceForStore(root, &feedbackBlockingStore{}, feedbackTestWarn(t))
	svc.report = feedbackReport{
		attempted:              9,
		completed:              4,
		dropped:                5,
		reasons:                map[string]int{dropOverflowNewest: 3, dropOperationFailed: 2},
		presentationDuplicates: 6,
		presentationJoinMisses: 7,
	}
	closeErr := errors.New("close failed " + plainMarker)
	svc.closeWriter = func() error { return closeErr }
	errStop := errors.New("stop after startup")

	err := run([]string{"-config", configPath, "-root", root, "-feedback", "-no-probe", "-no-cap-probe", "-no-session", "-no-memory", "-no-project-context", "-no-auto-index"}, stdin, stdout, stderr, runHooks{
		openFeedback: func(context.Context, string, sqlitedsn.Target, string, func(string)) (*feedbackService, error) {
			return svc, nil
		},
		startAutoIndex: func() func() { return func() {} },
		afterAutoIndexStart: func(lineSourceMode, *readyRetrieve, *feedbackService) error {
			return errStop
		},
	})
	if !errors.Is(err, errStop) {
		t.Fatalf("run error = %v, want test stop", err)
	}
	got := readRunTestFile(t, stderr)
	want := "behavioral feedback: attempted=9 completed=4 dropped=5 drop_reasons=operation-failed:2,overflow-newest:3 duplicates=6 join_misses=7\n"
	if !strings.Contains(got, want) {
		t.Fatalf("stderr missing cumulative report %q:\n%s", want, got)
	}
	// An untyped close error has no safe words: the line names the database.
	if count := strings.Count(got, "behavioral feedback close failed: the feedback database reported an error\n"); count != 1 || strings.Contains(got, plainMarker) {
		t.Fatalf("close error count = %d, want 1 and no error text; stderr:\n%s", count, got)
	}
}

func TestRunShutdownDrainsBorrowedWeighterBeforeFeedbackClose(t *testing.T) {
	for _, current := range []bool{false, true} {
		name := "ready generation"
		if current {
			name = "current explicit generation"
		}
		t.Run(name, func(t *testing.T) {
			configPath, root := writeRunLifecycleConfig(t)
			stdin, stdout, stderr := runTestFiles(t)
			errStop := errors.New("stop with retrieval active")
			weighter := &runBlockingWeighter{entered: make(chan struct{}), release: make(chan struct{})}
			svc := feedbackServiceForStore(root, &feedbackBlockingStore{}, feedbackTestWarn(t))
			svc.weighter = weighter
			// The ready generation is the automatic retrieve tool, which only
			// Trusted mounts (#387).
			args := []string{"-config", configPath, "-root", root, "-profile", "trusted", "-feedback", "-no-probe", "-no-cap-probe", "-no-session", "-no-memory", "-no-project-context"}
			if current {
				dbPath := filepath.Join(t.TempDir(), "explicit.db")
				seedIndex(t, dbPath, workspaceID(root), "test/qwen3-embedding:8b")
				args = append(args, "-rag-db", dbPath)
			}

			var mu sync.Mutex
			var events []string
			runtimeClosed := make(chan struct{})
			retrievalClosed := make(chan struct{})
			feedbackClosed := make(chan struct{})
			var runtimeOnce, retrievalOnce, feedbackOnce sync.Once
			closed := func(name string) {
				mu.Lock()
				events = append(events, name)
				mu.Unlock()
				switch name {
				case "runtime":
					runtimeOnce.Do(func() { close(runtimeClosed) })
				case "retrieval":
					retrievalOnce.Do(func() { close(retrievalClosed) })
				case "feedback":
					feedbackOnce.Do(func() { close(feedbackClosed) })
				}
			}
			// Recorded inside WeightsBatch before it returns, so the append
			// happens-before inflight.Done and therefore before the "retrieval"
			// event a draining close records; the final wantEvents order is a
			// machine-enforced happens-before chain, not a scheduling sample.
			weighter.done = func() {
				mu.Lock()
				events = append(events, "invoke-done")
				mu.Unlock()
			}

			releaseResult := make(chan error, 1)
			err := run(args, stdin, stdout, stderr, runHooks{
				openFeedback: func(context.Context, string, sqlitedsn.Target, string, func(string)) (*feedbackService, error) {
					return svc, nil
				},
				startAutoIndex: func() func() {
					return func() {
						mu.Lock()
						events = append(events, "auto-index")
						mu.Unlock()
					}
				},
				afterAutoIndexStart: func(mode lineSourceMode, ready *readyRetrieve, gotSvc *feedbackService) error {
					if mode != sourceREPL || gotSvc != svc {
						t.Fatalf("startup hook mode/service = %v/%p, want REPL/%p", mode, gotSvc, svc)
					}
					if ready == nil {
						t.Fatal("retrieve controller is nil")
					}
					if !current {
						ready.install(newRetrievalReader(&agenttools.Retrieve{R: runBorrowingRetriever{weighter: gotSvc.behavioralWeighter()}}, func() error { return nil }))
					}
					active := ready.liveTool()
					type invokeOutcome struct {
						result agent.ToolResult
						err    error
					}
					invokeResult := make(chan invokeOutcome, 1)
					go func() {
						result, invokeErr := active.Invoke(context.Background(), json.RawMessage(`{"query":"active"}`))
						invokeResult <- invokeOutcome{result: result, err: invokeErr}
					}()
					select {
					case <-weighter.entered:
					case outcome := <-invokeResult:
						t.Fatalf("retrieval returned before borrowing the feedback weighter: result=%+v err=%v", outcome.result, outcome.err)
					case <-time.After(time.Second):
						t.Fatal("retrieval did not borrow the feedback weighter")
					}
					go func() {
						select {
						case <-runtimeClosed:
						case <-time.After(time.Second):
							close(weighter.release)
							releaseResult <- errors.New("runtime did not close after shutdown began")
							return
						}
						// Level-triggered: a closed channel stays ready, so a
						// premature close is detected no matter when this select
						// runs — unlike the previous non-blocking default, which
						// had to win a scheduling race against run()'s defers.
						// Under a correct drain neither channel can close while
						// the weighter is still borrowed; the timeout is pure
						// latency on the passing path, never a pass/fail edge.
						select {
						case <-retrievalClosed:
							close(weighter.release)
							releaseResult <- errors.New("retrieval closed while it still borrowed the feedback weighter")
						case <-feedbackClosed:
							close(weighter.release)
							releaseResult <- errors.New("feedback closed while retrieval still borrowed its weighter")
						case <-time.After(500 * time.Millisecond):
							close(weighter.release)
							releaseResult <- nil
						}
					}()
					return errStop
				},
				closed: closed,
			})
			if !errors.Is(err, errStop) {
				t.Fatalf("run error = %v, want test stop", err)
			}
			if releaseErr := <-releaseResult; releaseErr != nil {
				t.Fatal(releaseErr)
			}
			mu.Lock()
			gotEvents := append([]string(nil), events...)
			mu.Unlock()
			wantEvents := []string{"auto-index", "runtime", "invoke-done", "retrieval", "feedback"}
			if fmt.Sprint(gotEvents) != fmt.Sprint(wantEvents) {
				t.Fatalf("shutdown events = %v, want %v", gotEvents, wantEvents)
			}
		})
	}
}

type runBlockingWeighter struct {
	entered chan struct{}
	release chan struct{}
	once    sync.Once
	done    func() // runs after release, before WeightsBatch returns
}

func (w *runBlockingWeighter) WeightsBatch(context.Context, []string) (map[string]float64, error) {
	w.once.Do(func() { close(w.entered) })
	<-w.release
	if w.done != nil {
		w.done()
	}
	return map[string]float64{}, nil
}

type runBorrowingRetriever struct{ weighter rag.BehavioralWeighter }

func (t runBorrowingRetriever) Retrieve(ctx context.Context, _ string, _ int) ([]rag.SearchResult, error) {
	_, err := t.weighter.WeightsBatch(ctx, []string{"chunk"})
	return nil, err
}
func (runBorrowingRetriever) BuildContext([]rag.SearchResult, int) string { return "done" }

// isolateUserDirs gives one test its own home and config dirs, as
// isolateTestHome does for the whole package: HOME and XDG_CONFIG_HOME on
// POSIX, USERPROFILE, APPDATA and LOCALAPPDATA on Windows. TestMain already
// keeps every test off the developer's real dirs; this stops tests sharing
// TestMain's one temp home, so a file one test leaves where run() reads
// os.UserConfigDir (consultants.json, REPL commands) never reaches another's.
func isolateUserDirs(t *testing.T) {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home) // os.UserHomeDir on Windows
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("APPDATA", t.TempDir()) // os.UserConfigDir on Windows
	t.Setenv("LOCALAPPDATA", t.TempDir())
}

// C6: a malformed consultants.json in the config dir a test starts with (in
// the package, TestMain's shared temp home; here a dir of the test's own)
// never reaches a run set up by writeRunLifecycleConfig.
func TestRunLifecycleConfigIsolatesUserDirs(t *testing.T) {
	poisoned := t.TempDir()
	t.Setenv("HOME", poisoned)
	t.Setenv("USERPROFILE", poisoned)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(poisoned, ".config"))
	t.Setenv("APPDATA", filepath.Join(poisoned, "AppData", "Roaming"))
	t.Setenv("LOCALAPPDATA", filepath.Join(poisoned, "AppData", "Local"))
	dir, err := os.UserConfigDir()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(dir, "go-llm"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "go-llm", "consultants.json"), []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	configPath, root := writeRunLifecycleConfig(t)
	runStartupPrep(t, configPath, root)
}

func writeRunLifecycleConfig(t *testing.T) (string, string) {
	t.Helper()
	// run() opens the shared fingerprint DB whenever the ceiling is derived,
	// even under -no-cap-probe; isolate every lifecycle test from the
	// developer's real $XDG_DATA_HOME/golem/fingerprints.db, and give the run
	// its own home and config dirs (isolateUserDirs). Tests that need a custom
	// location override after calling this helper.
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	isolateUserDirs(t)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/v1/models":
			_, _ = io.WriteString(w, `{"data":[{"id":"agent-model"},{"id":"qwen3-embedding:8b"}]}`)
		case "/v1/embeddings":
			embedding := make([]float64, 768)
			embedding[0] = 1
			_ = json.NewEncoder(w).Encode(map[string]any{
				"data":  []any{map[string]any{"embedding": embedding, "index": 0}},
				"model": "qwen3-embedding:8b",
			})
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(server.Close)
	root := t.TempDir()
	configPath := filepath.Join(t.TempDir(), "models.json")
	configJSON := fmt.Sprintf(`{
  "providers": {"test": {"base_url": %q, "api_format": "openai-compat", "timeout": "2s"}},
  "models": {
    "agent": {"name": "agent-model", "provider": "test", "type": "dense", "context_window": 32768,
      "capabilities": ["chat", "stream", "tool_call"]},
	"embedding": {"name": "qwen3-embedding:8b", "provider": "test", "type": "embedding", "dimensions": 768,
      "capabilities": ["embed"]}
  },
  "defaults": {"agent": "agent", "embedding": "embedding"}
}`, server.URL)
	if err := os.WriteFile(configPath, []byte(configJSON), 0o600); err != nil {
		t.Fatal(err)
	}
	return configPath, root
}

func runTestFiles(t *testing.T) (*os.File, *os.File, *os.File) {
	t.Helper()
	files := make([]*os.File, 3)
	for i := range files {
		file, err := os.CreateTemp(t.TempDir(), "run-file")
		if err != nil {
			t.Fatal(err)
		}
		files[i] = file
		t.Cleanup(func() { _ = file.Close() })
	}
	return files[0], files[1], files[2]
}

func readRunTestFile(t *testing.T, file *os.File) string {
	t.Helper()
	if _, err := file.Seek(0, io.SeekStart); err != nil {
		t.Fatal(err)
	}
	contents, err := io.ReadAll(file)
	if err != nil {
		t.Fatal(err)
	}
	return string(contents)
}

func TestParseFlags_FeedbackHelpDescribesCollectionAndRanking(t *testing.T) {
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	original := os.Stderr
	t.Cleanup(func() { os.Stderr = original })
	os.Stderr = w
	_, parseErr := parseFlags([]string{"-help"})
	os.Stderr = original
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = r.Close() }()
	help, err := io.ReadAll(r)
	if err != nil {
		t.Fatal(err)
	}
	if !errors.Is(parseErr, flag.ErrHelp) || !strings.Contains(string(help), "enable local behavioral feedback collection and retrieval ranking") {
		t.Fatalf("parse error=%v help=%q", parseErr, help)
	}
}

func TestParseFlags_Overrides(t *testing.T) {
	f, err := parseFlags([]string{"-root", "/x", "-config", "/c/models.json", "-no-color", "-max-steps", "8"})
	if err != nil {
		t.Fatalf("parseFlags: %v", err)
	}
	if f.root != "/x" || f.configPath != "/c/models.json" || !f.noColor || f.maxSteps != 8 {
		t.Errorf("flags = %+v, unexpected", f)
	}
}

func TestInterruptSignalsExcludeSIGTERM(t *testing.T) {
	for _, sig := range interruptSignals() {
		if sig == syscall.SIGTERM {
			t.Fatal("SIGTERM must keep Go's default process-termination behavior")
		}
	}
}

func TestParseFlags_SessionDefaults(t *testing.T) {
	f, err := parseFlags([]string{})
	if err != nil {
		t.Fatalf("parseFlags: %v", err)
	}
	if f.noSession || f.fresh || f.sessionID != "" {
		t.Errorf("session flag defaults wrong: %+v", f)
	}
}

func TestParseFlags_SessionOverrides(t *testing.T) {
	f, err := parseFlags([]string{"-no-session", "-fresh", "-session", "mychat"})
	if err != nil {
		t.Fatalf("parseFlags: %v", err)
	}
	if !f.noSession || !f.fresh || f.sessionID != "mychat" {
		t.Errorf("session overrides wrong: %+v", f)
	}
}

func TestValidateFlags(t *testing.T) {
	if err := validateFlags(flags{fresh: true, sessionID: "x"}); err == nil {
		t.Error("-fresh with -session must error (mutually exclusive)")
	}
	if err := validateFlags(flags{fresh: true}); err != nil {
		t.Errorf("-fresh alone must be allowed, got %v", err)
	}
	if err := validateFlags(flags{sessionID: "x"}); err != nil {
		t.Errorf("-session alone must be allowed, got %v", err)
	}
}

func TestStartupNotices_SessionLine(t *testing.T) {
	// #857: a start detail.
	got := startupStartDetails(startupInfo{
		sessionLine: "session: workspace:abcd (new)",
	})
	joined := strings.Join(got, "\n")
	if !strings.Contains(joined, "session: workspace:abcd (new)") {
		t.Errorf("session line missing in:\n%s", joined)
	}
}

func TestStartupNotices_MCPLine(t *testing.T) {
	// #857: a fixed -v detail.
	got := startupFixedDetails(startupInfo{
		mcpLine: "mcp: attached 3 tool(s) from 2 configured server(s)",
	})
	joined := strings.Join(got, "\n")
	if !strings.Contains(joined, "mcp: attached 3 tool(s) from 2 configured server(s)") {
		t.Errorf("mcp line missing in:\n%s", joined)
	}
}

func TestParseFlags_MCPServersRepeatable(t *testing.T) {
	f, err := parseFlags([]string{"-mcp-stdio", "npx a", "-mcp-stdio", "npx b", "-mcp-http", "https://h/mcp"})
	if err != nil {
		t.Fatal(err)
	}
	if len(f.mcpStdio) != 2 {
		t.Errorf("mcpStdio = %v, want 2 entries", f.mcpStdio)
	}
	if len(f.mcpHTTP) != 1 {
		t.Errorf("mcpHTTP = %v, want 1 entry", f.mcpHTTP)
	}
}

func TestValidateFlags_NoRagWithRagDBExclusive(t *testing.T) {
	err := validateFlags(flags{noRag: true, ragDB: "/x.db"})
	if err == nil {
		t.Fatal("want error when -no-rag and -rag-db are both set")
	}
}

func TestValidateFlags_FeedbackDBRequiresFeedback(t *testing.T) {
	if err := validateFlags(flags{feedbackDB: "/x.db"}); err == nil {
		t.Fatal("want error when -feedback-db is set without -feedback")
	}
	if err := validateFlags(flags{feedback: true, feedbackDB: "/x.db"}); err != nil {
		t.Fatalf("want no error when -feedback and -feedback-db both set: %v", err)
	}
}

func TestParseFlags_NoRag(t *testing.T) {
	f, err := parseFlags([]string{"-no-rag"})
	if err != nil {
		t.Fatal(err)
	}
	if !f.noRag {
		t.Error("noRag = false, want true")
	}
}

func TestParseFlagsProjectContextOptOut(t *testing.T) {
	f, err := parseFlags([]string{"-no-project-context"})
	if err != nil {
		t.Fatalf("parseFlags: %v", err)
	}
	if !f.noProjectContext {
		t.Fatal("-no-project-context should set noProjectContext")
	}
	f2, err := parseFlags(nil)
	if err != nil {
		t.Fatalf("parseFlags defaults: %v", err)
	}
	if f2.noProjectContext {
		t.Fatal("noProjectContext must default to false")
	}
}

func TestParseFlagsAllowExec(t *testing.T) {
	f, err := parseFlags([]string{"-allow-exec"})
	if err != nil {
		t.Fatal(err)
	}
	if !f.allowExec {
		t.Error("allowExec should be true")
	}
}

// #857: the project-context detail (a discovery that found no documents) is
// informational, never rendered as a warning.
func TestStartupNoticesProjectContextLineIsInformational(t *testing.T) {
	sess := &replSession{projectContext: &projectContextState{}}
	joined := strings.Join(liveDetails(sess, true), "\n")
	if !strings.Contains(joined, "project context: no documents") {
		t.Fatalf("startup details missing project context line:\n%s", joined)
	}
	if strings.Contains(joined, "warning: project context") {
		t.Fatalf("project context line must not be rendered as a warning:\n%s", joined)
	}
}

func TestParseFlagsNoMemory(t *testing.T) {
	f, err := parseFlags([]string{"-no-memory"})
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if !f.noMemory {
		t.Error("-no-memory not parsed")
	}
	def, _ := parseFlags(nil)
	if def.noMemory {
		t.Error("noMemory should default false")
	}
}

func TestParsePressureWarnFlag(t *testing.T) {
	f, err := parseFlags(nil)
	if err != nil {
		t.Fatal(err)
	}
	if f.pressureWarn != 75 {
		t.Fatalf("default pressureWarn = %d, want 75", f.pressureWarn)
	}
	f, err = parseFlags([]string{"-pressure-warn", "0"})
	if err != nil || f.pressureWarn != 0 {
		t.Fatalf("explicit 0: f=%d err=%v", f.pressureWarn, err)
	}
}

func TestValidatePressureWarnRange(t *testing.T) {
	if err := validateFlags(flags{pressureWarn: 75}); err != nil {
		t.Fatalf("75 should be valid: %v", err)
	}
	if err := validateFlags(flags{pressureWarn: -1}); err == nil {
		t.Fatal("negative pressureWarn should be rejected")
	}
	if err := validateFlags(flags{pressureWarn: 101}); err == nil {
		t.Fatal(">100 pressureWarn should be rejected")
	}
}

func TestAgentMemoryFlag(t *testing.T) {
	f, err := parseFlags(nil)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if f.agentMemory {
		t.Error("agent memory must default to disabled (opt-in)")
	}
	f, err = parseFlags([]string{"-agent-memory"})
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if !f.agentMemory {
		t.Error("-agent-memory not parsed")
	}
}

func TestStartupNoticesAgentMemoryLine(t *testing.T) {
	// #857: the healthy line is a fixed -v detail.
	lines := startupFixedDetails(startupInfo{agentMemoryLine: "agent memory: enabled"})
	joined := strings.Join(lines, "\n")
	if !strings.Contains(joined, "agent memory: enabled") {
		t.Errorf("notices missing agent memory line: %v", lines)
	}
}

func TestStartupNotices_DelegateLine(t *testing.T) {
	// #857: a fixed -v detail.
	lines := startupFixedDetails(startupInfo{delegateLine: startupDelegateLine("local/coder")})
	found := false
	for _, l := range lines {
		if l == "delegate: enabled -> local/coder" {
			found = true
		}
	}
	if !found {
		t.Fatalf("delegate notice not surfaced: %v", lines)
	}
}

func TestParseFlags_NoAutoIndex(t *testing.T) {
	f, err := parseFlags([]string{"-no-auto-index"})
	if err != nil {
		t.Fatalf("parseFlags: %v", err)
	}
	if !f.noAutoIndex {
		t.Error("-no-auto-index not parsed")
	}
	f, err = parseFlags(nil)
	if err != nil {
		t.Fatalf("parseFlags: %v", err)
	}
	if f.noAutoIndex {
		t.Error("noAutoIndex must default to false")
	}
}

func TestParseFlags_ProgressiveIsOptIn(t *testing.T) {
	f, err := parseFlags(nil)
	if err != nil {
		t.Fatal(err)
	}
	if f.progressive {
		t.Fatal("progressive summaries must default to disabled")
	}
	f, err = parseFlags([]string{"-progressive"})
	if err != nil {
		t.Fatal(err)
	}
	if !f.progressive {
		t.Fatal("-progressive did not enable progressive summaries")
	}
}

func TestParseFlags_NoAutoIndexNoConflicts(t *testing.T) {
	for _, args := range [][]string{
		{"-no-auto-index", "-rag-db", "x.db"},
		{"-no-auto-index", "-no-rag"},
	} {
		f, err := parseFlags(args)
		if err != nil {
			t.Fatalf("parseFlags(%v): %v", args, err)
		}
		if err := validateFlags(f); err != nil {
			t.Errorf("validateFlags(%v): %v", args, err)
		}
	}
}

func TestShouldStartAutoIndex(t *testing.T) {
	tests := []struct {
		name string
		f    flags
		want bool
	}{
		{name: "default", f: flags{}, want: true},
		{name: "one-shot -p", f: flags{prompt: "hi", promptSet: true}, want: false},
		{name: "planning -goal", f: flags{goalSet: true}, want: false},
		{name: "-no-auto-index", f: flags{noAutoIndex: true}, want: false},
		{name: "-no-rag", f: flags{noRag: true}, want: false},
		{name: "-rag-db", f: flags{ragDB: "x.db"}, want: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := shouldStartAutoIndex(tt.f); got != tt.want {
				t.Errorf("shouldStartAutoIndex = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestShouldPlanSummarize(t *testing.T) {
	boom := errors.New("unavailable")
	for _, tc := range []struct {
		name        string
		f           flags
		autoErr     error
		embChainErr error
		want        bool
	}{
		{"interactive compression", flags{}, nil, nil, true},
		{"one-shot", applyOneShotForTest(flags{promptSet: true, prompt: "x"}), nil, nil, false},
		{"task", applyTaskForTest(flags{planPath: "plan.json"}), nil, nil, false},
		{"auto-approved goal", applyGoalForTest(flags{goalSet: true, approvePlanLock: true}), nil, nil, false},
		{"progressive auto-index", flags{noCompress: true, progressive: true}, nil, nil, true},
		{"progressive unavailable embedding", flags{noCompress: true, progressive: true}, nil, boom, false},
		{"progressive without auto-index", flags{noCompress: true, progressive: true, noAutoIndex: true}, nil, nil, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := shouldPlanSummarize(tc.f, tc.autoErr, tc.embChainErr); got != tc.want {
				t.Fatalf("shouldPlanSummarize = %t, want %t", got, tc.want)
			}
		})
	}
}

func applyOneShotForTest(f flags) flags {
	f, _ = applyOneShotMode(f, f)
	return f
}

func applyTaskForTest(f flags) flags {
	f, _ = applyTaskMode(f, f)
	return f
}

func applyGoalForTest(f flags) flags {
	f, _ = applyGoalMode(f, f)
	return f
}

func TestAutoIndexEnabled(t *testing.T) {
	boom := errors.New("boom")
	tests := []struct {
		name     string
		f        flags
		autoErr  error
		chainErr error
		want     bool
	}{
		{name: "default", want: true},
		{name: "one-shot -p", f: flags{prompt: "hi", promptSet: true}, want: false},
		{name: "-no-auto-index", f: flags{noAutoIndex: true}, want: false},
		{name: "-no-rag", f: flags{noRag: true}, want: false},
		{name: "-rag-db", f: flags{ragDB: "x.db"}, want: false},
		{name: "auto path error", autoErr: boom, want: false},
		{name: "embed chain error", chainErr: boom, want: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := autoIndexEnabled(tt.f, tt.autoErr, tt.chainErr); got != tt.want {
				t.Errorf("autoIndexEnabled = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestStartupNotices_AutoWarmingSuppressesGenericLine(t *testing.T) {
	info := startupInfo{
		retrieveLine:      "retrieve: auto-index warming in background",
		retrieveOmitted:   false,
		retrieveRequested: true,
	}
	// #857: the warming line is a start detail, as the generic line would be.
	joined := strings.Join(append(startupStartDetails(info), startupFixedDetails(info)...), "\n")
	if !strings.Contains(joined, "retrieve: auto-index warming in background") {
		t.Errorf("missing warming line in %q", joined)
	}
	if strings.Contains(joined, "retrieve unavailable") {
		t.Errorf("generic no-index line must not print in auto mode: %q", joined)
	}
}

func TestParseFlags_PromptSkipsAutoIndex(t *testing.T) {
	f, err := parseFlags([]string{"-p", "hello"})
	if err != nil {
		t.Fatalf("parseFlags: %v", err)
	}
	if err := validateFlags(f); err != nil {
		t.Fatalf("validateFlags: %v", err)
	}
	if shouldStartAutoIndex(f) {
		t.Error("one-shot -p must not start the background auto-index")
	}
}

func TestParseFlags_TaskMode(t *testing.T) {
	f, err := parseFlags([]string{"-plan", "plan.json", "-approve-plan-edits", "-approve-plan-gates"})
	if err != nil {
		t.Fatal(err)
	}
	if f.planPath != "plan.json" || !f.approveEdits || !f.approveGates {
		t.Fatalf("flags = %+v", f)
	}
}

func TestParseFlags_AgentflowStatus(t *testing.T) {
	f, err := parseFlags([]string{"-agentflow-status", "-json", "-root", "/work", "-agentflow-src", "/src"})
	if err != nil {
		t.Fatal(err)
	}
	if !f.agentflowStatus || !f.jsonOutput || f.agentflowResume {
		t.Fatalf("flags = %+v", f)
	}
	if err := validateFlags(f); err != nil {
		t.Fatal(err)
	}
}

func TestParseFlags_AgentflowResume(t *testing.T) {
	args := []string{
		"-agentflow-resume", "-plan", "plan.json", "-plan-workers", "1",
		"-approve-plan-edits", "-approve-plan-gates", "-task-brief", "brief.json", "-workflow-handoff", "route.json",
	}
	f, err := parseFlags(args)
	if err != nil {
		t.Fatal(err)
	}
	if !f.agentflowResume || f.agentflowStatus || f.planWorkers != 1 {
		t.Fatalf("flags = %+v", f)
	}
	if err := validateFlags(f); err != nil {
		t.Fatal(err)
	}
}

func TestValidateFlags_AgentflowRecovery(t *testing.T) {
	validResume := []string{"-agentflow-resume", "-plan", "plan.json", "-approve-plan-edits", "-approve-plan-gates"}
	tests := [][]string{
		{"-agentflow-status", "-agentflow-resume"},
		{"-json"},
		{"-agentflow-resume"},
		{"-agentflow-resume", "-plan", "plan.json", "-plan-workers", "2", "-approve-plan-edits", "-approve-plan-gates"},
	}
	conflicts := [][]string{
		{"-p", "do it"},
		{"-goal", "plan it"},
		{"-review-manifest", "review.json"},
		{"-evidence", "evidence.json"},
		{"-workflow-profile", "high-risk", "-workflow-reason", "override"},
		{"-rag-db", "rag.db"},
		{"-delegate"},
		{"-mcp-stdio", "server"},
		{"-mcp-tools", "fs=read"},
		{"-mcp-env", "fs=TOKEN"},
		{"-allow-write"},
		{"-allow-exec"},
		{"-approve-plan-lock"},
	}
	for _, conflict := range conflicts {
		tests = append(tests, append([]string{"-agentflow-status"}, conflict...))
		tests = append(tests, append(append([]string(nil), validResume...), conflict...))
	}
	for _, args := range tests {
		f, err := parseFlags(args)
		if err != nil {
			t.Fatalf("parseFlags(%v): %v", args, err)
		}
		if err := validateFlags(f); err == nil {
			t.Errorf("validateFlags(%v) unexpectedly succeeded", args)
		}
	}
}

func writeFakeAgentflow(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	path := filepath.Join(dir, "agentflow")
	script := "#!/bin/sh\nif [ \"$1\" = --version ]; then printf 'agentflow 1.3.0\\n'; exit 0; fi\nprintf '%s' \"$GOLEM_AGENTFLOW_STATUS_PAYLOAD\"\n"
	if err := os.WriteFile(path, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	return dir
}

func TestRun_AgentflowStatusDispatchesBeforeConfig(t *testing.T) {
	root := t.TempDir()
	payload := []byte("{\"state\":\"uninitialized\"}\n")
	t.Setenv("PATH", writeFakeAgentflow(t)+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("GOLEM_AGENTFLOW_STATUS_PAYLOAD", string(payload))
	out, err := os.CreateTemp(t.TempDir(), "stdout")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = out.Close() }()
	errOut, err := os.CreateTemp(t.TempDir(), "stderr")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = errOut.Close() }()

	err = run([]string{
		"-agentflow-status", "-json", "-root", root,
		"-agentflow-env", "GOLEM_AGENTFLOW_STATUS_PAYLOAD",
		"-config", filepath.Join(root, "missing-models.json"),
	}, os.Stdin, out, errOut)
	var statusErr *agentflowStatusExit
	if !errors.As(err, &statusErr) || statusErr.ExitCode() != 3 {
		t.Fatalf("run error = %v", err)
	}
	if _, err := out.Seek(0, 0); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(out.Name())
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, payload) {
		t.Fatalf("stdout = %q, want %q", got, payload)
	}
}

func TestAgentflowStatusExitHelper(t *testing.T) {
	if os.Getenv("GOLEM_AGENTFLOW_STATUS_EXIT_HELPER") != "1" {
		return
	}
	os.Args = []string{
		"golem", "-agentflow-status", "-json", "-root", os.Getenv("GOLEM_AGENTFLOW_STATUS_ROOT"),
		"-agentflow-env", "GOLEM_AGENTFLOW_STATUS_PAYLOAD",
		"-config", filepath.Join(os.Getenv("GOLEM_AGENTFLOW_STATUS_ROOT"), "missing-models.json"),
	}
	if os.Getenv("GOLEM_AGENTFLOW_STATUS_TEXT") == "1" {
		os.Args = slices.DeleteFunc(os.Args, func(arg string) bool { return arg == "-json" })
	}
	if os.Getenv("GOLEM_AGENTFLOW_STATUS_UNSET") == "1" {
		if _, ok := os.LookupEnv(statusUnsetEnvName); ok {
			os.Exit(99) // the scenario needs the approved name unset
		}
		os.Args = append(os.Args, "-agentflow-env", statusUnsetEnvName)
	}
	if src := os.Getenv("GOLEM_AGENTFLOW_STATUS_SRC"); src != "" {
		os.Args = append(os.Args, "-agentflow-src", src)
	}
	main()
	os.Exit(0)
}

// statusUnsetEnvName is approved with -agentflow-env but never set in the child.
const statusUnsetEnvName = "GOLEM_577_UNSET"

// TestAgentflowStatusRunnerFailures pins what a status process prints when the
// runner fails before AgentFlow starts: an unset approved name is named once
// (stderr in JSON mode, stdout in text mode); any other runner error stays
// silent in JSON mode. The exit code is 3 either way.
func TestAgentflowStatusRunnerFailures(t *testing.T) {
	const secret = "RUNNER-SECRET-577"
	root := t.TempDir()
	unsetLine := `approved environment variable "GOLEM_577_UNSET" is not set`
	for _, test := range []struct {
		name               string
		env                []string
		wantStdout, wantSE string
	}{
		{
			name: "json unset approved name", env: []string{"GOLEM_AGENTFLOW_STATUS_UNSET=1"},
			wantSE: "golem: " + unsetLine + "\n",
		},
		{
			name: "json generic runner failure",
			env:  []string{"GOLEM_AGENTFLOW_STATUS_SRC=" + filepath.Join(root, secret)},
		},
		{
			name: "text unset approved name", env: []string{"GOLEM_AGENTFLOW_STATUS_UNSET=1", "GOLEM_AGENTFLOW_STATUS_TEXT=1"},
			wantStdout: "agentflow status unavailable: " + unsetLine + "\n",
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			cmd := exec.Command(os.Args[0], "-test.run=^TestAgentflowStatusExitHelper$")
			cmd.Env = append(os.Environ(),
				"GOLEM_AGENTFLOW_STATUS_EXIT_HELPER=1",
				"GOLEM_AGENTFLOW_STATUS_ROOT="+root,
				"GOLEM_AGENTFLOW_STATUS_PAYLOAD={}",
			)
			cmd.Env = append(cmd.Env, test.env...)
			var stdout, stderr bytes.Buffer
			cmd.Stdout, cmd.Stderr = &stdout, &stderr
			err := cmd.Run()
			var exitErr *exec.ExitError
			if !errors.As(err, &exitErr) || exitErr.ExitCode() != 3 {
				t.Fatalf("err = %v, want exit 3; stdout=%q stderr=%q", err, stdout.String(), stderr.String())
			}
			if stdout.String() != test.wantStdout || stderr.String() != test.wantSE {
				t.Fatalf("stdout/stderr = %q / %q, want %q / %q", stdout.String(), stderr.String(), test.wantStdout, test.wantSE)
			}
			if strings.Contains(stdout.String()+stderr.String(), secret) {
				t.Fatalf("status output disclosed runner error text")
			}
		})
	}
}

func TestAgentflowStatusExitCodesDoNotPrintGenericErrors(t *testing.T) {
	root := t.TempDir()
	agentDir := filepath.Join(root, ".agent")
	if err := os.Mkdir(agentDir, 0o700); err != nil {
		t.Fatal(err)
	}
	plan := `{"schema_version":"1.0.0","steps":[{"id":"P1","gates":[{"kind":"command","run":["true"]}]}]}`
	if err := os.WriteFile(filepath.Join(agentDir, "plan.lock.json"), []byte(plan), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(agentDir, "proof-pack.json"), []byte(`{"checks":[{"status":"passed"}]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", writeFakeAgentflow(t)+string(os.PathListSeparator)+os.Getenv("PATH"))
	for _, test := range []struct {
		state string
		exit  int
	}{
		{state: "complete", exit: 0},
		{state: "step_unclaimed", exit: 2},
		{state: "uninitialized", exit: 3},
	} {
		t.Run(test.state, func(t *testing.T) {
			payload := fmt.Sprintf("{\"state\":%q}\n", test.state)
			switch test.state {
			case "complete":
				payload = `{"state":"complete","resumability":{"contract":{"plan_sha256":"plan","locked":true,"execution_contract_sha256":"execution"},"agent_id":"golem","step":null,"attempt":null,"lease":{"policy":"advisory","ttl_minutes":30,"grace_seconds":0,"expires_at":null,"state":"not_applicable","exclusive":false},"gates":[],"recovery_actions":[],"diagnostics":[]}}` + "\n"
			case "step_unclaimed":
				payload = `{"state":"step_unclaimed","step_id":"P1","resumability":{"contract":{"plan_sha256":"plan","locked":true,"execution_contract_sha256":"execution"},"agent_id":"golem","step":{"id":"P1","state":"pending","completed":false},"attempt":null,"lease":{"policy":"advisory","ttl_minutes":30,"grace_seconds":0,"expires_at":null,"state":"not_applicable","exclusive":false},"gates":[],"recovery_actions":[{"action":"claim","allowed":true,"automatic":true,"break_glass":false,"reason":"eligible"}],"diagnostics":[]}}` + "\n"
			}
			cmd := exec.Command(os.Args[0], "-test.run=^TestAgentflowStatusExitHelper$")
			cmd.Env = append(os.Environ(),
				"GOLEM_AGENTFLOW_STATUS_EXIT_HELPER=1",
				"GOLEM_AGENTFLOW_STATUS_ROOT="+root,
				"GOLEM_AGENTFLOW_STATUS_PAYLOAD="+payload,
			)
			var stdout, stderr bytes.Buffer
			cmd.Stdout, cmd.Stderr = &stdout, &stderr
			err := cmd.Run()
			gotExit := 0
			if err != nil {
				var exitErr *exec.ExitError
				if !errors.As(err, &exitErr) {
					t.Fatal(err)
				}
				gotExit = exitErr.ExitCode()
			}
			if gotExit != test.exit {
				t.Fatalf("exit = %d, want %d; stderr=%q", gotExit, test.exit, stderr.String())
			}
			if strings.Contains(stderr.String(), "golem:") {
				t.Fatalf("generic error leaked to stderr: %q", stderr.String())
			}
			if stdout.String() != payload {
				t.Fatalf("stdout = %q, want %q", stdout.String(), payload)
			}
		})
	}
}

func TestAgentflowStartupHintOnlyInOrdinaryInteractiveMode(t *testing.T) {
	for _, test := range []struct {
		name string
		f    flags
		want bool
	}{
		{name: "interactive", want: true},
		{name: "one shot", f: flags{promptSet: true}},
		{name: "task", f: flags{planPath: "plan.json"}},
		{name: "planning", f: flags{goalSet: true}},
		{name: "status", f: flags{agentflowStatus: true}},
		{name: "resume", f: flags{agentflowResume: true, planPath: "plan.json"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			if got := shouldShowAgentflowHint(test.f); got != test.want {
				t.Fatalf("shouldShowAgentflowHint() = %t, want %t", got, test.want)
			}
		})
	}

	// #857: a note (the REPL records it; see shouldShowAgentflowHint above).
	lines := liveNotes(&replSession{}, &startupView{agentflowNote: true}, false)
	want := "agentflow state detected: inspect with -agentflow-status; resume with -agentflow-resume -plan <plan>"
	if !strings.Contains(strings.Join(lines, "\n"), want) {
		t.Fatalf("startup notes missing %q: %v", want, lines)
	}
}

func TestPlanWorkers(t *testing.T) {
	f, err := parseFlags(nil)
	if err != nil {
		t.Fatal(err)
	}
	if f.planWorkers != 1 || f.planWorkersSet {
		t.Fatalf("default plan workers = %d, set=%t; want 1, false", f.planWorkers, f.planWorkersSet)
	}

	for _, workers := range []string{"1", "2"} {
		f, err = parseFlags([]string{"-plan", "plan.json", "-plan-workers", workers, "-approve-plan-edits", "-approve-plan-gates"})
		if err != nil {
			t.Fatalf("parse task workers=%s: %v", workers, err)
		}
		if err := validateFlags(f); err != nil {
			t.Fatalf("validate task workers=%s: %v", workers, err)
		}
	}

	for _, args := range [][]string{
		{"-plan-workers", "0"},
		{"-plan-workers", "-1"},
		{"-plan-workers", "1"},
		{"-plan-workers", "2"},
	} {
		f, err = parseFlags(args)
		if err != nil {
			t.Fatalf("parse %v: %v", args, err)
		}
		if err := validateFlags(f); err == nil {
			t.Fatalf("validateFlags(%v) unexpectedly succeeded", args)
		}
	}

	for _, f := range []flags{{planWorkers: -1}, {planWorkers: 2}} {
		if err := validateFlags(f); err == nil {
			t.Fatalf("direct flags %+v unexpectedly succeeded", f)
		}
	}
}

func TestParseFlags_TaskModeReviewManifest(t *testing.T) {
	f, err := parseFlags([]string{"-plan", "plan.json", "-review-manifest", "review.json", "-approve-plan-edits", "-approve-plan-gates"})
	if err != nil {
		t.Fatal(err)
	}
	if f.reviewManifest != "review.json" {
		t.Fatalf("reviewManifest = %q", f.reviewManifest)
	}
	if err := validateFlags(f); err != nil {
		t.Fatalf("review manifest with task mode rejected: %v", err)
	}
}

func TestValidateFlags_ReviewManifestRequiresPlan(t *testing.T) {
	err := validateFlags(flags{reviewManifest: "review.json"})
	if err == nil || !strings.Contains(err.Error(), "-review-manifest") || !strings.Contains(err.Error(), "-plan") {
		t.Fatalf("err = %v, want task-mode-only validation", err)
	}
}

func TestValidateFlags_PlanIncompatibleWithP(t *testing.T) {
	f := flags{planPath: "plan.json", promptSet: true, prompt: "hi"}
	if err := validateFlags(f); err == nil {
		t.Fatal("expected -plan + -p to be rejected")
	}
}

func TestValidateFlags_PlanRejectsAmbientToolFlags(t *testing.T) {
	for _, f := range []flags{
		{planPath: "plan.json", allowExec: true},
		{planPath: "plan.json", allowWrite: true},
		{planPath: "plan.json", ragDB: "/tmp/rag.db"},
		{planPath: "plan.json", delegate: true},
		{planPath: "plan.json", mcpStdio: stringSliceFlag{"server"}},
		{planPath: "plan.json", mcpHTTP: stringSliceFlag{"https://example.invalid/mcp"}},
	} {
		if err := validateFlags(f); err == nil {
			t.Fatalf("expected proof-mode ambient tool flag to be rejected: %+v", f)
		}
	}
}

func TestApplyTaskMode_DisablesPersistentAndAmbientState(t *testing.T) {
	asked := flags{planPath: "plan.json", agentMemory: true}
	f, _ := applyTaskMode(asked, asked)
	if !f.noSession || !f.noCompress || !f.noMemory || !f.noAutoIndex || !f.noRag || f.agentMemory {
		t.Fatalf("task-mode defaults not applied: %+v", f)
	}
}

func TestValidateFlags_PlanRequiresBothApprovals(t *testing.T) {
	if err := validateFlags(flags{planPath: "plan.json", approveEdits: false, approveGates: true}); err == nil {
		t.Fatal("expected error when -approve-plan-edits is missing")
	} else if !strings.Contains(err.Error(), "-approve-plan-edits") || !strings.Contains(err.Error(), "-approve-plan-gates") {
		t.Fatalf("error should mention both approval flags, got %v", err)
	}
	if err := validateFlags(flags{planPath: "plan.json", approveEdits: true, approveGates: false}); err == nil {
		t.Fatal("expected error when -approve-plan-gates is missing")
	} else if !strings.Contains(err.Error(), "-approve-plan-edits") || !strings.Contains(err.Error(), "-approve-plan-gates") {
		t.Fatalf("error should mention both approval flags, got %v", err)
	}
	if err := validateFlags(flags{planPath: "plan.json", approveEdits: true, approveGates: true}); err != nil {
		t.Fatalf("both approvals set should be allowed, got %v", err)
	}
}

func TestApplyTaskMode_ReportsIgnoredFlags(t *testing.T) {
	asked := flags{planPath: "plan.json", trace: true}
	f, ignored := applyTaskMode(asked, asked)
	if len(ignored) != 1 || partsText(ignored[0].problem().headline) != "-trace was ignored for task mode's work" {
		t.Fatalf("expected one problem when -trace is set in task mode, got %+v", ignored)
	}
	if !f.noSession {
		t.Fatalf("task-mode defaults should still apply: %+v", f)
	}

	asked = flags{planPath: "plan.json"}
	_, ignored = applyTaskMode(asked, asked)
	if len(ignored) != 0 {
		t.Fatalf("expected no problems when no ignored flags are set, got %v", ignored)
	}
}

func TestParseFlags_GoalMutualExclusions(t *testing.T) {
	cases := []struct {
		name string
		args []string
	}{
		{"goal+prompt", []string{"-goal", "x", "-p", "hi"}},
		{"goal+plan", []string{"-goal", "x", "-plan", "p.json"}},
		{"goal+allow-write", []string{"-goal", "x", "-allow-write"}},
		{"goal+allow-exec", []string{"-goal", "x", "-allow-exec"}},
		{"goal+rag", []string{"-goal", "x", "-rag-db", "r.db"}},
		{"goal+delegate", []string{"-goal", "x", "-delegate"}},
		{"goal+approve-edits", []string{"-goal", "x", "-approve-plan-edits"}},
		{"goal+approve-gates", []string{"-goal", "x", "-approve-plan-gates"}},
		{"goal+evidence", []string{"-goal", "x", "-evidence", "e.json"}},
		{"goal+mcp", []string{"-goal", "x", "-mcp-stdio", "server"}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			f, err := parseFlags(c.args)
			if err != nil {
				t.Fatal(err)
			}
			if err := validateFlags(f); err == nil {
				t.Errorf("expected mutual-exclusion error for %v", c.args)
			}
		})
	}
}

func TestParseFlags_GoalAlone(t *testing.T) {
	f, err := parseFlags([]string{"-goal", "add a healthz endpoint"})
	if err != nil {
		t.Fatal(err)
	}
	if err := validateFlags(f); err != nil {
		t.Fatal(err)
	}
	if !f.goalSet || f.goal != "add a healthz endpoint" {
		t.Errorf("goalSet=%v goal=%q", f.goalSet, f.goal)
	}
}

func TestParseFlags_GoalRejectsBlankValue(t *testing.T) {
	f, err := parseFlags([]string{"-goal", "   "})
	if err != nil {
		t.Fatal(err)
	}
	if err := validateFlags(f); err == nil {
		t.Fatal("explicit blank -goal must be rejected")
	}
}

func TestParseFlags_ApprovePlanLock(t *testing.T) {
	f, err := parseFlags([]string{"-goal", "x", "-approve-plan-lock"})
	if err != nil {
		t.Fatal(err)
	}
	if err := validateFlags(f); err != nil {
		t.Fatal(err)
	}
	if !f.approvePlanLock {
		t.Error("approvePlanLock not set")
	}

	for _, args := range [][]string{
		{"-approve-plan-lock"},
		{"-plan", "p.json", "-approve-plan-edits", "-approve-plan-gates", "-approve-plan-lock"},
	} {
		f, err := parseFlags(args)
		if err != nil {
			t.Fatal(err)
		}
		if err := validateFlags(f); err == nil || !strings.Contains(err.Error(), "-approve-plan-lock") {
			t.Errorf("args %v: want -approve-plan-lock scope error, got %v", args, err)
		}
	}
}

func TestParseFlags_AgentflowWorkflowRouting(t *testing.T) {
	valid := [][]string{
		{"-plan", "plan.json", "-task-brief", "brief.json", "-approve-plan-edits", "-approve-plan-gates"},
		{"-plan", "plan.json", "-task-brief", "brief.json", "-workflow-handoff", "route.json", "-approve-plan-edits", "-approve-plan-gates"},
		{"-plan", "plan.json", "-workflow-profile", "high-risk", "-workflow-reason", "security review required", "-approve-plan-edits", "-approve-plan-gates"},
		{"-goal", "ship it", "-workflow-profile", "high-risk", "-workflow-reason", "security review required"},
	}
	for _, args := range valid {
		f, err := parseFlags(args)
		if err != nil {
			t.Fatalf("parseFlags(%v): %v", args, err)
		}
		if err := validateFlags(f); err != nil {
			t.Errorf("validateFlags(%v): %v", args, err)
		}
	}

	invalid := [][]string{
		{"-task-brief", "brief.json"},
		{"-workflow-handoff", "route.json"},
		{"-goal", "ship it", "-workflow-handoff", "route.json"},
		{"-plan", "plan.json", "-workflow-handoff", "route.json", "-workflow-profile", "high-risk", "-workflow-reason", "reason"},
		{"-goal", "ship it", "-task-brief", "brief.json"},
		{"-workflow-profile", "high-risk", "-workflow-reason", "security review required"},
		{"-goal", "ship it", "-workflow-profile", "high-risk"},
		{"-goal", "ship it", "-workflow-reason", "security review required"},
		{"-goal", "ship it", "-workflow-profile", "high-risk", "-workflow-reason", "   "},
	}
	for _, args := range invalid {
		f, err := parseFlags(args)
		if err != nil {
			t.Fatalf("parseFlags(%v): %v", args, err)
		}
		if err := validateFlags(f); err == nil {
			t.Errorf("validateFlags(%v) unexpectedly succeeded", args)
		}
	}

	f, err := parseFlags(valid[0])
	if err != nil {
		t.Fatal(err)
	}
	if f.taskBriefPath != "brief.json" {
		t.Fatalf("task brief path = %q", f.taskBriefPath)
	}
	f, err = parseFlags(valid[1])
	if err != nil {
		t.Fatal(err)
	}
	if f.workflowHandoffPath != "route.json" {
		t.Fatalf("workflow handoff path = %q", f.workflowHandoffPath)
	}
	f, err = parseFlags(valid[3])
	if err != nil {
		t.Fatal(err)
	}
	if f.workflowProfile != "high-risk" || f.workflowReason != "security review required" {
		t.Fatalf("workflow override = %q / %q", f.workflowProfile, f.workflowReason)
	}
}

func TestApplyGoalMode_DisablesAmbientStateButKeepsProjectContext(t *testing.T) {
	asked := flags{goalSet: true, agentMemory: true, feedback: true, feedbackDB: "x.db"}
	f, _ := applyGoalMode(asked, asked)
	if !f.noSession || !f.noCompress || !f.noMemory || !f.noAutoIndex || !f.noRag || f.agentMemory {
		t.Fatalf("planning-mode ambient shutdown not applied: %+v", f)
	}
	if f.feedback || f.feedbackDB != "" {
		t.Fatalf("planning mode should disable feedback: %+v", f)
	}
	if f.noProjectContext {
		t.Fatal("planning mode must leave project context enabled")
	}
	// Non-goal flags flow through untouched.
	g, ignored := applyGoalMode(flags{}, flags{})
	if g.noSession || g.noRag || len(ignored) != 0 {
		t.Fatalf("applyGoalMode must be a no-op without -goal: %+v ignored=%v", g, ignored)
	}
}

func TestApplyGoalMode_ReportsIgnoredFlags(t *testing.T) {
	for _, tc := range []struct {
		asked flags
		want  string
	}{
		{flags{goalSet: true, sessionID: "chat"}, "-session was ignored: planning mode keeps no session"},
		{flags{goalSet: true, trace: true}, "-trace was ignored for planning mode's work"},
	} {
		_, ignored := applyGoalMode(tc.asked, tc.asked)
		if len(ignored) != 1 || partsText(ignored[0].problem().headline) != tc.want {
			t.Fatalf("applyGoalMode(%+v) = %+v, want one problem %q", tc.asked, ignored, tc.want)
		}
	}
	_, ignored := applyGoalMode(flags{goalSet: true}, flags{goalSet: true})
	if len(ignored) != 0 {
		t.Fatalf("expected no problems when no ignored flags are set, got %v", ignored)
	}
}

func TestApplyGoalMode_ThinkIsClearedLoudly(t *testing.T) {
	// -think cannot take effect in planning mode: the planner force-disables
	// extended thinking, and the flag sets nothing else. It must be IGNORED
	// LOUDLY -- a problem plus a cleared flag -- and the cleared flag is also
	// what guarantees the startup think lookup performs no registry reads in
	// goal mode (#476 D4): resolveThinkOptions with an empty flag value
	// returns before touching the chain.
	asked := flags{goalSet: true, think: "hard"}
	f, ignored := applyGoalMode(asked, asked)
	if f.think != "" {
		t.Errorf("think = %q, want cleared", f.think)
	}
	const want = "-think was ignored: the planner turns thinking off | The plan is written without extended thinking. | drop -think"
	if len(ignored) != 1 || problemText(ignored[0].problem()) != want {
		t.Errorf("no -think problem surfaced; a silently dead flag is worse than a rejected one: want %q, got %+v", want, ignored)
	}
}

func TestStartupNotices_DispatchLine(t *testing.T) {
	// #857: an explicit -dispatch-role's line is a fixed -v detail.
	lines := startupFixedDetails(startupInfo{dispatchLine: startupDispatchLine([]string{"local/speedy"})})
	found := false
	for _, l := range lines {
		if l == "dispatch: enabled -> local/speedy" {
			found = true
		}
	}
	if !found {
		t.Fatalf("dispatch notice not surfaced: %v", lines)
	}
}

func TestParseFlags_Dispatch(t *testing.T) {
	f, err := parseFlags(nil)
	if err != nil {
		t.Fatalf("parseFlags: %v", err)
	}
	if f.dispatch || f.dispatchRole != "" {
		t.Fatalf("defaults: dispatch=%v role=%q, want disabled with empty role (parent chain)", f.dispatch, f.dispatchRole)
	}
	f, err = parseFlags([]string{"-dispatch", "-dispatch-role", "lightweight"})
	if err != nil {
		t.Fatalf("parseFlags: %v", err)
	}
	if !f.dispatch || f.dispatchRole != "lightweight" {
		t.Fatalf("parsed: dispatch=%v role=%q", f.dispatch, f.dispatchRole)
	}
}

func TestValidateFlags_DispatchModes(t *testing.T) {
	cases := []struct {
		name       string
		with       flags  // dispatch=true variant
		without    flags  // dispatch=false control: must validate clean
		wantSubstr string // "" => the dispatch variant must ALSO validate clean (allowed mode)
	}{
		{
			name:       "task mode rejected",
			with:       flags{planPath: "plan.json", approveEdits: true, approveGates: true, planWorkers: 1, dispatch: true},
			without:    flags{planPath: "plan.json", approveEdits: true, approveGates: true, planWorkers: 1},
			wantSubstr: "does not attach dispatch",
		},
		{
			name:       "planning mode rejected",
			with:       flags{goal: "g", goalSet: true, dispatch: true},
			without:    flags{goal: "g", goalSet: true},
			wantSubstr: "does not attach dispatch",
		},
		{
			name:       "agentflow status rejected",
			with:       flags{agentflowStatus: true, dispatch: true},
			without:    flags{agentflowStatus: true},
			wantSubstr: "cannot be combined",
		},
		{
			name:       "agentflow resume rejected",
			with:       flags{agentflowResume: true, planPath: "plan.json", planWorkers: 1, approveEdits: true, approveGates: true, dispatch: true},
			without:    flags{agentflowResume: true, planPath: "plan.json", planWorkers: 1, approveEdits: true, approveGates: true},
			wantSubstr: "cannot be combined",
		},
		{
			name:       "dispatch-role without dispatch rejected",
			with:       flags{dispatchRole: "fast"},
			without:    flags{dispatch: true, dispatchRole: "fast"},
			wantSubstr: "-dispatch-role requires -dispatch",
		},
		// Positive controls: the modes dispatch is FOR must not be rejected;
		// an over-broad exclusion would pass every rejection case above.
		{
			name:    "interactive allowed",
			with:    flags{dispatch: true},
			without: flags{},
		},
		{
			name:    "one-shot allowed",
			with:    flags{prompt: "q", promptSet: true, dispatch: true},
			without: flags{prompt: "q", promptSet: true},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := validateFlags(tc.with)
			if tc.wantSubstr == "" {
				if err != nil {
					t.Fatalf("allowed mode rejected: %v", err)
				}
			} else {
				if err == nil {
					t.Fatal("dispatch variant: want error, got nil")
				}
				if !strings.Contains(err.Error(), tc.wantSubstr) {
					t.Fatalf("error %q does not mention %q — a different rule fired", err, tc.wantSubstr)
				}
			}
			// The control proves any error above is CAUSED by dispatch, not by
			// the surrounding mode flags.
			if err := validateFlags(tc.without); err != nil {
				t.Fatalf("control without dispatch must validate clean: %v", err)
			}
		})
	}
}

func TestRunDispatchesSourceSubcommand(t *testing.T) {
	stdin, stdout, stderr := runTestFiles(t)
	err := run([]string{"source"}, stdin, stdout, stderr)
	if !errors.Is(err, errSourceFailed) {
		t.Fatalf("want errSourceFailed from bare source dispatch, got %v", err)
	}
	if got := readRunTestFile(t, stdout); got != "" {
		t.Fatalf("bare source wrote stdout %q", got)
	}
	if got := readRunTestFile(t, stderr); !strings.Contains(got, "usage: golem source") {
		t.Fatalf("bare source stderr = %q", got)
	}
}

// --- #443 Task 10: -scratch flag policy ---

func TestScratchFlagRequiresAllowExec(t *testing.T) {
	if err := validateFlags(flags{scratch: true}); err == nil {
		t.Fatal("-scratch without -allow-exec must be rejected")
	}
	if err := validateFlags(flags{scratch: true, allowExec: true}); err != nil {
		t.Fatalf("-scratch with -allow-exec must validate: %v", err)
	}
	f, err := parseFlags([]string{"-scratch", "-allow-exec"})
	if err != nil {
		t.Fatal(err)
	}
	if !f.scratch || !f.allowExec {
		t.Fatalf("parseFlags dropped -scratch: %+v", f)
	}
}

func TestScratchFlagDroppedInOneShotMode(t *testing.T) {
	f := flags{promptSet: true, allowExec: true, scratch: true}
	out, ignored := applyOneShotMode(f, f)
	if out.scratch || out.allowExec {
		t.Fatalf("one-shot must drop scratch with exec: %+v", out)
	}
	const want = "-scratch was ignored: it needs an interactive -allow-exec"
	if len(ignored) != 2 || partsText(ignored[1].problem().headline) != want {
		t.Fatalf("dropping -scratch in one-shot mode must be its own problem %q, got %+v", want, ignored)
	}
}

func TestParseFlagsGitContextOptOut(t *testing.T) {
	f, err := parseFlags([]string{"-no-git-context"})
	if err != nil {
		t.Fatalf("parseFlags: %v", err)
	}
	if !f.noGitContext {
		t.Fatal("-no-git-context should set noGitContext")
	}
	f2, _ := parseFlags(nil)
	if f2.noGitContext {
		t.Fatal("noGitContext must default to false")
	}
}

// The Git line is informational and follows the project-context line; when
// there is no repository (or the flag is set) no line appears at all. #857:
// both are live -v details.
func TestStartupNoticesGitContextAfterProjectContext(t *testing.T) {
	sess := &replSession{
		projectContext: &projectContextState{},
		gitSnapshot:    gitContextSnapshot{Block: "x", State: gitState{Branch: "main", TotalCommits: 5}},
	}
	joined := strings.Join(liveDetails(sess, true), "\n")
	p, g := strings.Index(joined, "project context: no documents"), strings.Index(joined, "git context: main, clean, 5 recent commits")
	if p < 0 || g < 0 || g < p {
		t.Fatalf("want project context then git context, got:\n%s", joined)
	}
	sess.gitSnapshot = gitContextSnapshot{}
	if joined := strings.Join(liveDetails(sess, true), "\n"); strings.Contains(joined, "git context") {
		t.Fatalf("absent Git context must print nothing, got:\n%s", joined)
	}
}

func TestAgentflowEnvFlagParsesAndValidatesWithoutEcho(t *testing.T) {
	f, err := parseFlags([]string{"-agentflow-env", "GOPRIVATE", "-agentflow-env", "NAME=sk-SECRET-577"})
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual([]string(f.agentflowEnv), []string{"GOPRIVATE", "NAME=sk-SECRET-577"}) {
		t.Fatalf("agentflowEnv = %v", f.agentflowEnv)
	}
	err = validateFlags(f)
	if err == nil || !strings.Contains(err.Error(), "golem: -agentflow-env: agentflow: environment name #2 is not a variable name") ||
		strings.Contains(err.Error(), "SECRET") {
		t.Fatalf("validateFlags error = %v", err)
	}
}

func TestParseFlagsPositionalErrorDoesNotEchoTokens(t *testing.T) {
	_, err := parseFlags([]string{"-agentflow-env", "NAME", "sk-SECRET-577"})
	if err == nil || strings.Contains(err.Error(), "SECRET") || !strings.Contains(err.Error(), "golem: 1 unexpected positional argument(s)") {
		t.Fatalf("parseFlags error = %v", err)
	}
}

// flagParseSentinels cover every flag-package error form that quotes argv:
// unknown flag, bad syntax, invalid value, invalid boolean, missing argument.
var flagParseSentinels = [][]string{
	{"-agentflow-env", "NAME", "-sk-SECRET-577"},
	{"--sk-SECRET-577"},
	{"---sk-SECRET-577"},
	{"-plan-workers", "SECRET-577"},
	{"-allow-exec=SECRET-577"},
	{"-plan"},
}

func TestParseFlagsErrorsDoNotEchoArgv(t *testing.T) {
	for _, args := range flagParseSentinels {
		t.Run(strings.Join(args, " "), func(t *testing.T) {
			_, _, stderr := runTestFiles(t)
			original := os.Stderr
			t.Cleanup(func() { os.Stderr = original })
			os.Stderr = stderr
			_, err := parseFlags(args)
			os.Stderr = original
			want := fmt.Sprintf("invalid command-line flags in %d argument(s); run with -help for usage", len(args))
			if err == nil || err.Error() != want {
				t.Fatalf("parseFlags error = %v, want %q", err, want)
			}
			if written := readRunTestFile(t, stderr); written != "" {
				t.Fatalf("parser wrote to stderr: %q", written)
			}
		})
	}
}

// TestGolemMainArgsHelper runs main() with the JSON argv in GOLEM_MAIN_ARGS so
// tests can observe exactly what the process prints and exits with.
func TestGolemMainArgsHelper(t *testing.T) {
	raw, ok := os.LookupEnv("GOLEM_MAIN_ARGS")
	if !ok {
		return
	}
	var args []string
	if err := json.Unmarshal([]byte(raw), &args); err != nil {
		os.Exit(99)
	}
	if dir := os.Getenv("GOLEM_MAIN_DIR"); dir != "" { // the working directory golem starts in
		if err := os.Chdir(dir); err != nil {
			os.Exit(98)
		}
	}
	os.Args = append([]string{"golem"}, args...)
	main()
	os.Exit(0)
}

func runGolemMain(t *testing.T, args ...string) (exit int, stdout, stderr string) {
	t.Helper()
	raw, err := json.Marshal(args)
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(os.Args[0], "-test.run=^TestGolemMainArgsHelper$")
	cmd.Env = append(os.Environ(), "GOLEM_MAIN_ARGS="+string(raw))
	var out, errOut bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errOut
	if err := cmd.Run(); err != nil {
		var exitErr *exec.ExitError
		if !errors.As(err, &exitErr) {
			t.Fatal(err)
		}
		exit = exitErr.ExitCode()
	}
	return exit, out.String(), errOut.String()
}

func TestMainFlagParseErrorsPrintOneValueFreeLine(t *testing.T) {
	cases := []struct {
		args []string
		exit int
	}{
		{[]string{"-p", "x", "-bogus"}, 2},           // headless taxonomy
		{[]string{"-agentflow-status", "-bogus"}, 1}, // exit 2 means "resume serially" to status consumers
	}
	for _, args := range flagParseSentinels {
		cases = append(cases, struct {
			args []string
			exit int
		}{args, 1})
	}
	for _, tc := range cases {
		t.Run(strings.Join(tc.args, " "), func(t *testing.T) {
			exit, stdout, stderr := runGolemMain(t, tc.args...)
			want := fmt.Sprintf("golem: invalid command-line flags in %d argument(s); run with -help for usage\n", len(tc.args))
			if exit != tc.exit || stdout != "" || stderr != want {
				t.Fatalf("exit/stdout/stderr = %d / %q / %q, want %d / \"\" / %q", exit, stdout, stderr, tc.exit, want)
			}
		})
	}
}

func TestMainHelpPrintsUsageToStderr(t *testing.T) {
	var first string
	for _, arg := range []string{"-h", "-help", "--help"} {
		exit, stdout, stderr := runGolemMain(t, arg)
		if exit != 0 || stdout != "" || !strings.HasPrefix(stderr, "Usage of golem:\n") ||
			!strings.Contains(stderr, "  -agentflow-env value\n") || strings.Contains(stderr, "golem: ") ||
			!strings.Contains(stderr, "  -v\tprint startup details (sessions, memory, guards, model chain, permissions)\n") {
			t.Fatalf("%s: exit/stdout/stderr = %d / %q / %q", arg, exit, stdout, stderr)
		}
		if first == "" {
			first = stderr
		} else if stderr != first {
			t.Fatalf("%s usage differs from -h usage", arg)
		}
	}
}

func TestAgentflowEnvValidationKeepsModeExitCodes(t *testing.T) {
	devNull, err := os.OpenFile(os.DevNull, os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = devNull.Close() }()
	for _, tc := range []struct {
		name string
		args []string
		want int
	}{
		{"status keeps exit 1", []string{"-agentflow-status", "-agentflow-env", "BAD=x"}, 1},
		{"task keeps exit 1", []string{"-plan", "plan.json", "-agentflow-env", "BAD=x"}, 1},
		{"goal keeps exit 1", []string{"-goal", "x", "-agentflow-env", "BAD=x"}, 1},
		{"headless one-shot is a usage error", []string{"-p", "x", "-agentflow-env", "BAD=x"}, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// An empty root and a missing config make a validation regression
			// fail fast instead of reaching Agentflow or a real provider.
			isolate := []string{"-root", t.TempDir(), "-config", filepath.Join(t.TempDir(), "missing-models.json")}
			err := run(append(isolate, tc.args...), devNull, devNull, devNull)
			if err == nil || !strings.Contains(err.Error(), "-agentflow-env") || exitCodeFor(err) != tc.want {
				t.Fatalf("run error = %v (exit %d), want -agentflow-env error with exit %d", err, exitCodeFor(err), tc.want)
			}
		})
	}
}

// #856: startup notices carry names from models.json and the workspace path,
// which may come from an untrusted checkout; none reaches the terminal raw.
func TestStartupNoticesRenderConfigTextInert(t *testing.T) {
	// #857: the safe-fallback ceiling, the think ignore and the retrieval
	// problems (PR 3 retired the batch) are entries; the names they carry
	// reach them cleaned.
	ceiling := inputCeilingResolution{ceiling: 8_192, source: inputCeilingDefault, fallbackFrom: "x\ny", fallbackSelectors: []string{"x\ny"}}
	think := thinkIgnored{model: "tag\nvariant/\x1b[2J"}
	for _, e := range []attentionEntry{ceiling.problem(repairFacts{configPath: "~/m.json", loaded: true}), think.problem()} {
		if text := renderNeedsAttention(consoleStyle{false, 200}, []attentionEntry{e}, false, ""); strings.ContainsAny(text, "\x1b\x07") || strings.Count(text, "\n") != 3 {
			t.Errorf("entry = %q, want three inert lines under the rule", text)
		}
	}
	hostile := retrieveIssue{kind: retrieveMismatch, path: "/r\x1b]0;owned\x07.db", stored: "first line\nsecond line", expected: []string{"x\x1b[2J"}}
	if text := renderNeedsAttention(consoleStyle{false, 200}, []attentionEntry{hostile.problem(repairFacts{})}, false, ""); strings.ContainsAny(text, "\x1b\x07") || strings.Contains(text, "line\nsecond") {
		t.Errorf("retrieval entry = %q, want its path and vector spaces inert", text)
	}
	// #857: the workspace moved to the golem section, cleaned per field.
	if row := partsText(workspaceParts("/r\x1b]0;owned\x07\nnext", "new session")); row != `/r\x1b]0;owned\a\nnext  (new session)` {
		t.Errorf("workspace row = %q, want the escapes shown as text", row)
	}
}

// runMainOutputs runs the real main with null stdin, as run857 does, and
// returns the exit code, stdout and stderr.
func runMainOutputs(t *testing.T, args ...string) (exit int, stdout, stderr string) {
	t.Helper()
	return runMainEnv(t, nil, args...)
}

// fatalFrom is main's fatal rendering in stderr: from its summary line on.
func fatalFrom(t *testing.T, stderr, summary string) string {
	t.Helper()
	i := strings.Index(stderr, "golem: "+summary+"\n")
	if i < 0 {
		t.Fatalf("stderr has no fatal summary %q:\n%s", summary, stderr)
	}
	return stderr[i:]
}

// flat collapses every run of whitespace, so wrapped text compares as one line.
func flat(s string) string { return strings.Join(strings.Fields(s), " ") }

// fallbacks857 gives a model857 role a fallback list.
func fallbacks857(role string, names ...string) string {
	q := make([]string, len(names))
	for i, n := range names {
		q[i] = fmt.Sprintf("%q", n)
	}
	return strings.Replace(role, `"type":"dense"`, `"type":"dense","fallbacks":[`+strings.Join(q, ",")+`]`, 1)
}

// TestFatalPreflightRenderedOnce pins main's fatal line for a failed agent
// chain: one summary, then each entry numbered and worded for a startup
// failure, with none of the frozen machine message on stderr, while the
// machine output keeps Task 0's golden (exit 2, no record).
func TestFatalPreflightRenderedOnce(t *testing.T) {
	m := newMock857(t, "agent-model", "fb-model")
	cfg := cfg857(t, prov857("local", m.URL),
		fallbacks857(model857("agent", "agent-model", "local", weak857), "fb")+","+model857("fb", "fb-model", "local", weak857), `"agent":"agent"`)
	for _, format := range machineFormats857 {
		t.Run(format, func(t *testing.T) {
			exit, stdout, stderr := runMainOutputs(t, headless857(t, cfg, "-no-cap-probe", "-output-format", format)...)
			if exit != 2 || stdout != "" {
				t.Errorf("exit = %d, stdout = %q; want Task 0's capability-gap golden: exit 2, no record", exit, stdout)
			}
			const summary = "the agent chain failed its tool-capability check"
			if n := strings.Count(stderr, summary); n != 1 {
				t.Errorf("summary printed %d times, want once:\n%s", n, stderr)
			}
			part := fatalFrom(t, stderr, summary)
			if !strings.HasPrefix(part, "golem: "+summary+"\n   1  local/agent-model (primary) is not declared with chat,") {
				t.Errorf("the first entry does not follow the summary, numbered:\n%s", part)
			}
			if !strings.Contains(part, "\n   2  local/fb-model (fallback 1) is not declared with chat,") {
				t.Errorf("the second entry is not numbered with its position:\n%s", part)
			}
			if n := strings.Count(part, "\n      Golem does not start.\n"); n != 2 {
				t.Errorf("%d entries say Golem does not start, want 2:\n%s", n, part)
			}
			for _, legacy := range []string{"agent fallback", "tool-capability preflight failed:"} {
				if strings.Contains(stderr, legacy) {
					t.Errorf("stderr carries the machine text %q:\n%s", legacy, stderr)
				}
			}
		})
	}
}

// TestFatalDispatchSingleEntry pins a one-entry -dispatch-role failure: the
// dispatch summary, then the entry unnumbered and with no position.
func TestFatalDispatchSingleEntry(t *testing.T) {
	m := newMock857(t, "agent-model", "dispatch-model")
	cfg := cfg857(t, prov857("local", m.URL),
		model857("agent", "agent-model", "local", full857)+","+model857("analysis", "dispatch-model", "local", weak857),
		`"agent":"agent","analysis":"analysis"`)
	exit, stdout, stderr := runMainOutputs(t, headless857(t, cfg, "-no-cap-probe", "-dispatch", "-dispatch-role", "analysis", "-output-format", "json")...)
	if exit != 2 || stdout != "" {
		t.Errorf("exit = %d, stdout = %q; want exit 2 and no record", exit, stdout)
	}
	const summary = "the dispatch chain failed its tool-capability check"
	part := fatalFrom(t, stderr, summary)
	want := "golem: " + summary + "\n" +
		"   local/dispatch-model is not declared with chat, stream and tool_call\n" +
		"   Golem does not start.\n" +
		"   Fix: if you know it calls tools, declare \"chat\", \"stream\" and \"tool_call\" for local/dispatch-model in"
	if !strings.HasPrefix(part, want) || flat(part[len(want):]) != flat(cfg+", then run again (see docs/golem.md, Capability checks)") {
		t.Errorf("fatal rendering =\n%s\nwant\n%s %s, then run again ...", part, want, cfg)
	}
}

// recommend857 is a config with two undeclared models and no defaults, so
// golem recommends and, under -no-cap-probe, confirms nothing.
func recommend857(t *testing.T) string {
	t.Helper()
	m := newMock857(t, "m1", "m2")
	return cfg857(t, prov857("local", m.URL), model857("r1", "m1", "local", "")+","+model857("r2", "m2", "local", ""), ``)
}

// TestFatalRecommendationThroughMain pins a recommendation that found
// nothing: its summary and the defaults.agent repair naming the loaded config.
func TestFatalRecommendationThroughMain(t *testing.T) {
	cfg := recommend857(t)
	exit, stdout, stderr := runMainOutputs(t, headless857(t, cfg, "-no-cap-probe", "-output-format", "json")...)
	if exit != 2 || stdout != "" {
		t.Errorf("exit = %d, stdout = %q; want exit 2 and no record", exit, stdout)
	}
	const summary = "no recommended model could be confirmed to call tools"
	part := fatalFrom(t, stderr, summary)
	if !strings.HasPrefix(part, "golem: "+summary+"\n   Golem does not start.\n   Fix: set defaults.agent in") {
		t.Errorf("layout:\n%s", part)
	}
	if got, want := flat(part), flat("golem: "+summary+" Golem does not start. Fix: set defaults.agent in "+cfg+" to a role whose model calls tools"); got != want {
		t.Errorf("fatal rendering =\n%s\nwant\n%s", got, want)
	}
}

// TestFatalSummary pins main's summary for each chain a check runs on.
func TestFatalSummary(t *testing.T) {
	listing := chainOutcome{chain: chainRecommend, position: -1, cause: outcomeLookupFailed}
	refused := chainOutcome{chain: chainRecommend, key: provider.ModelKey{Provider: "p", Model: "c"}, position: -1, cause: outcomeNotChecked}
	for _, tt := range []struct {
		name, defaultsKey string
		outcomes          []chainOutcome
		want              string
	}{
		{"agent", "defaults.agent", []chainOutcome{{chain: chainAgent, cause: outcomeNotDeclared}}, "the agent chain failed its tool-capability check"},
		{"no outcomes", "defaults.agent", nil, "the agent chain failed its tool-capability check"},
		{"planning", "defaults.planning", []chainOutcome{{chain: chainAgent, cause: outcomeNotDeclared}}, "the planning chain failed its tool-capability check"},
		{"dispatch under -goal", "defaults.planning", []chainOutcome{{chain: chainDispatch, cause: outcomeNotDeclared}}, "the dispatch chain failed its tool-capability check"},
		{"recommend with a candidate", "defaults.agent", []chainOutcome{listing, refused}, "no recommended model could be confirmed to call tools"},
		{"recommend with no listing", "defaults.agent", []chainOutcome{listing, listing}, "model recommendation could not list any models"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			oe := &preflightOutcomeError{outcomes: tt.outcomes}
			if got := fatalSummary(oe, repairFacts{defaultsKey: tt.defaultsKey}); got != tt.want {
				t.Errorf("fatalSummary = %q, want %q", got, tt.want)
			}
		})
	}
}

// TestFatalSummaryNotRepeated pins that a lone entry whose headline is the
// summary is drawn inline, once: every provider's listing failed in
// recommendation mode.
func TestFatalSummaryNotRepeated(t *testing.T) {
	oe := &preflightOutcomeError{err: errors.New("golem: tool-capability preflight (recommend): down"),
		outcomes: []chainOutcome{{chain: chainRecommend, position: -1, cause: outcomeLookupFailed}}}
	rf := repairFacts{configPath: "~/proj/models.json", loaded: true, defaultsKey: "defaults.agent", providers: []string{"p"},
		endpointFor: func(string) string { return "http://127.0.0.1:1" }}
	const want = "golem: model recommendation could not list any models\n" +
		"   Golem does not start.\n" +
		"   Fix: check that p is running at http://127.0.0.1:1, or fix its base_url in ~/proj/models.json\n"
	if got := renderFatalPreflight(oe, rf, consoleStyle{false, 200}, false, false); got != want {
		t.Errorf("rendered =\n%q\nwant\n%q", got, want)
	}
}

// TestConfiglessFatalNamesEndpointAndFlag runs main with no models.json
// anywhere (isolated home and config dirs, an empty working directory, no
// GO_LLM_CONFIG) and -ollama-url at a closed port: the fatal repair names that
// endpoint and -ollama-url, from the effective config, and no file to edit.
func TestConfiglessFatalNamesEndpointAndFlag(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	url := "http://" + ln.Addr().String()
	_ = ln.Close()
	in, err := os.Open(os.DevNull)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = in.Close() }()
	_, out, errOut := runTestFiles(t)
	exit := runGolemMainFiles(t, in, out, errOut, []string{"GOLEM_MAIN_DIR=" + t.TempDir()},
		"-ollama-url", url, "-no-session", "-no-memory", "-no-rag", "-no-project-context", "-p", "hi")
	stderr := readRunTestFile(t, errOut)
	if want := "Fix: check that ollama is running at " + url + ", or fix -ollama-url"; !strings.Contains(flat(stderr), want) {
		t.Errorf("stderr =\n%s\nwant it to hold %q", stderr, want)
	}
	if strings.Contains(stderr, "models.json") {
		t.Errorf("a configless run is told about a models.json:\n%s", stderr)
	}
	if exit != 1 {
		t.Errorf("exit = %d, want 1 (a provider failure)", exit)
	}
}

// A goal applies -base-url to b, while golem models applies it to a and
// checks its fallback b/bm at b's configured URL. The repair is useful
// only if the goal checked b/bm at that same endpoint.
func TestGoalBaseURLProbeAllEndpoint(t *testing.T) {
	ma := newMock857(t, "am")
	mb := newMock857(t, "bm")
	mb.probe = func(w http.ResponseWriter, _ *http.Request) { // answers in words, never with the tool
		_, _ = io.WriteString(w, `data: {"choices":[{"index":0,"delta":{"role":"assistant","content":"no tools here"}}]}`+"\n\n"+
			`data: {"choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}`+"\n\n"+
			`data: {"choices":[],"usage":{"prompt_tokens":40,"completion_tokens":4,"total_tokens":44}}`+"\n\ndata: [DONE]\n\n")
	}
	override := newMock857(t, "bm")
	override.probe = mb.probe
	cfg := cfg857(t, prov857("a", ma.URL)+","+prov857("b", mb.URL),
		`"agent":{"name":"am","provider":"a","type":"dense","context_window":32768,"capabilities":`+full857+`,"fallbacks":["planb"]},`+
			model857("planb", "bm", "b", ""),
		`"agent":"agent","planning":"planb"`)
	for _, tc := range []struct {
		name        string
		baseURL     string
		wantPointer bool
	}{
		{"no override", "", true},
		{"same endpoint", mb.URL, true},
		{"different endpoint", override.URL, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			configuredBefore, overrideBefore := mb.probes.Load(), override.probes.Load()
			args := []string{"-config", cfg, "-root", t.TempDir(), "-no-probe", "-no-session", "-no-memory", "-no-rag",
				"-no-project-context", "-goal", "plan it"}
			if tc.baseURL != "" {
				args = append(args, "-base-url", tc.baseURL)
			}
			exit, _, stderr := runMainOutputs(t, args...)
			if exit != 1 || !strings.Contains(stderr, "b/bm is not confirmed to call tools") {
				t.Fatalf("exit %d, want exit 1 and an inconclusive check for b/bm:\n%s", exit, stderr)
			}
			configuredHit := mb.probes.Load() > configuredBefore
			overrideHit := override.probes.Load() > overrideBefore
			if configuredHit != (tc.baseURL != override.URL) || overrideHit != (tc.baseURL == override.URL) {
				t.Fatalf("unexpected probe destination: configured hit = %t, override hit = %t", configuredHit, overrideHit)
			}
			if got := strings.Contains(stderr, "golem models -probe-all"); got != tc.wantPointer {
				t.Errorf("probe-all suggestion = %t, want %t:\n%s", got, tc.wantPointer, stderr)
			}
		})
	}
}

// TestFatalPreflightFlushesBackendProblem: a backend warning folded into a
// fatal preflight's error (machine text) is a problem in the failure flush,
// before main's summary, and never a "golem: <warning>" line (#857 C1).
func TestFatalPreflightFlushesBackendProblem(t *testing.T) {
	cfg := recommend857(t)
	_, _, stderr := runMainOutputs(t, headless857(t, cfg, "-no-cap-probe", "-base-url", "http://127.0.0.1:1", "-output-format", "json")...)
	flushed, fatal, ok := strings.Cut(stderr, "golem: no recommended model could be confirmed to call tools\n   Golem does not start.")
	want := "golem: 1 needs attention 1 -base-url was ignored: the agent route has no openai-compat primary"
	if !ok || !strings.Contains(flat(flushed), want) || strings.Contains(stderr, "-base-url ignored:") || strings.Contains(fatal, "-base-url") {
		t.Errorf("stderr =\n%s\nwant the flush to hold %q before the summary, and no legacy line", stderr, want)
	}
}

// markerServer answers every request 500 with reason phrase MARKREASON and
// body MARKBODY, and counts the requests.
func markerServer(t *testing.T) (*httptest.Server, *atomic.Int64) {
	t.Helper()
	var hits atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		conn, buf, err := w.(http.Hijacker).Hijack()
		if err != nil {
			return
		}
		defer func() { _ = conn.Close() }()
		_, _ = buf.WriteString("HTTP/1.1 500 MARKREASON\r\nContent-Type: text/plain\r\nContent-Length: 8\r\nConnection: close\r\n\r\nMARKBODY")
		_ = buf.Flush()
	}))
	t.Cleanup(srv.Close)
	return srv, &hits
}

// portSubs maps srv's loopback address to the <PORT> token, as mock857.subs.
func portSubs(srv *httptest.Server) map[string]string {
	_, port, _ := net.SplitHostPort(srv.Listener.Addr().String())
	return map[string]string{"127.0.0.1:" + port: "127.0.0.1:<PORT>"}
}

// markCfg writes a config into a directory named MARKCFG and returns its path.
func markCfg(t *testing.T, body string) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "MARKCFG")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "models.json")
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

// TestSafeTextMarkers pins section 9 at the converted writers: a listing that
// answers 500 with its own reason phrase and body reaches main's fatal
// rendering and a /model set response as the numeric status only, while the
// repair names the config golem loaded and the machine record is Task 0's.
func TestSafeTextMarkers(t *testing.T) {
	t.Run("main", func(t *testing.T) {
		srv, hits := markerServer(t)
		cfg := markCfg(t, `{"providers":{`+prov857("local", srv.URL)+`},"models":{`+model857("agent", "agent-model", "local", full857)+`},"defaults":{"agent":"agent"}}`)
		exit, stdout, stderr := runMainOutputs(t, headless857(t, cfg, "-no-cap-probe", "-output-format", "json")...)
		if hits.Load() == 0 {
			t.Fatal("the marker server was never reached")
		}
		if exit != 1 {
			t.Errorf("exit = %d, want 1", exit)
		}
		const wantMsg = "golem: tool-capability preflight failed:\nagent fallback \"local/agent-model\": cannot reach provider \"local\" at \"http://127.0.0.1:<PORT>\" (GET /v1/models -> 500 Internal Server Error); check server/base_url"
		if msg := recordMessage857(t, string(normalize857([]byte(stdout), portSubs(srv)))); msg != wantMsg {
			t.Errorf("decoded message =\n%q\nwant Task 0's\n%q", msg, wantMsg)
		}
		part := fatalFrom(t, stderr, "the agent chain failed its tool-capability check")
		for _, marker := range []string{"MARKBODY", "MARKREASON"} {
			if strings.Contains(part, marker) {
				t.Errorf("the fatal rendering carries %s:\n%s", marker, part)
			}
		}
		if !strings.Contains(part, "MARKCFG") || !strings.Contains(part, "HTTP 500") {
			t.Errorf("the fatal rendering does not name the status and the loaded config:\n%s", part)
		}
	})
	t.Run("model set", func(t *testing.T) {
		srv, hits := markerServer(t)
		fx := newModelSwitchFixture(t, "")
		fx.configPath = markCfg(t, fmt.Sprintf(`{"providers": {
    "primary": {"base_url": %q, "api_format": "openai-compat", "timeout": "5s"},
    "bad": {"base_url": %q, "api_format": "openai-compat", "timeout": "5s"}},
  "models": {
    "agent": {"name": "agent-model", "provider": "primary", "type": "dense", "context_window": 32768, "capabilities": ["chat", "generate", "stream", "tool_call"]},
    "badrole": {"name": "bad-model", "provider": "bad", "type": "dense", "context_window": 32768, "capabilities": ["chat", "generate", "stream", "tool_call"]}},
  "defaults": {"agent": "agent"}}`, fx.primary.url, srv.URL))
		fx.withSession(t, nil, func(t *testing.T, sess *replSession) {
			got := slash(t, sess, "/model set badrole")
			if hits.Load() == 0 {
				t.Fatal("the marker server was never reached")
			}
			if !strings.HasPrefix(flat(got), "model unchanged: bad answered the model list (GET /v1/models) request for bad/bad-model with HTTP 500 Golem keeps the current model. Fix:") {
				t.Errorf("/model set badrole =\n%s", got)
			}
			for _, marker := range []string{"MARKBODY", "MARKREASON"} {
				if strings.Contains(got, marker) {
					t.Errorf("the response carries %s:\n%s", marker, got)
				}
			}
			if !strings.Contains(got, "MARKCFG") {
				t.Errorf("the repair does not name the loaded config:\n%s", got)
			}
		})
	})
}

// A good listing followed by a failed tool check keeps the HTTP status on
// human surfaces. Only the frozen machine record includes the response body.
func TestProbePathMarkers(t *testing.T) {
	t.Run("main", func(t *testing.T) {
		m := newMock857(t, "agent-model")
		m.probe = func(w http.ResponseWriter, _ *http.Request) {
			http.Error(w, "MARKBODY", http.StatusInternalServerError)
		}
		cfg := cfg857(t, prov857("local", m.URL), model857("agent", "agent-model", "local", ""), `"agent":"agent"`)
		exit, stdout, stderr := runMainOutputs(t, headless857(t, cfg, "-output-format", "json")...)
		if m.probes.Load() == 0 {
			t.Fatal("the mock never received the capability check")
		}
		if exit != 1 {
			t.Errorf("exit = %d, want 1", exit)
		}
		const wantMsg = "golem: tool-capability preflight failed:\nagent fallback \"local/agent-model\": tool-capability probe failed: \"fingerprint: openaicompat chat-stream-tools probe \\\"agent-model\\\": provider: openaicompat: chat stream: openaicompat: 500 Internal Server Error: MARKBODY\"; if it supports function calling, add \"capabilities\": [\"chat\",\"generate\",\"stream\",\"tool_call\"] to the model entry for \"local/agent-model\" in models.json"
		if msg := recordMessage857(t, string(normalize857([]byte(stdout), m.subs()))); msg != wantMsg {
			t.Errorf("decoded message =\n%q\nwant Task 0's\n%q", msg, wantMsg)
		}
		part := fatalFrom(t, stderr, "the agent chain failed its tool-capability check")
		if strings.Contains(part, "MARKBODY") || !strings.Contains(part, "local/agent-model's tool-call check failed (HTTP 500)") {
			t.Errorf("the fatal rendering:\n%s", part)
		}
	})
	t.Run("model set", func(t *testing.T) {
		srv := newMCServer(t)
		srv.ids = []string{"a", "b"}
		srv.reply = func(w http.ResponseWriter, _ *http.Request, model string, _ int) {
			if model == "b" {
				http.Error(w, "MARKBODY", http.StatusTooManyRequests)
				return
			}
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, mcCalled)
		}
		e := newMCEnv(t, fmt.Sprintf(`{"providers": {"lc": {"base_url": %q, "api_format": "openai-compat"}},
  "models": {"r0": {"name": "a", "provider": "lc", "type": "dense", "context_window": 32768, "capabilities": ["chat", "generate", "stream", "tool_call"]},
    "rb": {"name": "b", "provider": "lc", "type": "dense", "context_window": 32768}},
  "defaults": {"agent": "r0"}}`, srv.URL))
		var got string
		stderr, err := autoRun(t, e, nil, func(sess *replSession) error {
			var out strings.Builder
			_, _ = dispatchSlash(t.Context(), &out, sess, "/model set rb")
			got = out.String()
			return errAutoReady
		})
		if !errors.Is(err, errAutoReady) {
			t.Fatalf("run = %v\nstderr:\n%s", err, stderr)
		}
		if srv.checksOf("b") == 0 {
			t.Fatal("the mock never received b's capability check")
		}
		if strings.Contains(got, "MARKBODY") || !strings.HasPrefix(got, "model unchanged: lc/b's tool-call check failed (HTTP 429)\n   Golem keeps the current model.\n   Fix: wait for lc's rate limit to reset") {
			t.Errorf("/model set rb =\n%s", got)
		}
	})
}

// TestFatalLineOneGolemPrefix pins main's fatal line to one "golem: " prefix.
// Many errors already open with "golem: " (the -base-url check, the
// positional-argument check); main used to add a second. An error without the
// prefix (the flag package's) still gets exactly one.
func TestFatalLineOneGolemPrefix(t *testing.T) {
	for _, tc := range []struct {
		name string
		args []string
		want string // main's last stderr line
	}{
		{"base-url without scheme", []string{"-base-url", "localhost:8081", "-p", "hi"},
			"golem: -base-url: URL <invalid base_url> must include scheme and host (server root, e.g. http://127.0.0.1:8081)"},
		{"positional argument", []string{"-p", "hi", "stray"},
			"golem: 1 unexpected positional argument(s); every option must be a -flag"},
		{"unprefixed flag error", []string{"-no-such-flag"},
			"golem: invalid command-line flags in 1 argument(s); run with -help for usage"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			exit, stdout, stderr := runMainOutputs(t, tc.args...)
			lines := strings.Split(strings.TrimSuffix(stderr, "\n"), "\n")
			if exit == 0 || stdout != "" || lines[len(lines)-1] != tc.want || strings.Contains(stderr, "golem: golem: ") {
				t.Errorf("exit = %d, stdout = %q, stderr =\n%s\nwant a failure whose last line is %q, with one prefix", exit, stdout, stderr, tc.want)
			}
		})
	}
}

// fatalLine's admission branches, a question that could not be shown and a
// destination denial, also print one "golem: " when a caller wrapped the
// error as "golem: ...".
func TestFatalLineEscapedBranchesOneGolemPrefix(t *testing.T) {
	denied := &provider.DestinationDeniedError{Provider: "oc", Purpose: "agent"}
	for _, tc := range []struct {
		err  error
		want string
	}{
		{fmt.Errorf("golem: %w", &commandConsentError{command: "/compact", err: questionNotShown(errors.New("broken pipe"))}),
			"golem: /compact: the question could not be shown, so no answer was accepted\n"},
		{fmt.Errorf("golem: %w", denied), "golem: destination provider oc not admitted for agent\n"},
	} {
		if got := fatalLine(tc.err, repairFacts{}, consoleStyle{false, 80}); got != tc.want {
			t.Errorf("fatalLine(%q) = %q, want %q", tc.err, got, tc.want)
		}
	}
}
