package main

import (
	"context"
	"path/filepath"
	"regexp"
	"time"
	"unicode/utf8"

	"github.com/kstruzzieri/go-llm/projectcontext"
)

// fenceSentinel matches a triple-angle-bracket fence lead (<<< or >>>) immediately
// followed by either injected-context sentinel, PROJECT_CONTEXT or GIT_CONTEXT
// (#354), case-insensitively. neutralizeFence inserts a space at the match so
// untrusted content cannot reproduce EITHER block's real open or close marker —
// including a forged, partial, or case-varied open marker that does not match
// the full open constant verbatim. One regex serves both blocks so a project
// file cannot forge a Git boundary and a branch name cannot forge a project one.
var fenceSentinel = regexp.MustCompile(`(?i)(<<<|>>>)(PROJECT_CONTEXT|GIT_CONTEXT|WORKSPACE_SKILL)`)

// configDirBase resolves the per-user config base ($XDG_CONFIG_HOME if absolute,
// else $HOME/.config). A relative XDG_CONFIG_HOME is ignored; a relative or
// missing HOME with no usable XDG is an error. Mirrors session.go's dataDirBase
// but for config rather than data.
func configDirBase(getenv func(string) string) (string, error) {
	fail := func(why string) (string, error) { return "", &configDirError{why: why} }
	dir := getenv("XDG_CONFIG_HOME")
	relativeXDG := dir != "" && !filepath.IsAbs(dir)
	if relativeXDG {
		dir = ""
	}
	if dir == "" {
		home := getenv("HOME")
		if home == "" {
			if relativeXDG {
				return fail("XDG_CONFIG_HOME is relative and HOME unset")
			}
			return fail("HOME and XDG_CONFIG_HOME unset")
		}
		if !filepath.IsAbs(home) {
			return fail("HOME is relative")
		}
		dir = filepath.Join(home, ".config")
	}
	return dir, nil
}

// configDirError is configDirBase's refusal: golem has no absolute config
// folder. why names the variables at fault. Error() is the text the untyped
// error had; it has no cause to unwrap (#917).
type configDirError struct{ why string }

func (e *configDirError) Error() string { return "golem: cannot locate config dir (" + e.why + ")" }

// humanFacts is mode-neutral, as dataPathError's: it prints in the REPL and
// in -p's preflight before golem knows which mode it is in.
func (e *configDirError) humanFacts() []string {
	return []string{"the config folder could not be found (" + e.why + ")",
		"set HOME or XDG_CONFIG_HOME to an absolute path, then run golem again"}
}

// neutralizeFence defangs any fence sentinel inside untrusted content so a project
// file or repository string cannot close an injected block early or forge a new
// boundary. It matches on the lead sentinel (<<<PROJECT_CONTEXT / >>>PROJECT_CONTEXT
// and <<<GIT_CONTEXT / >>>GIT_CONTEXT, case-insensitive) and inserts a space,
// breaking the literal marker the model keys on. A space-inserted replacement is
// sufficient: the model never needs to reconstruct the original bytes.
func neutralizeFence(s string) string {
	return fenceSentinel.ReplaceAllString(s, "$1 $2")
}

func truncateProjectContextPrefix(s string, maxBytes int) string {
	if maxBytes <= 0 {
		return ""
	}
	if len(s) <= maxBytes {
		return s
	}
	end := maxBytes
	for end > 0 && !utf8.RuneStart(s[end]) {
		end-- // back up to a UTF-8 rune boundary so we never emit a split rune
	}
	return s[:end]
}

// projectContextMaxBytes bounds the AGGREGATE rendered document body golem injects
// into the system prompt on every turn (across all discovered docs combined). It is
// a Golem-side prompt-injection budget, distinct from — and tighter than — the
// library's per-file default: project context ships as System on every turn, so an
// oversized AGENTS.md must not crowd out history, retrieval, and tool observations.
const projectContextMaxBytes = 16 * 1024

const projectContextLoadTimeout = 2 * time.Second

// projectContextSnapshot holds the complete discovered project-context
// document set alongside workspace Agent Skills and any skill diagnostics.
type projectContextSnapshot struct {
	docs            []projectcontext.Document
	skills          []projectcontext.Skill
	skillCollisions []skillCollision
	skillIssues     []skillIssue
	invalidSkills   map[string]skillIssue
	skillsRootIssue *skillIssue
}

// loadProjectContextDocs discovers the bounded project-context documents for
// the workspace at root plus the per-user global config dir. Exact consent needs
// the complete candidate set, so config discovery and selected-file reads are strict.
func loadProjectContextDocs(ctx context.Context, root string, getenv func(string) string) ([]projectcontext.Document, error) {
	base, err := configDirBase(getenv)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, projectContextLoadTimeout)
	defer cancel()
	loader := &projectcontext.Loader{
		WorkspaceRoot: root,
		GlobalDir:     filepath.Join(base, "golem"),
		// Retain only a bounded prefix while hashing the complete file.
		MaxBytes: projectContextMaxBytes,
		Strict:   true,
	}
	return loader.Load(ctx)
}

// loadProjectContextSnapshot discovers project-context documents and immediate
// workspace Agent Skills under one cooperative deadline so /trust binds both.
func loadProjectContextSnapshot(ctx context.Context, root string, getenv func(string) string) (projectContextSnapshot, error) {
	base, err := configDirBase(getenv)
	if err != nil {
		return projectContextSnapshot{}, err
	}
	ctx, cancel := context.WithTimeout(ctx, projectContextLoadTimeout)
	defer cancel()
	loader := &projectcontext.Loader{
		WorkspaceRoot: root,
		GlobalDir:     filepath.Join(base, "golem"),
		MaxBytes:      projectContextMaxBytes,
		Strict:        true,
	}
	docs, err := loader.Load(ctx)
	if err != nil {
		return projectContextSnapshot{}, err
	}
	rawSkills, rawProblems, err := projectcontext.LoadSkills(ctx, root)
	if err != nil {
		return projectContextSnapshot{}, err
	}
	skills, collisions, issues, invalid, rootIssue := partitionWorkspaceSkills(rawSkills, rawProblems)
	return projectContextSnapshot{
		docs:            docs,
		skills:          skills,
		skillCollisions: collisions,
		skillIssues:     issues,
		invalidSkills:   invalid,
		skillsRootIssue: rootIssue,
	}, nil
}
