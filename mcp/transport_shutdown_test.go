package mcp

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	gomcp "github.com/modelcontextprotocol/go-sdk/mcp"
)

func stdlibH2CClient(timeout time.Duration) *http.Client {
	var protocols http.Protocols
	protocols.SetUnencryptedHTTP2(true)
	return &http.Client{
		Timeout:   timeout,
		Transport: &http.Transport{Protocols: &protocols},
	}
}

func stdlibHTTP1Client(timeout time.Duration) *http.Client {
	var protocols http.Protocols
	protocols.SetHTTP1(true)
	return &http.Client{
		Timeout:   timeout,
		Transport: &http.Transport{Protocols: &protocols},
	}
}

// writeLoopbackTLSCert generates a self-signed loopback certificate and private
// key in a temporary directory and returns (certPath, keyPath, rootPool).
func writeLoopbackTLSCert(t *testing.T) (string, string, *x509.CertPool) {
	t.Helper()

	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("GenerateKey() error = %v", err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: "127.0.0.1"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature | x509.KeyUsageKeyEncipherment,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		IPAddresses:  []net.IP{net.ParseIP("127.0.0.1")},
		DNSNames:     []string{"localhost"},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatalf("CreateCertificate() error = %v", err)
	}
	keyDER, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		t.Fatalf("MarshalECPrivateKey() error = %v", err)
	}

	dir := t.TempDir()
	certPath := filepath.Join(dir, "server.crt")
	keyPath := filepath.Join(dir, "server.key")
	certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	keyPEM := pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER})
	if err := os.WriteFile(certPath, certPEM, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(keyPath, keyPEM, 0o600); err != nil {
		t.Fatal(err)
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(certPEM) {
		t.Fatal("failed to parse generated certificate")
	}
	return certPath, keyPath, pool
}

// waitForListenAddr waits until srv.ListenHTTP has bound its TCP listener and
// returns the bound host:port.
func waitForListenAddr(t *testing.T, srv *Server, listenDone <-chan error) string {
	t.Helper()
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(2 * time.Millisecond) {
		srv.mu.RLock()
		addr := srv.httpAddr
		srv.mu.RUnlock()
		if addr != "" {
			return addr
		}
		select {
		case err := <-listenDone:
			t.Fatalf("ListenHTTP exited before binding: %v", err)
		default:
		}
		if time.Now().After(deadline) {
			t.Fatal("ListenHTTP never bound its listener")
		}
	}
}

// waitForListenerClosed polls TCP dials until addr stops accepting connections,
// proving graceful shutdown has closed the listening socket.
func waitForListenerClosed(t *testing.T, addr string) {
	t.Helper()
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(5 * time.Millisecond) {
		conn, err := net.DialTimeout("tcp", addr, 100*time.Millisecond)
		if err != nil {
			return
		}
		_ = conn.Close()
		if time.Now().After(deadline) {
			t.Fatalf("listener at %s remained open after shutdown began", addr)
		}
	}
}

// initMCPSession sends an initialize POST over client and returns Mcp-Session-Id.
func initMCPSession(t *testing.T, client *http.Client, endpoint string, wantProto int) string {
	t.Helper()
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		req, err := http.NewRequest(http.MethodPost, endpoint, strings.NewReader(initializeBody))
		if err != nil {
			t.Fatal(err)
		}
		mcpHeaders(req.Header)
		resp, err := client.Do(req)
		if err != nil {
			if time.Now().After(deadline) {
				t.Fatalf("initialize POST %s never succeeded: %v", endpoint, err)
			}
			continue
		}
		_, _ = io.Copy(io.Discard, resp.Body)
		_ = resp.Body.Close()
		if resp.ProtoMajor != wantProto {
			t.Fatalf("initialize ProtoMajor = %d, want %d", resp.ProtoMajor, wantProto)
		}
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("initialize status = %d, want 200", resp.StatusCode)
		}
		id := resp.Header.Get("Mcp-Session-Id")
		if id == "" {
			t.Fatal("initialize response missing Mcp-Session-Id")
		}
		return id
	}
}

