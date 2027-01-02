package main

import (
	"context"
	"errors"
	"path/filepath"
	"runtime"
	"slices"
	"strings"

	agenttools "github.com/kstruzzieri/go-llm/agent/tools"
	golemruntime "github.com/kstruzzieri/go-llm/golem"
	"github.com/kstruzzieri/go-llm/mcpclient"
)

// trustedOptIn returns the first legacy explicit tool opt-in that selects the
// Trusted profile when -profile is omitted (spec section 4), or "" when none is
// set. An explicit -sandbox counts whatever runtime it names, host included
// (spec section 4). -agent-memory counts only with a session, since without
// one it is dropped as a problem (agentMemoryRequest). resolveProfile calls it after
// normalization, so a flag one-shot mode dropped selects nothing; validateFlags
// calls it before, with -no-session cleared, so an explicit -profile inspect
// still conflicts with every one of them.
func trustedOptIn(f flags) string {
	switch {
	case f.allowWrite:
		return "-allow-write"
	case f.allowExec:
		return "-allow-exec"
	case f.scratch:
		return "-scratch"
	case len(f.allowTools) > 0:
		return "-allow-tool"
	case f.ragDB != "":
		return "-rag-db"
	case f.agentMemory && !f.noSession:
		return "-agent-memory"
	case f.delegate:
		return "-delegate"
	case f.dispatch:
		return "-dispatch"
	case len(f.mcpStdio) > 0:
		return "-mcp-stdio"
	case len(f.mcpHTTP) > 0:
		return "-mcp-http"
	case f.progressive:
		return "-progressive"
	case f.grounding:
		return "-grounding"
	case f.sandboxSet:
		return "-sandbox"
	case f.modeSet && (f.mode == string(modeEdit) || f.mode == string(modeAuto)):
		return "-mode " + f.mode
	}
	return ""
}

// afModes is the AgentFlow mode list the inapplicable-flag errors name.
const afModes = "AgentFlow modes (-plan, -goal, -agentflow-status, -agentflow-resume)"

// validateSandboxFlags rejects -sandbox/-sandbox-network values and
// combinations (spec section 4) before normalization or any resource opens.
// It never probes a backend: availability is checked in run, on the
// canonical root.
func validateSandboxFlags(f flags) error {
	if f.sandboxSet {
		switch f.sandbox {
		case "host", "seatbelt", "bwrap":
		default:
			// Value-free on purpose, like validateProfile.
			return golemText("golem: -sandbox must be host, seatbelt, or bwrap")
		}
	}
	if f.sandboxNetworkSet && f.sandboxNetwork != "denied" && f.sandboxNetwork != "allowed" {
		return golemText("golem: -sandbox-network must be denied or allowed")
	}
	if agentflowMode(f) {
		if f.sandboxSet {
			return golemText("golem: -sandbox does not apply to " + afModes)
		}
		if f.sandboxNetworkSet {
			return golemText("golem: -sandbox-network does not apply to " + afModes)
		}
	}
	policy := resolveSandbox(f)
	if f.sandboxNetworkSet && !nativeSandbox(policy) {
		return golemText("golem: -sandbox-network requires -sandbox seatbelt or -sandbox bwrap")
	}
	for _, opt := range []struct {
		set  bool
		flag string
	}{
		{len(f.sandboxReadRoots) > 0, "-sandbox-read-root"},
		{len(f.sandboxEnv) > 0, "-sandbox-env"},
		{len(f.sandboxTempEnv) > 0, "-sandbox-temp-env"},
	} {
		if opt.set && !nativeSandbox(policy) {
			return golemText("golem: " + opt.flag + " requires -sandbox seatbelt or -sandbox bwrap")
		}
	}
	if f.sandboxDeveloperDir && policy.Runtime != agenttools.SandboxRuntimeSeatbelt {
		return golemText("golem: -sandbox-developer-dir requires -sandbox seatbelt")
	}
	// An empty value is usually an unset variable or a failed $(go env ...);
	// filepath.Abs would turn an empty root into the working directory.
	for _, opt := range []struct {
		vals []string
		flag string
	}{
		{f.sandboxReadRoots, "-sandbox-read-root"},
		{f.sandboxEnv, "-sandbox-env"},
		{f.sandboxTempEnv, "-sandbox-temp-env"},
	} {
		if slices.Contains(opt.vals, "") {
			return golemText("golem: " + opt.flag + " must not be empty")
		}
	}
	for _, kv := range f.sandboxEnv {
		if !strings.Contains(kv, "=") {
			// Value-free: the library's table refuses the rest at startup.
			return golemText("golem: -sandbox-env must be NAME=VALUE")
		}
	}
	if !nativeSandbox(policy) {
		return nil
	}
	// One-shot normalization drops sessionless -agent-memory, so only the
	// surviving request is refused.
	survives, _ := applyOneShotMode(f, f)
	for _, req := range []struct {
		set  bool
		flag string
	}{
		{f.ragDB != "", "-rag-db"},
		{survives.agentMemory && !survives.noSession, "-agent-memory"},
		{f.delegate, "-delegate"},
		{f.dispatch, "-dispatch"},
		{len(f.mcpHTTP) > 0, "-mcp-http"},
		{f.progressive, "-progressive"},
		{f.grounding, "-grounding"},
	} {
		if req.set {
			return golemText("golem: -sandbox " + f.sandbox + " does not admit " + req.flag)
		}
	}
	if f.strictApproval && policy.AllowNetwork && len(f.mcpStdio) > 0 {
		return golemText("golem: -strict-approval with -sandbox " + f.sandbox + " and -sandbox-network allowed does not admit -mcp-stdio")
	}
	return nil
}

