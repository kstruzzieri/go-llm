//go:build linux

package tools

// Linux Bubblewrap pre-run git directory and in-progress state protection (#869).
//
// The shared #721 discovery in sandbox_links_unix.go covers plain .git
// directories, .git files, and submodule/worktree git dirs under .git/modules
// and .git/worktrees. On Linux Bubblewrap, collectBwrapGitMounts extends the
// pre-run mount set (without touching Seatbelt or the #802 post-run check) to
// cover every existing git directory host Git would use and every existing
// in-progress rebase/sequencer state directory inside a recognized git dir:
//   - existing bare repositories and detached/separate git directories (HEAD +
//     objects/refs or HEAD + commondir, including when the workspace root
//     itself is a git directory, when objects/refs are symlinks, or when
//     commondir points outside the workspace);
//   - existing git directories reached via gitfiles (gitdir:), .git symlinks,
//     commondir pointers, or symlinked modules/worktrees containers/entries;
//   - existing git directories, gitfiles, containers, metadata, and in-progress
//     state resolved through case-insensitive / lookup directories (ext4/f2fs/
//     tmpfs +F, XFS ascii-ci, vfat, submounts, overlay/FUSE);
//   - existing in-progress rebase and sequencer state (rebase-merge,
//     rebase-apply, sequencer) inside any recognized git directory.
//
// For an ordinary workspace without any of those layouts or in-progress state,
// the emitted mount set is byte-for-byte identical to #721's argv pin.

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"

	"golang.org/x/sys/unix"
)

const (
	// bwrapGitPointerMaxHops bounds symlink and gitfile chains followed inside
	// the pinned workspace, matching kernel MAXSYMLINKS + headroom.
	bwrapGitPointerMaxHops = 40
	// bwrapGitFileMaxBytes bounds reads of .git gitfiles and commondir files.
	bwrapGitFileMaxBytes = unix.PathMax + 32
)

// bwrapGitProtectedEntries are the entries inside every recognized git
// directory that Bubblewrap mounts read-only when present before the command
// starts: #721's hooks/info/config-class metadata plus #869's in-progress
// rebase and sequencer state (rebase-merge, rebase-apply, sequencer).
var bwrapGitProtectedEntries = []string{
	"hooks",
	"info",
	"config",
	"config.worktree",
	"commondir",
	"gitdir",
	"rebase-merge",
	"rebase-apply",
	"sequencer",
}

type bwrapGitCollector struct {
	ctx           context.Context
	pinnedRoot    string
	workspaceRoot string
	layout        *sandboxGitLayout

	lookupPolicies map[uint64]fsLookupPolicy
	lookupDirs     map[string]bool
	dirCache       map[string][]fs.DirEntry

	gitDirs        map[string]bool
	gitFiles       map[string]bool
	containers     map[string]bool
	intermediates  map[string]bool
	metadata       map[string]bool
	moduleReadOnly map[string]bool
	wholeRODirs    map[string]bool

	visitedGitDirs     map[string]bool
	visitedModulesDirs map[string]bool
	queue              []string
}

