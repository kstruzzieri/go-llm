package main

import (
	"errors"
	"path/filepath"
	"slices"
	"strings"

	"github.com/kstruzzieri/go-llm/fingerprint"
	"github.com/kstruzzieri/go-llm/internal/datadir"
	"github.com/kstruzzieri/go-llm/internal/pathguard"
)

// The modes an ignored flag is ignored by, as the problems name them.
const (
	modeTask      = "task mode"
	modePlanning  = "planning mode"
	modeOneShot   = "-p"
	modeNoSession = "-no-session" // A9 only: sessions are off by flag, not by mode
)

// ignoredKind is the row (#857 A1-A10) of a flag a mode ignored.
type ignoredKind int

const (
	ignoredSession            ignoredKind = iota + 1 // A1: -session/-fresh in task or planning mode
	ignoredFeedback                                  // A2: -feedback in task or planning mode
	ignoredTrace                                     // A3: -trace/-telemetry in task or planning mode
	ignoredGrounding                                 // A4: -grounding in task or planning mode
	ignoredThink                                     // A5: -think in planning mode
	ignoredAgentMemoryMode                           // A6: -agent-memory in task or planning mode
	ignoredApproval                                  // A7: -allow-write/-allow-exec under -p
	ignoredScratch                                   // A8: -scratch under -p, with A7
	ignoredAgentMemorySession                        // A9: -agent-memory without a session
	ignoredFeedbackNoRag                             // A10: -feedback with -no-rag
)

// ignoredFlags is flags the user passed that a mode ignored. mode is the mode
// the entry names (modeTask, modePlanning, modeOneShot, or modeNoSession for
// A9; unset for A10); flags are the asked flags the entry names, in order; mounted, for A7,
// is the gated tools -allow-tool mounted after both filters.
type ignoredFlags struct {
	mode    string
	flags   []string
	kind    ignoredKind
	mounted []string
}

// flagParts is flags joined "A and B", each kept whole.
// ponytail: every row names at most two flags.
func flagParts(flags []string) []textPart {
	var out []textPart
	for i, f := range flags {
		if i > 0 {
			out = append(out, plain(" and "))
		}
		out = append(out, keep(f))
	}
	return out
}

// problem is the needs-attention entry for i, copy as #857 rows A1-A10.
func (i ignoredFlags) problem() attentionEntry {
	names := flagParts(i.flags)
	verb := " was ignored"
	if len(i.flags) > 1 {
		verb = " were ignored"
	}
	drop := parts("drop ", names)
	switch i.kind {
	case ignoredSession:
		c := "Task mode records its work in its proof pack, not a session."
		if i.mode == modePlanning {
			c = "Planning mode records its work in the locked plan, not a session."
		}
		return attentionEntry{headline: parts(names, verb+": "+i.mode+" keeps no session"), consequence: c, fix: drop}
	case ignoredFeedback:
		return attentionEntry{headline: parts("-feedback was ignored: " + i.mode + " does not rank retrieval"),
			consequence: "Golem works without feedback ranking.", fix: drop}
	case ignoredTrace:
		sinks := "The trace and telemetry sinks open"
		if len(i.flags) == 1 {
			sinks = "The " + strings.TrimPrefix(i.flags[0], "-") + " sink opens"
		}
		activity := "task activity"
		if i.mode == modePlanning {
			activity = "planning activity"
		}
		return attentionEntry{headline: parts(names, verb+" for "+i.mode+"'s work"),
			consequence: sinks + ", but " + activity + " is not recorded there.", fix: drop}
	case ignoredGrounding:
		return attentionEntry{headline: parts("-grounding was ignored: " + i.mode + " runs no answer turns"),
			consequence: "Nothing is checked against retrieved evidence.", fix: drop}
	case ignoredThink:
		return attentionEntry{headline: parts("-think was ignored: the planner turns thinking off"),
			consequence: "The plan is written without extended thinking.", fix: drop}
	case ignoredAgentMemoryMode:
		return attentionEntry{headline: parts("-agent-memory was ignored: " + i.mode + " keeps no memory"),
			consequence: "Golem works without agent memory.", fix: drop}
	case ignoredApproval:
		return i.approvalProblem(names, verb)
	case ignoredScratch:
		return attentionEntry{headline: parts("-scratch was ignored: it needs an interactive -allow-exec"),
			consequence: "Command output is not kept as scratch artifacts.",
			fix:         parts("run golem interactively with ", keep("-allow-exec -scratch"))}
	case ignoredAgentMemorySession:
		if i.mode == modeOneShot {
			return attentionEntry{headline: parts("-agent-memory was ignored: -p keeps no session"),
				consequence: "Golem works without agent memory.",
				fix:         parts("run golem interactively with ", keep("-agent-memory"), ", or drop it")}
		}
		return attentionEntry{headline: parts("-agent-memory was ignored: -no-session turns sessions off"),
			consequence: "Golem works without agent memory.",
			fix:         parts("drop ", keep("-no-session"), ", or drop ", keep("-agent-memory"))}
	case ignoredFeedbackNoRag:
		return attentionEntry{headline: parts("-feedback was ignored: -no-rag turns off the retrieval it ranks"),
			consequence: "Golem works without feedback ranking.",
			fix:         parts("drop ", keep("-no-rag"), ", or drop ", names)}
	}
	panic("ignoredFlags: unknown kind")
}

