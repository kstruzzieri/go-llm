package main

import (
	"fmt"
	"io"
	"slices"
	"strings"
	"time"

	"github.com/kstruzzieri/go-llm/internal/providerbootstrap"
	"github.com/kstruzzieri/go-llm/provider"
)

// statusQualifier heads /status's needs attention with when each kind of
// entry was found: the other problems at startup; the chain entries, and the
// safe-fallback ceiling that follows the selection they checked, at the
// selection's last check; recipe name clashes now, from the last successful
// /recipes reload or startup's scan.
const statusQualifier = "at startup, the model chain at its last check, and recipe names now"

// handleStatus implements /status (#857 spec section 12): the startup view
// redrawn on stdout from the session's current state, styled by the file
// stdout is. Blocks in order: the golem section, details, model servers,
// needs attention. It reads local state only: no ensure, extend, probe,
// refresh, Lookup, checkpoint or database query, and no prompt.
func handleStatus(out io.Writer, sess *replSession) {
	v := sess.startup
	if v == nil || sess.runtime == nil {
		_, _ = fmt.Fprintln(out, "status: unavailable")
		return
	}
	style := styleFor(sess.stdoutFile, sess.noColor)
	spacer := &blockSpacer{}
	rows := golemRows(sess, v, sess.stdinTerminal)
	rows[0].value = workspaceParts(sess.root, v.sessionState+" at startup")
	_ = spacer.writeBlock(out, renderGolemSection(style, rows)+"\n")
	sel := sess.selection
	_ = spacer.writeBlock(out, renderDetails(style, statusDetails(sess, v), chainLines(sel, sel.checkOutcomes, v.dispatch, "at last check", time.Now()))+"\n")
	if sess.destAdmission != nil {
		var current []provider.DestinationEdge
		if sel.effective != nil {
			if plan, err := providerbootstrap.BuildNetworkPlan(sel.effective, sess.routes, sel.planOpts); err == nil {
				current = plan.Edges
			}
		}
		var b strings.Builder
		_ = sess.destAdmission.renderStatus(&b, style, current)
		_ = spacer.writeBlock(out, b.String())
	}
	if block := statusAttention(style, sess, v); block != "" {
		_ = spacer.writeBlock(out, block+"\n")
	}
}

// statusDetails are /status's details: the fixed startup details, the live
// ones, then the current session, project context, retrieval, thinking,
// input ceiling (a default ceiling is a problem instead), last routed model
// and permissions. Never the start details.
func statusDetails(sess *replSession, v *startupView) []string {
	d := slices.Concat(v.fixed(sess.selection.checkOutcomes), liveDetails(sess, false))
	if sess.activeProfileID != "" {
		d = append(d, "model profile: "+string(sess.activeProfileID))
	}
	if sess.mode != "" {
		d = append(d, "permission mode: "+modeStatusSummary(sess))
	}
	if sess.session != nil {
		d = append(d, "session: "+displayField(sess.session.id))
	} else {
		d = append(d, "session: persistence off")
	}
	d = append(d, projectContextStatus(sess), retrieveStatus(sess), formatThinkOptions(sess.runtime.ModelOptions()))
	if src := sess.selection.ceilingSource; src == inputCeilingExplicit || src == inputCeilingChainMinimum || src == inputCeilingPending {
		d = append(d, inputCeilingResolution{ceiling: sess.runtime.Budget().InputCeiling, source: src}.line())
	}
	if lp := sess.lazyPreflight; lp.pending() && !lp.chainReported {
		d = append(d, "model servers and tool support: checked before the first goal")
	}
	last := sess.lastModel
	if last == "" {
		last = "not yet routed"
	}
	return append(d, "last routed: "+displayField(last), renderPermissions(sess.runtime.EffectivePermissions()))
}

