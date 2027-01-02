package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/kstruzzieri/go-llm/provider"
)

// Tool is the effect-aware unit the loop drives.
type Tool interface {
	Spec() ToolSpec
	Effect() Effect
	Invoke(ctx context.Context, args json.RawMessage) (ToolResult, error)
}

// PlanningTool is optionally implemented by tools that can pre-compute a
// per-call effect/preview BEFORE invocation so approval can gate mutation.
type PlanningTool interface {
	Plan(ctx context.Context, args json.RawMessage) (ToolPlan, error)
}

// ToolSpec is the model-facing schema; maps to provider.ToolFunction.
type ToolSpec struct {
	Name        string
	Description string
	Parameters  json.RawMessage // JSON Schema
}

// ApprovalCandidate describes an optional approval grant candidate (such as a
// bounded command-prefix grant under ADR 0004 or an exact-file grant under
// ADR 0006) emitted by a PlanningTool alongside ToolPlan.ApprovalKey. Key is
// an opaque structural identity derived only from validated structural inputs
// (never from Preview); empty Key means no candidate. Label is short
// human-facing metadata describing the bounded scope, sanitized at the
// approval boundary.
type ApprovalCandidate struct {
	Key   string
	Label string
}

// ToolPlan is the narrowed per-call effect plus an optional preview/diff.
type ToolPlan struct {
	Effect  Effect
	Preview string
	// ApprovalKey is an opaque structural identity for the planned action,
	// used by consumers to key session-scoped approval grants (#341, #346).
	// It is derived only from structural inputs (never from Preview, which
	// stays presentation-only), and empty means the action is ungrantable:
	// consumers must always prompt.
	ApprovalKey string
	// PrefixGrant is an optional bounded prefix-scoped approval candidate
	// emitted by tools that support session-only prefix grants (ADR 0004).
	// Nil (or an empty Key) means no prefix grant is eligible for this call.
	PrefixGrant *ApprovalCandidate
	// FileGrant is an optional exact-file approval candidate emitted by
	// write_file and edit_file for one verified canonical workspace-relative
	// path (ADR 0006). Nil (or an empty Key) means no exact-file grant is
	// eligible for this call.
	FileGrant *ApprovalCandidate
}

// ChildScopeDenial is native evidence of refused requests in one scoped dispatch
// task. Task is its zero-based input position; Requests excludes quiet pruning.
// Installed Go tools are trusted to produce this evidence.
type ChildScopeDenial struct {
	Task     int
	Requests int64
}

// ToolResult is the outcome fed back as a tool-role observation.
type ToolResult struct {
	Content   string
	IsError   bool
	Preview   string
	Truncated bool
	// Provenance is optional opaque structured evidence emitted by a tool.
	Provenance json.RawMessage       `json:"Provenance,omitempty"`
	Attrib     *RetrievalAttribution // set by retrieval-style tools; copied to Message.Attrib
	// Context is the optional structured payload for mixed assembly (#331).
	// Content remains the canonical fallback for legacy mode and persisted
	// transcripts; in mixed mode the set's groups replace it in the
	// model-visible anchor. Nil for ordinary tools.
	Context *ContextSet
	// RouteOutcome is set by tools that make their own model call (e.g.
	// delegate_code) so the run can record which model authored the result.
	// Nil for ordinary tools. Display-only fields (Preview) and the model-facing
	// observation (Content) are unaffected by it.
	RouteOutcome *provider.RouteOutcome
	// Origin declares this result's provenance per invocation (#436 spec D4).
	// Zero (OriginUnknown) defers to the tool's static OriginTool declaration;
	// a tool that declares neither is inspected as unknown provenance, and any
	// value outside the enum normalizes to unknown. omitempty keeps pre-#436
	// encodings byte-identical.
	Origin Origin `json:"Origin,omitempty"`
	// ChildScopeDenials is transient native evidence for parent inspection.
	// It has no wire representation and is never stored in conversation history.
	ChildScopeDenials []ChildScopeDenial `json:"-"`
}

// Effect is the static, conservative upper bound for a tool.
type Effect struct {
	Class EffectClass
	// Scope is ADVISORY ONLY: the runtime does NOT enforce path/cwd limits in
	// this version. A tool must enforce its own scope. It is metadata for
	// consumers and future mutating-tool gating.
	Scope     Scope
	Timeout   time.Duration
	OutputCap int
	Approval  ApprovalPolicy
}

// Scope bounds the paths / cwd a tool may touch. Advisory only — see Effect.Scope;
// the runtime does not enforce it.
type Scope struct {
	Paths []string
	CWD   string
}

// EffectClass is an orthogonal bitset.
type EffectClass uint8

const (
	Read EffectClass = 1 << iota
	Write
	Exec
	Network
)

// Has reports whether every bit in x is set on c.
func (c EffectClass) Has(x EffectClass) bool { return c&x != 0 }

// IsMutating reports whether the class includes Write or Exec.
func (c EffectClass) IsMutating() bool { return c.Has(Write) || c.Has(Exec) }

// ApprovalPolicy decides whether a call needs consumer approval.
type ApprovalPolicy uint8

