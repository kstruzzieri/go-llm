// Package mcp exposes go-llm capabilities as a Model Context Protocol server.
// It wraps the ollama, rag, completion, and config packages behind MCP tools,
// prompts, and resources, allowing any MCP-compatible client to use them.
package mcp

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"errors"
	"fmt"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"sync"
	"time"

	gomcp "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/kstruzzieri/go-llm/completion"
	"github.com/kstruzzieri/go-llm/config"
	"github.com/kstruzzieri/go-llm/feedback"
	"github.com/kstruzzieri/go-llm/fingerprint"
	"github.com/kstruzzieri/go-llm/internal/providerbootstrap"
	"github.com/kstruzzieri/go-llm/internal/sqlitedsn"
	"github.com/kstruzzieri/go-llm/memory"
	"github.com/kstruzzieri/go-llm/ollama"
	"github.com/kstruzzieri/go-llm/provider"
	"github.com/kstruzzieri/go-llm/rag"
	"github.com/kstruzzieri/go-llm/transcript"
)

const (
	defaultOllamaURL    = "http://localhost:11434"
	serverName          = "go-llm"
	serverVersion       = "0.1.0"
	ragContextMaxTokens = 4096
)

// Server wraps go-llm functionality as an MCP server.
// routeEngine is the MCP-local interface to provider.Router. Defining it here
// (rather than depending on the concrete *provider.Router) lets handler tests
// inject a fake without constructing a full provider/registry stack.
type routeEngine interface {
	Route(context.Context, provider.RoutingRequest) (*provider.RoutePlan, error)
	Close() error
	BreakerInfo(string) (provider.BreakerInfo, bool)
	WarmthSnapshot() []provider.WarmModel
	StickyRoutes() map[string]provider.StickyRouteInfo
}

type contextGate struct {
	once  sync.Once
	token chan struct{}
}

func (g *contextGate) lock(ctx context.Context) error {
	g.once.Do(func() {
		g.token = make(chan struct{}, 1)
		g.token <- struct{}{}
	})
	select {
	case <-g.token:
		return nil
	default:
	}
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-g.token:
		return nil
	}
}

func (g *contextGate) unlock() {
	g.token <- struct{}{}
}

type Server struct {
	ollamaURL         string
	ollamaURLExplicit bool
	configPath        string
	ragPath           string
	ragDisabled       bool
	transcriptDBPath  string
	transcriptStore   *transcript.Store
	agentMemoryPath   string
	agentMemory       *memory.RecordRuntime
	feedbackDBPath    string
	feedbackDB        *sql.DB
	fingerprintStore  fingerprint.Store
	tlsCert           string
	tlsKey            string

	// HTTP bearer authentication (#428). httpBearerToken holds the plaintext
	// only until finalizeHTTPBearer runs in NewServer; httpBearerDigest is the
	// retained SHA-256, and nil means authentication is off.
	httpBearerSet    bool
	httpBearerToken  string
	httpBearerDigest *[sha256.Size]byte

	// HTTP server timeouts (#1038). Zero values fall back to conservative
	// defaults in effectiveHTTP*Timeout helpers; negative values fail NewServer.
	httpTimeoutsSet       bool
	httpReadHeaderTimeout time.Duration
	httpIdleTimeout       time.Duration
	httpShutdownTimeout   time.Duration

	client *ollama.Client
	// destPolicy is the #477 destination-admission input (WithDestinationPolicy).
	// The zero value fails closed for remote destinations; standalone MCP
	// never prompts, so remote access requires an explicit policy.
	destPolicy provider.DestinationPolicy
	// destGate is the installed admission generation; nil only before
	// buildDestinationGate runs. Guards every repository-owned client.
	destGate *provider.DestinationGate
	// legacyProviderName/legacyDest identify the direct ollama client's
	// destination for health, model listing, and warmth binding.
	legacyProviderName string
	legacyDest         provider.Destination
	legacyHTTP         *http.Client
	activeProviders    []string
	cfg                *config.Config
	viewConfig         *config.Config // installed with the registry under mu, after overrides and credential lookup
	configOrigin       config.Origin
	credentialStore    config.CredentialStore
	store              rag.VectorStore
	indexer            *rag.Indexer
	retriever          *rag.Retriever
	managedSources     *rag.ManagedSources
	completer          *completion.Provider
	modelRegistry      *provider.ModelRegistry
	providerRegistry   *provider.Registry
	ollamaProv         provider.Provider // default "ollama"-format provider when warmth is wired; set for parity assertions, no production reader

	router       routeEngine
	warmthSource provider.WarmthSource

	ollamaAvailable bool
	closed          bool
	stateVersion    uint64

	fimPriorityCfg             provider.Priority
	fimPriorityExplicit        bool
	retrievalPolicyEvaluator   rag.RetrievalPolicyEvaluator
	retrievalPolicyObserver    rag.RetrievalPolicyObserver
	retrievalPrincipalResolver RetrievalPrincipalResolver

	managedGate contextGate // serializes managed lifecycle calls across rebuilt service instances
	mu          sync.RWMutex
	resolved    map[string]config.ResolvedModel

	httpServer *http.Server
	httpRunner *httpServerRunner
	httpAddr   string
	mcpServer  *gomcp.Server
}

// Option configures a Server.
type Option func(*Server)

// RetrievalPrincipalResolver resolves the trusted principal for an MCP
// request. Its result is authoritative, including an empty principal; errors
// abort policy identity binding.
type RetrievalPrincipalResolver func(context.Context, gomcp.Request) (string, error)

