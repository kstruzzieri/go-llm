package main

import (
	"context"
	"errors"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kstruzzieri/go-llm/config"
	"github.com/kstruzzieri/go-llm/provider"
)

func admDest(t *testing.T, prov, raw string) provider.Destination {
	t.Helper()
	d, err := provider.NewDestination(prov, raw)
	if err != nil {
		t.Fatal(err)
	}
	return d
}

// admEdges mirrors the live-config shape: local primary agent with a remote
// fallback, remote-only summarize, local embedding, metadata edges.
func admEdges(t *testing.T) []provider.DestinationEdge {
	t.Helper()
	local := admDest(t, "llamacpp", "http://127.0.0.1:8090")
	remote := admDest(t, "opencode", "https://opencode.ai/zen/go")
	return []provider.DestinationEdge{
		{Purpose: "agent", Destination: local},
		{Purpose: "agent", Destination: remote, IsFallback: true},
		{Purpose: "summarize", Destination: remote},
		{Purpose: "embedding", Destination: local},
		{Purpose: provider.DestinationPurposeModelRefresh, Destination: local},
		{Purpose: provider.DestinationPurposeModelRefresh, Destination: remote},
	}
}

type fakePrompt struct {
	answer bool
	err    error
	calls  int
	seen   string
	// before runs inside the consent question — i.e. while the admission
	// mutex is held and before any publication — so a test can observe the
	// pre-approval world or change it underneath the decision.
	before func(ctx context.Context)
}

func (f *fakePrompt) ask(ctx context.Context, prompt string) (bool, error) {
	f.calls++
	f.seen = prompt
	if f.before != nil {
		f.before(ctx)
	}
	return f.answer, f.err
}

func newTestAdmission(t *testing.T, edges []provider.DestinationEdge, allow []string, interactive bool, p *fakePrompt) (*destinationAdmission, *strings.Builder) {
	t.Helper()
	var out strings.Builder
	adm, err := newDestinationAdmission(destinationAdmissionConfig{
		Gate:        provider.NewDestinationGate(),
		Edges:       edges,
		AllowFlags:  allow,
		Interactive: interactive,
		PromptYN:    p.ask,
		Out:         &out,
	})
	if err != nil {
		t.Fatal(err)
	}
	return adm, &out
}

func TestLineSourcePromptYN(t *testing.T) {
	tests := []struct {
		name string
		in   string
		want bool
	}{
		{name: "yes", in: " YeS \r", want: true},
		{name: "no", in: " n \r", want: false},
		{name: "EOF", want: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := newEditorFixture(t, editorOpts{in: strings.NewReader(tt.in)})
			got, err := lineSourcePromptYN(f.src)(context.Background(), "allow? ")
			if err != nil {
				t.Fatalf("lineSourcePromptYN(%q) error = %v, want nil", tt.in, err)
			}
			if got != tt.want {
				t.Errorf("lineSourcePromptYN(%q) = %v, want %v", tt.in, got, tt.want)
			}
		})
	}
}

// flakyWriter fails every write while failing is set, then passes through.
type flakyWriter struct {
	failing *atomic.Bool
	w       io.Writer
}

func (f flakyWriter) Write(p []byte) (int, error) {
	if f.failing.Load() {
		return 0, errors.New("transient write failure")
	}
	return f.w.Write(p)
}

// countingReader counts Read calls on the stream under a line source, so a
// test can prove a source read nothing.
type countingReader struct {
	r     io.Reader
	reads atomic.Int64
}

func (c *countingReader) Read(p []byte) (int, error) {
	c.reads.Add(1)
	return c.r.Read(p)
}

// readerFunc adapts a function to io.Reader.
type readerFunc func([]byte) (int, error)

func (f readerFunc) Read(p []byte) (int, error) { return f(p) }

// promptThenFail passes writes through until one carries the prompt, then
// fails every write, so the failure lands in a read already under way.
type promptThenFail struct {
	prompt string
	seen   atomic.Bool
}

func (w *promptThenFail) Write(p []byte) (int, error) {
	// x/term flushes an empty buffer before every read; it hides nothing.
	if w.seen.Load() && len(p) > 0 {
		return 0, errors.New("section write failed")
	}
	if strings.Contains(string(p), w.prompt) {
		w.seen.Store(true)
	}
	return len(p), nil
}

// A REPL question that fails to print is never answered, in either line
// source: the typed-ahead "y" yields false and errConsentNotShown, never
// consent, and the REPL ends on the error. When the prompt itself fails,
// neither source reads anything (no read waits on a question nobody saw, and
// none is left for a Ctrl-C to park), so the typed-ahead line stays unread.
// When a later write in the editor's answer window fails, every way the
// window ends returns the error, and a paste already begun is read through
// its end marker first.
func TestLineSourcePromptYNPromptWriteFails(t *testing.T) {
	check := func(t *testing.T, src lineSource) {
		t.Helper()
		got, err := lineSourcePromptYN(src)(context.Background(), "allow? ")
		if got || !errors.Is(err, errConsentNotShown) {
			t.Fatalf("lineSourcePromptYN with a failing writer = %v, %v; want false and errConsentNotShown", got, err)
		}
		if !strings.Contains(err.Error(), "the question could not be shown") || !strings.Contains(err.Error(), "section write failed") {
			t.Errorf("error does not say the question was not shown: %v", err)
		}
	}
	t.Run("scanner", func(t *testing.T) {
		in := &countingReader{r: strings.NewReader("y\nhello\n")}
		src := newScannerSource(in, failWriter{})
		check(t, src)
		if n := in.reads.Load(); n != 0 {
			t.Errorf("stdin reads after the failed prompt = %d, want 0", n)
		}
		// The answer line was left unread: whoever reads next gets it. In
		// the REPL nothing does, because the session ends.
		line, ok, err := src.ReadGoal(context.Background(), promptText)
		if line != "y" || !ok || err != nil {
			t.Errorf("next read = %q, %v, %v; want the unread \"y\"", line, ok, err)
		}
	})
	t.Run("scanner EOF", func(t *testing.T) {
		// Input ends right after the failed prompt: the error comes back and
		// nothing waits for a line that will never arrive.
		check(t, newScannerSource(strings.NewReader(""), failWriter{}))
	})
	// The editor's prompt fails: whatever is typed ahead, nothing is read.
	for _, tc := range []struct{ name, in string }{
		{"editor typed answer", "y\rhello\r"},
		{"editor EOF", ""},
		{"editor Ctrl-C", "\x03"},
		{"editor invalid UTF-8", "\xb2\r"},
		{"editor oversized paste", pasteOn + strings.Repeat("a", maxGoalBytes+2) + pasteOff},
		{"editor pasted answer", pasteOn + "y\nmore" + pasteOff + "\r"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			in := &countingReader{r: strings.NewReader(tc.in)}
			f := newEditorFixture(t, editorOpts{in: in, out: failWriter{}})
			check(t, f.src)
			if n := in.reads.Load(); n != 0 {
				t.Errorf("stdin reads after the failed prompt = %d, want 0", n)
			}
		})
	}
	t.Run("editor no typeahead", func(t *testing.T) {
		// Nothing typed yet: the editor must not wait on a keystroke for a
		// question nobody saw.
		f := newEditorFixture(t, editorOpts{in: readerFunc(func([]byte) (int, error) {
			t.Error("stdin read for a question that did not print")
			return 0, io.EOF
		}), out: failWriter{}})
		check(t, f.src)
	})
	// The prompt printed and a later write in the window failed: the read is
	// under way when the failure lands.
	t.Run("editor failure mid-read", func(t *testing.T) {
		f := newEditorFixture(t, editorOpts{in: strings.NewReader("y\rhello\r"), out: &promptThenFail{prompt: "allow? "}})
		check(t, f.src)
		// The line read for the question is discarded; the next is not.
		line, ok, err := f.readGoal(t)
		if line != "hello" || !ok || err != nil {
			t.Errorf("goal read after the refused answer = %q, %v, %v; want \"hello\"", line, ok, err)
		}
	})
	for _, tc := range []struct{ name, in string }{
		// A long pasted answer: before the drain moved ahead of the check,
		// most of it stayed in the input queue, and after golem exited the
		// shell ran it.
		{"editor paste drained", pasteOn + "y\n" + strings.Repeat("echo PWNED\n", 1000) + pasteOff},
		{"editor paste then EOF", pasteOn + "y\nmore"},
		{"editor oversized paste mid-read", pasteOn + strings.Repeat("a", maxGoalBytes+2) + pasteOff},
		{"editor invalid UTF-8 in paste", pasteOn + "y\n\xb2\n" + pasteOff},
	} {
		t.Run(tc.name, func(t *testing.T) {
			in := strings.NewReader(tc.in)
			f := newEditorFixture(t, editorOpts{in: in, out: &promptThenFail{prompt: "allow? "}})
			check(t, f.src)
			if n := in.Len(); n != 0 {
				t.Errorf("%d of %d input bytes left unread, want 0", n, len(tc.in))
			}
		})
	}
	t.Run("editor recovers", func(t *testing.T) {
		// One transient failure fails only its own question: each read
		// window starts with no recorded write error.
		var failing atomic.Bool
		failing.Store(true)
		f := newEditorFixture(t, editorOpts{in: strings.NewReader("y\ry\r"), out: flakyWriter{&failing, io.Discard}})
		if line, ok, err := f.src.ReadAnswer(context.Background(), "allow? "); err == nil {
			t.Fatalf("answer while the writer fails = %q, %v, nil; want an error", line, ok)
		}
		failing.Store(false)
		if line, ok, err := f.src.ReadAnswer(context.Background(), "allow? "); line != "y" || !ok || err != nil {
			t.Errorf("answer after the writer recovered = %q, %v, %v; want \"y\", true, nil", line, ok, err)
		}
	})
}

func TestLineSourcePromptYNRejectedAnswerDeniesWithoutConsumingTypeahead(t *testing.T) {
	f := newEditorFixture(t, editorOpts{in: strings.NewReader("bad\xb2\ry\r")})
	got, err := lineSourcePromptYN(f.src)(context.Background(), "allow? ")
	if err != nil {
		t.Fatalf("lineSourcePromptYN(invalid UTF-8) error = %v, want nil", err)
	}
	if got {
		t.Error("lineSourcePromptYN(invalid UTF-8) = true, want false")
	}

	line, ok, err := f.readGoal(t)
	if err != nil || !ok || line != "y" {
		t.Fatalf("ReadGoal after rejected answer = %q ok=%v err=%v, want preserved typeahead \"y\" true nil", line, ok, err)
	}
}

