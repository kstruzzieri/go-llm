//go:build linux

package tools

// Linux Bubblewrap backend (#441): capability probe, per-invocation policy
// collection, and process wiring. The security-critical argv construction
// lives in the cross-platform bwrap.go so it is unit-tested on every CI
// platform.

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/sys/unix"
)

const (
	// bwrapExecPath and prlimitExecPath are the fixed host TCB binaries
	// (bubblewrap and util-linux packaged locations). They are deliberately
	// never resolved through PATH: PATH is command input, not authority.
	bwrapExecPath   = "/usr/bin/bwrap"
	prlimitExecPath = "/usr/bin/prlimit"
	// bwrapProbeTimeout bounds the active capability probe.
	bwrapProbeTimeout = 5 * time.Second
	// bwrapProbeOutputCap bounds captured probe diagnostics.
	bwrapProbeOutputCap = 1024
)

// bwrapProbeFunc is the injectable probe seam for deterministic unit tests.
type bwrapProbeFunc func(ctx context.Context, argv []string) error

// probeBwrapArgv builds the production-prefix probe invocation for one
// config: the exact isolation/capability prefix production uses, an empty
// environment declaration, a broad read-only root acceptable only because
// the probe runs the trusted /bin/true (mirroring Seatbelt's probe, which
// allows every read), both private tmpfs mounts with their production quotas, the argv0
// override used to separate command identity from process-visible spelling,
// and the prlimit chain exactly when the config caps memory.
func probeBwrapArgv(bwrapPath, prlimitPath string, cfg SandboxConfig, capBytes int64) []string {
	args := append([]string{bwrapPath}, bwrapIsolationArgs(cfg.AllowNetwork)...)
	args = append(args, "--clearenv",
		"--ro-bind", "/", "/", "--proc", "/proc", "--dev", "/dev")
	size := strconv.FormatInt(capBytes, 10)
	if capBytes > 0 {
		args = append(args, "--size", size)
	}
	args = append(args, "--tmpfs", "/dev/shm")
	if capBytes > 0 {
		args = append(args, "--size", size)
	}
	args = append(args, "--tmpfs", "/tmp", "--remount-ro", "/dev", "--remount-ro", "/",
		"--argv0", "/bin/true", "/bin/true")
	if capBytes > 0 {
		args = append([]string{prlimitPath, "--as=" + size}, args...)
	}
	return args
}

// probeBwrap actively verifies the host can build the full namespace set — a
// present binary proves nothing (Docker's default seccomp blocks
// CLONE_NEWUSER; Ubuntu 24.04 AppArmor restricts unprivileged user
// namespaces). The chain runs with a non-nil empty environment: the TCB
// inherits nothing from the parent, matching production. Fixed-binary safety
// checks happen separately in the constructor.
func probeBwrap(ctx context.Context, argv []string) error {
	cmd := exec.CommandContext(ctx, argv[0], argv[1:]...)
	cmd.Env = []string{}
	out := &cappedBuffer{cap: bwrapProbeOutputCap}
	cmd.Stdout = out
	cmd.Stderr = out
	// Bound Wait when a descendant of the probed binary outlives it while
	// holding the stdio pipes open, mirroring the runners.
	cmd.WaitDelay = execWaitDelay
	if err := cmd.Run(); err != nil {
		if detail := strings.TrimSpace(string(out.buf)); detail != "" {
			return fmt.Errorf("tools: bwrap sandbox unavailable on this host: %w: %s", err, detail)
		}
		return fmt.Errorf("tools: bwrap sandbox unavailable on this host: %w", err)
	}
	return nil
}

