package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kstruzzieri/go-llm/agent"
	"github.com/kstruzzieri/go-llm/config"
	"github.com/kstruzzieri/go-llm/conversation"
	"github.com/kstruzzieri/go-llm/internal/providerbootstrap"
	"github.com/kstruzzieri/go-llm/profiles"
	"github.com/kstruzzieri/go-llm/provider"
)

// scriptedEscalateServer is a flexible OpenAI-compatible mock server that
// records raw HTTP request bodies and lets tests script replies, tool calls,
// errors, or cancellations per request.
type scriptedEscalateServer struct {
	srv      *httptest.Server
	mu       sync.Mutex
	requests []string
	handler  func(callIndex int, body string, w http.ResponseWriter, r *http.Request)
	calls    int
}

func newScriptedEscalateServer(t *testing.T, modelID string, fn func(callIndex int, body string, w http.ResponseWriter, r *http.Request)) *scriptedEscalateServer {
	t.Helper()
	s := &scriptedEscalateServer{handler: fn}
	s.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/models":
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"object": "list",
				"data":   []map[string]any{{"id": modelID, "object": "model"}},
			})
		case "/v1/chat/completions":
			raw, _ := io.ReadAll(r.Body)
			body := string(raw)
			s.mu.Lock()
			idx := s.calls
			s.calls++
			s.requests = append(s.requests, body)
			h := s.handler
			s.mu.Unlock()
			if h != nil {
				h(idx, body, w, r)
				return
			}
			writeEscalateChatReply(w, modelID, "ok", 10, 5)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(s.srv.Close)
	return s
}

func (s *scriptedEscalateServer) requestBodies() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]string, len(s.requests))
	copy(out, s.requests)
	return out
}

func writeEscalateChatReply(w http.ResponseWriter, modelID, content string, promptTok, compTok int) {
	w.Header().Set("Content-Type", "text/event-stream")
	chunk, _ := json.Marshal(map[string]any{
		"id":      "chatcmpl-esc",
		"object":  "chat.completion.chunk",
		"model":   modelID,
		"choices": []map[string]any{{"index": 0, "delta": map[string]any{"role": "assistant", "content": content}, "finish_reason": "stop"}},
		"usage":   map[string]any{"prompt_tokens": promptTok, "completion_tokens": compTok, "total_tokens": promptTok + compTok},
	})
	_, _ = w.Write([]byte("data: " + string(chunk) + "\n\ndata: [DONE]\n\n"))
}

func writeEscalateToolCall(w http.ResponseWriter, modelID, callID, toolName, argsJSON string, promptTok, compTok int) {
	w.Header().Set("Content-Type", "text/event-stream")
	chunk, _ := json.Marshal(map[string]any{
		"id":     "chatcmpl-esc-tool",
		"object": "chat.completion.chunk",
		"model":  modelID,
		"choices": []map[string]any{{
			"index": 0,
			"delta": map[string]any{
				"role": "assistant",
				"tool_calls": []map[string]any{{
					"index": 0,
					"id":    callID,
					"type":  "function",
					"function": map[string]any{
						"name":      toolName,
						"arguments": argsJSON,
					},
				}},
			},
			"finish_reason": "tool_calls",
		}},
		"usage": map[string]any{"prompt_tokens": promptTok, "completion_tokens": compTok, "total_tokens": promptTok + compTok},
	})
	_, _ = w.Write([]byte("data: " + string(chunk) + "\n\ndata: [DONE]\n\n"))
}

func TestResolveEscalateTarget(t *testing.T) {
	storeRoot := withIsolatedProfileStore(t)
	ctx := t.Context()

	dummyProfile := `{"providers":{"local":{"base_url":"http://127.0.0.1:8081","api_format":"openai-compat"}},"models":{"agent":{"name":"m","provider":"local","type":"dense","context_window":32768,"capabilities":["chat","stream","tool_call"]}},"defaults":{"agent":"agent"}}`
	writeUserProfileFile(t, storeRoot, "cloud-claude", dummyProfile)
	writeUserProfileFile(t, storeRoot, "local", dummyProfile) // collides with curated/local for ambiguity test

	store := profiles.NewStore(storeRoot)
	effWithDefault, err := providerbootstrap.Materialize(&config.Config{
		Providers: map[string]config.ProviderConfig{"local": {BaseURL: "http://127.0.0.1:8081", APIFormat: "openai-compat"}},
		Golem:     &config.GolemDefaults{EscalationProfile: "user/cloud-claude"},
	}, "", "", "")
	if err != nil {
		t.Fatal(err)
	}
	effNoDefault, err := providerbootstrap.Materialize(&config.Config{
		Providers: map[string]config.ProviderConfig{"local": {BaseURL: "http://127.0.0.1:8081", APIFormat: "openai-compat"}},
	}, "", "", "")
	if err != nil {
		t.Fatal(err)
	}

	sessWithDefault := &replSession{selection: modelSelection{effective: effWithDefault}}
	sessNoDefault := &replSession{selection: modelSelection{effective: effNoDefault}}

	cases := []struct {
		name       string
		sess       *replSession
		line       string
		wantID     profiles.ID
		wantPrompt string
		wantErrSub string
	}{
		{
			name:   "bare /escalate uses default golem.escalation_profile",
			sess:   sessWithDefault,
			line:   "/escalate",
			wantID: "user/cloud-claude",
		},
		{
			name:       "prompt without profile ID uses default escalation_profile",
			sess:       sessWithDefault,
			line:       "/escalate fix the failing test",
			wantID:     "user/cloud-claude",
			wantPrompt: "fix the failing test",
		},
		{
			name:       "explicit qualified user profile with prompt",
			sess:       sessNoDefault,
			line:       "/escalate user/cloud-claude inspect race condition",
			wantID:     "user/cloud-claude",
			wantPrompt: "inspect race condition",
		},
		{
			name:   "explicit qualified curated profile without prompt",
			sess:   sessNoDefault,
			line:   "/escalate curated/local",
			wantID: "curated/local",
		},
		{
			name:       "unqualified unique slug resolves to user profile",
			sess:       sessNoDefault,
			line:       "/escalate cloud-claude debug this",
			wantID:     "user/cloud-claude",
			wantPrompt: "debug this",
		},
		{
			name:       "ambiguous unqualified slug fails closed",
			sess:       sessWithDefault,
			line:       "/escalate local fix test",
			wantErrSub: "ambiguous between curated/local and user/local",
		},
		{
			name:       "double dash forces default escalation profile",
			sess:       sessWithDefault,
			line:       "/escalate -- local fix test",
			wantID:     "user/cloud-claude",
			wantPrompt: "local fix test",
		},
		{
			name:       "malformed qualified profile fails closed",
			sess:       sessWithDefault,
			line:       "/escalate user/BAD!ID fix",
			wantErrSub: "invalid Model Profile ID",
		},
		{
			name:       "no default configured with bare /escalate fails closed",
			sess:       sessNoDefault,
			line:       "/escalate",
			wantErrSub: "no escalation profile configured",
		},
		{
			name:       "no default configured with unknown single slug fails closed",
			sess:       sessNoDefault,
			line:       "/escalate nonexistent-slug",
			wantErrSub: "no Model Profile matched",
		},
		{
			name:       "explicit qualified missing profile still returns ID for fail-closed Load",
			sess:       sessWithDefault,
			line:       "/escalate user/missing-prof fix",
			wantID:     "user/missing-prof",
			wantPrompt: "fix",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			id, prompt, err := resolveEscalateTarget(ctx, store, tc.sess, tc.line)
			if tc.wantErrSub != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErrSub) {
					t.Fatalf("resolveEscalateTarget(%q) = (%q, %q, %v), want error containing %q", tc.line, id, prompt, err, tc.wantErrSub)
				}
				return
			}
			if err != nil {
				t.Fatalf("resolveEscalateTarget(%q) unexpected error: %v", tc.line, err)
			}
			if id != tc.wantID || prompt != tc.wantPrompt {
				t.Fatalf("resolveEscalateTarget(%q) = (%q, %q), want (%q, %q)", tc.line, id, prompt, tc.wantID, tc.wantPrompt)
			}
		})
	}
}

