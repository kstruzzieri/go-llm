package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"

	"github.com/kstruzzieri/go-llm/internal/promptfence"
	"github.com/kstruzzieri/go-llm/projectcontext"
)

// projectContextTrustError is a required project-context digest the
// documents did not match. message is the machine text (Error(), the bytes
// -json and the result record carry); the fields build the human form, which
// names a load failure in golem's words, never its Error() (#917). cause is
// display-only: the error never unwraps to it.
type projectContextTrustError struct {
	message     string
	expected    string // the required digest, formatted
	actual      string // the documents' digest, formatted; "" with no documents
	reason      string // why a present digest is not trusted
	unavailable bool   // the documents could not be loaded
	cause       error  // the load failure, when unavailable
}

func (e *projectContextTrustError) Error() string { return e.message }

// human is the refusal as every human writer prints it.
func (e *projectContextTrustError) human() string {
	actual := "no documents"
	switch {
	case e.unavailable:
		actual = "unavailable: " + projectContextCauseText(e.cause)
	case e.actual != "":
		actual = e.actual + " (" + e.reason + ")"
	}
	return "project context untrusted: expected " + e.expected + "; actual " + actual
}

func (e *projectContextTrustError) humanFacts() []string { return []string{e.human()} }

// projectContextCauseText is a document load failure in golem's words: the
// failure view, never the error's text, which names the files' paths.
func projectContextCauseText(cause error) string {
	return describeFailure(cause).line("the documents could not be read")
}

// projectContextDigestFormat is the refusal of a digest that is not a
// lowercase sha256 hex digest.
const projectContextDigestFormat = "project context digest must be sha256: followed by 64 lowercase hexadecimal digits"

// projectContextNotInstalledText is a failed publish of refreshed project
// context: the runtime did not take the new prompt inputs.
const projectContextNotInstalledText = "project context refresh failed: " + contextNotInstalledText

// projectContextRefreshLine is a turn's failed project-context refresh: the
// trust refusal's sentence, "interrupted" when the turn was cancelled, and
// otherwise a failed publication, which keeps its "project context refresh
// failed" lead with any recognized cause after it; a publication error's own
// sentinel alone would drop what failed.
func projectContextRefreshLine(err error) string {
	if te := (*projectContextTrustError)(nil); errors.As(err, &te) && te != nil {
		return te.human()
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return describeFailure(err).line(projectContextNotInstalledText)
	}
	return phaseFailureText(err, projectContextNotInstalledText)
}

func scriptedProjectContext(f flags) bool { return f.promptSet || f.goalSet || f.planPath != "" }

// deferredProjectContextReview holds the startup project-context review outcome
// when compact interactive TTY startup defers rendering it until right beneath
// the compact header, preserving K1 shown-state semantics.
type deferredProjectContextReview struct {
	loadErr      error
	mismatchLine string
}

func preflightProjectContext(ctx context.Context, out io.Writer, root string, f flags, spacer *blockSpacer) (projectContextState, bool, error) {
	state, pending, _, err := preflightProjectContextDeferred(ctx, out, root, f, spacer, false)
	return state, pending, err
}

func preflightProjectContextDeferred(ctx context.Context, out io.Writer, root string, f flags, spacer *blockSpacer, deferReview bool) (projectContextState, bool, *deferredProjectContextReview, error) {
	if f.noProjectContext {
		return projectContextState{disabled: true}, false, nil, nil
	}
	snap, loadErr := loadProjectContextSnapshot(ctx, root, os.Getenv)
	state := newProjectContextStateFromSnapshot(root, snap, false, nil)
	state.unavailable = loadErr != nil
	scripted := scriptedProjectContext(f)
	if f.trustProjectContextSet && scripted {
		digest, _ := parseProjectContextDigest(f.trustProjectContext)
		state.requiredDigest = &digest
	}
	pending := false
	var mismatchErr *projectContextTrustError
	if f.trustProjectContextSet {
		digest, _ := parseProjectContextDigest(f.trustProjectContext)
		pending = loadErr == nil && state.hasContent() && digest == state.digest
		if !pending {
			mismatchErr = state.requirementError(digest, loadErr)
		}
	}
	if deferReview && !scripted {
		if pending {
			return state, true, nil, ctx.Err()
		}
		var deferred *deferredProjectContextReview
		if loadErr != nil || state.hasContent() || mismatchErr != nil {
			deferred = &deferredProjectContextReview{loadErr: loadErr}
			if mismatchErr != nil {
				deferred.mismatchLine = mismatchErr.human()
			}
		}
		return state, false, deferred, ctx.Err()
	}
	// state is what run keeps as the live state, so the mark set here is the
	// one the first observation consults.
	state.noteShown(showProjectContext(out, state, loadErr, scripted, spacer))
	if mismatchErr != nil {
		_, _ = fmt.Fprintln(out, mismatchErr.human())
		if scripted {
			return state, false, nil, mismatchErr
		}
	}
	return state, pending, nil, ctx.Err()
}

