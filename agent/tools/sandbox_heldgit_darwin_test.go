//go:build darwin

package tools

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"testing/synctest"
	"time"
	"unsafe"

	"golang.org/x/sys/unix"
)

// replacementsHeldInPlace: Seatbelt protects git metadata by path rule, so a
// replacement at the same path is new (#885); bwrap mounts it and excuses it.
const replacementsHeldInPlace = true

// outsideObjectsUnknown: the macOS check never looks outside the pin, so an
// object directory override outside it leaves the layout unknown.
const outsideObjectsUnknown = true

// afterRootView is the view the Unix after-walk helper reads through: the
// pinned view over the fixture's spelling, as Seatbelt's after-walk reads.
// Without a pin there is none.
func afterRootView(root string, pin *os.File) sandboxRootView {
	if pin == nil {
		return nil
	}
	return newPinRootView(pin, root)
}

// fdPath is the path F_GETPATH reports for fd, read independently of the
// view under test.
func fdPath(fd int) (string, error) {
	if fd == unix.AT_FDCWD {
		return "AT_FDCWD", nil
	}
	buf := make([]byte, unix.PathMax)
	// x/sys has no F_GETPATH wrapper that takes a buffer.
	//nolint:staticcheck // SA1019: no libSystem wrapper for F_GETPATH
	if _, _, e := unix.Syscall(unix.SYS_FCNTL, uintptr(fd), unix.F_GETPATH, uintptr(unsafe.Pointer(&buf[0]))); e != 0 {
		return "", e
	}
	return string(buf[:bytes.IndexByte(buf, 0)]), nil
}

// volumeFolds proves by stat whether dir's volume folds case: it makes a
// probe name and looks up a case variant, comparing identity or ENOENT.
func volumeFolds(t *testing.T, dir string) bool {
	t.Helper()
	probe := filepath.Join(dir, "FoldProbe")
	if err := os.WriteFile(probe, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = os.Remove(probe) }()
	var a, b unix.Stat_t
	if err := unix.Lstat(probe, &a); err != nil {
		t.Fatal(err)
	}
	err := unix.Lstat(filepath.Join(dir, "FOLDPROBE"), &b)
	switch {
	case errors.Is(err, unix.ENOENT):
		return false
	case err != nil:
		t.Fatal(err)
	case a.Dev != b.Dev || a.Ino != b.Ino:
		t.Fatalf("case variant names another file: %d/%d vs %d/%d", a.Dev, a.Ino, b.Dev, b.Ino)
	}
	return true
}

// foldingWorkspace is a fresh workspace proven to fold case: on the native
// temp volume when it folds, else on a fresh folding APFS image.
func foldingWorkspace(t *testing.T) string {
	t.Helper()
	root := canonGitTempDir(t)
	if volumeFolds(t, root) {
		return root
	}
	ws := filepath.Join(apfsVolume(t, root, false), "ws")
	if err := os.Mkdir(ws, 0o755); err != nil {
		t.Fatal(err)
	}
	return ws
}

// On macOS runners hdiutil can report a busy device while creating a fresh
// image or ejecting an attached one. retryHdiutilBusy runs one hdiutil call
// up to three times, waiting 1 s then 2 s, for as long as busy reports that
// failure. Any other result, and the last busy one, is returned unchanged.
func retryHdiutilBusy(busy func(out []byte, err error) bool, run func() ([]byte, error)) ([]byte, error) {
	for attempt := 1; ; attempt++ {
		out, err := run()
		if err == nil || attempt >= 3 || !busy(out, err) {
			return out, err
		}
		time.Sleep(time.Duration(attempt) * time.Second)
	}
}

// hdiutilCreateBusy reports create's busy failure, a setup failure before
// any attachment or assertions.
func hdiutilCreateBusy(out []byte, _ error) bool {
	return strings.HasSuffix(strings.TrimSpace(string(out)), "hdiutil: create failed - Resource busy")
}

// hdiutilDetachBusy reports detach's busy failure: status 16 (EBUSY) with
// "couldn't eject ... - Resource busy".
func hdiutilDetachBusy(out []byte, err error) bool {
	var exit *exec.ExitError
	return errors.As(err, &exit) && exit.ExitCode() == 16 && bytes.Contains(out, []byte("Resource busy"))
}

// imageDevice returns the whole-image device hdiutil attach prints first, or
// fallback when the output does not start with one.
func imageDevice(attachOut []byte, fallback string) string {
	if f := strings.Fields(string(attachOut)); len(f) > 0 && strings.HasPrefix(f[0], "/dev/disk") {
		return f[0]
	}
	return fallback
}

// detachImage force-detaches a test image, retrying a busy eject, and fails
// the test with hdiutil's status and output otherwise. A busy eject has
// already unmounted the volume, so only a device target can succeed on a
// retry: a mount point then fails at once as not found.
func detachImage(t *testing.T, target string) {
	t.Helper()
	out, err := retryHdiutilBusy(hdiutilDetachBusy, func() ([]byte, error) {
		return exec.Command("hdiutil", "detach", "-force", target).CombinedOutput()
	})
	if err != nil {
		t.Errorf("hdiutil detach %s: %v\n%s", target, err, out)
	}
}

// exitStatus returns a real *exec.ExitError carrying code.
func exitStatus(t *testing.T, code int) error {
	t.Helper()
	err := exec.Command("/bin/sh", "-c", "exit "+strconv.Itoa(code)).Run()
	var exit *exec.ExitError
	if !errors.As(err, &exit) || exit.ExitCode() != code {
		t.Fatalf("sh exit %d: %v", code, err)
	}
	return err
}

func TestRetryAPFSImageBusy(t *testing.T) {
	// Made outside the bubble: the detach rule reads the status from the
	// error type CombinedOutput returns.
	status1, status16 := exitStatus(t, 1), exitStatus(t, 16)
	const (
		createBusy = "hdiutil: create failed - Resource busy\n"
		detachBusy = "hdiutil: couldn't eject \"disk7\" - Resource busy\n"
	)
	for _, tc := range []struct {
		name      string
		busy      func([]byte, error) bool
		failure   string
		status    error
		failures  int
		wantCalls int
		wantWait  time.Duration
		wantErr   bool
	}{
		{"create ready", hdiutilCreateBusy, "", status1, 0, 1, 0, false},
		{"create busy then ready", hdiutilCreateBusy, createBusy, status1, 2, 3, 3 * time.Second, false},
		{"create still busy", hdiutilCreateBusy, createBusy, status1, 3, 3, 3 * time.Second, true},
		{"create other failure", hdiutilCreateBusy, "hdiutil: create failed - Permission denied\n", status1, 1, 1, 0, true},
		{"detach ready", hdiutilDetachBusy, "", status16, 0, 1, 0, false},
		{"detach busy once then ready", hdiutilDetachBusy, detachBusy, status16, 1, 2, time.Second, false},
		{"detach busy then ready", hdiutilDetachBusy, detachBusy, status16, 2, 3, 3 * time.Second, false},
		{"detach still busy", hdiutilDetachBusy, detachBusy, status16, 3, 3, 3 * time.Second, true},
		{"detach other failure", hdiutilDetachBusy, "hdiutil: detach failed - No such file or directory\n", status1, 1, 1, 0, true},
		{"detach busy text with another status", hdiutilDetachBusy, detachBusy, status1, 1, 1, 0, true},
		{"detach status 16 with other text", hdiutilDetachBusy, "hdiutil: detach failed - Operation not permitted\n", status16, 1, 1, 0, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				calls, start := 0, time.Now()
				out, err := retryHdiutilBusy(tc.busy, func() ([]byte, error) {
					calls++
					if calls <= tc.failures {
						return []byte(tc.failure), tc.status
					}
					return []byte("done"), nil
				})
				if calls != tc.wantCalls {
					t.Fatalf("hdiutil called %d times, want %d", calls, tc.wantCalls)
				}
				if waited := time.Since(start); waited != tc.wantWait {
					t.Fatalf("waited %v, want %v", waited, tc.wantWait)
				}
				if tc.wantErr {
					if !errors.Is(err, tc.status) || string(out) != tc.failure {
						t.Fatalf("lost hdiutil failure: %q, %v", out, err)
					}
				} else if err != nil || string(out) != "done" {
					t.Fatalf("hdiutil = %q, %v, want success", out, err)
				}
			})
		})
	}
}

