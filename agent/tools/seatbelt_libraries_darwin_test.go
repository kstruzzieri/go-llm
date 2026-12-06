//go:build darwin

package tools

// Coverage for the Seatbelt linked-library allowance (#923).

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
)

// recordSeatbeltWalk swaps the walk's filesystem seam for one that appends
// each lookup to *log, restoring the seam when the test ends. Tests that call
// it must not run in parallel with any other walk.
func recordSeatbeltWalk(t *testing.T, log *[]string) {
	t.Helper()
	lstat, readlink := seatbeltLstat, seatbeltReadlink
	t.Cleanup(func() { seatbeltLstat, seatbeltReadlink = lstat, readlink })
	seatbeltLstat = func(p string) (os.FileInfo, error) {
		*log = append(*log, "lstat "+p)
		return os.Lstat(p)
	}
	seatbeltReadlink = func(p string) (string, error) {
		*log = append(*log, "readlink "+p)
		return os.Readlink(p)
	}
}

// TestSeatbeltWalkLinks pins the shared symlink walk: links come back at
// canonical-parent spelling with their targets, ".." climbs from what the
// links before it resolved to (never lexically), a non-directory refuses any
// further component, and every node reaches allow after its Lstat and before
// the walk reads it, descends into it or climbs past it, so a refusal
// directly follows the refused node's own Lstat, ends the walk and is never
// mistaken for "not found".
func TestSeatbeltWalkLinks(t *testing.T) {
	p := canonTempDirT(t)
	in := func(rel string) string { return p + "/" + rel } // never cleaned
	mkdir := func(rel string) {
		if err := os.MkdirAll(in(rel), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	file := func(rel string) {
		mkdir(filepath.Dir(rel))
		if err := os.WriteFile(in(rel), []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	link := func(rel, target string) {
		mkdir(filepath.Dir(rel))
		if err := os.Symlink(target, in(rel)); err != nil {
			t.Fatal(err)
		}
	}
	file("Cellar/readline/8.3.6/lib/libreadline.8.3.dylib")
	link("opt/readline", "../Cellar/readline/8.3.6")
	link("Cellar/readline/8.3.6/lib/libreadline.8.dylib", "libreadline.8.3.dylib")
	file("a/x")
	mkdir("a/b")
	file("x") // the decoy a lexical "l/.." would land on
	link("l", "a/b")
	link("abs", in("a/x"))
	link("chain/h00", "../a/x")
	var chain40 []seatbeltWalkNode // chain/h39's 40 links, in walk order
	for i := 1; i <= seatbeltMaxSymlinkHops; i++ {
		link(fmt.Sprintf("chain/h%02d", i), fmt.Sprintf("h%02d", i-1))
	}
	for i := seatbeltMaxSymlinkHops - 1; i >= 0; i-- {
		target := "../a/x"
		if i > 0 {
			target = fmt.Sprintf("h%02d", i-1)
		}
		chain40 = append(chain40, seatbeltWalkNode{path: in(fmt.Sprintf("chain/h%02d", i)), target: target})
	}
	link("loop/c0", "c1")
	link("loop/c1", "c0")

	// walkLog is the exact lookup and allow sequence for a walk of p's
	// ancestors and then nodes (relative to p; a trailing "@" marks a link).
	walkLog := func(nodes ...string) []string {
		log := []string{"lstat /", "allow /"}
		dir := ""
		for _, c := range strings.Split(strings.TrimPrefix(p, "/"), "/") {
			dir += "/" + c
			log = append(log, "lstat "+dir, "allow "+dir)
		}
		for _, n := range nodes {
			rel, isLink := strings.CutSuffix(n, "@")
			log = append(log, "lstat "+in(rel), "allow "+in(rel))
			if isLink {
				log = append(log, "readlink "+in(rel))
			}
		}
		return log
	}

	// observed is the log of a walk that stops on node right after allow saw
	// it: nothing is read, descended into or climbed past after it.
	observed := func(node string) []string { return []string{"lstat " + node, "allow " + node} }

	sentinels := []error{fs.ErrNotExist, errSeatbeltWalkRefused, syscall.ENOTDIR, errSeatbeltWalkHops}
	for _, row := range []struct {
		name    string
		spelled string
		refuse  string             // the node allow refuses, if any
		links   []seatbeltWalkNode // path and target only
		leaf    string
		err     error    // the one sentinel the error must match; nil: success
		log     []string // the exact sequence, when pinned
		tail    []string // the log's last entries, when pinned
	}{
		{
			name:    "homebrew opt link then in-keg link",
			spelled: in("opt/readline/lib/libreadline.8.dylib"),
			links: []seatbeltWalkNode{
				{path: in("opt/readline"), target: "../Cellar/readline/8.3.6"},
				{path: in("Cellar/readline/8.3.6/lib/libreadline.8.dylib"), target: "libreadline.8.3.dylib"},
			},
			leaf: in("Cellar/readline/8.3.6/lib/libreadline.8.3.dylib"),
			log: walkLog("opt", "opt/readline@", "Cellar", "Cellar/readline", "Cellar/readline/8.3.6",
				"Cellar/readline/8.3.6/lib", "Cellar/readline/8.3.6/lib/libreadline.8.dylib@",
				"Cellar/readline/8.3.6/lib/libreadline.8.3.dylib"),
		},
		{
			name:    "dot-dot after a directory link climbs from its target",
			spelled: in("l/../x"),
			links:   []seatbeltWalkNode{{path: in("l"), target: "a/b"}},
			leaf:    in("a/x"),
			log:     walkLog("l@", "a", "a/b", "a/x"),
		},
		{name: "plain file", spelled: in("a/x"), leaf: in("a/x")},
		{name: "dot-dot after a directory", spelled: in("a/b/../x"), leaf: in("a/x")},
		{
			name:    "absolute link target",
			spelled: in("abs"),
			links:   []seatbeltWalkNode{{path: in("abs"), target: in("a/x")}},
			leaf:    in("a/x"),
		},
		{name: "dot-dot after a file", spelled: in("a/x/../x"), err: syscall.ENOTDIR, tail: observed(in("a/x"))},
		{name: "trailing slash on a file", spelled: in("a/x/"), err: syscall.ENOTDIR, tail: observed(in("a/x"))},
		{name: "dot after a file", spelled: in("a/x/."), err: syscall.ENOTDIR, tail: observed(in("a/x"))},
		{name: "missing leaf", spelled: in("a/missing"), err: fs.ErrNotExist, tail: []string{"lstat " + in("a/missing")}},
		{name: "40 links", spelled: in("chain/h39"), links: chain40, leaf: in("a/x")},
		{name: "41 links", spelled: in("chain/h40"), err: errSeatbeltWalkHops},
		{name: "link loop", spelled: in("loop/c0"), err: errSeatbeltWalkHops},
		{name: "refuse root", spelled: in("a/x"), refuse: "/", err: errSeatbeltWalkRefused},
		{name: "refuse directory", spelled: in("a/missing"), refuse: in("a"), err: errSeatbeltWalkRefused},
		{name: "refuse link", spelled: in("l/../x"), refuse: in("l"), err: errSeatbeltWalkRefused},
		{name: "refuse directory before dot-dot", spelled: in("a/b/../x"), refuse: in("a/b"), err: errSeatbeltWalkRefused},
		{name: "refuse leaf", spelled: in("a/x"), refuse: in("a/x"), err: errSeatbeltWalkRefused},
	} {
		t.Run(row.name, func(t *testing.T) {
			var log []string
			recordSeatbeltWalk(t, &log)
			links, leaf, err := seatbeltWalkLinks(row.spelled, func(n seatbeltWalkNode) error {
				log = append(log, "allow "+n.path)
				if n.info == nil || n.info.Name() != filepath.Base(n.path) || n.target != "" {
					t.Errorf("allow call %d: node without its own Lstat info, or with a target before Readlink", len(log))
				}
				if n.path == row.refuse {
					return errors.New("refused")
				}
				return nil
			})
			if row.refuse != "" {
				row.tail = observed(row.refuse)
			}
			if row.log != nil && !slices.Equal(log, row.log) {
				t.Errorf("lookup log:\n%s\nwant:\n%s", strings.Join(log, "\n"), strings.Join(row.log, "\n"))
			}
			if row.tail != nil && (len(log) < len(row.tail) || !slices.Equal(log[len(log)-len(row.tail):], row.tail)) {
				t.Errorf("lookup log:\n%s\nwant it to end with:\n%s", strings.Join(log, "\n"), strings.Join(row.tail, "\n"))
			}
			for _, s := range sentinels {
				if errors.Is(err, s) != (s == row.err) {
					t.Errorf("err = %v; errors.Is(err, %v) = %v, want %v", err, s, errors.Is(err, s), s == row.err)
				}
			}
			if row.err != nil {
				if err == nil || links != nil || leaf.info != nil {
					t.Errorf("walk = %d links, leaf info %v, err %v; want an error and nothing else", len(links), leaf.info != nil, err)
				}
				return
			}
			if len(links) != len(row.links) {
				t.Fatalf("walk returned %d links; want %d", len(links), len(row.links))
			}
			for i, l := range links {
				want := row.links[i]
				fi, lerr := os.Lstat(want.path)
				if l.path != want.path || l.target != want.target || lerr != nil ||
					l.info == nil || l.info.Mode()&os.ModeSymlink == 0 || !os.SameFile(l.info, fi) {
					t.Errorf("link %d = %q -> %q; want %q -> %q with its own Lstat info", i, l.path, l.target, want.path, want.target)
				}
			}
			fi, lerr := os.Lstat(row.leaf)
			if leaf.path != row.leaf || lerr != nil || leaf.info == nil || !leaf.info.Mode().IsRegular() || !os.SameFile(leaf.info, fi) {
				t.Errorf("leaf = %q; want %q with its own Lstat info", leaf.path, row.leaf)
			}
		})
	}
}
