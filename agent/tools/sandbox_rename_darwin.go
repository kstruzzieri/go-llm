//go:build darwin

package tools

// A post-run hold's directory access on macOS (#885). The hold reaches the
// workspace through a duplicate of the pin and does every lookup, recheck,
// link read and exclusive rename through the after-walk's view. It opens no
// directory up yet; a rename is tried once, as the ordinary exclusive
// rename.

import (
	"context"
	"os"
	"strings"

	"golang.org/x/sys/unix"
)

// holdAccess is one hold's access to the pinned workspace. stop latches when
// a temporary permission change cannot be verified or undone; it stays set
// for the rest of the pass, which then attempts nothing more (stopped).
type holdAccess struct {
	root    int // a close-on-exec duplicate of the pin; -1 when rootErr
	rootErr error
	view    sandboxRootView
	screen  *outputScreen      // the command's credential screen, for each path a warning shows
	objects map[[2]uint64]bool // the distinct objects (device, inode) this pass changed; none yet
	stop    bool
}

// newHoldAccess duplicates the workspace pin for one hold through view,
// recording the failure, with no root, when it cannot.
func newHoldAccess(pin *os.File, view sandboxRootView) *holdAccess {
	a := &holdAccess{root: -1, rootErr: unix.EBADF, view: view}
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

// retry runs op once: no directory is opened up.
func (*holdAccess) retry(_ int, _ string, _ uint32, op func() error) error { return op() }

// retryRename runs op with the view's ordinary exclusive rename and reports a
// successful destination through moved.
func (a *holdAccess) retryRename(_ context.Context, _ int, _, _ string, _ gitEntryID,
	op func(exclusiveRename) (string, error), moved func(string) error, _ func(string, bool)) error {
	to, err := op(a.view.FD().rename)
	if err != nil {
		return err
	}
	return moved(to)
}

// restore has nothing to put back: no mode was changed.
func (*holdAccess) restore() []string { return nil }

// stopped reports whether the pass has stopped.
func (a *holdAccess) stopped() bool { return a.stop }

// close releases the root descriptor.
func (a *holdAccess) close() {
	if a.root >= 0 {
		_ = a.view.FD().closeFD(a.root)
	}
}