func (s projectContextState) requirementError(expected [32]byte, cause error) *projectContextTrustError {
	e := &projectContextTrustError{expected: formatProjectContextDigest(expected), unavailable: cause != nil, cause: cause}
	actual := "no documents"
	if cause != nil {
		actual = "unavailable: " + gitContextText(cause.Error())
	} else if s.hasContent() {
		e.reason = "local approval required"
		if s.digest == expected && s.lastApprovedGrantKey != "" && s.grantKey != s.lastApprovedGrantKey {
			e.reason = "source identity changed; " + e.reason
		}
		e.actual = formatProjectContextDigest(s.digest)
		actual = e.actual + " (" + e.reason + ")"
	}
	e.message = fmt.Sprintf("project context untrusted: expected %s; actual %s", e.expected, actual)
	return e
}

// showProjectContext writes the manifest (or the load-error line) as one
// startup block through spacer; a nil spacer (the REPL) writes it unspaced.
// A discovery that found no documents writes nothing: startup shows it as a
// -v detail, and an explicit /trust prints it itself (R12-1). It reports
// whether the untrusted manifest reached a visible writer: a failed write or
// io.Discard (the silent observation in /trust) never counts as shown (K1).
// state is a copy, so the caller records the result on the live state.
func showProjectContext(out io.Writer, state projectContextState, cause error, scripted bool, spacer *blockSpacer) bool {
	if cause != nil {
		_ = spacer.writeBlock(out, "project context unavailable: "+projectContextCauseText(cause)+"\n")
		return false
	}
	if !state.hasContent() {
		return false
	}
	return spacer.writeBlock(out, projectContextManifestWithSkills(state.docs, state.skills, state.digest, nil, nil, scripted)) == nil && out != io.Discard
}

// observeProjectContext revokes authority immediately; publication may still fail
// and must be retried against the last successfully installed inputs. A caller
// that must stay silent passes io.Discard itself: showProjectContext counts a
// write to any other writer (a buffer, a wrapper around io.Discard) as shown,
// which would hide the manifest of a grant key the user never saw (K1).
func observeProjectContext(ctx context.Context, out io.Writer, sess *replSession) error {
	s := sess.projectContext
	if s == nil || s.disabled {
		return ctx.Err()
	}
	snap, err := loadProjectContextSnapshot(ctx, sess.root, os.Getenv)
	if err != nil {
		snap = projectContextSnapshot{}
	}
	s.replaceSnapshot(sess.root, snap, sess.grants)
	s.unavailable = err != nil
	// K1: the untrusted manifest prints once per review of one grant key. A
	// load error or trust ends the review, so the next untrusted sight prints.
	switch {
	case err != nil:
		s.shown.set = false
		showProjectContext(out, *s, err, sess.projectContextScripted, nil)
	case s.trusted(sess.grants):
		s.shown.set = false
	case !s.shown.set || s.shown.grantKey != s.grantKey:
		s.noteShown(showProjectContext(out, *s, nil, sess.projectContextScripted, nil))
	}
	return err
}

func publishProjectContext(sess *replSession, snap gitContextSnapshot, trusted bool) error {
	var docs []projectcontext.Document
	key := ""
	if sess.projectContext != nil {
		docs = sess.projectContext.docs
		if trusted {
			key = sess.projectContext.grantKey
		}
	}
	wantProjectBlock := key != "" && len(docs) > 0
	sameGit := (snap.Block != "") == (sess.gitSnapshot.Block != "") && reflect.DeepEqual(snap.State, sess.gitSnapshot.State)
	if sameGit && (sess.sysInputs.gitContext != "") == (snap.Block != "") && key == sess.publishedProjectKey && (sess.sysInputs.projectContext != "") == wantProjectBlock {
		sess.gitSnapshot.Absence = snap.Absence
		return nil
	}
	next := projectContextInputs(sess.sysInputs, docs, snap, trusted)
	if err := sess.mount(sess.mountAt, nil, next); err != nil {
		return fmt.Errorf("runtime: %w", err)
	}
	snap.Block = next.gitContext
	sess.gitSnapshot = snap
	sess.publishedProjectKey = key
	return nil
}

