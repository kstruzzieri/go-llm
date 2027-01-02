//go:build darwin

package tools

// macOS Seatbelt (sandbox-exec) backend (#442): Darwin-only capability probe
// and process wiring. The security-critical SBPL rendering lives in the
// cross-platform seatbelt.go so it is unit-tested on every CI platform.

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

const (
	// seatbeltExecPath is the system sandbox-exec binary. Deprecated by Apple
	// but functional; its absence or inability to apply a profile fails
	// construction — never a silent host fallback.
	seatbeltExecPath = "/usr/bin/sandbox-exec"
	// seatbeltProbeTimeout bounds the active capability probe.
	seatbeltProbeTimeout = 5 * time.Second
	// seatbeltProbeOutputCap bounds captured probe diagnostics.
	seatbeltProbeOutputCap = 1024
	// seatbeltProbeExe and its argv are what the probe runs under the rendered
	// profile. Reaching /usr/bin/true through /usr/bin/env exercises the exec
	// filter on a second binary: /usr/bin/true alone is masked by its own exe
	// literal, so a broken exec scope would still let it run (probe-experiments
	// in the #708 evidence).
	seatbeltProbeExe = "/usr/bin/env"
)

var seatbeltProbeArgv = []string{"env", "/usr/bin/true"}

// probeSeatbelt actively verifies the host can apply the profile this backend
// renders: file checks first, then a run of /usr/bin/env /usr/bin/true through
// the backend's own prepare on a throwaway workspace. Existence does not imply
// usability: inside a sandbox, applying a deny-default profile fails with
// "sandbox_apply: Operation not permitted", so a stat-only check would be a
// false positive. Rendering the real profile (not a fixed one) means a macOS
// release that rejects any rule the backend uses fails startup here, rather
// than passing and then failing every command. The probe stays deny-default by
// construction (the rendered profile is), so nested-sandbox detection is
// unchanged. It does NOT prove a given toolchain loads, nor detect read-root
// drift: the dyld shared cache maps through the shared region, so /usr/bin/true
// runs even under a narrowed read set.
func probeSeatbelt(ctx context.Context, b *seatbeltBackend) error {
	fi, err := os.Stat(b.execPath)
	if err != nil {
		return fmt.Errorf("tools: seatbelt requires %s: %w", b.execPath, err)
	}
	if !isExecutableFile(fi) {
		return fmt.Errorf("tools: seatbelt requires %s: %w", b.execPath, errNotExecutable)
	}
	ws, cleanupWS, err := b.newProbeWorkspace()
	if err != nil {
		return err
	}
	probeErr := b.runProbe(ctx, ws)
	// The probe owns this workspace; a cleanup failure fails construction so a
	// native session never starts over a leaked probe directory.
	if cerr := cleanupWS(); cerr != nil {
		cleanErr := fmt.Errorf("tools: seatbelt probe workspace cleanup failed: %w", cerr)
		if probeErr != nil {
			return errors.Join(probeErr, cleanErr)
		}
		return cleanErr
	}
	return probeErr
}

// newProbeWorkspace creates the throwaway 0700 workspace the probe prepares a
// profile for, under the backend's temp base, with the same canonical-parent
// and identity guard prepare uses for the private temp. The returned cleanup is
// the identity-checked remover.
func (b *seatbeltBackend) newProbeWorkspace() (string, func() error, error) {
	canonBase, err := filepath.EvalSymlinks(b.tempBase)
	if err != nil {
		return "", nil, fmt.Errorf("tools: seatbelt probe temp base: %w", err)
	}
	dir, err := os.MkdirTemp(b.tempBase, "go-llm-seatbelt-probe-*")
	if err != nil {
		return "", nil, fmt.Errorf("tools: seatbelt probe workspace: %w", err)
	}
	created, err := os.Lstat(dir)
	if err != nil {
		_ = os.Remove(dir)
		return "", nil, fmt.Errorf("tools: seatbelt probe workspace identity: %w", err)
	}
	canon, err := filepath.EvalSymlinks(dir)
	if err != nil {
		_ = os.RemoveAll(dir)
		return "", nil, fmt.Errorf("tools: seatbelt probe workspace: %w", err)
	}
	if !posixCleanAbs(canon) || seatbeltBroadRoot(canon) || filepath.Dir(canon) != canonBase {
		_ = os.RemoveAll(dir)
		return "", nil, fmt.Errorf("tools: seatbelt probe workspace %q has an unexpected parent", canon)
	}
	// cleanup targets the created spelling, whose identity was recorded; canon
	// is handed to prepare as the workspace root.
	return canon, seatbeltTempCleanup(dir, created), nil
}

// runProbe renders the backend's profile for ws and runs the probe command
// under it through the backend's own runner — the same path every command
// takes. prepare's own private-temp cleanup runs here; its failure fails the
// probe too. The probe runs no post-run check: its workspace is its own
// throwaway directory, so it releases the pin with the temp.
func (b *seatbeltBackend) runProbe(ctx context.Context, ws string) (err error) {
	exeID, err := os.Stat(seatbeltProbeExe)
	if err != nil {
		return fmt.Errorf("tools: seatbelt requires %s: %w", seatbeltProbeExe, err)
	}
	wrapped, before, cleanup, err := b.prepareContext(ctx, execSpec{
		Path:          seatbeltProbeExe,
		Argv:          seatbeltProbeArgv,
		Dir:           ws,
		WorkspaceRoot: ws,
		ExeIdentity:   exeID,
		Screen:        probeScreen(),
	})
	if err != nil {
		return fmt.Errorf("tools: seatbelt unavailable on this host: %w", err)
	}
	defer func() {
		closePin(before)
		if cleanupErr := cleanup(); cleanupErr != nil {
			err = errors.Join(err, fmt.Errorf("tools: seatbelt probe private temp cleanup failed: %w", cleanupErr))
		}
	}()
	res, runErr := b.runner.Run(ctx, wrapped)
	if runErr != nil {
		return fmt.Errorf("tools: seatbelt unavailable on this host: %w", runErr)
	}
	if res.ExitCode != 0 {
		detail := strings.TrimSpace(string(res.Stderr) + " " + string(res.Stdout))
		if len(detail) > seatbeltProbeOutputCap {
			detail = detail[:seatbeltProbeOutputCap]
		}
		if detail != "" {
			return fmt.Errorf("tools: seatbelt unavailable on this host: exit %d: %s", res.ExitCode, detail)
		}
		return fmt.Errorf("tools: seatbelt unavailable on this host: exit %d", res.ExitCode)
	}
	return nil
}

