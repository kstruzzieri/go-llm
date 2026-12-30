package main

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"unicode/utf8"

	"github.com/kstruzzieri/go-llm/internal/golemmeta"
	"github.com/kstruzzieri/go-llm/internal/mcpstdio"
	"github.com/kstruzzieri/go-llm/recipe"
)

// Keep this list in agreement with dispatchSlash's command switch. Recipe
// lookup stays in its default clause so built-ins always retain precedence.
var recipeReservedCommands = golemmeta.ReservedSlashCommands()

// recipeContextSeparator joins an expanded goal and its nonempty context into
// the ONE user message; the byte check in invokeRecipe counts it once.
const recipeContextSeparator = "\n\n"

// recipeInvocationHint carries only routing metadata across slash dispatch.
// Copying the hint prevents a later catalog edit from changing an invocation.
type recipeInvocationHint struct {
	command string
	hint    recipe.ModelHint
}

// recipeExecutionHint carries optional per-turn execution guardrails across
// slash dispatch (#945).
type recipeExecutionHint struct {
	readOnly bool
	maxSteps int
}

// discoverRecipes is dir's catalog and a diagnostic line per problem
// candidate, as /recipes reload prints them.
func discoverRecipes(dir string) (map[string]recipe.Recipe, []string, error) {
	catalog, problems, err := scanRecipes(dir)
	var diagnostics []string
	for _, p := range problems {
		diagnostics = append(diagnostics, p.line())
	}
	return catalog, diagnostics, err
}

// recipeProblem is one problem candidate: the collision when its name is a
// built-in command's (a duplicate included), else its problem.
type recipeProblem struct {
	collision *recipeCollision
	issue     recipeIssue
}

// line is /recipes reload's line for p: startup's headline for the same
// problem, never the recipe package's or the OS's text (#917). A collision's
// headline names only the command, so the line adds its file, as the line
// before #917 did: two files can claim one built-in name.
func (p recipeProblem) line() string {
	if c := p.collision; c != nil {
		return "recipes: " + partsText(parts(c.problem().headline, " (", field(filepath.Base(c.file)), ")"))
	}
	return "recipes: " + partsText(p.issue.problem().headline)
}

// recipeIssueKind is a recipe problem that is not a collision (rows
// B16-B18).
type recipeIssueKind int

const (
	recipeNoLocation       recipeIssueKind = iota + 1 // B16: no config folder
	recipeFolderUnreadable                            // B17: the folder could not be read
	recipeInvalid                                     // B18: not a valid recipe
	recipeNotRegular                                  // B18: not a regular file
	recipeDuplicate                                   // B18: another recipe has its name
	recipeUnreadable                                  // B18: the file could not be read
)

// recipeIssue is a recipe problem as facts: path is the file or the folder,
// name the name a duplicate shares, detail safeCause's words.
type recipeIssue struct {
	kind   recipeIssueKind
	path   string
	name   string
	detail string
}

// recipeLocationFix is B16's repair on goos: the variable os.UserConfigDir
// reads there, %AppData% on Windows and $HOME (or $XDG_CONFIG_HOME on other
// Unix systems) elsewhere.
func recipeLocationFix(goos string) []textPart {
	if goos == "windows" {
		return parts("set ", keep("AppData"), " to an absolute path, then run golem again")
	}
	return parts("set ", keep("HOME"), " (or ", keep("XDG_CONFIG_HOME"), " on Linux) to an absolute path, then run golem again")
}

