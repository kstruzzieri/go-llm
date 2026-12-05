//go:build darwin

package tools

// A post-run hold's access on macOS (#885). The hold reaches the workspace
// through a duplicate of the pin and does every lookup, recheck, link read,
// metadata call and exclusive rename through the after-walk's view.
//
// A rename the kernel refuses (EACCES, EPERM) is tried again after the least
// change that may let it through, one step at a time (§5.2): the user lock
// flags lifted around each attempt alone; then an owner-only allow entry on
// the entry, for a denial of delete that applies to the user; then one on its
// parent. Darwin changes no mode. Each change is made through the object's own
// descriptor, after the object proves eligible, and undone newest first and
// read back before the next rename starts (renameJournal). A change that
// cannot be verified or undone latches stop, which ends the pass's forward
// work.

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"strings"

	"golang.org/x/sys/unix"
)

// holdObserve is a test seam, nil in production. When set, it runs after
// each change a hold makes is complete and read back, with the descriptor
// changed, its path from the root, the operation ("lift", "grant",
// "restore") and whether it undoes one.
var holdObserve func(fd int, rel, operation string, restoring bool)

// Test seams, set only from tests: the effective user's checked UUID, the
// membership query, and the native setter's preparation.
var (
	holdUserUUID   = checkedUserUUID
	holdMember     = mbrMember
	holdPrepareACL = prepareACL
)

// The volume questions asked of an object's own descriptor (sys/unistd.h).
const (
	pcExtendedSecurity = 13 // _PC_EXTENDED_SECURITY_NP: 1 when the volume has access lists
	pcAuthOpaque       = 14 // _PC_AUTH_OPAQUE_NP: nonzero when it authorizes opaquely
)

// The BSD flags a hold reads (sys/stat.h).
const (
	userLocks   = unix.UF_IMMUTABLE | unix.UF_APPEND                                                    // lifted around a call that needs it
	liftAdmits  = unix.UF_NODUMP | unix.UF_IMMUTABLE | unix.UF_APPEND | unix.UF_OPAQUE | unix.UF_HIDDEN // the saved flags a lift admits (call 24)
	systemLocks = unix.SF_IMMUTABLE | unix.SF_APPEND                                                    // never lifted
)

// Why a hold changes nothing on an object, or stopped; none names a path.
var (
	errHoldSystemLock = errors.New("a system lock flag is set")
	errHoldFlags      = errors.New("it carries flags the check does not lift")
	errHoldVolume     = errors.New("its volume does not support a temporary access entry")
	errHoldUnverified = errors.New("the temporary access entry could not be verified")
	errHoldStopped    = errors.New("the check stopped after a temporary permission check failed")
	errHoldConflict   = errors.New("its access list is neither the saved one nor the one the check set")
)

// holdAccess is one hold's access to the pinned workspace. stop latches when
// a temporary permission change cannot be verified or undone; it stays set
// for the rest of the pass, which then attempts nothing more (stopped).
type holdAccess struct {
	root    int // a close-on-exec duplicate of the pin; -1 when rootErr
	rootErr error
	view    sandboxRootView
	screen  *outputScreen      // the command's credential screen, for each path a warning shows
	objects map[[2]uint64]bool // the distinct objects (device, inode) this pass changed
	stop    bool
	user    [16]byte // the effective user's checked UUID, asked once (userUUID)
	userErr error
	userSet bool
}

// newHoldAccess duplicates the workspace pin for one hold through view,
// recording the failure, with no root, when it cannot.
func newHoldAccess(pin *os.File, view sandboxRootView) *holdAccess {
	a := &holdAccess{root: -1, rootErr: unix.EBADF, view: view, objects: make(map[[2]uint64]bool)}
	if pin == nil {
		return a
	}
	a.root, a.rootErr = view.FD().dup(int(pin.Fd()))
	if a.rootErr != nil {
		a.root = -1
	}
	return a
}