func refreshProjectContext(ctx context.Context, out io.Writer, sess *replSession) error {
	cause := observeProjectContext(ctx, out, sess)
	if err := ctx.Err(); err != nil {
		return err
	}
	s := sess.projectContext
	if s == nil {
		return nil
	}
	if err := publishProjectContext(sess, sess.gitSnapshot, s.trusted(sess.grants)); err != nil {
		return err
	}
	if s.requiredDigest != nil && (cause != nil || !s.trusted(sess.grants) || s.digest != *s.requiredDigest) {
		return s.requirementError(*s.requiredDigest, cause)
	}
	return nil
}

func handleTrust(ctx context.Context, out io.Writer, sess *replSession, fields []string) {
	s := sess.projectContext
	if s == nil || s.disabled {
		_, _ = fmt.Fprintln(out, "project context disabled (-no-project-context)")
		return
	}
	cause := observeProjectContext(ctx, io.Discard, sess)
	if err := ctx.Err(); err != nil {
		_, _ = fmt.Fprintln(out, describeFailure(err).line("interrupted"))
		return
	}
	// Parse only after rediscovery has revoked any changed local identity.
	// refusal is the line printed after the manifest when no consent took.
	var consent bool
	var refusal string
	var digest [32]byte
	switch len(fields) {
	case 1:
	case 2:
		var err error
		if digest, err = parseProjectContextDigest(fields[1]); err != nil {
			refusal = projectContextDigestFormat
		} else if consent = cause == nil && s.hasContent() && digest == s.digest; !consent {
			refusal = s.requirementError(digest, cause).human()
		}
	default:
		refusal = "usage: /trust [sha256:<64 lowercase hex digits>]"
	}
	if err := publishProjectContext(sess, sess.gitSnapshot, consent || s.trusted(sess.grants)); err != nil {
		_, _ = fmt.Fprintln(out, phaseFailureText(err, projectContextNotInstalledText))
		// No manifest printed and no approval took: the next turn shows the
		// manifest again rather than trust an earlier sight of it (K1).
		s.shown.set = false
		return
	}
	if consent {
		if sess.grants == nil {
			sess.grants = newApprovalGrants()
		}
		s.approve(sess.grants, digest)
	}
	if cause == nil && !s.hasContent() {
		// Asked for explicitly, so the empty result is shown.
		_, _ = io.WriteString(out, projectContextManifest(nil, s.digest, nil, sess.projectContextScripted))
	} else {
		showPublishedProjectContext(out, sess, cause, nil)
	}
	if refusal != "" {
		_, _ = fmt.Fprintln(out, refusal)
	}
}

// Read retention from the actual published frame. The keyed headers cannot be
// reproduced by captured file bytes, and full content comparison avoids treating
// a document-authored truncation notice as a renderer decision.
func showPublishedProjectContext(out io.Writer, sess *replSession, cause error, spacer *blockSpacer) {
	s := sess.projectContext
	if cause != nil || !s.trusted(sess.grants) {
		// Always prints; a visible manifest still counts as this review's sight.
		s.noteShown(showProjectContext(out, *s, cause, sess.projectContextScripted, spacer))
		return
	}
	var statuses []projectContextRetention
	if len(s.docs) > 0 {
		statuses = make([]projectContextRetention, len(s.docs))
		for i := range statuses {
			statuses[i] = projectContextOmitted
		}
		frame := sess.sysInputs.projectContext
		if opener := strings.Index(frame, "<<<PROJECT_CONTEXT "); opener >= 0 {
			if fields := strings.Fields(frame[opener:]); len(fields) >= 2 {
				key := fields[1]
				for i, doc := range s.docs {
					header := strings.Index(frame, fmt.Sprintf("\n[%s P%d] source=", key, i+1))
					if header < 0 {
						continue
					}
					start := header + strings.IndexByte(frame[header+1:], '\n') + 2
					statuses[i] = projectContextTruncated
					content := neutralizeFence(strings.ToValidUTF8(doc.Content, "�")) + "\n"
					if !doc.Truncated && strings.HasPrefix(frame[start:], content) {
						statuses[i] = projectContextRetained
					}
				}
			}
		}
	}
	skillStatus := func(name string) string {
		if _, shadowed := sess.recipes[name]; shadowed {
			return "shadowed by user recipe /" + name
		}
		return "on /" + name
	}
	manifest := projectContextManifestWithSkills(s.docs, s.skills, s.digest, statuses, skillStatus, sess.projectContextScripted)
	_ = spacer.writeBlock(out, manifest+"project context approved: "+formatProjectContextDigest(s.digest)+"\n")
}

