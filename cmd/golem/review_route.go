// cmd/golem/review_route.go
//
// Multi-author tracking, workspace dirty-edit attribution, lazy "code-review"
// route planning/admission, and the self-review visibility/refusal execution
// seam (#847).
package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/kstruzzieri/go-llm/agent"
	"github.com/kstruzzieri/go-llm/agent/interceptor"
	agenttools "github.com/kstruzzieri/go-llm/agent/tools"
	"github.com/kstruzzieri/go-llm/config"
	"github.com/kstruzzieri/go-llm/internal/hostgit"
	"github.com/kstruzzieri/go-llm/internal/providerbootstrap"
	"github.com/kstruzzieri/go-llm/provider"
)

const (
	reviewGitStatusMaxBytes = 256 * 1024
	reviewDirtyHashMaxBytes = 4 * 1024 * 1024
)

func (s *replSession) syncAuthorsFromSession() {
	if s == nil {
		return
	}
	if s.session == nil {
		s.resetAuthorState()
		return
	}
	authors, attr, unattr := normalizeAuthorState(
		s.session.authors,
		s.session.attributedDirty,
		s.session.unattributedDirty,
	)
	s.authorModels = authors
	s.attributedDirty = attr
	s.unattributedDirty = unattr
	s.dirtyBaselineCaptured = len(attr) > 0 || len(unattr) > 0
}

func (s *replSession) resetAuthorState() {
	if s == nil {
		return
	}
	s.authorModels = nil
	s.dirtyBaselineCaptured = false
	s.attributedDirty = nil
	s.unattributedDirty = nil
}

type modelIdentityResolver interface {
	IdentityFor(key provider.ModelKey, digest string) provider.ModelIdentity
}

func resolveModelIdentity(resolver modelIdentityResolver, key provider.ModelKey, digest string) provider.ModelIdentity {
	if key.Provider == "" || key.Model == "" {
		return provider.ModelIdentity{}
	}
	if resolver != nil {
		return resolver.IdentityFor(key, digest)
	}
	return provider.ModelIdentity{
		Key:    key,
		Model:  key.Model,
		Digest: digest,
	}
}

func (s *replSession) identityResolver() modelIdentityResolver {
	if s == nil {
		return nil
	}
	if resolver, ok := s.selection.models.(modelIdentityResolver); ok {
		return resolver
	}
	return nil
}

// recordTurnAuthors records every canonical model identity that participated
// in an authoring turn (main steps plus delegating tools such as delegate_code),
// updates git dirty-file attribution for changes made during the turn, and
// persists the updated state to sessions.db when session persistence is active.
func (s *replSession) recordTurnAuthors(
	ctx context.Context,
	res agent.Result,
	models modelIdentityResolver,
	preDirty map[string]string,
	preDirtyOK bool,
) error {
	if s == nil {
		return nil
	}
	if models == nil {
		models = s.identityResolver()
	}
	recordKey := func(key provider.ModelKey) {
		if key.Provider == "" || key.Model == "" {
			return
		}
		id := resolveModelIdentity(models, key, "")
		s.authorModels = provider.AppendUniqueModelIdentity(s.authorModels, id)
	}

	for _, step := range res.Steps {
		if step.RouteOutcome != nil {
			recordKey(step.RouteOutcome.ActualModel)
		}
	}
	for _, tc := range res.ToolCalls {
		if tc.RouteOutcome != nil && tc.RouteOutcome.ActualModel != (provider.ModelKey{}) {
			recordKey(tc.RouteOutcome.ActualModel)
			continue
		}
		if tc.Name == "delegate_code" && len(tc.Provenance) > 0 {
			var proposal agenttools.DelegateProposal
			if err := json.Unmarshal(tc.Provenance, &proposal); err == nil {
				recordKey(proposal.Body.Model)
			}
		}
	}

	s.updateAttributedGitDirty(ctx, preDirty, preDirtyOK)
	saved := s.session
	// Keep unsaved first turns in memory until there is a durable conversation.
	if saved == nil || saved.db == nil || saved.revision == 0 {
		return nil
	}
	if slices.Equal(s.authorModels, saved.authors) && maps.Equal(s.attributedDirty, saved.attributedDirty) && maps.Equal(s.unattributedDirty, saved.unattributedDirty) {
		return nil
	}
	if err := saved.saveAuthorState(ctx, s.authorModels, s.attributedDirty, s.unattributedDirty); err != nil {
		return err
	}
	s.syncAuthorsFromSession()
	return nil
}