// WithCredentialStore installs the OS credential store (or test fake) used to
// resolve empty provider api_key fields after URL overrides under the Firn v1
// endpoint-bound scheme (#690). OriginWorkingDir configs never consult store.
// A nil store disables credential-store lookups.
func WithCredentialStore(store config.CredentialStore) Option {
	return func(s *Server) { s.credentialStore = store }
}

// WithRetrievalPrincipalResolver installs the immutable MCP trust-boundary
// resolver used to bind retrieval policy principals.
func WithRetrievalPrincipalResolver(resolver RetrievalPrincipalResolver) Option {
	return func(s *Server) { s.retrievalPrincipalResolver = resolver }
}

// WithRetrievalPolicyEvaluator installs the immutable retrieval policy
// evaluator retained by rebuilt RAG retrievers. Nil and typed-nil evaluators
// disable policy evaluation.
func WithRetrievalPolicyEvaluator(evaluator rag.RetrievalPolicyEvaluator) Option {
	return func(s *Server) {
		if isNilRetrievalPolicyValue(evaluator) {
			s.retrievalPolicyEvaluator = nil
			return
		}
		s.retrievalPolicyEvaluator = evaluator
	}
}

// WithRetrievalPolicyObserver installs the immutable synchronous observer
// retained by rebuilt RAG retrievers. An observer alone does not activate
// policy or identity binding.
func WithRetrievalPolicyObserver(observer rag.RetrievalPolicyObserver) Option {
	return func(s *Server) {
		if isNilRetrievalPolicyValue(observer) {
			s.retrievalPolicyObserver = nil
			return
		}
		s.retrievalPolicyObserver = observer
	}
}

func isNilRetrievalPolicyValue(value any) bool {
	if value == nil {
		return true
	}
	v := reflect.ValueOf(value)
	switch v.Kind() {
	case reflect.Chan, reflect.Func, reflect.Interface, reflect.Map, reflect.Pointer, reflect.Slice:
		return v.IsNil()
	default:
		return false
	}
}

// WithOllamaURL sets the Ollama server URL (default: http://localhost:11434).
func WithOllamaURL(url string) Option {
	return func(s *Server) {
		s.ollamaURL = url
		s.ollamaURLExplicit = true
	}
}

// WithDestinationPolicy sets the #477 destination-admission policy. The
// ZERO value (also the default) fails closed: a configuration whose
// reachable model destinations include any remote endpoint makes NewServer
// return an error matching provider.ErrDestinationDenied — standalone MCP
// has no interactive consent surface, so remote access requires an explicit
// exact provider.NewDestinationPolicy(...) set or
// provider.AllowAllDestinations(). Local-only deployments need nothing.
func WithDestinationPolicy(p provider.DestinationPolicy) Option {
	return func(s *Server) {
		s.destPolicy = p
	}
}

// WithConfig sets the path to models.json.
// If empty, config.Default() auto-discovers the configuration.
func WithConfig(path string) Option {
	return func(s *Server) {
		s.configPath = path
	}
}

// WithRAGPath sets the path to the RAG SQLite database.
// Defaults to ~/.local/share/go-llm/rag.db.
func WithRAGPath(path string) Option {
	return func(s *Server) {
		s.ragPath = path
	}
}

// WithRAGDisabled disables RAG functionality entirely.
func WithRAGDisabled() Option {
	return func(s *Server) {
		s.ragDisabled = true
	}
}

// WithTranscriptStore enables opt-in conversation persistence at the given
// SQLite path. Empty (the default) disables persistence. Every successful chat
// call is then recorded as a replayable benchmark trace. The DB is local and
// unredacted; it must not be committed or shared (redaction happens at capture
// export, not at persistence).
func WithTranscriptStore(path string) Option {
	return func(s *Server) {
		s.transcriptDBPath = path
	}
}

// WithAgentMemoryPath enables the opt-in agent_memory_* tools backed by the
// agent-memory record store at the given SQLite path (shared memories.db
// schema). Empty (the default) leaves the tools unregistered. Open failure
// at startup is fatal: the caller explicitly opted in, and failing open
// would silently hide a bad deploy.
func WithAgentMemoryPath(path string) Option {
	return func(s *Server) {
		s.agentMemoryPath = path
	}
}

// WithRetrievalFeedback enables optional behavioral feedback ranking by opening the
// given SQLite DB at startup and injecting a consume-only weighter into the RAG
// store. Schema migrations may run, but the server never records retrievals or
// outcomes. Open failure is non-fatal (logged; ranking stays neutral). MCP
// requires an explicit path because it has no canonical workspace root.
// It has no effect when RAG is disabled (WithRAGDisabled or empty RAG path),
// since the weighter is injected into the RAG store.
func WithRetrievalFeedback(path string) Option {
	return func(s *Server) {
		s.feedbackDBPath = path
	}
}

// WithFingerprintStore enables model fingerprint persistence and profiling
// through the provider-aware ModelRegistry.
func WithFingerprintStore(store fingerprint.Store) Option {
	return func(s *Server) {
		s.fingerprintStore = store
	}
}

// WithTLS sets the TLS certificate and key file paths for HTTPS.
func WithTLS(cert, key string) Option {
	return func(s *Server) {
		s.tlsCert = cert
		s.tlsKey = key
	}
}

// WithFIMPriority sets the routing priority used when MCP FIM completions
// are dispatched through provider.Router. When this option is not invoked,
// s.fimPriority() returns provider.PriorityHigh.
//
// Per-consumer guidance: IDE consumers (Firn IDE) treating keystroke latency
// as non-droppable may pass provider.PriorityCritical. Non-IDE MCP consumers
// can leave the default, drop to provider.PriorityNormal, or set
// provider.PriorityBackground for batch/background completion. Hard-coding
// either default would bake one product's policy into the seam.
func WithFIMPriority(p provider.Priority) Option {
	return func(s *Server) {
		s.fimPriorityCfg = p
		s.fimPriorityExplicit = true
	}
}