// seatbeltNetsrcControl names the kernel control libSystem's resolver opens
// in this process after a hostname lookup that returns several addresses
// ("localhost", for one; a single-address lookup was not seen to open it) and
// leaves without FD_CLOEXEC; the Go runtime cannot mark it.
const seatbeltNetsrcControl = "com.apple.netsrc"

// sysprotoControl is SYSPROTO_CONTROL from <sys/sys_domain.h>, which
// x/sys/unix does not export.
const sysprotoControl = 2

// seatbeltRejectInheritableFDs is the shared descriptor audit over macOS's
// per-process descriptor directory (#576). It exempts libSystem's netsrc
// socket because nativeSpawn always excludes non-stdio descriptors in the
// child (POSIX_SPAWN_CLOEXEC_DEFAULT), even when a host concurrently replaces
// the recognized socket. The audit leaves parent descriptors and locks intact.
// Every other inheritable descriptor is refused, including other kernel
// controls (a leaked utun socket is IP egress).
func seatbeltRejectInheritableFDs() error {
	return rejectInheritableFDs("seatbelt", "/dev/fd", netsrcControlSocket(kernelControlID, unix.Getpeername))
}

// netsrcControlSocket identifies resolver sockets the audit may exempt:
// fd is a kernel control socket (AF_SYSTEM/AF_SYS_CONTROL, hence
// SYSPROTO_CONTROL) connected to the netsrc control, whose id is
// resolved at most once per audit. A family match alone is never enough,
// and any getpeername or id-resolution error refuses. getsockname is not
// consulted: kernel control sockets do not support it (EOPNOTSUPP).
func netsrcControlSocket(controlID func(string) (uint32, error), peer func(int) (unix.Sockaddr, error)) func(int) bool {
	var id uint32
	var idErr error
	resolved := false
	return func(fd int) bool {
		if !resolved {
			resolved = true
			id, idErr = controlID(seatbeltNetsrcControl)
		}
		if idErr != nil || id == 0 {
			return false
		}
		sa, err := peer(fd)
		if err != nil {
			return false
		}
		ctl, ok := sa.(*unix.SockaddrCtl)
		return ok && ctl.ID == id
	}
}

// kernelControlID resolves a kernel control's id (CTLIOCGINFO) through a
// temporary control socket, marked close-on-exec under ForkLock so no
// concurrent spawn inherits it, and closed before returning.
func kernelControlID(name string) (uint32, error) {
	syscall.ForkLock.RLock()
	s, err := unix.Socket(unix.AF_SYSTEM, unix.SOCK_DGRAM, sysprotoControl)
	if err == nil {
		if _, err = unix.FcntlInt(uintptr(s), unix.F_SETFD, unix.FD_CLOEXEC); err != nil {
			_ = unix.Close(s)
		}
	}
	syscall.ForkLock.RUnlock()
	if err != nil {
		return 0, err
	}
	defer func() { _ = unix.Close(s) }()
	var info unix.CtlInfo
	copy(info.Name[:], name)
	if err := unix.IoctlCtlInfo(s, &info); err != nil {
		return 0, err
	}
	return info.Id, nil
}

// seatbeltProbeFunc is the injectable probe seam for deterministic unit tests.
// It receives the constructed backend so the probe can render and apply the
// backend's own profile.
type seatbeltProbeFunc func(context.Context, *seatbeltBackend) error

// seatbeltTempBase is the fixed parent for private per-invocation temp
// directories. Deliberately NOT the ambient TMPDIR: inherited temp locations
// are command input, never policy (D5).
const seatbeltTempBase = "/private/tmp"

// seatbeltMaxSymlinkHops bounds one seatbeltWalkLinks walk. It
// exceeds the kernel's MAXSYMLINKS (32), so every chain the kernel can
// resolve fits; a longer chain could never launch and fails closed.
const seatbeltMaxSymlinkHops = 40

// seatbeltDefaultSystemRoots is the reviewed, minimal read-only system
// execution surface (D1). Broad mutable roots (/System, /usr, /Library,
// /private/etc, /dev, Homebrew prefixes) are deliberately absent — on current
// macOS /System/Volumes/Data aliases user data, and the rest are not runtime
// prerequisites. Additions require a demonstrated denial, the narrowest
// filtered rule, and a cross-platform profile test.
var seatbeltDefaultSystemRoots = []string{
	"/System/Library",
	"/System/Cryptexes/OS",
	"/usr/bin",
	"/usr/lib",
	"/usr/libexec",
	"/usr/share",
	"/bin",
	"/sbin",
}