// projectContextStatus reports the latest observation alongside the last
// successfully published grant key. Revocation can precede removal.
func projectContextStatus(sess *replSession) string {
	s := sess.projectContext
	if s != nil && s.disabled {
		return "project context: disabled (-no-project-context)"
	}
	published := "not published"
	if sess.publishedProjectKey != "" {
		published = "an earlier context is still published"
		if s != nil && s.hasContent() && sess.publishedProjectKey == s.grantKey {
			published = "published"
		}
	}
	switch {
	case s == nil || s.unavailable:
		return "project context: unavailable; " + published
	case !s.hasContent():
		return "project context: no documents; " + published
	case s.trusted(sess.grants):
		return "project context: approved, " + published
	default:
		return "project context: not approved, " + published
	}
}

// retrieveStatus is the retrieve row: the mounted wrapper's state and reader
// read together, never its stored message. With none mounted it is
// unavailable when an explicit -rag-db was tried and did not open, else off.
func retrieveStatus(sess *replSession) string {
	if sess.retrieval == nil {
		if sess.retrievalExplicit {
			return "retrieve: unavailable (explicit -rag-db)"
		}
		return "retrieve: off"
	}
	state, hasReader := sess.retrieval.snapshot()
	phase := sess.turnGate.Phase()
	text := "unavailable"
	switch {
	case state == retrieveWarming:
		switch phase {
		case autoIndexPhaseNone:
			text = "warming"
			if lp := sess.lazyPreflight; lp.pending() && lp.indexYielded.Load() {
				text = "warming (deferred until the first goal)"
			}
		case autoIndexPhasePaused:
			text = "warming (paused during turn)"
		case autoIndexPhaseDeferred:
			text = "warming (deferred until idle)"
		default:
			text = "warming"
		}
	case state == retrieveReady && hasReader:
		switch phase {
		case autoIndexPhasePaused, autoIndexPhaseDeferred:
			text = "ready (refresh deferred)"
		case autoIndexPhaseActive:
			text = "ready (refreshing)"
		default:
			text = "ready"
		}
	}
	if sess.retrievalExplicit {
		text += " (explicit -rag-db)"
	}
	return "retrieve: " + text
}

// statusAttention is /status's needs attention, "" with no problems, in
// startup's order (attentionOrder): the startup problems with the current
// selection's safe-fallback ceiling in the input ceiling's place, the
// selection's last check, the startup dispatch check, then the current recipe
// collisions. A dim qualifier says which moment each comes from.
func statusAttention(style consoleStyle, sess *replSession, v *startupView) string {
	rf := sess.repairFacts()
	sel := sess.selection
	var ceiling *attentionEntry
	if sel.ceilingSource == inputCeilingDefault {
		e := inputCeilingResolution{
			ceiling: sess.runtime.Budget().InputCeiling, source: inputCeilingDefault,
			fallbackReason: sel.ceilingReason, fallbackSelectors: sel.ceilingSelectors,
			failedLookups: sel.ceilingFailedLookups, hasUsableWindow: sel.ceilingHasUsableWindow,
			explicitReserve: sel.ceilingExplicitReserve,
		}.problem(rf)
		ceiling = &e
	}
	skillCollisions, skillIssues := sess.effectiveSkillProblems()
	block := renderNeedsAttention(style, v.attentionOrderWithSkills(rf, ceiling, sel.checkOutcomes, sess.collisions, sess.recipeIssues, skillCollisions, skillIssues), true, "")
	if block == "" {
		return ""
	}
	rule, rest, _ := strings.Cut(block, "\n")
	var q []string
	for _, l := range wrapParts([]textPart{plain(statusQualifier)}, style.width, "", "") {
		q = append(q, style.paint(sgrDim, l))
	}
	return rule + "\n" + strings.Join(q, "\n") + "\n" + rest
}

// renderHint is the startup view's last REPL block: a dim pointer to
// /status, wrapped at style's width with /status kept whole. There is no
// trailing newline.
func renderHint(style consoleStyle) string {
	lines := wrapParts([]textPart{keep("/status"), plain(" shows destinations, guards, permissions and the model chain")}, style.width, "", "")
	for i, l := range lines {
		lines[i] = style.paint(sgrDim, l)
	}
	return strings.Join(lines, "\n")
}
