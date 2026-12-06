//go:build darwin

package tools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

// screenKey is the output screen's key in these tests: a plain marker, not a
// credential-shaped value. Output carrying it and a path naming it each count
// as matches.
const screenKey = "golem-screen-key-885"

// seatbeltRunFunc is a commandRunner from a function.
type seatbeltRunFunc func(context.Context, execSpec) (execResult, error)

// Run invokes the function.
func (f seatbeltRunFunc) Run(ctx context.Context, spec execSpec) (execResult, error) {
	return f(ctx, spec)
}

// cancelingView ends the admission context at the scan's first visit, from
// inside the real walk.
type cancelingView struct {
	sandboxRootView
	once sync.Once
	end  func()
}

// WalkDir calls end before the walk's first callback.
func (v *cancelingView) WalkDir(start string, fn fs.WalkDirFunc) error {
	return v.sandboxRootView.WalkDir(start, func(p string, d fs.DirEntry, err error) error {
		v.once.Do(v.end)
		return fn(p, d, err)
	})
}

// inodeOf is p's inode, read with lstat.
func inodeOf(t *testing.T, p string) uint64 {
	t.Helper()
	var st unix.Stat_t
	if err := unix.Lstat(p, &st); err != nil {
		t.Fatalf("lstat %s: %v", p, err)
	}
	return st.Ino
}

// TestSeatbeltRunChecksOnEveryPath: every foreground runner return, whatever
// its outcome, is followed by the post-run git check. Its notes come last,
// after the runner's own, the one final screen summary, the loader note where
// it applies and the private-temp note; the operator's sink receives the git
// notes alone, once; the runner's error and status pass through unchanged.
func TestSeatbeltRunChecksOnEveryPath(t *testing.T) {
	spawnErr := errors.New("spawn broke")
	for _, c := range []struct {
		name   string
		res    execResult
		err    error
		cancel bool
		loader bool
	}{
		{name: "success"},
		{name: "nonzero", res: execResult{ExitCode: 3}, loader: true},
		{name: "runner error", res: execResult{ExitCode: -1}, err: spawnErr, loader: true},
		{name: "cancel", res: execResult{ExitCode: -1}, err: context.Canceled, cancel: true},
		{name: "timeout", res: execResult{ExitCode: -1, TimedOut: true}, err: context.DeadlineExceeded},
	} {
		t.Run(c.name, func(t *testing.T) {
			ws := canonGitTempDir(t)
			b, _ := testSeatbeltBackend(t, nil)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			var temp string
			var head uint64
			b.runner = seatbeltRunFunc(func(_ context.Context, s execSpec) (execResult, error) {
				out := s.Screen.stream(io.Discard)
				_, _ = out.Write([]byte("output " + screenKey + "\n"))
				out.finish()
				runIn(t, ws, "mkdir -p sub/.git "+screenKey+"/.git && echo 'ref: refs/heads/main' > sub/.git/HEAD")
				head = inodeOf(t, filepath.Join(ws, "sub/.git/HEAD"))
				temp = replacePrivateTemp(t, tmpdirOf(t, s.Env))
				if c.cancel {
					cancel()
				}
				res := c.res
				res.Notes = []string{"delegate"}
				return res, c.err
			})
			spec := seatbeltSpec(t, ws)
			spec.Screen = newOutputScreen([][]byte{[]byte(screenKey)})
			var sink []string
			spec.sandboxNotice = func(n string) { sink = append(sink, n) }
			var res execResult
			var err error
			noFDLeak(t, func() { res, err = b.Run(ctx, spec) }) // the pin closes on every path
			if !errors.Is(err, c.err) || (c.err == nil) != (err == nil) {
				t.Fatalf("error %v, want the runner's %v", err, c.err)
			}
			if res.ExitCode != c.res.ExitCode || res.TimedOut != c.res.TimedOut {
				t.Fatalf("status %d timed out %v, want the runner's %d %v", res.ExitCode, res.TimedOut, c.res.ExitCode, c.res.TimedOut)
			}
			if _, err := os.Lstat(filepath.Join(ws, "sub/.git/HEAD")); err == nil {
				t.Fatalf("sub/.git/HEAD still at its original name after the run; notes %q", res.Notes)
			}
			held := heldAt(ws, res.Notes, "sub/.git")
			if held == "" || inodeOf(t, filepath.Join(held, "HEAD")) != head {
				t.Fatalf("sub/.git not held with HEAD as inode %d (held at %q); notes %q", head, held, res.Notes)
			}
			want := []string{"delegate", "credential screen: 3 match(es) withheld from output (credential_path)"}
			if c.loader {
				want = append(want, wantLoaderNote)
			}
			want = append(want, replacedNote(t, temp))
			if len(res.Notes) < len(want) || !slices.Equal(res.Notes[:len(want)], want) {
				t.Fatalf("notes:\n got %q\nwant prefix %q", res.Notes, want)
			}
			git := res.Notes[len(want):]
			if !slices.Equal(sink, git) {
				t.Fatalf("operator sink %q, want exactly the git notes %q", sink, git)
			}
			id := heldRunID(t, git[len(git)-1])
			if wantGit := []string{
				"WARNING: held back new git metadata at " + withheldPath + " (its name now ends in .golem-held-" + id + "; rename it back to restore)",
				heldNote("sub/.git", "sub/.git.golem-held-"+id),
			}; !slices.Equal(git, wantGit) {
				t.Fatalf("git notes:\n got %q\nwant %q", git, wantGit)
			}
			for _, n := range res.Notes {
				if strings.Contains(n, screenKey) {
					t.Fatalf("a note names the screened key: %q", n)
				}
			}
		})
	}
}

