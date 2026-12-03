package main

import "strings"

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
