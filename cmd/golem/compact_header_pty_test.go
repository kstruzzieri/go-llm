//go:build linux || darwin

package main

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	agenttools "github.com/kstruzzieri/go-llm/agent/tools"
)

// Real 80-column PTY regression suite for #946 Part 2:
//   - Compact <=3-line default interactive TTY header (3 lines in Trusted,
//     3 lines in Trusted + -mode plan, 2 lines in Inspect) cleanly within 80 cols
//   - Line 3 preserves mandatory commandsRow disclosure (host files+network
//     warning or native sandbox policy)
//   - Lazy checkpoint count peek on Line 2 without creating a .lock file
//   - -v restores the 6-line ASCII banner, destination manifest table,
//     full multi-row golemRows, details, and standalone /status hint
//   - /status preserves full multi-row golemRows diagnostics
//   - Pre-consent destination disclosure, interrupted-undo (D5) warning,
//     needs attention, and unapproved project-context review stay visible
//     without -v.

func compactHeaderLines(t *testing.T, raw string) []string {
	t.Helper()
	plain := sgrRE.ReplaceAllString(raw, "")
	if i := strings.Index(plain, promptText); i >= 0 {
		plain = plain[:i]
	}
	// Strip bracketed paste enable CSI if stdout and stderr share the PTY.
	plain = strings.ReplaceAll(plain, "\x1b[?2004h", "")
	plain = strings.ReplaceAll(plain, "\x1b[?2004l", "")
	plain = strings.TrimRight(plain, "\n")
	if plain == "" {
		return nil
	}
	return strings.Split(plain, "\n")
}