// checkSandboxBinary attests one fixed-path TCB binary against ordinary host
// packaging mistakes (not a compromised TCB): it must exist as a regular,
// non-symlink file, be executable, carry no set-id bits, and not be group or
// other writable.
func checkSandboxBinary(path, install string) error {
	fi, err := os.Lstat(path)
	if err != nil {
		return fmt.Errorf("tools: bwrap sandbox requires %s (install %s): %w", path, install, err)
	}
	mode := fi.Mode()
	if !mode.IsRegular() {
		return fmt.Errorf("tools: bwrap sandbox requires %s (install %s) to be a regular non-symlink file, got mode %v", path, install, mode)
	}
	if mode.Perm()&0o111 == 0 {
		return fmt.Errorf("tools: bwrap sandbox requires %s (install %s): %w", path, install, errNotExecutable)
	}
	if mode&(os.ModeSetuid|os.ModeSetgid) != 0 || mode.Perm()&0o022 != 0 {
		return fmt.Errorf("tools: bwrap sandbox refuses %s: unsafe mode %v (set-id or group/other-writable)", path, mode)
	}
	return nil
}

// collectBwrapLayout inspects the fixed top-level layout entries under root
// ("/" in production; a fake root in tests) and types each present entry as
// a directory bind or a relative symlink to recreate. A layout entry that is
// neither, that links non-relatively, or whose canonical target is not
// covered by the collected read-only roots is an attack indicator and fails
// closed rather than being silently dropped.
func collectBwrapLayout(root string, coveredRoots []string) (dirs []string, links map[string]string, err error) {
	coveredBy := func(target string) bool {
		for _, r := range coveredRoots {
			if target == r || strings.HasPrefix(target, r+"/") {
				return true
			}
		}
		return false
	}
	links = make(map[string]string)
	for _, dest := range bwrapLayoutDirs {
		hostPath := filepath.Join(root, dest)
		fi, lerr := os.Lstat(hostPath)
		if lerr != nil {
			if errors.Is(lerr, fs.ErrNotExist) {
				continue // absent layout entry: strictly narrower
			}
			return nil, nil, fmt.Errorf("tools: bwrap inspect layout entry %q: %w", dest, lerr)
		}
		switch {
		case fi.Mode()&os.ModeSymlink != 0:
			target, rerr := os.Readlink(hostPath)
			if rerr != nil {
				return nil, nil, fmt.Errorf("tools: bwrap inspect layout entry %q: %w", dest, rerr)
			}
			if target == "" || strings.HasPrefix(target, "/") {
				return nil, nil, fmt.Errorf("tools: bwrap layout link %q has non-relative target %q", dest, target)
			}
			canon, cerr := filepath.EvalSymlinks(hostPath)
			if cerr != nil {
				if errors.Is(cerr, fs.ErrNotExist) {
					// Dangling compatibility link: grants nothing, so it is
					// omitted exactly like an absent entry. Debian and Ubuntu
					// ship /lib32 -> usr/lib32 from base-files while the target
					// belongs to separate 32-bit packages, so purging those
					// leaves this shape on an otherwise healthy host. Failing
					// here would break every sandboxed command permanently.
					continue
				}
				return nil, nil, fmt.Errorf("tools: bwrap resolve layout link %q: %w", dest, cerr)
			}
			if !coveredBy(canon) {
				return nil, nil, fmt.Errorf("tools: bwrap layout link %q resolves to %q outside the reviewed read-only roots", dest, canon)
			}
			links[dest] = target
		case fi.IsDir():
			dirs = append(dirs, dest)
		default:
			return nil, nil, fmt.Errorf("tools: bwrap layout entry %q is neither a directory nor a symlink", dest)
		}
	}
	return dirs, links, nil
}

// defaultBwrapCollect is the production per-invocation policy collector:
// canonicalized reviewed system roots (fail-closed on aliasing over the
// workspace or home), their original mount destinations, and the typed
// top-level layout of the real root.
func defaultBwrapCollect(workspaceRoot string) (roots []string, aliases map[string]string, layoutDirs []string, links map[string]string, err error) {
	roots, aliases, err = collectSystemRootMounts(
		bwrapDefaultSystemRoots, workspaceRoot, canonicalHome(), bwrapBroadRoot)
	if err != nil {
		return nil, nil, nil, nil, err
	}
	layoutDirs, links, err = collectBwrapLayout("/", roots)
	if err != nil {
		return nil, nil, nil, nil, err
	}
	return roots, aliases, layoutDirs, links, nil
}

