package main

import (
	"context"
	"fmt"
	"io"
	"sort"
	"strings"
	"sync"

	"github.com/kstruzzieri/go-llm/agent"
	agenttools "github.com/kstruzzieri/go-llm/agent/tools"
	"github.com/kstruzzieri/go-llm/internal/promptfence"
	"github.com/kstruzzieri/go-llm/internal/secretscan"
)

// Grant scopes (#341, D12, ADR 0004, ADR 0006). The grantScope,
// prefixGrantScope, and fileGrantScope allowlists below are the ONLY sources
// of a scope: authorization requires BOTH a listed tool name AND a matching
// key, so a future tool that emits (or reuses) another tool's key cannot
// inherit its grant. #346's background exec consults grantScopeExec.
const (
	grantScopeExec           = "exec"
	grantScopeExecPrefix     = "exec-prefix"
	grantScopeFile           = "file"
	grantScopeFiles          = "files"
	grantScopeVerify         = "verify"
	grantScopeProjectContext = "project-context"
)

// maxPromptLabelRunes caps a grant label shown inside an approval question.
const maxPromptLabelRunes = 80

// grantScope maps a tool name to its exact/class grant scope. Everything not
// listed is ungrantable (""). start_command (#346) shares the exec scope
// safely: its exec-bg:v3: key prefix partitions the grant space from
// run_command's exec:v4: (#442 bound the workspace root; #443 inserts a scr:
// component when scratch is enabled; ADR 0006 binds executable identity and
// content digest), so a foreground grant can never authorize a background
// start. promote_artifact (#443) emits an empty key and stays ungrantable by
// construction.
// stop_command stays OFF the allowlist by frozen contract (every stop
// prompts); command_status/command_tail never prompt, so they need no scope.
// verify_command keeps grantScopeVerify only to classify the call (such as the
// host-command notice in replApprover) and stays separate from exec; ADR 0006
// §1c stops offering or storing reusable verify grants.
func grantScope(toolName string) string {
	switch toolName {
	case "run_command", "start_command":
		return grantScopeExec
	case "write_file", "edit_file":
		return grantScopeFiles
	case verifyToolName:
		// #347's post-write verification gets its OWN scope, never exec.
		// Verification is approved on the strength of -allow-write alone, so
		// sharing the exec scope would let one approval authorize the other
		// direction: a verify grant must never run the model's commands, and
		// an exec grant must never run the workspace's verifier.
		return grantScopeVerify
	}
	return ""
}

// prefixGrantScope maps a tool name to its command-prefix grant scope
// (ADR 0004). Only foreground run_command is eligible; start_command,
// stop_command, verify_command, promote_artifact, write/edit, and mcp__*
// always return "" and can never consult or create a prefix grant.
func prefixGrantScope(toolName string) string {
	if toolName == "run_command" {
		return grantScopeExecPrefix
	}
	return ""
}

// fileGrantScope maps a tool name to its exact-file grant scope (ADR 0006).
// Only write_file and edit_file are eligible; promote_artifact, run_command,
// start_command, stop_command, verify_command, and mcp__* always return ""
// and can never consult or create an exact-file grant.
func fileGrantScope(toolName string) string {
	switch toolName {
	case "write_file", "edit_file":
		return grantScopeFile
	}
	return ""
}

// grantDisplayScope maps an internal grant scope to the user-facing /grants
// scope column. The files scope has one class-wide key, so its grant covers
// every edit that can be granted, not one exact call; the file scope covers
// one verified canonical workspace-relative path.
func grantDisplayScope(scope string) string {
	switch scope {
	case grantScopeExecPrefix:
		return grantScopeExecPrefix
	case grantScopeFile:
		return "file"
	case grantScopeFiles:
		return "all-edits"
	default:
		return "exact"
	}
}

// grantSuspendedByStrict reports whether -strict-approval suspends a held
// grant in scope once the active conversation is exposed. Tool and post-write
// verifier grants route through strictApprover.ApproveFresh and are never
// consulted while exposed; project-context snapshot trust is not a tool
// approval grant and remains active until explicitly revoked or changed.
func grantSuspendedByStrict(scope string) bool {
	switch scope {
	case grantScopeExec, grantScopeExecPrefix, grantScopeFile, grantScopeFiles, grantScopeVerify:
		return true
	default:
		return false
	}
}

