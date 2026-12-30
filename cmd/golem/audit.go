package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"slices"
	"sort"
	"strconv"
	"strings"

	agenttools "github.com/kstruzzieri/go-llm/agent/tools"
	"github.com/kstruzzieri/go-llm/agentflow"
)

type auditFlags struct {
	root, scope, agentflowSrc string
	agentflowEnv              stringSliceFlag
}

type auditExitError struct{ code int }

func newAuditExitError(code int) *auditExitError {
	if code != 1 {
		code = 2
	}
	return &auditExitError{code: code}
}

func (e *auditExitError) Error() string { return fmt.Sprintf("audit exit %d", e.ExitCode()) }
func (e *auditExitError) ExitCode() int {
	if e != nil && e.code == 1 {
		return 1
	}
	return 2
}

func auditExitCode(err error) (int, bool) {
	var exit *auditExitError
	if !errors.As(err, &exit) {
		return 0, false
	}
	return exit.ExitCode(), true
}

type auditScanners struct {
	workspace func(context.Context, string) auditResult
	memory    func(context.Context, string) auditResult
	proofs    func(context.Context, string, agentflow.Runner) auditResult
	decisions func(context.Context, string) auditResult
}

// auditFlagError is a golem audit flag failure. Error() is the text it
// replaced and human is golem's usage sentence for the failure view (#917).
// It is opaque, as that text was: a format that wrapped with %w builds an
// auditFlagWrapError instead.
type auditFlagError struct {
	err   error
	human string
}

func (e *auditFlagError) Error() string        { return e.err.Error() }
func (e *auditFlagError) humanFacts() []string { return []string{e.human} }

// auditFlagWrapError is an auditFlagError whose format wrapped one error with
// %w: it unwraps to that error, as the text it replaced did.
type auditFlagWrapError struct{ auditFlagError }

func (e *auditFlagWrapError) Unwrap() error { return errors.Unwrap(e.err) }

// auditFlagFailure builds a flag failure from a format, opaque or wrapping as
// fmt.Errorf's result was. A format holds at most one %w: fmt's several-%w
// error unwraps to a slice, which neither type keeps.
func auditFlagFailure(human, format string, args ...any) error {
	err := fmt.Errorf(format, args...)
	if _, wraps := err.(interface{ Unwrap() error }); wraps {
		return &auditFlagWrapError{auditFlagError{err: err, human: human}}
	}
	return &auditFlagError{err: err, human: human}
}

func parseAuditFlags(args []string, output io.Writer) (auditFlags, error) {
	f := auditFlags{root: ".", scope: "all"}
	fs := flag.NewFlagSet("golem audit", flag.ContinueOnError)
	fs.StringVar(&f.root, "root", f.root, "workspace root")
	fs.StringVar(&f.scope, "scope", f.scope, "audit scope: all, workspace, memory, proofs, or decisions")
	fs.StringVar(&f.agentflowSrc, "agentflow-src", "", "AgentFlow source checkout")
	fs.Var(&f.agentflowEnv, "agentflow-env", "forward one named parent environment variable to AgentFlow (repeatable; names only)")
	if err := parseQuietly(fs, args, output); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return auditFlags{}, err
		}
		return auditFlags{}, auditFlagFailure(invalidFlagsText(args), "golem audit: %w", err)
	}
	if fs.NArg() != 0 {
		return auditFlags{}, auditFlagFailure(fmt.Sprintf("%d unexpected positional argument(s)", fs.NArg()),
			"golem audit: %d unexpected positional argument(s)", fs.NArg())
	}
	var rootSet, scopeSet, sourceSet bool
	fs.Visit(func(fl *flag.Flag) {
		switch fl.Name {
		case "root":
			rootSet = true
		case "scope":
			scopeSet = true
		case "agentflow-src":
			sourceSet = true
		}
	})
	if rootSet && f.root == "" {
		return auditFlags{}, auditFlagFailure("-root requires a non-empty value", "golem audit: -root requires a non-empty value")
	}
	if scopeSet && f.scope == "" {
		return auditFlags{}, auditFlagFailure("-scope requires a non-empty value", "golem audit: -scope requires a non-empty value")
	}
	if sourceSet && f.agentflowSrc == "" {
		return auditFlags{}, auditFlagFailure("-agentflow-src requires a non-empty value", "golem audit: -agentflow-src requires a non-empty value")
	}
	if err := agentflow.ValidateEnvNames(f.agentflowEnv); err != nil {
		// AgentFlow's reason is its own text: the sentence names all three of
		// its refusals (a value, a runner-owned name, a control name) and the
		// refused entry's one-based position, never its value. AgentFlow
		// checks each name alone, in order, so the first name it refuses
		// alone is the one it refused.
		return auditFlags{}, auditFlagFailure(agentflowEnvRefusalFact(f.agentflowEnv),
			"golem audit: -agentflow-env: %w", err)
	}
	switch f.scope {
	case "all", "workspace", "memory", "proofs", "decisions":
	default:
		return auditFlags{}, auditFlagFailure("invalid -scope "+cappedQuotedField(f.scope)+" (want all, workspace, memory, proofs, or decisions)",
			"golem audit: invalid -scope %q (want all, workspace, memory, proofs, or decisions)", f.scope)
	}
	return f, nil
}

