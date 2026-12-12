// Package workbenchfmt formats untrusted identifiers for Workbench projections and exports.
package workbenchfmt

import (
	"crypto/sha256"
	"encoding/hex"
	"strings"
)

// Model replaces filesystem paths with stable aliases across all Workbench tabs.
// Backend names may use another OS's path syntax. Ordinary namespaced model IDs stay intact.
func Model(name string) string {
	s := strings.ReplaceAll(name, "\\", "/")
	drive := len(s) >= 3 && s[1] == ':' && s[2] == '/' &&
		(s[0] >= 'A' && s[0] <= 'Z' || s[0] >= 'a' && s[0] <= 'z')
	scheme, _, hasScheme := strings.Cut(s, ":")
	fileURI := hasScheme && strings.EqualFold(scheme, "file")
	if !drive && !strings.HasPrefix(s, "/") && !fileURI {
		return name
	}
	sum := sha256.Sum256([]byte(name))
	return "local-file-" + hex.EncodeToString(sum[:8])
}

// Selector redacts a model name both alone and qualified with its provider.
func Selector(id string) string {
	if safe := Model(id); safe != id {
		return safe
	}
	provider, name, found := strings.Cut(id, "/")
	if !found {
		return id
	}
	return provider + "/" + Model(name)
}

// Line keeps a dynamic value on one Markdown line.
func Line(s string) string {
	s = strings.ReplaceAll(s, "\r\n", "\n")
	s = strings.ReplaceAll(s, "\r", " ")
	return strings.ReplaceAll(s, "\n", " ")
}

// Cell prevents a value from splitting a Markdown table row.
func Cell(s string) string {
	s = strings.ReplaceAll(Line(s), "\\", "\\\\")
	return strings.ReplaceAll(s, "|", "\\|")
}

// Code returns an inline code span with a delimiter longer than any contained run of backticks.
func Code(s string) string {
	s = Line(s)
	longest, run := 0, 0
	for _, c := range s {
		if c == '`' {
			run++
			longest = max(longest, run)
		} else {
			run = 0
		}
	}
	delim := strings.Repeat("`", longest+1)
	if strings.HasPrefix(s, "`") || strings.HasSuffix(s, "`") ||
		(strings.HasPrefix(s, " ") && strings.HasSuffix(s, " ") && strings.TrimSpace(s) != "") {
		s = " " + s + " "
	}
	return delim + s + delim
}