// resolveSandbox maps the validated flags to the session's one sandbox
// policy. "" (the zero flags value) and "host" are the host zero value;
// network is denied unless -sandbox-network allowed. Any other runtime name
// is passed through, so an unvalidated value fails closed in
// agenttools.ValidateSandbox rather than becoming host. The declared
// toolchain's roots stay as typed and its developer directory unset: this
// runs twice (validateSandboxFlags and run), so it touches no host state, and
// run resolves both once with declareToolchain.
func resolveSandbox(f flags) agenttools.SandboxConfig {
	if f.sandbox == "" || f.sandbox == string(agenttools.SandboxRuntimeHost) {
		return agenttools.SandboxConfig{}
	}
	policy := agenttools.SandboxConfig{Runtime: agenttools.SandboxRuntime(f.sandbox), AllowNetwork: f.sandboxNetwork == "allowed",
		ReadOnlyRoots: slices.Clone(f.sandboxReadRoots), TempEnv: slices.Clone(f.sandboxTempEnv)}
	for _, kv := range f.sandboxEnv {
		name, value, _ := strings.Cut(kv, "=")
		policy.Env = append(policy.Env, agenttools.SandboxEnv{Name: name, Value: value})
	}
	return policy
}

// declareToolchain completes policy's declared toolchain (#722) for run:
// each -sandbox-read-root in its canonical spelling, the one the backend,
// approval key and permissions notice carry; a GOMODCACHE typed inside a root
// respelled under that root's canonical spelling; and with
// -sandbox-developer-dir the active developer directory, asked for once per
// run. It returns new slices and leaves policy's untouched; a nil slice stays
// nil, so a policy declaring no toolchain is unchanged.
func declareToolchain(ctx context.Context, policy agenttools.SandboxConfig, f flags) (agenttools.SandboxConfig, error) {
	typed := make([]string, len(policy.ReadOnlyRoots))
	roots := slices.Clone(policy.ReadOnlyRoots)
	for i, root := range policy.ReadOnlyRoots {
		canon, err := agenttools.CanonicalToolchainRoot(root)
		if err == nil {
			// Keep the typed alias for rebasing GOMODCACHE after the original
			// spelling has passed the root's parent-component check.
			typed[i], err = filepath.Abs(root)
		}
		if err != nil {
			return policy, newIndexRefusal([]string{
				withErrno("-sandbox-read-root "+cappedQuotedField(root)+" is not usable as a toolchain root", err),
				"pass a toolchain directory outside the workspace and golem's data stores"},
				"golem: -sandbox-read-root: %w", err)
		}
		roots[i] = canon
	}
	env := slices.Clone(policy.Env)
	for i, e := range env {
		if e.Name == "GOMODCACHE" {
			env[i].Value = rebaseUnderRoot(e.Value, typed, roots)
		}
	}
	policy.ReadOnlyRoots, policy.Env = roots, env
	if f.sandboxDeveloperDir {
		dir, err := activeDeveloperDirectory(ctx)
		if err != nil {
			return policy, newIndexRefusal(developerDirFacts(err), "golem: -sandbox-developer-dir: %w", err)
		}
		policy.DeveloperDirectory = dir
	}
	return policy, nil
}

