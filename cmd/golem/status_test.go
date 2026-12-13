package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/kstruzzieri/go-llm/conversation"
	"github.com/kstruzzieri/go-llm/fingerprint"
	"github.com/kstruzzieri/go-llm/provider"
	"github.com/kstruzzieri/go-llm/recipe"
)

// /status (#857 spec section 12): the startup view redrawn on stdout from the
// session's current state, reading local state only.

const (
	statusHelpLine = "  /status        show destinations, guards, permissions and the model chain\n"
	hintText       = "/status shows destinations, guards, permissions and the model chain"
	qualifierText  = "at startup, the model chain at its last check, and recipe names now"
)

func statusOut(t *testing.T, sess *replSession) string {
	t.Helper()
	return slash(t, sess, "/status")
}

// statusBlock is the block of out whose first line starts with prefix; ""
// when there is none.
func statusBlock(out, prefix string) string {
	for _, b := range strings.Split(out, "\n\n") {
		if strings.HasPrefix(b, prefix) {
			return b
		}
	}
	return ""
}

// destBlock is the model-server rows of one provider: its head line and the
// indented lines under it.
func destBlock(servers, provider string) string {
	lines := strings.Split(servers, "\n")
	for i, l := range lines {
		if strings.HasPrefix(l, "  "+provider+" ") {
			j := i + 1
			for j < len(lines) && strings.HasPrefix(lines[j], "     ") {
				j++
			}
			return strings.Join(lines[i:j], "\n")
		}
	}
	return ""
}

// statusSegments splits a scripted REPL's stdout at its prompts: one segment
// per command, in order.
func statusSegments(stdout string) []string {
	parts := strings.Split(stdout, promptText)
	if len(parts) > 0 {
		parts = parts[1:]
	}
	return parts
}

// countingCaps counts every registry read a command makes.
type countingCaps struct {
	capChecker
	n *atomic.Int64
}

func (c countingCaps) Lookup(ctx context.Context, key provider.ModelKey) (*provider.ModelProfile, error) {
	c.n.Add(1)
	return c.capChecker.Lookup(ctx, key)
}

func (c countingCaps) LookupAny(ctx context.Context, model string) ([]*provider.ModelProfile, error) {
	c.n.Add(1)
	return c.capChecker.LookupAny(ctx, model)
}

func (c countingCaps) Recommend(ctx context.Context, opts provider.RecommendOpts) ([]*provider.ModelProfile, error) {
	c.n.Add(1)
	return c.capChecker.Recommend(ctx, opts)
}

// countingResolver counts every resolution through the resolver it wraps. It
// exposes ResolveToolCallEvidence, as the real registry does, so code that
// prefers the evidence method is counted rather than hidden from the test.
type countingResolver struct {
	toolCallResolver
	n *atomic.Int64
}

func (c countingResolver) ResolveToolCall(ctx context.Context, key provider.ModelKey) (fingerprint.CapProbeState, error) {
	c.n.Add(1)
	return c.toolCallResolver.ResolveToolCall(ctx, key)
}

func (c countingResolver) ResolveToolCallEvidence(ctx context.Context, key provider.ModelKey) (fingerprint.CapProbeState, provider.ToolCallEvidence, error) {
	c.n.Add(1)
	return resolveToolCall(ctx, c.toolCallResolver, key)
}

// resolveBothCounted is a positive control: each resolver method on resolver
// is called once and counted in n.
func resolveBothCounted(ctx context.Context, resolver toolCallResolver, key provider.ModelKey, n *atomic.Int64) error {
	before := n.Load()
	if _, err := resolver.ResolveToolCall(ctx, key); err != nil {
		return err
	}
	ev, ok := resolver.(toolCallEvidenceResolver)
	if !ok {
		return errors.New("control: the resolver hides ResolveToolCallEvidence")
	}
	if _, _, err := ev.ResolveToolCallEvidence(ctx, key); err != nil {
		return err
	}
	if got := n.Load() - before; got != 2 {
		return fmt.Errorf("control: %d of 2 resolver calls counted", got)
	}
	return nil
}

// countingSessionStore observes every operation on the real persistent store.
type countingSessionStore struct {
	store conversation.Store
	calls atomic.Int64
}

func (s *countingSessionStore) Load(ctx context.Context, id string) (*conversation.Conversation, error) {
	s.calls.Add(1)
	return s.store.Load(ctx, id)
}

func (s *countingSessionStore) Save(ctx context.Context, conv conversation.Conversation) (int64, error) {
	s.calls.Add(1)
	return s.store.Save(ctx, conv)
}

func (s *countingSessionStore) Delete(ctx context.Context, id string) error {
	s.calls.Add(1)
	return s.store.Delete(ctx, id)
}

func (s *countingSessionStore) List(ctx context.Context) ([]conversation.Summary, error) {
	s.calls.Add(1)
	return s.store.List(ctx)
}

func (s *countingSessionStore) Search(ctx context.Context, query string, opts conversation.SearchOptions) ([]conversation.SearchResult, error) {
	s.calls.Add(1)
	return s.store.Search(ctx, query, opts)
}

// liveREPL is golem's REPL run in process on a pipe, so a test can change
// files between commands. cmd sends one line and returns what it printed to
// stdout before the next prompt.
type liveREPL struct {
	t        *testing.T
	in       *os.File
	out, err *os.File
	done     chan struct{} // closed when run returns, runErr set
	runErr   error
	pos      int
}

func startLiveREPL(t *testing.T, hooks runHooks, args ...string) *liveREPL {
	t.Helper()
	pr, pw, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	_, out, errf := runTestFiles(t)
	if hooks.startAutoIndex == nil {
		hooks.startAutoIndex = func() func() { return func() {} }
	}
	r := &liveREPL{t: t, in: pw, out: out, err: errf, done: make(chan struct{})}
	go func() {
		defer close(r.done)
		r.runErr = run(args, pr, out, errf, hooks)
		_ = pr.Close()
	}()
	// Before runTestFiles closes the streams: EOF ends the REPL, then wait.
	t.Cleanup(func() { _ = pw.Close(); <-r.done })
	r.next()
	return r
}

// next waits for the next prompt and returns stdout since the last one.
func (r *liveREPL) next() string {
	r.t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for {
		b, _ := os.ReadFile(r.out.Name())
		s := string(b)
		if i := strings.Index(s[r.pos:], promptText); i >= 0 {
			seg := s[r.pos : r.pos+i]
			r.pos += i + len(promptText)
			return seg
		}
		select {
		case <-r.done:
			r.t.Fatalf("golem exited (%v) before its prompt\nstdout:\n%s\nstderr:\n%s", r.runErr, s, readRunTestFile(r.t, r.err))
		default:
		}
		if time.Now().After(deadline) {
			r.t.Fatalf("timed out waiting for the prompt\nstdout:\n%s", s)
		}
		time.Sleep(2 * time.Millisecond)
	}
}

func (r *liveREPL) cmd(line string) string {
	r.t.Helper()
	if _, err := r.in.WriteString(line + "\n"); err != nil {
		r.t.Fatal(err)
	}
	return r.next()
}

// close ends the REPL on EOF and returns its stderr.
func (r *liveREPL) close() string {
	r.t.Helper()
	_ = r.in.Close()
	<-r.done
	if r.runErr != nil {
		r.t.Fatalf("run = %v\nstderr:\n%s", r.runErr, readRunTestFile(r.t, r.err))
	}
	return readRunTestFile(r.t, r.err)
}

func TestHelpListsStatus(t *testing.T) {
	if !strings.Contains(golemHelp, statusHelpLine) {
		t.Fatalf("help lacks %q:\n%s", statusHelpLine, golemHelp)
	}
	// Its description starts in the same column as /help's.
	if strings.Index(statusHelpLine, "show") != strings.Index("  /help          show", "show") {
		t.Error("the /status entry is not aligned with its neighbors")
	}
}

func TestRecipeReservedIncludesStatus(t *testing.T) {
	if !slices.Contains(recipeReservedCommands, "/status") {
		t.Fatalf("recipeReservedCommands = %v, want /status", recipeReservedCommands)
	}
	dir := t.TempDir()
	r := reviewRecipe()
	r.Name = "status"
	writeRecipe(t, dir, "status.recipe.json", r)
	sess := &replSession{commandsDir: dir}
	loadRecipes(sess)
	got := sess.collisions
	if want := []recipeCollision{{"status", filepath.Join(dir, "status.recipe.json")}}; !reflect.DeepEqual(got, want) {
		t.Errorf("collisions = %+v, want %+v", got, want)
	}
}

