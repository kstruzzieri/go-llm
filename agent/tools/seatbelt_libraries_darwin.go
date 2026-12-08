//go:build darwin

package tools

// The Seatbelt linked-library walk (#923): which non-system library files
// the approved program loads, so the profile can grant each as one read-only
// file literal and each link on the way a metadata literal.
//
// A program can name any path as a library, so this is a read oracle unless
// every literal meets the design's limits whatever dyld later does: no route
// through the workspace, the scratch source, the temp base, the data-volume
// root or an excluded store, by spelling or by identity (limit 1, and limit
// 2's exclusions); a granted file is a single-named, regular MH_DYLIB for
// this CPU's plain slice with one install name, checked on the descriptor
// the parse reads (limit 2); and the work is bounded (limit 3). Where the
// walk and dyld differ, the walk may add a literal that still meets them or
// miss one; it never widens one. Refusals are silent: nothing here formats
// a path, a load name or file content.

import (
	"context"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"

	"golang.org/x/sys/unix"
)

// Work bounds of one walk (limit 3), each charged before the work it
// counts. seatbeltLibraryMaxRpaths (per image) is the reader's, in macho.go.
const (
	// seatbeltLibraryMaxImages caps the images opened, the program included.
	seatbeltLibraryMaxImages = 512
	// seatbeltLibraryMaxAttempts caps the candidates tried, misses and
	// duplicates included.
	seatbeltLibraryMaxAttempts = 8192
	// seatbeltLibraryMaxCommandBytes caps the load-command bytes read
	// across the walk.
	seatbeltLibraryMaxCommandBytes = 16 << 20
	// seatbeltLibraryMaxNodes caps the route nodes (directories, links,
	// leaves) the walk observes across one call, on every route, found,
	// missed or refused, each charged as its Lstat returns, before it is
	// checked or stamped. It bounds work and memory: a route of a
	// 1024-byte spelling and 40 hops of 1024-byte targets can still
	// observe ~21k nodes.
	seatbeltLibraryMaxNodes = 1 << 16
)

// seatbeltLibraryMaxPath caps a spelling the walk resolves, checked before
// a candidate is built, and a link target it follows, checked by the
// shared walk before the target is followed: darwin's MAXPATHLEN, past
// which dyld cannot open a path either. A longer one refuses that candidate
// only.
const seatbeltLibraryMaxPath = unix.PathMax

// errSeatbeltLibraryWalkChanged ends a walk that saw one spelling resolve two
// ways, or a library it had checked look different when reached again:
// nothing it found can be trusted, since only one observation could be
// checked again. Internal: never shown.
var errSeatbeltLibraryWalkChanged = errors.New("tools: seatbelt library walk saw the filesystem change")

// seatbeltLibraryOpenFlags open an image read only, without blocking on a
// FIFO or device that took the name after the walk looked, without passing
// the descriptor to a child, and refusing a link in any component.
const seatbeltLibraryOpenFlags = unix.O_RDONLY | unix.O_NONBLOCK | unix.O_CLOEXEC | workspaceNoFollowAny

// seatbeltLibraryOpen opens an image and seatbeltLibraryClose closes it;
// test seams.
var (
	seatbeltLibraryOpen  = unix.Open
	seatbeltLibraryClose = (*os.File).Close
)

// seatbeltDataVolume is the data-volume root: no route goes through it, by
// any spelling, so the alias never reaches a file.
const seatbeltDataVolume = "/System/Volumes/Data"

// seatbeltLibraryScope is what one walk needs from the command: the
// approved spelling, its target and identity, the places a route may not
// touch (the workspace, the scratch source's identity, the canonical temp
// base, and home's exclusions under getenv), the canonical reviewed system
// roots, the read roots (system plus declared), and the metadata literals
// today's profile already has (knownLinks).
type seatbeltLibraryScope struct {
	exeSpelled, canonExe string
	exeIdentity          os.FileInfo
	workspaceRoot        string
	rootIdentity         os.FileInfo
	tempBase             string
	systemRoots          []string
	readRoots            []string
	home                 string
	getenv               func(string) string
	knownLinks           map[string]bool
}

