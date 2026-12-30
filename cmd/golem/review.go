// cmd/golem/review.go
//
// Isolated read-only /review command with host-collected diffs, structured
// analysis.ReviewReport parsing, #847 self-review routing, deterministic
// location-only --with <consultant> comparison, and fail-safe advisory staging
// (#848).
package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"path"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/kstruzzieri/go-llm/agent"
	"github.com/kstruzzieri/go-llm/agent/interceptor"
	agenttools "github.com/kstruzzieri/go-llm/agent/tools"
	"github.com/kstruzzieri/go-llm/analysis"
	"github.com/kstruzzieri/go-llm/config"
	"github.com/kstruzzieri/go-llm/consult"
	golemruntime "github.com/kstruzzieri/go-llm/golem"
	"github.com/kstruzzieri/go-llm/internal/hostgit"
	"github.com/kstruzzieri/go-llm/internal/promptfence"
	"github.com/kstruzzieri/go-llm/internal/secretscan"
	"github.com/kstruzzieri/go-llm/provider"
	"github.com/kstruzzieri/go-llm/recipe"
)

const (
	reviewSlashUsage = "usage: /review [--with <consultant>] [--no-self-review] [target]"

	reviewGitTimeout            = 10 * time.Second
	reviewDiffMaxBytes          = 64 * 1024
	reviewStatusMaxBytes        = 8 * 1024
	reviewIntentMaxBytes        = 4 * 1024
	reviewCriterionMaxBytes     = reviewIntentMaxBytes
	reviewCriteriaMaxTotalBytes = 16 * 1024
	reviewToolMaxSteps          = 8
	reviewNoToolMaxSteps        = 2

	reviewAdvisoryMaxField = 128
	reviewAdvisoryTruncMsg = "\n[review report truncated to fit advisory limit]"
)

// errReviewEmptyTarget indicates that the requested review target contains no
// diff or working-tree changes to inspect.
var errReviewEmptyTarget = errors.New("golem: review target has no changes")

type reviewEmptyTargetError struct{ reason string }

func (e *reviewEmptyTargetError) Error() string {
	return errReviewEmptyTarget.Error() + ": " + e.reason
}
func (e *reviewEmptyTargetError) Unwrap() error        { return errReviewEmptyTarget }
func (e *reviewEmptyTargetError) humanFacts() []string { return []string{e.reason} }

func newReviewEmptyTarget(reason string) error {
	return &reviewEmptyTargetError{reason: gitContextText(reason)}
}

type reviewRefusalError struct{ reason string }

func (e *reviewRefusalError) Error() string        { return e.reason }
func (e *reviewRefusalError) humanFacts() []string { return []string{e.reason} }

func newReviewRefusal(reason string) error {
	return &reviewRefusalError{reason: gitContextText(reason)}
}

// reviewArgs holds the parsed arguments of a /review slash command.
type reviewArgs struct {
	consultant   string
	noSelfReview bool
	target       string
}

// parseReviewArgs parses `/review [--with <consultant>] [--no-self-review] [target]`.
// Any target or unrecognized token starting with "-" is strictly rejected to
// prevent git option injection.
func parseReviewArgs(line string) (reviewArgs, error) {
	if !utf8.ValidString(line) {
		return reviewArgs{}, errors.New(invalidUTF8Warning)
	}
	trimmed := strings.TrimSpace(line)
	rest := strings.TrimSpace(strings.TrimPrefix(trimmed, "/review"))
	if rest == "" {
		return reviewArgs{}, nil
	}
	fields := strings.Fields(rest)
	var out reviewArgs
	for i := 0; i < len(fields); i++ {
		tok := fields[i]
		switch {
		case tok == "--with":
			if out.consultant != "" {
				return reviewArgs{}, newReviewRefusal("duplicate --with option; " + reviewSlashUsage)
			}
			if i+1 >= len(fields) {
				return reviewArgs{}, newReviewRefusal("--with requires a consultant name; " + reviewSlashUsage)
			}
			i++
			name := fields[i]
			if name == "" || strings.HasPrefix(name, "-") {
				return reviewArgs{}, newReviewRefusal("--with requires a consultant name; " + reviewSlashUsage)
			}
			out.consultant = name
		case strings.HasPrefix(tok, "--with="):
			if out.consultant != "" {
				return reviewArgs{}, newReviewRefusal("duplicate --with option; " + reviewSlashUsage)
			}
			name := strings.TrimPrefix(tok, "--with=")
			if name == "" || strings.HasPrefix(name, "-") {
				return reviewArgs{}, newReviewRefusal("--with requires a consultant name; " + reviewSlashUsage)
			}
			out.consultant = name
		case tok == "--no-self-review":
			if out.noSelfReview {
				return reviewArgs{}, newReviewRefusal("duplicate --no-self-review option; " + reviewSlashUsage)
			}
			out.noSelfReview = true
		case strings.HasPrefix(tok, "-"):
			return reviewArgs{}, newReviewRefusal(
				fmt.Sprintf("invalid review target or option %s: targets starting with \"-\" are not allowed (%s)", cappedQuotedField(tok), reviewSlashUsage),
			)
		default:
			if out.target != "" {
				return reviewArgs{}, newReviewRefusal("too many arguments; " + reviewSlashUsage)
			}
			if err := validateReviewTarget(tok); err != nil {
				return reviewArgs{}, err
			}
			out.target = tok
		}
	}
	return out, nil
}

func validateReviewTarget(target string) error {
	if target == "" {
		return nil
	}
	if strings.HasPrefix(target, "-") {
		return newReviewRefusal("review targets starting with \"-\" are not allowed")
	}
	if strings.IndexByte(target, 0) >= 0 || strings.IndexFunc(target, func(r rune) bool {
		return unicode.IsControl(r) || unicode.Is(unicode.Cf, r)
	}) >= 0 {
		return newReviewRefusal("review target contains invalid control characters")
	}
	return nil
}

// collectedReviewDiff holds host-collected, credential-withheld, and
// secret-redacted repository changes for an isolated /review run.
type collectedReviewDiff struct {
	target        string
	diff          string
	redactedSpans int
}

