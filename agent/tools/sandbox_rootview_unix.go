//go:build darwin || linux

package tools

import (
	"errors"
	"io"
	"io/fs"
	"os"
	"strings"
	"syscall"

	"golang.org/x/sys/unix"
)

// sandboxRootView is the file system both workspace walks read through
// (#885). Every path it takes is spelled under Root, as the walk reports it.
// The path view (newPathRootView) reads by pathname, as the walks always have;
// a view bound to a pinned root descriptor reads relative to that descriptor.
// Result descriptors are owned by the caller and close-on-exec.
type sandboxRootView interface {
	// Root is the spelling every path the view takes starts with.
	Root() string
	// WalkDir walks start, which is Root or a path under it.
	WalkDir(start string, fn fs.WalkDirFunc) error
	Lstat(p string) (fs.FileInfo, error)
	ReadDir(p string) ([]fs.DirEntry, error)
	// LookupID identifies p without following its final symbolic link.
	LookupID(p string) (gitEntryID, error)
	// OpenHEAD opens p read-only, nonblocking and without following a final
	// symbolic link.
	OpenHEAD(p string) (*os.File, error)
	// OpenDir opens directory p for search without following a final
	// symbolic link.
	OpenDir(p string) (int, error)
	// AdminRoot reports whether the root's own name, base, makes the
	// workspace a Git directory.
	AdminRoot(base string) (bool, error)
	// ObjectSearch applies Git's search test to the object directory
	// override p (GIT_OBJECT_DIRECTORY), undoing access's temporary grants.
	ObjectSearch(p string, access *ownerAccess) (bool, error)
	// FD is the descriptor-relative operations of this view.
	FD() *gitFDOps
}

// gitFDOps are the descriptor-relative operations a view's walks use, so a
// view can trace or confine them.
type gitFDOps struct {
	openat     func(int, string, int, uint32) (int, error)
	fstatat    func(int, string, *unix.Stat_t, int) error
	fstat      func(int, *unix.Stat_t) error
	readlinkat func(int, string, []byte) (int, error)
	accessat   func(int, string, uint32, int) error
	list       func(*os.File, func(string, uint8)) error
	read       func(*os.File, int64) ([]byte, error) // at most n bytes
	rename     func(int, string, int, string) error
	dup        func(int) (int, error)
	closeFD    func(int) error
	closeFile  func(*os.File) error        // a content file the walks took from the view
	pathconf   func(int, int) (int, error) // a volume's answer for a descriptor (fpathconf)
	refused    func(string, error)         // an operation the view refused; the path view refuses none
}

// pathFDOps are the plain system calls, with the walks' own exclusive rename
// and a close-on-exec duplicate.
var pathFDOps = gitFDOps{
	openat:     unix.Openat,
	fstatat:    unix.Fstatat,
	fstat:      unix.Fstat,
	readlinkat: unix.Readlinkat,
	accessat:   unix.Faccessat,
	list:       sysDir.read,
	read:       func(f *os.File, n int64) ([]byte, error) { return io.ReadAll(io.LimitReader(f, n)) },
	rename:     promoteRename, // never replaces the destination
	dup:        func(fd int) (int, error) { return unix.FcntlInt(uintptr(fd), unix.F_DUPFD_CLOEXEC, 0) },
	closeFD:    unix.Close,
	closeFile:  (*os.File).Close,
	pathconf:   fdPathconf,
	refused:    func(string, error) {},
}

// pathRootView reads by pathname. Its pointer is the view's identity.
type pathRootView struct {
	root string
	walk func(string, fs.WalkDirFunc) error
	fd   gitFDOps
}

// newPathRootView is the view that reads root by pathname, walking with walk.
func newPathRootView(root string, walk func(string, fs.WalkDirFunc) error) sandboxRootView {
	return &pathRootView{root: root, walk: walk, fd: pathFDOps}
}

func (v *pathRootView) Root() string                                  { return v.root }
func (v *pathRootView) WalkDir(start string, fn fs.WalkDirFunc) error { return v.walk(start, fn) }
func (v *pathRootView) Lstat(p string) (fs.FileInfo, error)           { return os.Lstat(p) }
func (v *pathRootView) ReadDir(p string) ([]fs.DirEntry, error)       { return os.ReadDir(p) }
func (v *pathRootView) FD() *gitFDOps                                 { return &v.fd }

// LookupID stats the full path, which needs no descriptor, and reads a
// symbolic link's target without following it.
func (v *pathRootView) LookupID(p string) (gitEntryID, error) {
	var st unix.Stat_t
	if err := unix.Fstatat(unix.AT_FDCWD, p, &st, unix.AT_SYMLINK_NOFOLLOW); err != nil {
		return gitEntryID{}, err
	}
	id := gitEntryID{Dev: uint64(st.Dev), Ino: uint64(st.Ino), Mode: statType(uint32(st.Mode))}
	if id.Mode == fs.ModeSymlink {
		target, err := gitReadlink(p)
		if err != nil {
			return gitEntryID{}, err
		}
		id.Target = target
	}
	return id, nil
}

func (v *pathRootView) OpenHEAD(p string) (*os.File, error) {
	return openGitHEAD(p, os.O_RDONLY|syscall.O_NONBLOCK|syscall.O_NOFOLLOW, 0)
}

func (v *pathRootView) OpenDir(p string) (int, error) {
	return unix.Open(p, workspaceSearchFlags|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
}

// AdminRoot recognizes only the exact name .git.
func (v *pathRootView) AdminRoot(base string) (bool, error) { return base == ".git", nil }

// gitReadlink and openGitHEAD allow tests to inject the path view's lookup
// and read failures.
var gitReadlink = os.Readlink
var openGitHEAD = os.OpenFile

// ObjectSearch uses Git's access(2) test on the host-supplied override. Only
// a walk that temporarily granted owner access also needs to check the
// original search permission on each component. Keep raw prefixes: in
// a/b/../c, Git still has to search b. A symlink could hide a temporarily
// opened ancestor and leaves the result uncertain in that case.
func (v *pathRootView) ObjectSearch(p string, access *ownerAccess) (bool, error) {
	if err := unix.Access(p, unix.X_OK); err != nil {
		if errors.Is(err, unix.EACCES) || errors.Is(err, unix.ENOENT) || errors.Is(err, unix.ENOTDIR) {
			return false, nil
		}
		return false, err
	}
	if !access.hasTemporaryGrants() {
		return true, nil
	}
	for prefix := strings.TrimRight(p, "/"); prefix != ""; {
		var st unix.Stat_t
		if err := unix.Fstatat(unix.AT_FDCWD, prefix, &st, unix.AT_SYMLINK_NOFOLLOW); err != nil {
			return false, err
		}
		if st.Mode&unix.S_IFMT == unix.S_IFLNK {
			return false, errors.New("the configured Git object directory crosses a symbolic link during a temporary permission grant")
		}
		if mode, changed := access.originalOwnerMode(&st); changed && mode&0o100 == 0 {
			return false, nil
		}
		prefix = strings.TrimRight(prefix[:strings.LastIndexByte(prefix, '/')], "/")
	}
	return true, nil
}
