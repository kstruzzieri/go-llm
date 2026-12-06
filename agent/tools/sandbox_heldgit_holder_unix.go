//go:build darwin || linux

package tools

// Setting aside the git machinery a sandboxed command created (#802), shared
// by both sandbox backends (#885). Each item compareGitMachinery found is
// renamed in place, from a parent opened one component at a time without
// following a symbolic link, after its identity is rechecked, and never over
// an existing name. Every recheck and rename goes through the after-walk's
// view. A directory whose mode refuses the work (a command can chmod its own
// directories) is opened up for one more try and given its exact mode back
// (holdAccess). Nothing is deleted or replaced; each rename is one note, and
// each failure one warning.

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	"golang.org/x/sys/unix"
)

// heldNameTries bounds the names tried for one entry: <name>.golem-held-<run
// id>, then the same with -2, -3 and so on, this many names in all.
const heldNameTries = 100

// heldGitBeforeRename is a test seam, nil in production. When set, it runs
// just before each rename attempt, once the entry's parent is pinned and its
// identity rechecked for that attempt, with the entry's root-relative path.
var heldGitBeforeRename func(rel string)

// holdComponent passes the lookup spelling directly to the kernel. Tests may
// emulate a directory with casefold semantics at the descriptor boundary.
var holdComponent = func(_ int, name string) string { return name }

// errHeldChanged reports an entry that is no longer the one the after-walk
// recorded.
var errHeldChanged = errors.New("a different entry is there now")

// exclusiveRename renames src in srcFD to dst in dstFD and never replaces an
// existing dst (promoteRename's contract). A hold's renames all take this
// shape, so holdAccess can supply the primitive for each attempt.
type exclusiveRename func(srcFD int, src string, dstFD int, dst string) error

// reportGitHolds sets aside items, compareGitMachinery's diff of the walks
// ending in after (the after-walk of after.root), naming each held entry
// <name>.golem-held-<runID>; runID must be one path component. Every item's
// Path and InnerHEADs, and every unlisted directory, is absolute, as the walks
// spell them; one that is not, or that lies outside the root, is not touched.
//
// For each item it opens the parent from the root one component at a time
// with O_NOFOLLOW, so a parent swapped for a symbolic link fails rather than
// leading elsewhere, and rechecks the item's identity (recheck). Then it
// renames the item's InnerHEADs and, except for a repository layout, the
// item itself, whole. A layout keeps its directory: it may be one the user
// already had, or the root. HEADs go first, so a held directory stops being a
// repository even if its own rename then fails. Each rename is
// renameAside's: no-replace, retrying the next name only when one is taken.
// A lookup or rename the kernel refuses for a directory's mode is tried once
// more after holdAccess opens that directory up, and every mode it changed
// is put back (on Linux once the item is done, even on a panic). Two items
// with one directory's identity are one directory under two spellings, held
// once (mergeHeldDirs).
//
// It reports one note per rename, in order, so undoing them runs backwards;
// one warning per failure, which skips the rest of that item but not the
// other items; one warning per mode it could not put back; then one warning
// per directory the after-walk could not check, and the after-walk's own
// warnings. Paths in notes are relative to the root, quoted when a name could
// break or forge a line (noteName).
//
// stopped reports holdAccess's latch: a temporary permission change it could
// not verify or undo ended the forward work, so the holds it never attempted
// are left unreported one by one. Linux never latches. The warnings already
// recorded are still reported, and stopped survives a budget that ends while
// they are.
func reportGitHolds(ctx context.Context, after sandboxGitLayout, items []heldItem, runID string, note func(string, bool)) (stopped bool) {
	// Restoration warnings survive an interrupted scan or hold.
	defer func() {
		for _, w := range after.warnings {
			note(w, false)
		}
	}()
	if ctx.Err() != nil {
		return false
	}
	acc := newHoldAccess(after.pin, after.view)
	defer acc.close()
	defer func() { stopped = acc.stopped() }()
	acc.screen = after.screen
	h := &holder{ctx: ctx, acc: acc, fd: after.view.FD(), rootPath: after.root, runID: runID, screen: after.screen, note: note}
	for _, it := range mergeHeldDirs(ctx, items) {
		if ctx.Err() != nil {
			return
		}
		r, in := h.rel(it.Path)
		var err error
		switch {
		case !in:
			err = errors.New("outside the workspace")
		case acc.rootErr != nil:
			err = fmt.Errorf("open the workspace: %w", acc.rootErr)
		default:
			err = h.holdRestoring(it, r)
		}
		if err != nil && !errors.Is(err, ctx.Err()) {
			h.warn(r, err)
		}
		if acc.stopped() {
			break // the later items are unattempted; the warnings below still report
		}
	}
	for _, u := range after.unlisted {
		if ctx.Err() != nil {
			return
		}
		r, _ := h.rel(u)
		why := after.unlistedWhy[u]
		if why == "" {
			why = "it could not be read"
		}
		name, ok := screenedName(h.screen, r)
		if !ok {
			h.note("WARNING: could not check for new git metadata at "+withheldPath, false)
			continue
		}
		h.note("WARNING: could not check "+name+" for new git metadata ("+why+
			"); do not run git in it or below it until you have checked it", false)
	}
	return
}

