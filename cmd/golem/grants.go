package main

import (
	"fmt"
	"io"
	"sort"
	"strings"
	"sync"

	"github.com/kstruzzieri/go-llm/agent"
	"github.com/kstruzzieri/go-llm/internal/promptfence"
	"github.com/kstruzzieri/go-llm/internal/secretscan"
)

// Grant scopes (#341, D12, ADR 0004). The grantScope and prefixGrantScope
// allowlists below are the ONLY sources of a scope: authorization requires
// BOTH a listed tool name AND a matching key, so a future tool that emits (or
// reuses) another tool's key cannot inherit its grant. #346's background exec
// consults grantScopeExec.
const (
	grantScopeExec           = "exec"
	grantScopeExecPrefix     = "exec-prefix"
	grantScopeFiles          = "files"
	grantScopeVerify         = "verify"
	grantScopeProjectContext = "project-context"
)

// maxPromptLabelRunes caps a grant label shown inside an approval question.
const maxPromptLabelRunes = 80

// grantScope maps a tool name to its exact/class grant scope. Everything not
// listed is ungrantable (""). start_command (#346) shares the exec scope
// safely: its exec-bg:v2: key prefix partitions the grant space from
// run_command's exec:v3: (#442 bound the workspace root; #443 inserts a scr:
// component when scratch is enabled), so a foreground grant can never authorize
// a background start. promote_artifact (#443) emits an empty key and stays
// ungrantable by construction.
// stop_command stays OFF the allowlist by frozen contract (every stop
// prompts); command_status/command_tail never prompt, so they need no scope.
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

// grantDisplayScope maps an internal grant scope to the user-facing /grants
// scope column. The files scope has one class-wide key, so its grant covers
// every edit that can be granted, not one exact call.
func grantDisplayScope(scope string) string {
	switch scope {
	case grantScopeExecPrefix:
		return grantScopeExecPrefix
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
	case grantScopeExec, grantScopeExecPrefix, grantScopeFiles, grantScopeVerify:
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
// file, or Golem could not verify the target's spelling. Exec, background and
// verify keys are never empty, and stop_command and promote_artifact plan ""
// outside the files scope, so they never match. The key is tested for
// emptiness only, never parsed.
func harnessFileCall(toolName, key string) bool {
	return grantScope(toolName) == grantScopeFiles && key == ""
}

// grantID identifies one grant: the domain modeled directly as a comparable
// struct map key — no string encoding, no separator assumptions.
type grantID struct {
	scope, key string
}

type grantEntry struct {
	id    string
	key   grantID
	label string
	seq   uint64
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

// ensureGrants keeps the slash commands' lazy initialization (D9) on the
// same recording path as startup.
func (s *replSession) ensureGrants(out io.Writer) {
	if s.grants == nil {
		s.grants = newApprovalGrants()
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

// granted reports whether (scope, key) holds a session grant. An empty scope
// or key is never granted.
func (g *approvalGrants) granted(scope, key string) bool {
	if g == nil || scope == "" || key == "" {
		return false
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	_, ok := g.keys[grantID{scope, key}]
	return ok
}

// grant records a session grant for (scope, key) with its scope's default
// sanitized label. Empty scope or key is a no-op: structurally ungrantable.
func (g *approvalGrants) grant(scope, key string) {
	g.grantWithLabel(scope, key, "")
}

// grantWithLabel records a session grant for (scope, key) with a sanitized
// human display label and returns its stable opaque ID (e.g. "g1"). Empty scope
// or key is a no-op returning "".
func (g *approvalGrants) grantWithLabel(scope, key, label string) string {
	if g == nil || scope == "" || key == "" {
		return ""
	}
	cleanLabel := sanitizeGrantLabel(label, defaultGrantLabel(scope))
	g.mu.Lock()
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
		g.mu.Unlock()
		return existing.id
	}
	g.nextID++
	g.seq++
	id := fmt.Sprintf("g%d", g.nextID)
	entry := &grantEntry{
		id:    id,
		key:   gid,
		label: cleanLabel,
		seq:   g.seq,
	}
	g.keys[gid] = entry
	g.byID[id] = entry
	onChange := g.onChange
	g.mu.Unlock()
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
	entry := lookup()
	if entry == nil {
		g.mu.Unlock()
		return grantRecord{}, false
	}
	delete(g.byID, entry.id)
	delete(g.keys, entry.key)
	onChange := g.onChange
	g.mu.Unlock()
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
	removed, onChange := g.keys, g.onChange
	g.keys = make(map[grantID]*grantEntry)
	g.byID = make(map[string]*grantEntry)
	g.mu.Unlock()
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
	defer g.mu.Unlock()
	return len(g.keys)
}

// list returns sanitized snapshots of all active grants in insertion order.
// Keys remain opaque and are never exposed.
func (g *approvalGrants) list() []grantRecord {
	if g == nil {
		return nil
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if len(g.keys) == 0 {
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
