package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/kstruzzieri/go-llm/agent"
	"github.com/kstruzzieri/go-llm/agent/interceptor"
	"github.com/kstruzzieri/go-llm/agent/tools"
	"github.com/kstruzzieri/go-llm/internal/promptfence"
	"github.com/kstruzzieri/go-llm/internal/secretscan"
)

const (
	// mentionPerItemMaxBytes bounds the body of any single expanded mention.
	mentionPerItemMaxBytes = 64 * 1024
	// mentionTotalMaxBytes bounds the combined body bytes of all expanded
	// mentions in a single REPL turn.
	mentionTotalMaxBytes = 128 * 1024
	// maxMentionsPerTurn bounds unique inline mentions expanded in one turn.
	maxMentionsPerTurn = 16

	mentionGitTimeout = 5 * time.Second
	mentionGHTimeout  = 15 * time.Second
	// mentionGHMetaCap bounds `gh pr view --json` output. GitHub accepts a
	// 65536-character body, which JSON escaping and multi-byte text push well
	// past 64 KiB, so the cap leaves room for the largest real description;
	// only its first 4 KiB is kept after decoding.
	mentionGHMetaCap = 512 * 1024

	mentionWithheldDiffLine = "[withheld: diff for credential path]"
	// mentionProducerCutLine ends output that git or gh produced past the
	// mention's cap, so a cut diff is never read as the whole one.
	mentionProducerCutLine = "[truncated: the output continues past this mention's limit]"
)

type mentionKind uint8

const (
	mentionFile mentionKind = iota + 1
	mentionDiff
	mentionStaged
	mentionPR
)

type mentionRef struct {
	kind mentionKind
	arg  string
}

func (m mentionRef) label() string {
	switch m.kind {
	case mentionFile:
		return "@file:" + m.arg
	case mentionDiff:
		return "@diff"
	case mentionStaged:
		return "@staged"
	case mentionPR:
		return "@pr:" + m.arg
	default:
		return ""
	}
}

type mentionExpansion struct {
	Prompt          string
	ForeignExposure string
	Count           int
	RedactedSpans   int
}

type mentionLimits struct {
	perItemBytes int
	totalBytes   int
}

func defaultMentionLimits() mentionLimits {
	return mentionLimits{
		perItemBytes: mentionPerItemMaxBytes,
		totalBytes:   mentionTotalMaxBytes,
	}
}

// parseMentions extracts deduplicated inline context mentions (@file:<path>,
// @diff, @staged, @pr:<num>) in first-seen order. It fails closed on malformed
// @file: or @pr: tokens and caps unique mentions at maxMentionsPerTurn.
func parseMentions(prompt string) ([]mentionRef, error) {
	var refs []mentionRef
	seen := make(map[mentionRef]struct{})
	add := func(ref mentionRef) error {
		if _, ok := seen[ref]; ok {
			return nil
		}
		if len(refs) >= maxMentionsPerTurn {
			return fmt.Errorf("too many mentions (maximum %d per turn)", maxMentionsPerTurn)
		}
		seen[ref] = struct{}{}
		refs = append(refs, ref)
		return nil
	}

	for i := 0; i < len(prompt); {
		if prompt[i] != '@' {
			_, size := utf8.DecodeRuneInString(prompt[i:])
			i += size
			continue
		}
		if i > 0 && !isMentionStartBoundary(prompt[:i]) {
			i++
			continue
		}

		rest := prompt[i:]
		switch {
		case strings.HasPrefix(rest, "@file:"):
			arg, consumed, err := parseFileMention(rest)
			if err != nil {
				return nil, err
			}
			if err := add(mentionRef{kind: mentionFile, arg: arg}); err != nil {
				return nil, err
			}
			i += consumed
		case strings.HasPrefix(rest, "@pr:"):
			arg, consumed, err := parsePRMention(rest)
			if err != nil {
				return nil, err
			}
			if err := add(mentionRef{kind: mentionPR, arg: arg}); err != nil {
				return nil, err
			}
			i += consumed
		case matchKeywordMention(rest, "@diff"):
			if err := add(mentionRef{kind: mentionDiff}); err != nil {
				return nil, err
			}
			i += len("@diff")
		case matchKeywordMention(rest, "@staged"):
			if err := add(mentionRef{kind: mentionStaged}); err != nil {
				return nil, err
			}
			i += len("@staged")
		default:
			i++
		}
	}
	return refs, nil
}

func isMentionStartBoundary(prefix string) bool {
	r, _ := utf8.DecodeLastRuneInString(prefix)
	return unicode.IsSpace(r) || r == '(' || r == '['
}

