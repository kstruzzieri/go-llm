//go:build darwin

package tools

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

// pinnedView pins root and returns its pinned view; the pin closes at cleanup.
func pinnedView(t *testing.T, root string) (*pinRootView, *os.File) {
	t.Helper()
	pin, err := pinWorkspace(root)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = pin.Close() })
	return newPinRootView(pin, root).(*pinRootView), pin
}

// pinOpen is one openat a traced view made.
type pinOpen struct {
	name string
	err  error
}

// pinTrace records a pinned view's opens, lookups by name and content reads.
type pinTrace struct {
	opens []pinOpen
	stats map[string]int // fstatat calls by name
	reads int
}

// tracePinView records v's openat, fstatat and read calls from now on.
func tracePinView(v *pinRootView) *pinTrace {
	tr := &pinTrace{stats: make(map[string]int)}
	openat, fstatat, read := v.fd.openat, v.fd.fstatat, v.fd.read
	v.fd.openat = func(dir int, name string, flags int, mode uint32) (int, error) {
		fd, err := openat(dir, name, flags, mode)
		tr.opens = append(tr.opens, pinOpen{name, err})
		return fd, err
	}
	v.fd.fstatat = func(dir int, name string, st *unix.Stat_t, flags int) error {
		tr.stats[name]++
		return fstatat(dir, name, st, flags)
	}
	v.fd.read = func(f *os.File, n int64) ([]byte, error) {
		tr.reads++
		return read(f, n)
	}
	return tr
}

// workspaceUnder makes a workspace ws inside a fresh temp directory, so a
// test can rename it or put a sibling beside it.
func workspaceUnder(t *testing.T) (parent, root string) {
	t.Helper()
	parent = canonGitTempDir(t)
	root = filepath.Join(parent, "ws")
	if err := os.Mkdir(root, 0o700); err != nil {
		t.Fatal(err)
	}
	return parent, root
}

// statIno is p's inode, without following a final symbolic link.
func statIno(t *testing.T, p string) uint64 {
	t.Helper()
	var st unix.Stat_t
	if err := unix.Lstat(p, &st); err != nil {
		t.Fatal(err)
	}
	return st.Ino
}

// sysOf is fi's *syscall.Stat_t; it fails t when fi carries none.
func sysOf(t *testing.T, fi fs.FileInfo) *syscall.Stat_t {
	t.Helper()
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		t.Fatalf("%s: Sys() is %T, want *syscall.Stat_t", fi.Name(), fi.Sys())
	}
	return st
}

// noFDLeak fails t when fn leaves more descriptors open than it found.
func noFDLeak(t *testing.T, fn func()) {
	t.Helper()
	before := openFDCount(t)
	fn()
	if after := openFDCount(t); after != before {
		t.Errorf("%d descriptors open after, %d before", after, before)
	}
}

// relOf is p's slash path under root.
func relOf(root, p string) string {
	rel, err := filepath.Rel(root, p)
	if err != nil {
		return p
	}
	return filepath.ToSlash(rel)
}

// entryNames is the names of entries, in order.
func entryNames(entries []fs.DirEntry) []string {
	var names []string
	for _, e := range entries {
		names = append(names, e.Name())
	}
	return names
}

// direntName is a raw record's name.
func direntName(e *unix.Dirent) string {
	b := make([]byte, e.Namlen)
	for i := range b {
		b[i] = byte(e.Name[i])
	}
	return string(b)
}

// makeLongTree creates comps under root one component at a time, since the
// joined path is too long for one call, and the named files in the deepest,
// returning each file's inode. Cleanup removes them the same way.
func makeLongTree(t *testing.T, root string, comps, names []string) map[string]uint64 {
	t.Helper()
	const flags = unix.O_RDONLY | unix.O_DIRECTORY | unix.O_NOFOLLOW | unix.O_CLOEXEC
	t.Cleanup(func() {
		fd, err := unix.Open(root, flags, 0)
		if err != nil {
			return
		}
		fds := []int{fd}
		for _, c := range comps {
			next, err := unix.Openat(fds[len(fds)-1], c, flags, 0)
			if err != nil {
				break
			}
			fds = append(fds, next)
		}
		for _, n := range names {
			_ = unix.Unlinkat(fds[len(fds)-1], n, 0)
		}
		for i := len(fds) - 1; i > 0; i-- {
			if err := unix.Unlinkat(fds[i-1], comps[i-1], unix.AT_REMOVEDIR); err != nil {
				t.Errorf("remove component %d: %v", i-1, err)
			}
		}
		for _, fd := range fds {
			_ = unix.Close(fd)
		}
	})
	dir, err := unix.Open(root, flags, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = unix.Close(dir) }()
	for _, c := range comps {
		if err := unix.Mkdirat(dir, c, 0o700); err != nil {
			t.Fatal(err)
		}
		next, err := unix.Openat(dir, c, flags, 0)
		if err != nil {
			t.Fatal(err)
		}
		_ = unix.Close(dir)
		dir = next
	}
	inos := make(map[string]uint64)
	for _, n := range names {
		fd, err := unix.Openat(dir, n, unix.O_WRONLY|unix.O_CREAT|unix.O_EXCL|unix.O_CLOEXEC, 0o600)
		if err != nil {
			t.Fatal(err)
		}
		var st unix.Stat_t
		err = unix.Fstat(fd, &st)
		_ = unix.Close(fd)
		if err != nil {
			t.Fatal(err)
		}
		inos[n] = st.Ino
	}
	return inos
}

