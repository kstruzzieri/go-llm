package configproj

import (
	"fmt"
	"strings"
	"time"

	"github.com/kstruzzieri/go-llm/internal/workbenchfmt"
)

// Stage2EditDisclosure explains why Stage 1 Workbench keeps configuration
// strictly read-only.
const Stage2EditDisclosure = "Stage 1 Workbench is strictly read-only: profile switching, route edits, and credential binding are disabled until Stage 2 revision-checked writes."

// BuildConfigDisplay composes deterministic Go-authored Finding bars, CLI
// guidance, and redacted Markdown reports for the Profiles & Recipes tab.
func BuildConfigDisplay(
	active ActiveConfig,
	catalog ProfileCatalog,
	recipes RecipeCatalog,
	consultStatus ConsultStatus,
	generatedAt time.Time,
) ConfigDisplay {
	headline, tone, finding := buildRouteImpactFinding(active)
	summary := buildConfigSummaryLine(active, catalog, recipes, consultStatus)
	cli := []CLICommandHint{
		{Label: "Inspect live backends", Command: "golem ops"},
		{Label: "Reload recipes in REPL", Command: "/recipes reload"},
		{Label: "Check /consult status", Command: "/consult"},
	}

	return ConfigDisplay{
		Headline:       headline,
		Tone:           tone,
		FindingText:    finding,
		SummaryLine:    summary,
		Stage2Note:     Stage2EditDisclosure,
		CLICommands:    cli,
		MarkdownReport: buildConfigMarkdown(active, catalog, recipes, consultStatus, headline, finding, generatedAt),
	}
}

func buildRouteImpactFinding(active ActiveConfig) (headline, tone, text string) {
	if active.ReloadDiagnostic != nil {
		msg := active.ReloadDiagnostic.Code
		if active.ReloadDiagnostic.Subject != "" {
			msg += " (" + active.ReloadDiagnostic.Subject + ")"
		}
		return "Config reload failed — serving last-good models.json", "warn",
			"Latest edit could not be parsed (" + msg + "); Workbench kept the previous valid configuration active."
	}
	if !active.Ready {
		return "No active models.json loaded", "warn",
			"Running in configless mode; browse curated profiles or run golem with -config <path>."
	}

	var primaryOK, fallbackAvail, blocked, remoteOnly, unknown int
	var blockedNames, fallbackNames []string
	for _, r := range active.Profile.Roles {
		switch r.Health {
		case RouteHealthPrimaryReachable:
			primaryOK++
		case RouteHealthFallbackAvailable:
			fallbackAvail++
			fallbackNames = append(fallbackNames, r.UseCase)
		case RouteHealthBlocked:
			blocked++
			blockedNames = append(blockedNames, r.UseCase)
		case RouteHealthRemoteGrantRequired:
			remoteOnly++
		default:
			unknown++
		}
	}

	switch {
	case blocked > 0:
		tone = "err"
		headline = fmt.Sprintf("%d use-case route(s) blocked", blocked)
		text = fmt.Sprintf("Unreachable primary with no reachable fallback: %s.", strings.Join(blockedNames, ", "))
	case fallbackAvail > 0:
		tone = "warn"
		headline = fmt.Sprintf("%d route(s) currently falling back", fallbackAvail)
		text = fmt.Sprintf("Primary unreachable, healthy fallback available for: %s.", strings.Join(fallbackNames, ", "))
	case active.ReadOnly:
		tone = "warn"
		headline = "Active models.json is read-only (duplicate JSON keys)"
		text = fmt.Sprintf("%d primary reachable · %d remote · %d unknown.", primaryOK, remoteOnly, unknown)
	case primaryOK > 0:
		tone = "ok"
		headline = fmt.Sprintf("All %d observed local route(s) reachable on primary", primaryOK)
		var parts []string
		parts = append(parts, fmt.Sprintf("%d primary reachable", primaryOK))
		if remoteOnly > 0 {
			parts = append(parts, fmt.Sprintf("%d remote grant required", remoteOnly))
		}
		if unknown > 0 {
			parts = append(parts, fmt.Sprintf("%d unknown", unknown))
		}
		text = strings.Join(parts, " · ")
	default:
		tone = "muted"
		headline = "Active routes have no live local reachability sample yet"
		text = fmt.Sprintf("%d use case(s) configured (%d remote, %d unknown).", len(active.Profile.Roles), remoteOnly, unknown)
	}
	return headline, tone, text
}

