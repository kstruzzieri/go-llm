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
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/kstruzzieri/go-llm/internal/sqlitedsn"
)

// unresolvableJudgeCacheQueries are -judge-cache queries the resolver
// refuses: a literal tab (a Go URL parse error) and two busy_timeout setters
// (spec §7).
var unresolvableJudgeCacheQueries = map[string]string{
	"tab":         "x=a\tb",
	"two setters": "_pragma=busy_timeout(1)&_pragma=busy_timeout(2)",
}

// runBenchAgainstSmokeServer runs the llm-bench binary in dir with the smoke
// trace, the exact-match scorer and a local candidate server, so a run the
// guard lets through completes and writes its report. It returns the output,
// how many requests reached the server, and the exit error.
func runBenchAgainstSmokeServer(t *testing.T, dir string, args ...string) (string, int32, error) {
	t.Helper()
	trace, err := filepath.Abs("testdata/smoke/minimal.json")
	if err != nil {
		t.Fatal(err)
	}
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		if r.URL.Path != "/api/chat" {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write([]byte(`{"model":"fake","done":true,"message":{"role":"assistant","content":"smoke-ok"}}`))
	}))
	defer srv.Close()
	cmd := exec.Command(os.Args[0], append([]string{"-traces", trace, "-models", "fake",
		"-scorer", "exact-match", "-ollama-url", srv.URL}, args...)...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "LLM_BENCH_TEST_MAIN=1")
	out, err := cmd.CombinedOutput()
	return string(out), hits.Load(), err
}

// seedUnresolvableJudgeCache writes a judge cache named file in a fresh
// directory and returns the directory, the cache's bytes, and a -judge-cache
// URI naming it with query appended.
func seedUnresolvableJudgeCache(t *testing.T, file, query string) (dir string, before []byte, uri string) {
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
	u.RawQuery = query // kept verbatim: String does not escape RawQuery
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
// check what the cache would open, so the run stops before any model or
// judge call and the cache keeps its bytes. The report " " is a report (the
// writers' own test is reportPath != ""), so the cache named " " is protected
// too. Mutations: skip the stop and leave the refused input unguarded (the
// report overwrites the cache); test the report with strings.TrimSpace (the
// " " rows overwrite it).
func TestRunGuardStopsReportRunWhenJudgeCacheDoesNotResolve(t *testing.T) {
	t.Setenv("GODEBUG", "urlmaxqueryparams=0")
	for _, file := range []string{"judge.db", " "} {
		for name, query := range unresolvableJudgeCacheQueries {
			t.Run(strings.ReplaceAll(file, " ", "space")+"/"+name, func(t *testing.T) {
				dir, before, uri := seedUnresolvableJudgeCache(t, file, query)
				out, hits, err := runBenchAgainstSmokeServer(t, dir, "-judge-cache", uri, "-report", file)
				if err == nil || !strings.Contains(out, judgeCacheCannotCheck) || !strings.Contains(out, "-judge-cache ''") {
					t.Fatalf("run with an uncheckable -judge-cache and -report %q did not stop with the cannot-check reason: %v\n%s", file, err, out)
				}
				if hits != 0 {
					t.Fatalf("server saw %d request(s) before the stop", hits)
				}
				assertOnlyFile(t, dir, file, before)
			})
		}
	}
}

// TestRunWithoutReportDisablesUnresolvableJudgeCache is the guard row's case
// (4): with no -report there is nothing to protect, so a -judge-cache that
// does not resolve only disables the cache, as before, and the run
// completes. Mutation: stop whenever the cache does not resolve.
func TestRunWithoutReportDisablesUnresolvableJudgeCache(t *testing.T) {
	t.Setenv("GODEBUG", "urlmaxqueryparams=0")
	for name, query := range unresolvableJudgeCacheQueries {
		t.Run(name, func(t *testing.T) {
			dir, before, uri := seedUnresolvableJudgeCache(t, "judge.db", query)
			out, hits, err := runBenchAgainstSmokeServer(t, dir, "-judge-cache", uri)
			if err != nil || !strings.Contains(out, "llm-bench: judge cache disabled (") || strings.Contains(out, judgeCacheCannotCheck) {
				t.Fatalf("run without -report should complete with the cache disabled: %v\n%s", err, out)
			}
			if hits == 0 {
				t.Fatal("run completed without calling the candidate")
			}
			assertOnlyFile(t, dir, "judge.db", before)
		})
	}
}

// seedMarkerDB writes a database at path holding one marker row.
func seedMarkerDB(t *testing.T, path, marker string) {
	t.Helper()
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	if _, err := db.Exec("CREATE TABLE marker (v TEXT NOT NULL); INSERT INTO marker VALUES (?)", marker); err != nil {
		t.Fatal(err)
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
// main.go's direct calls: one resolveRunJudgeCache (the run), one
// openJudgeCache (-calibrate's unguarded open), and no direct use of the
// target-level helpers, so the run cannot open its cache from the raw input.
// Mutation: a second openJudgeCache call in main.
func TestMainResolvesRunJudgeCacheOnce(t *testing.T) {
	f, err := parser.ParseFile(token.NewFileSet(), "main.go", nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]int{}
	ast.Inspect(f, func(n ast.Node) bool {
		if call, ok := n.(*ast.CallExpr); ok {
			if id, ok := call.Fun.(*ast.Ident); ok {
				got[id.Name]++
			}
		}
		return true
	})
	want := map[string]int{"resolveRunJudgeCache": 1, "openJudgeCache": 1, "resolveJudgeCacheTarget": 0, "openJudgeCacheTarget": 0}
	for _, name := range slices.Sorted(maps.Keys(want)) {
		if got[name] != want[name] {
			t.Errorf("main.go calls %s %d time(s), want %d", name, got[name], want[name])
		}
	}
}