// apfsVolume attaches a fresh disposable APFS image (case-sensitive when
// sensitive is set) at a new directory under parent and returns the mount
// point, proven by stat to sit on its own device with the requested case
// rule. Detach is registered at attachment: by mount point until the device
// is known. hdiutil's status and output are kept in each failure.
func apfsVolume(t *testing.T, parent string, sensitive bool) string {
	t.Helper()
	fsName := "APFS"
	if sensitive {
		fsName = "Case-sensitive APFS"
	}
	img := filepath.Join(t.TempDir(), "v.dmg")
	out, err := retryHdiutilBusy(hdiutilCreateBusy, func() ([]byte, error) {
		return exec.Command("hdiutil", "create", "-size", "16m", "-fs", fsName, "-volname", "t885", "-ov", img).CombinedOutput()
	})
	if err != nil {
		t.Fatalf("hdiutil create %s: %v\n%s", fsName, err, out)
	}
	mnt := filepath.Join(parent, "mnt")
	if err := os.Mkdir(mnt, 0o755); err != nil {
		t.Fatal(err)
	}
	target := mnt
	t.Cleanup(func() { detachImage(t, target) })
	out, err = exec.Command("hdiutil", "attach", "-nobrowse", "-noautoopen", "-owners", "on", "-mountpoint", mnt, img).CombinedOutput()
	if err != nil {
		t.Fatalf("hdiutil attach: %v\n%s", err, out)
	}
	target = imageDevice(out, mnt) // the whole image, once known
	var m, p unix.Stat_t
	if err := unix.Lstat(mnt, &m); err != nil {
		t.Fatal(err)
	}
	if err := unix.Lstat(parent, &p); err != nil {
		t.Fatal(err)
	}
	if m.Dev == p.Dev {
		t.Fatalf("%s is not a mount point (device %d, as its parent)", mnt, m.Dev)
	}
	if volumeFolds(t, mnt) == sensitive {
		t.Fatalf("image %s: folding is %v, want %v", fsName, !sensitive, !sensitive)
	}
	return mnt
}

// fdOp is one primitive a recorded view issued, refused or had blocked.
type fdOp struct {
	phase, op string
	at        string // F_GETPATH of the descriptor the call names, read before the call
	dev, ino  uint64 // that descriptor's identity, read before the call
	name      string
	flags     int    // openat, fstatat and accessat flags
	to, toAt  string // a rename's destination name and its directory's F_GETPATH
	fd        int    // the descriptor a successful openat or dup returned
	fdAt      string // its F_GETPATH
	err       error
	out       any // the call's result for rewrite: *unix.Stat_t, *unix.Statfs_t, *int (pathconf; readlinkat's length) or *rawACL
}

// opRecorder records every primitive of a pinned view, by phase, and checks
// each call's operands before it reaches the kernel: its descriptor must
// resolve at or under inside and its name must stay relative and below it.
// A call that fails the check is blocked (EPERM) and recorded in blocked.
type opRecorder struct {
	phase   string
	inside  string
	ops     []fdOp
	refused []fdOp
	blocked []fdOp
	fail    func(op fdOp) error // an injected result for a call that passed the check
	rewrite func(op fdOp)       // edits op.out, a successful call's result, before the caller sees it
	streams map[uintptr]string  // each open directory stream's descriptor path
}

// under reports whether p is inside or below it.
func (r *opRecorder) under(p string) bool { return p == r.inside || strings.HasPrefix(p, r.inside+"/") }

// below reports whether name stays relative and below its directory.
func below(name string) bool {
	return name == "" || !filepath.IsAbs(name) && !slices.Contains(strings.Split(name, "/"), "..")
}

// admit checks op's operands; a call outside the workspace is blocked.
func (r *opRecorder) admit(op fdOp) error {
	ok := r.under(op.at) && below(op.name)
	if op.op == "rename" {
		ok = ok && r.under(op.toAt) && below(op.to)
	}
	op.phase = r.phase
	if !ok {
		op.err = unix.EPERM
		r.blocked = append(r.blocked, op)
		return unix.EPERM
	}
	if r.fail != nil {
		if err := r.fail(op); err != nil {
			op.err = err
			r.ops = append(r.ops, op)
			return err
		}
	}
	return nil
}

// issue records op with its result.
func (r *opRecorder) issue(op fdOp, err error) {
	op.phase, op.err = r.phase, err
	r.ops = append(r.ops, op)
}

// describe fills o's descriptor operand from fd: its path and identity.
func describe(o *fdOp, fd int) {
	at, err := fdPath(fd)
	if err != nil {
		at = "?" + err.Error()
	}
	o.at = at
	var st unix.Stat_t
	if unix.Fstat(fd, &st) == nil {
		o.dev, o.ino = uint64(st.Dev), st.Ino //nolint:unconvert // Dev's width differs by architecture
	}
}

// call admits and issues o on descriptor fd; result, when set, receives the
// descriptor a successful call returned.
func (r *opRecorder) call(o fdOp, fd int, do func() error, result func() int) error {
	describe(&o, fd)
	if err := r.admit(o); err != nil {
		return err
	}
	err := do()
	if err == nil && o.out != nil && r.rewrite != nil {
		o.phase = r.phase
		r.rewrite(o)
	}
	if err == nil && result != nil {
		o.fd = result()
		o.fdAt, _ = fdPath(o.fd)
	}
	r.issue(o, err)
	return err
}

// wrap routes every primitive of v, the directory reader's included,
// through r.
func (r *opRecorder) wrap(v *pinRootView) {
	f := v.fd
	v.fd.openat = func(dir int, name string, flags int, mode uint32) (fd int, err error) {
		err = r.call(fdOp{op: "openat", name: name, flags: flags}, dir,
			func() error { fd, err = f.openat(dir, name, flags, mode); return err }, func() int { return fd })
		if err != nil {
			return -1, err
		}
		return fd, nil
	}
	v.fd.fstatat = func(dir int, name string, st *unix.Stat_t, flags int) error {
		return r.call(fdOp{op: "fstatat", name: name, flags: flags, out: st}, dir, func() error { return f.fstatat(dir, name, st, flags) }, nil)
	}
	v.fd.fstat = func(fd int, st *unix.Stat_t) error {
		return r.call(fdOp{op: "fstat", out: st}, fd, func() error { return f.fstat(fd, st) }, nil)
	}
	v.fd.readlinkat = func(dir int, name string, buf []byte) (n int, err error) {
		err = r.call(fdOp{op: "readlinkat", name: name, out: &n}, dir, func() error { n, err = f.readlinkat(dir, name, buf); return err }, nil)
		return n, err
	}
	v.fd.accessat = func(dir int, name string, mode uint32, flags int) error {
		return r.call(fdOp{op: "accessat", name: name, flags: flags}, dir, func() error { return f.accessat(dir, name, mode, flags) }, nil)
	}
	v.fd.read = func(file *os.File, n int64) (b []byte, err error) {
		err = r.call(fdOp{op: "read:" + filepath.Base(file.Name())}, int(file.Fd()), func() error { b, err = f.read(file, n); return err }, nil)
		return b, err
	}
	v.fd.rename = func(from int, fromName string, to int, toName string) error {
		o := fdOp{op: "rename", name: fromName, to: toName}
		o.toAt, _ = fdPath(to)
		return r.call(o, from, func() error { return f.rename(from, fromName, to, toName) }, nil)
	}
	v.fd.dup = func(fd int) (n int, err error) {
		err = r.call(fdOp{op: "dup"}, fd, func() error { n, err = f.dup(fd); return err }, func() int { return n })
		return n, err
	}
	v.fd.closeFD = func(fd int) error {
		return r.call(fdOp{op: "close"}, fd, func() error { return f.closeFD(fd) }, nil)
	}
	v.fd.closeFile = func(file *os.File) error {
		return r.call(fdOp{op: "close:" + filepath.Base(file.Name())}, int(file.Fd()), func() error { return f.closeFile(file) }, nil)
	}
	v.fd.pathconf = func(fd, name int) (n int, err error) {
		err = r.call(fdOp{op: "pathconf", flags: name, out: &n}, fd, func() error { n, err = f.pathconf(fd, name); return err }, nil)
		return n, err
	}
	v.fd.refused = func(p string, err error) {
		r.refused = append(r.refused, fdOp{phase: r.phase, op: "refused", name: p, err: err})
		f.refused(p, err)
	}
	a := v.acl
	v.acl.read = func(fd int) (acl rawACL, err error) {
		err = r.call(fdOp{op: "readACL", out: &acl}, fd, func() error { acl, err = a.read(fd); return err }, nil)
		return acl, err
	}
	v.acl.set = func(p *preparedACL, fd int) error {
		return r.call(fdOp{op: "setACL"}, fd, func() error { return a.set(p, fd) }, nil)
	}
	v.acl.statfs = func(fd int, st *unix.Statfs_t) error {
		return r.call(fdOp{op: "statfs", out: st}, fd, func() error { return a.statfs(fd, st) }, nil)
	}
	v.acl.chflags = func(fd int, flags int) error {
		return r.call(fdOp{op: "chflags", flags: flags}, fd, func() error { return a.chflags(fd, flags) }, nil)
	}
	d := v.dir
	v.dir.fdopendir = func(fd int) (dir uintptr, err error) {
		o := fdOp{op: "fdopendir"}
		err = r.call(o, fd, func() error { dir, err = d.fdopendir(fd); return err }, nil)
		if err == nil {
			if r.streams == nil {
				r.streams = make(map[uintptr]string)
			}
			r.streams[dir] = r.ops[len(r.ops)-1].at
		}
		return dir, err
	}
	v.dir.readdir = func(dir uintptr, entry *unix.Dirent, result **unix.Dirent) unix.Errno {
		e := d.readdir(dir, entry, result)
		var err error
		if e != 0 {
			err = e
		}
		r.issue(fdOp{op: "readdir", at: r.streams[dir]}, err)
		return e
	}
	v.dir.closedir = func(dir uintptr) {
		d.closedir(dir)
		r.issue(fdOp{op: "closedir", at: r.streams[dir]}, nil)
		delete(r.streams, dir)
	}
}

