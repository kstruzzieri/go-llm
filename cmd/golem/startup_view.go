package main

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	agenttools "github.com/kstruzzieri/go-llm/agent/tools"
	golemruntime "github.com/kstruzzieri/go-llm/golem"
)

// sgrGreenBold paints the "Fix:" label.
const sgrGreenBold = "1;32"

// keepSpace stands in for a space inside a keep part while tokenizing.
// displayField escapes U+FFFF, so cleaned text never contains it.
const keepSpace = "\uffff"

// textPart is a piece of a line. A keep part (a URL, digest, path, selector
// or copyable command) is never split across lines.
type textPart struct {
	s    string
	keep bool
}

func plain(s string) textPart { return textPart{s: s} }
func keep(s string) textPart  { return textPart{s: s, keep: true} }

// partsText is parts' text, joined as drawn on one line (a keepSpace draws
// as a space).
func partsText(parts []textPart) string {
	var b strings.Builder
	for _, p := range parts {
		b.WriteString(strings.ReplaceAll(p.s, keepSpace, " "))
	}
	return b.String()
}

// wrapParts fills lines greedily to width columns, breaking only at spaces
// outside keep parts. first prefixes line 1; cont is the space indentation
// for later lines, where a token starts without its own leading spaces.
// Indentation shrinks when a token needs those columns.
// A token wider than the line stands alone. A width of 0 or less never breaks.
func wrapParts(parts []textPart, width int, first, cont string) []string {
	// A recipe's lead can contain a long role name. Wrap that label too.
	if label := strings.TrimRight(first, " "); width > 0 && displayCols(label) > width {
		lines := wrapParts([]textPart{plain(label)}, width, "", cont)
		return append(lines, wrapParts(parts, width, cont, cont)...)
	}
	var sb strings.Builder
	for _, p := range parts {
		if p.keep {
			sb.WriteString(strings.ReplaceAll(p.s, " ", keepSpace))
		} else {
			sb.WriteString(p.s)
		}
	}
	var lines []string
	var line strings.Builder
	if width <= 0 {
		line.Grow(len(first) + sb.Len())
	}
	line.WriteString(first)
	cols, hasWord := displayCols(first), false
	for tok := range strings.FieldsFuncSeq(sb.String(), func(r rune) bool { return r == ' ' }) {
		tok = strings.ReplaceAll(tok, keepSpace, " ")
		wordCols := displayCols(tok)
		space := 0
		if hasWord {
			space = 1
		}
		if width > 0 && cols+space+wordCols > width {
			if hasWord {
				lines = append(lines, line.String())
			} else if label := strings.TrimRight(first, " "); label != "" {
				lines = append(lines, label)
			}
			// A keep part's leading space only separates it from the token
			// before; a token that starts a line starts at the indent.
			tok = strings.TrimLeft(tok, " ")
			wordCols = displayCols(tok)
			line.Reset()
			cols = min(len(cont), max(0, width-wordCols))
			line.WriteString(cont[:cols])
			space = 0
		}
		if space != 0 {
			line.WriteByte(' ')
		}
		line.WriteString(tok)
		cols += space + wordCols
		hasWord = true
	}
	return append(lines, line.String())
}

// attentionEntry is one problem. Every field is already cleaned by its
// producer. reason keeps its fields as parts, so wrapping never splits one;
// consequence may be empty (an information entry); detail is safe detail
// shown only when verbose.
type attentionEntry struct {
	headline    []textPart
	reason      []textPart
	consequence string
	fix         []textPart
	detail      string
}

// renderCommandResponse draws entries for a command response: one entry
// inline after lead, or lead+summary followed by the entries (numbered when
// there are two or more). A lone entry whose headline is the summary is drawn
// inline even under alwaysSummary, so the sentence is not printed twice.
// Lines wrap at style.width.
func renderCommandResponse(style consoleStyle, lead, summary string, entries []attentionEntry, verbose, alwaysSummary bool) string {
	const base = "   "
	var out []string
	numbered := len(entries) > 1
	if len(entries) == 1 && partsText(entries[0].headline) == summary {
		alwaysSummary = false
	}
	if numbered || alwaysSummary {
		out = append(out, wrapParts([]textPart{plain(lead + summary)}, style.width, "", base)...)
	}
	for i, e := range entries {
		switch {
		case numbered:
			out = append(out, numberedEntry(style, e, verbose, base, strconv.Itoa(i+1), "  ")...)
		case alwaysSummary:
			out = append(out, renderEntryBody(style, e, verbose, base, base)...)
		default:
			out = append(out, renderEntryBody(style, e, verbose, lead, base)...)
		}
	}
	return strings.Join(out, "\n")
}

// renderEntryBody draws one entry: its headline after first, then its reason,
// consequence, Fix: and (when verbose) Detail: lines at the continuation
// indent ind, each wrapped at style.width.
func renderEntryBody(style consoleStyle, e attentionEntry, verbose bool, first, ind string) []string {
	out := wrapParts(e.headline, style.width, first, ind)
	if len(e.reason) > 0 {
		out = append(out, wrapParts(e.reason, style.width, ind, ind)...)
	}
	if e.consequence != "" {
		out = append(out, wrapParts([]textPart{plain(e.consequence)}, style.width, ind, ind)...)
	}
	if len(e.fix) > 0 {
		fx := wrapParts(e.fix, style.width, ind+"Fix: ", ind+"     ")
		fx[0] = ind + style.paint(sgrGreenBold, "Fix:") + fx[0][len(ind)+4:]
		out = append(out, fx...)
	}
	if verbose && e.detail != "" {
		for _, l := range wrapParts([]textPart{plain(e.detail)}, style.width, ind+"Detail: ", ind+"        ") {
			out = append(out, style.paint(sgrDim, l))
		}
	}
	return out
}

// numberedEntry draws e numbered: num at column len(base), the text after
// gap, continuation lines under the text. The number is painted after
// wrapping, so colour never counts as width.
func numberedEntry(style consoleStyle, e attentionEntry, verbose bool, base, num, gap string) []string {
	first := base + num + gap
	lines := renderEntryBody(style, e, verbose, first, strings.Repeat(" ", len(first)))
	lines[0] = base + style.paint(sgrYellowBold, num) + lines[0][len(base)+len(num):]
	return lines
}

