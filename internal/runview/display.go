package runview

import (
	"fmt"
	"strings"
	"time"

	"github.com/kstruzzieri/go-llm/internal/workbenchfmt"
)

// BuildRunsDisplay composes deterministic Go-authored Finding bars, badge
// summaries, CLI commands, and redacted Markdown reports for the Runs tab.
func BuildRunsDisplay(tel TelemetrySnapshot, receipts ReceiptLedger, generatedAt time.Time) RunsDisplay {
	rHeadline, rTone, rSummary := summarizeReceipts(receipts)

	out := RunsDisplay{
		SummaryLine:          summarizeTelemetry(tel),
		TelemetryScopeNotice: TelemetryScopeNotice,
		ReceiptsScopeNotice:  ReceiptsScopeNotice,
		TracesDisclosure:     TracesDisclosure,
		ReceiptsAuditCommand: ReceiptsAuditCommand,
		ReceiptsHeadline:     rHeadline,
		ReceiptsTone:         rTone,
		ReceiptsSummary:      rSummary,
		Runs:                 make([]RunDisplay, 0, len(tel.Runs)),
	}

	for _, run := range tel.Runs {
		out.Runs = append(out.Runs, buildRunDisplay(run, receipts, generatedAt))
	}
	out.DefaultMarkdownReport = buildOverviewMarkdown(tel, receipts, generatedAt)
	return out
}

func summarizeTelemetry(tel TelemetrySnapshot) string {
	switch tel.State {
	case TelemetryStateNotPresent:
		return "No telemetry.jsonl found yet (run Golem with -telemetry to record content-light spans)."
	case TelemetryStateEmpty:
		if tel.MalformedLines > 0 {
			return fmt.Sprintf("No valid runs found (%d malformed lines skipped).", tel.MalformedLines)
		}
		return "telemetry.jsonl is empty."
	case TelemetryStateUnsafePath:
		return "Telemetry path refused because it resolves inside the current workspace."
	case TelemetryStateUnavailable:
		return "Telemetry log is unavailable or not a regular file."
	}
	msg := fmt.Sprintf("%d recent runs", len(tel.Runs))
	if tel.RunsTruncated {
		msg += fmt.Sprintf(" (showing newest %d of %d observed)", len(tel.Runs), tel.TotalRunsObserved)
	}
	if tel.TailTruncated {
		msg += " · last 4 MiB tail"
	}
	if tel.MalformedLines > 0 {
		msg += fmt.Sprintf(" · %d malformed lines skipped", tel.MalformedLines)
	}
	return msg
}