// TestSeatbeltRunCleansTempBeforeCheck: the private temp is cleaned before
// the check walks, so git metadata a command left in its temp is never held,
// even with the temp base inside the workspace.
func TestSeatbeltRunCleansTempBeforeCheck(t *testing.T) {
	ws := canonGitTempDir(t)
	b, _ := testSeatbeltBackend(t, seatbeltRunFunc(func(_ context.Context, s execSpec) (execResult, error) {
		runIn(t, tmpdirOf(t, s.Env), "mkdir -p sub/.git && "+validHEADBody+" > sub/.git/HEAD")
		return execResult{}, nil
	}))
	b.tempBase = filepath.Join(ws, "tmp")
	if err := os.Mkdir(b.tempBase, 0o700); err != nil {
		t.Fatal(err)
	}
	var sink []string
	spec := seatbeltSpec(t, ws)
	spec.sandboxNotice = func(n string) { sink = append(sink, n) }
	res, err := b.Run(context.Background(), spec)
	if err != nil || len(res.Notes) != 0 || len(sink) != 0 {
		t.Fatalf("Run = %v, notes %q, sink %q; want a clean run with no notes", err, res.Notes, sink)
	}
	assertEmptyDir(t, b.tempBase)
}

// privateTemp is the one private temp prepare made under base.
func privateTemp(t *testing.T, base string) string {
	t.Helper()
	made, err := filepath.Glob(filepath.Join(base, "go-llm-seatbelt-*"))
	if err != nil || len(made) != 1 {
		t.Fatalf("private temps = %q, %v; want exactly one", made, err)
	}
	return made[0]
}

// plantLate makes a new repository at late/.git in ws; a post-run check
// would set it aside.
func plantLate(t *testing.T, ws string) {
	t.Helper()
	runIn(t, ws, "mkdir -p late/.git && "+validHEADBody+" > late/.git/HEAD")
}

