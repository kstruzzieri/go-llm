package main

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"runtime"
	"strings"
	"time"

	"github.com/kstruzzieri/go-llm/agent"
	agenttools "github.com/kstruzzieri/go-llm/agent/tools"
	"github.com/kstruzzieri/go-llm/config"
	golemruntime "github.com/kstruzzieri/go-llm/golem"
	"github.com/kstruzzieri/go-llm/internal/pathguard"
	"github.com/kstruzzieri/go-llm/internal/providerbootstrap"
	"github.com/kstruzzieri/go-llm/provider"
	"github.com/kstruzzieri/go-llm/rag"
)

// buildSystemPrompt composes the base framing with capability fragments. The
// no-commands prohibition applies whenever exec is disabled (so write-only sessions
// still cannot run commands); the no-modify prohibition applies whenever write is
// disabled.
func buildSystemPrompt(allowWrite, allowExec bool) string {
	return golemruntime.SystemPrompt(allowWrite, allowExec)
}

// delegateUseCase is the routing use-case for delegated code generation. It
// names the TASK (code generation), not the model — the -delegate-role picks
// the model via the StrictChain-pinned chain.
const delegateUseCase = "coding"

// resolveDelegateChain resolves the delegate role chain at PLAN time (#477
// D8), so its reachability is admitted with everything else and never
// re-resolved later. It fails when the role cannot be resolved — an explicit
// -delegate must not silently no-op.
func resolveDelegateChain(cfg *config.Config, role string) ([]string, error) {
	if cfg == nil {
		return nil, newIndexRefusal([]string{"-delegate needs a models.json that defines the role " + cappedQuotedField(role)},
			"golem: -delegate requires a models.json with a %q role; none found", role)
	}
	chain, err := cfg.RoleChain(role)
	if err != nil {
		return nil, newIndexRefusal(roleFacts("-delegate-role", role, cfg), "golem: -delegate-role %q: %w", role, err)
	}
	if len(chain) == 0 {
		return nil, newIndexRefusal([]string{"-delegate-role " + cappedQuotedField(role) + " resolved to no models"},
			"golem: -delegate-role %q resolved to an empty chain", role)
	}
	return chain, nil
}

// roleFacts names a -delegate-role or -dispatch-role models.json cannot
// resolve: a role it does not define, or one whose fallbacks fail, then the
// repair. Never the config's own error text.
func roleFacts(flag, role string, cfg *config.Config) []string {
	name := flag + " " + cappedQuotedField(role)
	if _, ok := cfg.Models[role]; !ok {
		return []string{name + " is not a role in models.json", "pass a role models.json defines under models, or add it there"}
	}
	return []string{name + "'s fallbacks could not be resolved in models.json", "check that role's fallbacks in models.json"}
}

// buildDelegateTool returns the delegate_code tool backed by a caller pinned
// to the pre-resolved chain (UseCase delegateUseCase). The chain comes from
// the frozen network plan via resolveDelegateChain; this function performs
// no resolution of its own. The stream sink is optional: nil disables
// streaming (default runs unchanged); non-nil surfaces generation progress.
// Each successful delegate call is recorded in usage under "delegate" (ruling
// P4-n); nil records nothing.
func buildDelegateTool(router *provider.Router, role string, chain []string, stream func(string), usage *usageLedger) (agent.Tool, []string, error) {
	return buildDelegateToolWithObserver(router, role, chain, stream, usage, nil)
}

func buildDelegateToolWithObserver(router *provider.Router, role string, chain []string, stream func(string), usage *usageLedger, obs *observedEvidenceRecorder) (agent.Tool, []string, error) {
	if len(chain) == 0 {
		return nil, nil, fmt.Errorf("golem: -delegate-role %q resolved to an empty chain", role)
	}
	// delegateUseCase describes the TASK, not the model; -delegate-role selects
	// which model serves it via the StrictChain-pinned chain.
	caller := newRouterChainCallerWithObserver(router, chain, delegateUseCase, obs)
	if usage != nil {
		caller = delegateUsageCaller{inner: caller, usage: usage}
	}
	var opts []agenttools.DelegateOption
	if stream != nil {
		opts = append(opts, agenttools.WithStream(stream))
	}
	return agenttools.NewDelegateCode(caller, opts...), chain, nil
}

