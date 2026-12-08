package agentflow

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"unicode"
)

// minVersion is the AgentFlow baseline this adapter is validated against;
// maxMajor bounds it from above (#612: AgentFlow 1.x only). 1.1 ships the
// recovery Golem relies on: superseded timeouts verify (agentflow#60),
// next-action leads timed-out and replacement work to a close (#70), and
// ledger writers refuse closed attempts (#61). 1.2's next-action projection,
// which Golem's status and resume act on, comes only from ledger rows AgentFlow
// validated, and is state_invalid when they change mid-call. 1.3 is the release
// CI verifies: a replacement attempt cannot finish on a stopped attempt's file
// receipt (agentflow#102), and verify-run and finish-run fail on a stopped
// attempt's unverified edit (agentflow#103).
var minVersion = [2]int{1, 3}

const maxMajor = 1

// VersionErrorKind is why checkVersion rejected a version.
type VersionErrorKind uint8

// The kinds of version rejection.
const (
	VersionMalformed VersionErrorKind = iota + 1 // no major.minor could be read
	VersionTooOld                                // below MinMajor.MinMinor
	VersionTooNew                                // a major above MaxMajor
)

// VersionError is a rejected AgentFlow version: unparseable, too old or too
// new. Its Error() is Golem's text plus the version AgentFlow printed, quoted
// and clipped (#612). Golem's status and -goal lines are built from its
// fields instead, never that text (#917): Major and Minor are the version
// read (zero when malformed), MinMajor, MinMinor and MaxMajor the supported
// range.
type VersionError struct {
	Kind                         VersionErrorKind
	Major, Minor                 int
	MinMajor, MinMinor, MaxMajor int
	msg                          string
}

func (e *VersionError) Error() string { return e.msg }

// IncompatibleProblem is why an AgentFlow install cannot serve Golem.
type IncompatibleProblem uint8

// The kinds of incompatibility.
const (
	MissingFeature    IncompatibleProblem = iota + 1 // a required subcommand or flag is absent
	UnknownReasonCode                                // a reason code this Golem does not know
)

// IncompatibleError is an AgentFlow install that lacks what Golem needs, or
// that answered with a reason code Golem does not know. Its Error() is the
// text it replaced and it unwraps to nothing, as that text did. Its fields
// hold only Golem's own names: Missing the absent subcommands, or Command and
// Flag the absent flag (Command alone for an unknown reason code), and
// Upgrade whether upgrading AgentFlow is the repair.
type IncompatibleError struct {
	Problem       IncompatibleProblem
	Command, Flag string
	Missing       []string
	Upgrade       bool
	detail        string
}

func (e *IncompatibleError) Error() string { return e.detail }

// CheckVersion runs only `agentflow --version` and the version gate. Status
// calls it instead of Probe, then reads next-action, to stay read-only and
// cheap; Probe calls it first.
func (c *Client) CheckVersion(ctx context.Context) error {
	vout, stderr, exit, err := c.r.Run(ctx, []string{"--version"}, nil)
	if err != nil {
		return fmt.Errorf("agentflow unavailable (--version failed): %w", err)
	}
	if exit != 0 {
		// A broken install's own stderr is the diagnosis; keep it. Still not a
		// VersionError: that text is not Golem's, so JSON status stays silent.
		return fmt.Errorf("agentflow unavailable (--version failed): %w",
			&CommandError{Cmd: "--version", Exit: exit, Stderr: string(stderr)})
	}
	return checkVersion(string(vout))
}

// requiredSubcommands must all appear in `agentflow --help` for the P0 sequence.
var requiredSubcommands = []string{
	"init", "init-execution", "lock-plan", "record-file-change", "run",
	"finish-step", "finish-run", "next-step", "next-action", "doctor", "status",
}

type featureProbe struct {
	subcommand string
	needles    []string
}