// rebaseUnderRoot respells a clean absolute path that lies lexically in a
// typed root (the longest, when several hold it) under that root's canonical
// spelling. It resolves nothing, so the path need not exist and stays inside
// the canonical root; any other value is returned unchanged, for the library
// to refuse without echoing it.
func rebaseUnderRoot(path string, typed, canon []string) string {
	if !filepath.IsAbs(path) || filepath.Clean(path) != path {
		return path
	}
	best, out := -1, path
	for i, root := range typed {
		rel, err := filepath.Rel(root, path)
		if err == nil && (rel == "." || filepath.IsLocal(rel)) && len(root) > best {
			best, out = len(root), filepath.Join(canon[i], rel)
		}
	}
	return out
}

// developerDirFacts is a failed -sandbox-developer-dir in golem's words:
// macOS's own requirement, the Command Line Tools repair when Xcode is
// selected, else errno words. Never xcode-select's output: its stderr rides in
// the error's text.
func developerDirFacts(err error) []string {
	switch {
	case runtime.GOOS != "darwin":
		return []string{"-sandbox seatbelt needs macOS"}
	case errors.Is(err, errors.ErrUnsupported):
		return []string{"-sandbox-developer-dir needs the standalone Command Line Tools as the active developer directory",
			`run "sudo xcode-select --switch /Library/Developer/CommandLineTools", then run golem again`}
	}
	return []string{withErrno("-sandbox-developer-dir: the active developer directory could not be read", err)}
}

// sandboxRefusal is a native sandbox ValidateSandbox refused for this host:
// the OS the runtime needs when this is not it, else the runtime with errno
// words, then the repairs, the declared toolchain's first. strict marks the
// network-denied copy -strict-approval checks. Error() is the text it
// replaced, and it unwraps to err.
func sandboxRefusal(policy agenttools.SandboxConfig, strict bool, err error) error {
	rt := string(policy.Runtime) // validated: seatbelt or bwrap
	var facts []string
	switch {
	case policy.Runtime == agenttools.SandboxRuntimeBwrap && runtime.GOOS != "linux":
		facts = []string{"-sandbox bwrap needs Linux"}
	case policy.Runtime == agenttools.SandboxRuntimeSeatbelt && runtime.GOOS != "darwin":
		facts = []string{"-sandbox seatbelt needs macOS"}
	default:
		facts = []string{withErrno("-sandbox "+rt+" could not be set up for this workspace", err)}
		if len(policy.ReadOnlyRoots)+len(policy.Env)+len(policy.TempEnv) > 0 {
			facts = append(facts, "check the -sandbox-read-root, -sandbox-env and -sandbox-temp-env values")
		}
		if policy.Runtime == agenttools.SandboxRuntimeBwrap {
			facts = append(facts, "check that bubblewrap is installed at /usr/bin/bwrap and user namespaces are allowed, or run without -sandbox")
		} else {
			facts = append(facts, "check that sandbox-exec runs on this Mac, or run without -sandbox")
		}
	}
	if strict {
		facts[0] = "with -strict-approval, " + facts[0]
		return newIndexRefusal(facts, "golem: sandbox: network-denied variant for -strict-approval: %w", err)
	}
	return newIndexRefusal(facts, "golem: sandbox: %w", err)
}

// validateSandbox is agenttools.ValidateSandbox, replaceable only by this
// package's tests so run's startup probes are observable without a backend
// (mirrors golem's own seam).
var validateSandbox = agenttools.ValidateSandbox

// activeDeveloperDirectory is agenttools.ActiveDeveloperDirectory, replaceable
// only by this package's tests, which count its calls.
var activeDeveloperDirectory = agenttools.ActiveDeveloperDirectory

// nativeSandbox reports whether policy selects a runtime other than host.
func nativeSandbox(policy agenttools.SandboxConfig) bool {
	return policy.Runtime != "" && policy.Runtime != agenttools.SandboxRuntimeHost
}

// agentflowMode reports the AgentFlow invocations. They keep their existing
// tool policy, so they take no -profile and resolve Trusted silently.
func agentflowMode(f flags) bool {
	return f.planPath != "" || f.goalSet || f.agentflowStatus || f.agentflowResume
}