func addBlockingTool(srv *Server, name string, started chan<- struct{}, release <-chan struct{}, reply string) {
	srv.mcpServer.AddTool(&gomcp.Tool{
		Name:        name,
		InputSchema: map[string]any{"type": "object"},
	}, func(ctx context.Context, _ *gomcp.CallToolRequest) (*gomcp.CallToolResult, error) {
		close(started)
		select {
		case <-release:
			return &gomcp.CallToolResult{
				Content: []gomcp.Content{&gomcp.TextContent{Text: reply}},
			}, nil
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	})
}

type toolCallResult struct {
	status int
	proto  int
	body   string
	err    error
}

func startToolCall(client *http.Client, endpoint, sessionID, toolName string) <-chan toolCallResult {
	done := make(chan toolCallResult, 1)
	go func() {
		reqBody := `{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"` + toolName + `","arguments":{}}}`
		req, err := http.NewRequest(http.MethodPost, endpoint, strings.NewReader(reqBody))
		if err != nil {
			done <- toolCallResult{err: err}
			return
		}
		mcpHeaders(req.Header)
		req.Header.Set("Mcp-Session-Id", sessionID)
		resp, err := client.Do(req)
		if err != nil {
			done <- toolCallResult{err: err}
			return
		}
		data, readErr := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		done <- toolCallResult{status: resp.StatusCode, proto: resp.ProtoMajor, body: string(data), err: readErr}
	}()
	return done
}

func TestListenHTTPDefaultTimeoutsConfigured(t *testing.T) {
	srv := newTestMCPServer(t, "")
	for _, useTLS := range []bool{false, true} {
		hs := srv.newHTTPServer("127.0.0.1:0", useTLS)
		if hs.ReadHeaderTimeout != defaultHTTPReadHeaderTimeout {
			t.Errorf("useTLS=%t: ReadHeaderTimeout = %v, want %v", useTLS, hs.ReadHeaderTimeout, defaultHTTPReadHeaderTimeout)
		}
		if hs.IdleTimeout != defaultHTTPIdleTimeout {
			t.Errorf("useTLS=%t: IdleTimeout = %v, want %v", useTLS, hs.IdleTimeout, defaultHTTPIdleTimeout)
		}
		if hs.ReadTimeout != 0 {
			t.Errorf("useTLS=%t: ReadTimeout = %v, want 0", useTLS, hs.ReadTimeout)
		}
		if hs.WriteTimeout != 0 {
			t.Errorf("useTLS=%t: WriteTimeout = %v, want 0", useTLS, hs.WriteTimeout)
		}
	}
}

func TestWithHTTPTimeoutsValidationAndOverrides(t *testing.T) {
	t.Run("negative durations fail before provider or DB work", func(t *testing.T) {
		for _, tc := range []struct {
			name             string
			readHeader, idle time.Duration
		}{
			{"negative read header", -1 * time.Millisecond, 0},
			{"negative idle", 0, -1 * time.Second},
			{"both negative", -1 * time.Second, -1 * time.Second},
		} {
			t.Run(tc.name, func(t *testing.T) {
				var hits atomic.Int64
				mock := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
					hits.Add(1)
					_, _ = w.Write([]byte(`{"models":[]}`))
				}))
				defer mock.Close()

				dbPath := filepath.Join(t.TempDir(), "should-not-open.db")
				srv, err := NewServer(t.Context(),
					WithOllamaURL(mock.URL),
					WithRAGPath(dbPath),
					WithHTTPTimeouts(tc.readHeader, tc.idle),
				)
				if !errors.Is(err, ErrInvalidHTTPTimeout) {
					t.Fatalf("NewServer() error = %v, want ErrInvalidHTTPTimeout", err)
				}
				if srv != nil {
					_ = srv.Close()
					t.Fatal("NewServer() returned non-nil server on invalid timeouts")
				}
				if hits.Load() != 0 {
					t.Errorf("provider received %d requests before rejecting negative timeout", hits.Load())
				}
				if _, statErr := os.Stat(dbPath); !errors.Is(statErr, os.ErrNotExist) {
					t.Errorf("Stat(%q) = %v, want ErrNotExist before rejecting negative timeout", dbPath, statErr)
				}
			})
		}
	})

	t.Run("overrides and zero defaults", func(t *testing.T) {
		tests := []struct {
			name                 string
			readHeader, idle     time.Duration
			wantHeader, wantIdle time.Duration
		}{
			{"both zero keep defaults", 0, 0, defaultHTTPReadHeaderTimeout, defaultHTTPIdleTimeout},
			{"override read header only", 2 * time.Second, 0, 2 * time.Second, defaultHTTPIdleTimeout},
			{"override idle only", 0, 30 * time.Second, defaultHTTPReadHeaderTimeout, 30 * time.Second},
			{"override both", 3 * time.Second, 45 * time.Second, 3 * time.Second, 45 * time.Second},
		}
		for _, tt := range tests {
			t.Run(tt.name, func(t *testing.T) {
				srv, err := NewServer(t.Context(),
					WithOllamaURL("http://127.0.0.1:1"),
					WithRAGDisabled(),
					WithHTTPTimeouts(tt.readHeader, tt.idle),
				)
				if err != nil {
					t.Fatalf("NewServer() error = %v", err)
				}
				defer func() { _ = srv.Close() }()

				hs := srv.newHTTPServer("127.0.0.1:0", false)
				if hs.ReadHeaderTimeout != tt.wantHeader {
					t.Errorf("ReadHeaderTimeout = %v, want %v", hs.ReadHeaderTimeout, tt.wantHeader)
				}
				if hs.IdleTimeout != tt.wantIdle {
					t.Errorf("IdleTimeout = %v, want %v", hs.IdleTimeout, tt.wantIdle)
				}
				if hs.ReadTimeout != 0 || hs.WriteTimeout != 0 {
					t.Errorf("ReadTimeout=%v WriteTimeout=%v, want both 0", hs.ReadTimeout, hs.WriteTimeout)
				}
			})
		}
	})
}

