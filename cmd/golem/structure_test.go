package main

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/kstruzzieri/go-llm/agent"
	golemruntime "github.com/kstruzzieri/go-llm/golem"
	"github.com/kstruzzieri/go-llm/internal/golemmeta"
	"github.com/kstruzzieri/go-llm/provider"
)

func initStructureGitRepo(t *testing.T, files map[string]string) string {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not available")
	}
	root := t.TempDir()
	writeStructureFiles(t, root, files)
	runGitForStructureTest(t, root, "init")
	runGitForStructureTest(t, root, "config", "user.name", "Test User")
	runGitForStructureTest(t, root, "config", "user.email", "test@example.invalid")
	runGitForStructureTest(t, root, "add", "-A")
	runGitForStructureTest(t, root, "commit", "-m", "initial")
	return root
}

func writeStructureFiles(t *testing.T, root string, files map[string]string) {
	t.Helper()
	for rel, body := range files {
		full := filepath.Join(root, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", rel, err)
		}
		if err := os.WriteFile(full, []byte(body), 0o644); err != nil {
			t.Fatalf("write %s: %v", rel, err)
		}
	}
}

func runGitForStructureTest(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(),
		"GIT_CONFIG_NOSYSTEM=1",
		"GIT_CONFIG_GLOBAL="+os.DevNull,
		"LC_ALL=C",
	)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v failed: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

func TestStructureDeltaAddRemoveAndLayeringViolation(t *testing.T) {
	repo := initStructureGitRepo(t, map[string]string{
		"go.mod": "module example.com/app\n\ngo 1.24\n",
		"pkg/domain/domain.go": `package domain

import "example.com/app/pkg/legacy"

var _ = legacy.Name
`,
		"pkg/legacy/legacy.go": "package legacy\n\nconst Name = \"old\"\n",
		"pkg/ui/ui.go":         "package ui\n\nconst View = \"screen\"\n",
		".golem-structure.json": `{
  "rules": [
    {
      "name": "domain-no-ui",
      "from": "pkg/domain/...",
      "forbid": ["pkg/ui/..."],
      "reason": "domain layer must not depend on UI"
    }
  ]
}`,
	})

	// Current tree removes legacy import and adds forbidden UI import.
	writeStructureFiles(t, repo, map[string]string{
		"pkg/domain/domain.go": `package domain

import "example.com/app/pkg/ui"

var _ = ui.View
`,
	})

	sess := &replSession{profile: golemruntime.ProfileInspect, root: repo}
	var out strings.Builder
	forced, exit := dispatchSlash(t.Context(), &out, sess, "/structure")
	if forced != "" || exit {
		t.Fatalf("dispatchSlash(/structure) = (%q, %v), want empty/false", forced, exit)
	}
	got := out.String()

	for _, want := range []string{
		"structure delta (base: HEAD @ ",
		"source: go/parser AST imports only",
		"production edges: +1 added, -1 removed",
		"test-only edges:  +0 added, -0 removed",
		"layering rules:   1 violation across 1 declared rule (.golem-structure.json)",
		"added production edges (1):\n  + example.com/app/pkg/domain -> example.com/app/pkg/ui\n",
		"removed production edges (1):\n  - example.com/app/pkg/domain -> example.com/app/pkg/legacy\n",
		"layering violations (1):\n  ! [domain-no-ui] example.com/app/pkg/domain -> example.com/app/pkg/ui (domain layer must not depend on UI)\n",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("output missing %q\nfull output:\n%s", want, got)
		}
	}
}

