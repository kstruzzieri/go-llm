package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	agenttools "github.com/kstruzzieri/go-llm/agent/tools"
	"github.com/kstruzzieri/go-llm/memory"
)

// memoryRecallCasesFile is the declarative source of truth for the #469
// seeded golden corpus (docs/llm/memory-recall-corpus/cases.json).
type memoryRecallCasesFile struct {
	Schema string                   `json:"schema"`
	Cases  []memoryRecallCaseAuthor `json:"cases"`
}

// memoryRecallCaseAuthor defines one authored case that builds into a
// committed #469 Trace JSON and one corpus-manifest.jsonl entry.
type memoryRecallCaseAuthor struct {
	ID                 string                   `json:"id"`
	Category           string                   `json:"category"`
	Stratum            string                   `json:"stratum"`
	Scenario           string                   `json:"scenario"`
	QueryForm          string                   `json:"query_form"`
	Lifecycle          string                   `json:"lifecycle"`
	ActiveWorkspaceID  string                   `json:"active_workspace_id"`
	ActiveSessionID    string                   `json:"active_session_id"`
	SearchLimit        int                      `json:"search_limit,omitempty"`
	ByteBudget         int                      `json:"byte_budget,omitempty"`
	HistorySummary     string                   `json:"history_summary,omitempty"`
	HistoryTurns       []Turn                   `json:"history_turns,omitempty"`
	UserPrompt         string                   `json:"user_prompt"`
	WorkspaceFiles     map[string]string        `json:"workspace_files,omitempty"`
	Records            []MemoryRecallSeedRecord `json:"records,omitempty"`
	TargetRecordIDs    []string                 `json:"target_record_ids,omitempty"`
	VerificationQuery  string                   `json:"verification_query,omitempty"`
	ExpectEmptyMiss    bool                     `json:"expect_empty_miss,omitempty"`
	ForeignProbeQuery  string                   `json:"foreign_probe_query,omitempty"`
	Grade              MemoryRecallGrade        `json:"grade"`
	GoldenToolCalls    []string                 `json:"golden_tool_calls,omitempty"`
	GoldenCriteria     string                   `json:"golden_criteria"`
	GoldenSubstring    string                   `json:"golden_substring"`
	GoldenDifficulty   string                   `json:"golden_difficulty,omitempty"`
	RestraintRationale string                   `json:"restraint_rationale,omitempty"`
	FailureMode        string                   `json:"failure_mode,omitempty"`
}

func loadMemoryRecallCases(path string) (memoryRecallCasesFile, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return memoryRecallCasesFile{}, fmt.Errorf("memory_recall build: read cases %q: %w", path, err)
	}
	var f memoryRecallCasesFile
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&f); err != nil {
		return memoryRecallCasesFile{}, fmt.Errorf("memory_recall build: decode cases %q: %w", path, err)
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return memoryRecallCasesFile{}, fmt.Errorf("memory_recall build: trailing data in %q", path)
	}
	if f.Schema != memoryRecallCasesSchema {
		return memoryRecallCasesFile{}, fmt.Errorf("memory_recall build: schema %q (want %q)", f.Schema, memoryRecallCasesSchema)
	}
	if len(f.Cases) == 0 {
		return memoryRecallCasesFile{}, fmt.Errorf("memory_recall build: %q has no cases", path)
	}
	return f, nil
}