// startupView holds what startup decided for the golem section and the -v
// details. Startup records it as it goes; transition prints it once.
type startupView struct {
	// fixedDetails are -v lines only /use can change after startup, in today's
	// text with their untrusted fields cleaned. The discovery and bootstrap
	// details, which follow the check drawn beside them, go in at providerAt
	// (fixed).
	fixedDetails []string
	providerAt   int
	// info is what addFixedDetails drew from fixedDetails[infoAt] on, kept so
	// a /use switch can redraw its provider lines.
	info   startupInfo
	infoAt int
	// startDetails are true at startup only (the session, retrieval and input
	// ceiling as they started, and headless profile selection); /status never
	// shows them.
	startDetails []string
	// agentflowNote is set in the REPL when the workspace holds AgentFlow state.
	agentflowNote bool
	// sessionState is "new session", "resumed session" or "persistence off".
	sessionState string
	// profileReason says how the profile was selected; "" in AgentFlow modes.
	profileReason string
	// printed is set by transition before it writes, so it never runs twice.
	printed bool
	// problems are the non-chain needs-attention entries, in recorded order.
	problems []attentionEntry
	// ceilingEntry is 1 + the index in problems of the safe-fallback input
	// ceiling entry, 0 for none: /status draws the current selection's
	// ceiling in that slot instead, or none.
	ceilingEntry int
	// chain and dispatch are the startup chain checks that passed: the agent
	// chain's and the -dispatch-role chain's. A failed check is main's.
	chain, dispatch []chainOutcome
	// collisions are the startup recipes named like built-in commands, and
	// recipes the startup recipe problems after them. skillCollisions and
	// skills mirror them for workspace Agent Skills.
	collisions      []recipeCollision
	recipes         []recipeIssue
	skillCollisions []skillCollision
	skills          []skillIssue
	// stores are the store failures addStore recorded, by entry.
	stores []storeGroup
	// backend are the backend resolution problems no chain check changes
	// (#857 C1); backendIssues are all its outcomes as facts, so a discovery
	// miss (C3) is worded against the checks drawn beside it (Decision 3).
	backend       []attentionEntry
	backendIssues []backendIssue
	// bootstrap are provider bootstrap's warnings as facts (#857 C4-C6),
	// worded where the entries are assembled, against the checks drawn
	// beside them (Decision 4).
	bootstrap []bootstrapIssue
	// failedCheck is a startup check that failed: main draws its entries,
	// and the bootstrap problems give way to them as to a passed check's.
	failedCheck []chainOutcome
	// deferredProject holds startup project-context review deferred to print
	// beneath the compact interactive TTY header (#946 Part 2).
	deferredProject *deferredProjectContextReview
	// deferredPublished defers the approved -trust-project-context receipt to
	// print beneath the compact interactive TTY header (#946 Part 2).
	deferredPublished bool
}

// checked are the chain outcomes drawn beside the provider problems when
// chain is the agent check's: its configured outcomes, the startup dispatch
// check's, and a failed startup check's.
func (v *startupView) checked(chain []chainOutcome) []chainOutcome {
	return slices.Concat(configuredOutcomes(chain), v.dispatch, v.failedCheck)
}

// addFixedDetails appends info's fixed -v details after any recorded
// earlier, and marks the provider slot right after info's backend group.
func (v *startupView) addFixedDetails(info startupInfo) {
	v.info, v.infoAt = info, len(v.fixedDetails)
	v.drawFixedDetails()
}

func (v *startupView) drawFixedDetails() {
	v.providerAt = v.infoAt + len(startupFixedDetails(startupInfo{backendLine: v.info.backendLine, backendDetails: v.info.backendDetails}))
	v.fixedDetails = append(v.fixedDetails[:v.infoAt:v.infoAt], startupFixedDetails(v.info)...)
}

// providerFacts are what one provider bundle contributes to the view.
type providerFacts struct {
	backendLine   string
	delegateChain []string // nil when delegate_code is not mounted
	dispatchChain []string // the -dispatch-role chain; nil when dispatch is off or follows the parent
	dispatch      []chainOutcome
	backendIssues []backendIssue
	bootstrap     []bootstrapIssue
}

// switchProvider replaces what the previous provider bundle contributed, so
// /status describes the profile /use switched to, and returns that profile's
// server problems for the switch to print. chain is its agent check.
func (v *startupView) switchProvider(pf providerFacts, chain []chainOutcome, rf repairFacts) []attentionEntry {
	v.info.backendLine, v.info.delegateLine, v.info.dispatchLine = pf.backendLine, "", ""
	if len(pf.delegateChain) > 0 {
		v.info.delegateLine = startupDelegateLine(pf.delegateChain[0])
	}
	if pf.dispatchChain != nil {
		v.info.dispatchLine = startupDispatchLine(pf.dispatchChain)
	}
	v.dispatch, v.backendIssues, v.bootstrap, v.failedCheck = pf.dispatch, pf.backendIssues, pf.bootstrap, nil
	v.backend, v.info.backendDetails = backendProblems(pf.backendIssues, rf)
	v.drawFixedDetails()
	misses, _ := discoveryMisses(v.backendIssues, v.checked(chain))
	boot, _ := bootstrapProblems(v.bootstrap, v.checked(chain), rf)
	return slices.Concat(v.backend, misses, boot)
}

// fixed are the fixed -v details with the discovery and bootstrap details
// for chain, the agent check drawn beside them, in their slot after the
// backend's: a problem that check explains is a detail, never also a
// problem.
func (v *startupView) fixed(chain []chainOutcome) []string {
	_, misses := discoveryMisses(v.backendIssues, v.checked(chain))
	_, boot := bootstrapProblems(v.bootstrap, v.checked(chain), repairFacts{})
	return slices.Insert(slices.Clone(v.fixedDetails), v.providerAt, slices.Concat(misses, boot)...)
}

// attention is every startup problem, in attentionOrder's order.
func (v *startupView) attention(rf repairFacts) []attentionEntry {
	var ceiling *attentionEntry
	if v.ceilingEntry > 0 {
		ceiling = &v.problems[v.ceilingEntry-1]
	}
	return v.attentionOrder(rf, ceiling, v.chain, v.collisions, v.recipes)
}