// delegateUsageCaller records each successful delegate model call. The tool
// returns the call's usage to no one: it is a direct Chat inside a tool, not a
// nested Run, so it reaches neither Result.Steps nor DescendantUsage.
type delegateUsageCaller struct {
	inner agent.ModelCaller
	usage *usageLedger
}

func (c delegateUsageCaller) Chat(ctx context.Context, req provider.ChatRequest, onToken func(provider.ChatResponse) error) (agent.ModelResult, error) {
	res, err := c.inner.Chat(ctx, req, onToken)
	if err == nil {
		c.usage.addSide("delegate", routedModel(res.RouteOutcome), res.Response.Usage)
	}
	return res, err
}

// delegateSystemFragment is appended to the system prompt only when delegation
// is enabled. Empty otherwise so default runs are byte-for-byte unchanged. The
// wording is write-aware: it only instructs the model to persist the result
// when a file-mutation tool is registered. Exact tool names stay in the base
// prompt so a selective headless run never advertises an unmounted sibling.
func delegateSystemFragment(enabled, writeEnabled bool) string {
	if !enabled {
		return ""
	}
	if writeEnabled {
		return " For a well-scoped, self-contained code-generation sub-task you may call delegate_code with a precise prompt; it returns generated code from a specialist model. The result is a proposal: review it, then write it using the available file-mutation tool. Use delegate_code for bulk generation, never for planning or decisions, and stay responsible for what you apply."
	}
	return " For a well-scoped, self-contained code-generation sub-task you may call delegate_code with a precise prompt; it returns generated code from a specialist model for you to review and present to the user. Use delegate_code for bulk generation, never for planning or decisions."
}

// dispatchSystemFragment is appended to the system prompt only when dispatch is
// enabled. Empty otherwise so default runs are byte-for-byte unchanged.
func dispatchSystemFragment(enabled bool) string {
	if !enabled {
		return ""
	}
	return " For broad read-only investigation you may call dispatch with up to a few independent exploration tasks; they run with backend-governed bounded concurrency when every routed backend is slot-governed and stay serial when any backend is ungoverned. Each runs in a bounded child agent with only file-reading and retrieval tools and returns a summary, its stop reason, and the model that produced it. Use dispatch to keep bulk exploration out of your own context; children cannot modify anything or dispatch further children, and their summaries are evidence to verify, not conclusions to repeat blindly."
}

// dispatchUseCase is the routing use-case for dispatch child agents. It names
// the TASK (agentic tool-use exploration), not the model — the child chain
// picks the model. Not asserted on the wire by any test; keep in sync with the
// parent's "agent" use case by review.
const dispatchUseCase = "agent"

// dispatchPreflightLabel names a dispatch chain's entries in its startup
// preflight messages ("dispatch fallback ..."). Preflight uses its use-case
// argument only for labels; routing still uses dispatchUseCase.
const dispatchPreflightLabel = "dispatch"

// resolveDispatchChain returns the chain dispatch children route down, with
// the roles that named each entry. An empty role follows the parent route's
// chain and Roles verbatim (which may be empty: recommend mode) so children
// route to the already-resident primary model and never force a model swap.
// An explicit role resolves its own chain and fails loudly when it cannot —
// an explicit -dispatch-role must not silently no-op. The caller owns
// preflighting an explicit chain: the run-level agent preflight only covers
// the parent chain.
func resolveDispatchChain(cfg *config.Config, role string, parent providerbootstrap.PlannedRoute) ([]config.ChainEntry, error) {
	if role == "" {
		entries := make([]config.ChainEntry, len(parent.Chain))
		for i, sel := range parent.Chain {
			entries[i].Selector = sel
			if len(parent.Roles) > 0 { // empty or parallel to Chain (BuildNetworkPlan)
				entries[i].Roles = parent.Roles[i]
			}
		}
		return entries, nil
	}
	if cfg == nil {
		return nil, newIndexRefusal([]string{"-dispatch-role needs a models.json that defines the role " + cappedQuotedField(role)},
			"golem: -dispatch-role requires a models.json with a %q role; none found", role)
	}
	resolved, err := cfg.RoleChainEntries(role)
	if err != nil {
		return nil, newIndexRefusal(roleFacts("-dispatch-role", role, cfg), "golem: -dispatch-role %q: %w", role, err)
	}
	if len(resolved) == 0 {
		return nil, newIndexRefusal([]string{"-dispatch-role " + cappedQuotedField(role) + " resolved to no models"},
			"golem: -dispatch-role %q resolved to an empty chain", role)
	}
	return resolved, nil
}

