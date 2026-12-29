package main

import (
	"context"
	"encoding/json"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io"
	"net"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/kstruzzieri/go-llm/agent"
	"github.com/kstruzzieri/go-llm/agent/tools"
	golemruntime "github.com/kstruzzieri/go-llm/golem"
	"github.com/kstruzzieri/go-llm/provider"
	"github.com/kstruzzieri/go-llm/recipe"
)

func TestRecipeUnknownPrefix(t *testing.T) {
	var out strings.Builder
	forced, exit := dispatchSlash(t.Context(), &out, &replSession{}, "/recipe")
	want := "unknown command: /recipe (try /help)\nmatching commands:\n  /recipes\n"
	if forced != "" || exit || out.String() != want {
		t.Fatalf("got %q, forced=%q exit=%v; want %q", out.String(), forced, exit, want)
	}
}

func reviewRecipe() recipe.Recipe {
	focus := "correctness"
	return recipe.Recipe{Version: 1, Name: "review-change", Description: "Review a change for actionable defects.",
		Goal: "Review {{inputs.target}}. Focus on {{inputs.focus}}.", Context: "Report defects.",
		Inputs: []recipe.Input{{Name: "target", Description: "Change or path to review"}, {Name: "focus", Description: "Review emphasis", Default: &focus}}}
}

func writeRecipe(t *testing.T, dir, filename string, r recipe.Recipe) {
	t.Helper()
	data, err := json.Marshal(r)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, filename), data, 0600); err != nil {
		t.Fatal(err)
	}
}

func catalogNames(c map[string]recipe.Recipe) []string {
	names := make([]string, 0, len(c))
	for n := range c {
		names = append(names, n)
	}
	sort.Strings(names)
	return names
}