// TestSeatbeltAdmission: a refusal anywhere in admission (the pin, the wait
// for the check lock, the scan, the last checks before dispatch) spawns
// nothing and runs no post-run check. It closes the pin and cleans the
// private temp once, carries a refused cleanup's note on the error and in
// the foreground result's notes, and keeps the refusal's class.
func TestSeatbeltAdmission(t *testing.T) {
	type hooks struct {
		b    *seatbeltBackend
		ws   string
		spec *execSpec
		end  func() // steals the private temp when asked, then ends the context when the case does
	}
	queued := func(t *testing.T, h hooks) {
		if err := h.b.lockHeld(context.Background()); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(h.b.unlockHeld)
		h.b.heldContended = h.end
	}
	// A scan-time refusal is prepare's own: dispatch is never reached.
	noDispatch := func(t *testing.T, h hooks) {
		h.b.beforeLaunch = func() { t.Error("dispatch reached after a refusal during the scan") }
	}
	midScan := func(t *testing.T, h hooks) {
		h.b.inspect = func(ctx context.Context, v sandboxRootView, root string) (sandboxGitLayout, error) {
			l, err := inspectSandboxWorkspaceNamed(ctx, &cancelingView{sandboxRootView: v, end: h.end}, root)
			if !errors.Is(err, context.Canceled) {
				t.Errorf("the scan returned %v after its context ended at its first visit, want the cancellation", err)
			}
			plantLate(t, h.ws)
			return l, err
		}
		noDispatch(t, h)
	}
	beforeLaunch := func(t *testing.T, h hooks) {
		h.b.beforeLaunch = func() {
			plantLate(t, h.ws)
			h.end()
		}
	}
	replace := func(t *testing.T, ws string) {
		if err := os.Rename(ws, ws+".old"); err != nil {
			t.Fatal(err)
		}
		if err := os.Mkdir(ws, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	for _, c := range []struct {
		name     string
		deadline bool   // the context ends by its deadline rather than a cancel
		want     error  // the refusal's class; nil for a refusal of its own
		text     string // part of a refusal of its own
		steal    bool   // the private temp is replaced, so its cleanup is refused
		arrange  func(t *testing.T, h hooks)
	}{
		{name: "pin fails", text: "pin sandbox workspace", arrange: func(t *testing.T, h hooks) {
			link := h.ws + "-link"
			if err := os.Symlink(h.ws, link); err != nil {
				t.Fatal(err)
			}
			h.spec.WorkspaceRoot, h.spec.Dir = link, link
		}},
		{name: "canceled while queued", want: context.Canceled, arrange: queued},
		{name: "deadline while queued", deadline: true, want: context.DeadlineExceeded, steal: true, arrange: queued},
		{name: "canceled mid-scan", want: context.Canceled, steal: true, arrange: midScan},
		{name: "canceled before launch", want: context.Canceled, arrange: beforeLaunch},
		{name: "deadline before launch", deadline: true, want: context.DeadlineExceeded, steal: true, arrange: beforeLaunch},
		{name: "replaced during the scan", text: "moved or replaced before spawn", arrange: func(t *testing.T, h hooks) {
			h.b.inspect = func(ctx context.Context, v sandboxRootView, root string) (sandboxGitLayout, error) {
				l, err := inspectSandboxWorkspaceNamed(ctx, v, root)
				replace(t, h.ws)
				plantLate(t, h.ws)
				return l, err
			}
			noDispatch(t, h)
		}},
		{name: "replaced before dispatch", text: "moved or replaced before spawn", steal: true, arrange: func(t *testing.T, h hooks) {
			h.b.beforeLaunch = func() {
				h.end()
				replace(t, h.ws)
				plantLate(t, h.ws)
			}
		}},
	} {
		for _, lifetime := range seatbeltLifetimes {
			t.Run(c.name+"/"+lifetime, func(t *testing.T) {
				ws := filepath.Join(canonGitTempDir(t), "ws")
				if err := os.Mkdir(ws, 0o755); err != nil {
					t.Fatal(err)
				}
				runner := &captureRunner{}
				starter := &captureStarter{proc: &fakeProcess{}}
				b, base := testSeatbeltBackend(t, runner)
				b.starter = starter
				ctx, cancel := context.WithCancel(context.Background())
				if c.deadline {
					ctx, cancel = context.WithTimeout(context.Background(), 200*time.Millisecond)
				}
				defer cancel()
				var temp string
				end := func() {
					if c.steal && temp == "" {
						temp = replacePrivateTemp(t, privateTemp(t, base))
					}
					switch {
					case c.deadline:
						<-ctx.Done()
					case c.want != nil:
						cancel()
					}
				}
				spec := seatbeltSpec(t, ws)
				var sink []string
				spec.sandboxNotice = func(n string) { sink = append(sink, n) }
				c.arrange(t, hooks{b: b, ws: ws, spec: &spec, end: end})
				var res execResult
				var proc backgroundProcess
				var err error
				noFDLeak(t, func() {
					if lifetime == "foreground" {
						res, err = b.Run(ctx, spec)
					} else {
						proc, err = b.StartContext(ctx, spec, io.Discard, io.Discard)
					}
				})
				if runner.called+starter.called != 0 || proc != nil {
					t.Fatalf("spawned after a refusal: runner %d, starter %d, process %v", runner.called, starter.called, proc)
				}
				switch {
				case err == nil:
					t.Fatal("admitted")
				case c.want != nil && !errors.Is(err, c.want):
					t.Fatalf("error %v, want %v", err, c.want)
				case c.want == nil && (!strings.Contains(err.Error(), c.text) || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)):
					t.Fatalf("error %v, want a refusal naming %q", err, c.text)
				}
				if lifetime == "foreground" && res.TimedOut != (c.want == context.DeadlineExceeded) {
					t.Fatalf("timed out %v for %v", res.TimedOut, err)
				}
				var wantNotes, wantResNotes []string // the error's notes; a foreground result's
				if c.steal {
					note := replacedNote(t, temp)
					if !strings.HasSuffix(err.Error(), "; "+note) || strings.Count(err.Error(), note) != 1 {
						t.Fatalf("error %q, want the refused cleanup's note once at its end", err)
					}
					wantNotes = []string{note}
					if c.want != nil { // only a cancellation or deadline renders its class, not the error
						wantResNotes = wantNotes
					}
				} else {
					assertEmptyDir(t, base)
				}
				if !slices.Equal(notesOf(err), wantNotes) || (lifetime == "foreground" && !slices.Equal(res.Notes, wantResNotes)) {
					t.Fatalf("notes %q, error notes %q; want %q and %q", res.Notes, notesOf(err), wantResNotes, wantNotes)
				}
				if len(sink) != 0 {
					t.Fatalf("a refused admission reported %q", sink)
				}
				if held, _ := filepath.Glob(filepath.Join(ws, "late/.git*.golem-held-*")); len(held) != 0 {
					t.Fatalf("a post-run check ran after a refusal: %q", held)
				}
			})
		}
	}
	// The public foreground results keep the refused cleanup's note.
	for _, deadline := range []bool{false, true} {
		t.Run(fmt.Sprintf("run_command/deadline=%v", deadline), func(t *testing.T) {
			b, base := testSeatbeltBackend(t, &captureRunner{})
			if err := b.lockHeld(context.Background()); err != nil {
				t.Fatal(err)
			}
			defer b.unlockHeld()
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			var temp string
			b.heldContended = func() {
				temp = replacePrivateTemp(t, privateTemp(t, base))
				if !deadline {
					cancel()
				}
			}
			rc := NewRunCommand(mustWorkspace(t, canonTempDirT(t)), b)
			raw := json.RawMessage(`{"argv":["/bin/echo","hi"],"timeout_seconds":1}`)
			if _, err := rc.Plan(context.Background(), raw); err != nil {
				t.Fatal(err)
			}
			res, err := rc.Invoke(ctx, raw)
			if err != nil {
				t.Fatal(err)
			}
			want := "command canceled\nnote: " + replacedNote(t, temp)
			if deadline {
				want = "command timed out after 1s\nnote: " + replacedNote(t, temp)
			}
			if !res.IsError || res.Content != want {
				t.Fatalf("result %+v\nwant error %q", res, want)
			}
		})
	}
	// A refusal of its own renders its error, which already ends with the
	// refused cleanup's note: the note appears once.
	t.Run("run_command/rebound", func(t *testing.T) {
		ws := filepath.Join(canonGitTempDir(t), "ws")
		if err := os.Mkdir(ws, 0o755); err != nil {
			t.Fatal(err)
		}
		b, base := testSeatbeltBackend(t, &captureRunner{})
		var temp string
		b.beforeLaunch = func() {
			temp = replacePrivateTemp(t, privateTemp(t, base))
			replace(t, ws)
		}
		rc := NewRunCommand(mustWorkspace(t, ws), b)
		raw := json.RawMessage(`{"argv":["/bin/echo","hi"]}`)
		if _, err := rc.Plan(context.Background(), raw); err != nil {
			t.Fatal(err)
		}
		res, err := rc.Invoke(context.Background(), raw)
		if err != nil {
			t.Fatal(err)
		}
		want := "command failed to run: " + errSeatbeltWorkspaceMoved.Error() + "; " + replacedNote(t, temp)
		if !res.IsError || res.Content != want {
			t.Fatalf("result %+v\nwant error %q", res, want)
		}
	})
}

// TestSeatbeltScratchPinsExecutionWorkspace: under scratch the check pins
// and holds in the rewritten root, the one the command ran in; the
// canonical workspace's own repository is never compared or moved.
func TestSeatbeltScratchPinsExecutionWorkspace(t *testing.T) {
	root := buildIsolationWorkspace(t)
	runIn(t, root, "mkdir -p .git/objects .git/refs && "+validHEADBody+" > .git/HEAD")
	head := inodeOf(t, filepath.Join(root, ".git/HEAD"))
	rc, _ := scratchSeatbeltTools(t, root)
	raw, err := json.Marshal(map[string][]string{"argv": {"/bin/sh", "-c", "mkdir -p bare/objects bare/refs && " + validHEADBody + " > bare/HEAD"}})
	if err != nil {
		t.Fatal(err)
	}
	res := planAndInvoke(t, rc, string(raw))
	if res.IsError || !strings.Contains(res.Content, "exit code: 0") {
		t.Fatalf("result: %s", res.Content)
	}
	if !strings.Contains(res.Content, "note: held back new git metadata: bare/HEAD → bare/HEAD.golem-held-") {
		t.Fatalf("the scratch root's new HEAD was not held:\n%s", res.Content)
	}
	if got := inodeOf(t, filepath.Join(root, ".git/HEAD")); got != head {
		t.Fatalf("the canonical repository's HEAD is inode %d, was %d", got, head)
	}
	if _, err := os.Lstat(filepath.Join(root, "bare")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the command's repository reached the canonical tree: %v", err)
	}
}

// TestSeatbeltWorkspaceMovedDuringRun: a workspace moved away during the run,
// with another checkout put at its path, is not compared with the first
// one's baseline: the check is skipped with a warning and both trees are
// left as they are.
func TestSeatbeltWorkspaceMovedDuringRun(t *testing.T) {
	ws := filepath.Join(canonGitTempDir(t), "ws")
	if err := os.Mkdir(ws, 0o755); err != nil {
		t.Fatal(err)
	}
	runIn(t, ws, `mkdir src && echo x > src/x.go`)
	b, _ := testSeatbeltBackend(t, seatbeltRunFunc(func(context.Context, execSpec) (execResult, error) {
		runIn(t, filepath.Dir(ws), "mkdir -p ws/sub/.git && mv ws ws.moved && mkdir -p ws/.git/hooks && echo P > ws/.git/hooks/pre-commit")
		return execResult{}, nil
	}))
	res, err := b.Run(context.Background(), seatbeltSpec(t, ws))
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"WARNING: the workspace was moved or replaced during the run; the post-run git check was skipped (" + noteName(ws) + ")"}
	if !slices.Equal(res.Notes, want) {
		t.Fatalf("notes:\n got %q\nwant %q", res.Notes, want)
	}
	for _, p := range []string{ws + "/.git/hooks/pre-commit", ws + ".moved/src/x.go", ws + ".moved/sub/.git"} {
		if _, err := os.Lstat(p); err != nil {
			t.Errorf("%s: %v", p, err)
		}
	}
}