func summarizeReceipts(ledger ReceiptLedger) (headline, tone, summary string) {
	switch ledger.State {
	case LedgerStateNotPresent:
		return "No workspace mutation receipts yet", "muted",
			"No checkpoints database exists for the current workspace."
	case LedgerStateEmpty:
		return "Workspace ledger empty", "muted",
			"Current workspace checkpoints database has zero mutation receipts."
	case LedgerStateActiveJournal:
		return "Ledger paused: active journal present", "warn",
			"A nonempty -wal or -journal file is present; close active Golem sessions cleanly and refresh."
	case LedgerStateSchemaUnsupported:
		return "Unsupported ledger schema", "warn",
			fmt.Sprintf("Current workspace checkpoints database schema is unsigned or unsupported (supports schema v%d-v%d).",
				minSupportedCheckpointSchemaVersion, maxSupportedCheckpointSchemaVersion)
	case LedgerStateChanged:
		return "Ledger changed during verification", "warn",
			"The workspace checkpoints store changed while being verified; refresh once writes stop."
	case LedgerStateCorrupt:
		return "Workspace ledger integrity violation", "err",
			"SQLite quick_check failed on the current workspace checkpoints database."
	case LedgerStateWorkspaceUnavailable:
		return "Workspace unavailable", "warn",
			"Could not resolve a canonical workspace root for receipt lookup."
	case LedgerStateUnavailable:
		return "Workspace ledger unavailable", "warn",
			"Workspace checkpoints database is unavailable or unsafe to open."
	}

	c := ledger.Counts
	switch {
	case c.Invalid > 0:
		tone = "err"
		headline = fmt.Sprintf("%d invalid receipt(s) in current workspace ledger", c.Invalid)
	case c.UnverifiedKeyMismatch > 0:
		tone = "warn"
		headline = fmt.Sprintf("%d receipt(s) signed by a different key", c.UnverifiedKeyMismatch)
	case c.UnverifiedKeyUnavailable > 0:
		tone = "warn"
		headline = fmt.Sprintf("%d receipt(s) unverified (%s)", c.UnverifiedKeyUnavailable, keyCodeLabel(ledger.KeyCode))
	case c.VerifiedIntentOnly > 0:
		tone = "warn"
		headline = fmt.Sprintf("%d verified applied · %d intent-only", c.VerifiedApplied, c.VerifiedIntentOnly)
	default:
		tone = "ok"
		headline = fmt.Sprintf("%d/%d recent workspace receipts verified", c.VerifiedApplied, c.Total)
	}

	parts := []string{
		fmt.Sprintf("%d applied", c.VerifiedApplied),
		fmt.Sprintf("%d intent-only", c.VerifiedIntentOnly),
	}
	if c.UnverifiedKeyUnavailable > 0 {
		parts = append(parts, fmt.Sprintf("%d key-unavailable", c.UnverifiedKeyUnavailable))
	}
	if c.UnverifiedKeyMismatch > 0 {
		parts = append(parts, fmt.Sprintf("%d key-mismatch", c.UnverifiedKeyMismatch))
	}
	if c.Invalid > 0 {
		parts = append(parts, fmt.Sprintf("%d invalid", c.Invalid))
	}
	summary = strings.Join(parts, " · ")
	if ledger.Truncated {
		summary += fmt.Sprintf(" (newest %d shown)", ledger.WindowLimit)
	}
	return headline, tone, summary
}

func keyCodeLabel(code string) string {
	switch code {
	case KeyCodeMissing:
		return "signing key missing"
	case KeyCodeInsecure:
		return "signing key file/dir permissions unsafe"
	case KeyCodeUnsafePath:
		return "signing key path unsafe"
	default:
		return "signing key unreadable"
	}
}

func buildRunDisplay(run RunSummary, receipts ReceiptLedger, generatedAt time.Time) RunDisplay {
	headline, tone, finding := buildRunFinding(run)
	durText := formatDurationMS(run.DurationMS)
	tokText := fmt.Sprintf("%d prompt / %d completion", run.PromptTokens, run.CompletionTokens)
	cacheText := "not reported"
	if run.CachedReported {
		cacheText = fmt.Sprintf("%d cached", run.CachedTokens)
		if run.CacheMeasuredPromptTokens > 0 {
			cacheText += fmt.Sprintf(" (%.0f%% of measured prompt tokens)", 100*float64(run.CachedTokens)/float64(run.CacheMeasuredPromptTokens))
		}
	}
	timingNotice := "Recorded span start times (true parallel overlap)."
	if run.TimingSource == TimingEstimated {
		timingNotice = "Estimated sequentially from span durations (legacy v2 telemetry without child started_at)."
	}
	if run.SpansTruncated {
		timingNotice += " Earlier spans were truncated by capture caps."
	}

	askCmd := ""
	if safeCommandField(run.RunID) && safeCommandField(run.Status) {
		askCmd = fmt.Sprintf("golem -p \"Inspect telemetry run %s (%s, %s, %d steps, max context %.0f%%) and explain bottlenecks\"",
			run.RunID, run.Status, durText, run.Steps, run.MaxUsedPct*100)
	}

	return RunDisplay{
		RunID:           run.RunID,
		Headline:        headline,
		Tone:            tone,
		FindingText:     finding,
		DurationText:    durText,
		TokensText:      tokText,
		CacheText:       cacheText,
		TimingNotice:    timingNotice,
		AskGolemCommand: askCmd,
		MarkdownReport:  buildRunMarkdown(run, receipts, headline, finding, durText, tokText, cacheText, timingNotice, generatedAt),
	}
}

