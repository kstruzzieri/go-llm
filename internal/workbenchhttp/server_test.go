package workbenchhttp

import (
	"bufio"
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/kstruzzieri/go-llm/internal/configproj"
	"github.com/kstruzzieri/go-llm/internal/opsview"
	"github.com/kstruzzieri/go-llm/internal/runview"
)

type fakeProvider struct {
	snap   opsview.Snapshot
	notice *opsview.ConfigNoticeDisplay
	runs   runview.Snapshot
	cfg    configproj.Snapshot
}

func (f *fakeProvider) OpsSnapshot() opsview.Snapshot                 { return f.snap }
func (f *fakeProvider) OpsConfigNotice() *opsview.ConfigNoticeDisplay { return f.notice }
func (f *fakeProvider) RunsSnapshot(context.Context) runview.Snapshot {
	if f.runs.Version == 0 {
		return runview.Snapshot{Version: runview.SnapshotVersion, Telemetry: runview.TelemetrySnapshot{State: runview.TelemetryStateNotPresent, Runs: []runview.RunSummary{}}, Receipts: runview.ReceiptLedger{State: runview.LedgerStateNotPresent, Receipts: []runview.ReceiptEntry{}}}
	}
	return f.runs
}
func (f *fakeProvider) ConfigSnapshot(context.Context) configproj.Snapshot {
	if f.cfg.Version == 0 {
		return configproj.Snapshot{Version: configproj.SnapshotVersion}
	}
	return f.cfg
}

func sampleProvider() *fakeProvider {
	rev := "abcdef123456"
	age := int64(1000)
	return &fakeProvider{
		snap: opsview.Snapshot{
			Version:     1,
			Mode:        opsview.ModeServe,
			IntervalMs:  2000,
			GeneratedAt: "2026-12-05T12:00:00.000Z",
			Config:      opsview.ConfigView{Source: "user_config", Ready: true, Revision: &rev, Diagnostics: []opsview.Diagnostic{}},
			Backends: []opsview.Backend{{
				ID: "llamacpp-secret-canary", Hosting: "local",
				Runtime:      opsview.Runtime{Kind: "llama-swap", Support: "supported"},
				Reachability: opsview.Reachability{State: opsview.ReachOK, Envelope: opsview.Envelope{Source: "llama-swap", AgeMs: &age}},
				Surfaces:     []opsview.SurfaceView{},
			}},
			Models: []opsview.Model{{
				ID: "llamacpp-secret-canary/gemma4:31b", Provider: "llamacpp-secret-canary", BackendModel: "gemma4:31b", Configured: true,
				UsedBy:    []opsview.UsedBy{},
				Residency: opsview.Residency{State: opsview.StateLoaded, Envelope: opsview.Envelope{Source: "llama-swap /running", AgeMs: &age}},
				Activity:  opsview.Activity{State: opsview.StateUnknown, Envelope: opsview.Envelope{Source: "llama-swap /api/metrics", AgeMs: &age}},
				Stats:     []opsview.Stats{},
			}},
			Attention: []opsview.Attention{},
		},
	}
}

func startTestServer(t *testing.T, opts Options) (*Server, *http.Client) {
	t.Helper()
	srv, err := New(opts)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	done := make(chan error, 1)
	go func() { done <- srv.Run() }()
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = srv.Shutdown(ctx)
		if err := <-done; err != nil {
			t.Errorf("Run returned error: %v", err)
		}
	})
	client := &http.Client{
		Timeout: 5 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	return srv, client
}

func redeemOverHTTP(t *testing.T, srv *Server, client *http.Client, secret string) (int, []byte, http.Header) {
	t.Helper()
	body, _ := json.Marshal(map[string]string{"k": secret})
	req, err := http.NewRequest(http.MethodPost, srv.BaseURL()+"/api/v1/session", strings.NewReader(string(body)))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Origin", srv.BaseURL())
	req.Header.Set("Sec-Fetch-Site", "same-origin")
	req.Header.Set(HeaderWorkbench, "1")
	req.Header.Set("Content-Type", "application/json")
	resp, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	b, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return resp.StatusCode, b, resp.Header
}

