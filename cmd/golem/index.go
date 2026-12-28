package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/kstruzzieri/go-llm/config"
	"github.com/kstruzzieri/go-llm/internal/providerbootstrap"
	"github.com/kstruzzieri/go-llm/internal/secretscan"
	"github.com/kstruzzieri/go-llm/internal/sqlitedsn"
	"github.com/kstruzzieri/go-llm/memory"
	"github.com/kstruzzieri/go-llm/provider"
	"github.com/kstruzzieri/go-llm/rag"
)

// errIndexFailed is the sentinel returned to main() for an already-rendered
// non-zero index outcome, so main() exits non-zero WITHOUT printing an extra
// "golem: <err>" line (runIndex owns its own output).
var errIndexFailed = errors.New("golem index failed")

const indexRetirementFailureMessage = "active-pointer retirement could not be persisted; other processes may still serve the prior generation"

// indexJob carries the dependencies executeIndex needs. The indexer + store are
// pre-built (with the chain embedder) so tests can inject a fake embedder.
type indexJob struct {
	indexer        *rag.Indexer
	store          *rag.SQLiteStore
	root           string
	dbPath         string
	displayDBPath  string
	sidecarPath    string
	workspaceID    string
	requestedModel string    // embChain[0], the configured primary selector
	out            io.Writer // golem's human lines
	modelOut       io.Writer // today's line bytes, for the auto-index's model text; nil discards them
	pruneDeleted   bool      // drop stored sources missing from the walk (startup auto refresh only)
}

// indexResult is executeIndex's outcome. exitErr is nil on a clean run,
// errIndexFailed on any rendered non-zero outcome (partial, integrity, fatal).
type indexResult struct {
	exitErr        error
	policyAffected bool
	policyUnsafe   bool
}

// indexExcludes is the union of the read-tools ignoreDirs and the rag defaults,
// so golem's own private dir is never indexed.
var indexExcludes = []string{".git", "vendor", "node_modules", ".superpowers", "dist", "__pycache__"}

