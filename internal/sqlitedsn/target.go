package sqlitedsn

import (
	"errors"
	"fmt"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unicode/utf8"
)

// Form says how a plain-path input is read, and whether an input can be a
// file: URI at all.
type Form int

const (
	Lexical    Form = iota // D12 anchor + lexical cleaning; "" and ":memory:" are sentinels
	Preserving             // kernel cwd + input, no cleaning; "" refused; ":memory:" is a filename
	Literal                // plain path only: never a URI, no sentinels ("" refused, ":memory:" a file name); anchored and cleaned as Lexical's plain path
)

// Policy says what the opener forces.
type Policy int

const (
	ReadWrite    Policy = iota // caller's mode stands; optional busy default and _txlock
	Snapshot                   // mode=ro, immutable=1, cache=private forced; caller _pragma refused; must name a file
	LiveReadOnly               // mode=ro and _pragma=query_only(1) forced, sees the WAL; Busy allowed, TxLock refused; Literal form only
)

// Options selects how an input is read and what its opener forces. Busy
// applies under ReadWrite and LiveReadOnly, TxLock only under ReadWrite;
// setting either with Snapshot, or TxLock with LiveReadOnly, is refused, and
// so is LiveReadOnly with a form other than Literal. A non-empty TxLock must
// be "deferred", "immediate" or "exclusive".
type Options struct {
	Form   Form
	Policy Policy
	Busy   time.Duration // ReadWrite: go-llm's default busy_timeout; LiveReadOnly: the busy_timeout; 0 adds none
	TxLock string        // ReadWrite only: "" keeps the caller's _txlock fields; otherwise replaces all of them
}

// Target is one resolution of a database name: the DSN to open and the file
// SQLite will open for it.
type Target struct {
	DSN          string // the DSN to open
	Disk         string // the file SQLite opens; "" when the input names no file
	SharedMemory bool   // a named in-memory database with an explicit shared cache
}

// reason names the rule a refused input broke, as a fixed phrase. It is its
// own type so only constants reach it: no part of an input (path, user, host
// or query field) can.
type reason string

// The resolver's reasons (Reason).
const (
	reasonOptions        reason = "the opener's options are invalid"
	reasonEmpty          reason = "the database path is empty"
	reasonNUL            reason = "the input has a NUL"
	reasonURIParse       reason = "the URI does not parse as a URL"
	reasonUser           reason = "the URI names a user"
	reasonHost           reason = "the URI names a host other than localhost"
	reasonAuthority      reason = "the URI has an authority and no path"
	reasonFragment       reason = "the URI has a fragment"
	reasonDecode         reason = "the URI filename does not decode"
	reasonSemicolon      reason = "a query field has a raw ';'"
	reasonEscape         reason = "a query field has an invalid %-escape"
	reasonVFS            reason = "a query field selects a VFS"
	reasonModeRepeat     reason = "the query repeats mode"
	reasonModeValue      reason = "mode is not exactly ro, rw, rwc or memory"
	reasonSnapshotPragma reason = "a read-only snapshot refuses _pragma"
	reasonBusyForm       reason = "a _pragma that mentions busy_timeout is not an accepted form"
	reasonBusyRepeat     reason = "more than one _pragma sets busy_timeout"
	reasonFinalQuery     reason = "the final query does not pass Go's query parser, which modernc runs at open (for example the urlmaxqueryparams limit)"
	reasonNamesNoFile    reason = "a read-only snapshot needs a database file, and the input names none"
	reasonWorkingDir     reason = "the working directory cannot be read"
	reasonWalk           reason = "the path cannot be walked as SQLite walks it"
	reasonRoot           reason = "the path names the root directory"
	reasonMustExist      reason = "mode=ro and mode=rw need an existing database"
	reasonUTF8           reason = "the path is not valid UTF-8, which Go and SQLite turn into different Windows names"
	reasonFullPath       reason = "the Windows full path cannot be computed"
	reasonDirectory      reason = "the path names a directory"
	reasonRendered       reason = "SQLite would read the rendered path as a different file"
	reasonUNC            reason = "UNC and device paths are not supported"
)