// attentionOrder is the one needs-attention order, shared by startup and
// /status so both number a problem the same: the non-chain problems in
// recorded order with ceiling (nil for none) at the startup ceiling's slot,
// or after them when startup had none; then the provider problems, chain's
// entries, the startup dispatch chain's, one per collision, then the other
// recipe problems.
// Deferred chain entries are notes, never problems, and so are the
// candidates a recommendation skipped before one passed: the user configured
// no chain to fall short of (spec section 5);
// -v still lists them.
func (v *startupView) attentionOrder(rf repairFacts, ceiling *attentionEntry, chain []chainOutcome, collisions []recipeCollision, recipes []recipeIssue) []attentionEntry {
	return v.attentionOrderWithSkills(rf, ceiling, chain, collisions, recipes, v.skillCollisions, v.skills)
}

func (v *startupView) attentionOrderWithSkills(rf repairFacts, ceiling *attentionEntry, chain []chainOutcome, collisions []recipeCollision, recipes []recipeIssue, skillCollisions []skillCollision, skills []skillIssue) []attentionEntry {
	out := slices.Clone(v.problems)
	switch {
	case v.ceilingEntry > 0 && ceiling != nil:
		out[v.ceilingEntry-1] = *ceiling
	case v.ceilingEntry > 0:
		out = slices.Delete(out, v.ceilingEntry-1, v.ceilingEntry)
	case ceiling != nil:
		out = append(out, *ceiling)
	}
	misses, _ := discoveryMisses(v.backendIssues, v.checked(chain))
	bootstrap, _ := bootstrapProblems(v.bootstrap, v.checked(chain), rf)
	out = slices.Concat(out, v.backend, misses, bootstrap)
	out = append(out, outcomeEntries(groupOutcomes(configuredOutcomes(chain), rf, false), callerStartup, rf)...)
	out = append(out, outcomeEntries(groupOutcomes(v.dispatch, rf, false), callerStartupDispatch, rf)...)
	for _, c := range collisions {
		out = append(out, c.problem())
	}
	for _, r := range recipes {
		out = append(out, r.problem())
	}
	for _, sc := range skillCollisions {
		out = append(out, sc.problem())
	}
	for _, si := range skills {
		out = append(out, si.problem())
	}
	return out
}

// configuredOutcomes are outs without a recommendation's: the candidates a
// recommendation skipped are never problems (Task 3's ruling).
func configuredOutcomes(outs []chainOutcome) []chainOutcome {
	return slices.DeleteFunc(slices.Clone(outs), func(o chainOutcome) bool { return o.chain == chainRecommend })
}

// needAttention is the count title: "1 needs attention", "N need attention".
func needAttention(n int) string {
	if n == 1 {
		return "1 needs attention"
	}
	return strconv.Itoa(n) + " need attention"
}

// renderNeedsAttention is the REPL's needs-attention section (spec section
// 6): a yellow bold title in the rule, then each entry numbered, the number at
// column 0 and the text and its continuations at column 3. No entries give
// "". There is no trailing newline.
func renderNeedsAttention(style consoleStyle, entries []attentionEntry, verbose bool, subtitle string) string {
	if len(entries) == 0 {
		return ""
	}
	out := []string{style.ruleSGR(sgrYellowBold, needAttention(len(entries)), subtitle)}
	for i, e := range entries {
		num := strconv.Itoa(i + 1)
		out = append(out, numberedEntry(style, e, verbose, "", num, strings.Repeat(" ", max(1, 3-len(num))))...)
	}
	return strings.Join(out, "\n")
}

// renderHeadlessAttention is a headless run's needs-attention block: "golem:"
// and the count, then every entry numbered, a lone one too, the number at
// column 3. No entries give "". There is no trailing newline.
func renderHeadlessAttention(style consoleStyle, entries []attentionEntry, verbose bool) string {
	if len(entries) == 0 {
		return ""
	}
	out := []string{"golem: " + needAttention(len(entries))}
	for i, e := range rewordRestart(entries, "then run again") {
		out = append(out, numberedEntry(style, e, verbose, "   ", strconv.Itoa(i+1), "  ")...)
	}
	return strings.Join(out, "\n")
}

// rewordRestart is entries with "then restart golem" in each Fix said as
// again instead, for a run with no session to restart (a headless run, golem
// models). Only golem's own words change: kept parts (paths, names,
// commands) are never rewritten, and entries itself is left alone.
func rewordRestart(entries []attentionEntry, again string) []attentionEntry {
	out := slices.Clone(entries)
	for i := range out {
		fix := slices.Clone(out[i].fix)
		for j := range fix {
			if !fix[j].keep {
				fix[j].s = strings.ReplaceAll(fix[j].s, "then restart golem", again)
			}
		}
		out[i].fix = fix
	}
	return out
}

// attentionBlock is the mode's needs-attention block; "" for none.
func (v *startupView) attentionBlock(style consoleStyle, rf repairFacts, f flags) string {
	if isREPLMode(f) {
		return renderNeedsAttention(style, v.attention(rf), f.verbose, "")
	}
	return renderHeadlessAttention(style, v.attention(rf), f.verbose)
}

// flushDeferredProject writes a compact-startup project-context load error or
// digest mismatch on early setup failure so it is not lost when run returns
// before transition.
func (v *startupView) flushDeferredProject(stderr *os.File, spacer *blockSpacer) {
	d := v.deferredProject
	if d == nil || (d.loadErr == nil && d.mismatchLine == "") {
		return
	}
	v.deferredProject = nil
	if d.loadErr != nil {
		_ = spacer.writeBlock(stderr, "project context unavailable: "+projectContextCauseText(d.loadErr)+"\n")
		if d.mismatchLine != "" {
			_, _ = fmt.Fprintln(stderr, d.mismatchLine)
		}
		return
	}
	_ = spacer.writeBlock(stderr, d.mismatchLine+"\n")
}

// flush is the failure path's view: when setup fails before the transition,
// the problems recorded so far print once, without the golem section, so the
// fatal line that follows is not the only thing the user learns. facts gives
// the repair facts, nil before bundle bootstrap. Best-effort, as transition.
func (v *startupView) flush(stderr *os.File, spacer *blockSpacer, facts func() repairFacts, f flags) {
	if v.printed {
		return
	}
	var rf repairFacts
	if facts != nil {
		rf = facts()
	}
	block := v.attentionBlock(styleFor(stderr, f.noColor), rf, f)
	hasDeferred := v.deferredProject != nil && (v.deferredProject.loadErr != nil || v.deferredProject.mismatchLine != "")
	if block == "" && !hasDeferred {
		return
	}
	v.printed = true
	v.flushDeferredProject(stderr, spacer)
	if block != "" {
		_ = spacer.writeBlock(stderr, block+"\n")
	}
}