// reserveFD opens another directory at descriptor number n, which must be
// free, so a lookup by that number reaches the wrong object. Cleanup closes
// it.
func reserveFD(t *testing.T, n int) {
	t.Helper()
	got, err := unix.Open(t.TempDir(), unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		t.Fatal(err)
	}
	if got != n { // the open took a lower number: move the decoy up to n
		decoy := got
		got, err = unix.FcntlInt(uintptr(decoy), unix.F_DUPFD_CLOEXEC, n)
		_ = unix.Close(decoy)
		if err != nil {
			t.Fatal(err)
		}
	}
	t.Cleanup(func() { _ = unix.Close(got) })
	if got != n {
		t.Fatalf("descriptor %d is still in use (the decoy got %d)", n, got)
	}
}

// TestPinViewPinCloseDuringDuplicate checks that the view duplicates the pin
// while it holds the pin's file: a close that overlaps the duplicate, with
// any freed number taken at once by another directory, still yields the
// pinned directory, and the next lookup reports the pin closed.
func TestPinViewPinCloseDuringDuplicate(t *testing.T) {
	_, root := workspaceUnder(t)
	decoyDir := t.TempDir()
	v, pin := pinnedView(t, root)
	dup, decoys := v.fd.dup, []int{}
	t.Cleanup(func() {
		for _, fd := range decoys {
			_ = unix.Close(fd)
		}
	})
	v.fd.dup = func(fd int) (int, error) {
		if len(decoys) == 0 {
			if err := pin.Close(); err != nil {
				t.Error(err)
			}
			decoy, err := unix.Open(decoyDir, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
			if err != nil {
				t.Error(err) // not Fatal: this runs on the lookup's goroutine
				return -1, err
			}
			// Hold the lowest free number from fd: fd itself if the close freed
			// it (the open may already have taken it).
			taken := decoy
			if decoy != fd {
				taken, err = unix.FcntlInt(uintptr(decoy), unix.F_DUPFD_CLOEXEC, fd)
				_ = unix.Close(decoy)
				if err != nil {
					t.Error(err)
					return -1, err
				}
			}
			decoys = append(decoys, taken)
		}
		return dup(fd)
	}
	done := make(chan struct{})
	var fi fs.FileInfo
	var err error
	go func() {
		defer close(done)
		fi, err = v.Lstat(root)
	}()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("closing the pin during its duplicate blocked")
	}
	if err != nil {
		t.Fatal(err)
	}
	if ino, want := sysOf(t, fi).Ino, statIno(t, root); ino != want {
		t.Errorf("duplicate during the close reached inode %d, want the pinned %d", ino, want)
	}
	if _, err := v.Lstat(root); !errors.Is(err, os.ErrClosed) {
		t.Errorf("lookup after the close: %v, want %v", err, os.ErrClosed)
	}
}