// dispatchRoute is the planned route dispatch children bind: the entries'
// selectors as Chain and their roles as the parallel Roles. Roles stays nil
// when no entry carries any (an inherited chain whose parent had none), and
// an empty chain is a recommend route.
func dispatchRoute(entries []config.ChainEntry) providerbootstrap.PlannedRoute {
	r := providerbootstrap.PlannedRoute{UseCase: dispatchUseCase, Recommend: len(entries) == 0}
	hasRoles := false
	for _, e := range entries {
		r.Chain = append(r.Chain, e.Selector)
		hasRoles = hasRoles || e.Roles != nil
	}
	if hasRoles {
		for _, e := range entries {
			r.Roles = append(r.Roles, e.Roles)
		}
	}
	return r
}

// dispatchFanout is the resolved fan-out policy newDispatchTool applies:
// a static concurrency ceiling plus an optional per-invocation governor.
type dispatchFanout struct {
	maxConcurrent int
	governor      func() int
}

// resolveDispatchFanout picks the dispatch fan-out policy (#403). Dispatch is
// parallel-eligible only when every selector in the child chain is
// provider-qualified and slot-governed: Router admission protects governed
// backends from oversubscription, so it cannot protect an ungoverned
// fallback, and an empty recommend-mode chain names no backend at all. Among
// eligible chains the HEAD sizes fan-out — unused fallbacks never serve, so
// their capacity caches stay cold and a chain-minimum would pin fan-out at
// the fail-safe 1 forever. The governor re-reads capacity per invocation
// because slot probes are use-triggered: a constructor-time read would freeze
// the pre-probe fail-safe. Sizing is quality of service, not safety; a wrong
// size only queues children at admission.
func resolveDispatchFanout(capacity func(provider.ModelKey) (int, bool), chain []string) dispatchFanout {
	serial := dispatchFanout{maxConcurrent: 1}
	if capacity == nil || len(chain) == 0 {
		return serial
	}
	keys := make([]provider.ModelKey, len(chain))
	for i, selector := range chain {
		key, ok := parseSelector(selector)
		if !ok || key.Provider == "" || key.Model == "" {
			return serial
		}
		keys[i] = key
	}
	for _, key := range keys {
		if _, governed := capacity(key); !governed {
			return serial
		}
	}
	return dispatchFanout{
		maxConcurrent: agenttools.MaxDispatchTasks,
		governor: func() int {
			n, governed := capacity(keys[0])
			if !governed || n < 1 {
				return 1
			}
			for _, key := range keys[1:] {
				if _, governed := capacity(key); !governed {
					return 1
				}
			}
			return n
		},
	}
}

// newDispatchTool is the caller-injectable seam of the dispatch wiring: tests
// drive child behavior (toolset pass-through, retrieve reuse, fan-out,
// budget threading, completion notices) through it with a scripted caller,
// which a *provider.Router cannot fake. f supplies -progressive (child context
// assembly must match the shared retrieve renderer) and -interceptors
// (children inherit the parent's chain, #514 D2). It takes flags rather than
// separate booleans so the production call site forwards one parsed value and
// both builders derive policy through interceptorsFor. budget carries the resolved
// input ceiling and output reserve for the chain children route, so a child
// never assembles a request larger than its backend accepts; zero fields fall
// back to library defaults. fan carries the resolved fan-out policy (#403):
// a static ceiling plus the per-invocation capacity governor from
// resolveDispatchFanout; the validated models.<role>.slots override reaches
// it through Router.SlotCapacity, so no separate worker knob exists. notify,
// when non-nil, receives one display-only line per completed child (#402
// rider) from child goroutines after their permits release; golem points it
// at the late-bound notice sink. Remaining limits keep every library
// default — 4 tasks, 6 steps, 32k tokens per child — except Timeout: the
// library's 5m bounds the WHOLE invocation, and a live two-task run on
// gemma4:31b measured task 2 starving behind task 1 (single model calls ran
// 76-347s), so golem budgets that per-task ceiling times the 4-task maximum;
// governed fan-out only shrinks wall clock below that worst case.
func newDispatchTool(caller agent.ModelCaller, f flags, budget agent.Budget, fan dispatchFanout, notify func(string), available []agent.Tool, canary *canaryBinding) (agent.Tool, error) {
	return newDispatchToolWithChain(caller, f, budget, fan, notify, available, interceptorsFor(f, canary))
}

