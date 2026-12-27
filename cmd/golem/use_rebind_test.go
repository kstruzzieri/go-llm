package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	agenttools "github.com/kstruzzieri/go-llm/agent/tools"
	"github.com/kstruzzieri/go-llm/config"
	"github.com/kstruzzieri/go-llm/profiles"
	"github.com/kstruzzieri/go-llm/recipe"
)

// useServer is a scripted openai-compat server for /use tests. A goal holding
// "loop" gets a new glob call every step, one holding "fetch" gets one
// retrieve call and then its result echoed; anything else a plain answer.
type useServer struct {
	*httptest.Server
	mu            sync.Mutex
	chats, embeds int
}

func (s *useServer) counts() (chats, embeds int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.chats, s.embeds
}

func newUseServer(t *testing.T, models ...string) *useServer {
	t.Helper()
	s := &useServer{}
	reply := func(w http.ResponseWriter, v any) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(v)
	}
	s.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/models":
			var data []map[string]any
			for _, m := range models {
				data = append(data, map[string]any{"id": m, "object": "model"})
			}
			reply(w, map[string]any{"object": "list", "data": data})
		case "/v1/embeddings":
			var req struct {
				Model string   `json:"model"`
				Input []string `json:"input"`
			}
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				http.Error(w, "bad request", http.StatusBadRequest)
				return
			}
			s.mu.Lock()
			s.embeds++
			s.mu.Unlock()
			var data []map[string]any
			for i := range req.Input {
				data = append(data, map[string]any{"object": "embedding", "index": i, "embedding": []float64{1, 0.5, 0.25, 0.125}})
			}
			reply(w, map[string]any{"object": "list", "model": req.Model, "data": data, "usage": map[string]any{"prompt_tokens": 1, "total_tokens": 1}})
		case "/v1/chat/completions":
			var req struct {
				Model    string `json:"model"`
				Messages []struct {
					Role    string `json:"role"`
					Content string `json:"content"`
				} `json:"messages"`
			}
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				http.Error(w, "bad request", http.StatusBadRequest)
				return
			}
			s.mu.Lock()
			s.chats++
			n := s.chats
			s.mu.Unlock()
			goal, tool := "", ""
			for _, m := range req.Messages {
				switch m.Role {
				case "user":
					goal, tool = m.Content, ""
				case "tool":
					tool = m.Content
				}
			}
			call := func(name, args string) map[string]any {
				return map[string]any{"role": "assistant", "tool_calls": []map[string]any{{
					"index": 0, "id": fmt.Sprintf("c%d", n), "type": "function", "function": map[string]any{"name": name, "arguments": args},
				}}}
			}
			delta, finish := map[string]any{"role": "assistant", "content": req.Model + " got: " + strings.Join(strings.Fields(tool), " ")}, "stop"
			switch {
			case strings.Contains(goal, "loop"):
				delta, finish = call("glob", fmt.Sprintf(`{"pattern":"*.x%d"}`, n)), "tool_calls"
			case strings.Contains(goal, "fetch") && tool == "":
				delta, finish = call("retrieve", `{"query":"zebra"}`), "tool_calls"
			}
			chunk, _ := json.Marshal(map[string]any{
				"id": "x", "object": "chat.completion.chunk", "model": req.Model,
				"choices": []map[string]any{{"index": 0, "delta": delta, "finish_reason": finish}},
				"usage":   map[string]any{"prompt_tokens": 5, "completion_tokens": 2, "total_tokens": 7},
			})
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = fmt.Fprintf(w, "data: %s\n\ndata: [DONE]\n\n", chunk)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(s.Close)
	return s
}