// bwrapBackend runs both command lifetimes inside per-invocation Bubblewrap
// namespaces by rewriting the re-checked spec to the [prlimit] bwrap chain
// and delegating to the host unix implementations.
type bwrapBackend struct {
	bwrapPath   string
	prlimitPath string
	cfg         SandboxConfig
	capBytes    int64 // checked once by bwrapMemoryCapBytes
	runner      commandRunner
	starter     backgroundStarter
	collect     func(workspaceRoot string) (roots []string, aliases map[string]string, layoutDirs []string, links map[string]string, err error)
	// held serializes the post-run checks (holdNewGit) and the before-walks
	// (lockHeld, unlockHeld). Two checks at once could each open up one locked
	// directory, and the second would record the first's temporary mode as
	// the one to put back. It is a one-slot channel, made on first use
	// (heldOnce), so a start waiting behind a check can give up when its
	// admission context ends.
	held          chan struct{}
	heldOnce      sync.Once
	heldContended func() // test observer called when the lock is already occupied
}

// lockHeld takes the post-run check's lock, or returns ctx's error if ctx
// ends first.
func (b *bwrapBackend) lockHeld(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	b.heldOnce.Do(func() { b.held = make(chan struct{}, 1) })
	select {
	case b.held <- struct{}{}:
		return nil
	default:
		if b.heldContended != nil {
			b.heldContended()
		}
	}
	select {
	case b.held <- struct{}{}:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// unlockHeld releases the lock lockHeld took.
func (b *bwrapBackend) unlockHeld() { <-b.held }

// newBwrapExecBackend constructs the real bwrap backend, failing closed when
// the config requests ceilings bwrap cannot enforce or when the active
// capability probe fails.
func newBwrapExecBackend(cfg SandboxConfig) (execBackend, error) {
	return newBwrapExecBackendAt(bwrapExecPath, prlimitExecPath, probeBwrap, cfg)
}

func newBwrapExecBackendAt(bwrapPath, prlimitPath string, probe bwrapProbeFunc, cfg SandboxConfig) (execBackend, error) {
	if err := bwrapConfigSupport(cfg); err != nil {
		return nil, err
	}
	capBytes, err := bwrapMemoryCapBytes(cfg.MemoryCapMB)
	if err != nil {
		return nil, err
	}
	if err := checkSandboxBinary(bwrapPath, "bubblewrap"); err != nil {
		return nil, err
	}
	if capBytes > 0 {
		if err := checkSandboxBinary(prlimitPath, "util-linux"); err != nil {
			return nil, err
		}
	}
	// The probe is this backend's first spawn, and construction (so
	// ValidateSandbox) must fail where every later spawn would (#576).
	if err := bwrapRejectInheritableFDs(); err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(context.Background(), bwrapProbeTimeout)
	defer cancel()
	if err := probe(ctx, probeBwrapArgv(bwrapPath, prlimitPath, cfg, capBytes)); err != nil {
		return nil, err
	}
	return &bwrapBackend{
		bwrapPath:   bwrapPath,
		prlimitPath: prlimitPath,
		cfg:         cfg,
		capBytes:    capBytes,
		runner:      unixRunner{deferScreenNotes: true},
		starter:     unixStarter{},
		collect:     defaultBwrapCollect,
	}, nil
}

// canonicalHome resolves the invoking user's home directory so coverage checks
// compare like paths with EvalSymlinks-resolved policy paths: a symlinked $HOME
// would otherwise miss an alias into its real target. Best-effort — an
// unresolvable home yields "" and only skips the home guard; the workspace
// guard and broad-root rejection still apply.
func canonicalHome() string {
	home, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	if canon, cerr := filepath.EvalSymlinks(home); cerr == nil {
		return canon
	}
	return home
}

// safeEtcPolicyPaths filters the reviewed /etc literals for one invocation.
// An absent or dangling literal is omitted (strictly narrower); any other
// resolution failure fails closed so permission or I/O problems never become
// silent policy changes.
//
// Every present literal is canonicalized and rejected when it resolves to a
// broad root, or to the workspace or home or a parent of either: --ro-bind
// mounts the RESOLVED object at the literal's path, so a symlinked literal
// would otherwise mount an arbitrary subtree — up to all of / — read-only at
// an approved /etc location. This mirrors the discipline collectSystemRoots
// and collectBwrapLayout already apply; an aliased policy path is an attack
// indicator, never silently accepted.
//
// A canonical target outside /etc is legitimate and must stay allowed:
// systemd hosts ship /etc/resolv.conf -> /run/systemd/resolve/stub-resolv.conf,
// and Debian's /etc/alternatives entries point into /usr. Only the broad-root
// and coverage predicates apply, never a "must stay under /etc" rule. The
// returned paths keep their source spelling so each mount lands where the
// approved policy says it does.
func safeEtcPolicyPaths(paths []string, workspaceRoot, home string) ([]string, error) {
	out := make([]string, 0, len(paths))
	for _, p := range paths {
		canon, err := filepath.EvalSymlinks(p)
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				continue
			}
			return nil, fmt.Errorf("tools: bwrap inspect policy path %q: %w", p, err)
		}
		if !posixCleanAbs(canon) || bwrapBroadRoot(canon) {
			return nil, fmt.Errorf("tools: bwrap policy path %q resolves to broad root %q", p, canon)
		}
		if pathCovers(canon, workspaceRoot) || pathCovers(canon, home) {
			return nil, fmt.Errorf("tools: bwrap policy path %q (%q) covers the workspace or home", p, canon)
		}
		fi, err := os.Stat(canon)
		if err != nil {
			return nil, fmt.Errorf("tools: bwrap inspect policy path %q: %w", p, err)
		}
		if !fi.Mode().IsRegular() && !fi.IsDir() {
			return nil, fmt.Errorf("tools: bwrap policy path %q is neither a regular file nor a directory", p)
		}
		out = append(out, p)
	}
	return out, nil
}