var requiredFeatures = []featureProbe{
	{"init", []string{"--root"}},
	{"lock-plan", []string{"--from-json", "--json"}},
	{"init-execution", []string{"--root"}},
	{"doctor", []string{"--root", "--json"}},
	{"next-step", []string{"--root", "--json", "--explain"}}, // #731: --explain is 1.2
	{"claim-step", []string{"--root", "--agent", "--json"}},
	{"record-file-change", []string{"--root", "--step", "--attempt", "--path", "--agent", "--json"}},
	{"run", []string{"--root", "--step", "--attempt", "--gate", "--agent", "--confirm-risk"}},
	{"finish-step", []string{"--root", "--attempt", "--agent", "--json"}},
	{"block-step", []string{"--root", "--attempt", "--reason", "--agent", "--json"}},
	{"finish-run", []string{"--root", "--json"}},
	{"next-action", []string{"--root", "--json"}},
	{"status", []string{"--root"}}, // status intentionally has no --json in 0.4.x and 1.0
}

var requiredReviewFeatures = []featureProbe{
	{"record-review", []string{"--root", "--manifest", "--json"}},
	{"amend-step", []string{"--root", "--agent", "--reason", "--reason-code", "--finding", "--json"}},
}

var requiredWorkflowFeatures = []featureProbe{
	{"recommend-workflow", []string{"--stdin", "--json", "--selected-profile", "--reason"}},
	{"workflow-contract", []string{"--root", "--from-json"}},
}

var requiredParallelFeatures = []featureProbe{
	{"next-action", []string{"--agent"}},
	{"aggregate-ledgers", []string{"--input", "--source-id", "--output", "--base", "--dry-run", "--json"}},
}

// Probe fail-closes unless the CLI is present, new enough, and exposes every
// required subcommand and per-subcommand flag. Version alone is not trusted.
func (c *Client) Probe(ctx context.Context) error {
	if err := c.CheckVersion(ctx); err != nil {
		return err
	}
	hout, _, exit, err := c.r.Run(ctx, []string{"--help"}, nil)
	if err != nil || exit != 0 {
		return fmt.Errorf("agentflow unavailable (--help failed): %w", errOrExit(err, exit))
	}
	help := string(hout)
	var missing []string
	for _, s := range requiredSubcommands {
		if !helpHasToken(help, s) {
			missing = append(missing, s)
		}
	}
	if len(missing) > 0 {
		return &IncompatibleError{Problem: MissingFeature, Missing: missing, Upgrade: true,
			detail: fmt.Sprintf("agentflow is missing required subcommands: %s (upgrade Agentflow)", strings.Join(missing, ", "))}
	}
	for _, feature := range requiredFeatures {
		sout, _, exit, err := c.r.Run(ctx, []string{feature.subcommand, "--help"}, nil)
		if err != nil || exit != 0 {
			return fmt.Errorf("agentflow %s --help failed: %w", feature.subcommand, errOrExit(err, exit))
		}
		usage := string(sout)
		for _, needle := range feature.needles {
			if !helpHasToken(usage, needle) {
				return &IncompatibleError{Problem: MissingFeature, Command: feature.subcommand, Flag: needle, Upgrade: true,
					detail: fmt.Sprintf("agentflow %s %s unavailable (upgrade Agentflow)", feature.subcommand, needle)}
			}
		}
	}
	return nil
}

// ProbeReview checks only the optional review/amendment surface. Callers run
// the base Probe first, so ordinary task mode remains compatible with its
// existing Agentflow contract.
func (c *Client) ProbeReview(ctx context.Context) error {
	return c.probeOptionalFeatures(ctx, requiredReviewFeatures, "", "", "", false)
}

// ProbeWorkflow checks Agentflow's stable recommendation and contract-writing
// commands before Golem does model work or mutates proof state.
func (c *Client) ProbeWorkflow(ctx context.Context) error {
	return c.probeOptionalFeatures(ctx, requiredWorkflowFeatures, "workflow ", " (upgrade Agentflow)", " (upgrade Agentflow)", true)
}

// ProbeParallel checks the optional resumability surface used only by parallel
// worktree execution. Callers run Probe first, preserving serial compatibility.
func (c *Client) ProbeParallel(ctx context.Context) error {
	return c.probeOptionalFeatures(ctx, requiredParallelFeatures, "parallel ", " (upgrade Agentflow)",
		" (upgrade Agentflow)", true)
}