// holder carries the pinned root, run ID and screened note sink for one check.
type holder struct {
	ctx      context.Context
	acc      *holdAccess
	fd       *gitFDOps // the after-walk view's operations: every recheck, close and link read
	rootPath string
	runID    string
	note     func(string, bool)
	screen   *outputScreen // the command's credential screen, for every path a note shows
}

// rel spells p relative to the root; in is false unless p is absolute and
// inside the root.
func (h *holder) rel(p string) (r string, in bool) {
	r, err := filepath.Rel(h.rootPath, p)
	if err != nil || !filepath.IsAbs(p) {
		return p, false
	}
	return r, r != ".." && !strings.HasPrefix(r, "../")
}

// warn notes a failure to set aside the entry at r, which may still be live
// git machinery, saying so first when the entry or a folder above it was
// moved or replaced during the run.
func (h *holder) warn(r string, err error) {
	moved := ""
	if errors.Is(err, errAccessMoved) || errors.Is(err, errHeldChanged) || errors.Is(err, unix.ENOENT) ||
		errors.Is(err, unix.ENOTDIR) || errors.Is(err, unix.ELOOP) {
		moved = " (it was moved or replaced during the run)"
	}
	name, ok := screenedName(h.screen, r)
	if !ok {
		h.note("WARNING: could not set aside new git metadata at "+withheldPath, false)
		return
	}
	h.note("WARNING: could not set aside new git metadata at "+name+moved+
		" ("+err.Error()+"); do not run git in that directory until you have checked it", false)
}

// holdRestoring holds it, found at r, and then puts back every mode the hold
// opened up for it, even on a panic, noting any it could not.
func (h *holder) holdRestoring(it heldItem, r string) error {
	defer func() {
		for _, w := range h.acc.restore() {
			h.note(w, false)
		}
	}()
	return h.hold(it, r)
}

