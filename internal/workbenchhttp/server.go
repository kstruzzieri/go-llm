package workbenchhttp

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"sync"
	"sync/atomic"
	"time"

	"github.com/kstruzzieri/go-llm/internal/configproj"
	"github.com/kstruzzieri/go-llm/internal/opsview"
	"github.com/kstruzzieri/go-llm/internal/runview"
)

const (
	// DefaultGracefulShutdownWindow is the graceful shutdown phase before
	// Server.Shutdown cancels BaseContext and force-closes active sockets,
	// keeping CLI shutdown well inside the 5 s hard budget.
	DefaultGracefulShutdownWindow = 2 * time.Second

	maxSessionBodyBytes = 1024
)

// Provider supplies read-only Workbench snapshots to HTTP handlers.
// Implementations must be safe for concurrent use and must never perform
// blocking backend I/O inside OpsSnapshot.
type Provider interface {
	OpsSnapshot() opsview.Snapshot
	OpsConfigNotice() *opsview.ConfigNoticeDisplay
	RunsSnapshot(ctx context.Context) runview.Snapshot
	ConfigSnapshot(ctx context.Context) configproj.Snapshot
}

// Options configures a Workbench Server.
type Options struct {
	Provider       Provider
	Now            func() time.Time
	RandReader     io.Reader
	GracefulWindow time.Duration
}

// TabDescriptor identifies one tab registered in /api/v1/meta.
type TabDescriptor struct {
	ID    string `json:"id"`
	Label string `json:"label"`
}

// MetaResponse is the JSON payload returned by GET /api/v1/meta.
type MetaResponse struct {
	Version int             `json:"version"`
	Mode    string          `json:"mode"`
	Tabs    []TabDescriptor `json:"tabs"`
}

// BoardResponse is the JSON payload returned by GET /api/v1/ops/board, pairing
// the pure opsview v1 Snapshot with Go-composed honesty display strings.
type BoardResponse struct {
	Snapshot opsview.Snapshot     `json:"snapshot"`
	Display  opsview.BoardDisplay `json:"display"`
}

// Server is the foreground loopback HTTP host for Golem Workbench.
type Server struct {
	ln             net.Listener
	addr           string
	provider       Provider
	sessions       *SessionStore
	httpServer     *http.Server
	baseCancel     context.CancelFunc
	gracefulWindow time.Duration

	serving     atomic.Bool
	closeOnce   sync.Once
	shutdownErr error
}

// New binds an ephemeral loopback listener on literal 127.0.0.1:0 and prepares
// the Workbench HTTP server without starting to accept connections until Serve
// is called.
func New(opts Options) (*Server, error) {
	if opts.Provider == nil {
		return nil, errors.New("workbenchhttp: provider is required")
	}
	graceful := opts.GracefulWindow
	if graceful <= 0 {
		graceful = DefaultGracefulShutdownWindow
	}

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, fmt.Errorf("workbenchhttp: listen loopback: %w", err)
	}

	baseCtx, baseCancel := context.WithCancel(context.Background())
	s := &Server{
		ln:             ln,
		addr:           ln.Addr().String(),
		provider:       opts.Provider,
		sessions:       NewSessionStore(opts.Now, opts.RandReader),
		baseCancel:     baseCancel,
		gracefulWindow: graceful,
	}

	routes := make(map[string]routeSpec, len(allowedAssets)+6)
	for path, entry := range allowedAssets {
		routes[path] = routeSpec{
			method:  http.MethodGet,
			auth:    authNone,
			handler: makeAssetHandler(entry),
		}
	}
	routes["/api/v1/session"] = routeSpec{
		method:  http.MethodPost,
		auth:    authBootstrap,
		handler: s.handleSession,
	}
	routes["/api/v1/meta"] = routeSpec{
		method:  http.MethodGet,
		auth:    authSession,
		handler: s.handleMeta,
	}
	routes["/api/v1/ops/snapshot"] = routeSpec{
		method:  http.MethodGet,
		auth:    authSession,
		handler: s.handleOpsSnapshot,
	}
	routes["/api/v1/ops/board"] = routeSpec{
		method:  http.MethodGet,
		auth:    authSession,
		handler: s.handleOpsBoard,
	}
	routes["/api/v1/runs"] = routeSpec{
		method:  http.MethodGet,
		auth:    authSession,
		handler: s.handleRuns,
	}
	routes["/api/v1/config"] = routeSpec{
		method:  http.MethodGet,
		auth:    authSession,
		handler: s.handleConfig,
	}

	s.httpServer = &http.Server{
		Handler:                      newBoundaryHandler(s.addr, s.sessions, routes),
		DisableGeneralOptionsHandler: true,
		ReadHeaderTimeout:            5 * time.Second,
		ReadTimeout:                  10 * time.Second,
		WriteTimeout:                 10 * time.Second,
		IdleTimeout:                  60 * time.Second,
		BaseContext:                  func(net.Listener) context.Context { return baseCtx },
	}
	return s, nil
}

// Addr returns the exact bound listener address (127.0.0.1:<port>).
func (s *Server) Addr() string { return s.addr }

// BaseURL returns the exact HTTP origin ("http://127.0.0.1:<port>").
func (s *Server) BaseURL() string { return "http://" + s.addr }

// MintLaunchURL mints a fresh single-use launch secret (replacing any prior
// unredeemed secret) and returns the full capability launch URL.
func (s *Server) MintLaunchURL() (string, error) {
	secret, err := s.sessions.MintLaunchSecret()
	if err != nil {
		return "", err
	}
	return s.BaseURL() + "/#k=" + secret, nil
}