// bwrapRejectSymlinkedGitMetadata fails the spawn when a discovered git
// metadata entry is a symbolic link (#721 R-13). A bind mount follows the
// link: its target turns read-only while the link node, in a writable git
// dir, stays replaceable (measured: rm .git/hooks && mkdir .git/hooks then
// plants a hook), and a dangling link fails bwrap itself.
func bwrapRejectSymlinkedGitMetadata(root string, metadata []string) error {
	for _, p := range metadata {
		rel, err := filepath.Rel(root, p)
		if err != nil {
			return fmt.Errorf("tools: bwrap inspect git metadata %q: %w", p, err)
		}
		rel = filepath.ToSlash(rel)
		fi, err := os.Lstat(p)
		if err != nil {
			return fmt.Errorf("tools: bwrap inspect git metadata %q: %w", rel, err)
		}
		if fi.Mode()&fs.ModeSymlink != 0 {
			return fmt.Errorf("tools: bwrap cannot protect git metadata %q: it is a symbolic link; replace the link with the file or directory itself (for hooks, core.hooksPath keeps them in the working tree)", rel)
		}
	}
	return nil
}

// bwrapRejectInheritableFDs is the shared descriptor audit over Linux's
// per-process descriptor directory, with no exemption.
func bwrapRejectInheritableFDs() error {
	return rejectInheritableFDs("bwrap", "/proc/self/fd", nil)
}

// prepare validates the re-checked spec, collects the per-invocation policy,
// and rewrites the spec to the [prlimit] bwrap chain. The outer chain
// receives a non-nil empty environment — the approved payload environment
// crosses only as --setenv policy arguments, so loader-control variables can
// never reach the TCB binaries. The stamped WorkspaceRoot is consumed as-is;
// re-resolving it here could silently change the policy after approval. It
// also returns the workspace walk the mounts came from, the before-layout of
// the post-run check (holdNewGit).
func (b *bwrapBackend) prepare(spec execSpec) (execSpec, sandboxGitLayout, error) {
	return b.prepareContext(context.Background(), spec)
}