// capturePreTurnGitBaseline snapshots dirty working-tree files right before an
// authoring turn starts. Any files already dirty (or externally modified since
// the previous turn) are recorded in unattributedDirty so post-turn attribution
// only credits changes made during the turn itself.
func (s *replSession) capturePreTurnGitBaseline(ctx context.Context) (map[string]string, bool) {
	if s == nil || s.root == "" {
		return nil, false
	}
	snap, inGit, err := captureGitDirtySnapshot(ctx, s.root)
	if !inGit || err != nil {
		return nil, false
	}
	s.reconcilePreTurnDirtyLocked(snap)
	s.dirtyBaselineCaptured = true
	return snap, true
}

func (s *replSession) reconcilePreTurnDirtyLocked(preDirty map[string]string) {
	for path, attrHash := range s.attributedDirty {
		curHash, stillDirty := preDirty[path]
		if !stillDirty {
			delete(s.attributedDirty, path)
			continue
		}
		if curHash != attrHash {
			delete(s.attributedDirty, path)
			if s.unattributedDirty == nil {
				s.unattributedDirty = make(map[string]bool)
			}
			s.unattributedDirty[path] = true
		}
	}
	for path := range s.unattributedDirty {
		if _, stillDirty := preDirty[path]; !stillDirty {
			delete(s.unattributedDirty, path)
		}
	}
	for path := range preDirty {
		if _, ok := s.attributedDirty[path]; ok {
			continue
		}
		if s.unattributedDirty == nil {
			s.unattributedDirty = make(map[string]bool)
		}
		s.unattributedDirty[path] = true
	}
	if len(s.attributedDirty) == 0 {
		s.attributedDirty = nil
	}
	if len(s.unattributedDirty) == 0 {
		s.unattributedDirty = nil
	}
}

func (s *replSession) updateAttributedGitDirty(ctx context.Context, preDirty map[string]string, preDirtyOK bool) {
	if s == nil || !preDirtyOK || s.root == "" {
		return
	}
	postDirty, inGit, err := captureGitDirtySnapshot(ctx, s.root)
	if !inGit || err != nil {
		return
	}

	// Drop tracked paths that were cleaned/reverted during the turn.
	for path := range s.attributedDirty {
		if _, stillDirty := postDirty[path]; !stillDirty {
			delete(s.attributedDirty, path)
		}
	}
	for path := range s.unattributedDirty {
		if _, stillDirty := postDirty[path]; !stillDirty {
			delete(s.unattributedDirty, path)
		}
	}

	// Attribute files created or modified during this authoring turn, unless
	// the file already held unattributed external edits before the turn.
	for path, postHash := range postDirty {
		preHash, existed := preDirty[path]
		if existed && preHash == postHash {
			continue
		}
		if s.unattributedDirty[path] {
			continue
		}
		if s.attributedDirty == nil {
			s.attributedDirty = make(map[string]string)
		}
		s.attributedDirty[path] = postHash
	}

	if len(s.attributedDirty) == 0 {
		s.attributedDirty = nil
	}
	if len(s.unattributedDirty) == 0 {
		s.unattributedDirty = nil
	}
}

// hasExternalDirtyEdits reports whether the workspace's Git working tree
// currently contains dirty files that cannot be attributed solely to this
// session's recorded authoring turns. Non-git workspaces return false with
// zero subprocesses.
func (s *replSession) hasExternalDirtyEdits(ctx context.Context) bool {
	if s == nil || s.root == "" {
		return false
	}
	nowDirty, inGit, err := captureGitDirtySnapshot(ctx, s.root)
	if !inGit {
		return false
	}
	if err != nil {
		// In a git repository whose read-only status could not be verified,
		// fail safe to unknown authorship rather than claiming attribution.
		return true
	}
	if len(nowDirty) == 0 {
		return false
	}
	for path, hash := range nowDirty {
		if s.unattributedDirty[path] {
			return true
		}
		attrHash, ok := s.attributedDirty[path]
		if !ok || attrHash != hash {
			return true
		}
	}
	return false
}