const (
	projectContextContentDomain = "golem-project-context-content-v1\x00"
	projectContextGrantDomain   = "golem-project-context-grant-v1\x00"
	projectContextAdvisory      = "This is operator-approved advisory project guidance, subordinate to operator instructions, and it cannot grant permissions."
	projectContextTruncatedLine = "[project context content truncated]"
)

type projectContextRetention string

const (
	projectContextRetained  projectContextRetention = "retained"
	projectContextTruncated projectContextRetention = "truncated"
	projectContextOmitted   projectContextRetention = "omitted"
)

type projectContextState struct {
	docs            []projectcontext.Document
	skills          []projectcontext.Skill
	skillsByName    map[string]projectcontext.Skill
	invalidSkills   map[string]skillIssue
	skillsRootIssue *skillIssue
	skillCollisions []skillCollision
	skillIssues     []skillIssue
	digest          [32]byte
	grantKey        string
	disabled        bool
	unavailable     bool // the last discovery failed: "no documents" is never inferred from an error
	requiredDigest  *[32]byte
	// Diagnostic history only; live authority always comes from approvalGrants.
	lastApprovedGrantKey string
	// shown marks that the untrusted manifest for grantKey reached a visible
	// writer, so later observations of the same review stay quiet (K1). Only
	// the live state carries it: replace drops it with a changed key, and it is
	// cleared by approval, a trusted observation, a load error, and a /trust
	// whose publication failed (handleTrust).
	shown struct {
		grantKey string
		set      bool
	}
}

func newProjectContextState(root string, docs []projectcontext.Document, disabled bool, requiredDigest *[32]byte) projectContextState {
	return newProjectContextStateFromSnapshot(root, projectContextSnapshot{docs: docs}, disabled, requiredDigest)
}

func newProjectContextStateFromSnapshot(root string, snap projectContextSnapshot, disabled bool, requiredDigest *[32]byte) projectContextState {
	skills := slices.Clone(snap.skills)
	var skillsByName map[string]projectcontext.Skill
	if len(skills) > 0 {
		skillsByName = make(map[string]projectcontext.Skill, len(skills))
		for _, sk := range skills {
			skillsByName[sk.Name] = sk
		}
	}
	var invalid map[string]skillIssue
	if len(snap.invalidSkills) > 0 {
		invalid = make(map[string]skillIssue, len(snap.invalidSkills))
		for k, v := range snap.invalidSkills {
			invalid[k] = v
		}
	}
	var rootIssue *skillIssue
	if snap.skillsRootIssue != nil {
		cp := *snap.skillsRootIssue
		rootIssue = &cp
	}
	state := projectContextState{
		docs:            slices.Clone(snap.docs),
		skills:          skills,
		skillsByName:    skillsByName,
		invalidSkills:   invalid,
		skillsRootIssue: rootIssue,
		skillCollisions: slices.Clone(snap.skillCollisions),
		skillIssues:     slices.Clone(snap.skillIssues),
		digest:          projectContextDigestWithSkills(snap.docs, skills),
		grantKey:        projectContextGrantKeyWithSkills(root, snap.docs, skills),
		disabled:        disabled,
	}
	if requiredDigest != nil {
		required := *requiredDigest
		state.requiredDigest = &required
	}
	return state
}

func (s projectContextState) hasContent() bool {
	return len(s.docs)+len(s.skills) > 0
}

func (s projectContextState) matchesKnownOrInvalidSkill(name string) bool {
	if _, ok := s.skillsByName[name]; ok {
		return true
	}
	_, bad := s.invalidSkills[name]
	return bad
}