func TestLineSourcePromptYNCtrlCReturnsCanceledWithoutFurtherInput(t *testing.T) {
	g := newGatedReader()
	g.entered = make(chan struct{}, 2)
	f := newEditorFixture(t, editorOpts{in: g})

	type result struct {
		approved bool
		err      error
	}
	done := make(chan result, 1)
	go func() {
		approved, err := lineSourcePromptYN(f.src)(context.Background(), "allow? ")
		done <- result{approved: approved, err: err}
	}()
	inputClosed := false
	closeInput := func() {
		if !inputClosed {
			close(g.chunks)
			inputClosed = true
		}
	}
	defer closeInput()
	waitForStop := func() bool {
		select {
		case <-done:
			return true
		case <-time.After(5 * time.Second):
			return false
		}
	}

	select {
	case <-g.entered:
	case <-time.After(5 * time.Second):
		closeInput()
		if !waitForStop() {
			t.Fatal("lineSourcePromptYN did not stop after its input was closed")
		}
		t.Fatal("lineSourcePromptYN did not start an input read")
	}
	g.chunks <- []byte{'\x03'}
	select {
	case res := <-done:
		if res.approved || !errors.Is(res.err, context.Canceled) {
			t.Fatalf("lineSourcePromptYN(Ctrl-C) = %v, %v, want false, context.Canceled", res.approved, res.err)
		}
	case <-g.entered:
		closeInput()
		if !waitForStop() {
			t.Fatal("lineSourcePromptYN did not stop after its second input read was closed")
		}
		t.Fatal("lineSourcePromptYN(Ctrl-C) started another input read, want an immediate cancellation")
	case <-time.After(5 * time.Second):
		closeInput()
		if !waitForStop() {
			t.Fatal("lineSourcePromptYN did not stop after its input was closed")
		}
		t.Fatal("lineSourcePromptYN(Ctrl-C) did not return")
	}
}

// I11/I4: the manifest renders before any decision, grouped by deduplicated
// destination — one entry per destination however many purposes reach it —
// with every purpose edge visible and primary/fallback marked (D14 fields
// only).
func TestAdmissionRendersDedupedManifestWithEdges(t *testing.T) {
	p := &fakePrompt{answer: true}
	adm, out := newTestAdmission(t, admEdges(t), nil, true, p)
	if err := adm.ensure(context.Background()); err != nil {
		t.Fatal(err)
	}
	got := out.String()

	if n := strings.Count(got, "https://opencode.ai/zen/go"); n != 1 {
		t.Errorf("remote destination rendered %d times, want exactly 1 (deduped): %s", n, got)
	}
	for _, want := range []string{
		"llamacpp", "opencode", "On this machine (allowed automatically)", "\nRemote\n",
		"chat (fallback)", "summaries", "model list",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("manifest missing %q:\n%s", want, got)
		}
	}
}

// I12/I20/M21: an all-local manifest admits with no prompt and no
// interaction — local workflows continue exactly as before.
func TestAdmissionLocalOnlyNeverPrompts(t *testing.T) {
	local := admDest(t, "llamacpp", "http://127.0.0.1:8090")
	edges := []provider.DestinationEdge{
		{Purpose: "agent", Destination: local},
		{Purpose: provider.DestinationPurposeModelRefresh, Destination: local},
	}
	p := &fakePrompt{answer: false} // would deny if consulted
	adm, _ := newTestAdmission(t, edges, nil, true, p)

	if err := adm.ensure(context.Background()); err != nil {
		t.Fatalf("local-only admission: %v", err)
	}
	if p.calls != 0 {
		t.Errorf("prompt consulted %d times for local-only manifest, want 0", p.calls)
	}
	if _, err := adm.gate.Bind(context.Background(), "agent", "llamacpp"); err != nil {
		t.Errorf("local edge not admitted: %v", err)
	}
}

// D11: remote destinations get ONE batch decision. Yes admits exactly the
// manifest's remotes; no leaves the gate deny-all.
func TestAdmissionInteractiveBatchDecision(t *testing.T) {
	t.Run("approved", func(t *testing.T) {
		p := &fakePrompt{answer: true}
		adm, _ := newTestAdmission(t, admEdges(t), nil, true, p)
		if err := adm.ensure(context.Background()); err != nil {
			t.Fatal(err)
		}
		if p.calls != 1 {
			t.Fatalf("prompt consulted %d times, want exactly 1 (batch)", p.calls)
		}
		if _, err := adm.gate.Bind(context.Background(), "summarize", "opencode"); err != nil {
			t.Errorf("approved remote edge denied: %v", err)
		}
		// D4: the approval grants the EXACT manifest set, never allow-all.
		// This matters beyond hygiene: Narrow carries the policy into later
		// generations, and allow-all would silently admit whatever a future
		// manifest adds.
		unrelated := admDest(t, "elsewhere", "https://elsewhere.example.com")
		if adm.granted.Permits(unrelated) {
			t.Error("granted policy permits an unlisted remote; approval must be the exact set")
		}
	})

	t.Run("prompt error admits nothing", func(t *testing.T) {
		// A Ctrl-C or read failure at the consent question is neither a yes
		// nor a quiet no-op: the error surfaces and the gate stays deny-all.
		p := &fakePrompt{answer: true, err: errors.New("interrupted")}
		adm, _ := newTestAdmission(t, admEdges(t), nil, true, p)
		if err := adm.ensure(context.Background()); err == nil {
			t.Fatal("prompt error swallowed")
		}
		if _, err := adm.gate.Bind(context.Background(), "agent", "llamacpp"); !errors.Is(err, provider.ErrDestinationDenied) {
			t.Error("gate not deny-all after prompt error")
		}
	})

	t.Run("declined", func(t *testing.T) {
		p := &fakePrompt{answer: false}
		adm, _ := newTestAdmission(t, admEdges(t), nil, true, p)
		err := adm.ensure(context.Background())
		if !errors.Is(err, provider.ErrDestinationDenied) {
			t.Fatalf("declined admission = %v, want ErrDestinationDenied", err)
		}
		if _, err := adm.gate.Bind(context.Background(), "agent", "llamacpp"); !errors.Is(err, provider.ErrDestinationDenied) {
			t.Error("gate not deny-all after decline")
		}
	})
}

// I6/M6: noninteractive with an uncovered remote fails closed, naming the
// destination, a use case that reaches it, and the exact flag value to fix
// it. Never a prompt.
func TestAdmissionNoninteractiveFailsClosed(t *testing.T) {
	p := &fakePrompt{answer: true} // must not be consulted
	adm, _ := newTestAdmission(t, admEdges(t), nil, false, p)

	err := adm.ensure(context.Background())
	if !errors.Is(err, provider.ErrDestinationDenied) {
		t.Fatalf("noninteractive uncovered remote = %v, want ErrDestinationDenied", err)
	}
	msg := err.Error()
	for _, want := range []string{
		"opencode", "https://opencode.ai/zen/go",
		"agent", // a use case that reaches it
		"-allow-destination", "opencode/https://opencode.ai/zen/go",
	} {
		if !strings.Contains(msg, want) {
			t.Errorf("diagnostic missing %q: %s", want, msg)
		}
	}
	if p.calls != 0 {
		t.Errorf("noninteractive path consulted the prompt %d times", p.calls)
	}
}

// The exact allowlist covers noninteractive remotes; equivalent spellings of
// the canonical form count as coverage.
func TestAdmissionAllowlistCoversNoninteractive(t *testing.T) {
	p := &fakePrompt{answer: false} // must not be consulted
	adm, _ := newTestAdmission(t, admEdges(t),
		[]string{"opencode/HTTPS://opencode.ai:443/zen/go/"}, false, p)

	if err := adm.ensure(context.Background()); err != nil {
		t.Fatalf("allowlisted noninteractive admission: %v", err)
	}
	if p.calls != 0 {
		t.Error("allowlisted path consulted the prompt")
	}
	if _, err := adm.gate.Bind(context.Background(), "summarize", "opencode"); err != nil {
		t.Errorf("allowlisted remote edge denied: %v", err)
	}
}

// An allowlist entry that covers SOME remotes does not stand in for the
// rest: the uncovered one is still named.
func TestAdmissionPartialAllowlistStillFails(t *testing.T) {
	other := admDest(t, "otherhost", "https://other.example.com")
	edges := append(admEdges(t), provider.DestinationEdge{Purpose: "code-review", Destination: other})
	p := &fakePrompt{}
	adm, _ := newTestAdmission(t, edges,
		[]string{"opencode/https://opencode.ai/zen/go"}, false, p)

	err := adm.ensure(context.Background())
	if !errors.Is(err, provider.ErrDestinationDenied) {
		t.Fatalf("partially covered = %v, want ErrDestinationDenied", err)
	}
	if !strings.Contains(err.Error(), "other.example.com") {
		t.Errorf("diagnostic does not name the uncovered destination: %v", err)
	}
}

// remoteRow matches one remote header line of the model-server section: name,
// URL and its state on one line (the test writer is 80 columns).
var remoteRow = regexp.MustCompile(`(?m)^  (\S+)\s+(https?://\S+)  (` + remoteStateAlternation() + `)$`)

// remoteStateAlternation is the regexp alternation of every state's copy.
func remoteStateAlternation() string {
	var alts []string
	for _, st := range []remoteState{remoteNeedsOK, remoteAllowedByFlag, remoteAllowedEarlier, remoteNotAllowed, remoteRefused} {
		alts = append(alts, regexp.QuoteMeta(st.text()))
	}
	return strings.Join(alts, "|")
}

// assertRows checks each remote's full header line (name, URL and state), that
// no other remote row is drawn, and that the remotes reading "needs your OK"
// are exactly the question's names.
func assertRows(t *testing.T, step, section, question string, want, urls map[string]string) {
	t.Helper()
	got := map[string]string{}
	for _, m := range remoteRow.FindAllStringSubmatch(section, -1) {
		got[m[1]] = m[3]
	}
	if !maps.Equal(got, want) {
		t.Errorf("%s: row states %v, want %v:\n%s", step, got, want, section)
	}
	var needs []string
	for name, state := range want {
		line := regexp.MustCompile(`(?m)^  ` + regexp.QuoteMeta(name) + `\s+` + regexp.QuoteMeta(urls[name]) + `  ` + regexp.QuoteMeta(state) + `$`)
		if !line.MatchString(section) {
			t.Errorf("%s: no header line for %q with URL %s and state %q:\n%s", step, name, urls[name], state, section)
		}
		if state == "needs your OK" {
			needs = append(needs, name)
		}
	}
	slices.Sort(needs)
	names := strings.TrimSuffix(strings.TrimPrefix(question, "Send data to "), " (remote) during this session? [y/N] ")
	asked := strings.Split(strings.ReplaceAll(names, " and ", ", "), ", ")
	slices.Sort(asked)
	if !slices.Equal(needs, asked) {
		t.Errorf("%s: rows needing OK %v, question names %v", step, needs, asked)
	}
}

