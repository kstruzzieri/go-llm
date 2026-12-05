package mcp

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"testing"

	"github.com/kstruzzieri/go-llm/internal/sqlitetest"
)

// TestBindMountA2 is A2 through the library and MCP openers (#891, D1, D9,
// D12, spec §9.1, §12), in a Linux mount namespace where the working
// directory <root>/a/work is entered by its real path while $PWD names its
// bind-mount alias <root>/b/work, so "../" reaches <root>/a for the kernel
// and <root>/b for $PWD. EnterBindMountAlias first checks that the anchors
// differ, and each case that seeds both sides first reads the two markers
// back apart. Separate fixtures, each opener:
//   - two markers: a relative URI opens the kernel side, as SQLite always
//     has (D1); a relative plain path opens the kernel side for the read-only
//     snapshot (D9) and the $PWD side for every Lexical opener (D12, which
//     moves nothing); the opened side's marker, or a unique record stored
//     there for an opener exposing no database, reads back through the
//     opener; the other side is untouched and its folder gains nothing
//     (agent memory's keys included);
//   - mode=rw with only the kernel-side file: accepted, and the $PWD side
//     stays absent;
//
// and MCP's RAG folder for a missing parent is created on the kernel side,
// where the store's marker reads back. Elsewhere it skips with the reason
// (InMountNamespace; a namespace refusing mounts skips the whole test, and
// bindmount_other_test.go names the requirement off Linux). Named mutation:
// anchor relative URIs and Preserving paths at os.Getwd ($PWD), as #648's
// openers did (the kernel rows open the alias side; mode=rw is refused as
// missing).
func TestBindMountA2(t *testing.T) {
	t.Setenv("GODEBUG", "urlmaxqueryparams=0")
	if !sqlitetest.InMountNamespace(t) {
		return
	}
	// sides seeds x.db on both sides of "../" and checks the fixture tells
	// them apart; it returns the kernel's file and the alias's.
	sides := func(t *testing.T, name string, both bool) (kernel, alias string) {
		t.Helper()
		real, aliasWD := sqlitetest.EnterBindMountAlias(t)
		kernel, alias = filepath.Join(filepath.Dir(real), name), filepath.Join(filepath.Dir(aliasWD), name)
		seedDSNMarker(t, kernel, "kernel")
		if both {
			seedDSNMarker(t, alias, "alias")
			if k, a := dsnMarkerAt(t, kernel), dsnMarkerAt(t, alias); k != "kernel" || a != "alias" {
				t.Fatalf("fixture: the two sides read %q and %q; want kernel and alias", k, a)
			}
		}
		return kernel, alias
	}
	for _, o := range dsnOpeners() {
		t.Run(o.name, func(t *testing.T) {
			for _, tc := range []struct {
				name, input string
				kernelOpens bool
			}{
				{"uri", "file:../x.db", true},
				{"plain", "../x.db", o.snapshot},
			} {
				t.Run(tc.name, func(t *testing.T) {
					kernel, alias := sides(t, "x.db", true)
					opened, other, marker, otherMarker := kernel, alias, "kernel", "alias"
					if !tc.kernelOpens {
						opened, other, marker, otherMarker = alias, kernel, "alias", "kernel"
					}
					token := seedStore(t, o, opened)
					h, err := o.open(t, tc.input)
					if err != nil {
						t.Fatalf("%s(%q): %v", o.name, tc.input, err)
					}
					assertOpened(t, o, h, opened, marker, token)
					assertUntouched(t, other, otherMarker)
					assertDirNames(t, filepath.Dir(other), "work", "x.db")
				})
			}
			t.Run("mode=rw kernel side only", func(t *testing.T) {
				kernel, alias := sides(t, "only.db", false)
				input := "file:../only.db?mode=rw"
				token := seedStore(t, o, kernel)
				h, err := o.open(t, input)
				if err != nil {
					t.Fatalf("%s(%q) with only the kernel-side file: %v; want it opened", o.name, input, err)
				}
				assertOpened(t, o, h, kernel, "kernel", token)
				if _, err := os.Lstat(alias); !errors.Is(err, fs.ErrNotExist) {
					t.Errorf("the $PWD side %s: %v; want it absent", alias, err)
				}
				assertDirNames(t, filepath.Dir(alias), "work")
			})
		})
	}
	t.Run("mcp RAG folder for a missing parent", func(t *testing.T) {
		real, aliasWD := sqlitetest.EnterBindMountAlias(t)
		want := filepath.Join(filepath.Dir(real), "missing", "rag.db")
		s, err := newDSNServer(t, "file:../missing/rag.db")
		if err != nil {
			t.Fatalf("NewServer: %v", err)
		}
		writeRAGMarker(t, s, "kernel side")
		assertRAGSettings(t, s, want)
		if err := s.Close(); err != nil {
			t.Fatal(err)
		}
		if m := dsnMarkerAt(t, want); m != "kernel side" {
			t.Errorf("marker at %s = %q, want the store's", want, m)
		}
		assertDirNames(t, filepath.Dir(real), "missing", "work")
		assertDirNames(t, filepath.Dir(aliasWD), "work")
	})
}