// chainLines are the -v model chain: each startup check under its heading.
func (v *startupView) chainLines(sess *replSession) []string {
	return chainLines(sess.selection, v.chain, v.dispatch, "at startup", time.Now())
}

// chainLines lists chain, the agent chain's check, headed by when it ran,
// then dispatch, the startup -dispatch-role check. Recommendation mode with no
// outcomes (no resolver) says a candidate was found, never which one serves.
// now is the display clock, a zero now the time it is drawn (displayNow).
func chainLines(sel modelSelection, chain, dispatch []chainOutcome, when string, now time.Time) []string {
	var out []string
	if len(chain) > 0 || sel.useRecommend {
		out = append(out, "tool-capability check "+when)
		if len(chain) == 0 {
			out = append(out, "  model recommendation (use case: "+displayField(sel.useCase)+"): a candidate was found; its tool calls were not checked at startup")
		}
		for _, o := range chain {
			out = append(out, outcomeChainLine(o, now))
		}
	}
	if len(dispatch) > 0 {
		out = append(out, "tool-capability check at startup (dispatch)")
		for _, o := range dispatch {
			out = append(out, outcomeChainLine(o, now))
		}
	}
	return out
}

// golemRow is one labeled row of the golem section.
type golemRow struct {
	label     string
	value     []textPart
	emphasize bool
}

// renderGolemSection draws the golem section: its rule, then one line per
// row with the label padded to 9 columns plus 2 spaces and the value wrapped
// under it. Labels are cyan; an emphasized value is yellow bold. Color is
// added after wrapping. There is no trailing newline.
func renderGolemSection(style consoleStyle, rows []golemRow) string {
	const labelCols = 9
	cont := strings.Repeat(" ", labelCols+2)
	out := []string{style.rule("golem", "")}
	for _, r := range rows {
		first := r.label + strings.Repeat(" ", max(0, labelCols-displayCols(r.label))) + "  "
		out = append(out, r.lines(style, first, cont)...)
	}
	return strings.Join(out, "\n")
}

// lines draws the row wrapped at style.width: first (which starts with the
// label) leads line 1 and cont indents the rest. Color is added after
// wrapping.
func (r golemRow) lines(style consoleStyle, first, cont string) []string {
	var out []string
	for i, l := range wrapParts(r.value, style.width, first, cont) {
		lead := ""
		if rest, ok := strings.CutPrefix(l, r.label); i == 0 && ok {
			lead, l = style.paint(sgrCyan, r.label), rest
		}
		if body := strings.TrimLeft(l, " "); r.emphasize && body != "" {
			l = l[:len(l)-len(body)] + style.paint(sgrYellowBold, body)
		}
		out = append(out, lead+l)
	}
	return out
}

// golemRows builds the golem section's rows from the session's current state.
// replTerminal is whether the REPL's stdin is a terminal, which /allow-exec
// requires.
func golemRows(sess *replSession, v *startupView, replTerminal bool) []golemRow {
	rows := []golemRow{
		{label: "workspace", value: workspaceParts(sess.root, v.sessionState)},
		{label: "primary", value: primaryParts(sess)},
	}
	if !agentflowMode(sess.selection.flags) {
		text, emph := commandsRow(sess.runtime.EffectivePermissions(), replTerminal)
		rows = append(rows,
			golemRow{label: "commands", value: []textPart{plain(text)}, emphasize: emph},
			golemRow{label: "profile", value: []textPart{plain(sess.profile.String() + " " + v.profileReason)}})
		if sess.mode != "" {
			rows = append(rows, golemRow{label: "mode", value: []textPart{plain(modeStatusSummary(sess))}})
		}
	}
	for _, n := range noteParts(sess, v, false) {
		rows = append(rows, golemRow{label: "note", value: n})
	}
	return rows
}

// workspaceParts is the workspace row: the cleaned, ~-shortened root, kept
// whole, then two spaces and the session state. wrapParts joins tokens with
// one space, so the state's own part starts with the second (a keepSpace).
func workspaceParts(root, state string) []textPart {
	return []textPart{keep(displayField(shortHome(root))), plain(" "), keep(keepSpace + "(" + state + ")")}
}

// primaryParts is the primary row: the head of the active route with its
// role, model, provider and locality, each name cleaned and kept whole. A
// providerless bare head omits the provider; recommendation mode names its
// use case.
func primaryParts(sess *replSession) []textPart {
	sel := sess.selection
	if len(sel.chain) == 0 {
		return []textPart{plain("model recommendation (use case: " + sel.useCase + ")")}
	}
	var parts []textPart
	if sel.requestedKind == selectorRole && sel.requested != "" {
		parts = append(parts, keep(displayField(sel.requested)), plain(" · "))
	}
	key, ok := parseSelector(sel.chain[0])
	if !ok {
		return append(parts, keep(displayField(sel.chain[0])))
	}
	parts = append(parts, keep(displayField(key.Model)), plain(" on "), keep(displayField(key.Provider)))
	if local, known := sess.destAdmission.providerLocal(key.Provider); known {
		where := " (remote)"
		if local {
			where = " (local)"
		}
		parts = append(parts, plain(where))
	}
	return parts
}

// commandsCan reports what can run commands: a mounted run_command or
// start_command, and a post-write verifier that is armed (or a host one).
func commandsCan(ep golemruntime.EffectivePermissions) (cmd, ver bool) {
	for _, t := range ep.Tools {
		cmd = cmd || t.Name == "run_command" || t.Name == "start_command"
	}
	return cmd, ep.Verification.State == "armed" || ep.Verification.State == "host-verifier"
}

