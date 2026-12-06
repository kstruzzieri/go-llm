package tools

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestSBPLQuotePreservesBytesAndEscapes(t *testing.T) {
	tests := []struct {
		name string
		in   string
		want string
	}{
		{"plain", "/private/tmp/ws", `"/private/tmp/ws"`},
		{"quote and backslash", `/tmp/we"ird\dir (1)`, `"/tmp/we\"ird\\dir (1)"`},
		{"non-ascii preserved", "/tmp/wörk/über", `"/tmp/wörk/über"`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := sbplQuote(tt.in)
			if err != nil {
				t.Fatal(err)
			}
			if got != tt.want {
				t.Fatalf("sbplQuote(%q) = %s, want %s", tt.in, got, tt.want)
			}
		})
	}
}

func TestSBPLQuoteRejectsHostileBytes(t *testing.T) {
	tests := map[string]string{
		"newline":      "/tmp/a\nb",
		"nul":          "/tmp/a\x00b",
		"esc":          "/tmp/a\x1bb",
		"del":          "/tmp/a\x7fb",
		"carriage":     "/tmp/a\rb",
		"c1 nel":       "/tmp/a\u0085b",
		"invalid utf8": "/tmp/a\xffb",
	}
	for name, path := range tests {
		t.Run(name, func(t *testing.T) {
			if _, err := sbplQuote(path); err == nil {
				t.Fatalf("sbplQuote(%q) accepted hostile bytes", path)
			}
		})
	}
}

func TestSeatbeltMetadataAncestors(t *testing.T) {
	got, err := seatbeltMetadataAncestors([]string{
		"/private/tmp/ws", "/usr/lib", "/private/tmp/pt", "/bin/echo",
	})
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"/", "/bin", "/private", "/private/tmp", "/usr"}
	if len(got) != len(want) {
		t.Fatalf("ancestors = %q, want %q", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("ancestors = %q, want %q", got, want)
		}
	}
}

func TestSeatbeltMetadataAncestorsRejectsRelative(t *testing.T) {
	if _, err := seatbeltMetadataAncestors([]string{"relative/path"}); err == nil {
		t.Fatal("relative path accepted")
	}
}

func basePolicy() seatbeltPolicy {
	return seatbeltPolicy{
		workspaceRoot:     "/private/tmp/ws",
		tempRoot:          "/private/tmp/pt",
		exePath:           "/bin/echo",
		systemReadRoots:   []string{"/usr/lib", "/bin"},
		metadataAncestors: []string{"/", "/usr", "/private", "/private/tmp"},
	}
}

func mustProfile(t *testing.T, p seatbeltPolicy) string {
	t.Helper()
	prof, err := buildSeatbeltProfile(p)
	if err != nil {
		t.Fatal(err)
	}
	return prof
}

// TestSeatbeltProfileGolden pins the ENTIRE rendered profile byte-for-byte.
// The profile is the enforced security policy; any change to the template must
// consciously rewrite this expectation.
func TestSeatbeltProfileGolden(t *testing.T) {
	want := `(version 1)
(deny default)
(allow process-fork)
(allow process-exec*
  (subpath "/bin")
  (subpath "/usr/lib")
  (subpath "/private/tmp/ws")
  (subpath "/private/tmp/pt")
  (literal "/bin/echo"))
(allow file-read*
  (subpath "/bin")
  (subpath "/usr/lib")
  (subpath "/private/tmp/ws")
  (subpath "/private/tmp/pt")
  (literal "/bin/echo")
  (literal "/dev/null")
  (literal "/dev/random")
  (literal "/dev/urandom"))
(allow file-read-metadata
  (literal "/")
  (literal "/private")
  (literal "/private/tmp")
  (literal "/usr"))
(allow file-read-data (literal "/"))
(allow sysctl-read (sysctl-name-prefix "hw."))
(allow file-write*
  (subpath "/private/tmp/ws")
  (subpath "/private/tmp/pt"))
(allow file-write-data (literal "/dev/null"))
(deny file-write*
  (regex "^/private/tmp/ws/(.*/)?\\.[gG][iI][tT]$")
  (regex "^/private/tmp/ws/(.*/)?\\.[gG][iI][tT]/([hH][oO][oO][kK][sS]|[iI][nN][fF][oO])(/.*)?$")
  (regex "^/private/tmp/ws/(.*/)?\\.[gG][iI][tT]/([cC][oO][nN][fF][iI][gG](\\.[wW][oO][rR][kK][tT][rR][eE][eE])?|[cC][oO][mM][mM][oO][nN][dD][iI][rR]|[gG][iI][tT][dD][iI][rR])$")
  (regex "^/private/tmp/ws/(.*/)?\\.[gG][iI][tT]/([mM][oO][dD][uU][lL][eE][sS]|[wW][oO][rR][kK][tT][rR][eE][eE][sS])(/[^/]+)?$"))
`
	// containment: GITMETA-BUILDERS
	if got := mustProfile(t, basePolicy()); got != want {
		t.Fatalf("profile mismatch:\n--- got ---\n%s\n--- want ---\n%s", got, want)
	}
}

