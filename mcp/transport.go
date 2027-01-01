package mcp

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"sync"
	"time"

	gomcp "github.com/modelcontextprotocol/go-sdk/mcp"
)

const (
	maxMCPHTTPBodyBytes int64 = 100 << 20

	defaultHTTPReadHeaderTimeout = 10 * time.Second
	defaultHTTPIdleTimeout       = 90 * time.Second
	defaultHTTPShutdownTimeout   = 30 * time.Second
)

// ErrInvalidHTTPTimeout is returned by NewServer when WithHTTPTimeouts is
// given a negative duration.
var ErrInvalidHTTPTimeout = errors.New("mcp: invalid HTTP timeout")

// WithHTTPTimeouts overrides the HTTP server's ReadHeaderTimeout and
// IdleTimeout. Zero for either duration keeps the default (10s for
// ReadHeaderTimeout, 90s for IdleTimeout). Negative durations fail NewServer
// with ErrInvalidHTTPTimeout before configuration or databases are opened.
//
// ReadTimeout and WriteTimeout remain 0 so long-lived MCP Streamable HTTP SSE
// streams and slow local model generations are not truncated mid-flight.
func WithHTTPTimeouts(readHeader, idle time.Duration) Option {
	return func(s *Server) {
		s.httpTimeoutsSet = true
		s.httpReadHeaderTimeout = readHeader
		s.httpIdleTimeout = idle
	}
}

func (s *Server) finalizeHTTPTimeouts() error {
	if !s.httpTimeoutsSet {
		return nil
	}
	if s.httpReadHeaderTimeout < 0 {
		return fmt.Errorf("%w: read header timeout must not be negative", ErrInvalidHTTPTimeout)
	}
	if s.httpIdleTimeout < 0 {
		return fmt.Errorf("%w: idle timeout must not be negative", ErrInvalidHTTPTimeout)
	}
	return nil
}

func (s *Server) effectiveHTTPReadHeaderTimeout() time.Duration {
	if s.httpReadHeaderTimeout > 0 {
		return s.httpReadHeaderTimeout
	}
	return defaultHTTPReadHeaderTimeout
}

func (s *Server) effectiveHTTPIdleTimeout() time.Duration {
	if s.httpIdleTimeout > 0 {
		return s.httpIdleTimeout
	}
	return defaultHTTPIdleTimeout
}

func (s *Server) effectiveHTTPShutdownTimeout() time.Duration {
	if s.httpShutdownTimeout > 0 {
		return s.httpShutdownTimeout
	}
	return defaultHTTPShutdownTimeout
}

// httpServerRunner coordinates graceful HTTP server shutdown across ListenHTTP
// context cancellation and external Server.Shutdown calls so that ListenHTTP
// never returns before active connections have finished draining.
type httpServerRunner struct {
	server *http.Server

	mu       sync.Mutex
	shutting bool
	done     chan struct{}
	err      error
}

func newHTTPServerRunner(srv *http.Server) *httpServerRunner {
	return &httpServerRunner{
		server: srv,
		done:   make(chan struct{}),
	}
}

