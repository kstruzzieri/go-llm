package main

import (
	"strconv"
	"strings"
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

// partsText is parts' text, joined as drawn on one line.
func partsText(parts []textPart) string {
	var b strings.Builder
	for _, p := range parts {
		b.WriteString(p.s)
	}
	return b.String()
}

// wrapParts fills lines greedily to width columns, breaking only at spaces
// outside keep parts. first prefixes line 1; cont is the space indentation
// for later lines. Indentation shrinks when a token needs those columns.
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