func matchKeywordMention(rest, kw string) bool {
	if !strings.HasPrefix(rest, kw) {
		return false
	}
	if len(rest) == len(kw) {
		return true
	}
	next, size := utf8.DecodeRuneInString(rest[len(kw):])
	if unicode.IsSpace(next) {
		return true
	}
	switch next {
	case ',', ';', '!', '?', ')', ']':
		return true
	case '.':
		// Allow sentence-ending period only (followed by EOF or whitespace),
		// never @diff.go or @diff.patch.
		after := len(kw) + size
		if after == len(rest) {
			return true
		}
		afterRune, _ := utf8.DecodeRuneInString(rest[after:])
		return unicode.IsSpace(afterRune)
	default:
		return false
	}
}

func parseFileMention(rest string) (string, int, error) {
	const prefix = "@file:"
	body := rest[len(prefix):]
	if body == "" {
		return "", 0, errors.New("@file requires a workspace-relative path")
	}
	if body[0] == '"' {
		end := strings.IndexByte(body[1:], '"')
		if end < 0 {
			return "", 0, errors.New("@file has an unterminated quoted path")
		}
		p := body[1 : 1+end]
		if p == "" {
			return "", 0, errors.New("@file requires a non-empty path")
		}
		return p, len(prefix) + end + 2, nil
	}
	end := strings.IndexFunc(body, unicode.IsSpace)
	if end < 0 {
		end = len(body)
	}
	raw := body[:end]
	trimmed := trimUnquotedFilePunctuation(raw)
	if trimmed == "" {
		return "", 0, errors.New("@file requires a workspace-relative path")
	}
	return trimmed, len(prefix) + end, nil
}

func trimUnquotedFilePunctuation(s string) string {
	for len(s) > 0 {
		last := s[len(s)-1]
		switch last {
		case ',', ';', '!', '?', ')', ']':
			s = s[:len(s)-1]
		case '.':
			// Preserve explicit dot-segments like ".", "..", "a/.", "a/.." so
			// escape/directory checks see them rather than stripping them away.
			if s == "." || s == ".." || strings.HasSuffix(s, "/.") || strings.HasSuffix(s, "/..") || strings.HasSuffix(s, `\..`) {
				return s
			}
			s = s[:len(s)-1]
		default:
			return s
		}
	}
	return s
}

func parsePRMention(rest string) (string, int, error) {
	const prefix = "@pr:"
	body := rest[len(prefix):]
	end := strings.IndexFunc(body, unicode.IsSpace)
	if end < 0 {
		end = len(body)
	}
	raw := strings.TrimRight(body[:end], ",;!?.)]")
	if !validPRNumber(raw) {
		return "", 0, fmt.Errorf("invalid @pr number %s (want a positive pull request number)", cappedQuotedField(raw))
	}
	return raw, len(prefix) + end, nil
}