// captureGitDirtySnapshot returns a map of workspace-relative dirty paths to
// content digests using hardened read-only hostgit execution. Non-git
// directories short-circuit via nearestGitEntry with zero subprocesses.
func captureGitDirtySnapshot(ctx context.Context, root string) (snapshot map[string]string, inGit bool, err error) {
	if root == "" {
		return nil, false, nil
	}
	if resolved, rerr := filepath.EvalSymlinks(root); rerr == nil && resolved != "" {
		root = resolved
	}
	if nearestGitEntry(root) == "" {
		return nil, false, nil
	}
	opts, layout, err := hostgit.PrepareReadOnly(ctx, "git", root)
	if err != nil {
		if hostgit.IsNotRepository(err) {
			return nil, false, nil
		}
		return nil, true, err
	}
	// A directory's mtime does not change when an existing child is edited.
	// Ask Git for each untracked file, preserving its ignore rules.
	out, err := hostgit.Run(
		ctx,
		opts,
		reviewGitStatusMaxBytes,
		"status", "--porcelain=v2", "-z", "--no-renames", "--untracked-files=all", "--ignore-submodules=dirty",
	)
	if err != nil {
		if hostgit.IsNotRepository(err) {
			return nil, false, nil
		}
		return nil, true, err
	}
	if out.Truncated {
		return nil, true, errors.New("golem: git status output truncated")
	}
	entries := parsePorcelainV2Status([]byte(out.String()), layout.Prefix)
	if len(entries) == 0 {
		return nil, true, nil
	}
	rootFS, err := os.OpenRoot(root)
	if err != nil {
		return nil, true, err
	}
	defer func() { _ = rootFS.Close() }()

	snapshot = make(map[string]string, len(entries))
	for relPath, code := range entries {
		if err := ctx.Err(); err != nil {
			return nil, true, err
		}
		digest, err := hashDirtyWorkspaceEntry(rootFS, relPath, code)
		if err != nil {
			return nil, true, err
		}
		snapshot[relPath] = digest
	}
	return snapshot, true, nil
}

// parsePorcelainV2Status parses NUL-terminated `git status --porcelain=v2 -z
// --no-renames` entries and filters them to workspacePrefix.
func parsePorcelainV2Status(raw []byte, workspacePrefix string) map[string]string {
	if len(raw) == 0 {
		return nil
	}
	tokens := bytes.Split(raw, []byte{0})
	entries := make(map[string]string)
	for i := 0; i < len(tokens); i++ {
		tok := string(tokens[i])
		if tok == "" {
			continue
		}
		var code, repoPath string
		switch {
		case strings.HasPrefix(tok, "1 "):
			// 1 <XY> <sub> <mH> <mI> <mW> <hH> <hI> <path>
			fields := strings.SplitN(tok, " ", 9)
			if len(fields) < 9 {
				continue
			}
			code, repoPath = fields[1], fields[8]
		case strings.HasPrefix(tok, "2 "):
			// 2 <XY> <sub> <mH> <mI> <mW> <hH> <hI> <X><score> <path>\0<origPath>
			fields := strings.SplitN(tok, " ", 10)
			if len(fields) >= 10 {
				code, repoPath = fields[1], fields[9]
			}
			i++ // skip NUL-separated origPath
		case strings.HasPrefix(tok, "u "):
			// u <XY> <sub> <m1> <m2> <m3> <mW> <h1> <h2> <h3> <path>
			fields := strings.SplitN(tok, " ", 11)
			if len(fields) < 11 {
				continue
			}
			code, repoPath = fields[1], fields[10]
		case strings.HasPrefix(tok, "? "):
			code, repoPath = "??", tok[2:]
		default:
			continue
		}
		if repoPath == "" {
			continue
		}
		if workspacePrefix != "" {
			trimmed, ok := strings.CutPrefix(repoPath, workspacePrefix)
			if !ok {
				continue
			}
			repoPath = trimmed
		}
		cleaned := filepath.ToSlash(filepath.Clean(filepath.FromSlash(repoPath)))
		if cleaned == "." || cleaned == ".." || strings.HasPrefix(cleaned, "../") {
			continue
		}
		entries[cleaned] = code
	}
	if len(entries) == 0 {
		return nil
	}
	return entries
}