// seatbeltLibraryStamp is one node as a walk saw it. A directory carries
// its identity only: device, inode and, implicitly, its type (its stamp
// alone has a zero link count). Creating or removing any entry in it
// changes its link count, size and times without changing which nodes a
// route through it reaches, and every node the route does reach is stamped
// itself; a directory replaced by another has a new identity. Anything
// else also carries its link count, size, times and, for a link, its
// target text.
type seatbeltLibraryStamp struct {
	path            string
	dev, ino, nlink uint64
	size            int64
	mtime, ctime    syscall.Timespec
	target          string // links only
}

// seatbeltLibraryRoute is one spelling the walk resolved and that
// contributed to a retained grant: every node it observed before the leaf,
// in order, and the leaf, stamped from the descriptor the parse read (from
// its Lstat for a leaf under a reviewed system root, which is not read).
type seatbeltLibraryRoute struct {
	spelled string
	nodes   []seatbeltLibraryStamp
	leaf    seatbeltLibraryStamp
}

// seatbeltLibraries is one walk's result: the file literals, the link
// literals and the routes unchanged re-walks. The zero value grants nothing.
type seatbeltLibraries struct {
	scope  seatbeltLibraryScope
	files  []string
	links  []string
	routes []seatbeltLibraryRoute
}

// seatbeltFileKey is a file's identity: device and inode.
type seatbeltFileKey struct{ dev, ino uint64 }

func seatbeltKeyOf(fi os.FileInfo) (seatbeltFileKey, bool) {
	if fi == nil {
		return seatbeltFileKey{}, false
	}
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		return seatbeltFileKey{}, false
	}
	return seatbeltFileKey{uint64(st.Dev), st.Ino}, true
}

// seatbeltStampOf stamps a node whose key seatbeltKeyOf could take.
func seatbeltStampOf(p string, fi os.FileInfo, target string) seatbeltLibraryStamp {
	st := fi.Sys().(*syscall.Stat_t)
	s := seatbeltLibraryStamp{path: p, dev: uint64(st.Dev), ino: st.Ino}
	if fi.IsDir() {
		return s
	}
	s.nlink, s.size, s.mtime, s.ctime, s.target = uint64(st.Nlink), st.Size, st.Mtimespec, st.Ctimespec, target
	return s
}

// seatbeltLibraryBlocked is the places no route may touch: each spelling,
// kept whether or not it exists, and the identity of each that exists, a
// symlinked entry's link and target both.
type seatbeltLibraryBlocked struct {
	spellings []string
	ids       map[seatbeltFileKey]bool
}

// newSeatbeltLibraryBlocked builds the blocked set for s: its workspace,
// the scratch source's identity, its temp base, the data-volume root and
// every toolchainExclusions entry of its home. A missing entry keeps only
// its spelling. No absolute home, an unusable scope, an exclusion error or
// any other stat error means no grants (false).
func newSeatbeltLibraryBlocked(s seatbeltLibraryScope) (seatbeltLibraryBlocked, bool) {
	if !filepath.IsAbs(s.home) || s.getenv == nil || !posixCleanAbs(s.workspaceRoot) || !posixCleanAbs(s.tempBase) {
		return seatbeltLibraryBlocked{}, false
	}
	excluded, err := toolchainExclusions(s.home, s.getenv)
	if err != nil {
		return seatbeltLibraryBlocked{}, false
	}
	b := seatbeltLibraryBlocked{ids: map[seatbeltFileKey]bool{}}
	if s.rootIdentity != nil {
		k, ok := seatbeltKeyOf(s.rootIdentity)
		if !ok {
			return seatbeltLibraryBlocked{}, false
		}
		b.ids[k] = true
	}
	for _, p := range append([]string{s.workspaceRoot, s.tempBase, seatbeltDataVolume}, excluded...) {
		b.spellings = append(b.spellings, p)
		for _, stat := range []func(string) (os.FileInfo, error){os.Lstat, os.Stat} {
			fi, err := stat(p)
			if errors.Is(err, fs.ErrNotExist) {
				continue
			}
			k, ok := seatbeltKeyOf(fi)
			if err != nil || !ok {
				return seatbeltLibraryBlocked{}, false
			}
			b.ids[k] = true
		}
	}
	return b, true
}

