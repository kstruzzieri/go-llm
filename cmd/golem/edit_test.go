package main

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// editRunCall records one invocation of the injected runner.
type editRunCall struct {
	ctx        context.Context
	name       string
	args       []string
	in, out    *os.File
	errw       *os.File
	seed       string
	fileMode   fs.FileMode
	parentMode fs.FileMode
}

// newEditFixture builds a ttyGoalEditor over fake ops and an injected runner.
// write, when non-nil, replaces the temp file's content as the "editor" would;
// runErr is returned from the runner after any write.
func newEditFixture(t *testing.T, getenv func(string) string, write *string, runErr error) (*ttyGoalEditor, *[]editRunCall) {
	t.Helper()
	return newEditFixtureIn(t, filepath.Join(t.TempDir(), "golem"), t.TempDir(), getenv, write, runErr)
}

// newEditFixtureIn is newEditFixture with the data dir and workspace root named
// explicitly, for the tests that care where the draft lands.
func newEditFixtureIn(t *testing.T, dataDir, root string, getenv func(string) string,
	write *string, runErr error) (*ttyGoalEditor, *[]editRunCall) {

	t.Helper()
	stdin, stdout := tempDescriptors(t)
	if getenv == nil {
		getenv = func(string) string { return "" }
	}
	calls := &[]editRunCall{}
	e := &ttyGoalEditor{
		stdin: stdin, stdout: stdout, stderr: stdout,
		getenv: getenv,
		ops:    &fakeTermOps{ttys: map[int]bool{int(stdin.Fd()): true, int(stdout.Fd()): true}},
		run: func(ctx context.Context, name string, args []string, in, out, errw *os.File) error {
			t.Helper()
			path := args[len(args)-1]
			seed, err := os.ReadFile(path)
			if err != nil {
				t.Fatalf("runner cannot read the seeded file: %v", err)
			}
			var fileMode, parentMode fs.FileMode
			if st, err := os.Stat(path); err == nil {
				fileMode = st.Mode().Perm()
			}
			if st, err := os.Stat(filepath.Dir(path)); err == nil {
				parentMode = st.Mode().Perm()
			}
			*calls = append(*calls, editRunCall{
				ctx: ctx, name: name, args: args, in: in, out: out, errw: errw,
				seed: string(seed), fileMode: fileMode, parentMode: parentMode,
			})
			if write != nil {
				if werr := os.WriteFile(path, []byte(*write), 0o600); werr != nil {
					t.Fatalf("runner rewrite: %v", werr)
				}
			}
			return runErr
		},
		dataDir: dataDir,
		root:    root,
	}
	return e, calls
}

func TestTTYGoalEditorRemovesEveryArtifact(t *testing.T) {
	// Editors write more than the file they are handed: emacs leaves goal.txt~,
	// vim a .swp. Removing only the primary file left those behind under the
	// data dir holding whatever the user typed.
	dataDir := filepath.Join(t.TempDir(), "golem")
	edited := "the composed goal"
	e, calls := newEditFixtureIn(t, dataDir, t.TempDir(), nil, &edited, nil)

	// The runner also drops a backup beside the draft, as a real editor would.
	base := *calls
	_ = base
	e.run = func(ctx context.Context, name string, args []string, in, out, errw *os.File) error {
		path := args[len(args)-1]
		if err := os.WriteFile(path+"~", []byte("backup of a goal"), 0o600); err != nil {
			t.Fatalf("backup: %v", err)
		}
		return os.WriteFile(path, []byte(edited), 0o600)
	}

	if got, err := e.Compose(context.Background(), "seed"); err != nil || got != edited {
		t.Fatalf("Compose = %q err=%v", got, err)
	}

	entries, err := os.ReadDir(dataDir)
	if err != nil {
		t.Fatalf("read data dir: %v", err)
	}
	if len(entries) != 0 {
		t.Fatalf("data dir still holds %d entries after the edit; artifacts carrying goal text were left behind", len(entries))
	}
}

func TestTTYGoalEditorRefusesADraftInsideTheWorkspace(t *testing.T) {
	// Every other data-dir writer applies this check. With XDG_DATA_HOME
	// pointed inside the repo the draft lands in the workspace as a stray
	// artifact carrying whatever the user typed.
	root := t.TempDir()
	inside := filepath.Join(root, "data", "golem")
	e, calls := newEditFixtureIn(t, inside, root, nil, nil, nil)

	_, err := e.Compose(context.Background(), "seed")
	if err == nil {
		t.Fatal("Compose accepted a draft location inside the workspace")
	}
	if len(*calls) != 0 {
		t.Fatal("the editor was launched before the location was validated")
	}
	// The line names the repair, never the resolved draft path; Error()
	// keeps its text (#917).
	want := "the editor draft would be written inside this workspace; set XDG_DATA_HOME to a folder outside it, or remove the link that leads into it"
	if got := editFailureText(err); got != want || !strings.HasPrefix(err.Error(), "golem: edit dir: ") {
		t.Errorf("line = %q (err %q), want %q", got, err, want)
	}
}

