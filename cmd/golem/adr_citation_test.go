package main

import (
	"bytes"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

var (
	// adrNumber matches a four-digit citation. AgentFlow fixtures use short
	// made-up references, which are not citations of this repository's records.
	adrNumber = regexp.MustCompile("\\bADRs?[ -]`?([0-9]{4})\\b")
	adrLink   = regexp.MustCompile(`\badr/([0-9]{4}-[A-Za-z0-9-]+\.md)`)
)

// TestADRCitationsResolve fails when Go source or Markdown cites an
// architecture decision record that docs/adr does not hold, which leaves a
// reader with a number and nowhere to look it up. It walks the tree rather than
// asking Git, because the local gate tests an export without a .git directory.
func TestADRCitationsResolve(t *testing.T) {
	t.Parallel()
	root := filepath.Join("..", "..")
	records, err := os.ReadDir(filepath.Join(root, "docs", "adr"))
	if err != nil {
		t.Fatal(err)
	}
	files, numbers := map[string]bool{}, map[string]string{}
	for _, record := range records {
		name := record.Name()
		files[name] = true
		number, _, ok := strings.Cut(name, "-")
		if !ok {
			continue
		}
		if other := numbers[number]; other != "" {
			t.Errorf("docs/adr/%s and docs/adr/%s share a number", other, name)
		}
		numbers[number] = name
	}

	cited, linked := 0, 0
	err = filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		rel = filepath.ToSlash(rel)
		if entry.IsDir() {
			// Hidden directories hold tools' own state and other worktrees, and
			// docs/superpowers holds private notes that are never committed.
			if rel != "." && strings.HasPrefix(entry.Name(), ".") || rel == "docs/superpowers" {
				return filepath.SkipDir
			}
			return nil
		}
		if ext := filepath.Ext(path); !entry.Type().IsRegular() || ext != ".go" && ext != ".md" {
			return nil
		}
		body, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		// Both patterns require a literal prefix. Avoid splitting and
		// running two regexps per line in files with neither prefix.
		if !bytes.Contains(body, []byte("ADR")) && !bytes.Contains(body, []byte("adr/")) {
			return nil
		}
		for i, line := range strings.Split(string(body), "\n") {
			for _, match := range adrNumber.FindAllStringSubmatch(line, -1) {
				cited++
				if numbers[match[1]] == "" {
					t.Errorf("%s:%d cites %s, but docs/adr has no such record", rel, i+1, match[0])
				}
			}
			for _, match := range adrLink.FindAllStringSubmatch(line, -1) {
				linked++
				if !files[match[1]] {
					t.Errorf("%s:%d links to %s, but docs/adr has no such file", rel, i+1, match[0])
				}
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if cited == 0 || linked == 0 {
		t.Fatalf("found %d citations and %d links, so the check proved nothing", cited, linked)
	}
}