func hashDirtyWorkspaceEntry(rootFS *os.Root, relPath, statusCode string) (string, error) {
	native := filepath.FromSlash(relPath)
	h := sha256.New()
	_, _ = io.WriteString(h, statusCode)
	_, _ = io.WriteString(h, "\x00")
	_, _ = io.WriteString(h, relPath)
	_, _ = io.WriteString(h, "\x00")

	info, err := rootFS.Lstat(native)
	if errors.Is(err, os.ErrNotExist) {
		_, _ = io.WriteString(h, "missing")
		return hex.EncodeToString(h.Sum(nil)), nil
	}
	if err != nil {
		return "", fmt.Errorf("golem: stat dirty entry: %w", err)
	}
	// Git can still collapse embedded repositories to a single directory.
	// An incomplete snapshot cannot establish authorship.
	if info.IsDir() {
		return "", errors.New("golem: dirty directory contents unknown")
	}
	// Never read bytes from credential-shaped paths; hash stat metadata only.
	if interceptor.IsCredentialPath(relPath) {
		_, _ = fmt.Fprintf(h, "cred\x00%d:%d:%s", info.Size(), info.ModTime().UnixNano(), info.Mode())
		return hex.EncodeToString(h.Sum(nil)), nil
	}
	if info.Mode()&os.ModeSymlink != 0 {
		_, _ = fmt.Fprintf(h, "symlink:%d:%d", info.Size(), info.ModTime().UnixNano())
		return hex.EncodeToString(h.Sum(nil)), nil
	}
	if !info.Mode().IsRegular() || info.Size() > reviewDirtyHashMaxBytes {
		return "", errors.New("golem: dirty file cannot be fully fingerprinted")
	}
	f, err := rootFS.Open(native)
	if err != nil {
		return "", fmt.Errorf("golem: open dirty file: %w", err)
	}
	defer func() { _ = f.Close() }()
	if _, err := io.CopyN(h, f, info.Size()); err != nil {
		return "", fmt.Errorf("golem: hash dirty file: %w", err)
	}
	_, _ = fmt.Fprintf(h, "\x00%d", info.Size())
	return hex.EncodeToString(h.Sum(nil)), nil
}

// planCodeReviewRoute resolves the lazy "code-review" side-task route using
// the config fallback ladder (code-review -> analysis -> chat, else recommend).
func planCodeReviewRoute(cfg *config.Config) (providerbootstrap.PlannedRoute, error) {
	return providerbootstrap.PlanOptionalUseCaseRoute(cfg, config.UseCaseCodeReview)
}

// admitCodeReviewRoute lazily extends the session's destination admission gate
// with the edges needed for the "code-review" route. It is never called at
// startup so sessions that do not run a review incur no extra consent edges.
func admitCodeReviewRoute(ctx context.Context, sess *replSession, route providerbootstrap.PlannedRoute) error {
	if sess == nil || sess.destAdmission == nil || sess.selection.effective == nil {
		return nil
	}
	netPlan, err := providerbootstrap.BuildNetworkPlan(
		sess.selection.effective,
		[]providerbootstrap.PlannedRoute{route},
		sess.selection.planOpts,
	)
	if err != nil {
		return fmt.Errorf("golem: plan code-review destination: %w", err)
	}
	_, err = sess.destAdmission.extend(ctx, netPlan.Edges)
	return err
}

// codeReviewOptions configures one routed code-review chat execution.
type codeReviewOptions struct {
	policy            provider.SelfReviewPolicy
	modelOverride     string
	chainOverride     []string
	strictChain       bool
	allowAdmission    bool
	suppressPreNotice bool
}