// collectReviewDiff pre-collects the diff (and working-tree status when target
// is empty) on the host via hardened internal/hostgit so /review works
// identically in Inspect, native -sandbox, and Trusted (host).
func collectReviewDiff(ctx context.Context, sess *replSession, target string) (collectedReviewDiff, error) {
	if err := validateReviewTarget(target); err != nil {
		return collectedReviewDiff{}, err
	}
	if sess == nil || sess.root == "" {
		return collectedReviewDiff{}, newReviewRefusal("workspace root is unavailable")
	}
	if sess.mentionWorkspace != nil {
		if err := sess.verifyMentionRoot(); err != nil {
			return collectedReviewDiff{}, newReviewRefusal(err.Error())
		}
	}
	root := sess.root
	if resolved, rerr := filepath.EvalSymlinks(root); rerr == nil && resolved != "" {
		root = resolved
	}

	gitCtx, cancel := context.WithTimeout(ctx, reviewGitTimeout)
	defer cancel()

	opts, _, err := hostgit.PrepareReadOnly(gitCtx, "git", root)
	if err != nil {
		return collectedReviewDiff{}, classifyReviewGitError(gitCtx, err)
	}

	safeDiffFlags := []string{
		"--ignore-submodules=dirty",
		"--submodule=short",
		"--no-ext-diff",
		"--no-textconv",
		"--no-color",
		"--src-prefix=a/",
		"--dst-prefix=b/",
	}

	var (
		displayTarget string
		rawStatus     string
		statusCut     bool
		rawDiff       string
		diffCut       bool
	)

	if target == "" {
		displayTarget = "working-tree"
		statusOut, serr := hostgit.Run(
			gitCtx, opts, reviewStatusMaxBytes+1,
			"status", "--porcelain=v1", "-b", "--untracked-files=normal", "--ignore-submodules=dirty", "--", ".",
		)
		if serr != nil {
			return collectedReviewDiff{}, classifyReviewGitError(gitCtx, serr)
		}
		rawStatus = statusOut.String()
		statusCut = statusOut.Truncated

		diffArgs := append([]string{"diff", "HEAD"}, safeDiffFlags...)
		diffArgs = append(diffArgs, "--", ".")
		diffOut, derr := hostgit.Run(gitCtx, opts, reviewDiffMaxBytes+1, diffArgs...)
		if derr != nil {
			// Unborn HEAD (repository with no commits yet): combine staged and
			// unstaged working-tree diffs instead.
			var exitErr *hostgit.ExitError
			if errors.As(derr, &exitErr) && exitErr.Code == 128 && isGitUnknownHEAD(exitErr.Stderr) {
				stagedArgs := append([]string{"diff", "--cached"}, safeDiffFlags...)
				stagedArgs = append(stagedArgs, "--", ".")
				stagedOut, stErr := hostgit.Run(gitCtx, opts, reviewDiffMaxBytes+1, stagedArgs...)
				if stErr != nil {
					return collectedReviewDiff{}, classifyReviewGitError(gitCtx, stErr)
				}
				unstagedArgs := append([]string{"diff"}, safeDiffFlags...)
				unstagedArgs = append(unstagedArgs, "--", ".")
				unstagedOut, uErr := hostgit.Run(gitCtx, opts, reviewDiffMaxBytes+1, unstagedArgs...)
				if uErr != nil {
					return collectedReviewDiff{}, classifyReviewGitError(gitCtx, uErr)
				}
				rawDiff = joinNonEmptyDiffs("\n", stagedOut.String(), unstagedOut.String())
				diffCut = stagedOut.Truncated || unstagedOut.Truncated
			} else {
				return collectedReviewDiff{}, classifyReviewGitError(gitCtx, derr)
			}
		} else {
			rawDiff = diffOut.String()
			diffCut = diffOut.Truncated
		}
	} else {
		displayTarget = target
		var derr error
		rawDiff, diffCut, derr = collectExplicitTargetDiff(gitCtx, opts, target, safeDiffFlags)
		if derr != nil {
			return collectedReviewDiff{}, derr
		}
	}

	if sess.mentionWorkspace != nil {
		if err := sess.verifyMentionRoot(); err != nil {
			return collectedReviewDiff{}, newReviewRefusal(err.Error())
		}
	}

	matcher := sessionBaseSecretMatcher(sess)

	// Filter credential paths and screen status lines first.
	var screenedStatus string
	redactedSpans := 0
	if rawStatus != "" {
		filteredStatus, withheld := hostgit.FilterCredentialStatusLines(rawStatus)
		if matcher(filteredStatus) {
			return collectedReviewDiff{}, newReviewRefusal("review refused: repository status matches a configured credential")
		}
		var statusSpans int
		screenedStatus, _, statusSpans = hostgit.ScreenAndBound(filteredStatus, statusCut, reviewStatusMaxBytes, false)
		if matcher(screenedStatus) {
			return collectedReviewDiff{}, newReviewRefusal("review refused: repository status matches a configured credential")
		}
		redactedSpans += statusSpans
		if withheld > 0 {
			screenedStatus = strings.TrimRight(screenedStatus, "\n") +
				fmt.Sprintf("\n[withheld: %s]\n", plural(withheld, "credential path", "credential paths"))
		}
	}

	// Strip credential diff sections before secret screening and bounding.
	if diffCut {
		rawDiff = hostgit.DropDanglingTail(rawDiff)
	}
	strippedDiff := hostgit.StripCredentialDiffSections(rawDiff, mentionWithheldDiffLine)
	if matcher(strippedDiff) {
		return collectedReviewDiff{}, newReviewRefusal("review refused: diff matches a configured credential")
	}
	screenedDiff, _, diffSpans := hostgit.ScreenAndBound(strippedDiff, diffCut, reviewDiffMaxBytes, true)
	if matcher(screenedDiff) {
		return collectedReviewDiff{}, newReviewRefusal("review refused: diff matches a configured credential")
	}
	redactedSpans += diffSpans

	hasDiff := strings.TrimSpace(screenedDiff) != ""
	hasStatusEntries := statusHasChangeEntries(screenedStatus)
	if !hasDiff && !hasStatusEntries {
		if target == "" {
			return collectedReviewDiff{}, newReviewEmptyTarget("working tree is clean; pass a revision, range, or path such as /review HEAD")
		}
		return collectedReviewDiff{}, newReviewEmptyTarget(fmt.Sprintf("no diff for target %s", cappedQuotedField(target)))
	}

	var combined strings.Builder
	if screenedStatus != "" && hasStatusEntries {
		combined.WriteString("Repository status:\n")
		combined.WriteString(strings.TrimRight(screenedStatus, "\n"))
		combined.WriteString("\n\n")
	}
	if hasDiff {
		combined.WriteString(strings.TrimRight(screenedDiff, "\n"))
		combined.WriteByte('\n')
	} else {
		combined.WriteString("(no tracked unified diff; see untracked/status entries above)\n")
	}

	return collectedReviewDiff{
		target:        displayTarget,
		diff:          combined.String(),
		redactedSpans: redactedSpans,
	}, nil
}

func collectExplicitTargetDiff(ctx context.Context, opts hostgit.CommandOptions, target string, safeDiffFlags []string) (string, bool, error) {
	if err := validateReviewTarget(target); err != nil {
		return "", false, err
	}
	// Give a valid range precedence over a path of the same name. A literal
	// filename can also contain "..", so a bad revision still gets a path check.
	if strings.Contains(target, "..") {
		args := append([]string{"diff"}, safeDiffFlags...)
		args = append(args, target, "--", ".")
		out, err := hostgit.Run(ctx, opts, reviewDiffMaxBytes+1, args...)
		if err == nil {
			return out.String(), out.Truncated, nil
		}
		var exitErr *hostgit.ExitError
		if !errors.As(err, &exitErr) || exitErr.Code != 128 {
			return "", false, classifyReviewTargetGitError(ctx, target, err)
		}
	} else if _, err := hostgit.Run(ctx, opts, hostgit.DefaultStderrCap, "rev-parse", "--verify", "--quiet", target+"^{commit}"); err == nil {
		args := append([]string{"diff"}, safeDiffFlags...)
		args = append(args, target, "--", ".")
		out, derr := hostgit.Run(ctx, opts, reviewDiffMaxBytes+1, args...)
		if derr != nil {
			return "", false, classifyReviewTargetGitError(ctx, target, derr)
		}
		if strings.TrimSpace(out.String()) != "" {
			return out.String(), out.Truncated, nil
		}
		// Clean working tree against HEAD (or identical commit): inspect the
		// commit patch itself so `/review HEAD` reviews the latest commit.
		showArgs := append([]string{"show", "--patch"}, safeDiffFlags...)
		showArgs = append(showArgs, target, "--", ".")
		showOut, serr := hostgit.Run(ctx, opts, reviewDiffMaxBytes+1, showArgs...)
		if serr != nil {
			return "", false, classifyReviewTargetGitError(ctx, target, serr)
		}
		return showOut.String(), showOut.Truncated, nil
	} else if ctx.Err() != nil {
		return "", false, ctx.Err()
	}

	// Workspace-relative pathspec. Reject absolute paths, traversal,
	// and credential-shaped paths before invoking git.
	if filepath.IsAbs(target) {
		return "", false, newReviewRefusal(fmt.Sprintf("target %s refused: absolute paths are not allowed", cappedQuotedField(target)))
	}
	cleaned := filepath.ToSlash(filepath.Clean(target))
	if cleaned == ".." || strings.HasPrefix(cleaned, "../") {
		return "", false, newReviewRefusal(fmt.Sprintf("target %s refused: path escapes the workspace root", cappedQuotedField(target)))
	}
	if interceptor.IsCredentialPath(target) || interceptor.IsCredentialPath(cleaned) {
		return "", false, newReviewRefusal(fmt.Sprintf("target %s refused: credential path", cappedQuotedField(target)))
	}

	// Check the index first so staged files work even on an unborn branch.
	// Staged deletions and the old side of a rename exist only in HEAD.
	if _, err := hostgit.Run(ctx, opts, hostgit.DefaultStderrCap, "ls-files", "--error-unmatch", "--", target); err != nil {
		var exitErr *hostgit.ExitError
		if !errors.As(err, &exitErr) || exitErr.Code != 1 {
			return "", false, classifyReviewTargetGitError(ctx, target, err)
		}
		if _, err := hostgit.Run(ctx, opts, hostgit.DefaultStderrCap, "ls-files", "--with-tree=HEAD", "--error-unmatch", "--", target); err != nil {
			if ctx.Err() != nil {
				return "", false, ctx.Err()
			}
			return "", false, newReviewRefusal(fmt.Sprintf("target %s is not a valid Git revision, range, or tracked path", cappedQuotedField(target)))
		}
	}

	args := append([]string{"diff", "HEAD"}, safeDiffFlags...)
	args = append(args, "--", target)
	out, derr := hostgit.Run(ctx, opts, reviewDiffMaxBytes+1, args...)
	if derr != nil {
		var exitErr *hostgit.ExitError
		if errors.As(derr, &exitErr) && exitErr.Code == 128 && isGitUnknownHEAD(exitErr.Stderr) {
			stagedArgs := append([]string{"diff", "--cached"}, safeDiffFlags...)
			stagedArgs = append(stagedArgs, "--", target)
			stagedOut, stErr := hostgit.Run(ctx, opts, reviewDiffMaxBytes+1, stagedArgs...)
			if stErr != nil {
				return "", false, classifyReviewTargetGitError(ctx, target, stErr)
			}
			unstagedArgs := append([]string{"diff"}, safeDiffFlags...)
			unstagedArgs = append(unstagedArgs, "--", target)
			unstagedOut, uErr := hostgit.Run(ctx, opts, reviewDiffMaxBytes+1, unstagedArgs...)
			if uErr != nil {
				return "", false, classifyReviewTargetGitError(ctx, target, uErr)
			}
			return joinNonEmptyDiffs("\n", stagedOut.String(), unstagedOut.String()), stagedOut.Truncated || unstagedOut.Truncated, nil
		}
		return "", false, classifyReviewTargetGitError(ctx, target, derr)
	}
	return out.String(), out.Truncated, nil
}

