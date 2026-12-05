//go:build darwin

package tools

import (
	"context"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"golang.org/x/sys/unix"
)

// TestDarwinPinnedReadBoundary: on macOS the workspace walk Seatbelt runs
// before a spawn collects the post-run check's baseline (#885), and every
// phase of the check reads only through the pinned workspace: each primitive
// is recorded with the path its descriptor resolves to, and nothing resolves
// outside the workspace.
func TestDarwinPinnedReadBoundary(t *testing.T) {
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
		runIn(t, root, "mkdir g && echo 'gitdir: ../elsewhere' > g/.git")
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
			{"holder", "rename-to", "*", 1, 1},
			{"holder", "rename", ".git", 1, 1},
			{"baseline", "rename", "*", 0, 0},
		} {
			got := r.count(c.phase, c.op, c.name)
			if got < c.min || c.max >= 0 && got > c.max {
				t.Errorf("%s: %d %s %q calls, want %d..%d", c.phase, got, c.op, c.name, c.min, c.max)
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
			if c.env {
				t.Setenv("GIT_OBJECT_DIRECTORY", outside)
			}
			r := &opRecorder{inside: root, phase: "after"}
			notes := liveCheck(t, root, before, r)
			if _, err := os.Lstat(filepath.Join(root, "b/HEAD")); err != nil {
				t.Errorf("the uncertain layout was held: %v", err)
			}
			if !slices.ContainsFunc(notes, func(n string) bool { return strings.Contains(n, "could not check b ") }) {
				t.Errorf("no warning for the uncertain layout: %q", notes)
			}
			for _, o := range append(r.ops, r.blocked...) {
				if strings.HasPrefix(o.at, outside) || o.at == filepath.Dir(outside) || strings.Contains(o.name, filepath.Base(outside)) {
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
		walk := func(r *opRecorder) sandboxGitLayout {
			pin, err := pinWorkspace(root)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = pin.Close() })
			v := newPinRootView(pin, root).(*pinRootView)
			r.wrap(v)
			after := inspectSandboxWorkspaceAfterPinned(context.Background(), v, pin, testScreen())
			after.pin = pin
			return after
		}
		dry := &opRecorder{inside: root, phase: "after"}
		walk(dry)
		var rootStats int
		for _, o := range dry.ops {
			if o.op == "fstat" && o.at == root {
				rootStats++
			}
		}
		if rootStats == 0 {
			t.Fatalf("no root identity lookup to fail: %+v", dry.ops)
		}
		seen := 0
		r := &opRecorder{inside: root, phase: "after", fail: func(o fdOp) error {
			if o.op == "fstat" && o.at == root {
				if seen++; seen == rootStats {
					return unix.EIO
				}
			}
			return nil
		}}
		after := walk(r)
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
		}
		allowed := map[string]bool{"pinWorkspace": true, "sameWorkspaceRoot": true, "fcntlGetPath": true}
		ioNames := map[string]bool{}
		for _, n := range strings.Fields("Open OpenFile Openat Fstat Fstatat Lstat Stat Access Faccessat Readlink Readlinkat " +
			"Rename Renameat RenameatxNp Close Dup Dup2 FcntlInt Fpathconf Pathconf Getdirentries Mkdir MkdirAll Mkdirat Unlink " +
			"Unlinkat Remove RemoveAll Chmod Fchmod Fchmodat Chflags Fchflags Syscall Syscall6 RawSyscall Read Write Pread " +
			"ReadDir ReadFile WriteFile Create Getattrlist Fgetattrlist Statfs Fstatfs") {
			ioNames[n] = true
		}
		fset := token.NewFileSet()
		for file, funcs := range scan {
			f, err := parser.ParseFile(fset, file, nil, 0)
			if err != nil {
				t.Fatal(err)
			}
			seen := 0
			for _, d := range f.Decls {
				fn, ok := d.(*ast.FuncDecl)
				if !ok || !slices.Contains(funcs, "*") && !slices.Contains(funcs, fn.Name.Name) {
					continue
				}
				seen++
				ast.Inspect(fn, func(n ast.Node) bool {
					sel, ok := n.(*ast.SelectorExpr)
					if !ok {
						return true
					}
					pkg, ok := sel.X.(*ast.Ident)
					if ok && (pkg.Name == "unix" || pkg.Name == "os" || pkg.Name == "syscall") && ioNames[sel.Sel.Name] && !allowed[fn.Name.Name] {
						t.Errorf("%s: %s calls %s.%s directly", fset.Position(sel.Pos()), fn.Name.Name, pkg.Name, sel.Sel.Name)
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
			// The recorder catches a substituted host operation on the
			// fixture's path, and does so before the view's own prefix
			// refusal would.
			refused := len(r.refused)
			if err := v.fd.accessat(unix.AT_FDCWD, obj, unix.X_OK, 0); err != unix.EPERM {
				t.Errorf("host access on %s: %v, want the recorder's block", obj, err)
			}
			if len(r.blocked) != 1 || r.blocked[0].name != obj || len(r.refused) != refused {
				t.Errorf("blocked %+v, refusals %d (were %d)", r.blocked, len(r.refused), refused)
			}
			_, _ = v.ObjectSearch(obj, nil)
			if !inside && len(r.refused) != refused+1 {
				t.Errorf("the prefix refusal did not follow the blocked host call: refusals %+v", r.refused)
			}
		})
	}
}