// refusal is a resolver error that carries its reason. Its message is the
// detailed one, which may quote the input.
type refusal struct {
	reason reason
	err    error
}

func (r *refusal) Error() string { return r.err.Error() }
func (r *refusal) Unwrap() error { return r.err }

// refuse returns a refusal for r whose message is fmt.Errorf(format, args...).
func refuse(r reason, format string, args ...any) error {
	return &refusal{reason: r, err: fmt.Errorf(format, args...)}
}

// Reason returns the rule a ResolveTarget error says the input broke, as a
// fixed phrase that holds no part of the input (no path, user, host or query
// field), or "" for an error ResolveTarget did not return. A caller that must
// not print the input, which may carry credentials, prints Reason in place of
// the error (#891: llm-bench's D13 stop).
func Reason(err error) string {
	var r *refusal
	if errors.As(err, &r) {
		return string(r.reason)
	}
	return ""
}

// DisplayCause is words about an opener's err that are safe to print where
// the database input may carry a credential (#891): Reason's phrase for a
// resolver refusal; for an OS error whose immediate cause is an errno, on a
// path that is not a file: URI (a file or folder an opener derived from the
// resolved Disk), its operation, quoted path and errno; otherwise a fixed
// sentence. It never reads err's text, which can quote the input, a URI's
// query included.
func DisplayCause(err error) string {
	if r := Reason(err); r != "" {
		return r
	}
	var pe *fs.PathError
	if errors.As(err, &pe) && !IsFileURI(pe.Path) {
		if errno, ok := pe.Err.(syscall.Errno); ok {
			return pe.Op + " " + strconv.Quote(pe.Path) + ": " + errno.Error()
		}
	}
	return "the database could not be opened"
}

// ResolveTarget answers, once, which DSN go-llm opens for input and which file
// SQLite opens for that DSN (#891, spec §5). An opener hands the one Target
// to every check, preparation and open that uses it.
//
// input is a plain path or a case-sensitive "file:" URI, and falls into one
// row; under Literal it is always a plain path, so "file:x.db" and ":memory:"
// are file names. A Sentinel ("" or ":memory:" under Lexical) comes back
// unchanged with no Disk. A plain path, and a URI that names a file, get
// Disk: the absolute path SQLite's own walk reaches (symlinks resolved, ".."
// applied after them), from which the DSN is rendered, so the DSN names that
// file. A URI that names no file (filename "" or ":memory:", or mode=memory
// after the policy's edits) keeps its filename's bytes and has no Disk. A
// relative URI filename or Preserving path is anchored at the kernel working
// directory, as SQLite anchors it; a relative Lexical or Literal path at $PWD
// when $PWD is absolute, clean and names the current directory, else at the
// kernel's (D1, D9, D12).
// On Windows Disk is the full path SQLite computes with GetFullPathNameW (a
// plain path's filepath.Abs): a relative name against the process working
// directory, a drive-relative one (D:x.db) against that drive's own current
// directory, which need not be the process's. It is
// lexical: links and junctions stay in the name, so Disk is a pathname, not
// a file identity (spec §10).
//
// The query is read once, go-llm's settings are applied in that pass, and the
// final query is checked as modernc will check it (spec §6, §7). Under
// ReadWrite a mode=ro or mode=rw target must exist; under Snapshot the
// read-only opener checks that itself, and under LiveReadOnly the forced
// mode=ro makes SQLite refuse a missing file at open. ResolveTarget creates
// and changes nothing on disk. Every error returns Target{} (D13).
func ResolveTarget(input string, opts Options) (Target, error) {
	t, err := resolveTarget(input, opts)
	if err != nil {
		return Target{}, fmt.Errorf("sqlitedsn: resolve %q: %w", input, err)
	}
	return t, nil
}