// The hint is the startup view's last block in the REPL, after needs
// attention when there is one; headless runs never print it.
func TestHintPrintedAfterAttention(t *testing.T) {
	spacingEnv(t)
	m := newMock857(t, "agent-model")
	for _, tc := range []struct {
		name, cfg string
		before    string
	}{
		{"with problems", missingFallbackCfg(t, m.URL, "gone"), "attention"},
		{"clean", cfg857(t, prov857("local", m.URL), model857("agent", "agent-model", "local", full857), `"agent":"agent"`), "golem"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, stderr, err := runView(t, "", noHooks, viewArgs(tc.cfg, t.TempDir())...)
			if err != nil {
				t.Fatalf("run: %v\n%s", err, stderr)
			}
			blocks := strings.Split(stderr, "\n\n")
			at := slices.IndexFunc(blocks, func(b string) bool { return strings.TrimLeft(b, "\n") == hintText })
			if at < 1 || strings.Count(stderr, hintText) != 1 {
				t.Fatalf("no hint block, or more than one:\n%s", stderr)
			}
			if got := blockKind(blocks[at-1]); got != tc.before {
				t.Errorf("the block before the hint is %s, want %s:\n%s", got, tc.before, stderr)
			}
			// The color form is dim (TestRenderHint), uncolored here.
			if strings.Contains(stderr, "\x1b") {
				t.Errorf("ESC on a non-terminal stderr:\n%q", stderr)
			}
		})
	}
	t.Run("headless", func(t *testing.T) {
		_, stderr, err := runView(t, "", noHooks, viewArgs(missingFallbackCfg(t, m.URL, "gone"), t.TempDir(), "-p", "say done")...)
		if err != nil {
			t.Fatalf("run: %v\n%s", err, stderr)
		}
		if strings.Contains(stderr, "/status") {
			t.Errorf("a headless run printed the hint:\n%s", stderr)
		}
	})
}

func TestRenderHint(t *testing.T) {
	if got := renderHint(consoleStyle{false, 80}); got != hintText {
		t.Errorf("plain hint = %q", got)
	}
	if got := renderHint(consoleStyle{true, 80}); got != "\x1b[2m"+hintText+"\x1b[0m" {
		t.Errorf("color hint = %q, want it dim", got)
	}
	// At 40 columns it wraps at spaces, /status whole.
	got := sgrRE.ReplaceAllString(renderHint(consoleStyle{true, 40}), "")
	for _, l := range strings.Split(got, "\n") {
		if displayCols(l) > 40 {
			t.Errorf("hint line wider than 40: %q", l)
		}
	}
	if flat(got) != hintText || !strings.HasPrefix(got, "/status ") {
		t.Errorf("wrapped hint = %q", got)
	}
}

// Two calls give the same bytes: the golem section first, one blank line
// between blocks, none leading or trailing, and a needs-attention block with
// no rule subtitle and its dim qualifier first.
func TestStatusRepeatedBytes(t *testing.T) {
	fx := newModelSwitchFixture(t, "")
	fx.withSession(t, nil, func(t *testing.T, sess *replSession) {
		first, second := statusOut(t, sess), statusOut(t, sess)
		if first != second {
			t.Fatalf("two /status calls differ:\n%s\n----\n%s", first, second)
		}
		check := func(out string, want []string) {
			t.Helper()
			if !strings.HasPrefix(out, "── golem") || strings.Contains(out, "\n\n\n") || !strings.HasSuffix(out, "\n") || strings.HasSuffix(out, "\n\n") {
				t.Errorf("/status spacing:\n%q", out)
			}
			var kinds []string
			for _, b := range strings.Split(strings.TrimSuffix(out, "\n"), "\n\n") {
				kinds = append(kinds, blockKind(b))
			}
			if !slices.Equal(kinds, want) {
				t.Errorf("blocks = %v, want %v:\n%s", kinds, want, out)
			}
		}
		check(first, []string{"golem", "details", "servers"})
		sess.collisions = []recipeCollision{{"status", filepath.Join(fx.root, "status.recipe.json")}}
		out := statusOut(t, sess)
		check(out, []string{"golem", "details", "servers", "attention"})
		lines := strings.Split(statusBlock(out, "── 1 needs attention"), "\n")
		if len(lines) < 3 || !regexp.MustCompile(`^── 1 needs attention ─+$`).MatchString(lines[0]) || lines[1] != qualifierText || !strings.HasPrefix(lines[2], "1  recipe /status clashes") {
			t.Errorf("needs attention:\n%s", strings.Join(lines, "\n"))
		}
	})
}

// Review Focus 3: /status after /grants clear, with an uncovered remote and a
// never-checked model, asks nothing, probes and looks up nothing, queries no
// checkpoint or session store and sends no request. Each counter is exercised first.
func TestStatusMakesNoCalls(t *testing.T) {
	spacingEnv(t)
	var requests atomic.Int64
	server := mcServer{ids: []string{"agent-model"}}
	serveViewHTTP(t, func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		server.serve(w, r)
	})
	cfg := cfg857(t, prov857("local", "http://127.0.0.1")+","+prov857("cloud", "http://cloud.invalid"),
		model857("agent", "agent-model", "local", full857)+","+model857("cloudrole", "remote-model", "cloud", weak857), `"agent":"agent","summarize":"agent"`)
	fx := modelSwitchFixture{root: t.TempDir(), configPath: cfg}
	fx.withSessionOpts(t, false, []string{"-allow-write", "-no-cap-probe=false"}, func(t *testing.T, sess *replSession) {
		if sess.session == nil || sess.selection.resolver == nil {
			t.Fatalf("missing live dependencies: session=%t resolver=%t", sess.session != nil, sess.selection.resolver != nil)
		}
		var lookups, thinkLookups, resolutions, checkpoints atomic.Int64
		sess.selection.models = countingCaps{sess.selection.models, &lookups}
		sess.thinkModels = countingCaps{sess.thinkModels, &thinkLookups}
		sess.selection.resolver = countingResolver{sess.selection.resolver, &resolutions}
		if err := sess.session.record(t.Context(), "first turn", "done"); err != nil {
			t.Fatal(err)
		}
		store := &countingSessionStore{store: sess.session.store}
		sess.session.store = store
		checkpointQueryObserver = func(string) { checkpoints.Add(1) }
		t.Cleanup(func() { checkpointQueryObserver = nil })
		src := newCountingSource(sess, "yes\nno\n")

		// Exercise each installed dependency before measuring the redraw.
		requests.Store(0)
		if got := slash(t, sess, "/model set cloudrole"); !strings.Contains(got, destinationGrantRetainedNotice) {
			t.Fatalf("setup: the remote grant was not taken: %q", got)
		}
		slash(t, sess, "/grants clear")
		slash(t, sess, "/think high")
		if _, err := sess.session.switchTo(t.Context(), sess.session.id); err != nil {
			t.Fatalf("reload persistent session: %v", err)
		}
		if _, err := sess.journal.store.countState(t.Context(), checkpointUndoing); err != nil {
			t.Fatal(err)
		}
		key := provider.ModelKey{Provider: "local", Model: "agent-model"}
		if err := resolveBothCounted(t.Context(), sess.selection.resolver, key, &resolutions); err != nil {
			t.Fatal(err)
		}
		counters := map[string]*atomic.Int64{
			"provider request": &requests, "prompt": &src.answers, "registry read": &lookups,
			"think lookup": &thinkLookups, "capability resolution": &resolutions, "session-store access": &store.calls, "checkpoint query": &checkpoints,
		}
		for name, c := range counters {
			if c.Swap(0) == 0 {
				t.Fatalf("control missed %s", name)
			}
		}
		sess.undoPending = 2

		out := statusOut(t, sess)
		if !strings.Contains(out, "an interrupted undo exists (2 checkpoint(s)); /undo resumes it") {
			t.Errorf("the seeded undo count is not shown:\n%s", out)
		}
		if !strings.Contains(destBlock(statusBlock(out, "── model servers"), "cloud"), remoteNotAllowed.text()) {
			t.Errorf("the cleared remote is not listed as not allowed:\n%s", out)
		}
		for name, c := range counters {
			if n := c.Load(); n != 0 {
				t.Errorf("/status: %s count = %d, want zero", name, n)
			}
		}
	})
}

