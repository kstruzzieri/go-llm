//go:build unix

package sqlitedsn

import (
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

// TestResolveTargetPlainAbsolute: an absolute plain path is never anchored at
// the working directory (#891, spec §5.3, §12 "Plain, absolute", r2 P1-1).
// From a cwd that is not "/", the decoy sits where filepath.Join(cwd, input)
// lands. Mutation: filepath.Join(wd, input) for an absolute input (or the
// kernel cwd prepended) opens the decoy.
func TestResolveTargetPlainAbsolute(t *testing.T) {
	t.Setenv("GODEBUG", "urlmaxqueryparams=0")
	root := physicalDir(t, t.TempDir())
	input := filepath.Join(root, "data", "rag.db")
	cwd := t.TempDir()
	t.Chdir(cwd)
	mkdirAll(t, filepath.Dir(input))
	mkdirAll(t, filepath.Dir(filepath.Join(cwd, input)))
	seedMarker(t, input, "absolute")
	seedMarker(t, filepath.Join(cwd, input), "under the cwd")
	cases := []struct {
		input string
		opts  Options
	}{
		{input, Options{}},
		{input, ragOptions},
		{root + "/data//./missing/../rag.db", Options{}},
		{input, Options{Form: Preserving}},
		{input, snapshotOptions},
		{root + "/data//./missing/../rag.db", snapshotOptions},
		{"file:" + escapedPath(input), Options{}},
	}
	for _, tc := range cases {
		got := resolveOK(t, tc.input, tc.opts)
		if got.Disk != input {
			t.Errorf("ResolveTarget(%q, %+v).Disk = %q, want %q", tc.input, tc.opts, got.Disk, input)
		}
		if m := readMarker(t, got.DSN); m != "absolute" {
			t.Errorf("ResolveTarget(%q, %+v) DSN %q opens marker %q, want %q", tc.input, tc.opts, got.DSN, m, "absolute")
		}
	}
}

// TestResolveTargetDotDotAfterSymlink (#891, spec §5.3, §5.4, D1, D9): a URI
// filename or a Preserving path is not cleaned, so its "link/.." follows the
// symlink first, as SQLite's walk does; a Lexical path is cleaned, as
// filepath.Abs has always done. "link/.." is written out literally. Mutations:
// clean a URI or Preserving path (opens the cwd's decoy); walk a Lexical path
// uncleaned (opens the link target's sibling).
func TestResolveTargetDotDotAfterSymlink(t *testing.T) {
	t.Setenv("GODEBUG", "urlmaxqueryparams=0")
	r := physicalDir(t, t.TempDir())
	cwd := filepath.Join(r, "work")
	mkdirAll(t, cwd)
	mkdirAll(t, filepath.Join(r, "deep", "sub"))
	symlinkOrSkip(t, filepath.Join(r, "deep", "sub"), filepath.Join(cwd, "link"))
	seedMarker(t, filepath.Join(r, "deep", "x.db"), "walked")
	seedMarker(t, filepath.Join(cwd, "x.db"), "cleaned")
	t.Chdir(cwd)
	for _, tc := range []struct {
		input string
		opts  Options
		want  string
	}{
		{"file:link/../x.db", Options{}, "walked"},
		{"file:" + escapedPath(cwd) + "/link/../x.db", ragOptions, "walked"},
		{"link/../x.db", Options{Form: Preserving}, "walked"},
		{cwd + "/link/../x.db", snapshotOptions, "walked"},
		{"link/../x.db", Options{}, "cleaned"},
		{cwd + "/link/../x.db", ragOptions, "cleaned"},
	} {
		got := resolveOK(t, tc.input, tc.opts)
		if m := readMarker(t, got.DSN); m != tc.want {
			t.Errorf("ResolveTarget(%q, %+v) = %+v opens marker %q, want %q", tc.input, tc.opts, got, m, tc.want)
		}
		if f := openedFile(t, got.DSN); f != got.Disk {
			t.Errorf("SQLite opened %q for DSN %q, want Disk %q", f, got.DSN, got.Disk)
		}
	}
}

// TestResolveTargetRootDirectory (#891, D16, §12 "Root directory"): a Unix
// file target whose walked Disk is "/" is refused under ReadWrite with the
// root reason, and resolves to Disk "/" under Snapshot, whose opener gives its
// own directory reason. Mutations: no root refusal; the refusal under
// Snapshot too; the check on the input instead of Disk ("/.." passes).
func TestResolveTargetRootDirectory(t *testing.T) {
	t.Setenv("GODEBUG", "urlmaxqueryparams=0")
	inEmptyWorkDir(t)
	for _, input := range []string{"/", "/..", "//", "file:///", "file://localhost/", "file:/", "file:/.."} {
		for _, opts := range []Options{{}, ragOptions, {Form: Preserving}} {
			checkRefused(t, input, opts, "root directory")
		}
		want := Target{DSN: "file:///?mode=ro&immutable=1&cache=private", Disk: "/"}
		if got := resolveOK(t, input, snapshotOptions); got != want {
			t.Errorf("ResolveTarget(%q, Snapshot) = %+v, want %+v", input, got, want)
		}
	}
}

// TestResolveTargetPreservingMemoryName (#891, spec §5.2, §12 "Plain,
// Preserving :memory:", r2 P1-2): under Preserving, ":memory:" is an ordinary
// file of that name; under Lexical it is a Sentinel.
func TestResolveTargetPreservingMemoryName(t *testing.T) {
	t.Setenv("GODEBUG", "urlmaxqueryparams=0")
	dir := t.TempDir()
	t.Chdir(dir)
	seedMarker(t, filepath.Join(dir, ":memory:"), "a file named :memory:")
	want := filepath.Join(physicalDir(t, dir), ":memory:")
	for _, opts := range []Options{snapshotOptions, {Form: Preserving}} {
		got := resolveOK(t, ":memory:", opts)
		if got.Disk != want {
			t.Errorf("ResolveTarget(:memory:, %+v).Disk = %q, want %q", opts, got.Disk, want)
		}
		if m := readMarker(t, got.DSN); m != "a file named :memory:" {
			t.Errorf("ResolveTarget(:memory:, %+v) DSN %q opens marker %q", opts, got.DSN, m)
		}
	}
	if got := resolveOK(t, ":memory:", Options{}); got != (Target{DSN: ":memory:"}) {
		t.Errorf("ResolveTarget(:memory:, Lexical) = %+v, want the Sentinel", got)
	}
}

// TestResolveTargetPlainNamesKeepURIMetacharacters (#891, spec §5.2 step 2,
// §5.5, Review Focus 2 and 4): a plain path is never a URI, so '?', '#', '%'
// and spaces are filename bytes the rendering escapes, and an upper-case
// FILE: is part of a filename (detection is case-sensitive). Each decoy sits
// where a wrong reading lands: "we" for an unescaped '?', "a+b.db" for a
// space escaped as '+', "x.db" for FILE: read as a URI.
func TestResolveTargetPlainNamesKeepURIMetacharacters(t *testing.T) {
	t.Setenv("GODEBUG", "urlmaxqueryparams=0")
	dir := t.TempDir()
	t.Chdir(dir)
	cases := []struct{ name, decoy string }{
		{"we?ird#na%me.db", "we"},
		{"a b.db", "a+b.db"},
		{"FILE:x.db", "x.db"},
	}
	for _, tc := range cases {
		seedMarker(t, filepath.Join(dir, tc.name), tc.name)
		seedMarker(t, filepath.Join(dir, tc.decoy), "decoy "+tc.decoy)
	}
	for _, tc := range cases {
		want := filepath.Join(physicalDir(t, dir), tc.name)
		for _, opts := range []Options{{}, ragOptions, {Form: Preserving}, snapshotOptions} {
			got := resolveOK(t, tc.name, opts)
			if got.Disk != want {
				t.Errorf("ResolveTarget(%q, %+v).Disk = %q, want %q", tc.name, opts, got.Disk, want)
			}
			if m := readMarker(t, got.DSN); m != tc.name {
				t.Errorf("ResolveTarget(%q, %+v) DSN %q opens marker %q, want %q", tc.name, opts, got.DSN, m, tc.name)
			}
			if again := resolveOK(t, got.DSN, opts); again != got {
				t.Errorf("resolving %q again = %+v, want %+v", got.DSN, again, got)
			}
		}
	}
}

// TestResolveTargetPlainNUL (#891, spec §5.4, g P1-3): a NUL anywhere in a
// plain path is refused before it is anchored or cleaned. Mutation: check
// after cleaning (filepath.Clean erases the "foo\x00bar/.." component, so
// Lexical resolves x.db); no explicit check (Preserving then fails inside
// lstat with another reason, and Lexical resolves).
func TestResolveTargetPlainNUL(t *testing.T) {
	inEmptyWorkDir(t)
	for _, input := range []string{"foo\x00bar/../x.db", "/abs/foo\x00bar/../x.db"} {
		for _, opts := range []Options{{}, ragOptions, {Form: Preserving}, snapshotOptions} {
			checkRefused(t, input, opts, "has a NUL")
		}
	}
}

// TestResolveTargetRemovedCwd (#891, spec §5.3, §12 "URI, no file", g P3-2):
// when the kernel cannot read the working directory, only rows that need it
// are refused: a relative URI file, a relative Preserving path, and a
// relative Lexical path whose $PWD does not qualify. No-file URIs, Sentinels
// and absolute inputs still resolve, and so does a relative Lexical path whose
// $PWD qualifies (D12 compares $PWD with "." by os.SameFile, which needs no
// path). Mutations: read the kernel cwd for every input; read it before
// checking $PWD in lexicalWorkingDir; fall back as os.Getwd does.
func TestResolveTargetRemovedCwd(t *testing.T) {
	t.Setenv("GODEBUG", "urlmaxqueryparams=0")
	elsewhere := physicalDir(t, t.TempDir())
	abs := filepath.Join(elsewhere, "abs.db")
	seedMarker(t, abs, "abs")
	dir := t.TempDir()
	t.Chdir(dir)
	if err := os.Remove(dir); err != nil {
		t.Fatal(err)
	}
	if wd, err := unix.Getwd(); err == nil {
		t.Skipf("the kernel still reports the removed working directory as %q (macOS keeps its name); these rows need one that refuses it, such as Linux", wd)
	}
	// t.Chdir set PWD to the removed directory: a stale $PWD that does not qualify.
	for _, input := range []string{"file:/?mode=memory", "file:nested/named?mode=memory", "file:%6Eamed?mode=memory", "file::memory:"} {
		if got := resolveOK(t, input, ragOptions); got.Disk != "" {
			t.Errorf("ResolveTarget(%q) = %+v, want no Disk", input, got)
		}
	}
	for _, input := range []string{"", ":memory:"} {
		if got := resolveOK(t, input, Options{}); got != (Target{DSN: input}) {
			t.Errorf("ResolveTarget(%q) = %+v, want the Sentinel", input, got)
		}
	}
	for _, tc := range []struct {
		input string
		opts  Options
	}{{abs, Options{}}, {abs, Options{Form: Preserving}}, {abs, snapshotOptions}, {"file:" + escapedPath(abs), ragOptions}} {
		got := resolveOK(t, tc.input, tc.opts)
		if got.Disk != abs || readMarker(t, got.DSN) != "abs" {
			t.Errorf("ResolveTarget(%q, %+v) = %+v, want Disk %q and its marker", tc.input, tc.opts, got, abs)
		}
	}
	for _, tc := range []struct {
		input string
		opts  Options
	}{{"file:x.db", Options{}}, {"x.db", Options{Form: Preserving}}, {"x.db", snapshotOptions}, {"x.db", Options{}}, {"x.db", ragOptions}} {
		checkRefused(t, tc.input, tc.opts, "working directory")
	}

	// A clean $PWD that is a symlink to /proc/self/cwd (Linux) names the
	// removed directory, so it qualifies; Lexical "../abs.db" then cleans to
	// the alias's parent, which holds the marker: only the $PWD anchor reaches it.
	t.Run("Lexical with a qualifying PWD", func(t *testing.T) {
		pwd := filepath.Join(elsewhere, "cwd-alias")
		symlinkOrSkip(t, "/proc/self/cwd", pwd)
		a, errA := os.Stat(pwd)
		b, errB := os.Stat(".")
		if errA != nil || errB != nil || !os.SameFile(a, b) {
			t.Skipf("%s does not name the removed working directory here (%v, %v)", pwd, errA, errB)
		}
		t.Setenv("PWD", pwd)
		for _, opts := range []Options{{}, ragOptions} {
			got := resolveOK(t, "../abs.db", opts)
			if got.Disk != abs || readMarker(t, got.DSN) != "abs" {
				t.Errorf("ResolveTarget(../abs.db, %+v) = %+v; want Disk %q and its marker", opts, got, abs)
			}
		}
		// $PWD is for Lexical paths only (D1, D9).
		checkRefused(t, "../abs.db", Options{Form: Preserving}, "working directory")
		checkRefused(t, "file:../abs.db", Options{}, "working directory")
	})
}

// TestResolveTargetLexicalUsesCleanPWDOnly is D12 and A8's resolver half
// (#891, spec §5.3): a relative Lexical path is anchored at $PWD only when it
// is absolute, clean and names ".", else at the kernel working directory;
// relative URIs and Preserving paths always use the kernel's (D1, D9).
func TestResolveTargetLexicalUsesCleanPWDOnly(t *testing.T) {
	t.Setenv("GODEBUG", "urlmaxqueryparams=0")
	// The spec's example: kernel cwd A, B/link -> A/sub,
	// PWD=B/link/../missing/.., input missing/rag.db, with A/missing present
	// so that Go's os.Getwd accepts that $PWD and lexical cleaning lands on
	// B/missing/rag.db. Mutations: use os.Getwd; drop the clean check.
	t.Run("an unclean PWD is never used", func(t *testing.T) {
		r := physicalDir(t, t.TempDir())
		for _, d := range []string{"A/sub", "A/missing", "B/missing"} {
			mkdirAll(t, filepath.Join(r, d))
		}
		symlinkOrSkip(t, filepath.Join(r, "A", "sub"), filepath.Join(r, "B", "link"))
		want := filepath.Join(r, "A", "missing", "rag.db")
		seedMarker(t, want, "kernel")
		seedMarker(t, filepath.Join(r, "B", "missing", "rag.db"), "decoy")
		t.Chdir(filepath.Join(r, "A"))
		pwd := r + "/B/link/../missing/.." // literal: filepath.Join would clean it
		t.Setenv("PWD", pwd)
		if wd, err := os.Getwd(); err != nil || wd != pwd {
			t.Fatalf("fixture: os.Getwd() = %q, %v; want it to accept PWD %q", wd, err, pwd)
		}
		for _, opts := range []Options{{}, ragOptions} {
			got := resolveOK(t, "missing/rag.db", opts)
			if got.Disk != want || readMarker(t, got.DSN) != "kernel" {
				t.Errorf("ResolveTarget(missing/rag.db, %+v) = %+v; want Disk %q and its marker", opts, got, want)
			}
		}
	})

	// A clean symlink alias of the cwd: Lexical cleans "../x.db" against it
	// (B/x.db); the kernel cwd walks to A/x.db. Every other $PWD falls back to
	// the kernel. Mutations: Lexical ignores $PWD; drop the absolute, clean or
	// os.SameFile check; anchor URI or Preserving paths with Lexical's rule.
	t.Run("a clean alias is used for Lexical only", func(t *testing.T) {
		r := physicalDir(t, t.TempDir())
		mkdirAll(t, filepath.Join(r, "A", "work"))
		mkdirAll(t, filepath.Join(r, "B", "other"))
		symlinkOrSkip(t, filepath.Join(r, "A", "work"), filepath.Join(r, "B", "alias"))
		seedMarker(t, filepath.Join(r, "A", "x.db"), "kernel")
		seedMarker(t, filepath.Join(r, "B", "x.db"), "pwd")
		t.Chdir(filepath.Join(r, "A", "work"))
		alias := r + "/B/alias"
		cases := []struct {
			pwd, input string
			opts       Options
			want       string
		}{
			{alias, "../x.db", Options{}, "pwd"},
			{alias, "../x.db", ragOptions, "pwd"},
			{alias, "../x.db", Options{Form: Preserving}, "kernel"},
			{alias, "../x.db", snapshotOptions, "kernel"},
			{alias, "file:../x.db", Options{}, "kernel"},
			{alias, "file:../x.db", snapshotOptions, "kernel"},
			{alias + "/", "../x.db", Options{}, "kernel"},
			{r + "/B/./alias", "../x.db", Options{}, "kernel"},
			{r + "/B/../B/alias", "../x.db", Options{}, "kernel"},
			{r + "//B/alias", "../x.db", Options{}, "kernel"},
			{r + "/B/other", "../x.db", Options{}, "kernel"},
			{".", "../x.db", Options{}, "kernel"},
			{"", "../x.db", Options{}, "kernel"},
		}
		for _, tc := range cases {
			t.Setenv("PWD", tc.pwd)
			got := resolveOK(t, tc.input, tc.opts)
			if m := readMarker(t, got.DSN); m != tc.want {
				t.Errorf("PWD=%q: ResolveTarget(%q, %+v) = %+v opens marker %q, want %q", tc.pwd, tc.input, tc.opts, got, m, tc.want)
			}
		}
	})

	// A non-symlink alias of the cwd (a macOS firmlink here, a bind mount on
	// Linux): the walk cannot tell the two spellings apart, so SQLite itself
	// is the oracle for relative URI and Preserving inputs, which it resolves
	// against the kernel cwd. Lexical keeps the clean $PWD spelling (D12).
	// Mutation: anchor URI or Preserving paths at $PWD without cleaning.
	t.Run("a mount alias is used for Lexical only", func(t *testing.T) {
		r := physicalDir(t, t.TempDir())
		alias := "/System/Volumes/Data" + r
		a, errA := os.Stat(r)
		b, errB := os.Stat(alias)
		if errA != nil || errB != nil || !os.SameFile(a, b) {
			t.Skipf("no firmlink alias of %s here (%v, %v); Linux needs a bind mount (A2)", r, errA, errB)
		}
		seedMarker(t, filepath.Join(r, "x.db"), "x")
		t.Chdir(r)
		t.Setenv("PWD", alias)
		kernel := openedFile(t, "file:x.db?mode=ro") // SQLite's own resolution
		if kernel != filepath.Join(r, "x.db") {
			t.Fatalf("fixture: SQLite resolves file:x.db to %q, want the kernel spelling under %q", kernel, r)
		}
		for _, tc := range []struct {
			input string
			opts  Options
			want  string
		}{
			{"x.db", Options{Form: Preserving}, kernel},
			{"x.db", snapshotOptions, kernel},
			{"file:x.db", Options{}, kernel},
			{"file:x.db", snapshotOptions, kernel},
			{"x.db", Options{}, alias + "/x.db"},
			{"x.db", ragOptions, alias + "/x.db"},
		} {
			got := resolveOK(t, tc.input, tc.opts)
			if got.Disk != tc.want {
				t.Errorf("ResolveTarget(%q, %+v).Disk = %q, want %q", tc.input, tc.opts, got.Disk, tc.want)
			}
			if f := openedFile(t, got.DSN); f != got.Disk {
				t.Errorf("SQLite opened %q for DSN %q, want Disk %q", f, got.DSN, got.Disk)
			}
			if m := readMarker(t, got.DSN); m != "x" {
				t.Errorf("DSN %q opens marker %q, want %q", got.DSN, m, "x")
			}
		}
	})
}

// TestResolveTargetLiteral (#891 Part B): under the Literal form every input
// is a plain file name, anchored and cleaned as a Lexical plain path: "file:"
// and ":memory:" are file names, "" and a NUL are refused, and '?', '#', '%',
// '&', '=' and spaces are filename bytes the rendering escapes. Each policy
// appends its own fields; the root directory is refused only under ReadWrite,
// and a missing file resolves under every policy (a Literal input carries no
// mode=ro or mode=rw, so nothing is stat'ed). A second resolution of Disk
// gives the same Target. The refusals run in an empty working directory,
// which must stay empty. Mutations: read "file:" as a URI or ":memory:" as a
// Sentinel; anchor as Preserving (link/../x.db walks to sub/x.db); reorder
// LiveReadOnly's fields.
func TestResolveTargetLiteral(t *testing.T) {
	t.Setenv("GODEBUG", "urlmaxqueryparams=0")
	dir := t.TempDir()
	t.Chdir(dir)
	p := physicalDir(t, dir)
	mkdirAll(t, filepath.Join(p, "sub", "deeper"))
	symlinkOrSkip(t, filepath.Join(p, "sub", "deeper"), filepath.Join(p, "link"))
	odd := p + "/a space%?#&mode=rw.db"
	files := []struct{ input, disk string }{
		{"x.db", p + "/x.db"},
		{"file:x.db", p + "/file:x.db"},
		{":memory:", p + "/:memory:"},
		{odd, odd},
		{"link/../x.db", p + "/x.db"},
		{p + "/none.db", p + "/none.db"},
		{"/", "/"},
	}
	pols := []struct {
		opts  Options
		query string
	}{
		{Options{Form: Literal, Policy: Snapshot}, "mode=ro&immutable=1&cache=private"},
		{Options{Form: Literal, Policy: LiveReadOnly}, "mode=ro&_pragma=query_only%281%29"},
		{Options{Form: Literal, Policy: LiveReadOnly, Busy: time.Second}, "_pragma=busy_timeout%281000%29&mode=ro&_pragma=query_only%281%29"},
		{Options{Form: Literal, Policy: ReadWrite}, ""},
	}
	for _, pol := range pols {
		for _, f := range files {
			if f.disk == "/" && pol.opts.Policy == ReadWrite {
				continue // refused below
			}
			want := Target{DSN: "file://" + escapedPath(f.disk), Disk: f.disk}
			if pol.query != "" {
				want.DSN += "?" + pol.query
			}
			got := resolveOK(t, f.input, pol.opts)
			if got != want {
				t.Errorf("ResolveTarget(%q, %+v) = %+v, want %+v", f.input, pol.opts, got, want)
			}
			if again := resolveOK(t, got.Disk, pol.opts); again != got {
				t.Errorf("resolving Disk %q again = %+v, want %+v", got.Disk, again, got)
			}
		}
	}
	t.Run("refusals", func(t *testing.T) {
		inEmptyWorkDir(t)
		for _, pol := range pols {
			checkReason(t, "", pol.opts, "empty database path", reasonEmpty)
			checkReason(t, "a\x00b", pol.opts, "path has a NUL", reasonNUL)
		}
		checkReason(t, "/", Options{Form: Literal, Policy: ReadWrite}, "root directory", reasonRoot)
	})
}

// TestResolveTargetLiteralStalePWD (#891 Part B, D12): a Literal path uses
// Lexical's anchor, so a clean absolute $PWD that names another directory is
// not used: x.db is anchored at the kernel working directory. Mutation: anchor
// at $PWD without the os.SameFile check.
func TestResolveTargetLiteralStalePWD(t *testing.T) {
	t.Setenv("GODEBUG", "urlmaxqueryparams=0")
	cwd := t.TempDir()
	t.Chdir(cwd)
	t.Setenv("PWD", physicalDir(t, t.TempDir()))
	got := resolveOK(t, "x.db", Options{Form: Literal, Policy: LiveReadOnly})
	if want := physicalDir(t, cwd) + "/x.db"; got.Disk != want {
		t.Errorf("ResolveTarget(x.db, Literal LiveReadOnly).Disk = %q with a stale PWD, want %q", got.Disk, want)
	}
}

// TestResolveTargetLiveReadOnlySettings (#891 Part B): every connection a
// LiveReadOnly DSN opens, a replacement included, is query_only with the
// requested busy_timeout, reads the seeded marker and refuses a write. The
// marker is read through the same connection before the write, so the write
// fails for the settings, not for a missing table. Mutations: drop
// query_only(1) (query_only reads 0); drop the busy_timeout field (it reads 0).
func TestResolveTargetLiveReadOnlySettings(t *testing.T) {
	t.Setenv("GODEBUG", "urlmaxqueryparams=0")
	dir := t.TempDir()
	t.Chdir(dir)
	seedMarker(t, filepath.Join(physicalDir(t, dir), "x.db"), "seed")
	ctx := context.Background()
	for _, tc := range []struct {
		busy time.Duration
		want int
	}{{0, 0}, {time.Second, 1000}} {
		got := resolveOK(t, "x.db", Options{Form: Literal, Policy: LiveReadOnly, Busy: tc.busy})
		db, err := sql.Open("sqlite", got.DSN)
		if err != nil {
			t.Fatal(err)
		}
		db.SetMaxIdleConns(0)
		// With no idle connections kept, each Conn is a new connection.
		for i := range 2 {
			conn, err := db.Conn(ctx)
			if err != nil {
				t.Fatalf("connection %d through %q: %v", i, got.DSN, err)
			}
			var marker string
			if err := conn.QueryRowContext(ctx, "SELECT v FROM marker").Scan(&marker); err != nil || marker != "seed" {
				t.Errorf("connection %d through %q: marker = %q, %v; want %q", i, got.DSN, marker, err, "seed")
			}
			var queryOnly, busy int
			if err := conn.QueryRowContext(ctx, "PRAGMA query_only").Scan(&queryOnly); err != nil || queryOnly != 1 {
				t.Errorf("connection %d through %q: query_only = %d, %v; want 1", i, got.DSN, queryOnly, err)
			}
			if err := conn.QueryRowContext(ctx, "PRAGMA busy_timeout").Scan(&busy); err != nil || busy != tc.want {
				t.Errorf("connection %d through %q: busy_timeout = %d, %v; want %d", i, got.DSN, busy, err, tc.want)
			}
			if _, err := conn.ExecContext(ctx, "INSERT INTO marker VALUES ('written')"); err == nil {
				t.Errorf("connection %d through %q: an INSERT succeeded; want it refused", i, got.DSN)
			}
			_ = conn.Close()
		}
		_ = db.Close()
	}
}