// count is how many of r's successful calls in phase have op (a prefix match
// when op ends in ':') and name ("*": any).
func (r *opRecorder) count(phase, op, name string) int { return r.tally(phase, op, name, true) }

// attempts is count, failed calls included.
func (r *opRecorder) attempts(phase, op, name string) int { return r.tally(phase, op, name, false) }

func (r *opRecorder) tally(phase, op, name string, okOnly bool) int {
	n := 0
	for _, o := range r.ops {
		if o.phase == phase && (o.op == op || strings.HasSuffix(op, ":") && strings.HasPrefix(o.op, op)) && (name == "*" || o.name == name) &&
			(!okOnly || o.err == nil) {
			n++
		}
	}
	return n
}

// recordRootString routes root-string inspection's view through r for the
// rest of the test, with wrapExtra applied after.
func recordRootString(t *testing.T, r *opRecorder) {
	t.Helper()
	old := newRootStringView
	newRootStringView = func(pin *os.File, root string) sandboxRootView {
		v := old(pin, root).(*pinRootView)
		r.wrap(v)
		return v
	}
	t.Cleanup(func() { newRootStringView = old })
}

// liveCheck runs the post-run check on before with a fresh live pin on root,
// its after-walk and holds reading through a pinned view r records (when
// set). It returns the rendered notes and the after-walk.
func liveCheck(t *testing.T, root string, before sandboxGitLayout, r *opRecorder) []string {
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
	return c.holdNewGit(before, testScreen())
}

// failGitReads makes the platform view's lookups fail with err for the entry
// at p: its link target and its HEAD contents. It returns the restore.
func failGitReads(t *testing.T, p string, err error) func() {
	t.Helper()
	old := newRootStringView
	newRootStringView = func(pin *os.File, root string) sandboxRootView {
		v := old(pin, root).(*pinRootView)
		readlinkat, openat := v.fd.readlinkat, v.fd.openat
		matches := func(dir int, name string) bool {
			at, e := fdPath(dir)
			return e == nil && filepath.Join(at, name) == p
		}
		v.fd.readlinkat = func(dir int, name string, buf []byte) (int, error) {
			if matches(dir, name) {
				return 0, err
			}
			return readlinkat(dir, name, buf)
		}
		v.fd.openat = func(dir int, name string, flags int, mode uint32) (int, error) {
			if flags&unix.O_DIRECTORY == 0 && matches(dir, name) {
				return -1, err
			}
			return openat(dir, name, flags, mode)
		}
		return v
	}
	restore := func() { newRootStringView = old }
	t.Cleanup(restore)
	return restore
}

// heldRel spells each held item as relPath:kind.
func heldRel(root string, items []heldItem) []string {
	var out []string
	for _, it := range items {
		out = append(out, relOf(root, it.Path))
	}
	return out
}

// collected is l's post-run baseline, failing the test when admission
// collected none.
func collected(t *testing.T, l sandboxGitLayout) *sandboxGitLayout {
	t.Helper()
	if l.baseline == nil {
		t.Fatal("normal admission collected no post-run baseline")
	}
	return l.baseline
}

// selector counts a view's case-rule queries, and those not asking
// _PC_CASE_SENSITIVE of the pinned root itself.
type selector struct{ calls, wrong int }

// setSelector makes v's case-rule query return n, err.
func setSelector(v *pinRootView, n int, err error, s *selector) {
	pin, statErr := v.pin.Stat()
	v.fd.pathconf = func(fd, name int) (int, error) {
		s.calls++
		var st unix.Stat_t
		if statErr != nil || name != pcCaseSensitive || unix.Fstat(fd, &st) != nil {
			s.wrong++
		} else if ps := pin.Sys().(*syscall.Stat_t); uint64(st.Dev) != uint64(ps.Dev) || st.Ino != ps.Ino { //nolint:unconvert // Dev's width differs by architecture
			s.wrong++
		}
		return n, err
	}
}

