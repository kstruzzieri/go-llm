//go:build darwin

package tools

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

// lockedWorkspace is a fresh workspace whose user locks, ACLs and modes are
// cleared at the end, pass or fail, so its removal succeeds.
func lockedWorkspace(t *testing.T) string {
	t.Helper()
	root := canonGitTempDir(t)
	t.Cleanup(func() {
		_ = exec.Command("chflags", "-R", "nouchg,nouappnd", root).Run()
		_ = exec.Command("chmod", "-RN", root).Run()
		_ = exec.Command("chmod", "-R", "u+rwx", root).Run()
	})
	return root
}

// objState is one object's identity and permission state, read
// independently of the holder: lstat for identity, mode and flags, and the
// raw ACL through a descriptor of its own (aclErr when none opens).
type objState struct {
	dev, ino uint64
	mode     uint32 // type and 07777
	flags    uint32
	acl      rawACL
	aclErr   error
}

// stateOf reads p's state.
func stateOf(t *testing.T, p string) objState {
	t.Helper()
	var st unix.Stat_t
	if err := unix.Lstat(p, &st); err != nil {
		t.Fatalf("lstat %s: %v", p, err)
	}
	fd, err := independentFD(p, st.Mode)
	if err != nil {
		s := objState{dev: uint64(st.Dev), ino: st.Ino, mode: uint32(st.Mode), flags: st.Flags} //nolint:unconvert // Dev's width differs by architecture
		s.aclErr = err
		return s
	}
	defer func() { _ = unix.Close(fd) }()
	return stateFD(t, fd)
}

// independentFD opens p as the test's own reader: a directory for search, a
// link as itself, a file nonblocking; never following p.
func independentFD(p string, mode uint16) (int, error) {
	switch mode & unix.S_IFMT {
	case unix.S_IFDIR:
		return searchFD(p)
	case unix.S_IFLNK:
		return unix.Open(p, unix.O_SYMLINK|unix.O_RDONLY|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
	}
	return fileFD(p)
}

// stateFD reads the state of the object open at fd, wherever it now is.
func stateFD(t *testing.T, fd int) objState {
	t.Helper()
	var st unix.Stat_t
	if err := unix.Fstat(fd, &st); err != nil {
		t.Fatalf("fstat: %v", err)
	}
	s := objState{dev: uint64(st.Dev), ino: st.Ino, mode: uint32(st.Mode), flags: st.Flags} //nolint:unconvert // Dev's width differs by architecture
	s.acl, s.aclErr = readACL(fd)
	return s
}

// heldFD opens p as independentFD does, closing it at the end of the test.
func heldFD(t *testing.T, p string) int {
	t.Helper()
	var st unix.Stat_t
	if err := unix.Lstat(p, &st); err != nil {
		t.Fatal(err)
	}
	fd, err := independentFD(p, st.Mode)
	if err != nil {
		t.Fatalf("open %s: %v", p, err)
	}
	t.Cleanup(func() { _ = unix.Close(fd) })
	return fd
}

// same reports whether s and o are one object in one permission state:
// identity, mode, flags and the raw ACL's presence and bytes.
func (s objState) same(o objState) bool {
	return s.dev == o.dev && s.ino == o.ino && s.mode == o.mode && s.flags == o.flags &&
		(s.acl == nil) == (o.acl == nil) && bytes.Equal(s.acl, o.acl) && (s.aclErr == nil) == (o.aclErr == nil)
}

// leadingEntry decodes a's first entry from the raw bytes, independently of
// rawACL's accessors.
func leadingEntry(a rawACL) (who [16]byte, flags, rights uint32) {
	b := []byte(a)[filesecHeader:]
	copy(who[:], b[:16])
	return who, binary.NativeEndian.Uint32(b[16:]), binary.NativeEndian.Uint32(b[20:])
}

// myUUID is the effective user's UUID from the directory service.
func myUUID(t *testing.T) [16]byte {
	t.Helper()
	return oracleUUID(t, "-u", strconv.Itoa(os.Geteuid()))
}

// heldAt is where the move note for rel (relative to root) says the entry
// went, or "" when no note moved it. A note is read rather than a listing, so
// a parent that cannot be listed still answers.
func heldAt(root string, notes []string, rel string) string {
	prefix := "held back new git metadata: " + rel + " → "
	for _, n := range notes {
		if rest, ok := strings.CutPrefix(n, prefix); ok {
			held, _, _ := strings.Cut(rest, " ")
			return filepath.Join(root, held)
		}
	}
	return ""
}

// observeHold sets the holder's observer for the rest of the test.
func observeHold(t *testing.T, f func(fd int, rel, operation string, restoring bool)) {
	t.Helper()
	old := holdObserve
	holdObserve = f
	t.Cleanup(func() { holdObserve = old })
}

// renamesOf is the recorded exclusive renames of name, in order.
func renamesOf(r *opRecorder, name string) []fdOp {
	var out []fdOp
	for _, o := range r.ops {
		if o.op == "rename" && o.name == name {
			out = append(out, o)
		}
	}
	return out
}

// setters counts r's successful ACL setters and flag changes on the
// descriptor at p.
func setters(r *opRecorder, p string) (acl, flags int) {
	for _, o := range r.ops {
		if o.at != p || o.err != nil {
			continue
		}
		switch o.op {
		case "setACL":
			acl++
		case "chflags":
			flags++
		}
	}
	return acl, flags
}

// deniedRename reports whether err is the kernel's refusal of a rename.
func deniedRename(err error) bool { return errors.Is(err, unix.EACCES) || errors.Is(err, unix.EPERM) }

// The Darwin values a temporary entry and a lift must carry (sys/kauth.h,
// sys/stat.h), written out so that a wrong constant in the code under test
// is not also the expectation.
const (
	abiPermit      = 0x01 // KAUTH_ACE_PERMIT
	abiDelete      = 0x10 // KAUTH_VNODE_DELETE
	abiFileChild   = 0x44 // KAUTH_VNODE_DELETE_CHILD | KAUTH_VNODE_ADD_FILE
	abiFolderChild = 0x60 // KAUTH_VNODE_DELETE_CHILD | KAUTH_VNODE_ADD_SUBDIRECTORY
	abiUserLocks   = 0x06 // UF_IMMUTABLE | UF_APPEND
)

// flagSpelling is a restore WARNING's spelling of the saved flags a fixture
// uses, as chflags(1) names them, written out rather than derived from the
// code under test.
func flagSpelling(f uint32) string {
	switch f {
	case 0:
		return "none"
	case 0x2:
		return "uchg"
	case 0x4:
		return "uappnd"
	}
	panic(fmt.Sprintf("no spelling for fixture flags %#x", f))
}

// lockedRun is one locked-rename fixture: a workspace walked before the
// "run", then changed by the run's shell snippet.
type lockedRun struct {
	root   string
	before sandboxGitLayout
	ctx    context.Context  // the check's budget when set; holdNewGit's own otherwise
	public *publicLockedRun // set when the fixture is delivered during a real Seatbelt run
}

// newLockedRun walks a fresh workspace and then runs during in it.
func newLockedRun(t *testing.T, during string) *lockedRun {
	t.Helper()
	if lockedRunPublic {
		return newPublicLockedRun(t, during)
	}
	root := lockedWorkspace(t)
	before, err := inspectSandboxWorkspace(root)
	if err != nil {
		t.Fatal(err)
	}
	runIn(t, root, during)
	return &lockedRun{root: root, before: before}
}

// path is rel under the fixture's root.
func (l *lockedRun) path(rel string) string { return filepath.Join(l.root, rel) }

// check runs the post-run check through a recorder in phase "walk" until
// the holder's first rename attempt, "hold" from there; prep may set the
// recorder's injections first.
func (l *lockedRun) check(t *testing.T, prep func(r *opRecorder)) ([]string, *opRecorder) {
	t.Helper()
	if l.public != nil {
		return l.public.check(t, l, prep)
	}
	r := &opRecorder{inside: l.root, phase: "walk"}
	old := heldGitBeforeRename
	heldGitBeforeRename = func(rel string) {
		r.phase = "hold"
		if old != nil {
			old(rel)
		}
	}
	t.Cleanup(func() { heldGitBeforeRename = old })
	if prep != nil {
		prep(r)
	}
	if l.ctx != nil {
		return liveCheckContext(t, l.ctx, l.root, l.before, r), r
	}
	return liveCheck(t, l.root, l.before, r), r
}

// liveCheckContext is liveCheck under ctx, the check's whole budget.
func liveCheckContext(t *testing.T, ctx context.Context, root string, before sandboxGitLayout, r *opRecorder) []string {
	t.Helper()
	pin, err := pinWorkspace(root)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = pin.Close() }()
	v := newPinRootView(pin, root).(*pinRootView)
	if r != nil {
		r.wrap(v)
	}
	before.pin = pin
	base := *collected(t, before)
	base.view = v
	before.baseline = &base
	var c postRunChecker
	return c.holdNewGitContext(ctx, before, testScreen())
}

// bareRepo is the shell that makes a new bare repository layout at name.
func bareRepo(name string) string {
	return "mkdir -p " + name + "/objects " + name + "/refs && " + validHEADBody + " > " + name + "/HEAD"
}

// dotGit is the shell that makes a new .git folder in the folder dir.
func dotGit(dir string) string { return bareRepo(dir + "/.git") }

// inoOf is p's inode, not following p.
func inoOf(t *testing.T, p string) uint64 {
	t.Helper()
	var st unix.Stat_t
	if err := unix.Lstat(p, &st); err != nil {
		t.Fatalf("lstat %s: %v", p, err)
	}
	return st.Ino
}

// holdWrites counts r's hold-phase ACL setters and flag changes on
// descriptors at or under p, each one attempted: refused calls included, and
// every blocked one wherever it pointed.
func holdWrites(r *opRecorder, p string) (acl, flags int) {
	ops := holdOpsUnder(r, p)
	for _, o := range r.blocked {
		if o.phase == "hold" {
			ops = append(ops, o)
		}
	}
	for _, o := range ops {
		switch o.op {
		case "setACL":
			acl++
		case "chflags":
			flags++
		}
	}
	return acl, flags
}

// holdOpsUnder is r's hold-phase calls on descriptors at or under p,
// refused ones included.
func holdOpsUnder(r *opRecorder, p string) []fdOp {
	var out []fdOp
	for _, o := range r.ops {
		if o.phase == "hold" && (o.at == p || strings.HasPrefix(o.at, p+"/")) {
			out = append(out, o)
		}
	}
	return out
}

// opsAt is r's calls of kind op on the descriptor at p, refused ones
// included, from index from on.
func opsAt(r *opRecorder, from int, op, p string) (ok, refused int) {
	for _, o := range r.ops[from:] {
		if o.op == op && o.at == p {
			if o.err == nil {
				ok++
			} else {
				refused++
			}
		}
	}
	return ok, refused
}

// reversed is s in reverse order, in place.
func reversed(s []string) []string {
	slices.Reverse(s)
	return s
}

// renamesAt is r's recorded renames of name in the directory at dir.
func renamesAt(r *opRecorder, dir, name string) []fdOp {
	var out []fdOp
	for _, o := range r.ops {
		if o.op == "rename" && o.at == dir && o.name == name {
			out = append(out, o)
		}
	}
	return out
}

// movedFrom reports whether r recorded a successful rename of name in the
// directory at dir.
func movedFrom(r *opRecorder, dir, name string) bool {
	for _, o := range renamesAt(r, dir, name) {
		if o.err == nil {
			return true
		}
	}
	return false
}

// setAt reports whether r recorded a successful ACL setter on the
// descriptor at p.
func setAt(r *opRecorder, p string) bool {
	ok, _ := opsAt(r, 0, "setACL", p)
	return ok > 0
}

// lookupsAfterStop counts r's lookups of name in the directory at dir after
// the first failed flag change there, the re-lock that latched the stop.
func lookupsAfterStop(r *opRecorder, dir, name string) int {
	n, stopped := 0, false
	for _, o := range r.ops {
		switch {
		case o.op == "chflags" && o.at == dir && o.err != nil:
			stopped = true
		case stopped && o.op == "fstatat" && o.at == dir && o.name == name:
			n++
		}
	}
	return n
}

// shIn runs snippet in dir, for a hook that may not end the test.
func shIn(dir, snippet string) error {
	cmd := exec.Command("/bin/sh", "-c", snippet)
	cmd.Dir = dir
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("%s: %w: %s", snippet, err, out)
	}
	return nil
}

// fdCount is how many descriptors the process holds open.
func fdCount(t *testing.T) int {
	t.Helper()
	d, err := os.ReadDir("/dev/fd")
	if err != nil {
		t.Fatal(err)
	}
	return len(d)
}

// restoreWarning is the one-line WARNING for an object whose permissions a
// hold could not put back.
func restoreWarning(name string, s objState, why string, granted bool) string {
	acl := "no access list"
	if s.acl != nil {
		acl = fmt.Sprintf("an access list of %d entries", s.acl.count())
	}
	remains := ""
	if granted {
		remains = "; a temporary allow entry for your user may remain"
	}
	return fmt.Sprintf("WARNING: could not restore the permissions of %s to mode %04o, flags %s and %s (%s)%s; set them back by hand before using git",
		name, s.mode&0o7777, flagSpelling(s.flags), acl, why, remains)
}

// holdWarning is the WARNING for an entry at rel the hold could not set
// aside, for the reason why.
func holdWarning(rel, why string) string {
	return "WARNING: could not set aside new git metadata at " + rel + " (" + why + "); do not run git in that directory until you have checked it"
}

// warnings is notes' WARNING lines.
func warnings(notes []string) []string {
	var w []string
	for _, n := range notes {
		if strings.HasPrefix(n, "WARNING") {
			w = append(w, n)
		}
	}
	return w
}

// lockRow is one row of TestDarwinHoldUnlocksAndRestores: a fixture whose
// entry's ordinary rename the kernel refuses, and the repair expected.
type lockRow struct {
	name, during       string
	entry, parent      string // relative to the root
	srcRights, pRights uint32 // each one's temporary entry; 0 for none
	srcLift, pLift     bool   // whether each one's user locks are lifted
	attempts           int    // exclusive renames of the entry, the ordinary one first
	unlisted           bool   // the parent cannot be listed: its coverage WARNING is expected
	setup              func(t *testing.T, l *lockedRun)
	prep               func(t *testing.T, l *lockedRun, r *opRecorder)
}

