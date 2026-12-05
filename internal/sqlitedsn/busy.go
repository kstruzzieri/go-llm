package sqlitedsn

import (
	"regexp"
	"strings"
)

// busyForms names the forms the busy_timeout rule accepts; every refusal
// ends with it.
const busyForms = "accepted: busy_timeout (a read), busy_timeout = N or busy_timeout(N), " +
	"where N is an optional + or - and ASCII digits, with only space, tab, LF, FF or CR " +
	"between tokens and nothing after a setter; no schema, quotes, comments or other SQL"

// busyGrammar is go-llm's own grammar for an accepted busy_timeout form
// (#891, spec §7), matched against the ASCII-lowercased value: a read, or a
// setter when group 1 matches. Whitespace is space, tab, LF, FF or CR only:
// SQLite refuses a vertical tab that starts a run of whitespace, and no
// Unicode space is whitespace to SQLite at all.
var busyGrammar = regexp.MustCompile(`^[ \t\n\f\r]*busy_timeout[ \t\n\f\r]*` +
	`(=[ \t\n\f\r]*[+-]?[0-9]+|\([ \t\n\f\r]*[+-]?[0-9]+[ \t\n\f\r]*\))?$`)

// classifyBusyPragmas applies the busy_timeout rule to every _pragma field
// under ReadWrite (#891, spec §7) and returns how many set busy_timeout. A
// value the rule applies to (mentions or prioritized) must be an accepted
// read or setter; anything else is refused, and so is more than one setter,
// since modernc runs two timeout pragmas in no defined order. Every value is
// checked, also after a setter is found. Errors carry no package prefix.
func classifyBusyPragmas(fields []queryField) (setters int, err error) {
	var set []string
	for _, f := range fields {
		if f.key != "_pragma" || !mentions(f.value) && !prioritized(f.value) {
			continue
		}
		m := busyGrammar.FindStringSubmatch(asciiLower(f.value))
		if m == nil {
			return 0, refuse(reasonBusyForm, "query field %q is not an accepted busy_timeout form (%s)", f.raw, busyForms)
		}
		if m[1] != "" {
			set = append(set, f.raw)
		}
	}
	if len(set) > 1 {
		return 0, refuse(reasonBusyRepeat, "more than one _pragma sets busy_timeout (%q), and modernc runs them in no defined order; give one (%s)", set, busyForms)
	}
	return len(set), nil
}

// mentions is SQLite's view (spec §7): v contains busy_timeout in any ASCII
// case, as SQLite compares pragma names.
func mentions(v string) bool {
	return strings.Contains(asciiLower(v), "busy_timeout")
}

// prioritized is modernc's view (spec §7, sqlite.go:146): values for which it
// holds run before every other _pragma. It is Unicode-aware, so it is not
// covered by mentions: BUSY_TİMEOUT lowercases to busy_timeout in Go, while
// SQLite reads an unknown pragma.
func prioritized(v string) bool {
	return strings.HasPrefix(strings.TrimSpace(strings.ToLower(v)), "busy_timeout")
}

// asciiLower lowercases A-Z only, keeping every other byte, so byte offsets
// and non-ASCII bytes are unchanged.
func asciiLower(s string) string {
	b := []byte(s)
	for i, c := range b {
		if 'A' <= c && c <= 'Z' {
			b[i] = c + 'a' - 'A'
		}
	}
	return string(b)
}