func newDispatchToolWithChain(caller agent.ModelCaller, f flags, budget agent.Budget, fan dispatchFanout, notify func(string), available []agent.Tool, chain []agent.Interceptor) (agent.Tool, error) {
	var onChildComplete func(int, int)
	if notify != nil {
		onChildComplete = func(index, total int) {
			notify(fmt.Sprintf("dispatch: task #%d finished (%d total)", index+1, total))
		}
	}
	dt, err := agenttools.NewDispatch(caller, golemruntime.NewContextManager(f.progressive), available, agenttools.DispatchLimits{
		Budget:          budget,
		MaxConcurrent:   fan.maxConcurrent,
		Concurrency:     fan.governor,
		OnChildComplete: onChildComplete,
		Timeout:         20 * time.Minute, // 5m per task x 4 max tasks
	}, chain...)
	if err != nil {
		return nil, fmt.Errorf("golem: build dispatch tool: %w", err)
	}
	return dt, nil
}

// buildExecTools constructs the approval-gated exec tool set — the foreground
// run_command plus the four background tools (#346), extended by the scratch
// tools when opts enables them (#443) — bound to ONE Workspace over root and
// one shared manager, so foreground and background preparation see identical
// containment. Zero options reproduce the legacy set byte-for-byte. Built for
// interactive -allow-exec or when one-shot -allow-tool selects an exec tool;
// scratch remains interactive-only because one-shot mode clears it.
func buildExecTools(root string, manager *agenttools.BackgroundManager, opts agenttools.ExecToolsOptions) ([]agent.Tool, error) {
	tools, err := agenttools.NewExecToolsWithBackgroundOptions(root, manager, opts)
	if err != nil {
		err = fmt.Errorf("golem: build exec tools: %w", err)
		if opts.Scratch.Enabled {
			return nil, scratchRefusal(err, root, scratchTempBase(), opts.PromotionJournal != nil, runtime.GOOS)
		}
		return nil, err
	}
	return tools, nil
}

// scratchTempBase mirrors agent/tools' scratch parent: fixed policy paths on
// darwin and linux, the OS default elsewhere.
// ponytail: a mirror, not an export; keep it in step with agent/tools/scratch.go.
func scratchTempBase() string {
	switch runtime.GOOS {
	case "darwin":
		return "/private/tmp"
	case "linux":
		return "/tmp"
	}
	return os.TempDir()
}

// scratchRefusal says why -scratch kept the exec tools from being built:
// artifact promotion (-allow-write's mode) on a platform without it, or its
// temporary folder inside the workspace (only a -root that contains it puts
// it there) or unusable. Any other failure is returned unchanged. promote is
// whether -allow-write asked for promotion; goos is the platform's.
//
// agent/tools refuses promotion with fixed text, so golem reads it from the
// factory's own error, below buildExecTools' one wrapper, and its own
// knowledge (#917 NB3): the platform lacks promotion and the factory error
// wraps nothing. The factory's earlier failures golem can reach wrap their
// cause (the workspace, the sandbox root policy's ErrSandboxPolicy); its
// opaque ones before the promotion check refuse inputs golem never builds
// (a scratch config other than {Enabled: true}, a screen budget validateFlags
// refused, a manager without a backend). Nothing is reopened after the
// failure.
// ponytail: an opaque refusal agent/tools adds before its promotion check
// would read as promotion; an exported sentinel there is the upgrade.
func scratchRefusal(err error, root, base string, promote bool, goos string) error {
	if promote && !scratchPromotionOn(goos) && opaqueFactoryError(err) {
		return newIndexRefusal([]string{"-scratch with -allow-write promotes artifacts, which golem does not support on " + goos,
			"scratch capture works without -allow-write: drop it, or drop -scratch, then run golem again"}, "%w", err)
	}
	if errors.Is(validatePathOutsideWorkspace(base, root), pathguard.ErrInsideRoot) {
		return newIndexRefusal([]string{"-scratch needs a temporary folder outside the workspace, but " + dataPathFact(base) + " is inside it",
			"pass a -root that does not contain it, then run golem again"}, "%w", err)
	}
	if _, serr := os.Stat(base); serr != nil {
		return newIndexRefusal([]string{withErrno("golem could not set up -scratch temporary storage", serr)}, "%w", err)
	}
	return err
}

