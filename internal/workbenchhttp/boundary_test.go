package workbenchhttp

import (
	"bufio"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func assertSecurityHeaders(t *testing.T, h http.Header) {
	t.Helper()
	want := map[string]string{
		"Cache-Control":                "no-store",
		"X-Content-Type-Options":       "nosniff",
		"Referrer-Policy":              "no-referrer",
		"Cross-Origin-Opener-Policy":   "same-origin",
		"Cross-Origin-Resource-Policy": "same-origin",
		"Content-Security-Policy":      workbenchCSP,
	}
	for k, v := range want {
		if got := h.Get(k); got != v {
			t.Errorf("header %s = %q, want %q", k, got, v)
		}
	}
	for k := range h {
		if strings.HasPrefix(strings.ToLower(k), "access-control-") {
			t.Errorf("unexpected CORS header %s: %q", k, h.Get(k))
		}
	}
}

func makeBoundaryFixture(t *testing.T) (http.Handler, *SessionStore, string, *atomic.Int32) {
	t.Helper()
	clk := newFakeClock()
	sessions := NewSessionStore(clk.Now, nil)
	sec, err := sessions.MintLaunchSecret()
	if err != nil {
		t.Fatal(err)
	}
	tok, err := sessions.Redeem(sec)
	if err != nil {
		t.Fatal(err)
	}

	var calls atomic.Int32
	routes := map[string]routeSpec{
		"/": {method: http.MethodGet, auth: authNone, handler: func(w http.ResponseWriter, _ *http.Request) {
			calls.Add(1)
			w.WriteHeader(http.StatusOK)
		}},
		"/assets/boot.js": {method: http.MethodGet, auth: authNone, handler: func(w http.ResponseWriter, _ *http.Request) {
			calls.Add(1)
			w.WriteHeader(http.StatusOK)
		}},
		"/api/v1/session": {method: http.MethodPost, auth: authBootstrap, handler: func(w http.ResponseWriter, _ *http.Request) {
			calls.Add(1)
			w.WriteHeader(http.StatusCreated)
		}},
		"/api/v1/ops/board": {method: http.MethodGet, auth: authSession, handler: func(w http.ResponseWriter, _ *http.Request) {
			calls.Add(1)
			w.WriteHeader(http.StatusOK)
		}},
	}
	return newBoundaryHandler("127.0.0.1:43210", sessions, routes), sessions, tok, &calls
}

func TestBoundaryIsolatedMutations(t *testing.T) {
	const host = "127.0.0.1:43210"
	const origin = "http://" + host

	h, sessions, validToken, calls := makeBoundaryFixture(t)

	newValidSessionReq := func() *http.Request {
		r := httptest.NewRequest(http.MethodPost, "http://"+host+"/api/v1/session", strings.NewReader(`{"k":"x"}`))
		r.Host = host
		r.RequestURI = "/api/v1/session"
		r.Header.Set("Origin", origin)
		r.Header.Set("Sec-Fetch-Site", "same-origin")
		r.Header.Set(HeaderWorkbench, "1")
		return r
	}
	newValidBoardReq := func() *http.Request {
		r := httptest.NewRequest(http.MethodGet, "http://"+host+"/api/v1/ops/board", nil)
		r.Host = host
		r.RequestURI = "/api/v1/ops/board"
		r.Header.Set("Sec-Fetch-Site", "same-origin")
		r.Header.Set(HeaderSession, validToken)
		return r
	}
	newValidRootReq := func() *http.Request {
		r := httptest.NewRequest(http.MethodGet, "http://"+host+"/", nil)
		r.Host = host
		r.RequestURI = "/"
		return r
	}

	// Positive controls first.
	for _, tc := range []struct {
		name   string
		req    func() *http.Request
		status int
	}{
		{"valid GET /", newValidRootReq, http.StatusOK},
		{"valid GET / with Sec-Fetch-Site none", func() *http.Request {
			r := newValidRootReq()
			r.Header.Set("Sec-Fetch-Site", "none")
			return r
		}, http.StatusOK},
		{"valid GET / same-site navigate", func() *http.Request {
			r := newValidRootReq()
			r.Header.Set("Sec-Fetch-Site", "same-site")
			r.Header.Set("Sec-Fetch-Mode", "navigate")
			return r
		}, http.StatusOK},
		{"valid GET / cross-site navigate", func() *http.Request {
			r := newValidRootReq()
			r.Header.Set("Sec-Fetch-Site", "cross-site")
			r.Header.Set("Sec-Fetch-Mode", "navigate")
			return r
		}, http.StatusOK},
		{"valid POST /api/v1/session", newValidSessionReq, http.StatusCreated},
		{"valid GET /api/v1/ops/board", newValidBoardReq, http.StatusOK},
	} {
		t.Run("allow/"+tc.name, func(t *testing.T) {
			before := calls.Load()
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, tc.req())
			if rec.Code != tc.status {
				t.Fatalf("status = %d, want %d", rec.Code, tc.status)
			}
			if calls.Load() != before+1 {
				t.Fatalf("handler calls = %d, want %d", calls.Load(), before+1)
			}
			assertSecurityHeaders(t, rec.Header())
		})
	}

	// Isolated refusal mutations: each mutates ONE attribute on an otherwise valid request.
	mutations := []struct {
		name   string
		req    func() *http.Request
		status int
	}{
		// Raw request target (400)
		{"absolute-form target", func() *http.Request {
			r := newValidRootReq()
			r.RequestURI = "http://" + host + "/"
			return r
		}, http.StatusBadRequest},
		{"query string on root", func() *http.Request {
			r := newValidRootReq()
			r.RequestURI = "/?foo=bar"
			return r
		}, http.StatusBadRequest},
		{"query string on api", func() *http.Request {
			r := newValidBoardReq()
			r.RequestURI = "/api/v1/ops/board?x=1"
			return r
		}, http.StatusBadRequest},
		{"double slash path", func() *http.Request {
			r := newValidRootReq()
			r.RequestURI = "//api/v1/ops/board"
			return r
		}, http.StatusBadRequest},
		{"dot segment traversal", func() *http.Request {
			r := newValidRootReq()
			r.RequestURI = "/assets/../"
			return r
		}, http.StatusBadRequest},
		{"dot segment single", func() *http.Request {
			r := newValidRootReq()
			r.RequestURI = "/assets/./boot.js"
			return r
		}, http.StatusBadRequest},
		{"backslash in target", func() *http.Request {
			r := newValidRootReq()
			r.RequestURI = `/assets\boot.js`
			return r
		}, http.StatusBadRequest},
		{"percent-encoded slash", func() *http.Request {
			r := newValidRootReq()
			r.RequestURI = "/assets%2Fboot.js"
			return r
		}, http.StatusBadRequest},
		{"percent-encoded backslash", func() *http.Request {
			r := newValidRootReq()
			r.RequestURI = "/assets%5cboot.js"
			return r
		}, http.StatusBadRequest},

		// Duplicate boundary/auth headers (400)
		{"duplicate Origin header", func() *http.Request {
			r := newValidSessionReq()
			r.Header.Add("Origin", origin)
			return r
		}, http.StatusBadRequest},
		{"duplicate X-Golem-Workbench header", func() *http.Request {
			r := newValidSessionReq()
			r.Header.Add(HeaderWorkbench, "1")
			return r
		}, http.StatusBadRequest},
		{"duplicate X-Golem-Workbench-Session header", func() *http.Request {
			r := newValidBoardReq()
			r.Header.Add(HeaderSession, validToken)
			return r
		}, http.StatusBadRequest},

		// Exact Host (403)
		{"localhost Host refused", func() *http.Request {
			r := newValidBoardReq()
			r.Host = "localhost:43210"
			return r
		}, http.StatusForbidden},
		{"wrong port Host refused", func() *http.Request {
			r := newValidBoardReq()
			r.Host = "127.0.0.1:9999"
			return r
		}, http.StatusForbidden},
		{"portless Host refused", func() *http.Request {
			r := newValidBoardReq()
			r.Host = "127.0.0.1"
			return r
		}, http.StatusForbidden},

		// OPTIONS preflight including OPTIONS * (403)
		{"OPTIONS on session route", func() *http.Request {
			r := newValidSessionReq()
			r.Method = http.MethodOptions
			return r
		}, http.StatusForbidden},
		{"OPTIONS star", func() *http.Request {
			r := newValidRootReq()
			r.Method = http.MethodOptions
			r.RequestURI = "*"
			return r
		}, http.StatusForbidden},

		// Origin checks (403)
		{"POST missing Origin", func() *http.Request {
			r := newValidSessionReq()
			r.Header.Del("Origin")
			return r
		}, http.StatusForbidden},
		{"POST Origin null", func() *http.Request {
			r := newValidSessionReq()
			r.Header.Set("Origin", "null")
			return r
		}, http.StatusForbidden},
		{"POST wrong port Origin", func() *http.Request {
			r := newValidSessionReq()
			r.Header.Set("Origin", "http://127.0.0.1:11111")
			return r
		}, http.StatusForbidden},
		{"GET wrong Origin", func() *http.Request {
			r := newValidBoardReq()
			r.Header.Set("Origin", "http://localhost:43210")
			return r
		}, http.StatusForbidden},
		{"PUT missing Origin refused", func() *http.Request {
			r := newValidBoardReq()
			r.Method = http.MethodPut
			return r
		}, http.StatusForbidden},

		// Sec-Fetch-Site checks (403)
		{"GET / explicit empty Sec-Fetch-Site refused", func() *http.Request {
			r := newValidRootReq()
			r.Header.Set("Sec-Fetch-Site", "")
			return r
		}, http.StatusForbidden},
		{"GET / cross-site without navigate", func() *http.Request {
			r := newValidRootReq()
			r.Header.Set("Sec-Fetch-Site", "cross-site")
			r.Header.Set("Sec-Fetch-Mode", "cors")
			return r
		}, http.StatusForbidden},
		{"GET / same-site without navigate", func() *http.Request {
			r := newValidRootReq()
			r.Header.Set("Sec-Fetch-Site", "same-site")
			r.Header.Set("Sec-Fetch-Mode", "no-cors")
			return r
		}, http.StatusForbidden},
		{"GET /api/v1/ops/board Sec-Fetch-Site none refused", func() *http.Request {
			r := newValidBoardReq()
			r.Header.Set("Sec-Fetch-Site", "none")
			return r
		}, http.StatusForbidden},
		{"GET /api/v1/ops/board Sec-Fetch-Site same-site navigate refused", func() *http.Request {
			r := newValidBoardReq()
			r.Header.Set("Sec-Fetch-Site", "same-site")
			r.Header.Set("Sec-Fetch-Mode", "navigate")
			return r
		}, http.StatusForbidden},
		{"GET /api/v1/ops/board Sec-Fetch-Site cross-site navigate refused", func() *http.Request {
			r := newValidBoardReq()
			r.Header.Set("Sec-Fetch-Site", "cross-site")
			r.Header.Set("Sec-Fetch-Mode", "navigate")
			return r
		}, http.StatusForbidden},
		{"POST /api/v1/session Sec-Fetch-Site cross-site refused", func() *http.Request {
			r := newValidSessionReq()
			r.Header.Set("Sec-Fetch-Site", "cross-site")
			return r
		}, http.StatusForbidden},

		// Exact path lookup (404)
		{"unknown path", func() *http.Request {
			r := newValidBoardReq()
			r.RequestURI = "/api/v1/unknown"
			return r
		}, http.StatusNotFound},
		{"unlisted asset path", func() *http.Request {
			r := newValidRootReq()
			r.RequestURI = "/assets/secret.js"
			return r
		}, http.StatusNotFound},
		{"percent-encoded dots unlisted asset", func() *http.Request {
			r := newValidRootReq()
			r.RequestURI = "/assets/%2e%2e"
			return r
		}, http.StatusNotFound},

		// Exact method lookup (405)
		{"HEAD on GET / refused 405", func() *http.Request {
			r := newValidRootReq()
			r.Method = http.MethodHead
			return r
		}, http.StatusMethodNotAllowed},
		{"HEAD on GET /api/v1/ops/board refused 405", func() *http.Request {
			r := newValidBoardReq()
			r.Method = http.MethodHead
			return r
		}, http.StatusMethodNotAllowed},
		{"GET on POST /api/v1/session refused 405", func() *http.Request {
			r := newValidSessionReq()
			r.Method = http.MethodGet
			return r
		}, http.StatusMethodNotAllowed},
		{"POST on GET /api/v1/ops/board refused 405", func() *http.Request {
			r := newValidBoardReq()
			r.Method = http.MethodPost
			r.Header.Set("Origin", origin)
			return r
		}, http.StatusMethodNotAllowed},

		// Bootstrap header (403)
		{"POST /api/v1/session missing X-Golem-Workbench", func() *http.Request {
			r := newValidSessionReq()
			r.Header.Del(HeaderWorkbench)
			return r
		}, http.StatusForbidden},
		{"POST /api/v1/session wrong X-Golem-Workbench", func() *http.Request {
			r := newValidSessionReq()
			r.Header.Set(HeaderWorkbench, "2")
			return r
		}, http.StatusForbidden},

		// Session auth (401)
		{"GET /api/v1/ops/board missing session token", func() *http.Request {
			r := newValidBoardReq()
			r.Header.Del(HeaderSession)
			return r
		}, http.StatusUnauthorized},
		{"GET /api/v1/ops/board wrong session token", func() *http.Request {
			r := newValidBoardReq()
			r.Header.Set(HeaderSession, "not-a-valid-token")
			return r
		}, http.StatusUnauthorized},
	}

	for _, tc := range mutations {
		t.Run("refuse/"+tc.name, func(t *testing.T) {
			before := calls.Load()
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, tc.req())
			if rec.Code != tc.status {
				t.Fatalf("status = %d, want %d (body=%q)", rec.Code, tc.status, rec.Body.String())
			}
			if calls.Load() != before {
				t.Fatalf("protected handler invoked on refused request (%d != %d)", calls.Load(), before)
			}
			assertSecurityHeaders(t, rec.Header())
		})
	}

	// Revoked session token must return 401.
	sessions.RevokeAll()
	before := calls.Load()
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, newValidBoardReq())
	if rec.Code != http.StatusUnauthorized || calls.Load() != before {
		t.Fatalf("revoked token: status=%d calls=%d, want 401 and zero calls", rec.Code, calls.Load()-before)
	}
	assertSecurityHeaders(t, rec.Header())
}