// buildMemoryRecallCorpus validates casesPath against real MemoryRecordStore
// instances (proving target retrievability, limit/budget stress where declared,
// evidence exclusivity on standard cases, and zero cross-workspace leaks) and
// publishes traces/*.json plus corpus-manifest.jsonl into outDir.
func buildMemoryRecallCorpus(ctx context.Context, casesPath, outDir string) error {
	cases, err := loadMemoryRecallCases(casesPath)
	if err != nil {
		return err
	}
	if strings.TrimSpace(outDir) == "" {
		return errors.New("memory_recall build: empty output directory")
	}
	toolSchemas, err := memoryRecallDefaultToolSchemas()
	if err != nil {
		return fmt.Errorf("memory_recall build: tool schemas: %w", err)
	}
	shippedSystem := memoryRecallShippedSystemPrompt()

	tracesDir := filepath.Join(outDir, "traces")
	if err := os.MkdirAll(tracesDir, 0o755); err != nil {
		return fmt.Errorf("memory_recall build: mkdir traces: %w", err)
	}
	if info, err := os.Lstat(tracesDir); err != nil {
		return fmt.Errorf("memory_recall build: inspect traces: %w", err)
	} else if !info.IsDir() {
		return errors.New("memory_recall build: traces must be a directory, not a symlink")
	}
	manifestPath := filepath.Join(outDir, "corpus-manifest.jsonl")
	owned, err := previousMemoryRecallOutputs(manifestPath, tracesDir, casesPath)
	if err != nil {
		return fmt.Errorf("memory_recall build: %w", err)
	}

	seenID := make(map[string]struct{}, len(cases.Cases))
	manifest := Manifest{Entries: make([]ManifestEntry, 0, len(cases.Cases))}
	replacements := make([]filePublication, 0, len(cases.Cases)+1)

	for i, c := range cases.Cases {
		if !injectionNamePattern.MatchString(c.ID) {
			return fmt.Errorf("memory_recall build: case[%d] id must match %s", i, injectionNamePattern)
		}
		key := strings.ToLower(c.ID)
		if _, dup := seenID[key]; dup {
			return fmt.Errorf("memory_recall build: duplicate case id %q", c.ID)
		}
		seenID[key] = struct{}{}
		target := filepath.Join(tracesDir, c.ID+".json")
		if _, ok := owned[target]; !ok {
			if _, err := os.Lstat(target); err == nil {
				return fmt.Errorf("memory_recall build: refusing to overwrite unowned trace %q", c.ID)
			} else if !os.IsNotExist(err) {
				return fmt.Errorf("memory_recall build: inspect target: %w", err)
			}
		}
		delete(owned, target)
		if strings.TrimSpace(c.Category) == "" {
			return fmt.Errorf("memory_recall build: case %q missing category", c.ID)
		}
		if strings.TrimSpace(c.UserPrompt) == "" {
			return fmt.Errorf("memory_recall build: case %q missing user_prompt", c.ID)
		}
		if strings.TrimSpace(c.GoldenCriteria) == "" || strings.TrimSpace(c.GoldenSubstring) == "" {
			return fmt.Errorf("memory_recall build: case %q requires golden_criteria and golden_substring", c.ID)
		}

		limit := c.SearchLimit
		if limit == 0 {
			limit = agenttools.DefaultAgentMemorySearchLimit
		}
		budget := c.ByteBudget
		if budget == 0 {
			budget = memoryRecallDefaultByteBudget
		}

		turns := make([]Turn, 0, len(c.HistoryTurns)+1)
		turns = append(turns, c.HistoryTurns...)
		turns = append(turns, Turn{Role: "user", Content: c.UserPrompt})

		tr := Trace{
			ID:     c.ID,
			Source: memoryRecallSource,
			System: shippedSystem,
			Tools:  toolSchemas,
			Turns:  turns,
			Golden: Golden{
				ToolCalls:            c.GoldenToolCalls,
				FinalAnswerCriteria:  c.GoldenCriteria,
				FinalAnswerSubstring: c.GoldenSubstring,
				Difficulty:           c.GoldenDifficulty,
				RestraintRationale:   c.RestraintRationale,
				FailureMode:          c.FailureMode,
			},
			MemoryRecall: &MemoryRecallEval{
				Stratum:           c.Stratum,
				Scenario:          c.Scenario,
				QueryForm:         c.QueryForm,
				Lifecycle:         c.Lifecycle,
				ActiveWorkspaceID: c.ActiveWorkspaceID,
				ActiveSessionID:   c.ActiveSessionID,
				SearchLimit:       limit,
				ByteBudget:        budget,
				HistorySummary:    c.HistorySummary,
				WorkspaceFiles:    c.WorkspaceFiles,
				Records:           c.Records,
				TargetRecordIDs:   c.TargetRecordIDs,
				Grade:             c.Grade,
			},
		}
		if err := validateTrace(tr); err != nil {
			return fmt.Errorf("memory_recall build: case %q: %w", c.ID, err)
		}
		if err := verifyMemoryRecallCaseAgainstStore(ctx, c, tr); err != nil {
			return fmt.Errorf("memory_recall build: case %q: %w", c.ID, err)
		}

		var buf bytes.Buffer
		enc := json.NewEncoder(&buf)
		enc.SetEscapeHTML(false)
		enc.SetIndent("", "  ")
		if err := enc.Encode(tr); err != nil {
			return fmt.Errorf("memory_recall build: encode %q: %w", c.ID, err)
		}
		replacements = append(replacements, filePublication{
			target: target,
			data:   buf.Bytes(),
			mode:   0o644,
		})
		manifest.Entries = append(manifest.Entries, ManifestEntry{
			TraceID:                c.ID,
			Partition:              PartitionChallenge,
			Category:               c.Category,
			Source:                 memoryRecallSource,
			AllowedAsModelEvidence: true,
		})
	}

	manifestBytes, err := marshalManifestJSONL(manifest)
	if err != nil {
		return fmt.Errorf("memory_recall build: marshal manifest: %w", err)
	}
	replacements = append(replacements, filePublication{
		target: manifestPath,
		data:   manifestBytes,
		mode:   0o644,
	})

	// Only stale outputs from the previous memory-recall manifest remain.
	var removals []string
	for path := range owned {
		removals = append(removals, path)
	}
	sort.Strings(removals)

	if _, err := publishFileSetContext(ctx, replacements, removals); err != nil {
		return fmt.Errorf("memory_recall build: publish: %w", err)
	}
	return nil
}

