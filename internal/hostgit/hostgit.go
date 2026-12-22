// Package hostgit provides hardened host Git subprocess execution, repository
// layout and local-config safety prechecks, and output screening shared across
// agent/tools and cmd/golem.
package hostgit

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"
)

// Version identifies a Git major.minor release floor.
type Version struct {
	Major int
	Minor int
}

// String formats v as "major.minor".
func (v Version) String() string {
	return fmt.Sprintf("%d.%d", v.Major, v.Minor)
}

var (
	// MinHostVersion is the minimum Git version for general host Git calls
	// (safe.bareRepository=explicit).
	MinHostVersion = Version{Major: 2, Minor: 38}

	// MinReadOnlyVersion is the minimum Git version for hardened read-only VCS
	// execution (--no-lazy-fetch and read-only tool guards).
	MinReadOnlyVersion = Version{Major: 2, Minor: 45}

	// HostPrefix is placed before every general host Git command's arguments.
	HostPrefix = []string{"-c", "safe.bareRepository=explicit", "-c", "core.fsmonitor=false"}

	// ReadOnlyPrefix is placed before every hardened read-only VCS Git command.
	// core.hooksPath points at the null device so neither a configured hooks
	// directory nor the default .git/hooks can run.
	ReadOnlyPrefix = []string{
		"-c", "safe.bareRepository=explicit",
		"-c", "core.fsmonitor=false",
		"-c", "core.hooksPath=" + os.DevNull,
		"-c", "diff.external=",
		"-c", "core.pager=cat",
		"-c", "diff.autoRefreshIndex=false",
		"--no-lazy-fetch",
		"--no-pager",
		"--literal-pathspecs",
	}

	// ErrExecutableInWorkspace reports that the resolved git executable lies
	// inside the workspace directory.
	ErrExecutableInWorkspace = errors.New("git: executable is inside the workspace")
)

const (
	// DefaultStderrCap caps stderr retained from host Git subprocesses.
	DefaultStderrCap = 4 * 1024
	// DefaultWaitDelay bounds how long exec waits for inherited pipes after ctx ends.
	DefaultWaitDelay = 100 * time.Millisecond
)

type verifiedGitEntry struct {
	info  os.FileInfo
	major int
	minor int
}

// verifiedCache caches git executables that passed RequireExecutable, keyed by
// resolved path. An entry is trusted only while file identity is unchanged and
// its cached version meets the caller's requested floor.
var (
	verifiedMu    sync.Mutex
	verifiedCache = map[string]verifiedGitEntry{}
)

// VersionError reports a git executable older than the required floor or whose
// `git --version` output did not parse.
type VersionError struct {
	Text   string
	Major  int
	Minor  int
	Parsed bool
}

// Error returns the control-safe refusal text.
func (e *VersionError) Error() string { return e.Text }

// CommandOptions configures one hardened host Git command build.
type CommandOptions struct {
	GitPath    string
	Workspace  string
	Dir        string
	Env        []string
	Prefix     []string
	MinVersion Version
	WaitDelay  time.Duration
}

// Command builds the hardened exec.Cmd for general host Git calls using
// HostPrefix and MinHostVersion (2.38+). The caller owns Stdout, Stderr, and
// WaitDelay. cmd.Path is pinned to the resolved verified executable.
func Command(ctx context.Context, gitPath, workspace, dir string, env []string, args ...string) (*exec.Cmd, error) {
	return CommandWithOptions(ctx, CommandOptions{
		GitPath:    gitPath,
		Workspace:  workspace,
		Dir:        dir,
		Env:        env,
		Prefix:     HostPrefix,
		MinVersion: MinHostVersion,
	}, args...)
}