// agentflowEnvRefusalFact is the sentence for a refused -agentflow-env list:
// the refused entry's one-based position, never its value. AgentFlow checks
// each name alone, in order, so the first name it refuses alone is the one it
// refused. Audit and the main flags both print it.
func agentflowEnvRefusalFact(names []string) string {
	pos := 1 + slices.IndexFunc(names, func(name string) bool { return agentflow.ValidateEnvNames([]string{name}) != nil })
	return fmt.Sprintf("-agentflow-env entry %d is refused; pass variable names only (values are read from the environment), not runner-owned or AGENTFLOW_ names", pos)
}

func runAudit(ctx context.Context, args []string, out, errOut io.Writer) error {
	return runAuditWith(ctx, args, out, errOut, auditScanners{workspace: auditWorkspace, memory: auditMemory, proofs: auditProofs, decisions: auditDecisions})
}

func runAuditWith(ctx context.Context, args []string, out, errOut io.Writer, scanners auditScanners) error {
	var flagOutput strings.Builder
	f, err := parseAuditFlags(args, &flagOutput)
	if err != nil {
		if flagOutput.Len() == 0 {
			_, _ = fmt.Fprintln(&flagOutput, "golem audit: "+describeFailure(err).line("invalid command-line flags; run with -help for usage"))
		}
		if _, writeErr := io.WriteString(errOut, flagOutput.String()); writeErr != nil {
			return newAuditExitError(2)
		}
		if errors.Is(err, flag.ErrHelp) {
			return flag.ErrHelp
		}
		return newAuditExitError(2)
	}

	root, err := agenttools.CanonicalWorkspaceRoot(f.root)
	if err == nil {
		var info os.FileInfo
		info, err = os.Stat(root)
		if err == nil && !info.IsDir() {
			err = fmt.Errorf("root is not a directory")
		}
	}
	if err != nil {
		line := fmt.Sprintf("audit: outcome=incomplete code=root-unavailable target=%s message=%q\noverall: outcome=incomplete\n", strconv.Quote(f.root), "Workspace root is unavailable or unsafe.")
		_, _ = io.WriteString(errOut, line)
		return newAuditExitError(2)
	}

	source, err := resolveTaskAgentflowSource(root, f.agentflowSrc)
	if err != nil {
		line := fmt.Sprintf("audit: outcome=incomplete code=agentflow-source target=%s message=%q\noverall: outcome=incomplete\n", strconv.Quote(f.agentflowSrc), "AgentFlow source is unavailable or unsafe.")
		_, _ = io.WriteString(errOut, line)
		return newAuditExitError(2)
	}
	runner := mustAgentflowRunner(root, source, f.agentflowEnv)
	runner.DisablePythonBytecodeWrites()

	results := make([]auditResult, 0, 4)
	if f.scope == "all" || f.scope == "workspace" {
		results = append(results, scanners.workspace(ctx, root))
	}
	if f.scope == "all" || f.scope == "memory" {
		results = append(results, scanners.memory(ctx, root))
	}
	if f.scope == "all" || f.scope == "proofs" {
		results = append(results, scanners.proofs(ctx, root, runner))
	}
	if f.scope == "decisions" && scanners.decisions != nil {
		results = append(results, scanners.decisions(ctx, root))
	} else if f.scope == "all" && scanners.decisions != nil {
		// Opt-in decision ledger (ADR 0005): include in -scope all only when a
		// ledger store is present so feature-off runs remain byte-unchanged.
		if dr := scanners.decisions(ctx, root); dr.outcome != "not-present" {
			results = append(results, dr)
		}
	}
	if f.scope != "all" && len(results) == 1 && results[0].outcome == "not-present" {
		results[0].outcome = "incomplete"
		results[0].diagnostics = []auditDiagnostic{{code: "scope-not-present", message: "Selected audit scope is not present."}}
	}

	exitCode, overall, reason := auditOutcome(results)
	var report strings.Builder
	for _, result := range results {
		renderAuditResult(&report, result)
	}
	fmt.Fprintf(&report, "overall: outcome=%s", overall)
	if reason != "" {
		fmt.Fprintf(&report, " reason=%s", strconv.Quote(reason))
	}
	report.WriteByte('\n')
	if _, err := io.WriteString(out, report.String()); err != nil {
		return newAuditExitError(2)
	}
	if exitCode != 0 {
		return newAuditExitError(exitCode)
	}
	return nil
}

