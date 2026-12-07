package main

import (
	"bytes"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/kstruzzieri/go-llm/internal/sqlitedsn"
)

// judgeCacheCannotCheck is the reason the run gives when -report is set and
// -judge-cache does not resolve (D13).
const judgeCacheCannotCheck = "cannot check that -report will not overwrite -judge-cache"

func TestMainRejectsReportJudgeCacheURIAlias(t *testing.T) {
	t.Setenv("GODEBUG", "urlmaxqueryparams=0")
	for _, fixture := range []string{"existing", "future", "future-ro", "future-rw", "relative", "fragment", "hardlink", "symlink-dotdot"} {
		t.Run(fixture, func(t *testing.T) {
			if fixture == "symlink-dotdot" && runtime.GOOS == "windows" {
				t.Skip("SQLite resolves Windows paths lexically")
			}
			dir := t.TempDir()
			report := filepath.Join(dir, "judge %#.db")
			cache := report
			if fixture == "symlink-dotdot" {
				_, report, cache = makeSymlinkDotDotPath(t, "judge.db")
			}
			var before []byte
			if !strings.HasPrefix(fixture, "future") {
				c, err := openJudgeCache(report)
				if err != nil {
					t.Fatal(err)
				}
				if err := c.Close(); err != nil {
					t.Fatal(err)
				}
				before, err = os.ReadFile(report)
				if err != nil {
					t.Fatal(err)
				}
			}
			if fixture == "hardlink" {
				cache = filepath.Join(dir, "cache-link.db")
				if err := os.Link(report, cache); err != nil {
					t.Skipf("hardlinks unsupported: %v", err)
				}
			}
			// FileURL calls filepath.Abs, which would clean link/.. away and
			// name a distinct cache, so symlink-dotdot spells its URI by hand.
			u := &url.URL{Scheme: "file", Path: cache}
			if fixture != "symlink-dotdot" {
				var err error
				if u, err = sqlitedsn.FileURL(cache); err != nil {
					t.Fatal(err)
				}
			}
			if fixture == "relative" {
				u.Path, u.Opaque = "", url.PathEscape(filepath.Base(cache))
			}
			if fixture == "fragment" {
				u.Fragment = "ignored"
			}
			if strings.HasPrefix(fixture, "future-") {
				u.RawQuery = "mode=" + strings.TrimPrefix(fixture, "future-")
			}
			trace := filepath.Join(dir, "invalid-trace.json")
			if err := os.WriteFile(trace, []byte("invalid trace; guard must run first"), 0o600); err != nil {
				t.Fatal(err)
			}
			cmd := exec.Command(os.Args[0], "-traces", trace, "-models", "m", "-judge-cache", u.String(), "-report", report)
			cmd.Dir = dir
			cmd.Env = append(os.Environ(), "LLM_BENCH_TEST_MAIN=1")
			out, err := cmd.CombinedOutput()
			if fixture == "future-ro" || fixture == "future-rw" {
				// A missing mode=ro/rw target does not resolve (D13): the
				// run cannot check it, so it stops.
				if err == nil || !strings.Contains(string(out), judgeCacheCannotCheck) || !strings.Contains(string(out), "-judge-cache ''") {
					t.Fatalf("report run with an unresolvable cache did not stop with the cannot-check reason: %v\n%s", err, out)
				}
			} else if err == nil || !strings.Contains(string(out), "-judge-cache") || !strings.Contains(string(out), "same file") && !strings.Contains(string(out), "must differ") {
				t.Fatalf("report/cache alias was not refused before loading traces: %v\n%s", err, out)
			}
			if strings.HasPrefix(fixture, "future") {
				if _, err := os.Stat(report); !os.IsNotExist(err) {
					t.Fatalf("alias rejection created a database: %v", err)
				}
			} else {
				after, err := os.ReadFile(report)
				if err != nil || !bytes.Equal(before, after) {
					t.Fatalf("alias rejection modified the database: %v", err)
				}
			}
		})
	}
}

// TestMainStopsReportRunWithMissingJudgeCacheReadModes: a missing mode=ro or
// mode=rw cache does not resolve, so even beside a distinct -report the run
// cannot check what the cache would open, and stops before loading traces
// (D13). Nothing is created.
func TestMainStopsReportRunWithMissingJudgeCacheReadModes(t *testing.T) {
	t.Setenv("GODEBUG", "urlmaxqueryparams=0")
	for _, mode := range []string{"ro", "rw"} {
		t.Run(mode, func(t *testing.T) {
			dir := t.TempDir()
			cache := filepath.Join(dir, "missing", "cache.db")
			u, err := sqlitedsn.FileURL(cache)
			if err != nil {
				t.Fatal(err)
			}
			u.RawQuery = "mode=" + mode
			trace := filepath.Join(dir, "invalid-trace.json")
			if err := os.WriteFile(trace, []byte("invalid trace"), 0o600); err != nil {
				t.Fatal(err)
			}
			cmd := exec.Command(os.Args[0], "-traces", trace, "-models", "m", "-judge-cache", u.String(), "-report", filepath.Join(dir, "report.json"))
			cmd.Env = append(os.Environ(), "LLM_BENCH_TEST_MAIN=1")
			out, err := cmd.CombinedOutput()
			if err == nil || !strings.Contains(string(out), judgeCacheCannotCheck) || !strings.Contains(string(out), "-judge-cache ''") || strings.Contains(string(out), "load traces:") {
				t.Fatalf("report run with a missing mode=%s cache should stop before trace loading: %v\n%s", mode, err, out)
			}
			entries, err := os.ReadDir(dir)
			if err != nil || len(entries) != 1 || entries[0].Name() != "invalid-trace.json" {
				t.Fatalf("stopped run changed the directory: %v, err=%v", entries, err)
			}
		})
	}
}
