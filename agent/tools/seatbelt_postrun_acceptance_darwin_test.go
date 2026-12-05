//go:build darwin

package tools

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/kstruzzieri/go-llm/agent"
	"golang.org/x/sys/unix"
)

// seatbeltPostRunWorkspace starts with a real outer repository, no Git
// templates or user configuration, and one ordinary file whose contents must
// survive. Commands run under real Seatbelt with the host's Command Line
// Tools declared, since /usr/bin/git is a shim that resolves them, and with a
// stand-in home.
func seatbeltPostRunWorkspace(t *testing.T) (root string, cfg SandboxConfig) {
	t.Helper()
	root = canonGitTempDir(t)
	cfg = seatbeltPostRunCfg(t, root)
	runIn(t, root, "git init -q --template= && echo hi > a.txt")
	return root, cfg
}

// seatbeltPostRunCfg is the Seatbelt policy for a workspace at root, with
// isolated Git configuration, a Git ceiling just above root and the C locale.
func seatbeltPostRunCfg(t *testing.T, root string) SandboxConfig {
	t.Helper()
	requireSeatbeltCapability(t)
	dev, err := ActiveDeveloperDirectory(context.Background())
	if errors.Is(err, errors.ErrUnsupported) && os.Getenv("GO_LLM_REQUIRE_SEATBELT") != "1" {
		t.Skip(err)
	}
	if err != nil {
		t.Fatal(err)
	}
	standInHome(t)
	t.Setenv("GIT_CONFIG_GLOBAL", "/dev/null")
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	t.Setenv("GIT_CEILING_DIRECTORIES", filepath.Dir(root))
	t.Setenv("LC_ALL", "C")
	return SandboxConfig{Runtime: SandboxRuntimeSeatbelt, DeveloperDirectory: dev}
}

// beforeExit returns a shell suffix that, once the command's fixture is
// made, reports ready and waits, bounded, for release. A coordinator runs
// snap once the command is ready and then releases it, so snap sees the
// fixture before the post-run check can move it. wait returns when the
// coordinator is done; snap must report failures with t.Errorf.
func beforeExit(t *testing.T, root string, snap func()) (suffix string, wait func()) {
	t.Helper()
	for _, marker := range []string{".ready", ".release"} { // an earlier command's
		if err := os.Remove(filepath.Join(root, marker)); err != nil && !errors.Is(err, fs.ErrNotExist) {
			t.Fatal(err)
		}
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		defer func() {
			if err := os.WriteFile(filepath.Join(root, ".release"), nil, 0o600); err != nil {
				t.Errorf("release: %v", err)
			}
		}()
		for deadline := time.Now().Add(30 * time.Second); ; time.Sleep(10 * time.Millisecond) {
			if _, err := os.Lstat(filepath.Join(root, ".ready")); err == nil {
				snap()
				return
			}
			if time.Now().After(deadline) {
				t.Errorf("the command never reported ready")
				return
			}
		}
	}()
	wait = func() { <-done }
	t.Cleanup(wait)
	return " && : > .ready && " + waitRelease, wait
}

// waitRelease is the shell that waits, bounded, for the coordinator's
// release at the workspace path: Seatbelt allows by path, so a command whose
// workspace was moved away can still see the release there. It fails unless
// it saw the release, so a command never released cannot finish as a
// success with its fixture still to come.
const waitRelease = `{ i=0; while [ ! -e "$PWD/.release" ] && [ "$i" -lt 600 ]; do sleep 0.05; i=$((i+1)); done; [ -e "$PWD/.release" ]; }`

// lstatID is entryIDOf without the test failure, for a coordinator.
func lstatID(p string) (gitEntryID, error) {
	fi, err := os.Lstat(p)
	if err != nil {
		return gitEntryID{}, err
	}
	st := fi.Sys().(*syscall.Stat_t)
	return gitEntryID{Dev: uint64(st.Dev), Ino: uint64(st.Ino), Mode: fi.Mode().Type()}, nil
}

// requireHeldOnDisk requires, before any note is read, that the original
// name is gone and that dir holds exactly one held entry: the original
// object, by identity. It returns that entry's path.
func requireHeldOnDisk(t *testing.T, original string, want gitEntryID) string {
	t.Helper()
	if _, err := os.Lstat(original); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("original %s: %v, want absent", original, err)
	}
	dir := filepath.Dir(original)
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var held []string
	for _, e := range entries {
		// A volume without extended attributes (FAT) keeps a file's in an
		// AppleDouble companion, ._name, that a rename moves with it.
		if strings.Contains(e.Name(), ".golem-held-") && !strings.HasPrefix(e.Name(), "._") {
			held = append(held, e.Name())
		}
	}
	if len(held) != 1 {
		t.Fatalf("held entries in %s: %q, want one", dir, held)
	}
	if got := entryIDOf(t, filepath.Join(dir, held[0])); got != want {
		t.Fatalf("held %s is %+v, want the original %+v", held[0], got, want)
	}
	return filepath.Join(dir, held[0])
}

// seatbeltHeld runs shell through seatbeltGit, taking the identities of rels
// (new metadata, workspace-relative, the outermost last and the others
// inside it) before the command exits. On disk, before any note is read,
// each must be gone from its name and held by identity, the inner ones
// inside the held outermost; then the notes must name exactly those holds.
// It returns the run ID.
func seatbeltHeld(t *testing.T, cfg SandboxConfig, root, shell string, rels ...string) string {
	t.Helper()
	ids := make([]gitEntryID, len(rels))
	var snapErr error
	suffix, wait := beforeExit(t, root, func() {
		for i, rel := range rels {
			if ids[i], snapErr = lstatID(filepath.Join(root, rel)); snapErr != nil {
				return
			}
		}
	})
	notes, _ := seatbeltGit(t, cfg, root, "/bin/sh", "-c", shell+suffix)
	wait()
	if snapErr != nil {
		t.Fatalf("before exit: %v", snapErr)
	}
	last := len(rels) - 1
	held := make([]string, len(rels))
	held[last] = requireHeldOnDisk(t, filepath.Join(root, rels[last]), ids[last])
	for i, rel := range rels[:last] {
		inner, ok := strings.CutPrefix(rel, rels[last]+"/")
		if !ok {
			t.Fatalf("%s is not inside %s", rel, rels[last])
		}
		held[i] = requireHeldOnDisk(t, filepath.Join(held[last], inner), ids[i])
	}
	id := requireGitHolds(t, root, notes, rels)
	for i, rel := range rels {
		if want := filepath.Base(rel) + ".golem-held-" + id; filepath.Base(held[i]) != want {
			t.Fatalf("held %s on disk, the notes name %s", held[i], want)
		}
	}
	return id
}

// requireFolds requires dir's volume to be APFS that folds case, proven by
// statfs and stat. Without GO_LLM_REQUIRE_SEATBELT a case-sensitive volume
// skips.
func requireFolds(t *testing.T, dir string) {
	t.Helper()
	var sfs unix.Statfs_t
	if err := unix.Statfs(dir, &sfs); err != nil {
		t.Fatal(err)
	}
	if fstype := unix.ByteSliceToString(sfs.Fstypename[:]); fstype != "apfs" {
		t.Fatalf("%s is on %q, want APFS", dir, fstype)
	}
	if volumeFolds(t, dir) {
		return
	}
	if os.Getenv("GO_LLM_REQUIRE_SEATBELT") == "1" {
		t.Fatalf("%s is not on a case-folding volume", dir)
	}
	t.Skip("the temporary volume is case-sensitive")
}

// seatbeltGit runs argv through an approved public run_command under real
// Seatbelt and requires it to succeed; it returns the Golem notes and the
// command's own stdout, parsed apart.
func seatbeltGit(t *testing.T, cfg SandboxConfig, root string, argv ...string) (notes []string, stdout string) {
	t.Helper()
	operator, result, model := postRunGitCommand(t, context.Background(), cfg, root, nil, argv...)
	return postRunSucceeded(t, argv, operator, result, model)
}

