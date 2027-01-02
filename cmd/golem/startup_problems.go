package main

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"

	"github.com/kstruzzieri/go-llm/config"
	"github.com/kstruzzieri/go-llm/fingerprint"
	"github.com/kstruzzieri/go-llm/internal/datadir"
	"github.com/kstruzzieri/go-llm/internal/pathguard"
	"github.com/kstruzzieri/go-llm/internal/providerbootstrap"
	"github.com/kstruzzieri/go-llm/mcpclient"
	"github.com/kstruzzieri/go-llm/provider"
)

// The modes an ignored flag is ignored by, as the problems name them.
const (
	modeTask      = "task mode"
	modePlanning  = "planning mode"
	modeOneShot   = "-p"
	modeNoSession = "-no-session" // A9 only: sessions are off by flag, not by mode
)

// ignoredKind is the row (#857 A1-A9) of a flag a mode ignored.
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
)

// ignoredFlags is flags the user passed that a mode ignored. mode is the mode
// the entry names (modeTask, modePlanning, modeOneShot, or modeNoSession for
// A9); flags are the asked flags the entry names, in order; mounted, for A7,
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

// problem is the needs-attention entry for i, copy as #857 rows A1-A9.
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

// feedbackNoRagProblem is row A10 after profile and sandbox resolution.
func feedbackNoRagProblem(f flags) *attentionEntry {
	if !f.feedback || !f.noRag || agentflowMode(f) {
		return nil
	}
	fix := parts("drop ", flagParts(feedbackFlags(f)))
	if !f.suppressAutoTools {
		fix = parts("drop ", keep("-no-rag"), " to rank results when a compatible index is available, or ", fix)
	}
	return &attentionEntry{headline: parts("-feedback was ignored: -no-rag turns off the retrieval it ranks"),
		consequence: "Golem works without feedback ranking.", fix: fix}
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
	featureMCPPins:       {"MCP server pins", true, "Golem works without MCP servers."},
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
	storeRead                                // opened, it could not be read
	storeLoad                                // opened, the selected saved session could not be read
	storeSchema                              // opened, its schema could not be updated
	storeSecure                              // opened, its permissions could not be secured
	storeKeys                                // B6: existing signing keys could not be opened
	storeKeysCreate                          // B6: new signing keys could not be created
	storeKeysLegacy                          // B6: the keys are where go-llm kept them before #648
	storeMissingMarker                       // an existing key has no matching database initialization marker
	storeFlagInside                          // B8: an explicit -feedback-db inside the workspace
	storeFlagUnusable                        // an explicit -feedback-db that names no file golem can resolve
)

// storeIssue is one feature's store failure, as facts: no error survives.
// resource is the failed file or folder ("" when there is none to name);
// dest is where storeKeysLegacy's resource belongs; detail is safeCause's
// words.
type storeIssue struct {
	feature  storeFeature
	cause    storeCause
	resource string
	dest     string
	keyID    string // public ID of the existing key for storeMissingMarker
	detail   string
	explicit bool // the repair must account for a supplied -session or -feedback-db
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
			dir := filepath.Join(base, "golem")
			if errors.Is(validatePathOutsideWorkspace(dir, root), pathguard.ErrInsideRoot) {
				return storeIssue{feature: feature, cause: storeDataDirInside, resource: dir}
			}
			// The highest folder below it that resolves inside (a
			// symlinked golem/history) is what to move, not the file in it.
			for d := filepath.Dir(path); strings.HasPrefix(d, dir+string(filepath.Separator)); d = filepath.Dir(d) {
				if errors.Is(validatePathOutsideWorkspace(d, root), pathguard.ErrInsideRoot) {
					path = d
				}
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
		// The repair is the rendered Fix: features on one file can differ.
		fix := partsText(storeEntry([]storeIssue{si}).fix)
		for i := range v.stores {
			if g := &v.stores[i]; g.issues[0].cause == si.cause && g.issues[0].resource == si.resource &&
				partsText(storeEntry(g.issues[:1]).fix) == fix {
				g.issues = append(g.issues, si)
				v.problems[g.at] = storeEntry(g.issues)
				return
			}
		}
	}
	v.stores = append(v.stores, storeGroup{at: len(v.problems), issues: []storeIssue{si}})
	v.problems = append(v.problems, storeEntry([]storeIssue{si}))
}