// TestPinViewLongParent checks a parent path too long for one lookup: the
// joined open fails, the view retries one component at a time, and its walk,
// lstat and listings reach the deepest entries. A listed entry's lazy Info
// resolves from the pin, so descriptor churn cannot redirect it; once the pin
// is closed, even with its number reused, an uncached Info fails and a cached
// one keeps its result.
func TestPinViewLongParent(t *testing.T) {
	root := canonGitTempDir(t)
	var comps []string
	for len(strings.Join(comps, "/")) <= 1100 {
		comps = append(comps, fmt.Sprintf("dir é with spaces %02d %s", len(comps), strings.Repeat("x", 40)))
	}
	if n := len(strings.Join(comps, "/")); n <= unix.PathMax {
		t.Fatalf("relative parent is %d bytes, want more than %d", n, unix.PathMax)
	}
	inos := makeLongTree(t, root, comps, []string{"b", "a", "c é"})
	parent := filepath.Join(append([]string{root}, comps...)...)
	v, pin := pinnedView(t, root)
	tr := tracePinView(v)

	fi, err := v.Lstat(filepath.Join(parent, "a"))
	if err != nil {
		t.Fatal(err)
	}
	if ino := sysOf(t, fi).Ino; ino != inos["a"] {
		t.Errorf("deepest file inode %d, want %d", ino, inos["a"])
	}
	var joined, single int
	for _, o := range tr.opens {
		switch {
		case strings.Contains(o.name, "/"):
			joined++
			if !errors.Is(o.err, unix.ENAMETOOLONG) {
				t.Errorf("joined open of %d bytes: %v, want ENAMETOOLONG", len(o.name), o.err)
			}
		case o.err == nil:
			single++
		}
	}
	if joined != 1 || single != len(comps) {
		t.Errorf("%d joined and %d component opens, want 1 and %d", joined, single, len(comps))
	}

	var visits []string
	err = v.WalkDir(root, func(p string, _ fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		visits = append(visits, p)
		return nil
	})
	want := []string{root}
	for i := range comps {
		want = append(want, filepath.Join(append([]string{root}, comps[:i+1]...)...))
	}
	for _, n := range []string{"a", "b", "c é"} {
		want = append(want, filepath.Join(parent, n))
	}
	if err != nil || !slices.Equal(visits, want) {
		t.Fatalf("walk: %v; %d visits, want %d", err, len(visits), len(want))
	}

	first, err := v.ReadDir(parent)
	if err != nil {
		t.Fatal(err)
	}
	second, err := v.ReadDir(parent)
	if err != nil {
		t.Fatal(err)
	}
	if a, b := entryNames(first), entryNames(second); !slices.Equal(a, []string{"a", "b", "c é"}) || !slices.Equal(b, a) {
		t.Fatalf("listings %q and %q, want both sorted and equal", a, b)
	}
	for range 64 {
		f, err := os.Open(root)
		if err != nil {
			t.Fatal(err)
		}
		_ = f.Close()
	}
	for _, e := range second {
		fi, err := e.Info()
		if err != nil {
			t.Fatalf("Info %q: %v", e.Name(), err)
		}
		if ino := sysOf(t, fi).Ino; ino != inos[e.Name()] {
			t.Errorf("Info %q inode %d, want %d", e.Name(), ino, inos[e.Name()])
		}
	}

	cached, err := first[0].Info()
	if err != nil {
		t.Fatal(err)
	}
	old := int(pin.Fd())
	if err := pin.Close(); err != nil {
		t.Fatal(err)
	}
	reserveFD(t, old)
	if _, err := first[1].Info(); !errors.Is(err, os.ErrClosed) {
		t.Errorf("uncached Info after the pin closed: %v, want %v", err, os.ErrClosed)
	}
	if again, err := first[0].Info(); err != nil || again != cached {
		t.Errorf("cached Info after the pin closed: %v, %v; want the first result", again, err)
	}
}

// pinWalkRecord is one walk callback, its error reduced to the errno.
type pinWalkRecord struct {
	rel   string
	entry bool
	typ   fs.FileMode
	err   string
}

// recordWalk walks root with walk, recording each callback; stop decides
// what a visit without error returns.
func recordWalk(root string, walk func(string, fs.WalkDirFunc) error, stop func(rel string) error) ([]pinWalkRecord, error) {
	var recs []pinWalkRecord
	err := walk(root, func(p string, d fs.DirEntry, err error) error {
		r := pinWalkRecord{rel: relOf(root, p), entry: d != nil}
		if d != nil {
			r.typ = d.Type()
		}
		var errno syscall.Errno
		if errors.As(err, &errno) {
			r.err = errno.Error()
		} else if err != nil {
			r.err = err.Error()
		}
		recs = append(recs, r)
		if err != nil {
			return nil
		}
		return stop(r.rel)
	})
	return recs, err
}

// unsetObjectDirectory keeps an inherited GIT_OBJECT_DIRECTORY from deciding
// a layout.
func unsetObjectDirectory(t *testing.T) {
	t.Helper()
	t.Setenv("GIT_OBJECT_DIRECTORY", "")
	if err := os.Unsetenv("GIT_OBJECT_DIRECTORY"); err != nil {
		t.Fatal(err)
	}
}