func TestStructureDeltaCustomBaseRef(t *testing.T) {
	repo := initStructureGitRepo(t, map[string]string{
		"go.mod": "module example.com/app\n",
		"pkg/a/a.go": `package a

import "fmt"

var _ = fmt.Sprint
`,
		"pkg/b/b.go": "package b\n",
	})
	baseSHA := runGitForStructureTest(t, repo, "rev-parse", "HEAD")

	writeStructureFiles(t, repo, map[string]string{
		"pkg/a/a.go": `package a

import (
	"fmt"
	"example.com/app/pkg/b"
)

var _ = fmt.Sprint
`,
	})
	runGitForStructureTest(t, repo, "add", "-A")
	runGitForStructureTest(t, repo, "commit", "-m", "add edge to b")

	// Against HEAD there are no changes.
	sess := &replSession{profile: golemruntime.ProfileInspect, root: repo}
	var headOut strings.Builder
	dispatchSlash(t.Context(), &headOut, sess, "/structure")
	if !strings.Contains(headOut.String(), "no import-edge changes") {
		t.Fatalf("expected no changes against HEAD, got:\n%s", headOut.String())
	}

	// Against HEAD~1 and explicit SHA the added edge shows up.
	for _, base := range []string{"HEAD~1", baseSHA} {
		var out strings.Builder
		dispatchSlash(t.Context(), &out, sess, "/structure "+base)
		got := out.String()
		if !strings.Contains(got, "+ example.com/app/pkg/a -> example.com/app/pkg/b") {
			t.Errorf("/structure %s missing added edge:\n%s", base, got)
		}
	}
}

func TestStructureDeltaRejectsBaseOptionInjectionAndBadUsage(t *testing.T) {
	repo := initStructureGitRepo(t, map[string]string{
		"go.mod":  "module example.com/app\n",
		"main.go": "package main\n",
	})
	sess := &replSession{profile: golemruntime.ProfileInspect, root: repo}

	badBases := []string{
		"-n",
		"--help",
		"--exec=sh",
		"-",
		"HEAD..main",
		"HEAD:main.go",
		"HEAD@{0}",
		"HEAD^!",
		"HEAD^@",
		"HEAD^-",
		"HEAD*",
	}
	for _, base := range badBases {
		var out strings.Builder
		dispatchSlash(t.Context(), &out, sess, "/structure "+base)
		got := out.String()
		if strings.HasPrefix(base, "-") && got != "structure: invalid base ref: ref must not start with '-'\n" {
			t.Errorf("/structure %q = %q, want leading dash refusal", base, got)
		}
		if !strings.Contains(got, "structure: invalid base ref:") {
			t.Errorf("/structure %q = %q, want invalid base ref refusal", base, got)
		}
	}

	var usageOut strings.Builder
	dispatchSlash(t.Context(), &usageOut, sess, "/structure HEAD extra")
	if usageOut.String() != "usage: /structure [base]\n" {
		t.Fatalf("too many args output = %q, want usage line", usageOut.String())
	}
}

func TestStructureDeltaSeparatesTestOnlyImports(t *testing.T) {
	repo := initStructureGitRepo(t, map[string]string{
		"go.mod": "module example.com/app\n",
		"pkg/core/core.go": `package core

import "strings"

var _ = strings.TrimSpace
`,
		"pkg/core/other.go": `package core

import "strings"

var _ = strings.ToLower
`,
		"pkg/ui/ui.go": "package ui\n",
		".golem-structure.json": `{
  "rules": [
    {
      "name": "core-no-ui",
      "from": "pkg/core",
      "forbid": ["pkg/ui"]
    },
    {
      "name": "core-no-net-even-tests",
      "from": "pkg/core",
      "forbid": ["net/http"],
      "include_tests": true
    }
  ]
}`,
	})

	// Add test-only imports (internal _test.go and external package _test),
	// remove strings from core.go while other.go still imports strings (edge must remain!).
	writeStructureFiles(t, repo, map[string]string{
		"pkg/core/core.go": "package core\n",
		"pkg/core/core_test.go": `package core

import (
	"testing"
	"example.com/app/pkg/ui"
)

var _ = testing.Short
var _ = ui.View
`,
		"pkg/core/ext_test.go": `package core_test

import "net/http"

var _ = http.StatusOK
`,
	})

	sess := &replSession{profile: golemruntime.ProfileInspect, root: repo}
	var out strings.Builder
	dispatchSlash(t.Context(), &out, sess, "/structure")
	got := out.String()

	// Production edges must stay completely untouched (+0, -0).
	if !strings.Contains(got, "production edges: +0 added, -0 removed") {
		t.Fatalf("expected 0 production edge changes (test-only must not merge, multi-file edge must survive):\n%s", got)
	}
	if !strings.Contains(got, "test-only edges:  +3 added, -0 removed") {
		t.Fatalf("expected +3 test-only edges:\n%s", got)
	}
	for _, want := range []string{
		"+ example.com/app/pkg/core -> example.com/app/pkg/ui [test-only]",
		"+ example.com/app/pkg/core -> net/http [test-only]",
		"+ example.com/app/pkg/core -> testing [test-only]",
		"! [core-no-net-even-tests] example.com/app/pkg/core -> net/http [test-only]",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %q in:\n%s", want, got)
		}
	}
	// Production-only rule core-no-ui must NOT fire on test-only ui import.
	if strings.Contains(got, "[core-no-ui]") {
		t.Errorf("production-only rule core-no-ui unexpectedly fired on test-only edge:\n%s", got)
	}

	// Now promote pkg/ui from test-only into production core.go -> must surface as added production edge and violate core-no-ui!
	writeStructureFiles(t, repo, map[string]string{
		"pkg/core/core.go": `package core

import "example.com/app/pkg/ui"

var _ = ui.View
`,
	})
	var promotedOut strings.Builder
	dispatchSlash(t.Context(), &promotedOut, sess, "/structure")
	promoted := promotedOut.String()
	if !strings.Contains(promoted, "+ example.com/app/pkg/core -> example.com/app/pkg/ui\n") {
		t.Errorf("promoted import missing from production edges:\n%s", promoted)
	}
	if !strings.Contains(promoted, "! [core-no-ui] example.com/app/pkg/core -> example.com/app/pkg/ui\n") {
		t.Errorf("promoted import must trigger core-no-ui rule:\n%s", promoted)
	}
}