// codeReviewResult captures the model response, route outcome, authorship
// classification, and visibility label produced by executeCodeReviewChat.
// Label is empty when Authorship == provider.AuthorshipDifferentModel.
type codeReviewResult struct {
	Response      provider.ChatResponse
	RouteOutcome  *provider.RouteOutcome
	Authorship    provider.ReviewAuthorship
	Reviewer      provider.ModelIdentity
	PlannedSelf   bool
	FallbackSelf  bool
	ExternalDirty bool
	Label         string
}

func codeReviewLabel(auth provider.ReviewAuthorship, reviewer provider.ModelIdentity, fallbackSelf, externalDirty bool) string {
	switch auth {
	case provider.AuthorshipSelfReview:
		if fallbackSelf {
			return fmt.Sprintf("self-review via fallback (%s)", reviewer.Key.String())
		}
		return fmt.Sprintf("self-review (%s)", reviewer.Key.String())
	case provider.AuthorshipUnknown:
		if externalDirty {
			return "authorship unknown (unattributed external edits)"
		}
		return "authorship unknown (no authoring model recorded)"
	default:
		// AuthorshipDifferentModel stays quiet and makes no positive independence claim.
		return ""
	}
}

func writeCodeReviewPreCallNotice(out io.Writer, auth provider.ReviewAuthorship, reviewer provider.ModelIdentity, externalDirty bool) {
	if out == nil {
		return
	}
	switch auth {
	case provider.AuthorshipSelfReview:
		_, _ = fmt.Fprintf(out, "review: self-review (%s authored changes in this session)\n", reviewer.Key.String())
	case provider.AuthorshipUnknown:
		if externalDirty {
			_, _ = fmt.Fprintf(out, "review: authorship unknown (unattributed external edits in working tree; reviewer %s)\n", reviewer.Key.String())
		} else {
			_, _ = fmt.Fprintf(out, "review: authorship unknown (no authoring model recorded in this session; reviewer %s)\n", reviewer.Key.String())
		}
	case provider.AuthorshipDifferentModel:
		// Quiet: never emit a notice or claim independence.
	}
}

func wrapSelfReviewRefusedError(err error, cfg *config.Config) error {
	hint := `configure a distinct review model under defaults."code-review" (or its role fallback chain)`
	if cfg != nil {
		if role, source, ok := cfg.RoleForUseCaseWithSource(config.UseCaseCodeReview); ok {
			hint = fmt.Sprintf(`configure a distinct review model for defaults.%q (currently role %q) or pass a different reviewer model`, source, role)
		}
	}
	return fmt.Errorf("golem: code-review refused: %w (%s)", err, hint)
}

