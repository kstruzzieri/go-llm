package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/kstruzzieri/go-llm/config"
	"github.com/kstruzzieri/go-llm/internal/opsfixture"
	"github.com/kstruzzieri/go-llm/internal/opsview"
	"github.com/kstruzzieri/go-llm/internal/workbenchhttp"
)

var launchLinkRe = regexp.MustCompile(`http://127\.0\.0\.1:\d+/#k=([A-Za-z0-9_-]{43})`)

type safeBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *safeBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *safeBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func waitForLinks(t *testing.T, buf *safeBuffer, wantCount int) [][]string {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		matches := launchLinkRe.FindAllStringSubmatch(buf.String(), -1)
		if len(matches) >= wantCount {
			return matches
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %d launch links in output:\n%s", wantCount, buf.String())
	return nil
}

func waitForOutputSubstring(t *testing.T, buf *safeBuffer, sub string) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if strings.Contains(buf.String(), sub) {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %q in output:\n%s", sub, buf.String())
}

func workbenchTestClient() *http.Client {
	return &http.Client{
		Timeout: 5 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
}

func parseBaseAndSecret(t *testing.T, fullURL string) (string, string) {
	t.Helper()
	base, secret, ok := strings.Cut(fullURL, "/#k=")
	if !ok || len(secret) != 43 {
		t.Fatalf("unexpected launch link %q", fullURL)
	}
	return base, secret
}

func workbenchRedeem(t *testing.T, client *http.Client, base, secret string) (int, string, []byte) {
	t.Helper()
	body, _ := json.Marshal(map[string]string{"k": secret})
	req, err := http.NewRequest(http.MethodPost, base+"/api/v1/session", strings.NewReader(string(body)))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Origin", base)
	req.Header.Set("Sec-Fetch-Site", "same-origin")
	req.Header.Set(workbenchhttp.HeaderWorkbench, "1")
	req.Header.Set("Content-Type", "application/json")
	resp, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	raw, _ := io.ReadAll(resp.Body)
	var out struct {
		Token string `json:"token"`
	}
	_ = json.Unmarshal(raw, &out)
	return resp.StatusCode, out.Token, raw
}

func workbenchGet(t *testing.T, client *http.Client, base, path, token string) (int, []byte) {
	t.Helper()
	req, err := http.NewRequest(http.MethodGet, base+path, nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Sec-Fetch-Site", "same-origin")
	if token != "" {
		req.Header.Set(workbenchhttp.HeaderSession, token)
	}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	raw, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, raw
}

func TestWorkbenchRefusesNonTTYStdoutAndBadArgs(t *testing.T) {
	pinNoDiscovery(t)
	var out, errOut bytes.Buffer
	err := runWorkbench(context.Background(), nil, strings.NewReader(""), &out, &errOut)
	if err == nil || !strings.Contains(err.Error(), "terminal") {
		t.Fatalf("non-TTY stdout err = %v, want terminal refusal", err)
	}
	if out.Len() != 0 {
		t.Fatalf("non-TTY stdout wrote %q, want empty", out.String())
	}

	// Unexpected positional arg rejected without echoing it.
	err = runWorkbench(context.Background(), []string{"SECRET-POS-ARG"}, strings.NewReader(""), &out, &errOut)
	if err == nil || strings.Contains(err.Error(), "SECRET-POS-ARG") {
		t.Fatalf("positional arg err = %v, want non-echoing refusal", err)
	}

	// Process-level exit code through runGolemMain (non-TTY stdout -> exit 1).
	exit, stdout, stderr := runGolemMain(t, "workbench")
	if exit != 1 || stdout != "" || !strings.Contains(stderr, "terminal") {
		t.Fatalf("runGolemMain(workbench) = (%d, %q, %q), want exit 1 with terminal refusal", exit, stdout, stderr)
	}
}

func TestWorkbenchConfigLoadErrorsBounded(t *testing.T) {
	const urlSentinel = "SENTINEL-URL-SECRET-8a2b"
	for _, tc := range []struct {
		name string
		cfg  func(t *testing.T) string
		want string
	}{
		{
			name: "missing config file",
			cfg:  func(t *testing.T) string { return t.TempDir() + "/missing.json" },
			want: "golem workbench: models.json not loaded:",
		},
		{
			name: "malformed json",
			cfg: func(t *testing.T) string {
				pinNoDiscovery(t)
				p := t.TempDir() + "/bad.json"
				if err := os.WriteFile(p, []byte(`{"providers":{"x":{"base_url":"http://`+urlSentinel+`"`), 0o600); err != nil {
					t.Fatal(err)
				}
				return p
			},
			want: "golem workbench: models.json not loaded:",
		},
		{
			name: "invalid base_url never echoes raw URL",
			cfg: func(t *testing.T) string {
				pinNoDiscovery(t)
				p := t.TempDir() + "/models.json"
				raw := `{"providers":{"bad":{"base_url":"http://[::1/` + urlSentinel + `","api_format":"openai-compat"}},"models":{},"defaults":{}}`
				if err := os.WriteFile(p, []byte(raw), 0o600); err != nil {
					t.Fatal(err)
				}
				return p
			},
			want: "golem workbench: models.json not loaded: provider_endpoint_invalid bad",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			var out, errOut bytes.Buffer
			err := runWorkbenchWithDeps(ctx, tc.cfg(t), strings.NewReader(""), &out, &errOut, workbenchDeps{
				outIsTTY: func(io.Writer) bool { return true },
				inIsTTY:  func(io.Reader) bool { return false },
			})
			if err == nil {
				t.Fatal("expected config load error, got nil")
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %q, want prefix %q", err.Error(), tc.want)
			}
			if strings.Contains(err.Error()+out.String()+errOut.String(), urlSentinel) {
				t.Fatalf("raw URL sentinel leaked: err=%q out=%q errOut=%q", err, out.String(), errOut.String())
			}
		})
	}
}

func TestWorkbenchStdinRotationRevocationAndNonTTYStdin(t *testing.T) {
	f := opsfixture.NewLlamaSwap(t)
	cfg := fixtureConfig(t, f.URL())

	// 1. Non-TTY stdin containing Enter lines must NEVER rotate.
	t.Run("non-TTY stdin never rotates", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		out := &safeBuffer{}
		errOut := &safeBuffer{}
		done := make(chan error, 1)
		go func() {
			done <- runWorkbenchWithDeps(ctx, cfg, strings.NewReader("\n\nr\n"), out, errOut, workbenchDeps{
				outIsTTY: func(io.Writer) bool { return true },
				inIsTTY:  func(io.Reader) bool { return false },
				interval: 10 * time.Second,
			})
		}()
		links := waitForLinks(t, out, 1)
		if got := out.String(); strings.Contains(got, "Enter") || !strings.Contains(got, "restart workbench for a new link") {
			t.Fatal("non-TTY stdin instructions must offer restart and omit keyboard controls")
		}
		time.Sleep(100 * time.Millisecond)
		if got := launchLinkRe.FindAllString(out.String(), -1); len(got) != 1 {
			t.Fatalf("non-TTY stdin rotated links: %v", got)
		}
		// Secret appears ONLY on the printed link line.
		secret := links[0][1]
		if count := strings.Count(out.String()+errOut.String(), secret); count != 1 {
			t.Fatalf("secret appeared %d times across stdout+stderr, want 1", count)
		}
		cancel()
		if err := <-done; err != nil {
			t.Fatalf("runWorkbench: %v", err)
		}
	})

	// 2. TTY stdin: EOF never rotates; unknown line ignored; Enter rotates (invalidating old); r + Enter revokes live session.
	t.Run("TTY stdin rotate revoke ignore EOF", func(t *testing.T) {
		pr, pw := io.Pipe()
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		out := &safeBuffer{}
		errOut := &safeBuffer{}
		done := make(chan error, 1)
		go func() {
			done <- runWorkbenchWithDeps(ctx, cfg, pr, out, errOut, workbenchDeps{
				outIsTTY: func(io.Writer) bool { return true },
				inIsTTY:  func(io.Reader) bool { return true },
				interval: 10 * time.Second,
			})
		}()

		client := workbenchTestClient()
		links1 := waitForLinks(t, out, 1)
		if !strings.Contains(out.String(), "Enter prints a new link; r + Enter revokes all sessions") {
			t.Fatal("interactive stdin instructions omitted rotation or revocation")
		}
		base, sec1 := parseBaseAndSecret(t, links1[0][0])

		// Unknown lines ("bogus", trailing space "r ", and >4 KiB line) are ignored without rotating or revoking.
		_, _ = io.WriteString(pw, "bogus-command\nr \n"+strings.Repeat("x", 5000)+"\n")
		time.Sleep(80 * time.Millisecond)
		if got := launchLinkRe.FindAllString(out.String(), -1); len(got) != 1 {
			t.Fatalf("unknown/oversized stdin lines rotated links: %v", got)
		}

		// Enter (with \r\n): prints a new link and invalidates unredeemed sec1.
		_, _ = io.WriteString(pw, "\r\n")
		links2 := waitForLinks(t, out, 2)
		_, sec2 := parseBaseAndSecret(t, links2[1][0])
		if sec2 == sec1 {
			t.Fatal("Enter reprinted identical launch secret")
		}
		if st, _, _ := workbenchRedeem(t, client, base, sec1); st != http.StatusUnauthorized {
			t.Fatalf("old rotated secret status = %d, want 401", st)
		}
		st, tok, raw := workbenchRedeem(t, client, base, sec2)
		if st != http.StatusCreated || tok == "" {
			t.Fatalf("redeem sec2 = (%d, %q, %s), want 201", st, tok, string(raw))
		}
		if code, _ := workbenchGet(t, client, base, "/api/v1/meta", tok); code != http.StatusOK {
			t.Fatalf("meta with live token = %d, want 200", code)
		}

		// r + Enter: revokes live session token.
		_, _ = io.WriteString(pw, "r\n")
		waitForOutputSubstring(t, out, "all sessions revoked; press Enter for a new link")
		if code, _ := workbenchGet(t, client, base, "/api/v1/meta", tok); code != http.StatusUnauthorized {
			t.Fatalf("meta after r + Enter = %d, want 401", code)
		}

		// Unterminated "r" followed immediately by EOF (no Enter) must NOT print revocation or rotate.
		_, _ = io.WriteString(pw, "r")
		_ = pw.Close()
		time.Sleep(80 * time.Millisecond)
		if got := launchLinkRe.FindAllString(out.String(), -1); len(got) != 2 {
			t.Fatalf("EOF on stdin rotated links: got %d, want 2", len(got))
		}
		if count := strings.Count(out.String(), "all sessions revoked"); count != 1 {
			t.Fatalf("unterminated r at EOF triggered revocation: count=%d", count)
		}

		cancel()
		if err := <-done; err != nil {
			t.Fatalf("runWorkbench: %v", err)
		}
	})
}

func TestWorkbenchCanaryPrivacySentinelsAndZeroExtraTicks(t *testing.T) {
	ls := opsfixture.NewLlamaSwap(t)
	ol := opsfixture.NewOllama(t, `{"models":[]}`)
	ol.HoldFor(t, "/api/ps") // triggers /api/ps timeout -> /api/version liveness fallback
	prefixedHits := &atomic.Int32{}
	prefixedSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		prefixedHits.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer prefixedSrv.Close()

	cfg := writeOpsConfig(t,
		map[string]config.ProviderConfig{
			"llamacpp": {BaseURL: ls.URL(), APIFormat: "openai-compat", APIKey: opsfixture.SentinelAPIKey, SlotDiscovery: true},
			"ollama":   {BaseURL: ol.URL(), APIFormat: "ollama", APIKey: opsfixture.SentinelAPIKey},
			"prefixed": {BaseURL: prefixedSrv.URL + "/upstream/model-a", APIFormat: "openai-compat"},
			"opencode": {BaseURL: "https://opencode.invalid/zen/go", APIFormat: "openai-compat"},
		},
		map[string]config.ModelConfig{
			"agent":  {Name: "gemma4:31b", Provider: "llamacpp", Type: "dense", Capabilities: []string{"chat", "stream", "tool_call"}},
			"embed":  {Name: "qwen3-embedding:8b", Provider: "ollama", Type: "dense", Capabilities: []string{"embed"}},
			"hosted": {Name: "kimi-k3", Provider: "opencode", Type: "dense", Capabilities: []string{"chat", "stream"}},
		},
		map[string]string{"agent": "agent", "embed": "embed"},
	)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	out := &safeBuffer{}
	errOut := &safeBuffer{}
	done := make(chan error, 1)
	go func() {
		done <- runWorkbenchWithDeps(ctx, cfg, strings.NewReader(""), out, errOut, workbenchDeps{
			outIsTTY: func(io.Writer) bool { return true },
			inIsTTY:  func(io.Reader) bool { return false },
			interval: 30 * time.Second, // long interval so tick 1 runs once and concurrent polls trigger zero extra ticks
		})
	}()

	links := waitForLinks(t, out, 1)
	base, secret := parseBaseAndSecret(t, links[0][0])
	client := workbenchTestClient()
	st, tok, _ := workbenchRedeem(t, client, base, secret)
	if st != http.StatusCreated {
		t.Fatalf("redeem status = %d", st)
	}

	// Wait for tick 1 to complete (Ollama /api/ps times out at 2s then hits /api/version).
	deadline := time.Now().Add(6 * time.Second)
	var board workbenchhttp.BoardResponse
	for time.Now().Before(deadline) {
		code, raw := workbenchGet(t, client, base, "/api/v1/ops/board", tok)
		if code == http.StatusOK {
			_ = json.Unmarshal(raw, &board)
			for _, m := range board.Snapshot.Models {
				if m.ID == "llamacpp/gemma4:31b" && m.Residency.State == opsview.StateLoaded {
					// Also wait until ollama completed its /api/version fallback.
					if len(ol.Requests()) >= 2 {
						goto ticked
					}
				}
			}
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("tick 1 did not publish expected llama-swap + ollama fallback observations (ollama reqs=%v)", ol.Requests())

ticked:
	// Exact llama-swap tick 1 requests & zero model-dispatched/unload routes even with slot_discovery: true.
	requireFreshTickRequests(t, ls)
	// Ollama /api/ps timeout -> /api/version liveness fallback occurred.
	olReqs := ol.Requests()
	if len(olReqs) < 2 || olReqs[0].URI != "/api/ps" || olReqs[1].URI != "/api/version" {
		t.Fatalf("ollama requests = %v, want [/api/ps, /api/version]", olReqs)
	}
	if ol.Loads.Load() != 0 {
		t.Fatalf("ollama would-be loads = %d, want 0", ol.Loads.Load())
	}
	// Prefixed local base URL received ZERO requests of any kind.
	if prefixedHits.Load() != 0 {
		t.Fatalf("prefixed local base URL received %d requests, want 0", prefixedHits.Load())
	}

	// Concurrent polling requests invoke ZERO extra collector ticks.
	reqsBefore := len(ls.Requests())
	var wg sync.WaitGroup
	for range 12 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			code, _ := workbenchGet(t, client, base, "/api/v1/ops/board", tok)
			if code != http.StatusOK {
				t.Errorf("concurrent board status = %d", code)
			}
		}()
	}
	wg.Wait()
	if len(ls.Requests()) != reqsBefore {
		t.Fatalf("concurrent polls triggered extra backend requests: %d -> %d", reqsBefore, len(ls.Requests()))
	}

	// Privacy sentinels must NEVER appear in meta, snapshot, board, HTML, error bodies, or stderr.
	rootCode, rootHTML := workbenchGet(t, client, base, "/", "")
	metaCode, metaRaw := workbenchGet(t, client, base, "/api/v1/meta", tok)
	snapCode, snapRaw := workbenchGet(t, client, base, "/api/v1/ops/snapshot", tok)
	boardCode, boardRaw := workbenchGet(t, client, base, "/api/v1/ops/board", tok)
	errCode, errRaw := workbenchGet(t, client, base, "/api/v1/does-not-exist", tok)
	if rootCode != http.StatusOK || metaCode != http.StatusOK || snapCode != http.StatusOK || boardCode != http.StatusOK || errCode != http.StatusNotFound {
		t.Fatalf("unexpected statuses root=%d meta=%d snap=%d board=%d err=%d", rootCode, metaCode, snapCode, boardCode, errCode)
	}
	var snap opsview.Snapshot
	if err := json.Unmarshal(snapRaw, &snap); err != nil {
		t.Fatalf("decode /api/v1/ops/snapshot: %v", err)
	}
	if snap.Mode != opsview.ModeServe {
		t.Fatalf("snapshot mode = %q, want serve", snap.Mode)
	}
	var ollamaOK bool
	for _, b := range snap.Backends {
		if b.ID == "ollama" && b.Reachability.State == opsview.ReachOK {
			ollamaOK = true
		}
	}
	if !ollamaOK {
		t.Fatalf("ollama reachability not ok after /api/version fallback: %+v", snap.Backends)
	}
	combined := string(rootHTML) + string(metaRaw) + string(snapRaw) + string(boardRaw) + string(errRaw) + errOut.String()

	// Positive control: recognizable projected fact survived.
	if !strings.Contains(string(boardRaw), "gemma4:31b") || !strings.Contains(string(boardRaw), `"loaded"`) {
		t.Fatalf("positive control missing from board response: %s", string(boardRaw))
	}
	if opsfixture.ContainsSentinel(combined) {
		t.Fatalf("privacy sentinel prefix leaked into HTTP/stderr output")
	}
	for _, sentinel := range opsfixture.AllSentinels {
		if strings.Contains(combined, sentinel) {
			t.Fatalf("privacy sentinel %q leaked into HTTP/stderr output", sentinel)
		}
	}

	cancel()
	if err := <-done; err != nil {
		t.Fatalf("runWorkbench shutdown: %v", err)
	}
}

func TestWorkbenchBlockedFirstTickServesInitialObservationsImmediately(t *testing.T) {
	release := make(chan struct{})
	defer close(release)
	blockedSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-release:
		case <-r.Context().Done():
		}
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer blockedSrv.Close()

	cfg := writeOpsConfig(t,
		map[string]config.ProviderConfig{
			"llamacpp": {BaseURL: blockedSrv.URL, APIFormat: "openai-compat"},
			"opencode": {BaseURL: "https://opencode.invalid/zen/go", APIFormat: "openai-compat"},
		},
		map[string]config.ModelConfig{
			"agent":  {Name: "gemma4:31b", Provider: "llamacpp", Type: "dense", Capabilities: []string{"chat"}},
			"hosted": {Name: "kimi-k3", Provider: "opencode", Type: "dense", Capabilities: []string{"chat"}},
		},
		map[string]string{"agent": "agent"},
	)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	out := &safeBuffer{}
	errOut := &safeBuffer{}
	start := time.Now()
	done := make(chan error, 1)
	go func() {
		done <- runWorkbenchWithDeps(ctx, cfg, strings.NewReader(""), out, errOut, workbenchDeps{
			outIsTTY: func(io.Writer) bool { return true },
			inIsTTY:  func(io.Reader) bool { return false },
			interval: 10 * time.Second,
		})
	}()

	links := waitForLinks(t, out, 1)
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Fatalf("launch link took %v while tick 1 was blocked, want immediate startup", elapsed)
	}
	base, secret := parseBaseAndSecret(t, links[0][0])
	client := workbenchTestClient()
	st, tok, _ := workbenchRedeem(t, client, base, secret)
	if st != http.StatusCreated {
		t.Fatalf("redeem status = %d", st)
	}

	code, raw := workbenchGet(t, client, base, "/api/v1/ops/board", tok)
	if code != http.StatusOK {
		t.Fatalf("board status = %d body=%s", code, string(raw))
	}
	var board workbenchhttp.BoardResponse
	if err := json.Unmarshal(raw, &board); err != nil {
		t.Fatal(err)
	}
	if board.Snapshot.TimingUncertain {
		t.Fatal("TimingUncertain = true before tick 1, want false")
	}
	if len(board.Snapshot.Backends) != 2 {
		t.Fatalf("len(Backends) = %d, want 2", len(board.Snapshot.Backends))
	}
	for _, m := range board.Snapshot.Models {
		switch m.ID {
		case "llamacpp/gemma4:31b":
			if m.Residency.State != opsview.StateUnknown || m.Residency.Reason == nil || *m.Residency.Reason != opsview.ReasonNoSample {
				t.Fatalf("local model before tick 1 = %+v, want unknown(no_sample)", m.Residency)
			}
		case "opencode/kimi-k3":
			if m.Residency.State != opsview.StateNotObserved || m.Residency.Reason == nil || *m.Residency.Reason != opsview.ReasonRemote {
				t.Fatalf("remote model before tick 1 = %+v, want not_observed(remote_endpoint)", m.Residency)
			}
		}
	}

	cancel()
	if err := <-done; err != nil {
		t.Fatalf("runWorkbench shutdown: %v", err)
	}
}

