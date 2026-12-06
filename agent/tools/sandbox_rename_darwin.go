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
	errHoldRace       = errors.New("it changed during the check")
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
	to, err := op(nativeRename(a.view.FD().rename))
	if !renameRefused(err) {
		if err != nil {
			return err
		}
		return moved(to)
	}
	j := &renameJournal{a: a, ctx: ctx, dir: dir, dirRel: dirRel, name: name, id: id,
		src: renameObject{fd: -1, rel: path.Join(dirRel, name)}, parent: renameObject{fd: -1, rel: dirRel}}
	held, checked := "", false
	// Also on a panic, each apart, so one that panics leaves the next to
	// run: undo, then report, then release.
	defer j.close()
	defer func() { j.report(note, held, checked) }()
	defer j.rollback()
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

// renameDenial marks the kernel's refusal (EACCES, EPERM) of the exclusive
// rename itself, the one error that escalates: the same errno from a lookup,
// a lift or anything else an attempt does before the rename is the hold's
// failure as it stands.
type renameDenial struct{ err error }

func (d renameDenial) Error() string { return d.err.Error() }
func (d renameDenial) Unwrap() error { return d.err }

// nativeRename is rename with its own refusals marked (renameDenial).
func nativeRename(rename exclusiveRename) exclusiveRename {
	return func(srcFD int, src string, dstFD int, dst string) error {
		err := rename(srcFD, src, dstFD, dst)
		if errors.Is(err, unix.EACCES) || errors.Is(err, unix.EPERM) {
			return renameDenial{err}
		}
		return err
	}
}

// renameRefused reports whether err carries the exclusive rename's own
// refusal (nativeRename).
func renameRefused(err error) bool { return errors.As(err, new(renameDenial)) }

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
// flags at once, whatever call returned or if it panicked, and returns
// call's result. A lift that fails partway puts back the ones already lifted
// and runs nothing.
func (a *holdAccess) lifted(objs []*renameObject, call func() error, restoring bool) error {
	var up []*renameObject
	complete := false
	defer func() { a.relock(up, complete, restoring) }()
	for _, o := range objs {
		o.changed = true
		if err := a.meta().chflags(o.fd, int(o.saved.flags&^userLocks)); err != nil {
			return fmt.Errorf("lift its lock: %w", err)
		}
		a.objects[o.key] = true
		up = append(up, o)
	}
	complete = true
	return call()
}

// relock puts back and reads back each object's saved flags, newest first.
// A failed or unequal re-lock latches the stop; once every object is put
// back, each verified re-lock of a complete lift is one observation.
func (a *holdAccess) relock(objs []*renameObject, complete, restoring bool) {
	var back []*renameObject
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
		back = append(back, o)
	}
	if complete {
		for _, o := range back {
			observe(o.fd, o.rel, "lift", restoring)
		}
	}
}

// restoreRename undoes o's grant, if one is installed, and then, whatever the
// undo did, reads back o's saved mode, flags and ACL on its own descriptor.
// The ACL is written only while the descriptor holds the saved flags and the
// expected grant, compared with the saved locks still set and again once the
// setter is prepared, right before its window; an ACL that is already the
// saved one is verified with no write. Any other ACL or flags, or a read
// failure, is left alone. A grant stays owed until its undo succeeds. Every
// failure latches the stop; the first is returned.
func (a *holdAccess) restoreRename(o *renameObject) error {
	var first error
	if o.installed {
		if first = a.undoGrant(o); first == nil {
			o.installed = false
		}
	}
	var st unix.Stat_t
	serr := a.view.FD().fstat(o.fd, &st)
	acl, aerr := a.meta().read(o.fd)
	var err error
	switch {
	case serr != nil:
		err = fmt.Errorf("reading it back failed: %w", serr)
	case uint32(st.Mode) != o.saved.mode:
		err = fmt.Errorf("its mode reads back as %04o", st.Mode&0o7777)
	case st.Flags != o.saved.flags:
		err = fmt.Errorf("its flags read back as %s", flagNames(st.Flags))
	case aerr != nil:
		err = fmt.Errorf("reading its access list back failed: %w", aerr)
	case !acl.sameACL(o.saved.acl):
		err = errHoldConflict
	}
	if first == nil {
		first = err
	}
	if first != nil {
		a.stop = true
	}
	return first
}