func TestListenHTTPShutdownDrainsInFlightOnContextCancel(t *testing.T) {
	certPath, keyPath, rootPool := writeLoopbackTLSCert(t)

	tests := []struct {
		name      string
		useTLS    bool
		wantProto int
		client    func() *http.Client
	}{
		{"cleartext HTTP/1.1", false, 1, func() *http.Client { return stdlibHTTP1Client(10 * time.Second) }},
		{"cleartext prior-knowledge HTTP/2", false, 2, func() *http.Client { return stdlibH2CClient(10 * time.Second) }},
		{"TLS HTTP/2", true, 2, func() *http.Client {
			var protocols http.Protocols
			protocols.SetHTTP2(true)
			return &http.Client{
				Timeout: 10 * time.Second,
				Transport: &http.Transport{
					Protocols:       &protocols,
					TLSClientConfig: &tls.Config{RootCAs: rootPool},
				},
			}
		}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			srv := newTestMCPServer(t, "")
			if tt.useTLS {
				srv.tlsCert = certPath
				srv.tlsKey = keyPath
			}
			started := make(chan struct{})
			release := make(chan struct{})
			addBlockingTool(srv, "slow-echo", started, release, "drained-ok")

			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()

			listenDone := make(chan error, 1)
			go func() {
				listenDone <- srv.ListenHTTP(ctx, "127.0.0.1:0")
			}()

			addr := waitForListenAddr(t, srv, listenDone)
			scheme := "http"
			if tt.useTLS {
				scheme = "https"
			}
			endpoint := scheme + "://" + addr + "/mcp"

			client := tt.client()
			defer client.CloseIdleConnections()

			sessionID := initMCPSession(t, client, endpoint, tt.wantProto)
			callDone := startToolCall(client, endpoint, sessionID, "slow-echo")

			select {
			case <-started:
			case <-time.After(5 * time.Second):
				t.Fatal("in-flight tool call never reached handler")
			}

			// Cancel ListenHTTP's context while the request is in flight.
			cancel()
			waitForListenerClosed(t, addr)

			// ListenHTTP MUST NOT return while the in-flight request is still running.
			select {
			case err := <-listenDone:
				close(release)
				t.Fatalf("ListenHTTP returned early (%v) while %s request was still in flight", err, tt.name)
			case <-time.After(100 * time.Millisecond):
			}

			// Release the in-flight handler and verify both client response and clean shutdown.
			close(release)

			res := <-callDone
			if res.err != nil {
				t.Fatalf("in-flight %s request failed: %v", tt.name, res.err)
			}
			if res.proto != tt.wantProto {
				t.Errorf("in-flight response ProtoMajor = %d, want %d", res.proto, tt.wantProto)
			}
			if res.status != http.StatusOK {
				t.Errorf("in-flight response status = %d, want 200; body = %q", res.status, res.body)
			}
			if !strings.Contains(res.body, "drained-ok") {
				t.Errorf("in-flight response body = %q, want substring %q", res.body, "drained-ok")
			}

			select {
			case err := <-listenDone:
				if err != nil {
					t.Fatalf("ListenHTTP() returned %v after clean drain, want nil", err)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("ListenHTTP did not return after in-flight request drained")
			}
		})
	}
}

