package hostgit

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
)

const (
	// FilterAndIncludeConfigPattern matches repository-local content filter
	// drivers and config includes (used by startup git context capture).
	FilterAndIncludeConfigPattern = `^(filter\..*\.(clean|process)|include\.path|includeif\..*\.path)$`

	// RestrictedLocalConfigPattern matches repository-local or worktree config
	// directives that can include external files or execute arbitrary commands.
	// core.hooksPath and core.fsmonitor are absent on purpose: ReadOnlyPrefix
	// overrides both on every call, and refusing them would disable the tools in
	// ordinary repositories (husky, this one's own .githooks, scalar).
	RestrictedLocalConfigPattern = `^(filter\..*\.(clean|smudge|process)|include\.path|includeif\..*\.path|diff\.external|diff\..*\.(textconv|command|cachetextconv|driver)|core\.(sshcommand|askpass|pager|editor|alternateeditor)|credential(\..*)?\.(helper|askpass)|gpg(\..*)?\.program|pager\..*)$`
)

// CapWriter retains the first Max bytes written to it, counts every newline in
// every Write (including discarded bytes), and always reports len(p) so the
// child never sees a broken pipe.
type CapWriter struct {
	Max       int
	buf       []byte
	Lines     int
	Truncated bool
}

// Write records p up to Max bytes and counts newlines across the full stream.
func (w *CapWriter) Write(p []byte) (int, error) {
	w.Lines += bytes.Count(p, []byte{'\n'})
	if room := w.Max - len(w.buf); room >= len(p) {
		w.buf = append(w.buf, p...)
	} else {
		if room > 0 {
			w.buf = append(w.buf, p[:room]...)
		}
		if len(p) > 0 {
			w.Truncated = true
		}
	}
	return len(p), nil
}

// String returns the retained bytes as a string.
func (w *CapWriter) String() string { return string(w.buf) }

// CompleteLines returns the complete, newline-terminated lines retained by w.
// A cut trailing fragment without a newline is dropped.
func CompleteLines(w *CapWriter) []string {
	s := w.String()
	i := strings.LastIndexByte(s, '\n')
	if i < 0 {
		return nil
	}
	return strings.Split(s[:i], "\n")
}

// ExitError represents a Git command that ran and exited nonzero. Stderr is
// capped and control-safe.
type ExitError struct {
	Args   []string
	Code   int
	Stderr string
}

// Error formats the exit status and sanitized stderr.
func (e *ExitError) Error() string {
	return fmt.Sprintf("git %s: exit status %d: %s", strings.Join(e.Args, " "), e.Code, e.Stderr)
}

// IsNotRepository reports Git's stable LC_ALL=C refusal outside a work tree.
func IsNotRepository(err error) bool {
	var exit *ExitError
	return errors.As(err, &exit) && exit.Code == 128 && strings.HasPrefix(exit.Stderr, "fatal: not a git repository")
}

// LocalConfigViolation reports a restricted key found in repository local or
// worktree config scope.
type LocalConfigViolation struct {
	Key      string
	Worktree bool
}

// SafeConfigKey formats a Git config key safely for errors and model-facing
// messages: any subsection segment (section.<subsection>.var) is collapsed to
// "<redacted>" so embedded URL credentials or oversized subsection names in
// .git/config can never leak or blow past output bounds, and the result is
// control-safe and capped at 128 bytes.
func SafeConfigKey(key string) string {
	const maxLen = 128
	if first := strings.IndexByte(key, '.'); first > 0 {
		if last := strings.LastIndexByte(key, '.'); last > first {
			key = key[:first] + ".<redacted>" + key[last:]
		}
	}
	clean := SanitizeText(key)
	if len(clean) > maxLen {
		return TruncateUTF8(clean, maxLen-3) + "..."
	}
	return clean
}

// Error describes the refused local/worktree config key.
func (e *LocalConfigViolation) Error() string {
	scope := "repository-local"
	if e.Worktree {
		scope = "worktree"
	}
	return fmt.Sprintf("git: %s config defines restricted key %s", scope, SafeConfigKey(e.Key))
}

// RelocatedWorktreeError reports a repository whose core.worktree relocates
// the work tree away from the repository discovered from the workspace root.
type RelocatedWorktreeError struct {
	Toplevel   string
	Discovered string
}

// Error describes the worktree relocation refusal.
func (e *RelocatedWorktreeError) Error() string {
	return fmt.Sprintf("git rev-parse: toplevel %q is not the repository discovered from the workspace (%q)",
		SanitizeText(e.Toplevel), SanitizeText(e.Discovered))
}

// RepoLayout holds the verified repository toplevel and workspace-relative
// slash-terminated prefix ("" when the workspace is the repository root).
type RepoLayout struct {
	Toplevel string
	Prefix   string
}