func TestCompactHeader80ColPTY_DefaultModesAndCheckpoints(t *testing.T) {
	cfg := bannerBackend(t)

	t.Run("Trusted ask 3 lines with model profile and peeked checkpoints without lock", func(t *testing.T) {
		data := t.TempDir()
		root := filepath.Join(t.TempDir(), "my-repo")
		if err := os.Mkdir(root, 0o700); err != nil {
			t.Fatal(err)
		}
		t.Setenv("XDG_DATA_HOME", data)
		stageCheckpoint(t, root, false)
		cpPath, err := checkpointDBPath(os.Getenv, root)
		if err != nil {
			t.Fatal(err)
		}
		_ = os.Remove(cpPath + ".lock")

		p := openPTY(t)
		resizePTY(t, p, 80)
		stdout := statusTempFile(t, "")
		env := append([]string{"XDG_DATA_HOME=" + data, "XDG_CONFIG_HOME=" + t.TempDir()}, statusEnv...)
		args := []string{
			"-use", "curated/local",
			"-root", root,
			"-no-probe", "-no-cap-probe", "-no-memory", "-no-rag",
			"-no-project-context", "-no-git-context", "-no-auto-index", "-no-session",
		}
		r := startBannerRun(t, p, p.slave, stdout, p.slave, env, args...)
		r.waitPromptIn(stdout)
		r.send("/status\n")
		r.waitPrompts(stdout, 2)
		r.send("/exit\n")
		if code := r.wait(); code != 0 {
			t.Fatalf("exit = %d\nterminal:\n%q", code, r.norm())
		}

		// Lazy lease must NOT have acquired a checkpoint lock during startup or /status.
		if _, err := os.Stat(cpPath + ".lock"); !os.IsNotExist(err) {
			t.Fatalf("compact startup created checkpoint .lock file: %v", err)
		}

		raw := r.norm()
		if idx := strings.Index(raw, "END-OF-RUN"); idx >= 0 {
			raw = raw[:idx]
		}
		// Strip echoed input lines written to the shared PTY after the header.
		headerPart, _, _ := strings.Cut(raw, "\n\n")
		lines := compactHeaderLines(t, headerPart)
		if len(lines) != 3 {
			t.Fatalf("default Trusted header has %d lines, want 3:\n%q", len(lines), headerPart)
		}
		for i, l := range lines {
			if cols := displayCols(l); cols > 80 {
				t.Errorf("line %d exceeds 80 cols (%d): %q", i+1, cols, l)
			}
		}
		if !strings.HasPrefix(lines[0], "golem · model profile: curated/local · ") || !strings.Contains(lines[0], "(local)") {
			t.Errorf("line 1 = %q", lines[0])
		}
		if !strings.Contains(lines[1], "my-repo") || !strings.Contains(lines[1], "runtime: trusted") ||
			!strings.Contains(lines[1], "mode: ask") || !strings.Contains(lines[1], "1 checkpoint (/undo)") {
			t.Errorf("line 2 = %q", lines[1])
		}
		if lines[2] != "commands: "+hostDisclosure {
			t.Errorf("line 3 = %q, want %q", lines[2], "commands: "+hostDisclosure)
		}
		if !strings.Contains(headerPart, "\x1b[1;33m"+hostDisclosure+"\x1b[0m") {
			t.Errorf("line 3 missing yellow-bold emphasis:\n%q", headerPart)
		}
		noBannerIn(t, "stderr", headerPart)
		for _, verboseOnly := range []string{"── golem", "── model servers", "── details", hintText} {
			if strings.Contains(headerPart, verboseOnly) {
				t.Errorf("compact startup unexpectedly included %q:\n%s", verboseOnly, headerPart)
			}
		}

		// /status still emits full multi-row golemRows, details, and model servers.
		statusOut := readFile(t, stdout.Name())
		for _, want := range []string{"── golem", "workspace", "primary", "commands", "profile", "mode", "── details", "── model servers", hostDisclosure} {
			if !strings.Contains(statusOut, want) {
				t.Errorf("/status output missing %q:\n%s", want, statusOut)
			}
		}
	})

	t.Run("Trusted -mode plan keeps 3 lines and mandatory host disclosure", func(t *testing.T) {
		p := openPTY(t)
		resizePTY(t, p, 80)
		stdout := statusTempFile(t, "")
		data := t.TempDir()
		root := t.TempDir()
		env := append([]string{"XDG_DATA_HOME=" + data, "XDG_CONFIG_HOME=" + t.TempDir()}, statusEnv...)
		r := startBannerRun(t, p, p.slave, stdout, p.slave, env, append(replArgs(cfg, root), "-mode", "plan")...)
		r.waitPromptIn(stdout)
		r.send("/exit\n")
		if code := r.wait(); code != 0 {
			t.Fatalf("exit = %d\nterminal:\n%q", code, r.norm())
		}
		headerPart, _, _ := strings.Cut(r.norm(), "\n\n")
		lines := compactHeaderLines(t, headerPart)
		if len(lines) != 3 {
			t.Fatalf("Trusted -mode plan header has %d lines, want 3:\n%q", len(lines), headerPart)
		}
		for i, l := range lines {
			if cols := displayCols(l); cols > 80 {
				t.Errorf("line %d exceeds 80 cols (%d): %q", i+1, cols, l)
			}
		}
		if !strings.Contains(lines[1], "runtime: trusted") || !strings.Contains(lines[1], "mode: plan") {
			t.Errorf("line 2 = %q", lines[1])
		}
		if lines[2] != "commands: "+hostDisclosure {
			t.Errorf("line 3 = %q, want %q", lines[2], "commands: "+hostDisclosure)
		}
	})

	t.Run("Inspect emits 2 lines without commands disclosure", func(t *testing.T) {
		p := openPTY(t)
		resizePTY(t, p, 80)
		stdout := statusTempFile(t, "")
		env := append([]string{"XDG_DATA_HOME=" + t.TempDir(), "XDG_CONFIG_HOME=" + t.TempDir()}, statusEnv...)
		r := startBannerRun(t, p, p.slave, stdout, p.slave, env, append(replArgs(cfg, t.TempDir()), "-runtime-profile", "inspect")...)
		r.waitPromptIn(stdout)
		r.send("/exit\n")
		if code := r.wait(); code != 0 {
			t.Fatalf("exit = %d\nterminal:\n%q", code, r.norm())
		}
		headerPart, _, _ := strings.Cut(r.norm(), "\n\n")
		lines := compactHeaderLines(t, headerPart)
		if len(lines) != 2 {
			t.Fatalf("Inspect header has %d lines, want 2:\n%q", len(lines), headerPart)
		}
		for i, l := range lines {
			if cols := displayCols(l); cols > 80 {
				t.Errorf("line %d exceeds 80 cols (%d): %q", i+1, cols, l)
			}
		}
		if !strings.Contains(lines[1], "runtime: inspect") || !strings.Contains(lines[1], "mode: plan") {
			t.Errorf("line 2 = %q", lines[1])
		}
		if strings.Contains(headerPart, "commands:") || strings.Contains(headerPart, hostDisclosure) {
			t.Errorf("Inspect header unexpectedly showed commands disclosure:\n%q", headerPart)
		}
	})

	t.Run("native sandbox prints sandbox policy on line 3", func(t *testing.T) {
		var rt agenttools.SandboxRuntime
		var wantLine3 string
		switch runtime.GOOS {
		case "darwin":
			rt = agenttools.SandboxRuntimeSeatbelt
			wantLine3 = "commands: seatbelt sandbox · network denied"
		case "linux":
			rt = agenttools.SandboxRuntimeBwrap
			wantLine3 = "commands: bwrap sandbox · IP network denied (Unix sockets allowed)"
		default:
			t.Skip("no native sandbox on this OS")
		}
		root := t.TempDir()
		if err := agenttools.ValidateSandbox(agenttools.SandboxConfig{Runtime: rt}, root); err != nil {
			t.Skipf("native sandbox %s unavailable in this environment: %v", rt, err)
		}
		p := openPTY(t)
		resizePTY(t, p, 80)
		stdout := statusTempFile(t, "")
		env := append([]string{"XDG_DATA_HOME=" + t.TempDir(), "XDG_CONFIG_HOME=" + t.TempDir()}, statusEnv...)
		r := startBannerRun(t, p, p.slave, stdout, p.slave, env, append(replArgs(cfg, root), "-sandbox", string(rt))...)
		r.waitPromptIn(stdout)
		r.send("/exit\n")
		if code := r.wait(); code != 0 {
			t.Fatalf("exit = %d\nterminal:\n%q", code, r.norm())
		}
		headerPart, _, _ := strings.Cut(r.norm(), "\n\n")
		lines := compactHeaderLines(t, headerPart)
		if len(lines) != 3 || lines[2] != wantLine3 {
			t.Fatalf("sandbox header = %q, want 3 lines with line 3 %q", lines, wantLine3)
		}
		for i, l := range lines {
			if cols := displayCols(l); cols > 80 {
				t.Errorf("line %d exceeds 80 cols (%d): %q", i+1, cols, l)
			}
		}
	})
}