// Each value a command changes shows once, from its one source: thinking,
// the input ceiling (a safe fallback in needs attention only, another source
// in details only) and the shared-summarizer note against the new primary.
func TestStatusLiveValuesOnce(t *testing.T) {
	fx := newModelSwitchFixture(t, "")
	fx.patchConfig(t, `"weak": {"name": "weak-model", "provider": "primary", "type": "dense", "context_window": 32768,
      "capabilities": ["chat", "generate", "stream"]}`, `"weak": {"name": "weak-model", "provider": "primary", "type": "dense",
      "capabilities": ["chat", "generate", "stream", "tool_call"]}`)
	fx.patchConfig(t, `"think_mode": "none", "capabilities"`, `"think_mode": "none", "price": {"input": 1, "output": 2}, "capabilities"`)
	fx.patchConfig(t, `"summarize": "agent"}`, `"summarize": "swap"}`)
	const (
		fellBack = "the input ceiling defaulted to"
		shared   = "summarize uses the same model as chat (alt/alt-model)"
	)
	fx.withSession(t, nil, func(t *testing.T, sess *replSession) {
		once := func(out, what string) {
			t.Helper()
			if n := strings.Count(out, what); n != 1 {
				t.Errorf("%q shows %d times:\n%s", what, n, out)
			}
		}
		out := statusOut(t, sess)
		once(out, "think: default (model decides)")
		once(statusBlock(out, "── details"), "input ceiling: 30720 tokens (chain minimum)")

		slash(t, sess, "/think high")
		out = statusOut(t, sess)
		once(out, "think: high")

		if got := slash(t, sess, "/model set weak"); !strings.Contains(got, "no context_window for primary/weak-model; router will refuse goals") || strings.Contains(got, "safe fallback") {
			t.Fatalf("setup: /model set weak = %q, want a default-ceiling warning naming primary/weak-model", got)
		}
		out = statusOut(t, sess)
		once(attentionOf(out), fellBack)
		once(out, fellBack)
		if !strings.Contains(attentionOf(out), "primary/weak-model") {
			t.Errorf("the entry does not name the chain entry:\n%s", out)
		}
		if strings.Contains(out, "input ceiling:") {
			t.Errorf("a safe fallback is a details line:\n%s", out)
		}

		slash(t, sess, "/model set swap")
		out = statusOut(t, sess)
		once(statusBlock(out, "── details"), "input ceiling: 14336 tokens (chain minimum)")
		once(out, "input ceiling:")
		if strings.Contains(out, fellBack) {
			t.Errorf("the old safe fallback is still a problem:\n%s", out)
		}
		once(statusBlock(out, "── golem"), shared)
		once(out, "summarize uses")
		// swap cannot think, so the switch reset thinking.
		once(out, "think:")
	})
}

// With no config file, recommendation mode names its use case on the
// primary row, with an empty chain.
func TestStatusConfiglessRecommendation(t *testing.T) {
	spacingEnv(t)
	unsetenvForTest(t, sourceEnvBaseURL)
	unsetenvForTest(t, "GO_LLM_CONFIG")
	srv := newMCServer(t)
	srv.tags = []mcTag{{"qwen3:8b", "sha256:" + strings.Repeat("a", 64)}}
	srv.caps = `["completion","tools"]`
	var out string
	_, stderr, err := runView(t, "", runHooks{startAutoIndex: noHooks.startAutoIndex, afterSessionReady: func(sess *replSession) error {
		if sess.configLoaded || len(sess.selection.chain) != 0 || !sess.selection.useRecommend {
			return fmt.Errorf("setup: loaded=%v selection=%+v, want configless recommendation", sess.configLoaded, sess.selection)
		}
		var b strings.Builder
		dispatchSlash(t.Context(), &b, sess, "/status")
		out = b.String()
		return nil
	}}, dropFlags(viewArgs("", t.TempDir(), "-ollama-url", srv.URL), "-config", "")...)
	if err != nil {
		t.Fatalf("run: %v\n%s", err, stderr)
	}
	if !regexp.MustCompile(`(?m)^primary +model recommendation \(use case: agent\)$`).MatchString(out) {
		t.Errorf("primary row:\n%s", out)
	}
}

// The recommendation ruling (Task 3) holds in /status: a candidate the
// recommendation skipped before the one that passed is never counted.
func TestStatusSkipsRecommendationCandidates(t *testing.T) {
	srv := newMCServer(t)
	srv.ids = []string{"a", "b"}
	srv.reply = failChecks("a", 500)
	cfg := strings.Replace(mcConfig(srv.URL, "openai-compat", "a", "b"), `"defaults": {"agent": "r0"}`, `"defaults": {}`, 1)
	e := newMCEnv(t, cfg)
	if stderr, err := autoRun(t, e, nil, stopWhenReady); err == nil || errors.Is(err, errAutoReady) {
		t.Fatalf("first run = %v; want the spent allowance to fail it\nstderr:\n%s", err, stderr)
	}
	var out string
	stderr, err := autoRun(t, e, nil, func(sess *replSession) error {
		if !slices.ContainsFunc(sess.selection.checkOutcomes, func(o chainOutcome) bool { return o.chain == chainRecommend && o.cause != outcomePassed }) {
			return fmt.Errorf("setup: no skipped candidate in %+v", sess.selection.checkOutcomes)
		}
		var b strings.Builder
		dispatchSlash(t.Context(), &b, sess, "/status")
		out = b.String()
		return nil
	})
	if err != nil {
		t.Fatalf("second run = %v\nstderr:\n%s", err, stderr)
	}
	if strings.Contains(out, "attention") || strings.Contains(out, "lc's recommended model") {
		t.Errorf("/status counts a skipped recommendation candidate:\n%s", out)
	}
	if !strings.Contains(statusBlock(out, "── details"), "recommended model on lc  passed") {
		t.Errorf("the chain listing lacks the recommendation:\n%s", out)
	}
}

// The deferred-entry notes read the selection's last check, the one source
// the transition and /status share; the dispatch check stays the startup's.
func TestStatusNotesFollowSelection(t *testing.T) {
	deferred := func(sel string) chainOutcome {
		return chainOutcome{chain: chainAgent, selector: sel, key: provider.ModelKey{Provider: "p", Model: strings.TrimPrefix(sel, "p/")}, position: 1, chainLen: 2, cause: outcomeDeferred}
	}
	disp := deferred("p/child")
	disp.chain = chainDispatch
	sess := &replSession{selection: modelSelection{checkOutcomes: []chainOutcome{deferred("p/now")}}}
	notes := strings.Join(liveNotes(sess, &startupView{chain: []chainOutcome{deferred("p/then")}, dispatch: []chainOutcome{disp}}, false), "\n")
	if !strings.Contains(notes, "p/now") || !strings.Contains(notes, "p/child") || strings.Contains(notes, "p/then") {
		t.Errorf("notes = %q", notes)
	}
}

// After /model set the primary row names the new role, a fallback promoted to
// primary loses its (fallback) mark, and a parent-following dispatch follows.
func TestStatusAfterModelSet(t *testing.T) {
	fx := newModelSwitchFixture(t, "")
	fx.patchConfig(t, `"agent": {"name": "agent-model",`, `"agent": {"fallbacks": ["swap"], "name": "agent-model",`)
	fx.withSession(t, []string{"-dispatch"}, func(t *testing.T, sess *replSession) {
		before := statusOut(t, sess)
		if !strings.Contains(destBlock(statusBlock(before, "── model servers"), "alt"), "chat (fallback)") {
			t.Fatalf("setup: alt is not a chat fallback:\n%s", before)
		}
		if !strings.Contains(before, "dispatch: enabled -> primary/agent-model") {
			t.Fatalf("setup: no parent-following dispatch:\n%s", before)
		}
		if got := slash(t, sess, "/model set swap"); !strings.HasPrefix(got, "role: swap\n") {
			t.Fatalf("/model set swap = %q", got)
		}
		after := statusOut(t, sess)
		if !regexp.MustCompile(`(?m)^primary +swap · alt-model on alt \(local\)$`).MatchString(after) {
			t.Errorf("primary row:\n%s", after)
		}
		if alt := destBlock(statusBlock(after, "── model servers"), "alt"); strings.Contains(alt, "chat (fallback)") || !strings.Contains(alt, "chat") {
			t.Errorf("the promoted fallback keeps its mark:\n%s", alt)
		}
		if !strings.Contains(after, "dispatch: enabled -> alt/alt-model") || strings.Contains(after, "dispatch: enabled -> primary") {
			t.Errorf("dispatch did not follow the switch:\n%s", after)
		}
		// /model set names a selector as a model.
		slash(t, sess, "/model set primary/agent-model-b")
		if out := statusOut(t, sess); !regexp.MustCompile(`(?m)^primary +agent-model-b on primary \(local\)$`).MatchString(out) {
			t.Errorf("primary row for a selector:\n%s", out)
		}
	})
}