func TestServerBindsLoopbackOnlyAndServesDataFreeRoot(t *testing.T) {
	srv, client := startTestServer(t, Options{Provider: sampleProvider()})

	host, port, err := net.SplitHostPort(srv.Addr())
	if err != nil {
		t.Fatalf("SplitHostPort(%q): %v", srv.Addr(), err)
	}
	if host != "127.0.0.1" {
		t.Fatalf("bound host = %q, want literal 127.0.0.1", host)
	}
	if port == "" || port == "0" {
		t.Fatalf("bound port = %q, want non-zero ephemeral port", port)
	}

	// Unauthenticated GET / succeeds and contains zero backend/config facts.
	resp, err := client.Get(srv.BaseURL() + "/")
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET / status = %d, want 200", resp.StatusCode)
	}
	if ct := resp.Header.Get("Content-Type"); ct != "text/html; charset=utf-8" {
		t.Fatalf("GET / Content-Type = %q, want text/html; charset=utf-8", ct)
	}
	assertSecurityHeaders(t, resp.Header)
	if strings.Contains(string(body), "llamacpp-secret-canary") || strings.Contains(string(body), "abcdef123456") || strings.Contains(string(body), "gemma4:31b") {
		t.Fatalf("unauthenticated GET / leaked backend/config facts: %s", string(body))
	}

	// Unauthenticated /api/v1/* endpoints return 401 with security headers.
	for _, path := range []string{"/api/v1/meta", "/api/v1/ops/snapshot", "/api/v1/ops/board", "/api/v1/runs", "/api/v1/config"} {
		resp, err := client.Get(srv.BaseURL() + path)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = io.Copy(io.Discard, resp.Body)
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusUnauthorized {
			t.Fatalf("unauth GET %s status = %d, want 401", path, resp.StatusCode)
		}
		assertSecurityHeaders(t, resp.Header)
	}
}