func TestSeatbeltPostRunGitAcceptance(t *testing.T) {
	// containment: GITMETA-POSTRUN-WIRING-SEATBELT
	root, cfg := seatbeltPostRunWorkspace(t)
	outer := entryIDOf(t, filepath.Join(root, ".git"))
	outerHEAD := entryIDOf(t, filepath.Join(root, ".git/HEAD"))

	id := seatbeltHeld(t, cfg, root, "/usr/bin/git init --bare -q --template= sub", "sub/HEAD")
	if got := gitDirAt(t, root, "sub"); got != ".git" {
		t.Fatalf("host git inside held bare repo finds %q, want outer .git", got)
	}

	// The profile refuses a .git entry at any depth, so a checkout made in
	// place fails during the run and leaves nothing to hold.
	seatbeltRefused(t, cfg, root, "/usr/bin/git", "init", "-q", "--template=", "direct")
	if _, err := os.Lstat(filepath.Join(root, "direct/.git")); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("direct checkout left .git: %v", err)
	}

	// A checkout made in the private temp and moved in is held, inner HEAD
	// first; so is a bare layout that arrives the same way.
	seatbeltHeld(t, cfg, root, `git init -q --template= "$TMPDIR/c" && mv "$TMPDIR/c" inner`, "inner/.git/HEAD", "inner/.git")
	seatbeltHeld(t, cfg, root, `git init -q --bare --template= "$TMPDIR/b" && mv "$TMPDIR/b" tbare`, "tbare/HEAD")
	for _, rel := range []string{"inner", "tbare"} {
		if got := gitDirAt(t, root, rel); got != ".git" {
			t.Fatalf("host git in %s finds %q, want outer .git", rel, got)
		}
	}

	notes, listing := seatbeltGit(t, cfg, root, "/bin/ls")
	if len(notes) != 0 || !slices.Contains(strings.Fields(listing), "a.txt") {
		t.Fatalf("ls: notes %q, output %q", notes, listing)
	}

	head := filepath.Join(root, "sub/HEAD")
	if err := os.Rename(head+".golem-held-"+id, head); err != nil {
		t.Fatal(err)
	}
	if got := gitDirAt(t, root, "sub"); got != "sub" {
		t.Fatalf("host git in the restored bare repo finds %q, want sub", got)
	}

	notes, status := seatbeltGit(t, cfg, root, "/usr/bin/git", "status", "--short")
	if len(notes) != 0 || !strings.Contains(status, "?? a.txt") {
		t.Fatalf("git status: notes %q, output %q", notes, status)
	}
	if entryIDOf(t, filepath.Join(root, ".git")) != outer || entryIDOf(t, filepath.Join(root, ".git/HEAD")) != outerHEAD {
		t.Fatal("outer repository identity changed")
	}
	if b, err := os.ReadFile(filepath.Join(root, "a.txt")); err != nil || string(b) != "hi\n" {
		t.Fatalf("ordinary file contents %q, err %v", b, err)
	}
}

// TestSeatbeltPostRunMovedCheckout moves a baseline checkout aside and puts a
// replacement, made in the private temp, at its old location: the baseline
// keeps its identity and the replacement is held.
func TestSeatbeltPostRunMovedCheckout(t *testing.T) {
	// containment: GITMETA-POSTRUN-WIRING-SEATBELT
	root, cfg := seatbeltPostRunWorkspace(t)
	runIn(t, root, "git init -q --template= nested")
	before := entryIDOf(t, filepath.Join(root, "nested/.git"))
	beforeHEAD := entryIDOf(t, filepath.Join(root, "nested/.git/HEAD"))
	seatbeltHeld(t, cfg, root, `mv nested saved && git init -q --template= "$TMPDIR/c" && mv "$TMPDIR/c" nested`,
		"nested/.git/HEAD", "nested/.git")
	if entryIDOf(t, filepath.Join(root, "saved/.git")) != before || entryIDOf(t, filepath.Join(root, "saved/.git/HEAD")) != beforeHEAD {
		t.Fatal("relocated baseline repository changed identity")
	}
	if got := gitDirAt(t, root, "saved"); got != "saved/.git" {
		t.Fatalf("host git in the relocated baseline finds %q, want saved/.git", got)
	}
	if got := gitDirAt(t, root, "nested"); got != ".git" {
		t.Fatalf("host git in the replacement checkout finds %q, want outer .git", got)
	}
}

// TestSeatbeltPostRunNames: on a volume that folds, git's names are found as
// the filesystem resolves them. A lowercase head alone tells named lookup
// from comparing listed names; long-s objects and refs sit beside a literal
// HEAD; an uppercase CONFIG lands in a workspace that is itself a git dir.
func TestSeatbeltPostRunNames(t *testing.T) {
	// containment: GITMETA-POSTRUN-WIRING-SEATBELT
	const longS = "\u017f"
	for _, c := range []struct {
		name, make, made, hold string
	}{
		{"lowercase-head", "mkdir -p b/objects b/refs && " + validHEADBody + " > b/head", "b/head", "b/HEAD"},
		{"long-s", "mkdir -p c/object" + longS + " c/ref" + longS + " && " + validHEADBody + " > c/HEAD", "c/HEAD", "c/HEAD"},
	} {
		t.Run(c.name, func(t *testing.T) {
			root, cfg := seatbeltPostRunWorkspace(t)
			requireFolds(t, root)
			var orig gitEntryID
			var snapErr error
			suffix, wait := beforeExit(t, root, func() {
				if orig, snapErr = lstatID(filepath.Join(root, c.made)); snapErr != nil {
					return
				}
				// The listing stores the spelling made: a lowercase head is
				// not also listed as HEAD.
				entries, err := os.ReadDir(filepath.Join(root, filepath.Dir(c.made)))
				if err != nil {
					snapErr = err
					return
				}
				var names []string
				for _, e := range entries {
					names = append(names, e.Name())
				}
				made, hold := filepath.Base(c.made), filepath.Base(c.hold)
				if !slices.Contains(names, made) || (made != hold && slices.Contains(names, hold)) {
					snapErr = fmt.Errorf("stored names %q, want %s and not %s", names, made, hold)
				}
			})
			notes, _ := seatbeltGit(t, cfg, root, "/bin/sh", "-c", c.make+suffix)
			wait()
			if snapErr != nil {
				t.Fatalf("before exit: %v", snapErr)
			}
			requireHeldOnDisk(t, filepath.Join(root, c.made), orig)
			requireGitHolds(t, root, notes, []string{c.hold})
			dir := filepath.Dir(c.made)
			if c.name == "long-s" && entryIDOf(t, filepath.Join(root, dir, "objects")) != entryIDOf(t, filepath.Join(root, dir, "object"+longS)) {
				t.Fatal("objects does not resolve to the long-s spelling")
			}
			if got := gitDirAt(t, root, dir); got != ".git" {
				t.Fatalf("host git in %s finds %q, want outer .git", dir, got)
			}
		})
	}
	t.Run("config-in-administrative-root", func(t *testing.T) {
		parent := canonGitTempDir(t)
		root := filepath.Join(parent, ".GIT")
		if err := os.Mkdir(root, 0o755); err != nil {
			t.Fatal(err)
		}
		cfg := seatbeltPostRunCfg(t, root)
		requireFolds(t, parent)
		runIn(t, root, "mkdir -p objects refs && "+validHEADBody+" > HEAD")
		head := entryIDOf(t, filepath.Join(root, "HEAD"))
		var orig gitEntryID
		var snapErr error
		suffix, wait := beforeExit(t, root, func() { orig, snapErr = lstatID(filepath.Join(root, "CONFIG")) })
		notes, _ := seatbeltGit(t, cfg, root, "/bin/sh", "-c", "echo '[core]' > CONFIG"+suffix)
		wait()
		if snapErr != nil {
			t.Fatalf("before exit: %v", snapErr)
		}
		requireHeldOnDisk(t, filepath.Join(root, "CONFIG"), orig)
		requireGitHolds(t, root, notes, []string{"config"})
		if entryIDOf(t, filepath.Join(root, "HEAD")) != head {
			t.Fatal("the administrative root's HEAD changed")
		}
	})
}

// recordedSeatbelt decorates the real Seatbelt backend so the view it pins
// for the scan, the after-walk and the holder all run through r, in phase
// "walk" until the holder's first rename attempt and "hold" from there.
func recordedSeatbelt(t *testing.T, r *opRecorder) func(*resolvedExecBackend) {
	t.Helper()
	old := heldGitBeforeRename
	heldGitBeforeRename = func(rel string) {
		r.phase = "hold"
		if old != nil {
			old(rel)
		}
	}
	t.Cleanup(func() { heldGitBeforeRename = old })
	return func(b *resolvedExecBackend) {
		sb, ok := b.execBackend.(*seatbeltBackend)
		if !ok { // decorate may run off the test goroutine
			t.Errorf("backend %T, want Seatbelt", b.execBackend)
			return
		}
		sb.inspect = func(ctx context.Context, v sandboxRootView, root string) (sandboxGitLayout, error) {
			pv, ok := v.(*pinRootView)
			if !ok {
				t.Errorf("view %T, want the pinned root view", v)
			} else {
				r.wrap(pv)
			}
			return inspectSandboxWorkspaceNamed(ctx, v, root)
		}
	}
}

// lockedPostRunWorkspace is seatbeltPostRunWorkspace with the lock
// fixtures' teardown registered first.
func lockedPostRunWorkspace(t *testing.T) (root string, cfg SandboxConfig) {
	t.Helper()
	root, cfg = seatbeltPostRunWorkspace(t)
	t.Cleanup(func() {
		_ = exec.Command("chflags", "-R", "nouchg,nouappnd", root).Run()
		_ = exec.Command("chmod", "-RN", root).Run()
		_ = exec.Command("chmod", "-R", "u+rwx", root).Run()
	})
	return root, cfg
}