// refuses reports whether node n is or lies under a blocked spelling, or is
// a blocked object. A node whose identity cannot be read is refused.
func (b seatbeltLibraryBlocked) refuses(n seatbeltWalkNode) bool {
	for _, s := range b.spellings {
		if pathCovers(s, n.path) {
			return true
		}
	}
	k, ok := seatbeltKeyOf(n.info)
	return !ok || b.ids[k]
}

// seatbeltLibraryFound is a route that ended on a regular file.
type seatbeltLibraryFound struct {
	nodes []seatbeltLibraryStamp // every node before the leaf, in order
	links []string               // the links among them
	leaf  seatbeltWalkNode
}

// seatbeltLibraryRouteTo walks spelled (seatbeltWalkLinks) with every node
// checked against b, and ctx alive, before the walk uses it. A missing
// component returns the walk's error (fs.ErrNotExist); a refusal, any other
// error (a link target longer than seatbeltLibraryMaxPath among them), a
// spelling longer than that or a leaf that is not a regular file returns an
// error that is not. Each node the walk observes is charged to nodes as its
// Lstat returns, before it is checked or kept, whether the route then finds
// a file, misses or is refused: once none is left the walk stops with
// errSeatbeltLibraryBudget, never read as a refusal.
func seatbeltLibraryRouteTo(ctx context.Context, b seatbeltLibraryBlocked, spelled string, nodes *int) (seatbeltLibraryFound, error) {
	if len(spelled) > seatbeltLibraryMaxPath {
		return seatbeltLibraryFound{}, errSeatbeltWalkRefused
	}
	var seen []seatbeltWalkNode
	spent := false
	links, leaf, err := seatbeltWalkLinks(spelled, func(n seatbeltWalkNode) error {
		if *nodes == 0 {
			spent = true
			return errSeatbeltLibraryBudget
		}
		*nodes--
		if ctx.Err() != nil || b.refuses(n) {
			return errSeatbeltWalkRefused
		}
		seen = append(seen, n)
		return nil
	})
	if spent {
		return seatbeltLibraryFound{}, errSeatbeltLibraryBudget
	}
	if err != nil {
		return seatbeltLibraryFound{}, err
	}
	// A regular leaf is always the last node observed: only a directory
	// takes a further component, ".", ".." or a trailing slash.
	if !leaf.info.Mode().IsRegular() || seen[len(seen)-1].path != leaf.path {
		return seatbeltLibraryFound{}, errSeatbeltWalkRefused
	}
	f := seatbeltLibraryFound{leaf: leaf}
	j := 0 // seen holds the links in the order the walk returned them
	for _, n := range seen[:len(seen)-1] {
		target := ""
		if n.info.Mode()&os.ModeSymlink != 0 {
			target = links[j].target
			f.links = append(f.links, n.path)
			j++
		}
		f.nodes = append(f.nodes, seatbeltStampOf(n.path, n.info, target))
	}
	return f, nil
}

// seatbeltRpathFrame is one image's expanded LC_RPATH entries, pointing at
// its loader's frame: an @rpath search walks it, then its parents.
type seatbeltRpathFrame struct {
	own    []string
	parent *seatbeltRpathFrame
}

// seatbeltLibraryImage is one image queued for its load commands.
type seatbeltLibraryImage struct {
	path     string // its resolved path
	loads    machoLoads
	frame    *seatbeltRpathFrame // its loader's
	route    seatbeltLibraryRoute
	parent   *seatbeltLibraryImage // its loader
	recorded bool                  // its route is in the result
}

// seatbeltLibraryVerdict is one library file's checks, kept by resolved
// path so a duplicate reached again is neither reopened nor recharged.
type seatbeltLibraryVerdict struct {
	key   seatbeltFileKey
	leaf  seatbeltLibraryStamp
	loads machoLoads
	ok    bool
}