func TestSeatbeltProfileNetworkGate(t *testing.T) {
	denied := mustProfile(t, basePolicy())
	if strings.Contains(denied, "network") {
		t.Fatalf("default profile must not mention network:\n%s", denied)
	}
	p := basePolicy()
	p.allowNetwork = true
	allowed := mustProfile(t, p)
	if !strings.HasSuffix(allowed, "(allow network*)\n") {
		t.Fatalf("allowNetwork profile missing trailing network allowance:\n%s", allowed)
	}
	if strings.TrimSuffix(allowed, "(allow network*)\n") != denied {
		t.Fatal("network gate must be the only difference between the two profiles")
	}
}

// TestSeatbeltProfileScopesMetadata proves metadata permission is never
// emitted without filters: the unfiltered forms would grant global stat.
func TestSeatbeltProfileScopesMetadata(t *testing.T) {
	prof := mustProfile(t, basePolicy())
	for _, forbidden := range []string{
		"(allow file-read-metadata)",
		"(allow file-read-metadata\n)",
		"(allow sysctl-read)",
	} {
		if strings.Contains(prof, forbidden) {
			t.Fatalf("profile contains unfiltered metadata allowance:\n%s", prof)
		}
	}
	if !strings.Contains(prof, "(allow file-read-metadata\n  (literal \"/\")") {
		t.Fatalf("profile missing filtered metadata block:\n%s", prof)
	}
}

func TestSeatbeltProfileRequiredFields(t *testing.T) {
	tests := map[string]func(*seatbeltPolicy){
		"workspace": func(p *seatbeltPolicy) { p.workspaceRoot = "" },
		"temp":      func(p *seatbeltPolicy) { p.tempRoot = "" },
		"exe":       func(p *seatbeltPolicy) { p.exePath = "" },
	}
	for name, mutate := range tests {
		t.Run(name, func(t *testing.T) {
			p := basePolicy()
			mutate(&p)
			if _, err := buildSeatbeltProfile(p); err == nil {
				t.Fatalf("profile built without required %s field", name)
			}
		})
	}
}

// TestSeatbeltProfileRejectsBroadRoots pins the D1 fail-closed rule: the
// volume root and the Data-volume alias (which reaches user data) can never
// be rendered into any allowance position.
func TestSeatbeltProfileRejectsBroadRoots(t *testing.T) {
	tests := map[string]func(*seatbeltPolicy){
		"slash system root":     func(p *seatbeltPolicy) { p.systemReadRoots = []string{"/"} },
		"system":                func(p *seatbeltPolicy) { p.systemReadRoots = []string{"/System"} },
		"data volume":           func(p *seatbeltPolicy) { p.systemReadRoots = []string{"/System/Volumes/Data"} },
		"data descendant":       func(p *seatbeltPolicy) { p.systemReadRoots = []string{"/System/Volumes/Data/Users"} },
		"slash workspace":       func(p *seatbeltPolicy) { p.workspaceRoot = "/" },
		"data alias workspace":  func(p *seatbeltPolicy) { p.workspaceRoot = "/System/Volumes/Data/private/tmp/ws" },
		"slash temp":            func(p *seatbeltPolicy) { p.tempRoot = "/" },
		"data alias temp":       func(p *seatbeltPolicy) { p.tempRoot = "/System/Volumes/Data/tmp/x" },
		"data alias executable": func(p *seatbeltPolicy) { p.exePath = "/System/Volumes/Data/Users/x/tool" },
		"relative system root":  func(p *seatbeltPolicy) { p.systemReadRoots = []string{"usr/lib"} },
		"relative workspace":    func(p *seatbeltPolicy) { p.workspaceRoot = "private/tmp/ws" },
		// Un-normalized spellings must be rejected outright: the kernel
		// normalizes paths before matching, so a dot-dot spelling could evade
		// the broad-root string check while enforcing something else entirely.
		"dot-dot data evasion": func(p *seatbeltPolicy) {
			p.systemReadRoots = []string{"/System/Volumes/../Volumes/Data/Users"}
		},
		"dot-dot to volume root": func(p *seatbeltPolicy) { p.workspaceRoot = "/private/tmp/ws/../../.." },
		"trailing slash":         func(p *seatbeltPolicy) { p.tempRoot = "/private/tmp/pt/" },
		"trailing dot":           func(p *seatbeltPolicy) { p.workspaceRoot = "/private/tmp/ws/." },
	}
	for name, mutate := range tests {
		t.Run(name, func(t *testing.T) {
			p := basePolicy()
			mutate(&p)
			if _, err := buildSeatbeltProfile(p); err == nil {
				t.Fatalf("%s rendered into the profile", name)
			}
		})
	}
}

