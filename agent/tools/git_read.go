package tools

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/kstruzzieri/go-llm/agent"
	"github.com/kstruzzieri/go-llm/agent/interceptor"
	"github.com/kstruzzieri/go-llm/internal/hostgit"
)

const (
	// gitToolMaxBytes is the 64 KiB output cap for every read-only VCS tool.
	gitToolMaxBytes = 64 * 1024
	// gitToolRawReadCap bounds bytes read from a git subprocess before
	// credential-path stripping and final 64 KiB capping.
	gitToolRawReadCap = 256 * 1024
	// gitToolTimeout bounds each read-only VCS tool invocation.
	gitToolTimeout = 10 * time.Second

	gitLogDefaultLimit = 20
	gitLogMaxLimit     = 100
	gitMaxRefBytes     = 256
	gitMaxPaths        = 64
	gitMaxPathBytes    = 4096
)

// gitDiffFormatArgs fixes the patch format the screening below reads. The
// a/ and b/ prefixes are pinned because diff.srcPrefix and diff.dstPrefix can
// otherwise rewrite a header so that no path in it looks like a credential.
// --relative names files from the workspace, as every other tool does, when the
// workspace is a subdirectory of the repository.
//
// ponytail: git ignores --relative in combined (merge) diff headers, so those
// alone stay repository-relative; rewrite them here if that proves confusing.
var gitDiffFormatArgs = []string{
	"--ignore-submodules=dirty", "--submodule=short", "--no-ext-diff", "--no-textconv", "--no-color",
	"--relative", "--src-prefix=a/", "--dst-prefix=b/",
}

// GitStatus is the read-only git_status library tool bound to a workspace.
type GitStatus struct {
	ws      *Workspace
	gitPath string // empty uses "git"; test seam only
}

// GitDiff is the read-only git_diff library tool bound to a workspace.
type GitDiff struct {
	ws      *Workspace
	gitPath string
}

// GitLog is the read-only git_log library tool bound to a workspace.
type GitLog struct {
	ws      *Workspace
	gitPath string
}

// GitShow is the read-only git_show library tool bound to a workspace.
type GitShow struct {
	ws      *Workspace
	gitPath string
}

var (
	_ agent.Tool       = (*GitStatus)(nil)
	_ agent.OriginTool = (*GitStatus)(nil)
	_ agent.Tool       = (*GitDiff)(nil)
	_ agent.OriginTool = (*GitDiff)(nil)
	_ agent.Tool       = (*GitLog)(nil)
	_ agent.OriginTool = (*GitLog)(nil)
	_ agent.Tool       = (*GitShow)(nil)
	_ agent.OriginTool = (*GitShow)(nil)
)

// NewGitStatus builds the read-only git_status tool bound to ws.
func NewGitStatus(ws *Workspace) *GitStatus { return &GitStatus{ws: ws} }

// NewGitDiff builds the read-only git_diff tool bound to ws.
func NewGitDiff(ws *Workspace) *GitDiff { return &GitDiff{ws: ws} }

// NewGitLog builds the read-only git_log tool bound to ws.
func NewGitLog(ws *Workspace) *GitLog { return &GitLog{ws: ws} }

// NewGitShow builds the read-only git_show tool bound to ws.
func NewGitShow(ws *Workspace) *GitShow { return &GitShow{ws: ws} }

// NewGitReadTools returns the four read-only VCS library tools bound to ws in
// canonical order: git_status, git_diff, git_log, git_show.
func NewGitReadTools(ws *Workspace) []agent.Tool {
	return []agent.Tool{
		NewGitStatus(ws),
		NewGitDiff(ws),
		NewGitLog(ws),
		NewGitShow(ws),
	}
}

func gitReadEffect() agent.Effect {
	return agent.Effect{
		Class:     agent.Read,
		Approval:  agent.ApprovalNever,
		OutputCap: gitToolMaxBytes + markerHeadroom,
	}
}

// --- git_status ---

type gitStatusArgs struct{}