// seatbeltBackend runs both command lifetimes under per-invocation Seatbelt
// profiles by rewriting the re-checked spec to sandbox-exec and delegating to
// the host unix implementations.
//
// Both lifetimes start sandbox-exec through posix_spawn (nativeSpawn), not
// os/exec, so a command never inherits this process's launchd connection
// (#712): the child gets no bootstrap port and no exception ports, and every
// descriptor but stdio is close-on-exec by default. Before every spawn the
// backend empties this process's registered-port table and re-checks it,
// failing the spawn if a port remains. That table is process-wide: nothing in
// go-llm reads it, but a host that registers ports with mach_ports_register
// loses them. The guard and spawn run under syscall.ForkLock; a fork from C
// code that skips that lock, concurrent with a spawn, can hand the command the
// host's launchd connection.
//
// A foreground run sends its process group SIGKILL when the leader exits,
// before the reap, through the same gate background jobs use (#908).
//
// After every command, foreground or background, the post-run git check
// (#885) sets aside the git machinery the command created, against the
// baseline prepare took through the pinned workspace.
type seatbeltBackend struct {
	postRunChecker // the post-run check's lock (held), shared with its before-walks
	execPath       string
	allowNetwork   bool
	runner         commandRunner
	starter        backgroundStarter
	tempBase       string
	systemRoots    func(workspaceRoot string) ([]string, error)
	inspect        func(ctx context.Context, view sandboxRootView, workspacePath string) (sandboxGitLayout, error)
	beforeLaunch   func()        // test seam, nil in production: runs at the last admission check
	roots          []string      // declared roots (#722), admitted at construction
	toolchain      SandboxConfig // owned copy: its developer opt-in and EffectiveEnv (#722)
}

// newSeatbeltExecBackend constructs the real Seatbelt backend, failing closed
// when the config requests ceilings Seatbelt cannot enforce, when a declared
// root fails admission (admitRoots, against the process's HOME and
// environment), when a developer directory is set and a selection link fails
// the ownership check (checkDeveloperLinks over seatbeltLinkLstat), or when
// the active capability probe fails.
func newSeatbeltExecBackend(cfg SandboxConfig) (execBackend, error) {
	return newSeatbeltExecBackendAt(seatbeltExecPath, probeSeatbelt, cfg)
}

func newSeatbeltExecBackendAt(execPath string, probe seatbeltProbeFunc, cfg SandboxConfig) (execBackend, error) {
	if err := seatbeltConfigSupport(cfg); err != nil {
		return nil, err
	}
	roots := declaredRoots(cfg)
	if len(roots) > 0 {
		home, err := os.UserHomeDir()
		if err != nil {
			return nil, fmt.Errorf("tools: seatbelt declared roots: %w", err)
		}
		if err := admitRoots(roots, home, seatbeltTempBase, os.Getenv); err != nil {
			return nil, err
		}
	}
	if cfg.DeveloperDirectory != "" {
		if err := checkDeveloperLinks(seatbeltLinkLstat); err != nil {
			return nil, err
		}
	}
	b := &seatbeltBackend{
		execPath:     execPath,
		allowNetwork: cfg.AllowNetwork,
		runner:       unixRunner{spawn: nativeSpawn, contain: runGroupContained, deferScreenNotes: true},
		starter:      unixStarter{spawn: nativeSpawn},
		tempBase:     seatbeltTempBase,
		systemRoots: func(workspaceRoot string) ([]string, error) {
			// Canonicalize home so the coverage check compares like inodes
			// with the EvalSymlinks-resolved system roots: a symlinked $HOME
			// would otherwise miss a system root aliased into its real target.
			// Best-effort — a missing or unresolvable home only skips the
			// home-parent guard; the workspace guard and broad-root rejection
			// still apply.
			home, _ := os.UserHomeDir()
			if canon, err := filepath.EvalSymlinks(home); err == nil {
				home = canon
			}
			return collectSystemRoots(seatbeltDefaultSystemRoots, workspaceRoot, home, seatbeltBroadRoot)
		},
		inspect:   inspectSandboxWorkspaceNamed,
		roots:     roots,
		toolchain: cfg.Clone(),
	}
	// The probe is this backend's first spawn, and construction (so
	// ValidateSandbox) must fail where every later spawn would (#576). The
	// audit runs here before the probe and again inside prepare on every real
	// spawn, the probe included.
	if err := seatbeltRejectInheritableFDs(); err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(context.Background(), seatbeltProbeTimeout)
	defer cancel()
	if err := probe(ctx, b); err != nil {
		return nil, err
	}
	return b, nil
}

// seatbeltTempCleanup returns the single-shot guarded remover for one private
// temp directory. Before recursive removal the path must still name the
// directory that was created (os.SameFile on the recorded Lstat identity); a
// vanished or replaced path abandons cleanup rather than deleting a
// replacement or claiming the original was reaped. The directory is 0700, so
// an abandoned one leaks nothing and macOS temp cleanup reaps it eventually.
//
// Every error names dir, which go-llm created, and never a path inside it: a
// failed removal reports only pathlessFailure's operation and errno.
func seatbeltTempCleanup(dir string, created os.FileInfo) func() error {
	var once sync.Once
	var err error
	return func() error {
		once.Do(func() {
			fi, statErr := os.Lstat(dir)
			if statErr != nil {
				err = fmt.Errorf("tools: seatbelt temp %s vanished before cleanup; not reaped: %w", dir, statErr)
				return
			}
			if !os.SameFile(fi, created) {
				err = fmt.Errorf("tools: seatbelt temp %s was replaced; cleanup abandoned", dir)
				return
			}
			if rmErr := os.RemoveAll(dir); rmErr != nil {
				err = fmt.Errorf("tools: seatbelt temp %s not removed: %w", dir, pathlessFailure("remove", rmErr))
			}
		})
		return err
	}
}