// defaultRAGPath returns the default path for the RAG database.
// It expands to $HOME/.local/share/go-llm/rag.db.
// Falls back to "rag.db" in the working directory if $HOME is unavailable.
func defaultRAGPath() string {
	home, err := os.UserHomeDir()
	if err != nil {
		return "rag.db"
	}
	return filepath.Join(home, ".local", "share", "go-llm", "rag.db")
}

// openRetrievalFeedbackWeighter best-effort opens the feedback DB and returns a
// consume-only weighter plus the owning *sql.DB. It is hardened the same way as
// the Golem path: single connection, WAL + busy_timeout, private 0600 files
// (including WAL/SHM sidecars). Migrations may run, but it never records
// retrievals or outcomes. On any failure it closes the db and returns an error;
// the caller logs and continues with neutral ranking (non-fatal).
func openRetrievalFeedbackWeighter(ctx context.Context, path string) (*sql.DB, rag.BehavioralWeighter, error) {
	// path is resolved once (#891). The DSN gives every connection a 5s
	// busy_timeout, including replacements database/sql opens after a
	// context-cancelled statement. Disk is the file SQLite opens for it;
	// feedback data is behavioral telemetry, so that file (0600, parent
	// 0700) is the one prepared, checked and secured, never the raw path
	// (#648) and never a second resolution of it. Resolution runs before
	// anything is created, so an input it rejects leaves nothing behind.
	t, err := sqlitedsn.ResolveTarget(path, sqlitedsn.Options{Form: sqlitedsn.Lexical, Policy: sqlitedsn.ReadWrite, Busy: 5 * time.Second})
	if err != nil {
		return nil, nil, fmt.Errorf("open retrieval feedback db %q: %w", path, err)
	}
	disk := t.Disk
	if err := memory.PrepareResolvedDBFile(disk); err != nil {
		return nil, nil, err
	}
	db, err := sql.Open("sqlite", t.DSN)
	if err != nil {
		return nil, nil, fmt.Errorf("open retrieval feedback db %q: %w", path, err)
	}
	db.SetMaxOpenConns(1)
	if err := sqlitedsn.CheckMainFile(ctx, db, disk); err != nil {
		_ = db.Close()
		return nil, nil, fmt.Errorf("open retrieval feedback db %q: %w", path, err)
	}
	// EnableWAL retries the switch when another opener races it.
	if err := sqlitedsn.EnableWAL(ctx, db); err != nil {
		_ = db.Close()
		return nil, nil, fmt.Errorf("retrieval feedback PRAGMA journal_mode=WAL: %w", err)
	}
	store, err := feedback.NewSignalStore(ctx, db)
	if err != nil {
		_ = db.Close()
		return nil, nil, fmt.Errorf("init retrieval feedback db %q: %w", path, err)
	}
	// SQLite creates WAL/SHM sidecars with the DB file's mode, but sidecars
	// left by an earlier, looser DB keep theirs: re-secure all three to 0600.
	// Telemetry must never leak through a sidecar.
	if err := memory.SecureResolvedDBFiles(disk); err != nil {
		_ = db.Close()
		return nil, nil, err
	}
	return db, feedback.NewWeightReader(store, feedback.DefaultConfig()), nil
}

// StoreOpenError is NewServer's error when a database it was asked to open
// fails (#891). Store names which: "RAG store", "transcript store" or
// "agent memory store". Err is the opener's error, kept for errors.Is and
// errors.As; its text, and so Error's, can quote the database input the
// option was given, a file: URI's query included. A display that must not
// print that input prints Store and a bounded cause of Err instead.
type StoreOpenError struct {
	Store string
	Err   error
}

// Error is "mcp: open <Store>: " and Err's text.
func (e *StoreOpenError) Error() string { return "mcp: open " + e.Store + ": " + e.Err.Error() }

// Unwrap returns Err.
func (e *StoreOpenError) Unwrap() error { return e.Err }