func isGitUnknownHEAD(stderr string) bool {
	return strings.Contains(stderr, "ambiguous argument 'HEAD'") ||
		strings.Contains(stderr, "bad revision 'HEAD'") ||
		strings.Contains(stderr, "unknown revision")
}

func statusHasChangeEntries(status string) bool {
	for _, line := range strings.Split(status, "\n") {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || strings.HasPrefix(trimmed, "## ") {
			continue
		}
		return true
	}
	return false
}

func joinNonEmptyDiffs(sep string, parts ...string) string {
	var kept []string
	for _, p := range parts {
		if strings.TrimSpace(p) != "" {
			kept = append(kept, strings.TrimRight(p, "\n"))
		}
	}
	if len(kept) == 0 {
		return ""
	}
	return strings.Join(kept, sep) + "\n"
}

func classifyReviewGitError(ctx context.Context, err error) error {
	if ctxErr := ctx.Err(); ctxErr != nil {
		return ctxErr
	}
	if hostgit.IsNotRepository(err) {
		return newReviewRefusal("workspace is not a git repository")
	}
	var localCfg *hostgit.LocalConfigViolation
	if errors.As(err, &localCfg) {
		return newReviewRefusal(fmt.Sprintf("repository config defines restricted key %s", hostgit.SafeConfigKey(localCfg.Key)))
	}
	var reloc *hostgit.RelocatedWorktreeError
	if errors.As(err, &reloc) {
		return newReviewRefusal("repository worktree is relocated")
	}
	var verErr *hostgit.VersionError
	if errors.As(err, &verErr) {
		return newReviewRefusal(fmt.Sprintf("git %s or later is required", hostgit.MinReadOnlyVersion))
	}
	if errors.Is(err, hostgit.ErrExecutableInWorkspace) {
		return newReviewRefusal("the git executable is inside the workspace")
	}
	return newReviewRefusal("git diff could not be collected; check repository state in the workspace")
}

func classifyReviewTargetGitError(ctx context.Context, target string, err error) error {
	if ctxErr := ctx.Err(); ctxErr != nil {
		return ctxErr
	}
	return newReviewRefusal(fmt.Sprintf("could not diff target %s; verify the revision, range, or path", cappedQuotedField(target)))
}

// selectReviewTools returns the strict read-only inspection toolset for an
// isolated /review run:
//   - Always retains the 4 runtime-owned workspace reads (read_file, search,
//     glob, list) preserving any ScopeGuard / ToolAllowlist ceiling.
//   - On Trusted (host) without a native Sandbox or ScopeGuard, also retains
//     concrete library git_* read tools and retrieve/LiveRetrieve if mounted.
//   - Drops write, exec, MCP, delegate_code, dispatch, and memory tools even
//     in Trusted + /mode auto.
func selectReviewTools(sess *replSession) []agent.Tool {
	if sess == nil {
		return nil
	}
	allowHostExtras := sess.profile == golemruntime.ProfileTrusted && !nativeSandbox(sess.sandbox)

	if sess.runtime != nil {
		// Runtime.ReadOnlyTurnTools already enforces ScopeGuard, ToolAllowlist,
		// and concrete library type identity (dropping opaque/MCP impostors,
		// write, exec, and delegate_code). Narrow further to drop dispatch and
		// memory search tools so /review cannot delegate to another model or
		// read cross-turn memories.
		var out []agent.Tool
		for _, t := range sess.runtime.ReadOnlyTurnTools() {
			if t == nil {
				continue
			}
			switch t.Spec().Name {
			case "read_file", "search", "glob", "list":
				out = append(out, t)
			case "git_status", "git_diff", "git_log", "git_show", "retrieve":
				if allowHostExtras {
					out = append(out, t)
				}
			}
		}
		return out
	}

	// Fallback for narrow unit tests where sess.runtime is nil: inspect
	// concrete library types directly from sess.tools.
	var out []agent.Tool
	for _, t := range sess.tools {
		if t == nil {
			continue
		}
		switch t.(type) {
		case *agenttools.ReadFile, *agenttools.Search, *agenttools.Glob, *agenttools.List:
			out = append(out, t)
		case *agenttools.GitStatus, *agenttools.GitDiff, *agenttools.GitLog, *agenttools.GitShow,
			agenttools.Retrieve, *agenttools.Retrieve, *agenttools.LiveRetrieve:
			if allowHostExtras {
				out = append(out, t)
			}
		}
	}
	return out
}

// resolveReviewIntent checks the saved edit goal against the current profile,
// which may have changed since the turn that produced the edit.
func resolveReviewIntent(sess *replSession) string {
	if sess == nil || sess.reviewIntent == "" || sessionBaseSecretMatcher(sess)(sess.reviewIntent) {
		return ""
	}
	return sess.reviewIntent
}

func screenReviewIntent(sess *replSession, goal string) string {
	bounded, _, err := screenAndBoundText("review intent", strings.TrimSpace(goal), reviewIntentMaxBytes, sessionBaseSecretMatcher(sess), false)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(bounded)
}

// A refused set retains only a fixed diagnostic. Its zero value means the
// last edit had no criteria, which is the only case that can omit them.
type reviewCriteriaState struct {
	items   []analysis.ReviewCriterion
	refusal string
}

const reviewCriteriaWithheld = "recipe criteria could not be safely included"

// resolveReviewCriteria rechecks the current profile without discarding a
// refusal or mutating the snapshot if the operator switches profiles.
func resolveReviewCriteria(sess *replSession) reviewCriteriaState {
	if sess == nil {
		return reviewCriteriaState{}
	}
	saved := sess.reviewCriteria
	if len(saved.items) == 0 {
		return saved
	}
	matcher := sessionBaseSecretMatcher(sess)
	for _, c := range saved.items {
		if matcher(c.ID) || matcher(c.Text) || len(secretscan.Scan(c.ID)) > 0 {
			return reviewCriteriaState{refusal: reviewCriteriaWithheld}
		}
	}
	return saved
}