// TestPinViewWalk checks the pinned walk against filepath.WalkDir: visits,
// an unlistable directory's second callback, SkipDir and SkipAll, and an
// early return; a listing that fails part way, which drops the whole batch;
// a HEAD found by name in an unlistable directory; and entries whose type the
// listing leaves unknown, with no stat of an ordinary file after execution.
func TestPinViewWalk(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root ignores directory permissions")
	}
	none := func(string) error { return nil }

	t.Run("matches filepath.WalkDir", func(t *testing.T) {
		_, root := workspaceUnder(t)
		runIn(t, root, "mkdir -p a/y locked skip && : > a/x && : > a/y/z && : > b && : > locked/f && : > skip/s && "+
			"ln -s a link && chmod 111 locked")
		restoreModes(t, root)
		v, _ := pinnedView(t, root)
		for _, c := range []struct {
			name string
			stop func(string) error
		}{
			{"all", none},
			{"SkipDir on a directory", func(rel string) error {
				if rel == "skip" {
					return fs.SkipDir
				}
				return nil
			}},
			{"SkipDir on a file", func(rel string) error {
				if rel == "a/x" {
					return fs.SkipDir
				}
				return nil
			}},
			{"SkipAll", func(rel string) error {
				if rel == "a/y/z" {
					return fs.SkipAll
				}
				return nil
			}},
			{"early return", func(rel string) error {
				if rel == "a/y" {
					return context.Canceled
				}
				return nil
			}},
		} {
			want, wantErr := recordWalk(root, filepath.WalkDir, c.stop)
			var got []pinWalkRecord
			var err error
			noFDLeak(t, func() { got, err = recordWalk(root, v.WalkDir, c.stop) })
			if !reflect.DeepEqual(got, want) || !errors.Is(err, wantErr) {
				t.Errorf("%s:\n got %v, %v\nwant %v, %v", c.name, got, err, want, wantErr)
			}
		}
		got, _ := recordWalk(root, v.WalkDir, none)
		if denied := (pinWalkRecord{"locked", true, fs.ModeDir, unix.EACCES.Error()}); !slices.Contains(got, denied) {
			t.Errorf("walk %v, want the denial %v", got, denied)
		}
	})

	t.Run("partial read", func(t *testing.T) {
		_, root := workspaceUnder(t)
		runIn(t, root, "mkdir a b && : > a/1 && : > a/2 && : > a/3 && : > b/f")
		v, pin := pinnedView(t, root)
		failIno := statIno(t, filepath.Join(root, "a"))
		listed := make(map[uintptr]int) // entries read from each listing of a
		fdopendir, readdir := v.dir.fdopendir, v.dir.readdir
		v.dir.fdopendir = func(fd int) (uintptr, error) {
			d, err := fdopendir(fd)
			var st unix.Stat_t
			if err == nil && unix.Fstat(fd, &st) == nil && st.Ino == failIno {
				listed[d] = 0
			} else {
				delete(listed, d) // a closed listing's handle address can come back
			}
			return d, err
		}
		v.dir.readdir = func(dir uintptr, entry *unix.Dirent, result **unix.Dirent) syscall.Errno {
			n, failing := listed[dir]
			if failing && n == 1 {
				return unix.EIO // after one entry was emitted
			}
			e := readdir(dir, entry, result)
			if failing && e == 0 && *result != nil && !strings.HasPrefix(direntName(entry), ".") {
				listed[dir] = n + 1
			}
			return e
		}
		var got []pinWalkRecord
		noFDLeak(t, func() { got, _ = recordWalk(root, v.WalkDir, none) })
		want := []pinWalkRecord{{".", true, fs.ModeDir, ""}, {"a", true, fs.ModeDir, ""},
			{"a", true, fs.ModeDir, unix.EIO.Error()}, {"b", true, fs.ModeDir, ""}, {"b/f", true, 0, ""}}
		if !reflect.DeepEqual(got, want) {
			t.Errorf("walk\n got %v\nwant %v", got, want)
		}
		after := inspectSandboxWorkspaceAfterPinned(context.Background(), v, pin, testScreen())
		a := filepath.Join(root, "a")
		if !slices.Equal(after.unlisted, []string{a}) || after.unlistedWhy[a] != unix.EIO.Error() {
			t.Errorf("unlisted %q (why %q), want only a (%q)", after.unlisted, after.unlistedWhy, unix.EIO.Error())
		}
	})

	t.Run("canceled after-walk", func(t *testing.T) {
		_, root := workspaceUnder(t)
		runIn(t, root, "mkdir a && : > a/x")
		v, pin := pinnedView(t, root)
		tr := tracePinView(v)
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		var after sandboxGitLayout
		noFDLeak(t, func() { after = inspectSandboxWorkspaceAfterPinned(ctx, v, pin, testScreen()) })
		if len(tr.opens) != 0 || len(after.unlisted) != 0 {
			t.Errorf("canceled after-walk opened %v and unlisted %q, want nothing", tr.opens, after.unlisted)
		}
	})

	t.Run("named HEAD in an unlistable directory", func(t *testing.T) {
		unsetObjectDirectory(t)
		_, root := workspaceUnder(t)
		runIn(t, root, "mkdir -p locked/objects locked/refs && "+validHEADBody+" > locked/HEAD && chmod 111 locked")
		restoreModes(t, root)
		v, pin := pinnedView(t, root)
		got := layoutObservations(inspectSandboxWorkspaceAfterPinned(context.Background(), v, pin, testScreen()))
		want := layoutObservations(inspectSandboxWorkspaceAfterPinned(context.Background(), newPathRootView(root, filepath.WalkDir), pin, testScreen()))
		if !reflect.DeepEqual(got, want) {
			t.Errorf("pinned after-walk\n got %+v\nwant %+v", got, want)
		}
		if head := filepath.Join(root, "locked", "HEAD"); !slices.Contains(got.layoutHEADs, head) {
			t.Errorf("layout HEADs %q, want %s", got.layoutHEADs, head)
		}
	})

	t.Run("unknown types and ordinary files", func(t *testing.T) {
		unsetObjectDirectory(t)
		_, root := workspaceUnder(t)
		runIn(t, root, "mkdir -p unkdir/objects unkdir/refs many && "+validHEADBody+" > unkdir/HEAD && : > unkfile && "+
			"cd many && for i in $(seq -w 0 999); do : > f$i; done")
		v, pin := pinnedView(t, root)
		readdir, force := v.dir.readdir, false
		v.dir.readdir = func(dir uintptr, entry *unix.Dirent, result **unix.Dirent) syscall.Errno {
			e := readdir(dir, entry, result)
			if e == 0 && *result != nil {
				// The control reports both types itself, whatever the volume does.
				switch name := direntName(entry); {
				case force && (name == "unkdir" || name == "unkfile"):
					entry.Type = unix.DT_UNKNOWN
				case name == "unkdir":
					entry.Type = unix.DT_DIR
				case name == "unkfile":
					entry.Type = unix.DT_REG
				}
			}
			return e
		}
		tr := tracePinView(v)
		walkTypes := func() map[string]fs.FileMode {
			types := make(map[string]fs.FileMode)
			err := v.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
				if err != nil {
					return err
				}
				types[relOf(root, p)] = d.Type()
				return nil
			})
			if err != nil {
				t.Fatal(err)
			}
			return types
		}
		walkTypes() // the same walk with every type reported, for its own lookups by name
		control := tr.stats
		tr.stats, force = make(map[string]int), true
		types := walkTypes()
		if typ, ok := types["unkdir"]; !ok || typ != fs.ModeDir {
			t.Errorf("unkdir type %v (visited %v), want a directory", typ, ok)
		}
		if typ, ok := types["unkfile"]; !ok || typ != 0 {
			t.Errorf("unkfile type %v (visited %v), want a regular file", typ, ok)
		}
		if _, ok := types["unkdir/HEAD"]; !ok {
			t.Errorf("the walk did not descend into unkdir")
		}
		if d, f := tr.stats["unkdir"]-control["unkdir"], tr.stats["unkfile"]-control["unkfile"]; d != 1 || f != 1 {
			t.Errorf("unknown entries took %d and %d more stats, want one each", d, f)
		}

		tr.stats = make(map[string]int)
		spy := &pinWalkSpy{pinRootView: v}
		after := inspectSandboxWorkspaceAfterPinned(context.Background(), spy, pin, testScreen())
		if tr.stats["unkdir"] == 0 || tr.stats["unkfile"] == 0 || tr.stats["HEAD"] == 0 {
			t.Errorf("after-walk stats %v, want unkdir, unkfile and HEAD", tr.stats)
		}
		var visited []string
		for _, p := range spy.visits {
			if rel := relOf(root, p); strings.HasPrefix(rel, "many/") {
				visited = append(visited, rel)
			}
		}
		var want []string
		for i := range 1000 {
			want = append(want, fmt.Sprintf("many/f%03d", i))
		}
		if !slices.Equal(visited, want) {
			t.Errorf("after-walk visited %d ordinary files, want all %d", len(visited), len(want))
		}
		ordinary := 0
		for name, n := range tr.stats {
			if len(name) == 4 && name[0] == 'f' {
				ordinary += n
			}
		}
		if ordinary != 0 {
			t.Errorf("after-walk stat'd ordinary files %d times, want none", ordinary)
		}
		if head := filepath.Join(root, "unkdir", "HEAD"); !slices.Contains(after.layoutHEADs, head) {
			t.Errorf("layout HEADs %q, want %s", after.layoutHEADs, head)
		}
	})

	t.Run("whiteouts", func(t *testing.T) {
		_, root := workspaceUnder(t)
		runIn(t, root, ": > wh && : > gone && : > plain")
		v, _ := pinnedView(t, root)
		readdir := v.dir.readdir
		v.dir.readdir = func(dir uintptr, entry *unix.Dirent, result **unix.Dirent) syscall.Errno {
			e := readdir(dir, entry, result)
			if e == 0 && *result != nil {
				if name := direntName(entry); name == "wh" || name == "gone" {
					entry.Type = unix.DT_WHT
				}
			}
			return e
		}
		fstatat := v.fd.fstatat
		v.fd.fstatat = func(dir int, name string, st *unix.Stat_t, flags int) error {
			switch name {
			case "wh": // what a union mount's whiteout stats as
				*st = unix.Stat_t{Mode: unix.S_IFWHT, Ino: 42, Nlink: 1}
				return nil
			case "gone":
				return unix.ENOENT
			}
			return fstatat(dir, name, st, flags)
		}
		entries, err := v.ReadDir(root)
		if err != nil {
			t.Fatal(err)
		}
		got := make(map[string]fs.FileMode)
		for _, e := range entries {
			got[e.Name()] = e.Type()
		}
		if want := map[string]fs.FileMode{"plain": 0, "wh": fs.ModeDevice}; !reflect.DeepEqual(got, want) {
			t.Errorf("listing types %v, want %v (os.Lstat types a whiteout as a device)", got, want)
		}
		wh := filepath.Join(root, "wh")
		if fi, err := v.Lstat(wh); err != nil || fi.Mode().Type() != fs.ModeDevice {
			t.Errorf("Lstat(wh) = %v, %v; want a device", fi, err)
		}
		if id, err := v.LookupID(wh); err != nil || id.Mode != fs.ModeDevice {
			t.Errorf("LookupID(wh) = %+v, %v; want a device", id, err)
		}
	})

	t.Run("malformed record", func(t *testing.T) {
		_, root := workspaceUnder(t)
		runIn(t, root, ": > aa && : > ab")
		v, _ := pinnedView(t, root)
		readdir := v.dir.readdir
		v.dir.readdir = func(dir uintptr, entry *unix.Dirent, result **unix.Dirent) syscall.Errno {
			e := readdir(dir, entry, result)
			if e == 0 && *result != nil && direntName(entry) == "ab" {
				entry.Name[1] = '/' // "a/", a name no listing can hold
				entry.Type = unix.DT_UNKNOWN
			}
			return e
		}
		tr := tracePinView(v)
		entries, err := v.ReadDir(root)
		if !errors.Is(err, errBadDirent) || len(entries) != 0 {
			t.Errorf("listing = %q, %v; want no entries and %v", entryNames(entries), err, errBadDirent)
		}
		if n := tr.stats["a/"]; n != 0 {
			t.Errorf("looked up the malformed name %d times, want none", n)
		}
	})
}