// undoGrant puts o's saved ACL back in place of the expected grant
// (restoreRename).
func (a *holdAccess) undoGrant(o *renameObject) error {
	classify := func() (expected bool, err error) {
		var st unix.Stat_t
		if err := a.view.FD().fstat(o.fd, &st); err != nil {
			return false, fmt.Errorf("reading it back failed: %w", err)
		}
		if st.Flags != o.saved.flags { // a lock still down, or a third party's
			return false, fmt.Errorf("its flags read back as %s", flagNames(st.Flags))
		}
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
	// installed is a grant in place and not yet undone; granted, that a
	// setter installed one; changed, that anything was written, so it is
	// read back.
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
	lifts       []*renameObject // the objects whose user locks each attempt lifts (reconcile)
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
	// again tries op once more, lifting what the validated snapshots call
	// for; a refusal goes on to the next step. A stop ends it first.
	again := func() (to string, done bool, err error) {
		if j.a.stop {
			return "", true, errHoldStopped
		}
		if err := j.reconcile(); err != nil {
			_, err = fail(err)
			return "", true, err
		}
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
	// A system lock on either object holds against every step (§7.3): no
	// lift and no grant is tried.
	if (j.src.seen|j.parent.seen)&systemLocks != 0 {
		return fail(errHoldSystemLock)
	}
	// 1. The user locks seen at open, lifted around each attempt from here
	// on.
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
	j.src.fd = sfd // the journal's to close from here, bound or not
	var sst unix.Stat_t
	if err := ops.fstat(sfd, &sst); err != nil {
		return err
	}
	if !sameStat(&sst, j.id) {
		return errHeldChanged
	}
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
// owner; no system lock; the journal still bound to what the path from the
// root reaches (bound); a local volume that honors ownership, has access
// lists and does not authorize opaquely; the user's checked UUID; and a
// snapshot whose ACL the check can restore exactly.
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
	}
	if err := j.bound(); err != nil {
		return err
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

// bound checks that the journal's parent descriptor is still the folder the
// parent's path from the root reaches, and that the recorded entry is still
// there by name (its link text too); the entry itself is never opened, so an
// unreadable one still lets the parent be changed. A difference seen, or a
// path that no longer resolves, is errAccessMoved; any other failure to
// look is returned as it is.
func (j *renameJournal) bound() error {
	ops := j.a.view.FD()
	fd, err := j.a.open(j.a.root, ".", j.dirRel)
	if err != nil {
		return movedOr(err)
	}
	defer func() { _ = ops.closeFD(fd) }()
	var p, held, e unix.Stat_t
	if err := ops.fstat(fd, &p); err != nil {
		return err
	}
	if err := ops.fstat(j.parent.fd, &held); err != nil {
		return err
	}
	if p.Dev != held.Dev || p.Ino != held.Ino {
		return errAccessMoved
	}
	name := holdComponent(fd, j.name)
	if err := ops.fstatat(fd, name, &e, unix.AT_SYMLINK_NOFOLLOW); err != nil {
		return movedOr(err)
	}
	if !sameStat(&e, j.id) {
		return errAccessMoved
	}
	if j.id.Mode&fs.ModeSymlink != 0 {
		buf := make([]byte, unix.PathMax+1)
		n, err := ops.readlinkat(fd, name, buf)
		if err != nil {
			return movedOr(err)
		}
		if n > unix.PathMax || string(buf[:n]) != j.id.Target {
			return errAccessMoved
		}
	}
	return nil
}

// movedOr is errAccessMoved for a lookup that failed because the path no
// longer leads where it did, err otherwise.
func movedOr(err error) error {
	if errors.Is(err, unix.ENOENT) || errors.Is(err, unix.ENOTDIR) || errors.Is(err, unix.ELOOP) {
		return errAccessMoved
	}
	return err
}

// fresh rechecks, right before a write to o that moves the rename forward (a
// lift, a grant's setter), that the pass may still make it: not stopped,
// within the budget, the journal still bound, and o still the user's with
// its saved mode and flags and, before its ACL is written, its saved ACL. The
// race between this read and the write remains (§5.2).
func (j *renameJournal) fresh(o *renameObject, acl bool) error {
	if j.a.stop {
		return errHoldStopped
	}
	if err := j.ctx.Err(); err != nil {
		return err
	}
	if err := j.bound(); err != nil {
		return err
	}
	var st unix.Stat_t
	if err := j.a.view.FD().fstat(o.fd, &st); err != nil {
		return err
	}
	switch {
	case int(st.Uid) != ownerAccessEuid():
		return errAccessNotOwned
	case uint32(st.Mode) != o.saved.mode || st.Flags != o.saved.flags:
		return errHoldRace
	case !acl:
		return nil
	}
	cur, err := j.a.meta().read(o.fd)
	if err != nil {
		return fmt.Errorf("read its access list: %w", err)
	}
	if !cur.sameACL(o.saved.acl) {
		return errHoldRace
	}
	return nil
}

// prepareLift readies every object the open saw locked, before the first
// write, and reconciles the lifts with what they hold now.
func (j *renameJournal) prepareLift(objs []*renameObject) error {
	for _, o := range objs {
		if o.fd < 0 {
			return fmt.Errorf("open it to lift its lock: %w", o.openErr)
		}
		if err := j.ready(o); err != nil {
			return err
		}
	}
	return j.reconcile()
}

// reconcile sets the lifts every attempt from here makes from the validated
// snapshots, not the flags seen at open: each object found eligible whose
// saved flags hold a user lock, those flags admitted (call 24), all of them
// reserved.
func (j *renameJournal) reconcile() error {
	var up []*renameObject
	for _, o := range []*renameObject{&j.src, &j.parent} {
		if !o.checked || o.refused != nil || o.saved.flags&userLocks == 0 {
			continue
		}
		if o.saved.flags&^liftAdmits != 0 {
			return errHoldFlags
		}
		up = append(up, o)
	}
	if err := j.a.reserve(up...); err != nil {
		return err
	}
	j.lifts = up
	return nil
}

// attempt is one exclusive rename with the user locks of j.lifts lifted
// around it alone, each lifted object fresh first. Once the pass has stopped
// it refuses, whatever the last errno was, so a stop also ends the collision
// retries.
func (j *renameJournal) attempt(srcFD int, src string, dstFD int, dst string) error {
	if j.a.stop {
		return errHoldStopped
	}
	rename := func() error { return nativeRename(j.a.view.FD().rename)(srcFD, src, dstFD, dst) }
	if len(j.lifts) == 0 {
		return rename()
	}
	for _, o := range j.lifts {
		if err := j.fresh(o, false); err != nil {
			return err
		}
	}
	return j.a.lifted(j.lifts, rename, false)
}

// grant prepends the owner-only allow of rights to o's saved ACL through o's
// descriptor once o is fresh, lifting only o's own user locks around the
// setter (the other object stays locked); the setter records its grant the
// moment it succeeds, so rollback owes its undo whatever follows, and the
// installed ACL is verified. A grant that does not verify latches the stop.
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
	if err := j.fresh(o, true); err != nil {
		return err
	}
	set := func() error {
		if err := j.a.meta().set(p, o.fd); err != nil {
			return err
		}
		o.installed, o.expected, o.granted = true, exp, true
		j.a.objects[o.key] = true
		j.grants = append(j.grants, o)
		return nil
	}
	o.changed = true
	if locked {
		err = j.a.lifted([]*renameObject{o}, set, false)
	} else {
		err = set()
	}
	if err != nil {
		return fmt.Errorf("add its access entry: %w", err)
	}
	if got, err := j.a.meta().read(o.fd); err != nil || !got.sameACL(exp) {
		j.a.stop = true
		return errHoldUnverified
	}
	observe(o.fd, o.rel, "grant", false)
	return nil
}

// rollback undoes the rename's grants, newest first, and reads back every
// changed object; it runs once however the rename ended. A restore that
// panics stays owed, for the unwinding call to try again, and leaves the
// others to run; the first panic is raised again once all have run.
func (j *renameJournal) rollback() {
	var raised any
	undo := func(o *renameObject) (ran bool) {
		defer func() {
			if v := recover(); v != nil && raised == nil {
				raised = v
			}
		}()
		if err := j.a.restoreRename(o); err != nil {
			o.fail(err)
		}
		return true
	}
	var owed []*renameObject
	for i := len(j.grants) - 1; i >= 0; i-- {
		o := j.grants[i]
		o.done = true
		if !undo(o) {
			owed = append([]*renameObject{o}, owed...)
		}
	}
	j.grants = owed
	for _, o := range []*renameObject{&j.parent, &j.src} {
		if o.changed && !o.done {
			o.done = undo(o)
		}
	}
	if raised != nil {
		panic(raised)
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