func TestServerSessionBootstrapValidationAndLimits(t *testing.T) {
	clk := newFakeClock()
	srv, client := startTestServer(t, Options{Provider: sampleProvider(), Now: clk.Now})

	postRaw := func(rawBody string, chunked bool) (int, http.Header) {
		t.Helper()
		var reader io.Reader = strings.NewReader(rawBody)
		if chunked {
			// Wrapping in io.NopCloser hides concrete length so net/http uses Transfer-Encoding: chunked.
			reader = io.NopCloser(strings.NewReader(rawBody))
		}
		req, err := http.NewRequest(http.MethodPost, srv.BaseURL()+"/api/v1/session", reader)
		if err != nil {
			t.Fatal(err)
		}
		if chunked {
			req.ContentLength = -1
		}
		req.Header.Set("Origin", srv.BaseURL())
		req.Header.Set("Sec-Fetch-Site", "same-origin")
		req.Header.Set(HeaderWorkbench, "1")
		req.Header.Set("Content-Type", "application/json")
		resp, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		return resp.StatusCode, resp.Header
	}

	// 1. Oversized (>1 KiB) returns 413 BEFORE JSON parse errors (both Content-Length and chunked).
	oversizedMalformed := "NOT-JSON-" + strings.Repeat("x", 1200)
	for _, tc := range []struct {
		name    string
		chunked bool
	}{
		{"content-length overflow", false},
		{"chunked overflow", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			code, h := postRaw(oversizedMalformed, tc.chunked)
			if code != http.StatusRequestEntityTooLarge {
				t.Fatalf("status = %d, want 413", code)
			}
			assertSecurityHeaders(t, h)
		})
	}

	// 2. Strict exact-key JSON decode (400).
	for _, tc := range []struct {
		name string
		body string
	}{
		{"non-json", `not json`},
		{"case-insensitive key K", `{"K":"secret"}`},
		{"duplicate key k", `{"k":"a","k":"b"}`},
		{"unknown field", `{"k":"a","extra":"b"}`},
		{"trailing token", `{"k":"a"} {"k":"b"}`},
		{"missing key", `{}`},
		{"non-string value", `{"k":123}`},
	} {
		t.Run("bad_json/"+tc.name, func(t *testing.T) {
			code, h := postRaw(tc.body, false)
			if code != http.StatusBadRequest {
				t.Fatalf("body %q: status = %d, want 400", tc.body, code)
			}
			assertSecurityHeaders(t, h)
		})
	}

	// 3. Invalid/empty/wrong/replayed launch secret -> 401.
	code, h := postRaw(`{"k":""}`, false)
	if code != http.StatusUnauthorized {
		t.Fatalf("empty k status = %d, want 401", code)
	}
	assertSecurityHeaders(t, h)

	urlCheck, err := srv.MintLaunchURL()
	if err != nil {
		t.Fatal(err)
	}
	_, validSec, _ := strings.Cut(urlCheck, "#k=")
	if st, _, hdr := redeemOverHTTP(t, srv, client, "wrong-non-empty-secret-value-00000000000000"); st != http.StatusUnauthorized {
		t.Fatalf("wrong non-empty k status = %d, want 401", st)
	} else {
		assertSecurityHeaders(t, hdr)
	}
	// Wrong guess must not have consumed validSec; first redeem succeeds, replay fails 401.
	if st, _, hdr := redeemOverHTTP(t, srv, client, validSec); st != http.StatusCreated {
		t.Fatalf("valid secret after wrong guess: status = %d, want 201", st)
	} else {
		assertSecurityHeaders(t, hdr)
	}
	if st, _, hdr := redeemOverHTTP(t, srv, client, validSec); st != http.StatusUnauthorized {
		t.Fatalf("replayed consumed secret status = %d, want 401", st)
	} else {
		assertSecurityHeaders(t, hdr)
	}

	// 4. Fill remaining MaxSessions-1 slots -> next returns 503 with exact guidance + security headers.
	for i := 1; i < MaxSessions; i++ {
		url, err := srv.MintLaunchURL()
		if err != nil {
			t.Fatal(err)
		}
		_, secret, _ := strings.Cut(url, "#k=")
		status, body, hdr := redeemOverHTTP(t, srv, client, secret)
		if status != http.StatusCreated {
			t.Fatalf("session %d: status=%d body=%s", i, status, string(body))
		}
		assertSecurityHeaders(t, hdr)
	}
	url9, err := srv.MintLaunchURL()
	if err != nil {
		t.Fatal(err)
	}
	_, sec9, _ := strings.Cut(url9, "#k=")
	status, body, hdr := redeemOverHTTP(t, srv, client, sec9)
	if status != http.StatusServiceUnavailable {
		t.Fatalf("9th session status = %d, want 503 (body=%s)", status, string(body))
	}
	assertSecurityHeaders(t, hdr)
	if !strings.Contains(string(body), "session_limit") || !strings.Contains(string(body), "r + Enter") {
		t.Fatalf("503 body = %s, want session_limit + r + Enter guidance", string(body))
	}
}