// scratchPromotionOn reports a platform where agent/tools promotes scratch
// artifacts.
// ponytail: mirrors agent/tools' scratch_promote_unix.go build tags
// (linux || darwin), which android and ios also satisfy.
func scratchPromotionOn(goos string) bool {
	switch goos {
	case "linux", "android", "darwin", "ios":
		return true
	}
	return false
}

// opaqueFactoryError reports whether err, buildExecTools' error, holds a
// factory error that wraps nothing.
func opaqueFactoryError(err error) bool {
	factory := errors.Unwrap(err)
	if factory == nil {
		return false
	}
	switch factory.(type) {
	case interface{ Unwrap() error }, interface{ Unwrap() []error }:
		return false
	}
	return true
}

// buildExecMount is the ONE exec-mount seam (#372 D11): the background
// manager resolved from the session's sandbox policy (#576) and the exec tool
// set built over that manager's backend, for startup -allow-exec and for
// /allow-exec alike, so foreground, background and scratch tools can never
// split runtimes. A policy this host cannot honor fails closed with no host
// fallback. On failure the manager is shut down and nothing is returned.
func buildExecMount(root string, sandbox agenttools.SandboxConfig, opts agenttools.ExecToolsOptions) (*agenttools.BackgroundManager, []agent.Tool, error) {
	manager, err := agenttools.NewSandboxedBackgroundManager(sandbox)
	if err != nil {
		return nil, nil, fmt.Errorf("golem: exec backend: %w", err)
	}
	tools, err := buildExecTools(root, manager, opts)
	if err != nil {
		manager.Shutdown()
		return nil, nil, err
	}
	return manager, tools, nil
}

// buildCheckpointJournal constructs the durable checkpoint journal over root
// and store, loading and authenticating the workspace signing identity. emit
// receives the signing-identity receipt when a key is created (nil is allowed).
func buildCheckpointJournal(ctx context.Context, root string, store *checkpointStore, getenv func(string) string, emit func(string)) (*checkpointJournal, error) {
	ws, err := agenttools.NewWorkspace(root)
	if err != nil {
		return nil, fmt.Errorf("golem: build write tools: %w", err)
	}
	signer, verifier, err := loadMutationSigning(ctx, getenv, root, store, emit)
	if err != nil {
		return nil, err
	}
	return newCheckpointJournal(ws, store, signer, verifier), nil
}

// buildWriteTools constructs the workspace-mutating tool set plus the durable
// checkpoint journal that backs /undo and /checkpoints (#355), both bound to
// one Workspace over root and the workspace's leased store. Built for
// startup -allow-write, one-shot -allow-tool write_file/edit_file, and the
// REPL's /allow-write (#372). emit receives the signing-identity receipt when
// a key is created (nil is allowed).
func buildWriteTools(root string, store *checkpointStore, getenv func(string) string, emit func(string)) ([]agent.Tool, *checkpointJournal, error) {
	return buildWriteToolsWithGeneration(root, store, getenv, emit, nil)
}

func buildWriteToolsWithGeneration(root string, store *checkpointStore, getenv func(string) string, emit func(string), gen *agenttools.WorkspaceGeneration) ([]agent.Tool, *checkpointJournal, error) {
	journal, err := buildCheckpointJournal(context.Background(), root, store, getenv, emit)
	if err != nil {
		return nil, nil, err
	}
	journal.setGeneration(gen)
	return agenttools.NewMutatingToolsWithGeneration(journal.ws, journal, gen), journal, nil
}

// buildWorkspaceTools binds the CLI's file tools and inline mentions to the
// same directory identity for the lifetime of the session.
func buildWorkspaceTools(root string) (*agenttools.Workspace, []agent.Tool, error) {
	ws, err := agenttools.NewWorkspace(root)
	if err != nil {
		return nil, nil, fmt.Errorf("golem: build file tools: %w", err)
	}
	return ws, agenttools.NewFileToolsForWorkspace(ws), nil
}