// shutdown initiates http.Server.Shutdown once and waits for draining to finish
// (or for ctx to expire if another caller already initiated shutdown).
func (r *httpServerRunner) shutdown(ctx context.Context) error {
	r.mu.Lock()
	if r.shutting {
		r.mu.Unlock()
		select {
		case <-r.done:
			return r.err
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	r.shutting = true
	r.mu.Unlock()

	err := r.server.Shutdown(ctx)
	if errors.Is(err, http.ErrServerClosed) {
		err = nil
	}
	if err != nil {
		// Force-close lingering active connections after deadline exhaustion.
		_ = r.server.Close()
	}

	r.err = err
	close(r.done)
	return err
}

// finishWithoutShutdown marks a server that exited without graceful shutdown
// (for example, a TLS configuration failure) so any concurrent Shutdown call
// never blocks waiting on done.
func (r *httpServerRunner) finishWithoutShutdown() {
	r.mu.Lock()
	if r.shutting {
		r.mu.Unlock()
		<-r.done
		return
	}
	r.shutting = true
	r.mu.Unlock()
	close(r.done)
}

// ListenStdio starts the MCP server on stdin/stdout.
// It blocks until ctx is cancelled or an error occurs.
func (s *Server) ListenStdio(ctx context.Context) error {
	// Stdio is a trusted local single-client transport; remote HTTP is body-limited below.
	return s.mcpServer.Run(ctx, &gomcp.StdioTransport{})
}

// ListenHTTP starts the MCP server over HTTP/1.1 and HTTP/2.
// If TLS was configured via WithTLS, it serves HTTP/1.1 and HTTP/2 over TLS.
// Otherwise it serves HTTP/1.1 and prior-knowledge cleartext HTTP/2 (h2c) via
// standard-library http.Protocols and requires addr to be a loopback address.
// Per RFC 9113, HTTP/1.1 requests carrying "Upgrade: h2c" are handled over
// HTTP/1.1 rather than upgraded via 101 Switching Protocols.
//
// Without WithHTTPBearerToken the HTTP transport is unauthenticated. With it,
// every request that reaches the MCP handler, on either transport and
// including "OPTIONS *", must present the bearer token. TLS encrypts traffic
// but does not authenticate the caller.
//
// Canceling ctx or calling Server.Shutdown stops accepting connections, ends
// idle listen streams (a client's standalone SSE GET) and waits for in-flight
// requests before ListenHTTP returns nil. If requests are still running at
// the shutdown deadline (30s after ctx is canceled, or the deadline of the
// ctx given to Server.Shutdown), their connections are closed and ListenHTTP
// returns an error wrapping context.DeadlineExceeded.
func (s *Server) ListenHTTP(ctx context.Context, addr string) error {
	if s.tlsCert == "" && !isLoopback(addr) {
		return fmt.Errorf("mcp: non-loopback address %q requires TLS (use WithTLS)", addr)
	}
	if ctx.Err() != nil {
		return nil
	}

	listenAddr := addr
	if listenAddr == "" && s.tlsCert != "" {
		listenAddr = ":https"
	}

	ln, err := net.Listen("tcp", listenAddr)
	if err != nil {
		return fmt.Errorf("mcp: listen %q: %w", addr, err)
	}
	defer func() { _ = ln.Close() }()

	httpServer := s.newHTTPServer(addr, s.tlsCert != "")
	runner := newHTTPServerRunner(httpServer)

	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return errors.New("mcp: server is closed")
	}
	if s.httpRunner != nil {
		s.mu.Unlock()
		return errors.New("mcp: HTTP server already listening")
	}
	s.httpServer = httpServer
	s.httpRunner = runner
	s.httpAddr = ln.Addr().String()
	s.mu.Unlock()

	defer func() {
		s.mu.Lock()
		if s.httpRunner == runner {
			s.httpServer = nil
			s.httpRunner = nil
			s.httpAddr = ""
		}
		s.mu.Unlock()
	}()

	serveDone := make(chan struct{})
	ctxWatchDone := make(chan struct{})
	go func() {
		defer close(ctxWatchDone)
		select {
		case <-ctx.Done():
			shutdownCtx, cancel := context.WithTimeout(context.Background(), s.effectiveHTTPShutdownTimeout())
			defer cancel()
			_ = runner.shutdown(shutdownCtx)
		case <-serveDone:
		}
	}()

	if s.tlsCert != "" {
		err = httpServer.ServeTLS(ln, s.tlsCert, s.tlsKey)
	} else {
		err = httpServer.Serve(ln)
	}
	close(serveDone)

	// ErrServerClosed means shutdown has begun (via ctx cancel or Server.Shutdown).
	// Wait until active connections finish draining before returning.
	if errors.Is(err, http.ErrServerClosed) {
		<-runner.done
		<-ctxWatchDone
		if runner.err != nil {
			return fmt.Errorf("mcp: http server shutdown: %w", runner.err)
		}
		return nil
	}

	<-ctxWatchDone
	runner.finishWithoutShutdown()
	return err
}

// newHTTPServer builds the http.Server ListenHTTP serves. Both cleartext and
// TLS listeners use standard-library http.Protocols and serve
// streamableHTTPHandler, wrapped only so that shutdown ends idle listen
// streams. With a token, Go's built-in "OPTIONS *" reply is disabled so that
// request reaches the bearer gate as well.
func (s *Server) newHTTPServer(addr string, useTLS bool) *http.Server {
	protocols := new(http.Protocols)
	protocols.SetHTTP1(true)
	if useTLS {
		protocols.SetHTTP2(true)
	} else {
		protocols.SetUnencryptedHTTP2(true)
	}
	draining, beginDrain := context.WithCancel(context.Background())
	hs := &http.Server{
		Addr:                         addr,
		Handler:                      endListenStreamsOnShutdown(draining, streamableHTTPHandler(s)),
		Protocols:                    protocols,
		ReadHeaderTimeout:            s.effectiveHTTPReadHeaderTimeout(),
		IdleTimeout:                  s.effectiveHTTPIdleTimeout(),
		DisableGeneralOptionsHandler: s.httpBearerDigest != nil,
	}
	hs.RegisterOnShutdown(beginDrain)
	return hs
}

// endListenStreamsOnShutdown ends MCP listen streams when draining is done,
// which newHTTPServer arranges for the start of http.Server.Shutdown. A
// client's standalone SSE stream (GET) stays open for the whole session and
// carries no request of its own, but Shutdown counts it as in-flight work:
// one attached client would hold every shutdown for the full deadline and
// turn it into an error. POST requests, which carry tool calls, keep their
// context and drain.
//
// Every GET is a listen stream only while streamableHTTPHandler configures no
// EventStore. With one, a GET can resume a tool call's response stream, and
// this would have to tell the two apart.
func endListenStreamsOnShutdown(draining context.Context, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			ctx, cancel := context.WithCancel(r.Context())
			defer cancel()
			defer context.AfterFunc(draining, cancel)()
			r = r.WithContext(ctx)
		}
		next.ServeHTTP(w, r)
	})
}