// open opens rel under the directory open at dir as a new search
// descriptor ("." for a duplicate), one component at a time without
// following a symbolic link.
func (a *holdAccess) open(dir int, _, rel string) (int, error) {
	ops := a.view.FD()
	fd, err := ops.dup(dir)
	if err != nil {
		return -1, err // the refused call's number is no descriptor of the hold's
	}
	if rel == "." {
		return fd, nil
	}
	for _, c := range strings.Split(rel, "/") {
		next, err := ops.openat(fd, holdComponent(fd, c), workspaceSearchFlags|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
		_ = ops.closeFD(fd)
		if err != nil {
			return -1, err
		}
		fd = next
	}
	return fd, nil
}

// retry runs op once: no directory is opened up for a lookup.
func (*holdAccess) retry(_ int, _ string, _ uint32, op func() error) error { return op() }

// retryRename runs op, the holder's rename of name in the directory open at
// dir (found at dirRel), with the view's exclusive rename. A rename the
// kernel refuses is tried again under renameJournal's escalation, and every
// change it made is undone and read back before moved reports a successful
// destination; a change it could not undo or verify is one WARNING through
// note, apart from the hold's own outcome.
func (a *holdAccess) retryRename(ctx context.Context, dir int, dirRel, name string, id gitEntryID,
	op func(exclusiveRename) (string, error), moved func(string) error, note func(string, bool)) error {
	if a.stop {
		return errHoldStopped
	}
	to, err := op(a.view.FD().rename)
	if !renameRefused(err) {
		if err != nil {
			return err
		}
		return moved(to)
	}
	j := &renameJournal{a: a, ctx: ctx, dir: dir, dirRel: dirRel, name: name, id: id,
		src: renameObject{fd: -1, rel: path.Join(dirRel, name)}, parent: renameObject{fd: -1, rel: dirRel}}
	held, checked := "", false
	defer func() { // also on a panic: undo, report, release
		j.rollback()
		j.report(note, held, checked)
		j.close()
	}()
	to, err = j.escalate(op, err)
	j.rollback()
	if err != nil {
		return err
	}
	held = to
	err = moved(to)
	checked = err == nil
	return err
}

// renameRefused reports whether err is the kernel refusing a rename's
// access.
func renameRefused(err error) bool { return errors.Is(err, unix.EACCES) || errors.Is(err, unix.EPERM) }

// restore has nothing to put back: each rename restores its own changes.
func (*holdAccess) restore() []string { return nil }

// stopped reports whether the pass has stopped.
func (a *holdAccess) stopped() bool { return a.stop }

// close releases the root descriptor.
func (a *holdAccess) close() {
	if a.root >= 0 {
		_ = a.view.FD().closeFD(a.root)
	}
}

// meta is the view's metadata calls: a pinned view's own, the native ones
// for any other view.
func (a *holdAccess) meta() *aclFDOps {
	if v, ok := a.view.(*pinRootView); ok {
		return &v.acl
	}
	return &sysACL
}

// userUUID is the effective user's checked UUID, the one principal a
// temporary entry names, asked once per pass.
func (a *holdAccess) userUUID() ([16]byte, error) {
	if !a.userSet {
		a.user, a.userErr = holdUserUUID(uint32(ownerAccessEuid()))
		a.userSet = true
	}
	return a.user, a.userErr
}

// renameSnapshot is an object's state before a hold's first change to it:
// its mode (type included), BSD flags and raw ACL (nil when absent).
type renameSnapshot struct {
	mode, flags uint32
	acl         rawACL
}

// snapshot reads, on the object's own descriptor, its state before the first
// change, refusing an ACL the check could not restore exactly (call 24).
func (a *holdAccess) snapshot(fd int) (renameSnapshot, error) {
	var st unix.Stat_t
	if err := a.view.FD().fstat(fd, &st); err != nil {
		return renameSnapshot{}, err
	}
	acl, err := a.meta().read(fd)
	if err != nil {
		return renameSnapshot{}, fmt.Errorf("read its access list: %w", err)
	}
	if err := acl.preflight(); err != nil {
		return renameSnapshot{}, err
	}
	return renameSnapshot{mode: uint32(st.Mode), flags: st.Flags, acl: acl}, nil
}

// volume refuses a change on a volume that is not local, ignores ownership,
// has no access lists or authorizes opaquely, each asked of the object's own
// descriptor; a failed query refuses too.
func (a *holdAccess) volume(fd int) error {
	var sfs unix.Statfs_t
	if err := a.meta().statfs(fd, &sfs); err != nil {
		return fmt.Errorf("query its volume: %w", err)
	}
	if sfs.Flags&unix.MNT_LOCAL == 0 || sfs.Flags&unix.MNT_IGNORE_OWNERSHIP != 0 {
		return errHoldVolume
	}
	for _, q := range [...]struct{ name, want int }{{pcExtendedSecurity, 1}, {pcAuthOpaque, 0}} {
		n, err := a.view.FD().pathconf(fd, q.name)
		if err != nil {
			return fmt.Errorf("query its volume: %w", err)
		}
		if n != q.want {
			return errHoldVolume
		}
	}
	return nil
}

// reserve admits a change to each of objs within ownerAccessLimit distinct
// objects per pass, an object already changed counting once.
func (a *holdAccess) reserve(objs ...*renameObject) error {
	n := 0
	for _, o := range objs {
		if !a.objects[o.key] {
			n++
		}
	}
	if len(a.objects)+n > ownerAccessLimit {
		return errAccessLimit
	}
	return nil
}

// lifted runs call with the user locks of each of objs lifted, their other
// saved flags kept, then puts back and reads back every lifted object's saved
// flags at once, whatever call returned, and returns call's result. A lift
// that fails partway puts back the ones already lifted and runs nothing.
func (a *holdAccess) lifted(objs []*renameObject, call func() error, restoring bool) error {
	var up []*renameObject
	for _, o := range objs {
		o.changed = true
		if err := a.meta().chflags(o.fd, int(o.saved.flags&^userLocks)); err != nil {
			a.relock(up, false, restoring)
			return fmt.Errorf("lift its lock: %w", err)
		}
		a.objects[o.key] = true
		up = append(up, o)
	}
	err := call()
	a.relock(up, true, restoring)
	return err
}

// relock puts back and reads back each object's saved flags, newest first.
// A failed or unequal re-lock latches the stop; a complete lift's verified
// re-lock is one observation.
func (a *holdAccess) relock(objs []*renameObject, complete, restoring bool) {
	for i := len(objs) - 1; i >= 0; i-- {
		o := objs[i]
		err := a.meta().chflags(o.fd, int(o.saved.flags))
		if err != nil {
			err = fmt.Errorf("re-locking it failed: %w", err)
		} else {
			var st unix.Stat_t
			if err = a.view.FD().fstat(o.fd, &st); err != nil {
				err = fmt.Errorf("reading its flags back failed: %w", err)
			} else if st.Flags != o.saved.flags {
				err = fmt.Errorf("its flags read back as %s", flagNames(st.Flags))
			}
		}
		if err != nil {
			a.stop = true
			o.fail(err)
			continue
		}
		if complete {
			observe(o.fd, o.rel, "lift", restoring)
		}
	}
}

// restoreRename undoes o's grant, if one is installed, and reads back o's
// saved mode, flags and ACL on its own descriptor. The ACL is written only
// while the descriptor holds the expected grant, compared with the saved
// locks still set and again once the setter is prepared, right before its
// window; an ACL that is already the saved one is verified with no write.
// Any other ACL, or a read failure, is left alone. Every failure latches the
// stop; the first is returned.
func (a *holdAccess) restoreRename(o *renameObject) error {
	if o.installed {
		o.installed = false
		if err := a.undoGrant(o); err != nil {
			a.stop = true
			return err
		}
	}
	var st unix.Stat_t
	if err := a.view.FD().fstat(o.fd, &st); err != nil {
		a.stop = true
		return fmt.Errorf("reading it back failed: %w", err)
	}
	acl, err := a.meta().read(o.fd)
	switch {
	case uint32(st.Mode) != o.saved.mode:
		err = fmt.Errorf("its mode reads back as %04o", st.Mode&0o7777)
	case st.Flags != o.saved.flags:
		err = fmt.Errorf("its flags read back as %s", flagNames(st.Flags))
	case err != nil:
		err = fmt.Errorf("reading its access list back failed: %w", err)
	case !acl.sameACL(o.saved.acl):
		err = errHoldConflict
	}
	if err != nil {
		a.stop = true
	}
	return err
}

// undoGrant puts o's saved ACL back in place of the expected grant
// (restoreRename).
func (a *holdAccess) undoGrant(o *renameObject) error {
	classify := func() (expected bool, err error) {
		cur, err := a.meta().read(o.fd)
		switch {
		case err != nil:
			return false, fmt.Errorf("reading its access list failed: %w", err)
		case cur.sameACL(o.saved.acl):
			return false, nil
		case cur.sameACL(o.expected):
			return true, nil
		}
		return false, errHoldConflict
	}
	if exp, err := classify(); !exp {
		return err // the saved ACL already (nil), or one to leave alone
	}
	p, err := holdPrepareACL(o.saved.acl)
	if err != nil {
		return fmt.Errorf("preparing its saved access list failed: %w", err)
	}
	defer p.free()
	if exp, err := classify(); !exp {
		return err
	}
	set := func() error { return a.meta().set(p, o.fd) }
	if o.saved.flags&userLocks != 0 {
		err = a.lifted([]*renameObject{o}, set, true)
	} else {
		err = set()
	}
	if err != nil {
		return fmt.Errorf("restoring its access list failed: %w", err)
	}
	observe(o.fd, o.rel, "restore", true)
	return nil
}

// observe reports a completed change to holdObserve, when set.
func observe(fd int, rel, operation string, restoring bool) {
	if holdObserve != nil {
		holdObserve(fd, rel, operation, restoring)
	}
}

// flagNames spells BSD flags as chflags(1) names them, any others in hex.
func flagNames(f uint32) string {
	if f == 0 {
		return "none"
	}
	var out []string
	for _, n := range [...]struct {
		bit  uint32
		name string
	}{
		{unix.UF_NODUMP, "nodump"}, {unix.UF_IMMUTABLE, "uchg"}, {unix.UF_APPEND, "uappnd"}, {unix.UF_OPAQUE, "opaque"},
		{unix.UF_COMPRESSED, "compressed"}, {unix.UF_TRACKED, "tracked"}, {unix.UF_HIDDEN, "hidden"},
		{unix.SF_ARCHIVED, "arch"}, {unix.SF_IMMUTABLE, "schg"}, {unix.SF_APPEND, "sappnd"}, {unix.SF_RESTRICTED, "restricted"},
	} {
		if f&n.bit != 0 {
			out = append(out, n.name)
			f &^= n.bit
		}
	}
	if f != 0 {
		out = append(out, fmt.Sprintf("%#x", f))
	}
	return strings.Join(out, ",")
}

// renameObject is one object a refused rename may change: the entry or its
// parent, through a descriptor the journal owns.
type renameObject struct {
	fd       int    // -1 when none (openErr)
	openErr  error  // why the entry has no descriptor
	rel      string // its path from the root, as found
	seen     uint32 // its flags when the journal opened it
	key      [2]uint64
	checked  bool  // eligibility was decided: refused holds the answer
	refused  error // why it may not be changed
	saved    renameSnapshot
	expected rawACL // the grant, while installed
	// installed is a grant in place and not yet undone; granted, that one was
	// attempted; changed, that anything was written, so it is read back.
	installed, granted, changed bool
	done, reported              bool  // read back once, reported once
	failure                     error // the first failure to undo or verify a change
}

// fail records err as o's failure unless one is recorded.
func (o *renameObject) fail(err error) {
	if o.failure == nil {
		o.failure = err
	}
}

// renameJournal is one refused rename's escalation and rollback.
type renameJournal struct {
	a           *holdAccess
	ctx         context.Context
	dir         int // the holder's descriptor of the parent (the holder closes it)
	dirRel      string
	name        string
	id          gitEntryID
	src, parent renameObject
	grants      []*renameObject // installed grants, oldest first
	lifts       []*renameObject // the objects whose user locks each attempt lifts
	why         error           // the first refusal, reported beside a rename still refused
}

// escalate tries op again after each step of §5.2 that applies, from refused,
// the ordinary rename's refusal: the user locks lifted around each attempt;
// the entry's own allow of delete, when its ACL denies the user delete; the
// parent's allow of delete_child and add_file or add_subdirectory. It returns
// the first attempt the kernel does not refuse, or the last refusal with the
// first reason a step was not taken. A stop ends it at once.
func (j *renameJournal) escalate(op func(exclusiveRename) (string, error), refused error) (string, error) {
	fail := func(err error) (string, error) {
		if j.a.stop {
			return "", err
		}
		return "", fmt.Errorf("%w; %w", refused, err)
	}
	again := func() (to string, done bool, err error) {
		to, err = op(j.attempt)
		if renameRefused(err) && !j.a.stop {
			refused = err
			return "", false, nil
		}
		return to, true, err
	}
	if err := j.open(); err != nil {
		return fail(err)
	}
	// 1. The user locks, lifted around each attempt from here on.
	var locked []*renameObject
	for _, o := range []*renameObject{&j.src, &j.parent} {
		if o.seen&userLocks != 0 {
			locked = append(locked, o)
		}
	}
	if len(locked) > 0 {
		if err := j.prepareLift(locked); err != nil {
			return fail(err)
		}
		j.lifts = locked
		if to, done, err := again(); done {
			return to, err
		}
	}
	// 2. The entry's own denial of delete. An entry that may not be changed
	// leaves the parent's step.
	if err := j.ready(&j.src); errors.Is(err, errAccessMoved) {
		return fail(err)
	} else if err == nil {
		user, _ := j.a.userUUID()
		if j.src.saved.acl.deniesDelete(user, holdMember) {
			if err := j.grant(&j.src, rightDelete); err != nil {
				return fail(err)
			}
			if to, done, err := again(); done {
				return to, err
			}
		}
	}
	// 3. The parent.
	rights := uint32(rightDeleteChild | rightAddFile)
	if j.id.Mode == fs.ModeDir {
		rights = rightDeleteChild | rightAddSubdir
	}
	if err := j.ready(&j.parent); err != nil {
		return fail(err)
	}
	if err := j.grant(&j.parent, rights); err != nil {
		return fail(err)
	}
	if to, done, err := again(); done {
		return to, err
	}
	if j.why != nil {
		return "", fmt.Errorf("%w; %w", refused, j.why)
	}
	return "", refused
}

// open takes the journal's own descriptors: a duplicate of the holder's
// parent, and one of the entry itself where its type allows (a search
// descriptor for a directory, a nonblocking one for a file, the link itself
// for a symbolic link), each bound to the recorded identity. An entry that
// cannot be opened leaves only the parent's step.
func (j *renameJournal) open() error {
	ops := j.a.view.FD()
	fd, err := ops.dup(j.dir)
	if err != nil {
		return fmt.Errorf("open the folder holding it: %w", err)
	}
	j.parent.fd = fd
	var pst, est unix.Stat_t
	if err := ops.fstat(fd, &pst); err != nil {
		return err
	}
	j.parent.seen = pst.Flags
	name := holdComponent(fd, j.name)
	if err := ops.fstatat(fd, name, &est, unix.AT_SYMLINK_NOFOLLOW); err != nil {
		return err
	}
	if !sameStat(&est, j.id) {
		return errHeldChanged
	}
	j.src.seen = est.Flags
	flags := unix.O_RDONLY | unix.O_NONBLOCK | unix.O_NOFOLLOW | unix.O_CLOEXEC
	switch j.id.Mode {
	case 0:
	case fs.ModeDir:
		flags = workspaceSearchFlags | unix.O_NOFOLLOW | unix.O_CLOEXEC
	case fs.ModeSymlink:
		flags = unix.O_SYMLINK | unix.O_RDONLY | unix.O_NONBLOCK | unix.O_CLOEXEC
	default:
		j.src.openErr = errors.New("it is not a file, folder or link")
		return nil
	}
	sfd, err := ops.openat(fd, name, flags, 0)
	if err != nil {
		j.src.openErr = err
		return nil
	}
	var sst unix.Stat_t
	if err := ops.fstat(sfd, &sst); err != nil || !sameStat(&sst, j.id) {
		_ = ops.closeFD(sfd)
		if err == nil {
			err = errHeldChanged
		}
		return err
	}
	j.src.fd = sfd
	return nil
}

// ready decides once whether o may be changed, and takes its snapshot.
func (j *renameJournal) ready(o *renameObject) error {
	if !o.checked {
		o.checked = true
		o.refused = j.check(o)
		if o.refused != nil && j.why == nil {
			j.why = o.refused
		}
	}
	return o.refused
}

// check is ready's decision (§5.2): a descriptor; the effective user as
// owner; no system lock; still the object its path from the root reaches; a
// local volume that honors ownership, has access lists and does not
// authorize opaquely; the user's checked UUID; and a snapshot whose ACL the
// check can restore exactly.
func (j *renameJournal) check(o *renameObject) error {
	if o.fd < 0 {
		return fmt.Errorf("open it: %w", o.openErr)
	}
	if ownerAccessBeforeChange != nil {
		ownerAccessBeforeChange(o.rel)
	}
	var st unix.Stat_t
	if err := j.a.view.FD().fstat(o.fd, &st); err != nil {
		return err
	}
	switch {
	case int(st.Uid) != ownerAccessEuid():
		return errAccessNotOwned
	case st.Flags&systemLocks != 0:
		return errHoldSystemLock
	case !j.reaches(o, &st):
		return errAccessMoved
	}
	if err := j.a.volume(o.fd); err != nil {
		return err
	}
	if _, err := j.a.userUUID(); err != nil {
		return err
	}
	saved, err := j.a.snapshot(o.fd)
	if err != nil {
		return err
	}
	o.saved, o.key = saved, [2]uint64{uint64(st.Dev), st.Ino} //nolint:unconvert // Dev's width differs by architecture
	return nil
}

// reaches reports whether o, described by st, is still what the parent's path
// from the root reaches: the parent itself, or the recorded entry under that
// same parent by name (its link text too).
func (j *renameJournal) reaches(o *renameObject, st *unix.Stat_t) bool {
	ops := j.a.view.FD()
	fd, err := j.a.open(j.a.root, ".", j.dirRel)
	if err != nil {
		return false
	}
	defer func() { _ = ops.closeFD(fd) }()
	var p, held unix.Stat_t
	if ops.fstat(fd, &p) != nil || ops.fstat(j.parent.fd, &held) != nil || p.Dev != held.Dev || p.Ino != held.Ino {
		return false
	}
	if o == &j.parent {
		return p.Dev == st.Dev && p.Ino == st.Ino
	}
	var e unix.Stat_t
	name := holdComponent(fd, j.name)
	if ops.fstatat(fd, name, &e, unix.AT_SYMLINK_NOFOLLOW) != nil || e.Dev != st.Dev || e.Ino != st.Ino || !sameStat(st, j.id) {
		return false
	}
	if j.id.Mode&fs.ModeSymlink != 0 {
		buf := make([]byte, unix.PathMax+1)
		n, err := ops.readlinkat(fd, name, buf)
		if err != nil || n > unix.PathMax || string(buf[:n]) != j.id.Target {
			return false
		}
	}
	return true
}

// prepareLift readies every object a joint lift needs, admits each one's
// saved flags (call 24) and reserves them all, before the first write.
func (j *renameJournal) prepareLift(objs []*renameObject) error {
	for _, o := range objs {
		if o.fd < 0 {
			return fmt.Errorf("open it to lift its lock: %w", o.openErr)
		}
		if err := j.ready(o); err != nil {
			return err
		}
		if o.saved.flags&^liftAdmits != 0 {
			return errHoldFlags
		}
	}
	return j.a.reserve(objs...)
}

// attempt is one exclusive rename with the user locks of j.lifts lifted
// around it alone. Once the pass has stopped it refuses, whatever the last
// errno was, so a stop also ends the collision retries.
func (j *renameJournal) attempt(srcFD int, src string, dstFD int, dst string) error {
	if j.a.stop {
		return errHoldStopped
	}
	rename := func() error { return j.a.view.FD().rename(srcFD, src, dstFD, dst) }
	if len(j.lifts) == 0 {
		return rename()
	}
	return j.a.lifted(j.lifts, rename, false)
}

// grant prepends the owner-only allow of rights to o's saved ACL through o's
// descriptor, lifting only o's own user locks around the setter (the other
// object stays locked), records the change at once and verifies the
// installed ACL. A grant that does not verify latches the stop.
func (j *renameJournal) grant(o *renameObject, rights uint32) error {
	if err := j.ctx.Err(); err != nil {
		return err
	}
	user, err := j.a.userUUID()
	if err != nil {
		return err
	}
	exp, err := o.saved.acl.withAllow(user, rights)
	if err != nil {
		return err
	}
	locked := o.saved.flags&userLocks != 0
	if locked && o.saved.flags&^liftAdmits != 0 {
		return errHoldFlags
	}
	if err := j.a.reserve(o); err != nil {
		return err
	}
	p, err := holdPrepareACL(exp)
	if err != nil {
		return fmt.Errorf("prepare its access entry: %w", err)
	}
	defer p.free()
	set := func() error { return j.a.meta().set(p, o.fd) }
	o.changed, o.granted = true, true
	if locked {
		err = j.a.lifted([]*renameObject{o}, set, false)
	} else {
		err = set()
	}
	if err != nil {
		return fmt.Errorf("add its access entry: %w", err)
	}
	o.installed, o.expected = true, exp
	j.a.objects[o.key] = true
	j.grants = append(j.grants, o)
	if got, err := j.a.meta().read(o.fd); err != nil || !got.sameACL(exp) {
		j.a.stop = true
		return errHoldUnverified
	}
	observe(o.fd, o.rel, "grant", false)
	return nil
}

// rollback undoes the rename's grants, newest first, and reads back every
// changed object; it runs once however the rename ended.
func (j *renameJournal) rollback() {
	for i := len(j.grants) - 1; i >= 0; i-- {
		o := j.grants[i]
		o.done = true
		if err := j.a.restoreRename(o); err != nil {
			o.fail(err)
		}
	}
	j.grants = nil
	for _, o := range []*renameObject{&j.parent, &j.src} {
		if o.changed && !o.done {
			o.done = true
			if err := j.a.restoreRename(o); err != nil {
				o.fail(err)
			}
		}
	}
}

// report notes one WARNING per object whose change could not be undone or
// verified, at the priority of Linux's mode-restore WARNING: one line, with
// the saved mode, flags and ACL entry count and a path-free reason, never
// the ACL itself. The entry is named by its held name once the rename moved
// it and the destination check passed, else where it was found (tagged when
// it moved); the parent, where it was found.
func (j *renameJournal) report(note func(string, bool), held string, checked bool) {
	for _, o := range []*renameObject{&j.parent, &j.src} {
		if o.failure == nil || o.reported {
			continue
		}
		o.reported = true
		rel, tag := o.rel, ""
		if o == &j.src && held != "" {
			if checked {
				rel = path.Join(j.dirRel, held)
			} else {
				tag = " (it was moved or replaced during the run)"
			}
		}
		name, ok := screenedName(j.a.screen, rel)
		if !ok {
			tag = ""
		}
		acl := "no access list"
		if o.saved.acl != nil {
			acl = fmt.Sprintf("an access list of %d entries", o.saved.acl.count())
		}
		remains := ""
		if o.granted {
			remains = "; a temporary allow entry for your user may remain"
		}
		note(fmt.Sprintf("WARNING: could not restore the permissions of %s%s to mode %04o, flags %s and %s (%v)%s; set them back by hand before using git",
			name, tag, o.saved.mode&0o7777, flagNames(o.saved.flags), acl, o.failure, remains), false)
	}
}

// close releases the journal's descriptors.
func (j *renameJournal) close() {
	for _, o := range []*renameObject{&j.src, &j.parent} {
		if o.fd >= 0 {
			_ = j.a.view.FD().closeFD(o.fd)
			o.fd = -1
		}
	}
}