// NewServer creates and initializes an MCP server with the given options.
// Failures during initialization are non-fatal: the server starts in
// degraded mode when Ollama is unavailable or configuration is missing.
func NewServer(ctx context.Context, opts ...Option) (*Server, error) {
	s := &Server{
		ollamaURL:    defaultOllamaURL,
		configOrigin: config.Origin{Source: config.OriginProgrammatic},
		ragPath:      defaultRAGPath(),
		resolved:     make(map[string]config.ResolvedModel),
	}
	for _, opt := range opts {
		opt(s)
	}

	// Validate HTTP options before any config, database or provider work:
	// an invalid explicit token or negative timeout must fail fast cleanly.
	if err := s.finalizeHTTPBearer(); err != nil {
		return nil, err
	}
	if err := s.finalizeHTTPTimeouts(); err != nil {
		return nil, err
	}

	// Step 1: Load configuration.
	// Explicit config path: hard error if it fails (user asked for this file).
	// Auto-discovery: non-fatal if missing.
	if s.configPath != "" {
		doc, err := config.LoadDocument(s.configPath)
		if err != nil {
			return nil, fmt.Errorf("mcp: load config %q: %w", s.configPath, err)
		}
		s.cfg = doc.Config()
		s.configOrigin = doc.Origin()
	} else {
		doc, err := config.DefaultDocument()
		if err != nil {
			if !errors.Is(err, config.ErrConfigNotFound) {
				return nil, fmt.Errorf("mcp: auto-discover config: %w", err)
			}
		} else {
			s.cfg = doc.Config()
			s.configOrigin = doc.Origin()
		}
	}

	// Step 2: Resolve the legacy Ollama base URL from config (unless the
	// caller explicitly overrode it), then build the #477 destination gate
	// BEFORE any client exists: standalone MCP never prompts, so the policy
	// decides here, fatally, with zero outbound bytes.
	timeout := time.Duration(0)
	if s.cfg != nil {
		if cfgProvider := s.legacyOllamaProviderConfig(); cfgProvider != nil {
			if !s.ollamaURLExplicit && cfgProvider.BaseURL != "" {
				s.ollamaURL = cfgProvider.BaseURL
			}
			timeout = cfgProvider.Timeout.Duration
		}
	}
	if err := s.buildDestinationGate(); err != nil {
		return nil, err
	}
	clientOpts := []ollama.Option{ollama.WithBaseURL(s.ollamaURL)}
	if timeout > 0 {
		clientOpts = append(clientOpts, ollama.WithTimeout(timeout))
	}
	base := &http.Client{Timeout: 5 * time.Minute}
	if timeout > 0 {
		base.Timeout = timeout
	}
	guarded, err := provider.GuardHTTPClient(s.destGate, s.legacyDest, base)
	if err != nil {
		return nil, fmt.Errorf("mcp: guard ollama client: %w", err)
	}
	s.legacyHTTP = guarded
	clientOpts = append(clientOpts, ollama.WithHTTPClient(guarded))
	s.client = ollama.NewClient(clientOpts...)

	// Step 3: Check Ollama availability. Genuine unavailability degrades as
	// before; a destination DENIAL is fatal (#477 M22) — it means the gate
	// and this probe disagree, never a network condition to degrade around.
	available, err := s.checkOllamaAvailable(ctx)
	if err != nil {
		return nil, err
	}
	s.ollamaAvailable = available

	// Step 3b: Build the provider-level model registry (and Router/warmth) even
	// in degraded mode so explicit completion requests can recover once Ollama
	// comes back. ensureModelRegistry now owns the full bootstrap, including the
	// warmth source and Router, so the old Step 4c block is gone.
	if err := s.ensureModelRegistry(ctx); err != nil {
		return nil, err
	}
	cleanupStartupFailure := func() {
		if err := s.Close(); err != nil {
			log.Printf("mcp: cleanup after startup failure: %v", err)
		}
	}

	// Step 4: Open RAG store if not disabled (before model resolution
	// so that rebuildDerivedClients can wire up indexer/retriever).
	if !s.ragDisabled && s.ragPath != "" {
		// One resolution gives both the folder and the open (#891, D5): the
		// folder of the file SQLite opens, never the raw input's (for a
		// file: URI that would be a "file:..." folder in the working
		// directory, #886). An input the resolver refuses creates nothing;
		// an in-memory database gets no folder.
		store, err := rag.NewSQLiteStoreCreatingDir(s.ragPath)
		if err != nil {
			cleanupStartupFailure()
			return nil, &StoreOpenError{Store: "RAG store", Err: err}
		}
		s.store = store
		if s.feedbackDBPath != "" {
			if fdb, weighter, err := openRetrievalFeedbackWeighter(ctx, s.feedbackDBPath); err != nil {
				// The error can quote the database input, a URI query
				// included (#891): log the stage and a bounded cause.
				log.Printf("mcp: behavioral feedback disabled: open retrieval feedback db: %s", sqlitedsn.DisplayCause(err))
			} else {
				s.feedbackDB = fdb
				store.SetBehavioralWeighter(weighter)
			}
		}
	}

	// Step 4b: open the optional transcript store (off unless WithTranscriptStore
	// is set). Failure is fatal: the caller explicitly asked to persist here.
	if s.transcriptDBPath != "" {
		// transcript.Open creates the parent directory (0700) of the file
		// SQLite opens; a MkdirAll of the raw path here made a decoy
		// directory for a file: URI (#648).
		ts, err := transcript.Open(ctx, s.transcriptDBPath)
		if err != nil {
			cleanupStartupFailure()
			return nil, &StoreOpenError{Store: "transcript store", Err: err}
		}
		s.transcriptStore = ts
	}

	// Step 4c: open the optional agent-memory record store (off unless
	// WithAgentMemoryPath is set). Failure is fatal, matching the transcript
	// store: the caller explicitly asked for agent memory here.
	if s.agentMemoryPath != "" {
		// A new key is announced when it is published, so the report
		// survives an open that then fails.
		rt, err := memory.OpenRecordStore(ctx, s.agentMemoryPath, memory.RecordStoreConfig{
			Writer: memory.WriterMCP,
			OnKeyCreated: func(keyID string) {
				log.Printf("agent memory: created signing identity %s", keyID)
			},
		})
		if err != nil {
			cleanupStartupFailure()
			return nil, &StoreOpenError{Store: "agent memory store", Err: err}
		}
		s.agentMemory = rt
	}

	// Step 5: Resolve models and rebuild derived clients (non-fatal).
	// Uses refreshResolved which stores partial results and calls rebuildDerivedClients.
	if s.cfg != nil {
		_ = s.refreshResolved(ctx) // non-fatal: partial results are kept
	} else {
		// No resolution possible — still build derived clients with defaults.
		s.rebuildDerivedClients(ctx)
	}

	// Step 6: Create MCP SDK server.
	s.mcpServer = gomcp.NewServer(&gomcp.Implementation{
		Name:    serverName,
		Version: serverVersion,
	}, nil)

	// Step 7: Register tools, prompts, and resources.
	s.registerChatTools()
	s.registerGenerateTools()
	s.registerCompletionTools()
	s.registerEmbedTools()
	s.registerRAGTools()
	s.registerModelTools()
	s.registerAnalysisTools()
	s.registerMemoryTools()
	s.registerPrompts()
	s.registerResources()

	return s, nil
}