// screenReviewCriteria never truncates a requirement or rewrites an ID.
// Only complete, screened sets can be evaluated by a reviewer.
func screenReviewCriteria(sess *replSession, criteria []recipe.Criterion) reviewCriteriaState {
	if len(criteria) == 0 {
		return reviewCriteriaState{}
	}
	matcher := sessionBaseSecretMatcher(sess)
	remaining := reviewCriteriaMaxTotalBytes
	out := make([]analysis.ReviewCriterion, 0, len(criteria))
	for _, c := range criteria {
		id := strings.TrimSpace(c.ID)
		if !promptfence.ValidCriterionID(c.ID) || matcher(c.ID) || (id != c.ID && matcher(id)) || len(secretscan.Scan(id)) > 0 {
			return reviewCriteriaState{refusal: reviewCriteriaWithheld}
		}
		screened, _, err := screenHandoffText("review criterion", c.Text, matcher, false)
		text := strings.TrimSpace(screened)
		if err != nil || text == "" || (text != c.Text && matcher(text)) {
			return reviewCriteriaState{refusal: reviewCriteriaWithheld}
		}
		if len(text) > reviewCriterionMaxBytes || len(text) > remaining {
			return reviewCriteriaState{refusal: "recipe criteria exceed the review limit (4 KiB each, 16 KiB total)"}
		}
		remaining -= len(text)
		out = append(out, analysis.ReviewCriterion{
			ID:   id,
			Text: text,
		})
	}
	return reviewCriteriaState{items: out}
}

// buildReviewRequest assembles the isolated agent.Request for a /review run:
//   - Zero prior sess.state.Messages and empty HistorySummary.
//   - Prompt built via analysis.BuildStructuredReviewPrompt (fenced diff,
//     optional fenced intent, optional fenced acceptance criteria; zero ObservedRuns).
//   - Approved PROJECT_CONTEXT included ONLY when /trust is currently approved
//     (rendered under a fresh fence key isolated from sess.sysInputs).
//   - Strict read-only tools (or nil when the code-review profile lacks
//     CapToolCall), Approver = nil, Advisory = nil, fresh stateless SessionID.
func buildReviewRequest(
	sess *replSession,
	collected collectedReviewDiff,
	intent string,
	criteria []analysis.ReviewCriterion,
	tools []agent.Tool,
	budget agent.Budget,
) (agent.Request, string, error) {
	userPrompt, _, err := analysis.BuildStructuredReviewPrompt(analysis.ReviewRequest{
		Diff:   collected.diff,
		Intent: intent,
		Target: collected.target,
	}, "", analysis.WithReviewCriteria(criteria))
	if err != nil {
		return agent.Request{}, "", fmt.Errorf("golem: build review prompt: %w", err)
	}

	var sys strings.Builder
	sys.WriteString(analysis.StructuredReviewSystemPrompt)
	if len(tools) > 0 {
		sys.WriteString("\n\nYou have read-only inspection tools available to examine files or repository history referenced by the diff. Never attempt to modify files or execute commands. Because no commands can be executed during this review, never mark any finding's evidence as \"observed\". When finished inspecting, output ONLY the single required JSON object.")
	} else {
		sys.WriteString("\n\nNo tools are mounted for this review. Base your review strictly on the provided diff and context, declare any concrete gaps in missing_context, never use \"observed\" evidence, and output ONLY the single required JSON object.")
	}

	var systemKeys []string
	if sess != nil && sess.projectContext != nil && sess.projectContext.trusted(sess.grants) && len(sess.projectContext.docs) > 0 {
		fence := promptfence.New()
		if block, _, _ := renderProjectContext(fence, sess.projectContext.docs, projectContextMaxBytes); block != "" {
			sys.WriteString("\n\n")
			sys.WriteString(block)
			systemKeys = []string{fence.ID()}
		}
	}
	if sess != nil && sess.canary != nil && sess.sysInputs.canary != "" {
		sys.WriteString("\n\n")
		sys.WriteString(sess.sysInputs.canary)
	}

	maxSteps := reviewToolMaxSteps
	if len(tools) == 0 {
		maxSteps = reviewNoToolMaxSteps
	} else if sess != nil && sess.maxSteps > 0 && sess.maxSteps < maxSteps {
		maxSteps = sess.maxSteps
	}

	zeroTemp := 0.0
	req := agent.Request{
		Goal:                      userPrompt,
		System:                    sys.String(),
		HistorySummary:            "",
		History:                   nil,
		Tools:                     tools,
		MaxSteps:                  maxSteps,
		Budget:                    budget,
		Approver:                  nil,
		Options:                   provider.ModelOptions{Temperature: &zeroTemp},
		SessionID:                 rand.Text(),
		Advisory:                  nil,
		SystemKeys:                systemKeys,
		RecoverThinkingOnlyAnswer: true,
	}
	return req, userPrompt, nil
}

// resolveReviewRoutePlan resolves the lazy "code-review" route (performing
// lazy destination admission when configured), checks SelfReviewRefuse before
// any model call, and reports whether the selected profile supports
// CapToolCall and its context window for budget sizing.
func resolveReviewRoutePlan(ctx context.Context, sess *replSession, policy provider.SelfReviewPolicy) (supportsTools bool, budget agent.Budget, err error) {
	if sess == nil || sess.selection.router == nil {
		return false, agent.Budget{}, newReviewRefusal("model router is unavailable")
	}
	var cfg *config.Config
	if sess.selection.effective != nil {
		cfg = sess.selection.effective.Config()
	}

	planned, err := planCodeReviewRoute(cfg)
	if err != nil {
		return false, agent.Budget{}, fmt.Errorf("golem: code-review: %w", err)
	}
	if sess.destAdmission != nil {
		if err := admitCodeReviewRoute(ctx, sess, planned); err != nil {
			return false, agent.Budget{}, err
		}
	}

	authors := slices.Clone(sess.authorModels)
	if saved := sess.session; saved != nil && saved.db != nil {
		dbAuthors, _, _, lerr := loadSessionAuthorState(ctx, saved.db, saved.id)
		if lerr != nil {
			return false, agent.Budget{}, fmt.Errorf("golem: load review authors: %w", lerr)
		}
		for _, a := range dbAuthors {
			authors = provider.AppendUniqueModelIdentity(authors, a)
		}
	}

	rr := provider.RoutingRequest{
		UseCase:          config.UseCaseCodeReview,
		RequiredCaps:     agent.ModelCallCapabilities(false),
		SelfReviewPolicy: policy,
		AuthorModels:     authors,
	}
	if len(planned.Chain) > 0 {
		rr.PreferredChain = slices.Clone(planned.Chain)
		rr.StrictChain = true
	}

	plan, err := sess.selection.router.Route(ctx, rr)
	if err != nil {
		if errors.Is(err, provider.ErrSelfReviewRefused) {
			return false, agent.Budget{}, wrapSelfReviewRefusedError(err, cfg)
		}
		return false, agent.Budget{}, fmt.Errorf("golem: code-review route: %w", err)
	}

	if sess.runtime != nil {
		budget = sess.runtime.Budget()
	}
	if plan != nil && plan.Profile != nil {
		supportsTools = plan.Profile.Caps.Has(provider.CapToolCall)
		if cw := plan.Profile.ContextWindow; cw > 0 {
			reserve := budget.OutputReserve
			if reserve <= 0 {
				reserve = min(4096, cw/4)
			}
			if reserve >= cw {
				reserve = cw / 4
			}
			budget.InputCeiling = cw
			budget.OutputReserve = reserve
		}
	}
	return supportsTools, budget, nil
}

// dedupLineWriter forwards complete lines to out, suppressing duplicate
// identical lines within a single /review run while writing each distinct line
// immediately (preserving pre-call self-review notice timing before HTTP).
type dedupLineWriter struct {
	mu   sync.Mutex
	out  io.Writer
	buf  bytes.Buffer
	seen map[string]bool
}

func newDedupLineWriter(out io.Writer) *dedupLineWriter {
	return &dedupLineWriter{out: out, seen: make(map[string]bool)}
}