func TestTTYGoalEditorReadsBackThroughAConfinedRoot(t *testing.T) {
	// An arbitrary process runs between the write and the read, so the name is
	// no longer trusted: a symlink planted at it must not be followed out of the
	// per-edit directory.
	secret := filepath.Join(t.TempDir(), "secret.txt")
	if err := os.WriteFile(secret, []byte("not the user's goal"), 0o600); err != nil {
		t.Fatalf("secret: %v", err)
	}
	e, _ := newEditFixture(t, nil, nil, nil)
	e.run = func(ctx context.Context, name string, args []string, in, out, errw *os.File) error {
		path := args[len(args)-1]
		if err := os.Remove(path); err != nil {
			return err
		}
		return os.Symlink(secret, path)
	}

	got, err := e.Compose(context.Background(), "seed")
	if err == nil {
		t.Fatalf("Compose followed the planted symlink and returned %q", got)
	}
	if strings.Contains(got, "not the user's goal") {
		t.Fatalf("content escaped the per-edit directory: %q", got)
	}
}

func TestTTYGoalEditorAcceptsAnAtomicSave(t *testing.T) {
	// vim, emacs and friends write a new file and rename it over the target, so
	// the inode legitimately changes. An os.SameFile check would reject exactly
	// the editors people use.
	edited := "saved atomically"
	e, _ := newEditFixture(t, nil, nil, nil)
	e.run = func(ctx context.Context, name string, args []string, in, out, errw *os.File) error {
		path := args[len(args)-1]
		tmp := path + ".new"
		if err := os.WriteFile(tmp, []byte(edited), 0o600); err != nil {
			return err
		}
		return os.Rename(tmp, path)
	}

	got, err := e.Compose(context.Background(), "seed")
	if err != nil || got != edited {
		t.Fatalf("Compose = %q err=%v, want the atomically saved content", got, err)
	}
}

func TestTTYGoalEditorRejectsANonRegularDraft(t *testing.T) {
	e, _ := newEditFixture(t, nil, nil, nil)
	e.run = func(ctx context.Context, name string, args []string, in, out, errw *os.File) error {
		path := args[len(args)-1]
		if err := os.Remove(path); err != nil {
			return err
		}
		return os.Mkdir(path, 0o700)
	}

	if _, err := e.Compose(context.Background(), "seed"); !errors.Is(err, errEditNotRegular) {
		t.Fatalf("Compose err = %v, want %v", err, errEditNotRegular)
	}
}