// TestDarwinAdministrativeRoot: a workspace opened at a Git directory is
// recognized by the pinned root's own name, ignoring ASCII case only where
// the volume folds, and an unanswered case rule stays local to that slot.
func TestDarwinAdministrativeRoot(t *testing.T) {
	// containment: GITMETA-POSTRUN-HOLD-DARWIN
	repo := "mkdir -p objects refs && " + validHEADBody + " > HEAD"
	t.Run("folding-apfs", func(t *testing.T) {
		root := filepath.Join(foldingWorkspace(t), ".GIT")
		if err := os.Mkdir(root, 0o755); err != nil {
			t.Fatal(err)
		}
		runIn(t, root, repo)
		before, err := inspectSandboxWorkspace(root)
		if err != nil {
			t.Fatal(err)
		}
		if dirs := collected(t, before).dotGitDirs; !slices.Contains(dirs, root) {
			t.Fatalf("before-walk: .GIT root not a Git directory: %v", dirs)
		}
		runIn(t, root, "mkdir hooks && echo P > hooks/pre-commit")
		after := inspectSandboxWorkspaceAfter(root)
		if !slices.Contains(after.dotGitDirs, root) {
			t.Fatalf("after-walk: .GIT root not a Git directory: %v", after.dotGitDirs)
		}
		if got := heldRel(root, newGitMachinery(before, after)); !slices.Equal(got, []string{"hooks"}) {
			t.Errorf("held %q, want the new hooks", got)
		}
	})
	t.Run("sensitive-apfs", func(t *testing.T) {
		mnt := apfsVolume(t, canonGitTempDir(t), true)
		for _, c := range []struct {
			name  string
			admin bool
		}{{".GIT", false}, {".git", true}} { // the literal name stays a positive control
			root := filepath.Join(mnt, c.name)
			if err := os.Mkdir(root, 0o755); err != nil {
				t.Fatal(err)
			}
			runIn(t, root, repo)
			before, err := inspectSandboxWorkspace(root)
			if err != nil {
				t.Fatal(err)
			}
			after := inspectSandboxWorkspaceAfter(root)
			if got := slices.Contains(collected(t, before).dotGitDirs, root); got != c.admin {
				t.Errorf("%s before-walk: administrative %v, want %v", c.name, got, c.admin)
			}
			if got := slices.Contains(after.dotGitDirs, root); got != c.admin {
				t.Errorf("%s after-walk: administrative %v, want %v", c.name, got, c.admin)
			}
		}
	})
	t.Run("exact .git asks nothing", func(t *testing.T) {
		root := filepath.Join(canonGitTempDir(t), ".git")
		if err := os.Mkdir(root, 0o755); err != nil {
			t.Fatal(err)
		}
		v, _ := pinnedView(t, root)
		var s selector
		setSelector(v, -1, unix.EIO, &s)
		if admin, err := v.AdminRoot(".git"); !admin || err != nil || s.calls != 0 {
			t.Errorf("AdminRoot(.git) = %v, %v after %d selector calls; want true, nil, 0", admin, err, s.calls)
		}
		if admin, err := v.AdminRoot("work"); admin || err != nil || s.calls != 0 {
			t.Errorf("AdminRoot(work) = %v, %v after %d selector calls; want false, nil, 0", admin, err, s.calls)
		}
	})
	type fault struct {
		name string
		n    int
		err  error
		why  string // the screened reason the coverage warning gives
	}
	for _, f := range []fault{
		{"selector error", -1, unix.EIO, "input/output error"},
		{"selector ENOENT", -1, unix.ENOENT, "no such file or directory"},
		{"no answer", -1, nil, errCaseRuleUnknown.Error()},
	} {
		for _, pass := range []string{"before", "after", "both"} {
			t.Run(f.name+"/"+pass, func(t *testing.T) {
				parent := foldingWorkspace(t)
				root := filepath.Join(parent, ".GIT")
				if err := os.Mkdir(root, 0o755); err != nil {
					t.Fatal(err)
				}
				// worktrees/w is a git dir under the root's administrative
				// name and, through commondir, a repository layout of its own;
				// sub2/.git is a baseline repository of its own.
				runIn(t, root, repo+" && echo '[core]' > config && mkdir -p worktrees/w && "+validHEADBody+
					" > worktrees/w/HEAD && echo ../.. > worktrees/w/commondir && mkdir -p sub2/.git && echo '[core]' > sub2/.git/config")
				heads := map[string]uint64{"HEAD": 0, "worktrees/w/HEAD": 0}
				for h := range heads {
					heads[h] = statIno(t, filepath.Join(root, h))
				}
				r := &opRecorder{inside: root}
				var sb, sa selector
				old := newRootStringView
				newRootStringView = func(pin *os.File, p string) sandboxRootView {
					v := old(pin, p).(*pinRootView)
					r.wrap(v)
					if pass != "after" {
						setSelector(v, f.n, f.err, &sb)
					}
					return v
				}
				t.Cleanup(func() { newRootStringView = old })
				r.phase = "before"
				before, err := inspectSandboxWorkspace(root)
				if err != nil {
					t.Fatal(err)
				}
				newRootStringView = old
				// The root's config, linked into sub2's slot, is no move: the
				// root's own name may have hidden where it still is.
				// worktrees/v is new and, like w, both a git dir under the
				// root's name and a layout of its own: the layout is held.
				runIn(t, root, "rm sub2/.git/config && ln config sub2/.git/config && "+
					"mkdir -p sub/.git/hooks && echo '[x]' > config.new && mv config.new config && "+
					"mkdir -p worktrees/v && "+validHEADBody+" > worktrees/v/HEAD && echo ../.. > worktrees/v/commondir")
				pin, err := pinWorkspace(root)
				if err != nil {
					t.Fatal(err)
				}
				defer func() { _ = pin.Close() }()
				v := newPinRootView(pin, root).(*pinRootView)
				r.phase = "after"
				r.wrap(v)
				if pass != "before" {
					setSelector(v, f.n, f.err, &sa)
				}
				before.pin = pin
				base := *collected(t, before)
				base.view = v
				before.baseline = &base
				var c postRunChecker
				notes := c.holdNewGit(before, testScreen())
				if (pass != "after") != (sb.calls > 0) || (pass != "before") != (sa.calls > 0) {
					t.Fatalf("selector asked %d times before, %d after; want only on the %s pass", sb.calls, sa.calls, pass)
				}
				if sb.wrong+sa.wrong != 0 {
					t.Errorf("%d selector calls did not ask _PC_CASE_SENSITIVE of the pin", sb.wrong+sa.wrong)
				}
				var coverage []string
				for _, n := range notes {
					if strings.HasPrefix(n, "WARNING: could not") {
						coverage = append(coverage, n)
					}
				}
				if len(coverage) != 1 || !strings.Contains(coverage[0], " . ") || !strings.Contains(coverage[0], "("+f.why+")") {
					t.Errorf("coverage warnings %q, want exactly one naming the root, with %q", coverage, f.why)
				}
				for _, o := range append(r.ops, r.blocked...) {
					if o.at == parent {
						t.Errorf("%s: %s %q in the root's parent", o.phase, o.op, o.name)
					}
				}
				if len(r.blocked) != 0 {
					t.Errorf("blocked calls %+v", r.blocked)
				}
				if _, err := os.Lstat(root); err != nil {
					t.Errorf("the root was moved: %v", err)
				}
				if _, err := os.Lstat(filepath.Join(root, "config")); err != nil {
					t.Errorf("the ambiguous slot's config was held: %v", err)
				}
				for h, ino := range heads {
					if fi, err := os.Lstat(filepath.Join(root, h)); err != nil || fi.Sys().(*syscall.Stat_t).Ino != ino {
						t.Errorf("baseline %s was moved or replaced (%v); notes %q", h, err, notes)
					}
				}
				for _, p := range []string{"sub/.git", "sub2/.git/config", "worktrees/v/HEAD"} {
					if _, err := os.Lstat(filepath.Join(root, p)); !errors.Is(err, os.ErrNotExist) {
						t.Errorf("the independently recognized %s was not held (%v); notes %q", p, err, notes)
					}
				}
			})
		}
	}
}

// TestDarwinGitLookups: the walks find git's names by kernel lookup, so on
// folding APFS every spelling the volume resolves is found, and on
// case-sensitive APFS the variants stay distinct while the literal names are
// still found.
func TestDarwinGitLookups(t *testing.T) {
	// containment: GITMETA-POSTRUN-HOLD-DARWIN
	const kelvin, longS = "K", "ſ"
	base := "mkdir -p r/.git/objects r/.git/refs && " + validHEADBody + " > r/.git/HEAD"
	change := "echo '[core]' > r/.git/CONFIG && " + // an individual config
		"mkdir -p b/objects b/refs && " + validHEADBody + " > b/head && " + // lowercase head
		"mkdir -p c/object" + longS + " c/ref" + longS + " && " + validHEADBody + " > c/HEAD && " + // long s
		"mkdir r/.git/hoo" + kelvin + "s && echo P > r/.git/hoo" + kelvin + "s/pre-commit" // Kelvin sign
	literal := "echo '[core]' > l/.git/config && mkdir -p d/objects d/refs && " + validHEADBody + " > d/HEAD"
	run := func(t *testing.T, root string, fold bool) {
		runIn(t, root, base+" && mkdir -p l/.git/objects l/.git/refs && "+validHEADBody+" > l/.git/HEAD")
		before, err := inspectSandboxWorkspace(root)
		if err != nil {
			t.Fatal(err)
		}
		runIn(t, root, change+" && "+literal)
		var st unix.Stat_t
		if err := unix.Lstat(filepath.Join(root, "b/HEAD"), &st); fold && err != nil || !fold && !errors.Is(err, unix.ENOENT) {
			t.Fatalf("b/HEAD lookup: %v; the volume's folding is not %v", err, fold)
		}
		got := heldRel(root, newGitMachinery(before, inspectSandboxWorkspaceAfter(root)))
		want := []string{"d", "l/.git/config"}
		if fold {
			want = []string{"b", "c", "d", "l/.git/config", "r/.git/config", "r/.git/hooks"}
		}
		if !slices.Equal(got, want) {
			t.Errorf("held %q, want %q", got, want)
		}
	}
	t.Run("folding-apfs", func(t *testing.T) {
		root := foldingWorkspace(t)
		run(t, root, true)
	})
	t.Run("sensitive-apfs", func(t *testing.T) {
		mnt := apfsVolume(t, canonGitTempDir(t), true)
		root := filepath.Join(mnt, "ws")
		if err := os.Mkdir(root, 0o755); err != nil {
			t.Fatal(err)
		}
		run(t, root, false)
	})
}