func (w *dedupLineWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.out == nil {
		return len(p), nil
	}
	w.buf.Write(p)
	for {
		b := w.buf.Bytes()
		idx := bytes.IndexByte(b, '\n')
		if idx < 0 {
			break
		}
		line := string(b[:idx+1])
		w.buf.Next(idx + 1)
		if !w.seen[line] {
			w.seen[line] = true
			if _, err := io.WriteString(w.out, line); err != nil {
				return len(p), err
			}
		}
	}
	return len(p), nil
}

// ---------------------------------------------------------------------------
// Deterministic location-only comparison (#848)
// ---------------------------------------------------------------------------

// reviewLocation is a parsed canonical file path plus optional inclusive line
// range [startLine, endLine] used for deterministic location-only comparison.
type reviewLocation struct {
	path      string
	hasLines  bool
	startLine int
	endLine   int
	valid     bool
}

// parseReviewLocation parses finding locations such as:
//   - "cmd/golem/review.go:42"
//   - "cmd/golem/review.go:42-50"
//   - "cmd/golem/review.go:42..50"
//   - "cmd/golem/review.go:42:10"
//   - "cmd/golem/review.go:42:10-48:5"
//   - "cmd/golem/review.go#L42-L50"
//   - "./cmd/golem/review.go"
func parseReviewLocation(raw string) reviewLocation {
	s := strings.TrimSpace(raw)
	s = strings.Trim(s, "`\"'")
	s = strings.TrimSpace(s)
	if s == "" {
		return reviewLocation{}
	}
	s = strings.ReplaceAll(s, "\\", "/")

	var (
		filePart  = s
		hasLines  bool
		startLine int
		endLine   int
	)

	// Form 1: path#L42 or path#L42-L50 / path#L42-50
	if hashIdx := strings.LastIndexByte(s, '#'); hashIdx > 0 {
		if st, en, ok := parseHashLineSpec(s[hashIdx+1:]); ok {
			filePart = s[:hashIdx]
			hasLines, startLine, endLine = true, st, en
		}
	}

	// Form 2: path (line 42) or path (lines 42-50)
	if !hasLines && strings.HasSuffix(s, ")") {
		if openIdx := strings.LastIndexByte(s, '('); openIdx > 0 {
			inner := strings.TrimSpace(s[openIdx+1 : len(s)-1])
			lower := strings.ToLower(inner)
			for _, pfx := range []string{"lines ", "line ", "l"} {
				if rest, ok := strings.CutPrefix(lower, pfx); ok {
					if st, en, ok := parseLineRangeSpec(strings.TrimSpace(rest)); ok {
						filePart = strings.TrimSpace(s[:openIdx])
						hasLines, startLine, endLine = true, st, en
						break
					}
				}
			}
		}
	}

	// Form 3: path:42, path:42-50, path:42..50, path:42:col, path:42:col-48:col2
	if !hasLines {
		if fp, st, en, ok := splitColonLineSpec(s); ok {
			filePart = fp
			hasLines, startLine, endLine = true, st, en
		}
	}

	cleaned := canonicalReviewPath(filePart)
	if cleaned == "" {
		return reviewLocation{}
	}
	if hasLines {
		if startLine <= 0 || endLine <= 0 {
			hasLines = false
			startLine, endLine = 0, 0
		} else if startLine > endLine {
			startLine, endLine = endLine, startLine
		}
	}
	return reviewLocation{
		path:      cleaned,
		hasLines:  hasLines,
		startLine: startLine,
		endLine:   endLine,
		valid:     true,
	}
}

func canonicalReviewPath(raw string) string {
	p := strings.TrimSpace(raw)
	p = strings.Trim(p, "`\"'")
	p = strings.ReplaceAll(p, "\\", "/")
	if p == "" {
		return ""
	}
	p = path.Clean(p)
	p = strings.TrimPrefix(p, "/")
	if p == "" || p == "." || p == ".." {
		return ""
	}
	return p
}

func parseHashLineSpec(spec string) (int, int, bool) {
	spec = strings.TrimSpace(spec)
	if spec == "" {
		return 0, 0, false
	}
	if spec[0] == 'L' || spec[0] == 'l' {
		spec = spec[1:]
	} else {
		return 0, 0, false
	}
	return parseLineRangeSpec(spec)
}

func splitColonLineSpec(s string) (filePart string, start, end int, ok bool) {
	// Walk trailing colon-separated numeric/range segments, handling:
	//   file.go:42:10-48:5
	//   file.go:42:10
	//   file.go:42-50
	//   file.go:42..50
	//   file.go:42
	idx := strings.LastIndexByte(s, ':')
	if idx <= 0 {
		return "", 0, 0, false
	}
	tail := strings.TrimSpace(s[idx+1:])
	head := s[:idx]

	// First check file:start:col-end:col2 where tail is col2 and head ends with :start:col-end.
	if _, okCol2 := parsePositiveInt(tail); okCol2 {
		if midIdx := strings.LastIndexByte(head, ':'); midIdx > 0 {
			mid := strings.TrimSpace(head[midIdx+1:])
			// mid looks like "10-48" (col1-endLine)
			if col1Str, endStr, hasDash := cutRangeSep(mid); hasDash {
				if _, okCol1 := parsePositiveInt(col1Str); okCol1 {
					if endLine, okEnd := parsePositiveInt(endStr); okEnd {
						prefix := head[:midIdx]
						if startIdx := strings.LastIndexByte(prefix, ':'); startIdx > 0 {
							if startLine, okStart := parsePositiveInt(strings.TrimSpace(prefix[startIdx+1:])); okStart {
								return prefix[:startIdx], startLine, endLine, true
							}
						}
					}
				}
			}
		}
	}

	if st, en, ok := parseLineRangeSpec(tail); ok {
		// Could be file:line:col (where tail is single number col and head ends with :line).
		if st == en {
			if prevIdx := strings.LastIndexByte(head, ':'); prevIdx > 0 {
				if lineNum, ok2 := parsePositiveInt(strings.TrimSpace(head[prevIdx+1:])); ok2 {
					return head[:prevIdx], lineNum, lineNum, true
				}
			}
		}
		return head, st, en, true
	}
	return "", 0, 0, false
}

func cutRangeSep(s string) (string, string, bool) {
	for _, sep := range []string{"..", "–", "-"} {
		if a, b, ok := strings.Cut(s, sep); ok {
			return strings.TrimSpace(a), strings.TrimSpace(b), true
		}
	}
	return s, "", false
}

func parseLineRangeSpec(spec string) (int, int, bool) {
	spec = strings.TrimSpace(spec)
	if spec == "" {
		return 0, 0, false
	}
	left, right, hasRange := cutRangeSep(spec)
	left = strings.TrimLeft(left, "Ll")
	st, ok := parsePositiveInt(left)
	if !ok {
		return 0, 0, false
	}
	if !hasRange {
		return st, st, true
	}
	right = strings.TrimLeft(right, "Ll")
	en, ok := parsePositiveInt(right)
	if !ok {
		return 0, 0, false
	}
	return st, en, true
}

func parsePositiveInt(s string) (int, bool) {
	if s == "" {
		return 0, false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return 0, false
		}
	}
	n, err := strconv.Atoi(s)
	if err != nil || n <= 0 {
		return 0, false
	}
	return n, true
}

// locationsOverlap reports whether a and b refer to the same canonical
// relative file path and either both carry overlapping [startLine, endLine]
// intervals or both are file-only references.
func locationsOverlap(a, b reviewLocation) bool {
	if !a.valid || !b.valid || a.path != b.path {
		return false
	}
	if !a.hasLines && !b.hasLines {
		return true
	}
	if a.hasLines != b.hasLines {
		return false
	}
	return a.startLine <= b.endLine && b.startLine <= a.endLine
}

// reviewLocationMatch groups local and consultant findings whose locations
// overlap on the same file. Grouping is strictly by location and makes no
// claim that overlapping findings describe the same defect.
type reviewLocationMatch struct {
	Path         string
	MinStartLine int
	Local        []analysis.ReviewFinding
	Consultant   []analysis.ReviewFinding
}

// reviewComparison partitions local and consultant findings deterministically
// by location only into three buckets: cited by both, local only, and
// consultant only.
type reviewComparison struct {
	CitedByBoth    []reviewLocationMatch
	LocalOnly      []analysis.ReviewFinding
	ConsultantOnly []analysis.ReviewFinding
}