func (s *Server) legacyOllamaProviderConfig() *config.ProviderConfig {
	if s.cfg == nil {
		return nil
	}
	if cfgProvider := s.cfg.Provider("ollama"); cfgProvider != nil && providerConfigIsOllama(*cfgProvider) {
		return cfgProvider
	}

	keys := make([]string, 0, len(s.cfg.Providers))
	for key, cfgProvider := range s.cfg.Providers {
		if key == "ollama" {
			continue
		}
		if providerConfigIsOllama(cfgProvider) {
			keys = append(keys, key)
		}
	}
	sort.Strings(keys)
	if len(keys) != 1 {
		return nil
	}
	cfgProvider := s.cfg.Providers[keys[0]]
	return &cfgProvider
}

func providerConfigIsOllama(cfgProvider config.ProviderConfig) bool {
	return cfgProvider.APIFormat == "" || cfgProvider.APIFormat == "ollama"
}

// rebuildDerivedClients rebuilds the completer, indexer, and retriever from
// the currently resolved models. Network-backed completion construction runs
// outside the server lock so canceled callers do not block other handlers.
func (s *Server) rebuildDerivedClients(ctx context.Context) {
	s.mu.RLock()
	if s.closed {
		s.mu.RUnlock()
		return
	}
	resolved := make(map[string]config.ResolvedModel, len(s.resolved))
	for k, v := range s.resolved {
		resolved[k] = v
	}
	store := s.store
	evaluator := s.retrievalPolicyEvaluator
	observer := s.retrievalPolicyObserver
	stateVersion := s.stateVersion
	s.mu.RUnlock()

	// Rebuild completer from resolved "completion" model.
	var completer *completion.Provider
	if rm, ok := resolved["completion"]; ok && rm.Name != "" {
		if c, err := s.newCompletionProvider(ctx, rm.Name, rm.Provider); err == nil {
			completer = c
		}
	}

	// Rebuild indexer and retriever only when the embedding default resolved.
	// If resolution failed or defaults are unavailable, keep RAG clients nil so
	// callers do not discover the outage only on first use.
	embeddingModel := ""
	if rm, ok := resolved["embedding"]; ok && rm.Name != "" {
		embeddingModel = modelSelector(rm.Provider, rm.Name)
	}

	var indexer *rag.Indexer
	var retriever *rag.Retriever
	if store != nil && embeddingModel != "" {
		// Indexing is best-effort batch traffic — yield to user-facing routes.
		if idx, err := rag.NewIndexerWithEmbedder(
			s.ragEmbedder(provider.PriorityBackground),
			store,
			rag.WithEmbeddingModel(embeddingModel),
		); err == nil {
			indexer = idx
		}
		// Retrieval is in the user-facing latency path.
		retrieverOptions := []rag.RetrieverOption{rag.WithRetrieverModel(embeddingModel)}
		if !isNilRetrievalPolicyValue(evaluator) {
			retrieverOptions = append(retrieverOptions, rag.WithRetrievalPolicyEvaluator(evaluator))
		}
		if !isNilRetrievalPolicyValue(observer) {
			retrieverOptions = append(retrieverOptions, rag.WithRetrievalPolicyObserver(observer))
		}
		if ret, err := rag.NewRetrieverWithEmbedder(
			s.ragEmbedder(provider.PriorityNormal),
			store,
			retrieverOptions...,
		); err == nil {
			retriever = ret
		}
	}

	var managedSources *rag.ManagedSources
	if sqliteStore, ok := store.(*rag.SQLiteStore); ok {
		managedSources, _ = rag.NewManagedSources(indexer, sqliteStore)
	}

	s.mu.Lock()
	if s.closed || s.stateVersion != stateVersion {
		s.mu.Unlock()
		return
	}
	s.completer = completer
	s.indexer = indexer
	s.retriever = retriever
	s.managedSources = managedSources
	s.mu.Unlock()
}