// prepare builds the per-invocation private temp directory, SBPL profile, and
// wrapper spec. On success the returned cleanup is the guarded temp remover;
// on failure prepare has already attempted guarded cleanup itself, joined a
// refused cleanup's note onto the error it returns, and nothing may spawn.
// The stamped WorkspaceRoot is consumed as-is — re-resolving it here could
// silently change the policy after approval.
//
// The #722 fields: each declared root, the developer directory included, is
// a read and exec subpath with its traversal spine, never writable; a
// developer directory adds seatbeltDeveloperLiterals; and the child
// environment gains EffectiveEnv over the private temp. The probe prepares
// through here too, so it runs the same policy.
//
// Before constructing the profile, prepare requires the executable target it
// resolves to be the approved object (spec.ExeIdentity, os.SameFile): the
// last check binding the approved object, not its bytes, and not atomic with
// launch. The wrapper still launches the approved spelling spec.Path, not
// the canonical target, because sandbox-exec cannot override argv[0] and
// multi-call binaries dispatch on it (clang++ -> clang). sandbox-exec
// re-resolves that spelling at launch; a swap after this check stays the
// documented residual, still confined by the profile.
//
// The profile also grants the approved program's own linked libraries
// (seatbeltLinkedLibraries, #923), one read literal per file and one
// metadata literal per link, when they add a literal and the launch fits
// seatbeltLaunchBudget; the layout then carries the re-check (admitted) of
// the routes that added one and of the images that led to them, which
// admissionCheck runs. Otherwise the profile is today's, byte for byte,
// with today's admission.
//
// It also returns the workspace walk the profile came from, the before-layout
// of the post-run check (holdNewGit), with the execution workspace pinned.
func (b *seatbeltBackend) prepare(spec execSpec) (execSpec, sandboxGitLayout, func() error, error) {
	return b.prepareContext(context.Background(), spec)
}

// createSeatbeltPrivateTemp creates a private 0700 per-invocation temp
// directory under tempBase, verifies its canonical parent and inode identity,
// and returns its canonical base, canonical temp path, and guarded remover.
// Shared by exec preparation and the read-only stdio launcher.
func createSeatbeltPrivateTemp(tempBase string) (canonBase, canonTemp string, cleanup func() error, err error) {
	canonBase, err = filepath.EvalSymlinks(tempBase)
	if err != nil {
		return "", "", nil, fmt.Errorf("tools: seatbelt temp base: %w", err)
	}
	tempDir, err := os.MkdirTemp(tempBase, "go-llm-seatbelt-*")
	if err != nil {
		return "", "", nil, fmt.Errorf("tools: seatbelt private temp: %w", err)
	}
	created, err := os.Lstat(tempDir)
	if err != nil {
		_ = os.Remove(tempDir)
		return "", "", nil, fmt.Errorf("tools: seatbelt private temp identity: %w", err)
	}
	cleanup = seatbeltTempCleanup(tempDir, created)
	fail := func(err error) (string, string, func() error, error) {
		return "", "", nil, withCleanupNote(err, cleanupNote(cleanup()))
	}
	canonTemp, err = filepath.EvalSymlinks(tempDir)
	if err != nil {
		return fail(fmt.Errorf("tools: seatbelt private temp: %w", err))
	}
	if !posixCleanAbs(canonTemp) || seatbeltBroadRoot(canonTemp) || filepath.Dir(canonTemp) != canonBase {
		return fail(fmt.Errorf("tools: seatbelt private temp %q has an unexpected parent", canonTemp))
	}
	if canonTemp != tempDir {
		// The guard identity was recorded on the created spelling; cleanup
		// targets that spelling, so the profile must use the same directory.
		fi, err := os.Lstat(canonTemp)
		if err != nil || !os.SameFile(fi, created) {
			return fail(fmt.Errorf("tools: seatbelt private temp %q lost its identity", canonTemp))
		}
	}
	return canonBase, canonTemp, cleanup, nil
}

// resolveSeatbeltExe resolves the approved executable spelling and confirms its
// target still matches expected by file identity (#553). A nil expected
// identity is refused, never skipped.
func resolveSeatbeltExe(spelled string, expected os.FileInfo) (string, os.FileInfo, error) {
	canonExe, err := filepath.EvalSymlinks(spelled)
	if err != nil {
		return "", nil, fmt.Errorf("tools: seatbelt resolve executable target: %w", err)
	}
	exeInfo, err := os.Stat(canonExe)
	if err != nil {
		return "", nil, fmt.Errorf("tools: seatbelt inspect executable target: %w", err)
	}
	if expected == nil || !os.SameFile(exeInfo, expected) {
		return "", nil, errors.New("executable changed since approval; retry")
	}
	return canonExe, exeInfo, nil
}

// seatbeltReadSurface computes the read roots, metadata traversal ancestors,
// and #923 linked-library grant candidates for one Seatbelt invocation.
func (b *seatbeltBackend) seatbeltReadSurface(
	ctx context.Context,
	exeSpelled, canonExe string,
	exeIdentity os.FileInfo,
	wsRoot string,
	rootIdentity os.FileInfo,
	canonBase, canonTemp string,
) (readRoots, ancestors []string, libs seatbeltLibraries, err error) {
	sysRoots, err := b.systemRoots(wsRoot)
	if err != nil {
		return nil, nil, seatbeltLibraries{}, err
	}
	// Declared roots (#722) get what the system roots get: read and exec
	// subpaths and their traversal spines, never a write.
	readRoots = slices.Concat(sysRoots, b.roots)
	ancestorSources := append(slices.Clone(readRoots),
		wsRoot, canonTemp, canonExe,
		"/dev/null", "/dev/random", "/dev/urandom")
	var literals []string // exact metadata literals beyond the ancestors
	if canonExe != exeSpelled && posixCleanAbs(exeSpelled) {
		// sandbox-exec's execvp reads every link on the approved spelling's
		// chain, so each link node gets a metadata literal and its own
		// traversal spine; the content allowance stays on canonExe alone.
		// The chain is walked here: a change before launch is the
		// documented pathname-launch residual, still inside the profile.
		links, err := seatbeltSymlinkChain(exeSpelled, canonExe)
		if err != nil {
			return nil, nil, seatbeltLibraries{}, err
		}
		ancestorSources = append(append(ancestorSources, exeSpelled), links...)
		literals = links
	}
	if b.toolchain.DeveloperDirectory != "" {
		// The xcode-select shim reads the selection by these spellings
		// (#722 A0 F4): each gets a metadata literal and its spine.
		ancestorSources = append(ancestorSources, seatbeltDeveloperLiterals...)
		literals = append(literals, seatbeltDeveloperLiterals...)
	}
	ancestors, err = seatbeltMetadataAncestors(ancestorSources)
	if err != nil {
		return nil, nil, seatbeltLibraries{}, err
	}
	ancestors = append(ancestors, literals...)
	// The approved program's own linked libraries (#923): a file literal for
	// each library, a metadata literal for each link on the way that today's
	// profile lacks, nothing for anything the walk refuses. No usable home
	// means no grant.
	known := make(map[string]bool, len(ancestors))
	for _, a := range ancestors {
		known[a] = true
	}
	home, _ := os.UserHomeDir()
	libs = seatbeltLinkedLibraries(ctx, seatbeltLibraryScope{
		exeSpelled: exeSpelled, canonExe: canonExe, exeIdentity: exeIdentity,
		workspaceRoot: wsRoot, rootIdentity: rootIdentity, tempBase: canonBase,
		systemRoots: sysRoots, readRoots: readRoots, home: home, getenv: os.Getenv, knownLinks: known,
	})
	return readRoots, ancestors, libs, nil
}