// runLockRow drives row through the live check and checks the repair: a
// real denial first; the entry held at the noted name; each object's grant
// and lifts as expected, made in order (entry before parent) and read back
// at once; a grant naming only the user, with the row's rights and no
// inheritance, before the saved entries; mode untouched throughout; and both
// objects back in their exact saved state.
func runLockRow(t *testing.T, row lockRow) {
	me := myUUID(t)
	l := newLockedRun(t, row.during)
	if row.setup != nil {
		row.setup(t, l)
	}
	src, par := l.path(row.entry), l.path(row.parent)
	fds := map[string]int{row.entry: heldFD(t, src), row.parent: heldFD(t, par)}
	saved := map[string]objState{row.entry: stateFD(t, fds[row.entry]), row.parent: stateFD(t, fds[row.parent])}
	for rel, s := range saved {
		if s.aclErr != nil {
			t.Fatalf("%s ACL before: %v", rel, s.aclErr)
		}
	}
	var grants, restores []string
	observeHold(t, func(fd int, rel, op string, restoring bool) {
		if op == "restore" {
			restores = append(restores, rel)
		}
		want, ok := saved[rel]
		if !ok {
			t.Errorf("observed %s on %q, outside the row", op, rel)
			return
		}
		now := stateFD(t, fds[rel])
		if now.mode != want.mode {
			t.Errorf("%s after %s: mode %o, want %o", rel, op, now.mode, want.mode)
		}
		switch op {
		case "lift", "restore":
			if now.flags != want.flags { // re-locked at the first boundary
				t.Errorf("%s after %s (undoing %v): flags %#x, want the saved %#x", rel, op, restoring, now.flags, want.flags)
			}
		case "grant":
			grants = append(grants, rel)
			rights := row.pRights
			if rel == row.entry {
				rights = row.srcRights
			}
			if now.acl.count() != want.acl.count()+1 || now.acl.aclFlags() != want.acl.aclFlags() {
				t.Fatalf("%s granted: %d entries under %#x, want one more than %d under %#x", rel, now.acl.count(), now.acl.aclFlags(), want.acl.count(), want.acl.aclFlags())
			}
			if who, f, r := leadingEntry(now.acl); who != me || f != abiPermit || r != rights {
				t.Errorf("%s leading entry %x flags %#x rights %#x, want %x %#x %#x", rel, who, f, r, me, abiPermit, rights)
			}
			if want.acl != nil && !bytes.Equal(now.acl[filesecHeader+aceSize:], want.acl[filesecHeader:]) {
				t.Errorf("%s entries after the grant %x, want the saved %x", rel, now.acl[filesecHeader+aceSize:], want.acl[filesecHeader:])
			}
			if now.flags != want.flags {
				t.Errorf("%s granted with flags %#x, want the saved %#x", rel, now.flags, want.flags)
			}
		}
	})
	open := fdCount(t)
	notes, r := l.check(t, func(r *opRecorder) {
		r.fail = func(o fdOp) error {
			if o.phase != "hold" {
				return nil
			}
			switch {
			case o.op == "rename" && o.name == filepath.Base(row.entry):
				// Inside a window: only the lifted objects' user locks are
				// down, the rest of their flags and every mode as saved.
				retry := len(renamesOf(r, filepath.Base(row.entry))) > 0
				for rel, lift := range map[string]bool{row.entry: row.srcLift, row.parent: row.pLift} {
					now, want := stateFD(t, fds[rel]), saved[rel]
					if now.mode != want.mode {
						t.Errorf("rename window: %s mode %o, want %o", rel, now.mode, want.mode)
					}
					wantFlags := want.flags
					if retry && lift {
						wantFlags &^= abiUserLocks
					}
					if now.flags != wantFlags {
						t.Errorf("rename window (retry %v): %s flags %#x, want %#x", retry, rel, now.flags, wantFlags)
					}
				}
			case o.op == "setACL":
				// A single-descriptor setter: the other object stays locked.
				other := row.parent
				if o.at == par {
					other = row.entry
				}
				if now, want := stateFD(t, fds[other]), saved[other]; now.flags != want.flags {
					t.Errorf("setter on %s: %s flags %#x, want the saved %#x", o.at, other, now.flags, want.flags)
				}
			}
			return nil
		}
		if row.prep != nil {
			row.prep(t, l, r)
		}
	})
	// Through the public route the run's own descriptors count before the
	// check only; leaks there are the direct rows' and the backend tests'.
	if now := fdCount(t); now != open && !lockedRunPublic {
		t.Errorf("%d descriptors open after the check, %d before", now, open)
	}
	held := heldAt(l.root, notes, row.entry)
	if _, err := os.Lstat(src); !errors.Is(err, os.ErrNotExist) || held == "" {
		t.Fatalf("%s not held (%v); notes %q", row.entry, err, notes)
	}
	if got := stateOf(t, held); !got.same(saved[row.entry]) {
		t.Errorf("held entry %+v, want its saved state %+v", got, saved[row.entry])
	}
	if got := stateFD(t, fds[row.entry]); !got.same(saved[row.entry]) {
		t.Errorf("entry through its own descriptor %+v, want its saved state %+v", got, saved[row.entry])
	}
	if got := stateOf(t, par); !got.same(saved[row.parent]) {
		t.Errorf("parent after %+v, want its saved state %+v", got, saved[row.parent])
	}
	renames := renamesOf(r, filepath.Base(row.entry))
	if len(renames) != row.attempts || !deniedRename(renames[0].err) || renames[len(renames)-1].err != nil {
		t.Errorf("renames %+v, want %d: a real denial first, a success last", renames, row.attempts)
	}
	for i, o := range renames[:max(len(renames)-1, 0)] {
		if !deniedRename(o.err) {
			t.Errorf("rename %d: %v, want a denial", i, o.err)
		}
	}
	for _, c := range []struct {
		at     []string // the recorder names a descriptor by its path at the call
		rights uint32
		lift   bool
	}{{[]string{src, held}, row.srcRights, row.srcLift}, {[]string{par}, row.pRights, row.pLift}} {
		var acl, flags int
		for _, at := range c.at {
			a, f := setters(r, at)
			acl, flags = acl+a, flags+f
		}
		if want := map[bool]int{true: 2, false: 0}[c.rights != 0]; acl != want {
			t.Errorf("%s: %d ACL setters, want %d", c.at, acl, want)
		}
		if flags%2 != 0 || (flags > 0) != c.lift {
			t.Errorf("%s: %d flag changes, want lifts %v (each one put back)", c.at, flags, c.lift)
		}
	}
	var wantGrants []string
	if row.srcRights != 0 {
		wantGrants = append(wantGrants, row.entry)
	}
	if row.pRights != 0 {
		wantGrants = append(wantGrants, row.parent)
	}
	if !slices.Equal(grants, wantGrants) {
		t.Errorf("observed grants %q, want %q", grants, wantGrants)
	}
	if want := slices.Clone(wantGrants); !slices.Equal(restores, reversed(want)) {
		t.Errorf("observed restores %q, want the grants' reverse", restores)
	}
	for _, w := range warnings(notes) {
		if !row.unlisted || !strings.Contains(w, "could not check "+row.parent+" ") {
			t.Errorf("unexpected warning %q", w)
		}
	}
}

// TestDarwinHoldUnlocksAndRestores: a rename the kernel refuses for the
// parent's mode, an access list or a lock flag is tried again after the
// least change that lets it through, one step at a time, and every changed
// object reads back its exact state afterwards (§5.2).
func TestDarwinHoldUnlocksAndRestores(t *testing.T) {
	// containment: GITMETA-POSTRUN-HOLD-DARWIN
	const bare = "mkdir -p bare/objects bare/refs && " + validHEADBody + " > bare/HEAD"
	const dotgit = "mkdir -p sub/.git/objects sub/.git/refs && " + validHEADBody + " > sub/.git/HEAD"
	const file, folder, rightDelete = abiFileChild, abiFolderChild, abiDelete // the expected rights, as the ABI spells them
	head := func(name, during string) lockRow {
		return lockRow{name: name, during: bare + " && " + during, entry: "bare/HEAD", parent: "bare"}
	}
	dir := func(name, during string) lockRow {
		return lockRow{name: name, during: dotgit + " && " + during, entry: "sub/.git", parent: "sub"}
	}
	with := func(r lockRow, f func(*lockRow)) lockRow { f(&r); return r }
	mode := func(rel string, want uint32) func(*testing.T, *lockedRun) {
		return func(t *testing.T, l *lockedRun) {
			if s := stateOf(t, l.path(rel)); s.mode&0o7777 != want {
				t.Fatalf("fixture %s is %04o, want %04o", rel, s.mode&0o7777, want)
			}
		}
	}
	rows := []lockRow{
		// Parent modes and denials: the parent's entry alone.
		with(head("parent-0555", "chmod 0555 bare"), func(r *lockRow) { r.pRights, r.attempts = file, 2 }),
		with(head("parent-0111", "chmod 0111 bare"), func(r *lockRow) { r.pRights, r.attempts, r.unlisted = file, 2, true }),
		with(head("parent-deny-delete_child", `chmod +a "$(id -un) deny delete_child" bare`), func(r *lockRow) { r.pRights, r.attempts = file, 2 }),
		with(head("parent-deny-add_file", `chmod +a "$(id -un) deny add_file" bare`), func(r *lockRow) { r.pRights, r.attempts = file, 2 }),
		with(dir("directory-in-0555", "chmod 0555 sub"), func(r *lockRow) { r.pRights, r.attempts = folder, 2 }),
		// Lock flags: lifting them alone suffices, so no entry is added.
		with(head("head-uchg", "chflags uchg bare/HEAD"), func(r *lockRow) { r.srcLift, r.attempts = true, 2 }),
		with(head("head-uappnd", "chflags uappnd bare/HEAD"), func(r *lockRow) { r.srcLift, r.attempts = true, 2 }),
		with(head("parent-uchg", "chflags uchg bare"), func(r *lockRow) { r.pLift, r.attempts = true, 2 }),
		with(head("parent-uappnd", "chflags uappnd bare"), func(r *lockRow) { r.pLift, r.attempts = true, 2 }),
		with(head("group-writable-locked-head", "chmod 0664 bare/HEAD && chflags uchg bare/HEAD"), func(r *lockRow) {
			r.srcLift, r.attempts, r.setup = true, 2, mode("bare/HEAD", 0o664)
		}),
		with(head("admitted-flags-kept", "chflags nodump,opaque,hidden,uchg bare/HEAD"), func(r *lockRow) { r.srcLift, r.attempts = true, 2 }),
		// Both objects: the flags first, then the entry, then the parent.
		with(head("parent-uchg-0555", "chmod 0555 bare && chflags uchg bare"), func(r *lockRow) { r.pLift, r.pRights, r.attempts = true, file, 3 }),
		with(head("head-uchg-deny-delete", `chmod +a "$(id -un) deny delete" bare/HEAD && chflags uchg bare/HEAD`), func(r *lockRow) {
			r.srcLift, r.srcRights, r.attempts = true, rightDelete, 3
		}),
		with(head("both-locked", `chmod +a "$(id -un) deny delete" bare/HEAD && chflags uchg bare/HEAD && chmod 0555 bare && chflags uchg bare`), func(r *lockRow) {
			r.srcLift, r.pLift, r.srcRights, r.pRights, r.attempts = true, true, rightDelete, file, 4
		}),
		// m14: the entry's own denial of delete; its entry alone in a
		// writable parent, then the parent's in a 0555 one.
		with(head("m14-file-0755", `chmod +a "$(id -un) deny delete" bare/HEAD`), func(r *lockRow) { r.srcRights, r.attempts = rightDelete, 2 }),
		with(dir("m14-folder-0755", `chmod +a "$(id -un) deny delete" sub/.git`), func(r *lockRow) { r.srcRights, r.attempts = rightDelete, 2 }),
		with(head("m14-file-0555", `chmod +a "$(id -un) deny delete" bare/HEAD && chmod 0555 bare`), func(r *lockRow) {
			r.srcRights, r.pRights, r.attempts = rightDelete, file, 3
		}),
		with(dir("m14-folder-0555", `chmod +a "$(id -un) deny delete" sub/.git && chmod 0555 sub`), func(r *lockRow) {
			r.srcRights, r.pRights, r.attempts = rightDelete, folder, 3
		}),
		with(head("ineligible-parent-no-veto", `chmod +a "$(id -un) deny delete" bare/HEAD`), func(r *lockRow) {
			r.srcRights, r.attempts = rightDelete, 2
			r.prep = func(t *testing.T, l *lockedRun, rec *opRecorder) {
				inner := rec.fail
				rec.fail = func(o fdOp) error {
					if o.phase == "hold" && o.op == "statfs" && o.at == l.path("bare") {
						return unix.EIO // the parent would be refused, were it asked
					}
					return inner(o)
				}
			}
		}),
		// Denials that do not apply to the user leave the entry alone.
		with(head("other-user-deny", `chmod +a "nobody deny delete" bare/HEAD && chmod 0555 bare`), func(r *lockRow) { r.pRights, r.attempts = file, 2 }),
		with(dir("inherit-only-deny", `chmod +a "$(id -un) deny delete,only_inherit,directory_inherit" sub/.git && chmod 0555 sub`), func(r *lockRow) {
			r.pRights, r.attempts = folder, 2
		}),
		with(head("nonmember-group-deny", `chmod +a "group:daemon deny delete" bare/HEAD && chmod 0555 bare`), func(r *lockRow) {
			r.pRights, r.attempts = file, 2
			r.setup = func(t *testing.T, _ *lockedRun) {
				out, _ := exec.Command("/bin/sh", "-c", `dsmemberutil checkmembership -U "$(id -un)" -G daemon`).Output()
				if !strings.Contains(string(out), "not a member") {
					t.Fatalf("fixture: the user is in daemon (%q)", out)
				}
			}
		}),
		with(head("uncertain-group-deny", `chmod +a "group:daemon deny delete" bare/HEAD && chmod 0555 bare`), func(r *lockRow) {
			r.pRights, r.attempts = file, 2
			r.setup = func(t *testing.T, _ *lockedRun) {
				old := holdMember
				holdMember = func(_, _ [16]byte) (bool, error) { return false, unix.EIO }
				t.Cleanup(func() { holdMember = old })
			}
		}),
		with(head("member-group-deny", `chmod +a "group:$(id -gn) deny delete" bare/HEAD`), func(r *lockRow) {
			r.srcRights, r.attempts = rightDelete, 2
			r.setup = func(t *testing.T, _ *lockedRun) {
				old, asked := holdMember, 0
				holdMember = func(u, g [16]byte) (bool, error) { asked++; return old(u, g) }
				t.Cleanup(func() {
					holdMember = old
					if asked == 0 {
						t.Error("membership was never asked")
					}
				})
			}
		}),
		// Special mode bits, with inherited and other-principal entries:
		// requested at setup, unchanged before, during and after.
		with(head("setuid-parent", `chmod +a "everyone allow list" bare && chmod 04555 bare`), func(r *lockRow) {
			r.pRights, r.attempts, r.setup = file, 2, mode("bare", 0o4555)
		}),
		with(head("setgid-parent", `chgrp "$(id -g)" bare && chmod 02555 bare`), func(r *lockRow) {
			r.pRights, r.attempts, r.setup = file, 2, mode("bare", 0o2555)
		}),
		with(lockRow{name: "sticky-parent-inherited", entry: "in/bare/HEAD", parent: "in/bare",
			during: `mkdir in && chmod +a "everyone allow list,search,directory_inherit" in && mkdir -p in/bare/objects in/bare/refs && ` +
				validHEADBody + ` > in/bare/HEAD && chmod 01555 in/bare`}, func(r *lockRow) {
			r.pRights, r.attempts = file, 2
			r.setup = func(t *testing.T, l *lockedRun) {
				mode("in/bare", 0o1555)(t, l)
				s := stateOf(t, l.path("in/bare"))
				if s.acl.count() == 0 {
					t.Fatal("fixture: in/bare inherited no entry")
				}
				if _, f, _ := leadingEntry(s.acl); f&aceInherited == 0 {
					t.Fatalf("fixture: in/bare's entry flags %#x, want inherited", f)
				}
			}
		}),
		// A symbolic link: the parent's entry, the link opened as itself.
		with(lockRow{name: "symlink-parent-only", during: "mkdir -p sub elsewhere && ln -s ../elsewhere sub/.git && chmod 0555 sub",
			entry: "sub/.git", parent: "sub"}, func(r *lockRow) {
			r.pRights, r.attempts = file, 2
			r.prep = func(t *testing.T, l *lockedRun, rec *opRecorder) {
				t.Cleanup(func() {
					for _, o := range rec.ops {
						if o.phase == "hold" && (o.at == l.path("elsewhere") || o.op == "openat" && o.name == ".git" && o.flags&unix.O_SYMLINK == 0) {
							t.Errorf("the hold reached the link's referent: %+v", o)
						}
					}
				})
			}
		}),
	}
	for _, row := range rows {
		t.Run(row.name, func(t *testing.T) { runLockRow(t, row) })
	}
	t.Run("extra-folder-authorization", testHoldExtraAuthorization)
	t.Run("unreadable-source", testHoldUnreadableSource)
	t.Run("bsd-lift", testHoldBSDLift)
	t.Run("relock-newest-first", func(t *testing.T) {
		l := newLockedRun(t, bareRepo("b")+" && chflags uchg b/HEAD b")
		var lifts []string
		observeHold(t, func(_ int, rel, op string, _ bool) {
			if op == "lift" {
				lifts = append(lifts, rel)
			}
		})
		notes, _ := l.check(t, nil)
		if heldAt(l.root, notes, "b/HEAD") == "" {
			t.Fatalf("b/HEAD not held; notes %q", notes)
		}
		if want := []string{"b", "b/HEAD"}; !slices.Equal(lifts, want) {
			t.Errorf("re-locks observed %q, want %q: the parent, lifted last, first", lifts, want)
		}
	})
}