// grantStrictState renders the per-grant state column in /grants under
// -strict-approval. Reason must already be bounded and single-line (from
// exposureSource); any recognized credential span is redacted here before
// display.
func grantStrictState(scope string, suspended bool, reason string) string {
	if !suspended || !grantSuspendedByStrict(scope) {
		return "active"
	}
	if hits := secretscan.Scan(reason); len(hits) > 0 {
		reason = secretscan.Redact(reason, hits)
	}
	if reason == "" {
		return "suspended"
	}
	return "suspended (" + reason + ")"
}

func defaultGrantLabel(scope string) string {
	switch scope {
	case grantScopeExec:
		return "command"
	case grantScopeExecPrefix:
		return "command prefix"
	case grantScopeFile:
		return "workspace file"
	case grantScopeFiles:
		return "workspace edits"
	case grantScopeVerify:
		return "verification command"
	case grantScopeProjectContext:
		return "project context"
	default:
		return "session grant"
	}
}

// sanitizeGrantLabel produces one control-safe line with recognized secrets
// redacted, for /grants listings and prompt legends. It scans and redacts both
// before and after its own SanitizePreview pass. It never cuts the label: two
// grants may differ only at the end, and the listing is how a user picks one
// to revoke.
func sanitizeGrantLabel(label, fallback string) string {
	raw := promptfence.FlattenLine(strings.TrimSpace(label))
	if raw == "" {
		raw = promptfence.FlattenLine(strings.TrimSpace(fallback))
	}
	if hits := secretscan.Scan(raw); len(hits) > 0 {
		raw = secretscan.Redact(raw, hits)
	}
	cleaned := agent.SanitizePreview(raw)
	if hits := secretscan.Scan(cleaned); len(hits) > 0 {
		cleaned = secretscan.Redact(cleaned, hits)
	}
	cleaned = strings.TrimSpace(cleaned)
	if cleaned == "" {
		return "session grant"
	}
	return cleaned
}

// shortGrantLabel cuts a sanitized label to fit inside an approval question.
func shortGrantLabel(label string) string {
	runes := []rune(label)
	if len(runes) > maxPromptLabelRunes {
		return string(runes[:maxPromptLabelRunes-3]) + "..."
	}
	return label
}

// harnessFileCall reports whether a file-tool call planned with the empty
// key, which write_file and edit_file emit when the tool demanded a human
// (#725): either the target is an agent instruction or harness configuration
// file, or Golem could not verify the target's spelling. Exec, background, and
// verify calls may also plan "" when their executable cannot be measured
// (ADR 0006 §1a), and stop_command and promote_artifact plan "" outside the
// files scope; this predicate stays strictly limited to grantScopeFiles so
// non-file tools never print a harness-file notice. The key is tested for
// emptiness only, never parsed.
func harnessFileCall(toolName, key string) bool {
	return grantScope(toolName) == grantScopeFiles && key == ""
}

// unmeasuredExecCall reports whether a run_command, start_command, or
// verify_command call planned with the empty key because its executable could
// not be measured (ADR 0006 §1a). The key is tested for emptiness only, never
// parsed.
func unmeasuredExecCall(toolName, key string) bool {
	scope := grantScope(toolName)
	return (scope == grantScopeExec || scope == grantScopeVerify) && key == ""
}

// grantID identifies one grant: the domain modeled directly as a comparable
// struct map key — no string encoding, no separator assumptions.
type grantID struct {
	scope, key string
}

type grantEntry struct {
	id       string
	key      grantID
	label    string
	seq      uint64
	gen      uint64
	genBound bool
}

// grantRecord is an immutable, sanitized display snapshot of one active session
// grant returned by approvalGrants.list and approvalGrants.revokeByID.
type grantRecord struct {
	id    string
	scope string
	label string
}

