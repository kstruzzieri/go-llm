package tools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"syscall"
	"testing"
	"time"
)

// scratchLeakedName is the credential-shaped name each fixture command plants
// where scratch capture or cleanup fails on it.
const scratchLeakedName = "id_ed25519"

// scratchHeldDir matches the fixtures' directory name as a word, so text such
// as "withheld" is not taken for a leak.
var scratchHeldDir = regexp.MustCompile(`\bheld\b`)

// scratchModelText runs raw as a scratched command and returns everything the
// model can read about it: the run_command result and the scratch_changes
// page for its id.
func scratchModelText(t *testing.T, rc *RunCommand, changes ScratchChanges, raw string) string {
	t.Helper()
	res := planAndInvoke(t, rc, raw)
	if res.IsError || !strings.HasPrefix(res.Content, "scratch: id=scr-") {
		t.Fatalf("scratched command failed: %s", res.Content)
	}
	id := strings.TrimPrefix(strings.SplitN(res.Content, " ", 3)[1], "id=")
	page, err := changes.Invoke(context.Background(), json.RawMessage(`{"id":"`+id+`"}`))
	if err != nil || page.IsError {
		t.Fatalf("scratch_changes: %+v err=%v", page, err)
	}
	return res.Content + "\n" + page.Content
}

// TestScratchErrorsHideCommandChosenNames: a capture or cleanup failure on a
// child the command named reports the operation and errno, never the name.
// scratch_changes lists workspace changes by design; its error text, which
// bypasses the credential screen, must not name anything the command chose.
func TestScratchErrorsHideCommandChosenNames(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("fixture commands need a POSIX shell")
	}
	if os.Geteuid() == 0 {
		t.Skip("root reads a 0000 directory and clears file flags; the fixtures need an unprivileged user")
	}
	check := func(t *testing.T, text, want string) {
		t.Helper()
		if strings.Contains(text, scratchLeakedName) || scratchHeldDir.MatchString(text) {
			t.Fatalf("model-facing scratch text carries a command-chosen name:\n%s", text)
		}
		// The whole error, ending at a line end or the text's end, so nothing
		// (a relative child name, say) can trail it.
		if !strings.Contains(text, want+"\n") && !strings.HasSuffix(text, want) {
			t.Fatalf("model-facing scratch text:\n%s\nwant the whole error %q", text, want)
		}
	}

	t.Run("capture", func(t *testing.T) {
		rc, _, changes := scratchExecTools(t, buildIsolationWorkspace(t), ScratchConfig{Enabled: true})
		text := scratchModelText(t, rc, changes,
			`{"argv":["sh","-c","mkdir -p held/`+scratchLeakedName+` && chmod 000 held/`+scratchLeakedName+`"]}`)
		check(t, text, "capture-error: openat: permission denied")
	})

	t.Run("cleanup", func(t *testing.T) {
		chflags, err := exec.LookPath("chflags")
		if runtime.GOOS != "darwin" || err != nil {
			t.Skip("an unprivileged unremovable file needs chflags uchg (macOS)")
		}
		rc, rt, changes := scratchExecTools(t, buildIsolationWorkspace(t), ScratchConfig{Enabled: true})
		base := rt.tempBase
		t.Cleanup(func() {
			// Clear the flag, then let the deferred reaper (which retries
			// for scratchEffectGrace) remove the root before t.TempDir
			// removes base under it. Once the planted file's flag is cleared,
			// the reaper can delete remaining entries mid-walk, so entries
			// that vanish during the walk are expected.
			if err := filepath.WalkDir(base, func(p string, _ os.DirEntry, err error) error {
				if err != nil {
					if errors.Is(err, fs.ErrNotExist) {
						return nil
					}
					return err
				}
				if err := exec.Command(chflags, "nouchg", p).Run(); err != nil {
					if _, statErr := os.Lstat(p); errors.Is(statErr, fs.ErrNotExist) {
						return nil
					}
					return err
				}
				return nil
			}); err != nil {
				t.Errorf("clear fixture flags under %s: %v", base, err)
			}
			deadline := time.Now().Add(2 * scratchEffectGrace)
			for {
				entries, err := os.ReadDir(base)
				if err == nil && len(entries) == 0 {
					return
				}
				if time.Now().After(deadline) {
					t.Errorf("deferred reaper left %v (err %v) in %s", entries, err, base)
					return
				}
				time.Sleep(50 * time.Millisecond)
			}
		})
		text := scratchModelText(t, rc, changes,
			`{"argv":["sh","-c","mkdir -p \"$TMPDIR/held\" && : > \"$TMPDIR/held/`+scratchLeakedName+`\" && chflags uchg \"$TMPDIR/held/`+scratchLeakedName+`\""]}`)
		entries, err := os.ReadDir(base)
		if err != nil {
			t.Fatal(err)
		}
		var execRoot string
		for _, e := range entries {
			if strings.HasPrefix(e.Name(), "go-llm-scratch-exec-") {
				execRoot = filepath.Join(base, e.Name())
			}
		}
		if execRoot == "" {
			t.Fatalf("want the unremoved scratch execution root in %s, got %v", base, entries)
		}
		check(t, text, `cleanup-error: tools: remove scratch root \"`+execRoot+`\": removeat: `+syscall.EPERM.Error())
	})

	t.Run("per-file reason", func(t *testing.T) {
		rc, _, changes := scratchExecTools(t, buildIsolationWorkspace(t), ScratchConfig{Enabled: true})
		text := scratchModelText(t, rc, changes,
			`{"argv":["sh","-c",": > `+scratchLeakedName+` && chmod 000 `+scratchLeakedName+`"]}`)
		// The change row lists the created file by design; its reason must
		// not repeat the name.
		row := `create "` + scratchLeakedName + `" size=0 (create could not be read stably: openat: permission denied)`
		if strings.Count(text, scratchLeakedName) != 1 || !strings.Contains(text, row+"\n") && !strings.HasSuffix(text, row) {
			t.Fatalf("model-facing scratch text:\n%s\nwant the name only in its row %q", text, row)
		}
	})

	t.Run("setup", func(t *testing.T) {
		ws := buildIsolationWorkspace(t)
		held := filepath.Join(ws, "held", scratchLeakedName)
		if err := os.MkdirAll(held, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(held, 0); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(held, 0o700) })
		rc, _, _ := scratchExecTools(t, ws, ScratchConfig{Enabled: true})
		res := planAndInvoke(t, rc, `{"argv":["true"]}`)
		if !res.IsError {
			t.Fatalf("scratch setup over an unreadable folder succeeded: %s", res.Content)
		}
		check(t, res.Content, "scratch snapshot failed; command not run: tools: snapshot canonical workspace: openat: permission denied")
	})
}