// TestDarwinObjectDirectory: an inherited GIT_OBJECT_DIRECTORY is resolved
// through the pin when a proven spelling of the workspace prefixes it, and is
// otherwise left unknown with a screened reason, without any host lookup.
func TestDarwinObjectDirectory(t *testing.T) {
	// containment: GITMETA-POSTRUN-HOLD-DARWIN
	base := foldingWorkspace(t)
	parent := filepath.Join(base, "Anc", "p") // Anc: the third spelling's case variant
	root := filepath.Join(parent, "ws")
	if err := os.MkdirAll(root, 0o700); err != nil {
		t.Fatal(err)
	}
	runIn(t, root, "mkdir -p objs/sub locked bare/refs && chmod 0 locked && "+validHEADBody+" > bare/HEAD && ln -s objs link && touch file exe && chmod 755 exe")
	restoreModes(t, root)
	outside := filepath.Join(parent, "elsewhere")
	runIn(t, parent, "mkdir -p elsewhere ws2/objs")
	v, pin := pinnedView(t, root)
	getpath, err := fdPath(int(pin.Fd()))
	if err != nil {
		t.Fatal(err)
	}
	// After the pin, the host path names another directory: every positive
	// search below must reach the pinned one.
	runIn(t, parent, "mv ws ws.pinned && mkdir -p ws/objs ws/bare/refs && chmod 0 ws/objs")
	r := &opRecorder{inside: filepath.Join(parent, "ws.pinned"), phase: "search"}
	r.wrap(v)
	const ambiguous = "could not establish that the Git object directory is inside the workspace"
	const outsideWhy = "Git object directory set by GIT_OBJECT_DIRECTORY is outside the workspace"
	for _, c := range []struct {
		name, p string
		ok      bool
		why     string // "" for a definite answer
	}{
		{"admitted alias", root + "/objs", true, ""},
		{"admitted alias, trailing", root + "/objs/sub/", true, ""},
		{"through dot-dot", root + "/objs/sub/../sub", true, ""},
		{"F_GETPATH prefix", getpath + "/objs", true, ""},
		{"empty", "", false, ""},
		{"missing", root + "/none", false, ""},
		{"missing before dot-dot", root + "/none/../objs", false, ""},
		{"executable file", root + "/exe", true, ""}, // Git's access(X_OK) accepts it
		{"executable file, trailing", root + "/exe/", false, ""},
		{"executable file, trailing dot", root + "/exe/.", false, ""},
		{"shorter, through dot-dot", filepath.Dir(parent) + "/..", false, outsideWhy},
		{"unsearchable before dot-dot", root + "/locked/../objs", false, ""},
		{"inaccessible", root + "/locked", false, ""},
		{"not a directory", root + "/file", false, ""},
		{"symlink", root + "/link", false, "symbolic link"},
		{"escaping", root + "/../elsewhere", false, "leaves the workspace"},
		{"sibling prefix", filepath.Join(parent, "ws2/objs"), false, outsideWhy},
		{"outside", outside, false, outsideWhy},
		{"ancestor", parent, false, outsideWhy},
		{"case variant of the root", filepath.Join(parent, "WS/objs"), false, ambiguous},
	} {
		t.Run(c.name, func(t *testing.T) {
			n := len(r.ops)
			ok, err := v.ObjectSearch(c.p, nil)
			if ok != c.ok || (c.why == "") != (err == nil) || err != nil && !strings.Contains(err.Error(), c.why) {
				t.Errorf("ObjectSearch(%q) = %v, %v; want %v with reason %q", c.p, ok, err, c.ok, c.why)
			}
			if c.why == outsideWhy || c.why == ambiguous {
				if len(r.ops) != n {
					t.Errorf("prefix refusal issued %d calls", len(r.ops)-n)
				}
			}
			if len(r.blocked) != 0 {
				t.Fatalf("host or escaping calls: %+v", r.blocked)
			}
		})
	}
	t.Run("search before dot-dot", func(t *testing.T) {
		// The directory ".." leaves is searched first, as Git's lookup would.
		sub := filepath.Join(parent, "ws.pinned/objs/sub")
		n := len(r.ops)
		if ok, err := v.ObjectSearch(root+"/objs/sub/../sub", nil); !ok || err != nil {
			t.Fatalf("ObjectSearch = %v, %v", ok, err)
		}
		ops := r.ops[n:]
		found := false
		for i := 0; i+1 < len(ops); i++ {
			a, c := ops[i], ops[i+1]
			if a.op == "accessat" && a.at == sub && a.name == "." && a.err == nil && c.op == "close" && c.at == sub {
				found = true
			}
		}
		if !found {
			t.Errorf("no search of %s just before it was left: %+v", sub, ops)
		}
	})
	t.Run("kernel spelling", func(t *testing.T) {
		// Admitted through a case variant of its own name, the workspace is
		// still proven under the kernel's spelling of the pin.
		pinned := filepath.Join(parent, "ws.pinned")
		v, _ := pinnedView(t, filepath.Join(parent, "WS.PINNED"))
		r := &opRecorder{inside: pinned, phase: "kernel"}
		r.wrap(v)
		for _, p := range []string{pinned + "/objs", filepath.Join(parent, "WS.PINNED/objs")} {
			n := len(r.ops)
			if ok, err := v.ObjectSearch(p, nil); !ok || err != nil {
				t.Errorf("ObjectSearch(%q) = %v, %v; want a positive pinned search", p, ok, err)
			}
			searched := 0
			for _, o := range r.ops[n:] {
				if o.op == "accessat" && o.name == "." && o.err == nil && o.at == pinned+"/objs" {
					searched++
				}
			}
			if searched == 0 {
				t.Errorf("ObjectSearch(%q) made no successful pinned search of objs", p)
			}
		}
		if len(r.blocked) != 0 || len(r.refused) != 0 {
			t.Errorf("blocked %+v, refused %+v", r.blocked, r.refused)
		}
	})
	t.Run("third ancestor spelling", func(t *testing.T) {
		// A spelling of the workspace through a case variant of an
		// ancestor, proven by stat to reach the pinned directory before the
		// replacement (exec_darwin_test.go's case-alias fixture).
		third := filepath.Join(base, "ANC", "p", "ws.pinned")
		if entryIDOf(t, third) != entryIDOf(t, filepath.Join(parent, "ws.pinned")) {
			t.Fatalf("%s is not the pinned workspace", third)
		}
		// Proving it inside would query a prefix above the pin, which the
		// check never does: unestablished, unaccessed, and the layout unknown.
		// A view pinned where the workspace now is, so its captured kernel
		// path is current.
		v, _ := pinnedView(t, filepath.Join(parent, "ws.pinned"))
		r := &opRecorder{inside: filepath.Join(parent, "ws.pinned"), phase: "third"}
		r.wrap(v)
		ok, err := v.ObjectSearch(third+"/objs", nil)
		if ok || err == nil || !strings.Contains(err.Error(), ambiguous) {
			t.Errorf("ObjectSearch(%q) = %v, %v; want unestablished (%q)", third+"/objs", ok, err, ambiguous)
		}
		if len(r.ops) != 0 || len(r.blocked) != 0 {
			t.Errorf("unestablished prefix issued %d calls, blocked %+v", len(r.ops), r.blocked)
		}
		t.Setenv("GIT_OBJECT_DIRECTORY", third+"/objs")
		after := inspectSandboxWorkspaceAfter(filepath.Join(parent, "ws.pinned"))
		var whys []string
		for _, w := range after.unlistedWhy {
			whys = append(whys, w)
		}
		if len(after.layoutHEADs) != 0 || !slices.Contains(whys, ambiguous) {
			t.Errorf("walk: layout HEADs %v, reasons %q; want none and %q", after.layoutHEADs, whys, ambiguous)
		}
	})
	t.Run("walk", func(t *testing.T) {
		// An outside override leaves the layout unknown, with its reason, and
		// holds nothing for it; an inside one counts as Git would.
		for _, c := range []struct {
			obj     string
			layouts int
			why     string
		}{{filepath.Join(parent, "ws.pinned/objs"), 1, ""}, {outside, 0, outsideWhy}} {
			t.Setenv("GIT_OBJECT_DIRECTORY", c.obj)
			after := inspectSandboxWorkspaceAfter(filepath.Join(parent, "ws.pinned"))
			if len(after.layoutHEADs) != c.layouts {
				t.Errorf("%s: layout HEADs %v, want %d", c.obj, after.layoutHEADs, c.layouts)
			}
			var whys []string
			for _, w := range after.unlistedWhy {
				whys = append(whys, w)
			}
			if c.why != "" && !slices.Contains(whys, c.why) {
				t.Errorf("%s: reasons %q, want %q", c.obj, whys, c.why)
			}
		}
	})
}