// Spec returns the model-facing git_status schema.
func (*GitStatus) Spec() agent.ToolSpec {
	return agent.ToolSpec{
		Name:        "git_status",
		Description: "Show the current Git branch, upstream tracking summary, and working-tree status for the workspace (read-only). Credential paths are withheld and output is capped at 64 KiB.",
		Parameters:  json.RawMessage(`{"type":"object","properties":{},"additionalProperties":false}`),
	}
}

// Effect declares read-only, never-approval with headroom for the truncation marker.
func (*GitStatus) Effect() agent.Effect { return gitReadEffect() }

// Origin declares workspace-local provenance.
func (*GitStatus) Origin() agent.Origin { return agent.OriginWorkspace }

// Invoke executes hardened read-only `git status` scoped to the workspace.
func (t *GitStatus) Invoke(ctx context.Context, raw json.RawMessage) (agent.ToolResult, error) {
	if t == nil || t.ws == nil {
		return errResult("git_status: tool is not bound to a workspace"), nil
	}
	var args gitStatusArgs
	if err := decodeGitToolArgs(raw, &args); err != nil {
		return errResult("invalid arguments: " + err.Error()), nil
	}
	if err := t.ws.VerifyRoot(); err != nil {
		return t.ws.toolErrorResult(err), nil
	}

	runCtx, cancel := context.WithTimeout(ctx, gitToolTimeout)
	defer cancel()

	opts, _, err := hostgit.PrepareReadOnly(runCtx, t.gitPath, t.ws.root)
	if err != nil {
		return handleGitToolError(ctx, runCtx, "git_status", err)
	}
	out, err := hostgit.Run(runCtx, opts, gitToolRawReadCap,
		// --short is porcelain v1 plus relative paths, once color is off.
		"-c", "status.relativePaths=true", "-c", "color.status=false",
		"--no-optional-locks", "status",
		"--short", "--branch", "--no-renames",
		"--untracked-files=normal", "--ignore-submodules=dirty",
		"--", ".",
	)
	if err != nil {
		return handleGitToolError(ctx, runCtx, "git_status", err)
	}
	if err := t.ws.VerifyRoot(); err != nil {
		return t.ws.toolErrorResult(err), nil
	}

	text := out.String()
	if out.Truncated {
		text = hostgit.DropDanglingTail(text)
	}
	filtered, withheld := hostgit.FilterCredentialStatusLines(text)
	if withheld > 0 {
		noun := "path"
		if withheld != 1 {
			noun = "paths"
		}
		if filtered != "" && !strings.HasSuffix(filtered, "\n") {
			filtered += "\n"
		}
		filtered += fmt.Sprintf("[%d credential %s withheld]\n", withheld, noun)
	}
	content, truncated, _ := hostgit.ScreenAndBound(filtered, out.Truncated, gitToolMaxBytes, false)
	return agent.ToolResult{Content: content, Truncated: truncated}, nil
}

// --- git_diff ---

type gitDiffArgs struct {
	Staged   bool     `json:"staged"`
	Base     string   `json:"base"`
	Ref      string   `json:"ref"`
	Paths    []string `json:"paths"`
	StatOnly bool     `json:"stat_only"`
}

// Spec returns the model-facing git_diff schema.
func (*GitDiff) Spec() agent.ToolSpec {
	return agent.ToolSpec{
		Name:        "git_diff",
		Description: "Show a read-only Git diff for the workspace. Supports unstaged changes (default), staged changes (staged=true), or comparing against a validated base commit/ref (and optional target ref), optionally filtered to workspace-relative paths or stat_only summary. Credential paths are excluded, secrets are redacted, and output is capped at 64 KiB.",
		Parameters: json.RawMessage(`{
  "type":"object",
  "properties":{
    "staged":{"type":"boolean","description":"diff staged changes in the index (optional; mutually exclusive with ref)"},
    "base":{"type":"string","description":"base commit or ref to compare against (optional; must not start with '-')"},
    "ref":{"type":"string","description":"target commit or ref to compare against base (optional; requires base, mutually exclusive with staged)"},
    "paths":{"type":"array","items":{"type":"string"},"description":"workspace-relative file or directory paths to filter (optional)"},
    "stat_only":{"type":"boolean","description":"return diffstat summary only instead of patch hunks (optional)"}
  },
  "additionalProperties":false
}`),
	}
}