// testHoldExtraAuthorization: a folder whose rename the kernel would still
// refuse after every remedy the check may take (simulated) keeps its name.
// The parent's one entry, delete_child and add_subdirectory for the user,
// is taken back exactly, and nothing wider is tried.
func testHoldExtraAuthorization(t *testing.T) {
	me := myUUID(t)
	l := newLockedRun(t, dotGit("sub")+" && chmod 0555 sub")
	fds := map[string]int{"sub": heldFD(t, l.path("sub")), "sub/.git": heldFD(t, l.path("sub/.git"))}
	saved := map[string]objState{"sub": stateFD(t, fds["sub"]), "sub/.git": stateFD(t, fds["sub/.git"])}
	type grant struct {
		rel           string
		who           [16]byte
		flags, rights uint32
	}
	var grants []grant
	observeHold(t, func(_ int, rel, op string, _ bool) {
		fd, ok := fds[rel]
		if op != "grant" {
			return
		}
		if !ok {
			t.Errorf("grant on %q, outside the fixture", rel)
			return
		}
		who, f, r := leadingEntry(stateFD(t, fd).acl)
		grants = append(grants, grant{rel, who, f, r})
	})
	notes, r := l.check(t, func(r *opRecorder) {
		r.fail = func(o fdOp) error {
			if o.phase == "hold" && o.op == "rename" && o.name == ".git" && len(renamesOf(r, ".git")) > 0 {
				return unix.EACCES // more than the permitted remedies would be needed
			}
			return nil
		}
	})
	if want := []grant{{"sub", me, abiPermit, abiFolderChild}}; !slices.Equal(grants, want) {
		t.Errorf("grants %+v, want only %+v", grants, want)
	}
	if rn := renamesOf(r, ".git"); len(rn) != 2 || !deniedRename(rn[0].err) || !deniedRename(rn[1].err) {
		t.Errorf("renames of .git %+v, want a real denial and one after the parent's entry", rn)
	}
	if heldAt(l.root, notes, "sub/.git") != "" || inoOf(t, l.path("sub/.git")) != saved["sub/.git"].ino {
		t.Errorf("sub/.git was moved; notes %q", notes)
	}
	if acl, flags := setters(r, l.path("sub")); acl != 2 || flags != 0 {
		t.Errorf("sub: %d setters and %d flag changes, want its entry set and taken back", acl, flags)
	}
	if acl, flags := setters(r, l.path("sub/.git")); acl+flags != 0 {
		t.Errorf("sub/.git: %d setters and %d flag changes, want none", acl, flags)
	}
	for rel, fd := range fds {
		if got := stateFD(t, fd); !got.same(saved[rel]) {
			t.Errorf("%s after %+v, want its saved state %+v", rel, got, saved[rel])
		}
	}
	if w := warnings(notes); len(w) != 1 || !strings.HasPrefix(w[0], "WARNING: could not set aside new git metadata at sub/.git (") {
		t.Errorf("warnings %q, want the one for sub/.git", w)
	}
}

// testHoldUnreadableSource: an unreadable folder the walk still identifies,
// in a writable parent, moves by the ordinary rename, with no setter.
func testHoldUnreadableSource(t *testing.T) {
	l := newLockedRun(t, dotGit("sub")+" && chmod 0000 sub/.git")
	ino := inoOf(t, l.path("sub/.git"))
	notes, r := l.check(t, nil)
	held := heldAt(l.root, notes, "sub/.git")
	if held == "" || inoOf(t, held) != ino {
		t.Fatalf("sub/.git not held as inode %d; notes %q", ino, notes)
	}
	if rn := renamesOf(r, ".git"); len(rn) != 1 || rn[0].err != nil {
		t.Errorf("renames of .git %+v, want one that succeeds", rn)
	}
	if acl, flags := holdWrites(r, l.root); acl+flags != 0 {
		t.Errorf("%d setters and %d flag changes, want none", acl, flags)
	}
	if w := warnings(notes); len(w) != 1 || !strings.HasPrefix(w[0], "WARNING: could not check sub/.git for new git metadata") {
		t.Errorf("warnings %q, want only the walk's for sub/.git", w)
	}
}

// testHoldBSDLift: a locked entry carrying a flag no lift admits (call 24)
// is refused before any change to it, after the pass's earlier change was
// taken back, and the pass goes on to hold a later item; a movable entry
// with the same flag moves with no setter. The flag states the system will
// not set are reported through a seam on the hold's own stat calls.
func testHoldBSDLift(t *testing.T) {
	for _, c := range []struct {
		name string
		bit  uint32
	}{{"tracked", unix.UF_TRACKED}, {"compressed", unix.UF_COMPRESSED}, {"arch", unix.SF_ARCHIVED}, {"unnamed", 0x1000}} {
		t.Run(c.name, func(t *testing.T) {
			l := newLockedRun(t, bareRepo("a")+" && "+bareRepo("b")+" && "+bareRepo("c")+" && "+bareRepo("d")+
				" && chmod 0555 a c && chflags uchg b/HEAD")
			locked, movable := inoOf(t, l.path("b/HEAD")), inoOf(t, l.path("d/HEAD"))
			afd, bfd := heldFD(t, l.path("a")), heldFD(t, l.path("b/HEAD"))
			aSaved, bSaved := stateFD(t, afd), stateFD(t, bfd)
			notes, r := l.check(t, func(r *opRecorder) {
				r.rewrite = func(o fdOp) {
					if st, ok := o.out.(*unix.Stat_t); ok && o.phase == "hold" && (st.Ino == locked || st.Ino == movable) {
						st.Flags |= c.bit
					}
				}
			})
			// The locked entry: denied, then nothing changed on it.
			if rn := renamesAt(r, l.path("b"), "HEAD"); len(rn) != 1 || !deniedRename(rn[0].err) {
				t.Errorf("renames in b %+v, want one real denial", rn)
			}
			if acl, flags := holdWrites(r, l.path("b")); acl+flags != 0 {
				t.Errorf("b: %d setters and %d flag changes, want none", acl, flags)
			}
			if got := stateFD(t, bfd); !got.same(bSaved) {
				t.Errorf("b/HEAD after %+v, want %+v", got, bSaved)
			}
			if w := warnings(notes); len(w) != 1 || !strings.HasPrefix(w[0], "WARNING: could not set aside new git metadata at b/HEAD (") ||
				!strings.Contains(w[0], errHoldFlags.Error()) {
				t.Errorf("warnings %q, want one for b/HEAD's flags", w)
			}
			// The earlier change was taken back; the later item was held.
			if acl, _ := setters(r, l.path("a")); acl != 2 {
				t.Errorf("a: %d setters, want its entry set and taken back", acl)
			}
			if got := stateFD(t, afd); !got.same(aSaved) {
				t.Errorf("a after %+v, want %+v", got, aSaved)
			}
			if heldAt(l.root, notes, "a/HEAD") == "" || heldAt(l.root, notes, "c/HEAD") == "" {
				t.Errorf("a/HEAD and c/HEAD not both held; notes %q", notes)
			}
			// The movable entry: an actual exclusive rename and no setter.
			rn, held := renamesAt(r, l.path("d"), "HEAD"), heldAt(l.root, notes, "d/HEAD")
			if len(rn) != 1 || rn[0].err != nil || held == "" || inoOf(t, held) != movable {
				t.Errorf("d: renames %+v, held %q, want one rename of inode %d", rn, held, movable)
			}
			if acl, flags := holdWrites(r, l.path("d")); acl+flags != 0 {
				t.Errorf("d: %d setters and %d flag changes, want none", acl, flags)
			}
		})
	}
}

// TestDarwinGrantRevalidates: an entry or parent replaced after the denial,
// as the journal looks the entry up or opens it, or as the check is about to
// change an object, is refused: one WARNING naming the reason, no setter on
// the old object or its substitute, and no hang on a FIFO. So is a link whose
// text reads back as another's, and a parent locked after the journal saw it
// unlocked beside a flag no lift admits.
func TestDarwinGrantRevalidates(t *testing.T) {
	// containment: GITMETA-POSTRUN-HOLD-DARWIN
	const unlock, relock = "chmod 0755 bare && ", " && chmod 0555 bare"
	moved, changed := errAccessMoved.Error(), errHeldChanged.Error()
	// hook says when the swap runs: "check", as the object at the path at is
	// checked; "lookup" and "open", as the journal looks the entry at up by
	// name or opens it after the ordinary rename's denial.
	for _, c := range []struct{ name, hook, at, extra, swap, why string }{
		{"source-file", "check", "bare/HEAD", "", unlock + "mv bare/HEAD bare/HEAD.was && " + validHEADBody + " > bare/HEAD" + relock, moved},
		{"source-symlink", "check", "bare/HEAD", "", unlock + "mv bare/HEAD bare/HEAD.was && ln -s HEAD.was bare/HEAD" + relock, moved},
		{"source-fifo", "check", "bare/HEAD", "", unlock + "mv bare/HEAD bare/HEAD.was && mkfifo bare/HEAD" + relock, moved},
		{"parent-folder", "check", "bare", "", "mv bare bare.was && " + bareRepo("bare") + " && chmod 0555 bare", moved},
		{"parent-symlink", "check", "bare", "", "mv bare bare.was && ln -s bare.was bare", moved},
		{"parent-fifo", "check", "bare", "", "mv bare bare.was && mkfifo bare", moved},
		// The entry, which denies itself delete, under a new parent at the
		// same path by a hard link: its path no longer reaches its parent.
		{"parent-relinked", "check", "bare/HEAD", ` && chmod +a "$(id -un) deny delete" bare/HEAD`,
			"mv bare bare.was && mkdir bare && ln bare.was/HEAD bare/HEAD && chmod 0555 bare", moved},
		// The entry replaced after it was found eligible, as its parent is
		// checked: the parent is still what its path reaches, the entry is not.
		{"source-at-parent", "check", "bare", "", unlock + "mv bare/HEAD bare/HEAD.was && " + validHEADBody + " > bare/HEAD" + relock, moved},
		{"lookup-symlink", "lookup", "HEAD", "", unlock + "mv bare/HEAD bare/HEAD.was && ln -s HEAD.was bare/HEAD" + relock, changed},
		{"open-file", "open", "HEAD", "", unlock + "mv bare/HEAD bare/HEAD.was && " + validHEADBody + " > bare/HEAD" + relock, changed},
		{"open-fifo", "open", "HEAD", "", unlock + "mv bare/HEAD bare/HEAD.was && mkfifo bare/HEAD" + relock, changed},
	} {
		t.Run(c.name, func(t *testing.T) {
			l := newLockedRun(t, bareRepo("bare")+c.extra+" && chmod 0555 bare")
			swaps, old := 0, ownerAccessBeforeChange
			var swapErr error
			swap := func() {
				swaps++
				swapErr = shIn(l.root, c.swap)
			}
			ownerAccessBeforeChange = func(rel string) {
				if c.hook == "check" && rel == c.at && swaps == 0 {
					swap()
				}
			}
			t.Cleanup(func() { ownerAccessBeforeChange = old })
			op := map[string]string{"lookup": "fstatat", "open": "openat"}[c.hook]
			var notes []string
			var r *opRecorder
			done := make(chan struct{})
			go func() {
				defer close(done)
				notes, r = l.check(t, func(r *opRecorder) {
					r.fail = func(o fdOp) error {
						if swaps == 0 && o.phase == "hold" && o.op == op && o.at == l.path("bare") && o.name == c.at &&
							len(renamesAt(r, l.path("bare"), "HEAD")) == 1 {
							swap()
						}
						return nil
					}
				})
			}()
			select {
			case <-done:
			case <-time.After(20 * time.Second):
				t.Fatal("the check hung")
			}
			if swaps != 1 || swapErr != nil {
				t.Fatalf("fixture: %d swaps (%v), want one", swaps, swapErr)
			}
			if w := warnings(notes); len(w) != 1 || !strings.HasPrefix(w[0], "WARNING: could not set aside new git metadata at bare/HEAD (it was moved or replaced during the run) (") ||
				!strings.Contains(w[0], "; "+c.why+")") {
				t.Errorf("warnings %q, want one moved-or-replaced WARNING for bare/HEAD naming %q", w, c.why)
			}
			if acl, flags := holdWrites(r, l.root); acl+flags != 0 {
				t.Errorf("%d setters and %d flag changes, want none", acl, flags)
			}
			for _, o := range r.ops {
				if o.op == "rename" && o.err == nil {
					t.Errorf("a rename went through: %+v", o)
				}
			}
		})
	}
	t.Run("link-text", func(t *testing.T) {
		// The link's text reads back as another's, as for a link whose inode
		// number was reused: it is not the entry recorded.
		l := newLockedRun(t, "mkdir -p sub elsewhere && ln -s ../elsewhere sub/.git && chmod 0555 sub")
		edited := 0
		notes, r := l.check(t, func(r *opRecorder) {
			r.rewrite = func(o fdOp) {
				if n, ok := o.out.(*int); ok && o.phase == "hold" && o.op == "readlinkat" && o.at == l.path("sub") && o.name == ".git" &&
					len(renamesAt(r, l.path("sub"), ".git")) == 1 {
					edited++
					*n = 0
				}
			}
		})
		if edited == 0 {
			t.Fatal("fixture: the journal read no link text")
		}
		if w := warnings(notes); len(w) != 1 || !strings.HasPrefix(w[0], "WARNING: could not set aside new git metadata at sub/.git (it was moved or replaced during the run) (") {
			t.Errorf("warnings %q, want one moved-or-replaced WARNING for sub/.git", w)
		}
		if acl, flags := holdWrites(r, l.root); acl+flags != 0 {
			t.Errorf("%d setters and %d flag changes, want none", acl, flags)
		}
	})
	t.Run("locked-after-open", func(t *testing.T) {
		l := newLockedRun(t, bareRepo("den")+" && chmod 0555 den")
		den, locks, old := l.path("den"), 0, ownerAccessBeforeChange
		var lockErr error
		ownerAccessBeforeChange = func(rel string) {
			if rel == "den" && locks == 0 {
				locks++
				lockErr = shIn(l.root, "chflags uchg den")
			}
		}
		t.Cleanup(func() { ownerAccessBeforeChange = old })
		notes, r := l.check(t, func(r *opRecorder) {
			r.rewrite = func(o fdOp) {
				if st, ok := o.out.(*unix.Stat_t); ok && o.phase == "hold" && o.op == "fstat" && o.at == den {
					st.Flags |= unix.UF_TRACKED // a flag no lift admits
				}
			}
		})
		if locks != 1 || lockErr != nil {
			t.Fatalf("fixture: %d locks (%v)", locks, lockErr)
		}
		for _, o := range holdOpsUnder(r, den) {
			if o.op == "chflags" || o.op == "setACL" {
				t.Errorf("a change was tried: %+v", o)
			}
		}
		if w := warnings(notes); len(w) != 1 || !strings.HasPrefix(w[0], "WARNING: could not set aside new git metadata at den/HEAD (") ||
			!strings.Contains(w[0], errHoldFlags.Error()) {
			t.Errorf("warnings %q, want one for den/HEAD naming %q", w, errHoldFlags.Error())
		}
	})
	t.Run("locked-after-open-admitted", func(t *testing.T) {
		// An admitted lock set on the parent after the journal opened it:
		// the grant lifts it around its setter, and the try after the grant
		// lifts it too, so the entry is held and the parent ends as it was
		// once locked.
		l := newLockedRun(t, bareRepo("den")+" && chmod 0555 den")
		den, ino, locks, old := l.path("den"), inoOf(t, l.path("den/HEAD")), 0, ownerAccessBeforeChange
		var lockErr error
		ownerAccessBeforeChange = func(rel string) {
			if rel == "den" && locks == 0 {
				locks++
				lockErr = shIn(l.root, "chflags uchg den")
			}
		}
		t.Cleanup(func() { ownerAccessBeforeChange = old })
		pfd := heldFD(t, den)
		before := stateFD(t, pfd)
		notes, _ := l.check(t, nil)
		if locks != 1 || lockErr != nil {
			t.Fatalf("fixture: %d locks (%v)", locks, lockErr)
		}
		if held := heldAt(l.root, notes, "den/HEAD"); held == "" || inoOf(t, held) != ino {
			t.Errorf("den/HEAD not held as inode %d; notes %q", ino, notes)
		}
		if got := stateFD(t, pfd); got.flags != before.flags|0x2 || got.mode != before.mode || !got.acl.sameACL(before.acl) {
			t.Errorf("den after %+v, want its state before with uchg added %+v", got, before)
		}
		if w := warnings(notes); len(w) != 0 {
			t.Errorf("warnings %q, want none", w)
		}
	})
	t.Run("verify-error", func(t *testing.T) {
		// The journal's lookup from the root fails for a reason that is not a
		// move: that reason is the WARNING's, untagged, and nothing changes.
		l := newLockedRun(t, bareRepo("bare")+" && chmod 0555 bare")
		ino, injected := inoOf(t, l.path("bare/HEAD")), 0
		notes, r := l.check(t, func(r *opRecorder) {
			r.fail = func(o fdOp) error {
				if o.phase == "hold" && o.op == "openat" && o.at == l.root && o.name == "bare" && len(renamesOf(r, "HEAD")) == 1 {
					injected++
					return unix.EMFILE
				}
				return nil
			}
		})
		if injected == 0 {
			t.Fatal("fixture: the journal never looked the parent up from the root")
		}
		if w := warnings(notes); len(w) != 1 || !strings.HasPrefix(w[0], "WARNING: could not set aside new git metadata at bare/HEAD (") ||
			!strings.Contains(w[0], "too many open files") || strings.Contains(w[0], "moved or replaced") {
			t.Errorf("warnings %q, want one for bare/HEAD naming the failed lookup, untagged", w)
		}
		if acl, flags := holdWrites(r, l.root); acl+flags != 0 {
			t.Errorf("%d setters and %d flag changes, want none", acl, flags)
		}
		if inoOf(t, l.path("bare/HEAD")) != ino {
			t.Error("bare/HEAD moved")
		}
	})
}

