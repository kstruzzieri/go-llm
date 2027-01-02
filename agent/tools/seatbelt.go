package tools

// Seatbelt (macOS sandbox-exec) profile generation (#442). This file is
// deliberately cross-platform so the profile builder — the security-critical
// string construction — is unit-tested on every CI platform. The Darwin-only
// probe and process wiring live in exec_darwin.go.

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"unicode/utf8"

	"github.com/kstruzzieri/go-llm/agent"
)

// posixCleanAbs reports whether p is an absolute POSIX path in canonical
// spelling. SBPL paths are always POSIX (Seatbelt exists only on macOS), so
// the stdlib path package is used deliberately instead of filepath: the
// builder must behave identically on the Linux CI hosts that unit-test it.
// Canonical spelling matters for security, not style — the kernel normalizes
// paths before matching, so an un-normalized spelling (dot-dot, trailing
// slash) could evade the broad-root string checks while enforcing something
// else entirely.
func posixCleanAbs(p string) bool {
	return strings.HasPrefix(p, "/") && path.Clean(p) == p
}

// sbplQuote renders path as an SBPL string literal. Paths are data: backslash
// and double quote are escaped, and any invalid UTF-8 or Unicode control
// character (which could smuggle profile syntax past the quoting) is rejected
// outright. Valid bytes are preserved exactly — never replaced with U+FFFD.
func sbplQuote(path string) (string, error) {
	if !utf8.ValidString(path) {
		return "", fmt.Errorf("tools: seatbelt path %q is not valid UTF-8", path)
	}
	if containsControl(path) {
		return "", fmt.Errorf("tools: seatbelt path %q contains control characters", path)
	}
	var b strings.Builder
	b.WriteByte('"')
	for _, r := range path {
		if r == '\\' || r == '"' {
			b.WriteByte('\\')
		}
		b.WriteRune(r)
	}
	b.WriteByte('"')
	return b.String(), nil
}

// seatbeltMetadataAncestors returns the sorted, de-duplicated strict parent
// directories (including "/") of every given absolute path. Path resolution
// stats each component, so a deny-default profile needs exact metadata
// literals for the traversal spine of every allowance — and nothing more.
func seatbeltMetadataAncestors(paths []string) ([]string, error) {
	seen := map[string]bool{}
	for _, p := range paths {
		if !posixCleanAbs(p) {
			return nil, fmt.Errorf("tools: seatbelt ancestor computation requires clean absolute paths, got %q", p)
		}
		for dir := path.Dir(p); ; dir = path.Dir(dir) {
			seen[dir] = true
			if dir == "/" {
				break
			}
		}
	}
	out := make([]string, 0, len(seen))
	for dir := range seen {
		out = append(out, dir)
	}
	slices.Sort(out)
	return out, nil
}

// seatbeltPolicy is the per-invocation input to profile generation. All paths
// must already be canonical (symlink-free), except that metadataAncestors,
// the exact file-read-metadata literals, also carries each link node on the
// approved executable's symlink chain at its canonical-parent spelling and,
// with a developer directory (#722), /var and the active developer selection
// link (seatbeltDeveloperLiterals). The builder validates shape and treats
// them as data, performing no filesystem I/O.
type seatbeltPolicy struct {
	workspaceRoot     string
	tempRoot          string
	exePath           string
	systemReadRoots   []string // reviewed system roots and declared roots (#722): read and exec, never write
	metadataAncestors []string
	allowNetwork      bool
	// gitDirs are submodule / linked-worktree git dirs (not named .git);
	// gitReadOnlyDirs are modules-tree directories named hooks or info that
	// are not git dirs, write-denied whole; gitIntermediates are
	// intermediates under a modules container. All are canonical and strictly
	// inside workspaceRoot.
	gitDirs          []string
	gitReadOnlyDirs  []string
	gitIntermediates []string
	// libraryPaths are canonical linked-library files (#923), rendered as
	// read-only file literals; never exec, never a subpath.
	libraryPaths []string
	// workspaceReadOnly omits workspaceRoot from file-write* so only the
	// private temp directory and /dev/null remain writable (#580). When true,
	// git write-deny lists must be empty because workspace writes are already
	// denied wholesale.
	workspaceReadOnly bool
}

