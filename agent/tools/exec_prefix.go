package tools

import (
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/kstruzzieri/go-llm/agent"
	"github.com/kstruzzieri/go-llm/internal/secretscan"
)

// execPrefixApprovalKeyPrefix namespaces bounded session-only command-prefix
// approval keys (ADR 0004). The v1 tag names the strict allowlisted grammar
// recipe (currently validated workspace-local unit-test `go test` invocations
// against an external go toolchain executable, bound to canonical workspace
// root, cwd, resolved executable path/real-path/OS-file-identity, sanitized
// env pairs, effective and requested timeouts, and sandbox/network/scratch
// policy). Unexported: the key is opaque to consumers.
const execPrefixApprovalKeyPrefix = "exec-prefix:v1:"

// buildExecPrefixGrant evaluates whether a prepared foreground run_command plan
// satisfies the strict allowlisted command-prefix grammar and, if so, returns
// an opaque PrefixGrant candidate bound to all execution-policy dimensions
// along with the validated real executable path for recheckExecPlan.
// Any ineligible command, flag, argument, executable, or unsupported
// file-identity platform returns (nil, "") (fail closed).
//
// Called strictly from (*RunCommand).Plan AFTER executable resolution,
// strict-mode network narrowing, and scratch stamping. Never called by
// StartCommand, StopCommand, VerifyCommand, PromoteArtifact, or MCP adapters.
func buildExecPrefixGrant(ws *Workspace, p execPending) (*agent.ApprovalCandidate, string) {
	if ws == nil || len(p.argv) < 2 || p.identity == nil || p.workspaceIdentity == nil {
		return nil, ""
	}
	if !scratchIdentitySupported {
		return nil, ""
	}
	if p.argv[1] != "test" {
		return nil, ""
	}
	realExe, ok := validateExternalGoExecutable(p)
	if !ok {
		return nil, ""
	}
	dev, ino, _, _ := statIdentity(p.identity)
	if dev == 0 && ino == 0 {
		// Fail closed if OS file identity cannot be established (e.g. non-Stat_t FileInfo).
		return nil, ""
	}
	if !validateExecDirNotProtected(ws, p.dir) {
		return nil, ""
	}
	if !validateGoTestArgs(ws, p.dir, p.argv[2:]) {
		return nil, ""
	}
	fp := execPrefixFingerprint(
		"go-test",
		p.dir,
		p.workspaceRoot,
		p.env,
		p.timeout,
		p.requestedTO,
		p.path,
		realExe,
		dev,
		ino,
	)
	label := "go test"
	if p.dirLabel != "" {
		dirText := p.dirLabel
		if hits := secretscan.Scan(dirText); len(hits) > 0 {
			dirText = secretscan.Redact(dirText, hits)
		}
		label = "go test (dir: " + quoteArgForPreview(dirText) + ")"
	}
	return &agent.ApprovalCandidate{
		Key:   execPrefixApprovalKeyPrefix + p.scratch.keyComponent + p.sandbox.keyComponent + fp,
		Label: label,
	}, realExe
}

// isGoExecutableName reports whether base is the Go toolchain binary name for
// the host platform.
func isGoExecutableName(base string) bool {
	if runtime.GOOS == "windows" {
		return strings.EqualFold(base, "go") || strings.EqualFold(base, "go.exe")
	}
	return base == "go"
}

// validateExternalGoExecutable verifies that p's resolved executable is an
// external `go` toolchain binary strictly outside the workspace root:
//   - argv[0] is not a relative path with a separator (never ./go or bin/go);
//   - p.path and its EvalSymlinks target both carry the `go` binary basename
//     (refusing symlinks to shells/interpreters);
//   - neither p.path nor its EvalSymlinks target lies inside the workspace
//     (checked by both path containment and ancestor os.SameFile against
//     workspaceIdentity);
//   - the resolved real target still matches p.identity via os.SameFile.
func validateExternalGoExecutable(p execPending) (string, bool) {
	argv0 := p.argv[0]
	if !filepath.IsAbs(argv0) && (strings.ContainsRune(argv0, os.PathSeparator) || strings.ContainsRune(argv0, '/')) {
		return "", false
	}
	if !filepath.IsAbs(p.path) || !isGoExecutableName(filepath.Base(p.path)) {
		return "", false
	}
	realExe, err := filepath.EvalSymlinks(p.path)
	if err != nil {
		return "", false
	}
	realExe = filepath.Clean(realExe)
	if !filepath.IsAbs(realExe) || !isGoExecutableName(filepath.Base(realExe)) {
		return "", false
	}
	realInfo, err := os.Stat(realExe)
	if err != nil || !isExecutableFile(realInfo) || !os.SameFile(realInfo, p.identity) {
		return "", false
	}
	if pathInsideOrUnverifiable(p.workspaceRoot, p.workspaceIdentity, p.path) {
		return "", false
	}
	if pathInsideOrUnverifiable(p.workspaceRoot, p.workspaceIdentity, realExe) {
		return "", false
	}
	return realExe, true
}

