package golem

import (
	"slices"

	"github.com/kstruzzieri/go-llm/agent"
	agenttools "github.com/kstruzzieri/go-llm/agent/tools"
)

// Provenance says who built a mounted tool, which is what a consumer needs to
// judge how far to trust its declared effect.
type Provenance string

const (
	// ProvenanceRuntime marks the runtime's own workspace reads.
	ProvenanceRuntime Provenance = "runtime"
	// ProvenanceLibrary marks a tool whose concrete type agent/tools builds, so
	// its Effect is the library's own. It is decided by type, never by name.
	ProvenanceLibrary Provenance = "library"
	// ProvenanceHostExtension marks any other caller-supplied tool: on host,
	// opaque to this package with its Effect floored; in a native session,
	// reachable only for verified mcpclient sandboxed stdio MCP adapters
	// carrying mcpclient's own ApprovalAlways.
	ProvenanceHostExtension Provenance = "host-extension"
)

// hostCommandWarning is spec section 7's required description of the host
// backend.
const hostCommandWarning = "unsandboxed; runs with the host user's filesystem and network authority"

// Spec section 7's native backend descriptions. commandPermissions builds each
// runtime and network value's list whole, never by appending to another's.
const (
	limitSeatbeltProfile  = "deny-default profile with reviewed system reads, the approved program's linked libraries, allowed workspace and private temp"
	limitSeatbeltRoots    = "deny-default profile with reviewed system reads, declared read-only roots, the approved program's linked libraries, allowed workspace and private temp"
	limitNetworkDenied    = "network operations denied"
	limitNoQuota          = "no memory/CPU quota"
	limitNetworkAllowed   = "networking explicitly allowed by policy; filesystem limits remain"
	limitBwrapIPDenied    = "IP network namespace isolated"
	limitBwrapUnixSockets = "pathname Unix sockets reachable inside the shared workspace remain a channel"
	limitBwrapRootSockets = "pathname Unix sockets reachable inside the shared workspace or a declared read-only root remain a channel"
	limitBwrapMounts      = "reviewed read-only system mounts, workspace/snapshot and private temp"
	limitBwrapRoots       = "reviewed read-only system mounts, declared read-only roots, workspace/snapshot and private temp"
	limitBwrapCaps        = "all capabilities dropped by the backend"
	limitBwrapMemory      = "RLIMIT_AS per-process virtual address space plus separate private tmpfs quotas; not aggregate process-tree memory"
	// limitStrictNarrows follows a native network-allowed policy's limits
	// under strict approval (#584): an exposed conversation's commands run on
	// the network-denied copy. On bwrap that copy is ip-denied, so its
	// pathname socket channel applies; the network-allowed row does not list
	// limitBwrapUnixSockets (limitBwrapRootSockets with declared roots), so
	// the strict line adds it after this one.
	limitStrictNarrows = "strict approval denies network to commands once a conversation is exposed"
)

// ToolPermission describes one mounted tool as the model is offered it.
type ToolPermission struct {
	// Name is the tool's name.
	Name string
	// Class is the tool's static effect class.
	Class agent.EffectClass
	// Approval is the static Effect's approval policy after the Trusted
	// approval floor, not the one the host declared. A PlanningTool's per-call
	// plan carries its own Effect, floored separately, so the policy the loop
	// applies to a given call may differ.
	Approval agent.ApprovalPolicy
	// Provenance says who built the tool.
	Provenance Provenance
}

// CommandPermissions describes where commands run and what network they get.
type CommandPermissions struct {
	// Runtime is "n/a" under Inspect (no commands run), otherwise the frozen
	// sandbox runtime: "host", "seatbelt" or "bwrap".
	Runtime string
	// Network is "n/a" under Inspect, "unrestricted" on host, and "denied"
	// (seatbelt), "ip-denied" (bwrap) or "allowed" on a native runtime.
	Network string
	// Warning is the required disclosure for the selected runtime, empty when
	// none applies.
	Warning string
	// Limits are the native backend's material limits in display order,
	// followed by the strict-approval policy line when it applies; nil for
	// Inspect and host.
	Limits []string
	// ReadOnlyRoots are the declared toolchain roots (#722) commands may read
	// and run but never write, sorted and deduplicated, in the canonical
	// spelling the host declared; nil when none or under Inspect.
	ReadOnlyRoots []string
	// DeveloperDirectory is the declared developer directory (#722), "" when
	// not opted in or under Inspect.
	DeveloperDirectory string
	// Env is every variable the backend adds to a command, sorted NAME=value
	// with the private temp shown as "<private temp>": the policy's
	// SandboxConfig.EffectiveEnv("<private temp>"). nil when none or under
	// Inspect.
	Env []string
}

// Verification describes post-write verification as the runtime would run it
// now.
type Verification struct {
	// State is "none" when no verifier is installed or the profile has no
	// post-write verification (Inspect); "absent", "disabled" or "armed" for an
	// agenttools.VerifierSlot, as its State reports; and "host-verifier" for
	// any other verifier, which only a Trusted host session runs (a native one
	// fails every turn while it is installed).
	State string
	// Target is the canonical workspace a slot's verification checks; empty
	// for "none" and "host-verifier".
	Target string
}

