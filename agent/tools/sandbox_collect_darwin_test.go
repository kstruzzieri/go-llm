//go:build darwin

package tools

import (
	"context"
	"errors"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"golang.org/x/sys/unix"
)

// failRootID is a pinned view whose identity lookup of the root fails with
// err; every other call is the pinned view's own.
type failRootID struct {
	*pinRootView
	root  string
	err   error
	calls int
}

// LookupID fails for the root and counts each such call.
func (v *failRootID) LookupID(p string) (gitEntryID, error) {
	if filepath.Clean(p) == v.root {
		v.calls++
		return gitEntryID{}, v.err
	}
	return v.pinRootView.LookupID(p)
}

// TestDarwinPinnedReadBoundary: on macOS the workspace walk Seatbelt runs
// before a spawn collects the post-run check's baseline (#885), and every
// phase of the check reads only through the pinned workspace: each primitive
// is recorded with the path its descriptor resolves to, and nothing resolves
// outside the workspace.
func TestDarwinPinnedReadBoundary(t *testing.T) {
	// containment: GITMETA-POSTRUN-HOLD-DARWIN
	t.Run("baseline-required", func(t *testing.T) {
		root := canonGitTempDir(t)
		writeGitFixture(t, root)
		l, err := inspectSandboxWorkspace(root)
		if err != nil {
			t.Fatal(err)
		}
		if l.baseline == nil {
			t.Fatal("normal admission collected no post-run baseline")
		}
		if l.baseline.mounted == nil || len(l.baseline.mounted) != 0 {
			t.Errorf("baseline mounted map %v, want non-nil and empty: Seatbelt excuses no replacement", l.baseline.mounted)
		}
		if _, pinned := l.baseline.view.(*pinRootView); !pinned {
			t.Errorf("baseline view %T, want the pinned view", l.baseline.view)
		}
	})
	t.Run("phases", func(t *testing.T) {
		root := canonGitTempDir(t)
		writeGitFixture(t, root)
		runIn(t, root, "mkdir link && ln -s ../nested/.git link/.git")
		r := &opRecorder{inside: root, phase: "baseline"}
		recordRootString(t, r)
		before, err := inspectSandboxWorkspace(root)
		if err != nil {
			t.Fatal(err)
		}
		// A file already at the first held name: the rename must not replace it.
		runIn(t, root, "mkdir g && echo 'gitdir: ../elsewhere' > g/.git && echo keep > g/.git.golem-held-r")
		pin, err := pinWorkspace(root)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = pin.Close() }()
		v := newPinRootView(pin, root).(*pinRootView)
		r.wrap(v)
		ctx := context.Background()
		r.phase = "after"
		after := inspectSandboxWorkspaceAfterPinned(ctx, v, pin, testScreen())
		r.phase = "compare"
		n := len(r.ops)
		items := compareGitMachinery(ctx, before, after, nil)
		if len(r.ops) != n {
			t.Errorf("the comparison issued %d calls", len(r.ops)-n)
		}
		r.phase = "admin"
		admin := sandboxGitLayout{root: root, view: v, afterWalk: true, collect: true, access: newOwnerAccess(pin), screen: testScreen()}
		if err := scanGitDir(ctx, filepath.Join(root, ".git"), &admin); err != nil {
			t.Fatal(err)
		}
		r.phase = "holder"
		after.pin = pin
		var notes []string
		reportGitHolds(ctx, after, items, "r", func(line string, _ bool) { notes = append(notes, line) })
		if got := heldRel(root, items); !slices.Equal(got, []string{"g/.git"}) {
			t.Fatalf("held %q, want the new gitfile", got)
		}
		if _, err := os.Lstat(filepath.Join(root, "g/.git")); err == nil {
			t.Errorf("the new gitfile is still in place: %q", notes)
		}
		for _, c := range []struct {
			phase, op, name string
			min, max        int
		}{
			{"baseline", "read:HEAD", "", 1, -1},
			{"baseline", "read:commondir", "", 1, -1},
			{"baseline", "readlinkat", ".git", 1, -1},
			{"baseline", "fstatat", "gitdir", 1, -1},
			{"baseline", "openat", "gitdir", 0, 0},
			{"baseline", "read:gitdir", "", 0, 0},
			{"baseline", "pathconf", "", 0, 0}, // an exact root name asks nothing
			{"after", "read:HEAD", "", 1, -1},
			{"after", "read:commondir", "", 1, -1},
			{"after", "readlinkat", ".git", 1, -1},
			{"after", "openat", "gitdir", 0, 0},
			{"after", "read:gitdir", "", 0, 0},
			{"after", "rename", "*", 0, 0},
			{"admin", "fstatat", "config", 1, -1},
			{"admin", "rename", "*", 0, 0},
			{"holder", "fstatat", ".git", 1, -1}, // the source recheck
			{"holder", "rename", ".git", 1, 2},   // one refused by the file at the first name
			{"baseline", "rename", "*", 0, 0},
		} {
			got, all := r.count(c.phase, c.op, c.name), r.attempts(c.phase, c.op, c.name)
			if got < c.min || c.max >= 0 && all > c.max {
				t.Errorf("%s: %d %s %q calls (%d attempted), want %d..%d", c.phase, got, c.op, c.name, all, c.min, c.max)
			}
		}
		// The holder rechecks the source, renames it without replacing what is
		// at the destination, then checks what it moved there.
		errText := func(err error) string {
			if err == nil {
				return "nil"
			}
			return err.Error()
		}
		var seq []string
		var dest string
		for _, o := range r.ops {
			switch {
			case o.phase != "holder":
			case o.op == "fstatat" && o.name == ".git" && o.err == nil && dest == "":
				seq = append(seq, "source")
			case o.op == "rename" && o.name == ".git" && o.to == ".git.golem-held-r":
				seq = append(seq, "rename-taken:"+errText(o.err))
			case o.op == "rename" && o.name == ".git" && o.err == nil:
				seq, dest = append(seq, "rename"), o.to
			case o.op == "fstatat" && dest != "" && o.name == dest && o.err == nil:
				seq = append(seq, "destination")
			}
		}
		want := []string{"source", "rename-taken:" + unix.EEXIST.Error(), "source", "rename", "destination"}
		if got := slices.Compact(seq); !slices.Equal(got, want) {
			t.Errorf("holder sequence %q, want %q", got, want)
		}
		if b, err := os.ReadFile(filepath.Join(root, "g/.git.golem-held-r")); err != nil || string(b) != "keep\n" {
			t.Errorf("the file at the first held name was replaced: %q, %v", b, err)
		}
		var rootID unix.Stat_t
		if err := unix.Lstat(root, &rootID); err != nil {
			t.Fatal(err)
		}
		for _, o := range r.ops {
			if o.phase == "compare" || o.op == "readdir" || o.op == "closedir" {
				continue
			}
			if o.dev != uint64(rootID.Dev) || o.ino == 0 { //nolint:unconvert // Dev's width differs by architecture
				t.Errorf("%s %s %q: descriptor %d/%d, want one on the workspace's device", o.phase, o.op, o.name, o.dev, o.ino)
			}
			if o.err == nil && (o.op == "openat" || o.op == "dup") && !r.under(o.fdAt) {
				t.Errorf("%s %s %q returned a descriptor at %q", o.phase, o.op, o.name, o.fdAt)
			}
			if o.op == "openat" && (o.flags&(unix.O_NOFOLLOW|unix.O_NOFOLLOW_ANY) == 0 || o.flags&unix.O_CLOEXEC == 0) {
				t.Errorf("%s openat %q flags %#x, want O_NOFOLLOW or O_NOFOLLOW_ANY, and O_CLOEXEC", o.phase, o.name, o.flags)
			}
			if o.op == "fstatat" && o.flags&unix.AT_SYMLINK_NOFOLLOW == 0 {
				t.Errorf("%s fstatat %q follows a final symbolic link", o.phase, o.name)
			}
		}
		for _, o := range r.ops {
			if (o.op == "readdir" || o.op == "closedir") && !r.under(o.at) {
				t.Errorf("%s %s on a stream at %q", o.phase, o.op, o.at)
			}
		}
		for _, phase := range []string{"after", "admin", "holder"} {
			opened, closed := 0, 0
			for _, o := range r.ops {
				if o.phase != phase || o.err != nil {
					continue
				}
				switch {
				case o.op == "openat" || o.op == "dup":
					opened++
				case o.op == "close" || strings.HasPrefix(o.op, "close:") || o.op == "closedir":
					closed++
				}
			}
			if opened != closed {
				t.Errorf("%s: %d descriptors opened, %d closed", phase, opened, closed)
			}
		}
		if len(r.blocked) != 0 || len(r.refused) != 0 {
			t.Errorf("blocked %+v, refused %+v", r.blocked, r.refused)
		}
	})
	for _, c := range []struct {
		name, setup string
		env         bool // the outside path is the object directory override
	}{
		{"outside commondir", "mkdir -p b/objects b/refs && " + validHEADBody + " > b/HEAD && printf '%s\\n' \"$OUT\" > b/commondir", false},
		{"outside object directory", "mkdir -p b/refs && " + validHEADBody + " > b/HEAD", true},
	} {
		c.setup += " && mkdir g && echo 'gitdir: ../x' > g/.git" // held on its own whatever b is
		t.Run(c.name, func(t *testing.T) {
			outside := canonGitTempDir(t)
			runIn(t, outside, "mkdir -p objects refs")
			root := canonGitTempDir(t)
			before, err := inspectSandboxWorkspace(root)
			if err != nil {
				t.Fatal(err)
			}
			t.Setenv("OUT", outside)
			runIn(t, root, c.setup)
			// A held name can contain the outside directory's basename (e.g.
			// 001) by chance. Include one on every walk to exercise that case.
			held := ".git.golem-held-a2f" + filepath.Base(outside) + "1c"
			if err := os.Mkdir(filepath.Join(root, "g", held), 0o755); err != nil {
				t.Fatal(err)
			}
			if c.env {
				t.Setenv("GIT_OBJECT_DIRECTORY", outside)
			}
			r := &opRecorder{inside: root, phase: "after"}
			notes := liveCheck(t, root, before, r)
			if _, err := os.Lstat(filepath.Join(root, "b/HEAD")); err != nil {
				t.Errorf("the uncertain layout was held: %v", err)
			}
			if _, err := os.Lstat(filepath.Join(root, "g/.git")); !errors.Is(err, os.ErrNotExist) {
				t.Errorf("the independent new gitfile was not held (%v): %q", err, notes)
			}
			if !slices.ContainsFunc(notes, func(n string) bool { return strings.Contains(n, "could not check b ") }) {
				t.Errorf("no warning for the uncertain layout: %q", notes)
			}
			for _, o := range append(r.ops, r.blocked...) {
				if pathCovers(outside, o.at) || o.at == filepath.Dir(outside) ||
					slices.Contains(strings.Split(o.name, "/"), filepath.Base(outside)) {
					t.Errorf("%s %q at %q reaches the outside directory", o.op, o.name, o.at)
				}
			}
			if len(r.blocked) != 0 {
				t.Errorf("blocked %+v", r.blocked)
			}
		})
	}
	t.Run("root-id", func(t *testing.T) {
		// The after-walk's final root-ID lookup (finish, for a layout at the
		// root) fails: the root is reported, as ".", and nothing is looked
		// up in its parent.
		root := canonGitTempDir(t)
		runIn(t, root, validHEADBody+" > HEAD && mkdir objects refs")
		pin, err := pinWorkspace(root)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = pin.Close() }()
		v := &failRootID{pinRootView: newPinRootView(pin, root).(*pinRootView), root: root, err: unix.EIO}
		r := &opRecorder{inside: root, phase: "after"}
		r.wrap(v.pinRootView)
		after := inspectSandboxWorkspaceAfterPinned(context.Background(), v, pin, testScreen())
		after.pin = pin
		if v.calls == 0 {
			t.Fatal("the walk never looked the root's identity up")
		}
		if !slices.Contains(after.layoutHEADs, filepath.Join(root, "HEAD")) {
			t.Errorf("layout HEADs %v, want the root's HEAD recognized first", after.layoutHEADs)
		}
		if _, ok := after.ids[root]; ok {
			t.Errorf("the root has an identity: %+v", after.ids[root])
		}
		var notes []string
		reportGitHolds(context.Background(), after, nil, "r", func(line string, _ bool) { notes = append(notes, line) })
		if len(notes) != 1 || !strings.HasPrefix(notes[0], "WARNING: could not check . for new git metadata ("+unix.EIO.Error()+")") {
			t.Errorf("notes %q, want one warning naming the root", notes)
		}
		for _, o := range append(r.ops, r.blocked...) {
			if o.at == filepath.Dir(root) {
				t.Errorf("%s %q in the root's parent", o.op, o.name)
			}
		}
		if len(r.blocked) != 0 {
			t.Errorf("blocked %+v", r.blocked)
		}
	})
	t.Run("raw-io", func(t *testing.T) {
		// The files the check's view, walks, scans and holder use, and the
		// functions in each that it reaches ("*": all). Only the recorded
		// primitives (gitFDOps, dirSys) reach the kernel there, apart from pin
		// acquisition (with the pin's own kernel path, read on the pin when
		// the view is made) and the approved host-root identity check.
		scan := map[string][]string{
			"sandbox_rootview_darwin.go":     {"*"},
			"sandbox_rename_darwin.go":       {"*"},
			"sandbox_owneraccess_darwin.go":  {"*"},
			"sandbox_casefold_darwin.go":     {"*"},
			"sandbox_heldgit_holder_unix.go": {"*"},
			"sandbox_heldgit_unix.go":        {"*"},
			"sandbox_layout_unix.go":         {"*"},
			"sandbox_postrun_unix.go":        {"*"},
			"sandbox_links_unix.go":          {"*"},
			"paths_unix.go":                  {"descendWithOpenat"},
			"dirread_darwin.go":              {"read", "readFD"},
			// the ACL decisions are pure; readACL and the setter are the
			// recorded primitives themselves (aclFDOps)
			"sandbox_acl_darwin.go": {"decodeACL", "check", "preflight", "withAllow", "sameACL", "deniesDelete", "admitUserUUID"},
		}
		// The approved sites, by file, function and call: pin acquisition
		// and release, the pin's kernel path read when the view is made, the
		// approved host-root identity check, the descriptor number a recorded
		// primitive is handed, and the view's own listing.
		allowed := map[string][]string{
			"sandbox_postrun_unix.go:pinWorkspace":          {"unix.Open"},
			"sandbox_postrun_unix.go:sameWorkspaceRoot":     {"unix.Fstat", "unix.Lstat", ".Fd"},
			"sandbox_postrun_unix.go:closePin":              {".Close"},
			"sandbox_rootview_darwin.go:fcntlGetPath":       {"unix.FcntlInt"},
			"sandbox_rootview_darwin.go:newPinRootView":     {".SyscallConn", ".Control"}, // fcntlGetPath on the pin
			"sandbox_rootview_darwin.go:openRootStringView": {".Close"},
			"sandbox_rootview_darwin.go:dupPin":             {".SyscallConn", ".Control"}, // fd.dup inside
			"sandbox_rootview_darwin.go:AdminRoot":          {".SyscallConn", ".Control"}, // fd.pathconf inside
			"sandbox_rootview_darwin.go:walkDir":            {".ReadDir"},                 // the view's own
			"sandbox_rename_darwin.go:newHoldAccess":        {".Fd"},                      // handed to fd.dup
			"sandbox_links_unix.go:readGitHEAD":             {".Fd"},                      // handed to fd.fstat
			"sandbox_links_unix.go:listDir":                 {".ReadDir"},                 // the view's own
			"dirread_darwin.go:read":                        {".Fd"},                      // handed to readFD, scanned here
		}
		ioNames := map[string]bool{}
		for _, n := range strings.Fields("Open OpenFile Openat Fstat Fstatat Lstat Stat Access Faccessat Readlink Readlinkat " +
			"Rename Renameat RenameatxNp Close Dup Dup2 FcntlInt Fpathconf Pathconf Getdirentries Mkdir MkdirAll Mkdirat Unlink " +
			"Unlinkat Remove RemoveAll Chmod Fchmod Fchmodat Chflags Fchflags Syscall Syscall6 RawSyscall Read Write Pread " +
			"ReadDir ReadFile WriteFile Create Getattrlist Fgetattrlist Statfs Fstatfs") {
			ioNames[n] = true
		}
		// methods are *os.File's and syscall.RawConn's: called on any receiver,
		// one reaches the kernel without a recorded primitive.
		methods := map[string]bool{}
		for _, n := range strings.Fields("Close Read ReadAt ReadDir Readdir Readdirnames Stat Chmod Chown Chdir Write WriteAt " +
			"WriteString Seek Sync Truncate Fd SyscallConn Control") {
			methods[n] = true
		}
		fset := token.NewFileSet()
		for file, funcs := range scan {
			f, err := parser.ParseFile(fset, file, nil, 0)
			if err != nil {
				t.Fatal(err)
			}
			imports := map[string]bool{}
			for _, im := range f.Imports {
				name := path.Base(strings.Trim(im.Path.Value, `"`))
				if im.Name != nil {
					name = im.Name.Name
				}
				imports[name] = true
			}
			seen := 0
			for _, d := range f.Decls {
				fn, ok := d.(*ast.FuncDecl)
				if !ok || !slices.Contains(funcs, "*") && !slices.Contains(funcs, fn.Name.Name) {
					continue
				}
				seen++
				site := file + ":" + fn.Name.Name
				ast.Inspect(fn, func(n ast.Node) bool {
					sel, ok := n.(*ast.SelectorExpr)
					if !ok {
						return true
					}
					call := ""
					if pkg, ok := sel.X.(*ast.Ident); ok && imports[pkg.Name] {
						if (pkg.Name == "unix" || pkg.Name == "os" || pkg.Name == "syscall") && ioNames[sel.Sel.Name] {
							call = pkg.Name + "." + sel.Sel.Name
						}
					} else if methods[sel.Sel.Name] {
						call = "." + sel.Sel.Name
					}
					if call != "" && !slices.Contains(allowed[site], call) {
						t.Errorf("%s: %s calls %s directly", fset.Position(sel.Pos()), fn.Name.Name, call)
					}
					return true
				})
			}
			if !slices.Contains(funcs, "*") && seen != len(funcs) {
				t.Errorf("%s: found %d of the functions %q", file, seen, funcs)
			}
		}
	})
	for _, inside := range []bool{true, false} {
		name := "outside"
		if inside {
			name = "inside"
		}
		t.Run(name, func(t *testing.T) {
			parent := canonGitTempDir(t)
			root := filepath.Join(parent, "ws")
			runIn(t, parent, "mkdir -p ws/objs ws/b/refs elsewhere && "+validHEADBody+" > ws/b/HEAD")
			obj := filepath.Join(parent, "elsewhere")
			if inside {
				obj = filepath.Join(root, "objs")
			}
			t.Setenv("GIT_OBJECT_DIRECTORY", obj)
			pin, err := pinWorkspace(root)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = pin.Close() }()
			v := newPinRootView(pin, root).(*pinRootView)
			r := &opRecorder{inside: root, phase: "after"}
			r.wrap(v)
			after := inspectSandboxWorkspaceAfterPinned(context.Background(), v, pin, testScreen())
			if got := len(after.layoutHEADs) == 1; got != inside {
				t.Errorf("layout recognized %v, want %v (HEADs %v)", got, inside, after.layoutHEADs)
			}
			if len(r.blocked) != 0 {
				t.Fatalf("blocked %+v", r.blocked)
			}
			searches := 0
			for _, o := range r.ops {
				if o.op == "accessat" && o.err == nil && o.at == filepath.Join(root, "objs") {
					searches++
				}
			}
			if inside && searches == 0 {
				t.Error("no successful pinned search of the inside object directory")
			}
			if !inside && (searches != 0 || len(r.refused) == 0) {
				t.Errorf("outside: %d searches, refusals %+v; want none and the prefix refusal", searches, r.refused)
			}
			// The recorder catches a host operation on the fixture's path
			// substituted into ObjectSearch's own search, before it reaches
			// the kernel. Outside, ObjectSearch issues none before its prefix
			// refusal; a host call made there is blocked all the same.
			refused, ops := len(r.refused), len(r.ops)
			recorded := v.fd.accessat
			substituted := 0
			v.fd.accessat = func(_ int, _ string, mode uint32, flags int) error {
				substituted++
				return recorded(unix.AT_FDCWD, obj, mode, flags)
			}
			ok, err := v.ObjectSearch(obj, nil)
			v.fd.accessat = recorded
			if inside {
				if substituted == 0 || ok || !errors.Is(err, unix.EPERM) {
					t.Errorf("substituted search: %d host calls, %v, %v; want the recorder's block", substituted, ok, err)
				}
			} else {
				if substituted != 0 || len(r.ops) != ops || len(r.refused) != refused+1 {
					t.Errorf("outside: %d host calls, %d calls, refusals %+v; want only the prefix refusal", substituted, len(r.ops)-ops, r.refused)
				}
				if err := v.fd.accessat(unix.AT_FDCWD, obj, unix.X_OK, 0); err != unix.EPERM {
					t.Errorf("host access on %s: %v, want the recorder's block", obj, err)
				}
			}
			if len(r.blocked) != 1 || r.blocked[0].name != obj || r.blocked[0].op != "accessat" {
				t.Errorf("blocked %+v, want the one host access on %s", r.blocked, obj)
			}
			for _, o := range r.ops[ops:] {
				if o.name == obj {
					t.Errorf("the host access reached the kernel: %+v", o)
				}
			}
		})
	}
	// The ACL read, the native setter and the identity check go through the
	// view on fixture descriptors (§5.2), and never reach a descriptor
	// outside the workspace.
	t.Run("acl-primitives", func(t *testing.T) {
		root := canonGitTempDir(t)
		writeGitFixture(t, root)
		pin, err := pinWorkspace(root)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = pin.Close() }()
		var rootSt unix.Stat_t
		if err := unix.Fstat(int(pin.Fd()), &rootSt); err != nil {
			t.Fatal(err)
		}
		v := newPinRootView(pin, root).(*pinRootView)
		r := &opRecorder{inside: root, phase: "hold"}
		r.wrap(v)
		me, err := checkedUserUUID(uint32(os.Geteuid()))
		if err != nil {
			t.Fatal(err)
		}
		for _, c := range []struct {
			name  string
			flags int
		}{
			{".git", workspaceSearchFlags | unix.O_NOFOLLOW | unix.O_CLOEXEC},
			{".git/HEAD", unix.O_RDONLY | unix.O_NONBLOCK | unix.O_NOFOLLOW | unix.O_CLOEXEC},
		} {
			fd, err := v.fd.openat(int(pin.Fd()), c.name, c.flags, 0)
			if err != nil {
				t.Fatalf("open %s: %v", c.name, err)
			}
			var st unix.Stat_t
			if err := v.fd.fstat(fd, &st); err != nil {
				t.Fatal(err)
			}
			saved, err := v.acl.read(fd)
			if err != nil {
				t.Fatal(err)
			}
			exp, err := saved.withAllow(me, rightDelete)
			if err != nil {
				t.Fatal(err)
			}
			for _, want := range []rawACL{exp, saved} {
				p, err := prepareACL(want)
				if err != nil {
					t.Fatal(err)
				}
				err = v.acl.set(p, fd)
				p.free()
				if err != nil {
					t.Fatalf("%s: set: %v", c.name, err)
				}
				if got, err := v.acl.read(fd); err != nil || !got.sameACL(want) {
					t.Fatalf("%s: installed %x, %v; want %x", c.name, got, err, want)
				}
			}
			// The volume questions and a flag change and its undo, each
			// read back on the same descriptor.
			var sfs unix.Statfs_t
			if err := v.acl.statfs(fd, &sfs); err != nil || sfs.Flags&unix.MNT_LOCAL == 0 || sfs.Flags&unix.MNT_IGNORE_OWNERSHIP != 0 {
				t.Errorf("%s: volume flags %#x, %v; want local and honoring ownership", c.name, sfs.Flags, err)
			}
			for _, q := range []struct{ name, want int }{{pcExtendedSecurity, 1}, {pcAuthOpaque, 0}} {
				if n, err := v.fd.pathconf(fd, q.name); err != nil || n != q.want {
					t.Errorf("%s: pathconf %d = %d, %v; want %d", c.name, q.name, n, err, q.want)
				}
			}
			for _, f := range []uint32{st.Flags | unix.UF_NODUMP, st.Flags} {
				if err := v.acl.chflags(fd, int(f)); err != nil {
					t.Fatalf("%s: chflags %#x: %v", c.name, f, err)
				}
				var back unix.Stat_t
				if err := v.fd.fstat(fd, &back); err != nil || back.Flags != f {
					t.Fatalf("%s: flags read back %#x, %v; want %#x", c.name, back.Flags, err, f)
				}
			}
			_ = v.fd.closeFD(fd)
		}
		if n := r.count("hold", "readACL", "*"); n != 6 {
			t.Errorf("%d recorded ACL reads, want 6", n)
		}
		if n := r.count("hold", "setACL", "*"); n != 4 {
			t.Errorf("%d recorded ACL setters, want 4", n)
		}
		if n := r.count("hold", "fstat", "*"); n != 6 {
			t.Errorf("%d recorded identity checks and readbacks, want 6", n)
		}
		for op, want := range map[string]int{"statfs": 2, "pathconf": 4, "chflags": 4} {
			if n := r.count("hold", op, "*"); n != want {
				t.Errorf("%d recorded %s calls, want %d", n, op, want)
			}
		}
		for _, o := range r.ops {
			if o.dev != uint64(rootSt.Dev) || o.ino == 0 || !r.under(o.at) { //nolint:unconvert // Dev's width differs by architecture
				t.Errorf("%s on %q (dev %d ino %d), want a fixture descriptor", o.op, o.at, o.dev, o.ino)
			}
		}
		outside := filepath.Dir(root)
		ofd, err := unix.Open(outside, workspaceSearchFlags|unix.O_CLOEXEC, 0)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = unix.Close(ofd) }()
		before, err := readACL(ofd)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := v.acl.read(ofd); !errors.Is(err, unix.EPERM) {
			t.Errorf("ACL read outside: %v, want the recorder's block", err)
		}
		p, err := prepareACL(before) // the same ACL: harmless if the block failed
		if err != nil {
			t.Fatal(err)
		}
		if err := v.acl.set(p, ofd); !errors.Is(err, unix.EPERM) {
			t.Errorf("ACL setter outside: %v, want the recorder's block", err)
		}
		p.free()
		var ost unix.Stat_t
		if err := unix.Fstat(ofd, &ost); err != nil {
			t.Fatal(err)
		}
		var sfs unix.Statfs_t
		if err := v.acl.statfs(ofd, &sfs); !errors.Is(err, unix.EPERM) {
			t.Errorf("volume query outside: %v, want the recorder's block", err)
		}
		if err := v.acl.chflags(ofd, int(ost.Flags)); !errors.Is(err, unix.EPERM) { // the same flags: harmless if the block failed
			t.Errorf("flag change outside: %v, want the recorder's block", err)
		}
		var blocked []string
		for _, o := range r.blocked {
			blocked = append(blocked, o.op)
		}
		if want := []string{"readACL", "setACL", "statfs", "chflags"}; !slices.Equal(blocked, want) {
			t.Errorf("blocked %q, want the outside %q", blocked, want)
		}
		if after, err := readACL(ofd); err != nil || !after.sameACL(before) {
			t.Errorf("outside ACL %x, %v; want unchanged %x", after, err, before)
		}
	})
}
