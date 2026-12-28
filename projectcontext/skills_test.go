package projectcontext

import (
	"context"
	"crypto/sha256"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func writeSkillFile(t *testing.T, root, dir, content string) string {
	t.Helper()
	p := filepath.Join(root, ".agents", "skills", dir, "SKILL.md")
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestValidSkillName(t *testing.T) {
	cases := []struct {
		name string
		want bool
	}{
		{"a", true},
		{"explain", true},
		{"ai-review", true},
		{"v2-beta-1", true},
		{strings.Repeat("a", 64), true},
		{"", false},
		{strings.Repeat("a", 65), false},
		{"-lead", false},
		{"trail-", false},
		{"double--dash", false},
		{"Upper", false},
		{"under_score", false},
		{"slash/name", false},
		{"dot.name", false},
		{"space name", false},
	}
	for _, tc := range cases {
		if got := ValidSkillName(tc.name); got != tc.want {
			t.Errorf("ValidSkillName(%q) = %v, want %v", tc.name, got, tc.want)
		}
	}
}

func TestParseSkillFrontMatter(t *testing.T) {
	validCases := []struct {
		name     string
		raw      string
		wantName string
		wantDesc string
		wantBody string
	}{
		{
			name:     "basic",
			raw:      "---\nname: explain\ndescription: Explain unfamiliar code.\n---\nRead docs/guide.md.\n",
			wantName: "explain",
			wantDesc: "Explain unfamiliar code.",
			wantBody: "Read docs/guide.md.\n",
		},
		{
			name:     "crlf and unknown keys with nested structures",
			raw:      "---\r\nname: ai-review\r\nlicense: Apache-2.0\r\nmetadata:\r\n  author: team\r\n  tags:\r\n    - review\r\n    - security\r\ndescription: Use when reviewing a diff, working tree, branch, or pull request for\r\n  actionable defects.\r\nallowed-tools:\r\n  - read_file\r\n---\r\nFollow docs/review.md.",
			wantName: "ai-review",
			wantDesc: "Use when reviewing a diff, working tree, branch, or pull request for actionable defects.",
			wantBody: "Follow docs/review.md.",
		},
		{
			name:     "indentless sequence under unknown key",
			raw:      "---\nname: wrap\nallowed-tools: # ignored\n- read_file\n# more entries\n- name: search\n  description: nested\n-\n  name: nested\ndescription: Actual description\n---\nReview.\n",
			wantName: "wrap",
			wantDesc: "Actual description",
			wantBody: "Review.\n",
		},
		{
			name:     "quoted scalars and comments",
			raw:      "---\n# leading comment\nname: \"check-1\" # inline\ndescription: 'Check ''strict'' rules # kept'\n---\nBody line.\n",
			wantName: "check-1",
			wantDesc: "Check 'strict' rules # kept",
			wantBody: "Body line.\n",
		},
		{
			name:     "folded block scalar",
			raw:      "---\nname: folded\ndescription: >-\n  First line\n  second line.\n---\nDo work.\n",
			wantName: "folded",
			wantDesc: "First line second line.",
			wantBody: "Do work.\n",
		},
		{
			name:     "double-quoted unicode escape",
			raw:      "---\nname: uni\ndescription: \"Explain \\u2014 clearly\"\n---\nBody.\n",
			wantName: "uni",
			wantDesc: "Explain \u2014 clearly",
			wantBody: "Body.\n",
		},
	}
	for _, tc := range validCases {
		t.Run("valid/"+tc.name, func(t *testing.T) {
			fm, body, err := ParseSkillFrontMatter(tc.raw)
			if err != nil {
				t.Fatalf("ParseSkillFrontMatter: unexpected error: %v", err)
			}
			if fm.Name != tc.wantName || fm.Description != tc.wantDesc || body != tc.wantBody {
				t.Fatalf("got (%q, %q, %q), want (%q, %q, %q)", fm.Name, fm.Description, body, tc.wantName, tc.wantDesc, tc.wantBody)
			}
		})
	}

	invalidCases := []struct {
		name string
		raw  string
	}{
		{"no opening fence", "name: x\ndescription: y\n---\nbody\n"},
		{"no closing fence", "---\nname: x\ndescription: y\nbody\n"},
		{"empty body", "---\nname: x\ndescription: y\n---\n   \n"},
		{"missing name", "---\ndescription: y\n---\nbody\n"},
		{"missing description", "---\nname: x\n---\nbody\n"},
		{"duplicate name", "---\nname: x\nname: x\ndescription: y\n---\nbody\n"},
		{"duplicate description", "---\nname: x\ndescription: a\ndescription: b\n---\nbody\n"},
		{"invalid name chars", "---\nname: Bad_Name\ndescription: y\n---\nbody\n"},
		{"blank description", "---\nname: x\ndescription: \"   \"\n---\nbody\n"},
		{"control tab in description", "---\nname: x\ndescription: \"a\\tb\"\n---\nbody\n"},
		{"control newline in description", "---\nname: x\ndescription: \"a\\nb\"\n---\nbody\n"},
		{"control C1 in description", "---\nname: x\ndescription: \"a\u0085b\"\n---\nbody\n"},
		{"line separator Zl", "---\nname: x\ndescription: \"a\u2028b\"\n---\nbody\n"},
		{"paragraph separator Zp", "---\nname: x\ndescription: \"a\u2029b\"\n---\nbody\n"},
		{"bidi RLO raw", "---\nname: x\ndescription: a\u202eb\n---\nbody\n"},
		{"bidi LRI escaped", "---\nname: x\ndescription: \"a\\u2066b\"\n---\nbody\n"},
		{"bidi ALM", "---\nname: x\ndescription: a\u061cb\n---\nbody\n"},
		{"bidi RLM", "---\nname: x\ndescription: a\u200fb\n---\nbody\n"},
		{"literal block scalar", "---\nname: x\ndescription: |\n  line1\n  line2\n---\nbody\n"},
		{"sequence on description", "---\nname: x\ndescription:\n  - one\n---\nbody\n"},
		{"indentless sequence on description", "---\nname: x\ndescription:\n- one\n---\nbody\n"},
		{"sequence after unknown scalar", "---\nname: x\nextra: value\n- one\ndescription: y\n---\nbody\n"},
		{"duplicate after ignored sequence", "---\nname: x\nextra:\n- one\nname: x\ndescription: y\n---\nbody\n"},
		{"inline sequence on description", "---\nname: x\ndescription: [one]\n---\nbody\n"},
		{"tab indentation", "---\nname: x\n\tdescription: y\n---\nbody\n"},
		{"invalid UTF-8", "---\nname: x\ndescription: y\n---\n\xff\n"},
		{"unclosed double quote", "---\nname: x\ndescription: \"unclosed\n---\nbody\n"},
		{"unclosed single quote", "---\nname: x\ndescription: 'unclosed\n---\nbody\n"},
	}
	for _, tc := range invalidCases {
		t.Run("invalid/"+tc.name, func(t *testing.T) {
			if fm, body, err := ParseSkillFrontMatter(tc.raw); err == nil {
				t.Fatalf("ParseSkillFrontMatter succeeded (%+v, %q), want error", fm, body)
			}
		})
	}
}

func TestLoadSkillsDiscoveryAndValidation(t *testing.T) {
	root := t.TempDir()
	canonRoot, err := filepath.EvalSymlinks(root)
	if err != nil {
		t.Fatal(err)
	}

	rawAlpha := "---\nname: alpha\ndescription: Alpha helper\n---\nRun alpha.\n"
	writeSkillFile(t, root, "alpha", rawAlpha)

	// Exact 64 KiB boundary succeeds.
	headerExact := "---\nname: exact-cap\ndescription: Exact 64 KiB skill\n---\n"
	rawExact := headerExact + strings.Repeat("a", MaxSkillBytes-len(headerExact))
	if len(rawExact) != MaxSkillBytes {
		t.Fatalf("fixture len = %d, want %d", len(rawExact), MaxSkillBytes)
	}
	writeSkillFile(t, root, "exact-cap", rawExact)

	// 64 KiB + 1 fails closed as SkillTooLarge.
	headerOver := "---\nname: over-cap\ndescription: Over 64 KiB skill\n---\n"
	writeSkillFile(t, root, "over-cap", headerOver+strings.Repeat("b", MaxSkillBytes-len(headerOver)+1))

	// name != dir fails as SkillNameMismatch.
	writeSkillFile(t, root, "wrong-dir", "---\nname: other-name\ndescription: Mismatch\n---\nBody.\n")

	// Malformed front matter fails as SkillInvalid.
	writeSkillFile(t, root, "malformed", "no front matter here\n")

	// Missing SKILL.md fails as SkillMissingFile.
	if err := os.MkdirAll(filepath.Join(root, ".agents", "skills", "missing-file"), 0o755); err != nil {
		t.Fatal(err)
	}

	// Depth > 1 under a valid skill is ignored cleanly.
	nestedPath := filepath.Join(root, ".agents", "skills", "alpha", "nested", "SKILL.md")
	if err := os.MkdirAll(filepath.Dir(nestedPath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(nestedPath, []byte("---\nname: nested\ndescription: Deep\n---\nBody.\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	// Duplicate under .claude/skills/<same-name> is skipped cleanly.
	claudeDup := filepath.Join(root, ".claude", "skills", "alpha", "SKILL.md")
	if err := os.MkdirAll(filepath.Dir(claudeDup), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(claudeDup, []byte(rawAlpha), 0o600); err != nil {
		t.Fatal(err)
	}

	// Hidden dotfiles like .DS_Store and .gitkeep directly inside .agents/skills are ignored.
	if err := os.WriteFile(filepath.Join(root, ".agents", "skills", ".DS_Store"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, ".agents", "skills", ".gitkeep"), nil, 0o600); err != nil {
		t.Fatal(err)
	}

	skills, problems, err := LoadSkills(context.Background(), root)
	if err != nil {
		t.Fatalf("LoadSkills: %v", err)
	}
	if len(skills) != 2 {
		t.Fatalf("len(skills) = %d (%+v), want 2", len(skills), skills)
	}
	if skills[0].Name != "alpha" || skills[1].Name != "exact-cap" {
		t.Fatalf("skills order = [%s, %s], want [alpha, exact-cap]", skills[0].Name, skills[1].Name)
	}
	if skills[0].RelPath != ".agents/skills/alpha/SKILL.md" {
		t.Errorf("RelPath = %q", skills[0].RelPath)
	}
	if skills[0].Path != filepath.Join(canonRoot, ".agents", "skills", "alpha", "SKILL.md") {
		t.Errorf("Path = %q", skills[0].Path)
	}
	if skills[0].Size != int64(len(rawAlpha)) || skills[0].Hash != sha256.Sum256([]byte(rawAlpha)) {
		t.Errorf("Size/Hash mismatch: size=%d hash=%x", skills[0].Size, skills[0].Hash)
	}

	gotProblems := map[string]SkillProblemKind{}
	for _, p := range problems {
		gotProblems[p.Dir] = p.Kind
	}
	wantProblems := map[string]SkillProblemKind{
		"malformed":    SkillInvalid,
		"missing-file": SkillMissingFile,
		"over-cap":     SkillTooLarge,
		"wrong-dir":    SkillNameMismatch,
	}
	if len(gotProblems) != len(wantProblems) {
		t.Fatalf("problems = %+v, want %+v", gotProblems, wantProblems)
	}
	for dir, want := range wantProblems {
		if gotProblems[dir] != want {
			t.Errorf("problem[%q] = %v, want %v", dir, gotProblems[dir], want)
		}
	}
}

func TestLoadSkillsRejectsSymlinksAtEveryComponent(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlink fixture is Unix-oriented")
	}
	validRaw := "---\nname: good\ndescription: Valid\n---\nDo work.\n"

	t.Run("symlinked .agents", func(t *testing.T) {
		outside := t.TempDir()
		if err := os.MkdirAll(filepath.Join(outside, "skills", "good"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(outside, "skills", "good", "SKILL.md"), []byte(validRaw), 0o600); err != nil {
			t.Fatal(err)
		}
		root := t.TempDir()
		if err := os.Symlink(outside, filepath.Join(root, ".agents")); err != nil {
			t.Fatal(err)
		}
		skills, problems, err := LoadSkills(context.Background(), root)
		if err != nil {
			t.Fatalf("LoadSkills: %v", err)
		}
		if len(skills) != 0 || len(problems) != 1 || problems[0].Kind != SkillRootNotDirectory || problems[0].RelPath != ".agents" {
			t.Fatalf("got skills=%+v problems=%+v, want SkillRootNotDirectory on .agents", skills, problems)
		}
	})

	t.Run("symlinked .agents/skills", func(t *testing.T) {
		outside := t.TempDir()
		if err := os.MkdirAll(filepath.Join(outside, "good"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(outside, "good", "SKILL.md"), []byte(validRaw), 0o600); err != nil {
			t.Fatal(err)
		}
		root := t.TempDir()
		if err := os.MkdirAll(filepath.Join(root, ".agents"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(outside, filepath.Join(root, ".agents", "skills")); err != nil {
			t.Fatal(err)
		}
		skills, problems, err := LoadSkills(context.Background(), root)
		if err != nil {
			t.Fatalf("LoadSkills: %v", err)
		}
		if len(skills) != 0 || len(problems) != 1 || problems[0].Kind != SkillRootNotDirectory || problems[0].RelPath != ".agents/skills" {
			t.Fatalf("got skills=%+v problems=%+v, want SkillRootNotDirectory on .agents/skills", skills, problems)
		}
	})

	t.Run("symlinked skill dir", func(t *testing.T) {
		outside := t.TempDir()
		if err := os.WriteFile(filepath.Join(outside, "SKILL.md"), []byte(validRaw), 0o600); err != nil {
			t.Fatal(err)
		}
		root := t.TempDir()
		if err := os.MkdirAll(filepath.Join(root, ".agents", "skills"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(outside, filepath.Join(root, ".agents", "skills", "good")); err != nil {
			t.Fatal(err)
		}
		skills, problems, err := LoadSkills(context.Background(), root)
		if err != nil {
			t.Fatalf("LoadSkills: %v", err)
		}
		if len(skills) != 0 || len(problems) != 1 || problems[0].Kind != SkillDirNotDirectory || problems[0].Dir != "good" {
			t.Fatalf("got skills=%+v problems=%+v, want SkillDirNotDirectory on good", skills, problems)
		}
	})

	t.Run("symlinked SKILL.md", func(t *testing.T) {
		outside := filepath.Join(t.TempDir(), "real.md")
		if err := os.WriteFile(outside, []byte(validRaw), 0o600); err != nil {
			t.Fatal(err)
		}
		root := t.TempDir()
		dir := filepath.Join(root, ".agents", "skills", "good")
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(outside, filepath.Join(dir, "SKILL.md")); err != nil {
			t.Fatal(err)
		}
		skills, problems, err := LoadSkills(context.Background(), root)
		if err != nil {
			t.Fatalf("LoadSkills: %v", err)
		}
		if len(skills) != 0 || len(problems) != 1 || problems[0].Kind != SkillNotRegular || problems[0].Dir != "good" {
			t.Fatalf("got skills=%+v problems=%+v, want SkillNotRegular on good", skills, problems)
		}
	})
}

func TestLoadSkillsCanceledContext(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	skills, problems, err := LoadSkills(ctx, t.TempDir())
	if !errors.Is(err, context.Canceled) || skills != nil || problems != nil {
		t.Fatalf("LoadSkills(canceled) = (%+v, %+v, %v), want context.Canceled", skills, problems, err)
	}
}