// CommandWithOptions builds one hardened exec.Cmd using opts. Prefix defaults
// to HostPrefix when nil, and MinVersion defaults to MinHostVersion when zero.
func CommandWithOptions(ctx context.Context, opts CommandOptions, args ...string) (*exec.Cmd, error) {
	gitPath := opts.GitPath
	if gitPath == "" {
		gitPath = "git"
	}
	prefix := opts.Prefix
	if prefix == nil {
		prefix = HostPrefix
	}
	minVer := opts.MinVersion
	if minVer.Major == 0 && minVer.Minor == 0 {
		minVer = MinHostVersion
	}
	allArgs := make([]string, 0, len(prefix)+len(args))
	allArgs = append(allArgs, prefix...)
	allArgs = append(allArgs, args...)

	cmd := exec.CommandContext(ctx, gitPath, allArgs...)
	if cmd.Err != nil {
		return nil, fmt.Errorf("git: %w", cmd.Err)
	}
	env, err := FilterPath(opts.Env, opts.Workspace)
	if err != nil {
		return nil, err
	}
	resolved, err := RequireExecutable(ctx, cmd.Path, opts.Workspace, env, minVer)
	if err != nil {
		return nil, err
	}
	cmd.Path = resolved
	cmd.Dir = opts.Dir
	cmd.Env = env
	if opts.WaitDelay > 0 {
		cmd.WaitDelay = opts.WaitDelay
	}
	return cmd, nil
}

// FilterPath returns a copy of env whose PATH entries hold only resolved
// absolute directories outside workspace. Empty, relative, nonexistent,
// unresolvable, separator-bearing, or in-workspace entries are dropped. It
// fails closed when a PATH entry is present and no usable directory remains.
func FilterPath(env []string, workspace string) ([]string, error) {
	out := slices.Clone(env)
	var ws string
	for i, kv := range out {
		key, value, ok := strings.Cut(kv, "=")
		if !ok {
			continue
		}
		if key != "PATH" && (runtime.GOOS != "windows" || !strings.EqualFold(key, "PATH")) {
			continue
		}
		if ws == "" {
			if !filepath.IsAbs(workspace) {
				return nil, fmt.Errorf("git: workspace %s is not an absolute path", SanitizeText(workspace))
			}
			var err error
			if ws, err = filepath.EvalSymlinks(workspace); err != nil {
				return nil, fmt.Errorf("git: resolve workspace %s: %w", SanitizeText(workspace), err)
			}
		}
		var kept []string
		for _, entry := range filepath.SplitList(value) {
			if entry == "" || !filepath.IsAbs(entry) {
				continue
			}
			resolved, err := filepath.EvalSymlinks(entry)
			// A resolved name containing the list separator would become
			// multiple entries when written back to the child's PATH.
			if err != nil || strings.ContainsRune(resolved, os.PathListSeparator) {
				continue
			}
			// PathWithin checks a path's directory, so ask about a file in entry.
			if inside, err := PathWithin(filepath.Join(resolved, "git"), ws); err != nil || inside {
				continue
			}
			kept = append(kept, resolved)
		}
		if len(kept) == 0 {
			return nil, errors.New("git: no PATH entry outside the workspace")
		}
		out[i] = key + "=" + strings.Join(kept, string(os.PathListSeparator))
	}
	return out, nil
}