func validPRNumber(s string) bool {
	if len(s) == 0 || len(s) > 9 || s[0] < '1' || s[0] > '9' {
		return false
	}
	for i := 1; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

type mentionError struct{ reason string }

func (e *mentionError) Error() string        { return e.reason }
func (e *mentionError) humanFacts() []string { return []string{e.reason} }

func newMentionError(reason string) error {
	return &mentionError{reason: gitContextText(reason)}
}

// expandMentions expands inline REPL context mentions into freshly fenced
// blocks appended after prompt. When prompt contains no mentions it performs
// zero I/O and returns prompt unchanged.
func expandMentions(ctx context.Context, out io.Writer, sess *replSession, prompt string) (mentionExpansion, error) {
	exp, err := expandMentionsWithLimits(ctx, out, sess, prompt, defaultMentionLimits())
	if err != nil && !errors.Is(err, context.Canceled) && !errors.Is(err, context.DeadlineExceeded) {
		return mentionExpansion{}, newMentionError(err.Error())
	}
	return exp, err
}

// File reads use the workspace pinned at startup. Git and gh use pathnames,
// so check that same identity around their work and between commands.
func (sess *replSession) verifyMentionRoot() error {
	if err := sess.mentionWorkspace.VerifyRoot(); err != nil {
		return errors.New("workspace root changed")
	}
	return nil
}

func expandMentionsWithLimits(ctx context.Context, out io.Writer, sess *replSession, prompt string, limits mentionLimits) (mentionExpansion, error) {
	refs, err := parseMentions(prompt)
	if err != nil {
		return mentionExpansion{}, err
	}
	if len(refs) == 0 {
		return mentionExpansion{Prompt: prompt}, nil
	}
	if sess == nil || sess.root == "" || sess.mentionWorkspace == nil {
		return mentionExpansion{}, errors.New("workspace root is unavailable for inline mentions")
	}

	type resolvedMention struct {
		ref      mentionRef
		content  string
		external bool
	}

	remaining := limits.totalBytes
	var items []resolvedMention
	var foreignExposure string
	totalRedacted := 0

	for _, ref := range refs {
		if err := ctx.Err(); err != nil {
			return mentionExpansion{}, err
		}
		if err := sess.verifyMentionRoot(); err != nil {
			return mentionExpansion{}, err
		}
		var (
			raw      string
			external bool
			rerr     error
		)
		switch ref.kind {
		case mentionFile:
			raw, rerr = resolveFileMention(ctx, sess.mentionWorkspace, ref.arg)
		case mentionDiff, mentionStaged:
			raw, rerr = resolveGitDiffMention(ctx, sess, ref.kind == mentionStaged, limits.perItemBytes)
		case mentionPR:
			var bodySpans int
			raw, bodySpans, rerr = resolvePRMention(ctx, sess, ref.arg, limits.perItemBytes)
			totalRedacted += bodySpans
			external = true
			if rerr == nil {
				foreignExposure = "mention:pr"
			}
		}
		if rerr != nil {
			return mentionExpansion{}, rerr
		}
		if err := sess.verifyMentionRoot(); err != nil {
			return mentionExpansion{}, err
		}

		// Screen full content before truncation so a secret at or across a
		// truncation boundary cannot slip through. A producer that stopped
		// at its own cap has already dropped its half-read tail
		// (dropDanglingTail), which no scan could recognize.
		screened, spans, serr := screenMentionContent(sess, ref, raw)
		if serr != nil {
			return mentionExpansion{}, serr
		}
		totalRedacted += spans

		itemCap := min(limits.perItemBytes, remaining)
		if itemCap <= 0 {
			items = append(items, resolvedMention{
				ref:      ref,
				content:  "[omitted: inline mention budget exceeded]",
				external: external,
			})
			continue
		}
		bounded, truncated := truncateMentionContent(screened, itemCap)
		if truncated {
			// Re-screen after truncation in case cutting changed a token boundary.
			var extra int
			bounded, extra, serr = screenMentionContent(sess, ref, bounded)
			if serr != nil {
				return mentionExpansion{}, serr
			}
			totalRedacted += extra
		}
		if external && sess.interceptorsOn {
			if ierr := inspectPRMention(ctx, ref, bounded, prMentionDetectors()); ierr != nil {
				return mentionExpansion{}, ierr
			}
		}
		remaining -= len(bounded)
		items = append(items, resolvedMention{
			ref:      ref,
			content:  bounded,
			external: external,
		})
	}

	if totalRedacted > 0 && out != nil {
		_, _ = fmt.Fprintf(out, "mentions: redacted %s\n", plural(totalRedacted, "secret span", "secret spans"))
	}

	// Mint the fence AFTER all mention bytes are finalized and screened so no
	// untrusted content can contain the fence ID.
	fence := promptfence.New()
	var b strings.Builder
	b.WriteString(prompt)
	for _, item := range items {
		b.WriteString("\n\n")
		region := "mention-context"
		if item.external {
			region = "mention-external-pr"
		}
		b.WriteString(fence.Open(region))
		b.WriteByte('\n')
		b.WriteString(fence.Lead(promptfence.FlattenLine(gitContextText(item.ref.label()))))
		b.WriteByte('\n')
		b.WriteString(item.content)
		if !strings.HasSuffix(item.content, "\n") {
			b.WriteByte('\n')
		}
		b.WriteString(fence.Close(region))
	}
	finalPrompt := b.String()
	if len(finalPrompt) > maxGoalBytes {
		return mentionExpansion{}, fmt.Errorf("expanded prompt with mentions exceeds %d bytes", maxGoalBytes)
	}
	return mentionExpansion{
		Prompt:          finalPrompt,
		ForeignExposure: foreignExposure,
		Count:           len(items),
		RedactedSpans:   totalRedacted,
	}, nil
}

func screenMentionContent(sess *replSession, ref mentionRef, content string) (string, int, error) {
	if sess != nil && sess.secretMatcher != nil && sess.secretMatcher(content) {
		return "", 0, fmt.Errorf("%s refused: content matches a configured credential", gitContextText(ref.label()))
	}
	if ref.kind == mentionDiff || ref.kind == mentionStaged || ref.kind == mentionPR {
		redacted, count := secretscan.RedactDiff(content)
		return redacted, count, nil
	}
	findings := secretscan.Scan(content)
	if len(findings) == 0 {
		return content, 0, nil
	}
	return secretscan.Redact(content, findings), len(findings), nil
}

// prMentionDetectors selects the three injection detectors from
// interceptor.Defaults by concrete type so construction and relative order
// stay the library's, mirroring defaultGuards.
func prMentionDetectors() []agent.Interceptor {
	var out []agent.Interceptor
	for _, ic := range interceptor.Defaults() {
		switch ic.(type) {
		case interceptor.ZeroWidth, interceptor.Encoding, interceptor.Typoglycemia:
			out = append(out, ic)
		}
	}
	if len(out) != 3 {
		panic(fmt.Sprintf("golem: PR mention detectors: matched %d of 3 in interceptor.Defaults", len(out)))
	}
	return out
}

// inspectPRMention screens one finalized, bounded @pr payload under
// OriginForeign before fencing (#972). Blocking, aborting, or unknown verdicts
// and detector errors fail closed with a bounded reason that never echoes PR
// content. Allow and tag verdicts admit the PR without recording findings.
// At step 0 each detector reports at most one finding for the expanded
// message, so a strong phrase can take precedence over a weak PR phrase.
func inspectPRMention(ctx context.Context, ref mentionRef, content string, detectors []agent.Interceptor) error {
	in := agent.InputInspection{
		Messages: []agent.InspectedMessage{{
			StateIndex: 0,
			Role:       "user",
			Origin:     agent.OriginForeign,
			Content:    content,
		}},
	}
	for _, det := range detectors {
		if err := ctx.Err(); err != nil {
			return err
		}
		name := det.Name()
		if name == "" {
			name = "interceptor"
		}
		findings, err := det.InspectInput(ctx, in)
		if err != nil {
			if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
				return err
			}
			return fmt.Errorf("%s refused: %s detector failed", gitContextText(ref.label()), gitContextText(name))
		}
		for _, f := range findings {
			if f.Verdict == agent.VerdictAllow || f.Verdict == agent.VerdictTag {
				continue
			}
			rule := f.Rule
			if rule == "" {
				rule = "unspecified"
			}
			return fmt.Errorf("%s refused: blocked by %s (%s)", gitContextText(ref.label()), gitContextText(name), gitContextText(rule))
		}
	}
	return nil
}