func (s projectContextState) trusted(grants *approvalGrants) bool {
	return !s.disabled && s.hasContent() && grants.granted(grantScopeProjectContext, s.grantKey)
}

func (s *projectContextState) approve(grants *approvalGrants, digest [32]byte) bool {
	if s.disabled || !s.hasContent() || digest != s.digest || grants == nil {
		return false
	}
	grants.grant(grantScopeProjectContext, s.grantKey)
	s.lastApprovedGrantKey = s.grantKey
	// A later revocation (/grants clear, /new, /clear, /resume) needs a fresh
	// review, even before any observation sees the approval.
	s.shown.set = false
	return true
}

// noteShown records a visible untrusted-manifest write (showProjectContext's
// result) against the current grant key.
func (s *projectContextState) noteShown(wrote bool) {
	if wrote {
		s.shown.grantKey, s.shown.set = s.grantKey, true
	}
}

// replace keeps the state, shown mark included, when the grant key is unchanged;
// a changed key (a move, an edit, or no documents) starts with no mark.
func (s *projectContextState) replace(root string, docs []projectcontext.Document, grants *approvalGrants) bool {
	return s.replaceSnapshot(root, projectContextSnapshot{docs: docs}, grants)
}

func (s *projectContextState) replaceSnapshot(root string, snap projectContextSnapshot, grants *approvalGrants) bool {
	next := newProjectContextStateFromSnapshot(root, snap, s.disabled, s.requiredDigest)
	if next.grantKey == s.grantKey {
		s.invalidSkills = next.invalidSkills
		s.skillsRootIssue = next.skillsRootIssue
		s.skillCollisions = next.skillCollisions
		s.skillIssues = next.skillIssues
		return false
	}
	grants.revoke(grantScopeProjectContext, s.grantKey)
	next.lastApprovedGrantKey = s.lastApprovedGrantKey
	*s = next
	return true
}

func parseProjectContextDigest(value string) ([32]byte, error) {
	const prefix = "sha256:"
	var digest [32]byte
	if len(value) != len(prefix)+hex.EncodedLen(len(digest)) || !strings.HasPrefix(value, prefix) {
		return digest, errors.New(projectContextDigestFormat)
	}
	encoded := value[len(prefix):]
	for _, c := range encoded {
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return digest, errors.New(projectContextDigestFormat)
		}
	}
	_, _ = hex.Decode(digest[:], []byte(encoded))
	return digest, nil
}

func formatProjectContextDigest(digest [32]byte) string {
	return "sha256:" + hex.EncodeToString(digest[:])
}

func projectContextInputs(in systemInputs, docs []projectcontext.Document, gitSnap gitContextSnapshot, trusted bool) systemInputs {
	fence := promptfence.New()
	in.projectContext = ""
	in.gitContext = ""
	in.snapshotKey = ""

	gitBytes := 0
	if gitSnap.Block != "" {
		body, n := gitContextBody(gitSnap.State, gitContextMaxBytes, fence.Lead("G1")+" repository snapshot")
		in.gitContext = fence.Open("GIT_CONTEXT") + "\n" + body + fence.Close("GIT_CONTEXT")
		gitBytes = n
	}
	if trusted && len(docs) > 0 {
		in.projectContext, _, _ = renderProjectContext(fence, docs, max(0, projectContextMaxBytes-gitBytes))
	}
	if in.projectContext != "" || in.gitContext != "" {
		in.snapshotKey = fence.ID()
	}
	return in
}

// adoptSnapshotKey carries a snapshot key the Run rotated (got is its
// Result.SystemKeys) into the session, so the next goal starts from the
// bytes this one last sent and never returns to the exposed key. A Run that
// refused its request reports no keys and changes nothing.
func adoptSnapshotKey(sess *replSession, got []string) error {
	old := sess.sysInputs.snapshotKey
	if old == "" || len(got) != 1 || got[0] == old {
		return nil
	}
	next := sess.sysInputs
	next.projectContext = strings.ReplaceAll(next.projectContext, old, got[0])
	next.gitContext = strings.ReplaceAll(next.gitContext, old, got[0])
	next.snapshotKey = got[0]
	if err := sess.mount(sess.mountAt, nil, next); err != nil {
		return fmt.Errorf("runtime: %w", err)
	}
	sess.gitSnapshot.Block = next.gitContext
	return nil
}