func TestStructureDeltaNoRulesDeclaredNeverSaysNoViolations(t *testing.T) {
	cases := []struct {
		name      string
		rulesBody string
		wantNote  string
	}{
		{
			name:      "absent rules file",
			rulesBody: "",
			wantNote:  "layering rules:   none declared (.golem-structure.json not found)",
		},
		{
			name:      "empty rules list",
			rulesBody: `{"rules":[]}`,
			wantNote:  "layering rules:   none declared (.golem-structure.json defines 0 rules)",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			files := map[string]string{
				"go.mod":  "module example.com/app\n",
				"main.go": "package main\n",
			}
			if tc.rulesBody != "" {
				files[".golem-structure.json"] = tc.rulesBody
			}
			repo := initStructureGitRepo(t, files)
			writeStructureFiles(t, repo, map[string]string{
				"main.go": "package main\n\nimport \"fmt\"\n\nfunc main() { fmt.Println() }\n",
			})

			sess := &replSession{profile: golemruntime.ProfileInspect, root: repo}
			var out strings.Builder
			dispatchSlash(t.Context(), &out, sess, "/structure")
			got := out.String()
			if !strings.Contains(got, tc.wantNote) {
				t.Fatalf("missing %q in:\n%s", tc.wantNote, got)
			}
			lower := strings.ToLower(got)
			if strings.Contains(lower, "no violations") || strings.Contains(lower, "0 violations") {
				t.Fatalf("no-rules output must never claim no/0 violations:\n%s", got)
			}
		})
	}
}