// pathInsideOrUnverifiable reports whether candidate lies at or inside wsRoot
// (by path containment or ancestor os.SameFile against wsIdentity) or cannot
// be verified (fail closed).
func pathInsideOrUnverifiable(wsRoot string, wsIdentity os.FileInfo, candidate string) bool {
	if wsRoot == "" || wsIdentity == nil || candidate == "" {
		return true
	}
	clean := filepath.Clean(candidate)
	if pathCovers(wsRoot, clean) {
		return true
	}
	if rel, err := filepath.Rel(wsRoot, clean); err == nil {
		if rel == "." || (rel != ".." && !strings.HasPrefix(rel, ".."+string(os.PathSeparator)) && !filepath.IsAbs(rel)) {
			return true
		}
	}
	// Walk ancestors via both Lstat and Stat to catch case-folded aliases,
	// symlinks into the workspace, bind mounts, or firmlinks.
	cur := clean
	for {
		lfi, err := os.Lstat(cur)
		if err != nil {
			return true // fail closed if an ancestor cannot be inspected
		}
		if os.SameFile(lfi, wsIdentity) {
			return true
		}
		if fi, serr := os.Stat(cur); serr == nil && os.SameFile(fi, wsIdentity) {
			return true
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			break
		}
		cur = parent
	}
	return false
}

// validateExecDirNotProtected rejects a working directory inside VCS or
// credential directories even when RunCommand.Plan is called without CLI guards.
func validateExecDirNotProtected(ws *Workspace, cwd string) bool {
	rel, err := filepath.Rel(ws.root, cwd)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(os.PathSeparator)) || filepath.IsAbs(rel) {
		return false
	}
	if rel == "." {
		return true
	}
	for _, seg := range strings.Split(filepath.ToSlash(rel), "/") {
		if isProtectedPackageComponent(seg) {
			return false
		}
	}
	return true
}

// goTestBoolFlags is the strict allowlist of boolean unit-test flags permitted
// in exec-prefix:v1: `go test` invocations.
var goTestBoolFlags = map[string]bool{
	"-v":        true,
	"-race":     true,
	"-short":    true,
	"-json":     true,
	"-failfast": true,
	"-fullpath": true,
	"-cover":    true,
}

// validateGoTestArgs verifies every argument after `go test` against the
// strict allowlisted unit-test flag table and workspace-local package pattern
// grammar. Unknown flags, `--`, `-args`, code-execution/build-escape flags
// (`-exec`, `-toolexec`, `-vettool`, `-o`, `-c`, `-overlay`, `-modfile`,
// `-mod`, `-tags`, `-bench*`, `-work`, `-C`, `-coverprofile`, `-ldflags`,
// `-gcflags`, etc.), and any out-of-workspace or non-local package pattern are
// rejected.
func validateGoTestArgs(ws *Workspace, cwd string, args []string) bool {
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if arg == "" || strings.IndexFunc(arg, unicode.IsControl) >= 0 {
			return false
		}
		if strings.HasPrefix(arg, "-") {
			// Reject `--`, `--*`, and lone `-` (fail closed).
			if arg == "-" || strings.HasPrefix(arg, "--") {
				return false
			}
			flagName, val, hasEq := strings.Cut(arg, "=")
			if goTestBoolFlags[flagName] {
				if hasEq && val != "true" && val != "false" {
					return false
				}
				continue
			}
			if !isAllowedGoTestValueFlag(flagName) {
				return false
			}
			if !hasEq {
				if i+1 >= len(args) {
					return false
				}
				i++
				val = args[i]
				// Disallow another flag token as the separated value so an
				// omitted value cannot smuggle an unvalidated flag.
				if val == "" || strings.HasPrefix(val, "-") {
					return false
				}
			}
			if !validateGoTestFlagValue(flagName, val) {
				return false
			}
			continue
		}
		if !validateGoTestPackagePattern(ws, cwd, arg) {
			return false
		}
	}
	return true
}

func isAllowedGoTestValueFlag(name string) bool {
	switch name {
	case "-run", "-skip", "-list",
		"-count", "-parallel", "-p", "-timeout",
		"-cpu", "-covermode", "-shuffle":
		return true
	default:
		return false
	}
}