func TestSeatbeltProfileRejectsHostilePathBytes(t *testing.T) {
	p := basePolicy()
	p.workspaceRoot = "/tmp/ws\n(allow default)"
	if _, err := buildSeatbeltProfile(p); err == nil {
		t.Fatal("control character in workspace path must fail profile generation")
	}
}

func TestSeatbeltProfileDeterministicOverInputOrder(t *testing.T) {
	a := basePolicy()
	a.systemReadRoots = []string{"/usr/lib", "/bin", "/bin"}
	a.metadataAncestors = []string{"/private/tmp", "/", "/usr", "/private", "/usr"}
	a.libraryPaths = []string{"/opt/lib/b.dylib", "/opt/lib/a.dylib", "/opt/lib/b.dylib"}
	b := basePolicy()
	b.libraryPaths = []string{"/opt/lib/a.dylib", "/opt/lib/b.dylib"}
	pa := mustProfile(t, a)
	if pa != mustProfile(t, b) {
		t.Fatal("input order/duplication changed the rendered profile")
	}
	for _, lib := range []string{"/opt/lib/a.dylib", "/opt/lib/b.dylib"} {
		if strings.Count(pa, "(literal \""+lib+"\")") != 1 {
			t.Fatal("a library literal is not rendered exactly once")
		}
	}
}

// blockOf returns the text of the "(allow <op>" form, from its opening paren
// through the matching close, skipping SBPL string literals. It fails if the
// form is absent or never closes.
func blockOf(t *testing.T, prof, op string) string {
	t.Helper()
	start := strings.Index(prof, "(allow "+op+"\n")
	if start < 0 {
		t.Fatalf("no %s rule", op)
	}
	depth, inStr := 0, false
	for i := start; i < len(prof); i++ {
		c := prof[i]
		switch {
		case inStr && c == '\\':
			i++
		case c == '"':
			inStr = !inStr
		case inStr:
		case c == '(':
			depth++
		case c == ')':
			depth--
			if depth == 0 {
				return prof[start : i+1]
			}
		}
	}
	t.Fatalf("cannot identify the close of the %s rule", op)
	return ""
}

func TestSeatbeltBlockOfStopsAtOwnClose(t *testing.T) {
	prof := "(allow file-read*\n  (literal \"/a/)b\\\"(c\")\n  (subpath \"/x\"))\n" +
		"  (allow file-read*\n  (literal \"/sibling\"))\n(allow other\n  (literal \"/z\"))\n"
	got := blockOf(t, prof, "file-read*")
	want := "(allow file-read*\n  (literal \"/a/)b\\\"(c\")\n  (subpath \"/x\"))"
	if got != want {
		t.Fatalf("blockOf = %q, want %q", got, want)
	}
	if strings.Contains(got, "/sibling") {
		t.Fatal("blockOf ran past its own close")
	}
}

func TestSeatbeltProfileLibraryPaths(t *testing.T) {
	const lib = "/opt/homebrew/Cellar/readline/8.3.6/lib/libreadline.8.3.dylib"
	p := basePolicy()
	p.libraryPaths = []string{lib}
	prof := mustProfile(t, p)
	lit := "(literal \"" + lib + "\")"
	if !strings.Contains(blockOf(t, prof, "file-read*"), lit) {
		t.Fatal("library literal missing from the file-read* block")
	}
	if strings.Contains(blockOf(t, prof, "process-exec*"), lib) {
		t.Fatal("library path rendered in the process-exec* block")
	}
	if strings.Count(prof, lib) != 1 {
		t.Fatal("library path rendered outside the file-read* literal")
	}
	for _, line := range strings.Split(prof, "\n") {
		if strings.Contains(line, "(subpath ") && strings.Contains(line, lib) {
			t.Fatal("library path rendered as a subpath")
		}
	}
	// Control: with no libraries the golden profile is unchanged.
	if strings.Contains(mustProfile(t, basePolicy()), "libreadline") {
		t.Fatal("control profile mentions the library")
	}
}