type workbenchBlockingReader struct {
	entered chan struct{}
	once    sync.Once
	release chan struct{}
}

func (r *workbenchBlockingReader) Read([]byte) (int, error) {
	r.once.Do(func() { close(r.entered) })
	<-r.release
	return 0, io.EOF
}

func TestWorkbenchShutdownWithBlockedStdinAndStalledRequest(t *testing.T) {
	f := opsfixture.NewLlamaSwap(t)
	cfg := fixtureConfig(t, f.URL())

	br := &workbenchBlockingReader{entered: make(chan struct{}), release: make(chan struct{})}
	defer close(br.release)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	out := &safeBuffer{}
	errOut := &safeBuffer{}
	done := make(chan error, 1)
	go func() {
		done <- runWorkbenchWithDeps(ctx, cfg, br, out, errOut, workbenchDeps{
			outIsTTY:       func(io.Writer) bool { return true },
			inIsTTY:        func(io.Reader) bool { return true },
			interval:       10 * time.Second,
			gracefulWindow: 400 * time.Millisecond,
		})
	}()

	links := waitForLinks(t, out, 1)
	base, _ := parseBaseAndSecret(t, links[0][0])
	host := strings.TrimPrefix(base, "http://")

	// Prove stdin Read is actively blocked before cancellation.
	select {
	case <-br.entered:
	case <-time.After(2 * time.Second):
		t.Fatal("stdin reader never entered Read")
	}

	// Open a stalled HTTP request so two-stage shutdown must cut it off cleanly.
	conn, err := net.DialTimeout("tcp", host, 2*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()
	_, _ = conn.Write([]byte("POST /api/v1/session HTTP/1.1\r\nHost: " + host +
		"\r\nOrigin: " + base +
		"\r\n" + workbenchhttp.HeaderWorkbench + ": 1\r\nContent-Length: 500\r\n\r\n{\"k\":"))
	time.Sleep(50 * time.Millisecond)

	start := time.Now()
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("runWorkbench exited with error: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("runWorkbench hung on blocked stdin / stalled HTTP client")
	}
	if elapsed := time.Since(start); elapsed > 1500*time.Millisecond {
		t.Fatalf("shutdown took %v, want prompt exit near 400ms cutoff (< 1.5s)", elapsed)
	}
}

// workbenchHeldWrite accepts the first lines, then blocks the selected write
// on a net.Pipe. Tests choose whether to expose the pipe's deadline support.
type workbenchHeldWrite struct {
	conn    net.Conn
	holdAt  int32
	writes  atomic.Int32
	entered chan struct{}
	exited  chan struct{}
	base    chan string
}

func (w *workbenchHeldWrite) Write(p []byte) (int, error) {
	n := w.writes.Add(1)
	if n == 1 {
		url := launchLinkRe.FindString(string(p))
		base, _, _ := strings.Cut(url, "/#k=")
		w.base <- base
	}
	if n != w.holdAt {
		return len(p), nil
	}
	close(w.entered)
	defer close(w.exited)
	return w.conn.Write(p)
}

type workbenchDeadlineOutput struct{ *workbenchHeldWrite }

func (w workbenchDeadlineOutput) SetWriteDeadline(t time.Time) error {
	return w.conn.SetWriteDeadline(t)
}

func TestWorkbenchBlockedTerminalOutput(t *testing.T) {
	for _, tc := range []struct {
		name       string
		holdAt     int32
		deadlines  bool
		writeError bool
	}{
		{"startup shutdown without deadline", 1, false, false},
		{"rotation shutdown without deadline", 2, false, false},
		{"startup shutdown with deadline", 1, true, false},
		{"rotation shutdown with deadline", 2, true, false},
		{"startup write error", 1, false, true},
		{"rotation write error", 2, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			backend := opsfixture.NewLlamaSwap(t)
			cfg := fixtureConfig(t, backend.URL())
			sink, peer := net.Pipe()
			defer func() { _ = sink.Close(); _ = peer.Close() }()
			w := &workbenchHeldWrite{conn: sink, holdAt: tc.holdAt, entered: make(chan struct{}),
				exited: make(chan struct{}), base: make(chan string, 1)}
			var out io.Writer = w
			if tc.deadlines {
				out = workbenchDeadlineOutput{w}
			}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			done := make(chan error, 1)
			go func() {
				done <- runWorkbenchWithDeps(ctx, cfg, strings.NewReader("\n\nr\n"), out, io.Discard, workbenchDeps{
					outIsTTY: func(io.Writer) bool { return true },
					inIsTTY:  func(io.Reader) bool { return true },
				})
			}()
			select {
			case <-w.entered:
			case err := <-done:
				t.Fatalf("workbench returned before terminal write: %v", err)
			case <-time.After(5 * time.Second):
				t.Fatal("terminal write never started")
			}
			base := <-w.base
			// Prove the listener is live while the terminal is blocked.
			client := workbenchTestClient()
			if code, _ := workbenchGet(t, client, base, "/", ""); code != http.StatusOK {
				t.Fatalf("root returned %d, want 200", code)
			}
			// The very first collection must await the successful launch-line
			// write; a blocked rotation, in contrast, leaves collection live.
			if tc.holdAt == 2 {
				deadline := time.Now().Add(2 * time.Second)
				for len(backend.Requests()) == 0 && time.Now().Before(deadline) {
					time.Sleep(10 * time.Millisecond)
				}
				if len(backend.Requests()) == 0 {
					t.Fatal("collector did not start after launch link was written")
				}
			}
			if tc.writeError {
				_ = peer.Close()
			} else {
				cancel()
			}
			select {
			case err := <-done:
				if tc.writeError && !errors.Is(err, io.ErrClosedPipe) {
					t.Fatalf("lost terminal write failure: %v", err)
				}
				if tc.writeError && tc.holdAt == 1 && !strings.Contains(err.Error(), "write launch link") {
					t.Fatalf("startup error does not identify the launch link: %v", err)
				}
				if !tc.writeError && err != nil {
					t.Fatalf("shutdown failed: %v", err)
				}
			case <-time.After(3 * time.Second):
				t.Fatal("terminal write prevented shutdown")
			}
			if tc.holdAt == 1 && len(backend.Requests()) != 0 {
				t.Fatal("collector contacted a backend before the launch link was written")
			}
			if resp, err := client.Get(base + "/"); err == nil {
				_ = resp.Body.Close()
				t.Fatal("workbench still served HTTP after shutdown")
			}
			if tc.deadlines {
				select {
				case <-w.exited:
				default:
					t.Fatal("deadline-capable write still running after shutdown")
				}
			}
			// Release a non-cancellable write as process exit would. Queued
			// terminal input must never initiate a further write.
			_ = peer.Close()
			<-w.exited
			if got := w.writes.Load(); got != tc.holdAt {
				t.Fatalf("writes = %d, want %d", got, tc.holdAt)
			}
		})
	}
}