// pinWalkSpy records every path a pinned view's walks visit.
type pinWalkSpy struct {
	*pinRootView
	visits []string
}

func (s *pinWalkSpy) WalkDir(start string, fn fs.WalkDirFunc) error {
	return s.pinRootView.WalkDir(start, func(p string, d fs.DirEntry, err error) error {
		if err == nil {
			s.visits = append(s.visits, p)
		}
		return fn(p, d, err)
	})
}

// pinLstatSpy checks every Lstat result's link metadata against the file
// system, and counts the calls by path.
type pinLstatSpy struct {
	sandboxRootView
	t     *testing.T
	calls map[string]int
}

func (s *pinLstatSpy) Lstat(p string) (fs.FileInfo, error) {
	fi, err := s.sandboxRootView.Lstat(p)
	s.calls[p]++
	if err != nil {
		return fi, err
	}
	var want unix.Stat_t
	if err := unix.Lstat(p, &want); err != nil {
		s.t.Errorf("lstat %s: %v", p, err)
		return fi, err
	}
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok || st.Dev != want.Dev || st.Ino != want.Ino || st.Nlink != want.Nlink {
		s.t.Errorf("Lstat(%s) metadata %+v, want device %d, inode %d, %d links", p, fi.Sys(), want.Dev, want.Ino, want.Nlink)
	}
	return fi, err
}