func TestCompactHeader80ColPTY_VerboseRestoresFullStartup(t *testing.T) {
	cfg := bannerBackend(t)
	p := openPTY(t)
	resizePTY(t, p, 80)
	stdout := statusTempFile(t, "")
	env := append([]string{"XDG_DATA_HOME=" + t.TempDir(), "XDG_CONFIG_HOME=" + t.TempDir()}, statusEnv...)
	r := startBannerRun(t, p, p.slave, stdout, p.slave, env, append(replArgs(cfg, t.TempDir()), "-v")...)
	r.waitPromptIn(stdout)
	r.send("/exit\n")
	if code := r.wait(); code != 0 {
		t.Fatalf("exit = %d\nterminal:\n%q", code, r.norm())
	}
	plain := sgrRE.ReplaceAllString(r.norm(), "")
	for _, want := range []string{"coding agent · ", "── model servers", "── golem", "── details", hintText} {
		if !strings.Contains(plain, want) {
			t.Errorf("-v startup missing %q:\n%s", want, plain)
		}
	}
}

func TestCompactHeader80ColPTY_CriticalDisclosuresVisibleWithoutVerbose(t *testing.T) {
	t.Run("pre-consent remote destination disclosure precedes consent prompt", func(t *testing.T) {
		configPath, root, _ := admissionHarness(t, "https://opencode.invalid/zen/go")
		p := openPTY(t)
		resizePTY(t, p, 80)
		stdout := statusTempFile(t, "")
		env := append([]string{"XDG_DATA_HOME=" + t.TempDir(), "XDG_CONFIG_HOME=" + t.TempDir()}, statusEnv...)
		args := []string{
			"-config", configPath, "-root", root,
			"-no-probe", "-no-cap-probe", "-no-memory", "-no-rag",
			"-no-project-context", "-no-git-context", "-no-auto-index", "-no-session",
		}
		r := startBannerRun(t, p, p.slave, stdout, p.slave, env, args...)
		r.waitFor("remote consent prompt", func() bool {
			return strings.Contains(r.norm(), "Send data to opencode (remote)")
		})
		r.send("y\n")
		r.waitPromptIn(stdout)
		r.send("/exit\n")
		if code := r.wait(); code != 0 {
			t.Fatalf("exit = %d\nterminal:\n%q", code, r.norm())
		}
		plain := sgrRE.ReplaceAllString(r.norm(), "")
		servers := strings.Index(plain, "── model servers")
		consent := strings.Index(plain, "Send data to opencode (remote)")
		header := strings.Index(plain, "golem · ")
		if servers < 0 || consent < servers || header < consent {
			t.Fatalf("want model servers -> consent prompt -> compact header (got %d, %d, %d):\n%s", servers, consent, header, plain)
		}
		noBannerIn(t, "stderr", plain)
		if strings.Contains(plain, "── golem") || strings.Contains(plain, hintText) {
			t.Errorf("unexpected verbose blocks in compact consent run:\n%s", plain)
		}
	})

	t.Run("interrupted undo, unapproved project context, and needs attention appear beneath compact header", func(t *testing.T) {
		cfg := bannerBackend(t)
		data := t.TempDir()
		root := filepath.Join(t.TempDir(), "ws-disclosures")
		if err := os.Mkdir(root, 0o700); err != nil {
			t.Fatal(err)
		}
		t.Setenv("XDG_DATA_HOME", data)
		stageInterruptedUndo(t, root)
		writeTrustDocument(t, root, "project guidance")

		p := openPTY(t)
		resizePTY(t, p, 80)
		stdout := statusTempFile(t, "")
		env := append([]string{"XDG_DATA_HOME=" + data, "XDG_CONFIG_HOME=" + t.TempDir()}, statusEnv...)
		// -feedback with -no-rag triggers a deterministic needs-attention entry;
		// AGENTS.md triggers unapproved project-context review; staged undoing
		// checkpoint triggers the D5 interrupted-undo warning even without -allow-write.
		args := []string{
			"-config", cfg, "-root", root,
			"-no-probe", "-no-cap-probe", "-no-memory", "-no-rag",
			"-no-git-context", "-no-auto-index", "-no-session",
			"-feedback",
		}
		r := startBannerRun(t, p, p.slave, stdout, p.slave, env, args...)
		r.waitPromptIn(stdout)
		r.send("/exit\n")
		if code := r.wait(); code != 0 {
			t.Fatalf("exit = %d\nterminal:\n%q", code, r.norm())
		}
		plain := sgrRE.ReplaceAllString(r.norm(), "")
		if idx := strings.Index(plain, "END-OF-RUN"); idx >= 0 {
			plain = plain[:idx]
		}
		headerIdx := strings.Index(plain, "golem · ")
		cmdIdx := strings.Index(plain, "commands: "+hostDisclosure)
		undoIdx := strings.Index(plain, "an interrupted undo exists (1 checkpoint(s)); /undo resumes it")
		trustIdx := strings.Index(plain, "approve with: /trust sha256:")
		attnIdx := strings.Index(plain, "── 1 needs attention")
		if headerIdx < 0 || cmdIdx < headerIdx || undoIdx < cmdIdx || trustIdx < undoIdx || attnIdx < trustIdx {
			t.Fatalf("critical disclosures not ordered beneath compact header (header=%d cmd=%d undo=%d trust=%d attn=%d):\n%s",
				headerIdx, cmdIdx, undoIdx, trustIdx, attnIdx, plain)
		}
		noBannerIn(t, "stderr", plain)
		if strings.Contains(plain, "── golem") || strings.Contains(plain, "── model servers") || strings.Contains(plain, hintText) {
			t.Errorf("unexpected verbose blocks in compact disclosure run:\n%s", plain)
		}
	})
}
