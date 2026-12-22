package hostgit

import (
	"bytes"
	"fmt"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/kstruzzieri/go-llm/agent/interceptor"
	"github.com/kstruzzieri/go-llm/internal/secretscan"
)

// DefaultWithheldDiffLine replaces any unified diff section whose headers name
// a credential path.
const DefaultWithheldDiffLine = "[withheld: diff for credential path]"

// DropDanglingTail removes what a producer cap left half-read at the end of s:
// the final incomplete line and any PEM BEGIN block whose matching
// `-----END <LABEL>-----` line was never read, so partial secrets cannot evade
// scanning.
func DropDanglingTail(s string) string {
	s = s[:strings.LastIndexByte(s, '\n')+1]
	return dropUnclosedPEMBlocks(s)
}

func dropUnclosedPEMBlocks(s string) string {
	searchEnd := len(s)
	for {
		begin := strings.LastIndex(s[:searchEnd], "-----BEGIN ")
		if begin < 0 {
			return s
		}
		lineEnd := strings.IndexByte(s[begin:], '\n')
		var headerLine string
		if lineEnd < 0 {
			headerLine = s[begin:]
		} else {
			headerLine = s[begin : begin+lineEnd]
		}
		headerLine = strings.TrimRight(headerLine, "\r")
		rest := strings.TrimPrefix(headerLine, "-----BEGIN ")
		label, ok := strings.CutSuffix(rest, "-----")
		if ok && label != "" && lineEnd >= 0 {
			endMarker := "-----END " + label + "-----"
			if strings.Contains(s[begin+lineEnd:], endMarker) {
				searchEnd = begin
				continue
			}
		}
		s = s[:strings.LastIndexByte(s[:begin], '\n')+1]
		searchEnd = len(s)
	}
}

// StripCredentialDiffSections removes the patch content of any unified diff
// section whose header names a credential path (matching
// interceptor.IsCredentialPath), replacing that section with withheldLine.
func StripCredentialDiffSections(diff, withheldLine string) string {
	if diff == "" {
		return diff
	}
	if withheldLine == "" {
		withheldLine = DefaultWithheldDiffLine
	}
	lines := strings.SplitAfter(diff, "\n")
	var out strings.Builder
	var section []string

	flush := func() {
		if len(section) == 0 {
			return
		}
		if diffSectionTouchesCredentialPath(section) {
			out.WriteString(withheldLine + "\n")
		} else {
			for _, l := range section {
				out.WriteString(l)
			}
		}
		section = section[:0]
	}

	for _, line := range lines {
		if strings.HasPrefix(line, "diff --git ") || strings.HasPrefix(line, "diff -") {
			flush()
		}
		section = append(section, line)
	}
	flush()
	return out.String()
}

func diffSectionTouchesCredentialPath(lines []string) bool {
	for _, line := range lines {
		trimmed := strings.TrimRight(line, "\r\n")
		switch {
		case strings.HasPrefix(trimmed, "diff --git "):
			if anyDiffPathCredential(strings.TrimPrefix(trimmed, "diff --git ")) {
				return true
			}
		case strings.HasPrefix(trimmed, "diff -"):
			if anyDiffPathCredential(trimmed[len("diff -"):]) {
				return true
			}
		case strings.HasPrefix(trimmed, "--- "):
			if isDiffHeaderPathCredential(strings.TrimPrefix(trimmed, "--- ")) {
				return true
			}
		case strings.HasPrefix(trimmed, "+++ "):
			if isDiffHeaderPathCredential(strings.TrimPrefix(trimmed, "+++ ")) {
				return true
			}
		case strings.HasPrefix(trimmed, "rename from "):
			if isDiffHeaderPathCredential(strings.TrimPrefix(trimmed, "rename from ")) {
				return true
			}
		case strings.HasPrefix(trimmed, "rename to "):
			if isDiffHeaderPathCredential(strings.TrimPrefix(trimmed, "rename to ")) {
				return true
			}
		case strings.HasPrefix(trimmed, "copy from "):
			if isDiffHeaderPathCredential(strings.TrimPrefix(trimmed, "copy from ")) {
				return true
			}
		case strings.HasPrefix(trimmed, "copy to "):
			if isDiffHeaderPathCredential(strings.TrimPrefix(trimmed, "copy to ")) {
				return true
			}
		}
	}
	return false
}

