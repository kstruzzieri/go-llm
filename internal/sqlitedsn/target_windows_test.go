//go:build windows

package sqlitedsn

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"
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