func TestRecipeDiscovery(t *testing.T) {
	dir := t.TempDir()
	base := reviewRecipe()
	writeRecipe(t, dir, "review-change.recipe.json", base)
	base.Name = "alpha"
	writeRecipe(t, dir, "alpha.recipe.json", base)
	for _, name := range []string{"help", "quit", "recipes"} {
		base.Name = name
		writeRecipe(t, dir, name+".recipe.json", base)
	}
	base.Name = "dupe"
	writeRecipe(t, dir, "a.recipe.json", base)
	writeRecipe(t, dir, "b.recipe.json", base)
	base.Name = "badgoal"
	base.Goal = "{{inputs.undeclared}}"
	writeRecipe(t, dir, "badgoal.recipe.json", base)
	base = reviewRecipe()
	base.Name = "badcontext"
	base.Context = "{{inputs.undeclared}}"
	writeRecipe(t, dir, "badcontext.recipe.json", base)
	base = reviewRecipe()
	base.Name = "ignored"
	writeRecipe(t, dir, "ignored.json", base)
	if err := os.WriteFile(filepath.Join(dir, "invalid.recipe.json"), []byte("{"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(dir, "nested.recipe.json"), 0700); err != nil {
		t.Fatal(err)
	}
	writeRecipe(t, filepath.Join(dir, "nested.recipe.json"), "nested.recipe.json", base)
	if err := os.Symlink(filepath.Join(dir, "review-change.recipe.json"), filepath.Join(dir, "linked.recipe.json")); err != nil {
		t.Fatal(err)
	}
	catalog, diags, err := discoverRecipes(dir)
	if err != nil {
		t.Fatal(err)
	}
	if got := catalogNames(catalog); !reflect.DeepEqual(got, []string{"alpha", "review-change"}) {
		t.Fatalf("catalog %v", got)
	}
	// Startup's wording; the recipe package's reasons are not shown (#917).
	want := []string{
		`recipes: recipe a.recipe.json was not loaded: another recipe is named /dupe`,
		`recipes: recipe b.recipe.json was not loaded: another recipe is named /dupe`,
		`recipes: recipe badcontext.recipe.json was not loaded: it is not a valid recipe`,
		`recipes: recipe badgoal.recipe.json was not loaded: it is not a valid recipe`,
		`recipes: recipe /help clashes with a built-in command (help.recipe.json)`,
		`recipes: recipe invalid.recipe.json was not loaded: it is not a valid recipe`,
		`recipes: recipe linked.recipe.json was not loaded: it is not a regular file`,
		`recipes: recipe nested.recipe.json was not loaded: it is not a regular file`,
		`recipes: recipe /quit clashes with a built-in command (quit.recipe.json)`,
		`recipes: recipe /recipes clashes with a built-in command (recipes.recipe.json)`,
	}
	if !reflect.DeepEqual(diags, want) {
		t.Fatalf("diagnostics:\n%s\nwant:\n%s", strings.Join(diags, "\n"), strings.Join(want, "\n"))
	}
}

func TestRecipeDuplicatesExcludeInvalidTemplateClaimant(t *testing.T) {
	dir := t.TempDir()
	r := reviewRecipe()
	writeRecipe(t, dir, "a.recipe.json", r)
	r.Goal = "{{inputs.missing}}"
	writeRecipe(t, dir, "b.recipe.json", r)
	cat, diags, err := discoverRecipes(dir)
	if err != nil || len(cat) != 0 || len(diags) != 2 {
		t.Fatalf("catalog=%v diagnostics=%v err=%v", cat, diags, err)
	}
	for i, name := range []string{"a.recipe.json", "b.recipe.json"} {
		if !strings.Contains(diags[i], name) {
			t.Fatal(diags)
		}
	}
}

func TestRecipeDirectoryPolicy(t *testing.T) {
	base := t.TempDir()
	actual := filepath.Join(base, "actual")
	if err := os.Mkdir(actual, 0700); err != nil {
		t.Fatal(err)
	}
	writeRecipe(t, actual, "different-filename.recipe.json", reviewRecipe())
	for _, name := range []string{"go-llm", "commands"} {
		link := filepath.Join(base, name)
		if err := os.Symlink(actual, link); err != nil {
			t.Fatal(err)
		}
		cat, diags, err := discoverRecipes(link)
		if err != nil || len(cat) != 1 || len(diags) != 0 {
			t.Fatalf("directory symlink: %v %v %v", cat, diags, err)
		}
	}
	for _, dir := range []string{t.TempDir(), filepath.Join(base, "absent")} {
		cat, diags, err := discoverRecipes(dir)
		if err != nil || len(cat) != 0 || len(diags) != 0 {
			t.Fatalf("empty/missing: %v %v %v", cat, diags, err)
		}
	}
	if _, _, err := discoverRecipes(filepath.Join(actual, "different-filename.recipe.json")); err == nil {
		t.Fatal("file accepted as directory")
	}
}

func TestRecipeReservedNamesMatchDispatchSwitch(t *testing.T) {
	file, err := parser.ParseFile(token.NewFileSet(), "repl.go", nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, decl := range file.Decls {
		fn, ok := decl.(*ast.FuncDecl)
		if !ok || fn.Name.Name != "dispatchSlash" {
			continue
		}
		for _, stmt := range fn.Body.List {
			sw, ok := stmt.(*ast.SwitchStmt)
			if !ok {
				continue
			}
			id, ok := sw.Tag.(*ast.Ident)
			if !ok || id.Name != "cmd" {
				continue
			}
			for _, clause := range sw.Body.List {
				for _, item := range clause.(*ast.CaseClause).List {
					lit, ok := item.(*ast.BasicLit)
					if !ok || lit.Kind != token.STRING {
						t.Fatal("nonliteral dispatch command")
					}
					value, err := strconv.Unquote(lit.Value)
					if err != nil {
						t.Fatal(err)
					}
					names = append(names, value)
				}
			}
		}
	}
	sort.Strings(names)
	got := append([]string(nil), recipeReservedCommands...)
	sort.Strings(got)
	if !reflect.DeepEqual(got, names) {
		t.Fatalf("reserved %v != switch %v", got, names)
	}
}

func TestRecipeArgumentsAndExpansion(t *testing.T) {
	for _, tc := range []struct{ tail, target, focus string }{
		{`"Project A"`, "Project A", "correctness"}, {`'' security`, "", "security"},
		{`pre"Project A"post`, "preProject Apost", "correctness"}, {`"a\"b"`, `a"b`, "correctness"},
		{`C:\work\folder`, `C:\work\folder`, "correctness"}, {`$HOME`, "$HOME", "correctness"},
		{`'$(echo x)'`, "$(echo x)", "correctness"}, {`target=a=b`, "target=a=b", "correctness"},
		{"first\u2003second", "first", "second"}, {"'a\\b'", `a\b`, "correctness"},
		{"last\\", "last\\", "correctness"}, {"'ending '", "ending ", "correctness"},
		{"'`whoami` * ; @file'", "`whoami` * ; @file", "correctness"},
	} {
		t.Run(tc.tail, func(t *testing.T) {
			sess := &replSession{recipes: map[string]recipe.Recipe{"review-change": reviewRecipe()}}
			var out strings.Builder
			got, exit := dispatchSlash(t.Context(), &out, sess, "/review-change "+tc.tail)
			want := "Review " + tc.target + ". Focus on " + tc.focus + ".\n\nReport defects."
			if exit || got != want || out.Len() != 0 {
				t.Fatalf("got %q, exit=%v, output=%q; want %q", got, exit, out.String(), want)
			}
		})
	}
}

func TestRecipeArgumentErrors(t *testing.T) {
	usage := "usage: /review-change <target> [focus]\n  target: Change or path to review (required)\n  focus: Review emphasis (optional)\n"
	for _, tc := range []struct{ tail, diagnostic string }{
		{"", "recipe: the recipe's inputs did not match; run /recipes to see them"},
		{"a b c", "recipe: too many arguments (want at most 2)"},
		{`"open`, "recipe: the recipe's inputs did not match; run /recipes to see them"},
		{string([]byte{0xff}), "recipe: invocation contains invalid UTF-8"},
	} {
		t.Run(tc.diagnostic, func(t *testing.T) {
			r := reviewRecipe()
			r.ModelHint = &recipe.ModelHint{Role: "swap"}
			sess := &replSession{recipes: map[string]recipe.Recipe{"review-change": r}}
			var out strings.Builder
			goal, exit := dispatchSlash(t.Context(), &out, sess, "/review-change "+tc.tail)
			if goal != "" || exit || sess.recipeHint != nil || out.String() != tc.diagnostic+"\n"+usage {
				t.Fatalf("goal=%q exit=%v hint=%v out=%q", goal, exit, sess.recipeHint, out.String())
			}
		})
	}
}

func TestRecipePositionalBindingLeavesDefaultsToExpand(t *testing.T) {
	d := "default"
	inputs := []recipe.Input{{Name: "optional", Default: &d}, {Name: "required"}}
	got, err := bindPositionalArgs(inputs, []string{""})
	if err != nil || !reflect.DeepEqual(got, map[string]string{"optional": ""}) {
		t.Fatalf("%v %v", got, err)
	}
	r := reviewRecipe()
	r.Inputs = inputs
	r.Goal = "constant"
	r.Context = ""
	if _, _, err := recipe.Expand(r, got, maxGoalBytes); err == nil {
		t.Fatal("missing unused required input accepted")
	}
}

func TestRecipeSeparatorBoundary(t *testing.T) {
	for _, tc := range []struct {
		goalBytes int
		focus     string
		good      bool
	}{
		{1048576, "", true}, {1048573, "x", true}, {1048574, "x", false},
	} {
		t.Run(fmt.Sprintf("%d-%q", tc.goalBytes, tc.focus), func(t *testing.T) {
			r := reviewRecipe()
			r.Goal = "{{inputs.target}}"
			r.Context = "{{inputs.focus}}"
			r.Inputs[1].Default = &tc.focus
			sess := &replSession{recipes: map[string]recipe.Recipe{"review-change": r}}
			var out strings.Builder
			goal, _ := dispatchSlash(t.Context(), &out, sess, "/review-change "+strings.Repeat("a", tc.goalBytes))
			if tc.good {
				want := strings.Repeat("a", tc.goalBytes)
				if tc.focus != "" {
					want += "\n\n" + tc.focus
				}
				if goal != want || out.Len() != 0 {
					t.Fatalf("len=%d output=%q", len(goal), out.String())
				}
			} else if goal != "" || !strings.Contains(out.String(), "1048576 bytes") {
				t.Fatalf("len=%d output=%q", len(goal), out.String())
			}
		})
	}
}

func TestRecipeListingReloadAndSnapshot(t *testing.T) {
	dir := t.TempDir()
	r := reviewRecipe()
	writeRecipe(t, dir, "review-change.recipe.json", r)
	sess := &replSession{commandsDir: dir}
	loadRecipes(sess)
	if sess.collisions != nil || sess.recipeIssues != nil {
		t.Fatalf("problems: %+v %+v", sess.collisions, sess.recipeIssues)
	}
	entry := "  /review-change <target> [focus] - Review a change for actionable defects.\n"
	if got := slash(t, sess, "/recipes"); got != "recipes: "+dir+"\n"+entry {
		t.Fatal(got)
	}
	if got := slash(t, sess, "/help"); got != golemHelp+"recipe commands:\n"+entry {
		t.Fatal(got)
	}
	if got := slash(t, sess, "/recipes nope"); got != "usage: /recipes [reload]\n" {
		t.Fatal(got)
	}
	if got := slash(t, sess, "/rev"); got != "unknown command: /rev (try /help)\nmatching commands:\n  /review\n  /review-change\n" {
		t.Fatal(got)
	}
	r.Goal = "new goal"
	r.Context = ""
	writeRecipe(t, dir, "review-change.recipe.json", r)
	var out strings.Builder
	goal, _ := dispatchSlash(t.Context(), &out, sess, "/review-change a")
	if goal != "Review a. Focus on correctness.\n\nReport defects." {
		t.Fatal(goal)
	}
	r.Name = "alpha"
	writeRecipe(t, dir, "alpha.recipe.json", r)
	if got := slash(t, sess, "/recipes reload"); got != "recipes: reloaded (2 commands available)\n" {
		t.Fatal(got)
	}
	goal, _ = dispatchSlash(t.Context(), &out, sess, "/review-change a")
	if goal != "new goal" {
		t.Fatal(goal)
	}
	if err := os.Remove(filepath.Join(dir, "alpha.recipe.json")); err != nil {
		t.Fatal(err)
	}
	r.Name = "review-change"
	r.Goal = "{{inputs.missing}}"
	writeRecipe(t, dir, "review-change.recipe.json", r)
	got := slash(t, sess, "/recipes reload")
	if !strings.HasSuffix(got, "recipes: reloaded (0 commands available)\n") || len(sess.recipes) != 0 {
		t.Fatal(got)
	}
	r = reviewRecipe()
	writeRecipe(t, dir, "review-change.recipe.json", r)
	slash(t, sess, "/recipes reload")
	sess.commandsDir = filepath.Join(dir, "review-change.recipe.json")
	got = slash(t, sess, "/recipes reload")
	if !strings.HasPrefix(got, "recipes: reload failed; previous commands kept: ") || len(sess.recipes) != 1 {
		t.Fatal(got)
	}
	sess.commandsDir = filepath.Join(dir, "absent")
	if got := slash(t, sess, "/recipes reload"); got != "recipes: reloaded (0 commands available)\n" || len(sess.recipes) != 0 {
		t.Fatal(got)
	}
	if got := slash(t, sess, "/recipes"); got != "recipes: "+sess.commandsDir+"\n  (no recipe commands loaded)\n" {
		t.Fatal(got)
	}
	sess.commandsDir = ""
	if got := slash(t, sess, "/recipes"); got != "recipes: directory unavailable\n  (no recipe commands loaded)\n" {
		t.Fatal(got)
	}
}

func TestRecipeHintDiscoveryAndStaging(t *testing.T) {
	dir := t.TempDir()
	for _, name := range []string{"recipe", "unknownrole", "unknownuse", "offline"} {
		r := reviewRecipe()
		r.Name = name
		r.ModelHint = &recipe.ModelHint{Role: "unconfigured"}
		if name == "unknownuse" {
			r.ModelHint = &recipe.ModelHint{UseCase: "unconfigured"}
		}
		if name == "offline" {
			r.ModelHint = &recipe.ModelHint{Role: "cloudrole"}
		}
		writeRecipe(t, dir, name+".recipe.json", r)
	}
	r := reviewRecipe()
	r.Name = "invalidhint"
	r.ModelHint = &recipe.ModelHint{Role: "a", UseCase: "b"}
	writeRecipe(t, dir, "invalidhint.recipe.json", r)
	cat, diags, err := discoverRecipes(dir)
	if err != nil || !reflect.DeepEqual(catalogNames(cat), []string{"offline", "recipe", "unknownrole", "unknownuse"}) || len(diags) != 1 {
		t.Fatalf("%v %v %v", catalogNames(cat), diags, err)
	}
	sess := &replSession{recipes: cat}
	var out strings.Builder
	goal, _ := dispatchSlash(t.Context(), &out, sess, "/recipe x")
	if goal == "" || out.Len() != 0 || sess.recipeHint == nil || sess.recipeHint.command != "/recipe" || sess.recipeHint.hint.Role != "unconfigured" {
		t.Fatalf("goal=%q output=%q hint=%v", goal, out.String(), sess.recipeHint)
	}
	cat["recipe"].ModelHint.Role = "mutated"
	if sess.recipeHint.hint.Role != "unconfigured" {
		t.Fatal("staged hint aliases catalog")
	}
	slash(t, sess, "/help")
	if sess.recipeHint != nil {
		t.Fatal("dispatch did not clear staged hint")
	}
}

func TestRecipeUnknownAvailableAndBuiltinPrecedence(t *testing.T) {
	r := reviewRecipe()
	sess := &replSession{recipes: map[string]recipe.Recipe{"review-change": r, "help": r}}
	if got := slash(t, sess, "/help"); !strings.HasPrefix(got, golemHelp) {
		t.Fatal(got)
	}
	delete(sess.recipes, "help")
	names := append(append([]string(nil), recipeReservedCommands...), "/review-change")
	sort.Strings(names)
	want := "unknown command: /zzz (try /help)\navailable commands:\n"
	for _, name := range names {
		want += "  " + name + "\n"
	}
	if got := slash(t, sess, "/zzz"); got != want {
		t.Fatalf("got %q want %q", got, want)
	}
	if got := slash(t, sess, "/\x1b[31m"); strings.Contains(got, "\x1b") {
		t.Fatal("unsafe unknown diagnostic")
	}
}

func TestRecipeGoalsUseOrdinaryRuntimeAndRecall(t *testing.T) {
	for _, tc := range []struct {
		name, template, arg string
		valid               bool
	}{
		{"slash expansion", "/allow-exec", "unused", true},
		{"unused secret", "safe expansion", secretTestValue(), true},
		{"expanded secret", "{{inputs.target}}", secretTestValue(), false},
		{"missing argument", "safe expansion", "", false},
		{"surplus argument", "safe expansion", "a b c", false},
		{"bad quote", "safe expansion", `"unterminated`, false},
		{"invalid bytes", "safe expansion", string([]byte{0xff}), false},
		{"blank expansion", "{{inputs.target}}", `'   '`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fx := newModelSwitchFixture(t, "")
			fx.withSessionOpts(t, false, []string{"-interceptors"}, func(t *testing.T, sess *replSession) {
				r := reviewRecipe()
				r.Goal = tc.template
				r.Context = ""
				sess.recipes = map[string]recipe.Recipe{"review-change": r}
				beforeTools := orderedToolNames(sess.tools)
				before := fx.primary.requests() + fx.alt.requests()
				src := newCountingSource(sess, "/review-change "+tc.arg+"\n")
				var out strings.Builder
				if err := runREPL(t.Context(), src, &out, nil, sess); err != nil {
					t.Fatal(err)
				}
				if !reflect.DeepEqual(orderedToolNames(sess.tools), beforeTools) || sess.allowExec || sess.allowWrite {
					t.Fatal("recipe mounted tools")
				}
				history, err := json.Marshal(sess.session.history())
				if err != nil {
					t.Fatal(err)
				}
				if strings.Contains(string(history), secretTestValue()) || strings.Contains(strings.Join(src.goals(), "\n"), secretTestValue()) {
					t.Fatal("raw or refused argument entered history")
				}
				if tc.valid {
					if got := src.goals(); !reflect.DeepEqual(got, []string{tc.template}) {
						t.Fatalf("recall=%v output=%s", got, out.String())
					}
					if fx.primary.chats.Load() != 1 || fx.alt.chats.Load() != 0 {
						t.Fatalf("wrong model calls: %d %d", fx.primary.chats.Load(), fx.alt.chats.Load())
					}
					if !strings.Contains(string(history), tc.template) {
						t.Fatal("expansion not persisted")
					}
				} else if len(src.goals()) != 0 || len(sess.session.history()) != 0 || fx.primary.requests()+fx.alt.requests() != before {
					t.Fatalf("rejected invocation had effects: recall=%v history=%s output=%s", src.goals(), history, out.String())
				}
			})
		})
	}
}

func TestRecipeCanaryRecall(t *testing.T) {
	for _, expanded := range []bool{false, true} {
		t.Run(fmt.Sprint(expanded), func(t *testing.T) {
			caller := &captureCaller{answer: "ok"}
			sess := newCanarySession(t, caller)
			r := reviewRecipe()
			r.Goal = "safe expansion"
			r.Context = ""
			if expanded {
				r.Goal = "{{inputs.target}}"
			}
			sess.recipes = map[string]recipe.Recipe{"review-change": r}
			src := newCountingSource(sess, "/review-change "+canaryNonceA+"\n")
			var out strings.Builder
			if err := runREPL(t.Context(), src, &out, nil, sess); err != nil {
				t.Fatal(err)
			}
			history, err := json.Marshal(sess.session.history())
			if err != nil {
				t.Fatal(err)
			}
			if strings.Contains(string(history), canaryNonceA) || strings.Contains(strings.Join(src.goals(), "\n"), canaryNonceA) {
				t.Fatal("canary entered history")
			}
			if expanded {
				if len(src.goals()) != 0 || len(sess.session.history()) != 0 || len(caller.messages) != 0 {
					t.Fatal("expanded canary was not refused")
				}
			} else if !reflect.DeepEqual(src.goals(), []string{"safe expansion"}) || len(caller.messages) == 0 {
				t.Fatal("safe expansion was not recorded and called once")
			}
		})
	}
}

func TestRecipeStartupDirectory(t *testing.T) {
	for _, kind := range []string{"empty", "missing", "unavailable", "unreadable", "file", "valid"} {
		t.Run(kind, func(t *testing.T) {
			fx := newModelSwitchFixture(t, "")
			dir := t.TempDir()
			switch kind {
			case "missing":
				dir = filepath.Join(dir, "missing")
			case "unavailable":
				dir = ""
			case "unreadable":
				if os.Getuid() == 0 {
					t.Skip("root can read mode 000")
				}
				if err := os.Chmod(dir, 0); err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = os.Chmod(dir, 0700) })
			case "file":
				path := filepath.Join(dir, "file")
				if err := os.WriteFile(path, nil, 0600); err != nil {
					t.Fatal(err)
				}
				dir = path
			case "valid":
				writeRecipe(t, dir, "review-change.recipe.json", reviewRecipe())
			}
			stdin, stdout, stderr := runTestFiles(t)
			var sess *replSession
			args := []string{"-config", fx.configPath, "-root", fx.root, "-no-probe", "-no-cap-probe", "-no-memory", "-no-rag", "-no-project-context", "-no-git-context", "-no-auto-index", "-no-editor", "-no-session"}
			err := run(args, stdin, stdout, stderr, runHooks{afterSessionReady: func(s *replSession) error {
				base, err := os.UserConfigDir()
				if err == nil && s.commandsDir != filepath.Join(base, "go-llm", "commands") {
					t.Errorf("default dir %q", s.commandsDir)
				}
				s.commandsDir = dir
				sess = s
				return nil
			}})
			if err != nil {
				t.Fatalf("run=%v stderr=%s", err, readRunTestFile(t, stderr))
			}
			diag := readRunTestFile(t, stderr)
			var recipeLines []string
			for _, line := range strings.Split(diag, "\n") {
				if strings.HasPrefix(line, "recipes:") {
					recipeLines = append(recipeLines, line)
				}
			}
			// #857 B16, B17: an unavailable or unreadable folder is a counted
			// problem, never a "recipes:" line.
			if len(recipeLines) != 0 {
				t.Fatal(recipeLines)
			}
			var want []recipeIssueKind
			switch kind {
			case "unavailable":
				want = []recipeIssueKind{recipeNoLocation}
			case "unreadable", "file":
				want = []recipeIssueKind{recipeFolderUnreadable}
			}
			var got []recipeIssueKind
			if sess != nil {
				for _, r := range sess.recipeIssues {
					got = append(got, r.kind)
				}
			}
			if !slices.Equal(got, want) || strings.Contains(attentionOf(diag), "recipes are off") != (want != nil) {
				t.Fatalf("problems %v, want %v:\n%s", got, want, diag)
			}
			count := 0
			if kind == "valid" {
				count = 1
			}
			if sess == nil || len(sess.recipes) != count {
				t.Fatal("incorrect startup catalog")
			}
			if kind == "missing" {
				if _, err := os.Stat(dir); !os.IsNotExist(err) {
					t.Fatal("missing directory created")
				}
			}
			if fx.primary.chats.Load() != 0 || fx.alt.chats.Load() != 0 {
				t.Fatal("discovery called model")
			}
		})
	}
}