// TestDarwinGrantEligibility: an object the check may not change (another
// owner, a system lock, a volume that is not local, ignores ownership, has
// no access lists, authorizes opaquely or cannot be asked, a user UUID that
// cannot be had or checked) is refused: the denied rename warns with no
// setter, while a writable twin still moves. The states are reported
// through seams on the denied parent's own calls; Task 9 adds native ones.
func TestDarwinGrantEligibility(t *testing.T) {
	// containment: GITMETA-POSTRUN-HOLD-DARWIN
	me, euid := myUUID(t), uint32(os.Geteuid())
	stat := func(f func(*unix.Stat_t)) func(fdOp, string) {
		return func(o fdOp, den string) {
			if st, ok := o.out.(*unix.Stat_t); ok && o.op == "fstat" && o.at == den {
				f(st)
			}
		}
	}
	volume := func(f func(*unix.Statfs_t)) func(fdOp, string) {
		return func(o fdOp, den string) {
			if st, ok := o.out.(*unix.Statfs_t); ok && o.at == den {
				f(st)
			}
		}
	}
	conf := func(name, n int) func(fdOp, string) {
		return func(o fdOp, den string) {
			if p, ok := o.out.(*int); ok && o.op == "pathconf" && o.flags == name && o.at == den {
				*p = n
			}
		}
	}
	failing := func(op string, name int, err error) func(fdOp, string) error {
		return func(o fdOp, den string) error {
			if o.phase == "hold" && o.op == op && o.at == den && (op != "pathconf" || o.flags == name) {
				return err
			}
			return nil
		}
	}
	cases := []struct {
		name    string
		edit    func(o fdOp, den string)
		fail    func(o fdOp, den string) error
		uuidErr error
		why     string
	}{
		{name: "foreign-owner", edit: stat(func(st *unix.Stat_t) { st.Uid = euid + 1 }), why: errAccessNotOwned.Error()},
		{name: "system-immutable", edit: stat(func(st *unix.Stat_t) { st.Flags |= unix.SF_IMMUTABLE }), why: errHoldSystemLock.Error()},
		{name: "system-append", edit: stat(func(st *unix.Stat_t) { st.Flags |= unix.SF_APPEND }), why: errHoldSystemLock.Error()},
		{name: "not-local", edit: volume(func(st *unix.Statfs_t) { st.Flags &^= unix.MNT_LOCAL }), why: errHoldVolume.Error()},
		{name: "ownership-ignored", edit: volume(func(st *unix.Statfs_t) { st.Flags |= unix.MNT_IGNORE_OWNERSHIP }), why: errHoldVolume.Error()},
		{name: "no-access-lists", edit: conf(pcExtendedSecurity, 0), why: errHoldVolume.Error()},
		{name: "opaque-authorization", edit: conf(pcAuthOpaque, 1), why: errHoldVolume.Error()},
		{name: "indeterminate-query", edit: conf(pcAuthOpaque, -1), why: errHoldVolume.Error()},
		{name: "volume-query-fails", fail: failing("statfs", 0, unix.EIO), why: "query its volume: input/output error"},
		{name: "pathconf-fails", fail: failing("pathconf", pcExtendedSecurity, unix.EINVAL), why: "query its volume: invalid argument"},
		{name: "uuid-forward", uuidErr: fmt.Errorf("mbr_uid_to_uuid: %w", unix.ENOENT)},
		{name: "uuid-reverse", uuidErr: fmt.Errorf("mbr_uuid_to_id: %w", unix.ENOENT)},
		{name: "uuid-wrong-id", uuidErr: admitUserUUID(euid, me, euid+1, idTypeUID)},
		{name: "uuid-wrong-type", uuidErr: admitUserUUID(euid, me, euid, idTypeUID+1)},
		{name: "uuid-null", uuidErr: admitUserUUID(euid, [16]byte{}, euid, idTypeUID)},
		{name: "uuid-well-known", uuidErr: admitUserUUID(euid, wkgEveryone, euid, idTypeUID)},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			why := c.why
			if c.name[:4] == "uuid" {
				if c.uuidErr == nil {
					t.Fatal("fixture: admitUserUUID accepted the case")
				}
				why = c.uuidErr.Error()
				old := holdUserUUID
				holdUserUUID = func(uint32) ([16]byte, error) { return me, c.uuidErr }
				t.Cleanup(func() { holdUserUUID = old })
			}
			l := newLockedRun(t, bareRepo("den")+" && "+bareRepo("twin")+" && chmod 0555 den && chflags uchg den") // the lift needs eligibility too
			den, twin, ino, twinIno := l.path("den"), l.path("twin"), inoOf(t, l.path("den/HEAD")), inoOf(t, l.path("twin/HEAD"))
			notes, r := l.check(t, func(r *opRecorder) {
				if c.edit != nil { // both folders report the condition
					r.rewrite = func(o fdOp) {
						if o.phase == "hold" {
							c.edit(o, den)
							c.edit(o, twin)
						}
					}
				}
				if c.fail != nil {
					r.fail = func(o fdOp) error {
						if err := c.fail(o, den); err != nil {
							return err
						}
						return c.fail(o, twin)
					}
				}
			})
			if rn := renamesAt(r, den, "HEAD"); len(rn) != 1 || !deniedRename(rn[0].err) {
				t.Errorf("renames in den %+v, want one real denial", rn)
			}
			if inoOf(t, l.path("den/HEAD")) != ino {
				t.Error("den/HEAD moved")
			}
			if acl, flags := holdWrites(r, l.root); acl+flags != 0 {
				t.Errorf("%d setters and %d flag changes, want none", acl, flags)
			}
			if w := warnings(notes); len(w) != 1 || !strings.HasPrefix(w[0], "WARNING: could not set aside new git metadata at den/HEAD (") ||
				!strings.Contains(w[0], why) {
				t.Errorf("warnings %q, want one for den/HEAD naming %q", w, why)
			}
			held := heldAt(l.root, notes, "twin/HEAD")
			if rn := renamesAt(r, twin, "HEAD"); len(rn) != 1 || rn[0].err != nil || held == "" || inoOf(t, held) != twinIno {
				t.Errorf("twin: renames %+v, held %q, want one ordinary move of inode %d; notes %q", rn, held, twinIno, notes)
			}
		})
	}
	t.Run("source-refused", func(t *testing.T) {
		// The entry denies itself delete but may not be changed (another
		// owner): the parent's entry is tried, the rename stays refused, and
		// the WARNING gives the entry's reason.
		l := newLockedRun(t, bareRepo("den")+` && chmod +a "$(id -un) deny delete" den/HEAD && chmod 0555 den`)
		src := l.path("den/HEAD")
		notes, r := l.check(t, func(r *opRecorder) {
			r.rewrite = func(o fdOp) {
				if st, ok := o.out.(*unix.Stat_t); ok && o.phase == "hold" && o.op == "fstat" && o.at == src {
					st.Uid = euid + 1
				}
			}
		})
		if acl, _ := setters(r, l.path("den")); acl != 2 {
			t.Errorf("den: %d setters, want its entry set and taken back", acl)
		}
		if acl, flags := holdWrites(r, src); acl+flags != 0 {
			t.Errorf("den/HEAD: %d setters and %d flag changes, want none", acl, flags)
		}
		if w := warnings(notes); len(w) != 1 || !strings.HasPrefix(w[0], "WARNING: could not set aside new git metadata at den/HEAD (") ||
			!strings.Contains(w[0], errAccessNotOwned.Error()) {
			t.Errorf("warnings %q, want one for den/HEAD naming %q", w, errAccessNotOwned.Error())
		}
	})
	t.Run("source-system-lock", func(t *testing.T) {
		// The entry carries a system lock no change can get past (§7.3: by
		// schg, nothing changed): neither object is lifted or given an
		// entry, though the parent alone would have qualified.
		l := newLockedRun(t, bareRepo("den")+` && chmod +a "$(id -un) deny delete" den/HEAD && chmod 0555 den && chflags uchg den`)
		den, src := l.path("den"), l.path("den/HEAD")
		notes, r := l.check(t, func(r *opRecorder) {
			r.rewrite = func(o fdOp) {
				if st, ok := o.out.(*unix.Stat_t); ok && o.phase == "hold" &&
					(o.op == "fstat" && o.at == src || o.op == "fstatat" && o.at == den && o.name == "HEAD") {
					st.Flags |= unix.SF_IMMUTABLE
				}
			}
		})
		if rn := renamesAt(r, den, "HEAD"); len(rn) != 1 || !deniedRename(rn[0].err) {
			t.Errorf("renames in den %+v, want the ordinary one, refused", rn)
		}
		if acl, flags := holdWrites(r, l.root); acl+flags != 0 {
			t.Errorf("%d setters and %d flag changes, want none", acl, flags)
		}
		if w := warnings(notes); len(w) != 1 || !strings.HasPrefix(w[0], "WARNING: could not set aside new git metadata at den/HEAD (") ||
			!strings.Contains(w[0], errHoldSystemLock.Error()) {
			t.Errorf("warnings %q, want one for den/HEAD naming %q", w, errHoldSystemLock.Error())
		}
	})
}