type seatbeltLibraryWalk struct {
	ctx      context.Context
	s        seatbeltLibraryScope
	blocked  seatbeltLibraryBlocked
	arch     machoArch
	budget   int64
	nodes    int // route nodes left to observe
	images   int
	attempts int
	exeDir   string
	queue    []*seatbeltLibraryImage
	queued   map[seatbeltFileKey]bool
	checked  map[string]seatbeltLibraryVerdict
	files    []string
	links    []string
	granted  map[string]bool
	routes   []seatbeltLibraryRoute
	routed   map[string]int // a recorded spelling's index in routes
}

// seatbeltLinkedLibraries walks the approved program's library closure
// breadth first (spec 8.1) and returns the files and links to grant with
// the routes that led to them. It never fails: a refusal drops what it
// refuses, and a work bound, an ended ctx or a change seen during the walk
// (errSeatbeltLibraryWalkChanged) drops everything (the zero value). A program
// under a reviewed system root is not read at all.
func seatbeltLinkedLibraries(ctx context.Context, s seatbeltLibraryScope) seatbeltLibraries {
	if seatbeltUnderAny(seatbeltDefaultSystemRoots, s.canonExe) || seatbeltUnderAny(s.systemRoots, s.canonExe) {
		return seatbeltLibraries{}
	}
	blocked, ok := newSeatbeltLibraryBlocked(s)
	if !ok || s.exeIdentity == nil || !strings.HasPrefix(s.exeSpelled, "/") {
		return seatbeltLibraries{}
	}
	w := &seatbeltLibraryWalk{
		ctx: ctx, s: s, blocked: blocked, arch: hostMachOArch(), budget: seatbeltLibraryMaxCommandBytes, nodes: seatbeltLibraryMaxNodes,
		exeDir: filepath.Dir(s.canonExe), queued: map[seatbeltFileKey]bool{},
		checked: map[string]seatbeltLibraryVerdict{}, granted: map[string]bool{}, routed: map[string]int{},
	}
	if err := w.program(); err != nil {
		return seatbeltLibraries{}
	}
	for len(w.queue) > 0 {
		img := w.queue[0]
		w.queue = w.queue[1:]
		if err := w.image(img); err != nil {
			return seatbeltLibraries{}
		}
	}
	if ctx.Err() != nil || len(w.files)+len(w.links) == 0 {
		return seatbeltLibraries{}
	}
	return seatbeltLibraries{scope: s, files: w.files, links: w.links, routes: w.routes}
}

// program walks the approved spelling, which must end at canonExe and the
// approved object, and queues the program when it reads as an MH_EXECUTE
// with one name and no LC_DYLD_ENVIRONMENT. Only a work bound is an error.
func (w *seatbeltLibraryWalk) program() error {
	f, err := seatbeltLibraryRouteTo(w.ctx, w.blocked, w.s.exeSpelled, &w.nodes)
	if errors.Is(err, errSeatbeltLibraryBudget) {
		return err
	}
	if err != nil || f.leaf.path != w.s.canonExe || !os.SameFile(f.leaf.info, w.s.exeIdentity) {
		return nil
	}
	loads, leaf, ok, err := w.read(f.leaf, machoFileExecute)
	if err != nil || !ok || loads.dyldEnvironment {
		return err
	}
	k, _ := seatbeltKeyOf(f.leaf.info)
	w.queued[k] = true
	w.queue = append(w.queue, &seatbeltLibraryImage{path: f.leaf.path, loads: loads,
		route: seatbeltLibraryRoute{spelled: w.s.exeSpelled, nodes: f.nodes, leaf: leaf}})
	return nil
}

// image resolves each of img's load names in order, against the frame its
// run paths make, checking ctx before each name.
func (w *seatbeltLibraryWalk) image(img *seatbeltLibraryImage) error {
	if err := w.ctx.Err(); err != nil {
		return err
	}
	dir := filepath.Dir(img.path)
	f := w.frame(img, dir)
	for _, name := range img.loads.libraries {
		if err := w.ctx.Err(); err != nil {
			return err
		}
		if err := w.resolve(img, f, dir, name); err != nil {
			return err
		}
	}
	return nil
}