// hold sets aside it, found at r: its InnerHEADs, then, unless it is a
// layout, itself. An error is the item's warning; a HEAD that fails is warned
// of on its own and the item goes on.
func (h *holder) hold(it heldItem, r string) error {
	if r == "." && it.Kind != heldRepoLayout {
		return errors.New("the workspace root is never renamed")
	}
	parent, dir := -1, -1
	defer func() {
		for _, fd := range []int{parent, dir} {
			if fd >= 0 {
				_ = h.fd.closeFD(fd)
			}
		}
	}()
	dirRel, name := path.Dir(r), path.Base(r)
	same := func() error {
		return h.acc.retry(parent, dirRel, 0o500, func() error { return h.recheck(parent, name, it.ID) })
	}
	if r != "." {
		var err error
		if parent, err = h.acc.open(h.acc.root, ".", dirRel); err != nil {
			return fmt.Errorf("open the folder holding it: %w", err)
		}
		if err := same(); err != nil {
			return err
		}
	}
	if len(it.InnerHEADs) > 0 {
		var err error
		if r == "." {
			dir, err = h.acc.open(h.acc.root, ".", ".")
		} else {
			dir, err = h.acc.open(parent, dirRel, name)
		}
		if err != nil {
			return err
		}
		var st unix.Stat_t
		if err := h.fd.fstat(dir, &st); err != nil {
			return err
		}
		if !sameStat(&st, it.ID) {
			return errHeldChanged
		}
	}
	for _, observed := range it.InnerHEADs {
		if err := h.ctx.Err(); err != nil {
			return err
		}
		hd := observed.Path
		hr, err := filepath.Rel(it.Path, hd)
		if err != nil || hr == ".." || strings.HasPrefix(hr, "../") {
			hp, _ := h.rel(hd)
			h.warn(hp, errors.New("outside the item"))
			continue
		}
		if observed.ID == (gitEntryID{}) {
			h.warn(path.Join(r, hr), errors.New("HEAD identity unavailable"))
			continue
		}
		if err := h.holdHEAD(dir, r, hr, observed); err != nil {
			// After a stop the HEAD's own failure is its WARNING, even once
			// the budget has ended: returned, it would blame the item, whose
			// rename the stop skips.
			if h.acc.stopped() {
				if !errors.Is(err, h.ctx.Err()) {
					h.warn(path.Join(r, hr), err)
				}
				return nil
			}
			if h.ctx.Err() != nil {
				return err
			}
			h.warn(path.Join(r, hr), err)
		}
		if h.acc.stopped() {
			return nil // the remaining HEADs and the item itself are unattempted
		}
	}
	if it.Kind == heldRepoLayout {
		return nil
	}
	return h.rename(parent, dirRel, name, it.ID, same, func(n string) error { return h.recheck(parent, n, it.ID) })
}

// holdHEAD renames the observed HEAD through its pinned parent. Every retry
// checks the recorded identity, including for HEADs beneath a respelled directory.
func (h *holder) holdHEAD(dir int, r, hr string, observed heldHEAD) error {
	atRel := path.Join(r, path.Dir(hr))
	at, err := h.acc.open(dir, r, path.Dir(hr))
	if err != nil {
		return fmt.Errorf("open the folder holding it: %w", err)
	}
	defer func() { _ = h.fd.closeFD(at) }()
	name := path.Base(hr)
	is := func(n string) error { return h.recheck(at, n, observed.ID) }
	return h.renameNoting(at, atRel, name, observed.ID, observed.Preexisting, func() error {
		return h.acc.retry(at, atRel, 0o500, func() error { return is(name) })
	}, is)
}

// rename sets aside name in the directory open at dir, found at dirRel, once
// check accepts what is there, and notes the rename. id is the entry's
// recorded identity. is checks that the entry under a given name in dir is
// the one to hold, with no permission retry: it runs before every rename
// attempt (after an opened-up parent, after a taken name) and, on the held
// name, after the rename.
func (h *holder) rename(dir int, dirRel, name string, id gitEntryID, check func() error, is func(name string) error) error {
	return h.renameNoting(dir, dirRel, name, id, false, check, is)
}

// renameNoting is rename; pre makes its note the WARNING for a HEAD that was
// there before the run. holdAccess makes the attempts (retryRename) and
// reports each successful one once, through moved.
func (h *holder) renameNoting(dir int, dirRel, name string, id gitEntryID, pre bool, check func() error, is func(string) error) error {
	if err := check(); err != nil {
		return err
	}
	r := path.Join(dirRel, name)
	aside := func(attempt exclusiveRename) (string, error) {
		return h.renameAside(dir, name, h.runID, func() error {
			if err := h.ctx.Err(); err != nil {
				return err
			}
			if err := is(name); err != nil {
				return err
			}
			if heldGitBeforeRename != nil {
				heldGitBeforeRename(r)
			}
			return h.ctx.Err()
		}, attempt)
	}
	moved := func(to string) error { return h.noteMove(dirRel, name, to, pre, is) }
	return h.acc.retryRename(h.ctx, dir, dirRel, name, id, aside, moved, h.note)
}

