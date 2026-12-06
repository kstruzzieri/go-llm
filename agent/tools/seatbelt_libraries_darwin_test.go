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

// seatbeltWalkRecorder is what recordSeatbeltWalk saw: every lookup in
// order and each path's latest Lstat result.
type seatbeltWalkRecorder struct {
	log  []string
	seen map[string]os.FileInfo
}

// recordSeatbeltWalk swaps the walk's filesystem seam for one that records
// each lookup, restoring the seam when the test ends. An Lstat of a path in
// as returns the Lstat of its mapped path instead (a node that changed after
// the walk saw its parent). Tests that call it must not run in parallel with
// any other walk.
func recordSeatbeltWalk(t *testing.T, as map[string]string) *seatbeltWalkRecorder {
	t.Helper()
	r := &seatbeltWalkRecorder{seen: map[string]os.FileInfo{}}
	lstat, readlink := seatbeltLstat, seatbeltReadlink
	t.Cleanup(func() { seatbeltLstat, seatbeltReadlink = lstat, readlink })
	seatbeltLstat = func(p string) (os.FileInfo, error) {
		r.log = append(r.log, "lstat "+p)
		q := p
		if s, ok := as[p]; ok {
			q = s
		}
		fi, err := os.Lstat(q)
		r.seen[p] = fi
		return fi, err
	}
	seatbeltReadlink = func(p string) (string, error) {
		r.log = append(r.log, "readlink "+p)
		return os.Readlink(p)
	}
	return r
}