// frame expands img's run paths once, into the frame its dependencies
// inherit over its loader's. An image that adds no usable entry shares its
// loader's frame, so an @rpath search never walks an empty one.
func (w *seatbeltLibraryWalk) frame(img *seatbeltLibraryImage, dir string) *seatbeltRpathFrame {
	var own []string
	for _, r := range img.loads.rpaths {
		if base, rest, ok := seatbeltExpandLoader(r, dir, w.exeDir); ok {
			own = append(own, base+rest)
		}
	}
	if len(own) == 0 {
		return img.frame
	}
	return &seatbeltRpathFrame{own: own, parent: img.frame}
}

// seatbeltExpandLoader splits p into the folder a leading @loader_path
// (dir) or @executable_path (exeDir), bare or followed by "/", stands for
// and the rest; an absolute path is "" and itself. Anything else (relative,
// or another @ token) is not a candidate. The caller joins the two, and
// never cleans them: the walk applies ".." after the links before it.
func seatbeltExpandLoader(p, dir, exeDir string) (base, rest string, ok bool) {
	for _, x := range [...]struct{ prefix, dir string }{{"@loader_path", dir}, {"@executable_path", exeDir}} {
		if rest, ok := strings.CutPrefix(p, x.prefix); ok && (rest == "" || rest[0] == '/') {
			return x.dir, rest, true
		}
	}
	return "", p, strings.HasPrefix(p, "/")
}

// resolve tries name's candidates in order, each charged as an attempt
// before it is built or looked up: @rpath/ walks f's entries, then each
// parent frame's; any other name that is a candidate is one. A name that
// can make no candidate charges nothing; a candidate longer than
// seatbeltLibraryMaxPath is refused before it is built. It stops at the first found file
// or at any refusal; only a work bound, an ended context or a change seen
// during the walk is an error.
func (w *seatbeltLibraryWalk) resolve(img *seatbeltLibraryImage, f *seatbeltRpathFrame, dir, name string) error {
	if rest, ok := strings.CutPrefix(name, "@rpath/"); ok {
		for fr := f; fr != nil; fr = fr.parent {
			for _, d := range fr.own {
				if err := w.charge(); err != nil {
					return err
				}
				if !seatbeltCandidateFits(d, "/", rest) {
					return nil // refused: the name's search ends
				}
				if done, err := w.try(img, f, d+"/"+rest); done || err != nil {
					return err
				}
			}
		}
		return nil
	}
	base, rest, ok := seatbeltExpandLoader(name, dir, w.exeDir)
	if !ok {
		return nil
	}
	if err := w.charge(); err != nil {
		return err
	}
	if !seatbeltCandidateFits(base, rest) {
		return nil
	}
	_, err := w.try(img, f, base+rest)
	return err
}

// seatbeltCandidateFits reports whether the candidate parts join into is at
// most seatbeltLibraryMaxPath bytes, without building it.
func seatbeltCandidateFits(parts ...string) bool {
	n := 0
	for _, p := range parts {
		n += len(p)
	}
	return n <= seatbeltLibraryMaxPath
}

func (w *seatbeltLibraryWalk) charge() error {
	if w.attempts == seatbeltLibraryMaxAttempts {
		return errSeatbeltLibraryBudget
	}
	w.attempts++
	return nil
}