func anyDiffPathCredential(rest string) bool {
	b := []byte(rest)
	for len(b) > 0 {
		b = bytes.TrimLeft(b, " \t")
		if len(b) == 0 {
			break
		}
		if b[0] == '"' {
			if p, n, ok := UnquoteGitPath(b); ok {
				if isDiffPathCandidateCredential(p) {
					return true
				}
				b = b[n:]
				continue
			}
		}
		end := bytes.IndexAny(b, " \t")
		if end < 0 {
			end = len(b)
		}
		token := string(b[:end])
		if isDiffPathCandidateCredential(token) {
			return true
		}
		b = b[end:]
	}
	return false
}

func isDiffHeaderPathCredential(rest string) bool {
	rest = strings.TrimSpace(rest)
	if rest == "" || rest == "/dev/null" {
		return false
	}
	if tab := strings.IndexByte(rest, '\t'); tab >= 0 {
		rest = rest[:tab]
	}
	if strings.HasPrefix(rest, "\"") {
		if p, _, ok := UnquoteGitPath([]byte(rest)); ok {
			return isDiffPathCandidateCredential(p)
		}
	}
	return isDiffPathCandidateCredential(rest)
}

func isDiffPathCandidateCredential(p string) bool {
	p = strings.Trim(p, `"`)
	if p == "" || p == "/dev/null" {
		return false
	}
	if interceptor.IsCredentialPath(p) {
		return true
	}
	// Git diff prefixes paths with a/ or b/ (or i/, w/, c/, o/).
	if len(p) > 2 && p[1] == '/' {
		if interceptor.IsCredentialPath(p[2:]) {
			return true
		}
	}
	return false
}

// UnquoteGitPath decodes a C-style quoted Git path starting at s[0] == '"'.
// It returns the decoded path, bytes consumed, and whether parsing succeeded.
func UnquoteGitPath(s []byte) (string, int, bool) {
	if len(s) == 0 || s[0] != '"' {
		return "", 0, false
	}
	var out []byte
	for i := 1; i < len(s); i++ {
		switch c := s[i]; {
		case c == '"':
			return string(out), i + 1, true
		case c != '\\':
			out = append(out, c)
		default:
			i++
			if i >= len(s) {
				return "", 0, false
			}
			switch e := s[i]; e {
			case 'a':
				out = append(out, '\a')
			case 'b':
				out = append(out, '\b')
			case 'f':
				out = append(out, '\f')
			case 'n':
				out = append(out, '\n')
			case 'r':
				out = append(out, '\r')
			case 't':
				out = append(out, '\t')
			case 'v':
				out = append(out, '\v')
			case '"', '\\':
				out = append(out, e)
			default:
				if e < '0' || e > '3' || i+2 >= len(s) ||
					s[i+1] < '0' || s[i+1] > '7' || s[i+2] < '0' || s[i+2] > '7' {
					return "", 0, false
				}
				v, err := strconv.ParseUint(string(s[i:i+3]), 8, 8)
				if err != nil {
					return "", 0, false
				}
				out = append(out, byte(v))
				i += 2
			}
		}
	}
	return "", 0, false
}

// FilterCredentialStatusLines removes any `git status --porcelain=v1` entry
// naming a credential path (matching interceptor.IsCredentialPath) while
// preserving the `## ` branch header and non-credential entries.
func FilterCredentialStatusLines(status string) (string, int) {
	if status == "" {
		return "", 0
	}
	lines := strings.SplitAfter(status, "\n")
	var out strings.Builder
	withheld := 0
	for _, rawLine := range lines {
		trimmed := strings.TrimRight(rawLine, "\r\n")
		if trimmed == "" || strings.HasPrefix(trimmed, "## ") {
			out.WriteString(rawLine)
			continue
		}
		if len(trimmed) < 4 {
			out.WriteString(rawLine)
			continue
		}
		pathPart := trimmed[3:]
		if statusPathIsCredential(pathPart) {
			withheld++
			continue
		}
		out.WriteString(rawLine)
	}
	return out.String(), withheld
}

func statusPathIsCredential(pathPart string) bool {
	check := func(s string) bool {
		s = strings.TrimSpace(s)
		if s == "" {
			return false
		}
		if strings.HasPrefix(s, `"`) {
			if unquoted, _, ok := UnquoteGitPath([]byte(s)); ok {
				s = unquoted
			} else {
				s = strings.Trim(s, `"`)
			}
		}
		s = strings.TrimSuffix(s, "/")
		return interceptor.IsCredentialPath(s)
	}
	if check(pathPart) {
		return true
	}
	if left, right, ok := strings.Cut(pathPart, " -> "); ok {
		if check(left) || check(right) {
			return true
		}
	}
	return false
}