func collectBwrapGitMounts(ctx context.Context, pinnedRoot, workspaceRoot string, layout *sandboxGitLayout) (gitWritable, gitReadOnly, metadataPaths []string, err error) {
	c := &bwrapGitCollector{
		ctx:                ctx,
		pinnedRoot:         pinnedRoot,
		workspaceRoot:      filepath.Clean(workspaceRoot),
		layout:             layout,
		lookupPolicies:     make(map[uint64]fsLookupPolicy),
		lookupDirs:         make(map[string]bool),
		dirCache:           make(map[string][]fs.DirEntry),
		gitDirs:            make(map[string]bool),
		gitFiles:           make(map[string]bool),
		containers:         make(map[string]bool),
		intermediates:      make(map[string]bool),
		metadata:           make(map[string]bool),
		moduleReadOnly:     make(map[string]bool),
		wholeRODirs:        make(map[string]bool),
		visitedGitDirs:     make(map[string]bool),
		visitedModulesDirs: make(map[string]bool),
	}

	// Preserve every entry #721 already discovered (mapped to exact on-disk rel).
	for _, p := range layout.gitFiles {
		if rel, ok, rerr := c.onDiskPath(p); rerr != nil {
			return nil, nil, nil, rerr
		} else if ok && rel != "." {
			c.gitFiles[rel] = true
		}
	}
	for _, p := range slices.Concat(layout.dotGitDirs, layout.gitDirs) {
		if rel, ok, rerr := c.onDiskPath(p); rerr != nil {
			return nil, nil, nil, rerr
		} else if ok {
			c.enqueueGitDir(rel)
		}
	}
	for _, p := range layout.containers {
		if rel, ok, rerr := c.onDiskPath(p); rerr != nil {
			return nil, nil, nil, rerr
		} else if ok && rel != "." {
			c.containers[rel] = true
		}
	}
	for _, p := range layout.intermediates {
		if rel, ok, rerr := c.onDiskPath(p); rerr != nil {
			return nil, nil, nil, rerr
		} else if ok && rel != "." {
			c.intermediates[rel] = true
		}
	}
	for _, p := range layout.moduleReadOnly {
		if rel, ok, rerr := c.onDiskPath(p); rerr != nil {
			return nil, nil, nil, rerr
		} else if ok && rel != "." {
			c.moduleReadOnly[rel] = true
			c.wholeRODirs[rel] = true
		}
	}
	for _, p := range layout.metadata {
		if rel, ok, rerr := c.onDiskPath(p); rerr != nil {
			return nil, nil, nil, rerr
		} else if ok && rel != "." {
			c.noteMetadata(rel)
		}
	}

	// Workspace root named .git (exact or ASCII case-folded in a lookup dir).
	wsBase := filepath.Base(c.workspaceRoot)
	if wsBase == ".git" || (strings.EqualFold(wsBase, ".git") && c.usesLookup(".")) {
		c.enqueueGitDir(".")
	}

	// Incorporate baseline discoveries from the shared before-walk: casefold
	// .git entries, bare/detached/inner layouts, .git symlinks, and any
	// incomplete-looking HEAD directories whose markers use symlinks or an
	// outside-workspace commondir.
	if base := layout.baseline; base != nil {
		for _, p := range base.gitFiles {
			if rel, ok, rerr := c.onDiskPath(p); rerr != nil {
				return nil, nil, nil, rerr
			} else if ok && rel != "." {
				c.gitFiles[rel] = true
			}
		}
		for _, p := range slices.Concat(base.dotGitDirs, base.gitDirs, base.repoLayouts, base.innerLayouts) {
			if rel, ok, rerr := c.onDiskPath(p); rerr != nil {
				return nil, nil, nil, rerr
			} else if ok {
				c.enqueueGitDir(rel)
			}
		}
		// Inspect .git symlinks: never bind the link node itself (bwrap follows
		// bind sources), but protect the in-workspace git dir or gitfile target
		// that host Git reaches through the symlink.
		for _, p := range base.dotGitLinks {
			linkRel, ok, rerr := c.onDiskPath(p)
			if rerr != nil {
				return nil, nil, nil, rerr
			}
			if !ok || linkRel == "." {
				continue
			}
			target, rerr := os.Readlink(c.diskPath(linkRel))
			if rerr != nil {
				if errors.Is(rerr, fs.ErrNotExist) {
					continue
				}
				return nil, nil, nil, fmt.Errorf("tools: bwrap inspect git link %q: %w", linkRel, rerr)
			}
			resolvedRel, kind, found, rerr := c.resolvePointer(relParent(linkRel), target)
			if rerr != nil {
				return nil, nil, nil, rerr
			}
			if !found {
				continue
			}
			switch {
			case kind.IsDir():
				c.enqueueGitDir(resolvedRel)
			case kind.IsRegular():
				if resolvedRel != "." {
					c.gitFiles[resolvedRel] = true
				}
			}
		}
		// Inspect HEAD directories that baseline did not already classify as a
		// complete in-workspace layout (for example, symlinked objects/refs or
		// commondir pointing outside the workspace).
		headPaths := make([]string, 0, len(base.headIDs))
		for headPath := range base.headIDs {
			headPaths = append(headPaths, headPath)
		}
		slices.Sort(headPaths)
		for _, headPath := range headPaths {
			dirRel, ok, rerr := c.onDiskPath(filepath.Dir(headPath))
			if rerr != nil {
				return nil, nil, nil, rerr
			}
			if !ok || c.gitDirs[dirRel] {
				continue
			}
			if rerr := c.maybeEnqueueHeadLayout(dirRel); rerr != nil {
				return nil, nil, nil, rerr
			}
		}
	}

	// Follow gitdir: pointers from every discovered gitfile (including any
	// gitfile reached through a .git symlink) to protect separate git dirs.
	followedGitFiles := make(map[string]bool)
	for {
		var pending []string
		for gf := range c.gitFiles {
			if !followedGitFiles[gf] {
				pending = append(pending, gf)
			}
		}
		if len(pending) == 0 {
			break
		}
		slices.Sort(pending)
		for _, gf := range pending {
			followedGitFiles[gf] = true
			if rerr := c.followGitFile(gf, 0); rerr != nil {
				return nil, nil, nil, rerr
			}
		}
	}

	// BFS over every discovered git directory (including commondir targets,
	// worktree/submodule git dirs, and targets of symlinked containers).
	for len(c.queue) > 0 {
		if err := ctx.Err(); err != nil {
			return nil, nil, nil, err
		}
		dRel := c.queue[0]
		c.queue = c.queue[1:]
		if c.visitedGitDirs[dRel] {
			continue
		}
		c.visitedGitDirs[dRel] = true
		if err := c.scanBwrapGitDir(dRel); err != nil {
			return nil, nil, nil, err
		}
	}

	// Precedence: whole-tree read-only directories (hooks, info, rebase-merge,
	// rebase-apply, sequencer, moduleReadOnly) cover their entire subtrees, so
	// nothing strictly beneath them needs a child mount or may become writable.
	// Any read-only path (containers, intermediates, metadata, moduleReadOnly,
	// gitFiles) always takes precedence over gitWritable.
	wholeRO := sortedKeys(c.wholeRODirs)
	underWholeRO := func(rel string) bool {
		for _, ro := range wholeRO {
			if strings.HasPrefix(rel, ro+"/") {
				return true
			}
		}
		return false
	}

	roSet := make(map[string]bool)
	addRO := func(set map[string]bool) {
		for rel := range set {
			if rel == "." || underWholeRO(rel) {
				continue
			}
			roSet[rel] = true
		}
	}
	addRO(c.containers)
	addRO(c.intermediates)
	addRO(c.metadata)
	addRO(c.moduleReadOnly)
	addRO(c.gitFiles)

	for rel := range c.metadata {
		if rel == "." || underWholeRO(rel) {
			continue
		}
		metadataPaths = append(metadataPaths, c.diskPath(rel))
	}
	slices.Sort(metadataPaths)

	rwSet := make(map[string]bool)
	for rel := range c.gitDirs {
		if rel == "." || roSet[rel] || underWholeRO(rel) {
			continue
		}
		rwSet[rel] = true
	}

	// Update baseline.mounted so the #802 post-run check's hostSide rule knows
	// every metadata entry, container, and git dir bwrap actually mounted,
	// under both its on-disk spelling and any canonicalized baseline.ids key.
	if base := layout.baseline; base != nil && mountedExemptions {
		if base.mounted == nil {
			base.mounted = make(map[string]bool)
		}
		mountedRel := func(rel string) bool {
			return (roSet[rel] && (c.metadata[rel] || c.containers[rel])) || rwSet[rel]
		}
		for rel := range roSet {
			if c.metadata[rel] || c.containers[rel] {
				base.mounted[c.diskPath(rel)] = true
			}
		}
		for rel := range rwSet {
			base.mounted[c.diskPath(rel)] = true
		}
		for p := range base.ids {
			if rel, ok, rerr := c.onDiskPath(p); rerr == nil && ok && mountedRel(rel) {
				base.mounted[p] = true
			}
		}
	}

	for _, rel := range sortedKeys(rwSet) {
		gitWritable = append(gitWritable, filepath.Join(c.workspaceRoot, rel))
	}
	for _, rel := range sortedKeys(roSet) {
		gitReadOnly = append(gitReadOnly, filepath.Join(c.workspaceRoot, rel))
	}
	return gitWritable, gitReadOnly, metadataPaths, nil
}

