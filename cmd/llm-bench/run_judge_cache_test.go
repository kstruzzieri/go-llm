//go:build unix

package main

import (
	"bytes"
	"database/sql"
	"go/ast"
	"go/parser"
	"go/token"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/kstruzzieri/go-llm/internal/sqlitedsn"
)

// unresolvableJudgeCaches are -judge-cache inputs the resolver refuses, each
// carrying canaries in its user info or query, with the reason the D13 stop
// must give: a literal tab (a Go URL parse error, which quotes the whole
// input), two busy_timeout setters (spec §7), and a user.
var unresolvableJudgeCaches = []struct {
	name, reason string
	edit         func(u *url.URL)
}{
	{"tab", "the URI does not parse as a URL", func(u *url.URL) { u.RawQuery = "token=QUERY_CANARY&x=a\tb" }},
	{"two setters", "more than one _pragma sets busy_timeout", func(u *url.URL) {
		u.RawQuery = "token=QUERY_CANARY&_pragma=busy_timeout(1)&_pragma=busy_timeout(2)"
	}},
	{"user", "the URI names a user", func(u *url.URL) {
		u.User, u.Host, u.RawQuery = url.UserPassword("user", "PASS_CANARY"), "localhost", "token=QUERY_CANARY"
	}},
}

// benchRun is one llm-bench run against local candidate and judge servers.
type benchRun struct {
	out       string // stdout and stderr
	err       error  // the exit error
	candidate int32  // requests the candidate server saw
	judge     int32  // requests the judge server saw
	verdicts  int32  // the judge's /api/chat requests among them
}

// runBench runs the llm-bench binary in dir with the smoke trace, the given
// scorer, and local candidate and judge servers, so a run the guard lets
// through completes and writes its report.
func runBench(t *testing.T, dir, scorer string, args ...string) benchRun {
	t.Helper()
	trace, err := filepath.Abs("testdata/smoke/minimal.json")
	if err != nil {
		t.Fatal(err)
	}
	var r benchRun
	var candidate, judge, verdicts atomic.Int32
	cand := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		candidate.Add(1)
		if req.URL.Path != "/api/chat" {
			http.NotFound(w, req)
			return
		}
		_, _ = w.Write([]byte(`{"model":"fake","done":true,"message":{"role":"assistant","content":"smoke-ok"}}`))
	}))
	defer cand.Close()
	jdg := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		judge.Add(1)
		switch req.URL.Path {
		case "/api/tags":
			_, _ = w.Write([]byte(`{"models":[{"name":"judge"}]}`))
		case "/api/chat":
			verdicts.Add(1)
			_, _ = w.Write([]byte(`{"model":"judge","done":true,"message":{"role":"assistant","content":"{\"answer_quality\":1.0,\"justification\":\"ok\"}"}}`))
		default:
			http.NotFound(w, req)
		}
	}))
	defer jdg.Close()
	cmd := exec.Command(os.Args[0], append([]string{"-traces", trace, "-models", "fake", "-scorer", scorer,
		"-ollama-url", cand.URL, "-judge-ollama-url", jdg.URL, "-judge-model", "judge"}, args...)...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "LLM_BENCH_TEST_MAIN=1")
	out, err := cmd.CombinedOutput()
	r.out, r.err = string(out), err
	r.candidate, r.judge, r.verdicts = candidate.Load(), judge.Load(), verdicts.Load()
	return r
}

// seedUnresolvableJudgeCache writes a judge cache named file in a fresh
// directory and returns the directory, the cache's bytes, and a -judge-cache
// URI naming it, changed by edit.
func seedUnresolvableJudgeCache(t *testing.T, file string, edit func(*url.URL)) (dir string, before []byte, uri string) {
	t.Helper()
	dir = t.TempDir()
	path := filepath.Join(dir, file)
	seedJudgeCacheV1(t, path)
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	u, err := sqlitedsn.FileURL(path)
	if err != nil {
		t.Fatal(err)
	}
	edit(u) // String keeps RawQuery verbatim, so a literal tab survives
	return dir, before, u.String()
}

// assertOnlyFile checks that dir holds exactly file, with the given bytes.
func assertOnlyFile(t *testing.T, dir, file string, want []byte) {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 || entries[0].Name() != file {
		t.Fatalf("directory holds %v, want only %q", entries, file)
	}
	got, err := os.ReadFile(filepath.Join(dir, file))
	if err != nil || !bytes.Equal(got, want) {
		t.Fatalf("cache file changed (read err %v)", err)
	}
}