func TestSeatbeltProfileRejectsBroadLibraryPaths(t *testing.T) {
	p := basePolicy()
	p.libraryPaths = []string{"/opt/lib/ok.dylib"}
	mustProfile(t, p) // control: a good path builds
	const want = "tools: seatbelt library path rejected"
	for _, tc := range []struct{ name, path string }{
		{"volume root", "/"},
		{"bare System", "/System"},
		{"data volume file", "/System/Volumes/Data/Users/x/lib.dylib"},
		{"relative", "relative.dylib"},
		{"dot-dot", "/a/../b.dylib"},
		{"control byte", "/a/\x01.dylib"},
		{"invalid utf8", "/a/\xff.dylib"},
		{"empty", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := basePolicy()
			p.libraryPaths = []string{"/opt/lib/ok.dylib", tc.path}
			_, err := buildSeatbeltProfile(p)
			if !errors.Is(err, errSeatbeltLibraryPath) {
				t.Fatalf("library path not refused with the fixed error (err nil: %v)", err == nil)
			}
			if err.Error() != want {
				t.Fatal("library refusal text is not the fixed diagnostic")
			}
		})
	}
}

func TestSeatbeltConfigSupport(t *testing.T) {
	for name, cfg := range map[string]SandboxConfig{
		"memory": {Runtime: SandboxRuntimeSeatbelt, MemoryCapMB: 512},
		"cpu":    {Runtime: SandboxRuntimeSeatbelt, CPULimit: 1.5},
		"caps":   {Runtime: SandboxRuntimeSeatbelt, DropCaps: []string{"NET_RAW"}},
	} {
		t.Run(name, func(t *testing.T) {
			err := seatbeltConfigSupport(cfg)
			if err == nil || !strings.Contains(err.Error(), "seatbelt") {
				t.Fatalf("unenforceable field accepted: %v", err)
			}
		})
	}
	if err := seatbeltConfigSupport(SandboxConfig{
		Runtime: SandboxRuntimeSeatbelt, AllowNetwork: true,
	}); err != nil {
		t.Fatalf("AllowNetwork must be supported: %v", err)
	}
}

func TestSeatbeltChildEnvReplacesTMPDIR(t *testing.T) {
	env := sandboxChildEnv(
		[]string{"PATH=/usr/bin", "TMPDIR=/", "HOME=/Users/x", "TMPDIR=/etc"},
		"/private/tmp/pt1")
	var tmpdirs, rest []string
	for _, e := range env {
		if strings.HasPrefix(e, "TMPDIR=") {
			tmpdirs = append(tmpdirs, e)
		} else {
			rest = append(rest, e)
		}
	}
	// containment: ENV-SEATBELT
	if len(tmpdirs) != 1 || tmpdirs[0] != "TMPDIR=/private/tmp/pt1" {
		t.Fatalf("TMPDIR entries = %q, want exactly the private directory", tmpdirs)
	}
	if len(rest) != 2 || rest[0] != "PATH=/usr/bin" || rest[1] != "HOME=/Users/x" {
		t.Fatalf("non-TMPDIR entries altered: %q", rest)
	}
}

func TestSeatbeltChildEnvAddsTMPDIRWhenAbsent(t *testing.T) {
	env := sandboxChildEnv([]string{"PATH=/usr/bin"}, "/private/tmp/pt2")
	if len(env) != 2 || env[1] != "TMPDIR=/private/tmp/pt2" {
		t.Fatalf("env = %q, want appended private TMPDIR", env)
	}
}

func TestSeatbeltCollectSystemRootsCanonicalizesAndOmitsMissing(t *testing.T) {
	base := t.TempDir()
	real := filepath.Join(base, "real")
	if err := os.Mkdir(real, 0o755); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(base, "link")
	if err := os.Symlink(real, link); err != nil {
		t.Fatal(err)
	}
	canonReal, err := filepath.EvalSymlinks(real)
	if err != nil {
		t.Fatal(err)
	}
	got, err := collectSystemRoots(
		[]string{link, filepath.Join(base, "missing")}, "/w", "/home/u", seatbeltBroadRoot)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0] != canonReal {
		t.Fatalf("roots = %q, want [%q] (canonicalized, missing omitted)", got, canonReal)
	}
}