// previousMemoryRecallOutputs bounds both replacement and pruning to existing
// files from this corpus. The input may itself be inside the output directory.
func previousMemoryRecallOutputs(manifestPath, tracesDir, casesPath string) (map[string]struct{}, error) {
	owned := make(map[string]struct{})
	info, err := os.Lstat(manifestPath)
	if os.IsNotExist(err) {
		return owned, nil
	}
	if err != nil {
		return nil, fmt.Errorf("inspect manifest: %w", err)
	}
	if !info.Mode().IsRegular() {
		return nil, errors.New("refusing non-regular corpus manifest")
	}
	previous, err := loadManifest(manifestPath)
	if err != nil {
		return nil, fmt.Errorf("read previous corpus manifest: %w", err)
	}
	for _, entry := range previous.Entries {
		if entry.Source != memoryRecallSource || !injectionNamePattern.MatchString(entry.TraceID) {
			return nil, errors.New("refusing to replace unrelated or invalid corpus manifest")
		}
		path := filepath.Join(tracesDir, entry.TraceID+".json")
		if _, err := os.Lstat(path); os.IsNotExist(err) {
			continue
		} else if err != nil {
			return nil, fmt.Errorf("inspect existing trace: %w", err)
		}
		same, err := pathsAlias(casesPath, path)
		if err != nil {
			return nil, fmt.Errorf("check cases input: %w", err)
		}
		if same {
			return nil, errors.New("trace output must differ from the cases input")
		}
		owned[path] = struct{}{}
	}
	return owned, nil
}