func TestListenHTTPShutdownDrainsInFlightOnExternalShutdown(t *testing.T) {
	tests := []struct {
		name      string
		wantProto int
		client    func() *http.Client
	}{
		{"cleartext HTTP/1.1", 1, func() *http.Client { return stdlibHTTP1Client(10 * time.Second) }},
		{"cleartext prior-knowledge HTTP/2", 2, func() *http.Client { return stdlibH2CClient(10 * time.Second) }},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			srv := newTestMCPServer(t, "")
			started := make(chan struct{})
			release := make(chan struct{})
			addBlockingTool(srv, "slow-echo", started, release, "external-drained-ok")

			// Keep ListenHTTP's context uncanceled to verify external Server.Shutdown coordination.
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()

			listenDone := make(chan error, 1)
			go func() {
				listenDone <- srv.ListenHTTP(ctx, "127.0.0.1:0")
			}()

			addr := waitForListenAddr(t, srv, listenDone)
			endpoint := "http://" + addr + "/mcp"

			client := tt.client()
			defer client.CloseIdleConnections()

			sessionID := initMCPSession(t, client, endpoint, tt.wantProto)
			callDone := startToolCall(client, endpoint, sessionID, "slow-echo")

			select {
			case <-started:
			case <-time.After(5 * time.Second):
				t.Fatal("in-flight tool call never reached handler")
			}

			shutdownDone := make(chan error, 1)
			go func() {
				shutdownCtx, shutdownCancel := context.WithTimeout(context.Background(), 5*time.Second)
				defer shutdownCancel()
				shutdownDone <- srv.Shutdown(shutdownCtx)
			}()

			waitForListenerClosed(t, addr)

			// Neither ListenHTTP nor Server.Shutdown may return while the request is in flight.
			select {
			case err := <-listenDone:
				close(release)
				t.Fatalf("ListenHTTP returned early (%v) during external Server.Shutdown", err)
			case err := <-shutdownDone:
				close(release)
				t.Fatalf("Server.Shutdown returned early (%v) while request was still in flight", err)
			case <-time.After(100 * time.Millisecond):
			}

			close(release)

			res := <-callDone
			if res.err != nil {
				t.Fatalf("in-flight request failed: %v", res.err)
			}
			if res.proto != tt.wantProto {
				t.Errorf("ProtoMajor = %d, want %d", res.proto, tt.wantProto)
			}
			if res.status != http.StatusOK || !strings.Contains(res.body, "external-drained-ok") {
				t.Errorf("response = (%d, %q), want 200 with external-drained-ok", res.status, res.body)
			}

			select {
			case err := <-shutdownDone:
				if err != nil {
					t.Errorf("Server.Shutdown() = %v, want nil", err)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("Server.Shutdown did not return after drain")
			}

			select {
			case err := <-listenDone:
				if err != nil {
					t.Errorf("ListenHTTP() = %v, want nil", err)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("ListenHTTP did not return after external Server.Shutdown")
			}
		})
	}
}