// useProfileJSON is a profile on url whose chat model is chat; patch edits the
// decoded document before it is encoded.
func useProfileJSON(t *testing.T, url, chat string, patch func(doc map[string]any)) string {
	t.Helper()
	doc := map[string]any{
		"providers": map[string]any{"local": map[string]any{"base_url": url, "api_format": "openai-compat"}},
		"models": map[string]any{
			"agent": map[string]any{"name": chat, "provider": "local", "type": "dense", "context_window": 32768, "capabilities": []string{"chat", "stream", "tool_call"}},
		},
		"defaults": map[string]any{"agent": "agent"},
	}
	if patch != nil {
		patch(doc)
	}
	raw, err := json.Marshal(doc)
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

func withEmbedding(name string) func(map[string]any) {
	return func(doc map[string]any) {
		doc["models"].(map[string]any)["embedding"] = map[string]any{"name": name, "provider": "local", "type": "embedding", "context_window": 8192, "dimensions": 4, "capabilities": []string{"embed"}}
		doc["defaults"].(map[string]any)["embedding"] = "embedding"
	}
}

func withSteps(n int) func(map[string]any) {
	return func(doc map[string]any) { doc["golem"] = map[string]any{"max_steps": n} }
}

// useStep is one REPL input line, sent once await has appeared count times in
// the session's stdout and stderr together.
type useStep struct {
	line  string
	await string
	count int
}

// runUseSession drives a real REPL over args and returns stdout, stderr and
// the session.
func runUseSession(t *testing.T, root string, args []string, steps ...useStep) (stdout, stderr string, sess *replSession) {
	t.Helper()
	return runUseSessionHooked(t, root, args, runHooks{}, steps...)
}

func runUseSessionHooked(t *testing.T, root string, args []string, hooks runHooks, steps ...useStep) (stdout, stderr string, sess *replSession) {
	t.Helper()
	stdinR, stdinW, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	files := make([]*os.File, 2)
	for i := range files {
		if files[i], err = os.CreateTemp(t.TempDir(), "stream"); err != nil {
			t.Fatal(err)
		}
	}
	read := func(i int) string {
		b, err := os.ReadFile(files[i].Name())
		if err != nil {
			t.Error(err)
		}
		return string(b)
	}
	go func() {
		defer func() { _ = stdinW.Close() }()
		for _, s := range steps {
			for deadline := time.Now().Add(20 * time.Second); s.await != "" && strings.Count(read(0)+read(1), s.await) < max(s.count, 1); time.Sleep(5 * time.Millisecond) {
				if time.Now().After(deadline) {
					t.Errorf("%q never appeared %d time(s)", s.await, max(s.count, 1))
					return
				}
			}
			_, _ = stdinW.WriteString(s.line + "\n")
		}
	}()
	ready := hooks.afterSessionReady
	hooks.afterSessionReady = func(s *replSession) error {
		sess = s
		if ready != nil {
			return ready(s)
		}
		return nil
	}
	base := []string{"-root", root, "-no-memory", "-no-git-context", "-no-project-context", "-no-editor", "-no-color", "-no-probe", "-no-cap-probe"}
	err = run(append(base, args...), stdinR, files[0], files[1], hooks)
	_ = stdinR.Close()
	for _, f := range files {
		_ = f.Close()
	}
	if err != nil {
		t.Fatalf("run: %v\nstdout:\n%s\nstderr:\n%s", err, read(0), read(1))
	}
	return read(0), read(1), sess
}

func newUseWorkspace(t *testing.T) (storeRoot, root string) {
	t.Helper()
	storeRoot = withIsolatedProfileStore(t)
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	root = t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "notes.md"), []byte("zebra stripes are unique\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return storeRoot, root
}

// A switch retires the old profile's router, which the startup retrieve tool,
// index job and grounding service all call. Each must move to the new one.
func TestUseMovesRetrievalToTheNewProfile(t *testing.T) {
	const ready = "auto-index ready"
	tests := []struct {
		name       string
		beta       func(map[string]any)
		fetchAwait useStep // what must have appeared before the post-switch goal
		want       string  // in the post-switch answer
		status     string
		attention  string
		betaEmbeds bool
	}{
		{"same embedding model on another server", withEmbedding("emb"), useStep{await: "profile: user/beta"}, "zebra stripes", "retrieve: ready", "", true},
		{"another embedding model is reindexed", withEmbedding("emb2"), useStep{await: ready, count: 2}, "zebra stripes", "retrieve: ready", "Golem is rebuilding it in the background", true},
		{"no embedding model", nil, useStep{await: "profile: user/beta"}, "chat-b got:", "retrieve: unavailable", "retrieval is off: no embedding model is configured", false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			store, root := newUseWorkspace(t)
			a, b := newUseServer(t, "chat-a", "emb"), newUseServer(t, "chat-b", "emb", "emb2")
			writeUserProfileFile(t, store, "alpha", useProfileJSON(t, a.URL, "chat-a", withEmbedding("emb")))
			writeUserProfileFile(t, store, "beta", useProfileJSON(t, b.URL, "chat-b", tc.beta))

			after := tc.fetchAwait
			after.line = "fetch again"
			// Wait for the real index and rebuild notices without the
			// production startup delay or post-turn cooldown.
			out, errOut, sess := runUseSessionHooked(t, root, []string{"-profile", "trusted", "-use", "user/alpha"},
				runHooks{turnGateOptions: []turnGateOption{withTurnGateQuietWindow(0), withTurnGateCooldown(0)}},
				useStep{line: "fetch it", await: ready},
				useStep{line: "/use user/beta", await: "chat-a got:"},
				after,
				useStep{line: "/status", await: "chat-b got:"},
				useStep{line: "/exit"},
			)
			aChats, aEmbeds := a.counts()
			_, answer, _ := strings.Cut(out, "chat-b got:")
			if !strings.Contains("chat-b got:"+answer, tc.want) || strings.Contains(answer, "not admitted") {
				t.Fatalf("retrieval after /use: want %q in\n%s", tc.want, out)
			}
			if !strings.Contains(out, tc.status) {
				t.Fatalf("/status: want %q in\n%s", tc.status, out)
			}
			if tc.attention != "" && !strings.Contains(out, tc.attention) {
				t.Fatalf("switch must say %q:\n%s", tc.attention, out)
			}
			if strings.Contains(out, "golem index") {
				t.Fatalf("golem index reads its own config, so it is no repair for a profile:\n%s", out)
			}
			if strings.Contains(errOut+out, "refresh failed") {
				t.Fatalf("the superseded index job reported a failure:\n%s\n%s", out, errOut)
			}
			// Two chats (call, answer), then nothing: the old servers are done.
			if aChats != 2 || aEmbeds == 0 {
				t.Fatalf("alpha served %d chats and %d embeds", aChats, aEmbeds)
			}
			if _, embeds := b.counts(); (embeds > 0) != tc.betaEmbeds {
				t.Fatalf("beta served %d embeds, want some: %v", embeds, tc.betaEmbeds)
			}
			if sess.retrieval == nil {
				t.Fatal("the retrieve tool was not mounted")
			}
		})
	}
}

