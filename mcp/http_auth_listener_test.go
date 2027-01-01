package mcp

import (
	"bufio"
	"context"
	"crypto/tls"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httptrace"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	gomcp "github.com/modelcontextprotocol/go-sdk/mcp"
)

// listenerToken is the bearer token the listener tests configure.
const listenerToken = "Az09-._~+/abc=="

// listenerTimeout bounds every client request and raw connection in the
// listener tests, so a regression fails instead of hanging.
const listenerTimeout = 30 * time.Second

// h2cUpgradeSettings is a valid HTTP2-Settings value for an h2c upgrade.
const h2cUpgradeSettings = "AAMAAABkAAQAAP__"

// startMCPListener serves srv on a loopback httptest server through the
// http.Server ListenHTTP builds: TLS with HTTP/2 negotiated when useTLS, h2c
// otherwise. The server's own client is bounded by listenerTimeout.
func startMCPListener(t *testing.T, srv *Server, useTLS bool) *httptest.Server {
	t.Helper()

	ts := httptest.NewUnstartedServer(nil)
	ts.Config = srv.newHTTPServer("", useTLS)
	if useTLS {
		ts.EnableHTTP2 = true
		ts.StartTLS()
	} else {
		ts.Start()
	}
	t.Cleanup(ts.Close)
	ts.Client().Timeout = listenerTimeout
	return ts
}

// h2cPriorKnowledgeClient speaks HTTP/2 over cleartext TCP from the first
// byte, without an HTTP/1.1 upgrade. Only UnencryptedHTTP2 is enabled so the
// client cannot silently fall back to HTTP/1.1. Callers release its
// connections with CloseIdleConnections.
func h2cPriorKnowledgeClient() *http.Client {
	var protocols http.Protocols
	protocols.SetUnencryptedHTTP2(true)
	return &http.Client{
		Timeout:   listenerTimeout,
		Transport: &http.Transport{Protocols: &protocols},
	}
}

// listenerCases are the ways a client reaches ListenHTTP's server: both
// protocols an h2c listener accepts, and HTTP/2 over TLS.
var listenerCases = []struct {
	name   string
	useTLS bool
	proto  int // expected resp.ProtoMajor
	client func(t *testing.T, ts *httptest.Server) *http.Client
}{
	{"h2c listener, HTTP/1.1", false, 1, func(_ *testing.T, ts *httptest.Server) *http.Client { return ts.Client() }},
	{"h2c listener, prior knowledge", false, 2, func(t *testing.T, _ *httptest.Server) *http.Client {
		c := h2cPriorKnowledgeClient()
		t.Cleanup(c.CloseIdleConnections)
		return c
	}},
	{"TLS listener, HTTP/2", true, 2, func(_ *testing.T, ts *httptest.Server) *http.Client { return ts.Client() }},
}

// mcpRequest builds a request to url carrying mcpHeaders, the initialize
// body when method is POST, and auth as the Authorization value when set.
func mcpRequest(t *testing.T, method, url, auth string) *http.Request {
	t.Helper()

	var body io.Reader
	if method == http.MethodPost {
		body = strings.NewReader(initializeBody)
	}
	req, err := http.NewRequest(method, url, body)
	if err != nil {
		t.Fatalf("NewRequest(%s %s) error = %v", method, url, err)
	}
	mcpHeaders(req.Header)
	if auth != "" {
		req.Header.Set("Authorization", auth)
	}
	return req
}

// sendRequest sends req through c and returns the response with its body
// closed unread; callers inspect only the status line and headers.
func sendRequest(t *testing.T, c *http.Client, req *http.Request) *http.Response {
	t.Helper()

	resp, err := c.Do(req)
	if err != nil {
		t.Fatalf("%s %s error = %v", req.Method, req.URL.Path, err)
	}
	_ = resp.Body.Close()
	return resp
}

