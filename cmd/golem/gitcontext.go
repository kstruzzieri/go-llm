package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"
)

// gitContextEnv is the environment of the read-only Git snapshot capture
// (#354 D5, #623): the host-git baseline, GIT_TERMINAL_PROMPT=0, LC_ALL=C so
// the "not a git repository" exit is classified from stable text (gettext
// ignores LANGUAGE under the C locale), and GIT_NO_LAZY_FETCH=1 so missing
// objects fail capture instead of fetching from repository-configured
// remotes. Config injection and discovery overrides never reach capture: the
// baseline does not include them. It keeps the user's own trust roots
// (GIT_CONFIG_GLOBAL/SYSTEM/NOSYSTEM, XDG_CONFIG_HOME), which carry
// safe.directory, so trusted configuration and dubious-ownership protection
// keep working.
func gitContextEnv() []string {
	return buildHostGitEnv(runtime.GOOS, os.LookupEnv, "GIT_TERMINAL_PROMPT=0", "LC_ALL=C", "GIT_NO_LAZY_FETCH=1")
}

// Git context render contract (#354 D3, D7). gitContextMaxBytes caps the
// untrusted BODY between the two fences (framing excluded, matching
// projectContextBlock's convention) and is the component's share of the 16 KiB
// injected-context budget. gitContextCommits is how many commits capture asks
// for; the renderer never assumes it received that many.
const (
	gitContextMaxBytes = 4 * 1024
	gitContextCommits  = 5

	// gitContextMinCommitBytes is the smallest remaining budget worth spending
	// on a visibly truncated commit line ("%h %cs " is 19 bytes, plus the
	// truncation marker and a few subject bytes); below it the commit is
	// counted as omitted instead.
	gitContextMinCommitBytes = 48
	gitContextTruncatedMark  = " [truncated]"
)

// gitState is one parsed repository snapshot. Toplevel is validated capture
// state and is never rendered: the model needs relative paths only, and an
// absolute checkout path discloses host directory names. Entries and Commits
// are the retained records; TotalEntries and TotalCommits are the exact counts
// the capture observed, which may exceed what was retained.
type gitState struct {
	Toplevel     string
	Prefix       string
	Branch       string
	Entries      []string
	TotalEntries int
	Commits      []string
	TotalCommits int
	Unborn       bool
}

// gitContextText makes one Git-derived value safe for the prompt and the
// terminal: invalid UTF-8 becomes U+FFFD, every non-graphic rune (C0, DEL, C1,
// bidi and other format controls, tabs and newlines included) is visibly
// escaped with strconv.QuoteToGraphic's convention, and both injected-context
// fence sentinels are neutralized. Ordinary Unicode stays readable.
func gitContextText(s string) string {
	return neutralizeFence(escapeNonGraphic(s))
}

// gitOmissionLine reports records that did not fit; "" when nothing was omitted.
func gitOmissionLine(n int, singular, plural string) string {
	if n <= 0 {
		return ""
	}
	return fmt.Sprintf("[... %d more %s omitted]", n, pluralNoun(n, singular, plural))
}

// gitOmissionCost is the body bytes gitOmissionLine(n, ...) will need,
// newline included; 0 when n is 0. Non-decreasing in n, which is what lets
// the record loops reserve it greedily.
func gitOmissionCost(n int, singular, plural string) int {
	if n <= 0 {
		return 0
	}
	return len(gitOmissionLine(n, singular, plural)) + 1
}

func pluralNoun(n int, singular, plural string) string {
	if n == 1 {
		return singular
	}
	return plural
}

// gitTruncateVisible cuts line to at most maxBytes on a rune boundary and, when
// there is room, marks the cut so the model knows the value is incomplete.
func gitTruncateVisible(line string, maxBytes int) string {
	if maxBytes <= len(gitContextTruncatedMark) {
		return truncateProjectContextPrefix(line, maxBytes)
	}
	return truncateProjectContextPrefix(line, maxBytes-len(gitContextTruncatedMark)) + gitContextTruncatedMark
}