// profileFlagSpec resolves the canonical -runtime-profile flag and its
// soft-deprecated -profile alias. If both are supplied, both are checked by
// validateProfile and differing values are rejected cleanly without echoing
// argv values.
func profileFlagSpec(f flags) (set bool, val, flagName string, conflict bool) {
	switch {
	case f.runtimeProfileSet && f.profileSet:
		return true, f.runtimeProfile, "-runtime-profile", f.runtimeProfile != f.profile
	case f.runtimeProfileSet:
		return true, f.runtimeProfile, "-runtime-profile", false
	case f.profileSet:
		return true, f.profile, "-profile", false
	default:
		return false, "", "", false
	}
}

// validateProfile rejects -runtime-profile / -profile values and combinations
// before any normalization or resource construction.
func validateProfile(f flags) error {
	if f.runtimeProfileSet {
		if _, err := golemruntime.ParseProfile(f.runtimeProfile); err != nil {
			// Value-free on purpose, like parseQuietly: argv may hold a secret.
			return golemText("golem: -runtime-profile must be inspect, preview, or trusted")
		}
	}
	if f.profileSet {
		if _, err := golemruntime.ParseProfile(f.profile); err != nil {
			// Value-free on purpose, like parseQuietly: argv may hold a secret.
			return golemText("golem: -profile must be inspect, preview, or trusted")
		}
	}
	set, val, flagName, conflict := profileFlagSpec(f)
	if !set {
		return nil
	}
	if conflict {
		return golemText("golem: -runtime-profile and -profile conflict; pass only -runtime-profile")
	}
	p, _ := golemruntime.ParseProfile(val)
	if agentflowMode(f) {
		return golemText("golem: " + flagName + " does not apply to AgentFlow modes (-plan, -goal, -agentflow-status, -agentflow-resume)")
	}
	switch p {
	case golemruntime.ProfilePreview:
		return golemText("golem: Preview unavailable: staged-workspace runtime requires #388/#389")
	case golemruntime.ProfileInspect:
		// -no-session only stops -agent-memory selecting a profile; against an
		// explicit inspect profile it is still a conflict (spec section 4).
		f.noSession = false
		if opt := trustedOptIn(f); opt != "" {
			return golemText("golem: " + flagName + " inspect conflicts with " + opt)
		}
	}
	return nil
}

// resolveProfile picks the session profile for non-TTY / piped invocations
// after normalization. Interactive TTY callers use resolveProfileFor.
func resolveProfile(f flags) (p golemruntime.Profile, notice, reason string) {
	return resolveProfileFor(f, false)
}

// resolveProfileFor picks the session Runtime Profile after normalization
// (ADR 0003). An explicit -runtime-profile / -profile wins (validateProfile
// already rejected bad values and conflicts); AgentFlow modes are Trusted;
// a surviving legacy opt-in or mutating -mode selects Trusted and names itself
// in notice; bare interactive TTY REPL defaults to Trusted; piped non-TTY REPL
// and headless -p remain Inspect.
func resolveProfileFor(f flags, interactiveTTY bool) (p golemruntime.Profile, notice, reason string) {
	if set, val, flagName, _ := profileFlagSpec(f); set {
		p, _ := golemruntime.ParseProfile(val)
		return p, "", "(" + flagName + ")"
	}
	if agentflowMode(f) {
		return golemruntime.ProfileTrusted, "", ""
	}
	if opt := trustedOptIn(f); opt != "" {
		return golemruntime.ProfileTrusted, "profile: trusted (selected by " + opt + ")", "(" + opt + ")"
	}
	if interactiveTTY {
		return golemruntime.ProfileTrusted, "", "(default)"
	}
	return golemruntime.ProfileInspect, "", "(default)"
}

// applyProfileGates records the capability decision the profile and sandbox
// policy imply: Inspect and a native session both suppress automatic
// retrieval and the model memory tools (spec section 4). Startup gates read
// f.suppressAutoTools, never a rewritten -no-rag, so host-side features keyed
// on the user's own flags (feedback) are unchanged.
func applyProfileGates(f flags, p golemruntime.Profile, policy agenttools.SandboxConfig) flags {
	f.suppressAutoTools = p == golemruntime.ProfileInspect || nativeSandbox(policy)
	return f
}