// ensureModelRegistry lazily assembles the provider/model-registry/router stack
// via internal/providerbootstrap and installs it under the server lock. It is
// ctx-aware so bootstrap's best-effort RefreshModels honors cancellation. The
// install is coherent: on losing the init race, the freshly built bundle is
// discarded by closing it (which stops its warmth source) so fields are never
// spliced across two bundles.
func (s *Server) ensureModelRegistry(ctx context.Context) error {
	s.mu.RLock()
	if s.modelRegistry != nil && s.providerRegistry != nil {
		s.mu.RUnlock()
		return nil
	}
	s.mu.RUnlock()

	override := ""
	if s.ollamaURLExplicit {
		override = s.ollamaURL
	}
	routerOpts := []provider.RouterOption{}
	var warmthSource *provider.OllamaWarmthSource
	// Warmth source is wired only for the default "ollama" provider, matching the
	// prior NewServer Step 4c predicate (s.ollamaProv.Name()=="ollama").
	if providerConfigHasDefaultOllama(s.cfg) {
		var wsOpts []provider.OllamaWarmthOption
		if s.destGate != nil {
			// #477: warmth polls run through a guarded client and bind a
			// fresh warmth-poll capability per poll — a cached one would die
			// at the first generation change. A nil gate (direct Server
			// construction in tests, pre-admission paths) keeps the legacy
			// unguarded poller.
			warmthClient, werr := provider.GuardHTTPClient(s.destGate, s.legacyDest,
				&http.Client{Timeout: 5 * time.Second})
			if werr != nil {
				return fmt.Errorf("mcp: guard warmth client: %w", werr)
			}
			gate := s.destGate
			name := s.legacyProviderName
			wsOpts = append(wsOpts,
				provider.WithWarmthHTTPClient(warmthClient),
				provider.WithWarmthPollBinder(func(bctx context.Context, _ string) (context.Context, error) {
					return gate.Bind(bctx, provider.DestinationPurposeWarmthPoll, name)
				}),
			)
		}
		warmthSource = provider.NewOllamaWarmthSource(s.ollamaURL, "ollama", wsOpts...)
		routerOpts = append(routerOpts, provider.WithWarmthSource(warmthSource))
	}

	bundle, err := providerbootstrap.New(ctx, providerbootstrap.Options{
		Config:            s.cfg,
		FingerprintStore:  s.fingerprintStore,
		OllamaURLOverride: override,
		RouterOptions:     routerOpts,
		DestinationGate:   s.destGate,
		ActiveProviders:   s.activeProviders,
		ConfigOrigin:      s.configOrigin.Source,
		CredentialStore:   s.credentialStore,
	})
	if err != nil {
		if warmthSource != nil {
			_ = warmthSource.Close()
		}
		return fmt.Errorf("mcp: model registry unavailable: %w", err)
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	// Lost the init race: another goroutine already installed a stack. Discard
	// ours coherently — close the unused router (which stops our warmth source)
	// — and keep theirs. Never splice fields across two bundles.
	if s.modelRegistry != nil && s.providerRegistry != nil {
		_ = bundle.Close()
		return nil
	}
	// Won: install the whole stack from THIS bundle.
	if s.cfg != nil { // a synthesized Ollama fallback is not a loaded document
		s.viewConfig = bundle.Config
	}
	s.providerRegistry = bundle.Providers
	s.modelRegistry = bundle.Models
	s.router = bundle.Router
	// Only assign when present: storing a typed-nil *OllamaWarmthSource into the
	// provider.WarmthSource interface field would make s.warmthSource a non-nil
	// interface holding a nil pointer, breaking the "no warmth source" invariant
	// the prior Step 4c code preserved by assigning inside the predicate branch.
	// The same guard mirrors the configuredProviders invariant for ollamaProv:
	// it is the "ollama"-named provider ONLY when that provider is ollama-format
	// (an openai-compat provider named "ollama" leaves both fields nil).
	if warmthSource != nil {
		s.warmthSource = warmthSource
		s.ollamaProv = providerForName(bundle.Providers, "ollama")
	}
	// Surface best-effort bootstrap failures (a provider that failed to register
	// or refresh its model index) rather than silently dropping Bundle.Warnings.
	// Non-fatal: the registry/router were still built. Logged only for the bundle
	// we install (the lost-race bundle's warnings belong to a discarded stack).
	for _, w := range bundle.Warnings {
		log.Printf("mcp: model registry init: %v", w)
	}
	return nil
}

// providerConfigHasDefaultOllama reports whether the effective config exposes an
// "ollama"-named provider speaking the ollama api_format. It reproduces the
// prior NewServer Step 4c predicate (s.ollamaProv != nil &&
// s.ollamaProv.Name() == "ollama"): a nil config synthesizes the default ollama
// provider, and a non-nil config qualifies only when its "ollama" entry is
// ollama-format (an openai-compat provider named "ollama" must NOT match).
func providerConfigHasDefaultOllama(cfg *config.Config) bool {
	if cfg == nil {
		return true
	}
	pCfg, ok := cfg.Providers["ollama"]
	if !ok {
		return false
	}
	return providerConfigIsOllama(pCfg)
}

// providerForName returns the registered provider whose Name() == name, or nil
// if no such provider exists or the registry is nil.
func providerForName(reg *provider.Registry, name string) provider.Provider {
	if reg == nil {
		return nil
	}
	p, ok := reg.Get(name)
	if !ok {
		return nil
	}
	return p
}

// Completer returns the current FIM completion provider (may be nil).
// Safe for concurrent use.
func (s *Server) Completer() *completion.Provider {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.completer
}

// newCompletionProvider builds a completion.Provider for the given model by
// looking up its merged ModelProfile via the model registry and deriving a
// ProviderConfig. Returns an error when the registry is unavailable, the
// lookup fails, or the model does not support native FIM at runtime.
func (s *Server) newCompletionProvider(ctx context.Context, model, providerName string) (*completion.Provider, error) {
	if err := s.ensureModelRegistry(ctx); err != nil {
		return nil, err
	}

	s.mu.RLock()
	modelRegistry := s.modelRegistry
	providerRegistry := s.providerRegistry
	s.mu.RUnlock()
	if modelRegistry == nil || providerRegistry == nil {
		return nil, fmt.Errorf("mcp: model registry unavailable")
	}

	key, err := s.modelKeyForCompletion(ctx, model, providerName)
	if err != nil {
		return nil, err
	}
	profile, err := modelRegistry.Lookup(ctx, key)
	if err != nil {
		return nil, fmt.Errorf("mcp: lookup profile %q: %w", model, err)
	}
	cfg, err := completion.ProviderConfigFromProfile(profile)
	if err != nil {
		return nil, err
	}

	// modelRegistry.Lookup proved this model exists for its provider. Seed
	// the providerRegistry's routing index so Router can
	// dispatch to it even when the bulk /api/tags-based RefreshModels at
	// startup failed (partial Ollama outage). Idempotent; failure here is
	// non-fatal — Router's own ProvidersForModel error will surface
	// naturally if the seed didn't take.
	if pReg := s.providerRegistrySnapshot(); pReg != nil {
		_ = pReg.AddModelToIndex(key.Model, key.Provider)
	}

	return completion.NewProviderWithGenerator(s.fimGenerator(s.fimPriority()), key.String(), cfg)
}

func (s *Server) modelKeyForCompletion(ctx context.Context, model, providerName string) (provider.ModelKey, error) {
	if providerName != "" {
		return provider.ModelKey{Provider: providerName, Model: model}, nil
	}
	if key, ok := s.parseKnownModelSelector(model); ok {
		return key, nil
	}

	inferredProvider, err := s.inferProviderForExplicitModel(ctx, model)
	if err != nil {
		return provider.ModelKey{}, err
	}
	if inferredProvider != "" {
		return provider.ModelKey{Provider: inferredProvider, Model: model}, nil
	}
	return provider.ModelKey{}, fmt.Errorf("mcp: provider required for model %q", model)
}

func (s *Server) refreshProviderModelIndexes(ctx context.Context) {
	pReg := s.providerRegistrySnapshot()
	if pReg == nil {
		return
	}
	for _, name := range pReg.Names() {
		pctx, err := s.bindProviderMeta(ctx, name)
		if err != nil {
			continue
		}
		_ = pReg.RefreshModels(pctx, name)
	}
}

// Indexer returns the current RAG indexer (nil if RAG disabled).
// Safe for concurrent use.
func (s *Server) Indexer() *rag.Indexer {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.indexer
}

// Retriever returns the current RAG retriever (nil if RAG disabled).
// Safe for concurrent use.
func (s *Server) Retriever() *rag.Retriever {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.retriever
}

func (s *Server) routerSnapshot() routeEngine {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.router
}

func (s *Server) transcriptStoreSnapshot() *transcript.Store {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.transcriptStore
}

// agentMemorySnapshot returns the agent-memory runtime under the read lock
// (nil when WithAgentMemoryPath was not configured).
func (s *Server) agentMemorySnapshot() *memory.RecordRuntime {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.agentMemory
}

// fimPriority returns the configured FIM routing priority, defaulting to
// provider.PriorityHigh when WithFIMPriority was not invoked.
//
// The fimPriorityExplicit boolean is required because
// provider.PriorityBackground is the zero value of provider.Priority and is
// itself a valid configured value; "did the caller invoke WithFIMPriority?"
// cannot be answered by checking fimPriorityCfg == 0 alone.
//
// Called by newCompletionProvider when wiring completion construction
// through s.fimGenerator.
func (s *Server) fimPriority() provider.Priority {
	if !s.fimPriorityExplicit {
		return provider.PriorityHigh
	}
	return s.fimPriorityCfg
}

func (s *Server) providerRegistrySnapshot() *provider.Registry {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.providerRegistry
}

// BreakerInfo returns the circuit breaker state for the named provider.
// Returns false if no breaker exists yet or the router is unavailable.
func (s *Server) BreakerInfo(name string) (provider.BreakerInfo, bool) {
	router := s.routerSnapshot()
	if router == nil {
		return provider.BreakerInfo{}, false
	}
	return router.BreakerInfo(name)
}

// WarmthSnapshot returns all currently warm models, or nil if no warmth
// source is configured.
func (s *Server) WarmthSnapshot() []provider.WarmModel {
	router := s.routerSnapshot()
	if router == nil {
		return nil
	}
	return router.WarmthSnapshot()
}

// StickyRoutes returns a snapshot of all active sticky routing entries.
// Will be empty in steady state for chain-routed requests (sticky is
// suppressed at the Router boundary when PreferredChain is set).
func (s *Server) StickyRoutes() map[string]provider.StickyRouteInfo {
	router := s.routerSnapshot()
	if router == nil {
		return nil
	}
	return router.StickyRoutes()
}

// Shutdown gracefully stops the server: shuts down the HTTP server (if running),
// then releases all resources (RAG store, derived clients).
// The ctx deadline bounds how long the HTTP server waits for in-flight requests.
func (s *Server) Shutdown(ctx context.Context) error {
	s.mu.RLock()
	runner := s.httpRunner
	s.mu.RUnlock()

	// ListenHTTP sets and clears httpServer and httpRunner together, so the
	// runner is the only way to the HTTP server. Shutting it down any other
	// way would leave ListenHTTP waiting on the runner forever.
	var httpErr error
	if runner != nil {
		httpErr = runner.shutdown(ctx)
	}

	closeErr := s.close(ctx)
	return errors.Join(httpErr, closeErr)
}

// Close releases all resources held by the server.
// Safe to call multiple times; serialized with handler reads via s.mu.
func (s *Server) Close() error {
	return s.close(context.Background())
}

func (s *Server) close(ctx context.Context) error {
	if err := s.managedGate.lock(ctx); err != nil {
		return err
	}
	defer s.managedGate.unlock()

	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return nil
	}
	s.closed = true
	s.stateVersion++
	store := s.store
	router := s.router
	tstore := s.transcriptStore
	amem := s.agentMemory
	fdb := s.feedbackDB
	s.feedbackDB = nil
	s.store = nil
	s.indexer = nil
	s.retriever = nil
	s.managedSources = nil
	s.completer = nil
	s.router = nil
	s.warmthSource = nil
	s.transcriptStore = nil
	s.agentMemory = nil
	s.mu.Unlock()

	var routerErr, storeErr error
	if router != nil {
		routerErr = router.Close()
	}
	if store != nil {
		storeErr = store.Close()
	}
	var transcriptErr error
	if tstore != nil {
		transcriptErr = tstore.Close()
	}
	var feedbackErr error
	if fdb != nil {
		feedbackErr = fdb.Close()
	}
	var agentMemoryErr error
	if amem != nil {
		agentMemoryErr = amem.Close()
	}
	return errors.Join(routerErr, storeErr, transcriptErr, feedbackErr, agentMemoryErr)
}

