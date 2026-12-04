package sqlitedsn

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"
)

// maxSymlinks is SQLite's SQLITE_MAX_SYMLINK. Its pre-increment check allows
// 201 followed links and rejects the next one.
const maxSymlinks = 200

// Resolve returns the DSN that opens input with every
// connection's busy_timeout set to busy (as WithBusyTimeout does) and the
// on-disk path SQLite will open for that DSN. Store openers that promise
// private database files prepare, chmod and derive paths from diskPath, never
// from the raw input, because the two differ for file: URIs, for ".." after a
// symlink, and for a symlinked final component.
//
// diskPath is "" when input names no file: "", ":memory:", file::memory:, a
// mode=memory URI, or an empty URI filename; the DSN then keeps its spelling.
// Otherwise diskPath is absolute, and its "-wal" and "-shm" siblings are the
// sidecars SQLite uses. On Unix it is computed by the component walk SQLite's
// unixFullPathname performs (".." drops the component emitted so far, each
// prefix is lstat'ed, symlinks are spliced in, a missing prefix is kept), so it
// is free of symlinks and "..". On Windows SQLite keeps the lexical full
// pathname (GetFullPathNameW), and so does Resolve.
//
// A relative file: URI is rewritten to an absolute one in the DSN, so a
// connection database/sql opens after a working-directory change reaches the
// same file. Resolve rejects, before anything is created, inputs whose target
// cannot be predicted or that SQLite reads differently from Go: a NUL anywhere
// in the decoded filename or query, more than one mode parameter, a vfs
// parameter, a query Go's parser would drop pairs from (such as one with ";"),
// a user or a host other than localhost, a fragment, and everything FileURL
// rejects. A mode=ro or mode=rw URI requires an existing file, so preparing
// the resolved path cannot silently create a database the URI forbids.
// If that existence check fails, diskPath still identifies the target for
// collision checks, but dsn is empty and the error must prevent opening it.
// The file can still change between Resolve and the open; CheckMainFile
// detects SQLite and Resolve disagreeing, not a concurrent swap.
func Resolve(input string, busy time.Duration) (dsn, diskPath string, err error) {
	if input == "" || input == ":memory:" {
		return input, "", nil
	}
	isURI := strings.HasPrefix(input, "file:")
	var name string
	var memory bool
	if isURI {
		// checkURI runs before FileURL so a rejection gives the same reason on
		// every OS: on Windows FileURL resolves the filename with
		// filepath.Abs, which fails a NUL with "invalid argument".
		pu, err := url.Parse(input)
		if err != nil {
			return "", "", fmt.Errorf("sqlitedsn: parse URI %q: %w", input, err)
		}
		if name, memory, err = checkURI(pu, false); err != nil {
			return "", "", err
		}
	}
	u, err := FileURL(input)
	if err != nil {
		return "", "", err
	}
	switch {
	case !isURI:
		name = u.Path
	case memory:
		dsn, err := withBusyTimeout(u, busy)
		return dsn, "", err
	default:
		if err := absolutizeURI(u, &name); err != nil {
			return "", "", err
		}
	}
	if runtime.GOOS == "windows" {
		diskPath, err = windowsDiskPath(name)
	} else {
		diskPath, err = sqliteUnixFullPath(name)
		if err == nil && diskPath == "/" {
			err = errors.New("path names the root directory")
		}
	}
	if err != nil {
		return "", "", fmt.Errorf("sqlitedsn: resolve %q: %w", input, err)
	}
	if mode := u.Query().Get("mode"); mode == "ro" || mode == "rw" {
		if _, err := os.Stat(diskPath); err != nil {
			return "", diskPath, fmt.Errorf("sqlitedsn: URI %q requires an existing database for mode=%s: %w", input, mode, err)
		}
	}
	if dsn, err = withBusyTimeout(u, busy); err != nil {
		return "", "", err
	}
	return dsn, diskPath, nil
}