// rawHTTP1Response writes request verbatim to ts over HTTP/1.1 (negotiated by
// ALPN on a TLS server) and returns the parsed response (with body closed).
func rawHTTP1Response(t *testing.T, ts *httptest.Server, request string) *http.Response {
	t.Helper()

	addr := ts.Listener.Addr().String()
	dialer := &net.Dialer{Timeout: listenerTimeout}
	var (
		conn net.Conn
		err  error
	)
	if ts.TLS != nil {
		cfg := ts.Client().Transport.(*http.Transport).TLSClientConfig.Clone()
		cfg.NextProtos = []string{"http/1.1"}
		conn, err = tls.DialWithDialer(dialer, "tcp", addr, cfg)
	} else {
		conn, err = dialer.Dial("tcp", addr)
	}
	if err != nil {
		t.Fatalf("dial %s error = %v", addr, err)
	}
	defer func() { _ = conn.Close() }()
	if err := conn.SetDeadline(time.Now().Add(listenerTimeout)); err != nil {
		t.Fatalf("SetDeadline() error = %v", err)
	}

	if _, err := io.WriteString(conn, request); err != nil {
		t.Fatalf("write request error = %v", err)
	}
	resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
	if err != nil {
		t.Fatalf("ReadResponse() error = %v", err)
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()
	return resp
}

// rawHTTP1Status writes request verbatim to ts over HTTP/1.1 (negotiated by
// ALPN on a TLS server) and returns the response status.
func rawHTTP1Status(t *testing.T, ts *httptest.Server, request string) int {
	t.Helper()
	return rawHTTP1Response(t, ts, request).StatusCode
}

// countMCPRequests counts every JSON-RPC request srv's SDK server
// dispatches, initialize included, so a test can tell whether an HTTP
// request reached MCP at all.
func countMCPRequests(srv *Server) *atomic.Int64 {
	n := new(atomic.Int64)
	srv.mcpServer.AddReceivingMiddleware(func(next gomcp.MethodHandler) gomcp.MethodHandler {
		return func(ctx context.Context, method string, req gomcp.Request) (gomcp.Result, error) {
			n.Add(1)
			return next(ctx, method, req)
		}
	})
	return n
}

// spaceReader is an endless source of ASCII spaces.
type spaceReader struct{}

func (spaceReader) Read(p []byte) (int, error) {
	for i := range p {
		p[i] = ' '
	}
	return len(p), nil
}

// paddedInitialize returns size bytes: initializeBody followed by spaces,
// which JSON ignores, so the whole body is still one valid initialize
// request the SDK would dispatch if it read it.
func paddedInitialize(size int64) io.Reader {
	return io.MultiReader(strings.NewReader(initializeBody),
		io.LimitReader(spaceReader{}, size-int64(len(initializeBody))))
}

// TestListenerOptionsStar pins DisableGeneralOptionsHandler: with a token,
// unauthenticated "OPTIONS *" reaches the gate and receives 401 instead of
// Go's built-in 200, while an authenticated "OPTIONS *" passes the gate into
// the MCP handler (returning 400 Bad Request without WWW-Authenticate).
func TestListenerOptionsStar(t *testing.T) {
	tests := []struct {
		name     string
		token    string
		auth     string
		useTLS   bool
		want     int
		wantAuth string
	}{
		{"cleartext, token, unauthenticated", listenerToken, "", false, http.StatusUnauthorized, `Bearer realm="go-llm-mcp"`},
		{"cleartext, token, authenticated", listenerToken, "Authorization: Bearer " + listenerToken + "\r\n", false, http.StatusBadRequest, ""},
		{"cleartext, no token", "", "", false, http.StatusOK, ""},
		{"TLS, token, unauthenticated", listenerToken, "", true, http.StatusUnauthorized, `Bearer realm="go-llm-mcp"`},
		{"TLS, token, authenticated", listenerToken, "Authorization: Bearer " + listenerToken + "\r\n", true, http.StatusBadRequest, ""},
		{"TLS, no token", "", "", true, http.StatusOK, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ts := startMCPListener(t, newTestMCPServer(t, tt.token), tt.useTLS)
			request := "OPTIONS * HTTP/1.1\r\nHost: " + ts.Listener.Addr().String() + "\r\n" + tt.auth + "Content-Length: 0\r\n\r\n"
			resp := rawHTTP1Response(t, ts, request)
			if resp.StatusCode != tt.want {
				t.Fatalf("OPTIONS * status = %d, want %d", resp.StatusCode, tt.want)
			}
			if got := resp.Header.Get("WWW-Authenticate"); got != tt.wantAuth {
				t.Fatalf("OPTIONS * WWW-Authenticate = %q, want %q", got, tt.wantAuth)
			}
		})
	}
}