func auditOutcome(results []auditResult) (int, string, string) {
	violation, incomplete, auditable := false, false, false
	for _, result := range results {
		switch result.outcome {
		case "violation":
			violation, auditable = true, true
		case "incomplete":
			incomplete, auditable = true, true
		case "valid":
			auditable = true
		}
	}
	if violation {
		return 1, "violation", ""
	}
	if incomplete {
		return 2, "incomplete", ""
	}
	if !auditable {
		return 2, "incomplete", "nothing to audit"
	}
	return 0, "valid", ""
}

func renderAuditResult(out *strings.Builder, result auditResult) {
	fmt.Fprintf(out, "%s: outcome=%s assurance=%s checked=%d", result.scope, result.outcome, strconv.Quote(result.assurance), result.checked)
	switch result.scope {
	case "workspace":
		fmt.Fprintf(out, " paths=%d", result.paths)
		if len(result.approvalModes) > 0 {
			modes := make([]string, 0, len(result.approvalModes))
			for mode := range result.approvalModes {
				modes = append(modes, mode)
			}
			sort.Strings(modes)
			parts := make([]string, len(modes))
			for i, mode := range modes {
				parts[i] = fmt.Sprintf("%s=%d", mode, result.approvalModes[mode])
			}
			fmt.Fprintf(out, " approvals=%s", strconv.Quote(strings.Join(parts, ",")))
		}
	case "memory":
		if result.total == nil {
			out.WriteString(" total=unavailable")
		} else {
			fmt.Fprintf(out, " total=%d", *result.total)
		}
	case "proofs":
		fmt.Fprintf(out, " sources=%d", result.sources)
	}
	if result.earlyStop {
		out.WriteString(" coverage=early-stop")
	}
	out.WriteByte('\n')
	const diagnosticLimit = 10
	for i, diagnostic := range result.diagnostics {
		if i == diagnosticLimit {
			fmt.Fprintf(out, "  (+%d more diagnostics)\n", len(result.diagnostics)-diagnosticLimit)
			break
		}
		fmt.Fprintf(out, "  diagnostic code=%s target=%s message=%s\n", diagnostic.code, strconv.Quote(diagnostic.target), strconv.Quote(diagnostic.message))
	}
}