// approvalProblem is row A7: the consequence names what -allow-tool mounted,
// else the tool kinds the asked flags would have mounted.
func (i ignoredFlags) approvalProblem(names []textPart, verb string) attentionEntry {
	write, exec := false, false
	for _, f := range i.flags {
		write = write || f == "-allow-write"
		exec = exec || f == "-allow-exec"
	}
	var c string
	switch {
	case len(i.mounted) > 0:
		c = "Read tools stay mounted, plus the tools named by -allow-tool: " + strings.Join(i.mounted, ", ") + "."
	case write && exec:
		c = "Read tools stay mounted; no write or command tools are."
	case write:
		c = "Read tools stay mounted; no write tools are."
	default:
		c = "Read tools stay mounted; no command tools are."
	}
	example := "-allow-tool write_file"
	if !write {
		example = "-allow-tool start_command"
	}
	return attentionEntry{
		headline:    parts(names, verb+": -p cannot ask for approval"),
		consequence: c,
		fix:         parts("name tools with ", keep("-allow-tool"), " (for example ", keep(example), "), or run golem interactively with ", names),
	}
}

// agentflowIgnored is what task and planning mode ignore of asked (rows
// A1-A4 and A6, plus A5 in planning mode), named for mode.
func agentflowIgnored(asked flags, mode string) []ignoredFlags {
	var out []ignoredFlags
	add := func(k ignoredKind, flags ...string) {
		out = append(out, ignoredFlags{mode: mode, kind: k, flags: flags})
	}
	var session, sinks []string
	if asked.sessionID != "" {
		session = append(session, "-session")
	}
	if asked.fresh {
		session = append(session, "-fresh")
	}
	if asked.trace {
		sinks = append(sinks, "-trace")
	}
	if asked.telemetry {
		sinks = append(sinks, "-telemetry")
	}
	if len(session) > 0 {
		add(ignoredSession, session...)
	}
	if asked.feedback {
		add(ignoredFeedback, feedbackFlags(asked)...)
	}
	if len(sinks) > 0 {
		add(ignoredTrace, sinks...)
	}
	if asked.grounding {
		add(ignoredGrounding, "-grounding")
	}
	if mode == modePlanning && asked.think != "" {
		add(ignoredThink, "-think")
	}
	if asked.agentMemory {
		add(ignoredAgentMemoryMode, "-agent-memory")
	}
	return out
}

// feedbackFlags is -feedback, and -feedback-db when asked.
func feedbackFlags(asked flags) []string {
	if asked.feedbackDB != "" {
		return []string{"-feedback", "-feedback-db"}
	}
	return []string{"-feedback"}
}