// approvalGrants is the session-scoped approval-grant store (#341, ADR 0004):
// the (scope, opaque structural key) pairs the user has approved for the rest
// of the active session. In-memory only, by contract: grants die with the
// session (cleared unconditionally on /new and /clear, on successful /resume,
// and via /grants clear) and with the process; they are never written to
// SQLite, history, or config.
//
// This store plus agent.KeyedApprover / agent.PrefixApprover IS the grant
// contract #346 (background exec) and ADR 0004 (prefix grants) reuse: consult
// granted(scope, key) before prompting, add with grant(scope, key) or
// grantWithLabel(scope, key, label), and treat an empty scope or key as
// permanently ungrantable. The mutex exists for #346's concurrent consumers;
// today's approval path is serial (dispatch prepare phase), so contention is
// zero.
//
// Every method is nil-receiver safe (D9): a nil store means "grants disabled"
// — the mode the Agentflow author's plan-lock approver runs in — so callers
// never need nil guards. (The /auto-edits and /grants commands lazily
// initialize the store instead, so a toggle never reports state it did not
// save.)
//
// #346 pointer discipline: capture sess.grants ONCE when spawning a background
// consumer and hold that pointer. The slash-command lazy init reassigns
// sess.grants only when it is nil, which the main.go construction makes
// unreachable in production — but a captured pointer is immune either way.
type approvalGrants struct {
	mu     sync.Mutex
	keys   map[grantID]*grantEntry
	byID   map[string]*grantEntry
	nextID uint64
	seq    uint64
	// gen is the session's optional WorkspaceGeneration counter (ADR 0006 §1b).
	// Exact exec grants record the generation at approval and are pruned
	// whenever gen advances; exec-prefix and files grants survive advances.
	gen *agenttools.WorkspaceGeneration
	// Only actual mutations notify, after unlocking. Neither approval keys
	// nor display labels belong in the signed decision ledger.
	onChange func(action, id, scope string)
}

func newApprovalGrants() *approvalGrants {
	return &approvalGrants{
		keys: make(map[grantID]*grantEntry),
		byID: make(map[string]*grantEntry),
	}
}

// bindGeneration connects g to the session's WorkspaceGeneration counter
// (ADR 0006 §1b) so exact exec grants are bound to the generation at approval
// and immediately pruned whenever a tracked write or session reset advances it.
// Safe on a nil receiver or nil gen.
func (g *approvalGrants) bindGeneration(gen *agenttools.WorkspaceGeneration) {
	if g == nil {
		return
	}
	g.mu.Lock()
	g.gen = gen
	g.mu.Unlock()
	if gen != nil {
		gen.SetOnAdvance(func(uint64) {
			g.pruneStaleExec()
		})
	}
}

// captureGeneration returns the generation for an exec approval decision:
// first the exact generation recorded by Plan for ctx's dispatch call scope,
// falling back to the counter's current generation when no dispatch scope is
// active (e.g. direct approver calls in tests).
func (g *approvalGrants) captureGeneration(ctx context.Context) (uint64, bool) {
	if g == nil {
		return 0, false
	}
	g.mu.Lock()
	gen := g.gen
	g.mu.Unlock()
	if gen == nil {
		return 0, false
	}
	if planGen, ok := gen.CallGeneration(ctx); ok {
		return planGen, true
	}
	return gen.Current(), true
}

// pruneStaleExec removes every generation-bound grant whose recorded
// generation is no longer current and notifies onChange outside g.mu.
func (g *approvalGrants) pruneStaleExec() {
	if g == nil {
		return
	}
	g.mu.Lock()
	removed, onChange := g.pruneStaleExecLocked()
	g.mu.Unlock()
	notifyPrunedGrants(onChange, removed)
}

// pruneStaleExecLocked removes stale generation-bound entries while g.mu is
// held. Callers must unlock g.mu before invoking notifyPrunedGrants.
func (g *approvalGrants) pruneStaleExecLocked() ([]*grantEntry, func(action, id, scope string)) {
	if g.gen == nil || len(g.keys) == 0 {
		return nil, nil
	}
	cur := g.gen.Current()
	var removed []*grantEntry
	for gid, entry := range g.keys {
		if entry.genBound && entry.gen != cur {
			delete(g.keys, gid)
			delete(g.byID, entry.id)
			removed = append(removed, entry)
		}
	}
	if len(removed) == 0 {
		return nil, nil
	}
	sort.Slice(removed, func(i, j int) bool {
		return removed[i].seq < removed[j].seq
	})
	return removed, g.onChange
}

func notifyPrunedGrants(onChange func(action, id, scope string), removed []*grantEntry) {
	if onChange == nil {
		return
	}
	for _, entry := range removed {
		onChange("revoked", entry.id, entry.key.scope)
	}
}