// seatbeltApplyLibraries extends baseProfile with #923 linked-library literals
// only when they add a literal and the wrapped launch stays within
// seatbeltLaunchBudget. Otherwise baseProfile is returned unchanged with a nil
// admission recheck.
func seatbeltApplyLibraries(
	policy seatbeltPolicy,
	baseProfile string,
	baseAncestors []string,
	libs seatbeltLibraries,
	launchArgv func(prof string) []string,
	env []string,
) (string, func(context.Context) bool) {
	if len(libs.files)+len(libs.links) == 0 {
		return baseProfile, nil
	}
	policy.metadataAncestors = append(slices.Clone(baseAncestors), libs.links...)
	policy.libraryPaths = libs.files
	with, err := buildSeatbeltProfile(policy)
	if err == nil && with != baseProfile && seatbeltLaunchSize(launchArgv(with), env) <= seatbeltLaunchBudget {
		if len(libs.routes) > 0 {
			return with, libs.unchanged
		}
		return with, nil
	}
	return baseProfile, nil
}

// prepareContext is prepare under ctx: a wait for another job's post-run
// check, and the before-walk itself, end with ctx's error once ctx ends. On
// failure the pin is closed and the private temp cleaned.
func (b *seatbeltBackend) prepareContext(ctx context.Context, spec execSpec) (execSpec, sandboxGitLayout, func() error, error) {
	if len(spec.Argv) == 0 || spec.Path == "" {
		return execSpec{}, sandboxGitLayout{}, nil, errors.New("tools: seatbelt requires a non-empty argv and executable path")
	}
	if spec.WorkspaceRoot == "" {
		return execSpec{}, sandboxGitLayout{}, nil, errors.New("tools: seatbelt requires a workspace root in the exec spec")
	}
	if !posixCleanAbs(spec.WorkspaceRoot) || seatbeltBroadRoot(spec.WorkspaceRoot) {
		return execSpec{}, sandboxGitLayout{}, nil, fmt.Errorf("tools: seatbelt workspace root %q must be a canonical non-root path", spec.WorkspaceRoot)
	}
	// Each command re-checks the declared roots against its own workspace
	// (scratch rewrites it), as collectSystemRoots does for the fixed roots:
	// a string check, both spellings canonical.
	for _, root := range b.roots {
		if pathCovers(root, spec.WorkspaceRoot) || pathCovers(spec.WorkspaceRoot, root) {
			return execSpec{}, sandboxGitLayout{}, nil, fmt.Errorf("tools: seatbelt declared root %q overlaps the workspace root %q", root, spec.WorkspaceRoot)
		}
	}
	canonBase, canonTemp, cleanup, err := createSeatbeltPrivateTemp(b.tempBase)
	if err != nil {
		return execSpec{}, sandboxGitLayout{}, nil, err
	}
	var layout sandboxGitLayout // its pin, once taken, closes on every failure
	fail := func(err error) (execSpec, sandboxGitLayout, func() error, error) {
		closePin(layout)
		return execSpec{}, sandboxGitLayout{}, nil, withCleanupNote(err, cleanupNote(cleanup()))
	}
	canonExe, _, err := resolveSeatbeltExe(spec.Path, spec.ExeIdentity)
	if err != nil {
		return fail(err)
	}
	readRoots, ancestors, libs, err := b.seatbeltReadSurface(
		ctx, spec.Path, canonExe, spec.ExeIdentity, spec.WorkspaceRoot, spec.RootIdentity, canonBase, canonTemp,
	)
	if err != nil {
		return fail(err)
	}
	// The workspace walk rejects an inode linked outside the workspace and
	// finds the git layout whose metadata the profile denies writes to (#721).
	// It is also the last workspace walk before spawn: a change after it is
	// the documented same-UID race, still under the profile's any-depth .git
	// rules. The execution workspace (spec.WorkspaceRoot, which scratch has
	// already rewritten) is pinned first, so the post-run check can tell
	// whether the path still names the directory this walk saw, and the walk
	// reads through the pin. It takes held, so another job's post-run check
	// cannot have a directory opened up or half held under it; commands still
	// run concurrently, since held is released before spawn.
	pin, err := pinWorkspace(spec.WorkspaceRoot)
	if err != nil {
		return fail(fmt.Errorf("tools: pin sandbox workspace: %w", err))
	}
	layout.pin = pin
	if err := b.lockHeld(ctx); err != nil {
		return fail(err)
	}
	walked, err := b.inspect(ctx, newPinRootView(pin, spec.WorkspaceRoot), spec.WorkspaceRoot)
	b.unlockHeld()
	if err != nil {
		return fail(err)
	}
	layout = walked
	layout.pin, layout.root = pin, spec.WorkspaceRoot
	policy := seatbeltPolicy{
		workspaceRoot:     spec.WorkspaceRoot,
		tempRoot:          canonTemp,
		exePath:           canonExe,
		systemReadRoots:   readRoots,
		metadataAncestors: ancestors,
		allowNetwork:      b.allowNetwork,
		gitDirs:           layout.gitDirs,
		gitReadOnlyDirs:   layout.moduleReadOnly,
		gitIntermediates:  layout.intermediates,
	}
	profile, err := buildSeatbeltProfile(policy)
	if err != nil {
		return fail(err)
	}
	env := append(sandboxChildEnv(spec.Env, canonTemp), b.toolchain.EffectiveEnv(canonTemp)...)
	argv := func(prof string) []string {
		return append([]string{"sandbox-exec", "-p", prof, spec.Path}, spec.Argv[1:]...)
	}
	launchArgv := func(prof string) []string {
		// Sized as the spawner launches it: argv[0] is wrapped.Path.
		return append([]string{b.execPath}, argv(prof)[1:]...)
	}
	profile, layout.admitted = seatbeltApplyLibraries(policy, profile, ancestors, libs, launchArgv, env)
	// Last, as bwrap does: an inheritable descriptor crosses the profile's
	// write and network boundary, which Seatbelt never re-checks on it.
	if err := seatbeltRejectInheritableFDs(); err != nil {
		return fail(err)
	}
	if err := admissionCheck(ctx, layout); err != nil {
		return fail(err)
	}
	wrapped := spec
	wrapped.Env = env
	wrapped.Path = b.execPath
	wrapped.Argv = argv(profile)
	return wrapped, layout, cleanup, nil
}