// TestListenHTTPShutdownEndsIdleListenStreams pins that a client's standalone
// SSE stream does not hold shutdown. Stock MCP clients keep one GET open for
// the whole session, and http.Server.Shutdown counts it as in-flight work:
// without endListenStreamsOnShutdown, a shutdown with one client attached
// waits out the whole deadline and ListenHTTP returns its error. A tool call
// in flight on the same session must still drain.
func TestListenHTTPShutdownEndsIdleListenStreams(t *testing.T) {
	certPath, keyPath, rootPool := writeLoopbackTLSCert(t)

	tests := []struct {
		name      string
		useTLS    bool
		wantProto int
		client    func() *http.Client
	}{
		{"cleartext HTTP/1.1", false, 1, func() *http.Client { return stdlibHTTP1Client(0) }},
		{"cleartext prior-knowledge HTTP/2", false, 2, func() *http.Client { return stdlibH2CClient(0) }},
		{"TLS HTTP/2", true, 2, func() *http.Client {
			var protocols http.Protocols
			protocols.SetHTTP2(true)
			return &http.Client{Transport: &http.Transport{
				Protocols:       &protocols,
				TLSClientConfig: &tls.Config{RootCAs: rootPool},
			}}
		}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			srv := newTestMCPServer(t, "")
			scheme := "http"
			if tt.useTLS {
				srv.tlsCert = certPath
				srv.tlsKey = keyPath
				scheme = "https"
			}
			// Far longer than the drain below takes, so a held stream shows
			// as a failure and never as a slow pass.
			srv.httpShutdownTimeout = 10 * time.Second
			started := make(chan struct{})
			release := make(chan struct{})
			addBlockingTool(srv, "slow-echo", started, release, "drained-ok")

			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()

			listenDone := make(chan error, 1)
			go func() {
				listenDone <- srv.ListenHTTP(ctx, "127.0.0.1:0")
			}()

			addr := waitForListenAddr(t, srv, listenDone)
			endpoint := scheme + "://" + addr + "/mcp"

			client := tt.client()
			defer client.CloseIdleConnections()

			sessionID := initMCPSession(t, client, endpoint, tt.wantProto)

			// Attach the listen stream. Do returns once the response headers
			// arrive, so the handler is holding the stream from here on.
			listenReq, err := http.NewRequestWithContext(t.Context(), http.MethodGet, endpoint, nil)
			if err != nil {
				t.Fatal(err)
			}
			listenReq.Header.Set("Accept", "text/event-stream")
			listenReq.Header.Set("Mcp-Session-Id", sessionID)
			listenResp, err := client.Do(listenReq)
			if err != nil {
				t.Fatalf("listen stream GET error = %v", err)
			}
			defer func() { _ = listenResp.Body.Close() }()
			if listenResp.StatusCode != http.StatusOK || listenResp.ProtoMajor != tt.wantProto {
				t.Fatalf("listen stream = (HTTP/%d, %d), want (HTTP/%d, 200)",
					listenResp.ProtoMajor, listenResp.StatusCode, tt.wantProto)
			}
			streamEnded := make(chan struct{})
			go func() {
				_, _ = io.Copy(io.Discard, listenResp.Body)
				close(streamEnded)
			}()

			callDone := startToolCall(client, endpoint, sessionID, "slow-echo")
			select {
			case <-started:
			case <-time.After(5 * time.Second):
				t.Fatal("in-flight tool call never reached handler")
			}

			// Before shutdown the stream stays open.
			select {
			case <-streamEnded:
				close(release)
				t.Fatal("listen stream ended before shutdown began")
			case <-time.After(100 * time.Millisecond):
			}

			cancel()

			// Shutdown ends the listen stream at once...
			select {
			case <-streamEnded:
			case <-time.After(5 * time.Second):
				close(release)
				t.Fatal("listen stream still open 5s after shutdown began")
			}

			// ...and still waits for the tool call.
			select {
			case err := <-listenDone:
				close(release)
				t.Fatalf("ListenHTTP returned early (%v) while the tool call was still in flight", err)
			case <-time.After(100 * time.Millisecond):
			}

			close(release)

			res := <-callDone
			if res.err != nil {
				t.Fatalf("in-flight tool call failed: %v", res.err)
			}
			if res.status != http.StatusOK || !strings.Contains(res.body, "drained-ok") {
				t.Errorf("in-flight response = (%d, %q), want 200 with drained-ok", res.status, res.body)
			}

			select {
			case err := <-listenDone:
				if err != nil {
					t.Fatalf("ListenHTTP() = %v with a listen stream attached, want nil", err)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("ListenHTTP did not return after the tool call drained")
			}
		})
	}
}

