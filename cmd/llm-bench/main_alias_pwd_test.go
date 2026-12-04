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

// TestMainRefusesReportOverWhitespaceNamedInput pins #907's second half: the
// guard decides "is this an input" and "is a report requested" with the
// consumers' own tests. A trace glob match named " " is a file the run reads,
// and a -report of " " is a file every report writer writes (they test
// reportPath == ""), so the pair must be refused and the input left intact.
func TestMainRefusesReportOverWhitespaceNamedInput(t *testing.T) {
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	input := filepath.Join(dir, " ")
	const inputBytes = "invalid trace; guard must run first"
	if err := os.WriteFile(input, []byte(inputBytes), 0o600); err != nil {
		t.Fatal(err)
	}
	labels := filepath.Join(dir, "labels.jsonl")
	if err := os.WriteFile(labels, []byte("x\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name     string
		args     []string
		wantFlag string
	}{
		{"run trace", []string{"-traces", " ", "-models", "m", "-judge-cache", "", "-report", " "}, "-traces"},
		{"run trace via ./", []string{"-traces", " ", "-models", "m", "-judge-cache", "", "-report", "./ "}, "-traces"},
		{"manual-report artifacts", []string{"-manual-report", "-labels", labels, "-artifacts", " ", "-report", " "}, "-artifacts"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cmd := exec.Command(os.Args[0], tc.args...)
			cmd.Dir = dir
			cmd.Env = append(os.Environ(), "LLM_BENCH_TEST_MAIN=1")
			out, err := cmd.CombinedOutput()
			if err == nil || !strings.Contains(string(out), tc.wantFlag) ||
				!strings.Contains(string(out), "must differ") && !strings.Contains(string(out), "same file") {
				t.Fatalf("report over a whitespace-named input was not refused: %v\n%s", err, out)
			}
			got, err := os.ReadFile(input)
			if err != nil || string(got) != inputBytes {
				t.Fatalf("input file changed: %q, %v", got, err)
			}
		})
	}
}

// TestMainWhitespaceJudgeCacheIsNotGuarded pins the one exception: a
// whitespace -judge-cache disables the cache (its own rule), so it names no
// file and is never compared with -report.
func TestMainWhitespaceJudgeCacheIsNotGuarded(t *testing.T) {
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	trace := filepath.Join(dir, "invalid-trace.json")
	if err := os.WriteFile(trace, []byte("invalid trace; guard must run first"), 0o600); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(os.Args[0], "-traces", trace, "-models", "m", "-judge-cache", " ", "-report", " ")
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "LLM_BENCH_TEST_MAIN=1")
	out, err := cmd.CombinedOutput()
	if err == nil || !strings.Contains(string(out), "load traces") || strings.Contains(string(out), "-judge-cache") {
		t.Fatalf("whitespace -judge-cache should disable the cache unguarded and reach the trace load: %v\n%s", err, out)
	}
}

// TestMainWhitespaceDiscriminatorManifestOutIsNotGuarded pins the matching rule
// for -discriminator-manifest-out: a whitespace-only value disables manifest
// writing (manifestOut == ""), so it must not be added to -report's collision
// list and refuse -report " ".
func TestMainWhitespaceDiscriminatorManifestOutIsNotGuarded(t *testing.T) {
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	mkInvalid := func(name string) string {
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, []byte("invalid jsonl\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		return path
	}
	labels := mkInvalid("labels.jsonl")
	arts := mkInvalid("artifacts.jsonl")
	corpus := mkInvalid("corpus.jsonl")
	cmd := exec.Command(os.Args[0],
		"-discrimination-report",
		"-labels", labels,
		"-artifacts", arts,
		"-corpus-manifest", corpus,
		"-discriminator-manifest-out", " ",
		"-report", " ")
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "LLM_BENCH_TEST_MAIN=1")
	out, err := cmd.CombinedOutput()
	if err == nil || !strings.Contains(string(out), "discrimination: -top-models is required") ||
		strings.Contains(string(out), "-discriminator-manifest-out") {
		t.Fatalf("whitespace -discriminator-manifest-out should disable the manifest unguarded and reach runDiscriminationReport: %v\n%s", err, out)
	}
	if _, err := os.Stat(filepath.Join(dir, " ")); !os.IsNotExist(err) {
		t.Fatalf("invalid inputs should fail before -report is written: stat err = %v", err)
	}
}
