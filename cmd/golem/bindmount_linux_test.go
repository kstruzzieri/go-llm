package main

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/kstruzzieri/go-llm/internal/sqlitetest"
)

// TestBindMountA2 is A2 through Golem's openers (#891, D1, D9, D12, D16,
// spec §9.1, §12), in a Linux mount namespace where the working directory
// <root>/a/work is entered by its real path while $PWD names its bind-mount
// alias <root>/b/work, so "../" reaches <root>/a for the kernel and <root>/b
// for $PWD. EnterBindMountAlias first checks that the anchors differ, and
// each case that seeds both sides first reads the two markers back apart.
// Separate fixtures:
//   - two markers, session store and feedback writer: file:../x.db opens the
//     kernel side (D1); the plain ../x.db opens the $PWD side (D12, which
//     moves nothing); the other side keeps its bytes;
//   - two indexes, -rag-db: file:../x.db and the plain ../x.db both open the
//     kernel side (D1, D9; D16 names it), shown by the stored vector space;
//   - one index, on the kernel side only, -rag-db: both inputs open it and
//     disclose its pathname, and the $PWD side stays absent, so no check of
//     the alias side can stand in for the one resolution (D16);
//   - mode=rw with only the kernel-side file, session and feedback: accepted,
//     and the $PWD side stays absent.
//
// Elsewhere it skips with the reason (InMountNamespace, EnterBindMountAlias).
// Named mutation: anchor relative URIs and Preserving paths at os.Getwd
// ($PWD), as #648's openers did (the kernel rows open the alias side; mode=rw
// is refused as missing); stat -rag-db's $PWD spelling before its Disk (the
// kernel-only rows are refused as missing).
func TestBindMountA2(t *testing.T) {
	t.Setenv("GODEBUG", "urlmaxqueryparams=0")
	if !sqlitetest.InMountNamespace(t) {
		return
	}
	// sides returns x.db on the kernel's and on the alias's side of "../".
	sides := func(t *testing.T, name string) (kernel, alias string) {
		t.Helper()
		real, aliasWD := sqlitetest.EnterBindMountAlias(t)
		return filepath.Join(filepath.Dir(real), name), filepath.Join(filepath.Dir(aliasWD), name)
	}
	for _, o := range golemDSNOpeners() {
		t.Run(o.name, func(t *testing.T) {
			for _, tc := range []struct {
				name, input string
				kernelOpens bool
			}{
				{"uri", "file:../x.db", true},
				{"plain", "../x.db", false},
			} {
				t.Run(tc.name, func(t *testing.T) {
					kernel, alias := sides(t, "x.db")
					seedMarkerDB(t, kernel, "kernel")
					seedMarkerDB(t, alias, "alias")
					if k, a := golemMarkerAt(t, kernel), golemMarkerAt(t, alias); k != "kernel" || a != "alias" {
						t.Fatalf("fixture: the two sides read %q and %q; want kernel and alias", k, a)
					}
					opened, other, marker := kernel, alias, "kernel"
					if !tc.kernelOpens {
						opened, other, marker = alias, kernel, "alias"
					}
					before := readBytes(t, other)
					db, closeFn, err := o.open(t, tc.input)
					if err != nil {
						t.Fatalf("%s(%q): %v", o.name, tc.input, err)
					}
					golemAssertOpened(t, o, db, closeFn, opened, marker)
					golemAssertUntouched(t, other, before)
					if got := dirNames(t, filepath.Dir(other)); !slices.Equal(got, []string{"work", "x.db"}) {
						t.Errorf("%s holds %q, want only work and x.db", filepath.Dir(other), got)
					}
				})
			}
			t.Run("mode=rw kernel side only", func(t *testing.T) {
				kernel, alias := sides(t, "only.db")
				seedMarkerDB(t, kernel, "kernel")
				input := "file:../only.db?mode=rw"
				db, closeFn, err := o.open(t, input)
				if err != nil {
					t.Fatalf("%s(%q) with only the kernel-side file: %v; want it opened", o.name, input, err)
				}
				golemAssertOpened(t, o, db, closeFn, kernel, "kernel")
				if _, err := os.Lstat(alias); !errors.Is(err, fs.ErrNotExist) {
					t.Errorf("the $PWD side %s: %v; want it absent", alias, err)
				}
			})
		})
	}
	for _, in := range []string{"file:../x.db", "../x.db"} {
		t.Run("rag-db/"+in, func(t *testing.T) {
			kernel, alias := sides(t, "x.db")
			seedRAGDBIndex(t, kernel, ragDBSpaceWant)
			seedRAGDBIndex(t, alias, ragDBSpaceDecoy)
			if k, a := ragDBSpace(t, kernel, kernel), ragDBSpace(t, alias, alias); k != ragDBSpaceWant || a != ragDBSpaceDecoy {
				t.Fatalf("fixture: the two sides' indexes read spaces %q and %q; want %q and %q", k, a, ragDBSpaceWant, ragDBSpaceDecoy)
			}
			before := readBytes(t, alias)
			if got := ragDBSpace(t, in, kernel); got != ragDBSpaceWant {
				t.Errorf("-rag-db %q opened the index of space %q; want %q, the kernel side's at %s", in, got, ragDBSpaceWant, kernel)
			}
			golemAssertUntouched(t, alias, before)
		})
		t.Run("rag-db kernel side only/"+in, func(t *testing.T) {
			kernel, alias := sides(t, "x.db")
			seedRAGDBIndex(t, kernel, ragDBSpaceWant)
			if got := ragDBSpace(t, in, kernel); got != ragDBSpaceWant {
				t.Errorf("-rag-db %q opened the index of space %q; want %q, the kernel side's at %s", in, got, ragDBSpaceWant, kernel)
			}
			if _, err := os.Lstat(alias); !errors.Is(err, fs.ErrNotExist) {
				t.Errorf("the $PWD side %s: %v; want it absent", alias, err)
			}
		})
	}
}