func renderProjectContext(fence promptfence.Fence, docs []projectcontext.Document, maxBytes int) (string, int, []projectContextRetention) {
	if len(docs) == 0 || maxBytes <= 0 {
		return "", 0, nil
	}
	statuses := make([]projectContextRetention, len(docs))
	for i := range statuses {
		statuses[i] = projectContextOmitted
	}
	headers := make([]string, len(docs))
	contents := make([]string, len(docs))
	for i, doc := range docs {
		source := neutralizeFence(promptfence.FlattenLine(strings.ToValidUTF8(doc.Source, "�")))
		path := gitContextText(promptfence.FlattenLine(doc.Path))
		headers[i] = fmt.Sprintf("%s source=%s path=%s\n", fence.Lead(fmt.Sprintf("P%d", i+1)), source, path)
		contents[i] = neutralizeFence(strings.ToValidUTF8(doc.Content, "�"))
	}

	var chunks []string
	omitted := 0
	reserve := 0
	for {
		for i := range statuses {
			statuses[i] = projectContextOmitted
		}
		chunks, omitted = selectProjectContextChunks(docs, headers, contents, maxBytes, reserve, statuses)
		nextReserve := projectContextOmissionCost(omitted)
		if nextReserve == reserve {
			break
		}
		reserve = nextReserve
	}

	var body strings.Builder
	if omitted > 0 {
		line := projectContextOmissionLine(omitted)
		if len(line) > maxBytes {
			return "", 0, statuses
		}
		body.WriteString(line)
	}
	for _, chunk := range chunks {
		body.WriteString(chunk)
	}
	bodyText := body.String()
	return projectContextAdvisory + "\n" + fence.Open("PROJECT_CONTEXT") + "\n" + bodyText + fence.Close("PROJECT_CONTEXT"), len(bodyText), statuses
}

func selectProjectContextChunks(docs []projectcontext.Document, headers, contents []string, maxBytes, reserve int, statuses []projectContextRetention) ([]string, int) {
	chunks := make([]string, len(docs))
	remaining := max(0, maxBytes-reserve)
	omitted := 0
	for i := len(docs) - 1; i >= 0; i-- {
		notice := ""
		status := projectContextRetained
		if docs[i].Truncated {
			notice = projectContextTruncatedLine + "\n"
			status = projectContextTruncated
		}
		full := headers[i] + contents[i] + "\n" + notice
		if len(full) <= remaining {
			chunks[i] = full
			statuses[i] = status
			remaining -= len(full)
			continue
		}

		truncatedNotice := "\n" + projectContextTruncatedLine + "\n"
		fixed := len(headers[i]) + len(truncatedNotice)
		if fixed > remaining {
			omitted++
			continue
		}
		content := truncateProjectContextPrefix(contents[i], remaining-fixed)
		chunks[i] = headers[i] + content + truncatedNotice
		statuses[i] = projectContextTruncated
		omitted += i
		break
	}
	return chunks, omitted
}

func projectContextOmissionLine(n int) string {
	if n == 1 {
		return "[1 project context document omitted]\n"
	}
	return fmt.Sprintf("[%d project context documents omitted]\n", n)
}

func projectContextOmissionCost(n int) int {
	if n <= 0 {
		return 0
	}
	return len(projectContextOmissionLine(n))
}

func projectContextManifest(docs []projectcontext.Document, digest [32]byte, statuses []projectContextRetention, scripted bool) string {
	return projectContextManifestWithSkills(docs, nil, digest, statuses, nil, scripted)
}

