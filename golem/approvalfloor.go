package golem

import (
	"context"
	"encoding/json"
	"reflect"

	"github.com/kstruzzieri/go-llm/agent"
	agenttools "github.com/kstruzzieri/go-llm/agent/tools"
)

// libraryTool reports whether t's concrete type is one agent/tools builds. It
// is a type switch, never a name or Effect test: a caller cannot claim library
// status by naming a tool, declaring a Read effect or embedding a library tool
// (an embedding type is a different concrete type). A typed nil pointer is not
// library: it reaches no library code, so it takes the floor. Being a library
// tool is not the approval exemption; floorExempt names the four of those.
func libraryTool(t agent.Tool) bool {
	if rv := reflect.ValueOf(t); rv.Kind() == reflect.Pointer && rv.IsNil() {
		return false
	}
	switch t.(type) {
	case *agenttools.ReadFile, *agenttools.Search, *agenttools.Glob, *agenttools.List,
		*agenttools.WriteFile, *agenttools.EditFile,
		*agenttools.RunCommand, *agenttools.StartCommand, *agenttools.CommandStatus,
		*agenttools.CommandTail, *agenttools.StopCommand,
		*agenttools.PromoteArtifact, *agenttools.DelegateCode, *agenttools.Dispatch,
		*agenttools.LiveRetrieve,
		*agenttools.GitStatus, *agenttools.GitDiff, *agenttools.GitLog, *agenttools.GitShow:
		return true
	case agenttools.ScratchChanges, agenttools.Retrieve, agenttools.MemorySearch,
		agenttools.AgentMemorySearch, agenttools.AgentMemoryCreate, agenttools.AgentMemoryPromote,
		*agenttools.ScratchChanges, *agenttools.Retrieve, *agenttools.MemorySearch,
		*agenttools.AgentMemorySearch, *agenttools.AgentMemoryCreate, *agenttools.AgentMemoryPromote:
		return true
	}
	return false
}

// needsApproval mirrors the loop's own gate (agent.needsApproval, unexported):
// Always gates, Never does not, and every other policy gates exactly the
// mutating classes.
func needsApproval(p agent.ApprovalPolicy, c agent.EffectClass) bool {
	switch p {
	case agent.ApprovalAlways:
		return true
	case agent.ApprovalNever:
		return false
	default:
		return c.IsMutating()
	}
}

// floorEffect is the Trusted approval floor for a tool that is not floorExempt
// (#387, spec 3.3). A plain Read effect is unchanged. Anything else that the
// loop would let run without approval, including a Write or Exec that asks for
// ApprovalNever and a Network effect, is forced to ApprovalAlways. A stronger
// existing approval is kept, and every other Effect field is preserved.
func floorEffect(e agent.Effect) agent.Effect {
	if e.Class == agent.Read {
		return e
	}
	if !needsApproval(e.Approval, e.Class) {
		e.Approval = agent.ApprovalAlways
	}
	return e
}

// floorTool publishes an opaque tool with its static Effect floored. It
// forwards Spec and Invoke untouched, and Origin as the wrapped tool declares
// it: embedding does not promote Origin, and a wrapper must never upgrade
// trust, so an undeclared tool stays OriginUnknown (#514).
type floorTool struct{ inner agent.Tool }

func (f floorTool) Spec() agent.ToolSpec { return f.inner.Spec() }

func (f floorTool) Effect() agent.Effect { return floorEffect(f.inner.Effect()) }

func (f floorTool) Invoke(ctx context.Context, args json.RawMessage) (agent.ToolResult, error) {
	return f.inner.Invoke(ctx, args)
}

func (f floorTool) Origin() agent.Origin {
	if ot, ok := f.inner.(agent.OriginTool); ok {
		return ot.Origin()
	}
	return agent.OriginUnknown
}

// floorPlanningTool is floorTool for a PlanningTool. The loop replaces the
// static Effect with the plan's, so the floor must cover Plan as well, or a
// planning tool could request ApprovalNever per call.
type floorPlanningTool struct{ floorTool }