func TestListenerRequiresBearerOnEveryPath(t *testing.T) {
	for _, lc := range listenerCases {
		t.Run(lc.name, func(t *testing.T) {
			ts := startMCPListener(t, newTestMCPServer(t, listenerToken), lc.useTLS)
			c := lc.client(t, ts)

			for _, r := range []struct{ method, path string }{
				{http.MethodPost, "/mcp"},
				{http.MethodGet, "/"},
				{http.MethodGet, "/healthz"},
				{http.MethodPost, "/mcp/extra"},
			} {
				resp := sendRequest(t, c, mcpRequest(t, r.method, ts.URL+r.path, ""))
				if resp.ProtoMajor != lc.proto {
					t.Errorf("%s %s: ProtoMajor = %d, want %d", r.method, r.path, resp.ProtoMajor, lc.proto)
				}
				if resp.StatusCode != http.StatusUnauthorized {
					t.Errorf("%s %s without bearer: status = %d, want %d", r.method, r.path, resp.StatusCode, http.StatusUnauthorized)
				}
			}
			resp := sendRequest(t, c, mcpRequest(t, http.MethodPost, ts.URL+"/mcp", "Bearer "+listenerToken))
			if resp.StatusCode != http.StatusOK {
				t.Errorf("POST /mcp with bearer: status = %d, want %d", resp.StatusCode, http.StatusOK)
			}
		})
	}
}

// TestH2CStreamsRequireBearer checks each stream on one prior-knowledge
// connection separately: two refusals do not end the connection, and a
// later authenticated stream on it succeeds.
func TestH2CStreamsRequireBearer(t *testing.T) {
	ts := startMCPListener(t, newTestMCPServer(t, listenerToken), false)
	c := h2cPriorKnowledgeClient()
	t.Cleanup(c.CloseIdleConnections)

	conns := map[net.Conn]bool{}
	trace := &httptrace.ClientTrace{GotConn: func(info httptrace.GotConnInfo) { conns[info.Conn] = true }}
	for i, tt := range []struct {
		auth string
		want int
	}{
		{"", http.StatusUnauthorized},
		{"", http.StatusUnauthorized},
		{"Bearer " + listenerToken, http.StatusOK},
	} {
		req := mcpRequest(t, http.MethodPost, ts.URL+"/mcp", tt.auth)
		req = req.WithContext(httptrace.WithClientTrace(req.Context(), trace))
		resp := sendRequest(t, c, req)
		if resp.ProtoMajor != 2 {
			t.Fatalf("request %d: ProtoMajor = %d, want 2", i+1, resp.ProtoMajor)
		}
		if resp.StatusCode != tt.want {
			t.Errorf("request %d: status = %d, want %d", i+1, resp.StatusCode, tt.want)
		}
	}
	if len(conns) != 1 {
		t.Fatalf("requests used %d connections, want 1", len(conns))
	}
}

