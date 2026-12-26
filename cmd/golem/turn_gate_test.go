package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kstruzzieri/go-llm/config"
	"github.com/kstruzzieri/go-llm/internal/providerbootstrap"
	"github.com/kstruzzieri/go-llm/provider"
	"github.com/kstruzzieri/go-llm/rag"
)

func TestLoopbackContentionKey(t *testing.T) {
	tests := []struct {
		name   string
		rawURL string
		want   string
		ok     bool
	}{
		{"localhost explicit port", "http://localhost:8080/v1", "loopback:8080", true},
		{"ipv4 explicit port", "http://127.0.0.1:8080/api/embed?x=1", "loopback:8080", true},
		{"ipv6 explicit port", "http://[::1]:8080/custom/path", "loopback:8080", true},
		{"uppercase localhost with dot", "HTTP://LOCALHOST.:11434", "loopback:11434", true},
		{"http default port", "http://localhost/v1", "loopback:80", true},
		{"https default port", "https://127.0.0.1/v1", "loopback:443", true},
		{"ipv4 other loopback", "http://127.0.0.2:8080", "loopback:8080", true},
		{"ipv4-mapped ipv6 loopback", "http://[::ffff:127.0.0.1]:8080/v1", "loopback:8080", true},
		{"remote host ignored", "https://api.openai.com/v1", "", false},
		{"lan ip ignored", "http://192.168.1.50:8080", "", false},
		{"empty ignored", "", "", false},
		{"non-http scheme ignored", "unix:///tmp/sock", "", false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := loopbackContentionKey(tc.rawURL)
			if ok != tc.ok || got != tc.want {
				t.Errorf("loopbackContentionKey(%q) = (%q, %v), want (%q, %v)", tc.rawURL, got, ok, tc.want, tc.ok)
			}
		})
	}
}