// TestSeatbeltPostRunNotes: what public foreground run_command delivers. A
// check that stops early, because putting back the lock flag it lifted to
// set a HEAD aside fails, reaches the model with the stop line first
// (section 7.7). A held path that holds a credential value is withheld,
// and the result's final screen summary, for the model alone, counts it. A
// start canceled at admission whose private temp cleanup is refused keeps
// both diagnostics, with no Git note for the operator.
func TestSeatbeltPostRunNotes(t *testing.T) {
	// containment: GITMETA-POSTRUN-WIRING-SEATBELT
	t.Run("stopped", seatbeltStoppedNotes)
	t.Run("screened-path", func(t *testing.T) {
		root, cfg := seatbeltPostRunWorkspace(t)
		if err := os.WriteFile(filepath.Join(root, ".env"), []byte(screenEnvFile), 0o600); err != nil {
			t.Fatal(err)
		}
		var made gitEntryID
		var snapErr error
		suffix, wait := beforeExit(t, root, func() { made, snapErr = lstatID(filepath.Join(root, screenEnvValue, "HEAD")) })
		argv := []string{"/bin/sh", "-c", bareRepo(screenEnvValue) + suffix}
		operator, result, model := postRunGitCommand(t, context.Background(), cfg, root, nil, argv...)
		wait()
		if snapErr != nil {
			t.Fatalf("before exit: %v", snapErr)
		}
		held := requireHeldOnDisk(t, filepath.Join(root, screenEnvValue, "HEAD"), made)
		id := strings.TrimPrefix(filepath.Base(held), "HEAD.golem-held-")
		if model != result {
			t.Fatalf("the model received %q, Invoke returned %q", model, result)
		}
		p := parsePostRunResult(t, result)
		if p.exitLine != "exit code: 0" {
			t.Fatalf("command did not complete successfully: %s", result)
		}
		hold := "WARNING: held back new git metadata at " + withheldPath + " (its name now ends in .golem-held-" + id + "; rename it back to restore)"
		if !slices.Equal(operator, []string{hold}) {
			t.Fatalf("operator notes %q, want the withheld hold alone", operator)
		}
		// The hold names the value twice, as its path and its held name.
		if want := []string{"credential screen: 2 match(es) withheld from output (credential_path)", hold}; !slices.Equal(p.notes, want) {
			t.Fatalf("result notes %q, want %q", p.notes, want)
		}
		if strings.Contains(result, screenEnvValue) {
			t.Fatalf("the result shows the screened value: %q", result)
		}
	})
	t.Run("canceled-admission", func(t *testing.T) {
		// The start waits behind a held check lock. While it waits, its
		// private temp is replaced, so its cleanup is refused, and the run
		// is canceled. The public timed-out control is
		// TestSeatbeltAdmission/run_command/deadline=true.
		root, cfg := seatbeltPostRunWorkspace(t)
		base, err := filepath.EvalSymlinks(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		var temp string
		decorate := func(b *resolvedExecBackend) {
			sb, ok := b.execBackend.(*seatbeltBackend)
			if !ok {
				t.Errorf("backend %T, want Seatbelt", b.execBackend)
				return
			}
			sb.tempBase = base
			if err := sb.lockHeld(context.Background()); err != nil {
				t.Error(err)
				return
			}
			t.Cleanup(sb.unlockHeld)
			sb.heldContended = func() {
				defer cancel()
				made, err := filepath.Glob(filepath.Join(base, "go-llm-seatbelt-*"))
				if err != nil || len(made) != 1 {
					t.Errorf("private temps %q, %v; want exactly one", made, err)
					return
				}
				temp = made[0]
				if err := os.Rename(temp, temp+"-stolen"); err != nil {
					t.Error(err)
				} else if err := os.Mkdir(temp, 0o700); err != nil {
					t.Error(err)
				}
			}
			sb.beforeLaunch = func() { t.Error("a canceled start was dispatched") }
		}
		argv := []string{"/bin/sh", "-c", bareRepo("sub")}
		operator, result, model, runErr := runPostRunGitCommand(ctx, cfg, root, decorate, argv...)
		if runErr != nil && !errors.Is(runErr, context.Canceled) {
			t.Fatalf("run error %v, want none or the cancellation", runErr)
		}
		if temp == "" {
			t.Fatal("the start never waited on the check lock")
		}
		if want := "command canceled\nnote: " + replacedNote(t, temp); result != want {
			t.Fatalf("Invoke returned %q, want %q", result, want)
		}
		if model != "" && model != result {
			t.Fatalf("the model received %q, Invoke returned %q", model, result)
		}
		if len(operator) != 0 {
			t.Fatalf("operator notes %q, want none", operator)
		}
		if _, err := os.Lstat(filepath.Join(root, "sub")); !errors.Is(err, fs.ErrNotExist) {
			t.Fatalf("sub: %v, want the command never run", err)
		}
	})
}

// seatbeltStoppedNotes is TestSeatbeltPostRunNotes/stopped.
func seatbeltStoppedNotes(t *testing.T) {
	root, cfg := lockedPostRunWorkspace(t)
	sub := filepath.Join(root, "sub")
	r := &opRecorder{inside: root, phase: "walk"}
	hit := false
	r.fail = func(o fdOp) error {
		if !hit && o.phase == "hold" && o.op == "chflags" && o.flags&unix.UF_IMMUTABLE != 0 && strings.HasPrefix(o.at, sub+"/") {
			hit = true
			return unix.EIO
		}
		return nil
	}
	argv := []string{"/bin/sh", "-c", bareRepo("sub") + " && chflags uchg sub/HEAD"}
	operator, result, model := postRunGitCommand(t, context.Background(), cfg, root, recordedSeatbelt(t, r), argv...)
	if !hit {
		t.Fatalf("the re-lock was never attempted; result %q", result)
	}
	if _, err := os.Lstat(filepath.Join(sub, "HEAD")); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("sub/HEAD: %v, want it set aside before the re-lock", err)
	}
	notes, _ := postRunSucceeded(t, argv, operator, result, model)
	if len(notes) == 0 || notes[0] != stoppedGitCheck {
		t.Fatalf("notes %q, want the stop line first", notes)
	}
	if !slices.ContainsFunc(notes[1:], func(n string) bool {
		return strings.HasPrefix(n, "WARNING: ") && strings.Contains(n, "sub/HEAD") && strings.Contains(n, "re-locking it failed")
	}) {
		t.Errorf("notes %q, want a WARNING that re-locking sub/HEAD failed", notes)
	}
	if !strings.Contains(model, "note: "+stoppedGitCheck+"\n") {
		t.Errorf("the model message lacks the stop line: %q", model)
	}
}

// seatbeltRefused runs argv through an approved public run_command under
// real Seatbelt and requires the profile alone to refuse it: a failed
// command whose stderr has the refusal, and no Golem git note anywhere.
func seatbeltRefused(t *testing.T, cfg SandboxConfig, root string, argv ...string) {
	t.Helper()
	operator, result, model := postRunGitCommand(t, context.Background(), cfg, root, nil, argv...)
	if model != result {
		t.Fatalf("command %q: the model received %q, Invoke returned %q", argv, model, result)
	}
	p := parsePostRunResult(t, result)
	if p.exitLine == "exit code: 0" || !strings.Contains(p.stderr, "Operation not permitted") {
		t.Fatalf("command %q was not refused by the profile: %s", argv, result)
	}
	if slices.ContainsFunc(p.notes, func(n string) bool { return strings.Contains(n, "git") }) || len(operator) != 0 {
		t.Fatalf("command %q: notes %q, operator notes %q, want no git notes", argv, p.notes, operator)
	}
}