// commandsRow is the commands disclosure: whether and where commands run.
// emphasize is set for the host runtime, which runs commands unsandboxed.
func commandsRow(ep golemruntime.EffectivePermissions, replTerminal bool) (text string, emphasize bool) {
	if ep.Profile == golemruntime.ProfileInspect {
		return "none (inspect profile)", false
	}
	cmd, ver := commandsCan(ep)
	if !cmd && !ver {
		if replTerminal {
			return "none mounted (/allow-exec enables them)", false
		}
		return "none mounted", false
	}
	narrows := ep.StrictApproval && ep.Command.Network == "allowed"
	switch agenttools.SandboxRuntime(ep.Command.Runtime) {
	case agenttools.SandboxRuntimeSeatbelt:
		text = "seatbelt sandbox · network " + ep.Command.Network
		if narrows {
			text += " · strict approval denies network to commands approved after exposure"
		}
	case agenttools.SandboxRuntimeBwrap:
		text = "bwrap sandbox · network allowed"
		if ep.Command.Network == "ip-denied" {
			text = "bwrap sandbox · IP network denied (Unix sockets allowed)"
		} else if narrows {
			text += " · strict approval denies IP network to commands approved after exposure (Unix sockets allowed)"
		}
	default:
		emphasize = true
		text = "not sandboxed: commands run with your files and network"
	}
	if !cmd {
		text = "post-write verifier only · " + text
	}
	return text, emphasize
}

// commandsLine is the commands disclosure as one "commands: " line, for the
// headless view and the late-mount notices: the text is yellow bold when
// commandsRow emphasizes it and style has color.
func commandsLine(ep golemruntime.EffectivePermissions, replTerminal bool, style consoleStyle) string {
	text, emph := commandsRow(ep, replTerminal)
	if emph {
		text = style.paint(sgrYellowBold, text)
	}
	return "commands: " + text
}

// noteParts is liveNotes as wrap parts, so a model name or a copyable command
// stays whole in a golem row.
func noteParts(sess *replSession, v *startupView, headless bool) [][]textPart {
	var notes [][]textPart
	if v.agentflowNote {
		notes = append(notes, []textPart{plain("agentflow state detected: inspect with "), keep("-agentflow-status"),
			plain("; resume with "), keep("-agentflow-resume -plan <plan>")})
	}
	switch {
	case sess.undoPending > 0 && headless:
		notes = append(notes, []textPart{plain("an interrupted undo exists; run golem interactively with -allow-write and use /undo")})
	case sess.undoPending > 0:
		notes = append(notes, []textPart{plain("an interrupted undo exists (" + strconv.Itoa(sess.undoPending) + " checkpoint(s)); /undo resumes it")})
	case sess.undoPending < 0:
		notes = append(notes, []textPart{plain("an interrupted undo may exist; /undo resumes it")})
	}
	if !headless {
		switch sess.checkpoints.state {
		case checkpointSummaryAvailable:
			if sess.checkpoints.completed > 0 {
				notes = append(notes, []textPart{
					plain(plural(sess.checkpoints.completed, "checkpoint", "checkpoints") + " available ("),
					keep("/rewind"),
					plain(" or "),
					keep("/undo"),
					plain(")"),
				})
			}
		case checkpointSummaryUnavailable:
			notes = append(notes, []textPart{plain("checkpoints unavailable")})
		}
	}
	// summarizeNoticeInputs' rule, against the current chain head.
	if chain := sess.selection.chain; sess.summarizeModel != "" && len(chain) > 0 && chain[0] == sess.summarizeModel && sess.summarizePriced {
		notes = append(notes, []textPart{plain("summarize uses the same model as chat ("), keep(displayField(sess.summarizeModel)),
			plain("); set defaults.summarize to a cheaper model to lower compression cost")})
	}
	// A deferred chain entry has nothing to fix yet (Decision 2), worded as
	// renderSwitchOutcomes words it; a -dispatch-role entry names its chain.
	// Grouping reads no repair fact for it.
	// The agent chain's are the selection's last check, so the transition and
	// /status read one source.
	for _, g := range groupOutcomes(slices.Concat(sess.selection.checkOutcomes, v.dispatch), repairFacts{}, true) {
		if g[0].cause != outcomeDeferred {
			continue
		}
		note := outcomeEntry(g, callerStartup, repairFacts{}).headline
		if g[0].chain == chainDispatch {
			note = parts(keep("-dispatch-role"), " chain: ", note)
		}
		notes = append(notes, note)
	}
	return notes
}

// liveNotes are the notes: pending state with nothing to fix, worded for the
// mode (headless runs get no REPL-only advice).
func liveNotes(sess *replSession, v *startupView, headless bool) []string {
	var out []string
	for _, n := range noteParts(sess, v, headless) {
		out = append(out, partsText(n))
	}
	return out
}

// liveDetails are the -v details derived from the session's current state:
// a parent-following dispatch, recommendation mode, when
// includeEmptyProjectContext a project-context discovery that found no
// documents (never inferred from an error or an unapproved context), and the
// Git snapshot.
func liveDetails(sess *replSession, includeEmptyProjectContext bool) []string {
	var out []string
	sel := sess.selection
	if sel.followsParentDispatch() {
		out = append(out, startupDispatchLine(sel.chain))
	}
	if sel.useRecommend {
		out = append(out, recommendNotice(sel.useCase))
	}
	// Project context first, then Git, as the prompt composes them.
	if s := sess.projectContext; includeEmptyProjectContext && s != nil && !s.disabled && !s.unavailable && !s.hasContent() {
		out = append(out, "project context: no documents")
	}
	if g := sess.gitSnapshot; g.Absence == gitContextPresent && g.Block != "" {
		out = append(out, "git context: "+gitContextNotice(g.State))
	}
	return out
}

// renderDetails draws the -v details: the rule, each line unwrapped, then the
// chain lines. There is no trailing newline.
func renderDetails(style consoleStyle, lines []string, chain []string) string {
	return strings.Join(slices.Concat([]string{style.rule("details", "")}, lines, chain), "\n")
}

// details is every -v detail line of this run, in order: fixed, live, then
// start details, then the permissions line outside AgentFlow modes.
func (v *startupView) details(sess *replSession, f flags) []string {
	d := slices.Concat(v.fixed(v.chain), liveDetails(sess, true), v.startDetails)
	if !agentflowMode(f) {
		d = append(d, renderPermissions(sess.runtime.EffectivePermissions()))
	}
	return d
}