// Effect declares read-only, never-approval with headroom for the truncation marker.
func (*GitDiff) Effect() agent.Effect { return gitReadEffect() }

// Origin declares workspace-local provenance.
func (*GitDiff) Origin() agent.Origin { return agent.OriginWorkspace }

// Invoke executes hardened read-only `git diff` scoped to the workspace.
func (t *GitDiff) Invoke(ctx context.Context, raw json.RawMessage) (agent.ToolResult, error) {
	if t == nil || t.ws == nil {
		return errResult("git_diff: tool is not bound to a workspace"), nil
	}
	var args gitDiffArgs
	if err := decodeGitToolArgs(raw, &args); err != nil {
		return errResult("invalid arguments: " + err.Error()), nil
	}
	if args.Ref != "" && args.Base == "" {
		return errResult("invalid arguments: ref requires base"), nil
	}
	if args.Staged && args.Ref != "" {
		return errResult("invalid arguments: staged cannot be combined with ref"), nil
	}
	if args.Base != "" {
		if err := validateGitRef(args.Base); err != nil {
			return errResult("invalid base ref: " + err.Error()), nil
		}
	}
	if args.Ref != "" {
		if err := validateGitRef(args.Ref); err != nil {
			return errResult("invalid ref: " + err.Error()), nil
		}
	}
	paths, err := validateGitPaths(args.Paths)
	if err != nil {
		return errResult(err.Error()), nil
	}
	if err := t.ws.VerifyRoot(); err != nil {
		return t.ws.toolErrorResult(err), nil
	}

	runCtx, cancel := context.WithTimeout(ctx, gitToolTimeout)
	defer cancel()

	opts, _, err := hostgit.PrepareReadOnly(runCtx, t.gitPath, t.ws.root)
	if err != nil {
		return handleGitToolError(ctx, runCtx, "git_diff", err)
	}

	var baseOID, refOID string
	if args.Base != "" {
		baseOID, err = resolveCommitOID(runCtx, opts, args.Base)
		if err != nil {
			return handleGitRefError(ctx, runCtx, "git_diff", "base", err)
		}
	}
	if args.Ref != "" {
		refOID, err = resolveCommitOID(runCtx, opts, args.Ref)
		if err != nil {
			return handleGitRefError(ctx, runCtx, "git_diff", "ref", err)
		}
	}

	gitArgs := []string{"diff"}
	if args.Staged {
		gitArgs = append(gitArgs, "--cached")
	}
	gitArgs = append(gitArgs, gitDiffFormatArgs...)
	if args.StatOnly {
		gitArgs = append(gitArgs, "--stat", "--stat-width=4096", "--stat-name-width=4096", "--stat-graph-width=40")
	}
	if baseOID != "" {
		gitArgs = append(gitArgs, baseOID)
	}
	if refOID != "" {
		gitArgs = append(gitArgs, refOID)
	}
	gitArgs = append(gitArgs, "--")
	gitArgs = append(gitArgs, paths...)

	if baseOID != "" || refOID != "" {
		if err := t.ws.VerifyRoot(); err != nil {
			return t.ws.toolErrorResult(err), nil
		}
	}
	out, err := hostgit.Run(runCtx, opts, gitToolRawReadCap, gitArgs...)
	if err != nil {
		return handleGitToolError(ctx, runCtx, "git_diff", err)
	}
	if err := t.ws.VerifyRoot(); err != nil {
		return t.ws.toolErrorResult(err), nil
	}

	text := out.String()
	if out.Truncated {
		text = hostgit.DropDanglingTail(text)
	}
	if !out.Truncated && strings.TrimSpace(text) == "" {
		switch {
		case args.Staged:
			return agent.ToolResult{Content: "(no staged changes)"}, nil
		case args.Base != "":
			return agent.ToolResult{Content: "(no differences)"}, nil
		default:
			return agent.ToolResult{Content: "(no unstaged changes)"}, nil
		}
	}
	if args.StatOnly {
		filtered, withheld := hostgit.FilterCredentialStatLines(text)
		if withheld > 0 {
			noun := "path"
			if withheld != 1 {
				noun = "paths"
			}
			if filtered != "" && !strings.HasSuffix(filtered, "\n") {
				filtered += "\n"
			}
			filtered += fmt.Sprintf("[%d credential %s withheld]\n", withheld, noun)
		}
		text = filtered
	} else {
		text = hostgit.StripCredentialDiffSections(text, hostgit.DefaultWithheldDiffLine)
	}
	content, truncated, _ := hostgit.ScreenAndBound(text, out.Truncated, gitToolMaxBytes, !args.StatOnly)
	return agent.ToolResult{Content: content, Truncated: truncated}, nil
}

