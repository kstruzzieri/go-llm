package main

import (
	"context"
	"errors"
	"fmt"

	"github.com/kstruzzieri/go-llm/config"
	"github.com/kstruzzieri/go-llm/provider"
	"github.com/kstruzzieri/go-llm/rag"
)

// retrieveOpts selects how retrieve is enabled. Exactly one of the modes
// applies: noRag, explicit ragDB, or auto-discovery (autoDBPath+sidecar).
type retrieveOpts struct {
	noRag       bool
	ragDB       string // explicit -rag-db path
	autoDBPath  string // per-workspace index DB path
	workspaceID string // workspace:<sha16> for sidecar validation
	weighter    rag.BehavioralWeighter
	progressive bool // opt into the #189 progressive renderer
	// recorder captures retrieval evidence for -grounding. nil => no capture and
	// no wrapper, so the flag-off path constructs exactly what it did before.
	recorder *evidenceRecorder
	// usage records query embeddings; nil records nothing.
	usage *usageLedger
	// generation marks the path opened as an automatic index generation,
	// golem's own: a failed stat of its file names the path as golem found
	// it, as before #891, not as resolved. Only buildGatedRetriever sets it;
	// an explicit -rag-db names the resolved file, and its value can be a
	// URI carrying credentials.
	generation bool
}

// retrieveResult is the startup outcome. reader owns the registered generation
// (nil when retrieve is disabled); it is deliberately the ONLY handle to the
// tool, so every caller must register through a wrapper that admits invokes via
// reader.inflight (readyRetrieve) -- exposing reader.tool raw would let
// shutdown close the store and feedback service under an active retrieval.
// line is the positive disclosure to show when retrieve is registered;
// issue is the problem as facts, for the startup view (#857 C7-C9);
// suppressNotice silences the generic "no index" line
// whenever a more specific outcome already explains the situation (-no-rag,
// explicit -rag-db, or an existing-but-disabled auto index). It stays false
// only when there genuinely is no usable index.
type retrieveResult struct {
	reader         *retrievalReader
	line           string
	partial        *indexPartial // set when the auto index's last run was partial
	issue          *retrieveIssue
	suppressNotice bool
}

// indexPartial is an auto index whose last run did not finish cleanly: the
// sources it holds and the errors that run recorded.
type indexPartial struct{ sources, errors int }

// problem is the startup needs-attention entry for p.
// The repair builds no command line (Decision 4): golem index is its own
// process with its own config discovery, overrides and embedding model.
func (p indexPartial) problem() attentionEntry {
	return attentionEntry{
		headline:    parts("the auto index is partial: " + plural(p.sources, "source", "sources") + ", " + plural(p.errors, "error", "errors") + " in the last run"),
		consequence: "Retrieval uses the partial index.",
		fix:         parts("rerun ", keep("golem index"), " for this workspace (see docs/golem.md, Workspace RAG index)"),
	}
}

// enableRetrieve resolves the retrieve tool per spec §6.
func enableRetrieve(ctx context.Context, cfg *config.Config, router *provider.Router, opts retrieveOpts) retrieveResult {
	expected := expectedVectorSpaces(cfg)

	if opts.noRag {
		return retrieveResult{suppressNotice: true}
	}

	if opts.ragDB != "" {
		// The opener gets the value; what golem shows is the file the
		// opener's check saw, the one it opens, never the value, whose URI
		// user or query can carry credentials. A value the resolver refuses
		// names no file.
		reader, dec, _, shown, err := buildGatedRetrieverAt(ctx, cfg, router, opts.ragDB, expected, opts)
		if err != nil {
			return retrieveResult{issue: stageIssue(err, true, shown), suppressNotice: true}
		}
		if reader == nil {
			return retrieveResult{issue: gateIssue(dec, true, shown, expected), suppressNotice: true}
		}
		line := "retrieve: rag-db " + displayField(shown)
		return retrieveResult{reader: reader, line: line, suppressNotice: true, issue: gateIssue(dec, true, shown, expected)}
	}

	// An automatic-index path that failed validation is no path: its
	// data-directory problem explains retrieval, and an empty path would
	// discover a pointer relative to the working directory.
	if opts.autoDBPath == "" {
		return retrieveResult{suppressNotice: true}
	}
	// Auto-discovery resolves the atomic pointer first and falls back to the
	// immutable legacy DB/sidecar pair only when no pointer exists.
	gen, err := resolveActiveGeneration(ctx, opts.autoDBPath, opts.workspaceID)
	if err != nil {
		if errors.Is(err, errNoActiveGeneration) {
			return retrieveResult{}
		}
		return retrieveResult{issue: stageIssue(err, false, ""), suppressNotice: true}
	}
	reader, dec, stats, err := buildGatedRetriever(ctx, cfg, router, gen.dbPath, expected, opts.weighter, opts.progressive, opts.recorder, opts.usage)
	if err != nil {
		// An index exists but could not be opened/probed: the issue already
		// explains why, so suppress the contradictory generic "no index"
		// notice (mirrors the explicit -rag-db branches above).
		return retrieveResult{issue: stageIssue(err, false, ""), suppressNotice: true}
	}
	if reader == nil {
		// Index exists but the vector-space gate disabled it: the mismatch issue
		// stands alone; suppress the generic "no index" notice.
		return retrieveResult{issue: gateIssue(dec, false, "", expected), suppressNotice: true}
	}
	reader.bindGeneration(opts.autoDBPath, opts.workspaceID, gen)
	var partial *indexPartial
	if gen.metadata.Status == "partial" { // as autoGenerationLine reads it
		partial = &indexPartial{sources: stats.TotalSources, errors: gen.metadata.ErrorCount}
	}
	return retrieveResult{reader: reader, line: autoGenerationLine(gen.metadata, stats), partial: partial, issue: gateIssue(dec, false, "", expected)}
}

// expectedVectorSpaces returns the provider-qualified vsid set the current
// embedding chain could produce (empty when none is configured).
func expectedVectorSpaces(cfg *config.Config) []string {
	chain, err := embeddingChain(cfg)
	if err != nil {
		return nil
	}
	return chain
}

func autoGenerationLine(metadata generationMetadata, stats rag.StoreStats) string {
	if metadata.Status == "partial" {
		return fmt.Sprintf("retrieve: auto index is partial, %d sources, %d errors from last run; rerun \"golem index\" for this workspace", stats.TotalSources, metadata.ErrorCount)
	}
	return fmt.Sprintf("retrieve: auto index, %d sources, %s, updated %s", stats.TotalSources, displayField(metadata.VectorSpaceID), displayField(metadata.IndexedAt))
}