// storeEntry is the needs-attention entry for g, issues that share one cause,
// resource and repair (rows B1-B11).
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
		e.headline = parts("MCP server pins are off: the pin store could not be opened")
		e.fix = pinStoreFix("restart golem")
		return e
	case featureSessions:
		e.fix = parts("check that ", dir, " is writable, or pass ", keep("-no-session"))
	case featureFeedback:
		if si.cause == storeFlagUnusable {
			// A rejected URI can carry credentials. Name only the flag.
			path = keep("-feedback-db")
		}
		e.fix = parts("check ", path, ", or drop ", keep("-feedback"))
		if si.explicit {
			e.fix = append(e.fix, plain(" and "), keep("-feedback-db"))
		}
	}
	switch si.cause {
	case storeOpen:
		e.headline = parts(subject, path, " could not be opened")
	case storeRead:
		e.headline = parts(subject, path, " could not be read")
		e.fix = parts("check ", path, ", then restart golem")
	case storeLoad:
		// The database works (-fresh opens it); one saved conversation
		// does not decode. -fresh leaves its row in place.
		e.headline = parts(subject, "the saved session in ", path, " could not be read")
		e.fix = parts(freshSessionFix(si.explicit), " to start a new session (the saved one is kept), or pass ", keep("-no-session"))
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
	case storeKeysLegacy:
		dest := cleanPart(shortHome(si.dest))
		e.headline = parts(subject, "its signing keys are still in ", path)
		e.fix = parts("move ", path, " to ", dest, ", then restart golem")
	case storeMissingMarker:
		e.headline = parts(subject, "its signing key exists, but ", path, " has no signing initialization marker")
		e.reason = parts("Existing key ID: ", cleanPart(si.keyID))
		e.fix = parts("stop writers, preserve a consistent copy of the database and the full signing-key directory, then follow ",
			keep("Initialization and recovery"), " in ", keep("docs/memory.md"))
	case storeFlagInside:
		e.headline = parts(keep("-feedback-db"), " must name a file outside the workspace")
		e.fix = parts("point ", keep("-feedback-db"), " at a file outside the workspace")
	case storeFlagUnusable:
		e.headline = parts(subject, path, " could not be used")
	}
	return e
}