// A switch joins the old profile's index job before it returns, so the job
// cannot outlive the profile or blame its closed gate on the index, and starts
// the next one only for a profile with an embedding model.
func TestUseReplacesTheIndexJob(t *testing.T) {
	store, root := newUseWorkspace(t)
	a, b := newUseServer(t, "chat-a", "emb"), newUseServer(t, "chat-b", "emb")
	writeUserProfileFile(t, store, "alpha", useProfileJSON(t, a.URL, "chat-a", withEmbedding("emb")))
	writeUserProfileFile(t, store, "beta", useProfileJSON(t, b.URL, "chat-b", withEmbedding("emb")))
	writeUserProfileFile(t, store, "plain", useProfileJSON(t, b.URL, "chat-b", nil))
	var events []string // written from the session goroutine only
	jobs := 0
	runner := func() func() {
		jobs++
		job := jobs
		events = append(events, fmt.Sprintf("start %d", job))
		return func() { events = append(events, fmt.Sprintf("stop %d", job)) }
	}
	out, _, _ := runUseSessionHooked(t, root, []string{"-profile", "trusted", "-use", "user/alpha"}, runHooks{startAutoIndex: runner},
		useStep{line: "/use user/beta"},
		useStep{line: "/use user/missing"}, // a refused switch leaves the job alone
		useStep{line: "/use user/plain"},
		useStep{line: "/use user/alpha"},
		useStep{line: "/exit"},
	)
	if got, want := strings.Join(events, ", "), "start 1, stop 1, start 2, stop 2, start 3, stop 3"; got != want {
		t.Fatalf("index jobs: %s\nwant: %s\n%s", got, want, out)
	}
}