// ReadOnlyDiskPath returns the filesystem target of an immutable read-only
// snapshot, including a target that does not exist yet. The opener forces
// mode=ro regardless of the URI's mode parameters. Its other URI options
// still belong to the opener; the returned path is for stat and display.
func ReadOnlyDiskPath(input string) (string, error) {
	u, err := FileURLPreservingPath(input)
	if err != nil {
		return "", err
	}
	name, memory, err := checkURI(u, true)
	if err != nil {
		return "", err
	}
	if memory {
		return "", errors.New("sqlitedsn: read-only snapshot requires a database file")
	}
	if runtime.GOOS == "windows" {
		return windowsDiskPath(name)
	}
	if err := absolutizeURI(u, &name); err != nil {
		return "", err
	}
	return sqliteUnixFullPath(name)
}

// checkURI validates a parsed file: URI and returns its decoded filename and
// whether it names no file (memory or temporary database). A read-only
// snapshot overrides the supplied mode when it opens the file.
func checkURI(u *url.URL, readOnly bool) (name string, memory bool, err error) {
	if u.User != nil || u.Host != "" && u.Host != "localhost" {
		return "", false, fmt.Errorf("sqlitedsn: URI %q names host %q; only localhost is allowed", u.String(), u.Host)
	}
	name = u.Path
	if u.Opaque != "" {
		if name, err = url.PathUnescape(u.Opaque); err != nil {
			return "", false, fmt.Errorf("sqlitedsn: decode URI %q: %w", u.String(), err)
		}
	}
	if strings.ContainsRune(name, 0) {
		return "", false, fmt.Errorf("sqlitedsn: URI %q has a NUL in its filename", u.String())
	}
	q, err := url.ParseQuery(u.RawQuery)
	if err != nil {
		return "", false, fmt.Errorf("sqlitedsn: URI %q has a query SQLite and Go would read differently: %w", u.String(), err)
	}
	for k, vs := range q {
		if strings.ContainsRune(k, 0) || strings.ContainsRune(strings.Join(vs, ""), 0) {
			return "", false, fmt.Errorf("sqlitedsn: URI %q has a NUL in its query", u.String())
		}
	}
	if _, ok := q["vfs"]; ok {
		return "", false, fmt.Errorf("sqlitedsn: URI %q selects a VFS; the opened file could not be predicted", u.String())
	}
	modes := q["mode"]
	if !readOnly && len(modes) > 1 {
		return "", false, fmt.Errorf("sqlitedsn: URI %q repeats mode; give it once", u.String())
	}
	memory = name == "" || name == ":memory:" || !readOnly && len(modes) == 1 && modes[0] == "memory"
	return name, memory, nil
}

// absolutizeURI rewrites a relative file: URI in place to an absolute one,
// without lexical cleaning, and updates name to match. Absolute URIs are left
// as given.
func absolutizeURI(u *url.URL, name *string) error {
	if runtime.GOOS == "windows" {
		// SQLite's Windows full pathname is lexical, so rendering it is exact.
		full, err := windowsDiskPath(*name)
		if err != nil {
			return fmt.Errorf("sqlitedsn: resolve URI %q: %w", u.String(), err)
		}
		p, err := windowsURIPath(full)
		if err != nil {
			return err
		}
		*name = full
		u.Opaque, u.Path = "", p
		return nil
	}
	if strings.HasPrefix(*name, "/") {
		return nil
	}
	wd, err := os.Getwd()
	if err != nil {
		return fmt.Errorf("sqlitedsn: resolve URI %q: %w", u.String(), err)
	}
	// Plain concatenation: filepath.Join would erase ".." before SQLite sees it.
	*name = wd + "/" + *name
	u.Opaque, u.Path = "", *name
	return nil
}

// windowsDiskPath is the full pathname SQLite's winFullPathname gives a URI
// filename: the "/" before a drive letter dropped, then GetFullPathNameW,
// which filepath.Abs calls on Windows.
func windowsDiskPath(name string) (string, error) {
	if len(name) >= 3 && name[0] == '/' && isASCIILetter(name[1]) && name[2] == ':' {
		name = name[1:]
	}
	return filepath.Abs(name)
}