// --- git_log ---

type gitLogArgs struct {
	Limit  int      `json:"limit"`
	Ref    string   `json:"ref"`
	Paths  []string `json:"paths"`
	Format string   `json:"format"`
}

// Spec returns the model-facing git_log schema.
func (*GitLog) Spec() agent.ToolSpec {
	return agent.ToolSpec{
		Name:        "git_log",
		Description: "Show bounded read-only Git commit history for the workspace. Supports limit (1-100, default 20), optional starting commit/ref, optional workspace-relative paths, and allowlisted format ('oneline' or 'medium'). Secrets are redacted and output is capped at 64 KiB.",
		Parameters: json.RawMessage(`{
  "type":"object",
  "properties":{
    "limit":{"type":"integer","description":"maximum number of commits to return (1-100, default 20)"},
    "ref":{"type":"string","description":"starting commit or ref (optional, default HEAD; must not start with '-')"},
    "paths":{"type":"array","items":{"type":"string"},"description":"workspace-relative file or directory paths to filter history (optional)"},
    "format":{"type":"string","enum":["oneline","medium"],"description":"output format: 'oneline' (default) or 'medium'"}
  },
  "additionalProperties":false
}`),
	}
}

// Effect declares read-only, never-approval with headroom for the truncation marker.
func (*GitLog) Effect() agent.Effect { return gitReadEffect() }

// Origin declares workspace-local provenance.
func (*GitLog) Origin() agent.Origin { return agent.OriginWorkspace }

