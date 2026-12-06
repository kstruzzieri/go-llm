//go:build darwin

package tools

// The macOS workspace walks read through the pinned root (#885). macOS has no
// /proc/self/fd path to the pin, so this view resolves every path the walks
// spell under the root from a fresh duplicate of the pin, one descent per
// lookup, never following a symbolic link. A name that leaves the root, by
// prefix or by "..", is refused before any lookup.

import (
	"bytes"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"sort"
	"strings"
	"syscall"
	"unicode/utf8"
	"unsafe"

	"golang.org/x/sys/unix"
)

// errPinOutside refuses a path that is not spelled under the view's root.
var errPinOutside = errors.New("path is outside the pinned workspace")

// The object directory override's diagnostics; none names a path.
var (
	errObjectsAmbiguous = errors.New("could not establish that the Git object directory is inside the workspace")
	//nolint:staticcheck // ST1005: shown as a sentence; Git is a proper noun
	errObjectsOutside = errors.New("Git object directory set by GIT_OBJECT_DIRECTORY is outside the workspace")
	errObjectsEscape  = errors.New("the configured Git object directory leaves the workspace")
	errObjectsSymlink = errors.New("the configured Git object directory crosses a symbolic link")
)

// errCaseRuleUnknown is a volume that did not say whether it ignores case.
var errCaseRuleUnknown = errors.New("the volume did not report whether it ignores case")

// pcCaseSensitive is _PC_CASE_SENSITIVE (sys/unistd.h): 0 for a volume that
// ignores case, positive for one that does not.
const pcCaseSensitive = 11

// pinRootView reads the workspace relative to its pin. It borrows the pin:
// the caller closes it, after which every lookup fails. Its pointer is the
// view's identity.
type pinRootView struct {
	pin  *os.File
	root string
	fd   gitFDOps
	dir  dirSys   // the listing's own reads; its duplicate and close go through fd
	acl  aclFDOps // the holder's ACL read and setter, on descriptors the view opened
	// spellings are the root's proven absolute spellings, by component: the
	// admitted one and the kernel's own path for the pin, read twice alike
	// when the view was made (ObjectSearch).
	spellings [][]string
}

// newPinRootView is the view that reads root, spelled as root, through pin.
func newPinRootView(pin *os.File, root string) sandboxRootView {
	v := &pinRootView{pin: pin, root: root, fd: pathFDOps, dir: sysDir, acl: sysACL}
	v.dir.dup = func(fd int) (int, error) { return v.fd.dup(fd) }
	v.dir.closeFD = func(fd int) error { return v.fd.closeFD(fd) }
	v.fd.list = func(f *os.File, emit func(string, uint8)) error { return v.dir.read(f, emit) }
	if filepath.IsAbs(root) {
		v.spellings = append(v.spellings, pathComps(root))
	}
	if rc, err := pin.SyscallConn(); err == nil {
		var first, second string
		var err1, err2 error
		if rc.Control(func(fd uintptr) {
			first, err1 = fcntlGetPath(int(fd))
			second, err2 = fcntlGetPath(int(fd))
		}) == nil && err1 == nil && err2 == nil && first == second && filepath.IsAbs(first) {
			if k := pathComps(first); len(v.spellings) == 0 || !slices.Equal(k, v.spellings[0]) {
				v.spellings = append(v.spellings, k)
			}
		}
	}
	return v
}

// fcntlGetPath is fcntl(F_GETPATH) on fd: the path the kernel now records for
// it, each name in its stored case. The kernel writes through the buffer's
// address, so the buffer is a heap object (getPathBuf), which never moves.
func fcntlGetPath(fd int) (string, error) {
	buf := getPathBuf()
	_, err := unix.FcntlInt(uintptr(fd), unix.F_GETPATH, int(uintptr(unsafe.Pointer(buf))))
	runtime.KeepAlive(buf)
	if err != nil {
		return "", err
	}
	n := bytes.IndexByte(buf[:], 0)
	if n < 0 {
		return "", unix.ENAMETOOLONG
	}
	return string(buf[:n]), nil
}

// getPathBuf allocates F_GETPATH's buffer; not inlined, so it escapes to the
// heap.
//
//go:noinline
func getPathBuf() *[unix.PathMax]byte { return new([unix.PathMax]byte) }

// pathComps is p's components, without empty and "." ones.
func pathComps(p string) []string {
	return slices.DeleteFunc(strings.Split(p, "/"), func(c string) bool { return c == "" || c == "." })
}