// sqliteUnixFullPath mirrors SQLite's unixFullPathname (os_unix.c) for an
// absolute name: components are appended in order from "/"; "" and "." are
// skipped, ".." drops the last component emitted so far, and each appended
// prefix is lstat'ed. A symlink's target replaces the component (an absolute
// target restarts from "/"); a prefix that does not exist is kept; any other
// lstat error fails, as SQLite fails the open.
func sqliteUnixFullPath(name string) (string, error) {
	if !strings.HasPrefix(name, "/") {
		return "", fmt.Errorf("path %q is not absolute", name)
	}
	var out []string
	links := 0
	var walk func(p string) error
	walk = func(p string) error {
		if strings.HasPrefix(p, "/") {
			out = out[:0]
		}
		for _, c := range strings.Split(p, "/") {
			switch c {
			case "", ".":
				continue
			case "..":
				if len(out) > 0 {
					out = out[:len(out)-1]
				}
				continue
			}
			out = append(out, c)
			cur := "/" + strings.Join(out, "/")
			info, err := os.Lstat(cur)
			if errors.Is(err, fs.ErrNotExist) {
				continue
			}
			if err != nil {
				return err
			}
			if info.Mode()&fs.ModeSymlink == 0 {
				continue
			}
			// SQLite tests the count before incrementing it.
			if links > maxSymlinks {
				return fmt.Errorf("more than %d symlinks", maxSymlinks)
			}
			links++
			target, err := os.Readlink(cur)
			if err != nil {
				return err
			}
			out = out[:len(out)-1]
			if err := walk(target); err != nil {
				return err
			}
		}
		return nil
	}
	if err := walk(name); err != nil {
		return "", err
	}
	return "/" + strings.Join(out, "/"), nil
}

// CheckMainFile returns an error unless db's main database is the file
// diskPath names ("" for none), as SQLite reports it. Store openers call it on
// their first connection before EnableWAL or migrations, so a Resolve that
// disagrees with SQLite fails the open instead of leaving an unhardened file
// in use. Opening the connection (including URI pragmas) can already create
// or modify files. This compares names, not file identity, and does not detect
// replacement at the same pathname or make concurrent path changes safe.
func CheckMainFile(ctx context.Context, db *sql.DB, diskPath string) error {
	// The table-valued form loads the schema and can be shadowed by a user table.
	rows, err := db.QueryContext(ctx, "PRAGMA database_list")
	if err != nil {
		return fmt.Errorf("sqlitedsn: read main database file: %w", err)
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var seq int
		var name, file string
		if err := rows.Scan(&seq, &name, &file); err != nil {
			return fmt.Errorf("sqlitedsn: read main database file: %w", err)
		}
		if name == "main" {
			if file != diskPath {
				return fmt.Errorf("sqlitedsn: SQLite opened %q, not the hardened file %q", file, diskPath)
			}
			return nil
		}
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("sqlitedsn: read main database file: %w", err)
	}
	return fmt.Errorf("sqlitedsn: read main database file: %w", sql.ErrNoRows)
}

// withBusyTimeout renders u with a busy_timeout pragma unless its query
// already carries one; WithBusyTimeout documents the rule. A query Go cannot
// parse is an error: URL.Query would drop the unreadable pairs, and past Go's
// parameter limit every pair, losing a mode such as memory or ro (#886). An
// empty query is not parsed, since Go counts it as one parameter.
func withBusyTimeout(u *url.URL, timeout time.Duration) (string, error) {
	q := url.Values{}
	if u.RawQuery != "" {
		var err error
		if q, err = url.ParseQuery(u.RawQuery); err != nil {
			return "", fmt.Errorf("sqlitedsn: URI %q has a query Go cannot read: %w", u.String(), err)
		}
	}
	for _, p := range q["_pragma"] {
		if strings.HasPrefix(strings.ToLower(strings.TrimSpace(p)), "busy_timeout") {
			return u.String(), nil
		}
	}
	q.Add("_pragma", fmt.Sprintf("busy_timeout(%d)", timeout.Milliseconds()))
	u.RawQuery = q.Encode()
	return u.String(), nil
}
