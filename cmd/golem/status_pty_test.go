//go:build linux || darwin

package main

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"golang.org/x/sys/unix"
)

// /status on real terminals (#857): styled and wrapped by the file it is
// written to, and the commands that need a terminal (/allow-write, an
// interactive remote grant) driven through one. The commands disclosure the
// startup view and a late mount print on stderr is checked here too.

var statusEnv = []string{"TERM=xterm", "NO_COLOR="}

// statusTempFile is an empty file for one of the child's streams.
func statusTempFile(t *testing.T, content string) *os.File {
	t.Helper()
	f, err := os.CreateTemp(t.TempDir(), "stream")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = f.Close() })
	if _, err := f.WriteString(content); err != nil {
		t.Fatal(err)
	}
	if _, err := f.Seek(0, 0); err != nil {
		t.Fatal(err)
	}
	return f
}

func resizePTY(t *testing.T, p *ptyPair, cols uint16) {
	t.Helper()
	if err := unix.IoctlSetWinsize(int(p.slave.Fd()), unix.TIOCSWINSZ, &unix.Winsize{Row: 24, Col: cols}); err != nil {
		t.Fatalf("TIOCSWINSZ: %v", err)
	}
}

// waitPrompts waits until stdout holds n prompts.
func (r *bannerRun) waitPrompts(stdout *os.File, n int) {
	r.t.Helper()
	r.waitFor("prompt "+strings.Repeat("|", n), func() bool {
		b, err := os.ReadFile(stdout.Name())
		return err == nil && strings.Count(string(b), promptText) >= n
	})
}

// ruleCols is the width of the first line starting with "── title".
func ruleCols(t *testing.T, s, title string) int {
	t.Helper()
	m := regexp.MustCompile(`(?m)── ` + title + ` ─+$`).FindString(s)
	if m == "" {
		t.Fatalf("no %s rule in:\n%s", title, s)
	}
	return displayCols(strings.ReplaceAll(m, "─", "-"))
}