// TestDarwinProtectedReplacement: Seatbelt excuses no replacement in place,
// so a host rewrite of config in an unchanged .git is new and held alone,
// with the new contents.
func TestDarwinProtectedReplacement(t *testing.T) {
	// containment: GITMETA-POSTRUN-HOLD-DARWIN
	root := canonGitTempDir(t)
	writeGitFixture(t, root)
	before, err := inspectSandboxWorkspace(root)
	if err != nil {
		t.Fatal(err)
	}
	if m := collected(t, before).mounted; m == nil || len(m) != 0 {
		t.Fatalf("baseline mounted map %v, want non-nil and empty", m)
	}
	dotGit := entryIDOf(t, filepath.Join(root, ".git"))
	old, err := os.Open(filepath.Join(root, ".git/config")) // keeps the old inode live
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = old.Close() }()
	runIn(t, root, "cp .git/config .git/config.lock && echo '[x]' >> .git/config.lock && mv .git/config.lock .git/config && "+
		"mv nested moved")
	want, err := os.ReadFile(filepath.Join(root, ".git/config"))
	if err != nil {
		t.Fatal(err)
	}
	replacement := entryIDOf(t, filepath.Join(root, ".git/config"))
	if entryIDOf(t, filepath.Join(root, ".git")) != dotGit {
		t.Fatal("the fixture changed .git")
	}
	// The screen withholds .git/config's name (a credential path); the held
	// name below shows which entry moved.
	notes := liveCheck(t, root, before, nil)
	if len(notes) != 1 || !strings.HasPrefix(notes[0], "WARNING: held back new git metadata at ") {
		t.Fatalf("notes %q, want one hold", notes)
	}
	entries, err := os.ReadDir(filepath.Join(root, ".git"))
	if err != nil {
		t.Fatal(err)
	}
	var heldAs []string
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), "config.") {
			heldAs = append(heldAs, e.Name())
		}
	}
	if len(heldAs) != 1 {
		t.Fatalf("held names %q", heldAs)
	}
	if got, err := os.ReadFile(filepath.Join(root, ".git", heldAs[0])); err != nil || !bytes.Equal(got, want) {
		t.Errorf("held config %q (%v), want the replacement %q", got, err, want)
	}
	if id := entryIDOf(t, filepath.Join(root, ".git", heldAs[0])); id != replacement {
		t.Errorf("held %s is %+v, want the replacement %+v", heldAs[0], id, replacement)
	}
	if _, err := os.Lstat(filepath.Join(root, ".git/config")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the replacement is still at .git/config: %v", err)
	}
	if _, err := os.Lstat(filepath.Join(root, "moved/.git/config")); err != nil {
		t.Errorf("the moved checkout's config was touched: %v", err)
	}
}

// requireEligibleMount checks, independently of the code under test, that
// mnt is a separate volume below root that a hold may change: owned by the
// test user, local, honoring ownership, opened by its own spelling and
// supporting access lists.
func requireEligibleMount(t *testing.T, root, mnt string) {
	t.Helper()
	var rootSt, mntSt unix.Stat_t
	if err := unix.Lstat(root, &rootSt); err != nil {
		t.Fatal(err)
	}
	fd, err := unix.Open(mnt, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = unix.Close(fd) }()
	var fs unix.Statfs_t
	if err := unix.Fstat(fd, &mntSt); err != nil {
		t.Fatal(err)
	}
	if err := unix.Fstatfs(fd, &fs); err != nil {
		t.Fatal(err)
	}
	if mntSt.Dev == rootSt.Dev || int(mntSt.Uid) != os.Geteuid() ||
		fs.Flags&unix.MNT_LOCAL == 0 || fs.Flags&unix.MNT_IGNORE_OWNERSHIP != 0 {
		t.Fatalf("mount not eligible: dev %d (root %d), uid %d, flags %#x", mntSt.Dev, rootSt.Dev, mntSt.Uid, fs.Flags)
	}
	if got, err := fdPath(fd); err != nil || got != mnt {
		t.Fatalf("F_GETPATH %q, %v; want %q", got, err, mnt)
	}
	if acl, err := unix.Fpathconf(fd, 13); err != nil || acl <= 0 { // _PC_EXTENDED_SECURITY_NP (sys/unistd.h)
		t.Fatalf("no ACL support on the mount: %d, %v", acl, err)
	}
}

// TestDarwinWalkMount: a mount below the pin is walked and held through,
// spelled under the workspace, on a volume that is local and honors
// ownership.
func TestDarwinWalkMount(t *testing.T) {
	// containment: GITMETA-POSTRUN-HOLD-DARWIN
	t.Run("eligible-nested-mount", func(t *testing.T) {
		root := canonGitTempDir(t)
		mnt := apfsVolume(t, root, false)
		restoreModes(t, mnt)
		requireEligibleMount(t, root, mnt)
		before, err := inspectSandboxWorkspace(root)
		if err != nil {
			t.Fatal(err)
		}
		runIn(t, mnt, "mkdir -p bare/objects bare/refs locked/.git/hooks && "+validHEADBody+" > bare/HEAD && chmod 0555 locked")
		lfd := heldFD(t, filepath.Join(mnt, "locked"))
		lSaved := stateFD(t, lfd)
		var grants []string
		observeHold(t, func(_ int, rel, op string, _ bool) { grants = append(grants, rel+" "+op) })
		r := &opRecorder{inside: root, phase: "after"}
		notes := liveCheck(t, root, before, r)
		if _, err := os.Lstat(filepath.Join(mnt, "bare/HEAD")); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("bare/HEAD on the mount was not held: %v; notes %q", err, notes)
		}
		// The locked folder's entry, asked of the mount's own volume, lets
		// locked/.git move; the folder reads back as it was.
		if _, err := os.Lstat(filepath.Join(mnt, "locked/.git")); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("locked/.git on the mount was not held: %v; notes %q", err, notes)
		}
		if want := []string{"mnt/locked grant", "mnt/locked restore"}; !slices.Equal(grants, want) {
			t.Errorf("observed %q, want %q", grants, want)
		}
		if got := stateFD(t, lfd); !got.same(lSaved) {
			t.Errorf("locked after %+v, want %+v", got, lSaved)
		}
		denied, moved := 0, 0
		for _, o := range r.ops {
			if o.op == "rename" {
				if errors.Is(o.err, unix.EACCES) {
					denied++
				} else if o.err == nil {
					moved++
					if !strings.HasPrefix(o.at, mnt) {
						t.Errorf("rename under %q, want under the mount", o.at)
					}
				}
			}
		}
		if denied != 1 || moved != 2 {
			t.Errorf("renames: %d denied, %d moved; want 1 and 2 (%+v)", denied, moved, r.ops)
		}
		if w := warnings(notes); len(w) != 0 {
			t.Errorf("warnings %q, want none", w)
		}
	})
}