// gitContextBody renders a bounded Git payload; framing belongs to the combined publisher.
func gitContextBody(st gitState, maxBytes int, lead string) (bodyText string, payloadBytes int) {
	var body strings.Builder
	used := 0
	emit := func(line string) {
		body.WriteString(line)
		body.WriteByte('\n')
		used += len(line) + 1
	}
	if lead != "" {
		emit(lead)
	}
	fit := func(line string, limit int) string {
		if used+len(line)+1 <= limit {
			return line
		}
		return gitTruncateVisible(line, limit-used-1)
	}

	// The working-tree section is reserved up front: its header and the
	// worst-case omission line (every entry omitted) must always fit, or the
	// entry count could not be reported exactly.
	treeHeader := "working tree:"
	if st.TotalEntries == 0 {
		treeHeader = "working tree: clean"
	}
	commitsLimit := maxBytes - (len(treeHeader) + 1 + gitOmissionCost(st.TotalEntries, "status entry", "status entries"))
	commitHeader := "recent commits (newest first):"
	if st.TotalCommits == 0 {
		commitHeader += " (none)"
	}
	// Metadata must also leave the commit header and its worst-case omission
	// line intact. A long prefix leaves at least a labeled, visibly truncated
	// branch; neither metadata value may consume a later mandatory line.
	metadataLimit := commitsLimit - (len(commitHeader) + 1 + gitOmissionCost(st.TotalCommits, "commit", "commits"))
	branch := "branch: " + gitContextText(st.Branch)
	branchReserve := min(len(branch), len("branch:")+len(gitContextTruncatedMark)) + 1

	if st.Prefix != "" {
		emit(fit("prefix: "+gitContextText(st.Prefix)+" (workspace root; file tools can only access paths under this prefix; strip it for file-tool paths)", metadataLimit-branchReserve))
	}
	emit(fit(branch, metadataLimit))
	emit(commitHeader)

	if st.TotalCommits > 0 {
		rendered := 0
		for i, c := range st.Commits {
			line := gitContextText(c)
			rest := st.TotalCommits - (i + 1)
			avail := commitsLimit - used - gitOmissionCost(rest, "commit", "commits")
			if len(line)+1 > avail {
				if avail < gitContextMinCommitBytes {
					break // this and every later commit are counted as omitted
				}
				line = gitTruncateVisible(line, avail-1)
			}
			emit(line)
			rendered++
		}
		if line := gitOmissionLine(st.TotalCommits-rendered, "commit", "commits"); line != "" {
			emit(line)
		}
	}

	emit(treeHeader)
	rendered := 0
	for i, e := range st.Entries {
		line := gitContextText(e)
		rest := st.TotalEntries - (i + 1)
		if used+len(line)+1+gitOmissionCost(rest, "status entry", "status entries") > maxBytes {
			break
		}
		emit(line)
		rendered++
	}
	if line := gitOmissionLine(st.TotalEntries-rendered, "status entry", "status entries"); line != "" {
		emit(line)
	}

	// Defensive backstop only: the accounting above keeps used <= maxBytes for
	// every budget that can hold the fixed lines.
	payload := body.String()
	if len(payload) > maxBytes {
		payload = truncateProjectContextPrefix(payload, maxBytes)
	}
	return payload, len(payload)
}

// gitContextNotice is the human summary shared by the startup notice and the
// refresh report: branch, entry count or "clean", recent commit count. Counts are the
// exact observed totals, not the retained record counts, and the branch text
// is control-safe: displayField caps mark floods and escapes non-graphic runes,
// and fence sentinels are neutralized as in the prompt.
func gitContextNotice(st gitState) string {
	tree := "clean"
	if st.TotalEntries > 0 {
		tree = fmt.Sprintf("%d %s", st.TotalEntries, pluralNoun(st.TotalEntries, "status entry", "status entries"))
	}
	return fmt.Sprintf("%s, %s, %d recent %s", neutralizeFence(displayField(st.Branch)), tree, st.TotalCommits, pluralNoun(st.TotalCommits, "commit", "commits"))
}

// Capture bounds (#354 D4, D6). gitContextRawCap is a variable so tests can
// lower it and prove the exact-count contract; production never changes it.
// Every stdout writer keeps at most the cap while counting every newline it
// receives, so Git writes to completion (never a broken pipe) and totals stay
// exact without retaining the tail. gitContextTimeout is the one execution
// deadline shared by all four calls; gitContextWaitDelay closes inherited
// pipes after cancellation so a grandchild cannot hold the capture open.
var gitContextRawCap = 256 * 1024