// try resolves one candidate c of a load name of img, whose frame is f.
// done reports that the name's search ends here: a found file, granted or
// not, or a refusal; only a missing component moves on.
func (w *seatbeltLibraryWalk) try(img *seatbeltLibraryImage, f *seatbeltRpathFrame, c string) (done bool, err error) {
	if err := w.ctx.Err(); err != nil {
		return true, err
	}
	// A lexical match only withholds: the shared cache or a system library.
	if w.systemRoot(c) {
		return true, nil
	}
	found, err := seatbeltLibraryRouteTo(w.ctx, w.blocked, c, &w.nodes)
	if errors.Is(err, errSeatbeltLibraryBudget) {
		return true, err
	}
	if err != nil {
		return !errors.Is(err, fs.ErrNotExist), nil
	}
	if !seatbeltLibraryLiteral(found.leaf.path) {
		return true, nil
	}
	// A link the read roots cover, or whose literal today's profile already
	// has (knownLinks: on the approved spelling's chain, say), adds nothing,
	// so it is not staged and does not make this route one admission
	// re-walks. An image found this way is still queued; should its
	// dependencies earn a literal, grant records its route then, as theirs.
	var links []string
	for _, l := range found.links {
		if !seatbeltLibraryLiteral(l) {
			return true, nil
		}
		if !w.systemRoot(l) && !seatbeltUnderAny(w.s.readRoots, l) && !w.s.knownLinks[l] {
			links = append(links, l)
		}
	}
	route := seatbeltLibraryRoute{spelled: c, nodes: found.nodes}
	if w.systemRoot(found.leaf.path) {
		if len(links) > 0 {
			route.leaf = seatbeltStampOf(found.leaf.path, found.leaf.info, "")
			return true, w.grant(img, route, "", links)
		}
		return true, nil
	}
	v, err := w.checkLibrary(found.leaf)
	if err != nil || !v.ok {
		return true, err
	}
	route.leaf = v.leaf
	file := found.leaf.path
	if seatbeltUnderAny(w.s.readRoots, file) {
		file = "" // a declared root already reads it; its dependencies still need checking
	}
	var next *seatbeltLibraryImage
	if !w.queued[v.key] {
		w.queued[v.key] = true
		next = &seatbeltLibraryImage{path: found.leaf.path, loads: v.loads, frame: f, route: route, parent: img}
		w.queue = append(w.queue, next)
	}
	if file != "" || len(links) > 0 {
		if next != nil {
			next.recorded = true
		}
		return true, w.grant(img, route, file, links)
	}
	return true, nil
}

func (w *seatbeltLibraryWalk) systemRoot(p string) bool {
	return seatbeltUnderAny(seatbeltDefaultSystemRoots, p) || seatbeltUnderAny(w.s.systemRoots, p)
}

// seatbeltLibraryLiteral reports whether the builder would accept p as a
// literal: a clean absolute path of valid UTF-8 with no control characters,
// not a broad root, quotable.
func seatbeltLibraryLiteral(p string) bool {
	_, err := seatbeltAllowancePath("library", p)
	return toolchainPath(p) && err == nil
}

func seatbeltUnderAny(roots []string, p string) bool {
	return slices.ContainsFunc(roots, func(r string) bool { return pathCovers(r, p) })
}

// checkLibrary reads a library file once per resolved path: a regular MH_DYLIB
// with one name and one install name. A file it passed must look the same
// whenever it is reached again (errSeatbeltLibraryWalkChanged otherwise); a
// refusal is kept for the same identity, since reusing one never widens.
func (w *seatbeltLibraryWalk) checkLibrary(leaf seatbeltWalkNode) (seatbeltLibraryVerdict, error) {
	k, _ := seatbeltKeyOf(leaf.info)
	if v, ok := w.checked[leaf.path]; ok {
		switch {
		case v.ok && seatbeltStampOf(leaf.path, leaf.info, "") != v.leaf:
			return seatbeltLibraryVerdict{}, errSeatbeltLibraryWalkChanged
		case v.ok || v.key == k:
			return v, nil
		}
	}
	loads, stamp, ok, err := w.read(leaf, machoFileDylib)
	if err != nil {
		return seatbeltLibraryVerdict{}, err
	}
	v := seatbeltLibraryVerdict{key: k, leaf: stamp, loads: loads, ok: ok && loads.idDylibs == 1}
	w.checked[leaf.path] = v
	return v, nil
}

// read opens the walk's leaf (charged as an image first) and parses it
// (parse). A descriptor that does not close cleanly refuses the file, and a
// work bound met while parsing still ends the walk. It returns the loads
// and the descriptor's stamp; ok false refuses the file; only a work bound
// is an error.
func (w *seatbeltLibraryWalk) read(leaf seatbeltWalkNode, want uint32) (machoLoads, seatbeltLibraryStamp, bool, error) {
	var none seatbeltLibraryStamp
	if w.images == seatbeltLibraryMaxImages {
		return machoLoads{}, none, false, errSeatbeltLibraryBudget
	}
	w.images++
	fd, err := seatbeltLibraryOpen(leaf.path, seatbeltLibraryOpenFlags, 0)
	if err != nil {
		return machoLoads{}, none, false, nil
	}
	f := os.NewFile(uintptr(fd), "")
	loads, stamp, ok, err := w.parse(f, leaf, want)
	if seatbeltLibraryClose(f) != nil {
		ok = false
	}
	if !ok {
		return machoLoads{}, none, false, err
	}
	return loads, stamp, true, nil
}

