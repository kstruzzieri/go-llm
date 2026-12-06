//go:build darwin

package tools

// Coverage for the Seatbelt linked-library allowance (#923).

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"

	"golang.org/x/sys/unix"
)

// seatbeltWalkRecorder is what recordSeatbeltWalk saw: every lookup in
// order and each path's latest Lstat result.
type seatbeltWalkRecorder struct {
	log  []string
	seen map[string]os.FileInfo
}

// recordSeatbeltWalk swaps the walk's filesystem seam for one that records
// each lookup, restoring the seam when the test ends. A vanish path is
// removed right after its Lstat (a node gone once the walk has seen it).
// Tests that call it must not run in parallel with any other walk.
func recordSeatbeltWalk(t *testing.T, vanish string) *seatbeltWalkRecorder {
	t.Helper()
	r := &seatbeltWalkRecorder{seen: map[string]os.FileInfo{}}
	lstat, readlink := seatbeltLstat, seatbeltReadlink
	t.Cleanup(func() { seatbeltLstat, seatbeltReadlink = lstat, readlink })
	seatbeltLstat = func(p string) (os.FileInfo, error) {
		r.log = append(r.log, "lstat "+p)
		fi, err := os.Lstat(p)
		r.seen[p] = fi
		if p == vanish {
			if err := os.Remove(p); err != nil {
				t.Errorf("remove the vanishing node: %v", err)
			}
		}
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
	file("gone")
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
		vanish    string // removed right after its Lstat
		refuse    string // the node allow refuses, if any
		cause     error  // what allow returns when it refuses
		links     []seatbeltWalkNode
		leaf      string
		err       error    // the one sentinel the error must match; nil: success
		log       []string // the exact lookup and allow sequence, when pinned
		readlinks int      // the exact Readlink count, when nonzero
		long      string   // a link whose Readlink returns a 1025-byte target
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
		{name: "child of a file", spelled: in("a/x/y"), err: syscall.ENOTDIR, log: walkLog("a", "a/x")},
		{
			name: "child of a file gone after its lookup", spelled: in("gone/y"), vanish: in("gone"),
			err: syscall.ENOTDIR, log: walkLog("gone"),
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
		{
			name: "link target over 1024 bytes", spelled: in("l/../x"), long: in("l"),
			err: errSeatbeltWalkRefused, log: walkLog("l@"),
		},
	} {
		t.Run(row.name, func(t *testing.T) {
			rec := recordSeatbeltWalk(t, row.vanish)
			if row.long != "" {
				readlink := seatbeltReadlink // the recorder's
				seatbeltReadlink = func(p string) (string, error) {
					target, err := readlink(p)
					if p == row.long {
						return "a" + strings.Repeat("/", 1025-2) + "b", err // a/b, padded
					}
					return target, err
				}
			}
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
			reads := 0
			for _, e := range rec.log {
				if strings.HasPrefix(e, "readlink ") {
					reads++
				}
			}
			if row.readlinks != 0 && reads != row.readlinks {
				t.Errorf("walk read %d links; want %d", reads, row.readlinks)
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

// libOpenFlags is what every open by the library walk must carry, spelled
// here independently of the production constant.
const libOpenFlags = unix.O_RDONLY | unix.O_NONBLOCK | unix.O_CLOEXEC | unix.O_NOFOLLOW_ANY

// libFix is one library-walk fixture: a tree of synthetic Mach-O images in
// its own t.TempDir, and the scope's workspace, temp base, home, XDG data
// home and a folder for a symlinked store's targets, each its own
// t.TempDir. Home is spelled in NFC with a non-ASCII name, so a row can spell
// it in another normalization. Failure text names fixture paths only by the
// labels the test gave them (labels), never by the path.
type libFix struct {
	t                                  *testing.T
	tree, ws, tempBase, home, xdg, cfg string
	labels                             map[string]string
}

// newLibFix builds the folders and asserts the tree's real location lies
// outside the workspace, the temp base, the data-volume root and every
// exclusion of its synthetic home and XDG folders.
func newLibFix(t *testing.T) *libFix {
	t.Helper()
	f := &libFix{t: t, ws: canonTempDirT(t), tempBase: canonTempDirT(t), xdg: canonTempDirT(t),
		cfg: canonTempDirT(t), tree: canonTempDirT(t), labels: map[string]string{}}
	f.home = canonTempDirT(t) + "/café"
	libMust(t, os.Mkdir(f.home, 0o755), "make the home folder")
	excluded, err := toolchainExclusions(f.home, f.getenv)
	libMust(t, err, "list the exclusions")
	for i, p := range append([]string{f.ws, f.tempBase, f.cfg, "/System/Volumes/Data"}, excluded...) {
		if pathCovers(p, f.tree) || pathCovers(f.tree, p) {
			t.Fatalf("fixture tree overlaps blocked place %d", i)
		}
	}
	return f
}

// getenv is the scope's environment: the synthetic HOME and XDG data home.
func (f *libFix) getenv(k string) string {
	switch k {
	case "HOME":
		return f.home
	case "XDG_DATA_HOME":
		return f.xdg
	}
	return ""
}

// under returns dir/rel and labels it name/rel.
func (f *libFix) under(dir, name, rel string) string {
	p := dir + "/" + rel
	f.labels[p] = name + "/" + rel
	return p
}

func (f *libFix) at(rel string) string { return f.under(f.tree, "tree", rel) }

// label names p in failure text by its fixed test label.
func (f *libFix) label(p string) string {
	if l, ok := f.labels[p]; ok {
		return l
	}
	return "an unlabelled path"
}

// libMust fails the test on err with fixed text and the errno only, so no
// path reaches the failure message.
func libMust(t *testing.T, err error, what string) {
	t.Helper()
	if err == nil {
		return
	}
	var errno syscall.Errno
	if errors.As(err, &errno) {
		t.Fatalf("%s: %v", what, errno)
	}
	t.Fatalf("%s failed", what)
}

func (f *libFix) write(p string, b []byte) string {
	f.t.Helper()
	libMust(f.t, os.MkdirAll(filepath.Dir(p), 0o755), "make a fixture folder")
	libMust(f.t, os.WriteFile(p, b, 0o755), "write a fixture file")
	return p
}

func (f *libFix) link(p, target string) string {
	f.t.Helper()
	libMust(f.t, os.MkdirAll(filepath.Dir(p), 0o755), "make a fixture folder")
	libMust(f.t, os.Symlink(target, p), "make a fixture link")
	return p
}

// libSlice is a plain host-CPU image of file type ft with install name id
// (none when empty), the given run paths and LC_LOAD_DYLIB loads.
func libSlice(ft uint32, id string, rpaths []string, loads ...string) machoSlice {
	h := hostMachOArch()
	s := machoSlice{cpu: h.cpu, subtype: h.subtype, fileType: ft, idName: id, rpaths: rpaths}
	for _, n := range loads {
		s.loads = append(s.loads, machoLoad{cmd: tLCLoadDylib, name: n})
	}
	return s
}

// libNonPlain is this CPU with a subtype the walk must not take (arm64e,
// or x86_64h); libForeign is the other of arm64 and x86_64.
func libNonPlain() machoArch {
	h := hostMachOArch()
	if h == tARM64 {
		return machoArch{cpu: h.cpu, subtype: 2}
	}
	return machoArch{cpu: h.cpu, subtype: 8}
}

func libForeign() machoArch {
	if hostMachOArch() == tARM64 {
		return tX8664
	}
	return tARM64
}

// image writes one thin image, or a fat file for several slices.
func (f *libFix) image(p string, sl ...machoSlice) string {
	return f.write(p, machoFixture(f.t, machoSpec{fat: len(sl) > 1, slices: sl}))
}

// dylib writes a valid library at p, its own install name, loading loads.
func (f *libFix) dylib(p string, loads ...string) string {
	return f.image(p, libSlice(machoFileDylib, p, nil, loads...))
}

// exe writes a program at p with rpaths, loading loads.
func (f *libFix) exe(p string, rpaths []string, loads ...string) string {
	return f.image(p, libSlice(machoFileExecute, "", rpaths, loads...))
}

// scope is the eligible scope for the program spelled: its target and
// identity, and the fixture's workspace, temp base, home and environment.
func (f *libFix) scope(spelled string) seatbeltLibraryScope {
	f.t.Helper()
	canon, err := filepath.EvalSymlinks(spelled)
	libMust(f.t, err, "resolve the program spelling")
	return seatbeltLibraryScope{exeSpelled: spelled, canonExe: canon, exeIdentity: libStat(f.t, canon),
		workspaceRoot: f.ws, tempBase: f.tempBase, home: f.home, getenv: f.getenv}
}

func libStat(t *testing.T, p string) os.FileInfo {
	t.Helper()
	fi, err := os.Stat(p)
	libMust(t, err, "stat a fixture path")
	return fi
}

func libSameFile(a, b string) bool {
	fa, errA := os.Stat(a)
	fb, errB := os.Stat(b)
	return errA == nil && errB == nil && os.SameFile(fa, fb)
}

// runLibs runs the walk with the open seam recording every path it opens,
// failing the test for any open whose flags are not libOpenFlags. onOpen,
// when set, runs at each open before it happens. The recorded open always
// adds O_NONBLOCK, so no mutation can hang a test on a FIFO.
func runLibs(t *testing.T, ctx context.Context, s seatbeltLibraryScope, onOpen func(string)) (seatbeltLibraries, []string) {
	t.Helper()
	var opened []string
	orig := seatbeltLibraryOpen
	defer func() { seatbeltLibraryOpen = orig }()
	seatbeltLibraryOpen = func(p string, flags int, perm uint32) (int, error) {
		opened = append(opened, p)
		if flags != libOpenFlags {
			t.Errorf("open %d carries flags %#x; want %#x", len(opened), flags, libOpenFlags)
		}
		if onOpen != nil {
			onOpen(p)
		}
		return unix.Open(p, flags|unix.O_NONBLOCK, perm)
	}
	return seatbeltLinkedLibraries(ctx, s), opened
}

// expect checks the result's file and link literals are exactly files and
// links, each once.
func (f *libFix) expect(got seatbeltLibraries, files, links []string) {
	f.t.Helper()
	f.same("files", got.files, files)
	f.same("links", got.links, links)
}

func (f *libFix) same(what string, got, want []string) {
	f.t.Helper()
	for _, p := range want {
		if !slices.Contains(got, p) {
			f.t.Errorf("%s: missing %s", what, f.label(p))
		}
	}
	for i, p := range got {
		if !slices.Contains(want, p) {
			f.t.Errorf("%s: unexpected entry %d (%s)", what, i, f.label(p))
		}
		if slices.Index(got, p) != i {
			f.t.Errorf("%s: entry %d repeats an earlier one", what, i)
		}
	}
}

func libEmpty(t *testing.T, got seatbeltLibraries) {
	t.Helper()
	if len(got.files) != 0 || len(got.links) != 0 || len(got.routes) != 0 {
		t.Errorf("result has %d files, %d links and %d routes; want none", len(got.files), len(got.links), len(got.routes))
	}
}

func libRouteOf(got seatbeltLibraries, spelled string) *seatbeltLibraryRoute {
	for i := range got.routes {
		if got.routes[i].spelled == spelled {
			return &got.routes[i]
		}
	}
	return nil
}

func libHasNode(r *seatbeltLibraryRoute, p, target string) bool {
	return slices.ContainsFunc(r.nodes, func(n seatbeltLibraryStamp) bool { return n.path == p && n.target == target })
}

// libReplaceFile replaces p by a sibling copy renamed over it (a new
// inode, never remove and recreate, which can reuse one).
func libReplaceFile(t *testing.T, p string) {
	t.Helper()
	b, err := os.ReadFile(p)
	libMust(t, err, "read a fixture file")
	libMust(t, os.WriteFile(p+".new", b, 0o755), "write a sibling copy")
	libMust(t, os.Rename(p+".new", p), "rename the copy over the original")
}

// libReplaceLink points the link p at target through a sibling link
// renamed over it.
func libReplaceLink(t *testing.T, p, target string) {
	t.Helper()
	libMust(t, os.Symlink(target, p+".new"), "make a sibling link")
	libMust(t, os.Rename(p+".new", p), "rename the link over the original")
}

// libHomebrew is a Homebrew-shaped tree: readline's keg reached through
// opt/rl and an in-keg version link, and jq's own library through
// @rpath with LC_RPATH @loader_path/../lib.
type libHomebrew struct {
	rl, rlLink, opt, jq, jqLink, exe string
}

func (f *libFix) homebrew() libHomebrew {
	var h libHomebrew
	h.rl = f.dylib(f.at("Cellar/rl/8.3/lib/librl.8.3.dylib"), "/usr/lib/libSystem.B.dylib")
	h.rlLink = f.link(f.at("Cellar/rl/8.3/lib/librl.8.dylib"), "librl.8.3.dylib")
	h.opt = f.link(f.at("opt/rl"), "../Cellar/rl/8.3")
	h.jq = f.dylib(f.at("Cellar/jq/1.7/lib/libjq.1.7.dylib"))
	h.jqLink = f.link(f.at("Cellar/jq/1.7/lib/libjq.1.dylib"), "libjq.1.7.dylib")
	h.exe = f.exe(f.at("Cellar/jq/1.7/bin/jq"), []string{"@loader_path/../lib"},
		f.at("opt/rl/lib/librl.8.dylib"), "@rpath/libjq.1.dylib")
	return h
}

// TestSeatbeltLibrariesHomebrewShape: a program whose libraries come
// through an opt link to a keg, an in-keg version link and an @rpath
// entry gets both files and all three links, and one route per file plus
// its own, each carrying its directories and links.
func TestSeatbeltLibrariesHomebrewShape(t *testing.T) {
	f := newLibFix(t)
	h := f.homebrew()
	got, opened := runLibs(t, context.Background(), f.scope(h.exe), nil)
	f.expect(got, []string{h.rl, h.jq}, []string{h.opt, h.rlLink, h.jqLink})
	if len(opened) != 3 {
		t.Errorf("the walk opened %d images; want 3", len(opened))
	}
	if len(got.routes) != 3 {
		t.Errorf("result has %d routes; want 3", len(got.routes))
	}
	for i, c := range []struct {
		spelled, leaf string
		links         map[string]string
	}{
		{h.exe, h.exe, nil},
		{f.tree + "/opt/rl/lib/librl.8.dylib", h.rl, map[string]string{h.opt: "../Cellar/rl/8.3", h.rlLink: "librl.8.3.dylib"}},
		{f.tree + "/Cellar/jq/1.7/bin/../lib/libjq.1.dylib", h.jq, map[string]string{h.jqLink: "libjq.1.7.dylib"}},
	} {
		r := libRouteOf(got, c.spelled)
		if r == nil {
			t.Errorf("route %d missing", i)
			continue
		}
		fi, err := os.Lstat(c.leaf)
		libMust(t, err, "stat a route leaf")
		if r.leaf.path != c.leaf || r.leaf.ino != fi.Sys().(*syscall.Stat_t).Ino || r.leaf.nlink != 1 {
			t.Errorf("route %d leaf stamp is not its file's", i)
		}
		for dir := filepath.Dir(c.leaf); ; dir = filepath.Dir(dir) {
			if !libHasNode(r, dir, "") {
				t.Errorf("route %d lacks a directory of its leaf", i)
			}
			if dir == "/" {
				break
			}
		}
		links := 0
		for _, n := range r.nodes {
			if n.target != "" {
				links++
			}
		}
		if links != len(c.links) {
			t.Errorf("route %d has %d links; want %d", i, links, len(c.links))
		}
		for l, target := range c.links {
			if !libHasNode(r, l, target) {
				t.Errorf("route %d lacks %s with its target", i, f.label(l))
			}
		}
	}
}

// TestSeatbeltLibrariesRecursive: dependencies of dependencies are
// granted through every load kind, @loader_path and an @rpath inherited
// from the program; a cycle ends with each library once.
func TestSeatbeltLibrariesRecursive(t *testing.T) {
	t.Run("chain", func(t *testing.T) {
		f := newLibFix(t)
		c := f.dylib(f.at("lib/libC.dylib"))
		bs := libSlice(machoFileDylib, f.at("lib/libB.dylib"), nil, "@rpath/libC.dylib")
		bs.loads[0].cmd = tLCLoadUpward
		b := f.image(f.at("lib/libB.dylib"), bs)
		as := libSlice(machoFileDylib, f.at("lib/libA.dylib"), nil, "@loader_path/libB.dylib")
		as.loads[0].cmd = tLCReexport
		a := f.image(f.at("lib/libA.dylib"), as)
		ps := libSlice(machoFileExecute, "", []string{"@loader_path/../lib"}, "@rpath/libA.dylib")
		ps.loads[0].cmd = tLCLoadWeak
		exe := f.image(f.at("bin/prog"), ps)
		got, _ := runLibs(t, context.Background(), f.scope(exe), nil)
		f.expect(got, []string{a, b, c}, nil)
	})
	t.Run("cycle", func(t *testing.T) {
		f := newLibFix(t)
		a := f.dylib(f.at("lib/libA.dylib"), "@loader_path/libB.dylib")
		b := f.dylib(f.at("lib/libB.dylib"), "@loader_path/libA.dylib")
		exe := f.exe(f.at("bin/prog"), nil, a)
		got, opened := runLibs(t, context.Background(), f.scope(exe), nil)
		f.expect(got, []string{a, b}, nil)
		if len(opened) != 3 {
			t.Errorf("the walk opened %d images; want 3, each once", len(opened))
		}
	})
}

// TestSeatbeltLibrariesRpathOrder: an image's own rpaths come before its
// loader's; an inherited rpath keeps the expansion of the image that
// contributed it; bare @loader_path and @executable_path entries expand to
// their folders; ".." after a link in an rpath or a load name climbs from
// the link's target. Each row has a decoy where the wrong rule would look.
func TestSeatbeltLibrariesRpathOrder(t *testing.T) {
	t.Run("own rpaths before the loader's", func(t *testing.T) {
		f := newLibFix(t)
		own := f.dylib(f.at("lib/own/libX.dylib"))
		f.dylib(f.at("prpath/libX.dylib"))
		l := f.image(f.at("lib/libL.dylib"), libSlice(machoFileDylib, f.at("lib/libL.dylib"), []string{"@loader_path/own"}, "@rpath/libX.dylib"))
		exe := f.exe(f.at("bin/prog"), []string{"@loader_path/../prpath"}, l)
		got, _ := runLibs(t, context.Background(), f.scope(exe), nil)
		f.expect(got, []string{l, own}, nil)
	})
	t.Run("an inherited rpath expands at its contributor", func(t *testing.T) {
		f := newLibFix(t)
		n := f.dylib(f.at("lib/libN.dylib"))
		f.dylib(f.at("sub/lib/libN.dylib"))
		m := f.dylib(f.at("sub/deep/libM.dylib"), "@rpath/libN.dylib")
		exe := f.exe(f.at("bin/prog"), []string{"@loader_path/../lib"}, m)
		got, _ := runLibs(t, context.Background(), f.scope(exe), nil)
		f.expect(got, []string{m, n}, nil)
	})
	t.Run("bare @loader_path", func(t *testing.T) {
		f := newLibFix(t)
		p := f.dylib(f.at("lib/libP.dylib"))
		f.dylib(f.at("bin/libP.dylib"))
		l := f.image(f.at("lib/libL.dylib"), libSlice(machoFileDylib, f.at("lib/libL.dylib"), []string{"@loader_path"}, "@rpath/libP.dylib"))
		exe := f.exe(f.at("bin/prog"), nil, l)
		got, _ := runLibs(t, context.Background(), f.scope(exe), nil)
		f.expect(got, []string{l, p}, nil)
	})
	t.Run("bare @executable_path", func(t *testing.T) {
		f := newLibFix(t)
		s := f.dylib(f.at("bin/libS.dylib"))
		f.dylib(f.at("lib/libS.dylib"))
		q := f.image(f.at("lib/libQ.dylib"), libSlice(machoFileDylib, f.at("lib/libQ.dylib"), []string{"@executable_path"}, "@rpath/libS.dylib"))
		exe := f.exe(f.at("bin/prog"), nil, q)
		got, _ := runLibs(t, context.Background(), f.scope(exe), nil)
		f.expect(got, []string{q, s}, nil)
	})
	for _, viaRpath := range []bool{true, false} {
		name := "dot-dot after a link in a load name"
		if viaRpath {
			name = "dot-dot after a link in an rpath"
		}
		t.Run(name, func(t *testing.T) {
			f := newLibFix(t)
			r := f.dylib(f.at("x/lib/libR.dylib"))
			f.dylib(f.at("lib/libR.dylib"))
			libMust(t, os.MkdirAll(f.at("x/y"), 0o755), "make the link target")
			rl := f.link(f.at("rl"), "x/y")
			exe := f.exe(f.at("bin/prog"), nil, f.tree+"/rl/../lib/libR.dylib")
			if viaRpath {
				exe = f.exe(f.at("bin/prog"), []string{f.tree + "/rl/../lib"}, "@rpath/libR.dylib")
			}
			got, _ := runLibs(t, context.Background(), f.scope(exe), nil)
			f.expect(got, []string{r}, []string{rl})
		})
	}
}

// TestSeatbeltLibrariesSystemSkipped: a load under a reviewed system root
// grants nothing and is never looked up (it may be in the shared cache, not
// on disk); a program under a system root is not read at all.
func TestSeatbeltLibrariesSystemSkipped(t *testing.T) {
	f := newLibFix(t)
	ctl := f.dylib(f.at("lib/libctl.dylib"))
	exe := f.exe(f.at("bin/prog"), nil, "/usr/lib/libSystem.B.dylib",
		"/System/Library/Frameworks/CoreFoundation.framework/Versions/A/CoreFoundation", ctl)
	rec := recordSeatbeltWalk(t, "")
	got, _ := runLibs(t, context.Background(), f.scope(exe), nil)
	f.expect(got, []string{ctl}, nil)
	for i, e := range rec.log {
		if strings.HasPrefix(e, "lstat /usr") || strings.HasPrefix(e, "lstat /System") {
			t.Errorf("lookup %d reached a system root", i)
		}
	}

	sys := f.at("sys")
	inSys := f.exe(f.at("sys/bin/prog"), nil, ctl)
	s := f.scope(inSys)
	s.systemRoots, s.readRoots = []string{sys}, []string{sys}
	got, opened := runLibs(t, context.Background(), s, nil)
	libEmpty(t, got)
	if len(opened) != 0 {
		t.Errorf("the walk opened %d images for a program under a system root; want none", len(opened))
	}
	s.systemRoots, s.readRoots = nil, nil
	got, _ = runLibs(t, context.Background(), s, nil)
	f.expect(got, []string{ctl}, nil)
}

// libCase is one TestSeatbeltLibrariesRefusals row once set up.
type libCase struct {
	scope   *seatbeltLibraryScope // a refused program: this scope grants nothing
	loads   []string              // a refused library: names the eligible program loads before the control
	rpaths  []string              // the eligible program's run paths
	granted []string              // files granted besides the control
	noOpen  []string              // paths no open may name
	onOpen  func(string)          // runs at each open, before it happens
	skip    string                // a fixed reason to skip the row
}

// libConfigLink makes the home's .config a link to a folder outside home
// holding a valid library that links beyond, and returns that library.
func (f *libFix) libConfigLink(beyond string) string {
	lib := f.dylib(f.under(f.cfg, "cfg", "real/libcfg.dylib"), beyond)
	f.link(f.under(f.home, "home", ".config"), f.cfg+"/real")
	return lib
}

// TestSeatbeltLibrariesRefusals: every refused program grants nothing, and
// a separate eligible program from the same tree grants its library; every
// refused library is absent with its links and everything reached through
// it (each refused Mach-O library links "beyond", a valid library), while
// the control library loaded after it in the same closure is granted. Each
// fixture isolates the check it names.
func TestSeatbeltLibrariesRefusals(t *testing.T) {
	type setup func(f *libFix, ctl, beyond string) libCase
	prog := func(mk func(f *libFix, ctl string) seatbeltLibraryScope) setup {
		return func(f *libFix, ctl, _ string) libCase {
			s := mk(f, ctl)
			return libCase{scope: &s}
		}
	}
	lib := func(mk func(f *libFix, beyond string) string) setup {
		return func(f *libFix, _, beyond string) libCase { return libCase{loads: []string{mk(f, beyond)}} }
	}
	// odd is a library at rel of file type ft, with or without its install
	// name, for this CPU's plain slice or for arch, linking beyond.
	odd := func(rel string, ft uint32, id bool, arch *machoArch) setup {
		return lib(func(f *libFix, beyond string) string {
			p := f.at(rel)
			name := ""
			if id {
				name = p
			}
			sl := libSlice(ft, name, nil, beyond)
			if arch != nil {
				sl.cpu, sl.subtype = arch.cpu, arch.subtype
			}
			return f.image(p, sl)
		})
	}
	nonPlain, foreign := libNonPlain(), libForeign()
	rows := []struct {
		name  string
		setup setup
	}{
		{"program in the workspace", prog(func(f *libFix, ctl string) seatbeltLibraryScope {
			return f.scope(f.exe(f.under(f.ws, "ws", "bin/prog"), nil, ctl))
		})},
		{"program under the temp base with a root identity", prog(func(f *libFix, ctl string) seatbeltLibraryScope {
			s := f.scope(f.exe(f.under(f.tempBase, "temp", "go-llm-scratch-1/bin/prog"), nil, ctl))
			libMust(f.t, os.MkdirAll(f.at("src"), 0o755), "make the scratch source")
			s.rootIdentity = libStat(f.t, f.at("src"))
			return s
		})},
		{"program under the temp base without a root identity", prog(func(f *libFix, ctl string) seatbeltLibraryScope {
			return f.scope(f.exe(f.under(f.tempBase, "temp", "go-llm-scratch-1/bin/prog"), nil, ctl))
		})},
		{"program in the scratch source", prog(func(f *libFix, ctl string) seatbeltLibraryScope {
			s := f.scope(f.exe(f.at("src/bin/prog"), nil, ctl))
			s.rootIdentity = libStat(f.t, f.at("src"))
			return s
		})},
		{"program not the approved object", prog(func(f *libFix, ctl string) seatbeltLibraryScope {
			s := f.scope(f.exe(f.at("bin/prog"), nil, ctl))
			s.exeIdentity = libStat(f.t, f.exe(f.at("bin/other"), nil, ctl))
			return s
		})},
		{"program reached through a workspace link", prog(func(f *libFix, ctl string) seatbeltLibraryScope {
			return f.scope(f.link(f.under(f.ws, "ws", "prog"), f.exe(f.at("bin/prog"), nil, ctl)))
		})},
		{"program with LC_DYLD_ENVIRONMENT", prog(func(f *libFix, ctl string) seatbeltLibraryScope {
			sl := libSlice(machoFileExecute, "", nil, ctl)
			sl.dyldEnv = "DYLD_LIBRARY_PATH=/nowhere"
			return f.scope(f.image(f.at("bin/prog"), sl))
		})},
		{"program with two names", prog(func(f *libFix, ctl string) seatbeltLibraryScope {
			exe := f.exe(f.at("bin/prog"), nil, ctl)
			libMust(f.t, os.Link(exe, f.at("bin/prog2")), "link a second name")
			return f.scope(exe)
		})},
		{"library in the workspace", lib(func(f *libFix, beyond string) string {
			return f.dylib(f.under(f.ws, "ws", "lib/libws.dylib"), beyond)
		})},
		// A refusal row only: the walk refuses the workspace folder before
		// it can reach a link inside it, so this row cannot isolate the
		// check on links. TestSeatbeltLibrariesExclusionLeaf's .kube store,
		// whose target appears after the blocked set was built, is that
		// check's witness (it fails when links skip allow).
		{"library reached through a link in the workspace", lib(func(f *libFix, beyond string) string {
			return f.link(f.under(f.ws, "ws", "libvia.dylib"), f.dylib(f.at("lib/libvia.dylib"), beyond))
		})},
		{"library whose link target is in the workspace", lib(func(f *libFix, beyond string) string {
			return f.link(f.at("lib/libtows.dylib"), f.dylib(f.under(f.ws, "ws", "lib/libreal.dylib"), beyond))
		})},
		{"library under the temp base", lib(func(f *libFix, beyond string) string {
			return f.dylib(f.under(f.tempBase, "temp", "lib/libtmp.dylib"), beyond)
		})},
		{"library in .ssh", lib(func(f *libFix, beyond string) string {
			return f.dylib(f.under(f.home, "home", ".ssh/libkey.dylib"), beyond)
		})},
		{"library named .netrc", lib(func(f *libFix, beyond string) string {
			return f.dylib(f.under(f.home, "home", ".netrc"), beyond)
		})},
		{"library through a symlinked .config", lib(func(f *libFix, beyond string) string {
			f.libConfigLink(beyond)
			return f.under(f.home, "home", ".config/libcfg.dylib")
		})},
		{"library in a symlinked .config's target", lib(func(f *libFix, beyond string) string {
			return f.libConfigLink(beyond)
		})},
		{"library in the default go-llm store", lib(func(f *libFix, beyond string) string {
			return f.dylib(f.under(f.home, "home", ".local/share/go-llm/libstore.dylib"), beyond)
		})},
		{"library in the relocated go-llm store", lib(func(f *libFix, beyond string) string {
			return f.dylib(f.under(f.xdg, "xdg", "go-llm/libstore.dylib"), beyond)
		})},
		{".ssh library spelled .SSH", func(f *libFix, _, beyond string) libCase {
			key := f.dylib(f.under(f.home, "home", ".ssh/libkey.dylib"), beyond)
			alt := f.under(f.home, "home", ".SSH/libkey.dylib")
			if !libSameFile(alt, key) {
				return libCase{skip: "the volume does not fold case"}
			}
			return libCase{loads: []string{alt}}
		}},
		{".ssh library through another Unicode normalization of home", func(f *libFix, _, beyond string) libCase {
			key := f.dylib(f.under(f.home, "home", ".ssh/libkey.dylib"), beyond)
			alt := f.under(filepath.Dir(f.home)+"/café", "home in NFD", ".ssh/libkey.dylib")
			if !libSameFile(alt, key) {
				return libCase{skip: "the volume does not fold Unicode normalization"}
			}
			return libCase{loads: []string{alt}}
		}},
		{"library spelled through /System/Volumes/Data", func(f *libFix, _, _ string) libCase {
			l := f.dylib(f.at("lib/libdata.dylib"))
			alt := f.under("/System/Volumes/Data"+f.tree, "data volume tree", "lib/libdata.dylib")
			if !libSameFile(alt, l) {
				return libCase{skip: "no data-volume spelling of the fixture here"}
			}
			return libCase{loads: []string{alt, l}, granted: []string{l}}
		}},
		{"library spelled through /system/volumes/data", func(f *libFix, _, _ string) libCase {
			l := f.dylib(f.at("lib/libdata.dylib"))
			alt := f.under("/system/volumes/data"+f.tree, "folded data volume tree", "lib/libdata.dylib")
			if !libSameFile(alt, l) {
				return libCase{skip: "the system volume does not fold case"}
			}
			return libCase{loads: []string{alt, l}, granted: []string{l}}
		}},
		{"second name of the .ssh library outside the store", lib(func(f *libFix, beyond string) string {
			key := f.dylib(f.under(f.home, "home", ".ssh/libkey.dylib"), beyond)
			second := f.at("lib/libkey2.dylib")
			libMust(f.t, os.Link(key, second), "link a second name")
			return second
		})},
		{"non-Mach-O file", lib(func(f *libFix, _ string) string {
			return f.write(f.at("lib/libtext.dylib"), []byte("plain text, not a library\n"))
		})},
		{"MH_EXECUTE with one install name", odd("lib/libexe.dylib", machoFileExecute, true, nil)},
		{"MH_DYLIB with no install name", odd("lib/libnoid.dylib", machoFileDylib, false, nil)},
		{"library with only a non-plain slice for this CPU", odd("lib/libe.dylib", machoFileDylib, true, &nonPlain)},
		{"library with only a foreign CPU", odd("lib/libforeign.dylib", machoFileDylib, true, &foreign)},
		{"fat library whose first host-CPU slice is not plain", func(f *libFix, _, beyond string) libCase {
			p := f.at("lib/libfat.dylib")
			first := libSlice(machoFileDylib, p, nil, beyond)
			first.subtype = nonPlain.subtype
			f.image(p, first, libSlice(machoFileDylib, p, nil))
			return libCase{loads: []string{p}, granted: []string{p}}
		}},
		{"FIFO", func(f *libFix, _, _ string) libCase {
			p := f.at("lib/libfifo.dylib")
			libMust(f.t, os.MkdirAll(filepath.Dir(p), 0o755), "make a fixture folder")
			libMust(f.t, syscall.Mkfifo(p, 0o644), "make a FIFO")
			return libCase{loads: []string{p}, noOpen: []string{p}}
		}},
		{"device node", func(f *libFix, _, _ string) libCase {
			l := f.link(f.at("lib/libdev.dylib"), "/dev/null")
			f.labels["/dev/null"] = "the null device"
			return libCase{loads: []string{l}, noOpen: []string{l, "/dev/null"}}
		}},
		{"directory", func(f *libFix, _, _ string) libCase {
			p := f.at("lib/libdir.dylib")
			libMust(f.t, os.MkdirAll(p, 0o755), "make a fixture folder")
			return libCase{loads: []string{p}, noOpen: []string{p}}
		}},
		{"relative load name", func(f *libFix, _, beyond string) libCase {
			f.dylib(f.at("bin/lib/librel.dylib"), beyond) // where the program's folder would put it
			return libCase{loads: []string{"lib/librel.dylib"}}
		}},
		{"@executable_path rpath escaping into the workspace", func(f *libFix, _, beyond string) libCase {
			f.dylib(f.under(f.ws, "ws", "lib/libesc.dylib"), beyond)
			rel, err := filepath.Rel(f.tree+"/bin", f.ws)
			libMust(f.t, err, "relate the workspace to the program")
			return libCase{rpaths: []string{"@executable_path/" + rel + "/lib"}, loads: []string{"@rpath/libesc.dylib"}}
		}},
		{"library under a folder made 0o000", func(f *libFix, _, beyond string) libCase {
			if os.Geteuid() == 0 {
				return libCase{skip: "root reads through folder permissions"}
			}
			l := f.dylib(f.at("locked/liblocked.dylib"), beyond)
			libMust(f.t, os.Chmod(f.at("locked"), 0), "lock the folder")
			f.t.Cleanup(func() { _ = os.Chmod(f.tree+"/locked", 0o755) })
			return libCase{loads: []string{l}}
		}},
		{"path sbplQuote refuses", func(f *libFix, _, beyond string) libCase {
			l := f.dylib(f.at("lib/lib\x01.dylib"), beyond)
			f.labels[l] = "tree/lib/lib(control byte).dylib"
			if _, err := sbplQuote(l); err == nil {
				f.t.Fatal("the fixture path is quotable")
			}
			return libCase{loads: []string{l}, noOpen: []string{l}}
		}},
		{"link whose path sbplQuote refuses", func(f *libFix, _, beyond string) libCase {
			l := f.dylib(f.at("lib/libbehind.dylib"), beyond)
			ln := f.link(f.at("lib/l\x01nk.dylib"), "libbehind.dylib")
			f.labels[ln] = "tree/lib/l(control byte)nk.dylib"
			return libCase{loads: []string{ln}, noOpen: []string{l}}
		}},
		{"library replaced by another file before its open", func(f *libFix, _, beyond string) libCase {
			l := f.dylib(f.at("lib/libswap.dylib"), beyond)
			swapped := false
			f.t.Cleanup(func() {
				if !swapped {
					f.t.Error("the walk never opened the library to replace")
				}
			})
			return libCase{loads: []string{l}, onOpen: func(p string) {
				if p == l && !swapped {
					swapped = true
					libReplaceFile(f.t, l)
				}
			}}
		}},
		{"library whose descriptor fails to close", func(f *libFix, _, beyond string) libCase {
			l := f.dylib(f.at("lib/libclose.dylib"), beyond)
			libFailClose(f.t, l)
			return libCase{loads: []string{l}}
		}},
	}
	for _, row := range rows {
		t.Run(row.name, func(t *testing.T) {
			f := newLibFix(t)
			ctl := f.dylib(f.at("lib/libctl.dylib"))
			beyond := f.dylib(f.at("beyond/libbeyond.dylib"))
			c := row.setup(f, ctl, beyond)
			if c.skip != "" {
				t.Skip(c.skip)
			}
			ctx := context.Background()
			if c.scope != nil {
				got, _ := runLibs(t, ctx, *c.scope, nil)
				libEmpty(t, got)
				got, _ = runLibs(t, ctx, f.scope(f.exe(f.at("bin/ok"), nil, ctl)), nil)
				f.expect(got, []string{ctl}, nil)
				return
			}
			exe := f.exe(f.at("bin/prog"), c.rpaths, append(c.loads, ctl)...)
			got, opened := runLibs(t, ctx, f.scope(exe), c.onOpen)
			f.expect(got, append([]string{ctl}, c.granted...), nil)
			for _, p := range c.noOpen {
				if slices.Contains(opened, p) {
					t.Errorf("the walk opened %s", f.label(p))
				}
			}
		})
	}
}

// TestSeatbeltLibrariesExclusionLeaf: a valid library whose own name is an
// excluded leaf is refused at the leaf; one reached through a symlinked
// .config is refused by its target's identity; an exclusion created after
// the blocked set was built is refused by its spelling; and a symlinked
// store whose target appears after the blocked set was built is refused at
// the link by its spelling.
func TestSeatbeltLibrariesExclusionLeaf(t *testing.T) {
	f := newLibFix(t)
	ctl := f.dylib(f.at("lib/libctl.dylib"))
	beyond := f.dylib(f.at("beyond/libbeyond.dylib"))
	netrc := f.dylib(f.under(f.home, "home", ".netrc"), beyond)
	cfg := f.libConfigLink(beyond)
	aws := f.under(f.home, "home", ".aws/libaws.dylib")
	f.link(f.under(f.home, "home", ".kube"), f.cfg+"/later")
	kube := f.under(f.home, "home", ".kube/libkube.dylib")
	exe := f.exe(f.at("bin/prog"), nil, netrc, cfg, aws, kube, ctl)
	for _, p := range []string{f.home + "/.aws", f.cfg + "/later"} {
		if _, err := os.Lstat(p); !errors.Is(err, fs.ErrNotExist) {
			t.Fatal("a late exclusion exists before the walk")
		}
	}
	created := false
	got, _ := runLibs(t, context.Background(), f.scope(exe), func(p string) {
		if p != exe || created {
			return
		}
		created = true
		f.dylib(aws, beyond)
		f.dylib(f.under(f.cfg, "cfg", "later/libkube.dylib"), beyond)
	})
	if !created {
		t.Fatal("the walk never opened the program")
	}
	f.expect(got, []string{ctl}, nil)
}

// TestSeatbeltLibrariesDeclaredRoot: a library under a declared root gets
// no file literal, its outside link a metadata literal, and its own
// dependency outside the root is granted; one with two names grants
// nothing, not even its link or its dependency.
func TestSeatbeltLibrariesDeclaredRoot(t *testing.T) {
	f := newLibFix(t)
	ctl := f.dylib(f.at("lib/libctl.dylib"))
	e := f.dylib(f.at("out/libE.dylib"))
	fl := f.dylib(f.at("out/libF.dylib"))
	d := f.dylib(f.at("decl/lib/libD.dylib"), e)
	d2 := f.dylib(f.at("decl/lib/libD2.dylib"), fl)
	libMust(t, os.Link(d2, f.at("decl/lib/libD2b.dylib")), "link a second name")
	dLink := f.link(f.at("links/libD.dylib"), "../decl/lib/libD.dylib")
	d2Link := f.link(f.at("links/libD2.dylib"), "../decl/lib/libD2.dylib")
	exe := f.exe(f.at("bin/prog"), nil, dLink, d2Link, ctl)
	s := f.scope(exe)
	s.readRoots = []string{f.at("decl")}
	got, opened := runLibs(t, context.Background(), s, nil)
	f.expect(got, []string{e, ctl}, []string{dLink})
	if !slices.Contains(opened, d) {
		t.Error("the walk never read the declared-root library")
	}
	if libRouteOf(got, dLink) == nil {
		t.Error("the declared-root library's route is missing")
	}
}

// TestSeatbeltLibrariesBounds: each work bound at its limit grants, and
// one past it drops everything, an earlier staged grant included.
func TestSeatbeltLibrariesBounds(t *testing.T) {
	ctx := context.Background()
	for _, n := range []int{511, 512} {
		t.Run(fmt.Sprintf("%d libraries plus the program", n), func(t *testing.T) {
			f := newLibFix(t)
			var libs []string
			for i := range n {
				libs = append(libs, f.dylib(f.at(fmt.Sprintf("lib/l%03d.dylib", i))))
			}
			got, _ := runLibs(t, ctx, f.scope(f.exe(f.at("bin/prog"), nil, libs...)), nil)
			if n == 511 {
				f.expect(got, libs, nil)
			} else {
				libEmpty(t, got)
			}
		})
	}
	for _, n := range []int{8192, 8193} {
		t.Run(fmt.Sprintf("%d attempts", n), func(t *testing.T) {
			f := newLibFix(t)
			ctl := f.dylib(f.at("lib/libctl.dylib"))
			libMust(t, os.MkdirAll(f.at("miss"), 0o755), "make the miss folder")
			var rpaths []string
			for i := range 64 {
				rpaths = append(rpaths, f.tree+fmt.Sprintf("/miss/r%02d", i))
			}
			loads := []string{ctl, ctl} // a grant, then a duplicate
			left := n - len(loads)
			for ; left >= 64; left -= 64 {
				loads = append(loads, "@rpath/m.dylib")
			}
			for i := range left {
				loads = append(loads, f.tree+fmt.Sprintf("/miss/a%02d.dylib", i))
			}
			got, _ := runLibs(t, ctx, f.scope(f.exe(f.at("bin/prog"), rpaths, loads...)), nil)
			if n == 8192 {
				f.expect(got, []string{ctl}, nil)
			} else {
				libEmpty(t, got)
			}
		})
	}
	for _, n := range []int{64, 65} {
		t.Run(fmt.Sprintf("%d rpaths in one image", n), func(t *testing.T) {
			f := newLibFix(t)
			ctl := f.dylib(f.at("lib/libctl.dylib"))
			var rpaths []string
			for i := range n {
				rpaths = append(rpaths, f.tree+fmt.Sprintf("/r/%02d", i))
			}
			many := f.image(f.at("lib/librp.dylib"), libSlice(machoFileDylib, f.at("lib/librp.dylib"), rpaths))
			got, _ := runLibs(t, ctx, f.scope(f.exe(f.at("bin/prog"), nil, ctl, many)), nil)
			if n == 64 {
				f.expect(got, []string{ctl, many}, nil)
			} else {
				libEmpty(t, got)
			}
		})
	}
	// The last image's table, when malformed, claims more bytes than its
	// commands fill: the reader charges the claim before it looks at the
	// commands, so one byte over drops everything, and one byte under
	// refuses that image alone.
	for _, c := range []struct {
		name      string
		over      int  // command bytes in all past 16 MiB
		malformed bool // the last image's table is malformed
		failClose bool // and its descriptor fails to close
	}{
		{"load commands one byte under 16 MiB, the last table malformed", -1, true, false},
		{"load commands totalling 16 MiB", 0, false, false},
		{"load commands one byte over 16 MiB, the last table malformed", 1, true, false},
		{"load commands one byte over 16 MiB, the last table malformed and its close failing", 1, true, true},
		{"load commands totalling 16 MiB and 8 bytes", 8, false, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := newLibFix(t)
			ctl := f.dylib(f.at("lib/libctl.dylib"))
			var fillers []string
			for i := range 16 {
				fillers = append(fillers, f.at(fmt.Sprintf("big/b%02d.dylib", i)))
			}
			exe := f.exe(f.at("bin/prog"), nil, append([]string{ctl}, fillers...)...)
			left := 16<<20 - libCommandBytes(t, exe) - libCommandBytes(t, ctl) + c.over
			last := fillers[len(fillers)-1]
			for _, p := range fillers {
				size := 1 << 20
				if p == last {
					size = left
				}
				if p == last && c.malformed {
					f.malformed(p, size)
				} else {
					f.filler(p, size)
				}
				left -= size
			}
			if c.failClose {
				libFailClose(t, last)
			}
			got, _ := runLibs(t, ctx, f.scope(exe), nil)
			switch {
			case c.over > 0:
				libEmpty(t, got)
			case c.malformed:
				f.expect(got, append([]string{ctl}, fillers[:len(fillers)-1]...), nil)
			default:
				f.expect(got, append([]string{ctl}, fillers...), nil)
			}
		})
	}
	// A walk may stamp 65536 route nodes. Every found route stamps its
	// root, each folder and link it passes and its leaf; ".." and empty
	// components stamp nothing, so padding a spelling with "x/../" adds one
	// node per 5 bytes and a few hundred spellings of one library reach the
	// bound. The control library is granted first.
	for _, n := range []int{1 << 16, 1<<16 + 1} {
		t.Run(fmt.Sprintf("%d route nodes", n), func(t *testing.T) {
			f := newLibFix(t)
			ctl := f.dylib(f.at("lib/libctl.dylib"))
			p := f.dylib(f.at("lib/libp.dylib"))
			libMust(t, os.Mkdir(f.at("x"), 0o755), "make the padding folder")
			exe := f.at("bin/prog")
			left := n - libNodes(exe) - libNodes(ctl)
			base, maxK := libNodes(p), (1024-len(p))/5
			count := (left + base + maxK - 1) / (base + maxK)
			extra := left - count*base
			if extra < 0 || extra > count*maxK {
				t.Fatalf("cannot pad to %d nodes", n)
			}
			loads := []string{ctl}
			for i := range count {
				k := extra / count
				if i < extra%count {
					k++
				}
				loads = append(loads, f.tree+"/"+strings.Repeat("x/../", k)+"lib/libp.dylib")
			}
			f.exe(exe, nil, loads...)
			rec := recordSeatbeltWalk(t, "")
			got, _ := runLibs(t, ctx, f.scope(exe), nil)
			lookups := 0
			for _, e := range rec.log {
				if strings.HasPrefix(e, "lstat ") {
					lookups++
				}
			}
			if lookups != n {
				t.Fatalf("the walk looked up %d nodes; want %d", lookups, n)
			}
			if n == 1<<16 {
				f.expect(got, []string{ctl, p}, nil)
			} else {
				libEmpty(t, got)
			}
		})
	}
	// A candidate spelling or a link target may be 1024 bytes (darwin's
	// MAXPATHLEN), padded here with empty components; one byte more
	// refuses that candidate alone.
	for _, n := range []int{1024, 1025} {
		t.Run(fmt.Sprintf("candidate of %d bytes", n), func(t *testing.T) {
			f := newLibFix(t)
			ctl := f.dylib(f.at("lib/libctl.dylib"))
			long := f.dylib(f.at("lib/liblong.dylib"))
			spelled := libPadded(t, f.tree+"/lib/", "liblong.dylib", n)
			got, _ := runLibs(t, ctx, f.scope(f.exe(f.at("bin/prog"), nil, spelled, ctl)), nil)
			if n == 1024 {
				f.expect(got, []string{long, ctl}, nil)
			} else {
				f.expect(got, []string{ctl}, nil)
			}
		})
		t.Run(fmt.Sprintf("link target of %d bytes", n), func(t *testing.T) {
			f := newLibFix(t)
			ctl := f.dylib(f.at("lib/libctl.dylib"))
			long := f.dylib(f.at("lib/liblong.dylib"))
			ln := f.link(f.at("lib/libln.dylib"), "liblong.dylib")
			target := libPadded(t, ".", "liblong.dylib", n)
			libSeamReadlink(t, func(p string) (string, bool) { return target, p == ln })
			got, _ := runLibs(t, ctx, f.scope(f.exe(f.at("bin/prog"), nil, ctl, ln)), nil)
			if n == 1024 {
				f.expect(got, []string{ctl, long}, []string{ln})
			} else {
				f.expect(got, []string{ctl}, nil)
			}
		})
		// The first rpath entry holds a link whose target ends at a missing
		// file: at 1024 bytes that is a miss and the search goes on to the
		// second entry; at 1025 it refuses the name before the target is
		// followed, so the second entry is never tried.
		t.Run(fmt.Sprintf("link target of %d bytes ending at a missing file", n), func(t *testing.T) {
			f := newLibFix(t)
			ctl := f.dylib(f.at("lib/libctl.dylib"))
			ln := f.link(f.at("a/libm.dylib"), "missing.dylib")
			later := f.dylib(f.at("b/libm.dylib"))
			target := libPadded(t, ".", "missing.dylib", n)
			libSeamReadlink(t, func(p string) (string, bool) { return target, p == ln })
			exe := f.exe(f.at("bin/prog"), []string{f.tree + "/a", f.tree + "/b"}, ctl, "@rpath/libm.dylib")
			got, _ := runLibs(t, ctx, f.scope(exe), nil)
			if n == 1024 {
				f.expect(got, []string{ctl, later}, nil)
			} else {
				f.expect(got, []string{ctl}, nil)
			}
		})
	}
	// A target that would make the walk stamp more nodes than the bound
	// is refused before it is followed, so it never reaches the node bound
	// and the earlier grant stays.
	t.Run("link target long enough to pass the node bound", func(t *testing.T) {
		f := newLibFix(t)
		ctl := f.dylib(f.at("lib/libctl.dylib"))
		f.dylib(f.at("lib/liblong.dylib"))
		libMust(t, os.Mkdir(f.at("lib/x"), 0o755), "make the padding folder")
		ln := f.link(f.at("lib/libln.dylib"), "liblong.dylib")
		target := strings.Repeat("x/../", 1<<16) + "liblong.dylib"
		libSeamReadlink(t, func(p string) (string, bool) { return target, p == ln })
		got, _ := runLibs(t, ctx, f.scope(f.exe(f.at("bin/prog"), nil, ctl, ln)), nil)
		f.expect(got, []string{ctl}, nil)
	})
	// The context ends at an open: of a library with more to resolve after
	// it, and of the walk's last candidate (a refused file loaded by the
	// last queued image, so only the walk's final check can see the end).
	t.Run("context ended mid-walk", func(t *testing.T) {
		f := newLibFix(t)
		text := f.write(f.at("lib/libtext.dylib"), []byte("plain text, not a library\n"))
		a := f.dylib(f.at("lib/libA.dylib"))
		b := f.dylib(f.at("lib/libB.dylib"), text)
		exe := f.exe(f.at("bin/prog"), nil, a, b)
		got, _ := runLibs(t, ctx, f.scope(exe), nil)
		f.expect(got, []string{a, b}, nil)
		for i, at := range []string{a, text} {
			cctx, cancel := context.WithCancel(ctx)
			got, _ = runLibs(t, cctx, f.scope(exe), func(p string) {
				if p == at {
					cancel()
				}
			})
			cancel()
			if len(got.files)+len(got.links)+len(got.routes) != 0 {
				t.Errorf("context ended at open %d: the result is not empty", i)
			}
		}
	})
}

// libCommandBytes reads an image file's sizeofcmds.
func libCommandBytes(t *testing.T, p string) int {
	t.Helper()
	b, err := os.ReadFile(p)
	libMust(t, err, "read a fixture image")
	return int(binary.LittleEndian.Uint32(b[20:]))
}

// filler writes a valid library at p whose load commands total exactly
// cmds bytes, padded by one long absolute LC_RPATH no load uses.
func (f *libFix) filler(p string, cmds int) {
	f.t.Helper()
	base := libSlice(machoFileDylib, p, nil)
	need := cmds - int(binary.LittleEndian.Uint32(machoFixture(f.t, machoSpec{slices: []machoSlice{base}})[20:]))
	if need < 16 || need%8 != 0 {
		f.t.Fatalf("filler of %d bytes cannot be built", cmds)
	}
	base.rpaths = []string{"/" + strings.Repeat("f", need-14)}
	f.image(p, base)
	if got := libCommandBytes(f.t, p); got != cmds {
		f.t.Fatalf("filler has %d command bytes; want %d", got, cmds)
	}
}

// malformed writes a library at p whose header claims cmds command bytes
// while its commands fill only the largest multiple of 8 below cmds,
// padded so the claimed table lies inside the file: the reader charges
// cmds, then refuses the table.
func (f *libFix) malformed(p string, cmds int) {
	f.t.Helper()
	fill := (cmds - 1) &^ 7
	f.filler(p, fill)
	b, err := os.ReadFile(p)
	libMust(f.t, err, "read a fixture image")
	binary.LittleEndian.PutUint32(b[20:], uint32(cmds))
	f.write(p, append(b, make([]byte, cmds-fill)...))
}

// libNodes counts the nodes a route of the link-free spelling p stamps:
// the root and each component other than "", "." and "..".
func libNodes(p string) int {
	n := 1
	for _, c := range strings.Split(p, "/") {
		if c != "" && c != "." && c != ".." {
			n++
		}
	}
	return n
}

// libPadded is prefix and name joined by as many slashes (empty
// components, which every lookup skips) as make it n bytes long.
func libPadded(t *testing.T, prefix, name string, n int) string {
	t.Helper()
	pad := n - len(prefix) - len(name)
	if pad < 1 {
		t.Fatalf("cannot pad to %d bytes", n)
	}
	return prefix + strings.Repeat("/", pad) + name
}

// libSeamReadlink makes the walk read a link's target from target when it
// answers true for the link's path, restoring the seam when the test ends.
func libSeamReadlink(t *testing.T, target func(p string) (string, bool)) {
	orig := seatbeltReadlink
	t.Cleanup(func() { seatbeltReadlink = orig })
	seatbeltReadlink = func(p string) (string, error) {
		if s, ok := target(p); ok {
			return s, nil
		}
		return orig(p)
	}
}

// libFailClose makes the walk's close of p's file report a failure after
// closing it, restoring the seam when the test ends, and fails the test if
// no such close happened.
func libFailClose(t *testing.T, p string) {
	t.Helper()
	target := libStat(t, p)
	orig := seatbeltLibraryClose
	failed := false
	t.Cleanup(func() {
		seatbeltLibraryClose = orig
		if !failed {
			t.Error("the walk never closed the file whose close fails")
		}
	})
	seatbeltLibraryClose = func(file *os.File) error {
		fi, statErr := file.Stat()
		err := orig(file)
		if statErr == nil && os.SameFile(fi, target) {
			failed = true
			return errors.New("synthetic close failure")
		}
		return err
	}
}

// libAppend edits p in place: one byte appended, the same inode.
func libAppend(t *testing.T, p string) {
	t.Helper()
	w, err := os.OpenFile(p, os.O_WRONLY|os.O_APPEND, 0)
	libMust(t, err, "open a fixture file")
	_, err = w.Write([]byte{0})
	libMust(t, errors.Join(err, w.Close()), "append to a fixture file")
}

// TestSeatbeltLibrariesSameFileTwoSpellings: one library reached by its
// opt spelling from the program and by its Cellar spelling from another
// library gets one file literal and the link literals of both chains,
// each chain's link reached by its own spelling alone, and both routes.
func TestSeatbeltLibrariesSameFileTwoSpellings(t *testing.T) {
	f := newLibFix(t)
	rl := f.dylib(f.at("Cellar/rl/8.3/lib/librl.8.3.dylib"))
	inKeg := f.link(f.at("Cellar/rl/8.3/lib/librl.8.dylib"), "librl.8.3.dylib")
	opt := f.link(f.at("opt/rl"), "../Cellar/rl/8.3")
	optName := f.tree + "/opt/rl/lib/librl.8.3.dylib" // through opt, not the in-keg link
	a := f.dylib(f.at("lib/libA.dylib"), inKeg)       // through the in-keg link, not opt
	exe := f.exe(f.at("bin/prog"), nil, optName, a)
	for i, c := range []struct{ image, name, marker string }{{exe, optName, "/opt/"}, {a, inKeg, "/Cellar/"}} {
		b, err := os.ReadFile(c.image)
		libMust(t, err, "read a fixture image")
		budget := int64(1 << 20)
		loads, err := readMachOLoads(bytes.NewReader(b), int64(len(b)), hostMachOArch(), &budget)
		if err != nil || len(loads.libraries) == 0 || loads.libraries[0] != c.name ||
			!strings.Contains(strings.TrimPrefix(c.name, f.tree), c.marker) {
			t.Fatalf("image %d does not load its expected spelling", i)
		}
	}
	got, _ := runLibs(t, context.Background(), f.scope(exe), nil)
	f.expect(got, []string{rl, a}, []string{opt, inKeg})
	for i, c := range []struct{ spelled, link, target, other string }{
		{optName, opt, "../Cellar/rl/8.3", inKeg},
		{inKeg, inKeg, "librl.8.3.dylib", opt},
	} {
		r := libRouteOf(got, c.spelled)
		switch {
		case r == nil:
			t.Errorf("route %d missing", i)
		case r.leaf.path != rl:
			t.Errorf("route %d does not end on the library", i)
		case !libHasNode(r, c.link, c.target):
			t.Errorf("route %d lacks %s with its target", i, f.label(c.link))
		case slices.ContainsFunc(r.nodes, func(n seatbeltLibraryStamp) bool { return n.path == c.other }):
			t.Errorf("route %d also passes %s", i, f.label(c.other))
		}
	}
}

// TestSeatbeltLibrariesUnchanged: unchanged holds straight after the walk
// and fails once a granted file is replaced or edited in place, a
// traversed link is replaced (same target, new link), or a declared-root
// image whose dependency was granted is replaced.
func TestSeatbeltLibrariesUnchanged(t *testing.T) {
	ctx := context.Background()
	for _, c := range []struct {
		name   string
		change func(t *testing.T, h libHomebrew, d string)
		want   bool
	}{
		{"untouched", func(*testing.T, libHomebrew, string) {}, true},
		{"granted file replaced", func(t *testing.T, h libHomebrew, _ string) { libReplaceFile(t, h.rl) }, false},
		{"granted file edited in place", func(t *testing.T, h libHomebrew, _ string) { libAppend(t, h.jq) }, false},
		{"traversed link replaced", func(t *testing.T, h libHomebrew, _ string) { libReplaceLink(t, h.opt, "../Cellar/rl/8.3") }, false},
		{"declared-root dependency source replaced", func(t *testing.T, _ libHomebrew, d string) { libReplaceFile(t, d) }, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := newLibFix(t)
			h := f.homebrew()
			e := f.dylib(f.at("out/libE.dylib"))
			d := f.dylib(f.at("decl/libD.dylib"), e)
			exe := f.exe(f.at("bin/prog"), []string{f.tree + "/Cellar/jq/1.7/lib"},
				f.tree+"/opt/rl/lib/librl.8.dylib", "@rpath/libjq.1.dylib", d)
			s := f.scope(exe)
			s.readRoots = []string{f.at("decl")}
			got, _ := runLibs(t, ctx, s, nil)
			f.expect(got, []string{h.rl, h.jq, e}, []string{h.opt, h.rlLink, h.jqLink})
			if !got.unchanged(ctx) {
				t.Fatal("unchanged is false straight after the walk")
			}
			c.change(t, h, d)
			if ok := got.unchanged(ctx); ok != c.want {
				t.Errorf("unchanged = %v; want %v", ok, c.want)
			}
		})
	}
}

// TestSeatbeltLibrariesUnchangedContributingRoute: unchanged also re-walks
// the routes that led to a grant: the program's own route retargeted at a
// copy fails it though every granted file is untouched, so does an
// exclusion retargeted onto a granted file's folder, and so does an ended
// context.
func TestSeatbeltLibrariesUnchangedContributingRoute(t *testing.T) {
	ctx := context.Background()
	build := func(t *testing.T) (*libFix, seatbeltLibraries, string) {
		f := newLibFix(t)
		lib := f.dylib(f.at("opt/lib/libx.dylib"))
		libMust(t, os.MkdirAll(f.cfg+"/elsewhere", 0o755), "make the .config target")
		f.link(f.under(f.home, "home", ".config"), f.cfg+"/elsewhere")
		f.exe(f.at("Cellar/tool/1/bin/tool"), nil, lib)
		bin := f.link(f.at("bin/tool"), "../Cellar/tool/1/bin/tool")
		got, _ := runLibs(t, ctx, f.scope(bin), nil)
		f.expect(got, []string{lib}, nil)
		if !got.unchanged(ctx) {
			t.Fatal("unchanged is false straight after the walk")
		}
		return f, got, lib
	}
	t.Run("program route retargeted at a copy", func(t *testing.T) {
		f, got, lib := build(t)
		before := libStat(t, lib)
		b, err := os.ReadFile(f.tree + "/Cellar/tool/1/bin/tool")
		libMust(t, err, "read the program")
		f.write(f.at("Cellar/tool/1/bin/tool.copy"), b)
		libReplaceLink(t, f.tree+"/bin/tool", "../Cellar/tool/1/bin/tool.copy")
		if got.unchanged(ctx) {
			t.Error("unchanged after the program's route moved")
		}
		if !os.SameFile(before, libStat(t, lib)) {
			t.Error("the granted file changed")
		}
	})
	t.Run("exclusion retargeted onto a granted folder", func(t *testing.T) {
		f, got, _ := build(t)
		libReplaceLink(t, f.home+"/.config", f.tree+"/opt/lib")
		if got.unchanged(ctx) {
			t.Error("unchanged after an exclusion moved onto a granted folder")
		}
	})
	t.Run("context ended", func(t *testing.T) {
		_, got, _ := build(t)
		cctx, cancel := context.WithCancel(ctx)
		cancel()
		if got.unchanged(cctx) {
			t.Error("unchanged under an ended context")
		}
	})
}

// TestSeatbeltLibrariesRewalk: a second walk after the keg link moves to
// a new version names the new files, not the first walk's.
func TestSeatbeltLibrariesRewalk(t *testing.T) {
	f := newLibFix(t)
	ctx := context.Background()
	rl83 := f.dylib(f.at("Cellar/rl/8.3/lib/librl.8.3.dylib"))
	link83 := f.link(f.at("Cellar/rl/8.3/lib/librl.8.dylib"), "librl.8.3.dylib")
	rl84 := f.dylib(f.at("Cellar/rl/8.4/lib/librl.8.4.dylib"))
	link84 := f.link(f.at("Cellar/rl/8.4/lib/librl.8.dylib"), "librl.8.4.dylib")
	opt := f.link(f.at("opt/rl"), "../Cellar/rl/8.3")
	exe := f.exe(f.at("bin/prog"), nil, f.tree+"/opt/rl/lib/librl.8.dylib")
	first, _ := runLibs(t, ctx, f.scope(exe), nil)
	f.expect(first, []string{rl83}, []string{opt, link83})
	libReplaceLink(t, opt, "../Cellar/rl/8.4")
	second, _ := runLibs(t, ctx, f.scope(exe), nil)
	f.expect(second, []string{rl84}, []string{opt, link84})
	if first.unchanged(ctx) {
		t.Error("the first walk is unchanged after the keg moved")
	}
}

// TestSeatbeltLibrariesNoHome: an empty or relative home grants nothing.
func TestSeatbeltLibrariesNoHome(t *testing.T) {
	f := newLibFix(t)
	lib := f.dylib(f.at("lib/libx.dylib"))
	s := f.scope(f.exe(f.at("bin/prog"), nil, lib))
	got, _ := runLibs(t, context.Background(), s, nil)
	f.expect(got, []string{lib}, nil)
	for _, home := range []string{"", "relative/home"} {
		s.home = home
		got, _ := runLibs(t, context.Background(), s, nil)
		libEmpty(t, got)
	}
}

// TestSeatbeltLibrariesOneRoutePerSpelling: a spelling the walk resolves
// twice must resolve the same way both times. When a link on it reads
// differently the second time, both files would be kept while only one
// route could be checked again, so the whole closure is dropped.
func TestSeatbeltLibrariesOneRoutePerSpelling(t *testing.T) {
	f := newLibFix(t)
	ctl := f.dylib(f.at("lib/libctl.dylib"))
	x := f.dylib(f.at("v1/libx.dylib"))
	f.dylib(f.at("v2/libx.dylib"))
	v := f.link(f.at("v"), "v1")
	spelled := f.tree + "/v/libx.dylib"
	exe := f.exe(f.at("bin/prog"), nil, ctl, spelled, spelled)
	got, _ := runLibs(t, context.Background(), f.scope(exe), nil)
	f.expect(got, []string{ctl, x}, []string{v})
	reads := 0
	libSeamReadlink(t, func(p string) (string, bool) {
		if p != v {
			return "", false
		}
		reads++
		return "v2", reads > 1
	})
	got, _ = runLibs(t, context.Background(), f.scope(exe), nil)
	if reads != 2 {
		t.Fatalf("the walk read the link %d times; want 2", reads)
	}
	libEmpty(t, got)
}

// TestSeatbeltLibrariesFileChangedDuringWalk: a library the walk has
// already passed must look the same when it is reached again; one edited
// in place or given a second name in between drops the whole closure.
func TestSeatbeltLibrariesFileChangedDuringWalk(t *testing.T) {
	for _, c := range []struct {
		name   string
		change func(t *testing.T, p string)
	}{
		{"edited in place", libAppend},
		{"given a second name", func(t *testing.T, p string) { libMust(t, os.Link(p, p+".2"), "link a second name") }},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := newLibFix(t)
			l := f.dylib(f.at("lib/libl.dylib"))
			m := f.dylib(f.at("lib/libm.dylib"))
			exe := f.exe(f.at("bin/prog"), nil, l, m, l)
			got, _ := runLibs(t, context.Background(), f.scope(exe), nil)
			f.expect(got, []string{l, m}, nil)
			changed := false
			got, _ = runLibs(t, context.Background(), f.scope(exe), func(p string) {
				if p == m && !changed {
					changed = true
					c.change(t, l)
				}
			})
			if !changed {
				t.Fatal("the walk never opened the second library")
			}
			libEmpty(t, got)
		})
	}
}

// TestSeatbeltLibrariesNameWork: a name that can make no candidate
// (relative, or an unsupported @ token) charges no attempt, so any number
// of them leaves an eligible library granted; an image that adds no usable
// run path shares its loader's frame, so an @rpath search never walks an
// empty one; and an ended context stops the walk before the next name.
func TestSeatbeltLibrariesNameWork(t *testing.T) {
	t.Run("8193 names that make no candidate", func(t *testing.T) {
		f := newLibFix(t)
		ctl := f.dylib(f.at("lib/libctl.dylib"))
		var loads []string
		for i := range 8193 {
			loads = append(loads, []string{"rel/x.dylib", "@other/x.dylib"}[i%2])
		}
		got, _ := runLibs(t, context.Background(), f.scope(f.exe(f.at("bin/prog"), nil, append(loads, ctl)...)), nil)
		f.expect(got, []string{ctl}, nil)
	})
	t.Run("candidate length is summed before the candidate is built", func(t *testing.T) {
		for _, c := range []struct {
			parts []string
			fits  bool
		}{
			{[]string{strings.Repeat("d", 1000), "/", strings.Repeat("r", 23)}, true},
			{[]string{strings.Repeat("d", 1000), "/", strings.Repeat("r", 24)}, false},
			{[]string{strings.Repeat("d", 1000), strings.Repeat("r", 24)}, true},
			{[]string{strings.Repeat("d", 1000), strings.Repeat("r", 25)}, false},
		} {
			n := 0
			for _, p := range c.parts {
				n += len(p)
			}
			if seatbeltCandidateFits(c.parts...) != c.fits {
				t.Errorf("a candidate of %d bytes in %d parts: fits = %v; want %v", n, len(c.parts), !c.fits, c.fits)
			}
		}
	})
	t.Run("an image without usable run paths shares its loader's frame", func(t *testing.T) {
		w := &seatbeltLibraryWalk{exeDir: "/exe"}
		loader := &seatbeltRpathFrame{own: []string{"/loader"}}
		for i, rpaths := range [][]string{nil, {"lib", "@rpath/x", "@other"}} {
			img := &seatbeltLibraryImage{path: "/l/libl.dylib", loads: machoLoads{rpaths: rpaths}, frame: loader}
			if w.frame(img, "/l") != loader {
				t.Errorf("image %d got a frame of its own", i)
			}
		}
		img := &seatbeltLibraryImage{path: "/l/libl.dylib", loads: machoLoads{rpaths: []string{"lib", "@loader_path/../lib"}}, frame: loader}
		if fr := w.frame(img, "/l"); fr == loader || fr.parent != loader || !slices.Equal(fr.own, []string{"/l/../lib"}) {
			t.Error("an image with a usable run path did not get its own frame over its loader's")
		}
	})
	t.Run("context ended between names", func(t *testing.T) {
		dir := canonTempDirT(t)
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		lstat := seatbeltLstat
		t.Cleanup(func() { seatbeltLstat = lstat })
		seatbeltLstat = func(p string) (os.FileInfo, error) {
			cancel()
			return lstat(p)
		}
		w := &seatbeltLibraryWalk{ctx: ctx, exeDir: dir}
		img := &seatbeltLibraryImage{path: dir + "/prog",
			loads: machoLoads{libraries: []string{"@rpath/a.dylib", "@rpath/b.dylib"}},
			frame: &seatbeltRpathFrame{own: []string{dir + "/r"}}}
		if err := w.image(img); err == nil {
			t.Error("the walk went on after its context ended")
		}
		if w.attempts != 1 {
			t.Errorf("the walk charged %d attempts; want 1, none after the context ended", w.attempts)
		}
	})
}

// TestSeatbeltLibrariesUnchangedDirectories: a route's folders are
// compared by identity only. Files created and removed beside a route
// leave unchanged true; a folder the route passes, replaced by a new one,
// makes it false though every file is untouched.
func TestSeatbeltLibrariesUnchangedDirectories(t *testing.T) {
	ctx := context.Background()
	build := func(t *testing.T) (*libFix, seatbeltLibraries) {
		f := newLibFix(t)
		lib := f.dylib(f.at("lib/libx.dylib"))
		libMust(t, os.MkdirAll(f.at("side"), 0o755), "make a route folder")
		spelled := f.tree + "/side/../lib/libx.dylib"
		got, _ := runLibs(t, ctx, f.scope(f.exe(f.at("bin/prog"), nil, spelled)), nil)
		f.expect(got, []string{lib}, nil)
		if r := libRouteOf(got, spelled); r == nil || !libHasNode(r, f.tree+"/side", "") {
			t.Fatal("the route does not pass its side folder")
		}
		return f, got
	}
	t.Run("files created and removed beside the route", func(t *testing.T) {
		f, got := build(t)
		for _, dir := range []string{f.tree + "/lib", f.tree + "/side", f.tree} {
			libMust(t, os.WriteFile(dir+"/unrelated", nil, 0o644), "create an unrelated file")
			libMust(t, os.Remove(dir+"/unrelated"), "remove an unrelated file")
		}
		libMust(t, os.WriteFile(f.tree+"/lib/kept", nil, 0o644), "create an unrelated file")
		if ok := got.unchanged(ctx); !ok {
			t.Errorf("unchanged = %v after unrelated files came and went; want true", ok)
		}
	})
	t.Run("route folder replaced by a new one", func(t *testing.T) {
		f, got := build(t)
		libMust(t, os.Mkdir(f.tree+"/side.new", 0o755), "make the replacement folder")
		libMust(t, unix.RenamexNp(f.tree+"/side.new", f.tree+"/side", unix.RENAME_SWAP), "swap the replacement in")
		if ok := got.unchanged(ctx); ok {
			t.Errorf("unchanged = %v after a route folder was replaced; want false", ok)
		}
	})
}