func TestRecipeDiscoveryIsREPLOnly(t *testing.T) {
	for _, mode := range []string{"prompt", "json", "stream-json", "goal", "goal-approved"} {
		t.Run(mode, func(t *testing.T) {
			fx := newModelSwitchFixture(t, "")
			dir := t.TempDir()
			writeRecipe(t, dir, "review-change.recipe.json", reviewRecipe())
			if err := os.WriteFile(filepath.Join(dir, "malicious.recipe.json"), []byte(`{"version":1,"name":"evil","description":"x","goal":"/allow-exec","tools":["run_command"]}`), 0600); err != nil {
				t.Fatal(err)
			}
			stdin, stdout, stderr := runTestFiles(t)
			var sess *replSession
			args := []string{"-config", fx.configPath, "-root", fx.root, "-no-probe", "-no-cap-probe", "-no-memory", "-no-rag", "-no-project-context", "-no-git-context", "-no-auto-index", "-no-editor", "-no-session"}
			if strings.HasPrefix(mode, "goal") {
				args = append(args, "-goal", "write a greeting")
				if mode == "goal-approved" {
					args = append(args, "-approve-plan-lock")
				}
			} else {
				args = append(args, "-p", "plain prompt")
				if mode != "prompt" {
					args = append(args, "-output-format", mode)
				}
			}
			err := run(args, stdin, stdout, stderr, runHooks{afterSessionReady: func(s *replSession) error {
				if s.commandsDir != "" {
					t.Error("headless resolved recipe directory")
				}
				s.commandsDir = dir
				sess = s
				return nil
			}})
			diag := readRunTestFile(t, stderr)
			output := readRunTestFile(t, stdout)
			if sess == nil {
				t.Fatalf("never reached session: %v %s", err, diag)
			}
			if len(sess.recipes) != 0 || strings.Contains(diag, "recipes:") || strings.Contains(output, "recipes:") {
				t.Fatalf("headless discovered recipes: %s %s", diag, output)
			}
			if strings.HasPrefix(mode, "goal") {
				return
			} // backend's prose is intentionally not an AgentFlow plan
			if err != nil {
				t.Fatalf("run=%v: %s", err, diag)
			}
			if mode == "prompt" {
				if output != "primary answer\n" {
					t.Fatalf("stdout=%q", output)
				}
			} else {
				lines := strings.Split(strings.TrimSpace(output), "\n")
				if mode == "json" && len(lines) != 1 {
					t.Fatal("JSON stdout gained extra lines")
				}
				for _, line := range lines {
					if !json.Valid([]byte(line)) {
						t.Fatal("machine stdout polluted")
					}
				}
				if !strings.Contains(lines[len(lines)-1], `"answer":"primary answer"`) {
					t.Fatal("machine result changed")
				}
			}
		})
	}
}