// seatbeltBroadRoot rejects allowance positions that would reach beyond the
// reviewed policy: the volume root, bare /System, and the /System/Volumes/Data
// firmlink, which is an alternate mount path to user data on current macOS.
func seatbeltBroadRoot(p string) bool {
	return p == "/" || p == "/System" || p == "/System/Volumes/Data" ||
		strings.HasPrefix(p, "/System/Volumes/Data/")
}

func seatbeltAllowancePath(kind, p string) (string, error) {
	if p == "" {
		return "", fmt.Errorf("tools: seatbelt profile requires a %s path", kind)
	}
	if !posixCleanAbs(p) {
		return "", fmt.Errorf("tools: seatbelt %s path %q must be absolute and in canonical spelling", kind, p)
	}
	if seatbeltBroadRoot(p) {
		return "", fmt.Errorf("tools: seatbelt %s path %q is a broad or data-bearing root", kind, p)
	}
	return sbplQuote(p)
}

// errSeatbeltLibraryPath is the fixed refusal for a library path the builder
// cannot render; it never carries the path (#923).
var errSeatbeltLibraryPath = errors.New("tools: seatbelt library path rejected")

// seatbeltQuotePaths sorts, de-duplicates and validates paths of one kind,
// returning their quoted forms. A "library" failure is reported as
// errSeatbeltLibraryPath only; the path-bearing cause is dropped.
func seatbeltQuotePaths(kind string, in []string) ([]string, error) {
	paths := slices.Compact(slices.Sorted(slices.Values(in)))
	out := make([]string, 0, len(paths))
	for _, p := range paths {
		q, err := seatbeltAllowancePath(kind, p)
		if err != nil {
			if kind == "library" {
				return nil, errSeatbeltLibraryPath
			}
			return nil, err
		}
		out = append(out, q)
	}
	return out, nil
}

// buildSeatbeltProfile renders the SBPL profile for one invocation:
// deny-default, exec and reads restricted to the reviewed system roots and
// declared toolchain roots (#722) + workspace + private temp + the exact
// executable, with read-only device literals,
// metadata scoped to allowed subtrees plus exact traversal ancestors, writes
// restricted to workspace + private temp, and network denied unless the
// approved config allows it. Rendering is deterministic: list inputs are
// sorted and de-duplicated into owned copies.
func buildSeatbeltProfile(p seatbeltPolicy) (string, error) {
	wsQ, err := seatbeltAllowancePath("workspace root", p.workspaceRoot)
	if err != nil {
		return "", err
	}
	tempQ, err := seatbeltAllowancePath("private temp", p.tempRoot)
	if err != nil {
		return "", err
	}
	exeQ, err := seatbeltAllowancePath("executable", p.exePath)
	if err != nil {
		return "", err
	}
	sysQ, err := seatbeltQuotePaths("system read root", p.systemReadRoots)
	if err != nil {
		return "", err
	}
	libQ, err := seatbeltQuotePaths("library", p.libraryPaths)
	if err != nil {
		return "", err
	}
	ancestors := slices.Compact(slices.Sorted(slices.Values(p.metadataAncestors)))
	ancQ := make([]string, 0, len(ancestors))
	for _, dir := range ancestors {
		if !posixCleanAbs(dir) {
			return "", fmt.Errorf("tools: seatbelt metadata ancestor %q must be absolute and in canonical spelling", dir)
		}
		q, err := sbplQuote(dir)
		if err != nil {
			return "", err
		}
		ancQ = append(ancQ, q)
	}

	var b strings.Builder
	b.WriteString("(version 1)\n(deny default)\n")
	b.WriteString("(allow process-fork)\n")

	// Exec must be scoped separately: Seatbelt can execute unreadable binaries.
	for _, op := range []string{"process-exec*", "file-read*"} {
		fmt.Fprintf(&b, "(allow %s", op)
		for _, q := range sysQ {
			fmt.Fprintf(&b, "\n  (subpath %s)", q)
		}
		fmt.Fprintf(&b, "\n  (subpath %s)", wsQ)
		fmt.Fprintf(&b, "\n  (subpath %s)", tempQ)
		fmt.Fprintf(&b, "\n  (literal %s)", exeQ)
		if op == "file-read*" {
			b.WriteString("\n  (literal \"/dev/null\")")
			b.WriteString("\n  (literal \"/dev/random\")")
			b.WriteString("\n  (literal \"/dev/urandom\")")
			for _, q := range libQ {
				fmt.Fprintf(&b, "\n  (literal %s)", q)
			}
		}
		b.WriteString(")\n")
	}

	b.WriteString("(allow file-read-metadata")
	for _, q := range ancQ {
		fmt.Fprintf(&b, "\n  (literal %s)", q)
	}
	b.WriteString(")\n")
	// dyld aborts (SIGABRT) during image loading without read-data on the
	// root directory itself. A literal grants reading "/" the directory —
	// top-level entry names only — never its subtrees.
	b.WriteString("(allow file-read-data (literal \"/\"))\n")
	// The Go runtime (and other modern binaries) reads hardware sysctls at
	// startup ("failed to get system page size" without it). The hw. prefix
	// exposes hardware constants only — never kern.* process information.
	b.WriteString("(allow sysctl-read (sysctl-name-prefix \"hw.\"))\n")

	if p.workspaceReadOnly && (len(p.gitDirs) > 0 || len(p.gitReadOnlyDirs) > 0 || len(p.gitIntermediates) > 0) {
		return "", errors.New("tools: seatbelt read-only workspace policy cannot combine git write-deny lists")
	}

	if p.workspaceReadOnly {
		fmt.Fprintf(&b, "(allow file-write*\n  (subpath %s))\n", tempQ)
	} else {
		fmt.Fprintf(&b, "(allow file-write*\n  (subpath %s)\n  (subpath %s))\n", wsQ, tempQ)
	}
	b.WriteString("(allow file-write-data (literal \"/dev/null\"))\n")

	if !p.workspaceReadOnly {
		deny, err := seatbeltGitMetadataDeny(p.workspaceRoot, p.gitDirs, p.gitReadOnlyDirs, p.gitIntermediates)
		if err != nil {
			return "", err
		}
		b.WriteString(deny)
	}

	if p.allowNetwork {
		b.WriteString("(allow network*)\n")
	}
	return b.String(), nil
}