func TestREPLEscalateSingleTurnAutoReturnAndForeignExposureRetention(t *testing.T) {
	storeRoot := withIsolatedProfileStore(t)
	ctx := t.Context()

	t.Setenv("XDG_DATA_HOME", t.TempDir())
	t.Setenv("TEST_ESC_BASE_KEY", "syn-base-secret-943-aaa")
	t.Setenv("TEST_ESC_CLOUD_KEY", "syn-cloud-secret-943-bbb")

	wsRoot := t.TempDir()
	if err := os.WriteFile(filepath.Join(wsRoot, "hello.txt"), []byte("hello from workspace\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	primarySrv := newScriptedEscalateServer(t, "primary-m", func(_ int, _ string, w http.ResponseWriter, _ *http.Request) {
		writeEscalateChatReply(w, "primary-m", "reply-from-primary", 10, 4)
	})

	// Escalation server behavior:
	// call 0: invoke read_file tool on hello.txt (proves tool-capable escalation turn)
	// call 1: reply after reading hello.txt
	// call 2: return HTTP 500 error (tests error auto-return & ForeignExposure retention)
	escSrv := newScriptedEscalateServer(t, "cloud-m", func(callIndex int, body string, w http.ResponseWriter, _ *http.Request) {
		switch callIndex {
		case 0:
			writeEscalateToolCall(w, "cloud-m", "call-read-1", "read_file", `{"path":"hello.txt"}`, 15, 5)
		case 1:
			if !strings.Contains(body, "hello from workspace") {
				t.Errorf("escalation step 2 did not receive read_file output; body:\n%s", body)
			}
			writeEscalateChatReply(w, "cloud-m", "reply-from-cloud-after-tool", 25, 8)
		default:
			http.Error(w, "synthetic upstream failure", http.StatusInternalServerError)
		}
	})

	primaryProf := `{
		"providers": {"local": {"base_url": "` + primarySrv.srv.URL + `", "api_format": "openai-compat", "api_key": "${TEST_ESC_BASE_KEY}"}},
		"models": {"agent": {"name": "primary-m", "provider": "local", "type": "dense", "context_window": 32768, "capabilities": ["chat", "stream", "tool_call"]}},
		"defaults": {"agent": "agent"},
		"golem": {"escalation_profile": "user/cloud", "warn_tokens": 500000, "warn_cost_usd": 1.50, "max_steps": 14}
	}`
	cloudProf := `{
		"providers": {"cloud": {"base_url": "` + escSrv.srv.URL + `", "api_format": "openai-compat", "api_key": "${TEST_ESC_CLOUD_KEY}"}},
		"models": {"agent": {"name": "cloud-m", "provider": "cloud", "type": "dense", "context_window": 65536, "capabilities": ["chat", "stream", "tool_call"]}},
		"defaults": {"agent": "agent"},
		"golem": {"warn_tokens": 250000, "warn_cost_usd": 0.75, "max_steps": 22}
	}`
	writeUserProfileFile(t, storeRoot, "primary", primaryProf)
	writeUserProfileFile(t, storeRoot, "cloud", cloudProf)

	stdinR, stdinW, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	stdoutF, err := os.CreateTemp(t.TempDir(), "stdout")
	if err != nil {
		t.Fatal(err)
	}
	stderrF, err := os.CreateTemp(t.TempDir(), "stderr")
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		_ = stdinR.Close()
		_ = stdoutF.Close()
		_ = stderrF.Close()
	}()

	script := strings.Join([]string{
		"initial primary turn",
		"/escalate read hello.txt and summarize",
		"follow-up primary turn",
		"/new",
		"/escalate user/cloud trigger provider error",
		"/grants",
		"primary turn after failed escalation",
		"/exit",
	}, "\n") + "\n"
	go func() {
		_, _ = stdinW.WriteString(script)
		_ = stdinW.Close()
	}()

	var observedSess *replSession
	err = run(
		[]string{
			"-root", wsRoot, "-profile", "trusted", "-use", "user/primary",
			"-strict-approval", "-no-rag", "-no-auto-index", "-no-memory",
			"-no-git-context", "-no-project-context", "-no-editor", "-no-color",
			"-no-probe", "-no-cap-probe",
		},
		stdinR, stdoutF, stderrF,
		runHooks{
			afterSessionReady: func(s *replSession) error {
				observedSess = s
				return nil
			},
		},
	)
	if err != nil {
		stderrBytes, _ := os.ReadFile(stderrF.Name())
		t.Fatalf("run failed: %v\nstderr:\n%s", err, string(stderrBytes))
	}

	// The escalation turn ran on its own caller and bundle: its completed
	// tool call and reply are recorded under the escalation endpoint (#741).
	requireObservedRun(t, "the escalated turn", wsRoot, escSrv.srv.URL, "cloud-m")
	if caps := observedRunCaps(t, wsRoot, escSrv.srv.URL, "cloud-m"); !slices.Contains(caps, "tool_call") {
		t.Errorf("escalated turn's observed capabilities = %v, want tool_call from its completed read_file call", caps)
	}
	requireObservedRun(t, "the primary turns", wsRoot, primarySrv.srv.URL, "primary-m")

	stdoutBytes, err := os.ReadFile(stdoutF.Name())
	if err != nil {
		t.Fatal(err)
	}
	out := string(stdoutBytes)

	for _, want := range []string{
		"reply-from-primary",
		"escalating to user/cloud (single turn)...",
		"reply-from-cloud-after-tool",
		"exposure: foreign (escalate)",
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("output missing %q.\nfull output:\n%s", want, out)
		}
	}
	// Primary server must have handled all 3 primary turns (initial, follow-up, after failed escalation).
	if got := len(primarySrv.requestBodies()); got != 3 {
		t.Fatalf("primary server requests = %d, want 3 (auto-return after success and error)", got)
	}
	// .active.json MUST NOT have been created or modified.
	activeID, aerr := profiles.NewStore(storeRoot).Active(ctx)
	if aerr != nil || activeID != "" {
		t.Fatalf(".active.json modified by /escalate: (%q, %v), want empty", activeID, aerr)
	}
	// Primary session metadata & guardrails MUST remain unchanged.
	if observedSess.activeProfileID != "user/primary" {
		t.Fatalf("activeProfileID = %q, want user/primary", observedSess.activeProfileID)
	}
	if observedSess.warnTokens != 500000 || observedSess.warnCostUSD != 1.50 {
		t.Fatalf("primary guardrails mutated: tokens=%d cost=%v", observedSess.warnTokens, observedSess.warnCostUSD)
	}
	if observedSess.maxSteps != 14 {
		t.Fatalf("primary maxSteps mutated: %d, want 14", observedSess.maxSteps)
	}
	if observedSess.lastModel != "local/primary-m" {
		t.Fatalf("primary lastModel = %q, want local/primary-m (escalation must not overwrite)", observedSess.lastModel)
	}
	// Primary secretMatcher MUST NOT have been mutated to hold the escalation key.
	if observedSess.secretMatcher("syn-cloud-secret-943-bbb") {
		t.Fatal("primary sess.secretMatcher was mutated with escalation secret")
	}
}