// With no next job to start, the old one must still be joined before the
// caller closes its gate.
func TestRebindRetrievalWithoutEmbeddingsStopsTheJob(t *testing.T) {
	stopped := false
	sess := &replSession{retrieval: newReadyRetrieve(), indexer: &autoIndexRunner{halt: func() { stopped = true }}}
	problems := sess.rebindRetrieval(t.Context(), flags{}, indexTarget{cfg: &config.Config{}}, false, repairFacts{})
	if !stopped {
		t.Fatal("the old index job is still running")
	}
	if state, has := sess.retrieval.snapshot(); state != retrieveFailed || has {
		t.Fatalf("retrieval state = %v, reader %v, want unavailable", state, has)
	}
	if len(problems) != 1 || !strings.Contains(partsText(problems[0].headline), "no embedding model is configured") {
		t.Fatalf("problems = %+v", problems)
	}
}

// /context totals the whole session, so a switch must not unprice what an
// earlier profile already spent.
func TestUseKeepsEarlierModelPrices(t *testing.T) {
	store, root := newUseWorkspace(t)
	a, b := newUseServer(t, "chat-a"), newUseServer(t, "chat-b")
	priced := func(usd float64) func(map[string]any) {
		return func(doc map[string]any) {
			doc["models"].(map[string]any)["agent"].(map[string]any)["price"] = map[string]any{"input": usd, "output": usd}
		}
	}
	writeUserProfileFile(t, store, "alpha", useProfileJSON(t, a.URL, "chat-a", priced(100_000)))
	writeUserProfileFile(t, store, "beta", useProfileJSON(t, b.URL, "chat-b", priced(200_000)))
	out, _, _ := runUseSession(t, root, []string{"-use", "user/alpha", "-no-session"},
		useStep{line: "hello"}, useStep{line: "/use user/beta"}, useStep{line: "/context"},
		useStep{line: "hello"}, useStep{line: "/context"}, useStep{line: "/exit"},
	)
	// 7 tokens a run: $0.70 on alpha, then $1.40 on beta.
	for _, want := range []string{"est. cost: $0.7000\n", "est. cost: $2.1000\n"} {
		if !strings.Contains(out, want) {
			t.Errorf("want %q in\n%s", want, out)
		}
	}
}

func TestUseSameSelectorKeepsPricesWithTheirProfile(t *testing.T) {
	store, root := newUseWorkspace(t)
	a, b := newUseServer(t, "shared"), newUseServer(t, "shared")
	writeUserProfileFile(t, store, "alpha", useProfileJSON(t, a.URL, "shared", func(doc map[string]any) {
		doc["models"].(map[string]any)["agent"].(map[string]any)["price"] = map[string]any{"input": 100_000, "output": 100_000}
	}))
	writeUserProfileFile(t, store, "beta", useProfileJSON(t, b.URL, "shared", nil))
	out, warnings, _ := runUseSession(t, root, []string{"-use", "user/alpha", "-no-session", "-warn-cost", "0.50", "-max-steps", "2"},
		useStep{line: "hello"}, useStep{line: "/use user/beta"}, useStep{line: "loop"},
		useStep{line: "/context"}, useStep{line: "/use user/alpha"}, useStep{line: "hello"},
		useStep{line: "/context"}, useStep{line: "/exit"},
	)
	// The unpriced tool loop crosses the old rate's threshold on step one.
	if n, _ := b.counts(); n < 2 {
		t.Fatalf("unpriced endpoint served %d calls, want a multi-step turn", n)
	}
	if strings.Contains(warnings, "soft limit $0.50") {
		t.Errorf("unexpected cost warning for an unpriced turn:\n%s", warnings)
	}
	if strings.Count(out, "~$0.70") != 2 || strings.Count(out, "cost n/a") != 1 {
		t.Errorf("want two priced footers and one unpriced footer:\n%s", out)
	}
	// Each priced turn used seven tokens. Neither switch should reprice beta.
	for _, want := range []string{"est. cost: $0.7000 (excludes unpriced: local/shared)", "est. cost: $1.4000 (excludes unpriced: local/shared)"} {
		if !strings.Contains(out, want) {
			t.Errorf("want %q in\n%s", want, out)
		}
	}
}