// Regex tails for the git metadata deny. The ASCII case classes are part of
// the policy: APFS is case-insensitive by default, so ".GIT/hooks" is the
// same directory as ".git/hooks".
const (
	sbplAnyDotGit   = `/(.*/)?\.[gG][iI][tT]`
	sbplHooksInfo   = `/([hH][oO][oO][kK][sS]|[iI][nN][fF][oO])(/.*)?$`
	sbplConfigFiles = `/([cC][oO][nN][fF][iI][gG](\.[wW][oO][rR][kK][tT][rR][eE][eE])?|[cC][oO][mM][mM][oO][nN][dD][iI][rR]|[gG][iI][tT][dD][iI][rR])$`
	sbplContainers  = `/([mM][oO][dD][uU][lL][eE][sS]|[wW][oO][rR][kK][tT][rR][eE][eE][sS])(/[^/]+)?$`
)

// sbplRegex renders an SBPL regex filter anchored at prefix (matched
// literally) followed by the regex tail. The plain-string form is used
// because the #"..." literal cannot carry a double quote; sbplQuote's
// rejections (invalid UTF-8, control characters) pass through.
func sbplRegex(prefix, tail string) (string, error) {
	q, err := sbplQuote("^" + regexp.QuoteMeta(prefix) + tail)
	if err != nil {
		return "", err
	}
	return "(regex " + q + ")", nil
}

