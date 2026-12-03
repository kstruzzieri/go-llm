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
}

// retrieveResult is the startup outcome. reader owns the registered generation
// (nil when retrieve is disabled); it is deliberately the ONLY handle to the
// tool, so every caller must register through a wrapper that admits invokes via
// reader.inflight (readyRetrieve) -- exposing reader.tool raw would let
// shutdown close the store and feedback service under an active retrieval.
// line is the positive disclosure to show when retrieve is registered; warns
// keep each problem's former notice text, which nothing prints since #857;
// issue is the same problem as facts, for the startup view (C7-C9);
// suppressNotice silences the generic "no index" line
// whenever a more specific outcome already explains the situation (-no-rag,
// explicit -rag-db, or an existing-but-disabled auto index). It stays false
// only when there genuinely is no usable index.
type retrieveResult struct {
	reader         *retrievalReader
	line           string
	partial        *indexPartial // set when the auto index's last run was partial
	warns          []string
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
		reader, dec, _, err := buildGatedRetriever(ctx, cfg, router, opts.ragDB, expected, opts.weighter, opts.progressive, opts.recorder, opts.usage)
		if err != nil {
			return retrieveResult{warns: []string{"retrieve disabled: " + err.Error()}, issue: stageIssue(err, opts.ragDB), suppressNotice: true}
		}
		if reader == nil {
			return retrieveResult{warns: []string{explicitMismatchWarning(opts.ragDB, dec, expected)}, issue: gateIssue(dec, opts.ragDB, expected), suppressNotice: true}
		}
		return retrieveResult{reader: reader, line: "retrieve: rag-db " + displayField(opts.ragDB), suppressNotice: true,
			warns: legacyWarnIfAny(dec), issue: gateIssue(dec, opts.ragDB, expected)}
	}

	// Auto-discovery resolves the atomic pointer first and falls back to the
	// immutable legacy DB/sidecar pair only when no pointer exists.
	gen, err := resolveActiveGeneration(ctx, opts.autoDBPath, opts.workspaceID)
	if err != nil {
		if errors.Is(err, errNoActiveGeneration) {
			return retrieveResult{}
		}
		return retrieveResult{warns: []string{"retrieve disabled: " + err.Error()}, issue: stageIssue(err, ""), suppressNotice: true}
	}
	reader, dec, stats, err := buildGatedRetriever(ctx, cfg, router, gen.dbPath, expected, opts.weighter, opts.progressive, opts.recorder, opts.usage)
	if err != nil {
		// An index exists but could not be opened/probed: a specific warning
		// already explains why, so suppress the contradictory generic "no index"
		// notice (mirrors the explicit -rag-db branches above).
		return retrieveResult{warns: []string{"retrieve disabled: " + err.Error()}, issue: stageIssue(err, ""), suppressNotice: true}
	}
	if reader == nil {
		// Index exists but the vector-space gate disabled it: the mismatch warning
		// stands alone; suppress the generic "no index" notice.
		return retrieveResult{warns: []string{autoMismatchWarning(dec, expected)}, issue: gateIssue(dec, "", expected), suppressNotice: true}
	}
	reader.bindGeneration(opts.autoDBPath, opts.workspaceID, gen)
	var partial *indexPartial
	if gen.metadata.Status == "partial" { // as autoGenerationLine reads it
		partial = &indexPartial{sources: stats.TotalSources, errors: gen.metadata.ErrorCount}
	}
	return retrieveResult{reader: reader, line: autoGenerationLine(gen.metadata, stats), partial: partial, warns: legacyWarnIfAny(dec), issue: gateIssue(dec, "", expected)}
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

func legacyWarnIfAny(dec vsDecision) []string {
	if dec.kind == vsLegacy {
		return []string{"retrieve: index has no recorded vector space (legacy corpus); cannot verify it matches the current embedding config"}
	}
	return nil
}

func autoGenerationLine(metadata generationMetadata, stats rag.StoreStats) string {
	if metadata.Status == "partial" {
		return fmt.Sprintf("retrieve: auto index is partial, %d sources, %d errors from last run; rerun \"golem index\"", stats.TotalSources, metadata.ErrorCount)
	}
	return fmt.Sprintf("retrieve: auto index, %d sources, %s, updated %s", stats.TotalSources, displayField(metadata.VectorSpaceID), displayField(metadata.IndexedAt))
}

func autoMismatchWarning(dec vsDecision, expected []string) string {
	if dec.kind == vsInconsistent {
		return "retrieve disabled: auto index has inconsistent vector spaces; run \"golem index -full\" to rebuild"
	}
	return fmt.Sprintf("retrieve disabled: auto index uses vector space %s, current embedding chain is %v; run \"golem index -full\" to rebuild", dec.stored, expected)
}

func explicitMismatchWarning(dbPath string, dec vsDecision, expected []string) string {
	if dec.kind == vsInconsistent {
		return fmt.Sprintf("retrieve disabled: rag-db %q has inconsistent vector spaces; rebuild it with the current embedding config or remove -rag-db", dbPath)
	}
	return fmt.Sprintf("retrieve disabled: rag-db %q uses vector space %s, current embedding chain is %v; rebuild that DB with the current embedding config or remove -rag-db to use the auto index", dbPath, dec.stored, expected)
}
