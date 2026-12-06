//go:build darwin || linux

package tools

import (
	"context"
	"errors"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"golang.org/x/sys/unix"
)

// layoutObservations is l without the handles its walk read through (view,
// pin, access and screen), recursively through baseline, so that two walks'
// records compare.
func layoutObservations(l sandboxGitLayout) sandboxGitLayout {
	l.view, l.pin, l.access, l.screen = nil, nil, nil, nil
	if l.baseline != nil {
		b := layoutObservations(*l.baseline)
		l.baseline = &b
	}
	return l
}

// pathViewRoute is one entry to the before-walk. WithWalk builds its own path
// view, so run returns a nil view for it; Named reads through the caller's,
// as Linux prepare does.
type pathViewRoute struct {
	name string
	run  func(root string, walk func(string, fs.WalkDirFunc) error) (sandboxRootView, sandboxGitLayout, error)
}

var pathViewRoutes = []pathViewRoute{
	{"WithWalk", func(root string, walk func(string, fs.WalkDirFunc) error) (sandboxRootView, sandboxGitLayout, error) {
		got, err := inspectSandboxWorkspaceWithWalk(root, walk)
		return nil, got, err
	}},
	{"Named", func(root string, walk func(string, fs.WalkDirFunc) error) (sandboxRootView, sandboxGitLayout, error) {
		view := newPathRootView(root, walk)
		got, err := inspectSandboxWorkspaceNamed(context.Background(), view, root)
		return view, got, err
	}},
}

// requireViewIdentity fails t unless the policy layout and its baseline read
// through one view rooted at root, the caller's when it supplied one.
func requireViewIdentity(t *testing.T, root string, view sandboxRootView, got sandboxGitLayout) {
	t.Helper()
	if got.view == nil || got.view.Root() != root {
		t.Fatalf("policy view %v, want one rooted at %s", got.view, root)
	}
	if view != nil && got.view != view {
		t.Errorf("policy view is not the caller's")
	}
	if got.baseline == nil || got.baseline.view != got.view {
		t.Errorf("baseline view differs from the policy view")
	}
}

// TestPathViewFDOps pins the path view's descriptor contract: a duplicate is
// close-on-exec and a rename never replaces its destination.
func TestPathViewFDOps(t *testing.T) {
	root := canonGitTempDir(t)
	runIn(t, root, "echo a > a && echo b > b")
	ops := newPathRootView(root, filepath.WalkDir).FD()
	dir, err := ops.openat(unix.AT_FDCWD, root, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ops.closeFD(dir) }()
	dup, err := ops.dup(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ops.closeFD(dup) }()
	if flags, err := unix.FcntlInt(uintptr(dup), unix.F_GETFD, 0); err != nil || flags&unix.FD_CLOEXEC == 0 {
		t.Errorf("duplicate flags %#x, %v; want close-on-exec", flags, err)
	}
	if err := ops.rename(dir, "a", dir, "b"); !errors.Is(err, unix.EEXIST) {
		t.Errorf("rename onto an existing name: %v, want EEXIST", err)
	}
	for name, want := range map[string]string{"a": "a\n", "b": "b\n"} {
		if b, err := os.ReadFile(filepath.Join(root, name)); err != nil || string(b) != want {
			t.Errorf("%s = %q, %v; want %q", name, b, err, want)
		}
	}
}