// feedbackIgnoredByNoRag is row A10: -feedback with -no-rag outside task and
// planning mode, where feedback has no retrieval to rank and never opens.
func feedbackIgnoredByNoRag(asked flags) *ignoredFlags {
	if !asked.feedback || !asked.noRag || agentflowMode(asked) {
		return nil
	}
	return &ignoredFlags{kind: ignoredFeedbackNoRag, flags: feedbackFlags(asked)}
}

// storeFeature is a feature that keeps its state in golem's data directory,
// in the order a data-directory entry lists it (#857 B1-B11).
type storeFeature int

const (
	featureSessions storeFeature = iota + 1
	featureMemory
	featureAgentMemory
	featureFeedback
	featureAutoIndex
	featureMCPPins
	featureHistory
	featureEditDrafts
	// The capability store is never off: its results last for the run
	// (memory-only), are not saved (disabled), or it may be damaged (its
	// prune failed).
	featureCapMemoryOnly
	featureCapDisabled
	featureCapPrune
)

// storeFeatureText is each feature's words, whether they are plural, and the
// consequence its entry states.
var storeFeatureText = map[storeFeature]struct {
	words       string
	plural      bool
	consequence string
}{
	featureSessions:      {"saved sessions", true, "Golem works; this session is not saved."},
	featureMemory:        {"memory", false, "/remember and memory_search are unavailable."},
	featureAgentMemory:   {"agent memory", false, "Golem works without agent memory."},
	featureFeedback:      {"behavioral feedback", false, "Golem works without feedback ranking."},
	featureAutoIndex:     {"the automatic workspace index", false, "Golem uses file and search tools instead."},
	featureMCPPins:       {"MCP pins", true, "Golem works without MCP servers."},
	featureHistory:       {"saved goal history", false, "Arrow-key recall keeps this session's goals only."},
	featureEditDrafts:    {"/edit drafts", true, "Golem works; /edit does not."},
	featureCapMemoryOnly: {"capability check results last for this run only", false, "Check results are not kept after this run."},
	featureCapDisabled:   {"capability checks are not saved", false, "Golem relies on declared capabilities."},
	featureCapPrune:      {"the capability store", false, "Golem keeps using it."},
}

// storeCause is what failed: the data directory (shared by every store in
// it) or one store's own stage.
type storeCause int

const (
	storeOpen          storeCause = iota + 1 // the store could not be opened
	storeNoDataDir                           // B1: datadir.ErrNoDataDir
	storeDataDirInside                       // B2: the data directory is inside the workspace
	storeFileInside                          // B2b: one store file resolves inside the workspace
	storeSchema                              // opened, its schema could not be updated
	storeSecure                              // opened, its permissions could not be secured
	storeKeys                                // B6: existing signing keys could not be opened
	storeKeysCreate                          // B6: new signing keys could not be created
	storeFlagInside                          // B8: an explicit -feedback-db inside the workspace
)

// storeIssue is one feature's store failure, as facts: no error survives.
// resource is the failed file or folder ("" when there is none to name);
// detail is safeCause's words.
type storeIssue struct {
	feature  storeFeature
	cause    storeCause
	resource string
	detail   string
}

// storeStageError carries the stage at which an opened store failed, keeping
// the error's text and chain.
type storeStageError struct {
	stage storeCause
	err   error
}

func (e *storeStageError) Error() string { return e.err.Error() }
func (e *storeStageError) Unwrap() error { return e.err }

// storeIssueFor classifies err, a failure of feature's store at path. A
// missing data directory and one inside the workspace are the shared causes
// (B1, B2); a path guard refusal with the data directory outside means the
// store's own file resolves inside (B2b). Anything else failed to open, or at
// the stage a storeStageError names.
func storeIssueFor(getenv func(string) string, root string, feature storeFeature, path string, err error) storeIssue {
	switch {
	case errors.Is(err, datadir.ErrNoDataDir):
		return storeIssue{feature: feature, cause: storeNoDataDir}
	case errors.Is(err, pathguard.ErrInsideRoot):
		// The golem folder, not the base: a workspace that is the golem
		// folder holds every store too.
		if base, berr := dataDirBase(getenv); berr == nil {
			if dir := filepath.Join(base, "golem"); errors.Is(validatePathOutsideWorkspace(dir, root), pathguard.ErrInsideRoot) {
				return storeIssue{feature: feature, cause: storeDataDirInside, resource: dir}
			}
		}
		return storeIssue{feature: feature, cause: storeFileInside, resource: path}
	}
	si := storeIssue{feature: feature, cause: storeOpen, resource: path, detail: safeCause(err)}
	if se := (*storeStageError)(nil); errors.As(err, &se) {
		si.cause = se.stage
	}
	return si
}