// RequireExecutable refuses a git executable that is relative, resolves inside
// workspace, fails `git --version`, or reports a version older than min. It
// returns the resolved absolute path to run.
func RequireExecutable(ctx context.Context, path, workspace string, env []string, min Version) (string, error) {
	if min.Major == 0 && min.Minor == 0 {
		min = MinHostVersion
	}
	if !filepath.IsAbs(path) {
		return "", fmt.Errorf("git: refusing relative executable path %s", SanitizeText(path))
	}
	if !filepath.IsAbs(workspace) {
		return "", fmt.Errorf("git: workspace %s is not an absolute path", SanitizeText(workspace))
	}
	resolved, err := filepath.EvalSymlinks(path)
	if err != nil {
		return "", fmt.Errorf("git: resolve %s: %w", SanitizeText(path), err)
	}
	ws, err := filepath.EvalSymlinks(workspace)
	if err != nil {
		return "", fmt.Errorf("git: resolve workspace %s: %w", SanitizeText(workspace), err)
	}
	inside, err := PathWithin(resolved, ws)
	if err != nil {
		return "", fmt.Errorf("git: cannot place %s relative to the workspace: %w", SanitizeText(resolved), err)
	}
	if inside {
		return "", fmt.Errorf("git: refusing %s: %w", SanitizeText(resolved), ErrExecutableInWorkspace)
	}

	before, err := os.Stat(resolved)
	if err != nil {
		return "", fmt.Errorf("git: stat %s: %w", SanitizeText(resolved), err)
	}
	verifiedMu.Lock()
	cached, ok := verifiedCache[resolved]
	verifiedMu.Unlock()
	if ok && os.SameFile(cached.info, before) && cached.info.Size() == before.Size() && cached.info.ModTime().Equal(before.ModTime()) && VersionAtLeast(cached.major, cached.minor, min) {
		return resolved, nil
	}

	probe := exec.CommandContext(ctx, resolved, "--version")
	probe.Args[0] = path // multi-call shims dispatch on argv[0]; match the real command
	probe.Env = env
	stdout := &CapWriter{Max: DefaultStderrCap}
	stderr := &CapWriter{Max: DefaultStderrCap}
	probe.Stdout = stdout
	probe.Stderr = stderr
	probe.WaitDelay = DefaultWaitDelay
	runErr := probe.Run()
	if err := ctx.Err(); err != nil {
		return "", fmt.Errorf("git: %s --version: %w", SanitizeText(resolved), err)
	}
	if runErr != nil {
		if msg := strings.TrimSpace(stderr.String()); msg != "" {
			return "", fmt.Errorf("git: %s --version: %w: %s", SanitizeText(resolved), runErr, SanitizeText(msg))
		}
		return "", fmt.Errorf("git: %s --version: %w", SanitizeText(resolved), runErr)
	}
	major, minor, perr := ParseVersion(stdout.String())
	if perr != nil || !VersionAtLeast(major, minor, min) {
		return "", &VersionError{
			Major:  major,
			Minor:  minor,
			Parsed: perr == nil,
			Text:   fmt.Sprintf("git: %s reports %s; Golem needs git %s or later", SanitizeText(resolved), SanitizeText(strings.TrimSpace(stdout.String())), min),
		}
	}
	verifiedMu.Lock()
	verifiedCache[resolved] = verifiedGitEntry{info: before, major: major, minor: minor}
	verifiedMu.Unlock()
	return resolved, nil
}

// PathWithin reports whether path lies inside root by lexical spelling or
// directory file identity, failing closed on stat errors.
func PathWithin(path, root string) (bool, error) {
	if rel, err := filepath.Rel(root, path); err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return true, nil
	}
	rootInfo, err := os.Stat(root)
	if err != nil {
		return false, err
	}
	for dir := filepath.Dir(path); ; {
		info, err := os.Stat(dir)
		if err != nil {
			return false, err
		}
		if os.SameFile(info, rootInfo) {
			return true, nil
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return false, nil
		}
		dir = parent
	}
}

// VersionAtLeast reports whether major.minor is at least min.
func VersionAtLeast(major, minor int, min Version) bool {
	return major > min.Major || (major == min.Major && minor >= min.Minor)
}

// ParseVersion extracts major and minor from `git --version` output.
func ParseVersion(out string) (major, minor int, err error) {
	rest, ok := strings.CutPrefix(out, "git version ")
	if !ok {
		return 0, 0, fmt.Errorf("unrecognized git version %q", out)
	}
	fields := strings.Fields(rest)
	if len(fields) == 0 {
		return 0, 0, fmt.Errorf("missing git version in %q", out)
	}
	parts := strings.Split(fields[0], ".")
	if len(parts) < 2 {
		return 0, 0, fmt.Errorf("unrecognized git version %q", out)
	}
	nums := [2]int{}
	for i := range nums {
		p := parts[i]
		if p == "" || strings.TrimLeft(p, "0123456789") != "" {
			return 0, 0, fmt.Errorf("unrecognized git version %q", out)
		}
		if nums[i], err = strconv.Atoi(p); err != nil {
			return 0, 0, fmt.Errorf("unrecognized git version %q: %w", out, err)
		}
	}
	return nums[0], nums[1], nil
}