// TestSeatbeltCollectSystemRootsFailsClosed pins D1's collector rule: a fixed
// root that canonicalizes to a broad root or to a parent of the workspace or
// home errors out — it never silently enters or leaves the profile.
func TestSeatbeltCollectSystemRootsFailsClosed(t *testing.T) {
	base := t.TempDir()
	toRoot := filepath.Join(base, "toroot")
	if err := os.Symlink("/", toRoot); err != nil {
		t.Fatal(err)
	}
	canonBase, err := filepath.EvalSymlinks(base)
	if err != nil {
		t.Fatal(err)
	}
	tests := map[string]struct {
		roots []string
		ws    string
		home  string
	}{
		"canonicalizes to volume root": {[]string{toRoot}, "/w", "/home/u"},
		"parent of workspace":          {[]string{canonBase}, filepath.Join(canonBase, "ws"), "/home/u"},
		"equals workspace":             {[]string{canonBase}, canonBase, "/home/u"},
		"parent of home":               {[]string{canonBase}, "/w", filepath.Join(canonBase, "me")},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			if _, err := collectSystemRoots(tt.roots, tt.ws, tt.home, seatbeltBroadRoot); err == nil {
				t.Fatalf("%s accepted into the profile", name)
			}
		})
	}
}

// TestRenderSandboxLineSeatbeltTempPrivate pins the seatbelt preview: the user
// approves the private-temp policy as part of the sandbox line. Other runtimes
// must not gain the marker (see TestRenderSandboxLine's container pin).
func TestRenderSandboxLineSeatbeltTempPrivate(t *testing.T) {
	cfg := mustNormalizeSandbox(t, SandboxConfig{Runtime: SandboxRuntimeSeatbelt})
	got := renderSandboxLine(cfg)
	want := `runtime="seatbelt" network=denied memory_cap=none cpu_limit=none drop_caps=[] temp=private git_metadata=ro`
	if got != want {
		t.Fatalf("renderSandboxLine() = %q, want %q", got, want)
	}
}

// TestSeatbeltCleanupNoteIsBoundedAndControlSafe pins the cleanup note text
// (#576): control bytes, including a line break, render as inert escapes, and
// a long cause is cut to 256 bytes on a rune boundary. The 4-byte rune makes
// a plain byte cut at 256 split one.
func TestSeatbeltCleanupNoteIsBoundedAndControlSafe(t *testing.T) {
	got := cleanupNote(errors.New("temp\x1b[2J\r\ngone"))
	if want := `sandbox temp cleanup: temp\x1b[2J\r\ngone`; got != want {
		t.Fatalf("control bytes not neutralized\n got: %q\nwant: %q", got, want)
	}
	got = cleanupNote(errors.New(strings.Repeat("\U0001D11E", 100)))
	if want := "sandbox temp cleanup: " + strings.Repeat("\U0001D11E", 58); got != want {
		t.Fatalf("long note not cut at the last whole rune within 256 bytes\n got: %q (%d bytes)\nwant: %q",
			got, len(got), want)
	}
}

// TestSeatbeltCleanupNoteNeverWrapsNilError: a note with no error to carry it
// returns nil, never an error value whose Error() would dereference nil.
func TestSeatbeltCleanupNoteNeverWrapsNilError(t *testing.T) {
	if err := withCleanupNote(nil, "sandbox temp cleanup: x"); err != nil {
		t.Fatalf("withCleanupNote(nil, note) = %#v; want nil", err)
	}
}

func TestSBPLRegexQuotes(t *testing.T) {
	got, err := sbplRegex(`/w/a+b (v2)"q`, "$")
	if err != nil {
		t.Fatal(err)
	}
	// containment: GITMETA-BUILDERS
	if want := `(regex "^/w/a\\+b \\(v2\\)\"q$")`; got != want {
		t.Fatalf("got %s, want %s", got, want)
	}
	if _, err := sbplRegex("/w/\x01", "$"); err == nil {
		t.Fatal("control character must be rejected")
	}
}

func gitAnchorPolicy() seatbeltPolicy {
	p := basePolicy()
	p.gitDirs = []string{"/private/tmp/ws/.git/worktrees/wt", "/private/tmp/ws/.git/modules/libs/a"}
	p.gitReadOnlyDirs = []string{"/private/tmp/ws/.git/modules/libs/Hooks", "/private/tmp/ws/.git/modules/hooks"}
	p.gitIntermediates = []string{"/private/tmp/ws/.git/modules/libs"}
	return p
}