// clipFieldCols sanitizes raw with displayField and clips it to at most maxCols
// conservative display columns on whole input rune boundaries so an escape
// sequence is never cut mid-token.
func clipFieldCols(raw string, maxCols int) string {
	if maxCols <= 0 {
		return ""
	}
	clean := displayField(raw)
	if displayCols(clean) <= maxCols {
		return clean
	}
	const ell = "…"
	ellCols := displayCols(ell)
	if maxCols < ellCols {
		if maxCols == 1 {
			return "»"
		}
		return ""
	}
	rs := []rune(strings.ToValidUTF8(raw, "\ufffd"))
	n := sort.Search(len(rs), func(n int) bool {
		return displayCols(displayField(string(rs[:n])))+ellCols > maxCols
	}) - 1
	if n <= 0 {
		return ell
	}
	return displayField(string(rs[:n])) + ell
}

// clipPathTailCols shortens a workspace path to at most maxCols conservative
// display columns while preserving trailing path components (such as the
// workspace directory name) and sanitizing every segment with displayField.
func clipPathTailCols(raw string, maxCols int) string {
	if maxCols <= 0 {
		return ""
	}
	clean := displayField(raw)
	if displayCols(clean) <= maxCols {
		return clean
	}
	// shortHome joins with "/" on every OS, so on Windows a path can hold both
	// separators: one spelling lets the split below find the last component.
	const sep = "/"
	raw = filepath.ToSlash(raw)
	const prefix = "…" + sep
	prefixCols := displayCols(prefix)
	trimmed := strings.TrimRight(raw, sep)
	if trimmed != "" {
		parts := strings.Split(trimmed, sep)
		best := ""
		for i := len(parts) - 1; i >= 0; i-- {
			if parts[i] == "" {
				continue
			}
			cand := parts[i]
			if best != "" {
				cand = parts[i] + sep + best
			}
			if prefixCols+displayCols(displayField(cand)) > maxCols {
				break
			}
			best = cand
		}
		if best != "" {
			return prefix + displayField(best)
		}
		base := parts[len(parts)-1]
		if base != "" {
			if maxCols >= prefixCols+3 {
				return prefix + clipFieldCols(base, maxCols-prefixCols)
			}
			return clipFieldCols(base, maxCols)
		}
	}
	return clipFieldCols(raw, maxCols)
}

// fitSegmentBudgets allocates budget across widths using max-min fair
// shrinking so short fields stay intact and only overflowing fields clip.
func fitSegmentBudgets(widths []int, budget int) []int {
	out := slices.Clone(widths)
	total := 0
	for _, w := range out {
		total += w
	}
	if total <= budget {
		return out
	}
	for total > budget {
		maxW, secondMax, countMax := 0, 0, 0
		for _, w := range out {
			switch {
			case w > maxW:
				secondMax, maxW, countMax = maxW, w, 1
			case w == maxW:
				countMax++
			case w > secondMax:
				secondMax = w
			}
		}
		if maxW <= 0 || countMax == 0 {
			break
		}
		excess := total - budget
		step := (maxW - secondMax) * countMax
		if step <= excess {
			for i := range out {
				if out[i] == maxW {
					out[i] = secondMax
				}
			}
			total -= step
			continue
		}
		drop := excess / countMax
		rem := excess % countMax
		for i := range out {
			if out[i] == maxW {
				out[i] -= drop
				if rem > 0 {
					out[i]--
					rem--
				}
			}
		}
		break
	}
	return out
}

func compactSessionState(state string) string {
	switch state {
	case "new session":
		return "new"
	case "resumed session":
		return "resumed"
	case "persistence off":
		return "no session"
	default:
		return state
	}
}

func compactCheckpointsText(sum checkpointSummary, short bool) string {
	switch sum.state {
	case checkpointSummaryAvailable:
		if sum.completed > 0 {
			if short {
				return strconv.Itoa(sum.completed) + " (/undo)"
			}
			return plural(sum.completed, "checkpoint", "checkpoints") + " (/undo)"
		}
		if short {
			return "0 ckpt"
		}
		return "0 checkpoints"
	case checkpointSummaryUnavailable:
		if short {
			return "checkpoints n/a"
		}
		return "checkpoints unavailable"
	default:
		return ""
	}
}

// fitRecommendRoute formats recommendation mode within maxCols, clipping the
// raw use case via clipFieldCols so displayField escapes are never split.
func fitRecommendRoute(rawUseCase string, maxCols int) string {
	const lead = "model recommendation (use case: "
	const trail = ")"
	full := lead + displayField(rawUseCase) + trail
	if maxCols <= 0 || displayCols(full) <= maxCols {
		return full
	}
	if avail := maxCols - displayCols(lead+trail); avail >= 2 {
		return lead + clipFieldCols(rawUseCase, avail) + trail
	}
	if avail := maxCols - displayCols("recommend (") - 1; avail >= 2 {
		return "recommend (" + clipFieldCols(rawUseCase, avail) + ")"
	}
	return clipCols("recommend", maxCols)
}

