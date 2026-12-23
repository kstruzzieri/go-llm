package workbenchhttp

import (
	"io/fs"
	"regexp"
	"strings"
	"testing"
)

func TestEmbeddedAssetsNonEmptyAndSafe(t *testing.T) {
	forbiddenPatterns := []struct {
		name string
		re   *regexp.Regexp
	}{
		{"innerHTML", regexp.MustCompile(`\binnerHTML\b`)},
		{"outerHTML", regexp.MustCompile(`\bouterHTML\b`)},
		{"insertAdjacentHTML", regexp.MustCompile(`\binsertAdjacentHTML\b`)},
		{"eval(", regexp.MustCompile(`\beval\s*\(`)},
		{"new Function", regexp.MustCompile(`\bnew\s+Function\b`)},
		{"javascript: URI", regexp.MustCompile(`(?i)javascript\s*:`)},
	}
	htmlForbidden := []struct {
		name string
		re   *regexp.Regexp
	}{
		{"inline style attribute", regexp.MustCompile(`(?i)\sstyle\s*=`)},
		{"inline style tag", regexp.MustCompile(`(?is)<style\b`)},
		{"inline event handler attribute", regexp.MustCompile(`(?i)\son[a-z]+\s*=`)},
		{"inline script body", regexp.MustCompile(`(?is)<script[^>]*>[\s\S]*?\S[\s\S]*?</script>`)},
	}
	cssForbidden := []struct {
		name string
		re   *regexp.Regexp
	}{
		{"@keyframes animation", regexp.MustCompile(`(?i)@keyframes\b`)},
		{"CSS gradient", regexp.MustCompile(`(?i)(linear|radial|conic)-gradient\s*\(`)},
	}

	for path, entry := range allowedAssets {
		raw, err := fs.ReadFile(embeddedAssets, entry.file)
		if err != nil {
			t.Fatalf("read embedded asset %s (%s): %v", path, entry.file, err)
		}
		src := string(raw)
		if len(strings.TrimSpace(src)) == 0 {
			t.Fatalf("embedded asset %s is empty", entry.file)
		}
		for _, fp := range forbiddenPatterns {
			if fp.re.MatchString(src) {
				t.Errorf("asset %s contains forbidden pattern %s", entry.file, fp.name)
			}
		}
		if strings.HasSuffix(entry.file, ".html") {
			for _, fp := range htmlForbidden {
				if fp.re.MatchString(src) {
					t.Errorf("HTML asset %s contains forbidden pattern %s", entry.file, fp.name)
				}
			}
		}
		if strings.HasSuffix(entry.file, ".css") {
			for _, fp := range cssForbidden {
				if fp.re.MatchString(src) {
					t.Errorf("CSS asset %s contains forbidden pattern %s", entry.file, fp.name)
				}
			}
		}
	}
}

func TestBootJSZeroStaticImportsAndSyncScrub(t *testing.T) {
	raw, err := fs.ReadFile(embeddedAssets, "assets/boot.js")
	if err != nil {
		t.Fatal(err)
	}
	src := string(raw)

	// Static ES import declarations (import ... from ... or import "...") must not exist in boot.js
	// so #k= is scrubbed synchronously before any child module fetch occurs.
	staticImport := regexp.MustCompile(`(?m)^\s*import\s+[^(\n]`)
	if staticImport.MatchString(src) {
		t.Fatalf("boot.js must contain zero static import declarations:\n%s", src)
	}

	replaceIdx := strings.Index(src, "replaceState")
	dynImportIdx := strings.Index(src, `import("./app.js")`)
	if replaceIdx < 0 {
		t.Fatal("boot.js missing history.replaceState scrub")
	}
	if dynImportIdx < 0 {
		t.Fatal(`boot.js missing dynamic import("./app.js")`)
	}
	if replaceIdx > dynImportIdx {
		t.Fatal("boot.js must call replaceState before dynamically importing ./app.js")
	}
	if !strings.Contains(src, `[A-Za-z0-9_-]{43}`) {
		t.Fatal("boot.js must strictly match 43-char raw base64url #k= secret")
	}
}

func TestFrontendStructuralContracts(t *testing.T) {
	indexRaw, err := fs.ReadFile(embeddedAssets, "assets/index.html")
	if err != nil {
		t.Fatal(err)
	}
	index := string(indexRaw)
	for _, want := range []string{
		`name="color-scheme" content="light dark"`,
		`<script type="module" src="/assets/boot.js"></script>`,
		`aria-live="polite"`,
		`<main`,
		`class="brand-mark"`,
		`id="shortcuts-menu"`,
		`id="controls-menu"`,
		`id="report-popover"`,
	} {
		if !strings.Contains(index, want) {
			t.Errorf("index.html missing %q", want)
		}
	}

	domRaw, err := fs.ReadFile(embeddedAssets, "assets/dom.js")
	if err != nil {
		t.Fatal(err)
	}
	dom := string(domRaw)
	for _, want := range []string{"moveBefore", "activeElement", "http://www.w3.org/2000/svg", "term-help", "help-tip", "helpTerm"} {
		if !strings.Contains(dom, want) {
			t.Errorf("dom.js missing %q", want)
		}
	}

	opsRaw, err := fs.ReadFile(embeddedAssets, "assets/tabs/ops.js")
	if err != nil {
		t.Fatal(err)
	}
	ops := string(opsRaw)
	for _, want := range []string{"backend_model", "configured", "provider", "reconcileKeyed", "latency_split", "insight-bar", "buildMarkdownReport", "applyRoute"} {
		if !strings.Contains(ops, want) {
			t.Errorf("tabs/ops.js missing %q", want)
		}
	}

	runsRaw, err := fs.ReadFile(embeddedAssets, "assets/tabs/runs.js")
	if err != nil {
		t.Fatal(err)
	}
	runs := string(runsRaw)
	for _, want := range []string{"createRunsTab", "renderWaterfallSvg", "renderPressureCacheSvg", "verified_applied", "unverified_key_unavailable", "unverified_key_mismatch", "coincident_load", "buildMarkdownReport", "applyRoute", "sp.approval_mode"} {
		if !strings.Contains(runs, want) {
			t.Errorf("tabs/runs.js missing %q", want)
		}
	}

	profilesRaw, err := fs.ReadFile(embeddedAssets, "assets/tabs/profiles.js")
	if err != nil {
		t.Fatal(err)
	}
	profiles := string(profilesRaw)
	for _, want := range []string{"createProfilesTab", "renderRouteFlowSvg", "Simulated — live backends untouched", "Reset simulation", "literal_redacted", "buildMarkdownReport", "applyRoute"} {
		if !strings.Contains(profiles, want) {
			t.Errorf("tabs/profiles.js missing %q", want)
		}
	}
}

// Flex and grid rules would otherwise override the browser's default hidden
// styling, leaving stale contents visible when a poll withdraws a value.
func TestEmbeddedCSSRespectsHiddenState(t *testing.T) {
	css, err := fs.ReadFile(embeddedAssets, "assets/workbench.css")
	if err != nil {
		t.Fatal(err)
	}
	hidden := regexp.MustCompile(`(?m)^\[hidden\]\s*\{\s*display:\s*none\s*!important;?\s*\}`)
	if !hidden.Match(css) {
		t.Error("component layout rules must not override the hidden attribute")
	}
}