// dropDanglingTail removes what a producer's cut left half-read at the end of
// s: the last, unfinished line, and any key block whose END line was never
// read. Screening recognizes only a whole token and a whole key, so either
// half would otherwise reach the prompt in the clear. Whatever its label, a
// BEGIN with no END after it is dropped from the start of its line.
func dropDanglingTail(s string) string {
	s = s[:strings.LastIndexByte(s, '\n')+1]
	for {
		begin := strings.LastIndex(s, "-----BEGIN ")
		if begin < 0 || strings.Contains(s[begin:], "-----END ") {
			return s
		}
		s = s[:strings.LastIndexByte(s[:begin], '\n')+1]
	}
}

func truncateMentionContent(s string, maxBytes int) (string, bool) {
	if len(s) <= maxBytes {
		return s, false
	}
	marker := fmt.Sprintf("\n[truncated at %d bytes]", maxBytes)
	if maxBytes <= len(marker) {
		return truncateProjectContextPrefix(s, maxBytes), true
	}
	return truncateProjectContextPrefix(s, maxBytes-len(marker)) + marker, true
}

func resolveFileMention(ctx context.Context, ws *tools.Workspace, rawPath string) (string, error) {
	if rawPath == "" {
		return "", errors.New("@file requires a workspace-relative path")
	}
	if strings.IndexByte(rawPath, 0) >= 0 || strings.IndexFunc(rawPath, func(r rune) bool {
		return unicode.IsControl(r) || unicode.Is(unicode.Cf, r)
	}) >= 0 {
		return "", fmt.Errorf("@file:%s refused: invalid path characters", gitContextText(rawPath))
	}
	if filepath.IsAbs(rawPath) {
		return "", fmt.Errorf("@file:%s refused: absolute paths are not allowed", gitContextText(rawPath))
	}
	cleaned := filepath.ToSlash(filepath.Clean(rawPath))
	if cleaned == ".." || strings.HasPrefix(cleaned, "../") {
		return "", fmt.Errorf("@file:%s refused: path escapes the workspace root", gitContextText(rawPath))
	}
	if interceptor.IsCredentialPath(rawPath) || interceptor.IsCredentialPath(cleaned) {
		return "", fmt.Errorf("@file:%s refused: credential path", gitContextText(rawPath))
	}

	argsJSON, err := json.Marshal(struct {
		Path string `json:"path"`
	}{Path: rawPath})
	if err != nil {
		return "", fmt.Errorf("@file:%s failed: encode path", gitContextText(rawPath))
	}
	res, err := tools.NewReadFile(ws).Invoke(ctx, argsJSON)
	if err != nil {
		return "", fmt.Errorf("@file:%s failed: the file could not be read", gitContextText(rawPath))
	}
	// For a path-only call read_file's refusal is one of a fixed set of
	// path-free messages (agent/tools toolErrMessage), not an error's text,
	// so it is shown.
	if res.IsError {
		return "", fmt.Errorf("@file:%s refused: %s", gitContextText(rawPath), gitContextText(res.Content))
	}
	return res.Content, nil
}