// errSeatbeltWorkspaceMoved refuses a command whose workspace path no
// longer names the directory prepare pinned and walked.
var errSeatbeltWorkspaceMoved = errors.New("tools: sandbox workspace moved or replaced before spawn")

// errSeatbeltLibraryChanged refuses a command when something on a route
// the profile's library grant came from changed after prepare checked it
// (#923). Fixed text: it never names a library.
var errSeatbeltLibraryChanged = errors.New("tools: a library the program links changed since the sandbox profile was built; retry")

// seatbeltLaunchBudget caps the wrapped argument list and environment
// together: half of this host's ARG_MAX (1 MiB), so the library literals
// can never turn a launch that fits today into E2BIG (#923).
const seatbeltLaunchBudget = 512 << 10

// seatbeltLaunchSize is what argv and env take of ARG_MAX: each string and
// its terminator, a pointer to each, and each array's NULL terminator.
func seatbeltLaunchSize(argv, env []string) int {
	n := 16
	for _, s := range argv {
		n += len(s) + 1 + 8
	}
	for _, s := range env {
		n += len(s) + 1 + 8
	}
	return n
}

// admissionCheck refuses a command whose workspace moved or replaced since
// its pin, whose library grant's routes changed since prepare walked them
// (before.admitted, #923), or whose admission context has ended. An ended
// context keeps its own error, even when it ended the re-walk.
func admissionCheck(ctx context.Context, before sandboxGitLayout) error {
	if !sameWorkspaceRoot(before) {
		return errSeatbeltWorkspaceMoved
	}
	if before.admitted != nil && !before.admitted(ctx) && ctx.Err() == nil {
		return errSeatbeltLibraryChanged
	}
	return ctx.Err()
}

// dispatch is admission's last check, just before the runner or starter is
// called (after beforeLaunch, a test seam). A refusal closes the pin and
// cleans the private temp, joining a refused cleanup's note onto the error:
// nothing spawns and no post-run check runs.
func (b *seatbeltBackend) dispatch(ctx context.Context, before sandboxGitLayout, cleanup func() error) error {
	if b.beforeLaunch != nil {
		b.beforeLaunch()
	}
	if err := admissionCheck(ctx, before); err != nil {
		closePin(before)
		return withCleanupNote(err, cleanupNote(cleanup()))
	}
	return nil
}

// joinNotes is a private-temp note, when there is one, then held (the
// blocked-load hint and the post-run check's notes), one per line: a
// background job's cleanup note.
func joinNotes(temp string, held []string) string {
	if temp != "" {
		held = append([]string{temp}, held...)
	}
	return strings.Join(held, "\n")
}

// seatbeltWalkNode is one node a symlink walk observed: its path (a link at
// its canonical-parent spelling), its Lstat info and, for a link, its target
// text.
type seatbeltWalkNode struct {
	path   string
	info   os.FileInfo
	target string // links only
}

// errSeatbeltWalkRefused ends a walk whose allow callback refused a node.
// Internal: never shown.
var errSeatbeltWalkRefused = errors.New("tools: seatbelt walk refused a node")

// errSeatbeltWalkHops ends a walk past seatbeltMaxSymlinkHops links.
var errSeatbeltWalkHops = fmt.Errorf("tools: seatbelt walk traverses more than %d symlinks", seatbeltMaxSymlinkHops)

// seatbeltLstat and seatbeltReadlink are the walk's filesystem calls, a seam
// so tests can record lookup order.
var (
	seatbeltLstat    = os.Lstat
	seatbeltReadlink = os.Readlink
)