// R3-8: across a session the question names exactly the remotes a yes would
// admit: never a flag-covered one, never one granted earlier in the
// generation, and after a revoke every remote the user withdrew, sorted.
func TestConsentSequenceAsksForExactlyUncovered(t *testing.T) {
	ctx := context.Background()
	flagged := admDest(t, "flagged", "https://flagged.example.com")
	startup := []provider.DestinationEdge{
		{Purpose: "agent", Destination: admDest(t, "llamacpp", "http://127.0.0.1:8090")},
		{Purpose: "summarize", Destination: flagged},
		{Purpose: "planning", Destination: admDest(t, "granted", "https://granted.example.com")},
	}
	fresh := []provider.DestinationEdge{{Purpose: "verify", Destination: admDest(t, "fresh", "https://fresh.example.com")}}
	newer := []provider.DestinationEdge{{Purpose: "extract", Destination: admDest(t, "newer", "https://newer.example.com")}}

	adm, out := newTestAdmission(t, startup, []string{flagged.String()}, true, &fakePrompt{})
	urls := map[string]string{
		"flagged": flagged.BaseURL(),
		"granted": "https://granted.example.com",
		"fresh":   "https://fresh.example.com",
		"newer":   "https://newer.example.com",
	}
	const (
		needs   = "needs your OK"
		byFlag  = "allowed by -allow-destination"
		earlier = "allowed earlier this session"
	)
	var asked []string
	adm.setPrompt(func(_ context.Context, q string) (bool, error) {
		asked = append(asked, q)
		return true, nil
	})
	// check compares every question asked so far, then binds every edge the
	// session has admitted.
	check := func(step string, wantAsked []string, admitted []provider.DestinationEdge) {
		t.Helper()
		if !slices.Equal(asked, wantAsked) {
			t.Fatalf("after %s the questions were\n%q\nwant\n%q", step, asked, wantAsked)
		}
		for _, e := range admitted {
			if _, err := adm.gate.Bind(ctx, e.Purpose, e.Destination.Provider()); err != nil {
				t.Errorf("after %s, %q -> %s not admitted: %v", step, e.Purpose, e.Destination, err)
			}
		}
	}

	q1 := "Send data to granted (remote) during this session? [y/N] "
	q2 := "Send data to fresh (remote) during this session? [y/N] "
	q3 := "Send data to fresh, granted and newer (remote) during this session? [y/N] "

	start := out.Len()
	if err := adm.ensure(ctx); err != nil {
		t.Fatal(err)
	}
	check("ensure", []string{q1}, startup)
	assertRows(t, "ensure", out.String()[start:], q1,
		map[string]string{"flagged": byFlag, "granted": needs}, urls)

	start = out.Len()
	if _, err := adm.extend(ctx, fresh); err != nil {
		t.Fatal(err)
	}
	assertRows(t, "extend", out.String()[start:], q2,
		map[string]string{"flagged": byFlag, "granted": earlier, "fresh": needs}, urls)
	all := append(slices.Clone(startup), fresh...)
	check("extend", []string{q1, q2}, all)

	adm.revoke()
	for _, e := range all {
		if _, err := adm.gate.Bind(ctx, e.Purpose, e.Destination.Provider()); !errors.Is(err, provider.ErrDestinationDenied) {
			t.Errorf("after revoke, %q -> %s still binds: %v", e.Purpose, e.Destination, err)
		}
	}

	start = out.Len()
	if _, err := adm.extend(ctx, newer); err != nil {
		t.Fatal(err)
	}
	check("revoke then extend", []string{q1, q2, q3}, append(all, newer...))
	assertRows(t, "revoke then extend", out.String()[start:], q3,
		map[string]string{"flagged": byFlag, "granted": needs, "fresh": needs, "newer": needs}, urls)
}

// R3-8: pinning replaces a provider's destination with the discovered
// loopback one, so from then on it is local: after a revoke the re-admission
// never asks about it, and the section shows only the pinned URL, not the
// remote it replaced.
func TestConsentPinnedLoopbackNeverAsked(t *testing.T) {
	ctx := context.Background()
	configured := admDest(t, "llamacpp", "https://llamacpp.example.com")
	pinned := admDest(t, "llamacpp", "http://127.0.0.1:8091")
	p := &fakePrompt{answer: true}
	adm, out := newTestAdmission(t, []provider.DestinationEdge{
		{Purpose: "agent", Destination: configured},
		{Purpose: provider.DestinationPurposeModelRefresh, Destination: configured},
		{Purpose: "summarize", Destination: admDest(t, "other", "https://other.example.com")},
	}, nil, true, p)
	if err := adm.ensure(ctx); err != nil {
		t.Fatal(err)
	}
	if want := "Send data to llamacpp and other (remote) during this session? [y/N] "; p.seen != want {
		t.Fatalf("startup question = %q, want %q", p.seen, want)
	}
	if err := adm.pinLoopback("llamacpp", pinned); err != nil {
		t.Fatal(err)
	}

	adm.revoke()
	start := out.Len()
	if err := adm.ensure(ctx); err != nil {
		t.Fatal(err)
	}
	assertRows(t, "re-admission", out.String()[start:], "Send data to other (remote) during this session? [y/N] ",
		map[string]string{"other": "needs your OK"}, map[string]string{"other": "https://other.example.com"})
	if want := "Send data to other (remote) during this session? [y/N] "; p.calls != 2 || p.seen != want {
		t.Errorf("re-admission asked %d question(s), last %q; want 2 in all, last %q", p.calls, p.seen, want)
	}
	section := out.String()[start:]
	if !strings.Contains(section, pinned.BaseURL()) || strings.Contains(section, configured.BaseURL()) {
		t.Errorf("re-admission section must show only the pinned URL %s, never %s:\n%s", pinned.BaseURL(), configured.BaseURL(), section)
	}
	// The pinned provider sits under the local group, with no state.
	if i, j := strings.Index(section, "Remote"), strings.Index(section, pinned.BaseURL()); i < 0 || j < 0 || j > i {
		t.Errorf("pinned URL not under the local group, before Remote:\n%s", section)
	}
	for _, l := range strings.Split(section, "\n") {
		if strings.Contains(l, pinned.BaseURL()) && strings.TrimRight(l, " ") != "  llamacpp  "+pinned.BaseURL() {
			t.Errorf("pinned row carries a state or odd shape: %q", l)
		}
	}
	for _, purpose := range []string{"agent", provider.DestinationPurposeModelRefresh} {
		if _, err := adm.gate.Bind(ctx, purpose, "llamacpp"); err != nil {
			t.Errorf("pinned edge %q not re-admitted: %v", purpose, err)
		}
	}
}