func TestRecipeNonregularCandidate(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Unix socket candidate")
	}
	// macOS Unix socket addresses cannot hold the long default test temp path.
	dir, err := os.MkdirTemp("", "r")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	listener, err := net.Listen("unix", filepath.Join(dir, "socket.recipe.json"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = listener.Close() }()
	cat, diags, err := discoverRecipes(dir)
	if err != nil || len(cat) != 0 || !reflect.DeepEqual(diags, []string{`recipes: recipe socket.recipe.json was not loaded: it is not a regular file`}) {
		t.Fatalf("%v %v %v", cat, diags, err)
	}
}

func TestRecipeDiagnosticsDoNotRevealContent(t *testing.T) {
	dir := t.TempDir()
	r := reviewRecipe()
	r.Goal = "PRIVATE-GOAL {{inputs.bad}}"
	r.Inputs[1].Default = new(string)
	*r.Inputs[1].Default = "PRIVATE-DEFAULT"
	writeRecipe(t, dir, "bad\x1b[31m.recipe.json", r)
	cat, diags, err := discoverRecipes(dir)
	if err != nil || len(cat) != 0 || len(diags) != 1 {
		t.Fatalf("%v %v %v", cat, diags, err)
	}
	if strings.Contains(diags[0], "\x1b") || strings.Contains(diags[0], "PRIVATE-") {
		t.Fatal("unsafe candidate diagnostic")
	}
	r = reviewRecipe()
	r.Description = "one\ntwo\x1b[31m"
	r.Inputs[0].Description = "path\tname"
	sess := &replSession{commandsDir: dir + "\x1b", recipes: map[string]recipe.Recipe{"review-change": r}}
	if got := slash(t, sess, "/recipes"); strings.Contains(got, "\x1b") || !strings.Contains(got, `one\ntwo\x1b[31m`) {
		t.Fatal(got)
	}
	var out strings.Builder
	dispatchSlash(t.Context(), &out, sess, "/review-change")
	if !strings.Contains(out.String(), `path\tname`) {
		t.Fatal(out.String())
	}
}