func TestREPLEscalateRetainsExposureAndAutoReturnsOnCancellation(t *testing.T) {
	storeRoot := withIsolatedProfileStore(t)
	ctx := t.Context()

	t.Setenv("XDG_DATA_HOME", t.TempDir())
	wsRoot := t.TempDir()

	primarySrv := newScriptedEscalateServer(t, "primary-m", func(_ int, _ string, w http.ResponseWriter, _ *http.Request) {
		writeEscalateChatReply(w, "primary-m", "primary-ok", 10, 4)
	})

	inFlight := make(chan struct{})
	escSrv := newScriptedEscalateServer(t, "cloud-m", func(_ int, _ string, w http.ResponseWriter, r *http.Request) {
		close(inFlight)
		<-r.Context().Done()
	})

	primaryProf := `{
		"providers": {"local": {"base_url": "` + primarySrv.srv.URL + `", "api_format": "openai-compat"}},
		"models": {"agent": {"name": "primary-m", "provider": "local", "type": "dense", "context_window": 32768, "capabilities": ["chat", "stream", "tool_call"]}},
		"defaults": {"agent": "agent"},
		"golem": {"escalation_profile": "user/cloud"}
	}`
	cloudProf := `{
		"providers": {"cloud": {"base_url": "` + escSrv.srv.URL + `", "api_format": "openai-compat"}},
		"models": {"agent": {"name": "cloud-m", "provider": "cloud", "type": "dense", "context_window": 32768, "capabilities": ["chat", "stream", "tool_call"]}},
		"defaults": {"agent": "agent"}
	}`
	writeUserProfileFile(t, storeRoot, "primary", primaryProf)
	writeUserProfileFile(t, storeRoot, "cloud", cloudProf)

	sess := buildEscalationTestSession(t, wsRoot, "user/primary", false, true)
	interrupts := make(chan struct{}, 1)
	sess.interrupts = interrupts

	go func() {
		<-inFlight
		interrupts <- struct{}{}
	}()

	var out bytes.Buffer
	handleEscalate(ctx, &out, sess, "/escalate do slow work")
	if !strings.Contains(out.String(), "canceled") {
		t.Fatalf("expected canceled output, got:\n%s", out.String())
	}

	// ForeignExposure: "escalate" MUST be retained on the conversation after cancellation.
	exp, err := sess.runtime.ThreadExposure(ctx, sess.session.id)
	if err != nil {
		t.Fatalf("ThreadExposure: %v", err)
	}
	wantExp := agent.Exposure{Recorded: true, Foreign: true, First: "escalate"}
	if exp != wantExp {
		t.Fatalf("ThreadExposure after cancel = %+v, want %+v", exp, wantExp)
	}

	// Primary profile MUST be restored immediately so the next turn routes to primarySrv.
	out.Reset()
	res, err := runOnce(ctx, &out, nil, sess, "back on primary", nil)
	if err != nil || res.Answer != "primary-ok" {
		t.Fatalf("primary turn after canceled escalation = (%q, %v), want primary-ok", res.Answer, err)
	}
	if len(primarySrv.requestBodies()) != 1 {
		t.Fatalf("primary server calls = %d, want 1", len(primarySrv.requestBodies()))
	}
}

func TestREPLEscalateIsolatedDestinationGateTOFUAndGrantsClear(t *testing.T) {
	storeRoot := withIsolatedProfileStore(t)
	ctx := t.Context()

	t.Setenv("XDG_DATA_HOME", t.TempDir())
	t.Setenv("TEST_ESC_TOFU_KEY", "syn-tofu-secret-943")
	wsRoot := t.TempDir()

	primarySrv := newScriptedEscalateServer(t, "primary-m", func(_ int, _ string, w http.ResponseWriter, _ *http.Request) {
		writeEscalateChatReply(w, "primary-m", "primary-ok", 10, 4)
	})
	primaryProf := `{
		"providers": {"local": {"base_url": "` + primarySrv.srv.URL + `", "api_format": "openai-compat"}},
		"models": {"agent": {"name": "primary-m", "provider": "local", "type": "dense", "context_window": 32768, "capabilities": ["chat", "stream", "tool_call"]}},
		"defaults": {"agent": "agent"}
	}`
	// Non-loopback remote URL (never actually dialed when denied or checked at admission).
	remoteEnvProf := `{
		"providers": {"cloud": {"base_url": "https://api.escalate.example.invalid", "api_format": "openai-compat", "api_key": "${TEST_ESC_TOFU_KEY}"}},
		"models": {"agent": {"name": "cloud-m", "provider": "cloud", "type": "dense", "context_window": 32768, "capabilities": ["chat", "stream", "tool_call"]}},
		"defaults": {"agent": "agent"}
	}`
	remoteLitProf := `{
		"providers": {"cloud": {"base_url": "https://api.literal.example.invalid", "api_format": "openai-compat", "api_key": "syn-literal-key-943"}},
		"models": {"agent": {"name": "cloud-m", "provider": "cloud", "type": "dense", "context_window": 32768, "capabilities": ["chat", "stream", "tool_call"]}},
		"defaults": {"agent": "agent"}
	}`
	writeUserProfileFile(t, storeRoot, "primary", primaryProf)
	writeUserProfileFile(t, storeRoot, "remote-env", remoteEnvProf)
	writeUserProfileFile(t, storeRoot, "remote-lit", remoteLitProf)

	t.Run("non-TTY piped REPL fails closed without touching primary destAdmission", func(t *testing.T) {
		sess := buildEscalationTestSession(t, wsRoot, "user/primary", false, false)
		sess.stdinTerminal = false
		cloudDest := admDest(t, "cloud", "https://api.escalate.example.invalid")

		var out bytes.Buffer
		handleEscalate(ctx, &out, sess, "/escalate user/remote-env solve it")
		if !strings.Contains(out.String(), "escalation failed:") || !strings.Contains(out.String(), "https://api.escalate.example.invalid") {
			t.Fatalf("expected non-TTY destination denial naming remote URL, got:\n%s", out.String())
		}
		if sess.destAdmission.grantedPolicy().Permits(cloudDest) {
			t.Fatal("primary destAdmission gained escalation remote destination on failed escalation")
		}
		if len(sess.sessionRemoteGrants) != 0 {
			t.Fatalf("primary sessionRemoteGrants mutated: %+v", sess.sessionRemoteGrants)
		}
	})

	t.Run("TTY TOFU remembers [a], honors /grants clear suppression, excludes literal key, and keeps primary destAdmission untouched", func(t *testing.T) {
		sess := buildEscalationTestSession(t, wsRoot, "user/primary", false, false)
		tofuStore, _, _ := testTOFUStore(t)
		sess.tofuStore = tofuStore
		sess.stdinTerminal = true

		// 1. Literal-key remote profile MUST NOT offer [a] remember (shows [y/N], not [y/a/N]).
		var prompts []string
		sess.input = &recordingAnswerSource{
			answers: []string{"n"},
			onPrompt: func(p string) {
				prompts = append(prompts, p)
			},
		}
		var out bytes.Buffer
		handleEscalate(ctx, &out, sess, "/escalate user/remote-lit check")
		if len(prompts) != 1 || strings.Contains(prompts[0], "[y/a/N]") {
			t.Fatalf("literal-key prompt = %v, want [y/N] without remember option", prompts)
		}

		// 2. Pure ${ENV} remote profile offers [y/a/N]; answering "a" persists TOFU record
		// without mutating primary sess.destAdmission or sess.sessionRemoteGrants.
		prompts = nil
		sess.input = &recordingAnswerSource{
			answers: []string{"a"},
			onPrompt: func(p string) {
				prompts = append(prompts, p)
			},
		}
		out.Reset()
		// Note: after admission succeeds, bootstrap against .invalid host fails at network/preflight,
		// which is fine — TOFU persistence and isolation are verified right here!
		handleEscalate(ctx, &out, sess, "/escalate user/remote-env check")
		if len(prompts) != 1 || !strings.Contains(prompts[0], "[y/a/N]") {
			t.Fatalf("env-ref prompt = %v, want [y/a/N]", prompts)
		}
		recs, err := tofuStore.List(ctx)
		if err != nil || len(recs) != 1 || recs[0].OriginID != "user/remote-env" {
			t.Fatalf("TOFU records after [a] = (%+v, %v), want 1 record for user/remote-env", recs, err)
		}
		// Primary destAdmission MUST NOT have gained cloud destination!
		cloudDest := admDest(t, "cloud", "https://api.escalate.example.invalid")
		if sess.destAdmission.grantedPolicy().Permits(cloudDest) {
			t.Fatal("primary destAdmission gained escalation remote destination!")
		}
		if len(sess.sessionRemoteGrants) != 0 {
			t.Fatalf("primary sessionRemoteGrants mutated: %+v", sess.sessionRemoteGrants)
		}

		// 3. After /grants clear, TOFU is suppressed for the rest of the process so
		// /escalate user/remote-env MUST prompt again (and fail closed when denied).
		out.Reset()
		dispatchSlash(ctx, &out, sess, "/grants clear")
		prompts = nil
		sess.input = &recordingAnswerSource{
			answers: []string{"n"},
			onPrompt: func(p string) {
				prompts = append(prompts, p)
			},
		}
		out.Reset()
		handleEscalate(ctx, &out, sess, "/escalate user/remote-env check again")
		if len(prompts) != 1 {
			t.Fatalf("prompts after /grants clear = %d, want 1 (TOFU must be suppressed)", len(prompts))
		}
		if !strings.Contains(out.String(), "escalation failed:") {
			t.Fatalf("expected escalation refusal on deny after /grants clear, got:\n%s", out.String())
		}
	})
}

