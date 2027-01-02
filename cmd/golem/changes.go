package main

import (
	"context"
	"fmt"
	"io"
	"sort"
	"sync"
	"time"

	agenttools "github.com/kstruzzieri/go-llm/agent/tools"
)

// sessionMutation tracks one committed forward or inverse workspace mutation in
// the active session alongside its post-write verification status (ADR 0005).
type sessionMutation struct {
	mutationID   string
	path         string
	approvalMode string
	verifyStatus agenttools.VerifyOutcome
	undoOf       string
	undone       bool
	at           time.Time
}

// sessionChangeTracker records session mutations and post-write verify_command
// outcomes in memory so /changes can group files by approval mode and surface
// blanket-approved changes with no subsequent passing verification.
type sessionChangeTracker struct {
	mu      sync.Mutex
	records []sessionMutation
}

func newSessionChangeTracker() *sessionChangeTracker {
	return &sessionChangeTracker{}
}

func (t *sessionChangeTracker) recordMutation(mutationID, path, approvalMode, undoOf string, at time.Time) {
	if t == nil || path == "" {
		return
	}
	if approvalMode == "" {
		approvalMode = "unknown"
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if undoOf != "" {
		for i := range t.records {
			if t.records[i].mutationID == undoOf {
				t.records[i].undone = true
			}
		}
	}
	t.records = append(t.records, sessionMutation{
		mutationID:   mutationID,
		path:         path,
		approvalMode: approvalMode,
		verifyStatus: agenttools.VerifyOutcomeNotRun,
		undoOf:       undoOf,
		at:           at,
	})
}

func (t *sessionChangeTracker) recordVerify(outcome agenttools.VerifyOutcome) {
	if t == nil {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	for i := range t.records {
		r := &t.records[i]
		if r.undone || r.undoOf != "" {
			continue
		}
		switch outcome {
		case agenttools.VerifyOutcomePassed:
			r.verifyStatus = agenttools.VerifyOutcomePassed
		case agenttools.VerifyOutcomeFailed:
			if r.verifyStatus != agenttools.VerifyOutcomePassed {
				r.verifyStatus = agenttools.VerifyOutcomeFailed
			}
		case agenttools.VerifyOutcomeNotRun:
			if r.verifyStatus == "" {
				r.verifyStatus = agenttools.VerifyOutcomeNotRun
			}
		}
	}
}

func (t *sessionChangeTracker) reset() {
	if t == nil {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	t.records = nil
}

func (t *sessionChangeTracker) snapshot() []sessionMutation {
	if t == nil {
		return nil
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	out := make([]sessionMutation, len(t.records))
	copy(out, t.records)
	return out
}

// changeModeOrder defines the deterministic display order of approval-mode
// groups in /changes.
var changeModeOrder = []string{
	agenttools.ApprovalModePrompt,
	agenttools.ApprovalModePromoteArtifact,
	agenttools.ApprovalModeGrantFile,
	agenttools.ApprovalModeGrantAllEdits,
	agenttools.ApprovalModeModeEdit,
	agenttools.ApprovalModeModeAuto,
	agenttools.ApprovalModeHeadlessAllowTool,
	agenttools.ApprovalModeUndo,
	"unknown",
}

type pathChangeSummary struct {
	path         string
	approvalMode string
	verifyStatus agenttools.VerifyOutcome
}

// handleChanges implements /changes (ADR 0005, ADR 0006): prints session-changed
// files grouped by approval mode with post-write verification status, followed
// separately by unverified file-grant-approved changes and unverified
// blanket-approved changes with no subsequent passing verification.
func handleChanges(_ context.Context, out io.Writer, sess *replSession, fields []string) {
	if len(fields) != 1 {
		_, _ = fmt.Fprintln(out, "usage: /changes")
		return
	}
	records := sess.changeTracker().snapshot()
	if len(records) == 0 {
		_, _ = fmt.Fprintln(out, "no changes recorded in this session")
		_, _ = fmt.Fprintln(out, "unverified file-grant-approved changes: none (no file-grant-approved changes in this session)")
		_, _ = fmt.Fprintln(out, "unverified blanket-approved changes: none (no blanket-approved changes in this session)")
		return
	}

	// Build latest active change per path for grouped display, and track any
	// active (not undone) file-grant-approved or blanket-approved mutations
	// lacking a passing verify separately (ADR 0006 §4c).
	latestByPath := make(map[string]pathChangeSummary)
	anyFileGrant := false
	unverifiedFileGrant := make(map[string]pathChangeSummary)
	anyBlanket := false
	unverifiedBlanket := make(map[string]pathChangeSummary)

	for _, r := range records {
		mode := r.approvalMode
		if !agenttools.ValidMutationApprovalModeV2(mode) {
			mode = "unknown"
		}
		if r.undoOf != "" {
			latestByPath[r.path] = pathChangeSummary{
				path:         r.path,
				approvalMode: agenttools.ApprovalModeUndo,
				verifyStatus: r.verifyStatus,
			}
			continue
		}
		if r.undone {
			continue
		}
		latestByPath[r.path] = pathChangeSummary{
			path:         r.path,
			approvalMode: mode,
			verifyStatus: r.verifyStatus,
		}
		if mode == agenttools.ApprovalModeGrantFile {
			anyFileGrant = true
			if r.verifyStatus != agenttools.VerifyOutcomePassed {
				unverifiedFileGrant[r.path] = pathChangeSummary{
					path:         r.path,
					approvalMode: mode,
					verifyStatus: r.verifyStatus,
				}
			}
		} else if agenttools.IsBlanketApprovalMode(mode) {
			anyBlanket = true
			if r.verifyStatus != agenttools.VerifyOutcomePassed {
				unverifiedBlanket[r.path] = pathChangeSummary{
					path:         r.path,
					approvalMode: mode,
					verifyStatus: r.verifyStatus,
				}
			}
		}
	}

	grouped := make(map[string][]pathChangeSummary)
	for _, s := range latestByPath {
		grouped[s.approvalMode] = append(grouped[s.approvalMode], s)
	}
	for mode := range grouped {
		sort.Slice(grouped[mode], func(i, j int) bool {
			return grouped[mode][i].path < grouped[mode][j].path
		})
	}

	_, _ = fmt.Fprintln(out, "session changes by approval mode:")
	for _, mode := range changeModeOrder {
		items := grouped[mode]
		if len(items) == 0 {
			continue
		}
		_, _ = fmt.Fprintf(out, "  %s (%d):\n", agenttools.RenderMutationApprovalMode(mode), len(items))
		for _, item := range items {
			status := item.verifyStatus
			if status == "" {
				status = agenttools.VerifyOutcomeNotRun
			}
			if mode == agenttools.ApprovalModeUndo {
				_, _ = fmt.Fprintf(out, "    %s\n", undoPathText(item.path))
			} else {
				_, _ = fmt.Fprintf(out, "    %s  verify: %s\n", undoPathText(item.path), status)
			}
		}
	}

	writeUnverifiedSummary(out, "file-grant-approved", anyFileGrant, unverifiedFileGrant)
	writeUnverifiedSummary(out, "blanket-approved", anyBlanket, unverifiedBlanket)
}

func writeUnverifiedSummary(out io.Writer, kind string, anyInSession bool, unverified map[string]pathChangeSummary) {
	if !anyInSession {
		_, _ = fmt.Fprintf(out, "unverified %s changes: none (no %s changes in this session)\n", kind, kind)
		return
	}
	if len(unverified) == 0 {
		_, _ = fmt.Fprintf(out, "unverified %s changes: none (all %s changes passed post-write verification)\n", kind, kind)
		return
	}
	shortList := make([]pathChangeSummary, 0, len(unverified))
	for _, item := range unverified {
		shortList = append(shortList, item)
	}
	sort.Slice(shortList, func(i, j int) bool {
		return shortList[i].path < shortList[j].path
	})
	_, _ = fmt.Fprintf(out, "unverified %s changes (%d):\n", kind, len(shortList))
	for _, item := range shortList {
		status := item.verifyStatus
		if status == "" {
			status = agenttools.VerifyOutcomeNotRun
		}
		_, _ = fmt.Fprintf(out, "  %s  %s  verify: %s\n",
			undoPathText(item.path),
			agenttools.RenderMutationApprovalMode(item.approvalMode),
			status)
	}
}