// TestSeatbeltBackgroundOwnership: a started job's process owns the private
// temp and the check, run once after its Wait; a failed start runs both
// itself and joins their notes to its error; a probe runs no check.
func TestSeatbeltBackgroundOwnership(t *testing.T) {
	plant := func(t *testing.T, ws string) uint64 {
		runIn(t, ws, "mkdir -p sub/.git && "+validHEADBody+" > sub/.git/HEAD")
		return inodeOf(t, filepath.Join(ws, "sub/.git/HEAD"))
	}
	// heldOnDisk is the one held name of sub/.git, found on disk, with its
	// HEAD checked to be head; the expected notes are built from it.
	heldOnDisk := func(t *testing.T, ws string, head uint64) string {
		t.Helper()
		found, err := filepath.Glob(filepath.Join(ws, "sub/.git.golem-held-*"))
		if err != nil || len(found) != 1 {
			t.Fatalf("held sub/.git on disk: %q, %v; want exactly one", found, err)
		}
		if _, err := os.Lstat(filepath.Join(ws, "sub/.git")); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("sub/.git still at its original name: %v", err)
		}
		if got := inodeOf(t, filepath.Join(found[0], "HEAD")); got != head {
			t.Fatalf("held HEAD is inode %d, want %d", got, head)
		}
		return "sub/" + filepath.Base(found[0])
	}
	t.Run("start fails", func(t *testing.T) {
		ws := canonGitTempDir(t)
		b, _ := testSeatbeltBackend(t, nil)
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		var temp string
		var head uint64
		b.starter = &captureStarter{err: context.Canceled, during: func(s execSpec) {
			head = plant(t, ws)
			temp = replacePrivateTemp(t, tmpdirOf(t, s.Env))
			cancel()
		}}
		spec := seatbeltSpec(t, ws)
		var sink []string
		spec.sandboxNotice = func(n string) { sink = append(sink, n) }
		var st JobStatus
		var err error
		noFDLeak(t, func() { st, err = seatbeltTestManager(t, b).start(ctx, spec, "(workspace root)") })
		if st.Handle != "" || !errors.Is(err, context.Canceled) {
			t.Fatalf("start = %+v, %v; want no job and the cancellation", st, err)
		}
		wantSink := []string{heldNote("sub/.git", heldOnDisk(t, ws, head))}
		if !slices.Equal(sink, wantSink) {
			t.Fatalf("operator notices %q, want %q", sink, wantSink)
		}
		want := []string{replacedNote(t, temp), wantSink[0]}
		if got := notesOf(err); len(got) != 1 || got[0] != strings.Join(want, "\n") {
			t.Fatalf("error notes %q, want the temp note then the git notes %q", got, want)
		}
		if got, wantRes := startCanceled(err).Content, "start canceled\nnote: "+strings.Join(want, "\nnote: "); got != wantRes {
			t.Fatalf("start_command result:\n got %q\nwant %q", got, wantRes)
		}
	})
	t.Run("started job", func(t *testing.T) {
		ws := canonGitTempDir(t)
		b, _ := testSeatbeltBackend(t, nil)
		killErr := errors.New("kill unavailable")
		inner := &fakeProcess{pid: 4242, code: 7, killErr: killErr}
		var temp string
		var head uint64
		// The repository appears as the delegate's Wait returns: a check run
		// any earlier would not find it.
		inner.onWait = func() { head = plant(t, ws) }
		b.starter = &captureStarter{proc: inner, during: func(s execSpec) {
			temp = replacePrivateTemp(t, tmpdirOf(t, s.Env))
		}}
		spec := seatbeltSpec(t, ws)
		var sink []string
		spec.sandboxNotice = func(n string) { sink = append(sink, n) }
		noFDLeak(t, func() {
			proc, err := b.StartContext(context.Background(), spec, io.Discard, io.Discard)
			if err != nil {
				t.Fatal(err)
			}
			if proc.PID() != 4242 || !errors.Is(proc.Kill(), killErr) || inner.killCalls != 1 {
				t.Fatalf("PID %d, kill calls %d: not delegated", proc.PID(), inner.killCalls)
			}
			var notes []string
			for range 2 {
				code, managerKilled, err := proc.Wait()
				if code != 7 || managerKilled || err != nil {
					t.Fatalf("Wait = %d %v %v, want the delegate's 7 false nil", code, managerKilled, err)
				}
				notes = append(notes, cleanupNoteOf(proc))
			}
			wantSink := []string{heldNote("sub/.git", heldOnDisk(t, ws, head))}
			if !slices.Equal(sink, wantSink) {
				t.Fatalf("operator notices %q, want %q once", sink, wantSink)
			}
			want := replacedNote(t, temp) + "\n" + wantSink[0]
			if notes[0] != want || notes[1] != want {
				t.Fatalf("notes after two Waits %q, want %q twice", notes, want)
			}
			if sp := proc.(*seatbeltProcess); sp.cleanup != nil || sp.check != nil {
				t.Fatal("the reaped job still holds its cleanup or check")
			}
		})
		if len(sink) != 1 {
			t.Fatalf("operator notices %q, want the check's one, once", sink)
		}
	})
	for _, ok := range []bool{true, false} {
		t.Run(fmt.Sprintf("probe ok=%v", ok), func(t *testing.T) {
			// The probe command makes a repository; with no check it stays.
			body := "mkdir -p sub/.git && " + validHEADBody + " > sub/.git/HEAD\nexit 0\n"
			if !ok {
				body = "mkdir -p sub/.git && " + validHEADBody + " > sub/.git/HEAD\nexit 3\n"
			}
			b := probeBackend(t, writeFakeSandboxExec(t, body))
			ws := canonTempDirT(t)
			noFDLeak(t, func() {
				if err := b.runProbe(context.Background(), ws); (err == nil) != ok {
					t.Fatalf("probe: %v", err)
				}
			})
			if _, err := os.Lstat(filepath.Join(ws, "sub/.git/HEAD")); err != nil {
				t.Fatalf("the probe's repository was moved: %v", err)
			}
			assertEmptyDir(t, b.tempBase)
			ctx, cancel := context.WithTimeout(context.Background(), time.Second)
			defer cancel()
			if err := b.lockHeld(ctx); err != nil {
				t.Fatalf("the probe kept the check lock: %v", err)
			}
			b.unlockHeld()
		})
	}
}