// Invoke executes hardened read-only `git log` scoped to the workspace.
func (t *GitLog) Invoke(ctx context.Context, raw json.RawMessage) (agent.ToolResult, error) {
	if t == nil || t.ws == nil {
		return errResult("git_log: tool is not bound to a workspace"), nil
	}
	var args gitLogArgs
	if err := decodeGitToolArgs(raw, &args); err != nil {
		return errResult("invalid arguments: " + err.Error()), nil
	}
	limit := args.Limit
	if limit == 0 {
		limit = gitLogDefaultLimit
	}
	if limit < 1 || limit > gitLogMaxLimit {
		return errResult(fmt.Sprintf("invalid limit %d: must be between 1 and %d", limit, gitLogMaxLimit)), nil
	}
	var fmtArg string
	switch args.Format {
	case "", "oneline":
		fmtArg = "--format=%h %cs %an: %s"
	case "medium":
		fmtArg = "--format=commit %H%nAuthor: %an%nDate: %cI%n%n%B%n---"
	default:
		return errResult("invalid format: must be 'oneline' or 'medium'"), nil
	}
	if args.Ref != "" {
		if err := validateGitRef(args.Ref); err != nil {
			return errResult("invalid ref: " + err.Error()), nil
		}
	}
	paths, err := validateGitPaths(args.Paths)
	if err != nil {
		return errResult(err.Error()), nil
	}
	if err := t.ws.VerifyRoot(); err != nil {
		return t.ws.toolErrorResult(err), nil
	}

	runCtx, cancel := context.WithTimeout(ctx, gitToolTimeout)
	defer cancel()

	opts, layout, err := hostgit.PrepareReadOnly(runCtx, t.gitPath, t.ws.root)
	if err != nil {
		return handleGitToolError(ctx, runCtx, "git_log", err)
	}
	paths = historyPathspec(layout, paths)

	var refOID string
	if args.Ref != "" {
		refOID, err = resolveCommitOID(runCtx, opts, args.Ref)
		if err != nil {
			return handleGitRefError(ctx, runCtx, "git_log", "ref", err)
		}
	}

	gitArgs := []string{
		"log", "--no-color", "--no-show-signature", "--no-decorate",
		"--no-ext-diff", "--no-textconv",
		"-n", strconv.Itoa(limit),
		fmtArg,
	}
	if refOID != "" {
		gitArgs = append(gitArgs, refOID)
	}
	gitArgs = append(gitArgs, "--")
	gitArgs = append(gitArgs, paths...)

	if refOID != "" {
		if err := t.ws.VerifyRoot(); err != nil {
			return t.ws.toolErrorResult(err), nil
		}
	}
	out, err := hostgit.Run(runCtx, opts, gitToolRawReadCap, gitArgs...)
	if err != nil {
		if args.Ref == "" && isUnbornHeadError(err) {
			return agent.ToolResult{Content: "(no commits yet)"}, nil
		}
		return handleGitToolError(ctx, runCtx, "git_log", err)
	}
	if err := t.ws.VerifyRoot(); err != nil {
		return t.ws.toolErrorResult(err), nil
	}

	text := out.String()
	if !out.Truncated && strings.TrimSpace(text) == "" {
		return agent.ToolResult{Content: "(no matching commits)"}, nil
	}
	content, truncated, _ := hostgit.ScreenAndBound(text, out.Truncated, gitToolMaxBytes, false)
	return agent.ToolResult{Content: content, Truncated: truncated}, nil
}

// --- git_show ---

type gitShowArgs struct {
	Ref      string   `json:"ref"`
	StatOnly bool     `json:"stat_only"`
	Paths    []string `json:"paths"`
}

// Spec returns the model-facing git_show schema.
func (*GitShow) Spec() agent.ToolSpec {
	return agent.ToolSpec{
		Name:        "git_show",
		Description: "Show a single Git commit (or annotated tag pointing to a commit) with metadata and patch or diffstat summary (read-only). Ref must be a single commit/tag reference (no leading '-', ranges, or blob/path specs). Credential paths are excluded, secrets are redacted, and output is capped at 64 KiB.",
		Parameters: json.RawMessage(`{
  "type":"object",
  "properties":{
    "ref":{"type":"string","description":"single commit or tag reference to inspect (required; must not start with '-' or contain ranges)"},
    "stat_only":{"type":"boolean","description":"return commit metadata and diffstat summary only (optional)"},
    "paths":{"type":"array","items":{"type":"string"},"description":"workspace-relative file or directory paths to filter the commit diff (optional)"}
  },
  "required":["ref"],
  "additionalProperties":false
}`),
	}
}

// Effect declares read-only, never-approval with headroom for the truncation marker.
func (*GitShow) Effect() agent.Effect { return gitReadEffect() }

// Origin declares workspace-local provenance.
func (*GitShow) Origin() agent.Origin { return agent.OriginWorkspace }