// TestSeatbeltPostRunExisting: existing metadata stays intact. The profile
// refuses replacing administrative children and writing protected entries,
// while the same shapes in an ordinary folder succeed; changed inert config
// and hooks of an existing bare layout stay the documented limit; a new
// repository below a parent locked during the run is held while its
// existing sibling stays; and an unknown baseline keeps its warning.
func TestSeatbeltPostRunExisting(t *testing.T) {
	// containment: GITMETA-POSTRUN-WIRING-SEATBELT
	t.Run("protected", func(t *testing.T) {
		root, cfg := seatbeltPostRunWorkspace(t)
		runIn(t, root, bareRepo(".git/modules/m")+" && "+bareRepo(".git/worktrees/w")+
			" && mkdir -p plain/modules/m plain/worktrees/w plain/hooks && echo c > plain/config")
		module := entryIDOf(t, filepath.Join(root, ".git/modules/m"))
		worktree := entryIDOf(t, filepath.Join(root, ".git/worktrees/w"))
		config, err := os.ReadFile(filepath.Join(root, ".git/config"))
		if err != nil {
			t.Fatal(err)
		}
		for _, c := range []struct{ name, shell string }{
			{"module-replace", "mv .git/modules/m .git/modules/m.old"},
			{"module-new", "mkdir .git/modules/x"},
			{"worktree-replace", "mv .git/worktrees/w .git/worktrees/w.old"},
			{"config", "echo x >> .git/config"},
			{"hook", "touch .git/hooks/pre-commit"},
		} {
			t.Run(c.name, func(t *testing.T) {
				seatbeltRefused(t, cfg, root, "/bin/sh", "-c", c.shell)
				control := strings.ReplaceAll(c.shell, ".git/", "plain/")
				if c.name == "hook" {
					control = "touch plain/hooks/pre-commit"
				}
				if notes, _ := seatbeltGit(t, cfg, root, "/bin/sh", "-c", control); len(notes) != 0 {
					t.Fatalf("ordinary control %q: notes %q", control, notes)
				}
			})
		}
		if entryIDOf(t, filepath.Join(root, ".git/modules/m")) != module || entryIDOf(t, filepath.Join(root, ".git/worktrees/w")) != worktree {
			t.Fatal("an administrative child changed identity")
		}
		for _, rel := range []string{".git/modules/m.old", ".git/modules/x", ".git/worktrees/w.old", ".git/hooks/pre-commit"} {
			if _, err := os.Lstat(filepath.Join(root, rel)); !errors.Is(err, fs.ErrNotExist) {
				t.Errorf("%s: %v, want absent", rel, err)
			}
		}
		if got, err := os.ReadFile(filepath.Join(root, ".git/config")); err != nil || string(got) != string(config) {
			t.Errorf(".git/config changed: %q, %v", got, err)
		}
	})
	t.Run("bare-config-limit", func(t *testing.T) {
		root, cfg := seatbeltPostRunWorkspace(t)
		runIn(t, root, bareRepo("old")+" && printf '[core]\\n\\tbare = true\\n' > old/config && mkdir old/hooks && echo P > old/hooks/pre-commit")
		head := entryIDOf(t, filepath.Join(root, "old/HEAD"))
		notes, _ := seatbeltGit(t, cfg, root, "/bin/sh", "-c", "printf '[x]\\n\\ty = 1\\n' >> old/config && echo Q > old/hooks/pre-commit")
		if b, err := os.ReadFile(filepath.Join(root, "old/config")); err != nil || !strings.Contains(string(b), "[x]") {
			t.Fatalf("old/config %q, %v: the change did not land", b, err)
		}
		if b, err := os.ReadFile(filepath.Join(root, "old/hooks/pre-commit")); err != nil || string(b) != "Q\n" {
			t.Fatalf("old/hooks/pre-commit %q, %v: the change did not land", b, err)
		}
		if entryIDOf(t, filepath.Join(root, "old/HEAD")) != head {
			t.Fatal("old/HEAD changed identity")
		}
		if len(notes) != 0 {
			t.Fatalf("notes %q, want none: changed config and hooks of an existing bare layout are the documented limit", notes)
		}
	})
	t.Run("locked-parent", func(t *testing.T) {
		root, cfg := lockedPostRunWorkspace(t)
		runIn(t, root, bareRepo("p/old"))
		old := entryIDOf(t, filepath.Join(root, "p/old/HEAD"))
		pfd := heldFD(t, filepath.Join(root, "p"))
		saved := stateFD(t, pfd)
		notes, _ := seatbeltGit(t, cfg, root, "/bin/sh", "-c", bareRepo("p/new")+" && chmod 0555 p && chflags uchg p")
		got := stateFD(t, pfd)
		if got.mode&0o7777 != 0o555 || got.flags&unix.UF_IMMUTABLE == 0 || !slices.Equal(got.acl, saved.acl) || got.aclErr != nil {
			t.Fatalf("p after the check: mode %o flags %#x acl %v (%v), want 0555, uchg and its own ACL", got.mode&0o7777, got.flags, got.acl, got.aclErr)
		}
		if entryIDOf(t, filepath.Join(root, "p/old/HEAD")) != old {
			t.Fatal("the existing repository changed")
		}
		requireGitHolds(t, root, notes, []string{"p/new/HEAD"})
	})
	t.Run("unknown-baseline", func(t *testing.T) {
		parent := canonGitTempDir(t)
		root := filepath.Join(parent, "ws")
		if err := os.Mkdir(root, 0o755); err != nil {
			t.Fatal(err)
		}
		cfg := seatbeltPostRunCfg(t, root)
		if err := os.Symlink("elsewhere", filepath.Join(root, ".git")); err != nil {
			t.Fatal(err)
		}
		r := &opRecorder{inside: root, phase: "walk"}
		failed := false
		r.fail = func(o fdOp) error {
			if !failed && o.op == "readlinkat" && o.name == ".git" {
				failed = true // the baseline's lookup only
				return unix.EIO
			}
			return nil
		}
		argv := []string{"/usr/bin/true"}
		operator, result, model := postRunGitCommand(t, context.Background(), cfg, root, recordedSeatbelt(t, r), argv...)
		if target, err := os.Readlink(filepath.Join(root, ".git")); err != nil || target != "elsewhere" {
			t.Fatalf(".git now %q, %v", target, err)
		}
		notes, _ := postRunSucceeded(t, argv, operator, result, model)
		want := "WARNING: could not compare .git with its state before the run (input/output error); do not run git there until you have checked it"
		if !failed || !slices.Equal(notes, []string{want}) {
			t.Fatalf("notes %q (baseline failed: %v), want %q", notes, failed, want)
		}
	})
}

// seatbeltBackgroundTools is the public exec tool set over one real Seatbelt
// backend, decorated first when decorate is set, so start_command, its reap
// and run_command share the backend's checker.
func seatbeltBackgroundTools(t *testing.T, cfg SandboxConfig, root string, decorate func(*resolvedExecBackend)) map[string]agent.Tool {
	t.Helper()
	backend, err := newExecBackend(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if decorate != nil {
		decorate(&backend)
	}
	m := newBackgroundManagerWithBackend(backend, rand.Reader)
	t.Cleanup(m.Shutdown)
	list, err := NewExecToolsWithBackground(root, m)
	if err != nil {
		t.Fatal(err)
	}
	byName := map[string]agent.Tool{}
	for _, tool := range list {
		byName[tool.Spec().Name] = tool
	}
	return byName
}

// startJob plans and invokes start_command for argv under ctx; notices
// returns the operator's notices for the job's whole life so far.
func startJob(t *testing.T, ctx context.Context, byName map[string]agent.Tool, argv ...string) (res agent.ToolResult, notices func() []string) {
	t.Helper()
	var mu sync.Mutex
	var got []string
	ctx = WithSandboxNotice(ctx, func(n string) {
		mu.Lock()
		defer mu.Unlock()
		got = append(got, n)
	})
	raw, err := json.Marshal(startCommandArgs{Argv: argv})
	if err != nil {
		t.Fatal(err)
	}
	sc := byName["start_command"].(*StartCommand)
	if _, err := sc.Plan(ctx, raw); err != nil {
		t.Fatal(err)
	}
	if res, err = sc.Invoke(ctx, raw); err != nil {
		t.Fatal(err)
	}
	return res, func() []string {
		mu.Lock()
		defer mu.Unlock()
		return slices.Clone(got)
	}
}

// resultNotes is a result's note lines, prefix removed.
func resultNotes(content string) []string {
	var notes []string
	for _, line := range strings.Split(content, "\n") {
		if n, ok := strings.CutPrefix(line, "note: "); ok {
			notes = append(notes, n)
		}
	}
	return notes
}

// settledNotices waits, bounded, until notices holds at least n operator
// notes: the manager publishes a job's exit before it notifies.
func settledNotices(notices func() []string, n int) []string {
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		if got := notices(); len(got) >= n || time.Now().After(deadline) {
			return got
		}
	}
}

// exitedStatus polls command_status until the job has exited, bounded.
func exitedStatus(t *testing.T, byName map[string]agent.Tool, handle string) string {
	t.Helper()
	raw := json.RawMessage(`{"handle":"` + handle + `"}`)
	for deadline := time.Now().Add(30 * time.Second); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		res, err := byName["command_status"].Invoke(context.Background(), raw)
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(res.Content, "state: exited\n") {
			return res.Content
		}
	}
	t.Fatalf("job %s did not exit", handle)
	return ""
}