// TestDarwinDiscoveryCoverage: a directory the after-walk cannot list is
// reported, its siblings still walked, and the administrative scan, run on
// its own, keeps both its coverage warnings and what a named lookup reaches.
func TestDarwinDiscoveryCoverage(t *testing.T) {
	// containment: GITMETA-POSTRUN-HOLD-DARWIN
	if os.Geteuid() == 0 {
		t.Skip("root ignores directory permissions")
	}
	t.Run("primary and named .git walks", func(t *testing.T) {
		root := canonGitTempDir(t)
		restoreModes(t, root)
		before, err := inspectSandboxWorkspace(root)
		if err != nil {
			t.Fatal(err)
		}
		runIn(t, root, "mkdir -p hid/x ok/.git/hooks u/.git/a/b u/.git/c/.git/hooks && chmod 0333 hid u u/.git/a")
		r := &opRecorder{inside: root, phase: "after"}
		notes := liveCheck(t, root, before, r)
		for _, d := range []string{"hid", "u", "u/.git/a"} {
			if !slices.ContainsFunc(notes, func(n string) bool { return strings.Contains(n, "could not check "+d+" ") }) {
				t.Errorf("no warning for %s: %q", d, notes)
			}
		}
		for _, h := range []string{"ok/.git", "u/.git/c/.git"} {
			if _, err := os.Lstat(filepath.Join(root, h)); !errors.Is(err, os.ErrNotExist) {
				t.Errorf("%s not held: %v; notes %q", h, err, notes)
			}
		}
	})
	t.Run("one warning per spelling", func(t *testing.T) {
		root := foldingWorkspace(t)
		runIn(t, root, "mkdir -p a/.GIT/x")
		pin, err := pinWorkspace(root)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = pin.Close() }()
		v := newPinRootView(pin, root).(*pinRootView)
		r := &opRecorder{inside: root, phase: "after"}
		listings := map[string]int{}
		r.fail = func(op fdOp) error {
			if op.op != "openat" || filepath.Base(op.at) != "a" {
				return nil
			}
			listings[op.name]++
			switch {
			case op.name == ".GIT" && listings[op.name] == 1:
				return unix.EACCES
			case op.name == ".GIT":
				return unix.EIO
			case op.name == ".git":
				return unix.ENOTDIR
			}
			return nil
		}
		r.wrap(v)
		l := sandboxGitLayout{root: root, view: v, afterWalk: true, collect: true, access: newOwnerAccess(pin), screen: testScreen()}
		for _, start := range []string{"a/.GIT", "a/.GIT", "a/.git"} {
			l.walkAfter(context.Background(), filepath.Join(root, start))
		}
		want := map[string]string{"a/.GIT": "permission denied", "a/.git": "not a directory"}
		if got := relAll(t, root, l.unlisted); !slices.Equal(got, []string{"a/.GIT", "a/.git"}) {
			t.Fatalf("unlisted %q", got)
		}
		for rel, why := range want {
			if got := l.unlistedWhy[filepath.Join(root, rel)]; got != why {
				t.Errorf("%s: first reason %q, want %q", rel, got, why)
			}
		}
		l.pin = pin
		var notes []string
		reportGitHolds(context.Background(), l, nil, "r", func(line string, _ bool) { notes = append(notes, line) })
		for rel, why := range want {
			n := 0
			for _, line := range notes {
				if strings.Contains(line, "could not check "+rel+" ") && strings.Contains(line, "("+why+")") {
					n++
				}
			}
			if n != 1 {
				t.Errorf("%s: %d warnings with %q in %q", rel, n, why, notes)
			}
		}
	})
	t.Run("administrative scan on its own", func(t *testing.T) {
		root := canonGitTempDir(t)
		restoreModes(t, root)
		runIn(t, root, "mkdir -p .git/worktrees/w .git/modules/m/hooks .git/modules/known && echo '[core]' > .git/modules/m/config && "+
			validHEADBody+" > .git/modules/m/HEAD && chmod 0333 .git/worktrees .git/modules/m")
		pin, err := pinWorkspace(root)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = pin.Close() }()
		v := newPinRootView(pin, root).(*pinRootView)
		r := &opRecorder{inside: root, phase: "admin"}
		r.wrap(v)
		l := sandboxGitLayout{root: root, view: v, afterWalk: true, collect: true, access: newOwnerAccess(pin), screen: testScreen()}
		if err := scanGitDir(context.Background(), filepath.Join(root, ".git"), &l); err != nil {
			t.Fatal(err)
		}
		for _, c := range []string{".git/worktrees", ".git/modules"} {
			if !slices.Contains(relAll(t, root, l.containers), c) {
				t.Errorf("container %s not recorded: %q", c, relAll(t, root, l.containers))
			}
		}
		if got := relAll(t, root, l.unlisted); !slices.Equal(got, []string{".git/modules/m", ".git/worktrees"}) && !slices.Equal(got, []string{".git/worktrees", ".git/modules/m"}) {
			t.Errorf("unlisted %q, want the worktrees container and the modules child", got)
		}
		if !slices.Contains(relAll(t, root, l.intermediates), ".git/modules/known") {
			t.Errorf("modules listing did not show its known child: intermediates %q", relAll(t, root, l.intermediates))
		}
		if !slices.Contains(relAll(t, root, l.gitDirs), ".git/modules/m") || !slices.Contains(relAll(t, root, l.metadata), ".git/modules/m/config") {
			t.Errorf("named HEAD did not reach m's metadata: git dirs %q, metadata %q", relAll(t, root, l.gitDirs), relAll(t, root, l.metadata))
		}
		if len(r.blocked) != 0 || l.access.hasTemporaryGrants() {
			t.Errorf("blocked %+v, grants %v", r.blocked, l.access.hasTemporaryGrants())
		}
	})
}