// TestRunGuardStopsReportRunWhenJudgeCacheDoesNotResolve is spec §12's run
// guard cases (1) and (2) (D13): -report names the cache file, and
// -judge-cache names it through a URI the resolver refuses. The guard cannot
// check what the cache would open, so the run stops before any candidate or
// judge request, gives the resolver's reason, prints no part of the input's
// user info or query, and the cache keeps its bytes. The report " " is a
// report (the writers' own test is reportPath != ""), so the cache named " "
// is protected too. Mutations: skip the stop (the report overwrites the
// cache); test the report with strings.TrimSpace (the " " rows overwrite it);
// print the resolver's error (the canaries appear); drop the reason.
func TestRunGuardStopsReportRunWhenJudgeCacheDoesNotResolve(t *testing.T) {
	t.Setenv("GODEBUG", "urlmaxqueryparams=0")
	for _, file := range []string{"judge.db", " "} {
		for _, tc := range unresolvableJudgeCaches {
			for _, scorer := range []string{"exact-match", "llm-judge"} {
				t.Run(strings.ReplaceAll(file, " ", "space")+"/"+tc.name+"/"+scorer, func(t *testing.T) {
					dir, before, uri := seedUnresolvableJudgeCache(t, file, tc.edit)
					r := runBench(t, dir, scorer, "-judge-cache", uri, "-report", file)
					if r.err == nil || !strings.Contains(r.out, judgeCacheCannotCheck) || !strings.Contains(r.out, "-judge-cache ''") {
						t.Errorf("run with an uncheckable -judge-cache and -report %q did not stop with the cannot-check message: %v\n%s", file, r.err, r.out)
					}
					if !strings.Contains(r.out, tc.reason) {
						t.Errorf("stop does not give the reason %q:\n%s", tc.reason, r.out)
					}
					if strings.Contains(r.out, "CANARY") {
						t.Errorf("stop printed part of the input's user info or query:\n%s", r.out)
					}
					if r.candidate != 0 || r.judge != 0 {
						t.Fatalf("candidate saw %d and judge %d request(s) before the stop", r.candidate, r.judge)
					}
					assertOnlyFile(t, dir, file, before)
				})
			}
		}
	}
}

// TestRunWithoutReportDisablesUnresolvableJudgeCache is the guard row's case
// (4): with no -report there is nothing to protect, so a -judge-cache that
// does not resolve only disables the cache, with a redacted warning, and the
// run completes; under llm-judge the judge is asked for verdicts. Mutation:
// stop whenever the cache does not resolve.
func TestRunWithoutReportDisablesUnresolvableJudgeCache(t *testing.T) {
	t.Setenv("GODEBUG", "urlmaxqueryparams=0")
	for _, tc := range unresolvableJudgeCaches {
		for _, scorer := range []string{"exact-match", "llm-judge"} {
			t.Run(tc.name+"/"+scorer, func(t *testing.T) {
				dir, before, uri := seedUnresolvableJudgeCache(t, "judge.db", tc.edit)
				r := runBench(t, dir, scorer, "-judge-cache", uri)
				if r.err != nil || !strings.Contains(r.out, "llm-bench: judge cache disabled (") || strings.Contains(r.out, judgeCacheCannotCheck) {
					t.Fatalf("run without -report should complete with the cache disabled: %v\n%s", r.err, r.out)
				}
				if strings.Contains(r.out, "CANARY") {
					t.Errorf("run printed part of the input's user info or query:\n%s", r.out)
				}
				if r.candidate == 0 || scorer == "llm-judge" && r.verdicts == 0 {
					t.Fatalf("run completed with %d candidate request(s) and %d judge verdict(s)", r.candidate, r.verdicts)
				}
				assertOnlyFile(t, dir, "judge.db", before)
			})
		}
	}
}

// seedMarkerDB writes a database at path holding one marker row. It opens an
// escaped absolute file: URI: modernc cuts a plain DSN at its first '?'.
func seedMarkerDB(t *testing.T, path, marker string) {
	t.Helper()
	db, err := sql.Open("sqlite", judgeCacheFileURI(t, path))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	if _, err := db.Exec("CREATE TABLE marker (v TEXT NOT NULL); INSERT INTO marker VALUES (?)", marker); err != nil {
		t.Fatal(err)
	}
}