const (
	gitContextStderrCap = 4 * 1024
	gitContextTimeout   = 2 * time.Second
	gitContextWaitDelay = 100 * time.Millisecond
)

// capWriter retains the first max bytes written to it, counts every newline in
// every Write (including discarded bytes), and always reports the full length
// so the producer never sees a short write.
type capWriter struct {
	max       int
	buf       []byte
	Lines     int
	Truncated bool
}

func (w *capWriter) Write(p []byte) (int, error) {
	w.Lines += bytes.Count(p, []byte{'\n'})
	if room := w.max - len(w.buf); room >= len(p) {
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

func (w *capWriter) String() string { return string(w.buf) }

// gitContextAbsence says why a capture produced no block. Startup silences both
// absence cases; refresh clears the old block and reports which one it was.
type gitContextAbsence uint8

const (
	gitContextPresent gitContextAbsence = iota
	gitContextNotRepository
	gitContextGitUnavailable
)

// gitContextSnapshot is one capture result: the rendered block and its body
// byte count for the shared budget, the parsed state behind them, and the
// absence reason when Block is empty.
type gitContextSnapshot struct {
	Block        string
	PayloadBytes int
	State        gitState
	Absence      gitContextAbsence
}

// gitExitError is a Git command that ran and exited nonzero. Stderr is capped
// and control-safe, so the error can be shown to the user as-is.
type gitExitError struct {
	args   []string
	code   int
	stderr string
}

func (e *gitExitError) Error() string {
	return fmt.Sprintf("git %s: exit status %d: %s", strings.Join(e.args, " "), e.code, e.stderr)
}

// runGit runs one read-only Git command with argv only: no shell, no stdin,
// cmd.Dir=root, the capture environment, capped stdout/stderr, and a pipe
// grace of gitContextWaitDelay after ctx ends. The command is built by
// hostGitCommand, so it carries the host git prefix, refuses a git inside
// the workspace or older than 2.38, and runs the resolved executable; such a
// refusal is returned wrapped, with args excluding the prefix. Context errors are surfaced
// through errors.Is; a start failure wraps exec's error (so exec.ErrNotFound
// stays visible); a nonzero exit becomes *gitExitError.
func runGit(ctx context.Context, gitPath, root string, args ...string) (*capWriter, error) {
	// Older Git may ignore the environment guard; an unsupported option
	// instead rejects capture before any repository command runs.
	args = append([]string{"--no-lazy-fetch"}, args...)
	cmd, err := hostGitCommand(ctx, gitPath, root, root, gitContextEnv(), args...)
	if err != nil {
		return nil, fmt.Errorf("git %s: %w", strings.Join(args, " "), err)
	}
	stdout := &capWriter{max: gitContextRawCap}
	stderr := &capWriter{max: gitContextStderrCap}
	cmd.Stdout, cmd.Stderr = stdout, stderr
	cmd.WaitDelay = gitContextWaitDelay
	err = cmd.Run()
	if err == nil {
		return stdout, nil
	}
	if ctxErr := ctx.Err(); ctxErr != nil {
		return nil, fmt.Errorf("git %s: %w", strings.Join(args, " "), ctxErr)
	}
	var exit *exec.ExitError
	if errors.As(err, &exit) {
		return nil, &gitExitError{args: args, code: exit.ExitCode(), stderr: gitContextText(strings.TrimSpace(stderr.String()))}
	}
	return nil, fmt.Errorf("git %s: %w", strings.Join(args, " "), err)
}

// completeLines returns the complete, newline-terminated lines retained by w.
// A cut trailing fragment is dropped: it is counted by w.Lines only if its
// newline was seen, which by definition it was not.
func completeLines(w *capWriter) []string {
	s := w.String()
	i := strings.LastIndexByte(s, '\n')
	if i < 0 {
		return nil
	}
	return strings.Split(s[:i], "\n")
}

// gitNotRepository classifies the one silent capture failure: Git's stable
// LC_ALL=C refusal outside a work tree. The message must be the whole of
// Git's output (stderr is trimmed, so it starts the text): a refusal that only
// quotes the phrase, such as one naming a workspace directory called "not a
// git repository", stays an error. Bare repositories, dubious ownership,
// and corruption exit 128 with different text and stay errors.
func gitNotRepository(err error) bool {
	var exit *gitExitError
	return errors.As(err, &exit) && exit.code == 128 && strings.HasPrefix(exit.stderr, "fatal: not a git repository")
}

// workspacePrefix computes the slash-terminated path of root below toplevel,
// or "" at the repository root. It rejects a non-absolute toplevel and a root
// outside it; a valid child named "..foo" is not outside.
func workspacePrefix(toplevel, root string) (string, error) {
	if !filepath.IsAbs(toplevel) || filepath.Clean(toplevel) != toplevel {
		return "", fmt.Errorf("git rev-parse: toplevel %q is not an absolute clean path", gitContextText(toplevel))
	}
	rel, err := filepath.Rel(toplevel, root)
	if err != nil {
		return "", fmt.Errorf("git rev-parse: workspace is not under toplevel: %w", err)
	}
	if rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("git rev-parse: toplevel %q does not contain the workspace", gitContextText(toplevel))
	}
	if rel == "." {
		return "", nil
	}
	return filepath.ToSlash(rel) + "/", nil
}

// nearestGitEntry returns the closest directory at or above root that holds a
// .git entry (a directory, or the gitfile of a linked worktree or submodule),
// or "" when none exists up to the filesystem root. It is the repository Git
// itself would discover from root.
func nearestGitEntry(root string) string {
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

// gitLocalFilterDriver reports the first content filter driver
// (filter.<name>.clean or .process) or config include (include.path,
// includeIf.<condition>.path) defined in the repository's local or worktree
// config scope, as git printed it (uncleaned), or "" when there is none; the
// caller tells them apart by the key's include. prefix. An include is refused
// because local config is read-only to a sandboxed command but an included
// file may not be, and this precheck and status are separate processes.
// Global, system and command definitions (git-lfs installs there) are the
// user's own trust roots and are not reported. `git config --get-regexp`
// exits 1 when nothing matches. worktree says the key is in the worktree's
// config.
func gitLocalFilterDriver(ctx context.Context, gitPath, root string) (key string, worktree bool, err error) {
	out, err := runGit(ctx, gitPath, root, "--no-pager", "config", "--null", "--show-scope", "--name-only", "--get-regexp", `^(filter\..*\.(clean|process)|include\.path|includeif\..*\.path)$`)
	if err != nil {
		var exit *gitExitError
		if errors.As(err, &exit) && exit.code == 1 {
			return "", false, nil
		}
		return "", false, err
	}
	// This is a safety precheck: a retained prefix cannot establish that no
	// local driver exists. NUL-delimited scope/key pairs avoid interpreting
	// whitespace in subsection names or newlines in values as record bounds.
	raw := out.String()
	if out.Truncated || !strings.HasSuffix(raw, "\x00") {
		return "", false, errors.New("git config: incomplete filter-driver precheck")
	}
	fields := strings.Split(strings.TrimSuffix(raw, "\x00"), "\x00")
	if len(fields)%2 != 0 {
		return "", false, errors.New("git config: malformed filter-driver precheck")
	}
	for i := 0; i < len(fields); i += 2 {
		scope, key := fields[i], fields[i+1]
		if key == "" {
			return "", false, errors.New("git config: missing filter-driver key")
		}
		switch scope {
		case "local", "worktree":
			return key, scope == "worktree", nil
		case "system", "global", "command":
		default:
			return "", false, errors.New("git config: unknown filter-driver scope")
		}
	}
	return "", false, nil
}

// The kinds of a gitContextError that are not a failed git command.
const (
	gitRefusedInclude   = "include"   // the local or worktree config includes another file
	gitRefusedFilter    = "filter"    // the local or worktree config defines a content filter driver
	gitRefusedRelocated = "relocated" // core.worktree moves the work tree off the discovered repository
	gitTooOld           = "version"   // git is older than the --no-lazy-fetch floor below
	gitTimedOut         = "timeout"   // the shared deadline expired
)

// gitLazyFetchMajor.gitLazyFetchMinor is the first Git to accept
// --no-lazy-fetch, which every capture call passes.
const gitLazyFetchMajor, gitLazyFetchMinor = 2, 45

// gitContextError is a failed git context load: the git step that failed
// (log, or status for every step before it), or a kind that names the cause:
// for a refused local config, what it holds (key, as git printed it) and
// where; for an old git, its parsed version. Its text and chain are err's.
type gitContextError struct {
	err          error
	log          bool
	kind         string // a git* kind above; "" when a git command failed
	worktree     bool   // the refused key is in the worktree's config
	key          string
	major, minor int
}

func (e *gitContextError) Error() string { return e.err.Error() }
func (e *gitContextError) Unwrap() error { return e.err }

// gitContextProblem is the startup entry for a failed load (rows B13, B14).
// Git's own output is never shown, so it has no detail; a refused key is
// cleaned, and a version is rebuilt from its parsed numbers.
func gitContextProblem(err error) attentionEntry {
	ge := &gitContextError{}
	if !errors.As(err, &ge) {
		ge = &gitContextError{err: err}
	}
	e := attentionEntry{consequence: "Golem works without git status in its prompt."}
	noGit := keep("-no-git-context")
	switch ge.kind {
	case gitRefusedInclude, gitRefusedFilter:
		config, edit := "the repository's local config", "git config --local -e"
		if ge.worktree {
			config, edit = "the worktree's config", "git config --worktree -e"
		}
		what := " includes another file"
		if ge.kind == gitRefusedFilter {
			what = " defines a content filter driver"
		}
		e.headline = parts("git context is off: " + config + what)
		e.reason = parts("It sets ", field(ge.key), ".")
		e.fix = parts("run ", keep(edit), " and remove the setting, or pass ", noGit)
	case gitRefusedRelocated:
		e.headline = parts("git context is off: the repository's config moves the work tree (", keep("core.worktree"), ")")
		e.fix = parts("find the setting with ", keep("git config --show-origin --get core.worktree"), " and remove it from that config, or pass ", noGit)
	case gitTooOld:
		e.headline = parts(fmt.Sprintf("git context is off: Git %d.%d is older than %d.%d", ge.major, ge.minor, gitLazyFetchMajor, gitLazyFetchMinor))
		e.fix = parts(fmt.Sprintf("install Git %d.%d or later, or pass ", gitLazyFetchMajor, gitLazyFetchMinor), noGit)
	case gitTimedOut:
		e.headline = parts("git context is off: git did not answer in time")
		e.fix = parts("run golem again, or pass ", noGit)
	default:
		step := "git status"
		if ge.log {
			step = "git log"
		}
		e.headline = parts("git context is off: " + step + " failed")
		e.fix = parts("run ", keep(step), " in the workspace to see why, or pass ", noGit)
	}
	return e
}

// oldGit reports the version of the git at gitPath when it is older than
// the --no-lazy-fetch floor; failed, the first capture
// call's error, is then that rejection. Only that failure path calls it, so
// a healthy capture never pays for it. A git refused as older than 2.38
// already carries its version; a git that ran and exited nonzero is asked
// with git --version, whose text is parsed, never shown.
func oldGit(ctx context.Context, gitPath, root string, failed error) (major, minor int, ok bool) {
	if hv := (*hostGitVersionError)(nil); errors.As(failed, &hv) {
		return hv.major, hv.minor, hv.parsed
	}
	if ge := (*gitExitError)(nil); !errors.As(failed, &ge) {
		return 0, 0, false
	}
	cmd, err := hostGitCommand(ctx, gitPath, root, root, gitContextEnv(), "--version")
	if err != nil {
		return 0, 0, false
	}
	out := &capWriter{max: gitContextStderrCap}
	cmd.Stdout = out
	cmd.WaitDelay = gitContextWaitDelay
	if cmd.Run() != nil {
		return 0, 0, false
	}
	major, minor, err = parseGitVersion(out.String())
	return major, minor, err == nil && (major < gitLazyFetchMajor || (major == gitLazyFetchMajor && minor < gitLazyFetchMinor))
}

// loadGitContext captures the repository snapshot for the workspace at root
// with up to four bounded Git calls under one shared deadline. A workspace outside
// any work tree and a missing Git executable are absences, not errors; every
// other failure (deadline, dubious ownership, bare or corrupt repository,
// malformed output, other nonzero exit) is returned as an error and the caller
// decides whether to warn or retain a previous block.
func loadGitContext(ctx context.Context, gitPath, root string) (snap gitContextSnapshot, err error) {
	// Every failure names its step for the startup problem; until git log
	// runs, that step is status.
	logStep := false
	defer func() {
		if ge := (*gitContextError)(nil); err != nil && !errors.As(err, &ge) {
			ge = &gitContextError{err: err, log: logStep}
			if errors.Is(err, context.DeadlineExceeded) {
				ge.kind = gitTimedOut
			}
			err = ge
		}
	}()
	// Executable availability is decided here, before any process starts: a
	// start failure after this point is a genuine error. (A vanished
	// workspace also fails at start with fs.ErrNotExist, and Go reports the
	// child's chdir failure against the binary's path, so the two cannot be
	// told apart after the fact.)
	if _, err := exec.LookPath(gitPath); err != nil {
		return gitContextSnapshot{Absence: gitContextGitUnavailable}, nil
	}
	ctx, cancel := context.WithTimeout(ctx, gitContextTimeout)
	defer cancel()

	out, err := runGit(ctx, gitPath, root, "--no-pager", "rev-parse", "--show-toplevel")
	switch {
	case err == nil:
	case gitNotRepository(err):
		return gitContextSnapshot{Absence: gitContextNotRepository}, nil
	default:
		if major, minor, ok := oldGit(ctx, gitPath, root, err); ok {
			return gitContextSnapshot{}, &gitContextError{err: err, kind: gitTooOld, major: major, minor: minor}
		}
		return gitContextSnapshot{}, err
	}
	// Repository identity is never inferred from a partial path: the value
	// must be complete and newline-terminated. An embedded newline is a legal
	// path byte, so only the final terminator is removed. A NUL is never a
	// path byte: output holding one is malformed, not a relocation.
	raw := out.String()
	if out.Truncated || !strings.HasSuffix(raw, "\n") || strings.IndexByte(raw, 0) >= 0 {
		return gitContextSnapshot{}, errors.New("git rev-parse: malformed toplevel output")
	}
	var st gitState
	// Git for Windows emits slashes; both path validation and discovery
	// comparison below use native separators without cleaning away bad input.
	st.Toplevel = filepath.FromSlash(strings.TrimSuffix(raw, "\n"))
	// The toplevel must be the repository discovered from root. A
	// repository-local core.worktree can relocate Git's work tree to an
	// ancestor that still contains root, where containment alone would render
	// the intermediate path in the prefix line and let status enumerate the
	// ancestor's entries into the prompt, or to a sibling that does not
	// contain it. Either is a relocation; output that is not a clean absolute
	// path is malformed, and workspacePrefix refuses it.
	if filepath.IsAbs(st.Toplevel) && filepath.Clean(st.Toplevel) == st.Toplevel {
		if discovered := nearestGitEntry(root); discovered != st.Toplevel {
			return gitContextSnapshot{}, &gitContextError{kind: gitRefusedRelocated,
				err: fmt.Errorf("git rev-parse: toplevel %q is not the repository discovered from the workspace (%q)", gitContextText(st.Toplevel), gitContextText(discovered))}
		}
	}
	if st.Prefix, err = workspacePrefix(st.Toplevel, root); err != nil {
		return gitContextSnapshot{}, err
	}
	// A content filter driver defined in the repository's own config would be
	// executed by the index refresh status performs on a stale-stat tracked
	// file, and that config is attacker-influenced in the archive threat model.
	// An include in that config can pull in a file a sandboxed command could
	// have written. Such a repository is refused as a genuine error: startup
	// warns once and injects nothing, refresh retains the previous block.
	if key, worktree, err := gitLocalFilterDriver(ctx, gitPath, root); err != nil {
		return gitContextSnapshot{}, err
	} else if strings.HasPrefix(key, "include.") || strings.HasPrefix(key, "includeif.") {
		return gitContextSnapshot{}, &gitContextError{kind: gitRefusedInclude, worktree: worktree, key: key,
			err: fmt.Errorf("git status skipped: repository-local config includes another file (%s)", gitContextText(key))}
	} else if key != "" {
		return gitContextSnapshot{}, &gitContextError{kind: gitRefusedFilter, worktree: worktree, key: key,
			err: fmt.Errorf("git status skipped: repository-local config defines content filter driver %s", gitContextText(key))}
	}

	out, err = runGit(ctx, gitPath, root, "--no-pager", "--no-optional-locks",
		"status", "--porcelain=v1", "--branch", "--no-renames", "--untracked-files=normal", "--ignore-submodules=dirty")
	if err != nil {
		return gitContextSnapshot{}, err
	}
	lines := completeLines(out)
	if len(lines) == 0 || !strings.HasPrefix(lines[0], "## ") {
		return gitContextSnapshot{}, errors.New("git status: missing branch header")
	}
	st.Branch = strings.TrimPrefix(lines[0], "## ")
	st.Unborn = strings.HasPrefix(st.Branch, "No commits yet on ") || strings.HasPrefix(st.Branch, "Initial commit on ")
	st.Entries = lines[1:]
	// The header is the one line that is always retained, so the exact
	// entry total is the full line count minus it, even past the raw cap.
	st.TotalEntries = out.Lines - 1

	if !st.Unborn {
		logStep = true
		out, err = runGit(ctx, gitPath, root, "--no-pager", "log", "--no-color", "--no-show-signature", "--no-decorate",
			"-n", strconv.Itoa(gitContextCommits), "--format=%h %cs %s")
		if err != nil {
			return gitContextSnapshot{}, err
		}
		st.Commits = completeLines(out)
		st.TotalCommits = out.Lines
	}

	block, payload := gitContextBody(st, gitContextMaxBytes, "")
	return gitContextSnapshot{Block: block, PayloadBytes: payload, State: st}, nil
}

// contextNotInstalledText is a refresh's failed publish: the runtime did not
// take the new prompt inputs.
const contextNotInstalledText = "the refreshed context could not be installed"

// gitRefreshFailure is /git-context refresh's line for a failed load: the
// startup problem's cause words ("interrupted" for a cancelled load, never
// git's own text), then whether previous, the snapshot the session keeps,
// still gives the prompt git context (#917).
func gitRefreshFailure(err error, previous gitContextSnapshot) string {
	cause := "interrupted"
	if !errors.Is(err, context.Canceled) {
		cause = strings.TrimPrefix(partsText(gitContextProblem(err).headline), "git context is off: ")
	}
	state := "the previous snapshot is kept"
	if previous.Block == "" {
		state = "git context is off"
	}
	return "git context refresh failed: " + cause + "; " + state
}

// handleGitContext refreshes Git and project evidence, then publishes both atomically.
func handleGitContext(ctx context.Context, out io.Writer, sess *replSession, fields []string) {
	if len(fields) != 2 || fields[1] != "refresh" {
		_, _ = fmt.Fprintln(out, "usage: /git-context refresh")
		return
	}
	if sess.noGitContext {
		_, _ = fmt.Fprintln(out, "git context disabled (-no-git-context)")
		return
	}
	projectErr := observeProjectContext(ctx, out, sess)
	if err := ctx.Err(); err != nil {
		_, _ = fmt.Fprintln(out, describeFailure(err).line("interrupted"))
		return
	}
	snap, err := loadGitContext(ctx, "git", sess.root)
	if err != nil {
		_, _ = fmt.Fprintln(out, gitRefreshFailure(err, sess.gitSnapshot))
		snap = sess.gitSnapshot
	}
	trusted := sess.projectContext != nil && sess.projectContext.trusted(sess.grants)
	before := sess.baseSystem
	if pubErr := publishProjectContext(sess, snap, trusted); pubErr != nil {
		_, _ = fmt.Fprintln(out, "git context refresh failed: "+contextNotInstalledText)
		return
	}
	if err != nil || projectErr != nil {
		return
	}

	var report string
	switch snap.Absence {
	case gitContextNotRepository:
		report = "git context cleared: not a repository"
	case gitContextGitUnavailable:
		report = "git context cleared: git unavailable"
	default:
		report = "git context refreshed: " + gitContextNotice(snap.State)
	}
	if sess.baseSystem == before && snap.Absence == gitContextPresent {
		report = "git context unchanged"
	}
	_, _ = fmt.Fprintln(out, report)
}