func TestSeatbeltProfileGitAnchors(t *testing.T) {
	want := `(deny file-write*
  (regex "^/private/tmp/ws/(.*/)?\\.[gG][iI][tT]$")
  (regex "^/private/tmp/ws/(.*/)?\\.[gG][iI][tT]/([hH][oO][oO][kK][sS]|[iI][nN][fF][oO])(/.*)?$")
  (regex "^/private/tmp/ws/(.*/)?\\.[gG][iI][tT]/([cC][oO][nN][fF][iI][gG](\\.[wW][oO][rR][kK][tT][rR][eE][eE])?|[cC][oO][mM][mM][oO][nN][dD][iI][rR]|[gG][iI][tT][dD][iI][rR])$")
  (regex "^/private/tmp/ws/(.*/)?\\.[gG][iI][tT]/([mM][oO][dD][uU][lL][eE][sS]|[wW][oO][rR][kK][tT][rR][eE][eE][sS])(/[^/]+)?$")
  (subpath "/private/tmp/ws/.git/modules/libs/a/hooks")
  (subpath "/private/tmp/ws/.git/modules/libs/a/info")
  (literal "/private/tmp/ws/.git/modules/libs/a/config")
  (literal "/private/tmp/ws/.git/modules/libs/a/config.worktree")
  (literal "/private/tmp/ws/.git/modules/libs/a/commondir")
  (literal "/private/tmp/ws/.git/modules/libs/a/gitdir")
  (regex "^/private/tmp/ws/\\.git/modules/libs/a/([mM][oO][dD][uU][lL][eE][sS]|[wW][oO][rR][kK][tT][rR][eE][eE][sS])(/[^/]+)?$")
  (subpath "/private/tmp/ws/.git/worktrees/wt/hooks")
  (subpath "/private/tmp/ws/.git/worktrees/wt/info")
  (literal "/private/tmp/ws/.git/worktrees/wt/config")
  (literal "/private/tmp/ws/.git/worktrees/wt/config.worktree")
  (literal "/private/tmp/ws/.git/worktrees/wt/commondir")
  (literal "/private/tmp/ws/.git/worktrees/wt/gitdir")
  (regex "^/private/tmp/ws/\\.git/worktrees/wt/([mM][oO][dD][uU][lL][eE][sS]|[wW][oO][rR][kK][tT][rR][eE][eE][sS])(/[^/]+)?$")
  (subpath "/private/tmp/ws/.git/modules/hooks")
  (subpath "/private/tmp/ws/.git/modules/libs/Hooks")
  (regex "^/private/tmp/ws/\\.git/modules/libs/[^/]+$"))
`
	// containment: GITMETA-BUILDERS
	if got := mustProfile(t, gitAnchorPolicy()); !strings.Contains(got, "(allow file-write-data (literal \"/dev/null\"))\n"+want+"") || strings.Count(got, "(deny file-write*") != 1 {
		t.Fatalf("git deny block missing or misordered:\n%s\n--- want ---\n%s", got, want)
	}
}

func TestSeatbeltProfileRejectsGitPathsOutsideWorkspace(t *testing.T) {
	// containment: GITMETA-BUILDERS
	for _, bad := range []string{"/private/tmp/other/.git/modules/m", "/private/tmp/ws/../x/.git/modules/m", "/private/tmp/ws", "/private/tmp/wsx/.git/modules/m", "relative"} {
		p := basePolicy()
		p.gitDirs = []string{bad}
		if _, err := buildSeatbeltProfile(p); err == nil || !strings.Contains(err.Error(), bad) {
			t.Errorf("gitDirs %q: err = %v, want error naming the path", bad, err)
		}
		p = basePolicy()
		p.gitReadOnlyDirs = []string{bad}
		if _, err := buildSeatbeltProfile(p); err == nil || !strings.Contains(err.Error(), bad) {
			t.Errorf("gitReadOnlyDirs %q: err = %v, want error naming the path", bad, err)
		}
		p = basePolicy()
		p.gitIntermediates = []string{bad}
		if _, err := buildSeatbeltProfile(p); err == nil || !strings.Contains(err.Error(), bad) {
			t.Errorf("gitIntermediates %q: err = %v, want error naming the path", bad, err)
		}
	}
}

func TestSeatbeltProfileGitDeterministic(t *testing.T) {
	want := mustProfile(t, gitAnchorPolicy())
	p := basePolicy()
	p.gitDirs = []string{"/private/tmp/ws/.git/modules/libs/a", "/private/tmp/ws/.git/worktrees/wt", "/private/tmp/ws/.git/modules/libs/a"}
	p.gitReadOnlyDirs = []string{"/private/tmp/ws/.git/modules/hooks", "/private/tmp/ws/.git/modules/libs/Hooks", "/private/tmp/ws/.git/modules/hooks"}
	p.gitIntermediates = []string{"/private/tmp/ws/.git/modules/libs", "/private/tmp/ws/.git/modules/libs"}
	// containment: GITMETA-BUILDERS
	if got := mustProfile(t, p); got != want {
		t.Fatalf("not deterministic:\n%s\n%s", got, want)
	}
}