// TestDarwinRenameLimit: with ownerAccessLimit lowered to 2, an object
// changed twice counts once, the last change allowed goes through, and the
// first refused one warns after every change of that rename is taken back.
// A lift known to need two new objects with one slot left lifts nothing; a
// lift that fails partway puts back what it lifted and attempts nothing; a
// descriptor the system will not give warns and leaks none.
func TestDarwinRenameLimit(t *testing.T) {
	// containment: GITMETA-POSTRUN-HOLD-DARWIN
	limit := func(t *testing.T, n int) {
		old := ownerAccessLimit
		ownerAccessLimit = n
		t.Cleanup(func() { ownerAccessLimit = old })
	}
	denyDelete := func(p string) string { return `chmod +a "$(id -un) deny delete" ` + p }
	t.Run("reuse-last-refusal", func(t *testing.T) {
		limit(t, 2)
		l := newLockedRun(t, dotGit("x")+" && "+denyDelete("x/.git")+" && chmod 0555 x/.git && "+
			bareRepo("z")+" && "+denyDelete("z/HEAD")+" && chmod 0555 z")
		fds := map[string]int{"x/.git": heldFD(t, l.path("x/.git")), "z": heldFD(t, l.path("z")), "z/HEAD": heldFD(t, l.path("z/HEAD"))}
		saved := map[string]objState{}
		for rel, fd := range fds {
			saved[rel] = stateFD(t, fd)
		}
		notes, r := l.check(t, nil)
		// x/.git: its HEAD's parent, then the source of its own rename.
		hx := heldAt(l.root, notes, "x/.git")
		if heldAt(l.root, notes, "x/.git/HEAD") == "" || hx == "" {
			t.Fatalf("x/.git/HEAD and x/.git not both held; notes %q", notes)
		}
		a1, f1 := setters(r, l.path("x/.git"))
		a2, f2 := setters(r, hx)
		if a1+a2 != 4 || f1+f2 != 0 {
			t.Errorf("x/.git: %d setters and %d flag changes, want two entries each set and taken back", a1+a2, f1+f2)
		}
		// z: the source's entry is the last change allowed, the parent's
		// refused, and the source's taken back.
		if acl, _ := setters(r, l.path("z/HEAD")); acl != 2 {
			t.Errorf("z/HEAD: %d setters, want its entry set and taken back", acl)
		}
		if ok, refused := opsAt(r, 0, "setACL", l.path("z")); ok+refused != 0 {
			t.Errorf("z: %d setters, want none", ok+refused)
		}
		if inoOf(t, l.path("z/HEAD")) != saved["z/HEAD"].ino {
			t.Error("z/HEAD moved")
		}
		for rel, fd := range fds {
			if got := stateFD(t, fd); !got.same(saved[rel]) {
				t.Errorf("%s after %+v, want its saved state %+v", rel, got, saved[rel])
			}
		}
		if w := warnings(notes); len(w) != 1 || !strings.HasPrefix(w[0], "WARNING: could not set aside new git metadata at z/HEAD (") ||
			!strings.Contains(w[0], errAccessLimit.Error()) {
			t.Errorf("warnings %q, want one for z/HEAD at the limit", w)
		}
	})
	t.Run("reuse-at-capacity", func(t *testing.T) {
		limit(t, 2)
		l := newLockedRun(t, bareRepo("a")+" && chmod 0555 a && "+dotGit("x")+" && "+denyDelete("x/.git")+" && chmod 0555 x/.git")
		notes, _ := l.check(t, nil)
		for _, rel := range []string{"a/HEAD", "x/.git/HEAD", "x/.git"} {
			if heldAt(l.root, notes, rel) == "" {
				t.Errorf("%s not held with every slot taken by it or before it; notes %q", rel, notes)
			}
		}
		if w := warnings(notes); len(w) != 0 {
			t.Errorf("warnings %q, want none", w)
		}
	})
	t.Run("lift-only-counts", func(t *testing.T) {
		limit(t, 1)
		l := newLockedRun(t, bareRepo("a")+" && chflags uchg a/HEAD && "+bareRepo("b")+" && chflags uchg b/HEAD")
		notes, _ := l.check(t, nil)
		held := 0
		for _, rel := range []string{"a/HEAD", "b/HEAD"} {
			if heldAt(l.root, notes, rel) != "" {
				held++
			}
		}
		if held != 1 {
			t.Errorf("%d of a/HEAD and b/HEAD held, want one: a lift is a change; notes %q", held, notes)
		}
		if w := warnings(notes); len(w) != 1 || !strings.Contains(w[0], errAccessLimit.Error()) {
			t.Errorf("warnings %q, want one at the limit", w)
		}
	})
	t.Run("two-new-one-slot", func(t *testing.T) {
		limit(t, 2)
		l := newLockedRun(t, bareRepo("a")+" && chmod 0555 a && "+bareRepo("b")+" && chflags uchg b/HEAD b")
		notes, r := l.check(t, nil)
		if heldAt(l.root, notes, "a/HEAD") == "" {
			t.Fatalf("a/HEAD not held; notes %q", notes)
		}
		for _, p := range []string{l.path("b"), l.path("b/HEAD")} {
			if ok, refused := opsAt(r, 0, "chflags", p); ok+refused != 0 {
				t.Errorf("%s: %d flag changes, want none before the refusal", p, ok+refused)
			}
		}
		if w := warnings(notes); len(w) != 1 || !strings.HasPrefix(w[0], "WARNING: could not set aside new git metadata at b/HEAD (") ||
			!strings.Contains(w[0], errAccessLimit.Error()) {
			t.Errorf("warnings %q, want one for b/HEAD at the limit", w)
		}
	})
	t.Run("partial-lift", func(t *testing.T) {
		l := newLockedRun(t, bareRepo("b")+" && chflags uchg b/HEAD b && "+bareRepo("c"))
		bfd, hfd := heldFD(t, l.path("b")), heldFD(t, l.path("b/HEAD"))
		bSaved, hSaved := stateFD(t, bfd), stateFD(t, hfd)
		var seen []string
		observeHold(t, func(_ int, rel, op string, _ bool) { seen = append(seen, rel+" "+op) })
		notes, r := l.check(t, func(r *opRecorder) {
			r.fail = func(o fdOp) error {
				if o.phase == "hold" && o.op == "chflags" && o.at == l.path("b") && uint32(o.flags) == bSaved.flags&^abiUserLocks {
					return unix.EIO // the parent's lift fails, after the entry's
				}
				return nil
			}
		})
		var headFlags []uint32
		for _, o := range r.ops {
			if o.op == "chflags" && o.at == l.path("b/HEAD") && o.err == nil {
				headFlags = append(headFlags, uint32(o.flags))
			}
		}
		if want := []uint32{hSaved.flags &^ abiUserLocks, hSaved.flags}; !slices.Equal(headFlags, want) {
			t.Errorf("b/HEAD flag changes %#x, want lifted then put back %#x", headFlags, want)
		}
		if ok, refused := opsAt(r, 0, "chflags", l.path("b")); ok != 0 || refused != 1 {
			t.Errorf("b: %d flag changes and %d refused, want only the failed lift", ok, refused)
		}
		if len(seen) != 0 {
			t.Errorf("observed %q, want nothing for a partial lift", seen)
		}
		if rn := renamesAt(r, l.path("b"), "HEAD"); len(rn) != 1 || !deniedRename(rn[0].err) {
			t.Errorf("renames in b %+v, want only the ordinary one", rn)
		}
		if got := stateFD(t, bfd); !got.same(bSaved) {
			t.Errorf("b after %+v, want %+v", got, bSaved)
		}
		if got := stateFD(t, hfd); !got.same(hSaved) {
			t.Errorf("b/HEAD after %+v, want %+v", got, hSaved)
		}
		if w := warnings(notes); len(w) != 1 || !strings.HasPrefix(w[0], "WARNING: could not set aside new git metadata at b/HEAD (") ||
			!strings.Contains(w[0], "lift its lock: input/output error") {
			t.Errorf("warnings %q, want one for b/HEAD's failed lift", w)
		}
		if heldAt(l.root, notes, "c/HEAD") == "" {
			t.Errorf("c/HEAD not held; notes %q", notes)
		}
	})
	t.Run("emfile", func(t *testing.T) {
		l := newLockedRun(t, bareRepo("e")+" && chmod 0555 e")
		ino := inoOf(t, l.path("e/HEAD"))
		before, injected := fdCount(t), 0
		notes, r := l.check(t, func(r *opRecorder) {
			r.fail = func(o fdOp) error {
				if o.phase == "hold" && o.op == "dup" && injected == 0 && len(renamesOf(r, "HEAD")) > 0 {
					injected++
					return unix.EMFILE // the journal's own descriptor of the parent
				}
				return nil
			}
		})
		if injected != 1 {
			t.Fatalf("EMFILE injected %d times, want once", injected)
		}
		if after := fdCount(t); after != before && !lockedRunPublic {
			t.Errorf("%d descriptors open after the check, %d before", after, before)
		}
		if acl, flags := holdWrites(r, l.root); acl+flags != 0 {
			t.Errorf("%d setters and %d flag changes, want none", acl, flags)
		}
		if inoOf(t, l.path("e/HEAD")) != ino {
			t.Error("e/HEAD moved")
		}
		if w := warnings(notes); len(w) != 1 || !strings.HasPrefix(w[0], "WARNING: could not set aside new git metadata at e/HEAD (") ||
			!strings.Contains(w[0], "open the folder holding it: too many open files") {
			t.Errorf("warnings %q, want one for e/HEAD's descriptor", w)
		}
	})
}