func TestREPLEscalateUnionConfiguredSecretMatcherMandatoryWithoutInterceptors(t *testing.T) {
	storeRoot := withIsolatedProfileStore(t)
	ctx := t.Context()

	const (
		baseSecret = "syn-base-key-943-mandatory-1111"
		escSecret  = "syn-esc-key-943-mandatory-2222"
	)
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	t.Setenv("TEST_UNION_BASE_KEY", baseSecret)
	t.Setenv("TEST_UNION_ESC_KEY", escSecret)

	wsRoot := t.TempDir()
	if err := os.WriteFile(filepath.Join(wsRoot, "leak-base.txt"), []byte("contents: "+baseSecret+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wsRoot, "leak-esc.txt"), []byte("contents: "+escSecret+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	primarySrv := newScriptedEscalateServer(t, "primary-m", func(_ int, _ string, w http.ResponseWriter, _ *http.Request) {
		writeEscalateChatReply(w, "primary-m", "primary-ok", 10, 4)
	})

	var sawBlockedBaseTool, sawBlockedEscTool atomic.Bool
	escToolTarget := "leak-base.txt"
	escSrv := newScriptedEscalateServer(t, "cloud-m", func(callIndex int, body string, w http.ResponseWriter, _ *http.Request) {
		if strings.Contains(body, baseSecret) || strings.Contains(body, escSecret) {
			t.Errorf("secret leaked in outbound request body!")
		}
		if strings.Contains(body, `"role":"tool"`) {
			if strings.Contains(body, "tool result blocked by interceptor configured_secrets (configured_secret)") {
				if escToolTarget == "leak-base.txt" {
					sawBlockedBaseTool.Store(true)
				} else {
					sawBlockedEscTool.Store(true)
				}
			}
			writeEscalateChatReply(w, "cloud-m", "handled-blocked-tool", 10, 4)
			return
		}
		writeEscalateToolCall(w, "cloud-m", "call-1", "read_file", `{"path":"`+escToolTarget+`"}`, 10, 4)
	})

	primaryProf := `{
		"providers": {"local": {"base_url": "` + primarySrv.srv.URL + `", "api_format": "openai-compat", "api_key": "${TEST_UNION_BASE_KEY}"}},
		"models": {"agent": {"name": "primary-m", "provider": "local", "type": "dense", "context_window": 32768, "capabilities": ["chat", "stream", "tool_call"]}},
		"defaults": {"agent": "agent"},
		"golem": {"escalation_profile": "user/cloud"}
	}`
	cloudProf := `{
		"providers": {"cloud": {"base_url": "` + escSrv.srv.URL + `", "api_format": "openai-compat", "api_key": "${TEST_UNION_ESC_KEY}"}},
		"models": {"agent": {"name": "cloud-m", "provider": "cloud", "type": "dense", "context_window": 32768, "capabilities": ["chat", "stream", "tool_call"]}},
		"defaults": {"agent": "agent"}
	}`
	writeUserProfileFile(t, storeRoot, "primary", primaryProf)
	writeUserProfileFile(t, storeRoot, "cloud", cloudProf)

	// Run with interceptors=false to prove union secret screening is MANDATORY!
	sess := buildEscalationTestSession(t, wsRoot, "user/primary", false, false)

	// 1. Base secret in prompt handoff -> refused with zero escalation requests.
	var out bytes.Buffer
	handleEscalate(ctx, &out, sess, "/escalate check "+baseSecret)
	if !strings.Contains(out.String(), "configured credential") || len(escSrv.requestBodies()) != 0 {
		t.Fatalf("base secret in prompt not blocked before wire: out=%q reqs=%d", out.String(), len(escSrv.requestBodies()))
	}

	// 2. Escalation secret in prompt handoff -> refused with zero escalation requests.
	out.Reset()
	handleEscalate(ctx, &out, sess, "/escalate check "+escSecret)
	if !strings.Contains(out.String(), "configured credential") || len(escSrv.requestBodies()) != 0 {
		t.Fatalf("escalation secret in prompt not blocked before wire: out=%q reqs=%d", out.String(), len(escSrv.requestBodies()))
	}

	// 3. Base secret in tool output during escalation turn -> replaced at ingress, never sent to model!
	escToolTarget = "leak-base.txt"
	out.Reset()
	handleEscalate(ctx, &out, sess, "/escalate read the file")
	if !sawBlockedBaseTool.Load() {
		t.Fatalf("expected tool result containing base secret to be blocked by configured_secrets at ingress; out:\n%s", out.String())
	}

	// 4. Escalation secret in tool output during escalation turn -> replaced at ingress, never sent to model!
	escToolTarget = "leak-esc.txt"
	out.Reset()
	handleEscalate(ctx, &out, sess, "/escalate read the other file")
	if !sawBlockedEscTool.Load() {
		t.Fatalf("expected tool result containing escalation secret to be blocked by configured_secrets at ingress; out:\n%s", out.String())
	}

	// 5. Base & escalation secrets in outbound remote HTTP request bodies -> blocked by providerbootstrap ContentGuard + AdditionalContentGuard!
	remoteCfg := &config.Config{
		Providers: map[string]config.ProviderConfig{
			"remote": {BaseURL: "https://api.union-guard.example.invalid", APIFormat: "openai-compat", APIKey: escSecret},
		},
		Models: map[string]config.ModelConfig{
			"agent": {Name: "cloud-m", Provider: "remote", Type: "dense", ContextWindow: 32768},
		},
		Defaults: map[string]string{"agent": "agent"},
	}
	remoteDest := admDest(t, "remote", "https://api.union-guard.example.invalid")
	remoteGate := provider.NewDestinationGate()
	manifest, err := provider.NewDestinationManifest(
		provider.DestinationEdge{Purpose: "agent", Destination: remoteDest},
		provider.DestinationEdge{Purpose: provider.DestinationPurposeModelRefresh, Destination: remoteDest},
	)
	if err != nil {
		t.Fatal(err)
	}
	if err := remoteGate.Install(provider.NewDestinationPolicy(remoteDest), manifest); err != nil {
		t.Fatal(err)
	}
	remoteBundle, err := providerbootstrap.New(ctx, providerbootstrap.Options{
		Config:                 remoteCfg,
		DestinationGate:        remoteGate,
		ActiveProviders:        []string{"remote"},
		SkipInitialRefresh:     true,
		ContentGuard:           true,
		AdditionalContentGuard: sessionBaseSecretMatcher(sess),
	})
	if err != nil {
		t.Fatalf("providerbootstrap.New remote union guard: %v", err)
	}
	defer func() { _ = remoteBundle.Close() }()
	remoteProv, ok := remoteBundle.Providers.Get("remote")
	if !ok {
		t.Fatal("missing remote provider")
	}
	for _, secret := range []string{baseSecret, escSecret} {
		bctx, berr := remoteGate.Bind(ctx, "agent", "remote")
		if berr != nil {
			t.Fatal(berr)
		}
		_, cerr := remoteProv.Chat(bctx, provider.ChatRequest{
			Model:    "cloud-m",
			Messages: []provider.ChatMessage{{Role: "user", Content: "leak " + secret}},
		})
		if !errors.Is(cerr, provider.ErrContentDenied) {
			t.Fatalf("remote outbound Chat with secret returned %v, want provider.ErrContentDenied", cerr)
		}
	}

	// 6. Base & escalation secrets in tool call arguments -> blocked by escalationSecretsInterceptor.
	guard, err := newEscalationSecretsInterceptor(combineSecretMatchers(
		func(s string) bool { return strings.Contains(s, baseSecret) },
		func(s string) bool { return strings.Contains(s, escSecret) },
	))
	if err != nil {
		t.Fatal(err)
	}
	for _, secret := range []string{baseSecret, escSecret} {
		findings, ferr := guard.InspectToolCall(ctx, agent.ToolCallInspection{
			Call: provider.ToolCall{
				ID:       "c1",
				Function: provider.ToolCallFunction{Name: "search", Arguments: json.RawMessage(`{"pattern":"` + secret + `"}`)},
			},
		})
		if ferr != nil || len(findings) != 1 || findings[0].Verdict != agent.VerdictBlock {
			t.Fatalf("InspectToolCall(%q) = (%+v, %v), want VerdictBlock", secret, findings, ferr)
		}
	}
}

func TestREPLEscalateBoundedHandoffExcludesConsultAndIncludesDiffStagedAndFailure(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git unavailable")
	}
	storeRoot := withIsolatedProfileStore(t)
	ctx := t.Context()
	t.Setenv("XDG_DATA_HOME", t.TempDir())

	// Create a real git repo with committed baseline, staged change, unstaged
	// change, and a credential file (.env) change to verify credential withholding.
	wsRoot := t.TempDir()
	runGitTest := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = wsRoot
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=Test", "GIT_AUTHOR_EMAIL=test@example.com",
			"GIT_COMMITTER_NAME=Test", "GIT_COMMITTER_EMAIL=test@example.com",
		)
		if b, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, string(b))
		}
	}
	runGitTest("init")
	if err := os.WriteFile(filepath.Join(wsRoot, "app.go"), []byte("package app\nfunc V() int { return 1 }\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wsRoot, ".env"), []byte("API_TOKEN=old\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	runGitTest("add", "app.go", ".env")
	runGitTest("commit", "-m", "init")

	// Staged change in staged.go
	if err := os.WriteFile(filepath.Join(wsRoot, "staged.go"), []byte("package app\n// STAGED-SENTINEL-943\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	runGitTest("add", "staged.go")
	// Unstaged change in app.go AND .env (credential path)
	if err := os.WriteFile(filepath.Join(wsRoot, "app.go"), []byte("package app\n// UNSTAGED-SENTINEL-943\nfunc V() int { return 2 }\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wsRoot, ".env"), []byte("API_TOKEN=ENV-CREDENTIAL-MUST-NOT-LEAK\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	primarySrv := newScriptedEscalateServer(t, "primary-m", func(_ int, _ string, w http.ResponseWriter, _ *http.Request) {
		writeEscalateChatReply(w, "primary-m", "primary-ok", 10, 4)
	})
	escSrv := newScriptedEscalateServer(t, "cloud-m", func(_ int, _ string, w http.ResponseWriter, _ *http.Request) {
		writeEscalateChatReply(w, "cloud-m", "cloud-fixed", 20, 6)
	})

	primaryProf := `{
		"providers": {"local": {"base_url": "` + primarySrv.srv.URL + `", "api_format": "openai-compat"}},
		"models": {"agent": {"name": "primary-m", "provider": "local", "type": "dense", "context_window": 32768, "capabilities": ["chat", "stream", "tool_call"]}},
		"defaults": {"agent": "agent"},
		"golem": {"escalation_profile": "user/cloud"}
	}`
	cloudProf := `{
		"providers": {"cloud": {"base_url": "` + escSrv.srv.URL + `", "api_format": "openai-compat"}},
		"models": {"agent": {"name": "cloud-m", "provider": "cloud", "type": "dense", "context_window": 32768, "capabilities": ["chat", "stream", "tool_call"]}},
		"defaults": {"agent": "agent"}
	}`
	writeUserProfileFile(t, storeRoot, "primary", primaryProf)
	writeUserProfileFile(t, storeRoot, "cloud", cloudProf)

	sess := buildEscalationTestSession(t, wsRoot, "user/primary", false, false)

	// Seed durable summary + 10 turns (20 messages) in persistent session store so
	// we can verify bounded projection omits old turns while keeping full DB history.
	msgs := make([]conversation.Message, 0, 20)
	for i := 1; i <= 10; i++ {
		msgs = append(msgs,
			conversation.Message{Role: "user", Content: "u-turn-" + strconv.Itoa(i)},
			conversation.Message{Role: "assistant", Content: "a-turn-" + strconv.Itoa(i)},
		)
	}
	rev, err := sess.session.store.Save(ctx, conversation.Conversation{
		ID:             sess.session.id,
		Title:          "seeded",
		Messages:       msgs,
		DurableSummary: &conversation.DurableSummary{Content: "DURABLE-SUMMARY-943", MessageCount: 4},
		Exposure:       agent.Exposure{Recorded: true},
	})
	if err != nil {
		t.Fatal(err)
	}
	sess.session.revision = rev
	sess.session.msgs = msgs
	sess.session.summary = &conversation.DurableSummary{Content: "DURABLE-SUMMARY-943", MessageCount: 4}

	// Seed recent failure evidence.
	sess.recentFailures = []turnFailureEvidence{{summary: "tool verify_command failed: FAIL TestWidget"}}

	// Stage unauthorized /consult advice.
	sess.advisory = &agent.Advisory{
		Source:  "claude-opus",
		Tool:    "claude 2.1.240",
		Model:   "opus",
		Digest:  strings.Repeat("a", 64),
		Content: "UNAUTHORIZED-CONSULT-ADVICE-943",
		Origin:  agent.OriginModel,
	}

	var out bytes.Buffer
	handleEscalate(ctx, &out, sess, "/escalate fix TestWidget")
	if !strings.Contains(out.String(), "cloud-fixed") {
		t.Fatalf("escalation did not complete: %s", out.String())
	}
	if !strings.Contains(out.String(), "omitting staged /consult advice") {
		t.Fatalf("expected staged /consult omission notice, got:\n%s", out.String())
	}

	reqs := escSrv.requestBodies()
	if len(reqs) != 1 {
		t.Fatalf("escalation requests = %d, want 1", len(reqs))
	}
	wire := reqs[0]
	for _, want := range []string{
		"DURABLE-SUMMARY-943",
		"a-turn-10",
		"FAIL TestWidget",
		"UNSTAGED-SENTINEL-943",
		"STAGED-SENTINEL-943",
		mentionWithheldDiffLine,
	} {
		if !strings.Contains(wire, want) {
			t.Errorf("escalation handoff wire missing %q", want)
		}
	}
	for _, forbidden := range []string{
		"a-turn-1\"", // bounded recent turns must omit oldest turns
		"UNAUTHORIZED-CONSULT-ADVICE-943",
		"ENV-CREDENTIAL-MUST-NOT-LEAK",
	} {
		if strings.Contains(wire, forbidden) {
			t.Errorf("escalation handoff wire leaked forbidden %q", forbidden)
		}
	}

	// Staged /consult advice MUST remain intact for the primary session!
	if sess.advisory == nil || sess.advisory.Content != "UNAUTHORIZED-CONSULT-ADVICE-943" {
		t.Fatalf("sess.advisory mutated by /escalate: %+v", sess.advisory)
	}
	// Stored conversation MUST keep all 20 prior messages + the new escalation turn.
	conv, err := sess.session.store.Load(ctx, sess.session.id)
	if err != nil {
		t.Fatal(err)
	}
	if len(conv.Messages) < 22 {
		t.Fatalf("persisted messages = %d, want >= 22 (original 20 + escalation turn)", len(conv.Messages))
	}
}

func TestREPLEscalatePreservesAuthorityModeAndCheckpoints(t *testing.T) {
	storeRoot := withIsolatedProfileStore(t)
	ctx := t.Context()
	t.Setenv("XDG_DATA_HOME", t.TempDir())

	wsRoot := t.TempDir()
	targetPath := filepath.Join(wsRoot, "note.txt")
	if err := os.WriteFile(targetPath, []byte("before\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	primarySrv := newScriptedEscalateServer(t, "primary-m", func(_ int, _ string, w http.ResponseWriter, _ *http.Request) {
		writeEscalateChatReply(w, "primary-m", "primary-ok", 10, 4)
	})
	escSrv := newScriptedEscalateServer(t, "cloud-m", func(callIndex int, body string, w http.ResponseWriter, _ *http.Request) {
		if !strings.Contains(body, `"role":"tool"`) {
			writeEscalateToolCall(w, "cloud-m", "call-write-1", "write_file", `{"path":"note.txt","content":"after-escalate\n"}`, 15, 5)
			return
		}
		writeEscalateChatReply(w, "cloud-m", "wrote-note", 20, 6)
	})

	primaryProf := `{
		"providers": {"local": {"base_url": "` + primarySrv.srv.URL + `", "api_format": "openai-compat"}},
		"models": {"agent": {"name": "primary-m", "provider": "local", "type": "dense", "context_window": 32768, "capabilities": ["chat", "stream", "tool_call"]}},
		"defaults": {"agent": "agent"},
		"golem": {"escalation_profile": "user/cloud"}
	}`
	cloudProf := `{
		"providers": {"cloud": {"base_url": "` + escSrv.srv.URL + `", "api_format": "openai-compat"}},
		"models": {"agent": {"name": "cloud-m", "provider": "cloud", "type": "dense", "context_window": 32768, "capabilities": ["chat", "stream", "tool_call"]}},
		"defaults": {"agent": "agent"}
	}`
	writeUserProfileFile(t, storeRoot, "primary", primaryProf)
	writeUserProfileFile(t, storeRoot, "cloud", cloudProf)

	// Start in Trusted + -allow-write + mode: plan first, then switch to mode: edit,
	// escalate a write_file turn, and verify /undo reverts the escalation write!
	stdinR, stdinW, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	stdoutF, err := os.CreateTemp(t.TempDir(), "stdout")
	if err != nil {
		t.Fatal(err)
	}
	stderrF, err := os.CreateTemp(t.TempDir(), "stderr")
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		_ = stdinR.Close()
		_ = stdoutF.Close()
		_ = stderrF.Close()
	}()

	script := strings.Join([]string{
		"/mode plan",
		"/escalate try writing in plan mode",
		"/mode edit",
		"/escalate write note.txt",
		"/undo",
		"/exit",
	}, "\n") + "\n"
	go func() {
		_, _ = stdinW.WriteString(script)
		_ = stdinW.Close()
	}()

	err = run(
		[]string{
			"-root", wsRoot, "-profile", "trusted", "-allow-write", "-use", "user/primary",
			"-no-rag", "-no-auto-index", "-no-memory", "-no-git-context", "-no-project-context",
			"-no-editor", "-no-color", "-no-probe", "-no-cap-probe",
		},
		stdinR, stdoutF, stderrF,
		runHooks{},
	)
	if err != nil {
		stderrBytes, _ := os.ReadFile(stderrF.Name())
		t.Fatalf("run failed: %v\nstderr:\n%s", err, string(stderrBytes))
	}

	stdoutBytes, err := os.ReadFile(stdoutF.Name())
	if err != nil {
		t.Fatal(err)
	}
	out := string(stdoutBytes)
	// First escalation in mode: plan must NOT have written note.txt; second in mode: edit wrote it
	// and /undo restored "before\n".
	gotBytes, err := os.ReadFile(targetPath)
	if err != nil {
		t.Fatal(err)
	}
	if string(gotBytes) != "before\n" {
		t.Fatalf("note.txt after /undo = %q, want %q\nstdout:\n%s", string(gotBytes), "before\n", out)
	}
	if !strings.Contains(out, "reverted") && !strings.Contains(out, "undid") && !strings.Contains(out, "restored") {
		t.Fatalf("expected /undo confirmation in output:\n%s", out)
	}
	_ = ctx
}

func TestREPLEscalateTurnGateContentionAndGuardrailPrecedence(t *testing.T) {
	storeRoot := withIsolatedProfileStore(t)
	ctx := t.Context()
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	wsRoot := t.TempDir()

	// Primary server is on port A; escalation server is on port B.
	// Simulate primary auto-index embedding on port B (same host+port as escalation server!).
	primarySrv := newScriptedEscalateServer(t, "primary-m", func(_ int, _ string, w http.ResponseWriter, _ *http.Request) {
		writeEscalateChatReply(w, "primary-m", "primary-ok", 10, 4)
	})

	var sawContendedDuringEsc atomic.Bool
	var sessRef *replSession
	escSrv := newScriptedEscalateServer(t, "cloud-m", func(callIndex int, body string, w http.ResponseWriter, _ *http.Request) {
		if sessRef != nil && sessRef.turnGate != nil && sessRef.turnGate.Contended() {
			sawContendedDuringEsc.Store(true)
		}
		if callIndex == 0 {
			// Emit 600 tokens to cross escalation profile's warn_tokens (500) before next call!
			writeEscalateToolCall(w, "cloud-m", "c1", "list", `{}`, 400, 200)
			return
		}
		writeEscalateChatReply(w, "cloud-m", "done-after-guardrail", 10, 5)
	})

	primaryProf := `{
		"providers": {
			"local": {"base_url": "` + primarySrv.srv.URL + `", "api_format": "openai-compat"},
			"emb": {"base_url": "` + escSrv.srv.URL + `", "api_format": "openai-compat"}
		},
		"models": {
			"agent": {"name": "primary-m", "provider": "local", "type": "dense", "context_window": 32768, "capabilities": ["chat", "stream", "tool_call"]},
			"embed": {"name": "emb-m", "provider": "emb", "type": "embedding"}
		},
		"defaults": {"agent": "agent", "embedding": "embed"},
		"golem": {"escalation_profile": "user/cloud", "warn_tokens": 900000, "warn_cost_usd": 5.00}
	}`
	cloudProf := `{
		"providers": {"cloud": {"base_url": "` + escSrv.srv.URL + `", "api_format": "openai-compat"}},
		"models": {"agent": {"name": "cloud-m", "provider": "cloud", "type": "dense", "context_window": 32768, "capabilities": ["chat", "stream", "tool_call"]}},
		"defaults": {"agent": "agent"},
		"golem": {"warn_tokens": 500, "warn_cost_usd": 0}
	}`
	writeUserProfileFile(t, storeRoot, "primary", primaryProf)
	writeUserProfileFile(t, storeRoot, "cloud", cloudProf)

	sess := buildEscalationTestSession(t, wsRoot, "user/primary", false, false)
	sessRef = sess
	// Configure autoIndexEmbChain on port B (escSrv) while primary foreground is on port A (primarySrv).
	sess.autoIndexEmbChain = []string{"emb/emb-m"}
	sess.turnGate = newTurnGate(false, nil, nil, nil, withTurnGateQuietWindow(0), withTurnGateCooldown(0))
	sess.recomputeTurnGateContention()
	if sess.turnGate.Contended() {
		t.Fatal("primary should NOT be contended before escalation (different ports)")
	}

	var stderrBuf bytes.Buffer
	sess.stderr = &stderrBuf
	sess.stdinTerminal = false // piped REPL emits advisory stderr warning on guardrail threshold

	var out bytes.Buffer
	handleEscalate(ctx, &out, sess, "/escalate check workspace")

	// 1. turnGate contention MUST have turned true during escalation and restored to false on return.
	if !sawContendedDuringEsc.Load() {
		t.Fatal("turnGate was not contended during escalation onto auto-index's host+port")
	}
	if sess.turnGate.Contended() {
		t.Fatal("turnGate contention was not restored to false after escalation returned")
	}

	// 2. Escalation profile's warn_tokens=500 must have fired advisory warning,
	//    while primary sess.warnTokens=900000 & sess.warnCostUSD=5.00 remain untouched!
	if !strings.Contains(stderrBuf.String(), "soft limit 500") {
		t.Fatalf("expected escalation profile guardrail warning (soft limit 500), got stderr:\n%s", stderrBuf.String())
	}
	if sess.warnTokens != 900000 || sess.warnCostUSD != 5.00 {
		t.Fatalf("primary guardrails mutated: tokens=%d cost=%v", sess.warnTokens, sess.warnCostUSD)
	}

	// 3. Explicit CLI override beats escalation profile guardrail (CLI > escalation > built-in).
	sess.cliFlags.warnTokensSet = true
	sess.cliFlags.warnTokens = 0 // explicit CLI disables token warning
	stderrBuf.Reset()
	out.Reset()
	escSrv.mu.Lock()
	escSrv.calls = 0
	escSrv.mu.Unlock()
	handleEscalate(ctx, &out, sess, "/escalate check workspace with CLI override")
	if strings.Contains(stderrBuf.String(), "soft limit") {
		t.Fatalf("explicit CLI -warn-tokens 0 did not beat escalation profile guardrail; stderr:\n%s", stderrBuf.String())
	}
}

// recordingAnswerSource implements lineSource for interactive prompt assertions.
type recordingAnswerSource struct {
	answers  []string
	idx      int
	onPrompt func(string)
}

func (r *recordingAnswerSource) ReadGoal(context.Context, string) (string, bool, error) {
	return "", false, nil
}
func (r *recordingAnswerSource) ReadAnswer(_ context.Context, prompt string) (string, bool, error) {
	if r.onPrompt != nil {
		r.onPrompt(prompt)
	}
	if r.idx >= len(r.answers) {
		return "", false, nil
	}
	ans := r.answers[r.idx]
	r.idx++
	return ans, true, nil
}
func (r *recordingAnswerSource) RecordGoal(string)  {}
func (r *recordingAnswerSource) IdleDisplay(string) {}
func (r *recordingAnswerSource) Close() error       { return nil }

// buildEscalationTestSession boots a real replSession through main.run's setup
// (using -use) and exits the REPL immediately so tests can invoke handleEscalate
// and runOnce directly on a fully wired session.
func buildEscalationTestSession(t *testing.T, wsRoot, profileID string, interceptors, strict bool) *replSession {
	t.Helper()
	stdinR, stdinW, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	stdoutF, err := os.CreateTemp(t.TempDir(), "stdout")
	if err != nil {
		t.Fatal(err)
	}
	stderrF, err := os.CreateTemp(t.TempDir(), "stderr")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = stdinR.Close()
		_ = stdoutF.Close()
		_ = stderrF.Close()
	})
	// Keep session alive by running inside a goroutine? No: run() closes runtime
	// on exit, so instead we use a custom stop channel or run a minimal hook!
	// Better: keep stdin open until t.Cleanup closes stdinW, and wait for
	// afterSessionReady before returning sess!
	args := []string{
		"-root", wsRoot, "-profile", "trusted", "-use", profileID,
		"-no-rag", "-no-auto-index", "-no-memory", "-no-git-context",
		"-no-project-context", "-no-editor", "-no-color", "-no-probe", "-no-cap-probe",
	}
	if interceptors {
		args = append(args, "-interceptors")
	}
	if strict {
		args = append(args, "-strict-approval")
	}

	ready := make(chan *replSession, 1)
	done := make(chan error, 1)
	// Block inside afterSessionReady? No, runREPL starts right after afterSessionReady.
	// Hold stdin open until test cleanup, while test calls handleEscalate/runOnce
	// synchronously — wait: runREPL is blocked in ReadGoal, which is idle and does
	// NOT touch sess! Even cleaner: pause inside afterSessionReady with a release
	// channel so runREPL never runs concurrently with direct sess calls!
	release := make(chan struct{})
	go func() {
		done <- run(args, stdinR, stdoutF, stderrF, runHooks{
			afterSessionReady: func(s *replSession) error {
				ready <- s
				<-release
				return nil
			},
		})
	}()
	var sess *replSession
	select {
	case sess = <-ready:
	case rerr := <-done:
		stderrBytes, _ := os.ReadFile(stderrF.Name())
		t.Fatalf("buildEscalationTestSession failed before ready: %v\nstderr:\n%s", rerr, string(stderrBytes))
	}
	t.Cleanup(func() {
		_, _ = stdinW.WriteString("/exit\n")
		_ = stdinW.Close()
		close(release)
		select {
		case derr := <-done:
			if derr != nil {
				t.Errorf("buildEscalationTestSession shutdown: %v", derr)
			}
		case <-time.After(5 * time.Second):
			t.Errorf("buildEscalationTestSession shutdown timed out")
		}
	})
	return sess
}

func TestREPLEscalateRefusesSecretHandoffBeforeDestinationPrompt(t *testing.T) {
	storeRoot := withIsolatedProfileStore(t)
	ctx := t.Context()

	const baseSecret = "syn-handoff-preprompt-secret-943"
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	t.Setenv("TEST_PREPROMPT_BASE_KEY", baseSecret)
	t.Setenv("TEST_PREPROMPT_REMOTE_KEY", "syn-remote-key-943")

	wsRoot := t.TempDir()
	primarySrv := newScriptedEscalateServer(t, "primary-m", func(_ int, _ string, w http.ResponseWriter, _ *http.Request) {
		writeEscalateChatReply(w, "primary-m", "primary-ok", 10, 4)
	})
	primaryProf := `{
		"providers": {"local": {"base_url": "` + primarySrv.srv.URL + `", "api_format": "openai-compat", "api_key": "${TEST_PREPROMPT_BASE_KEY}"}},
		"models": {"agent": {"name": "primary-m", "provider": "local", "type": "dense", "context_window": 32768, "capabilities": ["chat", "stream", "tool_call"]}},
		"defaults": {"agent": "agent"}
	}`
	remoteProf := `{
		"providers": {"cloud": {"base_url": "https://api.preprompt.example.invalid", "api_format": "openai-compat", "api_key": "${TEST_PREPROMPT_REMOTE_KEY}"}},
		"models": {"agent": {"name": "cloud-m", "provider": "cloud", "type": "dense", "context_window": 32768, "capabilities": ["chat", "stream", "tool_call"]}},
		"defaults": {"agent": "agent"}
	}`
	writeUserProfileFile(t, storeRoot, "primary", primaryProf)
	writeUserProfileFile(t, storeRoot, "remote", remoteProf)

	sess := buildEscalationTestSession(t, wsRoot, "user/primary", false, false)
	tofuStore, _, _ := testTOFUStore(t)
	sess.tofuStore = tofuStore
	sess.stdinTerminal = true

	// Seed session history containing the base configured secret (not in the prompt itself).
	sess.session.msgs = []conversation.Message{
		{Role: "user", Content: "earlier turn leaked " + baseSecret},
		{Role: "assistant", Content: "acknowledged"},
	}

	prompted := false
	sess.input = &recordingAnswerSource{
		answers: []string{"a"},
		onPrompt: func(string) {
			prompted = true
		},
	}

	var out bytes.Buffer
	handleEscalate(ctx, &out, sess, "/escalate user/remote fix this")
	if prompted {
		t.Fatal("destination consent prompt was shown despite configured secret in local handoff")
	}
	if !strings.Contains(out.String(), "configured credential") {
		t.Fatalf("expected configured credential refusal, got:\n%s", out.String())
	}
	recs, err := tofuStore.List(ctx)
	if err != nil || len(recs) != 0 {
		t.Fatalf("TOFU records persisted despite refused handoff: (%+v, %v)", recs, err)
	}
}

func TestRecordTurnFailureEvidenceCorrelatesByCallOrder(t *testing.T) {
	sess := &replSession{}
	res := agent.Result{
		ToolCalls: []agent.ToolCallRecord{
			{Step: 0, Name: "read_file", IsError: false, Invoked: true},
			{Step: 0, Name: "read_file", IsError: true, Invoked: true},
		},
		Messages: []provider.ChatMessage{
			{Role: "tool", ToolName: "read_file", ToolCallID: "call-ok", Content: "PASSING-FILE-CONTENT"},
			{Role: "tool", ToolName: "read_file", ToolCallID: "call-fail", Content: "ENOENT missing.go"},
		},
	}
	sess.recordTurnFailureEvidence(res, errors.New("boom"))
	if len(sess.recentFailures) != 1 {
		t.Fatalf("recentFailures = %d, want 1", len(sess.recentFailures))
	}
	got := sess.recentFailures[0].summary
	if strings.Contains(got, "PASSING-FILE-CONTENT") {
		t.Fatalf("passing tool output mislabeled as failed:\n%s", got)
	}
	if !strings.Contains(got, "tool read_file failed: ENOENT missing.go") {
		t.Fatalf("missing failing tool snippet:\n%s", got)
	}
	if strings.Contains(got, "turn error: error:") {
		t.Fatalf("duplicate error prefix in failure evidence:\n%s", got)
	}
}

func TestREPLEscalatePreservesRenewedCanaryAndRotatedSnapshotKey(t *testing.T) {
	storeRoot := withIsolatedProfileStore(t)
	ctx := t.Context()
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	wsRoot := t.TempDir()

	primarySrv := newScriptedEscalateServer(t, "primary-m", func(_ int, _ string, w http.ResponseWriter, _ *http.Request) {
		writeEscalateChatReply(w, "primary-m", "primary-ok", 10, 4)
	})
	escSrv := newScriptedEscalateServer(t, "cloud-m", func(_ int, _ string, w http.ResponseWriter, _ *http.Request) {
		writeEscalateChatReply(w, "cloud-m", "cloud-ok", 10, 4)
	})
	primaryProf := `{
		"providers": {"local": {"base_url": "` + primarySrv.srv.URL + `", "api_format": "openai-compat"}},
		"models": {"agent": {"name": "primary-m", "provider": "local", "type": "dense", "context_window": 32768, "capabilities": ["chat", "stream", "tool_call"]}},
		"defaults": {"agent": "agent"},
		"golem": {"escalation_profile": "user/cloud"}
	}`
	cloudProf := `{
		"providers": {"cloud": {"base_url": "` + escSrv.srv.URL + `", "api_format": "openai-compat"}},
		"models": {"agent": {"name": "cloud-m", "provider": "cloud", "type": "dense", "context_window": 32768, "capabilities": ["chat", "stream", "tool_call"]}},
		"defaults": {"agent": "agent"}
	}`
	writeUserProfileFile(t, storeRoot, "primary", primaryProf)
	writeUserProfileFile(t, storeRoot, "cloud", cloudProf)

	sess := buildEscalationTestSession(t, wsRoot, "user/primary", true, false)

	// 1. Burn canary before /escalate: handleEscalate must renew it on primary BEFORE
	//    swapping, and must not revert primary back to the burned canary on restore.
	oldCanary := sess.sysInputs.canary
	if oldCanary == "" {
		t.Fatal("expected non-empty canary under -interceptors")
	}
	sess.canary.burn()
	if !sess.canary.needsRenewal() {
		t.Fatal("expected burned canary to need renewal")
	}

	var out bytes.Buffer
	handleEscalate(ctx, &out, sess, "/escalate check canary renewal")
	if !strings.Contains(out.String(), "cloud-ok") {
		t.Fatalf("escalation failed: %s", out.String())
	}
	if sess.canary.needsRenewal() {
		t.Fatal("canary still needs renewal after /escalate")
	}
	newCanary := sess.sysInputs.canary
	if newCanary == "" || newCanary == oldCanary {
		t.Fatalf("canary fragment not rotated: old=%q new=%q", oldCanary, newCanary)
	}
	if !strings.Contains(sess.baseSystem, newCanary) || strings.Contains(sess.baseSystem, oldCanary) {
		t.Fatal("sess.baseSystem did not retain renewed canary after /escalate")
	}
	// Verify primary runtime actually sends the renewed canary (not oldCanary) on the next primary turn!
	out.Reset()
	if _, err := runOnce(ctx, &out, nil, sess, "verify primary system", nil); err != nil {
		t.Fatalf("primary turn after escalation: %v", err)
	}
	primaryReqs := primarySrv.requestBodies()
	if len(primaryReqs) != 1 || !strings.Contains(primaryReqs[0], newCanary) || strings.Contains(primaryReqs[0], oldCanary) {
		t.Fatalf("primary turn after /escalate did not use renewed canary; len=%d", len(primaryReqs))
	}

	// 2. Snapshot-key rotation during /escalate: when the escalation turn exposes
	//    the snapshot fence key, adoptSnapshotKey rotates sess.sysInputs.snapshotKey
	//    and sess.baseSystem, and handleEscalate's restore MUST preserve the new key.
	const oldSnapKey = "old-snap-key-943"
	sess.sysInputs.snapshotKey = oldSnapKey
	sess.sysInputs.gitContext = "<<<git " + oldSnapKey + ">>>\nbranch: main\n<<</git " + oldSnapKey + ">>>"
	if err := sess.mount(sess.mountAt, nil, sess.sysInputs); err != nil {
		t.Fatalf("mount gitContext with snapshotKey: %v", err)
	}
	out.Reset()
	handleEscalate(ctx, &out, sess, "/escalate echo "+oldSnapKey)
	if !strings.Contains(out.String(), "cloud-ok") {
		t.Fatalf("second escalation failed: %s", out.String())
	}
	if sess.sysInputs.snapshotKey == oldSnapKey {
		t.Fatal("expected adoptSnapshotKey to rotate exposed snapshotKey during /escalate")
	}
	if strings.Contains(sess.baseSystem, oldSnapKey) {
		t.Fatal("sess.baseSystem still contains exposed oldSnapKey")
	}
	out.Reset()
	if _, err := runOnce(ctx, &out, nil, sess, "verify rotated snapshot key", nil); err != nil {
		t.Fatalf("primary turn after snapshot rotation: %v", err)
	}
	primaryReqs = primarySrv.requestBodies()
	if len(primaryReqs) != 2 {
		t.Fatalf("primary reqs = %d, want 2", len(primaryReqs))
	}
	var parsedReq struct {
		Messages []struct {
			Role    string `json:"role"`
			Content string `json:"content"`
		} `json:"messages"`
	}
	if err := json.Unmarshal([]byte(primaryReqs[1]), &parsedReq); err != nil {
		t.Fatalf("unmarshal primaryReq: %v", err)
	}
	if len(parsedReq.Messages) == 0 || parsedReq.Messages[0].Role != "system" {
		t.Fatalf("missing system message in primaryReq: %+v", parsedReq.Messages)
	}
	sysMsg := parsedReq.Messages[0].Content
	if strings.Contains(sysMsg, oldSnapKey) || !strings.Contains(sysMsg, sess.sysInputs.snapshotKey) {
		t.Fatalf("primary system prompt after /escalate reverted rotated snapshotKey; want %q, not %q", sess.sysInputs.snapshotKey, oldSnapKey)
	}
}