type embedExecutor interface {
	ExecuteEmbed(ctx context.Context) (*provider.EmbedResponse, error)
}

type embedRouteFunc func(context.Context, provider.RoutingRequest) (embedExecutor, error)

// newChainEmbedder embeds through route, pinned to chain when it is set. Each
// successful embed call is recorded in usage under "embed" (nil records
// nothing).
func newChainEmbedder(route embedRouteFunc, chain []string, usage *usageLedger) rag.Embedder {
	chain = append([]string(nil), chain...)
	return rag.EmbedderFunc(func(ctx context.Context, model string, inputs []string) (rag.EmbedResult, error) {
		if model == "" {
			return rag.EmbedResult{}, fmt.Errorf("rag: embedder requires explicit model to prevent vector-space drift across embedding-model boundaries")
		}
		if len(inputs) == 0 {
			return rag.EmbedResult{Model: model}, nil
		}
		if route == nil {
			return rag.EmbedResult{}, fmt.Errorf("golem: embedding router unavailable")
		}
		rr := provider.RoutingRequest{
			UseCase:        embeddingUseCase,
			Input:          inputs,
			RequiredCaps:   provider.CapEmbed,
			ExpectedOutput: provider.DefaultExpectedOutput("embedding"),
		}
		routeLabel := model
		if len(chain) > 0 {
			rr.PreferredChain = append([]string(nil), chain...)
			rr.StrictChain = true
			routeLabel = strings.Join(chain, " -> ")
		} else {
			rr.Model = model
		}
		plan, err := route(ctx, rr)
		if err != nil {
			return rag.EmbedResult{}, fmt.Errorf("golem: route embedding via %q: %w", routeLabel, err)
		}
		if plan == nil {
			return rag.EmbedResult{}, fmt.Errorf("golem: embedding route returned nil plan")
		}
		resp, err := plan.ExecuteEmbed(ctx)
		if err != nil {
			return rag.EmbedResult{}, fmt.Errorf("golem: execute embedding via %q: %w", routeLabel, err)
		}
		if resp == nil {
			return rag.EmbedResult{}, fmt.Errorf("golem: embedding route returned nil response")
		}
		usage.addSide("embed", routedModel(resp.RouteOutcome), resp.Usage)
		return embedResultFromResponse(resp), nil
	})
}

func embedResultFromResponse(resp *provider.EmbedResponse) rag.EmbedResult {
	// Derive VectorSpaceID the same way the indexer did (actual routed model,
	// else provider/model) so query vectors validate against the corpus's stored
	// vector space. Mirrors mcp's ragEmbedder; omitting it makes every query
	// fail with ErrVectorSpaceMismatch on a corpus that recorded a vector-space ID.
	result := rag.EmbedResult{
		Embeddings: resp.Embeddings,
		Model:      resp.Model,
		Provider:   resp.Provider,
	}
	if resp.RouteOutcome != nil {
		if am := resp.RouteOutcome.ActualModel; am.Provider != "" && am.Model != "" {
			result.VectorSpaceID = am.String()
		}
	}
	if result.VectorSpaceID == "" && result.Provider != "" && result.Model != "" {
		result.VectorSpaceID = result.Provider + "/" + result.Model
	}
	return result
}

// embeddingChain returns the configured embedding fallback chain.
func embeddingChain(cfg *config.Config) ([]string, error) {
	if cfg == nil {
		return nil, newIndexRefusal([]string{"no provider configured for embeddings"}, "no provider configured for embeddings")
	}
	if _, ok := cfg.Defaults["embedding"]; !ok {
		return nil, newIndexRefusal([]string{"no embedding model configured", "set defaults.embedding in models.json"},
			"no embedding model configured (set defaults.embedding in models.json)")
	}
	chain, err := cfg.RoleFallbackChain("embedding")
	if err != nil || len(chain) == 0 {
		if err != nil {
			return nil, fmt.Errorf("resolve embedding chain: %w", err)
		}
		return nil, newIndexRefusal([]string{"the embedding fallback chain is empty"}, "embedding fallback chain is empty")
	}
	return chain, nil
}