// TestDarwinRestoreReadback: every change a rename made is undone newest
// first and read back through independent descriptors; an ACL the check
// cannot classify as its own grant is never overwritten; a restore it cannot
// verify is one WARNING and stops the pass (§5.2, call 22).
func TestDarwinRestoreReadback(t *testing.T) {
	// containment: GITMETA-POSTRUN-HOLD-DARWIN
	me := myUUID(t)
	denyDelete := func(p string) string { return `chmod +a "$(id -un) deny delete" ` + p }
	later := " && " + bareRepo("c") + " && chmod 0555 c" // a later item the pass would hold
	// bareRun is a fixture bare (with the later item c) and independent
	// descriptors of bare and bare/HEAD with their saved states.
	type bareRun struct {
		*lockedRun
		pfd, hfd       int
		pSaved, hSaved objState
		later          gitEntryID // c/HEAD
	}
	newBare := func(t *testing.T, during string) *bareRun {
		l := newLockedRun(t, bareRepo("bare")+" && "+during+later)
		b := &bareRun{lockedRun: l, pfd: heldFD(t, l.path("bare")), hfd: heldFD(t, l.path("bare/HEAD"))}
		b.pSaved, b.hSaved = stateFD(t, b.pfd), stateFD(t, b.hfd)
		b.later = entryIDOf(t, l.path("c/HEAD"))
		return b
	}
	restored := func(t *testing.T, b *bareRun) {
		t.Helper()
		if got := stateFD(t, b.pfd); !got.same(b.pSaved) {
			t.Errorf("bare after %+v, want %+v", got, b.pSaved)
		}
		if got := stateFD(t, b.hfd); !got.same(b.hSaved) {
			t.Errorf("bare/HEAD after %+v, want %+v", got, b.hSaved)
		}
	}
	// refusedOnce checks a rename refused with no hold: one WARNING for
	// bare/HEAD naming why, bare/HEAD in place, the later item held.
	refusedOnce := func(t *testing.T, b *bareRun, notes []string, why string) {
		t.Helper()
		if w := warnings(notes); len(w) != 1 || !strings.HasPrefix(w[0], "WARNING: could not set aside new git metadata at bare/HEAD (") ||
			!strings.Contains(w[0], why) {
			t.Errorf("warnings %q, want one for bare/HEAD naming %q", w, why)
		}
		if inoOf(t, b.path("bare/HEAD")) != b.hSaved.ino {
			t.Error("bare/HEAD moved")
		}
		if held := requireHeldOnDisk(t, b.path("c/HEAD"), b.later); heldAt(b.root, notes, "c/HEAD") != held {
			t.Errorf("c/HEAD held on disk at %q, not as the notes say; notes %q", held, notes)
		}
	}
	// stoppedAfter checks a stopped pass: the stop line first and nothing
	// attempted on the later item.
	stoppedAfter := func(t *testing.T, b *bareRun, notes []string, r *opRecorder) {
		t.Helper()
		if len(notes) == 0 || notes[0] != stoppedGitCheck {
			t.Errorf("notes %q, want the stop line first", notes)
		}
		if ops := holdOpsUnder(r, b.path("c")); len(ops) != 0 {
			t.Errorf("forward work on the later item after the stop: %+v", ops)
		}
	}
	one := func(e1 rawACL) rawACL { return e1 }
	t.Run("initial-read", func(t *testing.T) {
		entry := testACE{me, aceDeny, rightDelete}
		bad := func(f func(b []byte)) rawACL { b := filesecOf(0, entry); f(b); return rawACL(b) }
		full := make([]testACE, aclMaxEntries)
		for i := range full {
			full[i] = testACE{everyoneUUID, aceDeny, rightWriteData}
		}
		for _, c := range []struct {
			name   string
			during string
			acl    rawACL // what the parent's ACL reads as; nil: its read fails once
			why    string
		}{
			{"read-fails", "chmod 0555 bare && chflags uchg bare", nil, "read its access list: input/output error"},
			{"short", "chmod 0555 bare && chflags uchg bare", one(filesecOf(0)[:filesecHeader-4]), "unhandled ACL representation"},
			{"magic", "chmod 0555 bare && chflags uchg bare", bad(func(b []byte) { binary.NativeEndian.PutUint32(b, filesecMagic+1) }), "unhandled ACL representation"},
			{"no-acl", "chmod 0555 bare && chflags uchg bare", bad(func(b []byte) { binary.NativeEndian.PutUint32(b[36:], filesecNoACL) }), "unhandled ACL representation"},
			{"count", "chmod 0555 bare && chflags uchg bare", bad(func(b []byte) { binary.NativeEndian.PutUint32(b[36:], 2) }), "unhandled ACL representation"},
			{"acl-flags", "chmod 0555 bare && chflags uchg bare", one(filesecOf(1, entry)), "unhandled ACL representation"},
			{"entry-kind", "chmod 0555 bare && chflags uchg bare", one(filesecOf(0, testACE{me, 3, rightDelete})), "unhandled ACL representation"},
			{"entry-flags", "chmod 0555 bare && chflags uchg bare", one(filesecOf(0, testACE{me, aceDeny | 1<<9, rightDelete})), "unhandled ACL representation"},
			{"full", "chmod 0555 bare", one(filesecOf(0, full...)), "ACL already holds 128 entries"},
		} {
			t.Run(c.name, func(t *testing.T) {
				b := newBare(t, c.during)
				failed := 0
				notes, r := b.check(t, func(r *opRecorder) {
					if c.acl == nil {
						r.fail = func(o fdOp) error {
							if o.phase == "hold" && o.op == "readACL" && o.at == b.path("bare") && failed == 0 {
								failed++
								return unix.EIO
							}
							return nil
						}
						return
					}
					r.rewrite = func(o fdOp) {
						if a, ok := o.out.(*rawACL); ok && o.phase == "hold" && o.at == b.path("bare") {
							*a = append(rawACL(nil), c.acl...)
						}
					}
				})
				for _, op := range []string{"chflags", "setACL"} {
					if ok, refused := opsAt(r, 0, op, b.path("bare")); ok+refused != 0 {
						t.Errorf("bare: %d %s calls, want none on the refused object", ok+refused, op)
					}
				}
				restored(t, b)
				refusedOnce(t, b, notes, c.why)
			})
		}
	})
	t.Run("preflight", func(t *testing.T) {
		t.Run("parent-after-source", func(t *testing.T) {
			b := newBare(t, "chflags uchg bare/HEAD && chmod 0555 bare")
			notes, r := b.check(t, func(r *opRecorder) {
				r.fail = func(o fdOp) error {
					if o.phase == "hold" && o.op == "readACL" && o.at == b.path("bare") {
						return unix.EIO
					}
					return nil
				}
			})
			if ok, _ := opsAt(r, 0, "chflags", b.path("bare/HEAD")); ok != 2 {
				t.Errorf("bare/HEAD: %d flag changes, want its lift and its re-lock", ok)
			}
			if ok, refused := opsAt(r, 0, "chflags", b.path("bare")); ok+refused != 0 {
				t.Errorf("bare: %d flag changes, want none", ok+refused)
			}
			restored(t, b)
			refusedOnce(t, b, notes, "read its access list: input/output error")
		})
		// An access list the check could not restore exactly is refused on
		// its snapshot, before the lift or setter the hold needs (call 24).
		for _, c := range []struct {
			name string
			acl  []byte
		}{
			{"deferred-inheritance", filesecOf(1<<16, testACE{me, aceDeny, rightDelete})},
			{"audit-flag", filesecOf(0, testACE{me, aceDeny | 1<<9, rightDelete})},
			{"audit-kind", filesecOf(0, testACE{me, 3, rightDelete})},
		} {
			t.Run("unhandled-"+c.name, func(t *testing.T) {
				b := newBare(t, "chmod 0555 bare && chflags uchg bare")
				rewritten := 0
				notes, r := b.check(t, func(r *opRecorder) {
					r.rewrite = func(o fdOp) {
						if acl, ok := o.out.(*rawACL); ok && o.phase == "hold" && o.at == b.path("bare") {
							*acl = rawACL(slices.Clone(c.acl))
							rewritten++
						}
					}
				})
				if rewritten == 0 {
					t.Fatal("fixture: the hold never read bare's access list")
				}
				if ok, refused := opsAt(r, 0, "chflags", b.path("bare")); ok+refused != 0 {
					t.Errorf("bare: %d flag changes, want none", ok+refused)
				}
				if ok, refused := opsAt(r, 0, "setACL", b.path("bare")); ok+refused != 0 {
					t.Errorf("bare: %d setters, want none", ok+refused)
				}
				restored(t, b)
				refusedOnce(t, b, notes, errACLUnhandled.Error())
			})
		}
		for _, e := range []error{
			fmt.Errorf("acl_copy_int_native: %w", unix.EINVAL),
			fmt.Errorf("filesec_init: %w", unix.ENOMEM),
			fmt.Errorf("filesec_set_property: %w", unix.EINVAL),
		} {
			t.Run("prepare-"+strings.SplitN(e.Error(), ":", 2)[0], func(t *testing.T) {
				b := newBare(t, "chmod 0555 bare && chflags uchg bare")
				old, calls := holdPrepareACL, 0
				holdPrepareACL = func(a rawACL) (*preparedACL, error) {
					if calls++; calls == 1 { // bare's grant; the later item's is real
						return nil, e
					}
					return old(a)
				}
				t.Cleanup(func() { holdPrepareACL = old })
				notes, r := b.check(t, nil)
				if ok, _ := opsAt(r, 0, "chflags", b.path("bare")); ok != 2 {
					t.Errorf("bare: %d flag changes, want only the lift around the retry and its re-lock", ok)
				}
				if ok, refused := opsAt(r, 0, "setACL", b.path("bare")); ok+refused != 0 {
					t.Errorf("bare: %d setters, want none", ok+refused)
				}
				restored(t, b)
				refusedOnce(t, b, notes, "prepare its access entry: "+e.Error())
			})
		}
		t.Run("refused-after-stop", func(t *testing.T) {
			b := newBare(t, "chmod 0555 bare && chflags uchg bare")
			relockFailed := 0
			notes, r := b.check(t, func(r *opRecorder) {
				r.fail = func(o fdOp) error {
					if relockFailed == 0 && o.phase == "hold" && o.op == "chflags" && o.at == b.path("bare") && uint32(o.flags) == b.pSaved.flags {
						relockFailed++
						return unix.EIO // the re-lock after the lifted try fails: the stop latches
					}
					return nil
				}
			})
			if relockFailed != 1 {
				t.Fatalf("fixture: %d failed re-locks", relockFailed)
			}
			if rn := renamesAt(r, b.path("bare"), "HEAD"); len(rn) != 2 || !deniedRename(rn[0].err) || !deniedRename(rn[1].err) {
				t.Errorf("renames in bare %+v, want the denial and the lifted try's", rn)
			}
			if ok, refused := opsAt(r, 0, "setACL", b.path("bare")); ok+refused != 0 {
				t.Errorf("bare: %d setters after the stop, want none", ok+refused)
			}
			stoppedAfter(t, b, notes, r)
		})
		t.Run("failed-lift-no-escalation", func(t *testing.T) {
			// The lift around the first try is refused (EPERM): the rename was
			// never tried, so no entry is added; the lift's error is the hold's.
			b := newBare(t, "chmod 0555 bare && chflags uchg bare")
			failed := 0
			notes, r := b.check(t, func(r *opRecorder) {
				r.fail = func(o fdOp) error {
					if failed == 0 && o.phase == "hold" && o.op == "chflags" && o.at == b.path("bare") && uint32(o.flags) == b.pSaved.flags&^abiUserLocks {
						failed++
						return unix.EPERM
					}
					return nil
				}
			})
			if failed != 1 {
				t.Fatalf("fixture: %d failed lifts", failed)
			}
			if rn := renamesAt(r, b.path("bare"), "HEAD"); len(rn) != 1 || !deniedRename(rn[0].err) {
				t.Errorf("renames in bare %+v, want only the ordinary denial", rn)
			}
			if ok, refused := opsAt(r, 0, "setACL", b.path("bare")); ok+refused != 0 {
				t.Errorf("bare: %d setters, want none", ok+refused)
			}
			restored(t, b)
			refusedOnce(t, b, notes, "lift its lock: operation not permitted")
		})
		for _, c := range []struct{ name, act string }{
			{"budget-ends", ""},
			{"parent-moved", "mv bare bare.was && mkdir bare"},
			{"acl-changed", `chmod +a "nobody allow list" bare`},
			{"mode-changed", "chmod 0705 bare"},
			{"lock-added", "chflags uchg bare"},
			{"owner-changed", "true"}, // reported through the hold's own stat calls
		} {
			if c.name == "budget-ends" && lockedRunPublic {
				continue // the ending budget needs the checker-budget seam, reachable only directly
			}
			t.Run("grant-window-"+c.name, func(t *testing.T) {
				// The window between preparing the parent's entry and its
				// setter: the budget ends, the parent moves, or a writer
				// changes its access list. Nothing is written.
				b := newBare(t, "chmod 0555 bare")
				ctx, cancel := context.WithCancel(context.Background())
				t.Cleanup(cancel)
				if c.act == "" { // only the ending budget needs the checker-budget seam
					b.ctx = ctx
				}
				old, calls := holdPrepareACL, 0
				var actErr error
				var wrote objState
				holdPrepareACL = func(a rawACL) (*preparedACL, error) {
					if calls++; calls == 1 { // bare's grant
						if c.act == "" {
							cancel()
						} else {
							actErr = shIn(b.root, c.act)
							wrote = stateFD(t, b.pfd)
						}
					}
					return old(a)
				}
				t.Cleanup(func() { holdPrepareACL = old })
				notes, r := b.check(t, func(r *opRecorder) {
					if c.name == "owner-changed" {
						r.rewrite = func(o fdOp) {
							if st, ok := o.out.(*unix.Stat_t); ok && calls > 0 && o.phase == "hold" && o.op == "fstat" && o.at == b.path("bare") {
								st.Uid++
							}
						}
					}
				})
				if calls == 0 || actErr != nil {
					t.Fatalf("fixture: %d preparations (%v)", calls, actErr)
				}
				for _, p := range []string{b.path("bare"), b.path("bare.was")} {
					if acl, flags := holdWrites(r, p); acl+flags != 0 {
						t.Errorf("%s: %d setters and %d flag changes, want none", p, acl, flags)
					}
				}
				if got := stateFD(t, b.hfd); !got.same(b.hSaved) {
					t.Errorf("bare/HEAD after %+v, want %+v", got, b.hSaved)
				}
				switch c.name {
				case "budget-ends":
					restored(t, b)
					if len(notes) == 0 || notes[0] != incompleteGitCheck {
						t.Errorf("notes %q, want the incomplete-check line first", notes)
					}
				case "parent-moved":
					restored(t, b)
					if w := warnings(notes); len(w) != 1 || !strings.HasPrefix(w[0], "WARNING: could not set aside new git metadata at bare/HEAD (") ||
						!strings.Contains(w[0], errAccessMoved.Error()) {
						t.Errorf("warnings %q, want one for bare/HEAD naming %q", w, errAccessMoved.Error())
					}
				case "acl-changed":
					if got := stateFD(t, b.pfd); !got.same(wrote) || got.acl.sameACL(b.pSaved.acl) {
						t.Errorf("bare after %+v, want the writer's %+v left alone", got, wrote)
					}
					refusedOnce(t, b, notes, "it changed during the check")
				case "mode-changed", "lock-added":
					if got := stateFD(t, b.pfd); !got.same(wrote) {
						t.Errorf("bare after %+v, want the writer's %+v left alone", got, wrote)
					}
					refusedOnce(t, b, notes, "it changed during the check")
				case "owner-changed":
					restored(t, b)
					refusedOnce(t, b, notes, errAccessNotOwned.Error())
				}
			})
		}
		t.Run("flags-changed-before-lift", func(t *testing.T) {
			// A third party adds a flag between two lifted tries (the first
			// collides): the second lift would clear it, so it is not made.
			b := newBare(t, "chflags uchg bare")
			taken, writes := 0, 0
			var writeErr error
			var wrote objState
			old := heldGitBeforeRename
			heldGitBeforeRename = func(rel string) {
				if old != nil {
					old(rel)
				}
				if rel == "bare/HEAD" && taken == 1 && writes == 0 {
					writes++
					writeErr = shIn(b.root, "chflags uchg,nodump bare")
					wrote = stateFD(t, b.pfd)
				}
			}
			t.Cleanup(func() { heldGitBeforeRename = old })
			notes, r := b.check(t, func(r *opRecorder) {
				r.fail = func(o fdOp) error {
					if o.phase == "hold" && o.op == "rename" && o.at == b.path("bare") && taken == 0 && len(renamesAt(r, b.path("bare"), "HEAD")) == 1 {
						taken++
						return unix.EEXIST // the lifted try's held name is taken
					}
					return nil
				}
			})
			if taken != 1 || writes != 1 || writeErr != nil {
				t.Fatalf("fixture: %d collisions, %d writes (%v)", taken, writes, writeErr)
			}
			if ok, _ := opsAt(r, 0, "chflags", b.path("bare")); ok != 2 {
				t.Errorf("bare: %d flag changes, want only the first lift and its re-lock", ok)
			}
			if got := stateFD(t, b.pfd); !got.same(wrote) {
				t.Errorf("bare after %+v, want the third party's %+v", got, wrote)
			}
			// The readback sees the third party's flags too: a restore
			// WARNING, and the stop.
			stoppedAfter(t, b, notes, r)
			if w := warnings(notes); !slices.ContainsFunc(w, func(s string) bool {
				return strings.HasPrefix(s, "WARNING: could not set aside new git metadata at bare/HEAD (") && strings.Contains(s, "it changed during the check")
			}) {
				t.Errorf("warnings %q, want bare/HEAD's naming the change", w)
			}
		})
		t.Run("collision-after-stop", func(t *testing.T) {
			b := newBare(t, "chmod 0555 bare && chflags uchg bare")
			taken, relockFailed := 0, 0
			notes, r := b.check(t, func(r *opRecorder) {
				r.fail = func(o fdOp) error {
					if o.phase != "hold" || o.at != b.path("bare") || !setAt(r, b.path("bare")) {
						return nil
					}
					switch {
					case o.op == "rename" && taken == 0:
						taken++
						return unix.EEXIST // the first held name is taken
					case o.op == "chflags" && taken == 1 && relockFailed == 0 && uint32(o.flags) == b.pSaved.flags:
						relockFailed++
						return unix.EIO // the re-lock after that try fails: the stop latches
					}
					return nil
				}
			})
			if taken != 1 || relockFailed != 1 {
				t.Fatalf("fixture: %d collisions, %d failed re-locks", taken, relockFailed)
			}
			if rn := renamesAt(r, b.path("bare"), "HEAD"); len(rn) != 3 || !deniedRename(rn[0].err) || !deniedRename(rn[1].err) || !errors.Is(rn[2].err, unix.EEXIST) {
				t.Errorf("renames in bare %+v, want the denial, the lift's retry and the collision, no try after the stop", rn)
			}
			if n := lookupsAfterStop(r, b.path("bare"), "HEAD"); n != 0 {
				t.Errorf("%d lookups of HEAD after the stop, want none: no next held name is checked", n)
			}
			if len(notes) == 0 || notes[0] != stoppedGitCheck {
				t.Errorf("notes %q, want the stop line first", notes)
			}
		})
		t.Run("collision", func(t *testing.T) {
			b := newBare(t, "chmod 0555 bare && chflags uchg bare")
			lifts := 0
			observeHold(t, func(fd int, rel, op string, _ bool) {
				if op == "lift" && rel == "bare" {
					lifts++
					if s := stateFD(t, b.pfd); s.flags != b.pSaved.flags {
						t.Errorf("bare observed with flags %#x, want the saved %#x", s.flags, b.pSaved.flags)
					}
				}
			})
			taken := 0
			notes, r := b.check(t, func(r *opRecorder) {
				r.fail = func(o fdOp) error {
					if o.phase == "hold" && o.op == "rename" && o.at == b.path("bare") && taken == 0 && setAt(r, b.path("bare")) {
						taken++
						return unix.EEXIST // the first held name is taken
					}
					return nil
				}
			})
			held := heldAt(b.root, notes, "bare/HEAD")
			if taken != 1 || !strings.HasSuffix(held, "-2") || inoOf(t, held) != b.hSaved.ino {
				t.Errorf("held at %q after %d collisions, want the -2 name", held, taken)
			}
			if ok, _ := opsAt(r, 0, "chflags", b.path("bare")); lifts == 0 || ok != 2*lifts {
				t.Errorf("bare: %d flag changes for %d observed lifts, want a lift and a re-lock each", ok, lifts)
			}
			if got := stateFD(t, b.pfd); !got.same(b.pSaved) {
				t.Errorf("bare after %+v, want %+v", got, b.pSaved)
			}
		})
	})
	for _, c := range []struct {
		name    string
		fail    bool // the verification read fails; else it reads altered
		altered rawACL
	}{
		{"install-read", true, nil},
		{"altered-install", false, rawACL(filesecOf(0, testACE{me, acePermit, rightDeleteChild | rightAddFile}, testACE{me, acePermit, rightSearch}))},
	} {
		t.Run(c.name, func(t *testing.T) {
			b := newBare(t, "chmod 0555 bare")
			after := func(r *opRecorder, o fdOp) bool {
				return o.phase == "hold" && o.op == "readACL" && o.at == b.path("bare") && setAt(r, b.path("bare"))
			}
			hits := 0
			notes, r := b.check(t, func(r *opRecorder) {
				if c.fail {
					r.fail = func(o fdOp) error {
						if hits == 0 && after(r, o) {
							hits++
							return unix.EIO
						}
						return nil
					}
					return
				}
				r.rewrite = func(o fdOp) {
					if hits == 0 && after(r, o) {
						hits++
						*o.out.(*rawACL) = append(rawACL(nil), c.altered...)
					}
				}
			})
			if hits != 1 {
				t.Fatalf("the verification read was reached %d times, want once", hits)
			}
			if rn := renamesAt(r, b.path("bare"), "HEAD"); len(rn) != 1 || !deniedRename(rn[0].err) {
				t.Errorf("renames in bare %+v, want only the ordinary denial", rn)
			}
			if acl, _ := setters(r, b.path("bare")); acl != 2 {
				t.Errorf("bare: %d setters, want its entry set and taken back", acl)
			}
			restored(t, b)
			stoppedAfter(t, b, notes, r)
			if w := warnings(notes[1:]); len(w) != 1 || !strings.HasPrefix(w[0], "WARNING: could not set aside new git metadata at bare/HEAD (") ||
				!strings.Contains(w[0], errHoldUnverified.Error()) {
				t.Errorf("warnings %q, want one for bare/HEAD's unverified entry", w)
			}
		})
	}
	t.Run("third-value", func(t *testing.T) {
		for _, c := range []struct {
			name, writer string
			third        bool
		}{{"writer", `chmod +a "nobody allow list" bare`, true}, {"already-original", "chmod -N bare", false}} {
			t.Run(c.name, func(t *testing.T) {
				b := newBare(t, "chmod 0555 bare")
				var wrote objState
				var writeErr error
				writes := 0
				notes, r := b.check(t, func(r *opRecorder) {
					r.fail = func(o fdOp) error {
						if writes == 0 && o.phase == "hold" && o.op == "readACL" && o.at == b.path("bare") && movedFrom(r, b.path("bare"), "HEAD") {
							writes++ // a writer, between the move and the ordinary comparison
							writeErr = shIn(b.root, c.writer)
							wrote = stateFD(t, b.pfd)
						}
						return nil
					}
				})
				if writes != 1 || writeErr != nil {
					t.Fatalf("fixture: %d writes (%v)", writes, writeErr)
				}
				if heldAt(b.root, notes, "bare/HEAD") == "" {
					t.Fatalf("bare/HEAD not held; notes %q", notes)
				}
				if acl, _ := setters(r, b.path("bare")); acl != 1 {
					t.Errorf("bare: %d setters, want only the grant", acl)
				}
				if !c.third {
					restored(t, b)
					if w := warnings(notes); len(w) != 0 {
						t.Errorf("warnings %q, want none", w)
					}
					if heldAt(b.root, notes, "c/HEAD") == "" {
						t.Errorf("c/HEAD not held after a verified restore; notes %q", notes)
					}
					return
				}
				if got := stateFD(t, b.pfd); !got.same(wrote) || wrote.acl.sameACL(b.pSaved.acl) {
					t.Errorf("bare after %+v, want the writer's %+v left alone", got, wrote)
				}
				stoppedAfter(t, b, notes, r)
				if w := warnings(notes[1:]); !slices.Equal(w, []string{restoreWarning("bare", b.pSaved, errHoldConflict.Error(), true)}) {
					t.Errorf("warnings %q, want the one restore WARNING for bare", w)
				}
			})
		}
	})
	t.Run("lift-only-writer", func(t *testing.T) {
		b := newBare(t, "chflags uchg bare")
		writes := 0
		var writeErr error
		notes, r := b.check(t, func(r *opRecorder) {
			r.fail = func(o fdOp) error {
				if writes == 0 && o.phase == "hold" && o.op == "rename" && o.at == b.path("bare") && o.name == "HEAD" &&
					len(renamesAt(r, b.path("bare"), "HEAD")) == 1 {
					writes++ // a writer while the lock is lifted for the try
					writeErr = shIn(b.root, `chmod +a "nobody allow list" bare`)
				}
				return nil
			}
		})
		if writes != 1 || writeErr != nil {
			t.Fatalf("fixture: %d writes (%v)", writes, writeErr)
		}
		if heldAt(b.root, notes, "bare/HEAD") == "" {
			t.Fatalf("bare/HEAD not held; notes %q", notes)
		}
		if acl, _ := setters(r, b.path("bare")); acl != 0 {
			t.Errorf("bare: %d setters, want only lifts", acl)
		}
		if got := stateFD(t, b.pfd); got.acl.sameACL(b.pSaved.acl) {
			t.Error("bare's access list was put back; want the writer's left alone")
		}
		stoppedAfter(t, b, notes, r)
		if w := warnings(notes[1:]); !slices.Equal(w, []string{restoreWarning("bare", b.pSaved, errHoldConflict.Error(), false)}) {
			t.Errorf("warnings %q, want the one restore WARNING for bare", w)
		}
	})
	t.Run("final-comparison", func(t *testing.T) {
		for _, c := range []struct {
			name, writer string
			fail         bool
			window       bool   // the setter window opens
			why          string // the restore WARNING's reason; "" for none
		}{
			{name: "expected", window: true},
			{name: "original", writer: "chflags nouchg bare && chmod -N bare && chflags uchg bare"},
			{name: "third", writer: `chflags nouchg bare && chmod +a "nobody allow list" bare && chflags uchg bare`, why: errHoldConflict.Error()},
			{name: "read-fails", fail: true, why: "reading its access list failed: input/output error"},
		} {
			t.Run(c.name, func(t *testing.T) {
				b := newBare(t, denyDelete("bare/HEAD")+" && chmod 0555 bare && chflags uchg bare")
				mark, hits := -1, 0
				var writeErr error
				var wrote objState
				notes, r := b.check(t, func(r *opRecorder) {
					old := holdPrepareACL
					holdPrepareACL = func(a rawACL) (*preparedACL, error) {
						if mark < 0 && movedFrom(r, b.path("bare"), "HEAD") {
							mark = len(r.ops) // the parent's restore is prepared
						}
						return old(a)
					}
					t.Cleanup(func() { holdPrepareACL = old })
					r.fail = func(o fdOp) error {
						if mark < 0 || hits > 0 || o.phase != "hold" || o.op != "readACL" || o.at != b.path("bare") {
							return nil
						}
						hits++ // the final comparison
						if c.fail {
							return unix.EIO
						}
						if c.writer != "" {
							writeErr = shIn(b.root, c.writer)
							wrote = stateFD(t, b.pfd)
						}
						return nil
					}
				})
				if mark < 0 || hits != 1 || writeErr != nil {
					t.Fatalf("fixture: final comparison at %d reached %d times (%v)", mark, hits, writeErr)
				}
				if heldAt(b.root, notes, "bare/HEAD") == "" {
					t.Fatalf("bare/HEAD not held; notes %q", notes)
				}
				lifts, _ := opsAt(r, mark, "chflags", b.path("bare"))
				sets, _ := opsAt(r, mark, "setACL", b.path("bare"))
				if want := map[bool]int{true: 2, false: 0}[c.window]; lifts != want || sets != want/2 {
					t.Errorf("after the comparison: %d flag changes and %d setters, want %d and %d", lifts, sets, want, want/2)
				}
				if got := stateFD(t, b.hfd); !got.same(b.hSaved) {
					t.Errorf("bare/HEAD after %+v, want its saved state", got)
				}
				if c.why == "" {
					restored(t, b)
					if w := warnings(notes); len(w) != 0 {
						t.Errorf("warnings %q, want none", w)
					}
					if heldAt(b.root, notes, "c/HEAD") == "" {
						t.Errorf("c/HEAD not held; notes %q", notes)
					}
					return
				}
				got := stateFD(t, b.pfd)
				if c.writer != "" && !got.same(wrote) {
					t.Errorf("bare after %+v, want the writer's %+v left alone", got, wrote)
				}
				if c.fail && (got.acl.count() != b.pSaved.acl.count()+1 || got.flags != b.pSaved.flags) {
					t.Errorf("bare after %+v, want the grant left in place under the saved flags", got)
				}
				stoppedAfter(t, b, notes, r)
				if w := warnings(notes[1:]); !slices.Equal(w, []string{restoreWarning("bare", b.pSaved, c.why, true)}) {
					t.Errorf("warnings %q, want the one restore WARNING for bare", w)
				}
			})
		}
	})
	t.Run("restore-error", func(t *testing.T) {
		for _, c := range []struct {
			name, why string
			fail      func(r *opRecorder, b *bareRun, o fdOp) error
			rewrite   func(r *opRecorder, b *bareRun, o fdOp)
		}{
			{name: "enospc", why: "restoring its access list failed: no space left on device",
				fail: func(r *opRecorder, b *bareRun, o fdOp) error {
					if o.op == "setACL" && o.at == b.path("bare") && movedFrom(r, b.path("bare"), "HEAD") {
						return unix.ENOSPC
					}
					return nil
				}},
			{name: "relock-eio", why: "re-locking it failed: input/output error",
				fail: func(r *opRecorder, b *bareRun, o fdOp) error {
					if o.op == "chflags" && o.at == b.path("bare") && uint32(o.flags) == b.pSaved.flags && movedFrom(r, b.path("bare"), "HEAD") {
						if ok, _ := opsAt(r, 0, "setACL", b.path("bare")); ok == 2 {
							return unix.EIO
						}
					}
					return nil
				}},
			{name: "relock-readback", why: "its flags read back as none",
				rewrite: func(r *opRecorder, b *bareRun, o fdOp) {
					last := r.ops[len(r.ops)-1]
					if st, ok := o.out.(*unix.Stat_t); ok && o.op == "fstat" && o.at == b.path("bare") && movedFrom(r, b.path("bare"), "HEAD") &&
						last.op == "chflags" && last.at == b.path("bare") && last.err == nil && uint32(last.flags) == b.pSaved.flags {
						st.Flags = 0 // the re-lock after the restore setter reads back unlocked
					}
				}},
			{name: "mode-readback", why: "its mode reads back as 0557",
				rewrite: func(r *opRecorder, b *bareRun, o fdOp) {
					if st, ok := o.out.(*unix.Stat_t); ok && o.op == "fstat" && o.at == b.path("bare") && movedFrom(r, b.path("bare"), "HEAD") {
						st.Mode |= 0o002 // a third party's mode, seen after the move
					}
				}},
			{name: "unequal-readback", why: errHoldConflict.Error(),
				rewrite: func(r *opRecorder, b *bareRun, o fdOp) {
					if a, ok := o.out.(*rawACL); ok && o.at == b.path("bare") {
						if n, _ := opsAt(r, 0, "setACL", b.path("bare")); n == 2 {
							*a = rawACL(filesecOf(0, testACE{me, acePermit, rightSearch}))
						}
					}
				}},
		} {
			t.Run(c.name, func(t *testing.T) {
				b := newBare(t, "chmod 0555 bare && chflags uchg bare")
				notes, r := b.check(t, func(r *opRecorder) {
					if c.fail != nil {
						r.fail = func(o fdOp) error {
							if o.phase != "hold" {
								return nil
							}
							return c.fail(r, b, o)
						}
					}
					if c.rewrite != nil {
						r.rewrite = func(o fdOp) {
							if o.phase == "hold" {
								c.rewrite(r, b, o)
							}
						}
					}
				})
				moves := 0
				for _, n := range notes {
					if strings.HasPrefix(n, "held back new git metadata: bare/HEAD → ") {
						moves++
					}
				}
				if moves != 1 {
					t.Errorf("%d move notes for bare/HEAD, want one; notes %q", moves, notes)
				}
				stoppedAfter(t, b, notes, r)
				w := warnings(notes[1:])
				if want := restoreWarning("bare", b.pSaved, c.why, true); !slices.Equal(w, []string{want}) || strings.Contains(want, "\n") {
					t.Errorf("warnings %q, want only %q", w, want)
				}
			})
		}
	})
	t.Run("flagged-empty-restore", func(t *testing.T) {
		l := newLockedRun(t, bareRepo("bare"))
		pfd := heldFD(t, l.path("bare"))
		install(t, pfd, rawACL(filesecOf(aclNoInherit)))
		if err := unix.Fchmod(pfd, 0o555); err != nil {
			t.Fatal(err)
		}
		saved, ino := stateFD(t, pfd), inoOf(t, l.path("bare/HEAD"))
		if len(saved.acl) != filesecHeader || saved.acl.aclFlags() != aclNoInherit || saved.mode&0o7777 != 0o555 {
			t.Fatalf("fixture bare %+v, want a 44-byte flagged ACL under 0555", saved)
		}
		granted := false
		observeHold(t, func(_ int, rel, op string, _ bool) {
			if op == "grant" && rel == "bare" {
				g := stateFD(t, pfd).acl
				who, f, rights := leadingEntry(g)
				granted = g.count() == 1 && g.aclFlags() == aclNoInherit && who == me && f == abiPermit && rights == abiFileChild
			}
		})
		notes, r := l.check(t, nil)
		if rn := renamesAt(r, l.path("bare"), "HEAD"); len(rn) != 2 || !deniedRename(rn[0].err) || rn[1].err != nil {
			t.Errorf("renames in bare %+v, want a denial, then the move", rn)
		}
		if !granted {
			t.Error("the parent's entry was not observed under its ACL flag")
		}
		if held := heldAt(l.root, notes, "bare/HEAD"); held == "" || inoOf(t, held) != ino {
			t.Errorf("bare/HEAD not held as inode %d; notes %q", ino, notes)
		}
		if acl, _ := setters(r, l.path("bare")); acl != 2 {
			t.Errorf("bare: %d setters, want the grant and the restore setter", acl)
		}
		if got := stateFD(t, pfd); !got.same(saved) {
			t.Errorf("bare after %+v, want the flagged empty ACL %+v", got, saved)
		}
	})
	t.Run("rollback", func(t *testing.T) {
		t.Run("fail-after-change", func(t *testing.T) {
			b := newBare(t, denyDelete("bare/HEAD")+" && chmod 0555 bare")
			old, calls := holdPrepareACL, 0
			holdPrepareACL = func(a rawACL) (*preparedACL, error) {
				if calls++; calls == 2 {
					return nil, fmt.Errorf("filesec_init: %w", unix.ENOMEM) // the parent's grant, after the entry's
				}
				return old(a)
			}
			t.Cleanup(func() { holdPrepareACL = old })
			notes, r := b.check(t, nil)
			if acl, _ := setters(r, b.path("bare/HEAD")); acl != 2 {
				t.Errorf("bare/HEAD: %d setters, want its entry set and taken back", acl)
			}
			if acl, _ := setters(r, b.path("bare")); acl != 0 {
				t.Errorf("bare: %d setters, want none", acl)
			}
			restored(t, b)
			refusedOnce(t, b, notes, "prepare its access entry: filesec_init: cannot allocate memory")
		})
		t.Run("refused-setter-under-lift", func(t *testing.T) {
			b := newBare(t, "chmod 0555 bare && chflags uchg bare")
			notes, r := b.check(t, func(r *opRecorder) {
				r.fail = func(o fdOp) error {
					if o.phase == "hold" && o.op == "setACL" && o.at == b.path("bare") {
						return unix.EPERM
					}
					return nil
				}
			})
			if ok, refused := opsAt(r, 0, "chflags", b.path("bare")); ok != 4 || refused != 0 {
				t.Errorf("bare: %d flag changes, want two lifts each put back", ok)
			}
			restored(t, b)
			refusedOnce(t, b, notes, "add its access entry: operation not permitted")
		})
		for _, c := range []struct {
			name string
			end  func(cancel context.CancelFunc, ctx context.Context)
			want error
		}{
			{"cancel", func(cancel context.CancelFunc, _ context.Context) { cancel() }, context.Canceled},
			{"deadline", func(_ context.CancelFunc, ctx context.Context) { <-ctx.Done() }, context.DeadlineExceeded},
		} {
			runDirect(t, c.name, func(t *testing.T) {
				b := newBare(t, "chmod 0555 bare")
				ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
				t.Cleanup(cancel)
				b.ctx = ctx
				observeHold(t, func(_ int, rel, op string, _ bool) {
					if op == "grant" && rel == "bare" {
						c.end(cancel, ctx) // between the grant and its rename
					}
				})
				notes, r := b.check(t, nil)
				if !errors.Is(ctx.Err(), c.want) {
					t.Fatalf("budget ended with %v, want %v", ctx.Err(), c.want)
				}
				if rn := renamesAt(r, b.path("bare"), "HEAD"); len(rn) != 1 {
					t.Errorf("renames in bare %+v, want only the ordinary denial", rn)
				}
				if acl, _ := setters(r, b.path("bare")); acl != 2 {
					t.Errorf("bare: %d setters, want its entry set and taken back", acl)
				}
				restored(t, b)
				if len(notes) == 0 || notes[0] != incompleteGitCheck {
					t.Errorf("notes %q, want the incomplete-check line first", notes)
				}
			})
		}
		for _, c := range []struct{ name, during string }{
			{"cancel-before-grant", "chmod 0555 bare"},
			{"cancel-before-lift", "chflags uchg bare"},
		} {
			runDirect(t, c.name, func(t *testing.T) {
				b := newBare(t, c.during)
				ctx, cancel := context.WithCancel(context.Background())
				t.Cleanup(cancel)
				b.ctx = ctx
				notes, r := b.check(t, func(r *opRecorder) {
					r.fail = func(o fdOp) error {
						if o.phase == "hold" && o.op == "rename" && o.at == b.path("bare") && o.name == "HEAD" {
							cancel() // the budget ends as the ordinary rename is refused
						}
						return nil
					}
				})
				if rn := renamesAt(r, b.path("bare"), "HEAD"); len(rn) != 1 || !deniedRename(rn[0].err) {
					t.Errorf("renames in bare %+v, want only the ordinary denial", rn)
				}
				if acl, flags := holdWrites(r, b.root); acl+flags != 0 {
					t.Errorf("%d setters and %d flag changes after the budget ended, want none", acl, flags)
				}
				restored(t, b)
				if len(notes) == 0 || notes[0] != incompleteGitCheck {
					t.Errorf("notes %q, want the incomplete-check line first", notes)
				}
			})
		}
		runDirect(t, "unwind", func(t *testing.T) {
			b := newBare(t, "chmod 0555 bare")
			observeHold(t, func(_ int, rel, op string, _ bool) {
				if op == "grant" && rel == "bare" {
					panic("unwind")
				}
			})
			var r *opRecorder
			func() {
				defer func() {
					if v := recover(); v != "unwind" {
						t.Errorf("recovered %v, want the injected panic", v)
					}
				}()
				_, r = b.check(t, func(rec *opRecorder) { r = rec })
			}()
			if acl, _ := setters(r, b.path("bare")); acl != 2 {
				t.Errorf("bare: %d setters, want its entry set and taken back", acl)
			}
			restored(t, b)
		})
		// unwound runs b's check, which must panic with the value "unwind",
		// and returns its recorder.
		unwound := func(t *testing.T, b *bareRun) *opRecorder {
			t.Helper()
			var r *opRecorder
			func() {
				defer func() {
					if v := recover(); v != "unwind" {
						t.Errorf("recovered %v, want the injected panic", v)
					}
				}()
				_, r = b.check(t, func(rec *opRecorder) { r = rec })
			}()
			return r
		}
		runDirect(t, "unwind-in-lifted-rename", func(t *testing.T) {
			// A panic inside the lifted try: the lock is put back.
			b := newBare(t, "chflags uchg bare")
			func() {
				defer func() {
					if v := recover(); v != "unwind" {
						t.Errorf("recovered %v, want the injected panic", v)
					}
				}()
				b.check(t, func(r *opRecorder) {
					r.fail = func(o fdOp) error {
						if o.phase == "hold" && o.op == "rename" && o.at == b.path("bare") && o.name == "HEAD" && len(renamesAt(r, b.path("bare"), "HEAD")) == 1 {
							if s := stateFD(t, b.pfd); s.flags == b.pSaved.flags {
								t.Error("fixture: the try after the denial is not lifted")
							}
							panic("unwind")
						}
						return nil
					}
				})
			}()
			restored(t, b)
		})
		runDirect(t, "unwind-in-joint-relock", func(t *testing.T) {
			// A panic in the observer of a joint re-lock: every lifted object
			// is re-locked and read back before any is observed.
			b := newBare(t, "chflags uchg bare/HEAD bare")
			panicked := false
			observeHold(t, func(_ int, rel, op string, _ bool) {
				if op == "lift" && !panicked {
					panicked = true
					if s := stateFD(t, b.hfd); s.flags != b.hSaved.flags {
						t.Errorf("bare/HEAD observed unlocked (%#x) during the re-lock", s.flags)
					}
					panic("unwind")
				}
			})
			unwound(t, b)
			restored(t, b)
		})
		runDirect(t, "unwind-in-grant-relock", func(t *testing.T) {
			// A panic in the observer of the re-lock around the grant's
			// setter: the grant is already recorded, so it is taken back.
			b := newBare(t, "chmod 0555 bare && chflags uchg bare")
			var r *opRecorder
			panicked := false
			observeHold(t, func(_ int, rel, op string, _ bool) {
				if op == "lift" && rel == "bare" && r != nil && setAt(r, b.path("bare")) && !panicked {
					panicked = true
					panic("unwind")
				}
			})
			func() {
				defer func() {
					if v := recover(); v != "unwind" {
						t.Errorf("recovered %v, want the injected panic", v)
					}
				}()
				_, r = b.check(t, func(rec *opRecorder) { r = rec })
			}()
			if acl, _ := setters(r, b.path("bare")); acl != 2 {
				t.Errorf("bare: %d setters, want its entry set and taken back", acl)
			}
			restored(t, b)
		})
		runDirect(t, "unwind-in-restore-prepare-once", func(t *testing.T) {
			// The restore's preparation panics once: the undo is still owed,
			// and the unwinding rollback takes the entry back.
			b := newBare(t, "chmod 0555 bare")
			old, calls := holdPrepareACL, 0
			holdPrepareACL = func(a rawACL) (*preparedACL, error) {
				if calls++; calls == 2 { // bare's restore, after its grant
					panic("unwind")
				}
				return old(a)
			}
			t.Cleanup(func() { holdPrepareACL = old })
			r := unwound(t, b)
			if acl, _ := setters(r, b.path("bare")); acl != 2 {
				t.Errorf("bare: %d setters, want its entry set and taken back", acl)
			}
			restored(t, b)
		})
		runDirect(t, "unwind-in-restore-prepare-always", func(t *testing.T) {
			// Every restore preparation panics: the journal's descriptors are
			// still released.
			b := newBare(t, "chmod 0555 bare")
			old, calls := holdPrepareACL, 0
			holdPrepareACL = func(a rawACL) (*preparedACL, error) {
				if calls++; calls >= 2 {
					panic("unwind")
				}
				return old(a)
			}
			t.Cleanup(func() { holdPrepareACL = old })
			open := fdCount(t)
			unwound(t, b)
			if now := fdCount(t); now != open {
				t.Errorf("%d descriptors open after the unwind, %d before", now, open)
			}
		})
		runDirect(t, "unwind-in-parent-restore-always", func(t *testing.T) {
			// Two grants are out, the entry's and then the parent's, and every
			// restore of the parent panics: the entry's grant is still taken
			// back and read back.
			b := newBare(t, `chmod +a "$(id -un) deny delete" bare/HEAD && chmod 0555 bare`)
			old, hit := holdPrepareACL, 0
			holdPrepareACL = func(a rawACL) (*preparedACL, error) {
				if len(a) == 0 { // the parent's saved list: it had none
					hit++
					panic("unwind")
				}
				return old(a)
			}
			t.Cleanup(func() { holdPrepareACL = old })
			r := unwound(t, b)
			if hit == 0 {
				t.Fatal("fixture: the parent's restore was never prepared")
			}
			acl := 0 // by identity: the entry is renamed between its two setters
			for _, o := range r.ops {
				if o.op == "setACL" && o.err == nil && o.ino == b.hSaved.ino {
					acl++
				}
			}
			if acl != 2 {
				t.Errorf("bare/HEAD: %d setters, want its entry set and taken back", acl)
			}
			if got := stateFD(t, b.hfd); !got.same(b.hSaved) {
				t.Errorf("bare/HEAD after %+v, want %+v", got, b.hSaved)
			}
		})
		runDirect(t, "unwind-in-open", func(t *testing.T) {
			// A panic as the journal binds the entry's new descriptor: that
			// descriptor is the journal's already, and released.
			b := newBare(t, "chmod 0555 bare")
			open, hit := fdCount(t), 0
			func() {
				defer func() {
					if v := recover(); v != "unwind" {
						t.Errorf("recovered %v, want the injected panic", v)
					}
				}()
				b.check(t, func(r *opRecorder) {
					r.fail = func(o fdOp) error {
						if hit == 0 && o.phase == "hold" && o.op == "fstat" && o.at == b.path("bare/HEAD") {
							hit++
							panic("unwind")
						}
						return nil
					}
				})
			}()
			if hit != 1 {
				t.Fatalf("fixture: the entry's descriptor was bound %d times", hit)
			}
			if now := fdCount(t); now != open {
				t.Errorf("%d descriptors open after the unwind, %d before", now, open)
			}
		})
		t.Run("grant-relock-fails", func(t *testing.T) {
			// The re-lock around the grant's setter fails: the stop latches,
			// nothing more is tried, and the restore does not write while the
			// lock is down; the entry may remain, and the WARNING says so.
			b := newBare(t, "chmod 0555 bare && chflags uchg bare")
			failed := 0
			notes, r := b.check(t, func(r *opRecorder) {
				r.fail = func(o fdOp) error {
					if failed == 0 && o.phase == "hold" && o.op == "chflags" && o.at == b.path("bare") && uint32(o.flags) == b.pSaved.flags {
						if ok, _ := opsAt(r, 0, "setACL", b.path("bare")); ok == 1 {
							failed++
							return unix.EIO
						}
					}
					return nil
				}
			})
			if failed != 1 {
				t.Fatalf("fixture: %d failed re-locks", failed)
			}
			if acl, _ := setters(r, b.path("bare")); acl != 1 {
				t.Errorf("bare: %d setters, want only the grant", acl)
			}
			if got := stateFD(t, b.pfd); got.acl.count() != b.pSaved.acl.count()+1 || got.flags != b.pSaved.flags&^abiUserLocks {
				t.Errorf("bare after %+v, want the grant left in place, unlocked", got)
			}
			if n := lookupsAfterStop(r, b.path("bare"), "HEAD"); n != 0 {
				t.Errorf("%d lookups of HEAD after the stop, want none", n)
			}
			stoppedAfter(t, b, notes, r)
			if w := warnings(notes[1:]); len(w) == 0 || w[0] != restoreWarning("bare", b.pSaved, "re-locking it failed: input/output error", true) {
				t.Errorf("warnings %q, want bare's restore WARNING first", w)
			}
		})
		t.Run("readback-after-failed-restore", func(t *testing.T) {
			// The restore setter fails: the object is still read back.
			b := newBare(t, "chmod 0555 bare")
			mark := -1
			notes, r := b.check(t, func(r *opRecorder) {
				r.fail = func(o fdOp) error {
					if mark < 0 && o.phase == "hold" && o.op == "setACL" && o.at == b.path("bare") && setAt(r, b.path("bare")) {
						mark = len(r.ops) // this call's index
						return unix.ENOSPC
					}
					return nil
				}
			})
			if mark < 0 {
				t.Fatal("fixture: the restore setter was never reached")
			}
			if ok, _ := opsAt(r, mark+1, "fstat", b.path("bare")); ok == 0 {
				t.Error("bare's mode and flags were not read back after the failed restore")
			}
			if ok, _ := opsAt(r, mark+1, "readACL", b.path("bare")); ok == 0 {
				t.Error("bare's access list was not read back after the failed restore")
			}
			stoppedAfter(t, b, notes, r)
		})
		t.Run("setter-never-ran", func(t *testing.T) {
			// The lift around the grant's setter fails and the readback fails:
			// no entry was ever set, so the WARNING does not say one may remain.
			b := newBare(t, "chmod 0555 bare && chflags uchg bare")
			lifts, liftFailed, readFailed := 0, 0, 0
			notes, r := b.check(t, func(r *opRecorder) {
				r.fail = func(o fdOp) error {
					if o.phase != "hold" || o.at != b.path("bare") {
						return nil
					}
					switch {
					case o.op == "chflags" && uint32(o.flags) == b.pSaved.flags&^abiUserLocks:
						if lifts++; lifts == 2 { // the grant's, after the try's
							liftFailed++
							return unix.EIO
						}
					case o.op == "readACL" && liftFailed == 1 && readFailed == 0:
						readFailed++
						return unix.EIO
					}
					return nil
				}
			})
			if liftFailed != 1 || readFailed != 1 {
				t.Fatalf("fixture: %d failed lifts, %d failed reads", liftFailed, readFailed)
			}
			if ok, refused := opsAt(r, 0, "setACL", b.path("bare")); ok+refused != 0 {
				t.Errorf("bare: %d setters, want none", ok+refused)
			}
			stoppedAfter(t, b, notes, r)
			want := restoreWarning("bare", b.pSaved, "reading its access list back failed: input/output error", false)
			if w := warnings(notes[1:]); !slices.Contains(w, want) {
				t.Errorf("warnings %q, want %q", w, want)
			}
		})
		t.Run("two-renames", func(t *testing.T) {
			l := newLockedRun(t, dotGit("sub")+" && "+denyDelete("sub/.git/HEAD"))
			hfd := heldFD(t, l.path("sub/.git/HEAD"))
			hSaved := stateFD(t, hfd)
			old, checked := heldGitBeforeRename, false
			heldGitBeforeRename = func(rel string) {
				if rel == "sub/.git" { // before the second rename starts
					checked = true
					if got := stateFD(t, hfd); !got.same(hSaved) {
						t.Errorf("sub/.git/HEAD before the next rename %+v, want its saved state %+v", got, hSaved)
					}
				}
				if old != nil {
					old(rel)
				}
			}
			t.Cleanup(func() { heldGitBeforeRename = old })
			grants := 0
			observeHold(t, func(_ int, rel, op string, _ bool) {
				if op == "grant" && rel == "sub/.git/HEAD" {
					if _, f, rights := leadingEntry(stateFD(t, hfd).acl); f == abiPermit && rights == abiDelete {
						grants++
					}
				}
			})
			notes, r := l.check(t, nil)
			if rn := renamesOf(r, "HEAD"); len(rn) != 2 || !deniedRename(rn[0].err) || rn[1].err != nil {
				t.Errorf("renames of HEAD %+v, want a real denial, then the move", rn)
			}
			if grants != 1 || !checked {
				t.Errorf("%d entry grants observed, second rename checked %v; want one and true", grants, checked)
			}
			dir, head := heldAt(l.root, notes, "sub/.git"), heldAt(l.root, notes, "sub/.git/HEAD")
			if dir == "" || head == "" || inoOf(t, filepath.Join(dir, filepath.Base(head))) != hSaved.ino {
				t.Errorf("HEAD not held as inode %d in the held folder; notes %q", hSaved.ino, notes)
			}
			if got := stateFD(t, hfd); !got.same(hSaved) {
				t.Errorf("sub/.git/HEAD after %+v, want %+v", got, hSaved)
			}
		})
	})
}