func (c *bwrapGitCollector) diskPath(rel string) string {
	if rel == "." || rel == "" {
		return c.pinnedRoot
	}
	return filepath.Join(c.pinnedRoot, filepath.FromSlash(rel))
}

func (c *bwrapGitCollector) usesLookup(dirRel string) bool {
	if dirRel == "" {
		dirRel = "."
	}
	if fold, ok := c.lookupDirs[dirRel]; ok {
		return fold
	}
	probe := &sandboxGitLayout{lookupPolicies: c.lookupPolicies}
	fold := probe.mayFoldNames(c.diskPath(dirRel))
	c.lookupPolicies = probe.lookupPolicies
	c.lookupDirs[dirRel] = fold
	return fold
}

func (c *bwrapGitCollector) readDir(dirRel string) ([]fs.DirEntry, error) {
	if entries, ok := c.dirCache[dirRel]; ok {
		return entries, nil
	}
	entries, err := os.ReadDir(c.diskPath(dirRel))
	if err != nil {
		return nil, err
	}
	c.dirCache[dirRel] = entries
	return entries, nil
}

func (c *bwrapGitCollector) enqueueGitDir(rel string) {
	if rel == "" {
		rel = "."
	}
	if c.gitDirs[rel] {
		return
	}
	fi, err := os.Lstat(c.diskPath(rel))
	if err != nil || !fi.IsDir() {
		return
	}
	c.gitDirs[rel] = true
	c.queue = append(c.queue, rel)
}