// parse requires the opened f to be a regular file with one name and the
// leaf's identity, and parses this CPU's plain slice, which must be of file
// type want, through a section reader over the size f reports.
func (w *seatbeltLibraryWalk) parse(f *os.File, leaf seatbeltWalkNode, want uint32) (machoLoads, seatbeltLibraryStamp, bool, error) {
	var none seatbeltLibraryStamp
	fi, err := f.Stat()
	if err != nil || !fi.Mode().IsRegular() || !os.SameFile(fi, leaf.info) {
		return machoLoads{}, none, false, nil
	}
	if st, ok := fi.Sys().(*syscall.Stat_t); !ok || st.Nlink != 1 {
		return machoLoads{}, none, false, nil
	}
	loads, err := readMachOLoads(io.NewSectionReader(f, 0, fi.Size()), fi.Size(), w.arch, &w.budget)
	if errors.Is(err, errSeatbeltLibraryBudget) {
		return machoLoads{}, none, false, err
	}
	if err != nil || loads.fileType != want {
		return machoLoads{}, none, false, nil
	}
	return loads, seatbeltStampOf(leaf.path, fi, ""), true, nil
}

// grant stages a file literal (when file is set) and link literals, and
// records route and every route that led to it: img's, and its loaders' up
// to the program.
func (w *seatbeltLibraryWalk) grant(img *seatbeltLibraryImage, route seatbeltLibraryRoute, file string, links []string) error {
	if file != "" && !w.granted[file] {
		w.granted[file] = true
		w.files = append(w.files, file)
	}
	for _, l := range links {
		if !w.granted[l] {
			w.granted[l] = true
			w.links = append(w.links, l)
		}
	}
	if err := w.record(route); err != nil {
		return err
	}
	for x := img; x != nil && !x.recorded; x = x.parent {
		x.recorded = true
		if err := w.record(x.route); err != nil {
			return err
		}
	}
	return nil
}

// record keeps r, once per spelling. A spelling already kept must have
// resolved the same way, the same nodes in order and the same leaf, or
// unchanged would check one route while the result kept what both found
// (errSeatbeltLibraryWalkChanged).
func (w *seatbeltLibraryWalk) record(r seatbeltLibraryRoute) error {
	if i, ok := w.routed[r.spelled]; ok {
		if !slices.Equal(w.routes[i].nodes, r.nodes) || w.routes[i].leaf != r.leaf {
			return errSeatbeltLibraryWalkChanged
		}
		return nil
	}
	w.routed[r.spelled] = len(w.routes)
	w.routes = append(w.routes, r)
	return nil
}

// unchanged rebuilds the blocked set from l's scope (so a retargeted
// exclusion is seen) and walks every route again, checking ctx at every
// lookup: each must observe the same nodes in the same order with the same
// stamps and end on the same leaf, so a route's re-walk is charged the
// nodes it recorded, its leaf included, and stops past them. No routes:
// nothing to check.
func (l seatbeltLibraries) unchanged(ctx context.Context) bool {
	if ctx.Err() != nil {
		return false
	}
	if len(l.routes) == 0 {
		return true
	}
	b, ok := newSeatbeltLibraryBlocked(l.scope)
	if !ok {
		return false
	}
	for _, r := range l.routes {
		left := len(r.nodes) + 1
		f, err := seatbeltLibraryRouteTo(ctx, b, r.spelled, &left)
		if err != nil || !slices.Equal(f.nodes, r.nodes) || seatbeltStampOf(f.leaf.path, f.leaf.info, "") != r.leaf {
			return false
		}
	}
	return ctx.Err() == nil
}