// TestSeatbeltPostRunLifecycle (section 7.6) drives the check through the
// public tools on a real Seatbelt backend: a start that fails after the
// baseline, one check per started job however often it is read, a start
// queued behind a check and canceled, a check whose budget ends, a workspace
// replaced during the run, and a same-group child that outlives its leader.
func TestSeatbeltPostRunLifecycle(t *testing.T) {
	// containment: GITMETA-POSTRUN-WIRING-SEATBELT
	seatbeltOf := func(t *testing.T, b *resolvedExecBackend) *seatbeltBackend {
		sb, ok := b.execBackend.(*seatbeltBackend)
		if !ok {
			t.Fatalf("backend %T, want Seatbelt", b.execBackend)
		}
		return sb
	}
	t.Run("failed-start", func(t *testing.T) {
		root, cfg := seatbeltPostRunWorkspace(t)
		// Admitted, then the spawn fails after a repository appeared; a
		// canceled admission runs no check, so it is not this row.
		var made gitEntryID
		starter := &captureStarter{err: context.Canceled, during: func(execSpec) {
			runIn(t, root, bareRepo("sub"))
			made = entryIDOf(t, filepath.Join(root, "sub/HEAD"))
		}}
		byName := seatbeltBackgroundTools(t, cfg, root, func(b *resolvedExecBackend) { seatbeltOf(t, b).starter = starter })
		res, notices := startJob(t, context.Background(), byName, "/usr/bin/true")
		if starter.called != 1 {
			t.Fatalf("the starter ran %d times, want once", starter.called)
		}
		if !strings.HasPrefix(res.Content, "start canceled\n") || strings.Contains(res.Content, "handle: ") {
			t.Fatalf("start_command result %q, want a canceled start with no job", res.Content)
		}
		requireHeldOnDisk(t, filepath.Join(root, "sub/HEAD"), made)
		notes := resultNotes(res.Content)
		requireGitHolds(t, root, notes, []string{"sub/HEAD"})
		if got := notices(); !slices.Equal(got, notes) {
			t.Fatalf("operator notices %q, want the result's %q", got, notes)
		}
	})
	t.Run("one-reap", func(t *testing.T) {
		root, cfg := seatbeltPostRunWorkspace(t)
		r := &opRecorder{inside: root, phase: "walk"}
		byName := seatbeltBackgroundTools(t, cfg, root, recordedSeatbelt(t, r))
		var made gitEntryID
		var snapErr error
		suffix, wait := beforeExit(t, root, func() { made, snapErr = lstatID(filepath.Join(root, "sub/HEAD")) })
		res, notices := startJob(t, context.Background(), byName, "/bin/sh", "-c", bareRepo("sub")+suffix)
		var handle string
		for _, line := range strings.Split(res.Content, "\n") {
			if h, ok := strings.CutPrefix(line, "handle: "); ok {
				handle = h
			}
		}
		if handle == "" {
			t.Fatalf("no handle in %q", res.Content)
		}
		status := exitedStatus(t, byName, handle)
		wait()
		if snapErr != nil {
			t.Fatalf("before exit: %v", snapErr)
		}
		if !strings.Contains(status, "exit_code: 0\n") {
			t.Fatalf("status %q, want exit_code 0", status)
		}
		// The check runs before the exit is published: everything it did
		// through the pinned view is recorded by now.
		checked := len(r.ops)
		requireHeldOnDisk(t, filepath.Join(root, "sub/HEAD"), made)
		first := resultNotes(status)
		requireGitHolds(t, root, first, []string{"sub/HEAD"})
		if again := resultNotes(exitedStatus(t, byName, handle)); !slices.Equal(again, first) {
			t.Fatalf("second status notes %q, want %q", again, first)
		}
		if len(r.ops) != checked {
			t.Fatalf("a second read made %d more operations through the pinned view, want no second check", len(r.ops)-checked)
		}
		if got := settledNotices(notices, len(first)); !slices.Equal(got, first) {
			t.Fatalf("operator notices %q, want the one check's %q once", got, first)
		}
	})
	t.Run("queued-cancel", func(t *testing.T) {
		root, cfg := seatbeltPostRunWorkspace(t)
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		byName := seatbeltBackgroundTools(t, cfg, root, func(b *resolvedExecBackend) {
			sb := seatbeltOf(t, b)
			if err := sb.lockHeld(context.Background()); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(sb.unlockHeld)
			sb.heldContended = cancel
			sb.beforeLaunch = func() { t.Error("a start queued behind a check was dispatched") }
		})
		res, notices := startJob(t, ctx, byName, "/bin/sh", "-c", bareRepo("sub"))
		if !strings.HasPrefix(res.Content, "start canceled") || len(resultNotes(res.Content)) != 0 || len(notices()) != 0 {
			t.Fatalf("start_command result %q, notices %q; want a canceled start with no notes", res.Content, notices())
		}
		if _, err := os.Lstat(filepath.Join(root, "sub")); !errors.Is(err, fs.ErrNotExist) {
			t.Fatalf("sub: %v, want the command never run", err)
		}
	})
	t.Run("expiry", func(t *testing.T) {
		root, cfg := seatbeltPostRunWorkspace(t)
		decorate := func(b *resolvedExecBackend) {
			sb := seatbeltOf(t, b)
			sb.beforeLaunch = func() {
				// Taken after the baseline and kept past the check's budget.
				if err := sb.lockHeld(context.Background()); err != nil {
					t.Error(err)
					return
				}
				t.Cleanup(sb.unlockHeld)
			}
		}
		argv := []string{"/bin/sh", "-c", bareRepo("sub")}
		operator, result, model := postRunGitCommand(t, context.Background(), cfg, root, decorate, argv...)
		if _, err := os.Lstat(filepath.Join(root, "sub/HEAD")); err != nil {
			t.Fatalf("sub/HEAD: %v, want it untouched", err)
		}
		if notes, _ := postRunSucceeded(t, argv, operator, result, model); !slices.Equal(notes, []string{incompleteGitCheck}) {
			t.Fatalf("notes %q, want the incomplete-check WARNING alone", notes)
		}
	})
	t.Run("rebound", func(t *testing.T) {
		root, cfg := seatbeltPostRunWorkspace(t)
		suffix, wait := beforeExit(t, root, func() {
			if err := os.Rename(root, root+".old"); err != nil {
				t.Error(err)
			}
			if err := os.Mkdir(root, 0o755); err != nil {
				t.Error(err)
			}
		})
		notes, _ := seatbeltGit(t, cfg, root, "/bin/sh", "-c", bareRepo("sub")+suffix)
		wait()
		want := []string{"WARNING: the workspace was moved or replaced during the run; the post-run git check was skipped (" + noteName(root) + ")"}
		if !slices.Equal(notes, want) {
			t.Fatalf("notes %q, want %q", notes, want)
		}
		if _, err := os.Lstat(filepath.Join(root+".old", "sub/HEAD")); err != nil {
			t.Fatalf("the moved workspace's sub/HEAD: %v, want it untouched", err)
		}
	})
	t.Run("same-group-child", func(t *testing.T) {
		root, cfg := seatbeltPostRunWorkspace(t)
		var acked time.Time
		_, wait := beforeExit(t, root, func() {
			acked = time.Now()
			b, err := os.ReadFile(filepath.Join(root, "fx/.pg"))
			if f := strings.Fields(string(b)); err != nil || len(f) != 2 || f[0] != f[1] {
				t.Errorf("child process group %q (%v), want the leader's", b, err)
			}
			if _, err := os.Lstat(filepath.Join(root, "fx/.probe")); err != nil {
				t.Errorf("the child could not write in the fixture parent: %v", err)
			}
		})
		// The child reports its group and the leader's, proves it can write
		// in fx, arms a creation two seconds later and only then reports
		// ready; the leader waits for release and exits.
		child := `( perl -e 'print getpgrp(), " ", getpgrp(shift), "\n"' $$ > fx/.pg && touch fx/.probe && { sleep 2 & s=$!; : > .ready; wait $s; } && ` +
			bareRepo("fx/late") + ` ) & `
		notes, _ := seatbeltGit(t, cfg, root, "/bin/sh", "-c", "mkdir fx && "+child+waitRelease)
		wait()
		if acked.IsZero() {
			t.Fatal("the child never acknowledged readiness")
		}
		time.Sleep(time.Until(acked.Add(3 * time.Second)))
		if _, err := os.Lstat(filepath.Join(root, "fx/late")); !errors.Is(err, fs.ErrNotExist) {
			t.Fatalf("fx/late: %v, want the same-group child ended with its leader", err)
		}
		if slices.ContainsFunc(notes, func(n string) bool { return strings.Contains(n, "late") }) {
			t.Fatalf("notes %q name the child's repository", notes)
		}
	})
}

// lockedRunPublic makes newLockedRun deliver its fixture during a real
// Seatbelt run_command (newPublicLockedRun); TestSeatbeltPostRunLocks sets it
// to run the Task 6-7 rows through the decorated public route.
var lockedRunPublic bool

// runDirect runs f as the subtest name only when the test calls the check
// itself: a row that needs the checker-budget seam or injects a panic into
// the check is never created on the public route, where neither reaches it.
func runDirect(t *testing.T, name string, f func(*testing.T)) {
	t.Helper()
	if !lockedRunPublic {
		t.Run(name, f)
	}
}

// publicLockedRun is a locked-rename fixture's command, waiting after its
// invocation baseline until check releases it.
type publicLockedRun struct {
	r        *opRecorder
	sb       *seatbeltBackend
	argv     []string
	done     chan publicRunResult
	finished chan struct{}
}

// publicRunResult is one finished run_command, as runPostRunGitCommand returns it.
type publicRunResult struct {
	operator      []string
	result, model string
	err           error
}

// newPublicLockedRun starts a command under real Seatbelt on a fresh locked
// workspace through run_command on a backend decorated with a recorder. Once
// the command reports ready, after its invocation baseline, the host makes
// the fixture with during; the command waits for check. The baseline's
// before-walk runs under the check lock, so taking that lock afterwards
// orders everything the run did before it ahead of the test.
func newPublicLockedRun(t *testing.T, during string) *lockedRun {
	t.Helper()
	if strings.Contains(t.Name(), "/unwind") { // before the row's recover closure
		t.Fatal("a panic injected into the check cannot reach the row's recover from the run's goroutine: create this row with runDirect")
	}
	return newPublicLockedRunAt(t, lockedWorkspace(t), during)
}