func (f floorPlanningTool) Plan(ctx context.Context, args json.RawMessage) (agent.ToolPlan, error) {
	plan, err := f.inner.(agent.PlanningTool).Plan(ctx, args)
	plan.Effect = floorEffect(plan.Effect)
	// Prefix-scoped command approval candidates (ADR 0004) are restricted by
	// concrete type to library *agenttools.RunCommand so opaque caller tools
	// cannot emit prefix grants through the approval floor.
	if _, ok := f.inner.(*agenttools.RunCommand); !ok {
		plan.PrefixGrant = nil
	}
	// Exact-file approval candidates (ADR 0006) are restricted by concrete type
	// to library *agenttools.WriteFile and *agenttools.EditFile so opaque
	// caller tools and promote_artifact cannot emit file grants through the
	// approval floor.
	switch f.inner.(type) {
	case *agenttools.WriteFile, *agenttools.EditFile:
	default:
		plan.FileGrant = nil
	}
	return plan, err
}

// unfloored returns tools with every floor wrapper replaced by the tool it
// wraps, so a concrete-type check sees the caller's own tool.
func unfloored(tools []agent.Tool) []agent.Tool {
	raw := make([]agent.Tool, len(tools))
	for i, tool := range tools {
		switch f := tool.(type) {
		case floorTool:
			raw[i] = f.inner
		case floorPlanningTool:
			raw[i] = f.inner
		default:
			raw[i] = tool
		}
	}
	return raw
}

// floorExempt reports whether t is one of the four library types that spec 3.3
// exempts from the floor and lets keep its own ApprovalNever: the two
// agent-memory writes (over the real store they write only the memory DB, D-P1
// option A) and delegate_code and dispatch (their Network effect is
// model-provider traffic under the destination policy). The exemption trusts
// the store, caller and hooks the host injected into them: the floor guards
// against self-declared ApprovalNever, not against host code. It is not "any
// library tool": every other library tool goes through the floor, which leaves
// it unchanged only because it already gates or is plain Read. A typed nil
// pointer is not exempt.
func floorExempt(t agent.Tool) bool {
	if !libraryTool(t) {
		return false
	}
	switch t.(type) {
	case agenttools.AgentMemoryCreate, *agenttools.AgentMemoryCreate,
		agenttools.AgentMemoryPromote, *agenttools.AgentMemoryPromote,
		*agenttools.DelegateCode, *agenttools.Dispatch:
		return true
	}
	return false
}

// floorWrap returns t unchanged when it is one of the four spec-exempt library
// types and otherwise a floor wrapper that is a PlanningTool exactly when t is.
// Those two optional interfaces (PlanningTool, OriginTool) are the only ones the
// loop consults; TestFloorForwardsEveryOptionalToolInterface fails if package
// agent starts asserting a Tool to any other type.
func floorWrap(t agent.Tool) agent.Tool {
	if floorExempt(t) {
		return t
	}
	if _, ok := t.(agent.PlanningTool); ok {
		return floorPlanningTool{floorTool{inner: t}}
	}
	return floorTool{inner: t}
}

// strictExemptNames returns the names of the mounted library delegate_code and
// dispatch tools, the only ones a strict run leaves at their own ApprovalNever
// while the conversation is exposed (#584). The two agent-memory writes are
// floorExempt but not listed: an exposed conversation could otherwise save a
// record that a later clean one reads, so they ask then. The check is by
// concrete type, so a tool merely named like one is not listed; a typed nil
// pointer is not listed either.
func strictExemptNames(tools []agent.Tool) []string {
	var names []string
	for _, t := range unfloored(tools) {
		if !libraryTool(t) {
			continue
		}
		switch t.(type) {
		case *agenttools.DelegateCode, *agenttools.Dispatch:
			names = append(names, t.Spec().Name)
		}
	}
	return names
}