// TestPinViewAdmission runs the before-walk's hard-link admission through the
// pinned view: two links inside the workspace pass, one inside with one
// outside refuses, and every lstat, at each visit and at the shortfall
// recheck, carries the device, inode and link count.
func TestPinViewAdmission(t *testing.T) {
	t.Run("internal links", func(t *testing.T) {
		_, root := workspaceUnder(t)
		runIn(t, root, "mkdir a b && echo x > a/x && ln a/x b/x")
		v, _ := pinnedView(t, root)
		spy := &pinLstatSpy{sandboxRootView: v, t: t, calls: make(map[string]int)}
		if _, err := inspectSandboxWorkspaceNamed(context.Background(), spy, root); err != nil {
			t.Fatal(err)
		}
		if a, b := spy.calls[filepath.Join(root, "a/x")], spy.calls[filepath.Join(root, "b/x")]; a != 1 || b != 1 {
			t.Errorf("links stat'd %d and %d times, want once each", a, b)
		}
	})

	t.Run("outside link", func(t *testing.T) {
		_, root := workspaceUnder(t)
		runIn(t, root, "mkdir a && echo x > a/x && ln a/x ../outside")
		v, _ := pinnedView(t, root)
		spy := &pinLstatSpy{sandboxRootView: v, t: t, calls: make(map[string]int)}
		_, err := inspectSandboxWorkspaceNamed(context.Background(), spy, root)
		var short *sandboxLinkShortfall
		if !errors.As(err, &short) || short.first != "a/x" || short.seen != 1 || short.total != 2 {
			t.Fatalf("err = %v, want a shortfall of 1 of 2 links at a/x", err)
		}
		// Two passes, each a visit and the shortfall recheck.
		if n := spy.calls[filepath.Join(root, "a/x")]; n != 4 {
			t.Errorf("a/x stat'd %d times, want 4", n)
		}
	})
}