func compactLine1(style consoleStyle, sess *replSession) string {
	width := style.width
	sel := sess.selection
	rawProfile := string(sess.activeProfileID)
	hasProfile := rawProfile != ""

	sepPlain := " · "
	sep := style.paint(sgrDim, sepPlain)
	golemLabel := style.paint(sgrBold, "golem")

	var (
		isRec       bool
		isPair      bool
		rawModel    string
		rawProvider string
		locality    string
		rawUseCase  string
	)
	if len(sel.chain) == 0 {
		isRec = true
		rawUseCase = sel.useCase
	} else if key, ok := parseSelector(sel.chain[0]); ok {
		isPair = true
		rawModel = key.Model
		rawProvider = key.Provider
		if local, known := sess.destAdmission.providerLocal(key.Provider); known {
			if local {
				locality = " (local)"
			} else {
				locality = " (remote)"
			}
		}
	} else {
		rawModel = sel.chain[0]
	}

	profileLabel := "model profile: "
	profileText := displayField(rawProfile)
	modelText := displayField(rawModel)
	providerText := displayField(rawProvider)
	recText := "model recommendation (use case: " + displayField(rawUseCase) + ")"
	routePlain := recText
	if isPair {
		routePlain = modelText + " on " + providerText + locality
	} else if !isRec {
		routePlain = modelText
	}

	buildPlain := func(pLabel, pVal, route string) string {
		if hasProfile {
			return "golem" + sepPlain + pLabel + pVal + sepPlain + route
		}
		return "golem" + sepPlain + route
	}

	if width > 0 && displayCols(buildPlain(profileLabel, profileText, routePlain)) > width {
		fit := false
		prefixes := []string{""}
		if hasProfile {
			prefixes = []string{"model profile: ", ""}
		}
		for _, pfx := range prefixes {
			switch {
			case isPair && hasProfile:
				fixed := displayCols("golem" + sepPlain + pfx + sepPlain + " on " + locality)
				if avail := width - fixed; avail >= 9 {
					budgets := fitSegmentBudgets([]int{displayCols(displayField(rawProfile)), displayCols(displayField(rawModel)), displayCols(displayField(rawProvider))}, avail)
					profileLabel = pfx
					profileText = clipFieldCols(rawProfile, budgets[0])
					modelText = clipFieldCols(rawModel, budgets[1])
					providerText = clipFieldCols(rawProvider, budgets[2])
					routePlain = modelText + " on " + providerText + locality
					fit = true
				}
			case isPair && !hasProfile:
				fixed := displayCols("golem" + sepPlain + " on " + locality)
				if avail := width - fixed; avail >= 6 {
					budgets := fitSegmentBudgets([]int{displayCols(displayField(rawModel)), displayCols(displayField(rawProvider))}, avail)
					modelText = clipFieldCols(rawModel, budgets[0])
					providerText = clipFieldCols(rawProvider, budgets[1])
					routePlain = modelText + " on " + providerText + locality
					fit = true
				}
			case !isRec && hasProfile:
				fixed := displayCols("golem" + sepPlain + pfx + sepPlain)
				if avail := width - fixed; avail >= 6 {
					budgets := fitSegmentBudgets([]int{displayCols(displayField(rawProfile)), displayCols(displayField(rawModel))}, avail)
					profileLabel = pfx
					profileText = clipFieldCols(rawProfile, budgets[0])
					modelText = clipFieldCols(rawModel, budgets[1])
					routePlain = modelText
					fit = true
				}
			case !isRec && !hasProfile:
				fixed := displayCols("golem" + sepPlain)
				if avail := width - fixed; avail >= 3 {
					modelText = clipFieldCols(rawModel, avail)
					routePlain = modelText
					fit = true
				}
			case isRec && hasProfile:
				fixed := displayCols("golem" + sepPlain + pfx + sepPlain)
				if avail := width - fixed; avail >= 10 {
					budgets := fitSegmentBudgets([]int{displayCols(displayField(rawProfile)), displayCols(recText)}, avail)
					profileLabel = pfx
					profileText = clipFieldCols(rawProfile, budgets[0])
					routePlain = fitRecommendRoute(rawUseCase, budgets[1])
					fit = true
				}
			case isRec && !hasProfile:
				fixed := displayCols("golem" + sepPlain)
				if avail := width - fixed; avail >= 3 {
					routePlain = fitRecommendRoute(rawUseCase, avail)
					fit = true
				}
			}
			if fit {
				break
			}
		}
		if !fit {
			if avail := width - displayCols("golem"+sepPlain); avail >= 2 {
				if isRec {
					return golemLabel + sep + fitRecommendRoute(rawUseCase, avail)
				}
				return golemLabel + sep + clipFieldCols(rawModel, avail)
			}
			return clipCols("golem", width)
		}
	}

	if hasProfile {
		profPart := profileText
		if profileLabel != "" {
			profPart = style.paint(sgrCyan, "model profile:") + " " + profileText
		}
		return golemLabel + sep + profPart + sep + routePlain
	}
	return golemLabel + sep + routePlain
}

func compactLine2(style consoleStyle, sess *replSession, v *startupView) string {
	width := style.width
	rawWS := shortHome(sess.root)
	fullWS := displayField(rawWS)
	fullWSCols := displayCols(fullWS)

	state := ""
	if v != nil {
		state = v.sessionState
	}
	runtimeText := sess.profile.String()
	modeText := modeStatusSummary(sess)
	cpText := compactCheckpointsText(sess.checkpoints, false)

	sepPlain := " · "
	buildTail := func(st, cp string) string {
		var b strings.Builder
		if st != "" {
			b.WriteString(" (")
			b.WriteString(st)
			b.WriteByte(')')
		}
		b.WriteString(sepPlain)
		b.WriteString("runtime: ")
		b.WriteString(runtimeText)
		b.WriteString(sepPlain)
		b.WriteString("mode: ")
		b.WriteString(modeText)
		if cp != "" {
			b.WriteString(sepPlain)
			b.WriteString(cp)
		}
		return b.String()
	}

	wsText := fullWS
	if width > 0 && fullWSCols+displayCols(buildTail(state, cpText)) > width {
		// The workspace name tells sessions apart, so it stays whole while
		// shorter state and checkpoint words can make room for it.
		nameCols := min(fullWSCols, displayCols("…/"+displayField(filepath.Base(sess.root))))
		short := compactSessionState(state)
		avail := 0
		for _, tail := range [][2]string{
			{state, cpText},
			{short, cpText},
			{short, compactCheckpointsText(sess.checkpoints, true)},
		} {
			state, cpText = tail[0], tail[1]
			if avail = width - displayCols(buildTail(state, cpText)); avail >= nameCols {
				break
			}
		}
		if avail < min(fullWSCols, 4) {
			// Narrow terminal (e.g. 40 cols): preserve runtime and mode and
			// clip the raw workspace tail cleanly without splitting
			// displayField escapes.
			state, cpText = "", ""
			if avail = width - displayCols(buildTail("", "")); avail < 2 {
				return clipCols("runtime: "+runtimeText+sepPlain+"mode: "+modeText, width)
			}
		}
		wsText = clipPathTailCols(rawWS, avail)
	}

	sep := style.paint(sgrDim, sepPlain)
	var b strings.Builder
	b.WriteString(wsText)
	if state != "" {
		b.WriteByte(' ')
		b.WriteString(style.paint(sgrDim, "("+state+")"))
	}
	b.WriteString(sep)
	b.WriteString(style.paint(sgrCyan, "runtime:"))
	b.WriteByte(' ')
	b.WriteString(runtimeText)
	b.WriteString(sep)
	b.WriteString(style.paint(sgrCyan, "mode:"))
	b.WriteByte(' ')
	b.WriteString(modeText)
	if cpText != "" {
		b.WriteString(sep)
		b.WriteString(cpText)
	}
	return b.String()
}

