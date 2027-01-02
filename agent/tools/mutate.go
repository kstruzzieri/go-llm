package tools

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"strings"
	"time"

	"github.com/kstruzzieri/go-llm/agent"
)

const (
	// mutateMaxBytes is the v2 text-file ceiling. Prior content, new content, and
	// final content must each stay at or below this for write_file / edit_file.
	mutateMaxBytes = 256 * 1024
	// absentHash is the sentinel returned for a file that does not exist, distinct
	// from ContentHash of any real (including empty) content.
	absentHash = "absent"
	// diffContext is the number of unchanged lines shown around a change.
	diffContext = 3
)

// WriteClassApprovalKey is the shared structural grant key (#341) for the
// write-class tools (write_file, edit_file): one session grant — the "a"
// approval answer or golem's /auto-edits on — covers the whole class.
// Exported because cmd/golem's /auto-edits toggle must reference the same
// value. MCP tools and submit_plan never emit any key and are not covered.
// A write to an agent instruction or harness configuration file plans with
// "" instead, so no grant covers it (#725; see HarnessApprovalNotice).
const WriteClassApprovalKey = "write-class:files"

// HarnessApprovalNotice is the one-line reason a host shows when write_file or
// edit_file plans with an empty key because the tool demanded a human: its
// target is an agent instruction or harness configuration file, a file one of
// them loads, runs or links to, or Golem could not verify the target's
// spelling or what the harness files reference (#725, #784).
const HarnessApprovalNotice = "agent instruction or harness configuration file, or a file one of them loads, runs or links to; other tools load or run it, so this approval is not remembered"

// HarnessReferenceReasonPrefix opens the first line of a write_file or
// edit_file preview whose key is "" because of what harness files reference
// (#784). Approvers print a line that carries it; they never decide on it.
const HarnessReferenceReasonPrefix = "harness reference: "

// harnessKeyLost reports whether pp planned a grantable key that the target no
// longer earns or whose resolved canonical file-grant target drifted between
// Plan and Invoke (for example, after a harness change, symlink swap,
// directory swap, or case-spelling swap; ADR 0006 §3b). A call that planned
// "" is not rechecked; a human approved it.
func (w *Workspace) harnessKeyLost(ctx context.Context, pp pendingPlan) bool {
	if pp.approvalKey == "" {
		return false
	}
	key, fileGrant, _ := w.fileToolApproval(ctx, pp.path)
	if key == "" {
		return true
	}
	var currentFileGrantKey string
	if fileGrant != nil {
		currentFileGrantKey = fileGrant.Key
	}
	if pp.fileGrantKey != "" && currentFileGrantKey != pp.fileGrantKey {
		return true
	}
	return false
}

// harnessKeyLostMsg is the refusal Invoke returns when harnessKeyLost is true.
const harnessKeyLostMsg = "harness files changed or could not be checked since preview; retry"

// harnessPreview prefixes diff with the reason line when reason is not empty.
func harnessPreview(reason, diff string) string {
	if reason == "" {
		return diff
	}
	return HarnessReferenceReasonPrefix + reason + "\n" + diff
}