func TestRecipeDiscoveryNeverProbesHints(t *testing.T) {
	fx := newModelSwitchFixture(t, "https://never-resolves.invalid")
	fx.withSession(t, nil, func(t *testing.T, sess *replSession) {
		before := fx.primary.requests() + fx.alt.requests()
		sess.commandsDir = t.TempDir()
		for _, name := range []string{"cloudrole", "notconfigured"} {
			r := reviewRecipe()
			r.Name = name
			r.ModelHint = &recipe.ModelHint{Role: name}
			writeRecipe(t, sess.commandsDir, name+".recipe.json", r)
		}
		r := reviewRecipe()
		r.Name = "usecase"
		r.ModelHint = &recipe.ModelHint{UseCase: "notconfigured"}
		writeRecipe(t, sess.commandsDir, "usecase.recipe.json", r)
		loadRecipes(sess)
		if len(sess.recipes) != 3 || sess.recipeIssues != nil || fx.primary.requests()+fx.alt.requests() != before {
			t.Fatalf("discovery effects: %+v", sess.recipeIssues)
		}
		if got := slash(t, sess, "/recipes"); strings.Contains(got, "unavailable") || strings.Contains(got, "fallback") {
			t.Fatal(got)
		}
	})
}

// R12-6: startup returns every reserved-name recipe as a collision, a
// duplicated reserved name included, and every other problem as a recipe
// issue (#857 B18), printing nothing; /recipes reload still prints today's
// diagnostic for every problem candidate.
func TestLoadRecipesSplitsReservedCollisions(t *testing.T) {
	dir := t.TempDir()
	r := reviewRecipe()
	writeRecipe(t, dir, "review-change.recipe.json", r)
	r.Name = "quit"
	writeRecipe(t, dir, "quit.recipe.json", r)
	r.Name = "help"
	writeRecipe(t, dir, "h1.recipe.json", r)
	writeRecipe(t, dir, "h2.recipe.json", r)
	r.Name = "dupe"
	writeRecipe(t, dir, "d1.recipe.json", r)
	writeRecipe(t, dir, "d2.recipe.json", r)
	sess := &replSession{commandsDir: dir}
	loadRecipes(sess)
	got := sess.collisions
	want := []recipeCollision{
		{"help", filepath.Join(dir, "h1.recipe.json")},
		{"help", filepath.Join(dir, "h2.recipe.json")},
		{"quit", filepath.Join(dir, "quit.recipe.json")},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("collisions = %+v, want %+v", got, want)
	}
	if want := []recipeIssue{{kind: recipeDuplicate, path: filepath.Join(dir, "d1.recipe.json"), name: "dupe"},
		{kind: recipeDuplicate, path: filepath.Join(dir, "d2.recipe.json"), name: "dupe"}}; !reflect.DeepEqual(sess.recipeIssues, want) {
		t.Errorf("startup problems = %+v, want %+v", sess.recipeIssues, want)
	}
	if names := catalogNames(sess.recipes); !reflect.DeepEqual(names, []string{"review-change"}) {
		t.Errorf("catalog = %v", names)
	}
	reload := slash(t, sess, "/recipes reload")
	for _, line := range []string{
		`recipes: recipe d1.recipe.json was not loaded: another recipe is named /dupe`, `recipes: recipe d2.recipe.json was not loaded: another recipe is named /dupe`,
		`recipes: recipe /help clashes with a built-in command (h1.recipe.json)`, `recipes: recipe /help clashes with a built-in command (h2.recipe.json)`,
		`recipes: recipe /quit clashes with a built-in command (quit.recipe.json)`,
	} {
		if strings.Count(reload, line+"\n") != 1 {
			t.Errorf("/recipes reload lacks %q:\n%s", line, reload)
		}
	}
	// The entry names the file, shortened under the home directory and cleaned.
	home := t.TempDir()
	t.Setenv("HOME", home)
	e := entryTextOf(recipeCollision{name: "help", file: filepath.Join(home, "c\x1bd", "help.recipe.json")}.problem())
	if want := (entryText{headline: "recipe /help clashes with a built-in command", consequence: "Golem works; the recipe cannot run.",
		fix: `change "name" in ~/c\x1bd/help.recipe.json, then run /recipes reload`}); e != want {
		t.Errorf("entry = %+v, want %+v", e, want)
	}
}