func resolveGitDiffMention(ctx context.Context, sess *replSession, staged bool, maxBytes int) (string, error) {
	root := sess.root
	label := "@diff"
	if staged {
		label = "@staged"
	}
	if _, err := exec.LookPath("git"); err != nil {
		return "", fmt.Errorf("%s failed: git is unavailable", label)
	}
	gitCtx, cancel := context.WithTimeout(ctx, mentionGitTimeout)
	defer cancel()

	// Reuse gitcontext's repository identity and local config safety prechecks
	// so core.worktree relocation and repo-local filter/include drivers are refused.
	topOut, err := runGit(gitCtx, "git", root, "--no-pager", "rev-parse", "--show-toplevel")
	if err != nil {
		if gitNotRepository(err) {
			return "", fmt.Errorf("%s failed: workspace is not a git repository", label)
		}
		if major, minor, old := oldGit(gitCtx, "git", root, err); old {
			return "", fmt.Errorf("%s failed: Git %d.%d is older than %d.%d", label, major, minor, gitLazyFetchMajor, gitLazyFetchMinor)
		}
		return "", gitMentionFailure(gitCtx, label, "git rev-parse --show-toplevel")
	}
	rawTop := topOut.String()
	if topOut.Truncated || !strings.HasSuffix(rawTop, "\n") || strings.IndexByte(rawTop, 0) >= 0 {
		return "", fmt.Errorf("%s failed: malformed git repository root", label)
	}
	toplevel := filepath.FromSlash(strings.TrimSuffix(rawTop, "\n"))
	if filepath.IsAbs(toplevel) && filepath.Clean(toplevel) == toplevel {
		if discovered := nearestGitEntry(root); discovered != toplevel {
			return "", fmt.Errorf("%s refused: repository worktree is relocated", label)
		}
	}
	if _, err := workspacePrefix(toplevel, root); err != nil {
		return "", fmt.Errorf("%s refused: workspace is outside repository root", label)
	}
	if err := sess.verifyMentionRoot(); err != nil {
		return "", err
	}
	if key, _, err := gitLocalFilterDriver(gitCtx, "git", root); err != nil {
		return "", fmt.Errorf("%s refused: git safety precheck failed", label)
	} else if key != "" {
		return "", fmt.Errorf("%s refused: repository config defines restricted key %s", label, gitContextText(key))
	}

	// The prechecks above read this repository's config only. A populated
	// gitlink is a second repository with a config of its own, and plain diff
	// enters it twice: it runs `git status` there to look for dirt (that
	// repository's clean filters run), and under a user-level
	// diff.submodule=diff it runs `git diff` there (its textconv and external
	// diff drivers run). --ignore-submodules=dirty and --submodule=short keep
	// git out of it, as loadGitContext's status call does; a moved submodule
	// commit is still shown. diff.autoRefreshIndex=false keeps a stat-only
	// mismatch from rewriting .git/index: a mention reads, it does not write.
	args := []string{"-c", "diff.autoRefreshIndex=false", "--no-lazy-fetch", "--no-pager", "diff"}
	if staged {
		args = append(args, "--cached")
	}
	args = append(args, "--ignore-submodules=dirty", "--submodule=short", "--no-ext-diff", "--no-textconv", "--no-color", "--", ".")
	cmd, err := hostGitCommand(gitCtx, "git", root, root, gitContextEnv(), args...)
	if err != nil {
		return "", gitMentionFailure(gitCtx, label, "git diff")
	}
	stdout := &capWriter{max: maxBytes + 1}
	stderr := &capWriter{max: gitContextStderrCap}
	cmd.Stdout, cmd.Stderr = stdout, stderr
	cmd.WaitDelay = gitContextWaitDelay
	if err := sess.verifyMentionRoot(); err != nil {
		return "", err
	}
	if err := cmd.Run(); err != nil {
		return "", gitMentionFailure(gitCtx, label, "git diff")
	}
	diff := stdout.String()
	if stdout.Truncated {
		return stripCredentialDiffSections(dropDanglingTail(diff)) + mentionProducerCutLine + "\n", nil
	}
	if strings.TrimSpace(diff) == "" {
		if staged {
			return "(no staged changes)", nil
		}
		return "(no unstaged changes)", nil
	}
	return stripCredentialDiffSections(diff), nil
}