// TestObsoleteH2CUpgradeServedOverHTTP1 pins RFC 9113 behavior under stdlib
// http.Protocols: HTTP/1.1 requests carrying "Upgrade: h2c" are never upgraded
// via 101 Switching Protocols. They are served over HTTP/1.1 behind the same
// bearer gate and body limits as ordinary HTTP/1.1 requests.
func TestObsoleteH2CUpgradeServedOverHTTP1(t *testing.T) {
	tests := []struct {
		name        string
		token       string
		authHeader  string
		wantStatus  int
		wantDisptch int64
	}{
		{"token set, no bearer", listenerToken, "", http.StatusUnauthorized, 0},
		{"token set, wrong bearer", listenerToken, "Authorization: Bearer wrong-token\r\n", http.StatusUnauthorized, 0},
		{"token set, valid bearer", listenerToken, "Authorization: Bearer " + listenerToken + "\r\n", http.StatusOK, 1},
		{"no token configured", "", "", http.StatusOK, 1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			srv := newTestMCPServer(t, tt.token)
			dispatched := countMCPRequests(srv)
			ts := startMCPListener(t, srv, false)
			request := "POST /mcp HTTP/1.1\r\nHost: " + ts.Listener.Addr().String() + "\r\n" +
				"Content-Type: application/json\r\nAccept: application/json, text/event-stream\r\n" +
				tt.authHeader +
				"Connection: Upgrade, HTTP2-Settings\r\nUpgrade: h2c\r\nHTTP2-Settings: " + h2cUpgradeSettings + "\r\n" +
				"Content-Length: " + strconv.Itoa(len(initializeBody)) + "\r\n\r\n" + initializeBody
			resp := rawHTTP1Response(t, ts, request)
			if resp.ProtoMajor != 1 {
				t.Errorf("ProtoMajor = %d, want 1", resp.ProtoMajor)
			}
			if resp.StatusCode == http.StatusSwitchingProtocols {
				t.Fatalf("status = 101 Switching Protocols, want RFC 9113 HTTP/1.1 handling (%d)", tt.wantStatus)
			}
			if resp.StatusCode != tt.wantStatus {
				t.Errorf("status = %d, want %d", resp.StatusCode, tt.wantStatus)
			}
			if got := dispatched.Load(); got != tt.wantDisptch {
				t.Errorf("SDK dispatched %d requests, want %d", got, tt.wantDisptch)
			}
		})
	}
}

// TestObsoleteH2CUpgradeWithoutBearerIsNotBuffered pins handler ordering for
// requests carrying Upgrade: h2c: missing/wrong bearer gets 401 with zero body
// bytes read and no credential echo, while a declared oversize body gets 413
// first with zero body bytes read.
func TestObsoleteH2CUpgradeWithoutBearerIsNotBuffered(t *testing.T) {
	tests := []struct {
		name, method, target, proto, auth string
		declared                          bool // Content-Length above the limit
		want                              int
	}{
		{"no bearer", http.MethodPost, "/mcp", "", "", false, http.StatusUnauthorized},
		{"wrong bearer", http.MethodPost, "/mcp", "", "Bearer wrong-token", false, http.StatusUnauthorized},
		{"GET without bearer", http.MethodGet, "/mcp", "", "", false, http.StatusUnauthorized},
		{"PRI preface without bearer", "PRI", "*", "HTTP/2.0", "", false, http.StatusUnauthorized},
		{"declared oversize body without bearer", http.MethodPost, "/mcp", "", "", true, http.StatusRequestEntityTooLarge},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			srv := newTestMCPServer(t, listenerToken)
			body := &countingReader{reader: paddedInitialize(4 * maxMCPHTTPBodyBytes)}
			req := httptest.NewRequest(tt.method, "http://localhost/mcp", body)
			if tt.target == "*" {
				req.URL.Path = "*"
			}
			if tt.proto != "" {
				req.Proto, req.ProtoMajor, req.ProtoMinor = tt.proto, 2, 0
			}
			if tt.declared {
				req.ContentLength = 4 * maxMCPHTTPBodyBytes
			}
			mcpHeaders(req.Header)
			if tt.auth != "" {
				req.Header.Set("Authorization", tt.auth)
			}
			req.Header.Set("Connection", "Upgrade, HTTP2-Settings")
			req.Header.Set("Upgrade", "h2c")
			req.Header.Set("HTTP2-Settings", h2cUpgradeSettings)
			rec := httptest.NewRecorder()

			srv.newHTTPServer("", false).Handler.ServeHTTP(rec, req)

			if rec.Code != tt.want {
				t.Errorf("status = %d, want %d", rec.Code, tt.want)
			}
			wantAuth, wantBody := `Bearer realm="go-llm-mcp"`, "unauthorized\n"
			if tt.want == http.StatusRequestEntityTooLarge {
				wantAuth, wantBody = "", "request body too large\n"
			}
			if got := rec.Header().Get("WWW-Authenticate"); got != wantAuth {
				t.Errorf("WWW-Authenticate = %q, want %q", got, wantAuth)
			}
			if got := rec.Body.String(); got != wantBody {
				t.Errorf("body = %q, want %q", got, wantBody)
			}
			text := rec.Body.String()
			for k, vs := range rec.Header() {
				text += "\n" + k + ": " + strings.Join(vs, "\n")
			}
			assertNoBearerEcho(t, text, listenerToken)
			if _, presented, ok := strings.Cut(tt.auth, " "); ok {
				assertNoBearerEcho(t, text, presented)
			}
			if body.read != 0 {
				t.Errorf("read %d body bytes before refusing, want 0", body.read)
			}
		})
	}
}