func TestTTYGoalEditorAvailability(t *testing.T) {
	stdin, stdout := tempDescriptors(t)
	for _, tc := range []struct {
		name string
		ttys map[int]bool
		want bool
	}{
		{"both terminals", map[int]bool{int(stdin.Fd()): true, int(stdout.Fd()): true}, true},
		{"stdin only", map[int]bool{int(stdin.Fd()): true}, false},
		{"stdout only", map[int]bool{int(stdout.Fd()): true}, false},
		{"neither", map[int]bool{}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := &ttyGoalEditor{stdin: stdin, stdout: stdout, ops: &fakeTermOps{ttys: tc.ttys}}
			if got := e.Available(); got != tc.want {
				t.Fatalf("Available = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestResolveEditor(t *testing.T) {
	env := func(m map[string]string) func(string) string {
		return func(k string) string { return m[k] }
	}
	for _, tc := range []struct {
		name     string
		env      map[string]string
		wantName string
		wantArgs []string
	}{
		{"VISUAL wins", map[string]string{"VISUAL": "vim -u NONE", "EDITOR": "nano"}, "vim", []string{"-u", "NONE"}},
		{"EDITOR with args", map[string]string{"EDITOR": "code -w"}, "code", []string{"-w"}},
		{"whitespace VISUAL skipped", map[string]string{"VISUAL": "   ", "EDITOR": "nano"}, "nano", nil},
		{"whitespace both skipped", map[string]string{"VISUAL": " \t ", "EDITOR": "  "}, defaultEditorCommand, nil},
		{"empty environment", nil, defaultEditorCommand, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			name, args := resolveEditor(env(tc.env))
			if name != tc.wantName {
				t.Fatalf("name = %q, want %q", name, tc.wantName)
			}
			if len(args) != len(tc.wantArgs) {
				t.Fatalf("args = %q, want %q", args, tc.wantArgs)
			}
			for i := range args {
				if args[i] != tc.wantArgs[i] {
					t.Fatalf("args = %q, want %q", args, tc.wantArgs)
				}
			}
		})
	}
}

func TestTTYGoalEditorComposeSeedsRunsAndReturns(t *testing.T) {
	edited := "the edited goal\nwith a second line\n"
	getenv := func(k string) string {
		if k == "VISUAL" {
			return "fakeed --wait"
		}
		return ""
	}
	e, calls := newEditFixture(t, getenv, &edited, nil)
	got, err := e.Compose(context.Background(), "seed text")
	if err != nil || got != edited {
		t.Fatalf("Compose = %q err=%v, want the edited content", got, err)
	}
	if len(*calls) != 1 {
		t.Fatalf("runner invoked %d times, want 1", len(*calls))
	}
	c := (*calls)[0]
	if c.name != "fakeed" || len(c.args) != 2 || c.args[0] != "--wait" {
		t.Fatalf("runner argv = %q %q, want fakeed [--wait <path>]", c.name, c.args)
	}
	if c.seed != "seed text" {
		t.Fatalf("seeded content = %q, want %q", c.seed, "seed text")
	}
	if c.in != e.stdin || c.out != e.stdout || c.errw != e.stderr {
		t.Fatal("the runner must inherit the editor's real stdin/stdout/stderr")
	}
	if c.fileMode != 0o600 {
		t.Fatalf("temp file mode = %o, want 0600", c.fileMode)
	}
	if c.parentMode != 0o700 {
		t.Fatalf("temp parent mode = %o, want 0700", c.parentMode)
	}
	if _, err := os.Stat(c.args[len(c.args)-1]); !os.IsNotExist(err) {
		t.Fatalf("temp file not removed after Compose (stat err = %v)", err)
	}
}

func TestTTYGoalEditorComposeRunnerErrorRemovesTheFile(t *testing.T) {
	boom := errors.New("exit status 3")
	e, calls := newEditFixture(t, nil, nil, boom)
	got, err := e.Compose(context.Background(), "")
	if !errors.Is(err, boom) || got != "" {
		t.Fatalf("Compose = %q err=%v, want the runner error and no goal", got, err)
	}
	path := (*calls)[0].args[len((*calls)[0].args)-1]
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("temp file not removed after a runner error (stat err = %v)", err)
	}
}

func TestTTYGoalEditorComposeEmptyContent(t *testing.T) {
	empty := ""
	e, _ := newEditFixture(t, nil, &empty, nil)
	got, err := e.Compose(context.Background(), "seed")
	if err != nil || got != "" {
		t.Fatalf("Compose = %q err=%v, want no goal for empty content", got, err)
	}
}

func TestTTYGoalEditorComposeCeiling(t *testing.T) {
	t.Run("exactly the ceiling", func(t *testing.T) {
		content := strings.Repeat("a", maxGoalBytes)
		e, _ := newEditFixture(t, nil, &content, nil)
		got, err := e.Compose(context.Background(), "")
		if err != nil || len(got) != maxGoalBytes {
			t.Fatalf("Compose len=%d err=%v, want exactly maxGoalBytes accepted", len(got), err)
		}
	})
	t.Run("one byte over", func(t *testing.T) {
		content := strings.Repeat("a", maxGoalBytes+1)
		e, _ := newEditFixture(t, nil, &content, nil)
		got, err := e.Compose(context.Background(), "")
		if !errors.Is(err, errEditTooLarge) || got != "" {
			t.Fatalf("Compose len=%d err=%v, want errEditTooLarge and no goal", len(got), err)
		}
	})
}

func TestTTYGoalEditorComposePassesContext(t *testing.T) {
	type ctxKey struct{}
	ctx := context.WithValue(context.Background(), ctxKey{}, "marker")
	e, calls := newEditFixture(t, nil, nil, nil)
	if _, err := e.Compose(ctx, ""); err != nil {
		t.Fatalf("Compose: %v", err)
	}
	if got := (*calls)[0].ctx.Value(ctxKey{}); got != "marker" {
		t.Fatal("the caller's context must reach the runner")
	}
}

func TestEditCapabilityIsIndependentOfNoEditor(t *testing.T) {
	// -no-editor turns off INLINE line editing; it must not turn off /edit,
	// which is a different question (external composition). The two decisions
	// are made by different code with different inputs, and this pins that:
	// for one config on real terminals, selection declines the editor while
	// the /edit capability still reports available.
	//
	// Scope note: this covers the seam, not main.go's wiring line. A refactor
	// that moved the ttyGoalEditor construction inside an `if !f.noEditor`
	// branch would still remove /edit for -no-editor users without failing
	// here; ttyGoalEditor has no access to the flag, so that is the only
	// remaining way to break it.
	stdin, stdout := tempDescriptors(t)
	ops := &fakeTermOps{ttys: map[int]bool{int(stdin.Fd()): true, int(stdout.Fd()): true}}
	cfg := inputConfig{
		Stdin: stdin, Stdout: stdout,
		NoEditor: true,
		Getenv:   func(string) string { return "" },
		Ops:      ops,
	}
	if selectsEditor("linux", cfg) {
		t.Fatal("-no-editor must decline the inline editor")
	}
	e := &ttyGoalEditor{stdin: stdin, stdout: stdout, ops: ops}
	if !e.Available() {
		t.Fatal("/edit must stay available under -no-editor on real terminals")
	}
}

// TestEditorExitHelper is not a test. Re-executed with GOLEM_EDITOR_EXIT set,
// it exits with status 3, as a failed editor would.
func TestEditorExitHelper(t *testing.T) {
	if os.Getenv("GOLEM_EDITOR_EXIT") == "" {
		return
	}
	os.Exit(3)
}

// TestEditNamesEditor: /edit names an editor that could not start by its
// name, quoted once, and a failed editor by its exit status, never either
// error's text (#917).
func TestEditNamesEditor(t *testing.T) {
	const name = "vi\u0301\u0302\u0303"
	if quotedField(name) == fmt.Sprintf("%q", name) {
		t.Fatal("the fixture must tell quotedField from Go quoting")
	}
	cmd := exec.Command(os.Args[0], "-test.run=^TestEditorExitHelper$")
	cmd.Env = append(os.Environ(), "GOLEM_EDITOR_EXIT=1")
	exitErr := cmd.Run()
	var exit *exec.ExitError
	if !errors.As(exitErr, &exit) || exit.ExitCode() != 3 {
		t.Fatalf("helper = %v, want exit status 3", exitErr)
	}
	for _, tc := range []struct {
		name string
		err  error
		want string
	}{
		{"not started", &editorStartError{name: name, cause: &exec.Error{Name: hostileText, Err: exec.ErrNotFound}}, "edit failed: editor " + quotedField(name) + " could not be started\n"},
		{"exit status", fmt.Errorf("%s: %w", hostileText, exitErr), "edit failed: the editor exited with status 3\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sess := &replSession{goalEditor: &fakeGoalEditor{available: true, err: tc.err}}
			var out strings.Builder
			if forced, exit := dispatchSlash(t.Context(), &out, sess, "/edit"); forced != "" || exit {
				t.Fatalf("/edit returned forced=%q exit=%v", forced, exit)
			}
			assertNoHostile(t, out.String())
			if out.String() != tc.want {
				t.Errorf("/edit = %q, want %q", out.String(), tc.want)
			}
		})
	}
}

func TestEditorAbsolutePathLaunchFailure(t *testing.T) {
	for _, tc := range []struct {
		name   string
		create bool
	}{
		{"missing", false},
		{"non-executable", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			editor := filepath.Join(t.TempDir(), "editor.exe")
			if tc.create {
				if err := os.WriteFile(editor, []byte("not an executable"), 0o600); err != nil {
					t.Fatal(err)
				}
			}

			in, out := tempDescriptors(t)
			err := runEditorProcess(t.Context(), editor, nil, in, out, out)
			if err == nil {
				t.Fatal("editor unexpectedly started")
			}
			if want := "editor " + cappedQuotedField(editor) + " could not be started"; editFailureText(err) != want {
				t.Errorf("line = %q, want %q", editFailureText(err), want)
			}
			cause := errors.Unwrap(err)
			if cause == nil || err.Error() != cause.Error() {
				t.Errorf("launch error %q must preserve its original error and text", err)
			}
		})
	}
}

func TestEditorCanceledBeforeLaunch(t *testing.T) {
	editor, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	err = runEditorProcess(ctx, editor, []string{"-test.run=^$"}, nil, nil, nil)
	if err != context.Canceled || editFailureText(err) != "interrupted" {
		t.Errorf("canceled launch = %v, line %q", err, editFailureText(err))
	}
}
