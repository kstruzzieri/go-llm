package main

import (
	"io"
	"os"
	"strconv"
	"strings"
	"unicode"
)

// SGR parameters used by the console renderers.
const (
	sgrDim        = "2"
	sgrBold       = "1"
	sgrCyan       = "36"
	sgrYellow     = "33"
	sgrYellowBold = "1;33"
	sgrGreen      = "32"
	sgrTeal       = "38;5;38"
)

// consoleStyle is how startup console output is drawn: color on or off and
// the line width to fill.
type consoleStyle struct {
	color bool
	width int
}

// styleFor returns the style for w: color and the terminal width when w is a
// terminal file, plain at 80 columns otherwise.
func styleFor(w io.Writer, noColor bool) consoleStyle {
	f, ok := w.(*os.File)
	if !ok {
		return consoleStyle{false, 80}
	}
	return styleForOps(consoleTermOps{}, f, noColor)
}

// responseStyle is styleFor for a command response: on a writer that is not
// a terminal, no color and width 0, so each logical line stays whole for grep
// and logs.
func responseStyle(w io.Writer, noColor bool) consoleStyle {
	if f, ok := w.(*os.File); ok && (consoleTermOps{}).IsTerminal(int(f.Fd())) {
		return styleFor(w, noColor)
	}
	return consoleStyle{false, 0}
}

// consoleTermOps adds output styling to the terminal operations used by the renderer.
type consoleTermOps struct{ realTermOps }

type consoleOps interface {
	IsTerminal(int) bool
	GetSize(int) (int, int, error)
	supportsANSI(int) bool
}

// styleForOps is styleFor with the terminal seam injected. A size error or a
// non-positive width gives 80; otherwise the width is clamped to at least 40.
func styleForOps(ops consoleOps, f *os.File, noColor bool) consoleStyle {
	fd := int(f.Fd())
	if !ops.IsTerminal(fd) {
		return consoleStyle{false, 80}
	}
	width, _, err := ops.GetSize(fd)
	if err != nil || width < 1 {
		width = 80
	}
	return consoleStyle{colorPermitted(noColor) && ops.supportsANSI(fd), max(40, width)}
}

// rawTermWidth is f's terminal width with no clamp, or 80 when f is not a
// terminal, the size cannot be read, or the width is under 1.
func rawTermWidth(ops consoleOps, f *os.File) int {
	fd := int(f.Fd())
	if !ops.IsTerminal(fd) {
		return 80
	}
	if w, _, err := ops.GetSize(fd); err == nil && w >= 1 {
		return w
	}
	return 80
}

// paint wraps text in the SGR sequence when color is on.
func (s consoleStyle) paint(sgr, text string) string {
	if !s.color {
		return text
	}
	return "\x1b[" + sgr + "m" + text + "\x1b[0m"
}

// rule draws a section rule: a bold title, an optional dim subtitle, and dashes
// to the line width (at least three). A subtitle that would leave fewer than
// three dashes within the width moves to its own dim line under a title-only
// rule, so the rule does not wrap and a narrow terminal still shows it (it is
// what tells golem index from golem source); a subtitle wider than the width
// on its own is dropped. There is no trailing newline.
// ponytail: each box-drawing dash counts as one column; ambiguous-width
// terminals (CJK) can wrap it.
func (s consoleStyle) rule(title, subtitle string) string {
	const dashes = "\u2500\u2500 "
	cols := func(t string) int { return displayCols(strings.ReplaceAll(t, "\u2500", "-")) }
	head, tail, below := dashes+title+" ", "", ""
	switch {
	case subtitle == "":
	case cols(head+dashes+subtitle+" ")+3 <= s.width:
		tail = dashes + subtitle + " "
	case displayCols(subtitle) <= s.width:
		below = "\n" + s.paint(sgrDim, subtitle)
	}
	fill := strings.Repeat("\u2500", max(3, s.width-cols(head+tail)))
	return s.paint(sgrDim, dashes) + s.paint(sgrBold, title) + " " + s.paint(sgrDim, tail+fill) + below
}

// wrapList joins items with ", " under firstPrefix, breaking only between
// items and continuing under contPrefix. An item too long for a line stands
// alone, whole.
func wrapList(items []string, firstPrefix, contPrefix string, width int) []string {
	var lines []string
	cur := firstPrefix
	empty := true
	for i, it := range items {
		piece := it
		if i < len(items)-1 {
			piece += ","
		}
		if !empty && displayCols(cur)+1+displayCols(piece) > width {
			lines = append(lines, cur)
			cur, empty = contPrefix, true
		}
		if !empty {
			cur += " "
		}
		cur += piece
		empty = false
	}
	return append(lines, cur)
}

// wrapWords breaks text at spaces into lines of at most width columns, never
// inside a word; every line starts at column 0, and a word wider than width
// stands alone, whole. Runs of whitespace collapse to one space.
func wrapWords(text string, width int) []string {
	var lines []string
	cur := ""
	for _, w := range strings.Fields(text) {
		if cur != "" && displayCols(cur)+1+displayCols(w) > width {
			lines = append(lines, cur)
			cur = ""
		}
		if cur != "" {
			cur += " "
		}
		cur += w
	}
	return append(lines, cur)
}

// escapeNonGraphic turns invalid UTF-8 into U+FFFD and visibly escapes every
// non-graphic rune (C0, DEL, C1, bidi and format controls, tab, LF) with
// strconv.QuoteToGraphic's convention.
func escapeNonGraphic(s string) string {
	s = strings.ToValidUTF8(s, "\ufffd")
	var b strings.Builder
	for _, r := range s {
		if unicode.IsGraphic(r) {
			b.WriteRune(r)
			continue
		}
		q := strconv.QuoteToGraphic(string(r))
		b.WriteString(q[1 : len(q)-1])
	}
	return b.String()
}

// displayField is the one cleaner for untrusted text shown on the console:
// combining-mark floods are quoted, then non-graphic runes are escaped.
func displayField(s string) string {
	return escapeNonGraphic(quoteMarkFloods(s))
}

// quotedField is the one quoted form of an untrusted name on the console:
// its quotes and backslashes escaped, so it cannot close its own quotes or
// pass for an escape, then displayField, between double quotes. Never %q of a
// name: %q passes a mark flood, and %q of cleaned text escapes its escapes a
// second time.
func quotedField(s string) string {
	return `"` + displayField(quoteEscaper.Replace(s)) + `"`
}

var quoteEscaper = strings.NewReplacer(`\`, `\\`, `"`, `\"`)