// TestSeatbeltWalkLinks pins the shared symlink walk: links come back at
// canonical-parent spelling with their targets, ".." climbs from what the
// links before it resolved to (never lexically), a non-directory takes no
// further component, and every node reaches allow with its own Lstat result
// before the walk reads it, descends into it or climbs past it, so a refusal
// directly follows the refused node's own Lstat, ends the walk and is never
// mistaken for "not found", whatever cause allow gives.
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
	for i := 0; i <= seatbeltMaxSymlinkHops; i++ { // a 41-link cycle
		link(fmt.Sprintf("ring/c%02d", i), fmt.Sprintf("c%02d", (i+1)%(seatbeltMaxSymlinkHops+1)))
	}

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

	sentinels := []error{fs.ErrNotExist, errSeatbeltWalkRefused, syscall.ENOTDIR, errSeatbeltWalkHops}
	for _, row := range []struct {
		name      string
		spelled   string
		as        map[string]string // Lstat these paths as others
		refuse    string            // the node allow refuses, if any
		cause     error             // what allow returns when it refuses
		links     []seatbeltWalkNode
		leaf      string
		err       error    // the one sentinel the error must match; nil: success
		log       []string // the exact lookup and allow sequence, when pinned
		readlinks int      // the exact Readlink count, when nonzero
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
		{name: "dot-dot after a file", spelled: in("a/x/../x"), err: syscall.ENOTDIR, log: walkLog("a", "a/x")},
		{name: "trailing slash on a file", spelled: in("a/x/"), err: syscall.ENOTDIR, log: walkLog("a", "a/x")},
		{name: "dot after a file", spelled: in("a/x/."), err: syscall.ENOTDIR, log: walkLog("a", "a/x")},
		{
			name: "child of a file", spelled: in("a/x/y"), err: syscall.ENOTDIR,
			log: append(walkLog("a", "a/x"), "lstat "+in("a/x/y")),
		},
		{
			name: "child of a file that changed after its lookup", spelled: in("a/x/y"),
			as: map[string]string{in("a/x/y"): in("a/b")}, err: syscall.ENOTDIR,
			log: walkLog("a", "a/x", "a/x/y"),
		},
		{
			name: "missing leaf", spelled: in("a/missing"), err: fs.ErrNotExist,
			log: append(walkLog("a"), "lstat "+in("a/missing")),
		},
		{name: "40 links", spelled: in("chain/h39"), links: chain40, leaf: in("a/x"), readlinks: 40},
		{name: "41 links", spelled: in("chain/h40"), err: errSeatbeltWalkHops, readlinks: 40},
		{name: "41-link cycle", spelled: in("ring/c00"), err: errSeatbeltWalkHops, readlinks: 40},
		{name: "refuse root", spelled: in("a/x"), refuse: "/", err: errSeatbeltWalkRefused, log: []string{"lstat /", "allow /"}},
		{name: "refuse directory", spelled: in("a/missing"), refuse: in("a"), err: errSeatbeltWalkRefused, log: walkLog("a")},
		{name: "refuse link", spelled: in("l/../x"), refuse: in("l"), err: errSeatbeltWalkRefused, log: walkLog("l")},
		{
			name: "refuse link with a not-found cause", spelled: in("l/../x"), refuse: in("l"), cause: fs.ErrNotExist,
			err: errSeatbeltWalkRefused, log: walkLog("l"),
		},
		{
			name: "refuse directory before dot-dot", spelled: in("a/b/../x"), refuse: in("a/b"),
			err: errSeatbeltWalkRefused, log: walkLog("a", "a/b"),
		},
		{name: "refuse leaf", spelled: in("a/x"), refuse: in("a/x"), err: errSeatbeltWalkRefused, log: walkLog("a", "a/x")},
	} {
		t.Run(row.name, func(t *testing.T) {
			rec := recordSeatbeltWalk(t, row.as)
			links, leaf, err := seatbeltWalkLinks(row.spelled, func(n seatbeltWalkNode) error {
				rec.log = append(rec.log, "allow "+n.path)
				fi := rec.seen[n.path]
				if n.info == nil || fi == nil || !os.SameFile(n.info, fi) || n.info.Mode() != fi.Mode() || n.target != "" {
					t.Errorf("allow call at log entry %d: not the node's own Lstat result, or a target before Readlink", len(rec.log))
				}
				if n.path != row.refuse {
					return nil
				}
				if row.cause != nil {
					return row.cause
				}
				return errors.New("refused")
			})
			if row.log != nil && !slices.Equal(rec.log, row.log) {
				t.Errorf("lookup log:\n%s\nwant:\n%s", strings.Join(rec.log, "\n"), strings.Join(row.log, "\n"))
			}
			if n := strings.Count(strings.Join(rec.log, "\n"), "readlink "); row.readlinks != 0 && n != row.readlinks {
				t.Errorf("walk read %d links; want %d", n, row.readlinks)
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
			if err != nil {
				t.Fatal("walk returned an error; want success")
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

// TestSeatbeltSymlinkChainKeepsFilesystemErrors: through the shared walk,
// the executable walk's filesystem failures keep their historical text and
// their *fs.PathError cause.
func TestSeatbeltSymlinkChainKeepsFilesystemErrors(t *testing.T) {
	dir := canonTempDirT(t)
	file, link := filepath.Join(dir, "f"), filepath.Join(dir, "l")
	if err := os.WriteFile(file, []byte("x"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("f", link); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		name, spelled, op string
		errno             syscall.Errno
		readlinkFails     bool
	}{
		{name: "child of a file", spelled: file + "/x", op: "lstat", errno: syscall.ENOTDIR},
		{name: "missing", spelled: dir + "/missing", op: "lstat", errno: syscall.ENOENT},
		{name: "readlink failure", spelled: link, op: "readlink", errno: syscall.EIO, readlinkFails: true},
	} {
		t.Run(c.name, func(t *testing.T) {
			if c.readlinkFails {
				readlink := seatbeltReadlink
				t.Cleanup(func() { seatbeltReadlink = readlink })
				seatbeltReadlink = func(p string) (string, error) {
					return "", &fs.PathError{Op: "readlink", Path: p, Err: syscall.EIO}
				}
			}
			_, err := seatbeltSymlinkChain(c.spelled, file)
			want := "tools: seatbelt walk executable symlinks: " + c.op + " " + c.spelled + ": " + c.errno.Error()
			var pe *fs.PathError
			if err == nil || err.Error() != want || !errors.As(err, &pe) || pe.Op != c.op || pe.Path != c.spelled || pe.Err != c.errno {
				t.Errorf("chain error = %v; want %q with its *fs.PathError", err, want)
			}
		})
	}
}