// newRootStringView is the view root-string inspection reads through; a test
// replaces it to record or fail the view's operations.
var newRootStringView = newPinRootView

// openRootStringView pins root for an inspection given only its path. The
// pin is held until release, which the caller defers to its return.
func openRootStringView(root string) (view sandboxRootView, release func(), err error) {
	pin, err := pinWorkspace(root)
	if err != nil {
		return nil, nil, &fs.PathError{Op: "open", Path: root, Err: err}
	}
	return newRootStringView(pin, root), func() { _ = pin.Close() }, nil
}

func (v *pinRootView) Root() string  { return v.root }
func (v *pinRootView) FD() *gitFDOps { return &v.fd }

// rel is p's components below the root, none for the root itself. Only a
// path spelled under the root, with no empty, "." or ".." component, has
// any.
func (v *pinRootView) rel(p string) ([]string, error) {
	clean := filepath.Clean(v.root)
	if p == v.root || p == clean {
		return nil, nil
	}
	prefix := clean
	if !strings.HasSuffix(prefix, "/") {
		prefix += "/"
	}
	rest, ok := strings.CutPrefix(p, prefix)
	if !ok {
		return nil, v.refuse(p, &fs.PathError{Op: "lookup", Path: p, Err: errPinOutside})
	}
	comps := strings.Split(rest, "/")
	for _, c := range comps {
		if c == "" || c == "." || c == ".." {
			return nil, v.refuse(p, &fs.PathError{Op: "lookup", Path: p, Err: errPinOutside})
		}
	}
	return comps, nil
}

// refuse reports the refusal err of p, before any lookup, and returns it.
func (v *pinRootView) refuse(p string, err error) error {
	v.fd.refused(p, err)
	return err
}

// dupPin duplicates the pin inside its SyscallConn, so the duplicate is
// never of a number the pin no longer owns.
func (v *pinRootView) dupPin() (int, error) {
	rc, err := v.pin.SyscallConn()
	if err != nil {
		return -1, err
	}
	fd, dupErr := -1, error(nil)
	if err := rc.Control(func(pinned uintptr) { fd, dupErr = v.fd.dup(int(pinned)) }); err != nil {
		return -1, &fs.PathError{Op: "dup", Path: v.root, Err: os.ErrClosed}
	}
	if dupErr != nil {
		return -1, dupErr // the refused call's number is no descriptor of the view's
	}
	return fd, nil
}

// openDir opens for search the directory comps reach from the pin.
func (v *pinRootView) openDir(comps []string) (int, error) {
	fd, err := v.dupPin()
	if err != nil {
		return -1, err
	}
	if err := descendWithOpenat(&fd, comps, v.fd.openat, v.fd.closeFD); err != nil {
		_ = v.fd.closeFD(fd)
		return -1, err
	}
	return fd, nil
}

// statComps stats what comps reach from the pin without following a final
// symbolic link: the pin itself for none.
func (v *pinRootView) statComps(comps []string) (unix.Stat_t, error) {
	var st unix.Stat_t
	if len(comps) == 0 {
		fd, err := v.dupPin()
		if err != nil {
			return st, err
		}
		err = v.fd.fstat(fd, &st)
		_ = v.fd.closeFD(fd)
		return st, err
	}
	dir, err := v.openDir(comps[:len(comps)-1])
	if err != nil {
		return st, err
	}
	err = v.fd.fstatat(dir, comps[len(comps)-1], &st, unix.AT_SYMLINK_NOFOLLOW)
	_ = v.fd.closeFD(dir)
	return st, err
}

// reach returns errFileChanged unless comps still reach held from the pin.
func (v *pinRootView) reach(comps []string, held *unix.Stat_t) error {
	st, err := v.statComps(comps)
	if errors.Is(err, unix.ENOENT) || errors.Is(err, unix.ENOTDIR) || errors.Is(err, unix.ELOOP) {
		return errFileChanged
	}
	if err != nil {
		return err
	}
	if st.Dev != held.Dev || st.Ino != held.Ino {
		return errFileChanged
	}
	return nil
}

// pinPathError is err as a *fs.PathError for op on p, unless it is one.
func pinPathError(op, p string, err error) error {
	var pe *fs.PathError
	if errors.As(err, &pe) {
		return err
	}
	return &fs.PathError{Op: op, Path: p, Err: err}
}