func TestUseMovesGroundingToTheNewProfile(t *testing.T) {
	store, root := newUseWorkspace(t)
	a, b := newUseServer(t, "chat-a", "emb"), newUseServer(t, "chat-b", "emb")
	judged := func(doc map[string]any) {
		withEmbedding("emb")(doc)
		doc["defaults"].(map[string]any)["extract"], doc["defaults"].(map[string]any)["verify"] = "agent", "agent"
	}
	writeUserProfileFile(t, store, "alpha", useProfileJSON(t, a.URL, "chat-a", judged))
	writeUserProfileFile(t, store, "beta", useProfileJSON(t, b.URL, "chat-b", judged))
	writeUserProfileFile(t, store, "plain", useProfileJSON(t, b.URL, "chat-b", withEmbedding("emb")))

	out, _, sess := runUseSessionHooked(t, root, []string{"-profile", "trusted", "-use", "user/alpha", "-grounding"},
		runHooks{turnGateOptions: []turnGateOption{withTurnGateQuietWindow(0)}},
		useStep{line: "/use user/plain", await: "auto-index ready"},
		useStep{line: "/use user/beta", await: "profile: user/plain"},
		useStep{line: "fetch it", await: "profile: user/beta"},
		useStep{line: "/exit"},
	)
	if !strings.Contains(out, "-grounding had no effect: no extract model is configured") {
		t.Fatalf("switching to a profile without a verifier must say so:\n%s", out)
	}
	if sess.grounding == nil || sess.grounding.rec == nil {
		t.Fatal("grounding did not come back with a profile that has a verifier")
	}
	if chats, _ := a.counts(); chats != 0 {
		t.Fatalf("grounding reached the superseded profile's server %d time(s)", chats)
	}
	if chats, _ := b.counts(); chats <= 2 {
		t.Fatalf("beta served %d chats: the verifier never ran", chats)
	}
}

// The footer's limit and the one that stops the run must be the same number,
// whichever way /use moves it.
func TestUseAppliesTheNewStepLimit(t *testing.T) {
	tests := []struct {
		name         string
		args         []string
		alpha, beta  func(map[string]any)
		wantA, wantB int
	}{
		{"raised", nil, withSteps(3), withSteps(6), 3, 6},
		{"lowered", nil, withSteps(6), withSteps(3), 6, 3},
		{"from the default", nil, nil, withSteps(20), 16, 20},
		{"back to the default", nil, withSteps(20), nil, 20, 16},
		{"typed limit wins", []string{"-max-steps", "4"}, withSteps(3), withSteps(6), 4, 4},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			store, root := newUseWorkspace(t)
			a, b := newUseServer(t, "chat-a"), newUseServer(t, "chat-b")
			writeUserProfileFile(t, store, "alpha", useProfileJSON(t, a.URL, "chat-a", tc.alpha))
			writeUserProfileFile(t, store, "beta", useProfileJSON(t, b.URL, "chat-b", tc.beta))
			// Piped REPL (!stdinTerminal) soft-lands at the step limit without
			// prompting (#946/#947), adding one tool-free wrap-up call.
			out, _, _ := runUseSession(t, root, append([]string{"-use", "user/alpha", "-no-session"}, tc.args...),
				useStep{line: "loop"},
				useStep{line: "/use user/beta"},
				useStep{line: "loop"},
				useStep{line: "/exit"},
			)
			if got, _ := a.counts(); got != tc.wantA+1 {
				t.Errorf("alpha ran %d steps, want %d (including wrap-up)\n%s", got, tc.wantA+1, out)
			}
			if got, _ := b.counts(); got != tc.wantB+1 {
				t.Errorf("beta ran %d steps, want %d (including wrap-up)\n%s", got, tc.wantB+1, out)
			}
			if last := fmt.Sprintf("step %d/%d", tc.wantB, tc.wantB); !strings.Contains(out, last) {
				t.Errorf("the footer never reached %q\n%s", last, out)
			}
		})
	}
}