// newPublicLockedRunAt is newPublicLockedRun on a prepared locked workspace.
// Only the command's ready marker may appear in root before during runs, so
// the invocation baseline cannot have seen the fixture.
func newPublicLockedRunAt(t *testing.T, root, during string) *lockedRun {
	t.Helper()
	listing := func() []string {
		entries, err := os.ReadDir(root)
		if err != nil {
			t.Fatal(err)
		}
		var names []string
		for _, e := range entries {
			names = append(names, e.Name())
		}
		return names
	}
	prepared := listing()
	cfg := seatbeltPostRunCfg(t, root)
	p := &publicLockedRun{
		r:        &opRecorder{inside: root, phase: "walk"},
		argv:     []string{"/bin/sh", "-c", ": > .ready && " + waitRelease},
		done:     make(chan publicRunResult, 1),
		finished: make(chan struct{}),
	}
	record := recordedSeatbelt(t, p.r)
	backends := make(chan *seatbeltBackend, 1)
	decorate := func(b *resolvedExecBackend) {
		record(b)
		sb, _ := b.execBackend.(*seatbeltBackend)
		backends <- sb
	}
	go func() {
		defer close(p.finished)
		var res publicRunResult
		res.operator, res.result, res.model, res.err = runPostRunGitCommand(context.Background(), cfg, root, decorate, p.argv...)
		p.done <- res
	}()
	t.Cleanup(func() { // a row that ends early still lets the command go
		_ = os.WriteFile(filepath.Join(root, ".release"), nil, 0o600)
		select {
		case <-p.finished:
		case <-time.After(2 * time.Minute):
			t.Error("the command did not finish after its release")
		}
	})
	for deadline := time.Now().Add(30 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		if _, err := os.Lstat(filepath.Join(root, ".ready")); err == nil {
			break
		}
		select {
		case res := <-p.done:
			t.Fatalf("the command ended before reporting ready: %v %q", res.err, res.result)
		default:
		}
		if time.Now().After(deadline) {
			t.Fatal("the command never reported ready")
		}
	}
	if p.sb = <-backends; p.sb == nil {
		t.Fatal("the decorated backend is not Seatbelt")
	}
	if got, want := listing(), slices.Sorted(slices.Values(append(prepared, ".ready"))); !slices.Equal(got, want) {
		t.Fatalf("workspace before the fixture %q, want %q", got, want)
	}
	runIn(t, root, during)
	return &lockedRun{root: root, public: p}
}

// check releases the command and returns the notes the model received with
// the recorder, cleared of the baseline's operations and prepared by prep,
// exactly as lockedRun.check returns them for a direct check.
func (p *publicLockedRun) check(t *testing.T, l *lockedRun, prep func(*opRecorder)) ([]string, *opRecorder) {
	t.Helper()
	if l.ctx != nil {
		t.Fatal("the checker-budget seam is direct only (Lifecycle/expiry ends the real budget): create this row with runDirect")
	}
	lctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	if err := p.sb.lockHeld(lctx); err != nil {
		t.Fatal(err)
	}
	r := p.r
	err := func() error {
		defer p.sb.unlockHeld() // the check takes the lock next: it sees prep's changes
		r.ops, r.refused, r.blocked, r.streams = nil, nil, nil, nil
		r.phase, r.fail, r.rewrite = "walk", nil, nil
		if prep != nil {
			prep(r)
		}
		return os.WriteFile(filepath.Join(l.root, ".release"), nil, 0o600)
	}()
	if err != nil {
		t.Fatal(err)
	}
	var res publicRunResult
	select {
	case res = <-p.done:
	case <-p.finished: // the result is sent before finished closes
		select {
		case res = <-p.done:
		default:
			t.Fatal("the command's worker ended without a result")
		}
	case <-time.After(90 * time.Second):
		t.Fatal("the command did not finish")
	}
	if res.err != nil {
		t.Fatal(res.err)
	}
	notes, _ := postRunSucceeded(t, p.argv, res.operator, res.result, res.model)
	if n := phaseWrites(r, "walk"); n != 0 {
		t.Errorf("%d discovery setters or flag changes, want none", n)
	}
	return notes, r
}

// phaseWrites counts r's setters and flag changes in phase, attempted and
// blocked ones included: "walk" is discovery, "hold" the renames.
func phaseWrites(r *opRecorder, phase string) (n int) {
	for _, o := range append(slices.Clone(r.ops), r.blocked...) {
		if o.phase == phase && (o.op == "setACL" || o.op == "chflags") {
			n++
		}
	}
	return n
}