// prepareContext is prepare under ctx: a wait for another job's post-run
// check, and the before-walk itself, end with ctx's error once ctx ends.
func (b *bwrapBackend) prepareContext(ctx context.Context, spec execSpec) (execSpec, sandboxGitLayout, error) {
	if len(spec.Argv) == 0 || spec.Path == "" || spec.Dir == "" {
		return execSpec{}, sandboxGitLayout{}, errors.New("tools: bwrap requires a non-empty argv, executable path, and working directory")
	}
	if spec.WorkspaceRoot == "" {
		return execSpec{}, sandboxGitLayout{}, errors.New("tools: bwrap requires a workspace root in the exec spec")
	}
	if !posixCleanAbs(spec.WorkspaceRoot) || bwrapBroadRoot(spec.WorkspaceRoot) {
		return execSpec{}, sandboxGitLayout{}, fmt.Errorf("tools: bwrap workspace root %q must be a canonical non-root path", spec.WorkspaceRoot)
	}
	roots, aliases, layoutDirs, links, err := b.collect(spec.WorkspaceRoot)
	if err != nil {
		return execSpec{}, sandboxGitLayout{}, err
	}
	etc := append([]string(nil), bwrapEtcLiterals...)
	if b.cfg.AllowNetwork {
		etc = append(etc, bwrapNetworkEtcLiterals...)
	}
	etc, err = safeEtcPolicyPaths(etc, spec.WorkspaceRoot, canonicalHome())
	if err != nil {
		return execSpec{}, sandboxGitLayout{}, err
	}
	// Resolve the approved executable before it becomes a bind source.
	// --ro-bind resolves its source in the kernel, so binding a symlink
	// spelling would mount whatever the link points at when bwrap runs, not
	// what was approved — and a workspace symlink is writable by the payload
	// itself, which the disclosed same-UID race does not cover. Binding the
	// canonical target closes that and matches the Seatbelt backend, which
	// has always canonicalized here. Execute that same path so namespace or
	// cwd changes cannot make the approved spelling resolve to another file;
	// --argv0 retains the spelling only as inert process-visible data.
	canonExe, err := filepath.EvalSymlinks(spec.Path)
	if err != nil {
		return execSpec{}, sandboxGitLayout{}, fmt.Errorf("tools: bwrap resolve executable target: %w", err)
	}
	fi, serr := os.Stat(canonExe)
	if serr != nil {
		return execSpec{}, sandboxGitLayout{}, fmt.Errorf("tools: bwrap inspect executable target: %w", serr)
	}
	if !fi.Mode().IsRegular() {
		return execSpec{}, sandboxGitLayout{}, fmt.Errorf("tools: bwrap executable %q resolves to a non-regular file", spec.Path)
	}
	// The resolved target must be the approved object (spec.ExeIdentity,
	// #553) before it becomes the bind source and the launched path. This is
	// the last executable check before bwrap builds the namespace: it binds
	// the object, not its bytes, and is not atomic with bwrap's own bind-time
	// resolution of canonExe; a swap after it stays the documented residual
	// (#484). A nil identity is refused, never skipped.
	if spec.ExeIdentity == nil || !os.SameFile(fi, spec.ExeIdentity) {
		return execSpec{}, sandboxGitLayout{}, errors.New("executable changed since approval; retry")
	}
	// The workspace walk rejects an inode linked outside the workspace and
	// finds the git layout the argv mounts read-only or un-renamable (#721).
	// It is the last workspace walk before spawn: metadata created after it
	// is residual R1, and a change racing it is the documented same-UID race.
	// It takes held, so another job's post-run check cannot have a directory
	// opened up or half held under it.
	// The root is pinned first, so the post-run check can tell whether the
	// path still names the directory this walk saw (pinWorkspace).
	pin, err := pinWorkspace(spec.WorkspaceRoot)
	if err != nil {
		return execSpec{}, sandboxGitLayout{}, fmt.Errorf("tools: pin sandbox workspace: %w", err)
	}
	pinnedRoot := procFd(int(pin.Fd())) + "/."
	fail := func(err error) (execSpec, sandboxGitLayout, error) {
		_ = pin.Close()
		return execSpec{}, sandboxGitLayout{}, err
	}
	if err := b.lockHeld(ctx); err != nil {
		return fail(err)
	}
	layout, err := inspectSandboxWorkspaceNamed(ctx, newPathRootView(pinnedRoot, filepath.WalkDir), spec.WorkspaceRoot)
	b.unlockHeld()
	if err != nil {
		return fail(err)
	}
	layout.pin, layout.root = pin, spec.WorkspaceRoot
	if err := bwrapRejectSymlinkedGitMetadata(pinnedRoot, layout.metadata); err != nil {
		return fail(err)
	}
	// bwrap's mount sources and destinations use the approved workspace path.
	mountPaths := func(paths []string) []string {
		for i, p := range paths {
			rel, _ := filepath.Rel(pinnedRoot, p)
			paths[i] = filepath.Join(spec.WorkspaceRoot, rel)
		}
		return paths
	}
	args, err := buildBwrapArgs(bwrapPolicy{
		workspaceRoot:     spec.WorkspaceRoot,
		exePath:           canonExe,
		chdir:             spec.Dir,
		systemReadRoots:   roots,
		systemRootAliases: aliases,
		topLevelDirs:      layoutDirs,
		topLevelLinks:     links,
		etcLiterals:       etc,
		payloadEnv:        sandboxChildEnv(spec.Env, "/tmp"),
		allowNetwork:      b.cfg.AllowNetwork,
		tmpfsSizeBytes:    b.capBytes,
		gitWritable:       mountPaths(slices.Concat(layout.dotGitDirs, layout.gitDirs)),
		gitReadOnly: mountPaths(slices.Concat(layout.containers, layout.intermediates, layout.metadata,
			layout.moduleReadOnly, layout.gitFiles)),
	})
	if err != nil {
		return fail(err)
	}
	wrapped := spec
	wrapped.Env = []string{} // non-nil: the outer prlimit/bwrap chain inherits nothing
	wrapped.Path = b.bwrapPath
	wrapped.Argv = append(append(append([]string{"bwrap"}, args...), "--argv0", spec.Path, canonExe), spec.Argv[1:]...)
	if b.capBytes > 0 {
		wrapped.Argv = append([]string{"prlimit", "--as=" + strconv.FormatInt(b.capBytes, 10), b.bwrapPath}, wrapped.Argv[1:]...)
		wrapped.Path = b.prlimitPath
	}
	if err := bwrapRejectInheritableFDs(); err != nil {
		return fail(err)
	}
	if !sameWorkspaceRoot(layout) {
		return fail(errors.New("tools: sandbox workspace moved or replaced before spawn"))
	}
	if err := ctx.Err(); err != nil {
		return fail(err)
	}
	return wrapped, layout, nil
}