// seatbeltWalkLinks resolves spelled one component at a time from "/", as the
// kernel does, never cleaning it lexically, and returns every symlink it
// traverses, file or directory, at its canonical-parent spelling with its
// Lstat info and target text, and the node it ends on. Every node it observes
// (the root, each directory, each link, the leaf) goes to allow (nil allows
// all) right after its Lstat, before the walk reads it, descends into it or
// applies a following "." or ".."; a refusal ends the walk with
// errSeatbeltWalkRefused, whatever cause allow gave, so it never reads as a
// not-found error. ".." climbs the resolved route, so it applies only after
// every link before it has resolved. Only a directory takes a further
// component, checked on the node as observed and before any lookup under
// it: "." or ".." or a trailing slash after anything else is
// syscall.ENOTDIR, and a name after it is the *fs.PathError (lstat, ENOTDIR)
// the kernel would give that lookup, never fs.ErrNotExist. Lstat and Readlink
// failures come back as the filesystem returned them, so a missing component
// is fs.ErrNotExist. A link target longer than seatbeltLibraryMaxPath ends
// the walk as a refusal (errSeatbeltWalkRefused) before it is followed.
func seatbeltWalkLinks(spelled string, allow func(seatbeltWalkNode) error) ([]seatbeltWalkNode, seatbeltWalkNode, error) {
	var none seatbeltWalkNode
	observe := func(p string) (seatbeltWalkNode, error) {
		fi, err := seatbeltLstat(p)
		if err != nil {
			return none, err
		}
		n := seatbeltWalkNode{path: p, info: fi}
		if allow != nil && allow(n) != nil {
			return none, fmt.Errorf("tools: seatbelt walk symlinks: %w", errSeatbeltWalkRefused)
		}
		return n, nil
	}
	root, err := observe("/")
	if err != nil {
		return nil, none, err
	}
	route := []seatbeltWalkNode{root} // symlink-free; each node is in the one before
	var links []seatbeltWalkNode
	// pending holds what is left of the spelling and of each link target
	// being walked, innermost last. Components are cut off one at a time, so
	// a hop never copies what remains.
	pending := []string{spelled}
	for len(pending) > 0 {
		top := len(pending) - 1
		name, after, more := strings.Cut(pending[top], "/")
		if more {
			pending[top] = after
		} else {
			pending = pending[:top]
		}
		cur := route[len(route)-1]
		if !cur.info.IsDir() {
			if name == "" || name == "." || name == ".." {
				return nil, none, syscall.ENOTDIR
			}
			return nil, none, &os.PathError{Op: "lstat", Path: filepath.Join(cur.path, name), Err: syscall.ENOTDIR}
		}
		switch name {
		case "", ".":
			continue
		case "..":
			if len(route) > 1 {
				route = route[:len(route)-1]
			}
			continue
		}
		n, err := observe(filepath.Join(cur.path, name))
		if err != nil {
			return nil, none, err
		}
		if n.info.Mode()&os.ModeSymlink == 0 {
			route = append(route, n)
			continue
		}
		if len(links) == seatbeltMaxSymlinkHops {
			return nil, none, errSeatbeltWalkHops
		}
		if n.target, err = seatbeltReadlink(n.path); err != nil {
			return nil, none, err
		}
		// Checked before the target is followed, so an over-long target
		// refuses the candidate rather than reading as a miss. symlink(2)
		// refuses a target of MAXPATHLEN bytes or more, so on a local volume
		// only a substituted Readlink reaches this.
		if len(n.target) > seatbeltLibraryMaxPath {
			return nil, none, fmt.Errorf("tools: seatbelt walk symlinks: link target too long: %w", errSeatbeltWalkRefused)
		}
		links = append(links, n)
		if filepath.IsAbs(n.target) {
			route = route[:1]
		}
		pending = append(pending, n.target)
	}
	return links, route[len(route)-1], nil
}

// seatbeltSymlinkChain walks the approved spelling (seatbeltWalkLinks) and
// returns every symlink it traverses at its canonical-parent spelling: the
// path Seatbelt checks when execvp reads that link. The walk must end at
// canonExe, the target the identity check approved; any other end, or more
// than seatbeltMaxSymlinkHops links, fails closed, as does a link target
// longer than MAXPATHLEN, which a local volume cannot hold.
func seatbeltSymlinkChain(spelled, canonExe string) ([]string, error) {
	nodes, leaf, err := seatbeltWalkLinks(spelled, nil)
	if errors.Is(err, errSeatbeltWalkHops) {
		return nil, fmt.Errorf("tools: seatbelt executable %q traverses more than %d symlinks", spelled, seatbeltMaxSymlinkHops)
	}
	if err != nil {
		return nil, fmt.Errorf("tools: seatbelt walk executable symlinks: %w", err)
	}
	if leaf.path != canonExe {
		return nil, fmt.Errorf("tools: seatbelt executable %q resolves to %q, not the approved target %q", spelled, leaf.path, canonExe)
	}
	var links []string
	for _, n := range nodes {
		links = append(links, n.path)
	}
	return links, nil
}