// buildGatedRetriever opens dbPath, an automatic index generation's path: it
// checks the embedding config, stats dbPath's file and opens that same file
// (one resolution), probes its stored vector space,
// reads store stats for startup display, and applies the §6.1 gate against
// expected. It returns (tool, decision, stats, err):
//   - tool/decision/stats set, err nil when the corpus is registerable
//     (decision.kind may be vsLegacy, surfaced as a soft warning by the caller);
//   - nil tool, err nil when the gate disables retrieve (vsMismatch/vsInconsistent);
//   - nil tool, zero stats, err set when the DB cannot be opened/probed or the
//     embedder is unavailable.
//
// The returned retrievalReader owns and closes the opened store.
//
// usage is the session's usage ledger for query embeddings, or nil.
//
// rec is the -grounding evidence recorder, or nil.
//
// A failed stat names dbPath as given, not as resolved (retrieveOpts.generation).
// An explicit -rag-db goes through buildGatedRetrieverAt, which names the
// resolved file.
func buildGatedRetriever(ctx context.Context, cfg *config.Config, router *provider.Router, dbPath string, expected []string, weighter rag.BehavioralWeighter, progressive bool, rec *evidenceRecorder, usage *usageLedger) (*retrievalReader, vsDecision, rag.StoreStats, error) {
	reader, dec, stats, _, err := buildGatedRetrieverAt(ctx, cfg, router, dbPath, expected, retrieveOpts{
		weighter: weighter, progressive: progressive, recorder: rec, usage: usage, generation: true,
	})
	return reader, dec, stats, err
}

// buildGatedRetrieverAt is buildGatedRetriever for dbPath, the raw -rag-db
// value or a generation's path, opened with its own options and the
// read-only opener's checks. It resolves dbPath once (D16): the opener's
// check records disk, the file it will open, then checks the embedding
// config and stats disk, so an embedding failure opens nothing. It also
// returns disk, "" when the resolver refused dbPath.
//
// It is the ONE place golem builds a retrieve tool, so wrapping in the
// -grounding recorder here is what reaches the explicit -rag-db generation,
// the discovered auto index, and every background auto-index replacement
// alike.
func buildGatedRetrieverAt(ctx context.Context, cfg *config.Config, router *provider.Router, dbPath string, expected []string, opts retrieveOpts) (*retrievalReader, vsDecision, rag.StoreStats, string, error) {
	// A stage the startup problem names is a *retrieveStageError (#857 C7);
	// any other failure is unreadable. The text is unchanged either way.
	stage := func(kind retrieveIssueKind, err error) error { return &retrieveStageError{kind: kind, err: err} }
	var disk string
	var embChain []string
	check := func() error {
		if cfg == nil || router == nil {
			return stage(retrieveNoEmbedding, fmt.Errorf("golem: no provider configured for embeddings"))
		}
		chain, err := embeddingChain(cfg)
		if err != nil {
			return stage(retrieveNoEmbedding, err)
		}
		embChain = chain
		info, err := os.Stat(disk)
		if err != nil {
			if pe := (*fs.PathError)(nil); opts.generation && errors.As(err, &pe) {
				pe.Path = dbPath // the generation as golem found it; the errno stays
			}
			err = fmt.Errorf("golem: rag-db %q: %w", dbPath, err)
			if errors.Is(err, fs.ErrNotExist) {
				err = stage(retrieveNotFound, err)
			}
			return err
		}
		if info.IsDir() {
			return stage(retrieveDirectory, fmt.Errorf("golem: rag-db %q is a directory, not a SQLite file", dbPath))
		}
		return nil
	}
	// checkErr is the check's own error, returned as is: the opener wraps it.
	var checkErr error
	store, err := rag.OpenSQLiteStoreReadOnlyChecked(ctx, dbPath, func(d string) error {
		disk = d
		checkErr = check()
		return checkErr
	})
	if checkErr != nil {
		return nil, vsDecision{}, rag.StoreStats{}, disk, checkErr
	}
	if err != nil {
		return nil, vsDecision{}, rag.StoreStats{}, disk, fmt.Errorf("golem: open index db %q: %w", dbPath, err)
	}
	closeStore := func(cause error) error {
		if closeErr := store.Close(); closeErr != nil {
			return errors.Join(cause, fmt.Errorf("golem: close index db %q: %w", dbPath, closeErr))
		}
		return cause
	}
	stats, err := store.Stats(ctx)
	if err != nil {
		return nil, vsDecision{}, rag.StoreStats{}, disk, closeStore(stage(retrieveStats, fmt.Errorf("golem: read index stats %q: %w", dbPath, err)))
	}
	if stats.EmbeddingFormat != rag.EmbeddingFormatEmpty && stats.EmbeddingFormat != rag.EmbeddingFormatPackedFloat32 {
		return nil, vsDecision{}, stats, disk, closeStore(stage(retrieveFormat, fmt.Errorf(
			"golem: rag-db %q uses embedding format %s; explicit indexes are read-only and will not be migrated; rebuild it deliberately or remove -rag-db to use the packed auto index",
			dbPath, stats.EmbeddingFormat)))
	}
	probe, err := store.ProbeVectorSpaces(ctx)
	if err != nil {
		return nil, vsDecision{}, rag.StoreStats{}, disk, closeStore(stage(retrieveVectorSpaces, fmt.Errorf("golem: probe index db %q: %w", dbPath, err)))
	}
	dec := vsGateDecision(probe.KnownIDs, probe.HasUnknown, expected)
	if !dec.register {
		return nil, dec, stats, disk, closeStore(nil)
	}
	queryChain := embChain
	queryModel := embChain[0]
	if dec.stored != "" {
		// A known corpus is usable only in its recorded vector space. A
		// one-entry strict chain preserves provider identity and forbids fallback.
		queryChain = []string{dec.stored}
		queryModel = dec.stored
	}
	embedder := newChainEmbedder(func(rc context.Context, rr provider.RoutingRequest) (embedExecutor, error) {
		return router.Route(rc, rr)
	}, queryChain, opts.usage)
	retr, err := rag.NewRetrieverWithEmbedder(embedder, store, rag.WithRetrieverModel(queryModel))
	if err != nil {
		return nil, vsDecision{}, rag.StoreStats{}, disk, closeStore(fmt.Errorf("golem: build retriever for %q: %w", dbPath, err))
	}
	store.SetBehavioralWeighter(opts.weighter)
	// Typed, not any-plus-assertion: groundingRetriever is exactly the method
	// set agenttools.Retrieve needs, so a wrapper that loses one fails to
	// compile here instead of silently downgrading retrieval at run time.
	var source groundingRetriever = retr
	if opts.recorder != nil {
		source = &recordingRetriever{inner: retr, rec: opts.recorder}
	}
	tool := &agenttools.Retrieve{R: source, K: 5, MaxTokens: 2048, Progressive: opts.progressive}
	return newOwnedRetrievalReader(tool, store), dec, stats, disk, nil
}