// TestSeatbeltLoadBlocked: each dyld marker, alone or inside a dyld-shaped
// line, reads as a blocked load; an ordinary refusal or the bare word
// sandbox does not.
func TestSeatbeltLoadBlocked(t *testing.T) {
	for i, m := range blockedLoadMarkers {
		if !seatbeltLoadBlocked([]byte(m)) {
			t.Errorf("marker %d alone: not matched", i)
		}
		if !seatbeltLoadBlocked([]byte(blockedLoadLine(m))) {
			t.Errorf("marker %d in a dyld-shaped line: not matched", i)
		}
	}
	for i, s := range []string{"", "Operation not permitted", "sandbox", "cat: /x/.ssh/id: Operation not permitted\n"} {
		if seatbeltLoadBlocked([]byte(s)) {
			t.Errorf("non-marker %d: matched", i)
		}
	}
}

// blockedLoadMarkers are dyld's three sandbox refusal phrasings (spec 8.2),
// spelled here rather than read from seatbeltBlockedMarkers so that
// dropping one there fails its rows.
var blockedLoadMarkers = []string{"(blocked by sandbox)", "file system sandbox blocked", "blocked by file system sandbox"}

// blockedLoadLine is a synthetic dyld-shaped refusal carrying marker m.
func blockedLoadLine(m string) string {
	return "dyld[4242]: Library not loaded: /opt/fix/lib/libfix.dylib\n" +
		"  Referenced from: <00000000-0000-0000-0000-000000000000> /opt/fix/bin/prog\n" +
		"  Reason: tried: '/opt/fix/lib/libfix.dylib' " + m + ", '/usr/lib/libfix.dylib' (no such file)\n"
}

// recordingWriter keeps every byte written to it and answers each Write
// with n (capped at len(p)) and err when err is set, else len(p), nil.
// Safe for concurrent use.
type recordingWriter struct {
	mu  sync.Mutex
	got []byte
	n   int
	err error
}

func (w *recordingWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.got = append(w.got, p...)
	if w.err != nil {
		return min(w.n, len(p)), w.err
	}
	return len(p), nil
}