// TestDarwinRetryRenameAfterStop: once the pass has stopped, a rename is not
// tried, its destination is not checked and nothing is noted.
func TestDarwinRetryRenameAfterStop(t *testing.T) {
	a := newHoldAccess(nil, nil)
	a.stop = true
	called := false
	err := a.retryRename(context.Background(), -1, ".", "HEAD", gitEntryID{},
		func(exclusiveRename) (string, error) { called = true; return "", nil },
		func(string) error { called = true; return nil },
		func(string, bool) { called = true })
	if !errors.Is(err, errHoldStopped) || called {
		t.Errorf("retryRename after a stop: %v (called: %v), want errHoldStopped and nothing called", err, called)
	}
}

// TestDarwinEscalationNeedsTheRenamesRefusal: only the exclusive rename's own
// refusal escalates. The same errno from anything the attempt does before the
// rename (the holder's recheck) is the hold's failure as it stands, with no
// change tried; the native refusal does enter the journal.
func TestDarwinEscalationNeedsTheRenamesRefusal(t *testing.T) {
	root := lockedWorkspace(t)
	runIn(t, root, bareRepo("den")+" && chmod 0555 den")
	pin, err := pinWorkspace(root)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = pin.Close() }()
	a := newHoldAccess(pin, newPinRootView(pin, root))
	defer a.close()
	dir, err := a.open(a.root, ".", "den")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = unix.Close(dir) }()
	noted := func(string, bool) { t.Error("a note was made") }
	moved := func(string) error { t.Error("a destination was checked"); return nil }
	for _, errno := range []unix.Errno{unix.EACCES, unix.EPERM} {
		calls := 0
		recheck := fmt.Errorf("recheck HEAD: %w", errno)
		err := a.retryRename(context.Background(), dir, "den", "HEAD", gitEntryID{},
			func(exclusiveRename) (string, error) { calls++; return "", recheck }, moved, noted)
		if err == nil || err.Error() != recheck.Error() || calls != 1 {
			t.Errorf("%v from the recheck: %v after %d attempts, want it unchanged after one", errno, err, calls)
		}
	}
	// The native refusal: the journal opens and finds the recorded entry
	// (here a zero identity) is not the one in place.
	calls := 0
	err = a.retryRename(context.Background(), dir, "den", "HEAD", gitEntryID{},
		func(rename exclusiveRename) (string, error) {
			calls++
			return "", rename(dir, "HEAD", dir, "HEAD.aside")
		}, moved, noted)
	if !deniedRename(err) || !errors.Is(err, errHeldChanged) || calls != 1 {
		t.Errorf("the native refusal: %v after %d attempts, want the journal's errHeldChanged beside the denial", err, calls)
	}
}