// mixedRole is a candidate whose head cannot call tools and whose fallback
// is the unreachable remote, so /model set admits the remote as a chat
// fallback and is then refused.
const mixedRole = `"mixed": {"name": "weak-model", "provider": "primary", "type": "dense", "context_window": 32768,
      "fallbacks": ["cloudrole"], "capabilities": ["chat", "generate", "stream"]}`

// A refused switch keeps the remote it admitted, listed as allowed earlier,
// with no fallback mark since no current route reaches it; the selection,
// routes and chain outcomes are unchanged.
func TestStatusRetainedGrantAfterFailedSwitch(t *testing.T) {
	fx := newModelSwitchFixture(t, remoteModelURL)
	fx.addRoles(t, mixedRole)
	fx.withSession(t, nil, func(t *testing.T, sess *replSession) {
		src := newCountingSource(sess, "yes\n")
		tuple, routes, outcomes := snapshotModelTuple(sess), slices.Clone(sess.routes), slices.Clone(sess.selection.checkOutcomes)
		got := slash(t, sess, "/model set mixed")
		if !strings.HasPrefix(got, "model unchanged") || !strings.Contains(got, destinationGrantRetainedNotice) || src.answers.Load() != 1 {
			t.Fatalf("setup: /model set mixed = %q (%d answers)", got, src.answers.Load())
		}
		var grants strings.Builder
		sess.destAdmission.render(&grants, consoleStyle{false, 80})
		if !strings.Contains(destBlock(grants.String(), "cloud"), "chat (fallback)") {
			t.Fatalf("setup: the remote was not admitted as a fallback:\n%s", grants.String())
		}
		assertModelTupleUnchanged(t, tuple, sess)
		if !reflect.DeepEqual(sess.routes, routes) || !reflect.DeepEqual(sess.selection.checkOutcomes, outcomes) {
			t.Errorf("a refused switch changed the routes or outcomes:\n%+v\n%+v", sess.routes, sess.selection.checkOutcomes)
		}
		out := statusOut(t, sess)
		cloud := destBlock(statusBlock(out, "── model servers"), "cloud")
		if !strings.Contains(cloud, remoteAllowedEarlier.text()) || strings.Contains(cloud, "(fallback)") || !strings.Contains(cloud, "chat") {
			t.Errorf("cloud rows:\n%s", cloud)
		}
		if !regexp.MustCompile(`(?m)^primary +agent · agent-model on primary \(local\)$`).MatchString(out) {
			t.Errorf("primary row:\n%s", out)
		}
	})
}

// A switch whose publication fails changes neither the routes nor the chain
// outcomes /status reads: both move only once ReplaceConfiguration succeeds.
func TestStatusPublicationFailureKeepsRoutes(t *testing.T) {
	fx := newModelSwitchFixture(t, "")
	fx.withSession(t, []string{"-profile", "trusted"}, func(t *testing.T, sess *replSession) {
		routes, outcomes := slices.Clone(sess.routes), slices.Clone(sess.selection.checkOutcomes)
		sess.tools = append(slices.Clone(sess.tools), duplicateNameTool{name: sess.tools[0].Spec().Name})
		if got := slash(t, sess, "/model set swap"); !strings.HasPrefix(got, "model unchanged: ") {
			t.Fatalf("setup: /model set swap = %q, want a failed publication", got)
		}
		if !reflect.DeepEqual(sess.routes, routes) || !reflect.DeepEqual(sess.selection.checkOutcomes, outcomes) {
			t.Errorf("a failed publication changed the routes or outcomes:\n%+v\n%+v", sess.routes, sess.selection.checkOutcomes)
		}
		if out := statusOut(t, sess); !regexp.MustCompile(`(?m)^primary +agent · agent-model on primary \(local\)$`).MatchString(out) {
			t.Errorf("primary row:\n%s", out)
		}
	})
}

// The input ceiling in needs attention is the current selection's: a startup
// safe fallback shows once, and not at all once a switch resolves a window.
func TestStatusCeilingFollowsSelection(t *testing.T) {
	fx := newModelSwitchFixture(t, "")
	fx.patchConfig(t, `"agent": {"name": "agent-model", "provider": "primary", "type": "dense", "context_window": 32768,`,
		`"agent": {"name": "agent-model", "provider": "primary", "type": "dense",`)
	fx.withSession(t, nil, func(t *testing.T, sess *replSession) {
		const fellBack = "the input ceiling defaulted to"
		if out := statusOut(t, sess); strings.Count(out, fellBack) != 1 || !strings.Contains(attentionOf(out), "primary/agent-model") {
			t.Fatalf("the startup safe fallback is not one entry:\n%s", out)
		}
		slash(t, sess, "/model set swap")
		if out := statusOut(t, sess); strings.Contains(out, fellBack) || !strings.Contains(out, "input ceiling: 14336 tokens (chain minimum)") {
			t.Errorf("the startup ceiling outlived the switch:\n%s", out)
		}
	})
}

func TestStatusCeilingRepairsModelLookupAndMissingWindow(t *testing.T) {
	spacingEnv(t)
	healthy := &mcServer{ids: []string{"big", "unknown"}}
	serveViewHTTP(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Host == "127.0.0.2" {
			http.Error(w, "private provider diagnostic", http.StatusServiceUnavailable)
			return
		}
		healthy.serve(w, r)
	})
	providers := prov857("local", "http://127.0.0.1") + "," + prov857("down", "http://127.0.0.2")
	fallback := model857("offline", "configured", "down", full857) // already has context_window
	unknown := `"nowin":{"name":"unknown","provider":"local","type":"dense","capabilities":` + full857 + `}`
	for _, tc := range []struct {
		name      string
		fallbacks []string
	}{
		{"lookup failed", []string{"offline"}},
		{"missing window", []string{"nowin"}},
		{"both", []string{"nowin", "offline"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			primary := fallbacks857(model857("agent", "big", "local", full857), tc.fallbacks...)
			cfg := cfg857(t, providers, primary+","+fallback+","+unknown, `"agent":"agent"`)
			stdout, stderr, err := runView(t, "/status\n", noHooks, viewArgs(cfg, t.TempDir())...)
			if err != nil {
				t.Fatalf("run: %v\n%s", err, stderr)
			}
			for _, out := range []string{stderr, stdout} {
				first, _, _ := strings.Cut(attentionOf(out), "\n2  ")
				entry := flat(first)
				lookup := slices.Contains(tc.fallbacks, "offline")
				window := slices.Contains(tc.fallbacks, "nowin")
				if strings.Contains(entry, "model lookup failed for down/configured") != lookup ||
					strings.Contains(entry, "fix the model lookup for down/configured") != lookup ||
					strings.Contains(entry, `set "context_window" for local/unknown in `+cfg) != window ||
					strings.Contains(entry, `"context_window"`) != window ||
					strings.Contains(entry, "private provider diagnostic") {
					t.Errorf("unexpected ceiling entry:\n%s", entry)
				}
			}
		})
	}
}

func localStatusConfig(t *testing.T) string {
	t.Helper()
	serveViewHTTP(t, (&mcServer{ids: []string{"agent-model"}}).serve)
	return cfg857(t, prov857("local", "http://127.0.0.1"), model857("agent", "agent-model", "local", full857), `"agent":"agent"`)
}