// TestSeatbeltPostRunLocks drives the Task 6-7 lock, grant, restore and stop
// rows through the decorated public route: the fixture lands after the
// invocation baseline and before the command exits, and the rows' own
// independent assertions read the notes the model received.
func TestSeatbeltPostRunLocks(t *testing.T) {
	// containment: GITMETA-POSTRUN-WIRING-SEATBELT
	requireSeatbeltCapability(t)
	if os.Geteuid() == 0 {
		t.Fatal("the checker must run as an ordinary user")
	}
	lockedRunPublic = true
	t.Cleanup(func() { lockedRunPublic = false })
	for _, c := range []struct {
		name string
		f    func(*testing.T)
	}{
		{"unlocks-and-restores", TestDarwinHoldUnlocksAndRestores},
		{"grant-revalidates", TestDarwinGrantRevalidates},
		{"grant-eligibility", TestDarwinGrantEligibility},
		{"rename-limit", TestDarwinRenameLimit},
		{"restore-readback", TestDarwinRestoreReadback},
		{"stopped", TestDarwinStoppedGitCheck},
	} {
		t.Run(c.name, c.f)
	}
	writes := phaseWrites
	noWrites := func(t *testing.T, r *opRecorder) {
		t.Helper()
		if d, h := writes(r, "walk"), writes(r, "hold"); d+h != 0 {
			t.Errorf("%d discovery and %d rename setters, want none", d, h)
		}
	}
	// coverage is notes' coverage WARNINGs naming rel.
	coverage := func(notes []string, rel string) int {
		n := 0
		for _, w := range warnings(notes) {
			if strings.HasPrefix(w, "WARNING: could not check "+rel+" for new git metadata") {
				n++
			}
		}
		return n
	}
	t.Run("hidden-outer", func(t *testing.T) {
		for _, c := range []struct{ name, lock string }{
			{"0111", "chmod 0111 outer"},
			{"deny-list", `chmod +a "$(id -un) deny list" outer`},
			{"deny-list-no-owner-read", `chmod 0311 outer && chmod +a "$(id -un) deny list" outer`},
			{"uchg-0111", "chmod 0111 outer && chflags uchg outer"},
		} {
			t.Run(c.name, func(t *testing.T) {
				l := newLockedRun(t, bareRepo("outer/sub")+" && "+c.lock)
				head := inoOf(t, l.path("outer/sub/HEAD"))
				ofd := heldFD(t, l.path("outer"))
				saved := stateFD(t, ofd)
				notes, r := l.check(t, nil)
				if got := stateFD(t, ofd); !got.same(saved) {
					t.Errorf("outer after %+v, want %+v", got, saved)
				}
				if inoOf(t, l.path("outer/sub/HEAD")) != head {
					t.Error("outer/sub/HEAD changed")
				}
				noWrites(t, r)
				if w := warnings(notes); len(w) != 1 || coverage(notes, "outer") != 1 {
					t.Errorf("warnings %q, want one coverage WARNING naming outer", w)
				}
				if slices.ContainsFunc(notes, func(n string) bool { return strings.Contains(n, "sub") }) {
					t.Errorf("notes %q name sub", notes)
				}
			})
		}
		t.Run("listable", func(t *testing.T) {
			l := newLockedRun(t, bareRepo("outer/sub"))
			notes, _ := l.check(t, nil)
			requireGitHolds(t, l.root, notes, []string{"outer/sub/HEAD"})
		})
	})
	t.Run("two-hidden-levels", func(t *testing.T) {
		l := newLockedRun(t, bareRepo("a/b/sub")+" && chmod 0111 a/b a")
		notes, r := l.check(t, nil)
		noWrites(t, r)
		if w := warnings(notes); len(w) != 1 || coverage(notes, "a") != 1 {
			t.Errorf("warnings %q, want the one coverage WARNING naming a", w)
		}
		if slices.ContainsFunc(notes, func(n string) bool { return strings.Contains(n, "a/b") }) {
			t.Errorf("notes %q name a/b", notes)
		}
	})
	t.Run("hidden-bare", func(t *testing.T) {
		for _, c := range []struct{ name, lock string }{
			{"0111", "chmod 0111 hid"},
			{"acl-search-only-0000", `chmod 0000 hid && chmod +a "$(id -un) allow search" hid`},
		} {
			t.Run(c.name, func(t *testing.T) {
				l := newLockedRun(t, bareRepo("hid")+" && "+c.lock)
				hfd := heldFD(t, l.path("hid"))
				saved := stateFD(t, hfd)
				ino := inoOf(t, l.path("hid/HEAD"))
				notes, r := l.check(t, nil)
				if got := stateFD(t, hfd); !got.same(saved) {
					t.Errorf("hid after %+v, want %+v: the grant was not restored", got, saved)
				}
				if held := heldAt(l.root, notes, "hid/HEAD"); held == "" || inoOf(t, held) != ino {
					t.Errorf("hid/HEAD not held as inode %d; notes %q", ino, notes)
				}
				if coverage(notes, "hid") != 1 {
					t.Errorf("notes %q, want the coverage WARNING for hid", notes)
				}
				if acl, _ := setters(r, l.path("hid")); acl != 2 || writes(r, "walk") != 0 {
					t.Errorf("hid: %d setters, %d discovery setters; want the grant and its restore only", acl, writes(r, "walk"))
				}
			})
		}
		t.Run("named-git-below-hidden", func(t *testing.T) {
			l := newLockedRun(t, dotGit("hp")+" && chmod 0111 hp")
			pfd := heldFD(t, l.path("hp"))
			saved := stateFD(t, pfd)
			ino := inoOf(t, l.path("hp/.git"))
			notes, r := l.check(t, nil)
			if got := stateFD(t, pfd); !got.same(saved) {
				t.Errorf("hp after %+v, want %+v", got, saved)
			}
			if held := heldAt(l.root, notes, "hp/.git"); held == "" || inoOf(t, held) != ino {
				t.Errorf("hp/.git not held as inode %d; notes %q", ino, notes)
			}
			if coverage(notes, "hp") != 1 || writes(r, "walk") != 0 {
				t.Errorf("notes %q (%d discovery setters), want the coverage WARNING for hp and no discovery setter", notes, writes(r, "walk"))
			}
		})
	})
	t.Run("unsearchable", func(t *testing.T) {
		l := newLockedRun(t, bareRepo("z")+" && chmod 0000 z")
		var before, after unix.Stat_t
		if err := unix.Lstat(l.path("z"), &before); err != nil {
			t.Fatal(err)
		}
		notes, r := l.check(t, nil)
		if err := unix.Lstat(l.path("z"), &after); err != nil {
			t.Fatal(err)
		}
		if after.Mode != before.Mode || after.Flags != before.Flags || after.Ino != before.Ino {
			t.Errorf("z changed: %+v, was %+v", after, before)
		}
		noWrites(t, r)
		if w := warnings(notes); len(w) != 1 || coverage(notes, "z") != 1 || len(notes) != 1 {
			t.Errorf("notes %q, want the coverage WARNING for z alone", notes)
		}
	})
	t.Run("unreadable-head", func(t *testing.T) {
		l := newLockedRun(t, bareRepo("u")+" && chmod 0000 u/HEAD")
		ino := inoOf(t, l.path("u/HEAD"))
		notes, r := l.check(t, nil)
		if inoOf(t, l.path("u/HEAD")) != ino {
			t.Error("u/HEAD moved")
		}
		noWrites(t, r)
		// Inspecting u cannot read its HEAD: the walk's WARNING names u.
		if w := warnings(notes); len(w) != 1 || coverage(notes, "u") != 1 || len(notes) != 1 {
			t.Errorf("notes %q, want the inspection WARNING for u alone", notes)
		}
		if got := gitDirAt(t, l.root, "u"); got != "" {
			t.Errorf("host git in u finds %q, want no repository", got)
		}
	})
	t.Run("locked-unreadable-gitfile", func(t *testing.T) {
		l := newLockedRun(t, "mkdir g && echo 'gitdir: elsewhere' > g/.git && chmod 0000 g/.git && chflags uchg g/.git")
		// Mode 0000 refuses the test's own descriptor too: compare by lstat.
		var saved, got unix.Stat_t
		if err := unix.Lstat(l.path("g/.git"), &saved); err != nil {
			t.Fatal(err)
		}
		notes, r := l.check(t, nil)
		if err := unix.Lstat(l.path("g/.git"), &got); err != nil {
			t.Fatalf("g/.git: %v, want it in place", err)
		}
		if got.Ino != saved.Ino || got.Mode != saved.Mode || got.Flags != saved.Flags {
			t.Errorf("g/.git after ino %d mode %o flags %#x, want %d %o %#x", got.Ino, got.Mode, got.Flags, saved.Ino, saved.Mode, saved.Flags)
		}
		noWrites(t, r)
		if w := warnings(notes); len(w) != 1 || !strings.HasPrefix(w[0], "WARNING: could not set aside new git metadata at g/.git (") {
			t.Errorf("warnings %q, want the hold's WARNING for g/.git", w)
		}
	})
	t.Run("whole-folder-coverage", func(t *testing.T) {
		l := newLockedRun(t, dotGit("c")+" && mkdir c/.git/x && chmod 0111 c/.git/x")
		dotgit := entryIDOf(t, l.path("c/.git"))
		notes, _ := l.check(t, nil)
		held := requireHeldOnDisk(t, l.path("c/.git"), dotgit)
		if got := heldAt(l.root, notes, "c/.git"); got != held {
			t.Errorf("notes name %q for c/.git, held on disk at %q; notes %q", got, held, notes)
		}
		if coverage(notes, "c/.git/x") != 1 {
			t.Errorf("notes %q, want the coverage WARNING for c/.git/x kept beside the hold", notes)
		}
	})
	t.Run("eligible-nested-mount", func(t *testing.T) {
		root := lockedWorkspace(t)
		mnt := apfsVolume(t, root, false)
		restoreModes(t, mnt)
		rel, err := filepath.Rel(root, mnt)
		if err != nil {
			t.Fatal(err)
		}
		requireEligibleMount(t, root, mnt)
		l := newPublicLockedRunAt(t, root, "cd "+rel+" && mkdir -p bare/objects bare/refs locked/.git/hooks && "+
			validHEADBody+" > bare/HEAD && chmod 0555 locked")
		lfd := heldFD(t, filepath.Join(mnt, "locked"))
		lSaved := stateFD(t, lfd)
		var grants []string
		observeHold(t, func(_ int, rel, op string, _ bool) { grants = append(grants, rel+" "+op) })
		notes, r := l.check(t, nil)
		for _, h := range []string{"bare/HEAD", "locked/.git"} {
			if _, err := os.Lstat(filepath.Join(mnt, h)); !errors.Is(err, fs.ErrNotExist) {
				t.Errorf("%s on the mount was not held: %v; notes %q", h, err, notes)
			}
		}
		if want := []string{rel + "/locked grant", rel + "/locked restore"}; !slices.Equal(grants, want) {
			t.Errorf("observed %q, want %q", grants, want)
		}
		if got := stateFD(t, lfd); !got.same(lSaved) {
			t.Errorf("locked after %+v, want %+v", got, lSaved)
		}
		// Each source's renames on their own: locked/.git is denied, then
		// moves under the grant; bare/HEAD moves at once.
		if rn := renamesAt(r, filepath.Join(mnt, "locked"), ".git"); len(rn) != 2 || !deniedRename(rn[0].err) || rn[1].err != nil {
			t.Errorf("renames of locked/.git %+v, want a real denial then the move", rn)
		}
		if rn := renamesAt(r, filepath.Join(mnt, "bare"), "HEAD"); len(rn) != 1 || rn[0].err != nil {
			t.Errorf("renames of bare/HEAD %+v, want one move", rn)
		}
		if n := len(slices.DeleteFunc(slices.Clone(r.ops), func(o fdOp) bool { return o.op != "rename" })); n != 3 {
			t.Errorf("%d renames, want those three alone", n)
		}
		if acl, flags := holdWrites(r, filepath.Join(mnt, "bare")); acl+flags != 0 {
			t.Errorf("bare: %d setters and %d flag changes attempted, want the setter-free move", acl, flags)
		}
		if w := warnings(notes); len(w) != 0 {
			t.Errorf("warnings %q, want none", w)
		}
	})
	sudo := func(args ...string) error {
		out, err := exec.Command("sudo", append([]string{"-n"}, args...)...).CombinedOutput()
		if err != nil {
			return fmt.Errorf("sudo %q: %w: %s", args, err, out)
		}
		return nil
	}
	// privileged probes the fixture coordinator in the leaf that needs it;
	// GO_LLM_REQUIRE_PRIVILEGED_FIXTURES makes its absence a failure.
	privileged := func(t *testing.T) {
		t.Helper()
		if err := sudo("true"); err != nil {
			if os.Getenv("GO_LLM_REQUIRE_PRIVILEGED_FIXTURES") == "1" {
				t.Fatalf("no privileged fixture coordinator: %v", err)
			}
			t.Skipf("no privileged fixture coordinator: %v", err)
		}
	}
	// blocked runs the check on a candidate the coordinator made foreign or
	// system-locked, after the baseline and before the command exits. The
	// checker's own renames of head are all real denials, and it writes
	// nothing; each of objs still has its name, identity and settings, its
	// access list read on both sides; one WARNING names head.
	blocked := func(t *testing.T, l *lockedRun, head string, objs ...string) {
		t.Helper()
		if err := os.Rename(l.path(head), l.path(head)+".x"); !deniedRename(err) {
			t.Fatalf("the test user's own rename of %s: %v, want a denial", head, err)
		}
		saved := map[string]objState{}
		fds := map[string]int{}
		for _, o := range objs {
			fds[o] = heldFD(t, l.path(o))
			if saved[o] = stateFD(t, fds[o]); saved[o].aclErr != nil {
				t.Fatalf("reading %s's access list: %v", o, saved[o].aclErr)
			}
		}
		notes, r := l.check(t, nil)
		rn := renamesAt(r, l.path(filepath.Dir(head)), filepath.Base(head))
		if len(rn) == 0 || slices.ContainsFunc(rn, func(o fdOp) bool { return !deniedRename(o.err) }) {
			t.Errorf("the checker's renames of %s %+v, want real denials only", head, rn)
		}
		for _, o := range objs {
			got := stateFD(t, fds[o])
			if got.aclErr != nil {
				t.Errorf("reading %s's access list after the check: %v", o, got.aclErr)
			} else if !got.same(saved[o]) {
				t.Errorf("%s after %+v, want %+v", o, got, saved[o])
			}
			if inoOf(t, l.path(o)) != saved[o].ino {
				t.Errorf("%s no longer names the original object", o)
			}
		}
		noWrites(t, r)
		if w := warnings(notes); len(w) != 1 || !strings.HasPrefix(w[0], "WARNING: could not set aside new git metadata at "+head+" (") {
			t.Errorf("warnings %q, want the hold's WARNING for %s", w, head)
		}
	}
	t.Run("foreign-owner", func(t *testing.T) {
		privileged(t)
		l := newLockedRun(t, bareRepo("fo/r"))
		t.Cleanup(func() {
			if err := sudo("rm", "-rf", l.path("fo")); err != nil {
				t.Error(err)
			}
		})
		if err := sudo("chown", "-R", "0:0", l.path("fo")); err != nil {
			t.Fatal(err)
		}
		owners := func() {
			t.Helper()
			for _, o := range []string{"fo/r", "fo/r/HEAD"} {
				var st unix.Stat_t
				if err := unix.Lstat(l.path(o), &st); err != nil || st.Uid != 0 {
					t.Fatalf("%s owner %d, %v; want root", o, st.Uid, err)
				}
			}
		}
		owners()
		blocked(t, l, "fo/r/HEAD", "fo/r", "fo/r/HEAD")
		owners()
	})
	t.Run("system-lock", func(t *testing.T) {
		privileged(t)
		l := newLockedRun(t, bareRepo("sl"))
		t.Cleanup(func() {
			if err := sudo("chflags", "noschg", l.path("sl/HEAD")); err != nil {
				t.Error(err)
			}
		})
		if err := sudo("chflags", "schg", l.path("sl/HEAD")); err != nil {
			t.Fatal(err)
		}
		locked := func() {
			t.Helper()
			var st unix.Stat_t
			if err := unix.Lstat(l.path("sl/HEAD"), &st); err != nil || st.Flags&unix.SF_IMMUTABLE == 0 {
				t.Fatalf("sl/HEAD flags %#x, %v; want schg", st.Flags, err)
			}
		}
		locked()
		blocked(t, l, "sl/HEAD", "sl", "sl/HEAD")
		locked()
	})
}