func TestUseRefusalNamesTheRefusedProfilesFile(t *testing.T) {
	store, root := newUseWorkspace(t)
	a := newUseServer(t, "chat-a")
	down := httptest.NewServer(http.NotFoundHandler())
	down.Close()
	writeUserProfileFile(t, store, "alpha", useProfileJSON(t, a.URL, "chat-a", nil))
	writeUserProfileFile(t, store, "beta", useProfileJSON(t, down.URL, "chat-b", nil))
	out, _, sess := runUseSession(t, root, []string{"-use", "user/alpha", "-no-session"}, useStep{line: "/use user/beta"}, useStep{line: "/exit"})
	_, refusal, found := strings.Cut(out, "profile unchanged:")
	if !found || !strings.Contains(refusal, "beta.json") || strings.Contains(refusal, "alpha.json") {
		t.Fatalf("the repair must name beta's file, the one to edit:\n%s", out)
	}
	if sess.activeProfileID != "user/alpha" {
		t.Fatalf("active profile = %q after a refused switch", sess.activeProfileID)
	}
}

// Startup lists a profile's server problems and its delegate and dispatch
// models. A switch onto the same profile must not know less.
func TestUseReportsServerProblemsAndRefreshesStatus(t *testing.T) {
	store, root := newUseWorkspace(t)
	a, b := newUseServer(t, "chat-a", "code-a"), newUseServer(t, "chat-b", "code-b")
	down := httptest.NewServer(http.NotFoundHandler())
	down.Close()
	routed := func(code string) func(map[string]any) {
		return func(doc map[string]any) {
			doc["models"].(map[string]any)["coding"] = map[string]any{"name": code, "provider": "local", "type": "dense", "context_window": 32768, "capabilities": []string{"chat", "stream", "tool_call"}}
			doc["golem"] = map[string]any{"delegate": true, "delegate_role": "coding", "dispatch": true, "dispatch_role": "coding"}
		}
	}
	writeUserProfileFile(t, store, "alpha", useProfileJSON(t, a.URL, "chat-a", routed("code-a")))
	writeUserProfileFile(t, store, "beta", useProfileJSON(t, b.URL, "chat-b", routed("code-b")))
	writeUserProfileFile(t, store, "side", useProfileJSON(t, b.URL, "chat-b", func(doc map[string]any) {
		doc["providers"].(map[string]any)["side"] = map[string]any{"base_url": down.URL, "api_format": "openai-compat"}
		doc["models"].(map[string]any)["sum"] = map[string]any{"name": "sum", "provider": "side", "type": "dense", "context_window": 8192, "capabilities": []string{"chat", "stream"}}
		doc["defaults"].(map[string]any)["summarize"] = "sum"
	}))
	out, _, _ := runUseSession(t, root, []string{"-profile", "trusted", "-use", "user/alpha", "-no-session", "-no-rag"},
		useStep{line: "/use user/beta"}, useStep{line: "/status"},
		useStep{line: "/use user/side"}, useStep{line: "/status"},
		useStep{line: "/use user/beta"}, useStep{line: "/status"},
		useStep{line: "/exit"},
	)
	parts := strings.Split(out, "\nprofile: user/")
	if len(parts) != 4 {
		t.Fatalf("want 3 switches, got %d:\n%s", len(parts)-1, out)
	}
	const problem = "side refused the connection"
	for i, want := range []struct {
		lines   []string
		problem bool
	}{
		{[]string{"delegate: enabled -> local/code-b", "dispatch: enabled -> local/code-b"}, false},
		{nil, true},
		{[]string{"delegate: enabled -> local/code-b", "dispatch: enabled -> local/code-b"}, false},
	} {
		status := parts[i+1]
		for _, l := range want.lines {
			if !strings.Contains(status, l) {
				t.Errorf("switch %d: /status lacks %q:\n%s", i+1, l, status)
			}
		}
		if strings.Contains(status, "code-a") || (want.lines == nil && strings.Contains(status, ": enabled -> ")) {
			t.Errorf("switch %d: /status describes tools of an earlier profile:\n%s", i+1, status)
		}
		// The switch prints its problems just before its "profile:" line.
		if switched := parts[i]; strings.Contains(switched[strings.LastIndex(switched, "model servers"):], problem) != want.problem {
			t.Errorf("switch %d: reported %q = %v, want %v:\n%s", i+1, problem, !want.problem, want.problem, switched)
		}
		status, _, _ = strings.Cut(status, "golem> ── model servers") // the next switch
		if _, attention, _ := strings.Cut(status, "needs attention"); strings.Contains(attention, problem) != want.problem {
			t.Errorf("switch %d: /status problem = %v, want %v:\n%s", i+1, !want.problem, want.problem, status)
		}
	}
}