// seatbeltGitMetadataDeny renders the (deny file-write*) form that protects
// git metadata inside the workspace (#721): any .git entry, hooks/info,
// config files and module/worktree containers, plus the same set for each
// git dir that is not named .git, each read-only modules-tree directory whole
// (named hooks or info, not a git dir: descendModules clause 2), and the
// direct children of each intermediate directory under a modules container.
// Later rules win in SBPL, so it follows the write allow.
func seatbeltGitMetadataDeny(ws string, gitDirs, readOnlyDirs, intermediates []string) (string, error) {
	norm := func(in []string) ([]string, error) {
		for _, p := range in {
			if !posixCleanAbs(p) || !strings.HasPrefix(p, ws+"/") {
				return nil, fmt.Errorf("tools: seatbelt git path %q must be canonical and inside workspace %q", p, ws)
			}
		}
		return slices.Compact(slices.Sorted(slices.Values(in))), nil
	}
	dirs, err := norm(gitDirs)
	if err != nil {
		return "", err
	}
	readOnly, err := norm(readOnlyDirs)
	if err != nil {
		return "", err
	}
	inters, err := norm(intermediates)
	if err != nil {
		return "", err
	}

	var clauses []string
	add := func(prefix, tail string) error {
		c, err := sbplRegex(prefix, tail)
		if err == nil {
			clauses = append(clauses, c)
		}
		return err
	}
	lit := func(kind, p string) error {
		q, err := sbplQuote(p)
		if err == nil {
			clauses = append(clauses, "("+kind+" "+q+")")
		}
		return err
	}
	for _, tail := range []string{sbplAnyDotGit + "$", sbplAnyDotGit + sbplHooksInfo, sbplAnyDotGit + sbplConfigFiles, sbplAnyDotGit + sbplContainers} {
		if err := add(ws, tail); err != nil {
			return "", err
		}
	}
	for _, g := range dirs {
		for _, c := range [][2]string{{"subpath", "/hooks"}, {"subpath", "/info"}, {"literal", "/config"}, {"literal", "/config.worktree"}, {"literal", "/commondir"}, {"literal", "/gitdir"}} {
			if err := lit(c[0], g+c[1]); err != nil {
				return "", err
			}
		}
		if err := add(g, sbplContainers); err != nil {
			return "", err
		}
	}
	for _, r := range readOnly {
		if err := lit("subpath", r); err != nil {
			return "", err
		}
	}
	for _, i := range inters {
		if err := add(i, "/[^/]+$"); err != nil {
			return "", err
		}
	}
	return "(deny file-write*\n  " + strings.Join(clauses, "\n  ") + ")\n", nil
}

// sandboxChildEnv returns env with every inherited TMPDIR entry removed and
// exactly one TMPDIR naming the private per-invocation directory. Inherited
// TMPDIR values are command input, never authority to widen the profile (D5).
func sandboxChildEnv(env []string, privateTemp string) []string {
	out := make([]string, 0, len(env)+1)
	for _, e := range env {
		if strings.HasPrefix(e, "TMPDIR=") {
			continue
		}
		out = append(out, e)
	}
	return append(out, "TMPDIR="+privateTemp)
}

// pathCovers reports whether root is target or one of its ancestors. An empty
// target is never covered, so an unresolvable home only skips that guard
// instead of rejecting every root.
func pathCovers(root, target string) bool {
	return target != "" && (root == target || strings.HasPrefix(target, root+"/"))
}

// collectSystemRoots canonicalizes fixed system read roots for one
// invocation. Missing roots are omitted (strictly narrower); a root that
// canonicalizes to a broad root per the runtime's predicate, or to the
// workspace/home or a parent of either, fails closed — it must never enter
// the policy, and silently dropping it would hide an attack indicator (a
// system path aliased at or above user data). Shared by the Seatbelt (#442)
// and bwrap (#441) collectors; each passes its own broad-root predicate.
func collectSystemRoots(roots []string, workspaceRoot, home string, broad func(string) bool) ([]string, error) {
	canonical, _, err := collectSystemRootMounts(roots, workspaceRoot, home, broad)
	return canonical, err
}

// collectSystemRootMounts additionally retains each symlink spelling as a
// mount destination for bwrap while keeping the canonical path as authority.
// Seatbelt needs only the canonical roots and uses collectSystemRoots above.
func collectSystemRootMounts(roots []string, workspaceRoot, home string, broad func(string) bool) ([]string, map[string]string, error) {
	out := make([]string, 0, len(roots))
	aliases := make(map[string]string)
	for _, root := range roots {
		canon, err := filepath.EvalSymlinks(root)
		if err != nil {
			continue // missing root: omitted, strictly narrower
		}
		if broad(canon) || !posixCleanAbs(canon) {
			return nil, nil, fmt.Errorf("tools: sandbox system root %q canonicalizes to broad root %q", root, canon)
		}
		if pathCovers(canon, workspaceRoot) || pathCovers(canon, home) {
			return nil, nil, fmt.Errorf("tools: sandbox system root %q (%q) covers the workspace or home", root, canon)
		}
		out = append(out, canon)
		if root != canon {
			aliases[root] = canon
		}
	}
	return out, aliases, nil
}