// TestScratchCleanupReportsOpenFailureOfFullDirectory: a non-empty directory
// that cannot be opened even after the chmod repair (an ACL deny, which chmod
// does not clear) is reported by the open's errno, not the expected
// "directory not empty" of the first removal.
func TestScratchCleanupReportsOpenFailureOfFullDirectory(t *testing.T) {
	if runtime.GOOS != "darwin" || os.Geteuid() == 0 {
		t.Skip("an ACL deny an unprivileged owner cannot clear needs macOS chmod +a")
	}
	root := t.TempDir()
	held := filepath.Join(root, "held")
	if err := os.MkdirAll(filepath.Join(held, scratchLeakedName), 0o700); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command("chmod", "+a", "everyone deny list,search", held).CombinedOutput(); err != nil {
		t.Fatalf("chmod +a: %v: %s", err, out)
	}
	t.Cleanup(func() {
		if out, err := exec.Command("chmod", "-N", held).CombinedOutput(); err != nil {
			t.Errorf("chmod -N: %v: %s", err, out)
		}
	})
	fi, err := os.Lstat(root)
	if err != nil {
		t.Fatal(err)
	}
	err = guardedRemoveAll(context.Background(), root, fi)
	if err == nil || !errors.Is(err, fs.ErrPermission) || errors.Is(err, syscall.ENOTEMPTY) || scratchHeldDir.MatchString(err.Error()) || strings.Contains(err.Error(), scratchLeakedName) {
		t.Fatalf("guardedRemoveAll = %v; want the open's permission error, path-free", err)
	}
}