// Lstat stats p from the pin without following a final symbolic link.
func (v *pinRootView) Lstat(p string) (fs.FileInfo, error) {
	comps, err := v.rel(p)
	if err != nil {
		return nil, err
	}
	st, err := v.statComps(comps)
	if err != nil {
		return nil, pinPathError("lstat", p, err)
	}
	return newPinInfo(filepath.Base(p), &st), nil
}

// LookupID identifies p from the pin without following its final symbolic
// link, and reads a link's target.
func (v *pinRootView) LookupID(p string) (gitEntryID, error) {
	comps, err := v.rel(p)
	if err != nil {
		return gitEntryID{}, err
	}
	if len(comps) == 0 {
		st, err := v.statComps(nil)
		if err != nil {
			return gitEntryID{}, pinPathError("lstat", p, err)
		}
		return gitEntryID{Dev: uint64(st.Dev), Ino: st.Ino, Mode: pinType(st.Mode)}, nil
	}
	dir, err := v.openDir(comps[:len(comps)-1])
	if err != nil {
		return gitEntryID{}, pinPathError("lstat", p, err)
	}
	defer func() { _ = v.fd.closeFD(dir) }()
	leaf := comps[len(comps)-1]
	var st unix.Stat_t
	if err := v.fd.fstatat(dir, leaf, &st, unix.AT_SYMLINK_NOFOLLOW); err != nil {
		return gitEntryID{}, pinPathError("lstat", p, err)
	}
	id := gitEntryID{Dev: uint64(st.Dev), Ino: st.Ino, Mode: pinType(st.Mode)}
	if id.Mode == fs.ModeSymlink {
		buf := make([]byte, unix.PathMax+1)
		n, err := v.fd.readlinkat(dir, leaf, buf)
		if err == nil && n > unix.PathMax {
			err = unix.ENAMETOOLONG
		}
		if err != nil {
			return gitEntryID{}, pinPathError("readlink", p, err)
		}
		id.Target = string(buf[:n])
	}
	return id, nil
}