func TestListenHTTPShutdownDeadlineExhaustion(t *testing.T) {
	t.Run("context cancel deadline exceeded", func(t *testing.T) {
		srv := newTestMCPServer(t, "")
		srv.httpShutdownTimeout = 75 * time.Millisecond
		started := make(chan struct{})
		release := make(chan struct{})
		defer close(release)
		addBlockingTool(srv, "stuck-tool", started, release, "never")

		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()

		listenDone := make(chan error, 1)
		go func() {
			listenDone <- srv.ListenHTTP(ctx, "127.0.0.1:0")
		}()

		addr := waitForListenAddr(t, srv, listenDone)
		endpoint := "http://" + addr + "/mcp"
		client := stdlibH2CClient(5 * time.Second)
		defer client.CloseIdleConnections()

		sessionID := initMCPSession(t, client, endpoint, 2)
		callDone := startToolCall(client, endpoint, sessionID, "stuck-tool")

		select {
		case <-started:
		case <-time.After(5 * time.Second):
			t.Fatal("in-flight tool call never reached handler")
		}

		cancel()

		select {
		case err := <-listenDone:
			if !errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("ListenHTTP() error = %v, want context.DeadlineExceeded", err)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("ListenHTTP hung past shutdown deadline")
		}

		// Force-close after deadline must unblock the client promptly.
		select {
		case <-callDone:
		case <-time.After(3 * time.Second):
			t.Fatal("in-flight client request stayed hung after shutdown deadline")
		}
	})

	t.Run("external Shutdown deadline exceeded", func(t *testing.T) {
		srv := newTestMCPServer(t, "")
		started := make(chan struct{})
		release := make(chan struct{})
		defer close(release)
		addBlockingTool(srv, "stuck-tool", started, release, "never")

		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()

		listenDone := make(chan error, 1)
		go func() {
			listenDone <- srv.ListenHTTP(ctx, "127.0.0.1:0")
		}()

		addr := waitForListenAddr(t, srv, listenDone)
		endpoint := "http://" + addr + "/mcp"
		client := stdlibH2CClient(5 * time.Second)
		defer client.CloseIdleConnections()

		sessionID := initMCPSession(t, client, endpoint, 2)
		callDone := startToolCall(client, endpoint, sessionID, "stuck-tool")

		select {
		case <-started:
		case <-time.After(5 * time.Second):
			t.Fatal("in-flight tool call never reached handler")
		}

		shutdownCtx, shutdownCancel := context.WithTimeout(context.Background(), 75*time.Millisecond)
		defer shutdownCancel()
		shutdownErr := srv.Shutdown(shutdownCtx)
		if !errors.Is(shutdownErr, context.DeadlineExceeded) {
			t.Fatalf("Server.Shutdown() error = %v, want context.DeadlineExceeded", shutdownErr)
		}

		select {
		case err := <-listenDone:
			if !errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("ListenHTTP() error = %v, want context.DeadlineExceeded", err)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("ListenHTTP did not return after external Shutdown deadline")
		}

		select {
		case <-callDone:
		case <-time.After(3 * time.Second):
			t.Fatal("in-flight client request stayed hung after external Shutdown deadline")
		}
	})
}