// gitMentionFailure is a failed git step of label in golem's own words. Git's
// output and the launcher's error text are never shown (#917): the user runs
// step to read them. An expired or canceled ctx stays in the chain, so the
// REPL reports the interruption instead.
func gitMentionFailure(ctx context.Context, label, step string) error {
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("%s failed: %w", label, err)
	}
	return fmt.Errorf("%s failed: %s did not succeed; run it in the workspace to see why", label, step)
}

type ghPRMetadata struct {
	Number      int    `json:"number"`
	Title       string `json:"title"`
	State       string `json:"state"`
	BaseRefName string `json:"baseRefName"`
	HeadRefName string `json:"headRefName"`
	URL         string `json:"url"`
	Body        string `json:"body"`
	Author      struct {
		Login string `json:"login"`
	} `json:"author"`
}

// resolvePRMention returns the pull request's rendered metadata and diff, and
// how many secret spans it redacted in the description before cutting it.
func resolvePRMention(ctx context.Context, sess *replSession, num string, maxBytes int) (string, int, error) {
	if !validPRNumber(num) {
		return "", 0, fmt.Errorf("invalid @pr number %s", cappedQuotedField(num))
	}
	prCtx, cancel := context.WithTimeout(ctx, mentionGHTimeout)
	defer cancel()

	run := func(args []string, capBytes int) ([]byte, bool, error) {
		if sess != nil && sess.mentionRunGH != nil {
			return sess.mentionRunGH(prCtx, args...)
		}
		out, err := runGHCommand(prCtx, "gh", sess.root, capBytes, args...)
		if err != nil {
			return nil, false, err
		}
		return []byte(out.String()), out.Truncated, nil
	}

	metaRaw, metaCut, err := run([]string{
		"pr", "view", num, "--json",
		"number,title,state,author,baseRefName,headRefName,url,body",
	}, mentionGHMetaCap)
	if err != nil {
		return "", 0, ghMentionFailure(prCtx, num, "view", err)
	}
	if metaCut {
		return "", 0, fmt.Errorf("@pr:%s failed: PR metadata exceeds %d bytes", num, mentionGHMetaCap)
	}

	var meta ghPRMetadata
	if err := json.Unmarshal(metaRaw, &meta); err != nil {
		return "", 0, fmt.Errorf("@pr:%s failed: malformed PR metadata", num)
	}

	if err := sess.verifyMentionRoot(); err != nil {
		return "", 0, err
	}
	diffRaw, diffCut, err := run([]string{"pr", "diff", num}, maxBytes+1)
	if err != nil {
		return "", 0, ghMentionFailure(prCtx, num, "diff", err)
	}

	var b strings.Builder
	fmt.Fprintf(&b, "PR #%s: %s\n", num, gitContextText(meta.Title))
	if meta.State != "" {
		fmt.Fprintf(&b, "State: %s\n", gitContextText(meta.State))
	}
	if meta.Author.Login != "" {
		fmt.Fprintf(&b, "Author: %s\n", gitContextText(meta.Author.Login))
	}
	if meta.BaseRefName != "" || meta.HeadRefName != "" {
		fmt.Fprintf(&b, "Branches: %s <- %s\n", gitContextText(meta.BaseRefName), gitContextText(meta.HeadRefName))
	}
	if meta.URL != "" {
		fmt.Fprintf(&b, "URL: %s\n", gitContextText(meta.URL))
	}
	bodySpans := 0
	if body := strings.TrimSpace(meta.Body); body != "" {
		const maxPRBodyBytes = 4 * 1024
		// Screened before the cut, like every mention body.
		body, bodySpans, err = screenMentionContent(sess, mentionRef{kind: mentionPR, arg: num}, body)
		if err != nil {
			return "", 0, err
		}
		body, _ = truncateMentionContent(body, maxPRBodyBytes)
		b.WriteString("\nDescription:\n")
		b.WriteString(body)
		b.WriteByte('\n')
	}
	b.WriteString("\nDiff:\n")
	diff := string(diffRaw)
	if diffCut {
		diff = dropDanglingTail(diff)
	}
	diff = stripCredentialDiffSections(diff)
	switch {
	case diffCut:
		b.WriteString(diff + mentionProducerCutLine + "\n")
	case strings.TrimSpace(diff) == "":
		b.WriteString("(empty diff)\n")
	default:
		b.WriteString(diff)
	}
	return b.String(), bodySpans, nil
}