// NearestGitEntry returns the closest directory at or above root containing a
// .git entry (directory or gitfile), or "" when none exists up to the root.
func NearestGitEntry(root string) string {
	for dir := root; ; {
		if _, err := os.Lstat(filepath.Join(dir, ".git")); err == nil {
			return dir
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return ""
		}
		dir = parent
	}
}

// WorkspacePrefix computes the slash-terminated path of root below toplevel,
// or "" at the repository root. It rejects a non-absolute or uncleaned
// toplevel and a root outside it.
func WorkspacePrefix(toplevel, root string) (string, error) {
	if !filepath.IsAbs(toplevel) || filepath.Clean(toplevel) != toplevel {
		return "", fmt.Errorf("git rev-parse: toplevel %q is not an absolute clean path", SanitizeText(toplevel))
	}
	rel, err := filepath.Rel(toplevel, root)
	if err != nil {
		return "", fmt.Errorf("git rev-parse: workspace is not under toplevel: %w", err)
	}
	if rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("git rev-parse: toplevel %q does not contain the workspace", SanitizeText(toplevel))
	}
	if rel == "." {
		return "", nil
	}
	return filepath.ToSlash(rel) + "/", nil
}

// Run executes one hardened Git command with capped stdout/stderr and WaitDelay.
func Run(ctx context.Context, opts CommandOptions, maxStdout int, args ...string) (*CapWriter, error) {
	if opts.WaitDelay <= 0 {
		opts.WaitDelay = DefaultWaitDelay
	}
	cmd, err := CommandWithOptions(ctx, opts, args...)
	if err != nil {
		return nil, fmt.Errorf("git %s: %w", strings.Join(args, " "), err)
	}
	if maxStdout <= 0 {
		maxStdout = 64 * 1024
	}
	stdout := &CapWriter{Max: maxStdout}
	stderr := &CapWriter{Max: DefaultStderrCap}
	cmd.Stdout, cmd.Stderr = stdout, stderr
	cmd.WaitDelay = opts.WaitDelay
	err = cmd.Run()
	if err == nil {
		return stdout, nil
	}
	if ctxErr := ctx.Err(); ctxErr != nil {
		return nil, fmt.Errorf("git %s: %w", strings.Join(args, " "), ctxErr)
	}
	var exit *exec.ExitError
	if errors.As(err, &exit) {
		return nil, &ExitError{
			Args:   slices.Clone(args),
			Code:   exit.ExitCode(),
			Stderr: SanitizeText(strings.TrimSpace(stderr.String())),
		}
	}
	return nil, fmt.Errorf("git %s: %w", strings.Join(args, " "), err)
}

// StreamWithInput executes one hardened Git command with optional stdin and
// streams its stdout to consume while capping stderr and honoring WaitDelay.
// If consume returns an error before EOF, the child process context is canceled
// so the subprocess exits promptly without hanging on a full stdout pipe.
func StreamWithInput(ctx context.Context, opts CommandOptions, stdin io.Reader, consume func(io.Reader) error, args ...string) error {
	if consume == nil {
		return errors.New("git: nil stdout consumer")
	}
	if opts.WaitDelay <= 0 {
		opts.WaitDelay = DefaultWaitDelay
	}
	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	cmd, err := CommandWithOptions(runCtx, opts, args...)
	if err != nil {
		return fmt.Errorf("git %s: %w", strings.Join(args, " "), err)
	}
	if stdin != nil {
		cmd.Stdin = stdin
	}
	stderr := &CapWriter{Max: DefaultStderrCap}
	cmd.Stderr = stderr
	cmd.WaitDelay = opts.WaitDelay
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return fmt.Errorf("git %s: %w", strings.Join(args, " "), err)
	}
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("git %s: %w", strings.Join(args, " "), err)
	}
	consumeErr := consume(stdout)
	if consumeErr != nil {
		cancel()
	}
	waitErr := cmd.Wait()
	if consumeErr != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return fmt.Errorf("git %s: %w", strings.Join(args, " "), ctxErr)
		}
		return consumeErr
	}
	if waitErr == nil {
		return nil
	}
	if ctxErr := ctx.Err(); ctxErr != nil {
		return fmt.Errorf("git %s: %w", strings.Join(args, " "), ctxErr)
	}
	var exit *exec.ExitError
	if errors.As(waitErr, &exit) {
		return &ExitError{
			Args:   slices.Clone(args),
			Code:   exit.ExitCode(),
			Stderr: SanitizeText(strings.TrimSpace(stderr.String())),
		}
	}
	return fmt.Errorf("git %s: %w", strings.Join(args, " "), waitErr)
}