// executeCodeReviewChat routes and executes a streaming code-review chat call
// under UseCaseCodeReview with lazy destination admission, pre-call self-review
// visibility, execution-time fallback detection, and refusal wrapping (#847).
func executeCodeReviewChat(
	ctx context.Context,
	sess *replSession,
	out io.Writer,
	req provider.ChatRequest,
	onToken func(provider.ChatResponse) error,
	opts codeReviewOptions,
) (codeReviewResult, error) {
	if sess == nil || sess.selection.router == nil {
		return codeReviewResult{}, errors.New("golem: code-review: router unavailable")
	}
	var cfg *config.Config
	if sess.selection.effective != nil {
		cfg = sess.selection.effective.Config()
	}

	rr := provider.RoutingRequest{
		UseCase:          config.UseCaseCodeReview,
		Messages:         req.Messages,
		Tools:            req.Tools,
		Options:          req.Options,
		ExpectedOutput:   req.Options.NumPredict,
		RequiredCaps:     agent.ModelCallCapabilities(len(req.Tools) > 0),
		SessionID:        req.SessionID,
		SelfReviewPolicy: opts.policy,
		AuthorModels:     slices.Clone(sess.authorModels),
	}

	// A second writer can record authors after this REPL last refreshed.
	// Keep local authors too, including any from an unsaved turn.
	if saved := sess.session; saved != nil && saved.db != nil {
		authors, _, _, err := loadSessionAuthorState(ctx, saved.db, saved.id)
		if err != nil {
			return codeReviewResult{}, fmt.Errorf("golem: load review authors: %w", err)
		}
		for _, author := range authors {
			rr.AuthorModels = provider.AppendUniqueModelIdentity(rr.AuthorModels, author)
		}
	}

	var (
		planned    providerbootstrap.PlannedRoute
		baseChain  []string
		baseStrict bool
	)
	switch {
	case opts.modelOverride != "":
		rr.Model = opts.modelOverride
		if strings.Contains(opts.modelOverride, "/") {
			baseChain = []string{opts.modelOverride}
			baseStrict = true
			planned = providerbootstrap.PlannedRoute{
				UseCase: config.UseCaseCodeReview,
				Chain:   []string{opts.modelOverride},
			}
		} else {
			planned = providerbootstrap.PlannedRoute{
				UseCase:   config.UseCaseCodeReview,
				Recommend: true,
			}
		}
	case len(opts.chainOverride) > 0:
		baseChain = slices.Clone(opts.chainOverride)
		baseStrict = opts.strictChain
		rr.PreferredChain = slices.Clone(opts.chainOverride)
		rr.StrictChain = opts.strictChain
		if opts.strictChain {
			planned = providerbootstrap.PlannedRoute{
				UseCase: config.UseCaseCodeReview,
				Chain:   slices.Clone(opts.chainOverride),
			}
		} else {
			planned = providerbootstrap.PlannedRoute{
				UseCase:   config.UseCaseCodeReview,
				Recommend: true,
			}
		}
	default:
		route, err := planCodeReviewRoute(cfg)
		if err != nil {
			return codeReviewResult{}, fmt.Errorf("golem: code-review: %w", err)
		}
		planned = route
		if len(route.Chain) > 0 {
			baseChain = slices.Clone(route.Chain)
			baseStrict = true
			rr.PreferredChain = slices.Clone(route.Chain)
			rr.StrictChain = true
		}
	}

	if req.Provider != "" && req.Model != "" {
		if strings.Contains(req.Provider, "/") {
			return codeReviewResult{}, fmt.Errorf("golem: code-review: invalid pinned provider %q", req.Provider)
		}
		pinned := req.Provider + "/" + req.Model
		switch {
		case opts.modelOverride != "":
			admitted := opts.modelOverride == pinned || (!strings.Contains(opts.modelOverride, "/") && opts.modelOverride == req.Model)
			if !admitted {
				return codeReviewResult{}, fmt.Errorf("golem: code-review: pinned model %q does not match model override %q", pinned, opts.modelOverride)
			}
		case len(baseChain) > 0 && baseStrict:
			if !chainAdmitsPin(baseChain, req.Provider, req.Model) {
				return codeReviewResult{}, fmt.Errorf("golem: code-review: pinned model %q is not in preferred chain", pinned)
			}
		}
		rr.Model = ""
		rr.PreferredChain = []string{pinned}
		rr.StrictChain = true
		planned = providerbootstrap.PlannedRoute{
			UseCase: config.UseCaseCodeReview,
			Chain:   []string{pinned},
		}
	}

	if opts.allowAdmission && sess.destAdmission != nil {
		if err := admitCodeReviewRoute(ctx, sess, planned); err != nil {
			return codeReviewResult{}, err
		}
	}

	externalDirty := sess.hasExternalDirtyEdits(ctx)
	plan, err := sess.selection.router.Route(ctx, rr)
	if err != nil {
		if errors.Is(err, provider.ErrSelfReviewRefused) {
			return codeReviewResult{}, wrapSelfReviewRefusedError(err, cfg)
		}
		return codeReviewResult{}, fmt.Errorf("golem: code-review route: %w", err)
	}

	models := sess.identityResolver()
	plannedID := resolveModelIdentity(models, plan.Profile.Key, plan.Profile.Digest)
	plannedAuth := provider.ClassifyReviewAuthorship(plannedID, rr.AuthorModels, externalDirty)
	if plan.SelfReview {
		plannedAuth = provider.AuthorshipSelfReview
	}
	if !opts.suppressPreNotice {
		writeCodeReviewPreCallNotice(out, plannedAuth, plannedID, externalDirty)
	}
	if out != nil {
		plan.SetSelfReviewFallbackNotice(func(key provider.ModelKey) {
			_, _ = fmt.Fprintf(out, "review: fallback switched to authoring model %s (self-review)\n", displayField(key.String()))
		})
	}

	var outcome *provider.RouteOutcome
	wrapped, getFinal := provider.Collect(func(chunk provider.ChatResponse) error {
		if chunk.RouteOutcome != nil {
			outcome = chunk.RouteOutcome
		}
		if onToken != nil {
			return onToken(chunk)
		}
		return nil
	})
	execErr := plan.ExecuteChatStream(ctx, wrapped)
	if outcome == nil {
		outcome = plan.Outcome()
	}
	final := getFinal()
	final.RouteOutcome = outcome
	if execErr != nil {
		if errors.Is(execErr, provider.ErrSelfReviewRefused) {
			return codeReviewResult{}, wrapSelfReviewRefusedError(execErr, cfg)
		}
		return codeReviewResult{
			Response:      final,
			RouteOutcome:  outcome,
			Authorship:    plannedAuth,
			Reviewer:      plannedID,
			PlannedSelf:   plannedAuth == provider.AuthorshipSelfReview,
			ExternalDirty: externalDirty,
			Label:         codeReviewLabel(plannedAuth, plannedID, false, externalDirty),
		}, execErr
	}

	actualKey := plan.Profile.Key
	actualDigest := plan.Profile.Digest
	if outcome != nil && outcome.ActualModel != (provider.ModelKey{}) {
		actualKey = outcome.ActualModel
		if actualKey != plan.Profile.Key {
			actualDigest = ""
		}
	}
	actualID := resolveModelIdentity(models, actualKey, actualDigest)
	actualAuth := provider.ClassifyReviewAuthorship(actualID, rr.AuthorModels, externalDirty)
	if outcome != nil && outcome.SelfReview {
		actualAuth = provider.AuthorshipSelfReview
	}
	fallbackSelf := actualAuth == provider.AuthorshipSelfReview && outcome != nil && outcome.FallbacksUsed > 0

	return codeReviewResult{
		Response:      final,
		RouteOutcome:  outcome,
		Authorship:    actualAuth,
		Reviewer:      actualID,
		PlannedSelf:   plannedAuth == provider.AuthorshipSelfReview,
		FallbackSelf:  fallbackSelf,
		ExternalDirty: externalDirty,
		Label:         codeReviewLabel(actualAuth, actualID, fallbackSelf, externalDirty),
	}, nil
}