// The pin receipt names the provider and URL through the section's
// formatters, so a key outside [A-Za-z0-9._-] is quoted, never raw.
func TestPinLoopbackReceiptQuotesTheName(t *testing.T) {
	key := "n\u00e9v"
	adm, out := newTestAdmission(t, []provider.DestinationEdge{
		{Purpose: "agent", Destination: admDest(t, key, "http://127.0.0.1:8090")},
	}, nil, false, &fakePrompt{})
	if err := adm.ensure(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := adm.pinLoopback(key, admDest(t, key, "http://127.0.0.1:8091")); err != nil {
		t.Fatal(err)
	}
	if want := `destination pinned: "n\u00e9v" -> http://127.0.0.1:8091 (discovered)` + "\n"; !strings.HasSuffix(out.String(), want) {
		t.Errorf("pin receipt: want suffix %q, got:\n%s", want, out.String())
	}
}

// The noninteractive denial keeps its exact bytes: it names the FIRST
// uncovered remote in manifest order (zeta, reached by "agent"), not the
// first in the question's sorted order (alpha), and never reads an answer.
func TestConsentNoninteractiveErrorUnchanged(t *testing.T) {
	p := &fakePrompt{answer: true} // must not be consulted
	adm, _ := newTestAdmission(t, []provider.DestinationEdge{
		{Purpose: "agent", Destination: admDest(t, "llamacpp", "http://127.0.0.1:8090")},
		{Purpose: "agent", Destination: admDest(t, "zeta", "https://zeta.example.com"), IsFallback: true},
		{Purpose: "summarize", Destination: admDest(t, "alpha", "https://alpha.example.com")},
	}, nil, false, p)

	err := adm.ensure(context.Background())
	const want = `provider: destination zeta/https://zeta.example.com not admitted for agent; pass -allow-destination "zeta/https://zeta.example.com" to permit it`
	if err == nil || err.Error() != want {
		t.Fatalf("denial = %v\nwant     %s", err, want)
	}
	if !errors.Is(err, provider.ErrDestinationDenied) {
		t.Errorf("denial %v does not match ErrDestinationDenied", err)
	}
	if p.calls != 0 {
		t.Errorf("noninteractive denial consulted the prompt %d times", p.calls)
	}
}

// failWriter refuses every write, as a closed or broken stream does.
type failWriter struct{}

func (failWriter) Write([]byte) (int, error) { return 0, errors.New("section write failed") }

// A section that fails to print is never followed by the question: the
// admission refuses (ErrDestinationDenied and errConsentNotShown, saying why),
// reads nothing in the REPL or at startup, and installs nothing. ensure (the
// re-admission after /grants clear) and extend share the rule.
// Where no question would be asked, a failed write changes nothing: nothing
// uncovered admits as before, and a refusal keeps its exact bytes.
func TestConsentSectionWriteFailureFailsClosed(t *testing.T) {
	// repl binds the REPL writer as run() does; the startup shape leaves it
	// unbound and draws on Out.
	newAdm := func(t *testing.T, edges []provider.DestinationEdge, interactive, repl bool, p *fakePrompt) *destinationAdmission {
		t.Helper()
		adm, err := newDestinationAdmission(destinationAdmissionConfig{
			Gate: provider.NewDestinationGate(), Edges: edges,
			Interactive: interactive, PromptYN: p.ask, Out: failWriter{},
		})
		if err != nil {
			t.Fatal(err)
		}
		if repl {
			adm.setReplOut(failWriter{})
		}
		return adm
	}
	checkRefused := func(t *testing.T, err error, p *fakePrompt) {
		t.Helper()
		if !errors.Is(err, provider.ErrDestinationDenied) || !errors.Is(err, errConsentNotShown) {
			t.Fatalf("err = %v, want ErrDestinationDenied and errConsentNotShown", err)
		}
		for _, want := range []string{"model-server section could not be shown", "section write failed"} {
			if !strings.Contains(err.Error(), want) {
				t.Errorf("err %q does not say %q", err, want)
			}
		}
		if strings.Contains(err.Error(), "\n") {
			t.Errorf("err is not one line: %q", err)
		}
		// Nothing is read: no discard read waits on a question nobody saw.
		if p.calls != 0 {
			t.Errorf("after the section failed to print: %d reads, want 0", p.calls)
		}
	}

	t.Run("ensure asking", func(t *testing.T) {
		p := &fakePrompt{answer: true}
		adm := newAdm(t, admEdges(t), true, true, p)
		checkRefused(t, adm.ensure(context.Background()), p)
		if _, err := adm.gate.Bind(context.Background(), "agent", "llamacpp"); !errors.Is(err, provider.ErrDestinationDenied) {
			t.Errorf("gate installed after a refused admission: Bind = %v", err)
		}
	})

	t.Run("startup asking", func(t *testing.T) {
		// No REPL writer bound: the startup writer failed, and the refusal is
		// fatal.
		p := &fakePrompt{answer: true}
		adm := newAdm(t, admEdges(t), true, false, p)
		checkRefused(t, adm.ensure(context.Background()), p)
		if _, err := adm.gate.Bind(context.Background(), "agent", "llamacpp"); !errors.Is(err, provider.ErrDestinationDenied) {
			t.Errorf("gate installed after a refused startup admission: Bind = %v", err)
		}
	})

	t.Run("extend asking", func(t *testing.T) {
		p := &fakePrompt{answer: true}
		local := admDest(t, "llamacpp", "http://127.0.0.1:8090")
		adm := newAdm(t, []provider.DestinationEdge{{Purpose: "agent", Destination: local}}, true, true, p)
		// Nothing uncovered: the failed write does not stop a local admission.
		if err := adm.ensure(context.Background()); err != nil {
			t.Fatalf("local-only ensure with a failing writer: %v", err)
		}
		remote := admDest(t, "opencode", "https://opencode.ai/zen/go")
		_, err := adm.extend(context.Background(), []provider.DestinationEdge{{Purpose: "summarize", Destination: remote}})
		checkRefused(t, err, p)
		if _, err := adm.gate.Bind(context.Background(), "summarize", "opencode"); !errors.Is(err, provider.ErrDestinationDenied) {
			t.Errorf("remote admitted after a refused extension: Bind = %v", err)
		}
		if _, err := adm.gate.Bind(context.Background(), "agent", "llamacpp"); err != nil {
			t.Errorf("the refused extension dropped the installed generation: %v", err)
		}
	})

	t.Run("refusing keeps the denial bytes", func(t *testing.T) {
		p := &fakePrompt{answer: true}
		adm := newAdm(t, []provider.DestinationEdge{
			{Purpose: "agent", Destination: admDest(t, "llamacpp", "http://127.0.0.1:8090")},
			{Purpose: "agent", Destination: admDest(t, "zeta", "https://zeta.example.com"), IsFallback: true},
			{Purpose: "summarize", Destination: admDest(t, "alpha", "https://alpha.example.com")},
		}, false, false, p)
		err := adm.ensure(context.Background())
		const want = `provider: destination zeta/https://zeta.example.com not admitted for agent; pass -allow-destination "zeta/https://zeta.example.com" to permit it`
		if err == nil || err.Error() != want {
			t.Fatalf("denial = %v\nwant     %s", err, want)
		}
		if errors.Is(err, errConsentNotShown) {
			t.Error("a refusal that asks nothing reads as a question not shown")
		}
		if p.calls != 0 {
			t.Errorf("refusing path asked %d times", p.calls)
		}
	})
}

// After setReplOut, a re-admission (the next goal after /grants clear) draws
// its section on the REPL writer, before the question is asked, and nothing
// more reaches the startup writer.
func TestReadmissionSectionOnReplWriter(t *testing.T) {
	var errBuf, replBuf strings.Builder
	var atPrompt []string
	adm, err := newDestinationAdmission(destinationAdmissionConfig{
		Gate: provider.NewDestinationGate(), Edges: admEdges(t), Interactive: true, Out: &errBuf,
		PromptYN: func(_ context.Context, _ string) (bool, error) {
			atPrompt = append(atPrompt, replBuf.String())
			return true, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := adm.ensure(context.Background()); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(errBuf.String(), "\u2500\u2500 model servers") {
		t.Fatalf("startup section not on Out:\n%s", errBuf.String())
	}
	startup := errBuf.String()

	adm.setReplOut(&replBuf)
	adm.revoke()
	if err := adm.ensure(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(atPrompt) != 2 {
		t.Fatalf("asked %d times, want 2", len(atPrompt))
	}
	const row = "\n  opencode  https://opencode.ai/zen/go  needs your OK\n"
	if s := atPrompt[1]; !strings.Contains(s, "\u2500\u2500 model servers") || !strings.Contains(s, row) {
		t.Errorf("re-admission section not on the REPL writer before the question:\n%s", s)
	}
	if got := errBuf.String(); got != startup {
		t.Errorf("the startup writer got more after setReplOut:\n%s", got[len(startup):])
	}
}

// oneByteReader serves r one byte per Read and fails the test if asked for
// more: a larger buffer is read-ahead the line editor would lose.
type oneByteReader struct {
	t *testing.T
	r *strings.Reader
}

func (o oneByteReader) Read(p []byte) (int, error) {
	if len(p) > 1 {
		o.t.Errorf("Read asked for %d bytes, want 1", len(p))
	}
	return o.r.Read(p[:min(1, len(p))])
}

func TestStartupPromptYN(t *testing.T) {
	question := consentQuestion([]provider.Destination{admDest(t, "opencode", "https://opencode.ai/zen/go")})
	for _, tc := range []struct {
		in, rest string
		want     bool
		wantErr  bool
	}{
		{in: "y\nhello\n", rest: "hello\n", want: true},
		{in: "yes\n", want: true},
		{in: "Y\n", want: true},
		{in: "n\n", want: false},
		{in: "y", want: false, wantErr: true},
	} {
		t.Run(strconv.Quote(tc.in), func(t *testing.T) {
			in := strings.NewReader(tc.in)
			var out strings.Builder
			got, err := startupPromptYN(oneByteReader{t, in}, &out)(context.Background(), question)
			if got != tc.want || (err != nil) != tc.wantErr {
				t.Errorf("answer %q = %v, %v; want %v, error %v", tc.in, got, err, tc.want, tc.wantErr)
			}
			if out.String() != question {
				t.Errorf("prompt written %q, want %q", out.String(), question)
			}
			if rest, _ := io.ReadAll(in); string(rest) != tc.rest {
				t.Errorf("left %q unread, want %q", rest, tc.rest)
			}
		})
	}
	// Whatever the prompt, even an empty one, a failed write means nothing is
	// read, and the error marks a question not shown (so run discards the
	// typed-ahead line) while keeping the write error.
	for _, prompt := range []string{question, ""} {
		t.Run("prompt write fails "+strconv.Quote(prompt), func(t *testing.T) {
			in := strings.NewReader("y\n")
			got, err := startupPromptYN(oneByteReader{t, in}, errWriter{})(context.Background(), prompt)
			if got || !errors.Is(err, errConsentNotShown) || !errors.Is(err, errBrokenTestWriter) {
				t.Errorf("= %v, %v; want false and errConsentNotShown wrapping the write error", got, err)
			}
			if in.Len() != 2 {
				t.Errorf("read %d bytes after the prompt failed to print", 2-in.Len())
			}
		})
	}
}

// A malformed -allow-destination flag is a construction error naming the
// flag, not a silent no-grant.
func TestAdmissionRejectsMalformedAllowFlag(t *testing.T) {
	_, err := newDestinationAdmission(destinationAdmissionConfig{
		Gate:       provider.NewDestinationGate(),
		Edges:      admEdges(t),
		AllowFlags: []string{"not-a-destination"},
		Out:        &strings.Builder{},
	})
	if err == nil {
		t.Fatal("malformed allow flag accepted")
	}
	if !strings.Contains(err.Error(), "-allow-destination") {
		t.Errorf("error does not name the flag: %v", err)
	}
}

// -allow-destination admits canonical grants and rejects legacy spellings
// without echoing raw values or credentials.
func TestAdmissionAllowFlagCanonicalOnly(t *testing.T) {
	tests := []struct {
		name    string
		flag    string
		wantErr bool
	}{
		{name: "canonical", flag: "opencode/HTTPS://opencode.ai:443/zen/go/"},
		{name: "legacy equals", flag: "opencode=https://opencode.ai:443/zen/go/", wantErr: true},
		{name: "legacy http", flag: "opencode=http://opencode.ai/zen/go", wantErr: true},
		{name: "legacy userinfo", flag: "opencode=https://user:SECRET@opencode.ai/zen/go", wantErr: true},
		{name: "legacy query", flag: "opencode=https://opencode.ai/zen/go?key=SECRET", wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			p := &fakePrompt{answer: false} // must not be consulted
			adm, err := newDestinationAdmission(destinationAdmissionConfig{
				Gate:       provider.NewDestinationGate(),
				Edges:      admEdges(t),
				AllowFlags: []string{tt.flag},
				PromptYN:   p.ask,
			})
			if tt.wantErr {
				if !errors.Is(err, provider.ErrDestinationInvalid) || !strings.Contains(err.Error(), `expected "<provider>/<base URL>"`) {
					t.Fatalf("newDestinationAdmission() error = %v, want canonical-grammar hint", err)
				}
				if !strings.Contains(err.Error(), "-allow-destination") {
					t.Errorf("newDestinationAdmission() error does not name the flag: %v", err)
				}
				if strings.Contains(err.Error(), "SECRET") || strings.Contains(err.Error(), tt.flag) {
					t.Errorf("newDestinationAdmission() echoes rejected value: %v", err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if err := adm.ensure(context.Background()); err != nil {
				t.Fatalf("allowlisted noninteractive admission: %v", err)
			}
			if p.calls != 0 {
				t.Error("allowlisted path consulted the prompt")
			}
			if _, err := adm.gate.Bind(context.Background(), "summarize", "opencode"); err != nil {
				t.Errorf("allowlisted remote edge denied: %v", err)
			}
		})
	}
}

// I15/M16: destination authority and tool grants are separate stores. A tool
// grant confers nothing on the gate, and admission writes nothing into the
// tool-grant store.
func TestAdmissionSeparateFromToolGrants(t *testing.T) {
	grants := newApprovalGrants()
	grants.grant(grantScopeExec, "exec:v3:whatever")

	p := &fakePrompt{answer: false}
	adm, _ := newTestAdmission(t, admEdges(t), nil, false, p)
	_ = adm.ensure(context.Background()) // denied: no coverage

	if _, err := adm.gate.Bind(context.Background(), "agent", "opencode"); !errors.Is(err, provider.ErrDestinationDenied) {
		t.Error("a tool grant leaked into destination authority")
	}
	if got := grants.count(); got != 1 {
		t.Errorf("admission changed the tool-grant store: count %d, want 1", got)
	}
	if got := grantScope("destination"); got != "" {
		t.Errorf("grantScope maps a destination pseudo-tool to %q; destination authority must never ride the tool path", got)
	}
}

// I16/M17: revoke clears the gate atomically and marks re-admission pending;
// ensure() then re-runs the SAME batch gate. Old capabilities stay dead.
func TestAdmissionRevokeThenReensure(t *testing.T) {
	p := &fakePrompt{answer: true}
	adm, _ := newTestAdmission(t, admEdges(t), nil, true, p)
	if err := adm.ensure(context.Background()); err != nil {
		t.Fatal(err)
	}
	oldCtx, err := adm.gate.Bind(context.Background(), "agent", "opencode")
	if err != nil {
		t.Fatal(err)
	}

	adm.revoke()
	if _, err := adm.gate.Bind(context.Background(), "agent", "opencode"); !errors.Is(err, provider.ErrDestinationDenied) {
		t.Error("gate not deny-all after revoke")
	}

	// Re-ensure prompts again (the same batch gate, not a cached yes).
	if err := adm.ensure(context.Background()); err != nil {
		t.Fatalf("re-admission: %v", err)
	}
	if p.calls != 2 {
		t.Errorf("prompt consulted %d times across revoke/re-admit, want 2", p.calls)
	}
	// Capability from the pre-revoke generation is dead even after re-admit.
	freshCtx, err := adm.gate.Bind(context.Background(), "agent", "opencode")
	if err != nil {
		t.Fatal(err)
	}
	_ = freshCtx
	_ = oldCtx // its snapshot pointer differs; transport-level death is pinned in provider tests
}

// ensure() after a successful admission is a no-op: no second prompt, no
// re-render — a grant covers the session until revoked.
func TestAdmissionEnsureIsIdempotent(t *testing.T) {
	p := &fakePrompt{answer: true}
	adm, out := newTestAdmission(t, admEdges(t), nil, true, p)
	if err := adm.ensure(context.Background()); err != nil {
		t.Fatal(err)
	}
	rendered := out.Len()
	if err := adm.ensure(context.Background()); err != nil {
		t.Fatal(err)
	}
	if p.calls != 1 {
		t.Errorf("idempotent ensure consulted the prompt %d times, want 1", p.calls)
	}
	if out.Len() != rendered {
		t.Error("idempotent ensure re-rendered the manifest")
	}
}

// I19/M20: the rendering and every error carry no credential. The config's
// API key never enters the admission surface by construction (Destination
// excludes it), pinned with a canary in the allow flag position where a raw
// string COULD leak.
func TestAdmissionSurfacesCarryNoSecrets(t *testing.T) {
	const canary = "SECRET-CANARY-55107"
	_, err := newDestinationAdmission(destinationAdmissionConfig{
		Gate:       provider.NewDestinationGate(),
		Edges:      admEdges(t),
		AllowFlags: []string{"opencode/https://user:" + canary + "@opencode.ai/zen/go"},
		Out:        &strings.Builder{},
	})
	if err == nil {
		t.Fatal("userinfo-bearing allow flag accepted")
	}
	if strings.Contains(err.Error(), canary) {
		t.Errorf("allow-flag error leaked the canary: %v", err)
	}
}

// The REPL wiring: /grants clear revokes destinations and the next GOAL
// (not the next slash command) re-runs the batch gate; /new, /clear, and
// /resume leave destination authority alone (D12).
func TestReplGrantsClearRevokesDestinations(t *testing.T) {
	p := &fakePrompt{answer: true}
	adm, _ := newTestAdmission(t, admEdges(t), nil, true, p)
	if err := adm.ensure(context.Background()); err != nil {
		t.Fatal(err)
	}

	sess := &replSession{grants: newApprovalGrants(), destAdmission: adm}
	var out strings.Builder

	dispatchSlash(context.Background(), &out, sess, "/grants clear")
	if _, err := adm.gate.Bind(context.Background(), "agent", "opencode"); !errors.Is(err, provider.ErrDestinationDenied) {
		t.Error("/grants clear left destination authority in place")
	}
	if got, want := out.String(), "session grants cleared (destination grants revoked)\n"; got != want {
		t.Errorf("/grants clear output = %q, want %q", got, want)
	}

	// /new and /clear do NOT revoke destination authority (D12): re-admit,
	// then reset the conversation.
	if err := adm.ensure(context.Background()); err != nil {
		t.Fatal(err)
	}
	dispatchSlash(context.Background(), &out, sess, "/new")
	dispatchSlash(context.Background(), &out, sess, "/clear")
	if _, err := adm.gate.Bind(context.Background(), "agent", "opencode"); err != nil {
		t.Errorf("conversation reset revoked destination authority: %v", err)
	}
}

func TestReplGrantsStatusShowsDestinations(t *testing.T) {
	p := &fakePrompt{answer: true}
	adm, _ := newTestAdmission(t, admEdges(t), nil, true, p)
	if err := adm.ensure(context.Background()); err != nil {
		t.Fatal(err)
	}
	sess := &replSession{grants: newApprovalGrants(), destAdmission: adm}
	var out strings.Builder
	dispatchSlash(context.Background(), &out, sess, "/grants")
	if !strings.Contains(out.String(), "opencode") {
		t.Errorf("/grants status does not show destination grants: %s", out.String())
	}
}

// grantsEdges: a local server, a remote the flags cover, and a remote only an
// interactive yes admits.
func grantsEdges(t *testing.T) []provider.DestinationEdge {
	t.Helper()
	return []provider.DestinationEdge{
		{Purpose: "agent", Destination: admDest(t, "llamacpp", "http://127.0.0.1:8090")},
		{Purpose: "agent", Destination: admDest(t, "approved", "https://approved.example.com"), IsFallback: true},
		{Purpose: "summarize", Destination: admDest(t, "flagged", "https://flagged.example.com")},
	}
}

// /grants lists each remote's state as the session holds it, and after
// /grants clear says so: every destination, local and flagged included, is
// out of the gate until the next admission.
func TestGrantsListingStates(t *testing.T) {
	p := &fakePrompt{answer: true}
	adm, _ := newTestAdmission(t, grantsEdges(t), []string{"flagged/https://flagged.example.com"}, true, p)
	if err := adm.ensure(context.Background()); err != nil {
		t.Fatal(err)
	}
	sess := &replSession{grants: newApprovalGrants(), destAdmission: adm}
	const (
		approved = "\n  approved  https://approved.example.com"
		flagged  = "\n  flagged   https://flagged.example.com  allowed by -allow-destination\n"
		cleared  = "access cleared by /grants clear; the next admission asks about every remote\n-allow-destination does not cover\n"
	)

	before := slash(t, sess, "/grants")
	for _, want := range []string{approved + "  allowed earlier this session\n", flagged} {
		if !strings.Contains(before, want) {
			t.Errorf("/grants after a yes missing %q:\n%s", want, before)
		}
	}
	if strings.Contains(before, cleared) {
		t.Errorf("/grants shows the cleared line before any clear:\n%s", before)
	}

	slash(t, sess, "/grants clear")
	after := slash(t, sess, "/grants")
	for _, want := range []string{cleared, approved + "  not allowed (cleared)\n", flagged} {
		if !strings.Contains(after, want) {
			t.Errorf("/grants after clear missing %q:\n%s", want, after)
		}
	}
	// Why the cleared line exists: nothing binds until the next admission,
	// not even the servers the listing still calls allowed.
	for _, b := range [][2]string{{"agent", "llamacpp"}, {"summarize", "flagged"}, {"agent", "approved"}} {
		if _, err := adm.gate.Bind(context.Background(), b[0], b[1]); !errors.Is(err, provider.ErrDestinationDenied) {
			t.Errorf("Bind(%s, %s) after /grants clear = %v, want ErrDestinationDenied", b[0], b[1], err)
		}
	}
}

// Startup with every remote covered by -allow-destination asks nothing, even
// with a prompt bound, and the rows say which flag admitted them.
func TestStartupFlagsOnlyAsksNothing(t *testing.T) {
	p := &fakePrompt{answer: false}
	edges := []provider.DestinationEdge{
		{Purpose: "agent", Destination: admDest(t, "llamacpp", "http://127.0.0.1:8090")},
		{Purpose: "summarize", Destination: admDest(t, "flagged", "https://flagged.example.com")},
	}
	adm, out := newTestAdmission(t, edges, []string{"flagged/https://flagged.example.com"}, true, p)
	if err := adm.ensure(context.Background()); err != nil {
		t.Fatalf("flag-covered startup: %v", err)
	}
	if p.calls != 0 {
		t.Errorf("flag-covered startup asked %d questions, want none", p.calls)
	}
	got := out.String()
	if !strings.Contains(got, "\n  flagged   https://flagged.example.com  allowed by -allow-destination\n") {
		t.Errorf("flagged row missing its state:\n%s", got)
	}
	for _, unwanted := range []string{"needs your OK", "Send data to"} {
		if strings.Contains(got, unwanted) {
			t.Errorf("flag-covered startup shows %q:\n%s", unwanted, got)
		}
	}
}

// admCountedDest serves one counted backend and returns the destination that
// names it. Every httptest listener is loopback, so a counted destination is
// always LOCAL; the remotes below are unreachable literals, which is what
// makes consent — not connectivity — the thing under test.
func admCountedDest(t *testing.T, prov string) (provider.Destination, *atomic.Int64) {
	t.Helper()
	reqs := &atomic.Int64{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		reqs.Add(1)
		w.WriteHeader(http.StatusNoContent)
	}))
	t.Cleanup(srv.Close)
	return admDest(t, prov, srv.URL), reqs
}

// admGuardedGet issues one request to dest through a guarded client using
// ctx. The guard denies before a byte leaves, so the server's counter tells
// "denied" apart from "served".
func admGuardedGet(ctx context.Context, t *testing.T, gate *provider.DestinationGate, dest provider.Destination) error {
	t.Helper()
	hc, err := provider.GuardHTTPClient(gate, dest, nil)
	if err != nil {
		t.Fatal(err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, dest.BaseURL(), nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := hc.Do(req)
	if err != nil {
		return err
	}
	_ = resp.Body.Close()
	return nil
}

// M2: a candidate that reaches a NEW remote destination takes exactly one
// consent decision and one publication, reports the new grant, and — because
// the publication is additive — leaves a capability bound before it alive.
func TestAdmissionExtendAdmitsNewRemoteWithOneConsent(t *testing.T) {
	base, baseReqs := admCountedDest(t, "llamacpp")
	edges := []provider.DestinationEdge{
		{Purpose: "agent", Destination: base},
		{Purpose: provider.DestinationPurposeModelRefresh, Destination: base},
	}
	p := &fakePrompt{answer: true}
	adm, out := newTestAdmission(t, edges, nil, true, p)
	if err := adm.ensure(context.Background()); err != nil {
		t.Fatal(err)
	}
	if p.calls != 0 {
		t.Fatalf("local-only startup prompted %d times, want 0", p.calls)
	}
	startupRender := out.Len()
	inflight, err := adm.gate.Bind(context.Background(), "agent", "llamacpp")
	if err != nil {
		t.Fatal(err)
	}

	remote := admDest(t, "cloud", "https://cloud.example.com")
	got, err := adm.extend(context.Background(), []provider.DestinationEdge{
		{Purpose: "agent", Destination: remote, IsFallback: true},
		{Purpose: provider.DestinationPurposeModelRefresh, Destination: remote},
	})
	if err != nil {
		t.Fatalf("extend with a new remote = %v, want nil", err)
	}
	if !got {
		t.Error("extend reported no new grant for a newly consented remote")
	}
	if p.calls != 1 {
		t.Errorf("extend consulted the prompt %d times, want exactly 1 (one decision for the complete proposal)", p.calls)
	}

	// The question names the remotes a yes admits, so the surface extend
	// wrote must be the PROPOSED manifest: approving a grant for a
	// destination the user was never shown is consent to nothing.
	proposed := out.String()[startupRender:]
	for _, want := range []string{"cloud", "https://cloud.example.com", "\nRemote\n", "chat (fallback)", "model list"} {
		if !strings.Contains(proposed, want) {
			t.Errorf("consent surface written by extend missing %q:\n%s", want, proposed)
		}
	}

	// Additive publication: the capability bound BEFORE the switch still
	// authorizes, so an in-flight request is not killed by a model switch.
	if err := admGuardedGet(inflight, t, adm.gate, base); err != nil {
		t.Fatalf("capability bound before extend stopped authorizing: %v", err)
	}
	if n := baseReqs.Load(); n != 1 {
		t.Errorf("pre-extend capability served %d requests, want 1", n)
	}
	if _, err := adm.gate.Bind(context.Background(), "agent", "cloud"); err != nil {
		t.Errorf("candidate edge not admitted: %v", err)
	}
	if _, err := adm.gate.Bind(context.Background(), provider.DestinationPurposeModelRefresh, "llamacpp"); err != nil {
		t.Errorf("retained edge lost by extend: %v", err)
	}
	if !adm.granted.Permits(remote) {
		t.Error("granted policy does not record the newly approved remote")
	}
	if adm.granted.Permits(admDest(t, "elsewhere", "https://elsewhere.example.com")) {
		t.Error("granted policy permits an unlisted remote; approval must be the exact set")
	}
}

// M2: the outcome is false whenever the COMPLETE proposal needs no new or
// renewed remote permission — existing grants, local destinations, an exact
// flag the startup manifest never used, and purpose-only additions. Each row
// still publishes the candidate edges.
func TestAdmissionExtendWithoutNewRemoteConsent(t *testing.T) {
	remote := admDest(t, "opencode", "https://opencode.ai/zen/go")
	unused := admDest(t, "sidekick", "https://sidekick.example.com")
	sidecar := admDest(t, "sidecar", "http://127.0.0.1:8099")
	tests := []struct {
		name  string
		allow []string
		cand  []provider.DestinationEdge
		// cancelled proposals never reach a consent question, so the
		// pre-publication recheck is the ONLY thing standing between a
		// cancelled switch and a published generation.
		cancelled bool
	}{
		{
			name: "purpose-only addition to a granted destination",
			cand: []provider.DestinationEdge{{Purpose: "chat", Destination: remote}},
		},
		{
			name:      "cancelled before publication",
			cand:      []provider.DestinationEdge{{Purpose: "chat", Destination: sidecar}},
			cancelled: true,
		},
		{
			name: "local candidate",
			cand: []provider.DestinationEdge{{Purpose: "chat", Destination: sidecar}},
		},
		{
			name:  "exact flag the startup manifest never used",
			allow: []string{"sidekick/https://sidekick.example.com"},
			cand:  []provider.DestinationEdge{{Purpose: "chat", Destination: unused}},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			p := &fakePrompt{answer: true}
			adm, _ := newTestAdmission(t, admEdges(t), tt.allow, true, p)
			if err := adm.ensure(context.Background()); err != nil {
				t.Fatal(err)
			}
			if p.calls != 1 {
				t.Fatalf("startup admission prompted %d times, want 1", p.calls)
			}
			wantManifest := adm.manifest

			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			if tt.cancelled {
				cancel()
			}
			got, err := adm.extend(ctx, tt.cand)
			if got {
				t.Error("extend reported a new grant for a proposal the baseline already permits")
			}
			if tt.cancelled {
				if !errors.Is(err, context.Canceled) {
					t.Fatalf("extend on a cancelled context = %v, want context.Canceled", err)
				}
				if adm.manifest != wantManifest {
					t.Error("cancelled extend replaced the stored manifest")
				}
				for _, e := range tt.cand {
					if _, err := adm.gate.Bind(context.Background(), e.Purpose, e.Destination.Provider()); !errors.Is(err, provider.ErrDestinationDenied) {
						t.Errorf("cancelled extend admitted candidate edge %q -> %s: %v", e.Purpose, e.Destination, err)
					}
				}
				return
			}
			if err != nil {
				t.Fatalf("extend = %v, want nil", err)
			}
			if p.calls != 1 {
				t.Errorf("extend asked for consent again (%d prompts total), want the startup decision only", p.calls)
			}
			for _, e := range tt.cand {
				if _, err := adm.gate.Bind(context.Background(), e.Purpose, e.Destination.Provider()); err != nil {
					t.Errorf("candidate edge %q -> %s not admitted: %v", e.Purpose, e.Destination, err)
				}
			}
		})
	}
}

// M2: denial, a prompt failure, a malformed proposal, and the noninteractive
// path all return (false, err) and leave BOTH the gate and the bookkeeping
// exactly as they were.
func TestAdmissionExtendFailuresChangeNothing(t *testing.T) {
	remote := admDest(t, "cloud", "https://cloud.example.com")
	newEdge := provider.DestinationEdge{Purpose: "chat", Destination: remote}
	tests := []struct {
		name        string
		interactive bool
		prompt      *fakePrompt
		cand        []provider.DestinationEdge
		wantPrompts int
		wantDenied  bool
	}{
		{
			name:        "declined",
			interactive: true,
			prompt:      &fakePrompt{answer: false},
			cand:        []provider.DestinationEdge{newEdge},
			wantPrompts: 1,
			wantDenied:  true,
		},
		{
			name:        "prompt error",
			interactive: true,
			prompt:      &fakePrompt{answer: true, err: errors.New("interrupted")},
			cand:        []provider.DestinationEdge{newEdge},
			wantPrompts: 1,
		},
		{
			name:        "noninteractive",
			interactive: false,
			prompt:      &fakePrompt{answer: true},
			cand:        []provider.DestinationEdge{newEdge},
			wantDenied:  true,
		},
		{
			name:        "malformed proposal retargets a frozen provider",
			interactive: true,
			prompt:      &fakePrompt{answer: true},
			cand: []provider.DestinationEdge{
				{Purpose: "chat", Destination: admDest(t, "opencode", "https://elsewhere.example.com")},
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			startup := &fakePrompt{answer: true}
			adm, _ := newTestAdmission(t, admEdges(t), nil, true, startup)
			if err := adm.ensure(context.Background()); err != nil {
				t.Fatal(err)
			}
			wantManifest, wantGranted := adm.manifest, adm.granted
			adm.setPrompt(tt.prompt.ask)
			adm.interactive = tt.interactive

			got, err := adm.extend(context.Background(), tt.cand)
			if err == nil {
				t.Fatal("extend succeeded, want an error")
			}
			if got {
				t.Error("failed extend reported a new grant")
			}
			if tt.wantDenied && !errors.Is(err, provider.ErrDestinationDenied) {
				t.Errorf("extend error = %v, want ErrDestinationDenied", err)
			}
			if tt.prompt.calls != tt.wantPrompts {
				t.Errorf("extend consulted the prompt %d times, want %d", tt.prompt.calls, tt.wantPrompts)
			}
			if adm.manifest != wantManifest {
				t.Error("failed extend replaced the stored manifest")
			}
			if !adm.admitted {
				t.Error("failed extend cleared the admitted flag")
			}
			if adm.granted.Permits(remote) != wantGranted.Permits(remote) {
				t.Error("failed extend changed the granted policy")
			}
			if _, err := adm.gate.Bind(context.Background(), "chat", remote.Provider()); !errors.Is(err, provider.ErrDestinationDenied) {
				t.Errorf("candidate edge bindable after a failed extend: %v", err)
			}
			if _, err := adm.gate.Bind(context.Background(), "agent", "opencode"); err != nil {
				t.Errorf("failed extend revoked the standing generation: %v", err)
			}
		})
	}
}

// The noninteractive diagnostic keeps ensure's shape: the destination, a
// purpose that reaches it, and the exact flag that would cover it.
func TestAdmissionExtendNoninteractiveNamesTheFlag(t *testing.T) {
	startup := &fakePrompt{answer: true}
	adm, _ := newTestAdmission(t, admEdges(t), nil, true, startup)
	if err := adm.ensure(context.Background()); err != nil {
		t.Fatal(err)
	}
	p := &fakePrompt{answer: true} // must not be consulted
	adm.setPrompt(p.ask)
	adm.interactive = false

	remote := admDest(t, "cloud", "https://cloud.example.com")
	_, err := adm.extend(context.Background(), []provider.DestinationEdge{{Purpose: "chat", Destination: remote}})
	if !errors.Is(err, provider.ErrDestinationDenied) {
		t.Fatalf("noninteractive extend = %v, want ErrDestinationDenied", err)
	}
	for _, want := range []string{
		"cloud", "https://cloud.example.com", "chat",
		"-allow-destination", "cloud/https://cloud.example.com",
	} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("diagnostic missing %q: %v", want, err)
		}
	}
	if p.calls != 0 {
		t.Errorf("noninteractive extend read %d consent answers, want 0", p.calls)
	}
}

// A proposal the installed generation already carries publishes nothing and
// says nothing: no re-render, no second consent question.
func TestAdmissionExtendAlreadyAdmittedIsSilent(t *testing.T) {
	p := &fakePrompt{answer: true}
	adm, out := newTestAdmission(t, admEdges(t), nil, true, p)
	if err := adm.ensure(context.Background()); err != nil {
		t.Fatal(err)
	}
	rendered := out.Len()
	wantManifest := adm.manifest

	got, err := adm.extend(context.Background(), []provider.DestinationEdge{
		{Purpose: "summarize", Destination: admDest(t, "opencode", "https://opencode.ai/zen/go")},
	})
	if err != nil || got {
		t.Fatalf("extend of an already admitted proposal = (%v, %v), want (false, nil)", got, err)
	}
	if p.calls != 1 {
		t.Errorf("extend consulted the prompt %d times, want the startup decision only", p.calls)
	}
	if out.Len() != rendered {
		t.Errorf("extend re-rendered an unchanged manifest:\n%s", out.String()[rendered:])
	}
	if adm.manifest != wantManifest {
		t.Error("extend republished an unchanged manifest")
	}
}

// The consent discipline is shared: a reader that answers yes on a cancelled
// context has consented to nothing in ensure either, so the startup
// admission installs nothing. Fail-closed, and the same rule extend applies.
func TestAdmissionEnsureCancelledAfterYesInstallsNothing(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	p := &fakePrompt{answer: true, before: func(context.Context) { cancel() }}
	adm, _ := newTestAdmission(t, admEdges(t), nil, true, p)

	if err := adm.ensure(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("ensure cancelled while answering = %v, want context.Canceled", err)
	}
	if adm.admitted {
		t.Error("cancelled ensure marked the session admitted")
	}
	if adm.granted.Permits(admDest(t, "opencode", "https://opencode.ai/zen/go")) {
		t.Error("cancelled ensure recorded a grant it never published")
	}
	for _, e := range admEdges(t) {
		if _, err := adm.gate.Bind(context.Background(), e.Purpose, e.Destination.Provider()); !errors.Is(err, provider.ErrDestinationDenied) {
			t.Errorf("edge %q -> %s admitted by a cancelled ensure: %v", e.Purpose, e.Destination, err)
		}
	}
}

// M2: cancellation observed at the final pre-publication check installs
// nothing, even when the reader answered yes. A prompt that returns yes on a
// cancelled context is exactly the Ctrl-C-then-newline shape.
func TestAdmissionExtendCancelledAfterYesInstallsNothing(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	startup := &fakePrompt{answer: true}
	adm, _ := newTestAdmission(t, admEdges(t), nil, true, startup)
	if err := adm.ensure(ctx); err != nil {
		t.Fatal(err)
	}
	wantManifest := adm.manifest
	p := &fakePrompt{answer: true, before: func(context.Context) { cancel() }}
	adm.setPrompt(p.ask)

	remote := admDest(t, "cloud", "https://cloud.example.com")
	got, err := adm.extend(ctx, []provider.DestinationEdge{{Purpose: "chat", Destination: remote}})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("extend cancelled while answering = %v, want context.Canceled", err)
	}
	if got {
		t.Error("cancelled extend reported a new grant")
	}
	if adm.manifest != wantManifest {
		t.Error("cancelled extend replaced the stored manifest")
	}
	if adm.granted.Permits(remote) {
		t.Error("cancelled extend recorded the grant it never published")
	}
	if _, err := adm.gate.Bind(context.Background(), "chat", "cloud"); !errors.Is(err, provider.ErrDestinationDenied) {
		t.Errorf("cancelled extend admitted the candidate edge: %v", err)
	}
	if _, err := adm.gate.Bind(context.Background(), "agent", "opencode"); err != nil {
		t.Errorf("cancelled extend disturbed the standing generation: %v", err)
	}
}

// M2: a publication that loses to a generation change made while consent was
// being collected fails — with no retry, and without resurrecting the state
// the concurrent writer left behind.
func TestAdmissionExtendLostPublicationKeepsTheWinner(t *testing.T) {
	rogue := admDest(t, "rogue", "http://127.0.0.1:8098")

	tests := []struct {
		name  string
		under func(adm *destinationAdmission)
		check func(t *testing.T, adm *destinationAdmission)
	}{
		{
			name:  "gate cleared while the question was open",
			under: func(adm *destinationAdmission) { adm.gate.Clear() },
			check: func(t *testing.T, adm *destinationAdmission) {
				if _, err := adm.gate.Bind(context.Background(), "agent", "opencode"); !errors.Is(err, provider.ErrDestinationDenied) {
					t.Errorf("lost extend resurrected the revoked generation: %v", err)
				}
			},
		},
		{
			name: "competing generation installed while the question was open",
			under: func(adm *destinationAdmission) {
				m, err := provider.NewDestinationManifest(provider.DestinationEdge{Purpose: "rogue", Destination: rogue})
				if err != nil {
					panic(err)
				}
				var loopbackOnly provider.DestinationPolicy
				if err := adm.gate.Install(loopbackOnly, m); err != nil {
					panic(err)
				}
			},
			check: func(t *testing.T, adm *destinationAdmission) {
				if _, err := adm.gate.Bind(context.Background(), "rogue", "rogue"); err != nil {
					t.Errorf("lost extend overwrote the winning generation: %v", err)
				}
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			startup := &fakePrompt{answer: true}
			adm, _ := newTestAdmission(t, admEdges(t), nil, true, startup)
			if err := adm.ensure(context.Background()); err != nil {
				t.Fatal(err)
			}
			wantManifest := adm.manifest
			p := &fakePrompt{answer: true, before: func(context.Context) { tt.under(adm) }}
			adm.setPrompt(p.ask)

			remote := admDest(t, "cloud", "https://cloud.example.com")
			got, err := adm.extend(context.Background(), []provider.DestinationEdge{{Purpose: "chat", Destination: remote}})
			if err == nil {
				t.Fatal("extend published over a concurrent generation change")
			}
			if got {
				t.Error("lost extend reported a new grant")
			}
			if p.calls != 1 {
				t.Errorf("extend consulted the prompt %d times, want 1 (no retry with the same consent)", p.calls)
			}
			if adm.manifest != wantManifest {
				t.Error("lost extend replaced the stored manifest")
			}
			if _, err := adm.gate.Bind(context.Background(), "chat", "cloud"); !errors.Is(err, provider.ErrDestinationDenied) {
				t.Errorf("lost extend admitted the candidate edge: %v", err)
			}
			tt.check(t, adm)
		})
	}
}

// M2 after /grants clear: the retained edges are still known but no longer
// authorized, so ONE decision covers the complete old-plus-candidate
// proposal. The stale granted policy is never the baseline — a remote it
// still names must be asked for again, and re-approving it is a new grant
// even for a purely LOCAL candidate.
func TestAdmissionExtendAfterRevoke(t *testing.T) {
	sidecar := admDest(t, "sidecar", "http://127.0.0.1:8099")
	localCandidate := []provider.DestinationEdge{{Purpose: "chat", Destination: sidecar}}

	t.Run("approved renews the retained remote in one decision", func(t *testing.T) {
		p := &fakePrompt{answer: true}
		adm, out := newTestAdmission(t, admEdges(t), nil, true, p)
		if err := adm.ensure(context.Background()); err != nil {
			t.Fatal(err)
		}
		adm.revoke()

		got, err := adm.extend(context.Background(), localCandidate)
		if err != nil {
			t.Fatalf("extend after revoke = %v, want nil", err)
		}
		if !got {
			t.Error("extend reported no new grant although the retained remote needed renewed consent")
		}
		if p.calls != 2 {
			t.Errorf("prompt consulted %d times across startup and re-admission, want 2 (one decision each)", p.calls)
		}
		if n := strings.Count(out.String(), "\u2500\u2500 model servers"); n != 2 {
			t.Errorf("manifest rendered %d times, want 2 (one per publication, not one per stage):\n%s", n, out.String())
		}
		for _, e := range append(admEdges(t), localCandidate...) {
			if _, err := adm.gate.Bind(context.Background(), e.Purpose, e.Destination.Provider()); err != nil {
				t.Errorf("edge %q -> %s not admitted by the re-admission: %v", e.Purpose, e.Destination, err)
			}
		}
	})

	t.Run("refused proposals leave the gate revoked", func(t *testing.T) {
		refusals := []struct {
			name   string
			prompt func(adm *destinationAdmission, cancel context.CancelFunc) *fakePrompt
			want   error
		}{
			{
				name:   "declined",
				prompt: func(*destinationAdmission, context.CancelFunc) *fakePrompt { return &fakePrompt{answer: false} },
				want:   provider.ErrDestinationDenied,
			},
			{
				name: "cancelled while answering",
				prompt: func(_ *destinationAdmission, cancel context.CancelFunc) *fakePrompt {
					return &fakePrompt{answer: true, before: func(context.Context) { cancel() }}
				},
				want: context.Canceled,
			},
		}
		for _, tt := range refusals {
			t.Run(tt.name, func(t *testing.T) {
				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()
				startup := &fakePrompt{answer: true}
				adm, _ := newTestAdmission(t, admEdges(t), nil, true, startup)
				if err := adm.ensure(ctx); err != nil {
					t.Fatal(err)
				}
				adm.revoke()
				wantManifest := adm.manifest
				adm.setPrompt(tt.prompt(adm, cancel).ask)

				got, err := adm.extend(ctx, localCandidate)
				if !errors.Is(err, tt.want) {
					t.Fatalf("extend after revoke = %v, want %v", err, tt.want)
				}
				if got {
					t.Error("refused extend reported a new grant")
				}
				if adm.admitted {
					t.Error("refused extend marked the session admitted")
				}
				if adm.manifest != wantManifest {
					t.Error("refused extend replaced the stored manifest")
				}
				for _, e := range append(admEdges(t), localCandidate...) {
					if _, err := adm.gate.Bind(context.Background(), e.Purpose, e.Destination.Provider()); !errors.Is(err, provider.ErrDestinationDenied) {
						t.Errorf("edge %q -> %s authorized after a refused re-admission: %v", e.Purpose, e.Destination, err)
					}
				}
			})
		}
	})

	t.Run("flags-only baseline re-admits without a prompt", func(t *testing.T) {
		p := &fakePrompt{answer: false} // must not be consulted
		adm, _ := newTestAdmission(t, admEdges(t),
			[]string{"opencode/https://opencode.ai/zen/go"}, true, p)
		if err := adm.ensure(context.Background()); err != nil {
			t.Fatal(err)
		}
		adm.revoke()

		got, err := adm.extend(context.Background(), localCandidate)
		if err != nil {
			t.Fatalf("flag-covered re-admission = %v, want nil", err)
		}
		if got {
			t.Error("flag-covered re-admission reported a new grant")
		}
		if p.calls != 0 {
			t.Errorf("flag-covered re-admission consulted the prompt %d times, want 0", p.calls)
		}
		if _, err := adm.gate.Bind(context.Background(), "summarize", "opencode"); err != nil {
			t.Errorf("flag-covered remote not re-admitted: %v", err)
		}
	})
}

// M2: no request may precede admission. Through the whole consent question
// the candidate destination is unreachable and has received nothing; only
// after publication does a guarded client get through.
func TestAdmissionExtendSendsNothingBeforeApproval(t *testing.T) {
	base, _ := admCountedDest(t, "llamacpp")
	candidate, candidateReqs := admCountedDest(t, "sidecar")
	remote := admDest(t, "cloud", "https://cloud.example.com")

	p := &fakePrompt{answer: true}
	adm, _ := newTestAdmission(t, []provider.DestinationEdge{{Purpose: "agent", Destination: base}}, nil, true, p)
	p.before = func(ctx context.Context) {
		if _, err := adm.gate.Bind(ctx, "chat", "sidecar"); !errors.Is(err, provider.ErrDestinationDenied) {
			t.Errorf("candidate edge bindable before consent: %v", err)
		}
		if err := admGuardedGet(ctx, t, adm.gate, candidate); !errors.Is(err, provider.ErrDestinationDenied) {
			t.Errorf("guarded request to an unadmitted candidate = %v, want a destination denial", err)
		}
		if n := candidateReqs.Load(); n != 0 {
			t.Errorf("candidate destination served %d requests before approval, want 0", n)
		}
	}
	if err := adm.ensure(context.Background()); err != nil {
		t.Fatal(err)
	}

	got, err := adm.extend(context.Background(), []provider.DestinationEdge{
		{Purpose: "chat", Destination: candidate},
		{Purpose: "chat", Destination: remote, IsFallback: true},
	})
	if err != nil || !got {
		t.Fatalf("extend = (%v, %v), want (true, nil)", got, err)
	}
	if p.calls != 1 {
		t.Fatalf("prompt consulted %d times, want 1", p.calls)
	}
	bound, err := adm.gate.Bind(context.Background(), "chat", "sidecar")
	if err != nil {
		t.Fatalf("candidate edge not admitted: %v", err)
	}
	if err := admGuardedGet(bound, t, adm.gate, candidate); err != nil {
		t.Fatalf("admitted candidate request denied: %v", err)
	}
	if n := candidateReqs.Load(); n != 1 {
		t.Errorf("candidate destination served %d requests after approval, want 1", n)
	}
}

// D12 over the widened manifest: one /grants clear revokes everything the
// session admitted, candidate edges included.
func TestAdmissionRevokeAfterExtendRevokesEveryEdge(t *testing.T) {
	p := &fakePrompt{answer: true}
	adm, _ := newTestAdmission(t, admEdges(t), nil, true, p)
	if err := adm.ensure(context.Background()); err != nil {
		t.Fatal(err)
	}
	if _, err := adm.extend(context.Background(), []provider.DestinationEdge{
		{Purpose: "chat", Destination: admDest(t, "cloud", "https://cloud.example.com")},
		{Purpose: "chat", Destination: admDest(t, "sidecar", "http://127.0.0.1:8099")},
	}); err != nil {
		t.Fatal(err)
	}

	adm.revoke()
	edges := adm.manifest.Edges()
	if len(edges) != 8 {
		t.Fatalf("widened manifest holds %d edges, want the 6 startup edges plus 2 candidates", len(edges))
	}
	for _, e := range edges {
		if _, err := adm.gate.Bind(context.Background(), e.Purpose, e.Destination.Provider()); !errors.Is(err, provider.ErrDestinationDenied) {
			t.Errorf("edge %q -> %s survived revoke: %v", e.Purpose, e.Destination, err)
		}
	}
	if adm.admitted {
		t.Error("revoke left the session marked admitted")
	}
}

// The admission mutex serializes extend against revoke: revoke cannot land
// between the publication and the bookkeeping that records it, so the two
// always agree afterwards. Barriers, not sleeps.
func TestAdmissionExtendSerializesWithRevoke(t *testing.T) {
	startup := &fakePrompt{answer: true}
	adm, _ := newTestAdmission(t, admEdges(t), nil, true, startup)
	if err := adm.ensure(context.Background()); err != nil {
		t.Fatal(err)
	}

	entered, release := make(chan struct{}), make(chan struct{})
	p := &fakePrompt{answer: true, before: func(context.Context) {
		close(entered)
		<-release
	}}
	adm.setPrompt(p.ask)

	type outcome struct {
		granted bool
		err     error
	}
	extended := make(chan outcome, 1)
	go func() {
		granted, err := adm.extend(context.Background(), []provider.DestinationEdge{
			{Purpose: "chat", Destination: admDest(t, "cloud", "https://cloud.example.com")},
		})
		extended <- outcome{granted: granted, err: err}
	}()

	<-entered // extend holds the mutex, mid-decision
	revoked := make(chan struct{})
	go func() {
		adm.revoke()
		close(revoked)
	}()
	close(release)

	res := <-extended
	<-revoked
	if res.err != nil || !res.granted {
		t.Fatalf("extend = (%v, %v), want (true, nil)", res.granted, res.err)
	}
	if adm.admitted {
		t.Error("bookkeeping says admitted while revoke cleared the gate")
	}
	for _, e := range adm.manifest.Edges() {
		if _, err := adm.gate.Bind(context.Background(), e.Purpose, e.Destination.Provider()); !errors.Is(err, provider.ErrDestinationDenied) {
			t.Errorf("edge %q -> %s authorized after revoke: %v", e.Purpose, e.Destination, err)
		}
	}
}

const keySourceCanary = "CANARY-776-5e1c0a9d7b3f2468"

// loadKeySourceConfig loads a config with the given providers object body,
// with the canary behind $CANARY_VAR and a second variable behind $OTHER_VAR.
func loadKeySourceConfig(t *testing.T, providers string) *config.Config {
	t.Helper()
	t.Setenv("CANARY_VAR", keySourceCanary)
	t.Setenv("OTHER_VAR", keySourceCanary+"-other")
	path := filepath.Join(t.TempDir(), "models.json")
	body := `{"providers": {` + providers + `}, "models": {"m": {"name": "m", "provider": "ref", "type": "dense", "context_window": 8192, "capabilities": ["chat"]}}, "defaults": {"agent": "m"}}`
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	return cfg
}

func TestKeySourceLines(t *testing.T) {
	cfg := loadKeySourceConfig(t, `
		"ref":  {"base_url": "https://one.example.com", "api_format": "openai-compat", "api_key": "${CANARY_VAR}"},
		"two":  {"base_url": "https://two.example.com", "api_format": "openai-compat", "api_key": "${CANARY_VAR}${OTHER_VAR}"},
		"lit":  {"base_url": "http://127.0.0.1:1", "api_format": "openai-compat", "api_key": "plain-literal"},
		"none": {"base_url": "http://127.0.0.1:2", "api_format": "openai-compat"}`)
	got := keySourceLines(cfg)
	want := map[string]string{
		"ref": "sends api_key from $CANARY_VAR",
		"two": "sends api_key from $CANARY_VAR, $OTHER_VAR",
		"lit": "sends a literal api_key",
	}
	if len(got) != len(want) {
		t.Errorf("keySourceLines = %v, want %v", got, want)
	}
	for k, w := range want {
		if got[k] != w {
			t.Errorf("keySourceLines[%q] = %q, want %q", k, got[k], w)
		}
	}
	for k, v := range got {
		if strings.Contains(v, keySourceCanary) || strings.Contains(v, "plain-literal") {
			t.Errorf("line for %q carries a secret value: %q", k, v)
		}
	}
	if got := keySourceLines(nil); got != nil {
		t.Errorf("keySourceLines(nil) = %v, want nil", got)
	}
}

func TestDestinationAdmissionQuietCovered(t *testing.T) {
	t.Run("covered local manifest stays silent when QuietCovered is set", func(t *testing.T) {
		var out strings.Builder
		local := admDest(t, "llamacpp", "http://127.0.0.1:8090")
		gate := provider.NewDestinationGate()
		adm, err := newDestinationAdmission(destinationAdmissionConfig{
			Gate:         gate,
			Edges:        []provider.DestinationEdge{{Purpose: "agent", Destination: local}},
			Interactive:  true,
			Out:          &out,
			QuietCovered: true,
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := adm.ensure(context.Background()); err != nil {
			t.Fatalf("ensure: %v", err)
		}
		if out.Len() != 0 {
			t.Errorf("QuietCovered emitted routine covered manifest:\n%s", out.String())
		}
		if _, err := gate.Bind(context.Background(), "agent", "llamacpp"); err != nil {
			t.Errorf("gate was not installed: %v", err)
		}
	})

	t.Run("covered allowlisted remote stays silent when QuietCovered is set", func(t *testing.T) {
		var out strings.Builder
		adm, err := newDestinationAdmission(destinationAdmissionConfig{
			Gate:         provider.NewDestinationGate(),
			Edges:        admEdges(t),
			AllowFlags:   []string{"opencode/https://opencode.ai/zen/go"},
			Interactive:  true,
			Out:          &out,
			QuietCovered: true,
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := adm.ensure(context.Background()); err != nil {
			t.Fatalf("ensure: %v", err)
		}
		if out.Len() != 0 {
			t.Errorf("QuietCovered emitted routine allowlisted manifest:\n%s", out.String())
		}
	})

	t.Run("uncovered remote still renders full manifest before prompt and fails closed on write error", func(t *testing.T) {
		var out strings.Builder
		p := &fakePrompt{answer: true}
		adm, err := newDestinationAdmission(destinationAdmissionConfig{
			Gate:         provider.NewDestinationGate(),
			Edges:        admEdges(t),
			Interactive:  true,
			PromptYN:     p.ask,
			Out:          &out,
			QuietCovered: true,
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := adm.ensure(context.Background()); err != nil {
			t.Fatalf("ensure: %v", err)
		}
		if p.calls != 1 {
			t.Fatalf("prompt calls = %d, want 1", p.calls)
		}
		if !strings.Contains(out.String(), "── model servers") || !strings.Contains(out.String(), "opencode") || !strings.Contains(out.String(), "needs your OK") {
			t.Errorf("uncovered remote missing full pre-consent disclosure:\n%s", out.String())
		}

		// Fail-closed when manifest write fails for an uncovered remote.
		pFail := &fakePrompt{answer: true}
		admFail, err := newDestinationAdmission(destinationAdmissionConfig{
			Gate:         provider.NewDestinationGate(),
			Edges:        admEdges(t),
			Interactive:  true,
			PromptYN:     pFail.ask,
			Out:          failWriter{},
			QuietCovered: true,
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := admFail.ensure(context.Background()); !errors.Is(err, errConsentNotShown) {
			t.Fatalf("ensure with failing writer = %v, want errConsentNotShown", err)
		}
		if pFail.calls != 0 {
			t.Errorf("prompt called %d times after manifest write failure, want 0", pFail.calls)
		}
	})

	t.Run("TOFU-remembered remote stays silent when QuietCovered is set", func(t *testing.T) {
		ctx := context.Background()
		dataDir := t.TempDir()
		root := t.TempDir()
		store, err := newDestinationTrustStore(func(k string) string {
			if k == "XDG_DATA_HOME" {
				return dataDir
			}
			return ""
		}, root)
		if err != nil {
			t.Fatal(err)
		}
		remote := admDest(t, "opencode", "https://opencode.ai/zen/go")
		id := remoteGrantIdentity{apiFormat: "openai-compat", keyKind: "none"}
		origin := destinationTrustOrigin{Kind: "profile", ID: "curated/local"}
		rec, err := buildDestinationTrustRecord(remote, id, origin, []string{"agent", "summarize"}, time.Now())
		if err != nil {
			t.Fatal(err)
		}
		if err := store.Remember(ctx, rec); err != nil {
			t.Fatal(err)
		}
		var out strings.Builder
		p := &fakePrompt{answer: false}
		adm, err := newDestinationAdmission(destinationAdmissionConfig{
			Gate:             provider.NewDestinationGate(),
			Edges:            admEdges(t),
			Interactive:      true,
			PromptYN:         p.ask,
			Out:              &out,
			RemoteIdentities: map[string]remoteGrantIdentity{"opencode": id},
			TOFUEligible:     true,
			TOFUStore:        store,
			TOFUOrigin:       origin,
			QuietCovered:     true,
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := adm.ensure(ctx); err != nil {
			t.Fatalf("ensure: %v", err)
		}
		if p.calls != 0 {
			t.Errorf("prompt called %d times for TOFU-remembered remote, want 0", p.calls)
		}
		if out.Len() != 0 {
			t.Errorf("QuietCovered emitted routine TOFU-remembered manifest:\n%s", out.String())
		}
	})

	t.Run("replOut still renders covered manifest after startup even when QuietCovered is set", func(t *testing.T) {
		var startupOut, replOut strings.Builder
		local := admDest(t, "llamacpp", "http://127.0.0.1:8090")
		adm, err := newDestinationAdmission(destinationAdmissionConfig{
			Gate:         provider.NewDestinationGate(),
			Edges:        []provider.DestinationEdge{{Purpose: "agent", Destination: local}},
			Interactive:  true,
			Out:          &startupOut,
			QuietCovered: true,
		})
		if err != nil {
			t.Fatal(err)
		}
		adm.setReplOut(&replOut)
		if err := adm.ensure(context.Background()); err != nil {
			t.Fatalf("ensure: %v", err)
		}
		if !strings.Contains(replOut.String(), "── model servers") {
			t.Errorf("expected post-startup replOut ensure to render manifest:\n%s", replOut.String())
		}
	})
}