// problem is the needs-attention entry for r.
func (r recipeIssue) problem() attentionEntry {
	path := cleanPart(shortHome(r.path))
	switch r.kind {
	case recipeNoLocation:
		return attentionEntry{headline: parts("recipes are off: golem could not find its config folder"),
			consequence: "Golem works without recipes.",
			fix:         recipeLocationFix(runtime.GOOS)}
	case recipeFolderUnreadable:
		return attentionEntry{headline: parts("recipes are off: ", path, " could not be read"),
			consequence: "Golem works without recipes.", fix: parts("check ", path, ", then ", keep("/recipes reload")), detail: r.detail}
	}
	why := parts("it is not a valid recipe")
	switch r.kind {
	case recipeNotRegular:
		why = parts("it is not a regular file")
	case recipeDuplicate:
		why = parts("another recipe is named ", field("/"+r.name))
	case recipeUnreadable:
		why = parts("it could not be read")
	}
	return attentionEntry{headline: parts("recipe ", field(filepath.Base(r.path)), " was not loaded: ", why),
		consequence: "Golem works without it.", fix: parts("fix ", path, ", then ", keep("/recipes reload")), detail: r.detail}
}

func scanRecipes(dir string) (map[string]recipe.Recipe, []recipeProblem, error) {
	catalog := make(map[string]recipe.Recipe)
	entries, err := os.ReadDir(dir)
	if errors.Is(err, os.ErrNotExist) {
		return catalog, nil, nil
	}
	if err != nil {
		return nil, nil, err
	}
	reserved := make(map[string]bool, len(recipeReservedCommands))
	for _, command := range recipeReservedCommands {
		reserved[strings.TrimPrefix(command, "/")] = true
	}
	// ReadDir sorts candidates. Keep diagnostics in that order, even when the
	// second claimant reveals a duplicate after the first file was validated.
	type candidate struct {
		filename string
		r        recipe.Recipe
		bad      bool
		kind     recipeIssueKind
		detail   string
	}
	var candidates []candidate
	claims := make(map[string]int)
	for _, entry := range entries {
		if !strings.HasSuffix(entry.Name(), ".recipe.json") {
			continue
		}
		c := candidate{filename: entry.Name()}
		path := filepath.Join(dir, entry.Name())
		info, err := os.Lstat(path)
		switch {
		case err != nil:
			c.bad, c.kind, c.detail = true, recipeUnreadable, safeCause(err)
		case info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular():
			c.bad, c.kind = true, recipeNotRegular
		default:
			c.r, err = recipe.Load(path)
			if err != nil {
				c.bad, c.kind = true, recipeInvalid
				// A stat or open failure is the file's access, not its JSON.
				if pe := (*fs.PathError)(nil); errors.As(err, &pe) {
					c.kind, c.detail = recipeUnreadable, safeCause(err)
				}
			} else {
				claims[c.r.Name]++
				if reserved[c.r.Name] {
					c.bad = true
				} else if err := recipe.ValidateTemplates(c.r); err != nil {
					c.bad, c.kind = true, recipeInvalid
				}
			}
		}
		candidates = append(candidates, c)
	}
	var problems []recipeProblem
	for _, c := range candidates {
		if c.r.Name != "" && claims[c.r.Name] > 1 {
			c.bad, c.kind = true, recipeDuplicate
		}
		if !c.bad {
			catalog[c.r.Name] = c.r
			continue
		}
		p := recipeProblem{issue: recipeIssue{kind: c.kind, path: filepath.Join(dir, c.filename), name: c.r.Name, detail: c.detail}}
		if reserved[c.r.Name] {
			p.collision = &recipeCollision{name: c.r.Name, file: filepath.Join(dir, c.filename)}
		}
		problems = append(problems, p)
	}
	return catalog, problems, nil
}

// recipeCollision is a recipe whose name is a built-in command's: the name
// and the recipe file's path.
type recipeCollision struct{ name, file string }

// problem is the startup needs-attention entry for c.
func (c recipeCollision) problem() attentionEntry {
	return attentionEntry{
		headline:    parts("recipe ", field("/"+c.name), " clashes with a built-in command"),
		consequence: "Golem works; the recipe cannot run.",
		fix:         parts(`change "name" in `, cleanPart(shortHome(c.file)), ", then run ", keep("/recipes reload")),
	}
}