func buildConfigSummaryLine(
	active ActiveConfig,
	catalog ProfileCatalog,
	recipes RecipeCatalog,
	consultStatus ConsultStatus,
) string {
	rev := "none"
	if active.Revision != "" {
		rev = active.Revision
		if len(rev) > 8 {
			rev = rev[:8]
		}
	}
	return fmt.Sprintf("rev %s · %d profiles · %d recipes · %d consultants",
		rev, len(catalog.Profiles), len(recipes.Recipes), len(consultStatus.Consultants))
}

func buildConfigMarkdown(
	active ActiveConfig,
	catalog ProfileCatalog,
	recipes RecipeCatalog,
	consultStatus ConsultStatus,
	headline, finding string,
	generatedAt time.Time,
) string {
	var b strings.Builder
	b.WriteString("# Golem Workbench — Profiles & Recipes Report (Redacted)\n\n")
	fmt.Fprintf(&b, "- **Generated:** %s\n", generatedAt.UTC().Format(time.RFC3339))
	fmt.Fprintf(&b, "- **Origin:** %s\n", active.OriginSource)
	if active.Revision != "" {
		rev := active.Revision
		if len(rev) > 8 {
			rev = rev[:8]
		}
		fmt.Fprintf(&b, "- **Revision:** `%s`\n", rev)
	}
	fmt.Fprintf(&b, "- **Route impact:** %s — %s\n", workbenchfmt.Line(headline), workbenchfmt.Line(finding))
	fmt.Fprintf(&b, "- **Mode:** %s\n", Stage2EditDisclosure)

	if len(active.Profile.Roles) > 0 {
		b.WriteString("\n## Active Role Routing\n\n")
		b.WriteString("| Use Case | Primary | Fallbacks | Live Route Health |\n")
		b.WriteString("| --- | --- | --- | --- |\n")
		for _, r := range active.Profile.Roles {
			fbs := make([]string, 0, len(r.Fallbacks))
			for _, f := range r.Fallbacks {
				fbs = append(fbs, f.Selector)
			}
			fbText := "-"
			if len(fbs) > 0 {
				fbText = strings.Join(fbs, " → ")
			}
			fmt.Fprintf(&b, "| %s | %s | %s | %s |\n",
				workbenchfmt.Cell(r.UseCase), workbenchfmt.Code(workbenchfmt.Cell(r.Primary)), workbenchfmt.Cell(fbText), workbenchfmt.Cell(r.HealthLabel))
		}
	}

	if len(active.Profile.Providers) > 0 {
		b.WriteString("\n## Active Providers (Redacted Credentials)\n\n")
		b.WriteString("| Provider | Endpoint | Format | Auth | Ops Reachability |\n")
		b.WriteString("| --- | --- | --- | --- | --- |\n")
		for _, p := range active.Profile.Providers {
			fmt.Fprintf(&b, "| %s | %s | %s | %s | %s |\n",
				workbenchfmt.Cell(p.Name), workbenchfmt.Code(workbenchfmt.Cell(p.Endpoint)), workbenchfmt.Cell(p.APIFormat), workbenchfmt.Cell(p.AuthLabel), workbenchfmt.Cell(p.OpsState))
		}
	}

	fmt.Fprintf(&b, "\n## Catalog & Extensions\n\n")
	fmt.Fprintf(&b, "- **Profiles available:** %d", len(catalog.Profiles))
	if catalog.ActiveProfileID != "" {
		fmt.Fprintf(&b, " (active default: `%s`)", workbenchfmt.Cell(catalog.ActiveProfileID))
	} else if catalog.ActiveProfileDiagnostic != nil {
		fmt.Fprintf(&b, " (active default diagnostic: `%s`)", catalog.ActiveProfileDiagnostic.Code)
	}
	if catalog.StoreDiagnostic != nil {
		fmt.Fprintf(&b, " (store diagnostic: `%s`)", catalog.StoreDiagnostic.Code)
	}
	b.WriteString("\n")
	fmt.Fprintf(&b, "- **Slash recipes:** %d loaded, %d problem(s)\n", len(recipes.Recipes), len(recipes.Problems))
	fmt.Fprintf(&b, "- **/consult:** %s (%d consultant(s))\n", consultStatus.Status, len(consultStatus.Consultants))
	return b.String()
}