// storeGroup is the issues one entry draws, at index at of view.problems.
type storeGroup struct {
	at     int
	issues []storeIssue
}

// addStore records si: a failure that shares a recorded entry's resource and
// repair joins it, redrawn in its slot; any other is a new entry. The zero
// issue is no failure.
func (v *startupView) addStore(si storeIssue) {
	if si.feature == 0 {
		return
	}
	if si.resource != "" || si.cause == storeNoDataDir {
		for i := range v.stores {
			if g := &v.stores[i]; g.issues[0].cause == si.cause && g.issues[0].resource == si.resource {
				g.issues = append(g.issues, si)
				v.problems[g.at] = storeEntry(g.issues)
				return
			}
		}
	}
	v.stores = append(v.stores, storeGroup{at: len(v.problems), issues: []storeIssue{si}})
	v.problems = append(v.problems, storeEntry([]storeIssue{si}))
}

// storeEntry is the needs-attention entry for g, issues that share one cause
// and resource (rows B1-B11).
func storeEntry(g []storeIssue) attentionEntry {
	si := g[0]
	if si.cause == storeNoDataDir || si.cause == storeDataDirInside {
		return dataDirEntry(g)
	}
	path := cleanPart(shortHome(si.resource))
	dir := cleanPart(shortHome(filepath.Dir(si.resource)))
	var words, consequences []string
	plural := false
	for _, f := range storeFeatures(g) {
		t := storeFeatureText[f]
		words = append(words, t.words)
		consequences = append(consequences, t.consequence)
		plural = plural || t.plural || len(words) > 1
	}
	e := attentionEntry{consequence: strings.Join(consequences, " "), fix: parts("check that ", dir, " is writable, then restart golem")}
	for _, m := range g {
		if e.detail == "" {
			e.detail = m.detail
		}
	}
	subject := joinAnd(words) + " is off: "
	if plural {
		subject = joinAnd(words) + " are off: "
	}
	switch si.feature {
	case featureCapMemoryOnly, featureCapDisabled:
		subject = words[0] + ": "
	case featureCapPrune:
		e.headline = parts("the capability store ", path, " could not be pruned and may be damaged")
		e.fix = parts("if checks misbehave, move ", path, " aside; golem starts a new store")
		return e
	case featureMCPPins:
		// The pin store's path can carry credentials: name its folder only.
		e.headline = parts("MCP pins are off: the pin store could not be opened")
		e.fix = parts("check ", keep("-root"), " and the user data directory (golem/mcp-pins, including connection-hmac.pem), then restart golem")
		return e
	case featureSessions:
		e.fix = parts("check that ", dir, " is writable, or pass ", keep("-no-session"))
	case featureFeedback:
		e.fix = parts("check ", path, ", or drop ", keep("-feedback"))
	}
	switch si.cause {
	case storeOpen:
		e.headline = parts(subject, path, " could not be opened")
	case storeSchema:
		e.headline = parts(subject, path, " opened, but its schema could not be updated")
	case storeSecure:
		e.headline = parts(subject, path, " opened, but its permissions could not be secured")
	case storeFileInside:
		e.headline = parts(subject, path, " resolves inside this workspace")
		e.fix = parts("move ", path, " outside the workspace, then restart golem")
	case storeKeys, storeKeysCreate:
		verb := " could not be opened"
		if si.cause == storeKeysCreate {
			verb = " could not be created"
		}
		e.headline = parts(subject, "its signing keys in ", path, verb)
		e.fix = parts("check ", path, ", then restart golem")
	case storeFlagInside:
		e.headline = parts(keep("-feedback-db"), " must name a file outside the workspace")
		e.fix = parts("point ", keep("-feedback-db"), " at a file outside the workspace")
	}
	return e
}