// TestDarwinStoppedGitCheck: a hold whose temporary permission change cannot
// be verified or undone stops the pass (§7.3). The rename's destination
// check and its restore WARNING still report; nothing after the stop is
// attempted; the workspace WARNING takes the first slot, whatever ends the
// budget after it.
func TestDarwinStoppedGitCheck(t *testing.T) {
	// containment: GITMETA-POSTRUN-HOLD-DARWIN
	denyDelete := func(p string) string { return `chmod +a "$(id -un) deny delete" ` + p }
	// verifyFails makes the read that verifies the first grant on the
	// descriptor at p fail once, then runs then.
	verifyFails := func(p string, then func()) func(r *opRecorder) {
		return func(r *opRecorder) {
			hit := false
			r.fail = func(o fdOp) error {
				if !hit && o.phase == "hold" && o.op == "readACL" && o.at == p && setAt(r, p) {
					hit = true
					if then != nil {
						then()
					}
					return unix.EIO
				}
				return nil
			}
		}
	}
	t.Run("destination-mismatch", func(t *testing.T) {
		for _, c := range []struct {
			name, during string
			at           string // the object whose restore fails
			mismatch     bool
		}{
			{"source-moved", dotGit("src") + " && " + denyDelete("src/.git"), "src/.git", true},
			{"source-checked", dotGit("src") + " && " + denyDelete("src/.git"), "src/.git", false},
			{"parent", dotGit("src") + " && chmod 0555 src", "src", false},
		} {
			t.Run(c.name, func(t *testing.T) {
				l := newLockedRun(t, c.during)
				saved := stateOf(t, l.path(c.at))
				src := l.path("src")
				notes, r := l.check(t, func(r *opRecorder) {
					moved := func() bool { return movedFrom(r, src, ".git") }
					r.fail = func(o fdOp) error {
						if o.phase == "hold" && o.op == "setACL" && moved() && (o.at == l.path(c.at) || strings.HasPrefix(o.at, src+"/.git.golem-held-")) {
							return unix.ENOSPC // the restore fails
						}
						return nil
					}
					if c.mismatch {
						r.rewrite = func(o fdOp) {
							if st, ok := o.out.(*unix.Stat_t); ok && o.phase == "hold" && o.op == "fstatat" && o.at == src && strings.HasPrefix(o.name, ".git.golem-held-") {
								st.Ino++ // something else is at the held name after the syscall
							}
						}
					}
				})
				held := heldAt(l.root, notes, "src/.git")
				if held == "" || !movedFrom(r, src, ".git") {
					t.Fatalf("src/.git not moved; notes %q", notes)
				}
				if len(notes) == 0 || notes[0] != stoppedGitCheck {
					t.Errorf("notes %q, want the stop line first", notes)
				}
				heldRel, _ := filepath.Rel(l.root, held)
				name := map[string]string{
					"source-moved":   "src/.git (it was moved or replaced during the run)",
					"source-checked": heldRel,
					"parent":         "src",
				}[c.name]
				want := []string{restoreWarning(name, saved, "restoring its access list failed: no space left on device", true)}
				if c.mismatch { // the restore is noted as the rename ends, the mismatch by the holder after it
					want = append(want, "WARNING: could not set aside new git metadata at src/.git (it was moved or replaced during the run) (a different entry is there now; what was renamed is not what was checked); do not run git in that directory until you have checked it")
				}
				if w := warnings(notes[1:]); !slices.Equal(w, want) {
					t.Errorf("warnings %q, want %q", w, want)
				}
			})
		}
	})
	t.Run("inner-HEAD", func(t *testing.T) {
		l := newLockedRun(t, dotGit("sub")+" && "+bareRepo("sub/.git/modules/m")+" && "+denyDelete("sub/.git/HEAD")+
			" && chflags uchg sub/.git/HEAD && "+dotGit("zz")+" && mkdir locked && chmod 0000 locked")
		head := l.path("sub/.git/HEAD")
		hfd := heldFD(t, head)
		hSaved := stateFD(t, hfd)
		var seen []string
		observeHold(t, func(_ int, rel, op string, restoring bool) {
			if rel == "sub/.git/HEAD" && restoring {
				seen = append(seen, op)
				if got := stateFD(t, hfd); got.flags != hSaved.flags || got.mode != hSaved.mode {
					t.Errorf("sub/.git/HEAD at %s: flags %#x mode %o, want the saved ones", op, got.flags, got.mode)
				}
			}
		})
		notes, r := l.check(t, verifyFails(head, nil))
		if want := []string{"lift", "restore"}; !slices.Equal(seen, want) {
			t.Errorf("rollback observed %q, want a rollback-only lift, then the setter", seen)
		}
		if got := stateFD(t, hfd); !got.same(hSaved) {
			t.Errorf("sub/.git/HEAD after %+v, want %+v", got, hSaved)
		}
		if rn := renamesAt(r, l.path("sub/.git/modules/m"), "HEAD"); len(rn) != 0 {
			t.Errorf("the sibling HEAD was attempted: %+v", rn)
		}
		if rn := renamesOf(r, ".git"); len(rn) != 0 {
			t.Errorf("a .git rename was attempted: %+v", rn)
		}
		if ops := holdOpsUnder(r, l.path("zz")); len(ops) != 0 {
			t.Errorf("forward work on the later item: %+v", ops)
		}
		if len(notes) == 0 || notes[0] != stoppedGitCheck {
			t.Errorf("notes %q, want the stop line first", notes)
		}
		want := []string{
			holdWarning("sub/.git/HEAD", errHoldUnverified.Error()),
			"WARNING: could not check locked for new git metadata (permission denied); do not run git in it or below it until you have checked it",
		}
		if w := warnings(notes[1:]); !slices.Equal(w, want) {
			t.Errorf("warnings %q, want %q", w, want)
		}
	})
	// A HEAD that is set aside but whose restore then fails latches the stop
	// after a successful hold: the sibling HEAD and the item stay unattempted.
	t.Run("inner-HEAD-held-then-stopped", func(t *testing.T) {
		l := newLockedRun(t, dotGit("sub")+" && "+bareRepo("sub/.git/modules/m")+" && "+denyDelete("sub/.git/HEAD")+
			" && "+dotGit("zz")+" && mkdir locked && chmod 0000 locked")
		saved := stateOf(t, l.path("sub/.git/HEAD"))
		headID := entryIDOf(t, l.path("sub/.git/HEAD"))
		gitDir := l.path("sub/.git")
		notes, r := l.check(t, func(r *opRecorder) {
			r.fail = func(o fdOp) error {
				if o.phase == "hold" && o.op == "setACL" && movedFrom(r, gitDir, "HEAD") && strings.HasPrefix(o.at, gitDir+"/HEAD.golem-held-") {
					return unix.ENOSPC // the restore after the rename fails
				}
				return nil
			}
		})
		held := requireHeldOnDisk(t, l.path("sub/.git/HEAD"), headID)
		if !movedFrom(r, gitDir, "HEAD") {
			t.Fatalf("the checker did not move sub/.git/HEAD; notes %q", notes)
		}
		if got := heldAt(l.root, notes, "sub/.git/HEAD"); got != held {
			t.Errorf("notes name %q for sub/.git/HEAD, held on disk at %q", got, held)
		}
		if rn := renamesAt(r, l.path("sub/.git/modules/m"), "HEAD"); len(rn) != 0 {
			t.Errorf("the sibling HEAD was attempted: %+v", rn)
		}
		if rn := renamesOf(r, ".git"); len(rn) != 0 {
			t.Errorf("a .git rename was attempted: %+v", rn)
		}
		if ops := holdOpsUnder(r, l.path("zz")); len(ops) != 0 {
			t.Errorf("forward work on the later item: %+v", ops)
		}
		if len(notes) == 0 || notes[0] != stoppedGitCheck {
			t.Errorf("notes %q, want the stop line first", notes)
		}
		heldRel, _ := filepath.Rel(l.root, held)
		want := []string{
			restoreWarning(heldRel, saved, "restoring its access list failed: no space left on device", true),
			"WARNING: could not check locked for new git metadata (permission denied); do not run git in it or below it until you have checked it",
		}
		if w := warnings(notes[1:]); !slices.Equal(w, want) {
			t.Errorf("warnings %q, want %q", w, want)
		}
	})
	runDirect(t, "budget-after-stop-at-HEAD", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		t.Cleanup(cancel)
		l := newLockedRun(t, bareRepo("z")+" && chmod 0555 z")
		l.ctx = ctx
		notes, _ := l.check(t, verifyFails(l.path("z"), cancel))
		if ctx.Err() == nil {
			t.Fatal("fixture: the budget did not end")
		}
		want := []string{stoppedGitCheck, holdWarning("z/HEAD", errHoldUnverified.Error())}
		if !slices.Equal(notes, want) {
			t.Errorf("notes %q, want %q: the HEAD's own WARNING, none for the item", notes, want)
		}
	})
	runDirect(t, "budget-after-stop", func(t *testing.T) {
		var b strings.Builder
		for i := range heldNotesMax {
			b.WriteString(bareRepo("a"+strconv.Itoa(100+i)) + " && ")
		}
		ctx, cancel := context.WithCancel(context.Background())
		t.Cleanup(cancel)
		l := newLockedRun(t, b.String()+"chmod 0555 a1* && "+bareRepo("z")+" && chmod 0555 z")
		l.ctx = ctx
		euid := uint32(os.Geteuid())
		notes, _ := l.check(t, func(r *opRecorder) {
			verifyFails(l.path("z"), cancel)(r)
			r.rewrite = func(o fdOp) {
				rel, _ := filepath.Rel(l.root, o.at)
				if st, ok := o.out.(*unix.Stat_t); ok && o.phase == "hold" && o.op == "fstat" && len(rel) == 4 && rel[0] == 'a' {
					st.Uid = euid + 1 // each earlier parent warns as another user's
				}
			}
		})
		if ctx.Err() == nil {
			t.Fatal("fixture: the budget did not end")
		}
		if len(notes) != heldNotesMax || notes[0] != stoppedGitCheck || !strings.HasPrefix(notes[len(notes)-1], "… and ") {
			t.Fatalf("%d notes, first %q, last %q; want %d with the stop line first and the count last",
				len(notes), notes[0], notes[len(notes)-1], heldNotesMax)
		}
		earlier := 0
		for _, n := range notes[1 : len(notes)-1] {
			if strings.HasPrefix(n, "WARNING: could not set aside new git metadata at a1") && strings.Contains(n, errAccessNotOwned.Error()) {
				earlier++
			}
		}
		if earlier != heldNotesMax-2 {
			t.Errorf("%d earlier WARNINGs shown, want %d", earlier, heldNotesMax-2)
		}
	})
}