// Only portable identifier characters may enter a command offered for copying.
func safeCommandField(s string) bool {
	if s == "" {
		return false
	}
	for _, c := range s {
		letter := c >= 'A' && c <= 'Z' || c >= 'a' && c <= 'z'
		digit := c >= '0' && c <= '9'
		if !letter && !digit && !strings.ContainsRune("-_.", c) {
			return false
		}
	}
	return true
}

func buildRunFinding(run RunSummary) (headline, tone, text string) {
	dur := formatDurationMS(run.DurationMS)
	switch {
	case run.Status == "error":
		tone = "err"
		headline = "Run ended with an error"
	case run.Status == "canceled":
		tone = "warn"
		headline = "Run was canceled"
	case run.Status == "incomplete":
		tone = "warn"
		headline = "Run incomplete (no terminal run span)"
	case run.StopReason != "" && run.StopReason != "completed":
		tone = "warn"
		headline = "Run stopped: " + strings.ReplaceAll(run.StopReason, "_", " ")
	case run.SecretFindings > 0:
		tone = "warn"
		headline = fmt.Sprintf("%d secret finding(s) intercepted", run.SecretFindings)
	case run.ToolErrors > 0 || run.ToolDenied > 0:
		tone = "warn"
		headline = fmt.Sprintf("%d tool error(s), %d denied", run.ToolErrors, run.ToolDenied)
	case run.FallbacksUsed > 0:
		tone = "warn"
		headline = fmt.Sprintf("Completed using %d model fallback(s)", run.FallbacksUsed)
	case run.Compactions > 0:
		tone = "warn"
		headline = fmt.Sprintf("Completed with %d context compaction(s)", run.Compactions)
	case run.ColdLoadEvents > 0:
		tone = "ok"
		headline = fmt.Sprintf("Completed in %s (coincident Ops load observed)", dur)
	default:
		tone = "ok"
		headline = fmt.Sprintf("Completed cleanly in %s", dur)
	}

	var details []string
	details = append(details, fmt.Sprintf("%d step(s)", run.Steps))
	details = append(details, fmt.Sprintf("%d tool call(s)", run.ToolCalls))
	if run.PrimaryModel != "" {
		details = append(details, "primary "+run.PrimaryModel)
	}
	details = append(details, fmt.Sprintf("peak context %.0f%% (%s)", run.MaxUsedPct*100, run.MaxPressureLevel))
	if run.CachedReported && run.CacheMeasuredPromptTokens > 0 {
		details = append(details, fmt.Sprintf("prompt cache %.0f%% of measured tokens", 100*float64(run.CachedTokens)/float64(run.CacheMeasuredPromptTokens)))
	}
	if run.StopReason != "" && run.StopReason != "completed" {
		details = append(details, "stop: "+workbenchfmt.Line(run.StopReason))
	}
	return headline, tone, strings.Join(details, " · ")
}