func TestTLSRequiresBearer(t *testing.T) {
	ts := startMCPListener(t, newTestMCPServer(t, listenerToken), true)
	for _, tt := range []struct {
		name string
		auth string
		want int
	}{
		{"no bearer", "", http.StatusUnauthorized},
		{"wrong bearer", "Bearer wrong", http.StatusUnauthorized},
		{"configured bearer", "Bearer " + listenerToken, http.StatusOK},
	} {
		t.Run(tt.name, func(t *testing.T) {
			resp := sendRequest(t, ts.Client(), mcpRequest(t, http.MethodPost, ts.URL+"/mcp", tt.auth))
			if resp.ProtoMajor != 2 {
				t.Fatalf("ProtoMajor = %d, want 2", resp.ProtoMajor)
			}
			if resp.StatusCode != tt.want {
				t.Fatalf("status = %d, want %d", resp.StatusCode, tt.want)
			}
		})
	}
}

// TestAuthenticatedStackKeepsCrossOriginAndBodyLimits runs each row against
// the handler directly and over both listeners. Bodies are a valid
// initialize padded with spaces, so a removed limiter would let the SDK read
// and dispatch them; the request counter and, in the direct run, the exact
// bytes read show it did not.
func TestAuthenticatedStackKeepsCrossOriginAndBodyLimits(t *testing.T) {
	const maxBody = maxMCPHTTPBodyBytes
	valid := "Bearer " + listenerToken
	initLen := int64(len(initializeBody))

	rows := []struct {
		name     string
		auth     string
		origin   string
		size     int64 // body bytes
		declared bool  // send Content-Length: size; otherwise the length is unknown
		want     int
		wantMCP  int64 // JSON-RPC requests the SDK dispatches
		wantRead int64 // body bytes the server reads (direct run only)
	}{
		{"valid bearer, hostile origin", valid, "https://malicious.example", initLen, true, http.StatusForbidden, 0, 0},
		{"invalid bearer, hostile origin", "Bearer wrong", "https://malicious.example", initLen, true, http.StatusUnauthorized, 0, 0},
		{"valid bearer, declared oversize body", valid, "", maxBody + 1, true, http.StatusRequestEntityTooLarge, 0, 0},
		{"valid bearer, unknown-length oversize body", valid, "", 4 * maxBody, false, http.StatusBadRequest, 0, maxBody + 1},
		// Control: the same stack dispatches a well-formed request, so the
		// counter and byte count above can register one.
		{"valid bearer, initialize", valid, "", initLen, true, http.StatusOK, 1, initLen},
	}

	runs := []struct {
		name      string
		direct    bool
		useTLS    bool
		wantProto int
		h2cClient bool
	}{
		{"direct", true, false, 0, false},
		{"cleartext listener, HTTP/1.1", false, false, 1, false},
		{"cleartext listener, prior knowledge", false, false, 2, true},
		{"TLS listener", false, true, 2, false},
	}

	for _, run := range runs {
		for _, row := range rows {
			t.Run(run.name+"/"+row.name, func(t *testing.T) {
				srv := newTestMCPServer(t, listenerToken)
				dispatched := countMCPRequests(srv)
				body := &countingReader{reader: paddedInitialize(row.size)}

				var req *http.Request
				var ts *httptest.Server
				if run.direct {
					req = httptest.NewRequest(http.MethodPost, "http://localhost/mcp", body)
				} else {
					ts = startMCPListener(t, srv, run.useTLS)
					var err error
					req, err = http.NewRequest(http.MethodPost, ts.URL+"/mcp", body)
					if err != nil {
						t.Fatalf("NewRequest() error = %v", err)
					}
				}
				req.ContentLength = -1
				if row.declared {
					req.ContentLength = row.size
				}
				mcpHeaders(req.Header)
				req.Header.Set("Authorization", row.auth)
				if row.origin != "" {
					req.Header.Set("Origin", row.origin)
				}

				var status int
				if run.direct {
					rec := httptest.NewRecorder()
					streamableHTTPHandler(srv).ServeHTTP(rec, req)
					status = rec.Code
				} else {
					c := ts.Client()
					if run.h2cClient {
						c = h2cPriorKnowledgeClient()
						t.Cleanup(c.CloseIdleConnections)
					}
					resp, err := c.Do(req)
					if err != nil {
						t.Fatalf("POST error = %v", err)
					}
					// Read the whole response: an SSE reply carries the
					// initialize result only after its headers.
					_, err = io.Copy(io.Discard, resp.Body)
					_ = resp.Body.Close()
					if err != nil {
						t.Fatalf("read response error = %v", err)
					}
					if resp.ProtoMajor != run.wantProto {
						t.Errorf("ProtoMajor = %d, want %d", resp.ProtoMajor, run.wantProto)
					}
					status = resp.StatusCode
				}

				if status != row.want {
					t.Errorf("status = %d, want %d", status, row.want)
				}
				if got := dispatched.Load(); got != row.wantMCP {
					t.Errorf("SDK dispatched %d requests, want %d", got, row.wantMCP)
				}
				if run.direct && int64(body.read) != row.wantRead {
					t.Errorf("server read %d body bytes, want %d", body.read, row.wantRead)
				}
			})
		}
	}
}