// codeReviewModelCaller adapts executeCodeReviewChat to agent.ModelCaller so
// review flows (such as #848) can run through the orchestrator while retaining
// self-review visibility, fallback detection, and refusal semantics.
type codeReviewModelCaller struct {
	sess       *replSession
	out        io.Writer
	opts       codeReviewOptions
	lastResult codeReviewResult
	hasResult  bool
}

func newCodeReviewModelCaller(sess *replSession, out io.Writer, opts codeReviewOptions) *codeReviewModelCaller {
	return &codeReviewModelCaller{
		sess: sess,
		out:  out,
		opts: opts,
	}
}

func (c *codeReviewModelCaller) Chat(
	ctx context.Context,
	req provider.ChatRequest,
	onToken func(provider.ChatResponse) error,
) (agent.ModelResult, error) {
	opts := c.opts
	isPinned := req.Provider != "" && req.Model != ""
	if isPinned && c.hasResult && c.lastResult.Reviewer.Key == (provider.ModelKey{Provider: req.Provider, Model: req.Model}) {
		opts.suppressPreNotice = true
	}
	res, err := executeCodeReviewChat(ctx, c.sess, c.out, req, onToken, opts)
	if isPinned && c.hasResult && c.lastResult.FallbackSelf && res.Reviewer.Key == c.lastResult.Reviewer.Key {
		res.FallbackSelf = true
		res.PlannedSelf = c.lastResult.PlannedSelf
		res.Label = codeReviewLabel(res.Authorship, res.Reviewer, true, res.ExternalDirty)
	}
	if err == nil || (!isPinned && res.RouteOutcome != nil) || !c.hasResult {
		c.lastResult = res
		c.hasResult = true
	}
	return agent.ModelResult{
		Response:     res.Response,
		RouteOutcome: res.RouteOutcome,
	}, err
}
