//go:build windows

package sqlitedsn

import (
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
	"unicode/utf8"
)

// TestResolveTargetWindowsUTF8 is §12's "Windows UTF-8" row at the resolver
// (#891, spec §5.4, r2 P1-3): invalid UTF-8 is refused in the decoded
// filename and in the full path, which can inherit it from the working
// directory. Go writes an unpaired surrogate as WTF-8 while SQLite's
// MultiByteToWideChar replaces invalid sequences, so the two would name
// different files. Nothing is created. Mutation: check only the name (the
// working-directory case resolves).
func TestResolveTargetWindowsUTF8(t *testing.T) {
	t.Setenv("GODEBUG", "urlmaxqueryparams=0")
	all := []Options{{}, ragOptions, snapshotOptions}
	t.Run("filename", func(t *testing.T) {
		sub := filepath.Join(physicalDir(t, inEmptyWorkDir(t)), "sub")
		for _, input := range []string{
			"file:" + escapedPath(sub) + "/%ED%A0%80.db",
			filepath.Join(sub, "\xed\xa0\x80.db"),
		} {
			for _, opts := range all {
				checkRefused(t, input, opts, "not valid UTF-8")
			}
		}
	})
	t.Run("working directory", func(t *testing.T) {
		dir := filepath.Join(t.TempDir(), "wd\xed\xa0\x80")
		if err := os.Mkdir(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		t.Chdir(dir)
		// The precondition: the working directory's name holds an unpaired
		// surrogate, which Go reads back as invalid UTF-8.
		if full, err := syscall.FullPath("x.db"); err != nil || utf8.ValidString(full) {
			t.Fatalf("syscall.FullPath(%q) = %q, %v; want a full path that is not valid UTF-8", "x.db", full, err)
		}
		for _, input := range []string{"x.db", "file:x.db"} {
			for _, opts := range all {
				checkRefused(t, input, opts, "not valid UTF-8")
			}
		}
		if entries, err := os.ReadDir(dir); err != nil || len(entries) != 0 {
			t.Errorf("the working directory holds %v, %v after the refusals; want it empty", entries, err)
		}
	})
}

// TestResolveTargetWindowsFullPath is §12's "Windows full path" row at the
// resolver (#891, spec §5.4; the opener half runs through rag and memory). A
// full path ending in a separator names a directory and is refused, checked
// on GetFullPathNameW's result rather than the input's spelling, and a plain
// path whose rendered spelling Windows reads as another name is refused.
// file:/C:/…/x.db and plain x.db/ reach the seeded x.db; SQLite reports
// exactly Disk as its main file, and the rendered DSN resolves to the same
// Target. The first loop confirms natively the GetFullPathNameW results that
// the spec derives from source and TestWindowsDisk models. Mutation: Clean the
// URI's full path (the "/..%20" case then opens x.db).
func TestResolveTargetWindowsFullPath(t *testing.T) {
	t.Setenv("GODEBUG", "urlmaxqueryparams=0")
	dir := t.TempDir()
	t.Chdir(dir)
	seedMarker(t, filepath.Join(dir, "x.db"), "x")
	disk := filepath.Join(physicalDir(t, dir), "x.db")
	slash := filepath.ToSlash(disk)
	for in, want := range map[string]string{
		slash + " /":   disk + ` \`, // a trailing space is kept before a separator
		slash + "/.. ": disk + `\`,  // Wine: "c:/test/.. " gives "c:\test\"
		slash + "/":    disk + `\`,
		"x.db /":       disk + ` \`, // filepath.Abs then cleans it to "x.db "
		slash + " ":    disk,        // trimmed at the end of a path
		slash:          disk,        // the accepted spelling is a fixed point
	} {
		if got, err := syscall.FullPath(in); err != nil || got != want {
			t.Errorf("syscall.FullPath(%q) = %q, %v; want %q (spec §5.4)", in, got, err, want)
		}
	}

	uri := "file:" + escapedPath(disk)
	all := []Options{{}, ragOptions, snapshotOptions}
	for _, tc := range []struct{ input, reason string }{
		{uri + "%20/", "ends in a separator"},
		{uri + "/..%20", "ends in a separator"},
		{uri + "/", "ends in a separator"},
		{"x.db /", "SQLite would read the rendered path"},
	} {
		for _, opts := range all {
			checkRefused(t, tc.input, opts, tc.reason)
		}
	}
	if entries, err := os.ReadDir(dir); err != nil || len(entries) != 1 || entries[0].Name() != "x.db" {
		t.Errorf("after the refusals the directory holds %v, %v; want only x.db", entries, err)
	}

	for _, input := range []string{uri, "x.db/"} {
		for _, opts := range all {
			got := resolveOK(t, input, opts)
			if got.Disk != disk {
				t.Errorf("ResolveTarget(%q, %+v).Disk = %q, want %q", input, opts, got.Disk, disk)
			}
			if m := readMarker(t, got.DSN); m != "x" {
				t.Errorf("ResolveTarget(%q, %+v) DSN %q opens marker %q, want %q", input, opts, got.DSN, m, "x")
			}
			if f := openedFile(t, got.DSN); f != disk {
				t.Errorf("SQLite reports main file %q for %q, want exactly %q", f, got.DSN, disk)
			}
			if again := resolveOK(t, got.DSN, opts); again != got {
				t.Errorf("resolving %q again = %+v, want %+v", got.DSN, again, got)
			}
		}
	}
}

// TestFileURLOnWindows runs in the windows-sqlite CI job. UNC and device
// paths are refused, in either form, with the UNC reason, and a foreign host
// with the host reason; nothing is created. A localhost URI with an escaped
// space and a relative URI each create their database where the test
// expects it: the marker written through the DSN reads back through an
// escaped mode=ro URI the test spells.
//
// Each device row states the name windowsDisk hands Windows (filepath.Abs
// for a plain path, GetFullPathNameW for a URI filename) and first requires
// that Windows computes it to a full path that starts with two separators and
// does not end in one. windowsDisk's earlier refusals (reasonFullPath,
// reasonDirectory) then cannot fire, and windowsURIPath, which needs a drive
// letter, refuses it with reasonUNC. A runner whose Windows computes one
// differently fails on the precondition, naming it, instead of the row
// accepting another reason.
func TestFileURLOnWindows(t *testing.T) {
	t.Setenv("GODEBUG", "urlmaxqueryparams=0")
	opts := readWrite(time.Second)
	dir := t.TempDir()
	t.Chdir(dir)
	for _, tc := range []struct {
		input  string
		plain  bool   // windowsDisk resolves native with filepath.Abs, else GetFullPathNameW
		native string // the name windowsDisk hands Windows
	}{
		{`\\server\share\x.db`, true, `\\server\share\x.db`},
		{`\\?\` + filepath.Join(dir, "x.db"), true, `\\?\` + filepath.Join(dir, "x.db")},
		{`\\.\pipe\x`, true, `\\.\pipe\x`},
		{"file:%5C%5Cserver%5Cshare%5Cx.db", false, `\\server\share\x.db`},
		// sqliteWindowsName drops a "/" only before a drive letter, so the
		// leading "/" stays: three separators, which Windows reads as UNC.
		{"file:/%5C%5C%3F%5CUNC%5Cserver%5Cshare%5Cx.db", false, `/\\?\UNC\server\share\x.db`},
		{"file:////server/share/x.db", false, "//server/share/x.db"},
		// GetFullPathNameW turns NUL into the device path \\.\NUL.
		{"file:NUL", false, "NUL"},
	} {
		full, err := filepath.Abs(tc.native)
		if !tc.plain {
			full, err = syscall.FullPath(tc.native)
		}
		if err != nil || !strings.HasPrefix(strings.ReplaceAll(full, "/", `\`), `\\`) || strings.HasSuffix(full, `\`) || strings.HasSuffix(full, "/") {
			t.Errorf("precondition for %q: Windows computes %q to %q, %v; want a full path starting with two separators and not ending in one", tc.input, tc.native, full, err)
			continue
		}
		checkReason(t, tc.input, opts, "UNC", reasonUNC)
	}
	checkReason(t, "file://server/share/x.db", opts, "names host", reasonHost)
	if entries, err := os.ReadDir(dir); err != nil || len(entries) != 0 {
		t.Fatalf("after the refusals the directory holds %v, %v; want it empty", entries, err)
	}

	path := filepath.Join(dir, "local host.db")
	got := resolveOK(t, "file://localhost"+escapedPath(path), opts)
	writeMarker(t, got.DSN, "localhost")
	if m := readMarker(t, fileDSNFor(path, "mode=ro")); m != "localhost" {
		t.Errorf("the DSN %q wrote marker %q into %q, want %q", got.DSN, m, path, "localhost")
	}
	u, err := FileURL(path)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(u.String(), "file:///") {
		t.Errorf("FileURL(%q) = %q, want file:///<drive>:/...", path, u)
	}

	// A relative URI resolves against the working directory, as SQLite will,
	// and the DSN opens that directory's file.
	rel := resolveOK(t, "file:relative.db", opts)
	writeMarker(t, rel.DSN, "relative")
	if m := readMarker(t, fileDSNFor(filepath.Join(dir, "relative.db"), "mode=ro")); m != "relative" {
		t.Errorf("the DSN %q wrote marker %q into relative.db, want %q", rel.DSN, m, "relative")
	}
}

// TestResolveTargetLiteralWindows (#891 Part B): a Literal path follows a
// Lexical plain path's Windows rules under every policy. Disk is filepath.Abs's
// result (GetFullPathNameW trims "x.db " to x.db, the file today's readers
// open), and the rendered-path, UTF-8 and UNC refusals stand, changing
// nothing in an empty working directory. A folder name with a space and a
// file name with '%' render escaped. Mutation: read the input as a URI or
// skip windowsDisk.
func TestResolveTargetLiteralWindows(t *testing.T) {
	t.Setenv("GODEBUG", "urlmaxqueryparams=0")
	dir := t.TempDir()
	t.Chdir(dir)
	cwd := physicalDir(t, dir)
	drive := filepath.Join(dir, "x.db")
	abs, err := filepath.Abs(drive)
	if err != nil {
		t.Fatal(err)
	}
	all := []Options{
		{Form: Literal, Policy: Snapshot},
		{Form: Literal, Policy: LiveReadOnly},
		{Form: Literal, Policy: LiveReadOnly, Busy: time.Second},
		{Form: Literal, Policy: ReadWrite},
	}
	for _, opts := range all {
		for input, want := range map[string]string{drive: abs, "x.db ": filepath.Join(cwd, "x.db")} {
			if got := resolveOK(t, input, opts); got.Disk != want {
				t.Errorf("ResolveTarget(%q, %+v).Disk = %q, want %q", input, opts, got.Disk, want)
			}
		}
	}
	t.Run("refusals", func(t *testing.T) {
		inEmptyWorkDir(t)
		for _, opts := range all {
			checkReason(t, "x.db /", opts, "SQLite would read the rendered path", reasonRendered)
			checkReason(t, "\xff.db", opts, "not valid UTF-8", reasonUTF8)
			checkReason(t, `\\server\share\x.db`, opts, "UNC", reasonUNC)
		}
	})

	mkdirAll(t, filepath.Join(dir, "audit files"))
	disk := filepath.Join(cwd, "audit files", "100%.db")
	// The temp prefix is escaped as the package escapes any path; the suffix
	// under test is spelled out.
	want := Target{DSN: "file://" + escapedPath(cwd) + "/audit%20files/100%25.db?mode=ro&immutable=1&cache=private", Disk: disk}
	if got := resolveOK(t, disk, Options{Form: Literal, Policy: Snapshot}); got != want {
		t.Errorf("ResolveTarget(%q, Literal Snapshot) = %+v, want %+v", disk, got, want)
	}
}