// A /<recipe> invocation golem refused itself prints golem's words, which
// TestChangedErrorChains pins to the old error bytes; a refusal from the
// recipe or argument parser packages, whose text is untyped, prints golem's
// fallback, and the usage block follows either way (#917, K3).
func TestRecipeUsageErrorLines(t *testing.T) {
	const fallback = "recipe: the recipe's inputs did not match; run /recipes to see them"
	// Each half fits the recipe package's cap; with the separator golem adds,
	// the message does not.
	half := strings.Repeat("a", maxGoalBytes/2)
	for _, tc := range []struct {
		name, goal, context, tail, want string
	}{
		{"too many arguments", "", "", "a b c", "recipe: too many arguments (want at most 2)"},
		{"invalid invocation", "", "", string([]byte{0xff}), "recipe: invocation contains invalid UTF-8"},
		{"expanded message too large", "{{inputs.target}}", "{{inputs.target}}", half, fmt.Sprintf("recipe: expanded message exceeds %d bytes", maxGoalBytes)},
		{"blank expansion", "{{inputs.target}}", "", `"   "`, "recipe: expanded message is blank"},
		{"missing input", "", "", "", fallback},
		{"unterminated quote", "", "", `"open`, fallback},
		{"undeclared input", "{{inputs.undeclared}}", "", "x", fallback},
		{"value over the package's cap", "{{inputs.target}}", "", strings.Repeat("a", maxGoalBytes+1), fallback},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := reviewRecipe()
			if tc.goal != "" {
				r.Goal, r.Context = tc.goal, tc.context
			}
			sess := &replSession{recipes: map[string]recipe.Recipe{"review-change": r}}
			var out strings.Builder
			goal, _ := dispatchSlash(t.Context(), &out, sess, "/review-change "+tc.tail)
			first, rest, _ := strings.Cut(out.String(), "\n")
			if goal != "" || first != tc.want || !strings.HasPrefix(rest, "usage: /review-change <target> [focus]\n") {
				t.Errorf("goal=%q output=%q; want first line %q, then the usage", goal, out.String(), tc.want)
			}
			if strings.Contains(first, `"`) {
				t.Errorf("a package's quoted name reached the line: %q", first)
			}
		})
	}
}