const (
	// ApprovalDefault is the safe zero value: mutating tools require approval,
	// read-only tools do not.
	ApprovalDefault ApprovalPolicy = iota
	// ApprovalNever explicitly bypasses approval.
	ApprovalNever
	ApprovalOnWrite
	ApprovalAlways
)

// Approver gates a tool call before invocation.
type Approver interface {
	Approve(ctx context.Context, call provider.ToolCall, preview string) (bool, error)
}

// ApprovalDecision is the structured outcome of a keyed approval (#341).
// A struct, not a bool, so #346's background-exec consumers can extend the
// outcome without breaking KeyedApprover again.
type ApprovalDecision struct {
	// Approved reports whether the call may run.
	Approved bool
	// ViaGrant is true when the approval decision came from a pre-existing
	// session grant and no prompt was shown. Dispatch records it as
	// AutoApproved on the run record and the tool-result event.
	ViaGrant bool
	// ViaMode names the Permission Mode (e.g. "edit", "auto") that
	// auto-approved this call without a prompt or session grant (ADR 0003).
	// Empty for prompted, grant, headless, or denied decisions. Distinct from
	// ViaGrant: mode auto-approvals always keep ViaGrant false.
	ViaMode string
}

// KeyedApprover is optionally implemented by an Approver that understands
// structural approval keys (#341). When implemented, the runtime calls
// ApproveKeyed with the plan's ApprovalKey — "" when the tool is not a
// PlanningTool or emitted no key — instead of Approve.
type KeyedApprover interface {
	ApproveKeyed(ctx context.Context, call provider.ToolCall, preview, approvalKey string) (ApprovalDecision, error)
}

// PrefixApprover is optionally implemented by an Approver that understands
// optional prefix-scoped approval candidates alongside the exact structural
// ApprovalKey and cumulative RiskReport (ADR 0004). Dispatch prefers it over
// RiskApprover, KeyedApprover, and Approver. prefixGrant is nil when the tool
// emitted no prefix candidate (or an empty Key or empty ApprovalKey); its
// Label is sanitized via SanitizePreview before delivery while Key passes
// through byte-identical.
type PrefixApprover interface {
	ApproveWithPrefix(ctx context.Context, call provider.ToolCall, preview, approvalKey string, prefixGrant *ApprovalCandidate, risk RiskReport) (ApprovalDecision, error)
}

// FileApprover is optionally implemented by an Approver that understands
// optional exact-file approval candidates alongside the structural ApprovalKey
// and cumulative RiskReport (ADR 0006). When a plan carries a non-empty
// ApprovalKey and a non-nil FileGrant with a non-empty Key (or when
// PrefixApprover is not implemented), dispatch delivers fileGrant with Label
// sanitized via SanitizePreview while Key passes through byte-identical. An
// empty ApprovalKey suppresses both PrefixGrant and FileGrant at dispatch.
type FileApprover interface {
	ApproveWithFile(ctx context.Context, call provider.ToolCall, preview, approvalKey string, fileGrant *ApprovalCandidate, risk RiskReport) (ApprovalDecision, error)
}

func needsApproval(p ApprovalPolicy, c EffectClass) bool {
	switch p {
	case ApprovalAlways:
		return true
	case ApprovalNever:
		return false
	case ApprovalOnWrite:
		return c.IsMutating()
	default:
		return c.IsMutating()
	}
}

// normalizeEffect fills zero values with safe defaults. A zero timeout/cap
// must never mean "cancel immediately" / "return nothing".
func normalizeEffect(e Effect) Effect {
	if e.Timeout <= 0 {
		e.Timeout = defaultToolTimeout
	}
	if e.OutputCap <= 0 {
		e.OutputCap = defaultOutputCap
	}
	return e
}

// toolRegistry indexes tools by name and converts specs to provider.Tool.
type toolRegistry struct {
	byName map[string]Tool
	order  []string
}

func newToolRegistry(tools []Tool) (*toolRegistry, error) {
	r := &toolRegistry{byName: make(map[string]Tool, len(tools))}
	for i, t := range tools {
		if t == nil {
			return nil, fmt.Errorf("agent: nil tool at index %d", i)
		}
		name := t.Spec().Name
		if name == "" {
			return nil, fmt.Errorf("agent: tool with empty name")
		}
		if _, dup := r.byName[name]; dup {
			return nil, fmt.Errorf("agent: duplicate tool name %q", name)
		}
		r.byName[name] = t
		r.order = append(r.order, name)
	}
	return r, nil
}

func (r *toolRegistry) lookup(name string) (Tool, bool) {
	t, ok := r.byName[name]
	return t, ok
}

func (r *toolRegistry) providerSpecs() []provider.Tool {
	specs := make([]provider.Tool, 0, len(r.order))
	for _, name := range r.order {
		s := r.byName[name].Spec()
		specs = append(specs, provider.Tool{
			Type: "function",
			Function: provider.ToolFunction{
				Name:        s.Name,
				Description: s.Description,
				Parameters:  s.Parameters,
			},
		})
	}
	return specs
}