// noteMove notes the rename of name, in the directory found at dirRel, to
// to, and checks that what is there now is the entry to hold.
func (h *holder) noteMove(dirRel, name, to string, pre bool, is func(string) error) error {
	r := path.Join(dirRel, name)
	// Something swapped in between the last check and the rename was renamed
	// in its place: the note says where it went, and the warning says so.
	swapped := is(to)
	from, fromOK := screenedName(h.screen, r)
	held, heldOK := screenedName(h.screen, path.Join(dirRel, to))
	switch {
	case !fromOK || !heldOK || strings.HasSuffix(held, noteNameCut):
		// A clipped destination can hide the entire basename. The generated
		// suffix identifies this rename even when its path is withheld.
		location := from
		what := "held back new git metadata"
		if !fromOK || !heldOK {
			location = withheldPath
			what = "WARNING: " + what
		}
		if pre {
			what = "WARNING: moved a HEAD that was there before the run"
		}
		suffix := strings.TrimPrefix(to, name) // renameAside appends this, including any collision number
		h.note(what+" at "+location+" (its name now ends in "+suffix+
			"; rename it back to restore)", true)
	case pre:
		h.note("WARNING: moved a HEAD that was there before the run: "+from+" → "+held+
			" (the command made its folder a repository; rename it back once you have checked the folder)", true)
	default:
		h.note("held back new git metadata: "+from+" → "+held+" (rename it back to restore)", true)
	}
	if swapped != nil {
		return fmt.Errorf("%w; what was renamed is not what was checked", errHeldChanged)
	}
	return nil
}

// mergeHeldDirs returns items with each directory listed once. A directory
// cannot be hard-linked, so two items with its identity are one directory
// under two spellings: a case-insensitive filesystem's .git/hooks and
// .git/Hooks (or .git/hooKs, with a Kelvin sign, which sorts after it). The
// merged item takes the stronger kind (the lower held kind: entryKinds'
// precedence, .git entry first, layout last) and that kind's path, and every
// list of HEADs, respelled under that path. It goes after the last item at
// or under any of its spellings, so whatever the walk found inside it is held
// before it is renamed whole, in whichever order the spellings sort. Other
// entries are left alone: two names for one file are two hard links, each
// held.
func mergeHeldDirs(ctx context.Context, items []heldItem) []heldItem {
	merged := make(map[gitEntryID]heldItem)
	spellings := make(map[gitEntryID]int)
	byPath := make(map[string]gitEntryID) // each directory item's path
	for _, it := range items {
		if ctx.Err() != nil {
			return nil
		}
		if it.ID.Mode != fs.ModeDir {
			continue
		}
		byPath[it.Path] = it.ID
		spellings[it.ID]++
		keep, seen := merged[it.ID]
		if !seen {
			merged[it.ID] = it
			continue
		}
		other := it
		if other.Kind < keep.Kind {
			keep, other = other, keep
		}
		heads := slices.Clone(keep.InnerHEADs)
		for _, h := range other.InnerHEADs {
			if ctx.Err() != nil {
				return nil
			}
			if r, err := filepath.Rel(other.Path, h.Path); err == nil {
				h.Path = filepath.Join(keep.Path, r)
				heads = append(heads, h)
			}
		}
		slices.SortStableFunc(heads, func(a, b heldHEAD) int { return strings.Compare(a.Path, b.Path) })
		keep.InnerHEADs = slices.CompactFunc(heads, func(a, b heldHEAD) bool { return a.Path == b.Path })
		merged[it.ID] = keep
	}
	// last is, for each directory with several spellings, the index of the
	// last item at or under one of them; a walk up costs the path's depth.
	last := make(map[gitEntryID]int)
	for i, it := range items {
		if ctx.Err() != nil {
			return nil
		}
		for p := it.Path; ; {
			if id, ok := byPath[p]; ok && spellings[id] > 1 {
				last[id] = i
			}
			q := filepath.Dir(p)
			if q == p {
				break
			}
			p = q
		}
	}
	at := make(map[int][]gitEntryID)
	for id, i := range last {
		if ctx.Err() != nil {
			return nil
		}
		at[i] = append(at[i], id)
	}
	out := make([]heldItem, 0, len(items))
	for i, it := range items {
		if ctx.Err() != nil {
			return nil
		}
		if it.ID.Mode != fs.ModeDir || spellings[it.ID] < 2 {
			out = append(out, it)
		}
		ids := at[i]
		slices.SortFunc(ids, func(a, b gitEntryID) int { // inner first
			if d := len(merged[b].Path) - len(merged[a].Path); d != 0 {
				return d
			}
			return strings.Compare(merged[a].Path, merged[b].Path)
		})
		for _, id := range ids {
			out = append(out, merged[id])
		}
	}
	return out
}