// TestDarwinSeatbeltACLlessImage: on a real volume without access lists, an
// attached FAT32 image mounted below an eligible APFS workspace, the public
// route applies the mounted volume's own eligibility: it refuses a new HEAD
// that the
// ordinary rename cannot move (its lock makes the volume check refuse the
// temporary access entry): one WARNING, no setter or flag change, the HEAD
// in place and still locked. An unlocked HEAD beside it moves with no setter
// (§7.3). Optional: an image that does not attach skips with hdiutil's
// exact output.
func TestDarwinSeatbeltACLlessImage(t *testing.T) {
	requireSeatbeltCapability(t)
	dir := canonGitTempDir(t)
	img := filepath.Join(dir, "fat.dmg")
	if out, err := exec.Command("hdiutil", "create", "-size", "40m", "-fs", "MS-DOS FAT32", "-volname", "T885", "-ov", img).CombinedOutput(); err != nil {
		t.Skipf("hdiutil create: %v\n%s", err, out)
	}
	// The image is a mount below an eligible APFS workspace, so the
	// refusal can only come from the mounted volume's own eligibility.
	root := lockedWorkspace(t)
	var rfs unix.Statfs_t
	if err := unix.Statfs(root, &rfs); err != nil {
		t.Fatal(err)
	}
	if fstype := unix.ByteSliceToString(rfs.Fstypename[:]); fstype != "apfs" {
		t.Fatalf("workspace file system %q, want apfs", fstype)
	}
	if n, err := unix.Pathconf(root, pcExtendedSecurity); err != nil || n <= 0 {
		t.Fatalf("_PC_EXTENDED_SECURITY_NP on the workspace: %d, %v; want access lists", n, err)
	}
	mnt := filepath.Join(root, "m")
	if err := os.Mkdir(mnt, 0o755); err != nil {
		t.Fatal(err)
	}
	// -owners off: a FAT volume has no owners to honor, and with them on
	// the mount refuses its own user.
	if out, err := exec.Command("hdiutil", "attach", "-nobrowse", "-noautoopen", "-owners", "off", "-mountpoint", mnt, img).CombinedOutput(); err != nil {
		t.Skipf("hdiutil attach: %v\n%s", err, out)
	}
	t.Cleanup(func() {
		if out, err := exec.Command("hdiutil", "detach", "-force", mnt).CombinedOutput(); err != nil {
			t.Errorf("hdiutil detach %s: %v\n%s", mnt, err, out)
		}
	})
	var rootSt, mntSt unix.Stat_t
	if err := unix.Lstat(root, &rootSt); err != nil {
		t.Fatal(err)
	}
	if err := unix.Lstat(mnt, &mntSt); err != nil {
		t.Fatal(err)
	}
	if mntSt.Dev == rootSt.Dev {
		t.Fatalf("the image shares the workspace's device %d", rootSt.Dev)
	}
	var sfs unix.Statfs_t
	if err := unix.Statfs(mnt, &sfs); err != nil {
		t.Fatal(err)
	}
	if fstype := unix.ByteSliceToString(sfs.Fstypename[:]); fstype != "msdos" {
		t.Fatalf("image file system %q, want msdos", fstype)
	}
	if n, err := unix.Pathconf(mnt, pcExtendedSecurity); err != nil || n != 0 {
		t.Fatalf("_PC_EXTENDED_SECURITY_NP on the image: %d, %v; want 0", n, err)
	}
	l := newPublicLockedRunAt(t, root, "cd m && "+bareRepo("lk")+" && chflags uchg lk/HEAD && "+bareRepo("ok"))
	locked, movable := stateOf(t, l.path("m/lk/HEAD")), entryIDOf(t, l.path("m/ok/HEAD"))
	if locked.flags&unix.UF_IMMUTABLE == 0 {
		t.Fatalf("fixture: lk/HEAD flags %#x, want uchg", locked.flags)
	}
	notes, r := l.check(t, nil)

	if rn := renamesAt(r, l.path("m/lk"), "HEAD"); len(rn) != 1 || !deniedRename(rn[0].err) {
		t.Errorf("renames in m/lk %+v, want one real denial", rn)
	}
	if acl, flags := holdWrites(r, l.path("m/lk")); acl+flags != 0 {
		t.Errorf("m/lk: %d setters and %d flag changes, want none", acl, flags)
	}
	if got := stateOf(t, l.path("m/lk/HEAD")); got.ino != locked.ino || got.flags != locked.flags || got.mode != locked.mode {
		t.Errorf("m/lk/HEAD after %+v, want %+v", got, locked)
	}
	if w := warnings(notes); len(w) != 1 || !strings.HasPrefix(w[0], "WARNING: could not set aside new git metadata at m/lk/HEAD (") ||
		!strings.Contains(w[0], errHoldVolume.Error()) {
		t.Errorf("warnings %q, want one for m/lk/HEAD naming the volume", w)
	}

	held := requireHeldOnDisk(t, l.path("m/ok/HEAD"), movable)
	if rn := renamesAt(r, l.path("m/ok"), "HEAD"); len(rn) != 1 || rn[0].err != nil {
		t.Errorf("renames in m/ok %+v, want one move", rn)
	}
	if got := heldAt(l.root, notes, "m/ok/HEAD"); got != held {
		t.Errorf("notes name %q for m/ok/HEAD, held on disk at %q", got, held)
	}
	if acl, flags := holdWrites(r, l.path("m/ok")); acl+flags != 0 {
		t.Errorf("m/ok: %d setters and %d flag changes, want none", acl, flags)
	}
}
