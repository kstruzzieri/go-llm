package main

import (
	"bytes"
	"errors"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/kstruzzieri/go-llm/internal/sqlitetest"
)

// TestBindMountA2 is A2 through the judge cache and the -report guard (#891,
// D1, D9, D13, D14, spec §9.1, §12), in a Linux mount namespace where the
// working directory <root>/a/work is entered by its real path while $PWD
// names its bind-mount alias <root>/b/work, so "../" reaches <root>/a for the
// kernel and <root>/b for $PWD. EnterBindMountAlias first checks that the
// anchors differ, and the two-marker cases first read the markers back
// apart. Separate fixtures:
//   - two markers: file:../x.db and the plain ../x.db both open the kernel
//     side (D1, D9), through the run's guarded resolution and -calibrate's
//     open; the $PWD side keeps its bytes;
//   - mode=rw with only the kernel-side file: accepted, and the $PWD side
//     stays absent;
//   - llm-bench -judge-cache file:new.db -report new.db, new.db absent: the
//     cache resolves at the kernel's spelling of the directory and the
//     report at $PWD's, and the guard still refuses the run as one file
//     (#907's future-file comparison), before anything is created.
//
// Each run row runs in a process of its own inside the namespace, so D13's
// stop fails only that row and every other row still reports. Elsewhere it
// skips with the reason (InMountNamespace; bindmount_other_test.go off
// Linux). Named mutations: anchor relative URIs and Preserving paths at
// os.Getwd ($PWD), as #648's openers did (the two-marker rows open the alias
// side; mode=rw is refused as missing, the run row by D13's stop); compare a
// future file by its spelling only (the run is not refused).
func TestBindMountA2(t *testing.T) {
	t.Setenv("GODEBUG", "urlmaxqueryparams=0")
	if !sqlitetest.InMountNamespace(t) {
		return
	}
	for _, o := range judgeCacheOpeners() {
		t.Run(o.name, func(t *testing.T) {
			for _, in := range []string{"file:../x.db", "../x.db"} {
				t.Run(in, func(t *testing.T) {
					if !o.isolate(t) {
						return
					}
					real, aliasWD := sqlitetest.EnterBindMountAlias(t)
					kernel, alias := filepath.Join(filepath.Dir(real), "x.db"), filepath.Join(filepath.Dir(aliasWD), "x.db")
					seedMarkerDB(t, kernel, "kernel")
					seedMarkerDB(t, alias, "alias")
					if k, a := benchMarkerAt(t, kernel), benchMarkerAt(t, alias); k != "kernel" || a != "alias" {
						t.Fatalf("fixture: the two sides read %q and %q; want kernel and alias", k, a)
					}
					before := fileBytes(t, alias)
					c, err := o.open(t, in)
					if err != nil {
						t.Fatalf("%s(%q): %v", o.name, in, err)
					}
					assertJudgeCacheOpened(t, o, c, kernel, "kernel")
					if !bytes.Equal(fileBytes(t, alias), before) {
						t.Errorf("the $PWD side %s changed", alias)
					}
					if got := benchDirNames(t, filepath.Dir(alias)); !slices.Equal(got, []string{"work", "x.db"}) {
						t.Errorf("%s holds %q, want only work and x.db", filepath.Dir(alias), got)
					}
				})
			}
			t.Run("mode=rw kernel side only", func(t *testing.T) {
				if !o.isolate(t) {
					return
				}
				real, aliasWD := sqlitetest.EnterBindMountAlias(t)
				kernel, alias := filepath.Join(filepath.Dir(real), "only.db"), filepath.Join(filepath.Dir(aliasWD), "only.db")
				seedMarkerDB(t, kernel, "kernel")
				input := "file:../only.db?mode=rw"
				c, err := o.open(t, input)
				if err != nil {
					t.Fatalf("%s(%q) with only the kernel-side file: %v; want it opened", o.name, input, err)
				}
				assertJudgeCacheOpened(t, o, c, kernel, "kernel")
				if _, err := os.Lstat(alias); !errors.Is(err, fs.ErrNotExist) {
					t.Errorf("the $PWD side %s: %v; want it absent", alias, err)
				}
			})
		})
	}
	t.Run("report guard while the cache is absent", func(t *testing.T) {
		real, aliasWD := sqlitetest.EnterBindMountAlias(t)
		trace := filepath.Join(t.TempDir(), "invalid-trace.json")
		if err := os.WriteFile(trace, []byte("invalid trace; the guard runs first"), 0o600); err != nil {
			t.Fatal(err)
		}
		cmd := exec.Command(os.Args[0], "-traces", trace, "-models", "m", "-judge-cache", "file:new.db", "-report", "new.db")
		cmd.Dir = real
		cmd.Env = append(os.Environ(), "LLM_BENCH_TEST_MAIN=1", "PWD="+aliasWD)
		out, err := cmd.CombinedOutput()
		var exit *exec.ExitError
		if !errors.As(err, &exit) || exit.ExitCode() != 1 || !strings.Contains(string(out), "-report resolves to the same file as -judge-cache") {
			t.Fatalf("-judge-cache file:new.db -report new.db from the real path under the alias's $PWD was not refused as one file: %v\n%s", err, out)
		}
		if strings.Contains(string(out), "load traces") {
			t.Errorf("the run reached the traces before the guard:\n%s", out)
		}
		if got := benchDirNames(t, real); len(got) != 0 {
			t.Errorf("%s holds %q after the refusal, want it empty", real, got)
		}
	})
}
