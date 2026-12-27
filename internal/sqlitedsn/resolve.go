package sqlitedsn

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"strings"
)

// maxSymlinks is SQLite's SQLITE_MAX_SYMLINK. Its pre-increment check allows
// 201 followed links and rejects the next one.
const maxSymlinks = 200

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

// MainFile returns the filesystem path SQLite opened for db's main database
// ("" for an in-memory or temporary database) via PRAGMA database_list.
func MainFile(ctx context.Context, db *sql.DB) (string, error) {
	// The table-valued form loads the schema and can be shadowed by a user table.
	rows, err := db.QueryContext(ctx, "PRAGMA database_list")
	if err != nil {
		return "", fmt.Errorf("sqlitedsn: read main database file: %w", err)
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var seq int
		var name, file string
		if err := rows.Scan(&seq, &name, &file); err != nil {
			return "", fmt.Errorf("sqlitedsn: read main database file: %w", err)
		}
		if name == "main" {
			return file, nil
		}
	}
	if err := rows.Err(); err != nil {
		return "", fmt.Errorf("sqlitedsn: read main database file: %w", err)
	}
	return "", fmt.Errorf("sqlitedsn: read main database file: %w", sql.ErrNoRows)
}

// CheckMainFile returns an error unless db's main database is the file
// diskPath names ("" for none), as SQLite reports it. Store openers call it on
// their first connection before EnableWAL or migrations, so a ResolveTarget
// that disagrees with SQLite fails the open instead of leaving an unhardened
// file in use. Opening the connection (including URI pragmas) can already
// create or modify files. This compares names, not file identity, and does not detect
// replacement at the same pathname or make concurrent path changes safe.
func CheckMainFile(ctx context.Context, db *sql.DB, diskPath string) error {
	file, err := MainFile(ctx, db)
	if err != nil {
		return err
	}
	if file != diskPath {
		return fmt.Errorf("sqlitedsn: SQLite opened %q, not the hardened file %q", file, diskPath)
	}
	return nil
}
