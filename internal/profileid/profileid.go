// Package profileid provides shared syntax validation for Model Profile IDs
// ("curated/<slug>" or "user/<slug>") so config and profiles agree without an
// import cycle.
package profileid

import (
	"regexp"
	"strings"
	"unicode/utf8"
)

var slugRe = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,63}$`)

// Parse validates s as a Model Profile ID ("curated/<slug>" or "user/<slug>")
// and returns its namespace, slug, and whether it is valid.
func Parse(s string) (namespace, slug string, ok bool) {
	ns, sl, hasSlash := strings.Cut(s, "/")
	if !hasSlash || (ns != "curated" && ns != "user") || !slugRe.MatchString(sl) {
		return "", "", false
	}
	return ns, sl, true
}

// Valid reports whether s has valid Model Profile ID syntax.
func Valid(s string) bool {
	_, _, ok := Parse(s)
	return ok
}

// TruncateForError bounds an offending ID for error text to at most 80 bytes
// on a UTF-8 rune boundary, appending "…" when truncated.
func TruncateForError(s string) string {
	if len(s) <= 80 {
		return s
	}
	cut := 80
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut] + "…"
}