// pinWorkspace opens the approved workspace without following a final link.
func pinWorkspace(root string) (*os.File, error) {
	fd, err := unix.Open(root, workspaceSearchFlags|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, err
	}
	return os.NewFile(uintptr(fd), root), nil
}

// sameWorkspaceRoot reports whether the approved path still resolves to its pin.
func sameWorkspaceRoot(l sandboxGitLayout) bool {
	var pinned, now unix.Stat_t
	return l.pin != nil && unix.Fstat(int(l.pin.Fd()), &pinned) == nil && unix.Lstat(l.root, &now) == nil &&
		pinned.Dev == now.Dev && pinned.Ino == now.Ino
}

// workspaceRebound reports a changed workspace path using the command's screen.
func workspaceRebound(l sandboxGitLayout, screen *outputScreen) string {
	if sameWorkspaceRoot(l) {
		return ""
	}
	name, ok := screenedName(screen, l.root)
	if !ok {
		return "WARNING: skipped the post-run git check at " + withheldPath
	}
	return "WARNING: the workspace was moved or replaced during the run; the post-run git check was skipped (" + name + ")"
}

// closePin releases l's pinned root, if any.
func closePin(l sandboxGitLayout) {
	if l.pin != nil {
		_ = l.pin.Close()
	}
}