// ensureGrants keeps the slash commands' lazy initialization (D9) on the
// same recording path as startup.
func (s *replSession) ensureGrants(out io.Writer) {
	if s.grants == nil {
		s.grants = newApprovalGrants()
		s.grants.bindGeneration(s.generation)
		s.bindDecisionGrants(out)
	}
}

// bindDecisionGrants retains the host's output for recording errors even
// when project-context refresh deliberately suppresses its own output.
func (s *replSession) bindDecisionGrants(out io.Writer) {
	if !s.decisionLedgerActive() || s.grants == nil {
		return
	}
	g := s.grants
	g.mu.Lock()
	defer g.mu.Unlock()
	g.onChange = func(action, id, scope string) {
		s.recordDecisionGrantChanged(out, action, id, scope)
	}
}

// granted reports whether (scope, key) holds a fresh session grant. An empty
// scope or key, and grantScopeVerify (ADR 0006 §1c), are never granted.
func (g *approvalGrants) granted(scope, key string) bool {
	return g.grantedAt(context.Background(), scope, key)
}

// grantedAt reports whether (scope, key) holds a fresh session grant for ctx.
// For grantScopeExec when a WorkspaceGeneration is bound, the grant must match
// the current generation, and if Plan recorded a generation for ctx's call
// scope it must still be current too (ADR 0006 §1b).
func (g *approvalGrants) grantedAt(ctx context.Context, scope, key string) bool {
	if g == nil || scope == "" || key == "" || scope == grantScopeVerify {
		return false
	}
	g.mu.Lock()
	removed, onChange := g.pruneStaleExecLocked()
	var ok bool
	if entry, exists := g.keys[grantID{scope, key}]; exists {
		ok = true
		if scope == grantScopeExec && g.gen != nil {
			cur := g.gen.Current()
			if entry.genBound && entry.gen != cur {
				ok = false
			} else if planGen, hasPlan := g.gen.CallGeneration(ctx); hasPlan && planGen != cur {
				ok = false
			}
		}
	}
	g.mu.Unlock()
	notifyPrunedGrants(onChange, removed)
	return ok
}

// grant records a session grant for (scope, key) with its scope's default
// sanitized label. Empty scope or key, and grantScopeVerify, are no-ops.
func (g *approvalGrants) grant(scope, key string) {
	g.grantWithLabel(scope, key, "")
}

// grantWithLabel records a session grant for (scope, key) with a sanitized
// human display label and returns its stable opaque ID (e.g. "g1"). Empty scope
// or key, and grantScopeVerify (ADR 0006 §1c), are no-ops returning "".
func (g *approvalGrants) grantWithLabel(scope, key, label string) string {
	return g.grantWithLabelAt(scope, key, label, 0, false)
}

// grantWithLabelAt records a session grant for (scope, key), binding exact
// exec grants to the current WorkspaceGeneration and refusing to store a grant
// if hasExpected is true and the generation advanced since expectedGen
// (ADR 0006 §1b).
func (g *approvalGrants) grantWithLabelAt(scope, key, label string, expectedGen uint64, hasExpected bool) string {
	if g == nil || scope == "" || key == "" || scope == grantScopeVerify {
		return ""
	}
	cleanLabel := sanitizeGrantLabel(label, defaultGrantLabel(scope))
	g.mu.Lock()
	removed, pruneNotify := g.pruneStaleExecLocked()
	var curGen uint64
	bindGen := scope == grantScopeExec && g.gen != nil
	if bindGen {
		curGen = g.gen.Current()
		if hasExpected && expectedGen != curGen {
			g.mu.Unlock()
			notifyPrunedGrants(pruneNotify, removed)
			return ""
		}
	}
	if g.keys == nil {
		g.keys = make(map[grantID]*grantEntry)
	}
	if g.byID == nil {
		g.byID = make(map[string]*grantEntry)
	}
	gid := grantID{scope, key}
	if existing, ok := g.keys[gid]; ok {
		if strings.TrimSpace(label) != "" {
			existing.label = cleanLabel
		}
		if bindGen {
			existing.gen = curGen
			existing.genBound = true
		}
		id := existing.id
		g.mu.Unlock()
		notifyPrunedGrants(pruneNotify, removed)
		return id
	}
	g.nextID++
	g.seq++
	id := fmt.Sprintf("g%d", g.nextID)
	entry := &grantEntry{
		id:       id,
		key:      gid,
		label:    cleanLabel,
		seq:      g.seq,
		gen:      curGen,
		genBound: bindGen,
	}
	g.keys[gid] = entry
	g.byID[id] = entry
	onChange := g.onChange
	g.mu.Unlock()
	notifyPrunedGrants(pruneNotify, removed)
	if onChange != nil {
		onChange("created", id, scope)
	}
	return id
}