// dataDirEntry is rows B1 and B2: one entry for every feature the data
// directory failed, the capability store a sentence of its own.
func dataDirEntry(g []storeIssue) attentionEntry {
	var words, sentences []string
	plural := false
	for _, f := range storeFeatures(g) {
		switch f {
		case featureCapMemoryOnly:
			sentences = append(sentences, "Capability check results last for this run only.")
		case featureCapDisabled:
			sentences = append(sentences, "Capability checks are not saved; golem relies on declared capabilities.")
		default:
			words = append(words, storeFeatureText[f].words)
			plural = plural || storeFeatureText[f].plural || len(words) > 1
		}
	}
	// An entry for the capability store alone turns no feature off.
	e := attentionEntry{consequence: "Golem works."}
	if len(words) > 0 {
		sentences = append([]string{"Off: " + joinAnd(words) + "."}, sentences...)
		// By the nouns' number: "Off: /edit drafts." is "them".
		e.consequence = "Golem works without it."
		if plural {
			e.consequence = "Golem works without them."
		}
	}
	e.reason = parts(strings.Join(sentences, " "))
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

// freshSessionFix replaces an explicit -session because -fresh excludes it.
func freshSessionFix(named bool) []textPart {
	if named {
		return parts("replace ", keep("-session <id>"), " with ", keep("-fresh"))
	}
	return parts("pass ", keep("-fresh"))
}

// invalidSessionProblem is row B4: a -session value that is not a session id.
func invalidSessionProblem(value string) attentionEntry {
	return attentionEntry{
		headline:    parts(keep("-session"), " ", cappedNamePart(value), " is not a valid session id"),
		consequence: storeFeatureText[featureSessions].consequence,
		fix: parts("fix the ", keep("-session"), " value (a printed id, or a name using A-Z a-z 0-9 . _ -), or ",
			freshSessionFix(true), " for a new session"),
	}
}

// capStoreOutcome is the problem of a store opened with status and cause
// (fingerprint.SharedStore's), rows B9-B11: its feature says whether the
// results last for this run only, are not kept at all, or the store's prune
// failed. The zero issue is a store saved to its file.
func capStoreOutcome(status fingerprint.StoreStatus, cause error, getenv func(string) string, root string) storeIssue {
	path := ""
	if base, err := dataDirBase(getenv); err == nil {
		path = filepath.Join(base, "golem", "fingerprints.db")
	}
	switch {
	case status == fingerprint.StoreMemoryOnly:
		return storeIssueFor(getenv, root, featureCapMemoryOnly, path, cause)
	case status == fingerprint.StoreDisabled:
		return storeIssueFor(getenv, root, featureCapDisabled, path, cause)
	case cause != nil:
		return storeIssue{feature: featureCapPrune, cause: storeOpen, resource: path, detail: safeCause(cause)}
	}
	return storeIssue{}
}

// inConfig is " in <config>" when a config file was loaded, else nothing.
func inConfig(rf repairFacts) []textPart {
	if rf.edits() {
		return parts(" in ", cleanPart(rf.configPath))
	}
	return nil
}

// backendIssueKind is a backend resolution outcome (#857 C1-C3).
type backendIssueKind int

const (
	backendOverrideIgnored backendIssueKind = iota + 1 // C1: -base-url or GO_LLM_BASE_URL had no target
	backendScanSkipped                                 // C2: a keyed provider's configured URL did not answer
	backendNoServer                                    // C3: discovery found no server for the model
)

// backendIssue is one backend resolution outcome as facts. source is the
// override's label (C1); provider and model the discovery target (C2, C3);
// useCase the active route's (C1).
type backendIssue struct {
	kind                             backendIssueKind
	source, provider, model, useCase string
}

// backendProblems words the issues no chain check changes (#857 C1, C2): an
// ignored override is a problem and a skipped port scan a -v detail. A
// discovery that found no server (C3) is discoveryMisses'.
func backendProblems(issues []backendIssue, rf repairFacts) (problems []attentionEntry, details []string) {
	for _, bi := range issues {
		switch bi.kind {
		case backendOverrideIgnored:
			drop := parts("drop ", keep(sourceFlagBaseURL))
			if bi.source == sourceEnvBaseURL {
				drop = parts("unset ", keep(sourceEnvBaseURL))
			}
			problems = append(problems, attentionEntry{
				// True with no primary (a recommendation route) and with one on another API format.
				headline:    parts(keep(bi.source), " was ignored: the "+bi.useCase+" route has no openai-compat primary"),
				consequence: "Golem uses the configured URLs.",
				fix:         parts(drop, ", or set defaults."+bi.useCase+" to a role on an openai-compat provider", inConfig(rf)),
			})
		case backendScanSkipped:
			details = append(details, "openai-compat discovery: port scan skipped for "+displayField(bi.provider)+" (it has an api_key)")
		}
	}
	return problems, details
}

// discoveryMisses words the discoveries in issues that found no server
// (#857 C3, Decision 3) against chain, the chain checks drawn beside them.
// A miss is a problem until chain holds an outcome for its model on the
// active route that settles it: that check passed, or its entry says what is
// wrong, so the miss is a -v detail. A deferred check did neither.
func discoveryMisses(issues []backendIssue, chain []chainOutcome) (problems []attentionEntry, details []string) {
	for _, bi := range issues {
		if bi.kind != backendNoServer {
			continue
		}
		key := provider.ModelKey{Provider: bi.provider, Model: bi.model}
		if slices.ContainsFunc(chain, func(o chainOutcome) bool { return o.chain == chainAgent && o.key == key && o.settled() }) {
			details = append(details, "openai-compat discovery: no local server served "+cappedField(bi.model))
			continue
		}
		problems = append(problems, attentionEntry{
			headline:    parts("no local openai-compat server served ", cappedNamePart(bi.model)),
			consequence: "Golem uses " + cappedField(bi.provider) + "'s configured URL.",
			fix:         parts("start the server, or pass ", keep(sourceFlagBaseURL), " with its address"),
		})
	}
	return problems, details
}

// bootstrapIssue is one provider bootstrap warning as facts (#857 C4-C6):
// op "register" is a provider that could not be set up, cause its safe
// words; op "credential" is an OS credential store lookup failure, cause its
// bounded secret-free summary; an empty op is a warning golem cannot classify;
// any other op is a failed model listing, lookup its failure. purposes are the
// request purposes the provider was admitted for.
type bootstrapIssue struct {
	provider, op string
	lookup       lookupDetail
	cause        string
	purposes     []string
}

// bootstrapIssues are warns, provider bootstrap's warnings, as facts. No
// error is kept: the view holds only what it may print.
func bootstrapIssues(warns []error, purposes func(provider string) []string, resolve endpointResolver) []bootstrapIssue {
	var out []bootstrapIssue
	for _, w := range warns {
		pw := (*providerbootstrap.ProviderWarning)(nil)
		if !errors.As(w, &pw) {
			out = append(out, bootstrapIssue{}) // never dropped; no text survives
			continue
		}
		bi := bootstrapIssue{provider: pw.Provider, op: pw.Op}
		switch pw.Op {
		case "register":
			bi.cause = safeCause(pw.Err)
		case "credential":
			isLocal := false
			if resolve != nil {
				if ep, ok := resolve(pw.Provider); ok && ep.BaseURL != "" {
					if d, err := provider.NewDestination(pw.Provider, ep.BaseURL); err == nil && d.IsLocal() {
						isLocal = true
					}
				}
			}
			switch {
			case errors.Is(pw.Err, config.ErrCredentialAccessDenied):
				bi.cause = "access denied or OS credential store locked"
			case errors.Is(pw.Err, config.ErrCredentialStoreUnavailable):
				if isLocal {
					continue
				}
				bi.cause = "OS credential store unavailable"
			default:
				if isLocal {
					continue
				}
				bi.cause = "OS credential store lookup failed"
			}
		default:
			bi.lookup, bi.purposes = lookupDetailFor(resolve, pw.Provider, "", pw.Err), purposes(pw.Provider)
		}
		out = append(out, bi)
	}
	return out
}

// bootstrapProblems words issues (#857 C4-C6, Decision 4) against chain,
// the chain checks drawn beside them. A provider that could not be
// registered is a problem. A listing failure is a problem worded as a lookup
// failure, naming the purposes the provider was admitted for, unless chain
// holds a lookup failure for that provider, or a providerless one, which
// names every provider: that entry is the one entry, and the listing failure
// is its -v detail.
func bootstrapProblems(issues []bootstrapIssue, chain []chainOutcome, rf repairFacts) (problems []attentionEntry, details []string) {
	for _, bi := range issues {
		name := displayField(bi.provider)
		if bi.op == "" {
			problems = append(problems, attentionEntry{
				headline:    parts("provider setup reported a problem golem cannot describe"),
				consequence: "Some requests may fail.",
				fix:         parts("check the providers", inConfig(rf), ", then restart golem"),
			})
			continue
		}
		if bi.op == "register" {
			problems = append(problems, attentionEntry{
				headline:    parts(field(bi.provider), " could not be set up"),
				consequence: "Requests routed to " + name + " fail.",
				fix:         parts("check ", field(bi.provider), "'s entry", inConfig(rf)),
				detail:      bi.cause,
			})
			continue
		}
		if bi.op == "credential" {
			problems = append(problems, attentionEntry{
				headline:    parts(field(bi.provider), " could not read its api_key from the OS credential store"),
				consequence: "Requests to " + name + " will run without a stored key.",
				fix:         parts("unlock or allow access to the OS credential store, or configure a ${NAME} api_key", inConfig(rf)),
				detail:      bi.cause,
			})
			continue
		}
		if slices.ContainsFunc(chain, func(c chainOutcome) bool {
			return c.cause == outcomeLookupFailed && (c.key.Provider == bi.provider || c.key.Provider == "")
		}) {
			text := lookupDetailText(bi.lookup)
			if text == "" {
				text = "model list failed"
			}
			details = append(details, "bootstrap: "+name+": "+text)
			continue
		}
		consequence := "Requests to " + name + " may fail."
		if len(bi.purposes) > 0 {
			consequence = "Requests for " + joinAnd(bi.purposes) + " may fail."
		}
		o := chainOutcome{key: provider.ModelKey{Provider: bi.provider}, cause: outcomeLookupFailed, lookup: bi.lookup}
		headline, fix := lookupEntry([]chainOutcome{o}, parts("provider setup"), rf)
		problems = append(problems, attentionEntry{headline: headline, consequence: consequence, fix: fix, detail: lookupDetailText(bi.lookup)})
	}
	return problems, details
}

// edgePurposes are the labels of the request purposes edges admit for p, in
// first-seen order; metadata purposes (model list, capabilities) are not
// requests a user makes.
func edgePurposes(edges []provider.DestinationEdge, p string) []string {
	var out []string
	for _, e := range edges {
		if e.Destination.Provider() != p {
			continue
		}
		if label, meta := purposeLabel(e.Purpose); !meta && !slices.Contains(out, label) {
			out = append(out, label)
		}
	}
	return out
}

// retrieveIssueKind is why retrieval is off or unchecked at startup (#857
// C7-C9). The open stages are kinds of their own, so no stage string is kept.
type retrieveIssueKind int

const (
	retrieveUnreadable   retrieveIssueKind = iota // C7: the open or the active pointer failed
	retrieveNoEmbedding                           // C7: no embedding chain resolves
	retrieveNotFound                              // C7: the file does not exist
	retrieveDirectory                             // C7: the path is a directory
	retrieveStats                                 // C7: the index stats could not be read
	retrieveVectorSpaces                          // C7: the vector-space probe failed
	retrieveFormat                                // C7: an embedding format read-only indexes do not migrate
	retrieveMismatch                              // C8: one recorded vector space, not the current chain's
	retrieveInconsistent                          // C8: mixed or partly unrecorded vector spaces
	retrieveLegacy                                // C9: no recorded vector space at all; retrieval still runs
)

// retrieveIssue is a startup retrieval outcome as facts. explicit is a
// -rag-db index, and path the file SQLite opens for it ("" when the value
// names none golem can resolve, and for the automatic workspace index);
// stored and expected are the index's vector space and the current chain's
// (C8); detail is safeCause's words for an open failure.
type retrieveIssue struct {
	kind     retrieveIssueKind
	explicit bool
	path     string
	stored   string
	expected []string
	detail   string
}

// retrieveStageError is a buildGatedRetriever failure and the stage it
// failed at. Its text and chain are err's, so every machine reader (the
// readyRetrieve failed state served to the model) keeps its bytes.
type retrieveStageError struct {
	kind retrieveIssueKind
	err  error
}

func (e *retrieveStageError) Error() string { return e.err.Error() }
func (e *retrieveStageError) Unwrap() error { return e.err }

// stageIssue is the C7 issue for err, a failure opening the index at path
// (explicit for -rag-db).
func stageIssue(err error, explicit bool, path string) *retrieveIssue {
	ri := &retrieveIssue{kind: retrieveUnreadable, explicit: explicit, path: path, detail: safeCause(err)}
	if se := (*retrieveStageError)(nil); errors.As(err, &se) {
		ri.kind = se.kind
	}
	return ri
}

// gateIssue is the C8 or C9 issue for the vector-space gate's decision, or
// nil when the index matches or is empty.
func gateIssue(dec vsDecision, explicit bool, path string, expected []string) *retrieveIssue {
	switch dec.kind {
	case vsMismatch:
		return &retrieveIssue{kind: retrieveMismatch, explicit: explicit, path: path, stored: dec.stored, expected: expected}
	case vsInconsistent:
		return &retrieveIssue{kind: retrieveInconsistent, explicit: explicit, path: path}
	case vsLegacy:
		return &retrieveIssue{kind: retrieveLegacy, explicit: explicit, path: path}
	}
	return nil
}

// problem words ri (#857 C7-C9). An explicit -rag-db is named and its repair
// leaves golem's read-only handling alone; the automatic index is rebuilt.
func (ri retrieveIssue) problem(rf repairFacts) attentionEntry {
	explicit := ri.explicit
	subject, rebuild := parts("the automatic workspace index"), parts("rebuild it with ", keep("golem index -full"))
	// target is the -rag-db index: its file, or, when the value names none
	// golem can resolve, the flag alone (a URI's user or query can carry
	// credentials).
	target := parts("the index ", keep("-rag-db"), " names")
	if explicit {
		subject = parts(keep("-rag-db"))
		if ri.path != "" {
			subject, target = parts(keep("-rag-db"), " ", field(ri.path)), parts(field(ri.path))
		}
		rebuild = parts("rebuild ", target, " with the current embedding config")
	}
	e := attentionEntry{consequence: "Golem uses file and search tools instead.", detail: ri.detail}
	switch ri.kind {
	case retrieveNoEmbedding:
		e.headline, e.fix = parts("retrieval is off: no embedding model is configured"), parts("set defaults.embedding", inConfig(rf))
		return e
	case retrieveMismatch:
		e.headline, e.fix = parts("retrieval is off: ", subject, " was built with another embedding model"), rebuild
		if ri.stored != "" && len(ri.expected) > 0 {
			current := make([]textPart, 0, 2*len(ri.expected))
			for i, x := range ri.expected {
				if i > 0 {
					current = append(current, plain(", "))
				}
				current = append(current, field(x))
			}
			e.reason = parts("Index: ", field(ri.stored), "; current: ", current, ".")
		}
		return e
	case retrieveInconsistent:
		e.headline, e.fix = parts("retrieval is off: ", subject, " has vector spaces golem can't verify"), rebuild
		return e
	case retrieveLegacy:
		e = attentionEntry{headline: parts("the index has no recorded embedding model"),
			consequence: "Retrieval uses it without checking that it matches.", fix: parts("rebuild it with ", keep("golem index -full"))}
		if explicit {
			e.fix = parts("rebuild ", target)
		}
		return e
	}
	e.headline = parts("retrieval is off: ", subject, " could not be opened")
	e.fix = parts("rebuild it with ", keep("golem index -full"))
	if explicit {
		e.fix = parts("check ", target, ", or drop ", keep("-rag-db"))
	}
	switch ri.kind {
	case retrieveNotFound:
		e.reason = parts("It does not exist.")
	case retrieveDirectory:
		e.reason = parts("It is a directory, not an index file.")
	case retrieveStats:
		e.reason = parts("Its stats could not be read.")
	case retrieveVectorSpaces:
		e.reason = parts("Its vector spaces could not be read.")
	case retrieveFormat:
		e.reason = parts("Its embeddings use a format golem will not migrate.")
		if explicit {
			e.fix = parts("rebuild ", target, " in packed float32 format")
		}
	}
	return e
}

// progressivePartialProblem is -progressive with no summarize route (#857
// C12): mixed context assembly still runs, without generated summaries.
func progressivePartialProblem(rf repairFacts) attentionEntry {
	return attentionEntry{
		headline:    parts(keep("-progressive"), " is partial: no summarize model is configured"),
		consequence: "Golem uses mixed context without generated summaries.",
		fix:         parts("set defaults.summarize", inConfig(rf), ", then restart golem, or drop ", keep("-progressive")),
	}
}

// pinStoreFix is the repair for a pin store golem could not use, the store
// entry's and a per-alias pin_unavailable refusal's, ending in how to retry.
func pinStoreFix(restart string) []textPart { return parts(mcpPinStoreHint + ", then " + restart) }

// mcpFirstPinLine is the immediate line for a first pin (#857 C13), in
// neutral words: nothing is wrong, and the pin is already on disk, so a later
// startup failure must not hide it.
func mcpFirstPinLine(n *mcpclient.FirstPinNotice) string {
	tools := "no tools"
	if len(n.Tools) > 0 {
		names := make([]textPart, 0, 2*len(n.Tools))
		for i, name := range n.Tools {
			if i > 0 {
				names = append(names, plain(", "))
			}
			names = append(names, field(name))
		}
		tools = partsText(parts("tools: ", names))
	}
	return partsText(parts("mcp: pinned ", field(n.Alias), " on first contact (", field(n.Digest), "); "+tools+". Use alias= values for stable pins."))
}

// mcpTruncationDetail is the -v detail for a tool description cut short
// (#857 C14).
func mcpTruncationDetail(n *mcpclient.TruncationNotice) string {
	return partsText(parts("mcp: ", field(n.Alias), ": tool ", field(n.Tool), fmt.Sprintf(" description truncated to %d bytes", n.Bytes)))
}

// mcpReasonWords are the refusal reasons in plain words (#857 C15). A reason
// not listed is shown as its identifier.
var mcpReasonWords = map[string]string{
	"pin_missing":         "it has no approved pin",
	"connection_missing":  "its pin records no connection",
	"connection_changed":  "its connection changed",
	"connection_mismatch": "its connection does not match its pin",
	"catalog_changed":     "its tool catalog changed",
	"digest_mismatch":     "its tool catalog does not match the approved digest",
	"selection_missing":   "tools -mcp-tools selects are missing",
	"pin_unavailable":     "its pin could not be read",
	"unavailable":         "its server could not be reached",
	"invalid_catalog":     "its tool catalog is not valid",
	"incomplete_catalog":  "its tool catalog was incomplete",
	"invalid_config":      "its server specification is not valid",
	"launch_invalid":      "its command cannot be launched",
	"sandbox_unavailable": "its native sandbox is unavailable",
	"redirect_refused":    "its server redirected golem elsewhere",
	"destination_refused": "its server is not an allowed destination",
	"pin_durability":      "its pin may not have been saved",
	"pin_conflict":        "another golem changed its pin",
	"pin_contention":      "its pin was busy",
	"canceled":            "startup was canceled",
}

// mcpDurabilityFact is pin_durability's fact in the REPL entry;
// mcpDurabilityLine is the same fact as one fact of a one-line refusal, a
// lowercase sentence with no "; " of its own (#917 M2).
const (
	mcpDurabilityFact = "Its bytes may already be published; durability is unconfirmed"
	mcpDurabilityLine = "its bytes may already be published, but their durability is unconfirmed"
)

// mcpUnknownWarning is the line for a warning golem cannot read: its text is
// not known safe.
const mcpUnknownWarning = "warning: mcp: a server reported a problem golem does not recognize"

// mcpRefusalWording is an MCP refusal in golem's words from AdmissionError's
// public facts (#857 C15, Decision 5), shared by the REPL's problem entry and
// the one-line refusals (#917 §7.5). Each fact is nil when absent.
type mcpRefusalWording struct {
	headline, fix             []textPart
	missing, changed, digests []textPart
}

// mcpRefusalWords words ae. The repair is inspect and approve only for the
// reasons approval fixes. restart ends a repair the user retries after
// ("restart golem"); again is the repair that is only a retry ("run golem
// again"). action is "" for the REPL entry, whose words are frozen, or the
// one-line refusal's command (#917 §7.5, I5, I9): "startup" (-p), "inspect"
// or "approve", which names the operation in the headline and in a
// cancellation, caps the names in its lists and starts each later fact
// lowercase, as it follows "; ".
func mcpRefusalWords(ae *mcpclient.AdmissionError, action, restart, again string) mcpRefusalWording {
	return mcpRefusalWordsFor(ae, action, restart, again, false)
}

func mcpRefusalWordsFor(ae *mcpclient.AdmissionError, action, restart, again string, native bool) mcpRefusalWording {
	alias := field(ae.Alias)
	name, label := field, func(s string) string { return s }
	if action != "" {
		name, label = cappedNamePart, strings.ToLower
	}
	list := func(names []string) []textPart {
		out := make([]textPart, 0, 2*len(names))
		for i, n := range names {
			switch {
			case i == 0:
			case i == len(names)-1:
				out = append(out, plain(" and "))
			default:
				out = append(out, plain(", "))
			}
			out = append(out, name(n))
		}
		return out
	}
	words := parts(field(ae.Reason))
	if w, ok := mcpReasonWords[ae.Reason]; ok {
		words = parts(w)
	}
	if action == "approve" {
		switch ae.Reason {
		case "digest_mismatch":
			words = parts("its tool catalog does not match the ", keep("-digest"), " given")
		case "connection_mismatch":
			words = parts("its connection does not match the ", keep("-connection"), " given")
		case "pin_unavailable":
			if ae.PinUpdateFailed() {
				words = parts("its pin could not be updated")
			}
		}
	}
	sandboxInvolved := native || slices.Contains(ae.ConnectionChanges, "sandbox")
	var w mcpRefusalWording
	switch {
	case ae.Reason == "env_unset" && len(ae.Names) > 0:
		verb := " is not set"
		if len(ae.Names) > 1 {
			verb = " are not set"
		}
		words = parts(list(ae.Names), verb)
		w.fix = parts("set ", list(ae.Names), " for ", alias)
	case ae.Reason == "sandbox_unavailable":
		w.fix = parts("check ", keep("-sandbox"), ", ", keep("-sandbox-network"), ", ", keep("-sandbox-read-root"), ", ",
			keep("-sandbox-developer-dir"), ", ", keep("-sandbox-env"), " and ", keep("-sandbox-temp-env"),
			" and host sandbox support for ", alias, ", then "+restart)
	case ae.NeedsReview() && sandboxInvolved:
		w.fix = parts("review with ", keep("golem mcp inspect"), " using the same ", keep("-root"), ", server, ", keep("-mcp-env"),
			" and ", keep("-sandbox"), " (", keep("-sandbox-network"), ", ", keep("-sandbox-read-root"), ", ",
			keep("-sandbox-developer-dir"), ", ", keep("-sandbox-env"), ", ", keep("-sandbox-temp-env"),
			") arguments and explicit alias=", alias, ", then ", keep("golem mcp approve"),
			" with those same arguments and the ", keep("-digest"), " and ", keep("-connection"), " it prints")
	case ae.NeedsReview():
		w.fix = parts("review with ", keep("golem mcp inspect"), " using the same ", keep("-root"), ", server and ", keep("-mcp-env"),
			" arguments and explicit alias=", alias, ", then ", keep("golem mcp approve"), " with the ", keep("-digest"), " and ", keep("-connection"), " it prints")
	case ae.Reason == "pin_unavailable":
		w.fix = pinStoreFix(restart)
	case ae.Reason == "selection_missing":
		w.fix = parts("check ", keep("-mcp-tools"), " for ", alias)
	case ae.Reason == "canceled" && errors.Is(ae, context.DeadlineExceeded):
		words = parts("attaching the server timed out")
		w.fix = parts("check that MCP server ", alias, " is ready and responding, then "+restart)
	case ae.Reason == "launch_invalid":
		if rule, repair := ae.LaunchRule(); rule != "" {
			words = parts(rule)
			w.fix = parts(repair, ", then "+restart)
		} else {
			w.fix = parts("check ", alias, "'s ", keep("-mcp-stdio"), " command")
		}
	case ae.Reason == "invalid_config":
		w.fix = parts("check ", alias, "'s ", keep("-mcp-stdio"), " or ", keep("-mcp-http"), " value")
	case ae.Reason == "pin_durability" || ae.Reason == "pin_conflict" || ae.Reason == "pin_contention" || ae.Reason == "canceled":
		w.fix = parts(again)
	default:
		w.fix = parts("check ", alias, "'s server, then "+restart)
	}
	w.headline = parts("MCP server ", alias, " was not attached: ", words)
	if action == "inspect" || action == "approve" {
		noun, verb := "inspection", "inspected"
		if action == "approve" {
			noun, verb = "approval", "approved"
		}
		w.headline = parts("MCP server ", alias, " could not be "+verb+": ", words)
		if ae.Reason == "canceled" {
			outcome := " was canceled"
			if errors.Is(ae, context.DeadlineExceeded) {
				outcome = " timed out"
			}
			w.headline = parts(noun+" of MCP server ", alias, outcome)
			w.fix = parts("run ", keep("golem mcp "+action), " again with the same arguments")
		}
	}
	if ae.Reason == "selection_missing" && len(ae.Names) > 0 {
		w.missing = parts(label("Missing: "), list(ae.Names))
	}
	if len(ae.ConnectionChanges) > 0 {
		w.changed = parts(label("Changed: "), list(ae.ConnectionChanges))
	}
	if ae.CandidateDigest != "" {
		w.digests = parts(label("Candidate "), field(ae.CandidateDigest))
		if ae.PinnedDigest != "" {
			w.digests = parts(label("Pinned "), field(ae.PinnedDigest), "; candidate ", field(ae.CandidateDigest))
		}
	}
	return w
}

// mcpRefusalProblem words an alias the REPL started without as a problem
// entry, the catalog change listed by name.
func mcpRefusalProblem(ae *mcpclient.AdmissionError) attentionEntry {
	return mcpRefusalProblemFor(ae, false)
}

func mcpRefusalProblemFor(ae *mcpclient.AdmissionError, native bool) attentionEntry {
	w := mcpRefusalWordsFor(ae, "", "restart golem", "run golem again", native)
	e := attentionEntry{headline: w.headline, consequence: "Golem works without its tools.", fix: w.fix}
	// Each fact keeps its fields as parts, so wrapping never splits one.
	addFact := func(fact ...any) {
		if len(e.reason) > 0 {
			e.reason = append(e.reason, plain(" "))
		}
		e.reason = append(e.reason, parts(fact...)...)
	}
	if w.missing != nil {
		addFact(w.missing, ".")
	}
	if w.changed != nil {
		addFact(w.changed, ".")
	}
	if w.digests != nil {
		digests := w.digests
		if diff := ae.Diff.String(); diff != "" {
			// The diff is a list, not one name: it wraps like prose.
			digests = parts(digests, "; ", plain(displayField(diff)))
		}
		addFact(digests, ".")
	}
	if ae.Reason == "pin_durability" {
		addFact(mcpDurabilityFact + ".")
	}
	return e
}

// mcpRefusalFacts are an MCP refusal's facts for one line (#917 §7.5), in
// mcpRefusalWords' one-line words for action, "startup" (-p), "inspect" or
// "approve": the headline names that operation, the configuration rule
// follows the reason, the catalog change is counts (a tool name is the
// server's choice) and the repair ends in what to run again.
func mcpRefusalFacts(ae *mcpclient.AdmissionError, action string) []string {
	return mcpRefusalFactsFor(ae, action, false)
}

func mcpRefusalFactsFor(ae *mcpclient.AdmissionError, action string, native bool) []string {
	retry := "run golem again"
	if action != "startup" {
		retry = "run golem mcp " + action + " again"
	}
	w := mcpRefusalWordsFor(ae, action, retry, retry, native)
	headline := partsText(w.headline)
	if rule := ae.ConfigRule(); rule != "" {
		headline += ": " + rule
	}
	facts := []string{headline}
	for _, fact := range [][]textPart{w.missing, w.changed, w.digests} {
		if fact != nil {
			facts = append(facts, partsText(fact))
		}
	}
	if counts := catalogChangeCounts(ae.Diff); counts != "" {
		facts = append(facts, counts)
	}
	if ae.Reason == "pin_durability" {
		facts = append(facts, mcpDurabilityLine)
	}
	return append(facts, partsText(w.fix))
}

// catalogChangeCounts is a catalog change as counts, "2 tools added, 1
// removed", or "" when nothing changed.
func catalogChangeCounts(d mcpclient.CatalogDiff) string {
	var out []string
	for _, c := range []struct {
		n    int
		verb string
	}{{len(d.Added), "added"}, {len(d.Removed), "removed"}, {len(d.Changed), "changed"}} {
		if c.n == 0 {
			continue
		}
		noun := ""
		if len(out) == 0 {
			noun = " tools"
			if c.n == 1 {
				noun = " tool"
			}
		}
		out = append(out, fmt.Sprintf("%d%s %s", c.n, noun, c.verb))
	}
	return strings.Join(out, ", ")
}

// mcpPromptWarning is a -p startup warning's one line: a refusal, or a pin
// store blocking an alias (that alias's pin_unavailable refusal), in its
// facts; anything else fixed text.
func mcpPromptWarning(warning error) string {
	return mcpPromptWarningFor(warning, false)
}

func mcpPromptWarningFor(warning error, native bool) string {
	var refusal *mcpclient.AdmissionError
	if errors.As(warning, &refusal) {
		return "warning: mcp: " + strings.Join(mcpRefusalFactsFor(refusal, "startup", native), "; ")
	}
	return mcpUnknownWarning
}