// loadRecipes loads the startup catalog into sess, with its problems for the
// startup view and /status to count: the recipes named like built-in
// commands (collisions) and every other one, a folder golem has no name for
// or cannot read included. It prints nothing; /recipes reload prints every
// diagnostic.
func loadRecipes(sess *replSession) {
	if sess.commandsDir == "" {
		sess.recipeIssues = []recipeIssue{{kind: recipeNoLocation}}
		return
	}
	catalog, problems, err := scanRecipes(sess.commandsDir)
	if err != nil {
		sess.recipeIssues = []recipeIssue{{kind: recipeFolderUnreadable, path: sess.commandsDir, detail: safeCause(err)}}
		return
	}
	sess.recipes = catalog
	sess.collisions, sess.recipeIssues = splitRecipeProblems(problems)
}

// splitRecipeProblems is problems' collisions and their other problems.
func splitRecipeProblems(problems []recipeProblem) (collisions []recipeCollision, issues []recipeIssue) {
	for _, p := range problems {
		if p.collision != nil {
			collisions = append(collisions, *p.collision)
		} else {
			issues = append(issues, p.issue)
		}
	}
	return collisions, issues
}

func handleRecipes(out io.Writer, sess *replSession, fields []string) {
	if len(fields) == 1 {
		dir := gitContextText(sess.commandsDir)
		if dir == "" {
			dir = "directory unavailable"
		}
		_, _ = fmt.Fprintf(out, "recipes: %s\n", dir)
		if len(sess.recipes) == 0 {
			_, _ = fmt.Fprintln(out, "  (no recipe commands loaded)")
		} else {
			printRecipeEntries(out, sess.recipes)
		}
		return
	}
	if len(fields) != 2 || fields[1] != "reload" {
		_, _ = fmt.Fprintln(out, "usage: /recipes [reload]")
		return
	}
	if sess.commandsDir == "" {
		_, _ = fmt.Fprintln(out, "recipes: reload failed; previous commands kept: directory unavailable")
		return
	}
	catalog, problems, err := scanRecipes(sess.commandsDir)
	if err != nil {
		// scanRecipes fails only on os.ReadDir: the line names the folder
		// and the errno words, never the folder's path (#917).
		_, _ = fmt.Fprintln(out, "recipes: reload failed; previous commands kept: "+withErrno("the recipe folder could not be read", err))
		return
	}
	sess.recipes = catalog
	// /status's recipe problems are the reloaded set; a failed reload keeps
	// them.
	sess.collisions, sess.recipeIssues = splitRecipeProblems(problems)
	for _, p := range problems {
		_, _ = fmt.Fprintln(out, p.line())
	}
	_, _ = fmt.Fprintf(out, "recipes: reloaded (%s available)\n", plural(len(catalog), "command", "commands"))
}

func recipeUsage(r recipe.Recipe) string {
	usage := "/" + r.Name
	for _, input := range r.Inputs {
		if input.Default == nil {
			usage += " <" + input.Name + ">"
		} else {
			usage += " [" + input.Name + "]"
		}
	}
	return usage
}

func printRecipeEntries(out io.Writer, catalog map[string]recipe.Recipe) {
	names := make([]string, 0, len(catalog))
	for name := range catalog {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		r := catalog[name]
		_, _ = fmt.Fprintf(out, "  %s - %s\n", recipeUsage(r), gitContextText(r.Description))
	}
}

func bindPositionalArgs(inputs []recipe.Input, argv []string) (map[string]string, error) {
	if len(argv) > len(inputs) {
		return nil, &recipeUsageError{fmt.Sprintf("too many arguments (want at most %d)", len(inputs))}
	}
	values := make(map[string]string, len(argv))
	for i, value := range argv {
		values[inputs[i].Name] = value
	}
	return values, nil
}

// recipeUsageError is an invocation golem refused itself: reason is golem's
// own words. Error() is the text the untyped error had; it has no cause to
// unwrap (#917).
type recipeUsageError struct{ reason string }

func (e *recipeUsageError) Error() string { return "recipe: " + e.reason }

func (e *recipeUsageError) humanFacts() []string { return []string{e.reason} }