// hostBaselineEnv names the parent variables general host Git calls inherit.
var hostBaselineEnv = []string{
	"PATH", "HOME", "USER", "TMPDIR", "LANG",
	"XDG_CONFIG_HOME", "GIT_CONFIG_GLOBAL", "GIT_CONFIG_SYSTEM", "GIT_CONFIG_NOSYSTEM",
}

// isolatedBaselineEnv names the minimal parent variables isolated read-only
// VCS tool calls inherit (no XDG_CONFIG_HOME or GIT_CONFIG_* inheritance).
var isolatedBaselineEnv = []string{
	"PATH", "HOME", "USER", "TMPDIR", "LANG",
}

// windowsBaselineEnv extends the baseline on Windows.
var windowsBaselineEnv = []string{
	"SYSTEMROOT", "TEMP", "TMP", "PATHEXT", "USERPROFILE",
	"COMSPEC", "LOCALAPPDATA", "APPDATA", "HOMEDRIVE", "HOMEPATH",
}

// BuildHostEnv returns the complete environment of a host Git launch on goos:
// each baseline name that lookup reports as set, plus owned NAME=VALUE entries,
// sorted. It is never nil.
func BuildHostEnv(goos string, lookup func(string) (string, bool), owned ...string) []string {
	return buildEnv(hostBaselineEnv, goos, lookup, owned...)
}

// BuildIsolatedReadOnlyEnv returns a config-isolated environment for read-only
// VCS tool launches on goos: minimal process basics plus GIT_CONFIG_NOSYSTEM=1,
// GIT_CONFIG_GLOBAL=<devNull>, GIT_ATTR_NOSYSTEM=1, GIT_TERMINAL_PROMPT=0,
// GIT_PAGER=cat, GIT_NO_LAZY_FETCH=1, and LC_ALL=C.
func BuildIsolatedReadOnlyEnv(goos string, lookup func(string) (string, bool)) []string {
	devNull := "/dev/null"
	if goos == "windows" {
		devNull = "NUL"
	}
	return buildEnv(isolatedBaselineEnv, goos, lookup,
		"GIT_ATTR_NOSYSTEM=1",
		"GIT_CONFIG_GLOBAL="+devNull,
		"GIT_CONFIG_NOSYSTEM=1",
		"GIT_LITERAL_PATHSPECS=1",
		"GIT_NO_LAZY_FETCH=1",
		"GIT_PAGER=cat",
		"GIT_TERMINAL_PROMPT=0",
		"LC_ALL=C",
	)
}

// IsolatedReadOnlyEnv builds the config-isolated read-only VCS environment from
// the current process environment.
func IsolatedReadOnlyEnv() []string {
	return BuildIsolatedReadOnlyEnv(runtime.GOOS, os.LookupEnv)
}

func buildEnv(base []string, goos string, lookup func(string) (string, bool), owned ...string) []string {
	names := base
	if goos == "windows" {
		names = append(slices.Clone(base), windowsBaselineEnv...)
	}
	env := make([]string, 0, len(names)+len(owned))
	for _, name := range names {
		if value, ok := lookup(name); ok {
			env = append(env, name+"="+value)
		}
	}
	env = append(env, owned...)
	slices.Sort(env)
	return env
}

// SanitizeText makes one Git-derived string safe for error messages and logs:
// invalid UTF-8 becomes U+FFFD and every non-graphic rune (control, format,
// bidi, newlines, tabs) is visibly escaped.
func SanitizeText(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	for len(s) > 0 {
		r, size := utf8.DecodeRuneInString(s)
		if r == utf8.RuneError && size == 1 {
			b.WriteRune(utf8.RuneError)
			s = s[1:]
			continue
		}
		if r == ' ' || (unicode.IsGraphic(r) && !unicode.Is(unicode.Cf, r)) {
			b.WriteRune(r)
		} else {
			q := strconv.QuoteRuneToGraphic(r)
			b.WriteString(q[1 : len(q)-1])
		}
		s = s[size:]
	}
	return b.String()
}