// revoke removes one grant by (scope, key) (used by /auto-edits off and
// project-context replacement).
func (g *approvalGrants) revoke(scope, key string) {
	g.revokeMatching(func() *grantEntry { return g.keys[grantID{scope, key}] })
}

// revokeByID removes a single active grant by its stable opaque ID (used by
// /grants revoke <id>) without affecting any other grant.
func (g *approvalGrants) revokeByID(id string) (grantRecord, bool) {
	return g.revokeMatching(func() *grantEntry { return g.byID[id] })
}

func (g *approvalGrants) revokeMatching(lookup func() *grantEntry) (grantRecord, bool) {
	if g == nil {
		return grantRecord{}, false
	}
	g.mu.Lock()
	pruned, pruneNotify := g.pruneStaleExecLocked()
	entry := lookup()
	if entry == nil {
		g.mu.Unlock()
		notifyPrunedGrants(pruneNotify, pruned)
		return grantRecord{}, false
	}
	delete(g.byID, entry.id)
	delete(g.keys, entry.key)
	onChange := g.onChange
	g.mu.Unlock()
	notifyPrunedGrants(pruneNotify, pruned)
	if onChange != nil {
		onChange("revoked", entry.id, entry.key.scope)
	}
	return grantRecord{id: entry.id, scope: entry.key.scope, label: entry.label}, true
}

// clear drops every grant (session switch/reset, /grants clear). Monotonic ID
// generation continues so a stale ID copied before clear cannot revoke a newer
// grant.
func (g *approvalGrants) clear() {
	if g == nil {
		return
	}
	g.mu.Lock()
	pruned, pruneNotify := g.pruneStaleExecLocked()
	removed, onChange := g.keys, g.onChange
	g.keys = make(map[grantID]*grantEntry)
	g.byID = make(map[string]*grantEntry)
	g.mu.Unlock()
	notifyPrunedGrants(pruneNotify, pruned)
	if onChange != nil {
		for _, entry := range orderedGrants(removed) {
			onChange("cleared", entry.id, entry.key.scope)
		}
	}
}

// count reports the number of active grants. Keys stay opaque and are never
// exposed.
func (g *approvalGrants) count() int {
	if g == nil {
		return 0
	}
	g.mu.Lock()
	removed, onChange := g.pruneStaleExecLocked()
	n := len(g.keys)
	g.mu.Unlock()
	notifyPrunedGrants(onChange, removed)
	return n
}

// countScope reports the number of active grants in scope.
func (g *approvalGrants) countScope(scope string) int {
	if g == nil || scope == "" {
		return 0
	}
	g.mu.Lock()
	removed, onChange := g.pruneStaleExecLocked()
	n := 0
	for gid := range g.keys {
		if gid.scope == scope {
			n++
		}
	}
	g.mu.Unlock()
	notifyPrunedGrants(onChange, removed)
	return n
}

// list returns sanitized snapshots of all active grants in insertion order.
// Keys remain opaque and are never exposed.
func (g *approvalGrants) list() []grantRecord {
	if g == nil {
		return nil
	}
	g.mu.Lock()
	removed, onChange := g.pruneStaleExecLocked()
	if len(g.keys) == 0 {
		g.mu.Unlock()
		notifyPrunedGrants(onChange, removed)
		return nil
	}
	entries := orderedGrants(g.keys)
	out := make([]grantRecord, len(entries))
	for i, e := range entries {
		out[i] = grantRecord{
			id:    e.id,
			scope: e.key.scope,
			label: e.label,
		}
	}
	g.mu.Unlock()
	notifyPrunedGrants(onChange, removed)
	return out
}

func orderedGrants(keys map[grantID]*grantEntry) []*grantEntry {
	entries := make([]*grantEntry, 0, len(keys))
	for _, e := range keys {
		entries = append(entries, e)
	}
	sort.Slice(entries, func(i, j int) bool {
		return entries[i].seq < entries[j].seq
	})
	return entries
}