// OpenHEAD opens p read-only and nonblocking without following a final
// symbolic link, then checks that p, from the pin, still names what it
// opened.
func (v *pinRootView) OpenHEAD(p string) (*os.File, error) {
	comps, err := v.rel(p)
	if err != nil {
		return nil, err
	}
	if len(comps) == 0 {
		return nil, &fs.PathError{Op: "open", Path: p, Err: unix.EISDIR}
	}
	dir, err := v.openDir(comps[:len(comps)-1])
	if err != nil {
		return nil, pinPathError("open", p, err)
	}
	fd, err := v.fd.openat(dir, comps[len(comps)-1], unix.O_RDONLY|unix.O_NONBLOCK|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	_ = v.fd.closeFD(dir)
	if err != nil {
		return nil, pinPathError("open", p, err)
	}
	var held unix.Stat_t
	err = v.fd.fstat(fd, &held)
	if err == nil {
		err = v.reach(comps, &held)
	}
	if err != nil {
		_ = v.fd.closeFD(fd)
		return nil, pinPathError("open", p, err)
	}
	return os.NewFile(uintptr(fd), p), nil
}

// OpenDir opens directory p for search from the pin.
func (v *pinRootView) OpenDir(p string) (int, error) {
	comps, err := v.rel(p)
	if err != nil {
		return -1, err
	}
	fd, err := v.openDir(comps)
	if err != nil {
		return -1, pinPathError("open", p, err)
	}
	return fd, nil
}

// AdminRoot recognizes a root named .git and, on a volume that ignores case,
// any ASCII spelling of it, as git's own lookup of .git finds one. The pin's
// volume answers the case rule; no answer leaves the name unclassified. (Four
// bytes that fold to .git are ASCII: no other character folds to one of its
// letters.)
func (v *pinRootView) AdminRoot(base string) (bool, error) {
	if base == ".git" {
		return true, nil
	}
	if len(base) != len(".git") || !strings.EqualFold(base, ".git") {
		return false, nil
	}
	rc, err := v.pin.SyscallConn()
	if err != nil {
		return false, &fs.PathError{Op: "pathconf", Path: v.root, Err: err}
	}
	n, qErr := -1, error(nil)
	if err := rc.Control(func(fd uintptr) { n, qErr = v.fd.pathconf(int(fd), pcCaseSensitive) }); err != nil {
		return false, &fs.PathError{Op: "pathconf", Path: v.root, Err: os.ErrClosed}
	}
	switch {
	case qErr != nil:
		return false, &fs.PathError{Op: "pathconf", Path: v.root, Err: qErr}
	case n < 0:
		return false, &fs.PathError{Op: "pathconf", Path: v.root, Err: errCaseRuleUnknown}
	}
	return n == 0, nil
}

// ObjectSearch applies Git's search test to the object directory override p
// through the pin, never by host path. p must be spelled under one of the
// root's proven spellings (spellings), component by component. A spelling
// that differs from them only by case, or in a non-ASCII name, may still name
// the workspace on a volume that folds names, which the root volume's rule
// cannot settle for its ancestors: it is reported as unestablished, as is a
// ".." among the root's own components; one shorter than a spelling, or that
// differs otherwise, is outside. Both are refused before any lookup. The rest
// of p is resolved from the pin one directory at a time with the kernel's
// search check at each, never following a symbolic link; ".." returns to the
// directory before it, after the one it leaves is checked, and may not leave
// the root. A missing, unsearchable or non-directory component is a negative
// answer, as Git's access(2) gives; the override itself may be a file Git can
// execute, unless a trailing "/" or "/." asks for a directory.
func (v *pinRootView) ObjectSearch(p string, _ *ownerAccess) (bool, error) {
	if p == "" {
		return false, nil
	}
	comps := pathComps(p)
	dirOnly := strings.HasSuffix(p, "/") || strings.HasSuffix(p, "/.")
	if !filepath.IsAbs(p) {
		return false, v.refuse(p, errObjectsAmbiguous)
	}
	var rest []string
	refusal := errObjectsOutside
	for _, s := range v.spellings {
		r, err := underSpelling(s, comps)
		if err == nil {
			rest, refusal = r, nil
			break
		}
		if err == errObjectsAmbiguous {
			refusal = err
		}
	}
	if refusal != nil {
		return false, v.refuse(p, refusal)
	}
	fd, err := v.dupPin()
	if err != nil {
		return false, err
	}
	stack := []int{fd}
	defer func() {
		for _, d := range stack {
			_ = v.fd.closeFD(d)
		}
	}()
	for i, name := range rest {
		top := stack[len(stack)-1]
		if err := v.fd.accessat(top, ".", unix.X_OK, 0); err != nil {
			return searchAnswer(err)
		}
		if name == ".." {
			if len(stack) == 1 {
				return false, errObjectsEscape
			}
			stack = stack[:len(stack)-1]
			_ = v.fd.closeFD(top)
			continue
		}
		var st unix.Stat_t
		if err := v.fd.fstatat(top, name, &st, unix.AT_SYMLINK_NOFOLLOW); err != nil {
			return searchAnswer(err)
		}
		switch st.Mode & unix.S_IFMT {
		case unix.S_IFLNK:
			return false, errObjectsSymlink
		case unix.S_IFDIR:
		default:
			if i < len(rest)-1 || dirOnly {
				return false, nil // a lookup through it, or asking for a directory, fails: ENOTDIR
			}
			return searchAnswer(v.fd.accessat(top, name, unix.X_OK, unix.AT_SYMLINK_NOFOLLOW))
		}
		child, err := v.fd.openat(top, name, workspaceSearchFlags|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
		if err != nil {
			return searchAnswer(err)
		}
		stack = append(stack, child)
		var held unix.Stat_t
		if err := v.fd.fstat(child, &held); err != nil {
			return false, err
		}
		if held.Dev != st.Dev || held.Ino != st.Ino {
			return false, errFileChanged
		}
	}
	return searchAnswer(v.fd.accessat(stack[len(stack)-1], ".", unix.X_OK, 0))
}

// underSpelling is comps below the root spelling s, or the refusal:
// errObjectsAmbiguous or errObjectsOutside (see ObjectSearch).
func underSpelling(s, comps []string) ([]string, error) {
	if len(comps) < len(s) {
		return nil, errObjectsOutside // an ancestor of the root, however spelled
	}
	if slices.Contains(comps[:len(s)], "..") {
		return nil, errObjectsAmbiguous
	}
	unsure := false
	for i, want := range s {
		switch got := comps[i]; {
		case got == want:
		case strings.EqualFold(got, want) || !isASCII(got) || !isASCII(want):
			unsure = true
		default:
			return nil, errObjectsOutside
		}
	}
	if unsure {
		return nil, errObjectsAmbiguous
	}
	return comps[len(s):], nil
}

// isASCII reports whether s is all ASCII.
func isASCII(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] >= utf8.RuneSelf {
			return false
		}
	}
	return true
}