func TestReadyRetrieveRetarget(t *testing.T) {
	newReader := func(closed *int, err error) *retrievalReader {
		return newRetrievalReader(&agenttools.Retrieve{}, func() error { *closed++; return err })
	}
	var a, b, late int
	r := newReadyRetrieve()
	r.markFailed()
	r.retarget(newReader(&a, nil), false)
	if state, has := r.snapshot(); state != retrieveReady || !has {
		t.Fatalf("a new bundle's reader must clear a failed state: %v %v", state, has)
	}
	tool, release, _ := r.acquire(t.Context())
	if tool == nil {
		t.Fatal("reader not served")
	}
	r.retarget(nil, true)
	if _, _, warming := r.acquire(t.Context()); !warming || a != 0 {
		t.Fatalf("warming = %v, admitted reader closed %d time(s) while in use", warming, a)
	}
	release()
	if !r.install(newReader(&b, errors.New("close failed"))) {
		t.Fatal("the restarted job's generation was rejected")
	}
	r.retarget(nil, false)
	if tool, _, warming := r.acquire(t.Context()); tool != nil || warming {
		t.Fatal("a profile with no index must be unavailable, not warming")
	}
	if err := r.close(); err == nil || a != 1 || b != 1 {
		t.Fatalf("close = %v, readers closed %d and %d time(s)", err, a, b)
	}
	r.retarget(newReader(&late, nil), true)
	if late != 1 {
		t.Fatal("a reader arriving after close was not closed")
	}
}

func TestSavedDefaultShadowedByEnvironment(t *testing.T) {
	store := withIsolatedProfileStore(t)
	srv := newUseServer(t, "chat-a")
	writeUserProfileFile(t, store, "alpha", useProfileJSON(t, srv.URL, "chat-a", nil))
	for _, set := range []bool{false, true} {
		t.Run(fmt.Sprint(set), func(t *testing.T) {
			t.Setenv("GO_LLM_CONFIG", "elsewhere.json")
			if !set {
				if err := os.Unsetenv("GO_LLM_CONFIG"); err != nil {
					t.Fatal(err)
				}
			}
			for _, args := range [][]string{{"user/alpha"}, nil} {
				var out, errOut strings.Builder
				if err := runUse(t.Context(), args, &out, &errOut); err != nil {
					t.Fatal(err)
				}
				if got := strings.Contains(errOut.String(), "GO_LLM_CONFIG is set"); got != set || strings.Contains(out.String(), "note:") {
					t.Fatalf("golem use %v: note on stderr = %v, want %v\nstdout:\n%s", args, got, set, out.String())
				}
			}
		})
	}
	if id, err := profiles.NewStore(store).Active(t.Context()); err != nil || id != "user/alpha" {
		t.Fatalf("saved default = %q, %v", id, err)
	}
}

func TestConfigRepairPathOfCuratedProfile(t *testing.T) {
	doc, err := profiles.NewStore(t.TempDir()).Load(t.Context(), "curated/local")
	if err != nil {
		t.Fatal(err)
	}
	if got := configRepairPath(doc.Origin(), true); got != "" {
		t.Fatalf("repair path of a built-in profile = %q; there is no file to edit", got)
	}
	file := filepath.Join(t.TempDir(), "alpha.json")
	if got := configRepairPath(config.Origin{Source: config.OriginProfile, Path: file}, true); got != file {
		t.Fatalf("repair path of a user profile = %q, want %q", got, file)
	}
}

// A profile and a recipe are both files a repository can carry, so one bound
// covers both.
func TestGolemMaxStepsSharesTheRecipeLimit(t *testing.T) {
	for _, n := range []int{recipe.MaxStepsLimit, recipe.MaxStepsLimit + 1} {
		_, err := config.NewDocumentFromBytes([]byte(useProfileJSON(t, "http://127.0.0.1:1", "chat", withSteps(n))), config.Origin{Source: config.OriginExplicit})
		if ok := err == nil; ok != (n <= recipe.MaxStepsLimit) {
			t.Errorf("golem.max_steps %d: accepted = %v (%v)", n, ok, err)
		}
	}
}