func TestServerAuthenticatedEndpointsAndDisplayParity(t *testing.T) {
	prov := sampleProvider()
	srv, client := startTestServer(t, Options{Provider: prov})

	launchURL, err := srv.MintLaunchURL()
	if err != nil {
		t.Fatal(err)
	}
	_, secret, ok := strings.Cut(launchURL, "#k=")
	if !ok || len(secret) != 43 {
		t.Fatalf("unexpected launch URL %q", launchURL)
	}
	status, body, _ := redeemOverHTTP(t, srv, client, secret)
	if status != http.StatusCreated {
		t.Fatalf("redeem status = %d body=%s", status, string(body))
	}
	var sessResp struct {
		Token string `json:"token"`
	}
	if err := json.Unmarshal(body, &sessResp); err != nil || sessResp.Token == "" {
		t.Fatalf("bad session response %s", string(body))
	}

	authedGet := func(path string) []byte {
		t.Helper()
		req, err := http.NewRequest(http.MethodGet, srv.BaseURL()+path, nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Sec-Fetch-Site", "same-origin")
		req.Header.Set(HeaderSession, sessResp.Token)
		resp, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = resp.Body.Close() }()
		b, _ := io.ReadAll(resp.Body)
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("GET %s status = %d body=%s", path, resp.StatusCode, string(b))
		}
		assertSecurityHeaders(t, resp.Header)
		return b
	}

	// /api/v1/meta
	var meta MetaResponse
	if err := json.Unmarshal(authedGet("/api/v1/meta"), &meta); err != nil {
		t.Fatal(err)
	}
	if meta.Version != 1 || meta.Mode != "read_only" || len(meta.Tabs) != 3 ||
		meta.Tabs[0].ID != "ops" || meta.Tabs[0].Label != "Ops" ||
		meta.Tabs[1].ID != "runs" || meta.Tabs[1].Label != "Runs" ||
		meta.Tabs[2].ID != "profiles" || meta.Tabs[2].Label != "Profiles & Recipes" {
		t.Fatalf("unexpected meta: %+v", meta)
	}

	// /api/v1/runs
	var runs runview.Snapshot
	if err := json.Unmarshal(authedGet("/api/v1/runs"), &runs); err != nil {
		t.Fatal(err)
	}
	if runs.Version != runview.SnapshotVersion {
		t.Fatalf("unexpected runs version: %+v", runs)
	}

	// /api/v1/config
	var cfgSnap configproj.Snapshot
	if err := json.Unmarshal(authedGet("/api/v1/config"), &cfgSnap); err != nil {
		t.Fatal(err)
	}
	if cfgSnap.Version != configproj.SnapshotVersion {
		t.Fatalf("unexpected config version: %+v", cfgSnap)
	}

	// /api/v1/ops/snapshot emits pure opsview v1 with mode: "serve".
	var snap opsview.Snapshot
	if err := json.Unmarshal(authedGet("/api/v1/ops/snapshot"), &snap); err != nil {
		t.Fatal(err)
	}
	if snap.Version != 1 || snap.Mode != opsview.ModeServe || len(snap.Models) != 1 {
		t.Fatalf("unexpected snapshot: %+v", snap)
	}

	// /api/v1/ops/board pairs snapshot with opsview.BuildBoardDisplay.
	var board BoardResponse
	if err := json.Unmarshal(authedGet("/api/v1/ops/board"), &board); err != nil {
		t.Fatal(err)
	}
	gotSnapBytes, _ := json.Marshal(board.Snapshot)
	wantSnapBytes, _ := json.Marshal(prov.snap)
	if string(gotSnapBytes) != string(wantSnapBytes) {
		t.Fatalf("board.Snapshot mismatch:\ngot:  %s\nwant: %s", gotSnapBytes, wantSnapBytes)
	}
	wantDisplay := opsview.BuildBoardDisplay(prov.snap, 0)
	gotBytes, _ := json.Marshal(board.Display)
	wantBytes, _ := json.Marshal(wantDisplay)
	if string(gotBytes) != string(wantBytes) {
		t.Fatalf("board.Display mismatch:\ngot:  %s\nwant: %s", gotBytes, wantBytes)
	}
}