// ContentHash is the SHA-256 hex of b. Stable, distinct from absentHash, and reused by cmd/golem's undo journal to detect post-write changes.
func ContentHash(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// splitLines splits s on '\n', dropping the trailing empty element produced by a
// final newline so a normal text file's line count is intuitive.
func splitLines(s string) []string {
	lines := strings.Split(s, "\n")
	if n := len(lines); n > 0 && lines[n-1] == "" {
		lines = lines[:n-1]
	}
	return lines
}

// unifiedDiff renders a human-readable line diff for the approval preview ONLY.
// It is never parsed or fed back to the model. beforeExists distinguishes a
// brand-new file (all additions) from an overwrite. A non-empty before with an
// empty after renders as emptied (truncated to zero bytes).
//
// path is the raw workspace-relative path. It is quoted ONCE here, for display:
// an ordinary path stays bare; whitespace, controls, quotes and backslashes
// become a single quoted token, so names cannot forge headings or impersonate
// another escaped path. Callers and pending plans keep the raw path.
func unifiedDiff(path string, before, after []byte, beforeExists bool) string {
	display := quoteArgForPreview(path)
	var b strings.Builder
	if !beforeExists {
		fmt.Fprintf(&b, "new file: %s\n", display)
		for _, ln := range splitLines(string(after)) {
			fmt.Fprintf(&b, "+%s\n", ln)
		}
		return b.String()
	}
	if len(after) == 0 {
		fmt.Fprintf(&b, "empty file: %s\n", display)
		for _, ln := range splitLines(string(before)) {
			fmt.Fprintf(&b, "-%s\n", ln)
		}
		return b.String()
	}
	bl := splitLines(string(before))
	al := splitLines(string(after))
	p := 0
	for p < len(bl) && p < len(al) && bl[p] == al[p] {
		p++
	}
	s := 0
	for s < len(bl)-p && s < len(al)-p && bl[len(bl)-1-s] == al[len(al)-1-s] {
		s++
	}
	fmt.Fprintf(&b, "--- %s\n+++ %s\n", display, display)
	if p > 0 {
		start := p - diffContext
		if start < 0 {
			start = 0
		}
		for i := start; i < p; i++ {
			fmt.Fprintf(&b, " %s\n", bl[i])
		}
	}
	for i := p; i < len(bl)-s; i++ {
		fmt.Fprintf(&b, "-%s\n", bl[i])
	}
	for i := p; i < len(al)-s; i++ {
		fmt.Fprintf(&b, "+%s\n", al[i])
	}
	end := len(bl) - s + diffContext
	if end > len(bl) {
		end = len(bl)
	}
	for i := len(bl) - s; i < end; i++ {
		fmt.Fprintf(&b, " %s\n", bl[i])
	}
	return b.String()
}

// MutationRecord is what an applied write reports to a Journal so the consumer can
// undo it. PriorContent is the file's bytes before the write (nil if it did not
// exist); Existed says which. AfterHash is ContentHash of the written bytes, used
// by /undo to confirm the file is unchanged since golem wrote it.
type MutationRecord struct {
	Path         string
	PriorContent []byte
	Existed      bool
	AfterHash    string
	Summary      string
	At           time.Time
	// AfterMode, meaningful only when TrackedMode is true, is the exact
	// permission-bit mode (rwx only; regular-file type implied) the write
	// left on Path. Scratch promotion (#443) records it so /undo refuses to
	// delete a promoted create whose mode drifted even with identical bytes.
	// Only creates may track a mode, and only permission bits;
	// validateTrackedMode enforces this at the shared journal boundary.
	// Zero-value records keep the legacy byte-hash-only semantics.
	AfterMode   fs.FileMode
	TrackedMode bool
	// CallScope is the opaque per-call dispatch scope token populated by
	// runJournaledWrite from agent.ToolCallScope(ctx) so a PreparingJournal can
	// correlate a write with its host-side approval provenance (ADR 0005).
	CallScope string
}

// validateTrackedMode is the common pre-write validation for the optional
// tracked after-mode. It runs inside runJournaledWrite, the single funnel
// every journaled mutation (write_file, edit_file, promote_artifact) passes
// through, so no journal implementation can receive an invalid tracked mode.
func validateTrackedMode(rec MutationRecord) error {
	if !rec.TrackedMode {
		if rec.AfterMode != 0 {
			return fmt.Errorf("tools: mutation record for %q sets AfterMode without TrackedMode", rec.Path)
		}
		return nil
	}
	if rec.Existed {
		return fmt.Errorf("tools: mutation record for %q tracks a mode on a non-create", rec.Path)
	}
	if rec.AfterMode&^fs.FileMode(0o777) != 0 {
		return fmt.Errorf("tools: mutation record for %q tracks mode %v with non-permission bits", rec.Path, rec.AfterMode)
	}
	return nil
}

// Journal receives a record after each successful mutation. Defined here at the
// point of use; cmd/golem supplies the concrete implementation. A nil
// Journal is tolerated by the tools (Record is simply skipped).
type Journal interface {
	Record(MutationRecord)
}

// PreparedMutation is the open intent handle a PreparingJournal returns from
// Prepare. Exactly one of Commit or Abort must be called: Commit after the
// workspace write landed, Abort when it failed so the intent is discarded.
type PreparedMutation interface {
	Commit() error
	Abort() error
}

// PreparingJournal is an optional Journal capability for consumers that must
// persist a write-ahead intent BEFORE the workspace mutation (durable
// checkpoints, #355): a crash between the filesystem rename and a post-write
// Record would otherwise leave an applied change no journal ever saw. Plain
// Journals keep the post-write Record path unchanged.
type PreparingJournal interface {
	Journal
	Prepare(MutationRecord) (PreparedMutation, error)
}

// pendingPlan is the state a mutating tool computes in Plan and consumes in Invoke.
// agent.ToolPlan exposes only Effect+Preview, and Invoke receives only raw args,
// so the tool carries the previewed result itself, keyed by a hash of the raw args.
type pendingPlan struct {
	path         string
	priorContent []byte
	priorExists  bool
	beforeHash   string
	afterContent []byte
	afterHash    string
	summary      string
	approvalKey  string // the key Plan returned; "" means a human approved it
	fileGrantKey string // the FileGrant.Key Plan returned; "" when none
}

// mutatingBase holds the bounded per-call pending plans shared by a mutating
// tool's Plan/Invoke pairs (#822).
type mutatingBase struct {
	plans pendingPlanCache[pendingPlan]
}

func (b *mutatingBase) store(ctx context.Context, argsHash string, p pendingPlan) {
	b.plans.store(ctx, argsHash, p)
}

// consume returns and clears the pending plan only if both the call scope and
// argsHash match a live stored entry. Any mismatch returns ok=false so Invoke
// fails closed.
func (b *mutatingBase) consume(ctx context.Context, argsHash string) (pendingPlan, bool) {
	return b.plans.consume(ctx, argsHash)
}

// record forwards to the journal when one is configured.
func record(j Journal, rec MutationRecord) {
	if j != nil {
		j.Record(rec)
	}
}

// runJournaledWrite executes one approved mutation under the optional
// write-ahead protocol: Prepare (when the journal supports it) -> write ->
// Commit, calling Abort when the write fails. For a plain Journal the write
// runs first and Record follows, exactly as before. toolErr is a model-visible
// failure with the workspace unchanged (a failed Prepare or a failed write).
// internalErr is an infrastructure failure AFTER the file changed (a failed
// Commit). Note the orchestrator turns an Invoke error into a model-visible
// observation too (agent/dispatch.go invokeCall); the run actually stops
// because a PreparingJournal cancels its captured run context on commit
// failure, which dispatch treats as a hard abort. The distinct internalErr
// channel keeps the failure out of the tool-result path so a healthy-looking
// summary is never reported for a write the journal failed to commit.
func runJournaledWrite(ctx context.Context, j Journal, gen *WorkspaceGeneration, rec MutationRecord, write func() error) (toolErr, internalErr error) {
	if err := ctx.Err(); err != nil {
		return err, nil
	}
	if err := validateTrackedMode(rec); err != nil {
		return err, nil
	}
	if rec.CallScope == "" {
		rec.CallScope = agent.ToolCallScope(ctx)
	}
	var prepared PreparedMutation
	abort := func(cause error) error {
		if prepared == nil {
			return cause
		}
		if err := prepared.Abort(); err != nil {
			return errors.Join(cause, fmt.Errorf("journal abort failed: %w", err))
		}
		return cause
	}
	if pj, ok := j.(PreparingJournal); ok {
		p, err := pj.Prepare(rec)
		if err != nil {
			return fmt.Errorf("journal prepare failed: %w", err), nil
		}
		prepared = p
		if err := ctx.Err(); err != nil {
			return abort(err), nil
		}
	}
	// Preparation and validation succeeded: advance the session's workspace
	// mutation generation BEFORE the first mutating system call (ADR 0006 §1b).
	// Any subsequent write, commit, or post-install failure leaves it advanced.
	gen.Advance()
	if err := write(); err != nil {
		return abort(err), nil
	}
	if prepared == nil {
		record(j, rec)
		return nil, nil
	}
	if err := prepared.Commit(); err != nil {
		return nil, fmt.Errorf("journal commit failed after %s was written: %w", rec.Path, err)
	}
	return nil, nil
}

// NewMutatingTools builds the workspace-mutating tool set (write_file, edit_file)
// bound to ws, reporting applied changes to journal (may be nil). The consumer
// (cmd/golem) appends these to the read-only set only when writes are enabled, and
// must supply an Approver so the runtime gates each call.
func NewMutatingTools(ws *Workspace, journal Journal) []agent.Tool {
	return NewMutatingToolsWithGeneration(ws, journal, nil)
}

// NewMutatingToolsWithGeneration builds the workspace-mutating tool set
// (write_file, edit_file) bound to ws, journal, and the optional session
// WorkspaceGeneration counter (ADR 0006 §1b). A nil gen disables generation
// tracking.
func NewMutatingToolsWithGeneration(ws *Workspace, journal Journal, gen *WorkspaceGeneration) []agent.Tool {
	wf := NewWriteFile(ws, journal)
	wf.SetGeneration(gen)
	ef := NewEditFile(ws, journal)
	ef.SetGeneration(gen)
	return []agent.Tool{wf, ef}
}