func (c *bwrapGitCollector) noteMetadata(rel string) {
	if rel == "." || rel == "" {
		return
	}
	c.metadata[rel] = true
	if fi, err := os.Lstat(c.diskPath(rel)); err == nil && fi.IsDir() {
		c.wholeRODirs[rel] = true
	}
}

// lookupEntry resolves name inside dirRel, using gitLookupPath when dirRel may
// fold names, and normalizes the result to the exact on-disk directory entry
// spelling matching (st_dev, st_ino).
func (c *bwrapGitCollector) lookupEntry(dirRel, name string) (entryRel string, fi fs.FileInfo, ok bool, err error) {
	if !c.usesLookup(dirRel) {
		rel := joinRel(dirRel, name)
		fi, err := os.Lstat(c.diskPath(rel))
		if errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ENOTDIR) {
			return "", nil, false, nil
		}
		if err != nil {
			return "", nil, false, err
		}
		return rel, fi, true, nil
	}

	dirDisk := c.diskPath(dirRel)
	lookup := gitLookupPath(dirDisk, name)
	fi, err = os.Lstat(lookup)
	if errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ENOTDIR) {
		return "", nil, false, nil
	}
	if err != nil {
		return "", nil, false, err
	}
	base := filepath.Base(lookup)
	if resolvedName, matched := c.matchListedEntry(dirRel, fi); matched {
		base = resolvedName
	}
	return joinRel(dirRel, base), fi, true, nil
}

// matchListedEntry finds the on-disk directory entry in dirRel that shares
// (st_dev, st_ino) with target so case-insensitive filesystems never produce
// duplicate case spellings for the same directory or metadata entry.
func (c *bwrapGitCollector) matchListedEntry(dirRel string, target fs.FileInfo) (string, bool) {
	want, ok := target.Sys().(*syscall.Stat_t)
	if !ok {
		return "", false
	}
	entries, err := c.readDir(dirRel)
	if err != nil {
		return "", false
	}
	for _, e := range entries {
		fi, lerr := os.Lstat(c.diskPath(joinRel(dirRel, e.Name())))
		if lerr != nil {
			continue
		}
		if st, ok := fi.Sys().(*syscall.Stat_t); ok && st.Dev == want.Dev && st.Ino == want.Ino {
			return e.Name(), true
		}
	}
	return "", false
}

// onDiskPath converts a path under pinnedRoot (possibly canonicalized to Git's
// lowercase spelling by baseline.finish) into its exact on-disk relative path.
func (c *bwrapGitCollector) onDiskPath(p string) (string, bool, error) {
	rel, err := filepath.Rel(c.pinnedRoot, p)
	if err != nil {
		return "", false, err
	}
	rel = filepath.ToSlash(filepath.Clean(rel))
	if rel == "." {
		return ".", true, nil
	}
	if rel == ".." || strings.HasPrefix(rel, "../") {
		return "", false, nil
	}
	cur := "."
	for _, seg := range strings.Split(rel, "/") {
		if seg == "" || seg == "." {
			continue
		}
		direct := joinRel(cur, seg)
		fi, lerr := os.Lstat(c.diskPath(direct))
		if lerr == nil {
			if c.usesLookup(cur) {
				if listed, matched := c.matchListedEntry(cur, fi); matched {
					direct = joinRel(cur, listed)
				}
			}
			cur = direct
			continue
		}
		if !errors.Is(lerr, fs.ErrNotExist) && !errors.Is(lerr, syscall.ENOTDIR) {
			return "", false, lerr
		}
		if !c.usesLookup(cur) {
			return "", false, nil
		}
		next, _, ok, kerr := c.lookupEntry(cur, seg)
		if kerr != nil {
			return "", false, kerr
		}
		if !ok {
			return "", false, nil
		}
		cur = next
	}
	return cur, true, nil
}