// TestPathViewInspection runs both before-walk entries, and the after-walk on
// the baseline's view, over one tree, and their refusals and retried pass on
// fresh trees.
func TestPathViewInspection(t *testing.T) {
	collectForCheck(t)

	t.Run("layout", func(t *testing.T) {
		// An inherited object directory override would decide .git/HEAD.
		t.Setenv("GIT_OBJECT_DIRECTORY", "")
		if err := os.Unsetenv("GIT_OBJECT_DIRECTORY"); err != nil {
			t.Fatal(err)
		}
		root := canonGitTempDir(t)
		runIn(t, root, `mkdir -p .git/hooks .git/objects .git/refs junk/objects junk/refs link src && `+
			validHEADBody+` > .git/HEAD && : > .git/config && echo 'not a head' > junk/HEAD && `+
			`ln -s ../.git link/.git && echo 'package a' > src/a.go`)
		wantVisits := []string{".", ".git", ".git/HEAD", ".git/config", ".git/hooks", ".git/objects", ".git/refs",
			"junk", "junk/HEAD", "junk/objects", "junk/refs", "link", "link/.git", "src", "src/a.go"}
		var results []sandboxGitLayout
		for _, route := range pathViewRoutes {
			var visits []string
			walk := func(start string, fn fs.WalkDirFunc) error {
				return filepath.WalkDir(start, func(p string, d fs.DirEntry, err error) error {
					if err == nil {
						visits = append(visits, relAll(t, root, []string{p})[0])
					}
					return fn(p, d, err)
				})
			}
			view, got, err := route.run(root, walk)
			if err != nil {
				t.Fatalf("%s: %v", route.name, err)
			}
			if !slices.Equal(visits, wantVisits) {
				t.Errorf("%s visits\n got %q\nwant %q", route.name, visits, wantVisits)
			}
			requireViewIdentity(t, root, view, got)
			for _, c := range []struct {
				field     string
				got, want []string
			}{
				{"policy dotGitDirs", got.dotGitDirs, []string{".git"}},
				{"policy metadata", got.metadata, []string{".git/config", ".git/hooks"}},
				{"policy gitFiles", got.gitFiles, []string{}},
				{"policy containers", got.containers, []string{}},
				{"layoutHEADs", got.baseline.layoutHEADs, []string{".git/HEAD"}},
				{"dotGitLinks", got.baseline.dotGitLinks, []string{"link/.git"}},
			} {
				if rels := relAll(t, root, c.got); !slices.Equal(rels, c.want) {
					t.Errorf("%s %s = %q, want %q", route.name, c.field, rels, c.want)
				}
			}
			for _, rel := range []string{".git", ".git/config", ".git/hooks", "link/.git"} {
				p := filepath.Join(root, rel)
				if id, want := got.baseline.ids[p], entryIDOf(t, p); id != want {
					t.Errorf("%s ids[%s] = %+v, want %+v", route.name, rel, id, want)
				}
			}
			if target := got.baseline.ids[filepath.Join(root, "link/.git")].Target; target != "../.git" {
				t.Errorf("%s link target %q", route.name, target)
			}
			pin, err := os.OpenFile(root, workspaceSearchFlags|unix.O_NOFOLLOW, 0)
			if err != nil {
				t.Fatal(err)
			}
			visits = nil
			after := inspectSandboxWorkspaceAfterPinned(context.Background(), got.baseline.view, pin, testScreen())
			_ = pin.Close()
			if after.view != got.baseline.view {
				t.Errorf("%s after-walk read through another view", route.name)
			}
			if !slices.Equal(visits, wantVisits) {
				t.Errorf("%s after-walk visits\n got %q\nwant %q", route.name, visits, wantVisits)
			}
			before := layoutObservations(*got.baseline)
			seen := layoutObservations(after)
			seen.afterWalk, before.mounted = false, nil
			if !reflect.DeepEqual(seen, before) {
				t.Errorf("%s after-walk differs on an unchanged tree:\n got %+v\nwant %+v", route.name, seen, before)
			}
			results = append(results, layoutObservations(got))
		}
		if !reflect.DeepEqual(results[0], results[1]) {
			t.Errorf("routes differ:\n%+v\n%+v", results[0], results[1])
		}
	})

	// Each refusal fixture is fresh per route; the outcomes must match. A
	// failed listing refuses in the first pass; a short link count must
	// recur in a second.
	for _, c := range []struct {
		name   string
		passes int
		setup  func(t *testing.T, root string)
		check  func(t *testing.T, err error)
	}{
		{"blocked", 1, func(t *testing.T, root string) {
			if os.Geteuid() == 0 {
				t.Skip("root ignores directory permissions")
			}
			runIn(t, root, "mkdir blocked && : > blocked/f && chmod 000 blocked")
			restoreModes(t, root)
		}, func(t *testing.T, err error) {
			if !errors.Is(err, unix.EACCES) || !strings.Contains(err.Error(), `"blocked"`) {
				t.Errorf("err = %v, want EACCES at blocked", err)
			}
		}},
		{"linked", 2, func(t *testing.T, root string) {
			outside := filepath.Join(t.TempDir(), "f")
			if err := os.WriteFile(outside, []byte("x"), 0o644); err != nil {
				t.Fatal(err)
			}
			if err := os.Link(outside, filepath.Join(root, "linked")); err != nil {
				t.Fatal(err)
			}
		}, func(t *testing.T, err error) {
			var short *sandboxLinkShortfall
			if !errors.As(err, &short) || short.first != "linked" || short.seen != 1 || short.total != 2 {
				t.Errorf("err = %v (%+v), want linked's stable shortfall, 1 of 2", err, short)
			}
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			var outcomes []string
			for _, route := range pathViewRoutes {
				root := canonGitTempDir(t)
				c.setup(t, root)
				passes := 0
				_, _, err := route.run(root, func(start string, fn fs.WalkDirFunc) error {
					return filepath.WalkDir(start, func(p string, d fs.DirEntry, err error) error {
						if p == root && err == nil {
							passes++
						}
						return fn(p, d, err)
					})
				})
				c.check(t, err)
				if passes != c.passes {
					t.Errorf("%s: %d passes, want %d", route.name, passes, c.passes)
				}
				if err != nil {
					outcomes = append(outcomes, strings.ReplaceAll(err.Error(), root, "$ROOT"))
				}
			}
			if len(outcomes) != 2 || outcomes[0] != outcomes[1] {
				t.Errorf("route outcomes %q, want one shared refusal", outcomes)
			}
		})
	}

	t.Run("checkout renamed", func(t *testing.T) {
		for _, route := range pathViewRoutes {
			root := canonGitTempDir(t)
			writeGitFixture(t, root)
			// The rename comes after the first pass recorded nested/.git.
			target := filepath.Join(root, "nested")
			trigger := filepath.Join(target, ".git", "config")
			passes, fired := 0, false
			view, got, err := route.run(root, hookWalk(func(name string) {
				if name == root {
					passes++
				}
				if name == trigger && !fired {
					fired = true
					if err := os.Rename(target, target+"-moved"); err != nil {
						t.Error(err)
					}
				}
			}))
			if err != nil || !fired || passes != 2 {
				t.Fatalf("%s: err %v, fired %v, passes %d; want the changed pass discarded and one clean pass",
					route.name, err, fired, passes)
			}
			requireViewIdentity(t, root, view, got)
			for _, l := range []sandboxGitLayout{got, *got.baseline} {
				requireListed(t, "dotGitDirs", l.dotGitDirs, root, "nested-moved/.git", true)
				requireListed(t, "metadata", l.metadata, root, "nested-moved/.git/config", true)
				requireListed(t, "metadata", l.metadata, root, "nested-moved/.git/hooks", true)
				for _, p := range slices.Concat(l.dotGitDirs, l.metadata, l.layoutHEADs, slices.Collect(maps.Keys(l.ids))) {
					if strings.HasPrefix(p, target+"/") {
						t.Errorf("%s kept %s from the discarded pass", route.name, p)
					}
				}
			}
		}
	})
}