// resolveTarget is ResolveTarget without the error prefix; its numbered
// steps are spec §5.2's.
func resolveTarget(input string, opts Options) (Target, error) {
	if err := checkOptions(opts); err != nil {
		return Target{}, err
	}
	// 1. Form. A Sentinel takes no input query and no go-llm settings, but
	// its empty final query is still checked (step 7).
	if opts.Form == Lexical && (input == "" || input == ":memory:") {
		if opts.Policy == Snapshot {
			return Target{}, errNamesNoFile
		}
		if err := finalCheck(""); err != nil {
			return Target{}, err
		}
		return Target{DSN: input}, nil
	}
	if input == "" {
		return Target{}, refuse(reasonEmpty, "empty database path")
	}
	// 2. URI or plain; a Literal input is always plain. 3. URI checks. A
	// plain path has no query: a '?' in it is part of the filename. Its NUL is
	// refused before anything cleans it away (filepath.Clean drops a
	// "foo\x00bar/.." component).
	isURI := opts.Form != Literal && IsFileURI(input)
	name, rawQuery := input, ""
	if isURI {
		var err error
		if name, rawQuery, err = parseFileURI(input); err != nil {
			return Target{}, err
		}
	} else if strings.ContainsRune(input, 0) {
		return Target{}, refuse(reasonNUL, "path has a NUL")
	}
	// 4. Query fields: every original field validated, the input rules, then
	// the policy's edits.
	fields, err := readQuery(rawQuery)
	if err != nil {
		return Target{}, err
	}
	setters, err := applyInputRules(fields, opts.Policy)
	if err != nil {
		return Target{}, err
	}
	if fields, err = applyPolicy(fields, opts, setters); err != nil {
		return Target{}, err
	}
	final := renderQuery(fields)
	mode, _ := lastQueryValue(fields, "mode")
	// 5. Classify a URI, after the edits.
	if isURI && (name == "" || name == ":memory:" || mode == "memory") {
		if opts.Policy == Snapshot {
			return Target{}, errNamesNoFile
		}
		if err := finalCheck(final); err != nil { // 7
			return Target{}, err
		}
		// 9. The filename's bytes are copied, never re-encoded; a raw '#'
		// starts the (empty) fragment step 3 allowed, so cutting there drops
		// only its delimiter.
		dsn := input
		if i := strings.IndexAny(input, "?#"); i >= 0 {
			dsn = input[:i]
		}
		if final != "" {
			dsn += "?" + final
		}
		// Even cache=shared cannot share an anonymous (empty-name) database.
		cache, _ := lastQueryValue(fields, "cache")
		return Target{DSN: dsn, SharedMemory: name != "" && cache == "shared"}, nil
	}
	// 6. Anchor and walk a file target.
	disk, err := fileDisk(name, isURI, opts.Form)
	if err != nil {
		return Target{}, err
	}
	if runtime.GOOS != "windows" && opts.Policy == ReadWrite && disk == "/" {
		return Target{}, refuse(reasonRoot, "path names the root directory")
	}
	// 7. Final query check.
	if err := finalCheck(final); err != nil {
		return Target{}, err
	}
	// 8. Must-exist, ReadWrite only (D16).
	if opts.Policy == ReadWrite && (mode == "ro" || mode == "rw") {
		if _, err := os.Stat(disk); err != nil {
			return Target{}, refuse(reasonMustExist, "mode=%s needs an existing database: %w", mode, err)
		}
	}
	// 9. Render from Disk; url.URL escapes '?', '#', '%' and spaces, which
	// SQLite's %HH decoding turns back into the same bytes.
	p := disk
	if runtime.GOOS == "windows" {
		if p, err = windowsURIPath(disk); err != nil {
			return Target{}, refuse(reasonUNC, "%w", err)
		}
	}
	return Target{DSN: (&url.URL{Scheme: "file", Path: p, RawQuery: final}).String(), Disk: disk}, nil
}