// EffectivePermissions is a copied snapshot of what a Runtime currently grants,
// separating the policy ceiling from the tools mounted now.
type EffectivePermissions struct {
	// Profile is the normalized profile.
	Profile Profile
	// Root is the canonical workspace root.
	Root string
	// Ceiling is the sorted allowlist names, nil when no allowlist was given. A
	// non-nil empty Ceiling means no model tools; a name here may not be mounted.
	Ceiling []string
	// Tools lists what is mounted now, in the order the model sees it.
	Tools []ToolPermission
	// Command describes command execution.
	Command CommandPermissions
	// Scratch reports whether the mounted command tools run in a scratch
	// snapshot: at least one library run_command or start_command is mounted
	// and every one of them carries a scratch runtime
	// (agenttools.CommandsRunInScratch).
	Scratch bool
	// Verification describes post-write verification.
	Verification Verification
	// StrictApproval reports Options.StrictApproval.
	StrictApproval bool
}

// EffectivePermissions returns a deep copy of the runtime's current permission
// snapshot. Tools and command policy are the state published at admission
// (Replace and ReplaceConfiguration publish the tools and this projection
// together); Verification is the installed VerifierSlot's live state, which
// /allow-write can change without a replacement. It calls no tool method and
// performs no I/O. Like ModelOptions, it works after Close.
func (r *Runtime) EffectivePermissions() EffectivePermissions {
	r.mu.Lock()
	defer r.mu.Unlock()
	return EffectivePermissions{
		Profile:        r.profile,
		Root:           r.root,
		Ceiling:        slices.Clone(r.ceilingNames),
		Tools:          slices.Clone(r.snap.permissions),
		Command:        commandPermissions(r.profile, r.sandbox, r.strictApproval),
		Scratch:        agenttools.CommandsRunInScratch(unfloored(r.snap.tools)),
		Verification:   verificationOf(r.profile, r.snap.orchestrator),
		StrictApproval: r.strictApproval,
	}
}

// commandPermissions projects the frozen sandbox policy (spec section 7) and
// its declared toolchain (#722) into slices of the caller's own. With strict
// set, a native policy that allows network also lists the narrowing its
// commands get once the conversation is exposed (#584).
func commandPermissions(p Profile, s agenttools.SandboxConfig, strict bool) CommandPermissions {
	if p == ProfileInspect {
		return CommandPermissions{Runtime: "n/a", Network: "n/a"}
	}
	c := runtimePermissions(s, strict)
	// s is New's owned copy, validated but kept as the caller spelled it:
	// sort and deduplicate into a new slice, as the backend normalizes it.
	c.ReadOnlyRoots = slices.Compact(slices.Sorted(slices.Values(s.ReadOnlyRoots)))
	c.DeveloperDirectory = s.DeveloperDirectory
	c.Env = s.EffectiveEnv("<private temp>")
	return c
}

// runtimePermissions is commandPermissions' runtime, network, warning and
// limits for a non-Inspect profile.
func runtimePermissions(s agenttools.SandboxConfig, strict bool) CommandPermissions {
	switch s.Runtime {
	case agenttools.SandboxRuntimeSeatbelt:
		// #722: a declared toolchain is named in the first limit; a session
		// without one keeps its line unchanged.
		profile := limitSeatbeltProfile
		if len(s.ReadOnlyRoots) > 0 || s.DeveloperDirectory != "" {
			profile = limitSeatbeltRoots
		}
		if s.AllowNetwork {
			c := CommandPermissions{Runtime: "seatbelt", Network: "allowed", Limits: []string{profile, limitNetworkAllowed, limitNoQuota}}
			if strict {
				c.Limits = append(c.Limits, limitStrictNarrows)
			}
			return c
		}
		return CommandPermissions{Runtime: "seatbelt", Network: "denied", Limits: []string{profile, limitNetworkDenied, limitNoQuota}}
	case agenttools.SandboxRuntimeBwrap:
		// #883: a read-only bind does not stop a connect, so a declared root
		// is named in the socket limit as well as the mount limit.
		mounts, sockets := limitBwrapMounts, limitBwrapUnixSockets
		if len(s.ReadOnlyRoots) > 0 {
			mounts, sockets = limitBwrapRoots, limitBwrapRootSockets
		}
		c := CommandPermissions{Runtime: "bwrap", Network: "ip-denied", Limits: []string{limitBwrapIPDenied, sockets, mounts, limitBwrapCaps}}
		if s.AllowNetwork {
			c = CommandPermissions{Runtime: "bwrap", Network: "allowed", Limits: []string{limitNetworkAllowed, mounts, limitBwrapCaps}}
		}
		if s.MemoryCapMB > 0 {
			c.Limits = append(c.Limits, limitBwrapMemory)
		}
		if strict && s.AllowNetwork {
			c.Limits = append(c.Limits, limitStrictNarrows, sockets)
		}
		return c
	}
	return CommandPermissions{Runtime: "host", Network: "unrestricted", Warning: hostCommandWarning}
}

// verificationOf reports the verifier the orchestrator would run. It reads
// only the slot's own state: no I/O, no tool method.
func verificationOf(p Profile, orch *agent.Orchestrator) Verification {
	if p == ProfileInspect {
		return Verification{State: "none"}
	}
	switch v := orch.Verifier().(type) {
	case nil:
		return Verification{State: "none"}
	case *agenttools.VerifierSlot:
		state, target := v.State()
		return Verification{State: state, Target: target}
	default:
		return Verification{State: "host-verifier"}
	}
}

// sortedCeiling returns the ceiling's names in order, nil for a nil ceiling and
// a non-nil empty slice for an empty one.
func sortedCeiling(ceiling map[string]struct{}) []string {
	if ceiling == nil {
		return nil
	}
	names := make([]string, 0, len(ceiling))
	for name := range ceiling {
		names = append(names, name)
	}
	slices.Sort(names)
	return names
}