// seatbeltConfigSupport rejects ceiling fields Seatbelt cannot enforce. The
// #440 contract forbids silently providing less isolation than approved, so an
// unenforceable request fails construction instead of being ignored.
func seatbeltConfigSupport(cfg SandboxConfig) error {
	var unsupported []string
	if cfg.MemoryCapMB != 0 {
		unsupported = append(unsupported, "MemoryCapMB")
	}
	if cfg.CPULimit != 0 {
		unsupported = append(unsupported, "CPULimit")
	}
	if len(cfg.DropCaps) != 0 {
		unsupported = append(unsupported, "DropCaps")
	}
	if len(unsupported) != 0 {
		return fmt.Errorf("tools: seatbelt cannot enforce %s", strings.Join(unsupported, ", "))
	}
	return nil
}

// seatbeltLoaderNote accompanies every nonzero-exit or spawn-failed Seatbelt
// foreground run (#576): the deny-default profile may have refused the
// dynamic loader, an SDK or a cache, and the OS does not always say so. The
// failure keeps its ordinary observation; the note only stops it from
// reading as the command's whole story, and never as a pass.
const seatbeltLoaderNote = "native sandbox (seatbelt) may deny loader, SDK or cache access outside its allowed roots; this is not a passing check"

// SeatbeltLoadBlockedNote is the operator note a Seatbelt command earns when
// its error output carries one of dyld's sandbox refusal markers (#923). It
// is fixed text: it never echoes the output, and it never says the sandbox
// blocked anything, since a command can print a marker itself. Golem matches
// it exactly to name its read-root flag.
const SeatbeltLoadBlockedNote = "native sandbox (seatbelt): the command's error output carries the marker dyld prints when the sandbox blocks a library load; if you confirm which toolchain folder is needed and trust its contents, it can be declared as a read-only root"

// seatbeltBlockedMarkers are the phrasings dyld prints for a load the
// sandbox refused, from strings /usr/lib/dyld on macOS 26.6.2; older
// releases print the older ones.
var seatbeltBlockedMarkers = [...]string{"(blocked by sandbox)", "file system sandbox blocked", "blocked by file system sandbox"}

// seatbeltMarkerCarry is the most bytes blockedLoadWriter carries between
// writes: one less than the longest marker, so a marker split across
// writes still has at least one byte in the newest write.
var seatbeltMarkerCarry = func() int {
	n := 0
	for _, m := range seatbeltBlockedMarkers {
		n = max(n, len(m))
	}
	return n - 1
}()

// seatbeltLoadBlocked reports whether b holds any of dyld's sandbox refusal
// markers. A yes/no answer only: nothing of b is kept or copied.
func seatbeltLoadBlocked(b []byte) bool {
	for _, m := range seatbeltBlockedMarkers {
		if bytes.Contains(b, []byte(m)) {
			return true
		}
	}
	return false
}

// blockedLoadWriter forwards a background command's stderr to w and latches
// seen once a marker has passed through, even split across writes. Between
// writes it keeps an owned copy of at most seatbeltMarkerCarry trailing
// bytes and never retains p, which the caller may reuse. Write is safe for
// concurrent use: mu covers matching and forwarding, so writes reach w one
// at a time and in the order they were matched; seen may be read at any
// time.
type blockedLoadWriter struct {
	w    io.Writer
	mu   sync.Mutex
	tail []byte
	seen atomic.Bool
}

// Write matches all of p, then returns exactly w's result for p. It matches
// p rather than the part w accepted: the command wrote all of p, so a short
// write downstream does not unsay a marker.
func (b *blockedLoadWriter) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if !b.seen.Load() {
		b.match(p)
	}
	return b.w.Write(p)
}