// TestPinViewIdentity checks that the view reads the pinned directory, not
// whatever its name holds later; refuses a symbolic link on the way and any
// path outside the root; neither blocks on nor reads a HEAD replaced by a
// FIFO; and fails a listing whose directory moved while it was read.
func TestPinViewIdentity(t *testing.T) {
	t.Run("rebound root", func(t *testing.T) {
		parent, root := workspaceUnder(t)
		runIn(t, root, "echo old > orig")
		v, _ := pinnedView(t, root)
		moved := filepath.Join(parent, "moved")
		if err := os.Rename(root, moved); err != nil {
			t.Fatal(err)
		}
		runIn(t, parent, "mkdir ws && echo new > ws/new")
		entries, err := v.ReadDir(root)
		if err != nil || !slices.Equal(entryNames(entries), []string{"orig"}) {
			t.Fatalf("listing %q, %v; want the pinned directory's orig", entryNames(entries), err)
		}
		fi, err := v.Lstat(filepath.Join(root, "orig"))
		if err != nil {
			t.Fatal(err)
		}
		if ino, want := sysOf(t, fi).Ino, statIno(t, filepath.Join(moved, "orig")); ino != want {
			t.Errorf("orig inode %d, want the pinned one %d", ino, want)
		}
		if _, err := v.Lstat(filepath.Join(root, "new")); !errors.Is(err, fs.ErrNotExist) {
			t.Errorf("new: %v, want it absent from the pinned directory", err)
		}
	})

	t.Run("symbolic link and outside paths", func(t *testing.T) {
		parent, root := workspaceUnder(t)
		runIn(t, root, "mkdir -p real/sub && : > real/f && : > x && ln -s real link")
		runIn(t, parent, ": > sibling && : > wsx")
		var comps []string
		for len(strings.Join(comps, "/")) <= 1100 {
			comps = append(comps, fmt.Sprintf("long %02d %s", len(comps), strings.Repeat("y", 50)))
		}
		makeLongTree(t, filepath.Join(root, "real"), comps, []string{"leaf"})
		v, _ := pinnedView(t, root)
		long := func(dir string) string { return filepath.Join(append([]string{root, dir}, comps...)...) }
		// The real spelling reaches each directory, by joined descent and by
		// the long path's component fallback; the link's spelling reaches none.
		for _, p := range []string{filepath.Join(root, "real", "sub"), long("real")} {
			fd, err := v.OpenDir(p)
			if err != nil {
				t.Fatalf("OpenDir(%d-byte real spelling): %v", len(p), err)
			}
			_ = unix.Close(fd)
		}
		// The joined descent refuses the link with ELOOP (O_NOFOLLOW_ANY). One
		// name at a time, Darwin reports O_NOFOLLOW|O_DIRECTORY on a link as
		// ENOTDIR; the link's target is a directory the real spelling reaches,
		// so either refusal means the link was not followed.
		refused := func(err error) bool { return errors.Is(err, unix.ELOOP) || errors.Is(err, unix.ENOTDIR) }
		if fd, err := v.OpenDir(filepath.Join(root, "link", "sub")); !errors.Is(err, unix.ELOOP) {
			if err == nil {
				_ = unix.Close(fd)
			}
			t.Errorf("OpenDir through the link, joined: %v, want ELOOP", err)
		}
		if fd, err := v.OpenDir(long("link")); !refused(err) {
			if err == nil {
				_ = unix.Close(fd)
			}
			t.Errorf("OpenDir through the link, one name at a time: %v, want a refusal", err)
		}
		if _, err := v.Lstat(filepath.Join(root, "link", "f")); !refused(err) {
			t.Errorf("Lstat through the link: %v, want a refusal", err)
		}
		if _, err := v.ReadDir(filepath.Join(root, "link")); err == nil {
			t.Errorf("listing the link succeeded")
		}

		// Paths not under the root are refused before any lookup.
		tr := tracePinView(v)
		for _, p := range []string{
			filepath.Join(parent, "sibling"),
			root + "/../sibling",
			root + "x",
			root + "//x",
			root + "/./x",
			root + "/x/",
			parent,
		} {
			_, lerr := v.Lstat(p)
			_, ierr := v.LookupID(p)
			fd, derr := v.OpenDir(p)
			if derr == nil {
				_ = unix.Close(fd)
			}
			_, rerr := v.ReadDir(p)
			_, herr := v.OpenHEAD(p)
			for op, err := range map[string]error{"Lstat": lerr, "LookupID": ierr, "OpenDir": derr, "ReadDir": rerr, "OpenHEAD": herr} {
				if !errors.Is(err, errPinOutside) {
					t.Errorf("%s(%s): %v, want %v", op, p, err, errPinOutside)
				}
			}
		}
		if len(tr.opens) != 0 || len(tr.stats) != 0 {
			t.Errorf("refused paths reached the file system: opens %v, stats %v", tr.opens, tr.stats)
		}
	})

	t.Run("substituted HEAD FIFO", func(t *testing.T) {
		_, root := workspaceUnder(t)
		p := filepath.Join(root, "HEAD")
		if err := unix.Mkfifo(p, 0o600); err != nil {
			t.Fatal(err)
		}
		v, _ := pinnedView(t, root)
		tr := tracePinView(v)
		var st unix.Stat_t
		if err := unix.Lstat(p, &st); err != nil {
			t.Fatal(err)
		}
		done := make(chan struct{})
		var ok bool
		var err error
		go func() {
			defer close(done)
			l := sandboxGitLayout{root: root, view: v}
			// The lookup saw a regular file; the name now holds a FIFO.
			ok, err = l.readGitHEAD(p, gitEntryID{Dev: uint64(st.Dev), Ino: st.Ino})
		}()
		select {
		case <-done:
		case <-time.After(10 * time.Second):
			t.Fatal("reading a HEAD replaced by a FIFO blocked")
		}
		if ok || err != nil || tr.reads != 0 {
			t.Errorf("readGitHEAD = %v, %v after %d reads; want false, nil after none", ok, err, tr.reads)
		}
	})

	t.Run("directory moved while listed", func(t *testing.T) {
		_, root := workspaceUnder(t)
		runIn(t, root, "mkdir d && : > d/a && : > d/b")
		v, _ := pinnedView(t, root)
		readdir, moved := v.dir.readdir, false
		v.dir.readdir = func(dir uintptr, entry *unix.Dirent, result **unix.Dirent) syscall.Errno {
			if !moved {
				moved = true
				runIn(t, root, "mv d d.old && mkdir d")
			}
			return readdir(dir, entry, result)
		}
		var err error
		noFDLeak(t, func() { _, err = v.ReadDir(filepath.Join(root, "d")) })
		if !errors.Is(err, errFileChanged) {
			t.Errorf("listing a moved directory: %v, want %v", err, errFileChanged)
		}
	})

	t.Run("HEAD whose directory moved while it was opened", func(t *testing.T) {
		_, root := workspaceUnder(t)
		runIn(t, root, "mkdir sub && "+validHEADBody+" > sub/HEAD")
		v, _ := pinnedView(t, root)
		openat := v.fd.openat
		v.fd.openat = func(dir int, name string, flags int, mode uint32) (int, error) {
			if name == "HEAD" {
				runIn(t, root, "mv sub sub.old && mkdir sub && "+validHEADBody+" > sub/HEAD")
			}
			return openat(dir, name, flags, mode)
		}
		var err error
		noFDLeak(t, func() {
			var f *os.File
			if f, err = v.OpenHEAD(filepath.Join(root, "sub", "HEAD")); err == nil {
				_ = f.Close()
			}
		})
		if !errors.Is(err, errFileChanged) {
			t.Errorf("OpenHEAD = %v, want %v", err, errFileChanged)
		}
	})

	t.Run("entry info after its directory was replaced", func(t *testing.T) {
		_, root := workspaceUnder(t)
		runIn(t, root, "mkdir d && : > d/a")
		v, _ := pinnedView(t, root)
		entries, err := v.ReadDir(filepath.Join(root, "d"))
		if err != nil || len(entries) != 1 {
			t.Fatalf("listing %q, %v", entryNames(entries), err)
		}
		runIn(t, root, "mv d d.new && mkdir d && : > d/a")
		if fi, err := entries[0].Info(); !errors.Is(err, errFileChanged) {
			t.Errorf("Info = %v, %v; want %v", fi, err, errFileChanged)
		}
		runIn(t, root, "rm -r d && mv d.new d") // the listed directory is back
		if fi, err := entries[0].Info(); !errors.Is(err, errFileChanged) {
			t.Errorf("Info after the directory came back = %v, %v; want the first error kept", fi, err)
		}
	})

	t.Run("content files close through the view", func(t *testing.T) {
		_, root := workspaceUnder(t)
		runIn(t, root, "mkdir g f && "+validHEADBody+" > g/HEAD && echo .. > g/commondir && mkfifo f/HEAD")
		v, _ := pinnedView(t, root)
		opened, closed := 0, 0
		openat, closeFile := v.fd.openat, v.fd.closeFile
		v.fd.openat = func(dir int, name string, flags int, mode uint32) (int, error) {
			fd, err := openat(dir, name, flags, mode)
			if err == nil && (name == "HEAD" || name == "commondir") {
				opened++
			}
			return fd, err
		}
		v.fd.closeFile = func(f *os.File) error {
			closed++
			return closeFile(f)
		}
		l := sandboxGitLayout{root: root, view: v}
		for _, rel := range []string{"g/HEAD", "f/HEAD"} { // a read, and an early return on a FIFO
			p := filepath.Join(root, rel)
			var st unix.Stat_t
			if err := unix.Lstat(p, &st); err != nil {
				t.Fatal(err)
			}
			_, _ = l.readGitHEAD(p, gitEntryID{Dev: uint64(st.Dev), Ino: st.Ino})
		}
		dir, err := v.OpenDir(filepath.Join(root, "g"))
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = unix.Close(dir) }()
		if target, _, err := l.readCommonDir(dir, "commondir"); err != nil || target != ".." {
			t.Errorf("commondir = %q, %v", target, err)
		}
		if opened != 3 || closed != 3 {
			t.Errorf("%d content files opened and %d closed through the view, want 3 and 3", opened, closed)
		}
	})
}