// errNamesNoFile refuses a Sentinel or a URI that names no file under
// Snapshot: SQLite would open an empty in-memory database with no tables.
var errNamesNoFile = refuse(reasonNamesNoFile, "a read-only snapshot needs a database file, and the input names none")

// parseFileURI is step 3 (#891, spec §5.2) for a "file:" input: a Go parse error
// (a control byte included), a user, a host other than localhost, an
// authority with no path, a non-empty fragment (#680), a filename that does
// not decode, and a NUL in it are refused. It returns the decoded filename
// and the raw query.
//
// The authority rule is a deliberate restriction (r3 P2-2): SQLite reads bare
// file:// and file://localhost as a temporary database but fails once a
// query is appended, as go-llm's openers do. It is tested on the input's
// literal "file://" prefix with an empty Path: Go also parses file:x.db and
// file:?mode=ro with an empty Path and OmitHost false.
func parseFileURI(input string) (name, rawQuery string, err error) {
	u, err := url.Parse(input)
	if err != nil {
		return "", "", refuse(reasonURIParse, "%w", err)
	}
	if u.User != nil {
		return "", "", refuse(reasonUser, "URI names a user; only an empty authority or localhost is allowed")
	}
	if u.Host != "" && u.Host != "localhost" {
		return "", "", refuse(reasonHost, "URI names host %q; only localhost is allowed", u.Host)
	}
	if strings.HasPrefix(input, "file://") && u.Path == "" {
		return "", "", refuse(reasonAuthority, "URI has an authority and no path, which SQLite reads differently once options are appended")
	}
	if u.Fragment != "" {
		return "", "", refuse(reasonFragment, "URI has a fragment, which modernc would read into the query")
	}
	name = u.Path
	if u.Opaque != "" {
		if name, err = url.PathUnescape(u.Opaque); err != nil {
			return "", "", refuse(reasonDecode, "decode URI filename: %w", err)
		}
	}
	if strings.ContainsRune(name, 0) {
		return "", "", refuse(reasonNUL, "URI filename has a NUL")
	}
	return name, u.RawQuery, nil
}

// fileDisk is step 6 for a file target (#891, spec §5.3, §5.4): anchor name,
// then walk it as SQLite's unixFullPathname does. A URI filename or a
// Preserving path is anchored at the kernel working directory with no
// cleaning, so ".." still follows symlinks (D1, D9); a Lexical or Literal
// path is made absolute and cleaned as filepath.Abs does, against
// lexicalWorkingDir (D12).
// Windows has its own rules (windowsDisk).
func fileDisk(name string, isURI bool, form Form) (string, error) {
	if runtime.GOOS == "windows" {
		return windowsTargetDisk(name, isURI)
	}
	abs := strings.HasPrefix(name, "/")
	var p string
	switch {
	case abs && form != Preserving && !isURI:
		p = filepath.Clean(name)
	case abs:
		p = name
	case form != Preserving && !isURI:
		wd, err := lexicalWorkingDir()
		if err != nil {
			return "", refuse(reasonWorkingDir, "read the working directory: %w", err)
		}
		p = filepath.Join(wd, name)
	default:
		wd, err := kernelGetwd()
		if err != nil {
			return "", refuse(reasonWorkingDir, "read the working directory: %w", err)
		}
		p = wd + "/" + name // no cleaning: SQLite applies ".." after symlinks
	}
	disk, err := sqliteUnixFullPath(p)
	if err != nil {
		return "", refuse(reasonWalk, "%w", err)
	}
	return disk, nil
}