// executeIndex runs the index, probes the stored vector space, writes the
// sidecar only for a usable+clean store, prints a summary, and returns the exit
// outcome. (Preflight and -full removal are layered in Task 7.)
func executeIndex(ctx context.Context, job indexJob) indexResult {
	dirOpts := []rag.IndexDirOption{rag.WithIncremental(), rag.WithExclude(indexExcludes...)}
	if job.pruneDeleted {
		dirOpts = append(dirOpts, rag.WithPruneDeleted())
	}
	status, indexErr := job.indexer.IndexDirectoryWithStatus(ctx, job.root, dirOpts...)
	result := indexResult{policyAffected: len(status.PolicyOutcomes) > 0}
	var skipped, redacted, safeSkips int
	for _, outcome := range status.PolicyOutcomes {
		result.policyUnsafe = result.policyUnsafe || outcome.Unsafe
		switch outcome.Action {
		case rag.IndexPolicySkip:
			skipped++
			if !outcome.Unsafe {
				safeSkips++
			}
		case rag.IndexPolicyRedact:
			redacted++
		}
	}
	// say writes golem's human line to out and today's bytes to modelOut.
	say := func(human, model string) {
		_, _ = fmt.Fprint(job.out, human)
		if job.modelOut != nil {
			_, _ = fmt.Fprint(job.modelOut, model)
		}
	}
	if result.policyAffected {
		line := fmt.Sprintf("index policy: %d skipped, %d redacted (%d indexed files)\n", skipped, redacted, status.IndexedFiles)
		say(line, line)
	}
	// fail names fallback when the view finds no safe cause in err.
	fail := func(err error, fallback string) indexResult {
		result.exitErr = errors.Join(errIndexFailed, indexErr, err)
		model := "golem index: " + indexFailureMessage(result.policyAffected, err) + "\n" // the auto-index's model text, today's bytes (§7.3)
		say("golem index: "+indexFailureText(result.policyAffected, "", err, fallback)+"\n", model)
		return result
	}
	const buildFailed = "the index could not be built"
	if err := ctx.Err(); err != nil {
		return fail(err, buildFailed)
	}
	if result.policyUnsafe {
		return fail(errors.New("unsafe policy cleanup"), buildFailed)
	}
	if indexErr != nil && len(status.Errors) == 0 && !rag.IsSafeIndexSkip(indexErr) {
		return fail(indexErr, buildFailed)
	}

	stats, err := job.store.Stats(ctx)
	if err != nil {
		return fail(fmt.Errorf("read stats: %w", err), "the index statistics could not be read")
	}
	probe, err := job.store.ProbeVectorSpaces(ctx)
	if err != nil {
		return fail(fmt.Errorf("probe vector space: %w", err), "the index vector space could not be read")
	}
	clean := len(probe.KnownIDs) == 1 && !probe.HasUnknown
	if stats.TotalSources < 1 || !clean {
		// Untyped, so a walk's errno beside it still reaches the auto-index's
		// line; the human words count the database's vector-space IDs.
		return fail(fmt.Errorf("corpus not usable (sources=%d, vector spaces=%v, legacy=%v); not writing index marker", stats.TotalSources, probe.KnownIDs, probe.HasUnknown),
			fmt.Sprintf("corpus not usable (sources=%d, vector spaces=%d, legacy=%t); not writing index marker", stats.TotalSources, len(probe.KnownIDs), probe.HasUnknown))
	}
	if err := chmodIndexStoreDBFiles(ctx, job.store, job.dbPath); err != nil {
		return fail(err, "the index database permissions could not be set")
	}

	errCount := len(status.Errors) + safeSkips
	sidecarStatus := "complete"
	if errCount > 0 {
		sidecarStatus = "partial"
	}
	sc := indexSidecar{
		SchemaVersion: indexSchemaVersion, WorkspaceID: job.workspaceID,
		RequestedEmbeddingModel: job.requestedModel, VectorSpaceID: probe.KnownIDs[0],
		IndexedAt: time.Now().UTC().Format(time.RFC3339), Status: sidecarStatus, ErrorCount: errCount,
	}
	if err := writeSidecar(job.sidecarPath, sc); err != nil {
		return fail(err, "the index metadata could not be written")
	}
	displayPath := job.dbPath
	if job.displayDBPath != "" {
		displayPath = job.displayDBPath
	}
	summary := fmt.Sprintf("indexed %d sources, %d chunks (%d errors) -> ", stats.TotalSources, stats.TotalChunks, errCount)
	say(summary+dataPathField(displayPath)+"\n", summary+indexDiagnostic(displayPath)+"\n")
	if errCount > 0 {
		if !result.policyAffected && len(status.Errors) > 0 {
			// K8: one count line; an error's text names files and causes golem cannot vouch for.
			var model strings.Builder
			printCappedErrors(&model, status.Errors, 10)
			say(fmt.Sprintf("golem index: %d indexing errors\n", len(status.Errors)), model.String())
		}
		result.exitErr = errors.Join(errIndexFailed, indexErr)
	}
	return result
}

// indexDiagnostic protects CLI-owned indexing text, including ordinary errors
// whose filenames contain detected values. Internal errors retain their causes.
func indexDiagnostic(text string) string {
	return secretscan.Redact(text, secretscan.Scan(text))
}

// indexPolicyFailureText is every failure line's text once sensitive-content
// policy affected the run, whatever the error.
const indexPolicyFailureText = "sensitive-content policy affected this index; generation unavailable"

// indexFailureMessage is a failure's model-facing text, today's bytes.
func indexFailureMessage(policyAffected bool, err error) string {
	if policyAffected {
		return indexPolicyFailureText
	}
	return indexDiagnostic(err.Error())
}

// indexFailureText is a failure's human text: the policy's fixed sentence
// first, else lead and the failure view, or fallback when it finds no safe
// cause (#917).
func indexFailureText(policyAffected bool, lead string, err error, fallback string) string {
	if policyAffected {
		return indexPolicyFailureText
	}
	return lead + describeFailure(err).line(fallback)
}

// indexCleanupWarning is the superseded-generation cleanup warning: fixed
// wording, since gcWarn carries a path and an OS error.
func indexCleanupWarning(policyAffected bool) string {
	if policyAffected {
		return "superseded generation cleanup incomplete"
	}
	return "could not remove a superseded generation (will retry under the next writer lease)"
}

// indexSummaryWarning is the progressive-summary warning's detail.
func indexSummaryWarning(policyAffected bool, err error) string {
	if policyAffected {
		return "sensitive-content policy affected this index"
	}
	return describeFailure(err).line("some sources were not summarized")
}