func buildRunMarkdown(
	run RunSummary,
	receipts ReceiptLedger,
	headline, finding, durText, tokText, cacheText, timingNotice string,
	generatedAt time.Time,
) string {
	var b strings.Builder
	b.WriteString("# Golem Workbench — Run Telemetry Report (Redacted)\n\n")
	fmt.Fprintf(&b, "- **Generated:** %s\n", generatedAt.UTC().Format(time.RFC3339))
	fmt.Fprintf(&b, "- **Run ID:** %s\n", workbenchfmt.Code(run.RunID))
	fmt.Fprintf(&b, "- **Status:** %s", workbenchfmt.Line(run.Status))
	if run.StopReason != "" {
		fmt.Fprintf(&b, " (%s)", workbenchfmt.Line(run.StopReason))
	}
	b.WriteString("\n")
	fmt.Fprintf(&b, "- **Duration:** %s\n", durText)
	fmt.Fprintf(&b, "- **Tokens:** %s · **Cache:** %s\n", tokText, cacheText)
	fmt.Fprintf(&b, "- **Finding:** %s — %s\n", workbenchfmt.Line(headline), workbenchfmt.Line(finding))
	fmt.Fprintf(&b, "- **Timing:** %s\n", timingNotice)
	fmt.Fprintf(&b, "- **Scope:** %s\n", TelemetryScopeNotice)
	if run.CorrelationNote != "" {
		fmt.Fprintf(&b, "- **Ops correlation:** %s\n", run.CorrelationNote)
	}

	b.WriteString("\n## Spans\n\n")
	b.WriteString("| Step | Kind | Label | Offset | Duration | Notes |\n")
	b.WriteString("| --- | --- | --- | --- | --- | --- |\n")
	for _, sp := range run.Spans {
		var notes []string
		if sp.Kind == "model_step" && sp.FallbacksUsed > 0 {
			notes = append(notes, fmt.Sprintf("%d fallback(s)", sp.FallbacksUsed))
		}
		if sp.Kind == "tool_call" {
			if sp.Denied {
				notes = append(notes, "denied")
			}
			if sp.IsError {
				notes = append(notes, "error")
			}
			if sp.AutoApproved {
				notes = append(notes, "auto-approved")
			}
			if sp.ApprovalMode != "" {
				notes = append(notes, "mode: "+sp.ApprovalMode)
			}
			if sp.ContentBytes > 0 {
				notes = append(notes, fmt.Sprintf("%d B", sp.ContentBytes))
			}
		}
		if sp.CoincidentLoad != nil {
			notes = append(notes, "coincident Ops load at "+sp.CoincidentLoad.At)
		}
		durCell := formatDurationMS(sp.DurationMS)
		if sp.PointMarker {
			durCell = "point"
		}
		fmt.Fprintf(&b, "| %d | %s | %s | +%s | %s | %s |\n",
			sp.Step, workbenchfmt.Cell(sp.Kind), workbenchfmt.Code(workbenchfmt.Cell(sp.Label)), formatDurationMS(sp.OffsetMS), durCell, workbenchfmt.Cell(strings.Join(notes, ", ")))
	}

	writeReceiptsMarkdownSection(&b, receipts)
	return b.String()
}

func buildOverviewMarkdown(tel TelemetrySnapshot, receipts ReceiptLedger, generatedAt time.Time) string {
	var b strings.Builder
	b.WriteString("# Golem Workbench — Runs Overview Report (Redacted)\n\n")
	fmt.Fprintf(&b, "- **Generated:** %s\n", generatedAt.UTC().Format(time.RFC3339))
	fmt.Fprintf(&b, "- **Telemetry:** %s\n", summarizeTelemetry(tel))
	fmt.Fprintf(&b, "- **Scope:** %s\n", TelemetryScopeNotice)
	writeReceiptsMarkdownSection(&b, receipts)
	return b.String()
}

func writeReceiptsMarkdownSection(b *strings.Builder, receipts ReceiptLedger) {
	headline, _, summary := summarizeReceipts(receipts)
	b.WriteString("\n## Current Workspace Mutation Receipts (Independent Ledger)\n\n")
	fmt.Fprintf(b, "- **Ledger status:** %s (%s)\n", headline, summary)
	fmt.Fprintf(b, "- **Scope:** %s\n", ReceiptsScopeNotice)
	if receipts.WorkspaceHashShort != "" {
		fmt.Fprintf(b, "- **Workspace hash:** `%s…`\n", receipts.WorkspaceHashShort)
	}
	fmt.Fprintf(b, "- **Full audit:** `%s`\n", ReceiptsAuditCommand)
}

func formatDurationMS(ms float64) string {
	if ms < 0 {
		ms = 0
	}
	if ms >= 1000 {
		return fmt.Sprintf("%.2fs", ms/1000)
	}
	return fmt.Sprintf("%.0fms", ms)
}