// TestSeedHelpersStayInsideAQuestionMarkDir: the seed helpers keep a '?' in
// the temp path part of the name. Each seeded file reads back on its own
// through an escaped read-only URI the test spells, and the sibling a plain
// DSN would be cut to ("bench") stays absent. Mutation: seed through the bare
// path (both markers land in "bench").
func TestSeedHelpersStayInsideAQuestionMarkDir(t *testing.T) {
	t.Setenv("GODEBUG", "urlmaxqueryparams=0") // an inherited limit is not under test
	root := t.TempDir()
	dir := filepath.Join(root, "bench?case")
	if err := os.Mkdir(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	a, b, v1 := filepath.Join(dir, "A.db"), filepath.Join(dir, "B.db"), filepath.Join(dir, "v1.db")
	seedMarkerDB(t, a, "A")
	seedMarkerDB(t, b, "B")
	seedJudgeCacheV1(t, v1)
	for _, tc := range []struct{ path, query, want string }{
		{a, "SELECT v FROM marker", "A"},
		{b, "SELECT v FROM marker", "B"},
		{v1, "SELECT cache_key FROM judge_cache", "v1key"},
	} {
		db, err := sql.Open("sqlite", (&url.URL{Scheme: "file", Path: tc.path, RawQuery: "mode=ro"}).String())
		if err != nil {
			t.Fatal(err)
		}
		got := judgeCacheQuery(t, db, tc.query)
		if err := db.Close(); err != nil {
			t.Fatal(err)
		}
		if got != tc.want {
			t.Errorf("%s reads %q, want %q", filepath.Base(tc.path), got, tc.want)
		}
	}
	if entries, err := os.ReadDir(root); err != nil || len(entries) != 1 || entries[0].Name() != "bench?case" {
		t.Fatalf("temp root holds %v (err %v), want only the seeded directory", entries, err)
	}
}

// TestRunJudgeCacheOpensTheTargetTheGuardChecked is the guard row's case (3)
// (D14), through the production handoff: -judge-cache is a symlink to A.db
// and -report is B.db, so the guard approves. The seam between the guard and
// the open retargets the symlink onto the report file; the cache must still
// open A.db, the file the guard checked. Mutation: open resolves the raw
// input again, e.g. openJudgeCache(r.raw) (reads B.db's marker).
func TestRunJudgeCacheOpensTheTargetTheGuardChecked(t *testing.T) {
	t.Setenv("GODEBUG", "urlmaxqueryparams=0")
	dir := t.TempDir()
	a, b := filepath.Join(dir, "A.db"), filepath.Join(dir, "B.db")
	seedMarkerDB(t, a, "A")
	seedMarkerDB(t, b, "B")
	link := filepath.Join(dir, "cache.db")
	if err := os.Symlink(a, link); err != nil {
		t.Fatal(err)
	}
	r := resolveRunJudgeCache(b, link)
	if err := os.Remove(link); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(b, link); err != nil {
		t.Fatal(err)
	}
	c, err := r.open()
	if err != nil {
		t.Fatal(err)
	}
	cleanupJudgeCache(t, c)
	if got := judgeCacheQuery(t, c.db, "SELECT v FROM marker"); got != "A" {
		t.Fatalf("cache opened the database marked %q, want A, the file the guard checked", got)
	}
}

// TestMainResolvesRunJudgeCacheOnce pins the run's one resolution (D14) in
// main.go, every function in the file included: one resolveRunJudgeCache
// (the run), one openJudgeCache (-calibrate's unguarded open), no use of the
// target-level helpers, and no sqlitedsn.ResolveTarget, so the run cannot
// open its cache from the raw input. Each name's references are counted,
// called or taken as a value (again := sqlitedsn.ResolveTarget), qualified
// ("pkg.Name") or not. Mutations: a second openJudgeCache call in main; a
// sqlitedsn.ResolveTarget call, or a local alias of it, in
// refuseReportCacheAlias.
func TestMainResolvesRunJudgeCacheOnce(t *testing.T) {
	f, err := parser.ParseFile(token.NewFileSet(), "main.go", nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]int{}
	// A selector on an identifier counts once, as "pkg.Name"; of any other
	// selector only the operand is read, so a field is no reference.
	var visit func(ast.Node) bool
	visit = func(n ast.Node) bool {
		switch e := n.(type) {
		case *ast.SelectorExpr:
			if pkg, ok := e.X.(*ast.Ident); ok {
				got[pkg.Name+"."+e.Sel.Name]++
			} else {
				ast.Inspect(e.X, visit)
			}
			return false
		case *ast.Ident:
			got[e.Name]++
		}
		return true
	}
	ast.Inspect(f, visit)
	want := map[string]int{"resolveRunJudgeCache": 1, "openJudgeCache": 1, "resolveJudgeCacheTarget": 0, "openJudgeCacheTarget": 0, "sqlitedsn.ResolveTarget": 0}
	for _, name := range slices.Sorted(maps.Keys(want)) {
		if got[name] != want[name] {
			t.Errorf("main.go references %s %d time(s), want %d", name, got[name], want[name])
		}
	}
}