func compareReviewReports(local, consultant *analysis.ReviewReport) reviewComparison {
	var localFindings, consultFindings []analysis.ReviewFinding
	if local != nil {
		localFindings = local.Findings
	}
	if consultant != nil {
		consultFindings = consultant.Findings
	}

	localLocs := make([]reviewLocation, len(localFindings))
	for i, f := range localFindings {
		localLocs[i] = parseReviewLocation(f.Location)
	}
	consultLocs := make([]reviewLocation, len(consultFindings))
	for j, f := range consultFindings {
		consultLocs[j] = parseReviewLocation(f.Location)
	}

	// Build bipartite overlap adjacency between local and consultant findings.
	localAdj := make([][]int, len(localFindings))
	consultAdj := make([][]int, len(consultFindings))
	for i := range localFindings {
		for j := range consultFindings {
			if locationsOverlap(localLocs[i], consultLocs[j]) {
				localAdj[i] = append(localAdj[i], j)
				consultAdj[j] = append(consultAdj[j], i)
			}
		}
	}

	var out reviewComparison
	visitedL := make([]bool, len(localFindings))
	visitedC := make([]bool, len(consultFindings))

	for i := range localFindings {
		if len(localAdj[i]) == 0 {
			out.LocalOnly = append(out.LocalOnly, localFindings[i])
			continue
		}
		if visitedL[i] {
			continue
		}
		// BFS connected component of overlapping locations (all share one path).
		var compL, compC []int
		queueL := []int{i}
		visitedL[i] = true
		for len(queueL) > 0 {
			curL := queueL[0]
			queueL = queueL[1:]
			compL = append(compL, curL)
			for _, cj := range localAdj[curL] {
				if visitedC[cj] {
					continue
				}
				visitedC[cj] = true
				compC = append(compC, cj)
				for _, nextL := range consultAdj[cj] {
					if !visitedL[nextL] {
						visitedL[nextL] = true
						queueL = append(queueL, nextL)
					}
				}
			}
		}
		sort.Ints(compL)
		sort.Ints(compC)

		match := reviewLocationMatch{
			Path: localLocs[compL[0]].path,
		}
		for _, li := range compL {
			match.Local = append(match.Local, localFindings[li])
			if localLocs[li].hasLines && (match.MinStartLine == 0 || localLocs[li].startLine < match.MinStartLine) {
				match.MinStartLine = localLocs[li].startLine
			}
		}
		for _, cj := range compC {
			match.Consultant = append(match.Consultant, consultFindings[cj])
			if consultLocs[cj].hasLines && (match.MinStartLine == 0 || consultLocs[cj].startLine < match.MinStartLine) {
				match.MinStartLine = consultLocs[cj].startLine
			}
		}
		out.CitedByBoth = append(out.CitedByBoth, match)
	}

	for j := range consultFindings {
		if len(consultAdj[j]) == 0 {
			out.ConsultantOnly = append(out.ConsultantOnly, consultFindings[j])
		}
	}

	sort.SliceStable(out.CitedByBoth, func(i, j int) bool {
		a, b := out.CitedByBoth[i], out.CitedByBoth[j]
		if a.Path != b.Path {
			return a.Path < b.Path
		}
		if a.MinStartLine != b.MinStartLine {
			return a.MinStartLine < b.MinStartLine
		}
		return a.Local[0].ID < b.Local[0].ID
	})
	return out
}

// ---------------------------------------------------------------------------
// Formatting & Advisory Construction
// ---------------------------------------------------------------------------

func formatSingleReviewOutput(report *analysis.ReviewReport, authorshipLabel string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "derived_verdict: %s\n", report.Verdict)
	if authorshipLabel != "" {
		fmt.Fprintf(&b, "authorship: %s\n", authorshipLabel)
	}
	b.WriteByte('\n')
	b.WriteString(analysis.FormatReviewReport(report))
	return b.String()
}

func formatComparisonReviewOutput(
	localReport *analysis.ReviewReport,
	authorshipLabel string,
	consultantName string,
	consultantModel string,
	consultReport *analysis.ReviewReport,
	cmp reviewComparison,
) string {
	var b strings.Builder
	target := strings.TrimSpace(promptfence.FlattenLine(localReport.Target))
	if target == "" {
		target = "unknown"
	}
	fmt.Fprintf(&b, "# Code Review Comparison: %s\n\n", target)
	fmt.Fprintf(&b, "local_verdict: %s\n", localReport.Verdict)
	if authorshipLabel != "" {
		fmt.Fprintf(&b, "local_authorship: %s\n", authorshipLabel)
	}
	fmt.Fprintf(&b, "consultant: %s (model %s)\n", displayField(consultantName), displayField(consultantModel))
	fmt.Fprintf(&b, "consultant_verdict: %s\n\n", consultReport.Verdict)

	b.WriteString("## Comparison (location overlap only — overlapping locations may describe different issues)\n\n")

	b.WriteString("### Cited by both (overlapping locations)\n")
	if len(cmp.CitedByBoth) == 0 {
		b.WriteString("- none\n")
	} else {
		for _, m := range cmp.CitedByBoth {
			fmt.Fprintf(&b, "- path: %s\n", m.Path)
			for _, f := range m.Local {
				fmt.Fprintf(&b, "  - local [%s] (%s, %s) %s: %s\n",
					promptfence.FlattenLine(f.ID), f.Severity, f.Evidence,
					promptfence.FlattenLine(f.Location), promptfence.FlattenLine(f.WhyItMatters))
			}
			for _, f := range m.Consultant {
				fmt.Fprintf(&b, "  - consultant [%s] (%s, %s) %s: %s\n",
					promptfence.FlattenLine(f.ID), f.Severity, f.Evidence,
					promptfence.FlattenLine(f.Location), promptfence.FlattenLine(f.WhyItMatters))
			}
		}
	}
	b.WriteByte('\n')

	b.WriteString("### Local only\n")
	if len(cmp.LocalOnly) == 0 {
		b.WriteString("- none\n")
	} else {
		for _, f := range cmp.LocalOnly {
			fmt.Fprintf(&b, "- [%s] (%s, %s) %s: %s\n",
				promptfence.FlattenLine(f.ID), f.Severity, f.Evidence,
				promptfence.FlattenLine(f.Location), promptfence.FlattenLine(f.WhyItMatters))
		}
	}
	b.WriteByte('\n')

	b.WriteString("### Consultant only\n")
	if len(cmp.ConsultantOnly) == 0 {
		b.WriteString("- none\n")
	} else {
		for _, f := range cmp.ConsultantOnly {
			fmt.Fprintf(&b, "- [%s] (%s, %s) %s: %s\n",
				promptfence.FlattenLine(f.ID), f.Severity, f.Evidence,
				promptfence.FlattenLine(f.Location), promptfence.FlattenLine(f.WhyItMatters))
		}
	}
	b.WriteByte('\n')

	if len(localReport.Criteria) > 0 || len(consultReport.Criteria) > 0 {
		b.WriteString("### Criteria\n")
		consultByID := make(map[string]analysis.CriterionResult, len(consultReport.Criteria))
		for _, c := range consultReport.Criteria {
			consultByID[c.ID] = c
		}
		for _, lc := range localReport.Criteria {
			id := strings.TrimSpace(promptfence.FlattenLine(lc.ID))
			localEv := strings.TrimSpace(promptfence.FlattenLine(lc.Evidence))
			if cc, ok := consultByID[lc.ID]; ok {
				consultEv := strings.TrimSpace(promptfence.FlattenLine(cc.Evidence))
				fmt.Fprintf(&b, "- %s: local=%s (%s) | consultant=%s (%s)\n",
					id, lc.Status, localEv, cc.Status, consultEv)
			} else {
				fmt.Fprintf(&b, "- %s: local=%s (%s)\n", id, lc.Status, localEv)
			}
		}
		b.WriteByte('\n')
	}

	b.WriteString("## Local Report\n\n")
	b.WriteString(analysis.FormatReviewReport(localReport))
	b.WriteString("\n## Consultant Report\n\n")
	b.WriteString(analysis.FormatReviewReport(consultReport))
	return b.String()
}