// shouldMountGitReadTools reports whether the session mounts the four
// read-only VCS library tools (Trusted host only; excluded from Inspect,
// Native Trusted -sandbox, and AgentFlow modes).
func shouldMountGitReadTools(f flags) bool {
	return !f.suppressAutoTools && !agentflowMode(f)
}

// connectedMCPPermissions summarizes every live connected MCP server for the
// permissions line (#580), including connected servers that expose zero
// selected tools (-mcp-tools 'alias=' or an empty catalog). Refused aliases are
// omitted because their processes are not running.
func connectedMCPPermissions(servers []mcpclient.Server, stdioCount int, manager *mcpclient.Manager, warnings []error, sandbox agenttools.SandboxConfig) []string {
	if manager == nil || len(servers) == 0 {
		return nil
	}
	blocked := make(map[string]bool)
	for _, w := range warnings {
		var refusal *mcpclient.AdmissionError
		if errors.As(w, &refusal) {
			blocked[refusal.Alias] = true
		}
	}
	var out []string
	for i, server := range servers {
		if blocked[server.Alias] {
			continue
		}
		alias := displayField(server.Alias)
		if i >= stdioCount {
			out = append(out, alias+"(http)")
			continue
		}
		if !nativeSandbox(sandbox) {
			out = append(out, alias+"(stdio,unconfined)")
			continue
		}
		net := "denied"
		if sandbox.Runtime == agenttools.SandboxRuntimeBwrap {
			net = "ip-denied"
		}
		if sandbox.AllowNetwork {
			net = "allowed"
		}
		out = append(out, alias+"(stdio,"+string(sandbox.Runtime)+",workspace=ro,network="+net+")")
	}
	return out
}

// renderPermissions is the one-line notice for a runtime's effective
// permissions (spec section 7): profile, mounted tools, command runtime (with
// its warning, or a native backend's network and limits), connected MCP
// posture when present (#580), scratch and verification state, and, when set,
// strict-approval=on with what exposes a conversation (#584). Inspect names how
// to get the old defaults back.
func renderPermissions(ep golemruntime.EffectivePermissions) string {
	return renderPermissionsWithMCP(ep, nil)
}

func renderPermissionsWithMCP(ep golemruntime.EffectivePermissions, mcp []string) string {
	names := make([]string, len(ep.Tools))
	for i, tool := range ep.Tools {
		names[i] = tool.Name
	}
	line := "permissions: profile=" + ep.Profile.String() + " tools=" + strings.Join(names, ",") + " commands=" + ep.Command.Runtime
	if ep.Command.Warning != "" {
		line += " (" + ep.Command.Warning + ")"
	}
	// Keyed on the runtime, not on Limits: a native projection that ever
	// came without limits must still show its network policy.
	if rt := agenttools.SandboxRuntime(ep.Command.Runtime); rt == agenttools.SandboxRuntimeSeatbelt || rt == agenttools.SandboxRuntimeBwrap {
		line += " network=" + ep.Command.Network + " limits=" + strings.Join(ep.Command.Limits, "; ")
		// Quote each declared toolchain field before assembling the human notice.
		if len(ep.Command.ReadOnlyRoots) > 0 {
			line += " read-only-roots=" + quotedFields(ep.Command.ReadOnlyRoots)
		}
		if ep.Command.DeveloperDirectory != "" {
			line += " developer-dir=" + quotedField(ep.Command.DeveloperDirectory)
		}
		if len(ep.Command.Env) > 0 {
			line += " env=" + quotedFields(ep.Command.Env)
		}
	}
	if len(mcp) > 0 {
		line += " mcp=" + strings.Join(mcp, ",")
	}
	scratch := "off"
	if ep.Scratch {
		scratch = "on"
	}
	line += " scratch=" + scratch + " verification=" + ep.Verification.State
	if ep.StrictApproval {
		line += " strict-approval=on (exposed by MCP results, accepted /consult advice, command output when Seatbelt or bwrap allows network, unrecorded history, or strong workspace hits with -interceptors)"
	}
	if ep.Profile == golemruntime.ProfileInspect {
		line += "; restart with -runtime-profile trusted to enable retrieval, memory tools, writes or commands"
	}
	return line
}

// quotedFields formats the list-valued permissions fields.
func quotedFields(values []string) string {
	quoted := make([]string, len(values))
	for i, value := range values {
		quoted[i] = quotedField(value)
	}
	return "[" + strings.Join(quoted, ", ") + "]"
}