// TestAuthenticatedObsoleteH2CUpgradeBodyStaysBounded pins the body limiter
// on requests carrying Upgrade: h2c with an unknown-length oversized body:
// the request is bounded at maxMCPHTTPBodyBytes+1, rejected with 400 by the
// SDK, and never dispatched to MCP.
func TestAuthenticatedObsoleteH2CUpgradeBodyStaysBounded(t *testing.T) {
	srv := newTestMCPServer(t, listenerToken)
	dispatched := countMCPRequests(srv)
	body := &countingReader{reader: paddedInitialize(4 * maxMCPHTTPBodyBytes)}
	req := httptest.NewRequest(http.MethodPost, "http://localhost/mcp", body)
	req.ContentLength = -1
	mcpHeaders(req.Header)
	req.Header.Set("Authorization", "Bearer "+listenerToken)
	req.Header.Set("Connection", "Upgrade, HTTP2-Settings")
	req.Header.Set("Upgrade", "h2c")
	req.Header.Set("HTTP2-Settings", h2cUpgradeSettings)

	rec := httptest.NewRecorder()
	srv.newHTTPServer("", false).Handler.ServeHTTP(rec, req)

	if rec.Code != http.StatusBadRequest {
		t.Errorf("status = %d, want %d", rec.Code, http.StatusBadRequest)
	}
	if got := dispatched.Load(); got != 0 {
		t.Errorf("SDK dispatched %d requests, want 0", got)
	}
	if want := maxMCPHTTPBodyBytes + 1; int64(body.read) != want {
		t.Fatalf("Upgrade: h2c read %d body bytes, want bounded probe of %d", body.read, want)
	}
}

// TestListenHTTPRefusesNonLoopbackWithoutTLS guards the refusal ListenHTTP
// makes before building anything. The context only bounds a regression: a
// removed guard would serve until it expires and then return nil.
func TestListenHTTPRefusesNonLoopbackWithoutTLS(t *testing.T) {
	for _, token := range []string{"", listenerToken} {
		for _, addr := range []string{"0.0.0.0:0", ":0", "192.0.2.1:0"} {
			t.Run("token="+strconv.FormatBool(token != "")+"/"+addr, func(t *testing.T) {
				srv := newTestMCPServer(t, token)
				ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
				defer cancel()

				err := srv.ListenHTTP(ctx, addr)

				if err == nil || !strings.Contains(err.Error(), "requires TLS") {
					t.Fatalf("ListenHTTP(%q) error = %v, want a requires-TLS refusal", addr, err)
				}
				if ctx.Err() != nil {
					t.Fatalf("ListenHTTP(%q) returned only after its context ended", addr)
				}
				srv.mu.RLock()
				built := srv.httpServer != nil
				srv.mu.RUnlock()
				if built {
					t.Fatalf("ListenHTTP(%q) built an http.Server before refusing", addr)
				}
			})
		}
	}
}