func TestStructureDeltaRulesSecurityAndValidation(t *testing.T) {
	t.Run("symlink refused", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("symlink test requires unix permissions")
		}
		repo := initStructureGitRepo(t, map[string]string{
			"go.mod":  "module example.com/app\n",
			"main.go": "package main\n",
		})
		outside := filepath.Join(t.TempDir(), "rules.json")
		if err := os.WriteFile(outside, []byte(`{"rules":[{"name":"r","from":"...","forbid":["fmt"]}]}`), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(outside, filepath.Join(repo, ".golem-structure.json")); err != nil {
			t.Fatal(err)
		}

		sess := &replSession{profile: golemruntime.ProfileInspect, root: repo}
		var out strings.Builder
		dispatchSlash(t.Context(), &out, sess, "/structure")
		got := out.String()
		if !strings.Contains(got, "layering rules:   invalid (") {
			t.Fatalf("symlink rules file must be rejected:\n%s", got)
		}
		if strings.Contains(strings.ToLower(got), "no violations") {
			t.Fatalf("invalid rules output must not claim no violations:\n%s", got)
		}
	})

	t.Run("oversized rules refused", func(t *testing.T) {
		repo := initStructureGitRepo(t, map[string]string{
			"go.mod":  "module example.com/app\n",
			"main.go": "package main\n",
		})
		big := `{"rules":[{"name":"big","from":"...","forbid":["` + strings.Repeat("a", structureRulesMaxBytes) + `"]}]}`
		writeStructureFiles(t, repo, map[string]string{".golem-structure.json": big})

		sess := &replSession{profile: golemruntime.ProfileInspect, root: repo}
		var out strings.Builder
		dispatchSlash(t.Context(), &out, sess, "/structure")
		got := out.String()
		if !strings.Contains(got, "layering rules:   invalid (") || !strings.Contains(got, "too large") {
			t.Fatalf("oversized rules file must be rejected:\n%s", got)
		}
	})

	t.Run("unknown field and duplicate name refused", func(t *testing.T) {
		for _, body := range []string{
			`{"rules":[],"exec":"sh -c evil"}`,
			`{"rules":[{"name":"dup","from":"a","forbid":["b"]},{"name":"dup","from":"c","forbid":["d"]}]}`,
			`{"rules":[{"name":"ok","from":"a","forbid":["b"]}]} trailing`,
		} {
			repo := initStructureGitRepo(t, map[string]string{
				"go.mod":                "module example.com/app\n",
				"main.go":               "package main\n",
				".golem-structure.json": body,
			})
			sess := &replSession{profile: golemruntime.ProfileInspect, root: repo}
			var out strings.Builder
			dispatchSlash(t.Context(), &out, sess, "/structure")
			if !strings.Contains(out.String(), "layering rules:   invalid (") {
				t.Errorf("body %s was not rejected:\n%s", body, out.String())
			}
		}
	})
}

func TestStructureDeltaNonGoWorkspaceUnavailable(t *testing.T) {
	t.Run("git repo without Go files", func(t *testing.T) {
		repo := initStructureGitRepo(t, map[string]string{
			"README.md": "# hello\n",
			"app.py":    "import os\n",
		})
		sess := &replSession{profile: golemruntime.ProfileInspect, root: repo}
		var out strings.Builder
		dispatchSlash(t.Context(), &out, sess, "/structure")
		want := "structure delta unavailable: no Go packages found in workspace\n"
		if out.String() != want {
			t.Fatalf("got %q, want %q", out.String(), want)
		}
	})

	t.Run("non-git dir without Go files", func(t *testing.T) {
		dir := t.TempDir()
		writeStructureFiles(t, dir, map[string]string{"notes.txt": "plain text\n"})
		sess := &replSession{profile: golemruntime.ProfileInspect, root: dir}
		var out strings.Builder
		dispatchSlash(t.Context(), &out, sess, "/structure")
		want := "structure delta unavailable: no Go packages found in workspace\n"
		if out.String() != want {
			t.Fatalf("got %q, want %q", out.String(), want)
		}
	})
}