func sanitizeAdvisoryField(s string) string {
	s = strings.TrimSpace(promptfence.FlattenLine(strings.ToValidUTF8(s, "")))
	var b strings.Builder
	for _, r := range s {
		if r < 0x20 || r == 0x7f || r == 0x85 || r == 0x2028 || r == 0x2029 {
			continue
		}
		b.WriteRune(r)
	}
	cleaned := strings.TrimSpace(b.String())
	if len(cleaned) > reviewAdvisoryMaxField {
		cleaned = hostgit.TruncateUTF8(cleaned, reviewAdvisoryMaxField)
	}
	return cleaned
}

func boundReviewAdvisoryContent(content string) string {
	content = strings.ToValidUTF8(content, "\ufffd")
	if len(content) <= agent.MaxAdvisoryContent {
		return content
	}
	keep := agent.MaxAdvisoryContent - len(reviewAdvisoryTruncMsg)
	if keep <= 0 {
		return hostgit.TruncateUTF8(content, agent.MaxAdvisoryContent)
	}
	return hostgit.TruncateUTF8(content, keep) + reviewAdvisoryTruncMsg
}

func buildReviewAdvisory(source, tool, model, content string) agent.Advisory {
	bounded := boundReviewAdvisoryContent(content)
	sum := sha256.Sum256([]byte(bounded))
	src := sanitizeAdvisoryField(source)
	if src == "" {
		src = "review"
	}
	return agent.Advisory{
		Source:  src,
		Tool:    sanitizeAdvisoryField(tool),
		Model:   sanitizeAdvisoryField(model),
		Digest:  hex.EncodeToString(sum[:]),
		Content: bounded,
		Origin:  agent.OriginModel,
	}
}

func reviewAdvisoryFailureLine(err error) string {
	var be *agent.BlockedError
	switch {
	case errors.Is(err, agent.ErrAdvisoryBlocked):
		if errors.As(err, &be) && len(be.Findings) > 0 && be.Findings[0].Rule != "" {
			return "review failed: blocked by interceptor policy (" + displayField(be.Findings[0].Rule) + ")"
		}
		return "review failed: blocked by interceptor policy"
	case errors.Is(err, context.Canceled):
		return "review canceled"
	}
	return "review failed: advisory staging rejected"
}

func reviewSelfReviewRefusedLine(err error, cfg *config.Config) string {
	var refused *provider.SelfReviewRefusedError
	lead := "review refused: selected reviewer authored changes in this session"
	if errors.As(err, &refused) && refused != nil && refused.AfterFallback {
		lead = "review refused: fallback reached a model that authored changes in this session"
	}
	hint := `configure a distinct review model under defaults."code-review" (or its role fallback chain)`
	if cfg != nil {
		if role, source, ok := cfg.RoleForUseCaseWithSource(config.UseCaseCodeReview); ok {
			hint = fmt.Sprintf(`configure a distinct review model for defaults.%q (currently role %q) or pass a different reviewer model`, source, role)
		}
	}
	return lead + " (" + hint + ")"
}

// ---------------------------------------------------------------------------
// /review Slash Command Handler
// ---------------------------------------------------------------------------