// TestSeatbeltBlockedLoadWriter: for every marker, the writer latches seen
// whether the marker arrives in one write, split at any byte boundary,
// one byte at a time, or from a buffer the caller overwrites after each
// write; it never latches without a marker; and every write reaches the
// downstream writer unchanged, its (n, err) returned as is.
func TestSeatbeltBlockedLoadWriter(t *testing.T) {
	// feed writes each chunk through a fresh writer and returns it with
	// what downstream received. reuse copies each chunk into one buffer
	// and overwrites that buffer with junk after the write.
	feed := func(t *testing.T, chunks [][]byte, reuse bool) (*blockedLoadWriter, []byte) {
		t.Helper()
		down := &recordingWriter{}
		w := &blockedLoadWriter{w: down}
		buf := make([]byte, 0, 256)
		for _, c := range chunks {
			p := c
			if reuse {
				buf = append(buf[:0], c...)
				p = buf
			}
			if n, err := w.Write(p); n != len(p) || err != nil {
				t.Fatalf("write: n %d of %d, err %v", n, len(p), err)
			}
			if reuse {
				for i := range buf {
					buf[i] = '#'
				}
			}
		}
		return w, down.got
	}
	for i, m := range blockedLoadMarkers {
		line := blockedLoadLine(m)
		at := strings.Index(line, m)
		t.Run(fmt.Sprintf("marker %d", i), func(t *testing.T) {
			if w, got := feed(t, [][]byte{[]byte(line)}, false); !w.seen.Load() || string(got) != line {
				t.Errorf("one write: seen %v, downstream intact %v", w.seen.Load(), string(got) == line)
			}
			for _, reuse := range []bool{false, true} {
				for cut := range len(line) + 1 {
					w, got := feed(t, [][]byte{[]byte(line[:cut]), []byte(line[cut:])}, reuse)
					if !w.seen.Load() || string(got) != line {
						t.Errorf("split at %d (reuse %v): seen %v, downstream intact %v", cut, reuse, w.seen.Load(), string(got) == line)
					}
				}
				var bytewise [][]byte
				for j := range len(line) {
					bytewise = append(bytewise, []byte{line[j]})
				}
				if w, got := feed(t, bytewise, reuse); !w.seen.Load() || string(got) != line {
					t.Errorf("one byte at a time (reuse %v): seen %v, downstream intact %v", reuse, w.seen.Load(), string(got) == line)
				}
			}
			// The marker less its last byte, then a different byte: no
			// write ever holds the marker, nor do any two joined.
			near := line[:at+len(m)-1] + "\x00" + line[at+len(m):]
			for cut := range len(near) + 1 {
				if w, _ := feed(t, [][]byte{[]byte(near[:cut]), []byte(near[cut:])}, true); w.seen.Load() {
					t.Errorf("a marker cut short, split at %d: seen", cut)
				}
			}
			// Present twice: seen latches at the first marker and holds.
			w := &blockedLoadWriter{w: io.Discard}
			for j, c := range []string{line, "ordinary output\n", line} {
				if _, _ = w.Write([]byte(c)); !w.seen.Load() {
					t.Errorf("present twice: not seen after write %d", j)
				}
			}
		})
	}
	t.Run("absent", func(t *testing.T) {
		chunks := [][]byte{[]byte("cat: /x/.ssh/id: Operation not permitted\n"), []byte("sandbox"), []byte(" blocked\n")}
		if w, _ := feed(t, chunks, true); w.seen.Load() {
			t.Error("seen with no marker")
		}
	})
	t.Run("downstream result passes through", func(t *testing.T) {
		errShort := errors.New("short write")
		down := &recordingWriter{n: 3, err: errShort}
		w := &blockedLoadWriter{w: down}
		p := []byte(blockedLoadLine(blockedLoadMarkers[0]))
		n, err := w.Write(p)
		if n != 3 || err != errShort {
			t.Errorf("Write returned n %d err %v; want 3 and the downstream error", n, err)
		}
		if !bytes.Equal(down.got, p) {
			t.Error("downstream did not receive the write unchanged")
		}
		if !w.seen.Load() {
			t.Error("a short downstream write hid the marker the command wrote")
		}
	})
	// hammer writes 50 copies of p through each writer, all concurrently.
	hammer := func(ws []io.Writer, ps [][]byte) {
		var wg sync.WaitGroup
		for i, w := range ws {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for range 50 {
					_, _ = w.Write(ps[i])
				}
			}()
		}
		wg.Wait()
	}
	ordinary := []byte("ordinary output\n")
	marked := []byte(blockedLoadLine(blockedLoadMarkers[1]))
	t.Run("concurrent writes", func(t *testing.T) {
		sink := &overlapSink{}
		w := &blockedLoadWriter{w: sink}
		ws := []io.Writer{w, w, w, w}
		hammer(ws, [][]byte{marked, ordinary, ordinary, ordinary})
		if !w.seen.Load() || sink.overlaps.Load() != 0 {
			t.Errorf("seen %v, overlapping writes downstream %d; want seen and none", w.seen.Load(), sink.overlaps.Load())
		}
		if want := int64(50*len(marked) + 150*len(ordinary)); sink.bytes.Load() != want {
			t.Errorf("downstream got %d bytes; want %d", sink.bytes.Load(), want)
		}
	})
	t.Run("aliased destination", func(t *testing.T) {
		// One destination for both streams: the peer (stdout) shares the
		// writer's lock, so no writes overlap, and only stderr's bytes
		// are matched.
		sink := &overlapSink{}
		w := &blockedLoadWriter{w: sink}
		hammer([]io.Writer{w, w.peer()}, [][]byte{ordinary, marked})
		if w.seen.Load() || sink.overlaps.Load() != 0 {
			t.Errorf("seen %v from a stdout marker, overlapping writes %d; want neither", w.seen.Load(), sink.overlaps.Load())
		}
		hammer([]io.Writer{w, w.peer()}, [][]byte{marked, ordinary})
		if !w.seen.Load() || sink.overlaps.Load() != 0 {
			t.Errorf("seen %v from a stderr marker, overlapping writes %d; want seen and none", w.seen.Load(), sink.overlaps.Load())
		}
		if want := int64(100 * (len(marked) + len(ordinary))); sink.bytes.Load() != want {
			t.Errorf("downstream got %d bytes; want %d", sink.bytes.Load(), want)
		}
	})
}

// overlapSink counts Write calls that overlap another in flight; each call
// lingers so an unserialized caller overlaps. It keeps no bytes, only a
// count, so it needs no lock of its own.
type overlapSink struct {
	inFlight, overlaps atomic.Int32
	bytes              atomic.Int64
}

func (s *overlapSink) Write(p []byte) (int, error) {
	if s.inFlight.Add(1) > 1 {
		s.overlaps.Add(1)
	}
	time.Sleep(20 * time.Microsecond)
	s.bytes.Add(int64(len(p)))
	s.inFlight.Add(-1)
	return len(p), nil
}