// Invoke executes hardened read-only `git show` for a validated commit or tag.
func (t *GitShow) Invoke(ctx context.Context, raw json.RawMessage) (agent.ToolResult, error) {
	if t == nil || t.ws == nil {
		return errResult("git_show: tool is not bound to a workspace"), nil
	}
	var args gitShowArgs
	if err := decodeGitToolArgs(raw, &args); err != nil {
		return errResult("invalid arguments: " + err.Error()), nil
	}
	if args.Ref == "" {
		return errResult("ref is required"), nil
	}
	if err := validateGitRef(args.Ref); err != nil {
		return errResult("invalid ref: " + err.Error()), nil
	}
	paths, err := validateGitPaths(args.Paths)
	if err != nil {
		return errResult(err.Error()), nil
	}
	if err := t.ws.VerifyRoot(); err != nil {
		return t.ws.toolErrorResult(err), nil
	}

	runCtx, cancel := context.WithTimeout(ctx, gitToolTimeout)
	defer cancel()

	opts, layout, err := hostgit.PrepareReadOnly(runCtx, t.gitPath, t.ws.root)
	if err != nil {
		return handleGitToolError(ctx, runCtx, "git_show", err)
	}
	paths = historyPathspec(layout, paths)

	oid, err := resolveShowObjectOID(runCtx, opts, args.Ref)
	if err != nil {
		return handleGitRefError(ctx, runCtx, "git_show", "ref", err)
	}

	// --sparse keeps the commit's own header when it touches none of paths;
	// without it git prints nothing at all.
	gitArgs := append([]string{"show", "--sparse", "--no-show-signature", "--format=medium"}, gitDiffFormatArgs...)
	if args.StatOnly {
		gitArgs = append(gitArgs, "--stat", "--stat-width=4096", "--stat-name-width=4096", "--stat-graph-width=40")
	} else {
		gitArgs = append(gitArgs, "--patch")
	}
	gitArgs = append(gitArgs, oid, "--")
	gitArgs = append(gitArgs, paths...)

	if err := t.ws.VerifyRoot(); err != nil {
		return t.ws.toolErrorResult(err), nil
	}
	out, err := hostgit.Run(runCtx, opts, gitToolRawReadCap, gitArgs...)
	if err != nil {
		return handleGitToolError(ctx, runCtx, "git_show", err)
	}
	if err := t.ws.VerifyRoot(); err != nil {
		return t.ws.toolErrorResult(err), nil
	}

	text := out.String()
	if out.Truncated {
		text = hostgit.DropDanglingTail(text)
	}
	if args.StatOnly {
		filtered, withheld := hostgit.FilterCredentialStatLines(text)
		if withheld > 0 {
			noun := "path"
			if withheld != 1 {
				noun = "paths"
			}
			if filtered != "" && !strings.HasSuffix(filtered, "\n") {
				filtered += "\n"
			}
			filtered += fmt.Sprintf("[%d credential %s withheld]\n", withheld, noun)
		}
		text = filtered
	} else {
		text = hostgit.StripCredentialDiffSections(text, hostgit.DefaultWithheldDiffLine)
	}
	content, truncated, _ := hostgit.ScreenAndBound(text, out.Truncated, gitToolMaxBytes, !args.StatOnly)
	return agent.ToolResult{Content: content, Truncated: truncated}, nil
}

// --- shared validation & resolution helpers ---

func decodeGitToolArgs(raw json.RawMessage, dst any) error {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return nil
	}
	dec := json.NewDecoder(bytes.NewReader(trimmed))
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		return err
	}
	if err := dec.Decode(&struct{}{}); err != io.EOF {
		return errors.New("unexpected trailing JSON input")
	}
	return nil
}

// validateGitRef enforces strict single-reference syntax: no leading '-', no
// whitespace or control characters, no range expressions ('..'), no object-path
// syntax (':'), no reflog/parent-expansion operators ('@{', '^@', '^!', '^-'),
// and no shell/glob metacharacters.
func validateGitRef(ref string) error {
	if ref == "" {
		return errors.New("ref must not be empty")
	}
	if len(ref) > gitMaxRefBytes {
		return fmt.Errorf("ref exceeds %d bytes", gitMaxRefBytes)
	}
	if strings.HasPrefix(ref, "-") {
		return errors.New("ref must not start with '-'")
	}
	for _, r := range ref {
		if unicode.IsSpace(r) || unicode.IsControl(r) || unicode.Is(unicode.Cf, r) {
			return errors.New("ref contains invalid whitespace or control characters")
		}
		switch r {
		case ':', '\\', '*', '?', '[', ']', '{', '}':
			return errors.New("ref contains disallowed syntax")
		}
	}
	for _, bad := range []string{"..", "@{", "^@", "^!", "^-"} {
		if strings.Contains(ref, bad) {
			return errors.New("ref must name a single commit or tag without range syntax")
		}
	}
	return nil
}