// errGHInsideWorkspace is runGHCommand's refusal of a gh the workspace holds.
var errGHInsideWorkspace = errors.New("gh: refusing executable inside workspace")

// ghMentionFailure is a failed `gh pr <step> <num>` in golem's own words.
// gh's output and the launcher's error text are never shown (#917): the user
// runs the command to read them. An expired or canceled ctx stays in the
// chain, so the REPL reports the interruption instead.
func ghMentionFailure(ctx context.Context, num, step string, err error) error {
	switch {
	case ctx.Err() != nil:
		return fmt.Errorf("@pr:%s failed: %w", num, ctx.Err())
	case errors.Is(err, exec.ErrNotFound):
		return fmt.Errorf("@pr:%s failed: gh is unavailable", num)
	case errors.Is(err, errGHInsideWorkspace):
		return fmt.Errorf("@pr:%s refused: the gh executable is inside the workspace", num)
	}
	return fmt.Errorf("@pr:%s failed: gh pr %s %s did not succeed; run it in the workspace to see why", num, step, num)
}

// runGHCommand executes gh strictly argv-first (no shell, no stdin), filtering
// PATH outside the workspace and refusing any gh binary resolved inside the
// workspace. Classified in hostgit_launch_ast_test.go. Its errors carry gh's
// own text and are for ghMentionFailure to classify, never for a human line.
func runGHCommand(ctx context.Context, ghPath, workspace string, maxStdout int, args ...string) (*capWriter, error) {
	if maxStdout <= 0 {
		maxStdout = mentionPerItemMaxBytes + 1
	}
	env, err := hostGitFilterPath(os.Environ(), workspace)
	if err != nil {
		return nil, err
	}
	env = append(env, "GH_PROMPT_DISABLED=1", "NO_COLOR=1", "GH_PAGER=cat")

	cmd := exec.CommandContext(ctx, ghPath, args...)
	if cmd.Err != nil {
		return nil, fmt.Errorf("gh: %w", cmd.Err)
	}
	if !filepath.IsAbs(cmd.Path) {
		return nil, fmt.Errorf("gh: refusing relative executable path %s", gitContextText(cmd.Path))
	}
	resolved, err := filepath.EvalSymlinks(cmd.Path)
	if err != nil {
		return nil, fmt.Errorf("gh: resolve executable: %w", err)
	}
	ws, err := filepath.EvalSymlinks(workspace)
	if err != nil {
		return nil, fmt.Errorf("gh: resolve workspace: %w", err)
	}
	inside, err := pathWithin(resolved, ws)
	if err != nil || inside {
		return nil, errGHInsideWorkspace
	}

	cmd.Path = resolved
	cmd.Dir = workspace
	cmd.Env = env
	cmd.Stdin = nil
	stdout := &capWriter{max: maxStdout}
	stderr := &capWriter{max: gitContextStderrCap}
	cmd.Stdout, cmd.Stderr = stdout, stderr
	cmd.WaitDelay = gitContextWaitDelay
	if err := cmd.Run(); err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if msg := strings.TrimSpace(stderr.String()); msg != "" {
			return nil, fmt.Errorf("gh %s failed: %s", strings.Join(args[:min(2, len(args))], " "), gitContextText(msg))
		}
		return nil, fmt.Errorf("gh %s failed", strings.Join(args[:min(2, len(args))], " "))
	}
	return stdout, nil
}

// stripCredentialDiffSections removes the patch content of any unified diff
// section whose header names a credential path (matching
// interceptor.IsCredentialPath), replacing that section with a fixed notice.
func stripCredentialDiffSections(diff string) string {
	if diff == "" {
		return diff
	}
	lines := strings.SplitAfter(diff, "\n")
	var out strings.Builder
	var section []string

	flush := func() {
		if len(section) == 0 {
			return
		}
		if diffSectionTouchesCredentialPath(section) {
			out.WriteString(mentionWithheldDiffLine + "\n")
		} else {
			for _, l := range section {
				out.WriteString(l)
			}
		}
		section = section[:0]
	}

	for _, line := range lines {
		if strings.HasPrefix(line, "diff --git ") || strings.HasPrefix(line, "diff -") {
			flush()
		}
		section = append(section, line)
	}
	flush()
	return out.String()
}