// peer is the stdout writer for a command whose stdout and stderr share b's
// destination. The two streams then no longer share one pipe, since stderr
// must be told apart to be matched; the peer forwards stdout to w unmatched,
// under b's lock, so the destination still sees one write at a time, as it
// would from a shared pipe. Only the interleaving of the two streams can
// differ from the order the command wrote them.
func (b *blockedLoadWriter) peer() io.Writer { return blockedLoadPeer{b} }

// blockedLoadPeer is a blockedLoadWriter's peer: see peer.
type blockedLoadPeer struct{ b *blockedLoadWriter }

// Write forwards q to the shared destination under the writer's lock and
// returns exactly its result.
func (p blockedLoadPeer) Write(q []byte) (int, error) {
	p.b.mu.Lock()
	defer p.b.mu.Unlock()
	return p.b.w.Write(q)
}

// final reports, once the command's output has drained, whether a marker
// passed, and drops the carried tail: unscreened stderr bytes the writer has
// no further use for, which the finished process would otherwise keep, since
// it still references the writer.
func (b *blockedLoadWriter) final() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.tail = nil
	return b.seen.Load()
}

// match checks p, and the carried tail joined to p's head for a marker that
// spans the two, then carries the last bytes of tail+p. Caller holds mu.
func (b *blockedLoadWriter) match(p []byte) {
	joined := append(b.tail, p[:min(len(p), seatbeltMarkerCarry)]...)
	if seatbeltLoadBlocked(joined) || seatbeltLoadBlocked(p) {
		b.seen.Store(true)
		b.tail = nil
		return
	}
	src := joined // all of tail+p when p is shorter than the carry
	if len(p) > seatbeltMarkerCarry {
		src = p
	}
	b.tail = append(b.tail[:0], src[max(0, len(src)-seatbeltMarkerCarry):]...)
}

// cleanupNoteMax bounds one cleanup note so a long cause cannot crowd the
// observation it rides on.
const cleanupNoteMax = 256

// cleanupNote renders a private-temp cleanup failure as one bounded,
// control-safe note line: agent.SanitizePreview escapes, a line break is
// escaped too, and the text is cut to cleanupNoteMax bytes on a rune
// boundary. A nil err (cleanup succeeded) renders "".
func cleanupNote(err error) string {
	if err == nil {
		return ""
	}
	n := "sandbox temp cleanup: " + strings.ReplaceAll(agent.SanitizePreview(err.Error()), "\n", `\n`)
	if len(n) <= cleanupNoteMax {
		return n
	}
	end := cleanupNoteMax
	for end > 0 && !utf8.RuneStart(n[end]) {
		end--
	}
	return n[:end]
}

// cleanupReporter is a background process whose Wait runs a guarded cleanup:
// *seatbeltProcess, and *scratchProcess by delegation. After Wait returns,
// cleanupNote is that cleanup's note, or "" when it succeeded.
type cleanupReporter interface{ cleanupNote() string }

// cleanupNoteOf returns p's cleanup note once p's Wait has returned, or ""
// when p reports none.
func cleanupNoteOf(p backgroundProcess) string {
	if r, ok := p.(cleanupReporter); ok {
		return r.cleanupNote()
	}
	return ""
}

// cleanupNoteError joins a cleanup note onto the error it accompanies.
// errors.Is and errors.As still reach the wrapped error, and a caller that
// renders only its own text for that error recovers the note with notesOf.
type cleanupNoteError struct {
	err  error
	note string
}

// Error is the error's text, then a one-line note after "; ", or a
// multi-line note (the post-run git check's) as one "note: " line each.
func (e *cleanupNoteError) Error() string {
	if !strings.Contains(e.note, "\n") {
		return e.err.Error() + "; " + e.note
	}
	return e.err.Error() + "\nnote: " + strings.ReplaceAll(e.note, "\n", "\nnote: ")
}
func (e *cleanupNoteError) Unwrap() error { return e.err }

// withCleanupNote joins note onto err. A nil err or an empty note returns err
// unchanged: a note never manufactures an error of its own.
func withCleanupNote(err error, note string) error {
	if err == nil || note == "" {
		return err
	}
	return &cleanupNoteError{err: err, note: note}
}

// notesOf returns the cleanup note err carries, if any, as a notes list.
func notesOf(err error) []string {
	var ne *cleanupNoteError
	if errors.As(err, &ne) {
		return []string{ne.note}
	}
	return nil
}