// recipeInputsMismatchText is an invocation the argument parser or the recipe
// package refused: their text is untyped, so it is not shown (#917, K3).
const recipeInputsMismatchText = "the recipe's inputs did not match; run /recipes to see them"

func invokeRecipe(out io.Writer, sess *replSession, r recipe.Recipe, line, command string) string {
	fail := func(err error) string {
		_, _ = fmt.Fprintln(out, "recipe: "+describeFailure(err).line(recipeInputsMismatchText))
		_, _ = fmt.Fprintf(out, "usage: %s\n", recipeUsage(r))
		for _, input := range r.Inputs {
			required := "required"
			if input.Default != nil {
				required = "optional"
			}
			_, _ = fmt.Fprintf(out, "  %s: %s (%s)\n", input.Name, gitContextText(input.Description), required)
		}
		return ""
	}
	if !utf8.ValidString(line) {
		return fail(&recipeUsageError{"invocation contains invalid UTF-8"})
	}
	argv, err := mcpstdio.ParseCommand(strings.TrimPrefix(line, command))
	if err != nil {
		return fail(fmt.Errorf("recipe: %w", err))
	}
	values, err := bindPositionalArgs(r.Inputs, argv)
	if err != nil {
		return fail(err)
	}
	expanded, err := recipe.ExpandAll(r, values, maxGoalBytes)
	if err != nil {
		return fail(err)
	}
	goal, expandedContext := expanded.Goal, expanded.Context
	separatorBytes := 0
	if expandedContext != "" {
		separatorBytes = len(recipeContextSeparator)
	}
	if len(goal)+len(expandedContext)+separatorBytes > maxGoalBytes {
		return fail(&recipeUsageError{fmt.Sprintf("expanded message exceeds %d bytes", maxGoalBytes)})
	}
	if expandedContext != "" {
		goal += recipeContextSeparator + expandedContext
	}
	if !utf8.ValidString(goal) {
		return fail(&recipeUsageError{"expanded message contains invalid UTF-8"})
	}
	if strings.TrimSpace(goal) == "" {
		return fail(&recipeUsageError{"expanded message is blank"})
	}
	for _, c := range expanded.Criteria {
		if !utf8.ValidString(c.Text) {
			return fail(&recipeUsageError{"expanded criterion contains invalid UTF-8"})
		}
		if strings.TrimSpace(c.Text) == "" {
			return fail(&recipeUsageError{"expanded criterion text is blank"})
		}
	}
	if r.ModelHint != nil {
		sess.recipeHint = &recipeInvocationHint{command: command, hint: *r.ModelHint}
	}
	if r.ReadOnly || r.MaxSteps > 0 {
		sess.recipeExec = &recipeExecutionHint{
			readOnly: r.ReadOnly,
			maxSteps: r.MaxSteps,
		}
	}
	if len(expanded.Criteria) > 0 {
		sess.recipeCriteria = expanded.Criteria
	}
	return goal
}

func printUnknownCommand(out io.Writer, sess *replSession, command string) {
	_, _ = fmt.Fprintf(out, "unknown command: %s (try /help)\n", gitContextText(command))
	names := append([]string(nil), recipeReservedCommands...)
	for name := range sess.recipes {
		names = append(names, "/"+name)
	}
	if sess != nil && sess.projectContext != nil && sess.projectContext.trusted(sess.grants) {
		for _, sk := range sess.unshadowedWorkspaceSkills() {
			names = append(names, "/"+sk.Name)
		}
	}
	sort.Strings(names)
	var matches []string
	for _, name := range names {
		if strings.HasPrefix(name, command) {
			matches = append(matches, name)
		}
	}
	if len(matches) == 0 {
		_, _ = fmt.Fprintln(out, "available commands:")
		matches = names
	} else {
		_, _ = fmt.Fprintln(out, "matching commands:")
	}
	for _, name := range matches {
		_, _ = fmt.Fprintf(out, "  %s\n", name)
	}
}