func diffSectionTouchesCredentialPath(lines []string) bool {
	for _, line := range lines {
		trimmed := strings.TrimRight(line, "\r\n")
		switch {
		case strings.HasPrefix(trimmed, "diff --git "):
			if anyDiffPathCredential(strings.TrimPrefix(trimmed, "diff --git ")) {
				return true
			}
		case strings.HasPrefix(trimmed, "diff -"):
			if anyDiffPathCredential(trimmed[len("diff -"):]) {
				return true
			}
		case strings.HasPrefix(trimmed, "--- "):
			if isDiffHeaderPathCredential(strings.TrimPrefix(trimmed, "--- ")) {
				return true
			}
		case strings.HasPrefix(trimmed, "+++ "):
			if isDiffHeaderPathCredential(strings.TrimPrefix(trimmed, "+++ ")) {
				return true
			}
		case strings.HasPrefix(trimmed, "rename from "):
			if isDiffHeaderPathCredential(strings.TrimPrefix(trimmed, "rename from ")) {
				return true
			}
		case strings.HasPrefix(trimmed, "rename to "):
			if isDiffHeaderPathCredential(strings.TrimPrefix(trimmed, "rename to ")) {
				return true
			}
		case strings.HasPrefix(trimmed, "copy from "):
			if isDiffHeaderPathCredential(strings.TrimPrefix(trimmed, "copy from ")) {
				return true
			}
		case strings.HasPrefix(trimmed, "copy to "):
			if isDiffHeaderPathCredential(strings.TrimPrefix(trimmed, "copy to ")) {
				return true
			}
		}
	}
	return false
}

func anyDiffPathCredential(rest string) bool {
	b := []byte(rest)
	for len(b) > 0 {
		b = bytes.TrimLeft(b, " \t")
		if len(b) == 0 {
			break
		}
		if b[0] == '"' {
			if p, n, ok := unquoteGitPath(b); ok {
				if isDiffPathCandidateCredential(p) {
					return true
				}
				b = b[n:]
				continue
			}
		}
		end := bytes.IndexAny(b, " \t")
		if end < 0 {
			end = len(b)
		}
		token := string(b[:end])
		if isDiffPathCandidateCredential(token) {
			return true
		}
		b = b[end:]
	}
	return false
}

func isDiffHeaderPathCredential(rest string) bool {
	rest = strings.TrimSpace(rest)
	if rest == "" || rest == "/dev/null" {
		return false
	}
	// Unified diff headers may append a tab + timestamp.
	if tab := strings.IndexByte(rest, '\t'); tab >= 0 {
		rest = rest[:tab]
	}
	if strings.HasPrefix(rest, "\"") {
		if p, _, ok := unquoteGitPath([]byte(rest)); ok {
			return isDiffPathCandidateCredential(p)
		}
	}
	return isDiffPathCandidateCredential(rest)
}

func isDiffPathCandidateCredential(p string) bool {
	p = strings.Trim(p, `"`)
	if p == "" || p == "/dev/null" {
		return false
	}
	if interceptor.IsCredentialPath(p) {
		return true
	}
	// Git diff prefixes paths with a/ or b/ (or i/, w/, c/, o/).
	if len(p) > 2 && p[1] == '/' {
		if interceptor.IsCredentialPath(p[2:]) {
			return true
		}
	}
	return false
}

func unquoteGitPath(s []byte) (string, int, bool) {
	if len(s) == 0 || s[0] != '"' {
		return "", 0, false
	}
	var out []byte
	for i := 1; i < len(s); i++ {
		switch c := s[i]; {
		case c == '"':
			return string(out), i + 1, true
		case c != '\\':
			out = append(out, c)
		default:
			i++
			if i >= len(s) {
				return "", 0, false
			}
			switch e := s[i]; e {
			case 'a':
				out = append(out, '\a')
			case 'b':
				out = append(out, '\b')
			case 'f':
				out = append(out, '\f')
			case 'n':
				out = append(out, '\n')
			case 'r':
				out = append(out, '\r')
			case 't':
				out = append(out, '\t')
			case 'v':
				out = append(out, '\v')
			case '"', '\\':
				out = append(out, e)
			default:
				if e < '0' || e > '3' || i+2 >= len(s) ||
					s[i+1] < '0' || s[i+1] > '7' || s[i+2] < '0' || s[i+2] > '7' {
					return "", 0, false
				}
				v, err := strconv.ParseUint(string(s[i:i+3]), 8, 8)
				if err != nil {
					return "", 0, false
				}
				out = append(out, byte(v))
				i += 2
			}
		}
	}
	return "", 0, false
}