// Run executes one foreground command inside its per-invocation namespaces.
// The private tmpfs mounts vanish with the namespace. Once the command
// returns, on every path, the post-run check sets aside the git machinery it
// created, and its notes join the result's, which exec renders on the error
// paths too.
func (b *bwrapBackend) Run(ctx context.Context, spec execSpec) (execResult, error) {
	wrapped, before, err := b.prepareContext(ctx, spec)
	if err != nil {
		return execResult{TimedOut: errors.Is(err, context.DeadlineExceeded)}, err
	}
	defer closePin(before)
	res, err := b.runner.Run(ctx, wrapped)
	held := spec.reportSandboxNotes(b.holdNewGit(before, spec.Screen))
	if spec.Screen != nil {
		res.Notes = append(res.Notes, spec.Screen.notes()...)
	}
	res.Notes = append(res.Notes, held...)
	return res, err
}

// Start launches one background command through the same preparation as Run;
// the manager's group-termination and reap semantics are untouched. The
// post-run check runs when the job exits (heldGitProcess). When the starter
// fails, the child may have run already (unixStarter.Start kills and reaps it
// when it cannot observe its exit), so the check runs then too, and its notes
// join the error.
func (b *bwrapBackend) Start(spec execSpec, stdout, stderr io.Writer) (backgroundProcess, error) {
	return b.StartContext(context.Background(), spec, stdout, stderr)
}

// StartContext is Start under ctx, the start's admission context: while the
// start waits for another job's post-run check or walks the workspace, and
// just before it spawns, an ended ctx ends it with ctx's error, so a start
// cancelled while queued never launches. Once spawned, the job has its own
// lifetime.
func (b *bwrapBackend) StartContext(ctx context.Context, spec execSpec, stdout, stderr io.Writer) (backgroundProcess, error) {
	wrapped, before, err := b.prepareContext(ctx, spec)
	if err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		closePin(before)
		return nil, err
	}
	proc, err := b.starter.Start(wrapped, stdout, stderr)
	if err != nil {
		defer closePin(before)
		return nil, withCleanupNote(err, strings.Join(spec.reportSandboxNotes(b.holdNewGit(before, spec.Screen)), "\n"))
	}
	return &heldGitProcess{backgroundProcess: proc, check: func() []string {
		defer closePin(before)
		return spec.reportSandboxNotes(b.holdNewGit(before, spec.Screen))
	}}, nil
}

// holdNewGit is the post-run check (#802): it walks the workspace again,
// sets aside the git machinery that is new since before (prepare's walk) and
// returns the notes, warnings included, capped (heldNotes). One backend's
// checks, and its before-walks, run one at a time (held). When the
// workspace path no longer names the directory prepare pinned, before the
// after-walk or after it, the check holds nothing and says so: the baseline
// is another directory's. The hold reaches the workspace through the pin.
// Every path a note shows passes through screen, the command's credential
// screen, first (screenedName): one it flags, or cannot screen, is withheld.
func (b *bwrapBackend) holdNewGit(before sandboxGitLayout, screen *outputScreen) []string {
	// Cleanup still runs when the command itself was canceled. The separate
	// budget includes waiting behind checks and examining the new workspace.
	ctx, cancel := context.WithTimeout(context.Background(), heldCleanupTimeout)
	defer cancel()
	return b.holdNewGitContext(ctx, before, screen)
}

const heldCleanupTimeout = 30 * time.Second
const incompleteGitCheck = "WARNING: the post-run git check was incomplete (time budget ended); check the workspace before using git"