func TestStatusWorkingNotesRepair(t *testing.T) {
	for _, tc := range []struct {
		name, session, diagnostic string
	}{
		{"blocked database", "", "1  saved sessions are off: "},
		{"invalid session", "bad/id", "1  -session bad/id is not a valid session id"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			spacingEnv(t)
			args := dropFlags(viewArgs(localStatusConfig(t), t.TempDir(), "-agent-memory"), "-no-session")
			if tc.session == "" {
				brokenSessionStore(t)
			} else {
				args = append(args, "-session", tc.session)
			}
			stdout, stderr, err := runView(t, "/status\n", noHooks, args...)
			if err != nil || strings.Contains(stderr, "session disabled") {
				t.Fatalf("startup: %v\n%s", err, stderr)
			}
			const repair = "2  " + notesProblem + " Golem works without working notes. Fix: fix the saved-sessions problem above, or drop -agent-memory"
			for _, output := range []string{stderr, stdout} {
				if got := flat(attentionOf(output)); !strings.Contains(got, flat(tc.diagnostic)) || !strings.Contains(got, flat(repair)) {
					t.Errorf("missing the session problem or the working-notes repair:\n%s", output)
				}
			}
		})
	}
}

// After /grants clear a granted remote reads not allowed, and an approved
// project context reads not approved while its publication stays.
func TestStatusAfterGrantsClear(t *testing.T) {
	t.Run("remote", func(t *testing.T) {
		fx := newModelSwitchFixture(t, remoteModelURL)
		fx.withSession(t, nil, func(t *testing.T, sess *replSession) {
			newCountingSource(sess, "yes\n")
			slash(t, sess, "/model set cloudrole")
			if cloud := destBlock(statusBlock(statusOut(t, sess), "── model servers"), "cloud"); !strings.Contains(cloud, remoteAllowedEarlier.text()) {
				t.Fatalf("setup: the remote is not granted:\n%s", cloud)
			}
			slash(t, sess, "/grants clear")
			servers := statusBlock(statusOut(t, sess), "── model servers")
			if !strings.Contains(destBlock(servers, "cloud"), remoteNotAllowed.text()) || !strings.Contains(flat(servers), clearedNote) {
				t.Errorf("after /grants clear:\n%s", servers)
			}
		})
	})
	t.Run("project context", func(t *testing.T) {
		spacingEnv(t)
		root := t.TempDir()
		writeTrustDocument(t, root, "rule")
		cfg, _ := spacingConfig(t)
		args := append(dropFlags(viewArgs(cfg, root), "-no-project-context"), "-trust-project-context", trustFixtureDigest(t, root))
		stdout, stderr, err := runView(t, "/status\n/grants clear\n/status\n", noHooks, args...)
		if err != nil {
			t.Fatalf("run: %v\n%s", err, stderr)
		}
		seg := statusSegments(stdout)
		if len(seg) < 3 || !strings.Contains(seg[0], "\nproject context: approved, published\n") ||
			!strings.Contains(seg[2], "\nproject context: not approved, published\n") {
			t.Errorf("project context rows:\n%s", stdout)
		}
	})
}

// The session row is the current session ID, or persistence off; new or
// resumed is the startup fact, labeled as such.
func TestStatusSessionStates(t *testing.T) {
	fx := newModelSwitchFixture(t, "")
	fx.withSessionOpts(t, false, nil, func(t *testing.T, sess *replSession) {
		first := sess.session.id
		if _, err := runOnce(t.Context(), io.Discard, nil, sess, "remember me", nil); err != nil {
			t.Fatal(err)
		}
		check := func(id string) {
			t.Helper()
			out := statusOut(t, sess)
			if !strings.Contains(statusBlock(out, "── golem"), "(new session at startup)") || !strings.Contains(out, "\nsession: "+id+"\n") || strings.Count(out, "\nsession: ") != 1 {
				t.Errorf("want session %s:\n%s", id, out)
			}
		}
		check(first)
		slash(t, sess, "/new")
		renewed := sess.session.id
		if renewed == first {
			t.Fatal("setup: /new kept the session ID")
		}
		check(renewed)
		if got := slash(t, sess, "/resume "+first); !strings.HasPrefix(got, "session: "+first+" resumed") {
			t.Fatalf("setup: /resume = %q", got)
		}
		check(first)
		if got := slash(t, sess, "/resume "+renewed[:len(renewed)-1]+"x"); !strings.HasPrefix(got, "resume failed") && !strings.Contains(got, "session") {
			t.Fatalf("setup: the failing /resume = %q", got)
		}
		check(first)
	})
	fx.withSession(t, nil, func(t *testing.T, sess *replSession) {
		out := statusOut(t, sess)
		if !strings.Contains(statusBlock(out, "── golem"), "(persistence off at startup)") || !strings.Contains(out, "\nsession: persistence off\n") {
			t.Errorf("-no-session:\n%s", out)
		}
	})
}

// The interrupted-undo note follows /undo: gone after a successful one, "may
// exist" when the recount fails, and the new count when a restore fails after
// marking its group undoing.
func TestStatusUndoNoteClears(t *testing.T) {
	const (
		one   = "an interrupted undo exists (1 checkpoint(s)); /undo resumes it"
		maybe = "an interrupted undo may exist; /undo resumes it"
	)
	t.Run("successful undo", func(t *testing.T) {
		fx := newModelSwitchFixture(t, "")
		stageInterruptedUndo(t, fx.root)
		fx.withSession(t, []string{"-allow-write"}, func(t *testing.T, sess *replSession) {
			if out := statusOut(t, sess); !strings.Contains(out, one) {
				t.Fatalf("setup: no undo note:\n%s", out)
			}
			if got := slash(t, sess, "/undo"); !strings.Contains(got, "undid checkpoint") {
				t.Fatalf("/undo = %q", got)
			}
			if out := statusOut(t, sess); strings.Contains(out, "interrupted undo") {
				t.Errorf("the note outlived the undo:\n%s", out)
			}
		})
	})
	t.Run("recount fails", func(t *testing.T) {
		fx := newModelSwitchFixture(t, "")
		stageInterruptedUndo(t, fx.root)
		fx.withSession(t, []string{"-allow-write"}, func(t *testing.T, sess *replSession) {
			sess.journal.crashAfterRestore = func(string) { _ = sess.journal.store.db.Close() }
			if got := slash(t, sess, "/undo"); !strings.Contains(got, "undo interrupted") {
				t.Fatalf("/undo = %q", got)
			}
			if out := statusOut(t, sess); !strings.Contains(out, maybe) || strings.Contains(out, one) {
				t.Errorf("want the may-exist note:\n%s", out)
			}
		})
	})
	t.Run("restore fails after marking", func(t *testing.T) {
		fx := newModelSwitchFixture(t, "")
		stageCheckpoint(t, fx.root, false)
		fx.withSession(t, []string{"-allow-write"}, func(t *testing.T, sess *replSession) {
			if out := statusOut(t, sess); strings.Contains(out, "interrupted undo") {
				t.Fatalf("setup: an undo note before any undo:\n%s", out)
			}
			sess.journal.crashAfterRestore = func(string) {
				if err := os.WriteFile(filepath.Join(sess.root, "u.txt"), []byte("user"), 0o600); err != nil {
					t.Error(err)
				}
			}
			if got := slash(t, sess, "/undo"); !strings.Contains(got, "undo interrupted") {
				t.Fatalf("/undo = %q", got)
			}
			if out := statusOut(t, sess); !strings.Contains(out, one) {
				t.Errorf("want the recounted note:\n%s", out)
			}
		})
	})
}