// handleReview executes `/review [--with <consultant>] [--no-self-review] [target]`
// as an isolated read-only run with zero prior session history, host-collected
// diff screening, #847 self-review routing, optional --with <consultant>
// deterministic location-only comparison, and fail-safe advisory staging.
func handleReview(ctx context.Context, out io.Writer, sess *replSession, line string) {
	if !utf8.ValidString(line) {
		_, _ = fmt.Fprintln(out, invalidUTF8Warning)
		return
	}
	args, err := parseReviewArgs(line)
	if err != nil {
		_, _ = fmt.Fprintln(out, "review: "+describeFailure(err).line(reviewSlashUsage))
		return
	}

	// Validate consultant prerequisites before running git or any local model.
	var (
		consultantCfg consult.Consultant
		withConsult   = args.consultant != ""
	)
	if withConsult {
		switch {
		case sess == nil || sess.consultants == nil:
			_, _ = fmt.Fprintln(out, "consult disabled: no consultants.json (see -consultants-config)")
			return
		case !sess.interceptorsOn:
			_, _ = fmt.Fprintln(out, "consult requires -interceptors")
			return
		case sess.orch == nil:
			_, _ = fmt.Fprintln(out, "review failed: orchestrator unavailable")
			return
		}
		var ok bool
		consultantCfg, ok = sess.consultants[args.consultant]
		if !ok {
			_, _ = fmt.Fprintf(out, "unknown consultant %s\n", quotedField(args.consultant))
			return
		}
	}

	saved := resolveReviewCriteria(sess)
	if saved.refusal != "" {
		_, _ = fmt.Fprintln(out, "review failed: "+saved.refusal)
		return
	}
	criteria := saved.items

	runCtx, cancel := interruptContext(sess.sandboxNoticeContext(ctx), sess.interrupts)
	defer cancel()

	// Refresh project context first so approved PROJECT_CONTEXT is current and
	// drifted/untrusted documents are never injected.
	if err := refreshProjectContext(runCtx, out, sess); err != nil {
		_, _ = fmt.Fprintln(out, projectContextRefreshLine(err))
		return
	}
	if sess.canary.needsRenewal() {
		if err := sess.renewCanary(); err != nil {
			_, _ = fmt.Fprintln(out, errCanaryUnavailable)
			return
		}
	}

	// Pre-collect diff/status on the host via hardened internal/hostgit.
	collected, err := collectReviewDiff(runCtx, sess, args.target)
	if err != nil {
		switch {
		case errors.Is(err, context.Canceled):
			_, _ = fmt.Fprintln(out, "review canceled")
		case errors.Is(err, errReviewEmptyTarget):
			_, _ = fmt.Fprintln(out, "review: "+describeFailure(err).line("no changes to review"))
		default:
			_, _ = fmt.Fprintln(out, "review failed: "+describeFailure(err).line("diff could not be collected"))
		}
		return
	}
	if collected.redactedSpans > 0 {
		_, _ = fmt.Fprintf(out, "review: redacted %s in diff\n", plural(collected.redactedSpans, "secret span", "secret spans"))
	}

	var cfg *config.Config
	if sess.selection.effective != nil {
		cfg = sess.selection.effective.Config()
	}

	policy := provider.SelfReviewAllow
	if args.noSelfReview {
		policy = provider.SelfReviewRefuse
	}

	// Coordinate with background auto-index before model calls.
	endTurn, gateErr := sess.turnGate.BeginTurn(runCtx)
	if gateErr != nil {
		if runCtx.Err() != nil {
			_, _ = fmt.Fprintln(out, "review canceled")
		} else {
			_, _ = fmt.Fprintln(out, "review failed: "+describeFailure(gateErr).line("the background index could not yield"))
		}
		return
	}
	defer endTurn()

	// Resolve lazy "code-review" route, perform lazy destination admission,
	// enforce zero-traffic SelfReviewRefuse, and check CapToolCall support.
	supportsTools, budget, err := resolveReviewRoutePlan(runCtx, sess, policy)
	if err != nil {
		if errors.Is(err, errConsentNotShown) {
			sess.consentNotShown = &commandConsentError{command: "/review", err: err}
		}
		switch {
		case errors.Is(err, context.Canceled):
			_, _ = fmt.Fprintln(out, "review canceled")
		case errors.Is(err, provider.ErrSelfReviewRefused):
			_, _ = fmt.Fprintln(out, reviewSelfReviewRefusedLine(err, cfg))
		default:
			_, _ = fmt.Fprintln(out, "review failed: "+describeFailure(err).line("code-review route could not be resolved"))
		}
		return
	}

	var reviewTools []agent.Tool
	if supportsTools {
		reviewTools = selectReviewTools(sess)
	}

	intent := resolveReviewIntent(sess)
	req, structuredPrompt, err := buildReviewRequest(sess, collected, intent, criteria, reviewTools, budget)
	if err != nil {
		_, _ = fmt.Fprintln(out, "review failed: "+describeFailure(err).line("review request could not be constructed"))
		return
	}

	// Build ephemeral read-only orchestrator routed through #847's
	// newCodeReviewModelCaller. Approver = nil, Verifier = nil, zero prior
	// history, no checkpointJournal, no recordTurnAuthors, no sess.state mutation.
	noticeOut := newDedupLineWriter(out)
	caller := newCodeReviewModelCaller(sess, noticeOut, codeReviewOptions{
		policy:         policy,
		allowAdmission: true,
	})
	var reviewChain []agent.Interceptor
	switch {
	case sess.selection.flags.interceptors:
		reviewChain = interceptorsFor(sess.selection.flags, sess.canary)
	case sess.interceptorsOn:
		if cfgIC := sess.canary.configuredInterceptor(); cfgIC != nil {
			reviewChain = append(reviewChain, cfgIC)
		}
		reviewChain = append(reviewChain, interceptor.Defaults()...)
	default:
		reviewChain = defaultGuards()
	}
	reviewOrch := agent.New(
		caller,
		golemruntime.NewContextManager(sess.mixed),
		agent.WithInterceptors(reviewChain...),
	)

	res, runErr := reviewOrch.RunWithVerifier(runCtx, req, nil, nil)
	sess.usage.addRun(res)
	if canaryAborted(runErr) {
		sess.canary.burn()
	}
	if runErr != nil {
		if errors.Is(runErr, errConsentNotShown) {
			sess.consentNotShown = &commandConsentError{command: "/review", err: runErr}
		}
		switch {
		case errors.Is(runErr, context.Canceled) && !interceptor.SensitiveBlocked(runErr) && !canaryAborted(runErr):
			_, _ = fmt.Fprintln(out, "review canceled")
		case errors.Is(runErr, provider.ErrSelfReviewRefused):
			_, _ = fmt.Fprintln(out, reviewSelfReviewRefusedLine(runErr, cfg))
		default:
			_, _ = fmt.Fprintln(out, "review failed: "+describeFailure(runErr).line("code review did not complete"))
		}
		return
	}

	// Parse local review strictly with witnessed = nil because /review never
	// executes commands.
	localReport, err := analysis.ParseReviewReportWithCriteria(res.Answer, nil, criteria)
	if err != nil {
		_, _ = fmt.Fprintln(out, "review failed: "+describeFailure(err).line("local reviewer returned malformed structured output"))
		return
	}
	now := time.Now().UTC()
	if sess.clock != nil {
		now = sess.clock().UTC()
	}
	localReport.Target = collected.target
	localReport.GeneratedAt = now
	localReport.RouteOutcome = caller.lastResult.RouteOutcome
	if caller.lastResult.Reviewer.Key.Provider != "" {
		localReport.Provider = caller.lastResult.Reviewer.Key.Provider
		localReport.Model = caller.lastResult.Reviewer.Key.Model
	} else if caller.lastResult.RouteOutcome != nil {
		localReport.Provider = caller.lastResult.RouteOutcome.ActualModel.Provider
		localReport.Model = caller.lastResult.RouteOutcome.ActualModel.Model
	}
	localModelLabel := caller.lastResult.Reviewer.Key.String()
	if localModelLabel == "/" || localModelLabel == "" {
		if localReport.Provider != "" && localReport.Model != "" {
			localModelLabel = localReport.Provider + "/" + localReport.Model
		} else {
			localModelLabel = localReport.Model
		}
	}

	var (
		rendered       string
		advSource      = "review"
		advTool        = "golem/review"
		advModel       = localModelLabel
		consultTrailer string
	)

	if withConsult {
		_, _ = fmt.Fprintf(out, "consulting %s...\n", args.consultant)
		consultPrompt := analysis.StructuredReviewSystemPrompt + "\n\n" + structuredPrompt
		cr, cerr := consult.Run(runCtx, consultantCfg, consultPrompt+"\n")
		if cerr != nil {
			var ce *consult.Error
			if errors.As(cerr, &ce) {
				if ce.Code == "canceled" {
					_, _ = fmt.Fprintln(out, "consult canceled")
					return
				}
				_, _ = fmt.Fprintf(out, "consult failed: %s (%s)\n", ce.Code, ce.Reason)
			} else {
				_, _ = fmt.Fprintln(out, "consult failed: internal")
			}
			return
		}
		tool := cr.Adapter + " " + cr.Version
		if cr.Evidence.CodexTransport == "app-server" {
			tool = cr.Adapter + " app-server " + cr.Version
		}
		consultAdv, ierr := sess.orch.InspectAdvisory(runCtx, agent.Advisory{
			Source:  cr.Consultant,
			Tool:    tool,
			Model:   cr.Model,
			Digest:  cr.ContentSHA256,
			Content: cr.Answer,
			Origin:  agent.OriginModel,
		})
		if ierr != nil {
			_, _ = fmt.Fprintln(out, consultFailureLine(ierr))
			return
		}
		consultTrailer = consultAdv.Annotation

		consultReport, perr := analysis.ParseReviewReportWithCriteria(consultAdv.Content, nil, criteria)
		if perr != nil {
			_, _ = fmt.Fprintf(out, "review failed: consultant %s returned malformed structured output\n", quotedField(args.consultant))
			return
		}
		consultReport.Target = collected.target
		consultReport.GeneratedAt = now
		consultReport.Provider = cr.Consultant
		consultReport.Model = cr.Model

		cmp := compareReviewReports(localReport, consultReport)
		rendered = formatComparisonReviewOutput(
			localReport,
			caller.lastResult.Label,
			cr.Consultant,
			cr.Model,
			consultReport,
			cmp,
		)
		advSource = "review+" + cr.Consultant
		advTool = "golem/review + " + consultAdv.Tool
		advModel = localModelLabel + " + " + cr.Model
	} else {
		rendered = formatSingleReviewOutput(localReport, caller.lastResult.Label)
	}

	// Stage one agent.Advisory on success only. When -interceptors is active,
	// inspect the staged advisory through sess.orch.InspectAdvisory; otherwise
	// local /review validates without requiring -interceptors.
	rawAdv := buildReviewAdvisory(advSource, advTool, advModel, rendered)
	if matcher := sessionBaseSecretMatcher(sess); matcher(rawAdv.Content) {
		_, _ = fmt.Fprintln(out, "review failed: output matches a configured credential")
		return
	}

	var stagedAdv agent.Advisory
	if sess.interceptorsOn && sess.orch != nil {
		inspected, ierr := sess.orch.InspectAdvisory(runCtx, rawAdv)
		if ierr != nil {
			_, _ = fmt.Fprintln(out, reviewAdvisoryFailureLine(ierr))
			return
		}
		stagedAdv = inspected
	} else {
		if verr := agent.ValidateAdvisory(&rawAdv); verr != nil {
			_, _ = fmt.Fprintln(out, "review failed: advisory validation failed")
			return
		}
		stagedAdv = rawAdv
	}

	// Cancellation can arrive during rendering or advisory inspection.
	// Commit the slot before announcing its replacement.
	if runCtx.Err() != nil {
		_, _ = fmt.Fprintln(out, "review canceled")
		return
	}
	prior := sess.advisory
	sess.advisory = &stagedAdv
	sess.recordDecisionAdvisoryStaged(out, stagedAdv.Source, stagedAdv.Digest)
	if prior != nil {
		_, _ = fmt.Fprintf(out, "replaced staged advice from %s\n", prior.Source)
	}

	displayContent := stagedAdv.Content
	if isTerminalOutput(out) {
		displayContent = sanitizeTerminalStream(displayContent)
	}
	_, _ = io.WriteString(out, displayContent)
	if !strings.HasSuffix(displayContent, "\n") {
		_, _ = fmt.Fprintln(out)
	}
	if stagedAdv.Annotation != "" {
		_, _ = fmt.Fprintln(out, strings.TrimRight(stagedAdv.Annotation, "\n"))
	} else if consultTrailer != "" {
		_, _ = fmt.Fprintln(out, strings.TrimRight(consultTrailer, "\n"))
	}
	_, _ = fmt.Fprintln(out, "staged for the next goal")
}