// TestSubcommandRefusalFactsWorkbench: the workbench rows only a producer
// reaches (#917 I4-W4 behind the terminal check, W7 a failed write) print
// golem's words and at most errno words on main's line, Error() unchanged.
func TestSubcommandRefusalFactsWorkbench(t *testing.T) {
	deps := workbenchDeps{outIsTTY: func(io.Writer) bool { return true }, inIsTTY: func(io.Reader) bool { return false }}
	t.Run("I4-W4 models.json", func(t *testing.T) {
		err := runWorkbenchWithDeps(t.Context(), t.TempDir()+"/missing.json", strings.NewReader(""), io.Discard, io.Discard, deps)
		if err == nil || err.Error() != "golem workbench: models.json not loaded: io" {
			t.Fatalf("err = %v", err)
		}
		wantLine := "golem: golem workbench: models.json not loaded: file could not be read (" + syscall.ENOENT.Error() + ")\n"
		if got := lineC2(t, err); got != wantLine {
			t.Errorf("line = %q, want %q", got, wantLine)
		}
		if !describeFailure(err).recognized() {
			t.Error("main's line is not golem's words")
		}
	})
	t.Run("I4-W7 launch link write", func(t *testing.T) {
		f := opsfixture.NewLlamaSwap(t)
		r, w, err := os.Pipe()
		if err != nil {
			t.Fatal(err)
		}
		_ = r.Close() // every write now fails with EPIPE
		defer func() { _ = w.Close() }()
		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		defer cancel()
		err = runWorkbenchWithDeps(ctx, fixtureConfig(t, f.URL()), strings.NewReader(""), w, io.Discard, deps)
		if err == nil || !strings.HasPrefix(err.Error(), "golem workbench: write launch link: ") || !errors.Is(err, syscall.EPIPE) {
			t.Fatalf("err = %v", err)
		}
		if got := lineC2(t, err); got != "golem: the launch link could not be written (broken pipe)\n" {
			t.Errorf("line = %q", got)
		}
		if !describeFailure(err).recognized() {
			t.Error("main's line is not golem's words")
		}
		if exitCodeFor(err) != 1 {
			t.Errorf("exit = %d", exitCodeFor(err))
		}
	})
	// I4-W8 (#934): pin the workbench shutdown join (fmt.Errorf("golem workbench: %w",
	// errors.Join(serr, shutErr))) through main's finishCLI writer.
	t.Run("I4-W8 shutdown join", func(t *testing.T) {
		for _, tc := range []struct {
			name          string
			serr, shutErr error
			want          string
		}{
			{
				name: "listener errno",
				serr: &net.OpError{Op: "accept", Net: "tcp", Addr: &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1)}, Err: os.NewSyscallError("accept", syscall.EMFILE)},
				want: "golem: " + syscall.EMFILE.Error() + "\n",
			},
			{
				name:    "untyped hostile shutdown error",
				shutErr: &net.OpError{Op: "close", Net: "tcp", Err: errors.New(hostileText)},
				want:    "golem: golem stopped\n",
			},
			{
				name:    "shutdown timeout beside hostile serve error",
				serr:    errors.New(hostileText),
				shutErr: context.DeadlineExceeded,
				want:    "golem: timed out\n",
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				err := fmt.Errorf("golem workbench: %w", errors.Join(tc.serr, tc.shutErr))
				var buf strings.Builder
				exit := finishCLI(err, fatalContext{}, &buf)
				assertNoHostile(t, buf.String())
				if buf.String() != tc.want || exit != 1 {
					t.Errorf("finishCLI = (%d, %q), want (1, %q)", exit, buf.String(), tc.want)
				}
			})
		}
	})
}