func TestStructureDeltaSkipsVendorTestdataWorktreesAndSymlinks(t *testing.T) {
	repo := initStructureGitRepo(t, map[string]string{
		"go.mod":                      "module example.com/app\n",
		"main.go":                     "package main\n",
		"vendor/dep/dep.go":           "package dep\nimport \"net/http\"\n",
		"testdata/fixture/fixture.go": "package fixture\nimport \"os\"\n",
		".worktrees/wt/wt.go":         "package wt\nimport \"fmt\"\n",
		"_ignored/ig.go":              "package ig\nimport \"io\"\n",
	})

	writeStructureFiles(t, repo, map[string]string{
		"vendor/dep/dep.go":           "package dep\nimport \"crypto/sha256\"\n",
		"testdata/fixture/fixture.go": "package fixture\nimport \"encoding/json\"\n",
		".worktrees/wt/wt.go":         "package wt\nimport \"strings\"\n",
		"_ignored/ig.go":              "package ig\nimport \"bytes\"\n",
	})
	if runtime.GOOS != "windows" {
		outside := filepath.Join(t.TempDir(), "ext.go")
		if err := os.WriteFile(outside, []byte("package main\nimport \"net/url\"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(outside, filepath.Join(repo, "linked.go")); err != nil {
			t.Fatal(err)
		}
	}

	sess := &replSession{profile: golemruntime.ProfileInspect, root: repo}
	var out strings.Builder
	dispatchSlash(t.Context(), &out, sess, "/structure")
	got := out.String()
	if !strings.Contains(got, "no import-edge changes") {
		t.Fatalf("skipped dirs/symlinks should produce no edge changes, got:\n%s", got)
	}
}

func TestStructureDeltaSkipsCurrentGitlinks(t *testing.T) {
	child := initStructureGitRepo(t, map[string]string{
		"go.mod": "module example.com/dep\n",
		"dep.go": "package dep\nimport \"net/http\"\n",
	})
	repo := initStructureGitRepo(t, map[string]string{
		"app/go.mod":                "module example.com/app\n",
		"app/main.go":               "package main\n",
		"app/.golem-structure.json": `{"rules":[{"name":"no-http","from":"...","forbid":["net/http"]}]}`,
	})
	runGitForStructureTest(t, repo, "-c", "protocol.file.allow=always", "submodule", "add", "-q", child, "app/deps/child")
	root := filepath.Join(repo, "app")
	sess := &replSession{profile: golemruntime.ProfileInspect, root: root}
	for _, state := range []string{"staged", "committed"} {
		if state == "committed" {
			runGitForStructureTest(t, repo, "commit", "-m", "add dependency")
		}
		var out strings.Builder
		dispatchSlash(t.Context(), &out, sess, "/structure")
		if got := out.String(); !strings.Contains(got, "no import-edge changes") || strings.Contains(got, "example.com/dep") {
			t.Errorf("%s submodule contributed to the parent delta:\n%s", state, got)
		}
	}
	// A normal, untracked sibling still belongs to the working tree.
	writeStructureFiles(t, root, map[string]string{"deps/sibling/s.go": "package sibling\nimport \"fmt\"\n"})
	var out strings.Builder
	dispatchSlash(t.Context(), &out, sess, "/structure")
	if got := out.String(); !strings.Contains(got, "+ example.com/app/deps/sibling -> fmt") || strings.Contains(got, "example.com/dep") {
		t.Fatalf("unexpected sibling delta:\n%s", got)
	}
}

func TestStructureDeltaModuleRelativeRules(t *testing.T) {
	for _, rootMod := range []string{"", "example.com"} {
		t.Run("root="+rootMod, func(t *testing.T) {
			files := map[string]string{
				"app/go.mod":          "module example.com/app\n",
				"app/pkg/domain/d.go": "package domain\n",
				"lib/go.mod":          "module example.com/app/lib\n",
				"lib/pkg/ui/u.go":     "package ui\n",
				".golem-structure.json": `{"rules":[
					{"name":"domain-no-ui","from":"pkg/domain/...","forbid":["pkg/ui/..."],"include_tests":true},
					{"name":"full","from":"example.com/app/pkg/domain","forbid":["example.com/app/lib/pkg/ui"]},
					{"name":"wrong-parent","from":"...","forbid":["lib/pkg/ui/...","app/lib/pkg/ui/..."]}
				]}`,
			}
			if rootMod != "" {
				files["go.mod"] = "module " + rootMod + "\n"
			}
			repo := initStructureGitRepo(t, files)
			writeStructureFiles(t, repo, map[string]string{
				"app/pkg/domain/d.go":      "package domain\nimport (\"example.com/app/lib/pkg/ui\"; \"example.com/application/pkg/ui\")\n",
				"app/pkg/domain/d_test.go": "package domain\nimport \"example.com/app/pkg/ui/testutil\"\n",
			})
			var out strings.Builder
			dispatchSlash(t.Context(), &out, &replSession{root: repo}, "/structure")
			got := out.String()
			for _, want := range []string{
				"layering violations (3):",
				"[domain-no-ui] example.com/app/pkg/domain -> example.com/app/lib/pkg/ui\n",
				"[domain-no-ui] example.com/app/pkg/domain -> example.com/app/pkg/ui/testutil [test-only]",
				"[full] example.com/app/pkg/domain -> example.com/app/lib/pkg/ui\n",
			} {
				if !strings.Contains(got, want) {
					t.Errorf("missing %q:\n%s", want, got)
				}
			}
		})
	}
}

func TestStructureDeltaTouchedPackagesWithoutImportChanges(t *testing.T) {
	repo := initStructureGitRepo(t, map[string]string{
		"go.mod":      "module example.com/app\n",
		"a/a.go":      "package a\nconst N = 1\n",
		"b/b.go":      "package b\n",
		"stable/s.go": "package stable\n",
	})
	writeStructureFiles(t, repo, map[string]string{
		"a/a.go":      "package a\nconst N = 2\n",
		"c/c_test.go": "package c\n",
		"c/c.go":      "package c\n",
	})
	if err := os.Remove(filepath.Join(repo, "b/b.go")); err != nil {
		t.Fatal(err)
	}
	report, err := computeStructureDelta(t.Context(), repo, "HEAD", "")
	if err != nil {
		t.Fatal(err)
	}
	got := formatStructureDelta(report, 50)
	if !strings.Contains(got, "touched packages (3):\n  example.com/app/a\n  example.com/app/b\n  example.com/app/c\n") ||
		!strings.Contains(got, "no import-edge changes") || strings.Contains(got, "stable") {
		t.Fatalf("unexpected touched packages:\n%s", got)
	}
	if bounded := formatStructureDelta(report, 2); !strings.Contains(bounded, "1 more touched package omitted") || strings.Contains(bounded, "example.com/app/c") {
		t.Fatalf("unexpected truncation:\n%s", bounded)
	}
}

func TestStructureDeltaReportsSkippedModules(t *testing.T) {
	repo := initStructureGitRepo(t, map[string]string{
		"go.mod":  "module example.com/app\n" + strings.Repeat(" ", structureMaxModFileBytes),
		"main.go": "package main\n",
	})
	sess := &replSession{root: repo}
	var out strings.Builder
	dispatchSlash(t.Context(), &out, sess, "/structure")
	for _, side := range []string{"base", "current"} {
		if !strings.Contains(out.String(), side+": go.mod (exceeds 256 KiB size limit)") {
			t.Errorf("missing %s module warning:\n%s", side, out.String())
		}
	}
	writeStructureFiles(t, repo, map[string]string{"go.mod": "go 1.24\n"})
	out.Reset()
	dispatchSlash(t.Context(), &out, sess, "/structure")
	if !strings.Contains(out.String(), "current: go.mod (module path unavailable)") {
		t.Errorf("missing malformed module warning:\n%s", out.String())
	}
	t.Run("unreadable", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("POSIX read permissions required")
		}
		mod := filepath.Join(repo, "go.mod")
		if err := os.Chmod(mod, 0); err != nil {
			t.Fatal(err)
		}
		if f, err := os.Open(mod); err == nil {
			_ = f.Close()
			t.Skip("test user can read mode 000 files")
		}
		var result strings.Builder
		dispatchSlash(t.Context(), &result, sess, "/structure")
		if !strings.Contains(result.String(), "current: go.mod (unreadable file)") {
			t.Errorf("missing unreadable module warning:\n%s", result.String())
		}
	})
}