// Run executes one foreground command under its per-invocation profile. A
// cleanup failure never overwrites the command's observed result (the
// private directory is 0700 and host temp reaping is the documented
// fallback); it is reported as a note. A nonzero exit or a spawn failure
// also carries seatbeltLoaderNote. Exit code, TimedOut and the error are
// returned exactly as the delegate produced them.
//
// After the runner returns, on every path, the private temp is cleaned and
// the post-run check runs under its own budget. The notes come in this
// order: the runner's own, the credential screen's summary (taken once,
// after the check has screened the names it reports), the loader note,
// SeatbeltLoadBlockedNote when the screened, capped stderr carries a dyld
// marker, the temp note, then the check's. The hint and the check's notes
// also reach the operator's sink.
// An admission refusal spawns nothing and runs no check; its result keeps
// the refusal's class (TimedOut for an ended deadline). A refused cleanup's
// note is always on the error, and also in the result's notes for a
// cancellation or a deadline, whose rendering shows the class, not the error.
func (b *seatbeltBackend) Run(ctx context.Context, spec execSpec) (execResult, error) {
	wrapped, before, cleanup, err := b.prepareContext(ctx, spec)
	if err == nil {
		err = b.dispatch(ctx, before, cleanup)
	}
	if err != nil {
		// Cancellation and deadline results render their class, not the
		// error, so a refused cleanup's note rides in Notes there; any other
		// refusal renders the error, which already ends with it.
		refused := execResult{TimedOut: errors.Is(err, context.DeadlineExceeded)}
		if refused.TimedOut || errors.Is(err, context.Canceled) {
			refused.Notes = notesOf(err)
		}
		return refused, err
	}
	// Admission is over: the post-run check never reads the library routes'
	// stamps, so the layout it keeps drops them.
	before.admitted = nil
	defer closePin(before)
	res, runErr := b.runner.Run(ctx, wrapped)
	loader := (runErr == nil && res.ExitCode != 0) || (runErr != nil && !res.TimedOut && ctx.Err() == nil)
	temp := cleanupNote(cleanup())
	held := b.holdNewGit(before, spec.Screen)
	if spec.Screen != nil {
		res.Notes = append(res.Notes, spec.Screen.notes()...)
	}
	if loader {
		res.Notes = append(res.Notes, seatbeltLoaderNote)
	}
	if seatbeltLoadBlocked(res.Stderr) {
		res.Notes = append(res.Notes, spec.reportSandboxNotes([]string{SeatbeltLoadBlockedNote})...)
	}
	if temp != "" {
		res.Notes = append(res.Notes, temp)
	}
	res.Notes = append(res.Notes, spec.reportSandboxNotes(held)...)
	return res, runErr
}

// seatbeltProcess decorates the delegate background process with the guarded
// private-temp cleanup, the blocked-load hint and the post-run check, run
// exactly once, in that order, after the underlying Wait. PID and Kill
// delegate unchanged via embedding; the manager's group-termination and reap
// semantics are untouched. None rewrites the process's exit code,
// managerKilled flag, or error taxonomy; their notes are reported through
// cleanupNote.
type seatbeltProcess struct {
	backgroundProcess
	cleanup func() error
	hint    func() []string // the blocked-load hint; nil for none
	check   func() []string // the post-run check; nil for none
	once    sync.Once
	note    string // set by the first Wait; read only after Wait returns
}

// Wait waits for the process, then, on the first call only, cleans the
// private temp, takes the hint (the delegate's Wait has drained the output
// copies, so the stderr matcher is final) and runs the check, and drops the
// closures (and the before-walk's snapshot the check holds) before the
// manager publishes the reap. A second Wait keeps the first one's note.
func (p *seatbeltProcess) Wait() (int, bool, error) {
	code, managerKilled, err := p.backgroundProcess.Wait()
	p.once.Do(func() {
		temp := cleanupNote(p.cleanup())
		var held []string
		if p.hint != nil {
			held = p.hint()
		}
		if p.check != nil {
			held = append(held, p.check()...)
		}
		p.note = joinNotes(temp, held)
		p.cleanup, p.hint, p.check = nil, nil, nil
	})
	return code, managerKilled, err
}

// cleanupNote implements cleanupReporter: the private-temp cleanup's note,
// then the blocked-load hint and the post-run check's notes, one per line,
// or "".
func (p *seatbeltProcess) cleanupNote() string { return p.note }

// Start launches one background command under its per-invocation profile
// through the same preparation as Run.
func (b *seatbeltBackend) Start(spec execSpec, stdout, stderr io.Writer) (backgroundProcess, error) {
	return b.StartContext(context.Background(), spec, stdout, stderr)
}

// StartContext is Start under ctx, the start's admission context: while the
// start waits for another job's post-run check or walks the workspace, and
// just before it spawns, an ended ctx ends it with ctx's error, so a start
// canceled while queued never launches; such a refusal only cleans up. Once
// spawned, the job has its own lifetime, and the returned process owns the
// cleanup, the hint and the check at Wait/reap time. The stderr writer, the
// credential screen's input, is wrapped in a blockedLoadWriter, so a marker
// in a line the screen withholds still earns the hint (spec residual 6.4.9);
// the hint is fixed text and carries nothing of the line. A nil stderr is
// io.Discard; a stdout that is the same destination writes through the
// wrapper's peer, so the destination still sees one write at a time. When
// the starter fails, the child may have run already (unixStarter.Start kills
// and reaps it when it cannot observe its exit), so the temp is cleaned and
// the check runs then, and their notes join the starter's error; such a
// start earns no hint.
func (b *seatbeltBackend) StartContext(ctx context.Context, spec execSpec, stdout, stderr io.Writer) (backgroundProcess, error) {
	wrapped, before, cleanup, err := b.prepareContext(ctx, spec)
	if err == nil {
		err = b.dispatch(ctx, before, cleanup)
	}
	if err != nil {
		return nil, err
	}
	// Admission is over: the post-run check, which the job keeps until it is
	// reaped, never reads the library routes' stamps.
	before.admitted = nil
	check := func() []string {
		defer closePin(before)
		return spec.reportSandboxNotes(b.holdNewGit(before, spec.Screen))
	}
	if stderr == nil {
		stderr = io.Discard // what a nil writer meant to the spawner: /dev/null
	}
	blocked := &blockedLoadWriter{w: stderr}
	if interfaceEqual(stdout, stderr) {
		stdout = blocked.peer()
	}
	hint := func() []string {
		if !blocked.final() {
			return nil
		}
		return spec.reportSandboxNotes([]string{SeatbeltLoadBlockedNote})
	}
	proc, err := b.starter.Start(wrapped, stdout, blocked)
	if err != nil {
		temp := cleanupNote(cleanup())
		return nil, withCleanupNote(err, joinNotes(temp, check()))
	}
	return &seatbeltProcess{backgroundProcess: proc, cleanup: cleanup, hint: hint, check: check}, nil
}