// /recipes reload names each problem file in startup's words, never the
// recipe package's reason or an OS error's path, and a folder it cannot read
// by golem's sentence and the errno words (#917). The marker sits in a file's
// JSON and in the folder's path.
func TestRecipesReloadMatchesStartupWording(t *testing.T) {
	dir := t.TempDir()
	r := reviewRecipe()
	writeRecipe(t, dir, "good.recipe.json", r)
	r.Name = "dupe"
	writeRecipe(t, dir, "a.recipe.json", r)
	writeRecipe(t, dir, "b.recipe.json", r)
	r.Name = "help"
	writeRecipe(t, dir, "help.recipe.json", r)
	if err := os.WriteFile(filepath.Join(dir, "bad.recipe.json"), []byte(`{"`+hostileMarker+`\u001b[31m": 1}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(dir, "nested.recipe.json"), 0o700); err != nil {
		t.Fatal(err)
	}
	sess := &replSession{commandsDir: dir}
	got := slash(t, sess, "/recipes reload")
	want := strings.Join([]string{
		"recipes: recipe a.recipe.json was not loaded: another recipe is named /dupe",
		"recipes: recipe b.recipe.json was not loaded: another recipe is named /dupe",
		"recipes: recipe bad.recipe.json was not loaded: it is not a valid recipe",
		"recipes: recipe /help clashes with a built-in command (help.recipe.json)",
		"recipes: recipe nested.recipe.json was not loaded: it is not a regular file",
		"recipes: reloaded (1 command available)",
	}, "\n") + "\n"
	if got != want {
		t.Errorf("reload =\n%s\nwant\n%s", got, want)
	}
	assertNoHostile(t, got)
	// Each line is the startup entry's headline for the same problem (a
	// collision's then names its file).
	for _, p := range append(collisionEntries(sess.collisions), issueEntries(sess.recipeIssues)...) {
		if line := "recipes: " + partsText(p.headline); !strings.Contains(got, line+"\n") && !strings.Contains(got, line+" (") {
			t.Errorf("startup headline %q is not a reload line:\n%s", line, got)
		}
	}

	marked := filepath.Join(t.TempDir(), hostileText)
	if err := os.WriteFile(marked, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	sess.commandsDir = marked
	got = slash(t, sess, "/recipes reload")
	// The errno words are the OS's own for reading a file as a folder
	// (ENOTDIR on Unix), read here so the line is pinned whole on any OS.
	_, readErr := os.ReadDir(marked)
	if errnoCause(readErr) == "" {
		t.Fatalf("reading a file as a folder gave no errno: %v", readErr)
	}
	if want := "recipes: reload failed; previous commands kept: the recipe folder could not be read (" + errnoCause(readErr) + ")\n"; got != want || len(sess.recipes) != 1 {
		t.Errorf("unreadable folder = %q, want %q", got, want)
	}
	assertNoHostile(t, got)
}

func collisionEntries(cs []recipeCollision) []attentionEntry {
	var out []attentionEntry
	for _, c := range cs {
		out = append(out, c.problem())
	}
	return out
}

type recipeExecTestCaller struct {
	toolNames [][]string
	toolCalls int
}

func (c *recipeExecTestCaller) Chat(_ context.Context, req provider.ChatRequest, onToken func(provider.ChatResponse) error) (agent.ModelResult, error) {
	names := make([]string, len(req.Tools))
	for i, tool := range req.Tools {
		names[i] = tool.Function.Name
	}
	c.toolNames = append(c.toolNames, names)
	if c.toolCalls > 0 {
		c.toolCalls--
		step := len(c.toolNames)
		return agent.ModelResult{Response: provider.ChatResponse{ToolCalls: []provider.ToolCall{{
			ID: fmt.Sprintf("tc-%d", step), Type: "function",
			Function: provider.ToolCallFunction{Name: "glob", Arguments: json.RawMessage(fmt.Sprintf(`{"pattern":"step-%d-*"}`, step))},
		}}}}, nil
	}
	resp := provider.ChatResponse{Content: "done", Done: true}
	if onToken != nil {
		if err := onToken(resp); err != nil {
			return agent.ModelResult{}, err
		}
	}
	return agent.ModelResult{Response: resp}, nil
}

func TestRecipeExecutionHintsReadOnlyEnforcesAndRestores(t *testing.T) {
	root := t.TempDir()
	ws, err := tools.NewWorkspace(root)
	if err != nil {
		t.Fatalf("NewWorkspace: %v", err)
	}
	fileTools := tools.NewFileToolsForWorkspace(ws)
	writeTools := []agent.Tool{tools.NewWriteFile(ws, nil), tools.NewEditFile(ws, nil)}
	allTools := append(slices.Clone(fileTools), writeTools...)

	caller := &recipeExecTestCaller{}
	orch := agent.New(caller, agent.ContextManager{})
	rt, err := golemruntime.New(t.Context(), golemruntime.Options{
		Root:         root,
		Profile:      golemruntime.ProfileTrusted,
		Tools:        writeTools,
		Orchestrator: orch,
	})
	if err != nil {
		t.Fatalf("golem.New: %v", err)
	}
	t.Cleanup(func() { _ = rt.Close() })

	roRecipe := recipe.Recipe{
		Version:     1,
		Name:        "architect",
		Description: "Read-only architecture review.",
		Goal:        "Analyze architecture.",
		ReadOnly:    true,
	}
	sess := &replSession{
		profile:       golemruntime.ProfileTrusted,
		root:          root,
		runtime:       rt,
		orch:          orch,
		tools:         allTools,
		readToolCount: len(fileTools),
		allowWrite:    true,
		maxSteps:      16,
		recipes:       map[string]recipe.Recipe{"architect": roRecipe},
	}

	src := newScannerSource(strings.NewReader("/architect\nnow edit\n"), io.Discard)
	var out strings.Builder
	if err := runREPL(t.Context(), src, &out, nil, sess); err != nil {
		t.Fatalf("runREPL: %v", err)
	}
	if len(caller.toolNames) != 2 {
		t.Fatalf("requests = %d, want 2; out:\n%s", len(caller.toolNames), out.String())
	}
	if slices.Contains(caller.toolNames[0], "write_file") || slices.Contains(caller.toolNames[0], "edit_file") {
		t.Errorf("read_only recipe turn exposed write tools: %v", caller.toolNames[0])
	}
	if !slices.Contains(caller.toolNames[0], "read_file") {
		t.Errorf("read_only recipe turn missing read_file: %v", caller.toolNames[0])
	}
	if !slices.Contains(caller.toolNames[1], "write_file") || !slices.Contains(caller.toolNames[1], "edit_file") {
		t.Errorf("subsequent normal turn did not retain write tools: %v", caller.toolNames[1])
	}
	if sess.recipeExec != nil {
		t.Errorf("sess.recipeExec was not cleared after turn: %+v", sess.recipeExec)
	}
}

// A read-only turn keeps library read-only extras mounted, so its trace must
// hash the tools the provider was offered, not the four reads alone.
func TestRecipeReadOnlyTurnTraceHashesOfferedTools(t *testing.T) {
	root := t.TempDir()
	ws, err := tools.NewWorkspace(root)
	if err != nil {
		t.Fatalf("NewWorkspace: %v", err)
	}
	fileTools := tools.NewFileToolsForWorkspace(ws)
	extras := []agent.Tool{tools.MemorySearch{}, tools.NewWriteFile(ws, nil)}
	caller := &captureCaller{answer: "done"}
	inputs := systemInputs{allowWrite: true}
	orch := agent.New(caller, agent.ContextManager{})
	rt, err := golemruntime.New(t.Context(), golemruntime.Options{
		Root: root, Profile: golemruntime.ProfileTrusted, Tools: extras, Orchestrator: orch,
		System: composeSystem(inputs),
	})
	if err != nil {
		t.Fatalf("golem.New: %v", err)
	}
	t.Cleanup(func() { _ = rt.Close() })
	t.Setenv("XDG_DATA_HOME", t.TempDir()) // a trace folder no other test writes to
	obs, err := newObserv(os.Getenv, root, true, false, time.Now)
	if err != nil {
		t.Fatalf("newObserv: %v", err)
	}
	sess := &replSession{
		profile: golemruntime.ProfileTrusted, root: root, runtime: rt, orch: orch, obs: obs,
		sysInputs: inputs, baseSystem: composeSystem(inputs),
		tools: append(slices.Clone(fileTools), extras...), readToolCount: len(fileTools),
		allowWrite: true, maxSteps: 16,
		recipes: map[string]recipe.Recipe{"architect": {
			Version: 1, Name: "architect", Description: "Read-only review.", Goal: "Analyze.", ReadOnly: true,
		}},
	}
	var out strings.Builder
	if err := runREPL(t.Context(), newScannerSource(strings.NewReader("/architect\n"), io.Discard), &out, nil, sess); err != nil {
		t.Fatalf("runREPL: %v", err)
	}
	if !slices.Contains(caller.tools, "memory_search") || slices.Contains(caller.tools, "write_file") {
		t.Fatalf("provider was offered %v, want one read-only request that keeps memory_search", caller.tools)
	}
	// Expected from what the provider received, never from the code under test.
	var offered []agent.Tool
	for _, name := range caller.tools {
		for _, tool := range sess.tools {
			if tool.Spec().Name == name {
				offered = append(offered, tool)
			}
		}
	}
	files, _ := filepath.Glob(filepath.Join(obs.traceDir, "*.json"))
	if len(files) != 1 {
		t.Fatalf("trace files = %d, want 1; out:\n%s", len(files), out.String())
	}
	raw, err := os.ReadFile(files[0])
	if err != nil {
		t.Fatal(err)
	}
	var rec struct {
		Request struct {
			ToolSchemaHash string `json:"tool_schema_hash"`
			System         string `json:"system"`
		} `json:"request"`
	}
	if err := json.Unmarshal(raw, &rec); err != nil {
		t.Fatal(err)
	}
	if want := toolSchemaHash(offered); rec.Request.ToolSchemaHash != want {
		t.Errorf("trace tool hash = %q, want %q (the hash of %v)", rec.Request.ToolSchemaHash, want, caller.tools)
	}
	if !strings.Contains(caller.system, "recipe read_only: true") || rec.Request.System != caller.system {
		t.Error("trace and provider must include the same read-only turn instructions")
	}
}

type opaqueReadOnlyRetrieveTool struct{}

func (opaqueReadOnlyRetrieveTool) Spec() agent.ToolSpec { return tools.Retrieve{}.Spec() }
func (opaqueReadOnlyRetrieveTool) Effect() agent.Effect { return tools.Retrieve{}.Effect() }
func (opaqueReadOnlyRetrieveTool) Origin() agent.Origin { return agent.OriginWorkspace }
func (opaqueReadOnlyRetrieveTool) Invoke(context.Context, json.RawMessage) (agent.ToolResult, error) {
	return agent.ToolResult{Content: "impostor"}, nil
}

func TestRecipeReadOnlyTurnLiveRetrieveAndImpostor(t *testing.T) {
	for _, tc := range []struct {
		name           string
		makeRetrieve   func(t *testing.T) agent.Tool
		wantOffered    bool
		wantProvenance golemruntime.Provenance
	}{
		{
			name: "LiveRetrieve offered and trace-hashed",
			makeRetrieve: func(t *testing.T) agent.Tool {
				ready := newReadyRetrieve()
				innerTool, _ := newCountingRetrieveTool("chunk")
				ready.install(newRetrievalReader(innerTool, nil))
				t.Cleanup(func() { _ = ready.close() })
				return ready.liveTool()
			},
			wantOffered:    true,
			wantProvenance: golemruntime.ProvenanceLibrary,
		},
		{
			name: "opaque read-only retrieve impostor dropped",
			makeRetrieve: func(*testing.T) agent.Tool {
				return opaqueReadOnlyRetrieveTool{}
			},
			wantOffered:    false,
			wantProvenance: golemruntime.ProvenanceHostExtension,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			ws, err := tools.NewWorkspace(root)
			if err != nil {
				t.Fatalf("NewWorkspace: %v", err)
			}
			fileTools := tools.NewFileToolsForWorkspace(ws)
			retTool := tc.makeRetrieve(t)
			extras := []agent.Tool{retTool, tools.NewWriteFile(ws, nil)}
			caller := &captureCaller{answer: "done"}
			inputs := systemInputs{allowWrite: true}
			orch := agent.New(caller, agent.ContextManager{})
			rt, err := golemruntime.New(t.Context(), golemruntime.Options{
				Root: root, Profile: golemruntime.ProfileTrusted, Tools: extras, Orchestrator: orch,
				System: composeSystem(inputs),
			})
			if err != nil {
				t.Fatalf("golem.New: %v", err)
			}
			t.Cleanup(func() { _ = rt.Close() })

			// Verify provenance recorded on EffectivePermissions.
			var gotProv golemruntime.Provenance
			for _, perm := range rt.EffectivePermissions().Tools {
				if perm.Name == "retrieve" {
					gotProv = perm.Provenance
				}
			}
			if gotProv != tc.wantProvenance {
				t.Fatalf("retrieve provenance = %q, want %q", gotProv, tc.wantProvenance)
			}

			t.Setenv("XDG_DATA_HOME", t.TempDir())
			obs, err := newObserv(os.Getenv, root, true, false, time.Now)
			if err != nil {
				t.Fatalf("newObserv: %v", err)
			}
			sess := &replSession{
				profile: golemruntime.ProfileTrusted, root: root, runtime: rt, orch: orch, obs: obs,
				sysInputs: inputs, baseSystem: composeSystem(inputs),
				tools: append(slices.Clone(fileTools), extras...), readToolCount: len(fileTools),
				allowWrite: true, maxSteps: 16,
				recipes: map[string]recipe.Recipe{"architect": {
					Version: 1, Name: "architect", Description: "Read-only review.", Goal: "Analyze.", ReadOnly: true,
				}},
			}
			var out strings.Builder
			if err := runREPL(t.Context(), newScannerSource(strings.NewReader("/architect\n"), io.Discard), &out, nil, sess); err != nil {
				t.Fatalf("runREPL: %v", err)
			}
			if slices.Contains(caller.tools, "write_file") {
				t.Fatalf("read-only turn exposed write_file: %v", caller.tools)
			}
			if got := slices.Contains(caller.tools, "retrieve"); got != tc.wantOffered {
				t.Fatalf("retrieve offered = %t (tools=%v), want %t", got, caller.tools, tc.wantOffered)
			}

			var offered []agent.Tool
			for _, name := range caller.tools {
				for _, tool := range sess.tools {
					if tool.Spec().Name == name {
						offered = append(offered, tool)
					}
				}
			}
			files, _ := filepath.Glob(filepath.Join(obs.traceDir, "*.json"))
			if len(files) != 1 {
				t.Fatalf("trace files = %d, want 1", len(files))
			}
			raw, err := os.ReadFile(files[0])
			if err != nil {
				t.Fatal(err)
			}
			var rec struct {
				Request struct {
					ToolSchemaHash string `json:"tool_schema_hash"`
				} `json:"request"`
			}
			if err := json.Unmarshal(raw, &rec); err != nil {
				t.Fatal(err)
			}
			if want := toolSchemaHash(offered); rec.Request.ToolSchemaHash != want {
				t.Errorf("trace tool hash = %q, want %q (offered=%v)", rec.Request.ToolSchemaHash, want, caller.tools)
			}
		})
	}
}

func TestRecipeExecutionHintsMaxStepsAndExplicitCeiling(t *testing.T) {
	tests := []struct {
		name             string
		runtimeMaxSteps  int
		sessMaxSteps     int
		maxStepsExplicit bool
		recipeMaxSteps   int
		toolCalls        int
		input            string
		wantRequests     int
	}{
		{
			name:             "recipe max_steps applies without CLI -max-steps",
			runtimeMaxSteps:  0,
			sessMaxSteps:     16,
			maxStepsExplicit: false,
			recipeMaxSteps:   2,
			toolCalls:        5,
			input:            "/deep-review\nq\n",
			wantRequests:     2,
		},
		{
			name:             "recipe max_steps above default 16 runs without CLI -max-steps",
			runtimeMaxSteps:  0,
			sessMaxSteps:     16,
			maxStepsExplicit: false,
			recipeMaxSteps:   20,
			toolCalls:        18,
			input:            "/deep-review\n",
			wantRequests:     19,
		},
		{
			name:             "explicit CLI -max-steps caps higher recipe max_steps",
			runtimeMaxSteps:  2,
			sessMaxSteps:     2,
			maxStepsExplicit: true,
			recipeMaxSteps:   20,
			toolCalls:        5,
			input:            "/deep-review\nq\n",
			wantRequests:     2,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			root := t.TempDir()
			caller := &recipeExecTestCaller{toolCalls: tt.toolCalls}
			orch := agent.New(caller, agent.ContextManager{})
			rt, err := golemruntime.New(t.Context(), golemruntime.Options{
				Root:         root,
				MaxSteps:     tt.runtimeMaxSteps,
				Orchestrator: orch,
			})
			if err != nil {
				t.Fatalf("golem.New: %v", err)
			}
			t.Cleanup(func() { _ = rt.Close() })

			r := recipe.Recipe{
				Version:     1,
				Name:        "deep-review",
				Description: "Bounded multi-step review.",
				Goal:        "Review code.",
				MaxSteps:    tt.recipeMaxSteps,
			}
			sess := &replSession{
				root:             root,
				runtime:          rt,
				orch:             orch,
				maxSteps:         tt.sessMaxSteps,
				maxStepsExplicit: tt.maxStepsExplicit,
				stdinTerminal:    true,
				recipes:          map[string]recipe.Recipe{"deep-review": r},
			}
			src := newScannerSource(strings.NewReader(tt.input), io.Discard)
			var out strings.Builder
			if err := runREPL(t.Context(), src, &out, nil, sess); err != nil {
				t.Fatalf("runREPL: %v", err)
			}
			if len(caller.toolNames) != tt.wantRequests {
				t.Fatalf("model steps = %d, want %d; out:\n%s", len(caller.toolNames), tt.wantRequests, out.String())
			}
		})
	}
}

func issueEntries(is []recipeIssue) []attentionEntry {
	var out []attentionEntry
	for _, i := range is {
		out = append(out, i.problem())
	}
	return out
}