func TestStructureDeltaBoundsLargeOutputWithExactOmittedCounts(t *testing.T) {
	repo := initStructureGitRepo(t, map[string]string{
		"go.mod":  "module example.com/app\n",
		"main.go": "package main\n",
	})

	// Add 65 production imports and 60 test-only imports so both exceed structureDefaultMaxItems (50).
	var prodImports strings.Builder
	prodImports.WriteString("package main\n\nimport (\n")
	for i := 0; i < 65; i++ {
		fmt.Fprintf(&prodImports, "\t_ \"example.com/ext/prod%03d\"\n", i)
	}
	prodImports.WriteString(")\n")

	var testImports strings.Builder
	testImports.WriteString("package main\n\nimport (\n")
	for i := 0; i < 60; i++ {
		fmt.Fprintf(&testImports, "\t_ \"example.com/ext/test%03d\"\n", i)
	}
	testImports.WriteString(")\n")

	writeStructureFiles(t, repo, map[string]string{
		"main.go":      prodImports.String(),
		"main_test.go": testImports.String(),
	})

	sess := &replSession{profile: golemruntime.ProfileInspect, root: repo}
	var out strings.Builder
	dispatchSlash(t.Context(), &out, sess, "/structure")
	got := out.String()

	for _, want := range []string{
		"production edges: +65 added, -0 removed",
		"test-only edges:  +60 added, -0 removed",
		"added production edges (65):",
		"  + example.com/app -> example.com/ext/prod000",
		"  + example.com/app -> example.com/ext/prod049",
		"  ... 15 more added production edges omitted",
		"added test-only edges (60):",
		"  + example.com/app -> example.com/ext/test000 [test-only]",
		"  + example.com/app -> example.com/ext/test049 [test-only]",
		"  ... 10 more added test-only edges omitted",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("bounded output missing %q\nfull output:\n%s", want, got)
		}
	}
	if strings.Contains(got, "example.com/ext/prod050") {
		t.Errorf("bounded output leaked item past cap:\n%s", got)
	}
	if strings.Contains(got, "example.com/ext/test050") {
		t.Errorf("bounded test-only output leaked item past cap:\n%s", got)
	}
}