// TestListenHTTPBuildsGatedServer checks the server ListenHTTP itself builds
// on loopback cleartext HTTP/2: its bind address, http.Protocols, default
// timeouts, "OPTIONS *" setting, and live prior-knowledge HTTP/2 serving with
// bearer enforcement.
func TestListenHTTPBuildsGatedServer(t *testing.T) {
	const addr = "127.0.0.1:0"
	for _, tt := range []struct {
		token string
		want  int
	}{
		{"", http.StatusOK},
		{listenerToken, http.StatusUnauthorized},
	} {
		t.Run("token="+strconv.FormatBool(tt.token != ""), func(t *testing.T) {
			srv := newTestMCPServer(t, tt.token)
			ctx, cancel := context.WithCancel(t.Context())
			done := make(chan error, 1)
			go func() { done <- srv.ListenHTTP(ctx, addr) }()
			t.Cleanup(func() {
				cancel()
				select {
				case err := <-done:
					if err != nil {
						t.Errorf("ListenHTTP() after cancel = %v, want nil", err)
					}
				case <-time.After(listenerTimeout):
					t.Error("ListenHTTP did not return after its context ended")
				}
			})

			var (
				hs         *http.Server
				listenAddr string
			)
			for deadline := time.Now().Add(listenerTimeout); hs == nil || listenAddr == ""; time.Sleep(time.Millisecond) {
				if time.Now().After(deadline) {
					t.Fatal("ListenHTTP never built its http.Server")
				}
				srv.mu.RLock()
				hs = srv.httpServer
				listenAddr = srv.httpAddr
				srv.mu.RUnlock()
			}
			if hs.Addr != addr {
				t.Errorf("Addr = %q, want %q", hs.Addr, addr)
			}
			if got, want := hs.DisableGeneralOptionsHandler, tt.token != ""; got != want {
				t.Errorf("DisableGeneralOptionsHandler = %v, want %v", got, want)
			}
			if hs.Protocols == nil || !hs.Protocols.HTTP1() || !hs.Protocols.UnencryptedHTTP2() {
				t.Errorf("Protocols = %v, want HTTP1 + UnencryptedHTTP2", hs.Protocols)
			}
			if hs.ReadHeaderTimeout <= 0 || hs.IdleTimeout <= 0 {
				t.Errorf("timeouts = (ReadHeader:%v, Idle:%v), want both > 0", hs.ReadHeaderTimeout, hs.IdleTimeout)
			}

			c := h2cPriorKnowledgeClient()
			t.Cleanup(c.CloseIdleConnections)
			resp := sendRequest(t, c, mcpRequest(t, http.MethodPost, "http://"+listenAddr+"/mcp", ""))
			if resp.ProtoMajor != 2 {
				t.Errorf("ProtoMajor = %d, want 2", resp.ProtoMajor)
			}
			if resp.StatusCode != tt.want {
				t.Errorf("initialize without Authorization: status = %d, want %d", resp.StatusCode, tt.want)
			}
		})
	}
}

func TestNoTokenListenerUnchanged(t *testing.T) {
	for _, lc := range listenerCases {
		t.Run(lc.name, func(t *testing.T) {
			ts := startMCPListener(t, newTestMCPServer(t, ""), lc.useTLS)
			resp := sendRequest(t, lc.client(t, ts), mcpRequest(t, http.MethodPost, ts.URL+"/mcp", ""))
			if resp.ProtoMajor != lc.proto {
				t.Errorf("ProtoMajor = %d, want %d", resp.ProtoMajor, lc.proto)
			}
			if resp.StatusCode != http.StatusOK {
				t.Fatalf("initialize without Authorization: status = %d, want %d", resp.StatusCode, http.StatusOK)
			}
		})
	}
}