// resolvePointer resolves target relative to baseDirRel strictly inside the
// pinned workspace, following symlinks up to bwrapGitPointerMaxHops. A target
// that escapes the workspace, loops, or does not exist returns found=false.
func (c *bwrapGitCollector) resolvePointer(baseDirRel, target string) (rel string, kind fs.FileMode, found bool, err error) {
	if target == "" || strings.IndexByte(target, 0) >= 0 {
		return "", 0, false, nil
	}
	var parts []string
	var segs []string
	if filepath.IsAbs(target) {
		rest, inside := cutWorkspacePrefix(target, c.workspaceRoot)
		if !inside {
			return "", 0, false, nil
		}
		segs = splitSlash(rest)
	} else {
		parts = splitRel(baseDirRel)
		segs = splitSlash(target)
	}

	hops := 0
	for len(segs) > 0 {
		seg := segs[0]
		segs = segs[1:]
		if seg == "" || seg == "." {
			continue
		}
		if seg == ".." {
			if len(parts) == 0 {
				return "", 0, false, nil
			}
			parts = parts[:len(parts)-1]
			continue
		}
		curRel := joinParts(parts)
		childRel := joinRel(curRel, seg)
		fi, lerr := os.Lstat(c.diskPath(childRel))
		if lerr != nil {
			if !errors.Is(lerr, fs.ErrNotExist) && !errors.Is(lerr, syscall.ENOTDIR) {
				return "", 0, false, lerr
			}
			if !c.usesLookup(curRel) {
				return "", 0, false, nil
			}
			var ok bool
			childRel, fi, ok, lerr = c.lookupEntry(curRel, seg)
			if lerr != nil {
				return "", 0, false, lerr
			}
			if !ok {
				return "", 0, false, nil
			}
		} else if c.usesLookup(curRel) {
			if listed, matched := c.matchListedEntry(curRel, fi); matched {
				childRel = joinRel(curRel, listed)
			}
		}

		if fi.Mode()&fs.ModeSymlink != 0 {
			hops++
			if hops > bwrapGitPointerMaxHops {
				return "", 0, false, nil
			}
			linkTarget, rerr := os.Readlink(c.diskPath(childRel))
			if rerr != nil {
				if errors.Is(rerr, fs.ErrNotExist) {
					return "", 0, false, nil
				}
				return "", 0, false, rerr
			}
			if strings.IndexByte(linkTarget, 0) >= 0 {
				return "", 0, false, nil
			}
			if filepath.IsAbs(linkTarget) {
				rest, inside := cutWorkspacePrefix(linkTarget, c.workspaceRoot)
				if !inside {
					return "", 0, false, nil
				}
				parts = nil
				segs = append(splitSlash(rest), segs...)
			} else {
				segs = append(splitSlash(linkTarget), segs...)
			}
			continue
		}

		if len(segs) > 0 && !fi.IsDir() {
			return "", 0, false, nil
		}
		parts = append(parts, filepath.Base(childRel))
	}

	finalRel := joinParts(parts)
	fi, lerr := os.Lstat(c.diskPath(finalRel))
	if lerr != nil {
		if errors.Is(lerr, fs.ErrNotExist) || errors.Is(lerr, syscall.ENOTDIR) {
			return "", 0, false, nil
		}
		return "", 0, false, lerr
	}
	return finalRel, fi.Mode().Type(), true, nil
}

func (c *bwrapGitCollector) followGitFile(gfRel string, depth int) error {
	if depth > bwrapGitPointerMaxHops {
		return nil
	}
	target, ok, err := readGitFileTarget(c.diskPath(gfRel))
	if err != nil || !ok {
		return err
	}
	resolvedRel, kind, found, err := c.resolvePointer(relParent(gfRel), target)
	if err != nil || !found {
		return err
	}
	switch {
	case kind.IsDir():
		c.enqueueGitDir(resolvedRel)
	case kind.IsRegular():
		if resolvedRel != "." {
			c.gitFiles[resolvedRel] = true
		}
		return c.followGitFile(resolvedRel, depth+1)
	}
	return nil
}