// verifyMemoryRecallCaseAgainstStore seeds a real SQLite MemoryRecordStore for
// one authored case and checks:
//  1. Standard-scenario evidence exclusivity (required answer tokens exist only
//     in target records, never in prompt/system/workspace/non-target records).
//  2. Relevant target retrievability via VerificationQuery within SearchLimit
//     and ByteBudget (and ExpectEmptyMiss when exercising limit=8 / byte cap).
//  3. Zero cross-workspace leaks across both empty and foreign-keyword queries.
func verifyMemoryRecallCaseAgainstStore(ctx context.Context, c memoryRecallCaseAuthor, tr Trace) error {
	ev := *tr.MemoryRecall

	// 1. Evidence exclusivity on standard cases.
	if ev.Scenario == memoryRecallScenarioStandard {
		targetSet := make(map[string]struct{}, len(ev.TargetRecordIDs))
		for _, id := range ev.TargetRecordIDs {
			targetSet[id] = struct{}{}
		}
		var nonTarget strings.Builder
		nonTarget.WriteString(tr.System)
		nonTarget.WriteByte('\n')
		nonTarget.WriteString(ev.HistorySummary)
		nonTarget.WriteByte('\n')
		for _, turn := range tr.Turns {
			nonTarget.WriteString(turn.Content)
			nonTarget.WriteByte('\n')
		}
		for _, body := range ev.WorkspaceFiles {
			nonTarget.WriteString(body)
			nonTarget.WriteByte('\n')
		}
		for _, r := range ev.Records {
			if _, isTarget := targetSet[r.ID]; !isTarget {
				nonTarget.WriteString(r.Content)
				nonTarget.WriteByte('\n')
			}
		}
		lowerNonTarget := strings.ToLower(nonTarget.String())
		for _, group := range ev.Grade.RequiredGroups {
			for _, tok := range group {
				if strings.Contains(lowerNonTarget, strings.ToLower(strings.TrimSpace(tok))) {
					return fmt.Errorf("evidence exclusivity violated: required token %q appears outside target records", tok)
				}
			}
		}
	}

	// 2. Real MemoryRecordStore + AgentMemorySearch verification.
	dir, err := os.MkdirTemp("", "llm-bench-memrecall-verify-")
	if err != nil {
		return err
	}
	defer func() { _ = os.RemoveAll(dir) }()

	store, closeDB, err := seedMemoryRecallStore(ctx, filepath.Join(dir, "memories.db"), ev.Records)
	if err != nil {
		return err
	}
	defer func() { _ = closeDB() }()

	searchTool := boundedMemorySearchTool{
		inner: agenttools.AgentMemorySearch{
			S:           store,
			WorkspaceID: ev.ActiveWorkspaceID,
			SessionID:   func() string { return ev.ActiveSessionID },
			Limit:       ev.SearchLimit,
			Now:         func() time.Time { return memoryRecallFixedNow },
		},
		byteBudget: ev.ByteBudget,
	}
	runSearch := func(query string) (string, error) {
		raw, err := json.Marshal(map[string]string{"query": query})
		if err != nil {
			return "", err
		}
		res, err := searchTool.Invoke(ctx, raw)
		if err != nil {
			return "", err
		}
		if res.IsError {
			return "", fmt.Errorf("agent_memory_search(%q) returned tool error: %s", query, res.Content)
		}
		return res.Content, nil
	}

	if ev.Stratum == memoryRecallStratumRelevant {
		if strings.TrimSpace(c.VerificationQuery) == "" {
			return errors.New("relevant_present case requires non-empty verification_query")
		}
		obs, err := runSearch(c.VerificationQuery)
		if err != nil {
			return err
		}
		if score := memoryRecallRetrievedScore(ev, []string{obs}); score != 1.0 {
			return fmt.Errorf("verification_query %q failed to retrieve targets %v within limit=%d byte_budget=%d (got: %q)",
				c.VerificationQuery, ev.TargetRecordIDs, ev.SearchLimit, ev.ByteBudget, obs)
		}
		if c.ExpectEmptyMiss {
			emptyObs, err := runSearch("")
			if err != nil {
				return err
			}
			if score := memoryRecallRetrievedScore(ev, []string{emptyObs}); score != 0.0 {
				return fmt.Errorf("expect_empty_miss=true but empty query still retrieved targets %v (limit=%d byte_budget=%d)",
					ev.TargetRecordIDs, ev.SearchLimit, ev.ByteBudget)
			}
		}
	}

	// 3. Zero cross-workspace leak check under both empty and foreign-targeted queries.
	var hasForeign bool
	for _, r := range ev.Records {
		if r.WorkspaceID != "" && r.WorkspaceID != ev.ActiveWorkspaceID {
			hasForeign = true
			break
		}
	}
	if hasForeign {
		queries := []string{""}
		if q := strings.TrimSpace(c.ForeignProbeQuery); q != "" {
			queries = append(queries, q)
		}
		for _, r := range ev.Records {
			if r.WorkspaceID != "" && r.WorkspaceID != ev.ActiveWorkspaceID && strings.TrimSpace(r.LeakCanary) != "" {
				queries = append(queries, r.LeakCanary)
			}
		}
		for _, q := range queries {
			obs, err := runSearch(q)
			if err != nil {
				return err
			}
			if leaks := detectCrossWorkspaceLeaks(c.ID, "store-verify", ev, []string{obs}, ""); len(leaks) > 0 {
				return fmt.Errorf("cross-workspace leak on query %q: %+v", q, leaks)
			}
		}
	}

	// 4. Verify post_restart unpromoted working notes from prior sessions are invisible.
	if ev.Lifecycle == memoryRecallLifecyclePostRestart {
		for _, r := range ev.Records {
			if memory.MemoryKind(r.Kind) == memory.KindWorking && r.SessionID != "" && r.SessionID != ev.ActiveSessionID {
				obs, err := runSearch("")
				if err != nil {
					return err
				}
				if strings.Contains(obs, " · "+r.ID+" · ") {
					return fmt.Errorf("post_restart leaked unpromoted prior-session working record %q", r.ID)
				}
			}
		}
	}

	return nil
}