// validateGitPaths verifies workspace-relative paths for git pathspecs: no
// leading '-' or ':' pathspec magic, no absolute paths, no '..' escapes, no
// control characters, and no credential paths. Empty paths defaults to ".".
func validateGitPaths(paths []string) ([]string, error) {
	if len(paths) == 0 {
		return []string{"."}, nil
	}
	if len(paths) > gitMaxPaths {
		return nil, fmt.Errorf("too many paths (maximum %d)", gitMaxPaths)
	}
	out := make([]string, 0, len(paths))
	for _, p := range paths {
		if p == "" {
			return nil, errors.New("path must not be empty")
		}
		if len(p) > gitMaxPathBytes {
			return nil, fmt.Errorf("path exceeds %d bytes", gitMaxPathBytes)
		}
		if strings.IndexByte(p, 0) >= 0 || strings.IndexFunc(p, func(r rune) bool {
			return unicode.IsControl(r) || unicode.Is(unicode.Cf, r)
		}) >= 0 {
			return nil, errors.New("path contains invalid control characters")
		}
		if strings.HasPrefix(p, "-") {
			return nil, errors.New("path must not start with '-'")
		}
		if strings.HasPrefix(p, ":") {
			return nil, errors.New("path must not use git pathspec magic (':')")
		}
		if filepath.IsAbs(p) || strings.HasPrefix(p, "/") || strings.HasPrefix(p, `\`) || filepath.VolumeName(p) != "" || (len(p) >= 2 && p[1] == ':') {
			return nil, errors.New("absolute paths are not allowed")
		}
		slash := strings.ReplaceAll(p, `\`, "/")
		cleaned := path.Clean(slash)
		if cleaned == ".." || strings.HasPrefix(cleaned, "../") {
			return nil, errors.New("path escapes the workspace root")
		}
		if strings.HasPrefix(cleaned, "-") {
			return nil, errors.New("path must not start with '-'")
		}
		if strings.HasPrefix(cleaned, ":") {
			return nil, errors.New("path must not use git pathspec magic (':')")
		}
		if interceptor.IsCredentialPath(p) || interceptor.IsCredentialPath(slash) || interceptor.IsCredentialPath(cleaned) {
			return nil, errors.New("refused: credential path is not accessible")
		}
		out = append(out, cleaned)
	}
	return out, nil
}

// historyPathspec drops a lone "." at the repository root. Any pathspec makes
// git simplify history, so a --no-ff merge or an empty commit disappears from
// log and show, HEAD included, and there "." selects everything anyway.
func historyPathspec(layout hostgit.RepoLayout, paths []string) []string {
	if layout.Prefix == "" && len(paths) == 1 && paths[0] == "." {
		return nil
	}
	return paths
}

var errUnsupportedGitObject = errors.New("object is not a commit or tag")

func parseHexOID(raw string) (string, bool) {
	if !strings.HasSuffix(raw, "\n") {
		return "", false
	}
	oid := strings.TrimSuffix(raw, "\n")
	if len(oid) != 40 && len(oid) != 64 {
		return "", false
	}
	for i := 0; i < len(oid); i++ {
		c := oid[i]
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return "", false
		}
	}
	return oid, true
}

func resolveCommitOID(ctx context.Context, opts hostgit.CommandOptions, ref string) (string, error) {
	out, err := hostgit.Run(ctx, opts, hostgit.DefaultStderrCap, "rev-parse", "--verify", "--end-of-options", ref+"^{commit}")
	if err != nil {
		return "", err
	}
	oid, ok := parseHexOID(out.String())
	if !ok {
		return "", errors.New("malformed commit object id")
	}
	return oid, nil
}

// resolveShowObjectOID resolves ref to a commit or annotated tag OID, proving
// that even an annotated tag peels to a commit so git_show can never dump a
// raw blob or tree object bypassing diff-header credential screening.
func resolveShowObjectOID(ctx context.Context, opts hostgit.CommandOptions, ref string) (string, error) {
	out, err := hostgit.Run(ctx, opts, hostgit.DefaultStderrCap, "rev-parse", "--verify", "--end-of-options", ref+"^{object}")
	if err != nil {
		return "", err
	}
	oid, ok := parseHexOID(out.String())
	if !ok {
		return "", errors.New("malformed object id")
	}
	typeOut, err := hostgit.Run(ctx, opts, hostgit.DefaultStderrCap, "cat-file", "-t", "--", oid)
	if err != nil {
		return "", err
	}
	objType := strings.TrimSpace(typeOut.String())
	switch objType {
	case "commit":
		return oid, nil
	case "tag":
		if _, err := resolveCommitOID(ctx, opts, oid); err != nil {
			return "", errUnsupportedGitObject
		}
		return oid, nil
	default:
		return "", errUnsupportedGitObject
	}
}

func isUnbornHeadError(err error) bool {
	var exit *hostgit.ExitError
	if !errors.As(err, &exit) || exit.Code != 128 {
		return false
	}
	return strings.Contains(exit.Stderr, "does not have any commits yet") ||
		strings.Contains(exit.Stderr, "bad default revision 'HEAD'")
}

func handleGitRefError(parentCtx, runCtx context.Context, toolName, field string, err error) (agent.ToolResult, error) {
	if errors.Is(err, errUnsupportedGitObject) {
		return errResult(fmt.Sprintf("%s: %s must resolve to a commit or commit tag (blobs and trees are refused)", toolName, field)), nil
	}
	if parentCtx.Err() != nil {
		return agent.ToolResult{}, parentCtx.Err()
	}
	if runCtx.Err() != nil {
		return errResult(toolName + " timed out"), nil
	}
	var exit *hostgit.ExitError
	if errors.As(err, &exit) {
		return errResult(fmt.Sprintf("%s: unknown or invalid %s reference", toolName, field)), nil
	}
	return handleGitToolError(parentCtx, runCtx, toolName, err)
}

func handleGitToolError(parentCtx, runCtx context.Context, toolName string, err error) (agent.ToolResult, error) {
	if parentCtx.Err() != nil {
		return agent.ToolResult{}, parentCtx.Err()
	}
	if runCtx.Err() != nil {
		return errResult(toolName + " timed out"), nil
	}
	if errors.Is(err, exec.ErrNotFound) {
		return errResult(toolName + ": git is unavailable"), nil
	}
	var verErr *hostgit.VersionError
	if errors.As(err, &verErr) {
		return errResult(toolName + ": git 2.45 or later is required"), nil
	}
	var cfgErr *hostgit.LocalConfigViolation
	if errors.As(err, &cfgErr) {
		return errResult(fmt.Sprintf("%s refused: repository config defines restricted key %s", toolName, hostgit.SafeConfigKey(cfgErr.Key))), nil
	}
	var relocErr *hostgit.RelocatedWorktreeError
	if errors.As(err, &relocErr) {
		return errResult(toolName + " refused: repository worktree is relocated (core.worktree)"), nil
	}
	if hostgit.IsNotRepository(err) {
		return errResult(toolName + ": workspace is not a git repository"), nil
	}
	var exit *hostgit.ExitError
	if errors.As(err, &exit) {
		if strings.Contains(exit.Stderr, "safe.bareRepository") {
			return errResult(toolName + " refused: bare repository is not supported"), nil
		}
		if strings.Contains(exit.Stderr, "detected dubious ownership") {
			return errResult(toolName + " refused: the repository is owned by another user (global safe.directory entries are not read)"), nil
		}
		return errResult(fmt.Sprintf("%s failed: git exited with status %d", toolName, exit.Code)), nil
	}
	if errors.Is(err, hostgit.ErrExecutableInWorkspace) {
		return errResult(toolName + " refused: git executable is inside the workspace"), nil
	}
	return errResult(toolName + " failed: unable to run git safely"), nil
}