// RevokeAll invalidates every active browser session token and any unredeemed
// launch secret.
func (s *Server) RevokeAll() { s.sessions.RevokeAll() }

// Run accepts incoming loopback HTTP connections until Shutdown is called.
// It returns nil on clean shutdown.
func (s *Server) Run() error {
	s.serving.Store(true)
	err := s.httpServer.Serve(s.ln)
	if errors.Is(err, http.ErrServerClosed) {
		return nil
	}
	return err
}

// Shutdown performs a two-stage shutdown: it waits up to GracefulWindow
// (default 2 s) for active requests to finish, then cancels BaseContext and
// force-closes any stalled connections so shutdown never hangs past the CLI
// budget. If Shutdown is called before Run, it still closes the bound listener.
func (s *Server) Shutdown(ctx context.Context) error {
	s.closeOnce.Do(func() {
		graceCtx, cancel := context.WithTimeout(ctx, s.gracefulWindow)
		defer cancel()

		err := s.httpServer.Shutdown(graceCtx)
		s.baseCancel()
		if err != nil {
			s.shutdownErr = s.httpServer.Close()
		}
		if !s.serving.Load() {
			if cerr := s.ln.Close(); cerr != nil && !errors.Is(cerr, net.ErrClosed) && s.shutdownErr == nil {
				s.shutdownErr = cerr
			}
		}
	})
	return s.shutdownErr
}

func (s *Server) handleSession(w http.ResponseWriter, r *http.Request) {
	if r.ContentLength > maxSessionBodyBytes {
		writeError(w, http.StatusRequestEntityTooLarge, "body_too_large", "request body exceeds 1 KiB limit")
		return
	}
	limited := http.MaxBytesReader(w, r.Body, maxSessionBodyBytes)
	raw, err := io.ReadAll(limited)
	if err != nil {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			writeError(w, http.StatusRequestEntityTooLarge, "body_too_large", "request body exceeds 1 KiB limit")
			return
		}
		writeError(w, http.StatusBadRequest, "invalid_body", "failed to read request body")
		return
	}

	secret, err := decodeSessionSecret(raw)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid_json", err.Error())
		return
	}

	token, err := s.sessions.Redeem(secret)
	if err != nil {
		switch {
		case errors.Is(err, ErrSessionLimit):
			writeError(w, http.StatusServiceUnavailable, "session_limit", "type r + Enter in the workbench terminal, then Enter for a new link, or restart golem workbench")
		case errors.Is(err, ErrInvalidLaunchSecret):
			writeError(w, http.StatusUnauthorized, "invalid_launch_secret", "invalid, expired, or already-used launch secret: "+newLinkHint)
		default:
			writeError(w, http.StatusInternalServerError, "session_error", "failed to create session")
		}
		return
	}

	writeJSON(w, http.StatusCreated, map[string]string{"token": token})
}

// decodeSessionSecret decodes a single JSON object containing only the exact
// case-sensitive string key "k" with no duplicates, unknown fields, or trailing
// tokens (matching recipe/recipe.go's strict-key token loop).
func decodeSessionSecret(raw []byte) (string, error) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	tok, err := dec.Token()
	if err != nil {
		return "", errors.New("expected JSON object")
	}
	delim, ok := tok.(json.Delim)
	if !ok || delim != '{' {
		return "", errors.New("expected JSON object")
	}

	var secret string
	seenK := false
	for dec.More() {
		keyTok, err := dec.Token()
		if err != nil {
			return "", errors.New("invalid JSON key")
		}
		key, ok := keyTok.(string)
		if !ok {
			return "", errors.New("object key must be a string")
		}
		if key != "k" {
			return "", errors.New("unknown field")
		}
		if seenK {
			return "", errors.New("duplicate key")
		}
		seenK = true

		valTok, err := dec.Token()
		if err != nil {
			return "", errors.New("invalid value for k")
		}
		val, ok := valTok.(string)
		if !ok {
			return "", errors.New("k must be a string")
		}
		secret = val
	}

	endTok, err := dec.Token()
	if err != nil {
		return "", errors.New("expected closing brace")
	}
	if endDelim, ok := endTok.(json.Delim); !ok || endDelim != '}' {
		return "", errors.New("expected closing brace")
	}

	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return "", errors.New("unexpected trailing data")
	}
	if !seenK {
		return "", errors.New("missing required key k")
	}
	return secret, nil
}

func (s *Server) handleMeta(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, MetaResponse{
		Version: 1,
		Mode:    "read_only",
		Tabs: []TabDescriptor{
			{ID: "ops", Label: "Ops"},
			{ID: "runs", Label: "Runs"},
			{ID: "profiles", Label: "Profiles & Recipes"},
		},
	})
}

func (s *Server) handleOpsSnapshot(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, s.provider.OpsSnapshot())
}

func (s *Server) handleOpsBoard(w http.ResponseWriter, _ *http.Request) {
	snap := s.provider.OpsSnapshot()
	disp := opsview.BuildBoardDisplay(snap, 0)
	disp.ConfigNotice = s.provider.OpsConfigNotice()
	writeJSON(w, http.StatusOK, BoardResponse{
		Snapshot: snap,
		Display:  disp,
	})
}

func (s *Server) handleRuns(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, s.provider.RunsSnapshot(r.Context()))
}

func (s *Server) handleConfig(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, s.provider.ConfigSnapshot(r.Context()))
}
