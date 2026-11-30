package main

import (
	"os"
	"slices"
	"strconv"
	"strings"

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
// producer. consequence may be empty (an information entry); detail is safe
// detail shown only when verbose.
type attentionEntry struct {
	headline    []textPart
	reason      string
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
		first, ind, num := lead, base, ""
		switch {
		case numbered:
			num = strconv.Itoa(i + 1)
			first = base + num + "  "
			ind = base + strings.Repeat(" ", len(num)+2)
		case alwaysSummary:
			first = base
		}
		hl := wrapParts(e.headline, style.width, first, ind)
		if num != "" { // paint the number after wrapping, so colour never counts as width
			hl[0] = base + style.paint(sgrYellowBold, num) + hl[0][len(base)+len(num):]
		}
		out = append(out, hl...)
		if e.reason != "" {
			out = append(out, wrapParts([]textPart{plain(e.reason)}, style.width, ind, ind)...)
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
	}
	return strings.Join(out, "\n")
}

// startupView holds what startup decided for the golem section and the -v
// details. Startup records it as it goes; transition prints it once.
type startupView struct {
	// fixedDetails are -v lines that cannot change after startup, in today's
	// text with their untrusted fields cleaned.
	fixedDetails []string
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
	}
	return strings.Join(out, "\n")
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
	native := true
	switch agenttools.SandboxRuntime(ep.Command.Runtime) {
	case agenttools.SandboxRuntimeSeatbelt:
		text = "seatbelt sandbox · network " + ep.Command.Network
	case agenttools.SandboxRuntimeBwrap:
		text = "bwrap sandbox · network allowed"
		if ep.Command.Network == "ip-denied" {
			text = "bwrap sandbox · IP network denied (Unix sockets allowed)"
		}
	default:
		native, emphasize = false, true
		text = "not sandboxed: commands run with your files and network"
	}
	if !cmd {
		text = "post-write verifier only · " + text
	}
	if ep.StrictApproval && native && ep.Command.Network == "allowed" {
		text += " · strict approval denies network once exposed"
	}
	return text, emphasize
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
	// summarizeNoticeInputs' rule, against the current chain head.
	if chain := sess.selection.chain; sess.summarizeModel != "" && len(chain) > 0 && chain[0] == sess.summarizeModel && sess.summarizePriced {
		notes = append(notes, []textPart{plain("summarize uses the same model as chat ("), keep(displayField(sess.summarizeModel)),
			plain("); set defaults.summarize to a cheaper model to lower compression cost")})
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
	if s := sess.projectContext; includeEmptyProjectContext && s != nil && !s.disabled && !s.unavailable && len(s.docs) == 0 {
		out = append(out, "project context: no documents")
	}
	if g := sess.gitSnapshot; g.Absence == gitContextPresent && g.Block != "" {
		out = append(out, "git context: "+gitContextNotice(g.State))
	}
	return out
}

// renderDetails draws the -v details: the rule, each line unwrapped, then the
// chain lines. There is no trailing newline.
// ponytail: chain is nil until Task 3 renders the model chain.
func renderDetails(style consoleStyle, lines []string, chain []string) string {
	return strings.Join(slices.Concat([]string{style.rule("details", "")}, lines, chain), "\n")
}

// details is every -v detail line of this run, in order: fixed, live, then
// start details, then the permissions line outside AgentFlow modes.
func (v *startupView) details(sess *replSession, f flags) []string {
	d := slices.Concat(v.fixedDetails, liveDetails(sess, true), v.startDetails)
	if !agentflowMode(f) {
		d = append(d, renderPermissions(sess.runtime.EffectivePermissions()))
	}
	return d
}

// transition prints the startup view once, at the mode's switch from setup to
// work. The REPL gets the golem section, the -v details, then a separator
// before the prompt; a headless run gets the commands disclosure and notes,
// then the -v details. It marks itself printed first and writes best-effort:
// a failed write changes nothing else.
func (v *startupView) transition(stderr *os.File, spacer *blockSpacer, sess *replSession, f flags) {
	if v.printed {
		return
	}
	v.printed = true
	style := styleFor(stderr, f.noColor)
	if isREPLMode(f) {
		_ = spacer.writeBlock(stderr, renderGolemSection(style, golemRows(sess, v, sess.stdinTerminal))+"\n")
		if f.verbose {
			_ = spacer.writeBlock(stderr, renderDetails(style, v.details(sess, f), nil)+"\n")
		}
		spacer.separate(stderr)
		return
	}
	var lines []string
	if ep := sess.runtime.EffectivePermissions(); !agentflowMode(f) {
		if cmd, ver := commandsCan(ep); cmd || ver {
			text, emph := commandsRow(ep, false)
			if emph {
				text = style.paint(sgrYellowBold, text)
			}
			lines = append(lines, "commands: "+text)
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
		_ = spacer.writeBlock(stderr, renderDetails(style, details, nil)+"\n")
	}
}