// effectClassName renders an agent.EffectClass bitset for /tools. The agent
// package has no String() for it, so golem provides one.
func effectClassName(c agent.EffectClass) string {
	var parts []string
	if c&agent.Read != 0 {
		parts = append(parts, "read")
	}
	if c&agent.Write != 0 {
		parts = append(parts, "write")
	}
	if c&agent.Exec != 0 {
		parts = append(parts, "exec")
	}
	if c&agent.Network != 0 {
		parts = append(parts, "network")
	}
	if len(parts) == 0 {
		return "none"
	}
	return strings.Join(parts, "|")
}

// scratchExecOptions assembles the frozen scratch policy for buildExecTools
// (#443) plus the startup notice line. The nil check on the CONCRETE journal
// type happens here, before it becomes an interface value: a typed-nil
// PreparingJournal would register a promotion tool whose every write
// crashes, so promotion exists exactly when startup built a journal: under
// -allow-write, or in a terminal Trusted session, whose journal is lazy.
func scratchExecOptions(scratch bool, journal *checkpointJournal) (agenttools.ExecToolsOptions, string) {
	var opts agenttools.ExecToolsOptions
	if !scratch {
		return opts, ""
	}
	opts.Scratch = agenttools.ScratchConfig{Enabled: true}
	promote := "promote_artifact disabled (-allow-write off)"
	if journal != nil {
		opts.PromotionJournal = journal
		promote = "promote_artifact prompts per artifact"
	}
	return opts, "scratch: commands run in a disposable snapshot with .git omitted (accident isolation on host; enforced under a sandbox runtime); " + promote
}
