//go:build unix

package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// TestMainRefusesFutureCacheReportUnderPWDAlias reproduces #907 end to end:
// started from a directory whose PWD spelling goes through a symlink, a run
// whose -report names the judge cache it is about to create must be refused
// before the cache exists. The trace is invalid, so a run the guard approves
// fails at "load traces" instead.
func TestMainRefusesFutureCacheReportUnderPWDAlias(t *testing.T) {
	for _, cacheArg := range []string{"file:new.db", "new.db"} {
		t.Run(cacheArg, func(t *testing.T) {
			root, err := filepath.EvalSymlinks(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			real := filepath.Join(root, "work")
			if err := os.Mkdir(real, 0o755); err != nil {
				t.Fatal(err)
			}
			alias := filepath.Join(root, "alias")
			if err := os.Symlink(real, alias); err != nil {
				t.Skipf("symlink unsupported here: %v", err)
			}
			trace := filepath.Join(real, "invalid-trace.json")
			if err := os.WriteFile(trace, []byte("invalid trace; guard must run first"), 0o600); err != nil {
				t.Fatal(err)
			}
			cmd := exec.Command(os.Args[0], "-traces", trace, "-models", "m",
				"-judge-cache", cacheArg, "-report", "new.db")
			cmd.Dir = real
			// PWD last: the last duplicate wins, and an explicit Env stops
			// os/exec from adding PWD=Dir.
			cmd.Env = append(os.Environ(), "LLM_BENCH_TEST_MAIN=1", "PWD="+alias)
			out, err := cmd.CombinedOutput()
			if err == nil || !strings.Contains(string(out), "-judge-cache") ||
				!strings.Contains(string(out), "must differ") && !strings.Contains(string(out), "same file") {
				t.Fatalf("future cache/report alias under a PWD alias was not refused: %v\n%s", err, out)
			}
			if _, err := os.Stat(filepath.Join(real, "new.db")); !os.IsNotExist(err) {
				t.Fatalf("guard must fire before the cache is created: stat err = %v", err)
			}
		})
	}
}