// recheck returns errHeldChanged unless name in dir is still id: its device,
// inode and type by fstatat without following it, and a symbolic link's
// target by readlinkat, since a link recreated with another target can get
// its old inode number back. A failed lookup returns its error.
func (h *holder) recheck(dir int, name string, id gitEntryID) error {
	var st unix.Stat_t
	name = holdComponent(dir, name)
	if err := h.fd.fstatat(dir, name, &st, unix.AT_SYMLINK_NOFOLLOW); err != nil {
		return err
	}
	if !sameStat(&st, id) {
		return errHeldChanged
	}
	if id.Mode&fs.ModeSymlink != 0 {
		buf := make([]byte, unix.PathMax+1)
		n, err := h.fd.readlinkat(dir, name, buf)
		if err != nil {
			return err
		}
		if n > unix.PathMax || string(buf[:n]) != id.Target {
			return errHeldChanged
		}
	}
	return nil
}

// sameStat reports whether st has id's device, inode and type.
func sameStat(st *unix.Stat_t, id gitEntryID) bool {
	return uint64(st.Dev) == id.Dev && uint64(st.Ino) == id.Ino && statType(uint32(st.Mode)) == id.Mode
}

// renameAside renames name in dir to name.golem-held-<runID>, or to the first
// free one of its -2, -3, ... forms (heldNameTries names in all), and returns
// the name used. Each try is attempt, an exclusive rename (renameat2 with
// RENAME_NOREPLACE, renameatx_np with RENAME_EXCL), so nothing is ever
// replaced; only a taken name (EEXIST) moves on to the next, and not once
// the pass has stopped. check runs before every try, so each try renames
// only an entry it accepted.
func (h *holder) renameAside(dir int, name, runID string, check func() error, attempt exclusiveRename) (string, error) {
	held := name + ".golem-held-" + runID
	for n := 1; n <= heldNameTries; n++ {
		to := held
		if n > 1 {
			to += "-" + strconv.Itoa(n)
		}
		if err := check(); err != nil {
			return "", err
		}
		err := attempt(dir, holdComponent(dir, name), dir, holdComponent(dir, to))
		if err == nil {
			return to, nil
		}
		if !errors.Is(err, unix.EEXIST) || h.acc.stopped() {
			return "", err
		}
	}
	return "", fmt.Errorf("%w (tried %d names)", unix.EEXIST, heldNameTries)
}

// withheldPath stands in a note for a path the credential screen flags or
// cannot screen (screenedName).
const withheldPath = "a path withheld by the credential screen"

// screenedName returns noteName(p) and true, or withheldPath and false when
// either the original path or its displayed bytes trigger the credential screen.
func screenedName(screen *outputScreen, p string) (string, bool) {
	if screen == nil || !screen.allowsPath(p) {
		return withheldPath, false
	}
	display := noteName(p)
	if display != p && !screen.allowsPath(display) {
		return withheldPath, false
	}
	return display, true
}

// noteName spells a path for a note: bare, or quoted (quoteArgForPreview)
// when it holds whitespace, a quote, a backslash, a non-graphic rune or
// invalid UTF-8, so a planted name cannot end a note line or forge another.
// A spelling longer than noteNameMax bytes is cut there, at a rune boundary,
// and ends in noteNameCut.
func noteName(p string) string {
	n := quoteArgForPreview(p)
	if !utf8.ValidString(p) {
		n = strconv.QuoteToGraphic(p)
	}
	if len(n) <= noteNameMax {
		return n
	}
	end := noteNameMax
	for !utf8.RuneStart(n[end]) {
		end--
	}
	return n[:end] + noteNameCut
}

// noteNameMax is the longest path spelling a note carries; the command
// chooses its names.
const noteNameMax = 200

// noteNameCut marks a path spelling noteName cut.
const noteNameCut = "…[cut]"