func TestServerAssetAllowlistAndTraversalRefused(t *testing.T) {
	srv, client := startTestServer(t, Options{Provider: sampleProvider()})

	for _, tc := range []struct {
		path string
		ct   string
	}{
		{"/assets/workbench.css", "text/css; charset=utf-8"},
		{"/assets/boot.js", "text/javascript; charset=utf-8"},
		{"/assets/app.js", "text/javascript; charset=utf-8"},
		{"/assets/dom.js", "text/javascript; charset=utf-8"},
		{"/assets/tabs/ops.js", "text/javascript; charset=utf-8"},
		{"/assets/tabs/runs.js", "text/javascript; charset=utf-8"},
		{"/assets/tabs/profiles.js", "text/javascript; charset=utf-8"},
	} {
		resp, err := client.Get(srv.BaseURL() + tc.path)
		if err != nil {
			t.Fatal(err)
		}
		b, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusOK || len(b) == 0 {
			t.Fatalf("GET %s: status=%d len=%d", tc.path, resp.StatusCode, len(b))
		}
		if got := resp.Header.Get("Content-Type"); got != tc.ct {
			t.Fatalf("GET %s Content-Type = %q, want %q", tc.path, got, tc.ct)
		}
		assertSecurityHeaders(t, resp.Header)
	}

	// Unlisted and encoded-dot paths return 404; literal ../ returns 400 (never 200 or 301).
	for _, tc := range []struct {
		path   string
		status int
	}{
		{"/assets/unlisted.js", http.StatusNotFound},
		{"/assets/%2e%2e", http.StatusNotFound},
		{"/assets/%2e%2e/index.html", http.StatusNotFound},
		{"/assets/index.html", http.StatusNotFound},
	} {
		resp, err := client.Get(srv.BaseURL() + tc.path)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != tc.status {
			t.Fatalf("GET %s status = %d, want %d", tc.path, resp.StatusCode, tc.status)
		}
		assertSecurityHeaders(t, resp.Header)
	}

	// Raw-wire ../ traversal is rejected before routing with 400 (zero redirects).
	conn, err := net.DialTimeout("tcp", srv.Addr(), 2*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()
	_, _ = conn.Write([]byte("GET /assets/../index.html HTTP/1.1\r\nHost: " + srv.Addr() + "\r\nConnection: close\r\n\r\n"))
	resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("raw ../ traversal status = %d, want 400", resp.StatusCode)
	}
	assertSecurityHeaders(t, resp.Header)
}

func TestServerTwoStageShutdownTerminatesStalledClient(t *testing.T) {
	// Use a short 250ms graceful window in test to prove the two-stage cutoff
	// works cleanly (production default is 2s, verified separately).
	srv, err := New(Options{
		Provider:       sampleProvider(),
		GracefulWindow: 250 * time.Millisecond,
	})
	if err != nil {
		t.Fatal(err)
	}
	if defSrv, err := New(Options{Provider: sampleProvider()}); err != nil {
		t.Fatal(err)
	} else {
		if defSrv.gracefulWindow != DefaultGracefulShutdownWindow {
			t.Fatalf("default gracefulWindow = %v, want %v", defSrv.gracefulWindow, DefaultGracefulShutdownWindow)
		}
		if err := defSrv.Shutdown(context.Background()); err != nil {
			t.Fatalf("pre-Run Shutdown returned error: %v", err)
		}
		// Pre-Run Shutdown must have closed the bound listener so nothing accepts.
		if conn, dialErr := net.DialTimeout("tcp", defSrv.Addr(), 200*time.Millisecond); dialErr == nil {
			_ = conn.Close()
			t.Fatalf("pre-Run Shutdown left listener %s open", defSrv.Addr())
		}
	}

	serveDone := make(chan error, 1)
	go func() { serveDone <- srv.Run() }()

	// Open a raw TCP connection that sends request headers for POST /api/v1/session
	// with Content-Length: 500 and intentionally stalls without sending the body.
	conn, err := net.DialTimeout("tcp", srv.Addr(), 2*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()
	raw := "POST /api/v1/session HTTP/1.1\r\nHost: " + srv.Addr() +
		"\r\nOrigin: " + srv.BaseURL() +
		"\r\n" + HeaderWorkbench + ": 1\r\nContent-Length: 500\r\n\r\n{\"k\":"
	if _, err := conn.Write([]byte(raw)); err != nil {
		t.Fatal(err)
	}
	// Give the server a moment to enter the handler and block reading the body.
	time.Sleep(50 * time.Millisecond)

	start := time.Now()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := srv.Shutdown(ctx); err != nil {
		t.Fatalf("Shutdown returned error: %v", err)
	}
	elapsed := time.Since(start)
	if elapsed > 2*time.Second {
		t.Fatalf("Shutdown took %v with stalled client, want prompt cutoff near 250ms", elapsed)
	}
	if err := <-serveDone; err != nil {
		t.Fatalf("Serve returned error after Shutdown: %v", err)
	}
}