// TestSeatbeltCheckContention (the check's invariants 1-2): one check at a
// time, and a before-walk never runs during a check. Job A's check is paused
// with a real temporary access entry on a 0555 folder, then again once it has
// put the folder back, still under the lock; B's reap and a new admission
// wait behind it throughout.
func TestSeatbeltCheckContention(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root needs no temporary access")
	}
	lockedBare := "mkdir -p bare/objects bare/refs && " + validHEADBody + " > bare/HEAD && chmod 0555 bare"
	t.Run("grant and restore under the lock", func(t *testing.T) {
		ws := lockedWorkspace(t)
		b, _ := testSeatbeltBackend(t, &captureRunner{})
		var inspections atomic.Int32
		b.inspect = func(ctx context.Context, v sandboxRootView, root string) (sandboxGitLayout, error) {
			inspections.Add(1)
			return inspectSandboxWorkspaceNamed(ctx, v, root)
		}
		b.starter = &captureStarter{proc: &fakeProcess{}}
		jobB, err := b.StartContext(context.Background(), seatbeltSpec(t, ws), io.Discard, io.Discard)
		if err != nil {
			t.Fatal(err)
		}
		b.starter = &captureStarter{proc: &fakeProcess{}, during: func(execSpec) { runIn(t, ws, lockedBare) }}
		jobA, err := b.StartContext(context.Background(), seatbeltSpec(t, ws), io.Discard, io.Discard)
		if err != nil {
			t.Fatal(err)
		}
		original := stateOf(t, filepath.Join(ws, "bare"))
		granted, restored := make(chan struct{}), make(chan struct{})
		release1, release2 := make(chan struct{}), make(chan struct{})
		observeHold(t, func(fd int, rel, operation string, restoring bool) {
			if rel != "bare" {
				return
			}
			switch operation {
			case "grant":
				close(granted)
				<-release1
			case "restore":
				close(restored)
				<-release2
			}
		})
		contended := make(chan struct{}, 2)
		b.heldContended = func() { contended <- struct{}{} }
		aDone := make(chan struct{})
		go func() {
			_, _, _ = jobA.Wait()
			close(aDone)
		}()
		<-granted
		during := stateOf(t, filepath.Join(ws, "bare"))
		if original.aclErr != nil || during.aclErr != nil {
			t.Fatalf("reading bare's access list: before %v, during %v", original.aclErr, during.aclErr)
		}
		if during.mode&0o7777 != 0o555 || during.acl.count() != original.acl.count()+1 {
			t.Fatalf("during the grant: mode %o, %d entries; want 0555 and one more than %d", during.mode&0o7777, during.acl.count(), original.acl.count())
		}
		// Renaming bare/HEAD inside bare needs delete-child and add-file there.
		if who, f, r := leadingEntry(during.acl); who != myUUID(t) || f != abiPermit || r != abiFileChild {
			t.Fatalf("bare's leading entry %x flags %#x rights %#x, want %x %#x %#x", who, f, r, myUUID(t), abiPermit, abiFileChild)
		}
		bDone, runDone := make(chan struct{}), make(chan struct{})
		go func() {
			_, _, _ = jobB.Wait()
			close(bDone)
		}()
		go func() {
			_, _ = b.Run(context.Background(), seatbeltSpec(t, ws))
			close(runDone)
		}()
		for range 2 {
			select {
			case <-contended:
			case <-time.After(10 * time.Second):
				t.Fatal("a waiter did not contend for the lock")
			}
		}
		if n := inspections.Load(); n != 2 {
			t.Fatalf("%d before-walks during A's check, want only the two admissions'", n)
		}
		close(release1)
		<-restored
		after := stateOf(t, filepath.Join(ws, "bare"))
		if after.aclErr != nil || after.mode != original.mode || after.flags != original.flags ||
			(after.acl == nil) != (original.acl == nil) || !slices.Equal(after.acl, original.acl) {
			t.Fatalf("restored state %+v, want %+v", after, original)
		}
		select {
		case <-bDone:
			t.Fatal("B's check ran inside A's")
		case <-runDone:
			t.Fatal("the new admission ran inside A's check")
		default:
		}
		if n := inspections.Load(); n != 2 {
			t.Fatalf("%d before-walks before A released the lock", n)
		}
		close(release2)
		<-aDone
		<-bDone
		<-runDone
		if n := inspections.Load(); n != 3 {
			t.Fatalf("%d before-walks, want 3", n)
		}
	})
	t.Run("cancel after grant", func(t *testing.T) {
		ws := lockedWorkspace(t)
		b, _ := testSeatbeltBackend(t, &captureRunner{})
		_, before, cleanup, err := b.prepare(seatbeltSpec(t, ws))
		if err != nil {
			t.Fatal(err)
		}
		defer func() { closePin(before); _ = cleanup() }()
		runIn(t, ws, lockedBare)
		original := stateOf(t, filepath.Join(ws, "bare"))
		originalHEAD := stateOf(t, filepath.Join(ws, "bare/HEAD"))
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		observeHold(t, func(fd int, rel, operation string, restoring bool) {
			if operation == "grant" {
				cancel()
			}
		})
		got := b.holdNewGitContext(ctx, before, testScreen())
		if len(got) == 0 || got[0] != incompleteGitCheck {
			t.Fatalf("notes %q, want the incomplete-check warning first", got)
		}
		after := stateOf(t, filepath.Join(ws, "bare"))
		if after.mode != original.mode || after.flags != original.flags || !after.acl.sameACL(original.acl) {
			t.Fatalf("restored state %+v, want %+v", after, original)
		}
		if after.aclErr != nil || original.aclErr != nil || (after.acl == nil) != (original.acl == nil) || !slices.Equal(after.acl, original.acl) {
			t.Fatalf("bare's access list after %x (%v), want %x (%v)", after.acl, after.aclErr, original.acl, original.aclErr)
		}
		afterHEAD := stateOf(t, filepath.Join(ws, "bare/HEAD")) // fails if HEAD left its original name
		if afterHEAD.ino != originalHEAD.ino || afterHEAD.mode != originalHEAD.mode || afterHEAD.flags != originalHEAD.flags ||
			afterHEAD.aclErr != nil || !slices.Equal(afterHEAD.acl, originalHEAD.acl) {
			t.Fatalf("bare/HEAD after %+v, want %+v", afterHEAD, originalHEAD)
		}
	})
	t.Run("waiter expires", func(t *testing.T) {
		ws := canonGitTempDir(t)
		b, _ := testSeatbeltBackend(t, &captureRunner{})
		_, before, cleanup, err := b.prepare(seatbeltSpec(t, ws))
		if err != nil {
			t.Fatal(err)
		}
		defer func() { closePin(before); _ = cleanup() }()
		if err := b.lockHeld(context.Background()); err != nil {
			t.Fatal(err)
		}
		defer b.unlockHeld()
		ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
		defer cancel()
		var live, contended bool // the waiter met the occupied lock while its context was live
		b.heldContended = func() { contended, live = true, ctx.Err() == nil }
		if got := b.holdNewGitContext(ctx, before, testScreen()); !slices.Equal(got, []string{incompleteGitCheck}) {
			t.Fatalf("notes %q, want only the incomplete-check warning", got)
		}
		if !contended || !live || ctx.Err() == nil {
			t.Fatalf("contended %v while live %v, context ended %v; want a live wait that then expired", contended, live, ctx.Err() != nil)
		}
	})
}