func TestListenHTTPStartupFailure(t *testing.T) {
	t.Run("address already in use", func(t *testing.T) {
		occupied, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = occupied.Close() }()

		srv := newTestMCPServer(t, "")
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()

		err = srv.ListenHTTP(ctx, occupied.Addr().String())
		if err == nil {
			t.Fatal("ListenHTTP() on occupied port = nil, want bind error")
		}
		if ctx.Err() != nil {
			t.Fatalf("ListenHTTP() waited for context expiration: %v", err)
		}

		srv.mu.RLock()
		hs, runner := srv.httpServer, srv.httpRunner
		srv.mu.RUnlock()
		if hs != nil || runner != nil {
			t.Fatalf("after bind failure: httpServer=%v httpRunner=%v, want both nil", hs, runner)
		}
	})

	t.Run("invalid TLS cert and key", func(t *testing.T) {
		dir := t.TempDir()
		srv := newTestMCPServer(t, "")
		srv.tlsCert = filepath.Join(dir, "missing.crt")
		srv.tlsKey = filepath.Join(dir, "missing.key")

		// Pick a free loopback port so we can also verify ListenHTTP closed the
		// listener socket on ServeTLS failure.
		probe, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		addr := probe.Addr().String()
		if err := probe.Close(); err != nil {
			t.Fatal(err)
		}

		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()

		err = srv.ListenHTTP(ctx, addr)
		if err == nil {
			t.Fatal("ListenHTTP() with missing TLS files = nil, want error")
		}
		if ctx.Err() != nil {
			t.Fatalf("ListenHTTP() waited for context expiration: %v", err)
		}

		srv.mu.RLock()
		hs, runner := srv.httpServer, srv.httpRunner
		srv.mu.RUnlock()
		if hs != nil || runner != nil {
			t.Fatalf("after ServeTLS failure: httpServer=%v httpRunner=%v, want both nil", hs, runner)
		}

		rebind, err := net.Listen("tcp", addr)
		if err != nil {
			t.Fatalf("port %s remained bound after ServeTLS failure: %v", addr, err)
		}
		_ = rebind.Close()
	})

	t.Run("closed server", func(t *testing.T) {
		srv := newTestMCPServer(t, "")
		if err := srv.Close(); err != nil {
			t.Fatalf("Close() error = %v", err)
		}

		err := srv.ListenHTTP(t.Context(), "127.0.0.1:0")
		if err == nil || !strings.Contains(err.Error(), "server is closed") {
			t.Fatalf("ListenHTTP() on a closed server = %v, want the closed-server refusal", err)
		}

		srv.mu.RLock()
		hs, runner, bound := srv.httpServer, srv.httpRunner, srv.httpAddr
		srv.mu.RUnlock()
		if hs != nil || runner != nil || bound != "" {
			t.Fatalf("after refusal: httpServer=%v httpRunner=%v httpAddr=%q, want all unset", hs, runner, bound)
		}
	})

	t.Run("second listener on one server", func(t *testing.T) {
		srv := newTestMCPServer(t, "")
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()

		listenDone := make(chan error, 1)
		go func() {
			listenDone <- srv.ListenHTTP(ctx, "127.0.0.1:0")
		}()
		addr := waitForListenAddr(t, srv, listenDone)

		err := srv.ListenHTTP(ctx, "127.0.0.1:0")
		if err == nil || !strings.Contains(err.Error(), "already listening") {
			t.Fatalf("second ListenHTTP() = %v, want the already-listening refusal", err)
		}

		// The refusal must leave the first listener registered and serving.
		srv.mu.RLock()
		bound := srv.httpAddr
		srv.mu.RUnlock()
		if bound != addr {
			t.Fatalf("httpAddr = %q after the refused second listener, want %q", bound, addr)
		}
		client := stdlibHTTP1Client(5 * time.Second)
		defer client.CloseIdleConnections()
		initMCPSession(t, client, "http://"+addr+"/mcp", 1)

		cancel()
		select {
		case err := <-listenDone:
			if err != nil {
				t.Fatalf("first ListenHTTP() = %v, want nil", err)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("first ListenHTTP did not return after cancel")
		}
	})
}