func streamableHTTPHandler(s *Server) http.Handler {
	handler := gomcp.NewStreamableHTTPHandler(
		func(r *http.Request) *gomcp.Server { return s.mcpServer },
		&gomcp.StreamableHTTPOptions{},
	)
	// The SDK's CrossOriginProtection option is deprecated in favour of
	// wrapping the handler; the protection itself is unchanged.
	protected := http.NewCrossOriginProtection().Handler(handler)
	if s.httpBearerDigest != nil {
		// The gate sits outside cross-origin protection and inside the body
		// limiter, so an oversized body keeps its own status.
		protected = requireHTTPBearer(protected, s.httpBearerDigest)
	}
	return limitMCPHTTPBody(protected, maxMCPHTTPBodyBytes)
}

func limitMCPHTTPBody(next http.Handler, maxBytes int64) http.Handler {
	bounded := http.MaxBytesHandler(next, maxBytes)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.ContentLength > maxBytes {
			http.Error(w, "request body too large", http.StatusRequestEntityTooLarge)
			return
		}
		bounded.ServeHTTP(w, r)
	})
}

// isLoopback reports whether the host part of addr is a loopback address.
// An empty host (e.g. ":8080") is NOT considered loopback because Go's
// net/http binds to 0.0.0.0 (all interfaces) in that case.
func isLoopback(addr string) bool {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return false
	}
	if host == "" {
		return false
	}
	if host == "localhost" {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}