// Review Focus 4: /status is styled by stdout, the startup view by stderr. A
// 40-column terminal stdout wraps and colors /status at 40 with its
// qualifiers whole; a redirected stdout gets no ESC and 80-column rules while
// the startup view on a 40-column stderr wraps at 40.
func TestStatusStyledByItsWriter(t *testing.T) {
	m := newMock857(t, "agent-model")
	longModel := "gone-" + strings.Repeat("m", 45)
	cfg := missingFallbackCfg(t, m.URL, longModel)
	root := filepath.Join(t.TempDir(), strings.Repeat("w", 70))
	if err := os.Mkdir(root, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Run("stdout a 40-column terminal", func(t *testing.T) {
		p := openPTY(t)
		resizePTY(t, p, 40)
		stdin, stderr := statusTempFile(t, "/status\n"), statusTempFile(t, "")
		r := startBannerRun(t, p, stdin, p.slave, stderr, statusEnv, replArgs(cfg, root)...)
		if code := r.wait(); code != 0 {
			t.Fatalf("exit = %d\nstderr:\n%s", code, readFile(t, stderr.Name()))
		}
		raw := r.norm()
		i := strings.Index(raw, "── golem")
		if i < 0 {
			i = strings.Index(raw, "\x1b[2m── \x1b[0m\x1b[1mgolem")
		}
		if i < 0 || !strings.Contains(raw[i:], "\x1b[") {
			t.Fatalf("no colored /status on the terminal:\n%q", raw)
		}
		out := sgrRE.ReplaceAllString(raw[i:], "")
		out = out[:strings.LastIndex(out, promptText)]
		if got := ruleCols(t, out, "golem"); got != 40 {
			t.Errorf("golem rule is %d columns, want 40", got)
		}
		// Details lines are drawn unwrapped; every other block wraps.
		for _, b := range strings.Split(out, "\n\n") {
			if strings.HasPrefix(b, "── details") {
				continue
			}
			for _, l := range strings.Split(b, "\n") {
				if body := strings.TrimSpace(l); displayCols(strings.ReplaceAll(l, "─", "-")) > 40 && strings.Contains(body, " ") {
					t.Errorf("a line wider than 40 columns that could wrap: %q", l)
				}
			}
		}
		if !strings.Contains(out, "(persistence off at startup)") || !strings.Contains(flat(out), qualifierText) || !strings.Contains(out, longModel) {
			t.Errorf("a qualifier or token is broken:\n%s", out)
		}
		if strings.Contains(readFile(t, stderr.Name()), "\x1b") {
			t.Error("ESC on the redirected stderr")
		}
	})
	t.Run("stdout redirected, stderr a 40-column terminal", func(t *testing.T) {
		p := openPTY(t)
		resizePTY(t, p, 40)
		stdin, stdout := statusTempFile(t, "/status\n"), statusTempFile(t, "")
		r := startBannerRun(t, p, stdin, stdout, p.slave, statusEnv, replArgs(cfg, root)...)
		if code := r.wait(); code != 0 {
			t.Fatalf("exit = %d\nterminal:\n%s", code, r.norm())
		}
		out := readFile(t, stdout.Name())
		if strings.Contains(out, "\x1b") || !strings.Contains(out, "── golem") {
			t.Fatalf("/status on a redirected stdout:\n%q", out)
		}
		if got := ruleCols(t, out, "golem"); got != 80 {
			t.Errorf("/status golem rule is %d columns, want 80", got)
		}
		if got := ruleCols(t, sgrRE.ReplaceAllString(r.norm(), ""), "golem"); got != 40 {
			t.Errorf("startup golem rule is %d columns, want 40", got)
		}
	})
}

// hostDisclosure is the host runtime's commands text, which every mode
// emphasizes.
const hostDisclosure = "not sandboxed: commands run with your files and network"

// The headless commands: line paints the host disclosure yellow bold when
// stderr is a terminal and leaves it plain when it is not.
func TestHeadlessCommandsLineEmphasis(t *testing.T) {
	cfg, _ := spacingConfig(t)
	args := append(replArgs(cfg, t.TempDir()), "-p", "say done", "-allow-tool", "run_command")
	t.Run("stderr a terminal", func(t *testing.T) {
		p := openPTY(t)
		stdin, stdout := statusTempFile(t, ""), statusTempFile(t, "")
		r := startBannerRun(t, p, stdin, stdout, p.slave, statusEnv, args...)
		if code := r.wait(); code != 0 {
			t.Fatalf("exit = %d\nterminal:\n%q", code, r.norm())
		}
		if want := "\ncommands: \x1b[1;33m" + hostDisclosure + "\x1b[0m\n"; !strings.Contains(r.norm(), want) {
			t.Errorf("no emphasized %q on the terminal:\n%q", want, r.norm())
		}
	})
	t.Run("stderr redirected", func(t *testing.T) {
		stdin, stdout, stderr := statusTempFile(t, ""), statusTempFile(t, ""), statusTempFile(t, "")
		if code := runGolemMainFiles(t, stdin, stdout, stderr, statusEnv, args...); code != 0 {
			t.Fatalf("exit = %d\nstderr:\n%s", code, readFile(t, stderr.Name()))
		}
		got := readFile(t, stderr.Name())
		if !strings.Contains(got, "\ncommands: "+hostDisclosure+"\n") || strings.Contains(got, "\x1b") {
			t.Errorf("want a plain commands: line and no ESC:\n%q", got)
		}
	})
}

// Under ADR 0003, an interactive terminal Trusted REPL mounts command tools
// out of the box and discloses the unsandboxed host runtime in yellow bold in
// the startup golem section; /allow-exec confirms commands are already enabled.
func TestLateMountCommandsNoticeOnTerminal(t *testing.T) {
	cfg, _ := spacingConfig(t)
	p := openPTY(t)
	stdout := statusTempFile(t, "")
	r := startBannerRun(t, p, p.slave, stdout, p.slave, statusEnv, append(replArgs(cfg, t.TempDir()), "-profile", "trusted")...)
	r.waitPrompts(stdout, 1)
	r.send("/allow-exec\n")
	r.waitPrompts(stdout, 2)
	r.send("/exit\n")
	if code := r.wait(); code != 0 {
		t.Fatalf("exit = %d\nterminal:\n%q", code, r.norm())
	}
	if !strings.Contains(readFile(t, stdout.Name()), "exec already enabled") {
		t.Fatalf("expected exec already enabled on interactive TTY Trusted:\n%s", readFile(t, stdout.Name()))
	}
	if want := "\x1b[1;33m" + hostDisclosure + "\x1b[0m"; !strings.Contains(r.norm(), want) {
		t.Errorf("no emphasized %q on the terminal:\n%q", want, r.norm())
	}
}

// Under ADR 0003, an interactive terminal Trusted session starts with a lazy
// checkpoint lease (showing "checkpoints unavailable" when an interrupted undo
// is staged), and /allow-write acquires the exclusive lease eagerly so /status
// then shows the interrupted undo count and keeps write_file mounted once.
func TestStatusLiveValuesOnceAllowWrite(t *testing.T) {
	cfg, _ := spacingConfig(t)
	data, root := t.TempDir(), t.TempDir()
	t.Setenv("XDG_DATA_HOME", data)
	stageInterruptedUndo(t, root)
	p := openPTY(t)
	stdout, stderr := statusTempFile(t, ""), statusTempFile(t, "")
	r := startBannerRun(t, p, p.slave, stdout, stderr, append(statusEnv, "XDG_DATA_HOME="+data), append(replArgs(cfg, root), "-profile", "trusted")...)
	r.waitPrompts(stdout, 1)
	r.send("/status\n")
	r.waitPrompts(stdout, 2)
	r.send("/allow-write\n")
	r.waitPrompts(stdout, 3)
	r.send("/status\n")
	r.waitPrompts(stdout, 4)
	r.send("/exit\n")
	if code := r.wait(); code != 0 {
		t.Fatalf("exit = %d\nstderr:\n%s", code, readFile(t, stderr.Name()))
	}
	seg := statusSegments(readFile(t, stdout.Name()))
	if len(seg) < 3 || !strings.Contains(seg[1], "writes enabled (checkpoint lease acquired") {
		t.Fatalf("the eager lease acquisition did not succeed:\n%s", readFile(t, stdout.Name()))
	}
	if strings.Count(seg[0], "write_file") != 1 || strings.Count(seg[2], "write_file") != 1 {
		t.Errorf("write tools before and after /allow-write:\n%s\n----\n%s", seg[0], seg[2])
	}
	const undo = "an interrupted undo exists (1 checkpoint(s)); /undo resumes it"
	if !strings.Contains(seg[0], "checkpoints unavailable") || strings.Contains(seg[0], undo) {
		t.Errorf("before /allow-write, expected checkpoints unavailable without live undo note:\n%s", seg[0])
	}
	if strings.Count(statusBlock(seg[2], "── golem"), undo) != 1 || strings.Contains(statusBlock(seg[2], "── golem"), "checkpoints unavailable") {
		t.Errorf("after /allow-write, expected live undo note once without unavailable note:\n%s", seg[2])
	}
}

// A remote granted at a terminal for a refused switch stays listed as allowed
// earlier, with no fallback mark.
func TestStatusRetainedGrantAfterFailedSwitchPTY(t *testing.T) {
	fx := newModelSwitchFixture(t, remoteModelURL)
	fx.addRoles(t, mixedRole)
	p := openPTY(t)
	stdout, stderr := statusTempFile(t, ""), statusTempFile(t, "")
	r := startBannerRun(t, p, p.slave, stdout, stderr, statusEnv, replArgs(fx.configPath, fx.root)...)
	r.waitPrompts(stdout, 1)
	r.send("/model set mixed\n")
	r.waitFor("the remote question", func() bool { return strings.Contains(readFile(t, stdout.Name()), "[y/N]") })
	r.send("yes\n")
	r.waitPrompts(stdout, 2)
	r.send("/status\n")
	r.waitPrompts(stdout, 3)
	r.send("/exit\n")
	if code := r.wait(); code != 0 {
		t.Fatalf("exit = %d\nstderr:\n%s", code, readFile(t, stderr.Name()))
	}
	seg := statusSegments(readFile(t, stdout.Name()))
	if len(seg) < 2 || !strings.Contains(seg[0], "model unchanged") || !strings.Contains(seg[0], destinationGrantRetainedNotice) {
		t.Fatalf("the switch was not refused after the grant:\n%s", readFile(t, stdout.Name()))
	}
	cloud := destBlock(statusBlock(seg[1], "── model servers"), "cloud")
	if !strings.Contains(cloud, remoteAllowedEarlier.text()) || strings.Contains(cloud, "(fallback)") || !strings.Contains(cloud, "chat") {
		t.Errorf("cloud rows:\n%s", cloud)
	}
	if !regexp.MustCompile(`(?m)^primary +agent · agent-model on primary \(local\)$`).MatchString(seg[1]) {
		t.Errorf("primary row:\n%s", seg[1])
	}
}