// VerifyRepository validates that opts.Workspace lies inside a non-bare,
// non-relocated Git working tree discovered from opts.Workspace.
func VerifyRepository(ctx context.Context, opts CommandOptions) (RepoLayout, error) {
	out, err := Run(ctx, opts, DefaultStderrCap, "rev-parse", "--show-toplevel")
	if err != nil {
		return RepoLayout{}, err
	}
	raw := out.String()
	if out.Truncated || !strings.HasSuffix(raw, "\n") || strings.IndexByte(raw, 0) >= 0 {
		return RepoLayout{}, errors.New("git rev-parse: malformed toplevel output")
	}
	toplevel := filepath.FromSlash(strings.TrimSuffix(raw, "\n"))
	if filepath.IsAbs(toplevel) && filepath.Clean(toplevel) == toplevel {
		if discovered := NearestGitEntry(opts.Workspace); discovered != toplevel {
			return RepoLayout{}, &RelocatedWorktreeError{Toplevel: toplevel, Discovered: discovered}
		}
	}
	prefix, err := WorkspacePrefix(toplevel, opts.Workspace)
	if err != nil {
		return RepoLayout{}, err
	}
	return RepoLayout{Toplevel: toplevel, Prefix: prefix}, nil
}

// CheckLocalConfig inspects repository config using `git config --null
// --show-scope --name-only --get-regexp <pattern>` and reports the first key
// defined in local or worktree scope. maxStdout caps the config output read
// (<= 0 defaults to 256 KiB). Truncated or malformed output fails closed.
// Exit code 1 (no matches) returns ("", false, nil).
func CheckLocalConfig(ctx context.Context, opts CommandOptions, maxStdout int, pattern string) (key string, worktree bool, err error) {
	if maxStdout <= 0 {
		maxStdout = 256 * 1024
	}
	out, err := Run(ctx, opts, maxStdout, "config", "--null", "--show-scope", "--name-only", "--get-regexp", pattern)
	if err != nil {
		var exit *ExitError
		if errors.As(err, &exit) && exit.Code == 1 {
			return "", false, nil
		}
		return "", false, err
	}
	raw := out.String()
	if out.Truncated || !strings.HasSuffix(raw, "\x00") {
		return "", false, errors.New("git config: incomplete local-config safety precheck")
	}
	fields := strings.Split(strings.TrimSuffix(raw, "\x00"), "\x00")
	if len(fields)%2 != 0 {
		return "", false, errors.New("git config: malformed local-config safety precheck")
	}
	for i := 0; i < len(fields); i += 2 {
		scope, k := fields[i], fields[i+1]
		if k == "" {
			return "", false, errors.New("git config: missing local-config key")
		}
		switch scope {
		case "local", "worktree":
			return k, scope == "worktree", nil
		case "system", "global", "command":
		default:
			return "", false, errors.New("git config: unknown config scope")
		}
	}
	return "", false, nil
}

// PrepareReadOnly verifies Git availability, the 2.45+ version floor,
// repository identity (no bare/relocated worktrees), and the absence of
// restricted local/worktree config directives. Callers may pass the returned
// CommandOptions to one or more read-only Run calls.
func PrepareReadOnly(ctx context.Context, gitPath, root string) (CommandOptions, RepoLayout, error) {
	if gitPath == "" {
		gitPath = "git"
	}
	if !filepath.IsAbs(gitPath) {
		if _, err := exec.LookPath(gitPath); err != nil {
			return CommandOptions{}, RepoLayout{}, fmt.Errorf("git: %w", err)
		}
	}
	opts := CommandOptions{
		GitPath:    gitPath,
		Workspace:  root,
		Dir:        root,
		Env:        IsolatedReadOnlyEnv(),
		Prefix:     ReadOnlyPrefix,
		MinVersion: MinReadOnlyVersion,
		WaitDelay:  DefaultWaitDelay,
	}
	layout, err := VerifyRepository(ctx, opts)
	if err != nil {
		return CommandOptions{}, RepoLayout{}, err
	}
	key, worktree, err := CheckLocalConfig(ctx, opts, 0, RestrictedLocalConfigPattern)
	if err != nil {
		return CommandOptions{}, RepoLayout{}, err
	}
	if key != "" {
		return CommandOptions{}, RepoLayout{}, &LocalConfigViolation{Key: key, Worktree: worktree}
	}
	return opts, layout, nil
}

// RunReadOnly runs PrepareReadOnly followed by one bounded read-only Git
// command.
func RunReadOnly(ctx context.Context, gitPath, root string, maxStdout int, args ...string) (*CapWriter, RepoLayout, error) {
	opts, layout, err := PrepareReadOnly(ctx, gitPath, root)
	if err != nil {
		return nil, RepoLayout{}, err
	}
	out, err := Run(ctx, opts, maxStdout, args...)
	if err != nil {
		return nil, layout, err
	}
	return out, layout, nil
}