// probeOptionalFeatures checks features against `agentflow --help` and each
// subcommand's --help. kind and the suffixes are the refusal's text; upgrade
// is the typed fact that upgrading AgentFlow is the repair.
func (c *Client) probeOptionalFeatures(ctx context.Context, features []featureProbe, kind, missingSuffix, unavailableSuffix string, upgrade bool) error {
	hout, _, exit, err := c.r.Run(ctx, []string{"--help"}, nil)
	if err != nil || exit != 0 {
		return fmt.Errorf("agentflow unavailable (--help failed): %w", errOrExit(err, exit))
	}
	help := string(hout)
	for _, feature := range features {
		if !helpHasToken(help, feature.subcommand) {
			return &IncompatibleError{Problem: MissingFeature, Missing: []string{feature.subcommand}, Upgrade: upgrade,
				detail: fmt.Sprintf("agentflow is missing required %ssubcommand: %s%s", kind, feature.subcommand, missingSuffix)}
		}
		sout, _, exit, err := c.r.Run(ctx, []string{feature.subcommand, "--help"}, nil)
		if err != nil || exit != 0 {
			return fmt.Errorf("agentflow %s --help failed: %w", feature.subcommand, errOrExit(err, exit))
		}
		for _, needle := range feature.needles {
			if !helpHasToken(string(sout), needle) {
				return &IncompatibleError{Problem: MissingFeature, Command: feature.subcommand, Flag: needle, Upgrade: upgrade,
					detail: fmt.Sprintf("agentflow %s %s unavailable%s", feature.subcommand, needle, unavailableSuffix)}
			}
		}
	}
	return nil
}

func helpHasToken(help, want string) bool {
	for _, token := range strings.FieldsFunc(help, func(r rune) bool {
		return r != '-' && r != '_' && !unicode.IsLetter(r) && !unicode.IsDigit(r)
	}) {
		if token == want {
			return true
		}
	}
	return false
}

func errOrExit(err error, exit int) error {
	if err != nil {
		return err
	}
	return fmt.Errorf("exit %d", exit)
}

// versionEcho bounds the --version text a VersionError repeats; a real
// AgentFlow prints about 16 bytes.
func versionEcho(s string) string {
	if len(s) > 64 {
		return s[:64] + "..."
	}
	return s
}

func checkVersion(s string) error {
	rejected := func(kind VersionErrorKind, major, minor int, msg string) error {
		return &VersionError{Kind: kind, Major: major, Minor: minor,
			MinMajor: minVersion[0], MinMinor: minVersion[1], MaxMajor: maxMajor, msg: msg}
	}
	// Only the first non-empty line is the version; later lines (warnings,
	// paths) are neither parsed nor echoed. It reads like "agentflow 1.0.0";
	// anything after the second dot ("1.0.0rc1") is accepted.
	line, _, _ := strings.Cut(strings.TrimSpace(s), "\n")
	line = strings.TrimSpace(line)
	fields := strings.Fields(line)
	if len(fields) < 2 {
		return rejected(VersionMalformed, 0, 0, fmt.Sprintf("cannot parse agentflow version from %q", versionEcho(line)))
	}
	v := fields[len(fields)-1]
	if fields[0] == "agentflow" {
		v = fields[1]
	}
	parts := strings.SplitN(v, ".", 3)
	if len(parts) < 2 {
		return rejected(VersionMalformed, 0, 0, fmt.Sprintf("cannot parse agentflow version %q", versionEcho(v)))
	}
	major, majorErr := strconv.Atoi(parts[0])
	minor, minorErr := strconv.Atoi(parts[1])
	// Atoi also accepts a leading sign; a version part is plain decimal.
	if majorErr != nil || minorErr != nil || strings.ContainsAny(parts[0]+parts[1], "+-") {
		return rejected(VersionMalformed, 0, 0, fmt.Sprintf("cannot parse agentflow version %q", versionEcho(v)))
	}
	if major < minVersion[0] || (major == minVersion[0] && minor < minVersion[1]) {
		return rejected(VersionTooOld, major, minor, fmt.Sprintf("agentflow %d.%d is too old; need >= %d.%d", major, minor, minVersion[0], minVersion[1]))
	}
	if major > maxMajor {
		return rejected(VersionTooNew, major, minor, fmt.Sprintf("agentflow %d.%d is newer than this Golem supports; need %d.x", major, minor, maxMajor))
	}
	return nil
}
