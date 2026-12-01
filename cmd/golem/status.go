package main

import (
	"fmt"
	"io"
	"slices"
	"strings"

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
	_ = spacer.writeBlock(out, renderDetails(style, statusDetails(sess, v), chainLines(sel, sel.checkOutcomes, v.dispatch, "at last check"))+"\n")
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
// input ceiling (a safe fallback is a problem instead), last routed model
// and permissions. Never the start details.
func statusDetails(sess *replSession, v *startupView) []string {
	d := slices.Concat(v.fixedDetails, liveDetails(sess, false))
	if sess.session != nil {
		d = append(d, "session: "+displayField(sess.session.id))
	} else {
		d = append(d, "session: persistence off")
	}
	if l := projectContextStatus(sess); l != "" {
		d = append(d, l)
	}
	d = append(d, retrieveStatus(sess), formatThinkOptions(sess.runtime.ModelOptions()))
	if src := sess.selection.ceilingSource; src == inputCeilingExplicit || src == inputCeilingChainMinimum {
		d = append(d, inputCeilingResolution{ceiling: sess.runtime.Budget().InputCeiling, source: src}.line())
	}
	last := sess.lastModel
	if last == "" {
		last = "not yet routed"
	}
	return append(d, "last routed: "+displayField(last), renderPermissions(sess.runtime.EffectivePermissions()))
}

// projectContextStatus is the one project-context row: disabled, unavailable
// (never inferred as "no documents"), no documents, else approval now and
// whether a context is published. "" without project-context state.
func projectContextStatus(sess *replSession) string {
	s := sess.projectContext
	switch {
	case s == nil:
		return ""
	case s.disabled:
		return "project context: disabled (-no-project-context)"
	case s.unavailable:
		return "project context: unavailable"
	case len(s.docs) == 0:
		return "project context: no documents"
	}
	state, published := "not approved", "not published"
	if s.trusted(sess.grants) {
		state = "approved"
	}
	if sess.publishedProjectKey != "" {
		published = "published"
	}
	return "project context: " + state + ", " + published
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
	text := "unavailable"
	switch {
	case state == retrieveWarming:
		text = "warming"
	case state == retrieveReady && hasReader:
		text = "ready"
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
	if sel.ceilingSource == inputCeilingSafeFallback {
		e := inputCeilingResolution{
			ceiling: sess.runtime.Budget().InputCeiling, source: inputCeilingSafeFallback,
			fallbackReason: sel.ceilingReason, fallbackSelectors: sel.ceilingSelectors, explicitReserve: sel.ceilingExplicitReserve,
		}.problem(rf)
		ceiling = &e
	}
	block := renderNeedsAttention(style, v.attentionOrder(rf, ceiling, sel.checkOutcomes, sess.collisions), true, "")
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