func printCappedErrors(w io.Writer, errs []string, limit int) {
	shown := errs
	if len(errs) > limit {
		shown = errs[:limit]
	}
	for _, e := range shown {
		_, _ = fmt.Fprintf(w, "  - %s\n", indexDiagnostic(e))
	}
	if len(errs) > limit {
		_, _ = fmt.Fprintf(w, "  (+%d more)\n", len(errs)-limit)
	}
}

func fileExists(p string) bool {
	_, err := os.Stat(p)
	return err == nil
}

// chmodIndexStoreDBFiles secures the file SQLite actually opened on store's
// main database without resolving the raw path again (#931).
func chmodIndexStoreDBFiles(ctx context.Context, store *rag.SQLiteStore, fallbackPath string) error {
	disk, err := sqlitedsn.MainFile(ctx, store.DB())
	if err != nil {
		return fmt.Errorf("golem: secure index db %q: %w", fallbackPath, err)
	}
	if err := memory.SecureResolvedDBFiles(disk); err != nil {
		return fmt.Errorf("golem: secure index db %q: %w", disk, err)
	}
	return nil
}

func chmodIndexDBFiles(dbPath string) error {
	if err := memory.SecureDBFiles(dbPath); err != nil {
		return fmt.Errorf("golem: secure index db %q: %w", dbPath, err)
	}
	return nil
}

// runIndex is the `golem index` entry point: parse flags, bootstrap providers,
// build the chain embedder + per-workspace store + indexer, and run executeIndex.
// Output (summary, warnings, errors) is written to out/errOut; on a non-zero
// outcome it returns errIndexFailed so main() exits 1 without double-printing.
func runIndex(ctx context.Context, args []string, out, errOut io.Writer) error {
	return runIndexWithStore(ctx, args, out, errOut, nil)
}