func TestBoundaryRawTCPDuplicateHostAndOptionsStar(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ln.Close() }()

	host := ln.Addr().String()
	var handlerCalls atomic.Int32
	sessions := NewSessionStore(nil, nil)
	h := newBoundaryHandler(host, sessions, map[string]routeSpec{
		"/": {method: http.MethodGet, auth: authNone, handler: func(w http.ResponseWriter, _ *http.Request) {
			handlerCalls.Add(1)
			w.WriteHeader(http.StatusOK)
		}},
	})
	srv := &http.Server{
		Handler:                      h,
		DisableGeneralOptionsHandler: true,
		ReadHeaderTimeout:            5 * time.Second,
	}
	go func() { _ = srv.Serve(ln) }()
	defer func() { _ = srv.Close() }()

	sendRaw := func(raw string) *http.Response {
		t.Helper()
		conn, err := net.DialTimeout("tcp", host, 2*time.Second)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = conn.Close() }()
		_ = conn.SetDeadline(time.Now().Add(2 * time.Second))
		if _, err := conn.Write([]byte(raw)); err != nil {
			t.Fatal(err)
		}
		resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
		if err != nil {
			t.Fatal(err)
		}
		return resp
	}

	// 1. Duplicate Host header: rejected pre-handler by Go net/http.Server with 400 and zero handler calls.
	dupResp := sendRaw("GET / HTTP/1.1\r\nHost: " + host + "\r\nHost: " + host + "\r\nConnection: close\r\n\r\n")
	_ = dupResp.Body.Close()
	if dupResp.StatusCode != http.StatusBadRequest {
		t.Fatalf("duplicate Host status = %d, want 400", dupResp.StatusCode)
	}
	if handlerCalls.Load() != 0 {
		t.Fatalf("duplicate Host invoked handler %d times, want 0", handlerCalls.Load())
	}

	// 2. OPTIONS * hits boundary middleware (DisableGeneralOptionsHandler: true) and returns 403 + security headers.
	optResp := sendRaw("OPTIONS * HTTP/1.1\r\nHost: " + host + "\r\nConnection: close\r\n\r\n")
	_ = optResp.Body.Close()
	if optResp.StatusCode != http.StatusForbidden {
		t.Fatalf("OPTIONS * status = %d, want 403", optResp.StatusCode)
	}
	if handlerCalls.Load() != 0 {
		t.Fatalf("OPTIONS * invoked handler %d times, want 0", handlerCalls.Load())
	}
	assertSecurityHeaders(t, optResp.Header)
}