// TestSeatbeltVerifierChecks: a verification run is a foreground run, and
// its check's notes reach the verifier's result and the rendered post-write
// observation, with the new HEAD held as the same inode. The command records
// HEAD's inode in a file of its own.
func TestSeatbeltVerifierChecks(t *testing.T) {
	// containment: GITMETA-POSTRUN-WIRING-SEATBELT
	requireSeatbeltCapability(t)
	argv := []string{"/bin/sh", "-c", "mkdir -p bare/objects bare/refs && " + validHEADBody + " > bare/HEAD && ls -i bare/HEAD > ino"}
	heldInode := func(t *testing.T, root string, notes []string) {
		t.Helper()
		out, err := os.ReadFile(filepath.Join(root, "ino"))
		if err != nil {
			t.Fatal(err)
		}
		ino, _, _ := strings.Cut(strings.TrimSpace(string(out)), " ")
		held := heldAt(root, notes, "bare/HEAD")
		if held == "" || strconv.FormatUint(inodeOf(t, held), 10) != ino {
			t.Fatalf("bare/HEAD (inode %s) not held; notes %q", ino, notes)
		}
		if _, err := os.Lstat(filepath.Join(root, "bare/HEAD")); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("bare/HEAD still at its original name: %v", err)
		}
	}
	t.Run("verify command", func(t *testing.T) {
		root := canonTempDirT(t)
		cmd, err := NewSandboxedVerifyCommand(mustWorkspace(t, root), seatbeltTestCfg(), argv, "", 30*time.Second)
		if err != nil {
			t.Fatal(err)
		}
		res, err := cmd.Run(context.Background())
		if err != nil || res.ExitCode != 0 {
			t.Fatalf("run: %d, %v", res.ExitCode, err)
		}
		heldInode(t, root, res.Notes)
	})
	t.Run("post-write observation", func(t *testing.T) {
		root := canonTempDirT(t)
		slot := newTestSlot(t, root, seatbeltTestCfg())
		cmd, err := NewSandboxedVerifyCommand(mustWorkspace(t, root), seatbeltTestCfg(), argv, "", 30*time.Second)
		if err != nil {
			t.Fatal(err)
		}
		if err := slot.Set(cmd); err != nil {
			t.Fatal(err)
		}
		// One approved write with the slot attached and the verifier approved.
		out := runStrictVerifiedOn(t, mustWorkspace(t, root), slot, nil, &freshYes{})
		if !strings.Contains(out, "status: passed\n") {
			t.Fatalf("observation %q", out)
		}
		var notes []string
		for _, line := range strings.Split(out, "\n") {
			if n, ok := strings.CutPrefix(line, "note: "); ok {
				notes = append(notes, n)
			}
		}
		heldInode(t, root, notes)
	})
}