// lexicalWorkingDir is the anchor of a relative Lexical or Literal path
// (#891, D12): $PWD when it is absolute, clean (no "." or ".." parts, no
// trailing slash) and the same directory as ".", else the kernel working
// directory. Unlike os.Getwd it never uses an unclean $PWD, whose validity
// can depend on a folder the opener itself creates. The os.SameFile check
// needs no path, so a qualifying $PWD still anchors when the kernel cannot
// read the directory.
func lexicalWorkingDir() (string, error) {
	if pwd := os.Getenv("PWD"); filepath.IsAbs(pwd) && filepath.Clean(pwd) == pwd {
		dot, errDot := os.Stat(".")
		dir, errDir := os.Stat(pwd)
		if errDot == nil && errDir == nil && os.SameFile(dot, dir) {
			return pwd, nil
		}
	}
	return kernelGetwd()
}

// windowsDisk is step 6 on Windows (#891, spec §5.3, §5.4). Disk is computed
// by the function SQLite itself calls, which makes that function the oracle:
// fullPath is syscall.FullPath (GetFullPathNameW, which SQLite's
// winFullPathname calls) and abs is filepath.Abs, passed in so every OS can
// test these rules. A URI's Disk is fullPath of the decoded filename with the
// "/" before a drive letter dropped, not cleaned: SQLite opens that exact
// spelling. A plain path's Disk is abs, as go-llm has always made plain paths
// absolute before SQLite saw them. Then, in order, it refuses invalid UTF-8
// in the name or in Disk (Go and SQLite convert it to different Windows
// names, and Disk can inherit it from the working directory); a Disk ending
// in a separator (a directory, checked on the native result, never on the
// input's spelling); a UNC or device Disk (windowsURIPath, which rendering
// needs); a Disk that SQLite's own computation on the rendered DSN's filename
// does not give back; and a URI filename starting with two separators, which
// covers SQLite's other "/" drop (before "\\?\"). Windows' trimming rules are
// never re-implemented: fullPath is only ever compared with itself.
func windowsDisk(name string, isURI bool, fullPath, abs func(string) (string, error)) (string, error) {
	if !utf8.ValidString(name) {
		return "", refuse(reasonUTF8, "path %q is not valid UTF-8, which Go and SQLite turn into different Windows names", name)
	}
	var disk string
	var err error
	if isURI {
		disk, err = fullPath(sqliteWindowsName(name))
	} else {
		disk, err = abs(name)
	}
	if err != nil {
		return "", refuse(reasonFullPath, "full path: %w", err)
	}
	if !utf8.ValidString(disk) {
		return "", refuse(reasonUTF8, "full path %q is not valid UTF-8, which Go and SQLite turn into different Windows names", disk)
	}
	if strings.HasSuffix(disk, `\`) || strings.HasSuffix(disk, "/") {
		return "", refuse(reasonDirectory, "full path %q ends in a separator, so it names a directory", disk)
	}
	p, err := windowsURIPath(disk)
	if err != nil {
		return "", refuse(reasonUNC, "%w", err)
	}
	back, err := fullPath(sqliteWindowsName(p))
	if err != nil {
		return "", refuse(reasonFullPath, "full path of the rendered name %q: %w", p, err)
	}
	if back != disk {
		return "", refuse(reasonRendered, "SQLite would read the rendered path %q as %q, not %q", p, back, disk)
	}
	if isURI && strings.HasPrefix(strings.ReplaceAll(name, `\`, "/"), "//") {
		return "", refuse(reasonUNC, "URI filename %q starts with two separators, a UNC or device path; use a local drive path (SQLite WAL does not work on network filesystems)", name)
	}
	return disk, nil
}

// sqliteWindowsName is the name SQLite's winFullPathname hands to
// GetFullPathNameW for filename: the "/" before an ASCII drive letter and
// colon dropped ("/C:/x.db" becomes "C:/x.db"; sqlite_windows.go:98524).
// SQLite also drops a "/" before "\\?\"; windowsDisk refuses that name.
func sqliteWindowsName(filename string) string {
	if len(filename) >= 3 && filename[0] == '/' && isASCIILetter(filename[1]) && filename[2] == ':' {
		return filename[1:]
	}
	return filename
}