func TestDetectSameHostContention(t *testing.T) {
	cfg := &config.Config{
		Providers: map[string]config.ProviderConfig{
			"swap-chat":  {APIFormat: "openai-compat", BaseURL: "http://localhost:8080"},
			"swap-embed": {APIFormat: "openai-compat", BaseURL: "http://127.0.0.1:8080/custom"},
			"swap-v6":    {APIFormat: "openai-compat", BaseURL: "http://[::1]:8080"},
			"ollama-a":   {APIFormat: "ollama", BaseURL: "http://127.0.0.1:11434"},
			"ollama-b":   {APIFormat: "ollama", BaseURL: "http://localhost:11434/api"},
			"remote":     {APIFormat: "openai-compat", BaseURL: "https://api.example.com"},
		},
	}
	tests := []struct {
		name string
		fg   [][]string
		bg   [][]string
		want bool
	}{
		{
			name: "llama-swap localhost vs 127.0.0.1 same port contends",
			fg:   [][]string{{"swap-chat/qwen"}},
			bg:   [][]string{{"swap-embed/nomic"}},
			want: true,
		},
		{
			name: "ipv6 loopback vs localhost contends",
			fg:   [][]string{{"swap-v6/qwen"}},
			bg:   [][]string{{"swap-chat/nomic"}},
			want: true,
		},
		{
			name: "ollama same host contends",
			fg:   [][]string{{"ollama-a/llama3"}},
			bg:   [][]string{{"ollama-b/nomic-embed"}},
			want: true,
		},
		{
			name: "different local ports do not contend",
			fg:   [][]string{{"swap-chat/qwen"}},
			bg:   [][]string{{"ollama-a/nomic-embed"}},
			want: false,
		},
		{
			name: "remote foreground with local embedding does not contend",
			fg:   [][]string{{"remote/gpt"}},
			bg:   [][]string{{"swap-embed/nomic"}},
			want: false,
		},
		{
			name: "remote primary but dispatch child on local host contends",
			fg:   [][]string{{"remote/gpt"}, {"swap-v6/fast-child"}},
			bg:   [][]string{{"swap-embed/nomic"}},
			want: true,
		},
		{
			name: "embedding fallback chain shares host contends",
			fg:   [][]string{{"ollama-a/llama3"}},
			bg:   [][]string{{"remote/embed", "ollama-b/nomic-embed"}},
			want: true,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := detectSameHostContention(cfg, tc.fg, tc.bg); got != tc.want {
				t.Errorf("detectSameHostContention = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestTurnGate_QuietWindowInputResetCooldownAndShutdown(t *testing.T) {
	t.Run("quiet window resets on editor input and clears when idle", func(t *testing.T) {
		gate := newTurnGate(true, nil, nil, nil,
			withTurnGateQuietWindow(60*time.Millisecond),
			withTurnGateCooldown(40*time.Millisecond),
		)
		start := time.Now()
		done := make(chan error, 1)
		go func() {
			done <- gate.WaitStartupQuiet(context.Background())
		}()

		time.Sleep(30 * time.Millisecond)
		gate.NotifyInput() // resets quiet window to +60ms from ~30ms => ~90ms total

		select {
		case err := <-done:
			t.Fatalf("WaitStartupQuiet cleared early after NotifyInput (elapsed %v, err=%v)", time.Since(start), err)
		case <-time.After(35 * time.Millisecond):
		}

		select {
		case err := <-done:
			if err != nil {
				t.Fatalf("WaitStartupQuiet: %v", err)
			}
		case <-time.After(500 * time.Millisecond):
			t.Fatal("WaitStartupQuiet did not clear after idle window")
		}
	})

	t.Run("immediate ctx.Done wakeup during quiet window and cooldown", func(t *testing.T) {
		gate := newTurnGate(true, nil, nil, nil,
			withTurnGateQuietWindow(10*time.Second),
			withTurnGateCooldown(15*time.Second),
		)
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan error, 1)
		start := time.Now()
		go func() {
			done <- gate.WaitStartupQuiet(ctx)
		}()
		time.Sleep(15 * time.Millisecond)
		cancel()
		select {
		case err := <-done:
			if err == nil {
				t.Fatal("expected context.Canceled")
			}
			if elapsed := time.Since(start); elapsed > 500*time.Millisecond {
				t.Fatalf("shutdown took %v, want immediate wakeup", elapsed)
			}
		case <-time.After(1 * time.Second):
			t.Fatal("WaitStartupQuiet hung past ctx.Done()")
		}
	})

	t.Run("BeginTurn drains inflight background and enforces post-turn cooldown", func(t *testing.T) {
		gate := newTurnGate(true, nil, nil, nil,
			withTurnGateQuietWindow(0),
			withTurnGateCooldown(70*time.Millisecond),
		)
		relBG, err := gate.AcquireBackground(context.Background())
		if err != nil {
			t.Fatalf("AcquireBackground: %v", err)
		}

		turnEntered := make(chan func(), 1)
		go func() {
			endTurn, err := gate.BeginTurn(context.Background())
			if err != nil {
				t.Errorf("BeginTurn: %v", err)
				return
			}
			turnEntered <- endTurn
		}()

		// Foreground must wait for the 1 admitted background request to drain.
		select {
		case <-turnEntered:
			t.Fatal("BeginTurn returned while background request was still in flight")
		case <-time.After(25 * time.Millisecond):
		}

		relBG()
		var endTurn func()
		select {
		case endTurn = <-turnEntered:
		case <-time.After(500 * time.Millisecond):
			t.Fatal("BeginTurn did not wake after background drained")
		}

		// While turn is active, new background work stays paused.
		bgDone := make(chan func(), 1)
		go func() {
			rel, err := gate.AcquireBackground(context.Background())
			if err == nil {
				bgDone <- rel
			}
		}()
		select {
		case <-bgDone:
			t.Fatal("background admitted during active turn")
		case <-time.After(25 * time.Millisecond):
		}

		// Ending the turn starts the 70ms post-turn cooldown.
		endAt := time.Now()
		endTurn()
		select {
		case <-bgDone:
			t.Fatalf("background resumed before cooldown elapsed (%v)", time.Since(endAt))
		case <-time.After(30 * time.Millisecond):
		}
		select {
		case rel := <-bgDone:
			rel()
			if elapsed := time.Since(endAt); elapsed < 60*time.Millisecond {
				t.Fatalf("background resumed too early: %v", elapsed)
			}
		case <-time.After(500 * time.Millisecond):
			t.Fatal("background did not resume after cooldown")
		}
	})

	t.Run("recommend-mode wildcard never admits background /props probes during active turns", func(t *testing.T) {
		bgKey := provider.ModelKey{Provider: "swap", Model: "embed-model"}
		fgKey := provider.ModelKey{Provider: "swap", Model: "chat-model"}
		gate := newTurnGate(true, nil, map[string]bool{"swap": true}, map[provider.ModelKey]bool{bgKey: true},
			withTurnGateQuietWindow(0), withTurnGateCooldown(0),
		)
		endTurn, err := gate.BeginTurn(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		defer endTurn()
		if _, ok := gate.TryAcquireProbe(context.Background(), bgKey); ok {
			t.Fatal("recommend-mode wildcard admitted background model /props probe during active turn")
		}
		if rel, ok := gate.TryAcquireProbe(context.Background(), fgKey); !ok {
			t.Fatal("expected foreground model /props probe to be admitted during active turn")
		} else {
			rel()
		}
	})

	t.Run("DrainBackground waits when contention flips true mid-turn", func(t *testing.T) {
		gate := newTurnGate(false, nil, nil, nil, withTurnGateQuietWindow(0), withTurnGateCooldown(0))
		relBG, err := gate.AcquireBackground(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		endTurn, err := gate.BeginTurn(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		defer endTurn()
		// Flip contention on mid-turn (e.g. recipe override or discovery).
		gate.SetContended(true, nil, nil, nil)
		drained := make(chan error, 1)
		go func() {
			drained <- gate.DrainBackground(context.Background())
		}()
		select {
		case err := <-drained:
			t.Fatalf("DrainBackground returned while background request was in flight (err=%v)", err)
		case <-time.After(25 * time.Millisecond):
		}
		relBG()
		select {
		case err := <-drained:
			if err != nil {
				t.Fatalf("DrainBackground: %v", err)
			}
		case <-time.After(500 * time.Millisecond):
			t.Fatal("DrainBackground did not wake after background released")
		}
	})
}

func TestRetrieveStatus_HonestIndexStates(t *testing.T) {
	gate := newTurnGate(true, nil, nil, nil,
		withTurnGateQuietWindow(10*time.Second),
		withTurnGateCooldown(15*time.Second),
	)
	ready := newReadyRetrieve()
	t.Cleanup(func() { _ = ready.close() })
	sess := &replSession{retrieval: ready, turnGate: gate}

	gate.SetBackgroundRunning(true)
	if got := retrieveStatus(sess); got != "retrieve: warming (deferred until idle)" {
		t.Errorf("warming deferred = %q, want %q", got, "retrieve: warming (deferred until idle)")
	}

	endTurn, err := gate.BeginTurn(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if got := retrieveStatus(sess); got != "retrieve: warming (paused during turn)" {
		t.Errorf("warming paused = %q, want %q", got, "retrieve: warming (paused during turn)")
	}
	endTurn()

	// Install a dummy reader to transition readyRetrieve to ready state.
	ready.mu.Lock()
	ready.state = retrieveReady
	ready.reader = &retrievalReader{}
	ready.mu.Unlock()

	if got := retrieveStatus(sess); got != "retrieve: ready (refresh deferred)" {
		t.Errorf("ready deferred = %q, want %q", got, "retrieve: ready (refresh deferred)")
	}

	// Clearing contention lets the job run actively -> ready (refreshing).
	gate.SetContended(false, nil, nil, nil)
	if got := retrieveStatus(sess); got != "retrieve: ready (refreshing)" {
		t.Errorf("ready refreshing = %q, want %q", got, "retrieve: ready (refreshing)")
	}

	gate.SetBackgroundRunning(false)
	if got := retrieveStatus(sess); got != "retrieve: ready" {
		t.Errorf("ready idle = %q, want %q", got, "retrieve: ready")
	}
}

// Required PR 9 verification test #2: Zero background/foreground inference
// overlap on a recording mock server (covering background embeds, progressive
// summaries, and background /props slot probes vs foreground chat turns).
func TestZeroBackgroundForegroundInferenceOverlap(t *testing.T) {
	var (
		fgActive      atomic.Int32
		bgActive      atomic.Int32
		overlaps      atomic.Int32
		fgRequests    atomic.Int32
		bgEmbedReqs   atomic.Int32
		bgSummaryReqs atomic.Int32
		bgPropsReqs   atomic.Int32
		recordOverlap = func(isFG bool) func() {
			if isFG {
				fgActive.Add(1)
				if bgActive.Load() > 0 {
					overlaps.Add(1)
				}
				return func() { fgActive.Add(-1) }
			}
			bgActive.Add(1)
			if fgActive.Load() > 0 {
				overlaps.Add(1)
			}
			return func() { bgActive.Add(-1) }
		}
	)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/v1/models":
			_, _ = w.Write([]byte(`{"data":[{"id":"chat-model"},{"id":"embed-model"},{"id":"summary-model"}]}`))
		case "/props":
			model := r.URL.Query().Get("model")
			if model == "embed-model" || model == "summary-model" {
				done := recordOverlap(false)
				defer done()
				bgPropsReqs.Add(1)
				time.Sleep(15 * time.Millisecond)
			}
			_, _ = w.Write([]byte(`{"total_slots":2}`))
		case "/v1/embeddings":
			done := recordOverlap(false)
			defer done()
			bgEmbedReqs.Add(1)
			time.Sleep(20 * time.Millisecond)
			var req struct {
				Input any `json:"input"`
			}
			_ = json.NewDecoder(r.Body).Decode(&req)
			n := 1
			if arr, ok := req.Input.([]any); ok {
				n = len(arr)
			}
			data := make([]map[string]any, n)
			for i := range n {
				data[i] = map[string]any{"index": i, "embedding": []float64{0.1, 0.2, 0.3}}
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"data": data, "model": "embed-model"})
		case "/v1/chat/completions":
			var body struct {
				Model    string `json:"model"`
				Messages []struct {
					Role string `json:"role"`
				} `json:"messages"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			isSummary := body.Model == "summary-model"
			done := recordOverlap(!isSummary)
			defer done()
			if isSummary {
				bgSummaryReqs.Add(1)
				time.Sleep(15 * time.Millisecond)
				_ = json.NewEncoder(w).Encode(map[string]any{
					"choices": []map[string]any{{
						"message":       map[string]any{"role": "assistant", "content": `{"abstract":"file","overview":"overview"}`},
						"finish_reason": "stop",
					}},
				})
				return
			}
			fgRequests.Add(1)
			time.Sleep(25 * time.Millisecond)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"choices": []map[string]any{{
					"message":       map[string]any{"role": "assistant", "content": "ok"},
					"finish_reason": "stop",
				}},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	cfg := &config.Config{
		Providers: map[string]config.ProviderConfig{
			"swap": {APIFormat: "openai-compat", BaseURL: srv.URL, SlotDiscovery: true},
		},
		Models: map[string]config.ModelConfig{
			"chat":    {Name: "chat-model", Provider: "swap", Type: "dense", ContextWindow: 32768, Capabilities: []string{"chat", "stream", "tool_call"}},
			"embed":   {Name: "embed-model", Provider: "swap", Type: "embedding", ContextWindow: 8192, Capabilities: []string{"embed"}},
			"summary": {Name: "summary-model", Provider: "swap", Type: "dense", ContextWindow: 32768, Capabilities: []string{"chat", "stream"}},
		},
		Defaults: map[string]string{"agent": "chat", "embedding": "embed", "summarize": "summary"},
	}

	fgChains := [][]string{{"swap/chat-model"}}
	bgChains := [][]string{{"swap/embed-model"}, {"swap/summary-model"}}
	if !detectSameHostContention(cfg, fgChains, bgChains) {
		t.Fatal("expected same-host contention on shared mock server")
	}
	fgKeys, fgWild := foregroundModelKeys(cfg, fgChains)
	bgKeys := backgroundModelKeys(cfg, bgChains)
	gate := newTurnGate(true, fgKeys, fgWild, bgKeys,
		withTurnGateQuietWindow(10*time.Millisecond),
		withTurnGateCooldown(20*time.Millisecond),
	)

	bundle, err := providerbootstrap.New(context.Background(), providerbootstrap.Options{
		Config:        cfg,
		SlotProbeGate: gate.TryAcquireProbe,
	})
	if err != nil {
		t.Fatalf("providerbootstrap.New: %v", err)
	}
	defer func() { _ = bundle.Close() }()

	// Create a workspace with enough files so background indexing runs multiple
	// sub-batches and progressive summaries while foreground turns fire.
	ws := t.TempDir()
	for i := range 12 {
		name := filepath.Join(ws, "file_"+string(rune('a'+i))+".go")
		src := "package sample\n\n// Function " + string(rune('a'+i)) + " computes values.\nfunc Fn" + string(rune('A'+i)) + "() int { return 42 }\n"
		if err := os.WriteFile(name, []byte(src), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	dbPath := filepath.Join(t.TempDir(), "index.db")
	ready := newReadyRetrieve()
	defer func() { _ = ready.close() }()

	rawEmbedder := newChainEmbedder(func(rc context.Context, rreq provider.RoutingRequest) (embedExecutor, error) {
		return bundle.Router.Route(rc, rreq)
	}, []string{"swap/embed-model"}, nil)
	bgEmbedder := wrapBackgroundEmbedder(rawEmbedder, gate)
	bgSummarizer := wrapBackgroundSummarizer(routerSourceSummaryGenerator(bundle.Router, []string{"swap/summary-model"}, nil), gate)

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	var wg sync.WaitGroup
	var autoErr error
	wg.Add(1)
	go func() {
		defer wg.Done()
		autoErr = executeAutoIndex(ctx, autoIndexJob{
			root:          ws,
			dbPath:        dbPath,
			workspaceID:   workspaceID(ws),
			cfg:           bundle.Config,
			router:        bundle.Router,
			embedder:      bgEmbedder,
			probeEmbedder: rawEmbedder,
			embChain:      []string{"swap/embed-model"},
			progressive:   true,
			summarize:     bgSummarizer,
			ready:         ready,
			gate:          gate,
			notice:        func(msg string) { t.Logf("auto-index notice: %s", msg) },
		})
	}()

	// Let background indexing begin, then run 5 foreground turns interleaved with it.
	deadline := time.Now().Add(3 * time.Second)
	for bgEmbedReqs.Load() == 0 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if bgEmbedReqs.Load() == 0 {
		cancel()
		wg.Wait()
		t.Fatalf("background auto-index never started embedding (autoErr=%v)", autoErr)
	}

	for range 5 {
		endTurn, err := gate.BeginTurn(ctx)
		if err != nil {
			t.Fatalf("BeginTurn: %v", err)
		}
		plan, err := bundle.Router.Route(ctx, provider.RoutingRequest{
			UseCase:        "agent",
			PreferredChain: []string{"swap/chat-model"},
			StrictChain:    true,
			Messages:       []provider.ChatMessage{{Role: "user", Content: "hi"}},
			RequiredCaps:   provider.CapChat,
		})
		if err != nil {
			endTurn()
			t.Fatalf("Route foreground: %v", err)
		}
		if _, err := plan.ExecuteChat(ctx); err != nil {
			endTurn()
			t.Fatalf("ExecuteChat foreground: %v", err)
		}
		endTurn()
		time.Sleep(35 * time.Millisecond) // let background make progress between turns
	}

	wg.Wait()

	if fgRequests.Load() != 5 {
		t.Fatalf("foreground requests = %d, want 5", fgRequests.Load())
	}
	if bgEmbedReqs.Load() == 0 || bgSummaryReqs.Load() == 0 {
		t.Fatalf("expected background embed (%d) and summary (%d) requests", bgEmbedReqs.Load(), bgSummaryReqs.Load())
	}
	if got := overlaps.Load(); got != 0 {
		t.Fatalf("detected %d overlapping background/foreground requests, want 0 (fg=%d, bgEmbed=%d, bgSummary=%d, bgProps=%d)",
			got, fgRequests.Load(), bgEmbedReqs.Load(), bgSummaryReqs.Load(), bgPropsReqs.Load())
	}
	// Verify foreground retrieval stays ungated (can query immediately).
	if !ready.hasReader() {
		t.Fatal("expected auto-index to publish ready reader")
	}
	_ = rag.StoreStats{} // keep rag import explicit if needed
}

func TestWrapBackgroundEmbedder_SubBatches(t *testing.T) {
	gate := newTurnGate(true, nil, nil, nil, withTurnGateQuietWindow(0), withTurnGateCooldown(0))
	var batchSizes []int
	inner := rag.EmbedderFunc(func(_ context.Context, model string, inputs []string) (rag.EmbedResult, error) {
		batchSizes = append(batchSizes, len(inputs))
		vecs := make([][]float64, len(inputs))
		for i := range inputs {
			vecs[i] = []float64{float64(i)}
		}
		return rag.EmbedResult{Provider: "p", Model: model, VectorSpaceID: "p/" + model, Embeddings: vecs}, nil
	})
	wrapped := wrapBackgroundEmbedder(inner, gate)
	inputs := make([]string, 20)
	for i := range inputs {
		inputs[i] = strings.Repeat("x", i+1)
	}
	res, err := wrapped.Embed(context.Background(), "m", inputs)
	if err != nil {
		t.Fatalf("Embed: %v", err)
	}
	if len(res.Embeddings) != 20 {
		t.Fatalf("embeddings = %d, want 20", len(res.Embeddings))
	}
	wantSizes := []int{8, 8, 4}
	if len(batchSizes) != len(wantSizes) {
		t.Fatalf("batchSizes = %v, want %v", batchSizes, wantSizes)
	}
	for i, w := range wantSizes {
		if batchSizes[i] != w {
			t.Fatalf("batchSizes[%d] = %d, want %d", i, batchSizes[i], w)
		}
	}
}