// maybeEnqueueHeadLayout checks a directory that holds a HEAD entry but was
// not already recorded in baseline's in-workspace repoLayouts/innerLayouts:
// host Git still recognizes it if HEAD is valid and either (a) commondir is
// present and points outside the workspace or is a symlink, or (b) its objects
// (or GIT_OBJECT_DIRECTORY) and refs resolve to directories even through
// symlinks.
func (c *bwrapGitCollector) maybeEnqueueHeadLayout(dirRel string) error {
	headRel, _, ok, err := c.lookupEntry(dirRel, "HEAD")
	if err != nil || !ok {
		return err
	}
	headDisk := c.diskPath(headRel)
	id, err := c.layout.view.LookupID(headDisk)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		return err
	}
	valid, err := c.layout.readGitHEAD(headDisk, id)
	if err != nil || !valid {
		return err
	}

	commonRel := dirRel
	cdRel, cdInfo, hasCD, err := c.lookupEntry(dirRel, "commondir")
	if err != nil {
		return err
	}
	if hasCD {
		if cdInfo.Mode()&fs.ModeSymlink != 0 {
			// Symlinked commondir in a valid-HEAD dir: enqueue so prepare
			// refuses it through bwrapRejectSymlinkedGitMetadata.
			c.enqueueGitDir(dirRel)
			return nil
		}
		if !cdInfo.Mode().IsRegular() {
			return nil
		}
		target, ok, err := readCommonDirTarget(c.diskPath(cdRel))
		if err != nil || !ok {
			return err
		}
		resolvedRel, kind, found, err := c.resolvePointer(dirRel, target)
		if err != nil {
			return err
		}
		if !found {
			// When commondir points outside the workspace, host Git can still
			// reach objects/refs there and treat dirRel as a worktree git dir.
			if pointerEscapesWorkspace(dirRel, target, c.workspaceRoot) {
				c.enqueueGitDir(dirRel)
			}
			return nil
		}
		if !kind.IsDir() {
			return nil
		}
		commonRel = resolvedRel
	}

	hasObjects := false
	if obj, set := os.LookupEnv("GIT_OBJECT_DIRECTORY"); set {
		if obj != "" && filepath.IsAbs(obj) {
			ok, oerr := c.layout.view.ObjectSearch(obj, nil)
			if oerr != nil {
				return oerr
			}
			hasObjects = ok
		}
	} else {
		_, objKind, objFound, oerr := c.resolvePointer(commonRel, "objects")
		if oerr != nil {
			return oerr
		}
		hasObjects = objFound && objKind.IsDir()
	}
	if !hasObjects {
		return nil
	}
	_, refsKind, refsFound, rerr := c.resolvePointer(commonRel, "refs")
	if rerr != nil {
		return rerr
	}
	if !refsFound || !refsKind.IsDir() {
		return nil
	}
	c.enqueueGitDir(dirRel)
	if commonRel != dirRel {
		c.enqueueGitDir(commonRel)
	}
	return nil
}