// mcpServedPurposes is the conservative purpose set standalone MCP exposes:
// every tool that accepts a runtime model selector routes under one of these
// use cases, and each is planned as a RECOMMEND route so every configured
// provider is reachable (D10). A selector routing outside this set is
// rejected by the gate at bind time — the frozen plan is the whole
// vocabulary, never a silent pass-through.
var mcpServedPurposes = []string{
	"chat", "embedding", "fim", "analysis", "code-review",
	config.UseCaseVerify, config.UseCaseExtract,
}

// buildDestinationGate freezes the MCP network plan and installs the
// admission generation (#477). Every configured provider is reachable from
// every served purpose (recommend routes); the legacy direct-ollama endpoint
// additionally carries health and — when warmth is wired — warmth-poll
// edges. Install failure is fatal and typed: standalone MCP never prompts.
func (s *Server) buildDestinationGate() error {
	override := ""
	if s.ollamaURLExplicit {
		override = s.ollamaURL
	}
	eff, err := providerbootstrap.Materialize(s.cfg, override, "", "")
	if err != nil {
		return fmt.Errorf("mcp: %w", err)
	}
	routes := make([]providerbootstrap.PlannedRoute, 0, len(mcpServedPurposes))
	for _, purpose := range mcpServedPurposes {
		routes = append(routes, providerbootstrap.PlannedRoute{UseCase: purpose, Recommend: true})
	}
	plan, err := providerbootstrap.BuildNetworkPlan(eff, routes, providerbootstrap.PlanOptions{
		CapabilityProbes: s.fingerprintStore != nil,
	})
	if err != nil {
		return fmt.Errorf("mcp: %w", err)
	}

	dests := eff.Destinations()
	s.legacyProviderName, s.legacyDest, err = s.legacyDestination(eff.Config(), dests)
	if err != nil {
		return err
	}
	edges := append([]provider.DestinationEdge(nil), plan.Edges...)
	edges = append(edges, provider.DestinationEdge{
		Purpose:     provider.DestinationPurposeHealth,
		Destination: s.legacyDest,
	})
	if providerConfigHasDefaultOllama(s.cfg) {
		edges = append(edges, provider.DestinationEdge{
			Purpose:     provider.DestinationPurposeWarmthPoll,
			Destination: s.legacyDest,
		})
	}
	// The direct client also lists and pulls models (tools_models): that is
	// model-refresh traffic to the legacy destination, present even when the
	// provider is not in the config.
	edges = append(edges, provider.DestinationEdge{
		Purpose:     provider.DestinationPurposeModelRefresh,
		Destination: s.legacyDest,
	})

	manifest, err := provider.NewDestinationManifest(edges...)
	if err != nil {
		return fmt.Errorf("mcp: %w", err)
	}
	gate := provider.NewDestinationGate()
	if err := gate.Install(s.destPolicy, manifest); err != nil {
		return fmt.Errorf("mcp: destination admission: %w", err)
	}
	s.destGate = gate
	s.activeProviders = plan.ActiveProviders
	return nil
}