// searchAnswer is Git's answer for a search that ended in err: yes for none,
// no for a missing, unsearchable or non-directory component, and unknown for
// anything else (a symbolic link met by O_NOFOLLOW included).
func searchAnswer(err error) (bool, error) {
	switch {
	case err == nil:
		return true, nil
	case errors.Is(err, unix.EACCES) || errors.Is(err, unix.ENOENT) || errors.Is(err, unix.ENOTDIR):
		return false, nil
	case errors.Is(err, unix.ELOOP):
		return false, errObjectsSymlink
	}
	return false, err
}

// ReadDir lists directory p, sorted by name. Each listing reads a fresh open
// description, since duplicates share a read position, and p must reach the
// listed directory from the pin both before and after it is read. A failed
// read returns no entries. An entry whose type the listing leaves unknown is
// stat'ed against the listed directory; one that has gone is left out.
func (v *pinRootView) ReadDir(p string) ([]fs.DirEntry, error) {
	comps, err := v.rel(p)
	if err != nil {
		return nil, err
	}
	var parent int
	leaf := "."
	if len(comps) == 0 {
		parent, err = v.dupPin()
	} else {
		parent, err = v.openDir(comps[:len(comps)-1])
		leaf = comps[len(comps)-1]
	}
	if err != nil {
		return nil, pinPathError("open", p, err)
	}
	listing, err := v.fd.openat(parent, leaf, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	_ = v.fd.closeFD(parent)
	if err != nil {
		return nil, pinPathError("open", p, err)
	}
	defer func() { _ = v.fd.closeFD(listing) }()
	var held unix.Stat_t
	err = v.fd.fstat(listing, &held)
	if err == nil {
		err = v.reach(comps, &held)
	}
	if err != nil {
		return nil, pinPathError("readdirent", p, err)
	}
	type listed struct {
		name string
		typ  uint8
	}
	var ls []listed
	if err := v.dir.readFD(listing, func(name string, typ uint8) { ls = append(ls, listed{name, typ}) }); err != nil {
		return nil, pinPathError("readdirent", p, err) // never a partial batch
	}
	sort.Slice(ls, func(i, j int) bool { return ls[i].name < ls[j].name })
	entries := make([]fs.DirEntry, 0, len(ls))
	for _, l := range ls {
		typ, known := direntType(l.typ)
		if !known {
			var st unix.Stat_t
			if err := v.fd.fstatat(listing, l.name, &st, unix.AT_SYMLINK_NOFOLLOW); err != nil {
				if errors.Is(err, unix.ENOENT) {
					continue
				}
				return nil, pinPathError("lstat", filepath.Join(p, l.name), err)
			}
			typ = pinType(st.Mode)
		}
		entries = append(entries, &pinDirEntry{v: v, path: filepath.Join(p, l.name), parent: comps,
			dev: held.Dev, ino: held.Ino, name: l.name, typ: typ})
	}
	if err := v.reach(comps, &held); err != nil {
		return nil, pinPathError("readdirent", p, err)
	}
	return entries, nil
}

// pinType is statType for a Darwin mode, with a whiteout typed as os.Lstat
// types it on macOS: a device.
func pinType(mode uint16) fs.FileMode {
	if mode&unix.S_IFMT == unix.S_IFWHT {
		return fs.ModeDevice
	}
	return statType(uint32(mode))
}

// direntType is the file type a directory record reports, and whether it
// reports one; a whiteout's record (DT_WHT) is not one, so it is stat'ed.
func direntType(typ uint8) (fs.FileMode, bool) {
	switch typ {
	case unix.DT_REG, unix.DT_DIR, unix.DT_LNK, unix.DT_FIFO, unix.DT_SOCK, unix.DT_CHR, unix.DT_BLK:
		return statType(uint32(typ) << 12), true // DT_x is S_IFx >> 12
	}
	return 0, false
}

// WalkDir is filepath.WalkDir through the view: start is lstat'ed, each
// directory listed by ReadDir, a listing failure reported by a second call
// for the directory, and SkipDir and SkipAll honored the same way.
func (v *pinRootView) WalkDir(start string, fn fs.WalkDirFunc) error {
	info, err := v.Lstat(start)
	if err != nil {
		err = fn(start, nil, err)
	} else {
		err = v.walkDir(start, fs.FileInfoToDirEntry(info), fn)
	}
	if err == filepath.SkipDir || err == filepath.SkipAll {
		return nil
	}
	return err
}

// walkDir is filepath's walkDir through the view.
func (v *pinRootView) walkDir(p string, d fs.DirEntry, fn fs.WalkDirFunc) error {
	if err := fn(p, d, nil); err != nil || !d.IsDir() {
		if err == filepath.SkipDir && d.IsDir() {
			err = nil
		}
		return err
	}
	entries, err := v.ReadDir(p)
	if err != nil {
		if err = fn(p, d, err); err != nil {
			if err == filepath.SkipDir && d.IsDir() {
				err = nil
			}
			return err
		}
	}
	for _, e := range entries {
		if err := v.walkDir(filepath.Join(p, e.Name()), e, fn); err != nil {
			if err == filepath.SkipDir {
				break
			}
			return err
		}
	}
	return nil
}

// pinDirEntry is one listed name. Its Info stats it the first time it is
// asked, from the pin, through a parent that is still the listed directory,
// and keeps that first result or error. It is not safe for concurrent use.
type pinDirEntry struct {
	v        *pinRootView
	path     string
	parent   []string // the listed directory's components
	dev      int32    // the listed directory's identity
	ino      uint64
	name     string
	typ      fs.FileMode
	examined bool
	info     fs.FileInfo
	err      error
}

func (e *pinDirEntry) Name() string      { return e.name }
func (e *pinDirEntry) IsDir() bool       { return e.typ.IsDir() }
func (e *pinDirEntry) Type() fs.FileMode { return e.typ }
func (e *pinDirEntry) String() string    { return fs.FormatDirEntry(e) }

func (e *pinDirEntry) Info() (fs.FileInfo, error) {
	if !e.examined {
		e.examined = true
		e.info, e.err = e.stat()
	}
	return e.info, e.err
}

// stat stats the entry through a fresh descent to its listed directory.
func (e *pinDirEntry) stat() (fs.FileInfo, error) {
	dir, err := e.v.openDir(e.parent)
	if err != nil {
		return nil, pinPathError("lstat", e.path, err)
	}
	defer func() { _ = e.v.fd.closeFD(dir) }()
	var parent, st unix.Stat_t
	if err := e.v.fd.fstat(dir, &parent); err != nil {
		return nil, pinPathError("lstat", e.path, err)
	}
	if parent.Dev != e.dev || parent.Ino != e.ino {
		return nil, pinPathError("lstat", e.path, errFileChanged)
	}
	if err := e.v.fd.fstatat(dir, e.name, &st, unix.AT_SYMLINK_NOFOLLOW); err != nil {
		return nil, pinPathError("lstat", e.path, err)
	}
	return newPinInfo(e.name, &st), nil
}

// pinInfo is a pinned lstat: the walks' mode and time mapping, with the
// link metadata the admission walk reads from Sys.
type pinInfo struct {
	workspaceEntry
	sys syscall.Stat_t
}

func (i *pinInfo) Sys() any { return &i.sys }

// Mode is the walks' mapping, with a whiteout a device as in os.Lstat.
func (i *pinInfo) Mode() fs.FileMode {
	m := i.workspaceEntry.Mode()
	if i.stat.Mode&unix.S_IFMT == unix.S_IFWHT {
		m |= fs.ModeDevice
	}
	return m
}

func (i *pinInfo) IsDir() bool { return i.Mode().IsDir() }

// newPinInfo is the FileInfo of st, named name.
func newPinInfo(name string, st *unix.Stat_t) *pinInfo {
	return &pinInfo{workspaceEntry: workspaceEntry{name: name, stat: *st}, sys: syscall.Stat_t{
		Dev: st.Dev, Mode: st.Mode, Nlink: st.Nlink, Ino: st.Ino, Uid: st.Uid, Gid: st.Gid, Rdev: st.Rdev,
		Atimespec: syscall.Timespec(st.Atim), Mtimespec: syscall.Timespec(st.Mtim),
		Ctimespec: syscall.Timespec(st.Ctim), Birthtimespec: syscall.Timespec(st.Btim),
		Size: st.Size, Blocks: st.Blocks, Blksize: st.Blksize, Flags: st.Flags, Gen: st.Gen,
	}}
}