type structureRejectModelCaller struct {
	calls atomic.Int64
}

func (c *structureRejectModelCaller) Chat(_ context.Context, _ provider.ChatRequest, _ func(provider.ChatResponse) error) (agent.ModelResult, error) {
	c.calls.Add(1)
	return agent.ModelResult{
		Response: provider.ChatResponse{
			Content: "example.com/hallucinated/from -> example.com/hallucinated/to",
		},
	}, nil
}

func TestStructureDeltaInspectProfileZeroCommandsAndZeroModelCalls(t *testing.T) {
	repo := initStructureGitRepo(t, map[string]string{
		"go.mod": "module example.com/app\n",
		"pkg/a/a.go": `package a

// import "example.com/fake/comment"
const fake = "import \"example.com/fake/string\""
`,
	})
	writeStructureFiles(t, repo, map[string]string{
		"pkg/a/a.go": `package a

import "fmt"

// import "example.com/fake/comment2"
const fake = "import \"example.com/fake/string2\""
var _ = fmt.Sprint
`,
	})

	// Put a poisoned `go` shim ahead of PATH so any accidental `go` toolchain
	// execution would write a marker file and fail the test immediately.
	if runtime.GOOS != "windows" {
		shimDir := t.TempDir()
		marker := filepath.Join(shimDir, "go-was-executed")
		shim := filepath.Join(shimDir, "go")
		script := fmt.Sprintf("#!/bin/sh\necho invoked > %q\nexit 99\n", marker)
		if err := os.WriteFile(shim, []byte(script), 0o755); err != nil {
			t.Fatal(err)
		}
		t.Setenv("PATH", shimDir+string(os.PathListSeparator)+os.Getenv("PATH"))
		t.Cleanup(func() {
			if _, err := os.Stat(marker); err == nil {
				t.Errorf("go toolchain was unexpectedly invoked during /structure")
			}
		})
	}

	caller := &structureRejectModelCaller{}
	sess := newTestSession(t, caller, repo)
	sess.root = repo
	sess.profile = golemruntime.ProfileInspect
	sess.allowWrite = false
	sess.allowExec = false
	sess.bgManager = nil

	var out strings.Builder
	forced, exit := dispatchSlash(t.Context(), &out, sess, "/structure")
	if forced != "" || exit {
		t.Fatalf("dispatchSlash(/structure) = (%q, %v), want empty/false", forced, exit)
	}
	if calls := caller.calls.Load(); calls != 0 {
		t.Fatalf("model caller was invoked %d times during /structure; edges must never come from model output", calls)
	}
	got := out.String()
	if !strings.Contains(got, "+ example.com/app/pkg/a -> fmt") {
		t.Fatalf("missing real AST edge:\n%s", got)
	}
	for _, fake := range []string{"hallucinated", "example.com/fake/comment", "example.com/fake/string"} {
		if strings.Contains(got, fake) {
			t.Errorf("non-AST import %q leaked into output:\n%s", fake, got)
		}
	}
}

func TestStructureDeltaSubdirectoryWorkspaceAndParseErrors(t *testing.T) {
	repo := initStructureGitRepo(t, map[string]string{
		"README.md":          "root\n",
		"sub/go.mod":         "module example.com/sub\n",
		"sub/pkg/x/x.go":     "package x\n",
		"other/unrelated.go": "package other\nimport \"net\"\n",
	})

	writeStructureFiles(t, repo, map[string]string{
		"sub/pkg/x/x.go":     "package x\nimport \"io\"\nvar _ = io.EOF\n",
		"sub/pkg/bad/bad.go": "not valid go syntax at all {{{",
		"other/unrelated.go": "package other\nimport \"os\"\n",
	})

	subRoot := filepath.Join(repo, "sub")
	sess := &replSession{profile: golemruntime.ProfileInspect, root: subRoot}
	var out strings.Builder
	dispatchSlash(t.Context(), &out, sess, "/structure")
	got := out.String()

	if !strings.Contains(got, "+ example.com/sub/pkg/x -> io") {
		t.Fatalf("missing subdirectory edge:\n%s", got)
	}
	if strings.Contains(got, "other") || strings.Contains(got, "-> os") {
		t.Errorf("subdirectory workspace leaked sibling repo changes:\n%s", got)
	}
	if !strings.Contains(got, "skipped files (1):\n  current: pkg/bad/bad.go (parse error)\n") {
		t.Errorf("broken Go file should be reported honestly under skipped files:\n%s", got)
	}
}