func (s *Server) legacyDestination(cfg *config.Config, dests map[string]provider.Destination) (string, provider.Destination, error) {
	actual, err := provider.NewDestination("ollama-legacy", s.ollamaURL)
	if err != nil {
		return "", provider.Destination{}, fmt.Errorf("mcp: %w", err)
	}

	keys := make([]string, 0, len(cfg.Providers))
	for key := range cfg.Providers {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	for _, key := range keys {
		if d := dests[key]; providerConfigIsOllama(cfg.Providers[key]) && d.BaseURL() == actual.BaseURL() {
			return key, d, nil
		}
	}

	name := "ollama-legacy"
	for suffix := 2; ; suffix++ {
		if _, exists := dests[name]; !exists {
			break
		}
		name = fmt.Sprintf("ollama-legacy-%d", suffix)
	}
	d, err := provider.NewDestination(name, s.ollamaURL)
	if err != nil {
		return "", provider.Destination{}, fmt.Errorf("mcp: %w", err)
	}
	return name, d, nil
}

// checkOllamaAvailable probes the legacy endpoint through the guarded
// client. A destination denial returns an ERROR (fatal to NewServer, #477
// M22); every other failure is genuine unavailability and degrades.
func (s *Server) checkOllamaAvailable(ctx context.Context) (bool, error) {
	hctx, err := s.destGate.Bind(ctx, provider.DestinationPurposeHealth, s.legacyProviderName)
	if err != nil {
		return false, fmt.Errorf("mcp: health probe: %w", err)
	}
	req, err := http.NewRequestWithContext(hctx, http.MethodGet, strings.TrimRight(s.ollamaURL, "/"), nil)
	if err != nil {
		return false, nil
	}
	resp, err := s.legacyHTTP.Do(req)
	if err != nil {
		if errors.Is(err, provider.ErrDestinationDenied) {
			return false, fmt.Errorf("mcp: health probe: %w", err)
		}
		return false, nil
	}
	_ = resp.Body.Close()
	return resp.StatusCode == http.StatusOK, nil
}

// bindMeta attaches a metadata capability for the legacy destination —
// tools_models listing/pulls and the resources health line run through the
// same guarded client and need the matching purpose (#477 I14).
func (s *Server) bindMeta(ctx context.Context, purpose string) (context.Context, error) {
	if s.destGate == nil {
		return ctx, nil
	}
	return s.destGate.Bind(ctx, purpose, s.legacyProviderName)
}