// dataDirEntry is rows B1 and B2: one entry for every feature the data
// directory failed, the capability store a sentence of its own.
func dataDirEntry(g []storeIssue) attentionEntry {
	var words, sentences []string
	for _, f := range storeFeatures(g) {
		switch f {
		case featureCapMemoryOnly:
			sentences = append(sentences, "Capability check results last for this run only.")
		case featureCapDisabled:
			sentences = append(sentences, "Capability checks are not saved; golem relies on declared capabilities.")
		default:
			words = append(words, storeFeatureText[f].words)
		}
	}
	if len(words) > 0 {
		sentences = append([]string{"Off: " + joinAnd(words) + "."}, sentences...)
	}
	e := attentionEntry{reason: strings.Join(sentences, " ")}
	switch len(words) {
	case 0:
	case 1:
		e.consequence = "Golem works without it."
	default:
		e.consequence = "Golem works without them."
	}
	if g[0].cause == storeNoDataDir {
		e.headline = parts("golem could not find its data directory")
		e.fix = parts("set ", keep("HOME"), " or ", keep("XDG_DATA_HOME"), " to an absolute path, then restart golem")
		return e
	}
	e.headline = parts("golem's data directory is inside this workspace: ", cleanPart(shortHome(g[0].resource)))
	e.fix = parts("run golem from a project folder, or set ", keep("XDG_DATA_HOME"), " to a folder outside it, then restart golem")
	return e
}

// storeFeatures is g's features in list order, each once.
func storeFeatures(g []storeIssue) []storeFeature {
	out := make([]storeFeature, 0, len(g))
	for _, si := range g {
		out = append(out, si.feature)
	}
	slices.Sort(out)
	return slices.Compact(out)
}

// joinAnd joins words "a", "a and b", "a, b and c".
func joinAnd(words []string) string {
	if len(words) < 2 {
		return strings.Join(words, "")
	}
	return strings.Join(words[:len(words)-1], ", ") + " and " + words[len(words)-1]
}

// invalidSessionProblem is row B4: a -session value that is not a session id.
func invalidSessionProblem(value string) attentionEntry {
	return attentionEntry{
		headline:    parts(keep("-session"), " ", field(value), " is not a valid session id"),
		consequence: storeFeatureText[featureSessions].consequence,
		fix: parts("fix the ", keep("-session"), " value (a printed id, or a name using A-Z a-z 0-9 . _ -), or pass ",
			keep("-fresh"), " for a new session"),
	}
}

// capStoreDisposition is how the capability store opened.
type capStoreDisposition int

const (
	capStoreFile       capStoreDisposition = iota // saved to its file
	capStoreMemoryOnly                            // B9: kept for this run only
	capStoreDisabled                              // B10: not kept at all
	capStorePruneOnly                             // B11: saved, but its prune failed
)

// capStoreOutcome is the disposition of a store opened with status and cause
// (fingerprint.SharedStore's), and its problem: rows B9-B11.
func capStoreOutcome(status fingerprint.StoreStatus, cause error, getenv func(string) string, root string) (capStoreDisposition, storeIssue) {
	path := ""
	if base, err := dataDirBase(getenv); err == nil {
		path = filepath.Join(base, "golem", "fingerprints.db")
	}
	switch {
	case status == fingerprint.StoreMemoryOnly:
		return capStoreMemoryOnly, storeIssueFor(getenv, root, featureCapMemoryOnly, path, cause)
	case status == fingerprint.StoreDisabled:
		return capStoreDisabled, storeIssueFor(getenv, root, featureCapDisabled, path, cause)
	case cause != nil:
		return capStorePruneOnly, storeIssue{feature: featureCapPrune, cause: storeOpen, resource: path, detail: safeCause(cause)}
	}
	return capStoreFile, storeIssue{}
}