func (c *bwrapGitCollector) scanBwrapGitDir(dRel string) error {
	if err := c.ctx.Err(); err != nil {
		return err
	}
	for _, name := range bwrapGitProtectedEntries {
		// Check exact name and, in lookup directories, the lookup-resolved entry.
		candidates := make([]string, 0, 2)
		exactRel := joinRel(dRel, name)
		if fi, err := os.Lstat(c.diskPath(exactRel)); err == nil {
			if c.usesLookup(dRel) {
				if listed, matched := c.matchListedEntry(dRel, fi); matched {
					exactRel = joinRel(dRel, listed)
				}
			}
			candidates = append(candidates, exactRel)
		} else if !errors.Is(err, fs.ErrNotExist) && !errors.Is(err, syscall.ENOTDIR) {
			return fmt.Errorf("tools: sandbox inspect git metadata %q: %w", exactRel, err)
		}
		if c.usesLookup(dRel) {
			if lRel, _, ok, err := c.lookupEntry(dRel, name); err != nil {
				return fmt.Errorf("tools: sandbox inspect git metadata %q: %w", exactRel, err)
			} else if ok && !slices.Contains(candidates, lRel) {
				candidates = append(candidates, lRel)
			}
		}
		for _, entryRel := range candidates {
			c.noteMetadata(entryRel)
			if name == "commondir" {
				if fi, err := os.Lstat(c.diskPath(entryRel)); err == nil && fi.Mode().IsRegular() {
					if target, ok, rerr := readCommonDirTarget(c.diskPath(entryRel)); rerr == nil && ok {
						if commonRel, kind, found, perr := c.resolvePointer(dRel, target); perr == nil && found && kind.IsDir() {
							c.enqueueGitDir(commonRel)
						}
					}
				}
			}
		}
	}

	// worktrees container (directory or symlink to an in-workspace directory).
	if wtRel, wtInfo, ok, err := c.lookupContainer(dRel, "worktrees"); err != nil {
		return err
	} else if ok {
		if wtInfo.IsDir() {
			if err := c.scanWorktreesContainer(wtRel); err != nil {
				return err
			}
		} else if wtInfo.Mode()&fs.ModeSymlink != 0 {
			if targetRel, kind, found, rerr := c.resolvePointer(dRel, readlinkQuiet(c.diskPath(wtRel))); rerr != nil {
				return rerr
			} else if found && kind.IsDir() {
				if err := c.scanWorktreesContainer(targetRel); err != nil {
					return err
				}
			}
		}
	}

	// modules container (directory or symlink to an in-workspace directory).
	if modRel, modInfo, ok, err := c.lookupContainer(dRel, "modules"); err != nil {
		return err
	} else if ok {
		if modInfo.IsDir() {
			if err := c.scanModulesContainer(modRel); err != nil {
				return err
			}
		} else if modInfo.Mode()&fs.ModeSymlink != 0 {
			if targetRel, kind, found, rerr := c.resolvePointer(dRel, readlinkQuiet(c.diskPath(modRel))); rerr != nil {
				return rerr
			} else if found && kind.IsDir() {
				if err := c.scanModulesContainer(targetRel); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

func (c *bwrapGitCollector) lookupContainer(dRel, name string) (string, fs.FileInfo, bool, error) {
	rel, fi, ok, err := c.lookupEntry(dRel, name)
	if err != nil {
		return "", nil, false, fmt.Errorf("tools: sandbox inspect git metadata %q: %w", joinRel(dRel, name), err)
	}
	return rel, fi, ok, nil
}

func (c *bwrapGitCollector) scanWorktreesContainer(wtRel string) error {
	if wtRel != "." {
		c.containers[wtRel] = true
	}
	entries, err := c.readDir(wtRel)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		return fmt.Errorf("tools: sandbox inspect git metadata %q: %w", wtRel, err)
	}
	for _, e := range entries {
		childRel := joinRel(wtRel, e.Name())
		switch {
		case e.IsDir():
			c.enqueueGitDir(childRel)
		case e.Type()&fs.ModeSymlink != 0:
			if targetRel, kind, found, rerr := c.resolvePointer(wtRel, readlinkQuiet(c.diskPath(childRel))); rerr != nil {
				return rerr
			} else if found && kind.IsDir() {
				c.enqueueGitDir(targetRel)
			}
		}
	}
	return nil
}

func (c *bwrapGitCollector) scanModulesContainer(modRel string) error {
	if c.visitedModulesDirs[modRel] {
		return nil
	}
	if modRel != "." {
		c.containers[modRel] = true
	}
	return c.descendModules(modRel)
}

func (c *bwrapGitCollector) descendModules(dirRel string) error {
	if err := c.ctx.Err(); err != nil {
		return err
	}
	if c.visitedModulesDirs[dirRel] {
		return nil
	}
	c.visitedModulesDirs[dirRel] = true

	entries, err := c.readDir(dirRel)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		return fmt.Errorf("tools: sandbox inspect git metadata %q: %w", dirRel, err)
	}
	fold := c.usesLookup(dirRel)
	var roLookup map[string]bool
	if fold {
		roLookup = make(map[string]bool)
		for _, name := range []string{"hooks", "info"} {
			if lRel, fi, ok, lerr := c.lookupEntry(dirRel, name); lerr == nil && ok && fi.IsDir() {
				roLookup[lRel] = true
			}
		}
	}
	for _, e := range entries {
		if err := c.ctx.Err(); err != nil {
			return err
		}
		childRel := joinRel(dirRel, e.Name())
		if e.Type()&fs.ModeSymlink != 0 {
			if targetRel, kind, found, rerr := c.resolvePointer(dirRel, readlinkQuiet(c.diskPath(childRel))); rerr != nil {
				return rerr
			} else if found && kind.IsDir() {
				c.enqueueGitDir(targetRel)
			}
			continue
		}
		if !e.IsDir() {
			continue
		}
		kids, kerr := c.readDir(childRel)
		if kerr != nil {
			if errors.Is(kerr, fs.ErrNotExist) {
				continue
			}
			return fmt.Errorf("tools: sandbox inspect git metadata %q: %w", childRel, kerr)
		}
		hasHEAD := false
		if c.usesLookup(childRel) {
			_, fi, ok, lerr := c.lookupEntry(childRel, "HEAD")
			if lerr != nil {
				return fmt.Errorf("tools: sandbox inspect git metadata %q: %w", joinRel(childRel, "HEAD"), lerr)
			}
			hasHEAD = ok && !fi.IsDir()
		} else {
			hasHEAD = slices.ContainsFunc(kids, func(k fs.DirEntry) bool { return k.Name() == "HEAD" && !k.IsDir() })
		}
		name := e.Name()
		readOnly := (len(name) == len("hooks") && strings.EqualFold(name, "hooks")) ||
			(len(name) == len("info") && strings.EqualFold(name, "info")) ||
			roLookup[childRel]
		switch {
		case hasHEAD:
			c.enqueueGitDir(childRel)
		case readOnly:
			c.moduleReadOnly[childRel] = true
			c.wholeRODirs[childRel] = true
		case slices.ContainsFunc(kids, func(k fs.DirEntry) bool { return !k.IsDir() && !hostLitter(k.Name()) }):
			c.enqueueGitDir(childRel)
		default:
			c.intermediates[childRel] = true
			if err := c.descendModules(childRel); err != nil {
				return err
			}
		}
	}
	return nil
}

func readBoundedRegularFile(path string) ([]byte, bool, error) {
	fd, err := unix.Open(path, unix.O_RDONLY|unix.O_NONBLOCK|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		if errors.Is(err, unix.ENOENT) || errors.Is(err, unix.ELOOP) || errors.Is(err, unix.EISDIR) || errors.Is(err, unix.ENOTDIR) {
			return nil, false, nil
		}
		return nil, false, err
	}
	f := os.NewFile(uintptr(fd), path)
	defer func() { _ = f.Close() }()
	var st unix.Stat_t
	if err := unix.Fstat(fd, &st); err != nil {
		return nil, false, err
	}
	if st.Mode&unix.S_IFMT != unix.S_IFREG {
		return nil, false, nil
	}
	b, err := io.ReadAll(io.LimitReader(f, bwrapGitFileMaxBytes+1))
	if err != nil {
		return nil, false, err
	}
	if len(b) > bwrapGitFileMaxBytes || bytes.IndexByte(b, 0) >= 0 {
		return nil, false, nil
	}
	return b, true, nil
}

func readGitFileTarget(path string) (string, bool, error) {
	b, ok, err := readBoundedRegularFile(path)
	if err != nil || !ok {
		return "", false, err
	}
	rest, ok := bytes.CutPrefix(b, []byte("gitdir:"))
	if !ok {
		return "", false, nil
	}
	target := string(bytes.TrimRight(bytes.TrimLeft(rest, " \t"), "\r\n"))
	if target == "" {
		return "", false, nil
	}
	return target, true, nil
}

func readCommonDirTarget(path string) (string, bool, error) {
	b, ok, err := readBoundedRegularFile(path)
	if err != nil || !ok {
		return "", false, err
	}
	target := string(bytes.TrimRight(b, "\r\n"))
	if target == "" {
		return "", false, nil
	}
	return target, true, nil
}

func readlinkQuiet(path string) string {
	target, err := os.Readlink(path)
	if err != nil {
		return ""
	}
	return target
}

func pointerEscapesWorkspace(baseDirRel, target, workspaceRoot string) bool {
	if filepath.IsAbs(target) {
		_, inside := cutWorkspacePrefix(target, workspaceRoot)
		if !inside {
			return true
		}
		rest, _ := cutWorkspacePrefix(target, workspaceRoot)
		depth := 0
		for _, seg := range splitSlash(rest) {
			if seg == "" || seg == "." {
				continue
			}
			if seg == ".." {
				depth--
				if depth < 0 {
					return true
				}
				continue
			}
			depth++
		}
		return false
	}
	depth := len(splitRel(baseDirRel))
	for _, seg := range splitSlash(target) {
		if seg == "" || seg == "." {
			continue
		}
		if seg == ".." {
			depth--
			if depth < 0 {
				return true
			}
			continue
		}
		depth++
	}
	return false
}

func cutWorkspacePrefix(absPath, workspaceRoot string) (string, bool) {
	if absPath == workspaceRoot {
		return "", true
	}
	if rest, ok := strings.CutPrefix(absPath, workspaceRoot+"/"); ok {
		return rest, true
	}
	return "", false
}

func joinRel(parent, name string) string {
	if parent == "" || parent == "." {
		return name
	}
	return parent + "/" + name
}

func relParent(rel string) string {
	if rel == "" || rel == "." {
		return "."
	}
	i := strings.LastIndexByte(rel, '/')
	if i < 0 {
		return "."
	}
	return rel[:i]
}

func splitRel(rel string) []string {
	if rel == "" || rel == "." {
		return nil
	}
	return strings.Split(rel, "/")
}

func splitSlash(p string) []string {
	return strings.FieldsFunc(p, func(r rune) bool { return r == '/' })
}

func joinParts(parts []string) string {
	if len(parts) == 0 {
		return "."
	}
	return strings.Join(parts, "/")
}

func sortedKeys(m map[string]bool) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	slices.Sort(out)
	return out
}