// renderCompactHeader draws the compact <=3-line default interactive TTY
// startup header (#946 Part 2):
//   - Line 1: golem · model profile: ... · <model> on <provider> (<locality>)
//   - Line 2: <workspace> (<state>) · runtime: ... · mode: ... · <checkpoints>
//   - Line 3 (Trusted only): mandatory commandsRow disclosure from
//     EffectivePermissions() (even in mode: plan), omitted in Inspect for 2 lines.
//     It is never clipped: a policy wider than the terminal wraps at a word.
//
// There is no trailing newline.
func renderCompactHeader(style consoleStyle, sess *replSession, v *startupView, replTerminal bool) string {
	var ep golemruntime.EffectivePermissions
	hasEP := false
	if sess.runtime != nil {
		ep = sess.runtime.EffectivePermissions()
		hasEP = true
	}
	return renderCompactHeaderFor(style, sess, v, ep, hasEP, replTerminal)
}

func renderCompactHeaderFor(style consoleStyle, sess *replSession, v *startupView, ep golemruntime.EffectivePermissions, hasEP, replTerminal bool) string {
	lines := []string{
		compactLine1(style, sess),
		compactLine2(style, sess, v),
	}
	if hasEP && ep.Profile != golemruntime.ProfileInspect {
		text, emph := commandsRow(ep, replTerminal)
		row := golemRow{label: "commands:", value: []textPart{plain(text)}, emphasize: emph}
		first := row.label + " "
		lines = append(lines, row.lines(style, first, strings.Repeat(" ", len(first)))...)
	}
	return strings.Join(lines, "\n")
}

// compactInterruptedUndoWarning returns the D5 interrupted-undo warning block
// shown beneath the compact startup header when an interrupted undo exists
// (either from an eager lease or a read-only lazy snapshot peek), or "" when
// none is pending. There is no trailing newline.
func compactInterruptedUndoWarning(style consoleStyle, sess *replSession) string {
	var msg string
	switch {
	case sess.undoPending > 0:
		msg = "an interrupted undo exists (" + strconv.Itoa(sess.undoPending) + " checkpoint(s)); /undo resumes it"
	case sess.undoPending < 0:
		msg = "an interrupted undo may exist; /undo resumes it"
	case sess.checkpoints.undoing > 0:
		msg = "an interrupted undo exists (" + strconv.Itoa(sess.checkpoints.undoing) + " checkpoint(s)); /undo resumes it"
	default:
		return ""
	}
	lines := wrapParts([]textPart{plain(msg)}, style.width, "warning: ", "         ")
	if len(lines) > 0 && strings.HasPrefix(lines[0], "warning:") {
		lines[0] = style.paint(sgrYellowBold, "warning:") + lines[0][len("warning:"):]
	}
	return strings.Join(lines, "\n")
}

// transition prints the startup view once, at the mode's switch from setup to
// work. An interactive TTY REPL without -v gets the compact <=3-line header
// followed by any critical disclosures (interrupted-undo warning, unapproved
// project-context review, needs attention) and a separator before the prompt.
// Verbose (-v) and piped REPL runs get the full multi-row golem section, the
// -v details, needs attention, the /status hint, then a separator before the
// prompt; a headless run gets the commands disclosure and notes, the -v
// details, then needs attention. rf names the repairs. It marks itself printed
// first and writes best-effort: a failed write changes nothing else. It stores
// stderr's style on sess for the late-mount commands notice.
func (v *startupView) transition(stderr *os.File, spacer *blockSpacer, sess *replSession, f flags, rf repairFacts) {
	if v.printed {
		return
	}
	v.printed = true
	style := styleFor(stderr, f.noColor)
	sess.noticeStyle = style
	attention := v.attentionBlock(style, rf, f)
	if isREPLMode(f) {
		if sess.stdinTerminal && !f.verbose {
			_ = spacer.writeBlock(stderr, renderCompactHeader(style, sess, v, sess.stdinTerminal)+"\n")
			if undoWarn := compactInterruptedUndoWarning(style, sess); undoWarn != "" {
				_ = spacer.writeBlock(stderr, undoWarn+"\n")
			}
			if v.deferredPublished {
				showPublishedProjectContext(stderr, sess, nil, spacer)
			} else if d := v.deferredProject; d != nil && sess.projectContext != nil {
				wrote := showProjectContext(stderr, *sess.projectContext, d.loadErr, false, spacer)
				sess.projectContext.noteShown(wrote)
				if d.mismatchLine != "" {
					if wrote || d.loadErr != nil {
						_, _ = fmt.Fprintln(stderr, d.mismatchLine)
					} else {
						_ = spacer.writeBlock(stderr, d.mismatchLine+"\n")
					}
				}
			}
			if attention != "" {
				_ = spacer.writeBlock(stderr, attention+"\n")
			}
			spacer.separate(stderr)
			return
		}
		_ = spacer.writeBlock(stderr, renderGolemSection(style, golemRows(sess, v, sess.stdinTerminal))+"\n")
		if f.verbose {
			_ = spacer.writeBlock(stderr, renderDetails(style, v.details(sess, f), v.chainLines(sess))+"\n")
		}
		if attention != "" {
			_ = spacer.writeBlock(stderr, attention+"\n")
		}
		_ = spacer.writeBlock(stderr, renderHint(style)+"\n")
		spacer.separate(stderr)
		return
	}
	var lines []string
	if ep := sess.runtime.EffectivePermissions(); !agentflowMode(f) {
		if cmd, ver := commandsCan(ep); cmd || ver {
			lines = append(lines, commandsLine(ep, false, style))
		}
	}
	for _, n := range liveNotes(sess, v, true) {
		lines = append(lines, "note: "+n)
	}
	if len(lines) > 0 {
		_ = spacer.writeBlock(stderr, strings.Join(lines, "\n")+"\n")
	}
	if f.verbose {
		details := append([]string{"workspace: " + displayField(sess.root)}, v.details(sess, f)...)
		_ = spacer.writeBlock(stderr, renderDetails(style, details, v.chainLines(sess))+"\n")
	}
	if attention != "" {
		_ = spacer.writeBlock(stderr, attention+"\n")
	}
}