// Git context follows /git-context refresh, and project context reads as one
// row: disabled, unavailable (never "no documents"), no documents (once),
// and approval and publication separately.
func TestStatusGitAndProjectContext(t *testing.T) {
	cfg := localStatusConfig(t)
	t.Run("git refresh", func(t *testing.T) {
		spacingEnv(t)
		repo := gitContextTestRepo(t)
		gitContextTestCommit(t, repo, "tracked.go", "package x\n", "base")
		r := startLiveREPL(t, runHooks{}, dropFlags(viewArgs(cfg, repo), "-no-git-context")...)
		if out := r.cmd("/status"); !strings.Contains(out, "\ngit context: main, clean, 1 recent commit\n") {
			t.Fatalf("setup: git row:\n%s", out)
		}
		gitContextTestRun(t, repo, "checkout", "-q", "-b", "feature")
		if err := os.WriteFile(filepath.Join(repo, "new.txt"), []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
		r.cmd("/git-context refresh")
		out := r.cmd("/status")
		if !strings.Contains(out, "\ngit context: feature, 1 status entry, 1 recent commit\n") || strings.Count(out, "git context:") != 1 {
			t.Errorf("git row after refresh:\n%s", out)
		}
		r.close()
	})
	project := func(t *testing.T, root string, extra ...string) string {
		t.Helper()
		stdout, stderr, err := runView(t, "/status\n", noHooks, append(dropFlags(viewArgs(cfg, root), "-no-project-context"), extra...)...)
		if err != nil {
			t.Fatalf("run: %v\n%s", err, stderr)
		}
		seg := statusSegments(stdout)
		if len(seg) == 0 {
			t.Fatalf("no /status output:\n%s", stdout)
		}
		return seg[0]
	}
	t.Run("disabled", func(t *testing.T) {
		spacingEnv(t)
		stdout, _, err := runView(t, "/status\n", noHooks, viewArgs(cfg, t.TempDir())...)
		if err != nil || !strings.Contains(stdout, "\nproject context: disabled (-no-project-context)\n") {
			t.Errorf("run = %v:\n%s", err, stdout)
		}
	})
	t.Run("unavailable", func(t *testing.T) {
		spacingEnv(t)
		// A global directory that is a symlink loop fails discovery, and
		// nothing else run reads.
		if err := os.Symlink("golem", filepath.Join(os.Getenv("XDG_CONFIG_HOME"), "golem")); err != nil {
			t.Skipf("symlink: %v", err)
		}
		out := project(t, t.TempDir())
		if !strings.Contains(out, "\nproject context: unavailable; not published\n") || strings.Contains(out, "no documents") {
			t.Errorf("discovery failure:\n%s", out)
		}
	})
	t.Run("no documents", func(t *testing.T) {
		spacingEnv(t)
		if out := project(t, t.TempDir()); strings.Count(out, "project context:") != 1 || !strings.Contains(out, "\nproject context: no documents; not published\n") {
			t.Errorf("empty workspace:\n%s", out)
		}
	})
	t.Run("unapproved", func(t *testing.T) {
		spacingEnv(t)
		root := t.TempDir()
		writeTrustDocument(t, root, "rule")
		if out := project(t, root); !strings.Contains(out, "\nproject context: not approved, not published\n") || strings.Contains(out, "no documents") {
			t.Errorf("unapproved AGENTS.md:\n%s", out)
		}
	})
	t.Run("approved", func(t *testing.T) {
		spacingEnv(t)
		root := t.TempDir()
		writeTrustDocument(t, root, "rule")
		if out := project(t, root, "-trust-project-context", trustFixtureDigest(t, root)); !strings.Contains(out, "\nproject context: approved, published\n") {
			t.Errorf("approved AGENTS.md:\n%s", out)
		}
	})
}

// A repaired collision leaves needs attention after /recipes reload, an
// unchanged one stays, one the reload found is added, a failed reload keeps
// the set, and a recipe named status is a collision.
func TestStatusRecipeCollisions(t *testing.T) {
	spacingEnv(t)
	dir := filepath.Join(t.TempDir(), "commands")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	r := reviewRecipe()
	r.Name = "status"
	writeRecipe(t, dir, "status.recipe.json", r)
	r.Name = "help"
	writeRecipe(t, dir, "help.recipe.json", r)
	cfg, _ := spacingConfig(t)
	live := startLiveREPL(t, runHooks{afterSessionReady: func(s *replSession) error {
		s.commandsDir = dir
		return nil
	}}, viewArgs(cfg, t.TempDir())...)
	const statusClash, helpClash = "recipe /status clashes with a built-in command", "recipe /help clashes with a built-in command"
	if out := attentionOf(live.cmd("/status")); !strings.HasPrefix(out, "── 2 need attention") || !strings.Contains(out, statusClash) || !strings.Contains(out, helpClash) {
		t.Fatalf("setup: collisions:\n%s", out)
	}
	// One clash repaired and a new one added: the reload's set is listed,
	// under the qualifier that says recipe names are current.
	r.Name = "helper"
	writeRecipe(t, dir, "help.recipe.json", r)
	r.Name = "new"
	writeRecipe(t, dir, "new.recipe.json", r)
	live.cmd("/recipes reload")
	const newClash = "recipe /new clashes with a built-in command"
	if out := attentionOf(live.cmd("/status")); !strings.HasPrefix(out, "── 2 need attention") || !strings.Contains(out, "\n"+qualifierText+"\n") ||
		!strings.Contains(out, statusClash) || !strings.Contains(out, newClash) || strings.Contains(out, helpClash) {
		t.Errorf("after the repair, a new clash and a reload:\n%s", out)
	}
	if err := os.RemoveAll(dir); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(dir, []byte("not a directory"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := live.cmd("/recipes reload"); !strings.Contains(got, "reload failed") {
		t.Fatalf("setup: the reload did not fail: %q", got)
	}
	if out := attentionOf(live.cmd("/status")); !strings.HasPrefix(out, "── 2 need attention") || !strings.Contains(out, statusClash) || !strings.Contains(out, newClash) {
		t.Errorf("a failed reload changed the set:\n%s", out)
	}
	live.close()
}

// The retrieve row is the mounted wrapper's state, read with its reader:
// ready, warming or unavailable, qualified for an explicit -rag-db; with none
// mounted, unavailable for an explicit -rag-db that did not open and off
// otherwise; never the stored message.
func TestStatusReaders(t *testing.T) {
	retrieveRow := regexp.MustCompile(`(?m)^retrieve: .*$`)
	readerRun := func(t *testing.T, root string, args []string, body func(*replSession)) {
		t.Helper()
		errStop := errors.New("stop")
		_, stderr, err := runView(t, "", runHooks{startAutoIndex: noHooks.startAutoIndex, afterSessionReady: func(s *replSession) error {
			body(s)
			return errStop
		}}, args...)
		if !errors.Is(err, errStop) {
			t.Fatalf("run = %v\n%s", err, stderr)
		}
	}
	cfgFor := func(t *testing.T) string {
		m := newMock857(t, "agent-model", "qwen3-embedding:8b")
		return partialCfg(t, m.URL, `,"context_window":32768`)
	}
	t.Run("auto index, then detached", func(t *testing.T) {
		spacingEnv(t)
		root := t.TempDir()
		seedAutoIndex(t, root, 0)
		readerRun(t, root, producerArgs(cfgFor(t), root), func(sess *replSession) {
			if got := retrieveRow.FindString(statusOut(t, sess)); got != "retrieve: ready" {
				t.Errorf("auto index row = %q", got)
			}
			if sess.retrieval == nil {
				t.Fatal("no retrieve wrapper on the session")
			}
			sess.retrieval.mu.RLock()
			reader := sess.retrieval.reader
			sess.retrieval.mu.RUnlock()
			sess.retrieval.detach(reader)
			if got := retrieveRow.FindString(statusOut(t, sess)); got != "retrieve: unavailable" {
				t.Errorf("detached row = %q", got)
			}
		})
	})
	t.Run("explicit -rag-db", func(t *testing.T) {
		spacingEnv(t)
		db := filepath.Join(t.TempDir(), "explicit.db")
		seedIndex(t, db, "workspace:ignored", "local/qwen3-embedding:8b")
		root := t.TempDir()
		readerRun(t, root, producerArgs(cfgFor(t), root, "-rag-db", db), func(sess *replSession) {
			if got := retrieveRow.FindString(statusOut(t, sess)); got != "retrieve: ready (explicit -rag-db)" {
				t.Errorf("explicit row = %q", got)
			}
		})
	})
	// An explicit -rag-db that does not open (another vector space, or a
	// path that is not a database) reads as unavailable, never as off.
	for _, tc := range []struct {
		name string
		db   func(t *testing.T) string
	}{
		{"explicit -rag-db in another vector space", func(t *testing.T) string {
			db := filepath.Join(t.TempDir(), "other.db")
			seedIndex(t, db, "workspace:ignored", "local/other-embedding")
			return db
		}},
		{"explicit -rag-db that is a directory", func(t *testing.T) string { return t.TempDir() }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			spacingEnv(t)
			root := t.TempDir()
			readerRun(t, root, producerArgs(cfgFor(t), root, "-rag-db", tc.db(t)), func(sess *replSession) {
				if got := retrieveRow.FindString(statusOut(t, sess)); got != "retrieve: unavailable (explicit -rag-db)" {
					t.Errorf("failed explicit row = %q", got)
				}
			})
		})
	}
	t.Run("managed index under -no-auto-index", func(t *testing.T) {
		spacingEnv(t)
		root := t.TempDir()
		seedAutoIndex(t, root, 0)
		// producerArgs drops a bare -no-auto-index.
		readerRun(t, root, producerArgs(cfgFor(t), root, "-no-auto-index=true"), func(sess *replSession) {
			if got := retrieveRow.FindString(statusOut(t, sess)); got != "retrieve: ready" {
				t.Errorf("managed row = %q", got)
			}
		})
	})
	t.Run("default inspect", func(t *testing.T) {
		spacingEnv(t)
		root := t.TempDir()
		seedAutoIndex(t, root, 0)
		readerRun(t, root, dropFlags(viewArgs(cfgFor(t), root), "-no-rag", "-no-auto-index"), func(sess *replSession) {
			if got := retrieveRow.FindString(statusOut(t, sess)); got != "retrieve: off" {
				t.Errorf("inspect row = %q", got)
			}
		})
	})
	t.Run("no index configured", func(t *testing.T) {
		spacingEnv(t)
		root := t.TempDir()
		readerRun(t, root, dropFlags(viewArgs(cfgFor(t), root, "-profile", "trusted"), "-no-rag"), func(sess *replSession) {
			out := statusOut(t, sess)
			if got := retrieveRow.FindAllString(out, -1); !slices.Equal(got, []string{"retrieve: off"}) || strings.Contains(out, "retrieve unavailable") {
				t.Errorf("retrieve rows = %q:\n%s", got, out)
			}
		})
	})
	t.Run("failed embed message", func(t *testing.T) {
		fx := newModelSwitchFixture(t, "")
		fx.withSession(t, nil, func(t *testing.T, sess *replSession) {
			sess.retrieval = newReadyRetrieve(warmingRetrieveMessage)
			if got := retrieveRow.FindString(statusOut(t, sess)); got != "retrieve: warming" {
				t.Errorf("warming row = %q", got)
			}
			sess.retrieval.markFailed("retrieve: embed: 500 BODY-MARKER-857")
			out := statusOut(t, sess)
			if got := retrieveRow.FindString(out); got != "retrieve: unavailable" || strings.Contains(out, "BODY-MARKER") {
				t.Errorf("failed row = %q:\n%s", got, out)
			}
		})
	})
}

// Startup dispatch problems stay after the parent switches, under the
// at-startup qualifier.
func TestStatusDispatchAfterParentSwitch(t *testing.T) {
	fx := newModelSwitchFixture(t, "")
	fx.addRoles(t, `"gone": {"name": "missing-model", "provider": "primary", "type": "dense", "context_window": 32768,
      "capabilities": ["chat", "generate", "stream", "tool_call"]}`,
		`"disp": {"name": "agent-model-b", "provider": "primary", "type": "dense", "context_window": 8192,
      "fallbacks": ["gone"], "capabilities": ["chat", "generate", "stream", "tool_call"]}`)
	fx.withSession(t, []string{"-dispatch", "-dispatch-role", "disp"}, func(t *testing.T, sess *replSession) {
		const entry = "Dispatched children work without it."
		if out := attentionOf(statusOut(t, sess)); !strings.Contains(flat(out), entry) {
			t.Fatalf("setup: no dispatch problem:\n%s", out)
		}
		slash(t, sess, "/model set swap")
		out := attentionOf(statusOut(t, sess))
		if !strings.Contains(flat(out), entry) || !strings.Contains(out, "\n"+qualifierText+"\n") || !strings.Contains(out, "missing-model") {
			t.Errorf("after the switch:\n%s", out)
		}
	})
}

// After a role-hinted recipe turn, last routed is the hinted model and the
// selection reads as restored.
func TestStatusRecipeHintedTurn(t *testing.T) {
	fx := newModelSwitchFixture(t, "")
	dir := t.TempDir()
	r := recipe.Recipe{Version: 1, Name: "hinted", Description: "Ask the swap model.", Goal: "who serves", ModelHint: &recipe.ModelHint{Role: "swap"}}
	writeRecipe(t, dir, "hinted.recipe.json", r)
	stdout, stderr, err := runView(t, "/hinted\n/status\n", runHooks{startAutoIndex: noHooks.startAutoIndex, afterSessionReady: func(s *replSession) error {
		s.commandsDir = dir
		return nil
	}}, "-config", fx.configPath, "-root", fx.root, "-no-probe", "-no-cap-probe", "-no-memory", "-no-rag",
		"-no-project-context", "-no-git-context", "-no-auto-index", "-no-editor", "-no-session")
	if err != nil {
		t.Fatalf("run: %v\n%s", err, stderr)
	}
	if fx.alt.chats.Load() == 0 {
		t.Fatalf("setup: the hinted turn did not reach alt:\n%s\n%s", stdout, stderr)
	}
	var out string
	for _, s := range statusSegments(stdout) {
		if strings.HasPrefix(s, "── golem") {
			out = s
		}
	}
	if !strings.Contains(out, "\nlast routed: alt/alt-model\n") {
		t.Errorf("last routed:\n%s", out)
	}
	if !regexp.MustCompile(`(?m)^primary +agent · agent-model on primary \(local\)$`).MatchString(out) {
		t.Errorf("the selection did not read as restored:\n%s", out)
	}
}

// Review Focus 5 and R12-3: hostile names reach /status as one escaped line
// in every block, a mark-flood selector on a safe fallback included.
func TestStatusHostileNames(t *testing.T) {
	t.Run("bidi provider, full run", func(t *testing.T) {
		spacingEnv(t)
		m := newMock857(t, "agent-model")
		const prov, esc = "lo\u202ecal", `lo\u202ecal`
		agent := fallbacks857(model857("agent", "agent-model", prov, full857), "fb1")
		cfg := cfg857(t, prov857(prov, m.URL), agent+","+model857("fb1", "gone-model", prov, full857), `"agent":"agent"`)
		stdout, stderr, err := runView(t, "/status\n", noHooks, viewArgs(cfg, t.TempDir())...)
		if err != nil {
			t.Fatalf("run: %v\n%s", err, stderr)
		}
		out := statusSegments(stdout)[0]
		if strings.Contains(out, "\u202e") {
			t.Errorf("a raw bidi control reached /status:\n%q", out)
		}
		if !regexp.MustCompile(`(?m)^primary +agent · agent-model on `+regexp.QuoteMeta(esc)+` \(local\)$`).MatchString(out) ||
			!strings.Contains(attentionOf(out), "1  \""+esc+"\" doesn't list fallback model gone-model\n") ||
			!strings.Contains(statusBlock(out, "── details")+"\n", "  fallback 1 fb1 · "+esc+"/gone-model  not listed\n") {
			t.Errorf("/status:\n%s", out)
		}
	})
	t.Run("newline and invalid UTF-8", func(t *testing.T) {
		fx := newModelSwitchFixture(t, "")
		fx.withSession(t, nil, func(t *testing.T, sess *replSession) {
			const role, model = "r\nx", "m\n\xff"
			o := chainOutcome{chain: chainAgent, selector: "primary/" + model, key: provider.ModelKey{Provider: "primary", Model: model}, position: 1, chainLen: 2, roles: []string{role}, cause: outcomeNotListed}
			sess.selection.requested, sess.selection.requestedKind = role, selectorRole
			sess.selection.chain = []string{"primary/" + model}
			sess.selection.checkOutcomes = []chainOutcome{o}
			sess.lastModel = "primary/" + model
			out := statusOut(t, sess)
			if !utf8.ValidString(out) || strings.Contains(out, "m\n") || strings.Contains(out, "r\nx") || strings.Count(out, `m\n`) < 3 {
				t.Errorf("/status = %q, want each name on one escaped line", out)
			}
		})
	})
	t.Run("mark flood on a safe fallback", func(t *testing.T) {
		spacingEnv(t)
		const flood = "b\u0301\u0301\u0301\u0301"
		m := newMock857(t, flood)
		cfg := cfg857(t, prov857("local", m.URL), `"agent":{"name":"`+flood+`","provider":"local","type":"dense","capabilities":`+full857+`}`, `"agent":"agent"`)
		stdout, stderr, err := runView(t, "/status\n", noHooks, viewArgs(cfg, t.TempDir())...)
		if err != nil {
			t.Fatalf("run: %v\n%s", err, stderr)
		}
		out := statusSegments(stdout)[0]
		const shown = `"local/b` + "\u0301\u0301" + `\u0301\u0301"`
		if a := attentionOf(out); !strings.Contains(a, "the input ceiling defaulted to") || !strings.Contains(a, shown) || strings.Contains(out, flood) {
			t.Errorf("/status:\n%s", out)
		}
	})
}

// An immediate /status numbers the startup problems as startup did (final
// review, Important 1): the safe-fallback ceiling at its startup slot, then
// the agent chain's entries, then recipe collisions. The run is degraded six
// ways: -think ignored, a ceiling fallback, a partial index, a session store
// that cannot open, working notes disabled, a fallback that cannot call tools
// and a recipe named like a built-in command.
func TestStatusNumbersProblemsAsStartup(t *testing.T) {
	spacingEnv(t)
	brokenSessionStore(t)
	serveViewHTTP(t, (&mcServer{ids: []string{"agent-model", "fb-model", "qwen3-embedding:8b"}}).serve)
	root := t.TempDir()
	seedAutoIndex(t, root, 2)
	dir := filepath.Join(t.TempDir(), "commands")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	r := reviewRecipe()
	r.Name = "help"
	writeRecipe(t, dir, "help.recipe.json", r)
	agent := fallbacks857(`"agent":{"name":"agent-model","provider":"local","type":"dense","think_mode":"none","capabilities":`+full857+`}`, "fb1")
	cfg := cfg857(t, prov857("local", "http://127.0.0.1"), agent+`,"fb1":{"name":"fb-model","provider":"local","type":"dense","think_mode":"none","context_window":32768,"capabilities":`+weak857+`}`+
		`,"embedding":{"name":"qwen3-embedding:8b","provider":"local","type":"embedding","dimensions":768,"capabilities":["embed"]}`,
		`"agent":"agent","embedding":"embedding"`)
	hooks := runHooks{startAutoIndex: noHooks.startAutoIndex, afterSessionReady: func(s *replSession) error {
		s.commandsDir = dir
		return nil
	}}
	stdout, stderr, err := runView(t, "/status\n", hooks, producerArgs(cfg, root, "-think", "high", "-agent-memory")...)
	if err != nil {
		t.Fatalf("run: %v\n%s", err, stderr)
	}
	numbered := regexp.MustCompile(`(?m)^\d+ +\S.*$`)
	startup, status := numbered.FindAllString(attentionOf(stderr), -1), numbered.FindAllString(attentionOf(stdout), -1)
	want := []string{thinkProblem, "the input ceiling defaulted to", partialProblem, "saved sessions are off:", notesProblem, "local/fb-model (fallback 1) is not declared", "recipe /help clashes with a built-in command"}
	if len(startup) != len(want) {
		t.Fatalf("startup has %d entries, want %d:\n%s", len(startup), len(want), stderr)
	}
	at, block := -1, flat(attentionOf(stderr))
	for i, h := range want {
		j := strings.Index(block, flat(fmt.Sprintf("%d  %s", i+1, h)))
		if j <= at {
			t.Errorf("startup entry %d %q missing or out of order:\n%s", i+1, h, stderr)
		}
		at = j
	}
	if !slices.Equal(startup, status) {
		t.Errorf("/status numbers the problems differently:\nstartup: %q\n/status: %q\n%s", startup, status, stdout)
	}
}

// attentionOrder puts /status's live ceiling in the startup ceiling's slot,
// drops it when it is no longer a safe fallback, appends one that is new
// since startup after the other problems, and keeps collisions last.
func TestAttentionOrderCeilingSlot(t *testing.T) {
	e := func(h string) attentionEntry { return attentionEntry{headline: parts(h)} }
	clash := []recipeCollision{{name: "help", file: "/c/help.recipe.json"}}
	live := e("live ceiling")
	for _, tc := range []struct {
		name    string
		v       startupView
		ceiling *attentionEntry
		want    []string
	}{
		{"kept in its slot", startupView{problems: []attentionEntry{e("a"), e("startup ceiling"), e("b")}, ceilingEntry: 2}, &live,
			[]string{"a", "live ceiling", "b", "recipe /help clashes with a built-in command"}},
		{"dropped", startupView{problems: []attentionEntry{e("a"), e("startup ceiling"), e("b")}, ceilingEntry: 2}, nil,
			[]string{"a", "b", "recipe /help clashes with a built-in command"}},
		{"new since startup", startupView{problems: []attentionEntry{e("a"), e("b")}}, &live,
			[]string{"a", "b", "live ceiling", "recipe /help clashes with a built-in command"}},
	} {
		var got []string
		for _, x := range tc.v.attentionOrder(repairFacts{}, tc.ceiling, nil, clash, nil) {
			got = append(got, partsText(x.headline))
		}
		if !slices.Equal(got, tc.want) {
			t.Errorf("%s: got %q, want %q", tc.name, got, tc.want)
		}
	}
}

// /status after startup shows an inconclusive entry's stored reason and
// cooldown from the selection's last check, with no registry lookup,
// capability resolution or request. The first run checks a (both requests
// rejected) and spends the allowance; the second holds a's cooldown and checks b.
func TestStatusShowsStoredReasonNoLookups(t *testing.T) {
	srv := newMCServer(t)
	srv.ids = []string{"a", "b"}
	srv.reply = rejectChecks("a")
	e := newMCEnv(t, mcConfig(srv.URL, "openai-compat", "a", "b"))
	if stderr, err := autoRun(t, e, nil, stopWhenReady); err == nil || errors.Is(err, errAutoReady) {
		t.Fatalf("first run = %v; want the spent allowance to fail it\nstderr:\n%s", err, stderr)
	}
	var out string
	stderr, err := autoRun(t, e, nil, func(sess *replSession) error {
		var lookups, resolutions atomic.Int64
		sess.selection.models = countingCaps{sess.selection.models, &lookups}
		sess.selection.resolver = countingResolver{sess.selection.resolver, &resolutions}
		key := provider.ModelKey{Provider: "lc", Model: "a"}
		if _, err := sess.selection.models.Lookup(t.Context(), key); err != nil {
			return err
		}
		if err := resolveBothCounted(t.Context(), sess.selection.resolver, key, &resolutions); err != nil {
			return err
		}
		if lookups.Swap(0) == 0 || resolutions.Swap(0) == 0 {
			return errors.New("control: a counter missed its call")
		}
		checks := srv.totalChecks()
		var b strings.Builder
		dispatchSlash(t.Context(), &b, sess, "/status")
		out = b.String()
		if n, m, c := lookups.Load(), resolutions.Load(), srv.totalChecks()-checks; n != 0 || m != 0 || c != 0 {
			return fmt.Errorf("/status made %d lookups, %d resolutions and %d checks; want none", n, m, c)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("second run = %v\nstderr:\n%s", err, stderr)
	}
	at := `(?:[A-Z][a-z]{2} \d{1,2} )?\d{2}:\d{2}`
	entry := regexp.MustCompile(`lc/a \(primary\) is not confirmed to call tools The tool-call check was inconclusive: the server rejected both test requests\. Its cooldown expires at ` + at + `\.`)
	if !entry.MatchString(flat(attentionOf(out))) {
		t.Errorf("/status entry lacks the stored reason and cooldown:\n%s", out)
	}
	line := regexp.MustCompile(`(?m)lc/a  inconclusive: the server rejected both test requests; cooldown expires at ` + at + `$`)
	if !line.MatchString(statusBlock(out, "── details")) {
		t.Errorf("/status chain line lacks the short reason:\n%s", out)
	}
}