func projectContextManifestWithSkills(docs []projectcontext.Document, skills []projectcontext.Skill, digest [32]byte, statuses []projectContextRetention, skillStatus func(string) string, scripted bool) string {
	if len(docs) == 0 && len(skills) == 0 {
		return "project context: no documents\n"
	}
	displayDigest := formatProjectContextDigest(digest)
	var b strings.Builder
	_, _ = fmt.Fprintf(&b, "project context: %s\n", displayDigest)
	for i, doc := range docs {
		status := projectContextRetention("not injected")
		if i < len(statuses) {
			status = statuses[i]
		}
		_, _ = fmt.Fprintf(&b, "%s %s: %d bytes, sha256:%x, %s\n",
			gitContextText(doc.Source), strconv.QuoteToGraphic(strings.ToValidUTF8(doc.Path, "�")), doc.Size, doc.Hash, status)
	}
	for _, sk := range skills {
		status := "not injected"
		if skillStatus != nil {
			status = skillStatus(sk.Name)
		}
		_, _ = fmt.Fprintf(&b, "workspace skill /%s %s: %d bytes, sha256:%x, %s\n",
			sk.Name, strconv.QuoteToGraphic(strings.ToValidUTF8(sk.Path, "\ufffd")), sk.Size, sk.Hash, status)
	}
	command := "/trust"
	if scripted {
		command = "-trust-project-context"
	}
	b.WriteString("Review the listed files before approving their contents.\n")
	_, _ = fmt.Fprintf(&b, "approve with: %s %s\n", command, displayDigest)
	return b.String()
}

func projectContextDigest(docs []projectcontext.Document) [32]byte {
	return projectContextDigestWithSkills(docs, nil)
}

func projectContextDigestWithSkills(docs []projectcontext.Document, skills []projectcontext.Skill) [32]byte {
	return sha256.Sum256(projectContextDigestPreimageWithSkills(docs, skills))
}

func projectContextDigestPreimage(docs []projectcontext.Document) []byte {
	return projectContextDigestPreimageWithSkills(docs, nil)
}

func projectContextDigestPreimageWithSkills(docs []projectcontext.Document, skills []projectcontext.Skill) []byte {
	var h bytes.Buffer
	_, _ = h.Write([]byte(projectContextContentDomain))
	writeUint64(&h, uint64(len(docs)))
	for _, doc := range docs {
		writeBytes(&h, []byte(doc.Source))
		writeBytes(&h, []byte(filepath.Base(doc.Path)))
		_, _ = h.Write(doc.Hash[:])
	}
	// Keep zero-skill repos byte-identical to v0.10.0. Because the docs prefix
	// is length-delimited, appending a non-zero skill count cannot collide with
	// a zero-skill preimage. Hash workspace-relative slash path, raw size, and
	// raw SHA-256 (never filepath.Base, which is always "SKILL.md").
	if len(skills) > 0 {
		writeUint64(&h, uint64(len(skills)))
		for _, sk := range skills {
			writeBytes(&h, []byte(sk.RelPath))
			writeUint64(&h, uint64(sk.Size))
			_, _ = h.Write(sk.Hash[:])
		}
	}
	return h.Bytes()
}

func projectContextGrantKey(root string, docs []projectcontext.Document) string {
	return projectContextGrantKeyWithSkills(root, docs, nil)
}

func projectContextGrantKeyWithSkills(root string, docs []projectcontext.Document, skills []projectcontext.Skill) string {
	sum := sha256.Sum256(projectContextGrantPreimageWithSkills(root, docs, skills))
	return hex.EncodeToString(sum[:])
}

func projectContextGrantPreimage(root string, docs []projectcontext.Document) []byte {
	return projectContextGrantPreimageWithSkills(root, docs, nil)
}

func projectContextGrantPreimageWithSkills(root string, docs []projectcontext.Document, skills []projectcontext.Skill) []byte {
	var h bytes.Buffer
	_, _ = h.Write([]byte(projectContextGrantDomain))
	writeBytes(&h, []byte(root))
	writeUint64(&h, uint64(len(docs)))
	for _, doc := range docs {
		writeBytes(&h, []byte(doc.Source))
		writeBytes(&h, []byte(doc.Path))
		_, _ = h.Write(doc.Hash[:])
	}
	if len(skills) > 0 {
		writeUint64(&h, uint64(len(skills)))
		for _, sk := range skills {
			writeBytes(&h, []byte(sk.RelPath))
			writeBytes(&h, []byte(sk.Path))
			writeUint64(&h, uint64(sk.Size))
			_, _ = h.Write(sk.Hash[:])
		}
	}
	return h.Bytes()
}

func writeBytes(w io.Writer, value []byte) {
	writeUint64(w, uint64(len(value)))
	_, _ = w.Write(value)
}

func writeUint64(w io.Writer, value uint64) {
	var b [8]byte
	binary.BigEndian.PutUint64(b[:], value)
	_, _ = w.Write(b[:])
}