func validateGoTestFlagValue(name, val string) bool {
	if val == "" || strings.IndexFunc(val, unicode.IsControl) >= 0 {
		return false
	}
	switch name {
	case "-run", "-skip", "-list":
		return true
	case "-count":
		return isNonNegativeDigits(val)
	case "-parallel", "-p":
		return isPositiveDigits(val)
	case "-timeout":
		d, err := time.ParseDuration(val)
		return err == nil && d >= 0
	case "-cpu":
		parts := strings.Split(val, ",")
		if len(parts) == 0 {
			return false
		}
		for _, part := range parts {
			if !isPositiveDigits(part) {
				return false
			}
		}
		return true
	case "-covermode":
		return val == "set" || val == "count" || val == "atomic"
	case "-shuffle":
		return val == "off" || val == "on" || isNonNegativeDigits(val)
	default:
		return false
	}
}

func isNonNegativeDigits(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	_, err := strconv.Atoi(s)
	return err == nil
}

func isPositiveDigits(s string) bool {
	if !isNonNegativeDigits(s) {
		return false
	}
	n, err := strconv.Atoi(s)
	return err == nil && n > 0
}

// isProtectedPackageComponent blocks VCS and credential directory names inside
// package patterns and cwds, normalizing case, Windows ADS suffixes, and
// trailing dots/spaces so case-insensitive filesystems cannot bypass the check.
func isProtectedPackageComponent(seg string) bool {
	if base, _, ok := strings.Cut(seg, ":"); ok {
		seg = base
	}
	norm := strings.ToLower(strings.TrimRight(seg, ". "))
	switch norm {
	case ".git", ".ssh", ".gnupg", ".aws", ".kube":
		return true
	default:
		return false
	}
}

// validateGoTestPackagePattern accepts only strictly workspace-local Go
// package patterns: ".", "./...", "./<rel>", or "./<rel>/..." where the
// concrete directory prefix resolves to a real, non-symlink directory inside ws.
// Rejects absolute paths, parent traversals (".."), bare "...", import paths
// ("std", "all", "github.com/..."), backslashes, and protected directories.
func validateGoTestPackagePattern(ws *Workspace, cwd, arg string) bool {
	if arg == "" || strings.ContainsRune(arg, '\\') || strings.IndexFunc(arg, unicode.IsControl) >= 0 {
		return false
	}
	if arg == "." {
		return true
	}
	rest, ok := strings.CutPrefix(arg, "./")
	if !ok || rest == "" {
		return false
	}
	parts := strings.Split(rest, "/")
	if parts[len(parts)-1] == "..." {
		parts = parts[:len(parts)-1]
	}
	for _, seg := range parts {
		if seg == "" || seg == "." || seg == ".." || strings.Contains(seg, "...") || isProtectedPackageComponent(seg) {
			return false
		}
	}
	target := cwd
	if len(parts) > 0 {
		target = filepath.Join(append([]string{cwd}, parts...)...)
	}
	relFromRoot, err := filepath.Rel(ws.root, target)
	if err != nil || relFromRoot == ".." || strings.HasPrefix(relFromRoot, ".."+string(os.PathSeparator)) || filepath.IsAbs(relFromRoot) {
		return false
	}
	if relFromRoot == "." {
		return true
	}
	for _, seg := range strings.Split(filepath.ToSlash(relFromRoot), "/") {
		if isProtectedPackageComponent(seg) {
			return false
		}
	}
	_, _, err = ws.resolveDir(relFromRoot)
	return err == nil
}

// execPrefixFingerprint computes the full SHA-256 digest over all
// execution-policy inputs bound to a bounded prefix approval key (ADR 0004).
// Uses NUL separators so field boundaries cannot be forged by embedded content.
func execPrefixFingerprint(grammar, cwd, workspaceRoot string, env []string, timeout time.Duration, requestedTimeout int, exePath, realExe string, exeDev, exeIno uint64) string {
	h := sha256.New()
	write := func(s string) { _, _ = h.Write([]byte(s)); _, _ = h.Write([]byte{0}) }
	write("grammar")
	write(grammar)
	write("cwd")
	write(cwd)
	write("workspace_root")
	write(workspaceRoot)
	write("env")
	for _, kv := range env {
		write(kv)
	}
	write("timeout")
	write(timeout.String())
	write("requested_timeout")
	write(strconv.Itoa(requestedTimeout))
	write("exe_path")
	write(exePath)
	write("exe_real")
	write(realExe)
	write("exe_dev")
	write(strconv.FormatUint(exeDev, 10))
	write("exe_ino")
	write(strconv.FormatUint(exeIno, 10))
	return hex.EncodeToString(h.Sum(nil))
}