func runIndexWithStore(ctx context.Context, args []string, out, errOut io.Writer, credStore config.CredentialStore) (runErr error) {
	defer func() {
		if runErr != nil && !errors.Is(runErr, errIndexFailed) && !errors.Is(runErr, flag.ErrHelp) {
			_, _ = fmt.Fprintln(out, "golem index: setup failed: "+describeFailure(runErr).line("the index run could not start"))
			runErr = errors.Join(errIndexFailed, runErr)
		}
	}()
	var (
		configPath  string
		rootFlag    string
		ollamaURL   string
		full        bool
		progressive bool
	)
	fs := flag.NewFlagSet("golem index", flag.ContinueOnError)
	fs.StringVar(&configPath, "config", "", "path to models.json (default: auto-discover)")
	fs.StringVar(&rootFlag, "root", ".", "workspace root to index")
	fs.StringVar(&ollamaURL, "ollama-url", "", "override Ollama base URL")
	fs.BoolVar(&full, "full", false, "clean rebuild (drop the existing index first)")
	fs.BoolVar(&progressive, "progressive", false, "generate opt-in L0/L1 progressive source summaries")
	noColor := fs.Bool("no-color", false, "disable ANSI color in the model-server section")
	var allowDest stringSliceFlag
	fs.Var(&allowDest, "allow-destination", "admit a remote model destination: \"<provider>/<canonical base URL>\" (repeatable; this command never prompts)")
	if err := parseQuietly(fs, args, errOut); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return err
		}
		_, _ = fmt.Fprintf(errOut, "golem index: %s\n", invalidFlagsText(args))
		return errors.Join(errIndexFailed, err)
	}

	root, err := filepath.Abs(rootFlag)
	if err != nil {
		return fmt.Errorf("golem: resolve root: %w", err)
	}
	if root, err = filepath.EvalSymlinks(root); err != nil {
		return fmt.Errorf("golem: resolve root: %w", err)
	}

	cfg, origin, err := loadConfig(configPath)
	if err != nil {
		return err
	}
	warnLiteralAPIKeys(errOut, nil, cfg)
	// #477: plan and admit before bootstrap. Embedding is REQUIRED for
	// indexing (unresolvable is fatal, unchanged); the summarize route joins
	// the plan only under -progressive.
	embChain, err := embeddingChain(cfg)
	if err != nil {
		return err
	}
	routes := []providerbootstrap.PlannedRoute{{UseCase: embeddingUseCase, Chain: embChain}}
	var summarizeChain []string
	if progressive {
		summarizeRoute, serr := providerbootstrap.PlanOptionalUseCaseRoute(cfg, config.UseCaseSummarize)
		if serr != nil {
			return serr
		}
		routes = append(routes, summarizeRoute)
		summarizeChain = summarizeRoute.Chain
	}
	gate, netPlan, adm, err := admitForSubcommandWithStore(ctx, cfg, origin.Source, credStore, routes,
		providerbootstrap.PlanOptions{}, allowDest, ollamaURL, compatURLOverride{}, "index", *noColor, errOut)
	if err != nil {
		return err
	}

	bootCfg, bootCredStore := bootstrapCredentialInput(cfg, adm.effectiveConfigForDiscovery(cfg), false, credStore)
	bundle, err := providerbootstrap.New(ctx, providerbootstrap.Options{
		Config:            bootCfg,
		OllamaURLOverride: ollamaURL,
		DestinationGate:   gate,
		ActiveProviders:   netPlan.ActiveProviders,
		ConfigOrigin:      origin.Source,
		CredentialStore:   bootCredStore,
	})
	if err != nil {
		return fmt.Errorf("golem: bootstrap providers: %w", err)
	}
	defer func() {
		if closeErr := bundle.Close(); closeErr != nil {
			_, _ = fmt.Fprintln(errOut, "golem: close provider bundle: "+describeFailure(closeErr).line("it did not close cleanly"))
		}
	}()

	var summarize rag.SourceSummaryGenerator
	if progressive {
		// #477 D8: the chain comes from the admitted route above.
		if len(summarizeChain) == 0 {
			_, _ = fmt.Fprintln(errOut, "golem index: warning: "+progressiveNoChainIndexWarning)
		}
		summarize = routerSourceSummaryGenerator(bundle.Router, summarizeChain, nil)
	}
	dbPath, workspaceID, err := indexDBPathForWorkspace(os.Getenv, root)
	if err != nil {
		return err
	}
	lease, err := acquireIndexWriterLease(dbPath)
	if errors.Is(err, errIndexWriterLeaseHeld) {
		_, _ = fmt.Fprintln(out, "golem index: workspace index writer lease already held")
		return errIndexFailed
	}
	if err != nil {
		_, _ = fmt.Fprintln(out, "golem index: writer lease failed: "+describeFailure(err).line("the lock could not be taken"))
		return errIndexFailed
	}
	defer func() {
		if closeErr := lease.Close(); closeErr != nil {
			_, _ = fmt.Fprintln(errOut, "golem: close index writer lease: "+describeFailure(closeErr).line("the lock was not released cleanly"))
		}
	}()

	embedder := newChainEmbedder(func(rc context.Context, rr provider.RoutingRequest) (embedExecutor, error) {
		return bundle.Router.Route(rc, rr)
	}, embChain, nil)
	actualVectorSpace, err := probeAutoIndexEmbedder(ctx, embedder, embChain[0])
	if err != nil {
		_, _ = fmt.Fprintln(out, "golem index: embedding probe failed: "+describeFailure(err).line("the embedding route returned no usable vector"))
		return errIndexFailed
	}
	built, err := buildIndexGeneration(ctx, generationBuildOptions{
		root:                root,
		dbPath:              dbPath,
		workspaceID:         workspaceID,
		requestedModel:      embChain[0],
		actualVectorSpace:   actualVectorSpace,
		embedder:            embedder,
		summarize:           summarize,
		full:                full,
		refuseInvalidActive: true,
		out:                 out,
	})
	if built.gcWarn != "" {
		_, _ = fmt.Fprintln(errOut, "golem index: warning: "+indexCleanupWarning(built.index.policyAffected))
	}
	lead, fallback := "indexing failed: ", "the index could not be built"
	if err == nil {
		lead, fallback = "publish failed: ", "the active index pointer was not written"
		err = built.publish(ctx, dbPath, workspaceID, nil)
	}
	if err != nil {
		_, _ = fmt.Fprintln(out, "golem index: "+indexFailureText(built.index.policyAffected, lead, err, fallback))
		if built.retirementErr != nil {
			_, _ = fmt.Fprintln(errOut, "golem index: "+indexRetirementFailureMessage)
		}
		return errors.Join(errIndexFailed, err)
	}
	if built.summaryErr != nil {
		_, _ = fmt.Fprintln(errOut, "golem index: warning: progressive summaries incomplete: "+indexSummaryWarning(built.index.policyAffected, built.summaryErr))
	}
	return built.index.exitErr
}