func (b *bwrapBackend) holdNewGitContext(ctx context.Context, before sandboxGitLayout, screen *outputScreen) []string {
	if err := b.lockHeld(ctx); err != nil {
		return []string{incompleteGitCheck}
	}
	defer b.unlockHeld()
	if w := workspaceRebound(before, screen); w != "" {
		return []string{w}
	}
	runID := newHeldRunID()
	after := inspectSandboxWorkspaceAfterPinned(ctx, before.baseline.view, before.pin, screen)
	if w := workspaceRebound(before, screen); w != "" {
		var notes heldNotes
		notes.add(w, false)
		for _, msg := range after.warnings {
			notes.add(msg, false)
		}
		return notes.lines(runID)
	}
	after.pin = before.pin
	var notes heldNotes
	items := compareGitMachinery(ctx, before, after, func(p, why string) {
		rel, _ := filepath.Rel(after.root, p)
		name, ok := screenedName(screen, rel)
		if !ok {
			notes.add("WARNING: could not check for new git metadata at "+withheldPath, false)
			return
		}
		notes.add("WARNING: could not compare "+name+" with its state before the run ("+why+
			"); do not run git there until you have checked it", false)
	})
	reportGitHolds(ctx, after, items, runID, notes.add)
	if ctx.Err() != nil {
		notes.first = incompleteGitCheck
	}
	return notes.lines(runID)
}

// heldNotesMax is the most note lines one post-run check reports; the
// command decides how many items it plants.
const heldNotesMax = 50

// heldNotes retains a bounded sample for each priority and counts every detail.
type heldNotes struct {
	first                            string // workspace-wide warning, shown even if the detail samples are full
	warnings, details                []heldNoteSample
	total, warningCount, renameCount int
}

type heldNoteSample struct {
	line    string
	renamed bool
}

// add counts the note even when its priority already has a full sample.
func (n *heldNotes) add(line string, renamed bool) {
	n.total++
	if renamed {
		n.renameCount++
	}
	sample := &n.details
	if strings.HasPrefix(line, "WARNING:") {
		n.warningCount++
		sample = &n.warnings
	}
	if len(*sample) < heldNotesMax {
		*sample = append(*sample, heldNoteSample{line: line, renamed: renamed})
	}
}

// lines reserves the final line for counts on overflow.
func (n *heldNotes) lines(runID string) []string {
	total, warnings := n.total, n.warningCount
	var out []string
	if n.first != "" {
		out = append(out, n.first)
		total++
		warnings++
	}
	keep := heldNotesMax
	if total > keep {
		keep--
	}
	renames := n.renameCount
	for _, sample := range [][]heldNoteSample{n.warnings, n.details} {
		for _, note := range sample {
			if len(out) == keep {
				break
			}
			out = append(out, note.line)
			if note.renamed {
				renames--
			}
		}
	}
	if total <= keep {
		return out
	}
	summary := fmt.Sprintf("… and %d more notes (%d reporting renames, %d with warnings, run %s)", total-keep, renames, max(0, warnings-keep), runID)
	if renames > 0 {
		summary += "; look for *.golem-held-" + runID + "* to find renamed entries"
	}
	return append(out, summary)
}

// newHeldRunID is a fresh run id for held names: eight random hex digits.
func newHeldRunID() string {
	var id [4]byte
	_, _ = rand.Read(id[:]) // crypto/rand.Read never fails
	return hex.EncodeToString(id[:])
}

// heldGitProcess runs the post-run check once the background process's Wait
// returns. PID and Kill delegate unchanged, and the check never changes what
// Wait returns; its notes are the cleanupNote the manager reads at reap. The
// inner process (on Linux a *unixProcess) reports no note of its own.
type heldGitProcess struct {
	backgroundProcess
	check   func() []string
	checked sync.Once
	note    string // set by the first Wait; read only after Wait returns
}

// Wait waits for the process, then runs the check, only on the first call,
// so a second Wait keeps the first check's notes.
func (p *heldGitProcess) Wait() (int, bool, error) {
	code, managerKilled, err := p.backgroundProcess.Wait()
	p.checked.Do(func() {
		p.note = strings.Join(p.check(), "\n")
		p.check = nil // drops the before-walk's snapshot, which the job no longer needs
	})
	return code, managerKilled, err
}

// cleanupNote implements cleanupReporter: the check's notes, one per line,
// or "".
func (p *heldGitProcess) cleanupNote() string { return p.note }