// FilterCredentialStatLines removes any `git diff --stat` / `git show --stat`
// line whose path matches interceptor.IsCredentialPath.
func FilterCredentialStatLines(stat string) (string, int) {
	if stat == "" {
		return "", 0
	}
	lines := strings.SplitAfter(stat, "\n")
	var out strings.Builder
	withheld := 0
	for _, rawLine := range lines {
		trimmed := strings.TrimRight(rawLine, "\r\n")
		sep := strings.LastIndex(trimmed, " | ")
		if sep < 0 {
			out.WriteString(rawLine)
			continue
		}
		if statPathIsCredential(strings.TrimSpace(trimmed[:sep])) {
			withheld++
			continue
		}
		out.WriteString(rawLine)
	}
	return out.String(), withheld
}

func statPathIsCredential(raw string) bool {
	check := func(p string) bool {
		p = strings.TrimSpace(p)
		if p == "" {
			return false
		}
		if strings.HasPrefix(p, `"`) {
			if unquoted, _, ok := UnquoteGitPath([]byte(p)); ok {
				p = unquoted
			} else {
				p = strings.Trim(p, `"`)
			}
		}
		if interceptor.IsCredentialPath(p) {
			return true
		}
		// git --stat may elide leading directory components as ".../path".
		if trimmed, ok := strings.CutPrefix(p, ".../"); ok {
			if interceptor.IsCredentialPath(trimmed) {
				return true
			}
		}
		return false
	}
	if check(raw) {
		return true
	}
	// Handle rename expressions: "old => new" and "dir/{old => new}/tail".
	if open := strings.IndexByte(raw, '{'); open >= 0 {
		if closeIdx := strings.IndexByte(raw[open:], '}'); closeIdx > 0 {
			prefix := raw[:open]
			inner := raw[open+1 : open+closeIdx]
			suffix := raw[open+closeIdx+1:]
			if oldPart, newPart, ok := strings.Cut(inner, " => "); ok {
				if check(prefix+strings.TrimSpace(oldPart)+suffix) || check(prefix+strings.TrimSpace(newPart)+suffix) {
					return true
				}
			}
		}
	}
	if oldPart, newPart, ok := strings.Cut(raw, " => "); ok {
		if check(oldPart) || check(newPart) {
			return true
		}
	}
	return false
}

// TruncateUTF8 returns the longest prefix of s of at most maxBytes that ends on
// a valid UTF-8 rune boundary.
func TruncateUTF8(s string, maxBytes int) string {
	if maxBytes <= 0 {
		return ""
	}
	if len(s) <= maxBytes {
		return s
	}
	cut := maxBytes
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut]
}

// ScreenAndBound screens raw Git output with internal/secretscan and enforces a
// strict maxBytes output ceiling with explicit truncation disclosure. When
// producerTruncated is true, any partial trailing line or unclosed PEM block is
// dropped before scanning so truncated secrets cannot slip through.
func ScreenAndBound(raw string, producerTruncated bool, maxBytes int, isDiff bool) (content string, truncated bool, redactedSpans int) {
	if producerTruncated {
		raw = DropDanglingTail(raw)
	}
	screen := func(s string) (string, int) {
		if isDiff {
			return secretscan.RedactDiff(s)
		}
		findings := secretscan.Scan(s)
		if len(findings) == 0 {
			return s, 0
		}
		return secretscan.Redact(s, findings), len(findings)
	}

	screened, spans := screen(raw)
	if !producerTruncated && len(screened) <= maxBytes {
		return screened, false, spans
	}

	marker := fmt.Sprintf("\n[truncated at %d bytes]", maxBytes)
	if producerTruncated && len(screened) <= maxBytes-len("\n[truncated: output exceeded read limit]") {
		marker = "\n[truncated: output exceeded read limit]"
	}
	if maxBytes <= len(marker) {
		return TruncateUTF8(screened, maxBytes), true, spans
	}
	bodyBudget := maxBytes - len(marker)
	body := screened
	if len(body) > bodyBudget {
		body = TruncateUTF8(body, bodyBudget)
		// Drop any unclosed PEM block introduced by our own cut and re-screen
		// in case cutting altered a token boundary.
		body = dropUnclosedPEMBlocks(body)
		var extra int
		body, extra = screen(body)
		spans += extra
		if len(body) > bodyBudget {
			body = TruncateUTF8(body, bodyBudget)
		}
	}
	body = strings.TrimRight(body, "\n")
	return body + marker, true, spans
}