// TestScratchLimitErrorsKeepTheirText: each real size-cap producer keeps its
// fixed text through the rendering, so a cap is never reduced to "failed".
func TestScratchLimitErrorsKeepTheirText(t *testing.T) {
	for _, tc := range []struct {
		name string
		set  func(*ScratchConfig)
		want string
	}{
		{"bytes", func(c *ScratchConfig) { c.MaxWorkspaceBytes = 4 }, "tools: snapshot exceeds 4 workspace bytes"},
		{"entries before the walk", func(c *ScratchConfig) { c.MaxWorkspaceFiles = 0 }, "tools: snapshot exceeds 0 workspace entries"},
		{"entries in a directory", func(c *ScratchConfig) { c.MaxWorkspaceFiles = 2 }, "tools: snapshot exceeds 2 workspace entries"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := cloneFixtureConfig()
			tc.set(&cfg)
			_, err := snapshotCanonical(context.Background(), buildCloneFixture(t), filepath.Join(t.TempDir(), "clone"), cfg, cloneFile)
			if got := scratchFailureText("capture", err); got != tc.want {
				t.Fatalf("scratchFailureText(%v) = %q, want %q", err, got, tc.want)
			}
		})
	}
}

// TestPathlessFailureDropsPaths: whatever shape a filesystem error takes, the
// rendering keeps at most a Go operation name and an errno, and errors.Is
// still sees the errno.
func TestPathlessFailureDropsPaths(t *testing.T) {
	const secret = "/t/held/" + scratchLeakedName
	for _, tc := range []struct {
		in   error
		want string
	}{
		{&fs.PathError{Op: "unlinkat", Path: secret, Err: syscall.EACCES}, "unlinkat: " + syscall.EACCES.Error()},
		{&fs.PathError{Op: "readdirnames", Path: secret, Err: errors.New("bad " + secret)}, "readdirnames: failed"},
		{&os.LinkError{Op: "rename", Old: secret, New: secret + "2", Err: syscall.EEXIST}, "remove: " + syscall.EEXIST.Error()},
		{errors.New(secret), "remove: failed"},
	} {
		if got := pathlessFailure("remove", tc.in); got.Error() != tc.want {
			t.Errorf("pathlessFailure(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
	if got := pathlessFailure("remove", &fs.PathError{Op: "unlinkat", Path: secret, Err: syscall.EACCES}); !errors.Is(got, syscall.EACCES) || !errors.Is(got, fs.ErrPermission) {
		t.Errorf("errno lost: errors.Is(%v, EACCES) = %t, errors.Is(fs.ErrPermission) = %t", got, errors.Is(got, syscall.EACCES), errors.Is(got, fs.ErrPermission))
	}
}

// TestScratchFailureTextKeepsOnlyFixedParts: capture and cleanup errors keep
// their fixed, path-free parts — caps, drift, deadlines, the root go-llm
// created — and the sentinels cleanup's retry decision reads.
func TestScratchFailureTextKeepsOnlyFixedParts(t *testing.T) {
	child := &fs.PathError{Op: "openat", Path: "held/" + scratchLeakedName, Err: syscall.EACCES}
	for _, tc := range []struct {
		in   error
		want string
	}{
		{fmt.Errorf("tools: walk work tree: %w", child), "openat: " + syscall.EACCES.Error()},
		{fmt.Errorf("tools: walk work tree: %w", scratchLimitError("tools: snapshot exceeds 3 workspace entries")), "tools: snapshot exceeds 3 workspace entries"},
		{fmt.Errorf("tools: capture path %q changed after classification: %w", "held/"+scratchLeakedName, errSnapshotDrift), "tree changed during capture"},
		{context.DeadlineExceeded, context.DeadlineExceeded.Error()},
		{context.Canceled, context.Canceled.Error()},
		{errors.New("short read " + scratchLeakedName), "capture: failed"},
		{fmt.Errorf("tools: snapshot: %w", &fs.PathError{Op: "openat", Path: "held/" + scratchLeakedName, Err: syscall.ENOSPC}), "openat: " + syscall.ENOSPC.Error()},
	} {
		if got := scratchFailureText("capture", tc.in); got != tc.want {
			t.Errorf("scratchFailureText(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}

	// Cleanup: a canceled removal keeps its context sentinel rather than
	// collapsing to "remove: failed", and is never taken for a replaced root.
	root := t.TempDir()
	fi, err := os.Lstat(root)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	err = guardedRemoveAll(ctx, root, fi)
	if !errors.Is(err, context.Canceled) || errors.Is(err, errScratchRootReplaced) {
		t.Fatalf("guardedRemoveAll(canceled) = %v; want the context sentinel kept", err)
	}
	if !isDirNotEmptyErr(fmt.Errorf("removeat: %w", syscall.ENOTEMPTY)) || isDirNotEmptyErr(syscall.EPERM) {
		t.Fatal("isDirNotEmptyErr did not distinguish ENOTEMPTY from EPERM")
	}
}