func TestStructureHelpAndReservedCommand(t *testing.T) {
	if !strings.Contains(golemHelp, "  /structure [base]\n") {
		t.Fatalf("golemHelp missing /structure entry:\n%s", golemHelp)
	}
	if !golemmeta.IsReservedSlashCommand("/structure") {
		t.Fatal("golemmeta must reserve /structure")
	}
}

func TestParseGoModModulePath(t *testing.T) {
	cases := []struct {
		name string
		body string
		want string
	}{
		{"plain", "module example.com/app\n\ngo 1.24\n", "example.com/app"},
		{"with comment", "// header\nmodule example.com/app // inline\n", "example.com/app"},
		{"quoted", "module \"example.com/quoted\"\n", "example.com/quoted"},
		{"backtick", "module `example.com/raw`\n", "example.com/raw"},
		{"bom and crlf", "\xef\xbb\xbfmodule example.com/win\r\n", "example.com/win"},
		{"block form", "module (\n\texample.com/block\n)\n", "example.com/block"},
		{"missing", "go 1.24\n", ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := parseGoModModulePath([]byte(tc.body)); got != tc.want {
				t.Fatalf("parseGoModModulePath = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestStructureDeltaDeclaredRulesWithZeroViolationsAndBoundedViolations(t *testing.T) {
	// Zero violations with declared rules explicitly names rule count.
	rZero := structureDeltaReport{
		BaseRef: "HEAD",
		BaseOID: "0123456789abcdef0123456789abcdef01234567",
		AddedProd: []importEdge{
			{From: "example.com/app/pkg/a", To: "fmt"},
		},
		RulesState: structureRulesState{
			Declared: true,
			Source:   structureRulesFilename,
			Rules: []structureRule{
				{Name: "domain-no-ui", From: "pkg/domain/...", Forbid: []string{"pkg/ui/..."}},
				{Name: "core-no-net", From: "pkg/core/...", Forbid: []string{"net/..."}},
			},
		},
	}
	gotZero := formatStructureDelta(rZero, 50)
	if !strings.Contains(gotZero, "layering rules:   0 violations across 2 declared rules (.golem-structure.json)") {
		t.Fatalf("unexpected zero-violation summary:\n%s", gotZero)
	}

	// Violations and skipped files also bound deterministically with exact omitted counts.
	rMany := structureDeltaReport{
		BaseRef: "HEAD",
		BaseOID: "0123456789abcdef0123456789abcdef01234567",
		RulesState: structureRulesState{
			Declared: true,
			Source:   structureRulesFilename,
			Rules:    []structureRule{{Name: "r1", From: "...", Forbid: []string{"..."}}},
		},
		Violations: []layeringViolation{
			{RuleName: "r1", Edge: importEdge{From: "a", To: "x"}},
			{RuleName: "r1", Edge: importEdge{From: "a", To: "y"}},
			{RuleName: "r1", Edge: importEdge{From: "a", To: "z"}},
		},
		Skipped: []skippedGoFile{
			{Side: "current", Path: "a.go", Reason: "parse error"},
			{Side: "current", Path: "b.go", Reason: "parse error"},
			{Side: "current", Path: "c.go", Reason: "parse error"},
		},
	}
	gotMany := formatStructureDelta(rMany, 2)
	for _, want := range []string{
		"layering violations (3):",
		"  ... 1 more layering violation omitted",
		"skipped files (3):",
		"  ... 1 more skipped file omitted",
	} {
		if !strings.Contains(gotMany, want) {
			t.Errorf("bounded violations/skipped output missing %q:\n%s", want, gotMany)
		}
	}
}