func TestListenHTTPStalledHeadersHitReadHeaderTimeout(t *testing.T) {
	srv := newTestMCPServer(t, "")
	srv.httpReadHeaderTimeout = 100 * time.Millisecond

	ctx, cancel := context.WithCancel(t.Context())
	listenDone := make(chan error, 1)
	go func() {
		listenDone <- srv.ListenHTTP(ctx, "127.0.0.1:0")
	}()
	t.Cleanup(func() {
		cancel()
		select {
		case err := <-listenDone:
			if err != nil {
				t.Errorf("ListenHTTP() cleanup error = %v", err)
			}
		case <-time.After(5 * time.Second):
			t.Error("ListenHTTP did not exit during cleanup")
		}
	})

	addr := waitForListenAddr(t, srv, listenDone)

	conn, err := net.DialTimeout("tcp", addr, 2*time.Second)
	if err != nil {
		t.Fatalf("Dial() error = %v", err)
	}
	defer func() { _ = conn.Close() }()

	// Write incomplete HTTP/1.1 headers (missing final CRLF) and stall.
	if _, err := io.WriteString(conn, "POST /mcp HTTP/1.1\r\nHost: "+addr+"\r\n"); err != nil {
		t.Fatalf("write partial headers error = %v", err)
	}

	if err := conn.SetReadDeadline(time.Now().Add(2 * time.Second)); err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	var buf [64]byte
	_, readErr := conn.Read(buf[:])
	elapsed := time.Since(start)

	if readErr == nil {
		t.Fatalf("Read() unexpectedly succeeded (%q), want connection close from ReadHeaderTimeout", string(buf[:]))
	}
	var netErr net.Error
	if errors.As(readErr, &netErr) && netErr.Timeout() {
		t.Fatalf("stalled connection hit client read deadline (%v) instead of server ReadHeaderTimeout (100ms)", elapsed)
	}
}

func TestListenHTTPLongRunningResponseExceedsReadHeaderTimeout(t *testing.T) {
	tests := []struct {
		name      string
		wantProto int
		client    func() *http.Client
	}{
		{"cleartext HTTP/1.1", 1, func() *http.Client { return stdlibHTTP1Client(10 * time.Second) }},
		{"cleartext prior-knowledge HTTP/2", 2, func() *http.Client { return stdlibH2CClient(10 * time.Second) }},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			srv := newTestMCPServer(t, "")
			srv.httpReadHeaderTimeout = 50 * time.Millisecond
			srv.mcpServer.AddTool(&gomcp.Tool{
				Name:        "slow-stream",
				InputSchema: map[string]any{"type": "object"},
			}, func(ctx context.Context, _ *gomcp.CallToolRequest) (*gomcp.CallToolResult, error) {
				// Deliberately exceed ReadHeaderTimeout (4x) to confirm WriteTimeout stays 0.
				select {
				case <-time.After(200 * time.Millisecond):
					return &gomcp.CallToolResult{
						Content: []gomcp.Content{&gomcp.TextContent{Text: "slow-response-ok"}},
					}, nil
				case <-ctx.Done():
					return nil, ctx.Err()
				}
			})

			ctx, cancel := context.WithCancel(t.Context())
			listenDone := make(chan error, 1)
			go func() {
				listenDone <- srv.ListenHTTP(ctx, "127.0.0.1:0")
			}()
			t.Cleanup(func() {
				cancel()
				select {
				case err := <-listenDone:
					if err != nil {
						t.Errorf("ListenHTTP() cleanup error = %v", err)
					}
				case <-time.After(5 * time.Second):
					t.Error("ListenHTTP did not exit during cleanup")
				}
			})

			addr := waitForListenAddr(t, srv, listenDone)
			endpoint := "http://" + addr + "/mcp"
			client := tt.client()
			defer client.CloseIdleConnections()

			sessionID := initMCPSession(t, client, endpoint, tt.wantProto)
			res := <-startToolCall(client, endpoint, sessionID, "slow-stream")
			if res.err != nil {
				t.Fatalf("long-running tool call error = %v", res.err)
			}
			if res.proto != tt.wantProto {
				t.Errorf("ProtoMajor = %d, want %d", res.proto, tt.wantProto)
			}
			if res.status != http.StatusOK {
				t.Errorf("status = %d, want 200; body = %q", res.status, res.body)
			}
			if !strings.Contains(res.body, "slow-response-ok") {
				t.Errorf("body = %q, want substring %q", res.body, "slow-response-ok")
			}
		})
	}
}
