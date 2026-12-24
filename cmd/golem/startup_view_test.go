package main

import (
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	golemruntime "github.com/kstruzzieri/go-llm/golem"
	"github.com/kstruzzieri/go-llm/mcpclient"
	"github.com/kstruzzieri/go-llm/profiles"
	"github.com/kstruzzieri/go-llm/projectcontext"
	"github.com/kstruzzieri/go-llm/provider"
)

var sgrRE = regexp.MustCompile("\x1b\\[[0-9;]*m")

func twoEntries() []attentionEntry {
	return []attentionEntry{
		{
			headline:    []textPart{plain("opencode doesn't list 2 fallback models: "), keep("deepseek-v4-flash"), plain(", "), keep("mimo-v2.5")},
			consequence: "Golem does not start.",
			fix: []textPart{plain("in "), keep("~/.config/go-llm/models.json"), plain(", set "), keep("cloud-flash"), plain(" and "), keep("cloud-mimo"),
				plain(" to model names opencode lists, or remove them from the fallback lists")},
		},
		{
			headline:    []textPart{keep("lc/b"), plain(" was not checked")},
			reason:      []textPart{plain("This run's automatic checks are used up.")},
			consequence: "Golem does not start.",
			fix:         []textPart{plain("run golem again")},
		},
	}
}

const wantGolden = `golem: the agent chain failed its tool-capability check
   1  opencode doesn't list 2 fallback models: deepseek-v4-flash, mimo-v2.5
      Golem does not start.
      Fix: in ~/.config/go-llm/models.json, set cloud-flash and cloud-mimo to
           model names opencode lists, or remove them from the fallback lists
   2  lc/b was not checked
      This run's automatic checks are used up.
      Golem does not start.
      Fix: run golem again`

const goldenSummary = "the agent chain failed its tool-capability check"

func TestCommandResponseGolden(t *testing.T) {
	got := renderCommandResponse(consoleStyle{false, 80}, "golem: ", goldenSummary, twoEntries(), false, false)
	if got != wantGolden {
		t.Fatalf("got:\n%s\nwant:\n%s", got, wantGolden)
	}
}

func TestCommandResponseColor(t *testing.T) {
	got := renderCommandResponse(consoleStyle{true, 80}, "golem: ", goldenSummary, twoEntries(), false, false)
	for _, w := range []string{"\x1b[1;33m1\x1b[0m", "\x1b[1;33m2\x1b[0m", "\x1b[1;32mFix:\x1b[0m"} {
		if !strings.Contains(got, w) {
			t.Errorf("missing %q in %q", w, got)
		}
	}
	if s := sgrRE.ReplaceAllString(got, ""); s != wantGolden {
		t.Fatalf("stripped output differs:\n%s", s)
	}
}

func TestAttentionNumberingWidth(t *testing.T) {
	var es []attentionEntry
	for i := 0; i < 10; i++ {
		es = append(es, attentionEntry{headline: []textPart{plain("alpha beta gamma delta epsilon zeta eta theta iota kappa lambda mu nu xi omicron")}, reason: []textPart{plain("why")}})
	}
	lines := strings.Split(renderCommandResponse(consoleStyle{false, 40}, "", "s", es, false, false), "\n")
	var found bool
	for i, l := range lines {
		if strings.HasPrefix(l, "   10  ") {
			found = true
			if !strings.HasPrefix(lines[i+1], strings.Repeat(" ", 7)) || strings.HasPrefix(lines[i+1], strings.Repeat(" ", 8)) {
				t.Errorf("continuation indent wrong: %q", lines[i+1])
			}
		}
	}
	if !found {
		t.Fatalf("no entry 10 in %q", lines)
	}
	if !strings.Contains(strings.Join(lines, "\n"), "\n      why") {
		t.Errorf("entry 1 body should indent 6")
	}
}

func TestAttentionVerboseDetail(t *testing.T) {
	es := []attentionEntry{{headline: []textPart{plain("h")}, detail: "x"}}
	if got := renderCommandResponse(consoleStyle{false, 80}, "l: ", "s", es, false, false); strings.Contains(got, "Detail:") {
		t.Errorf("detail shown without verbose: %q", got)
	}
	if got := renderCommandResponse(consoleStyle{false, 80}, "l: ", "s", es, true, false); !strings.Contains(got, "\n   Detail: x") {
		t.Errorf("detail missing: %q", got)
	}
	if got := renderCommandResponse(consoleStyle{true, 80}, "l: ", "s", es, true, false); !strings.Contains(got, "\x1b[2m   Detail: x\x1b[0m") && !strings.Contains(got, "\x1b[2mDetail: x\x1b[0m") {
		t.Errorf("detail not dim: %q", got)
	}
}

func TestCommandResponseShapes(t *testing.T) {
	st := consoleStyle{false, 80}
	e := attentionEntry{headline: []textPart{plain("head")}, reason: []textPart{plain("reason")}, consequence: "cons", fix: []textPart{plain("do it")}}
	if got, want := renderCommandResponse(st, "model unchanged: ", "sum", []attentionEntry{e}, false, false),
		"model unchanged: head\n   reason\n   cons\n   Fix: do it"; got != want {
		t.Errorf("single: got %q want %q", got, want)
	}
	if got, want := renderCommandResponse(st, "lead: ", "sum", []attentionEntry{e}, false, true),
		"lead: sum\n   head\n   reason\n   cons\n   Fix: do it"; got != want {
		t.Errorf("alwaysSummary: got %q want %q", got, want)
	}
	bare := attentionEntry{headline: []textPart{plain("only")}}
	if got, want := renderCommandResponse(st, "x: ", "sum", []attentionEntry{bare}, false, false), "x: only"; got != want {
		t.Errorf("bare: got %q want %q", got, want)
	}
}

func TestAttentionNarrowLongTokens(t *testing.T) {
	path := "/very/long/path/" + strings.Repeat("segment/", 7) + "models.json" // > 70 cols
	url := "https://example.com/" + strings.Repeat("u", 45)
	cmd := "golem models -probe-all"
	es := []attentionEntry{{
		headline: []textPart{plain("h")},
		fix:      []textPart{plain("edit "), keep(path), plain(" then open "), keep(url), plain(" or run "), keep(cmd), plain(" to see more things")},
	}}
	got := renderCommandResponse(consoleStyle{false, 40}, "l: ", "s", es, false, false)
	lines := strings.Split(got, "\n")
	var sawPath, sawURL, sawCmd bool
	for _, l := range lines {
		switch {
		case strings.HasSuffix(l, path) && strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(l), "Fix:")) == path:
			sawPath = true
		case strings.TrimSpace(l) == url:
			sawURL = true
		case strings.Contains(l, cmd):
			sawCmd = true
		}
		if displayCols(l) > 40 && !strings.Contains(l, path) && !strings.Contains(l, url) {
			t.Errorf("line too wide (%d): %q", displayCols(l), l)
		}
	}
	if !sawPath || !sawURL || !sawCmd {
		t.Errorf("path=%v url=%v cmd=%v in:\n%s", sawPath, sawURL, sawCmd, got)
	}
}

func TestAttentionWidths(t *testing.T) {
	heads := []string{
		"alpha beta gamma delta epsilon zeta eta theta iota kappa lambda mu",
		"日本語のモデル名 が 見つかりません ので 確認 してください 日本語 テキスト",
		"café résumé naïve café résumé naïve café résumé",
	}
	for _, w := range []int{30, 40, 80, 120} {
		eff := max(w, 40)
		for _, h := range heads {
			es := []attentionEntry{
				{headline: []textPart{plain(h)}, reason: []textPart{plain(h)}, consequence: h, fix: []textPart{plain(h)}},
				{headline: []textPart{plain(h)}},
			}
			lines := strings.Split(renderCommandResponse(consoleStyle{false, eff}, "golem: ", h, es, false, false), "\n")
			if len(lines) < 6 {
				t.Fatalf("width %d: only %d lines for %q", eff, len(lines), h)
			}
			joined := strings.Join(strings.Fields(strings.Join(lines, " ")), " ")
			for _, word := range strings.Fields(h) {
				if !strings.Contains(joined, word) {
					t.Errorf("width %d: word %q lost", eff, word)
				}
			}
			for _, l := range lines {
				if displayCols(l) > eff {
					t.Errorf("width %d: line %d cols: %q", eff, displayCols(l), l)
				}
			}
		}
	}
}

func TestAttentionFitsPrefixesAndIndents(t *testing.T) {
	const model = "llamacpp/qwen3.6:35b-a3b"
	provider := strings.Repeat("p", 39)
	e := attentionEntry{headline: []textPart{keep(model)}, fix: []textPart{keep(provider)}}
	got := renderCommandResponse(consoleStyle{false, 40}, "model unchanged: ", "", []attentionEntry{e}, false, false)
	want := "model unchanged:\n   " + model + "\n   Fix:\n " + provider
	if got != want {
		t.Errorf("response = %q, want %q", got, want)
	}
	lead := "recipes: model hint " + provider + ": "
	got = renderCommandResponse(consoleStyle{false, 40}, lead, "", []attentionEntry{e}, false, false)
	want = "recipes: model hint\n" + provider + ":\n   " + model + "\n   Fix:\n " + provider
	if got != want {
		t.Errorf("recipe response = %q, want %q", got, want)
	}
}

func TestWrapPartsLongRedirectedLine(t *testing.T) {
	parts := []textPart{plain(strings.Repeat("model ", 2048)), keep("golem models")}
	want := "note: " + partsText(parts)
	var got []string
	allocs := testing.AllocsPerRun(3, func() { got = wrapParts(parts, 0, "note: ", "   ") })
	if len(got) != 1 || got[0] != want {
		t.Fatal("redirected response lost text or introduced a line break")
	}
	// Rebuilding the line for every word takes thousands of allocations.
	if allocs > 100 {
		t.Errorf("assembling one redirected line took %.0f allocations", allocs)
	}
}

// A keep part is held whole at every kind of space, and its bytes survive.
func TestAttentionKeepPartsStayWhole(t *testing.T) {
	cmd := "golem models -probe-all"
	nb := "model\u00a0name"
	ideo := "path\u3000dir/file"
	// "   Fix: " (8) + "aaaa bbbb cccc " (15) + "golem models" (12) fits in 40
	// columns, so only keep stops the command splitting before "-probe-all".
	es := []attentionEntry{{
		headline: []textPart{plain("h")},
		fix:      []textPart{plain("aaaa bbbb cccc "), keep(cmd), plain(" and "), keep(nb), plain(" and aaaa bbbb cccc dddd "), keep(ideo)},
	}}
	got := renderCommandResponse(consoleStyle{false, 40}, "l: ", "s", es, false, false)
	for _, k := range []string{cmd, nb, ideo} {
		var n int
		for _, l := range strings.Split(got, "\n") {
			if strings.Contains(l, k) {
				n++
			}
		}
		if n != 1 {
			t.Errorf("keep %q not intact on exactly one line (%d) in:\n%s", k, n, got)
		}
	}
}

// testAdmission is an admission over admEdges: llamacpp is local, opencode
// remote. providerLocal reads the manifest, so no ensure is needed.
func testAdmission(t *testing.T) *destinationAdmission {
	t.Helper()
	adm, err := newDestinationAdmission(destinationAdmissionConfig{Gate: provider.NewDestinationGate(), Edges: admEdges(t)})
	if err != nil {
		t.Fatal(err)
	}
	return adm
}

// The view's -v flag parses, and -version still prints the version.
func TestVerboseFlag(t *testing.T) {
	f, err := parseFlags([]string{"-v"})
	if err != nil || !f.verbose {
		t.Fatalf("parseFlags(-v) = %+v, %v; want verbose", f.verbose, err)
	}
	if f, err = parseFlags(nil); err != nil || f.verbose {
		t.Fatalf("parseFlags() verbose = %v, %v; want false", f.verbose, err)
	}
	in, out, errf := runTestFiles(t)
	if err := run([]string{"-version"}, in, out, errf); err != nil {
		t.Fatal(err)
	}
	if got := readRunTestFile(t, out); got != versionString()+"\n" {
		t.Errorf("-version stdout = %q, want %q", got, versionString()+"\n")
	}
}

// The golem section from spec section 6, at 80 columns without color: the
// rule, then each label padded to 9 columns plus 2 spaces, two spaces before
// the session state.
func TestGolemSectionGolden(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	sess := &replSession{
		destAdmission: testAdmission(t),
		selection:     modelSelection{requested: "agent-m-2", requestedKind: selectorRole, chain: []string{"llamacpp/qwen3.6:35b-a3b"}, useCase: "agent"},
	}
	ep := golemruntime.EffectivePermissions{
		Profile: golemruntime.ProfileTrusted,
		Tools:   []golemruntime.ToolPermission{{Name: "read_file"}, {Name: "run_command"}},
		Command: golemruntime.CommandPermissions{Runtime: "seatbelt", Network: "denied"},
	}
	text, emph := commandsRow(ep, true)
	style := consoleStyle{false, 80}
	got := renderGolemSection(style, []golemRow{
		{label: "workspace", value: workspaceParts(filepath.Join(home, "projects", "ws"), "new session")},
		{label: "primary", value: primaryParts(sess)},
		{label: "commands", value: []textPart{plain(text)}, emphasize: emph},
		{label: "profile", value: []textPart{plain("trusted (-allow-exec)")}},
		{label: "note", value: []textPart{plain("an interrupted undo exists (2 checkpoints); /undo resumes it")}},
	})
	want := style.rule("golem", "") + "\n" +
		"workspace  ~/projects/ws  (new session)\n" +
		"primary    agent-m-2 · qwen3.6:35b-a3b on llamacpp (local)\n" +
		"commands   seatbelt sandbox · network denied\n" +
		"profile    trusted (-allow-exec)\n" +
		"note       an interrupted undo exists (2 checkpoints); /undo resumes it"
	if got != want {
		t.Errorf("golem section:\n%s\nwant:\n%s", got, want)
	}
	// Color: cyan labels and a yellow bold emphasized value; the text under
	// the color is the same.
	host, hostEmph := commandsRow(golemruntime.EffectivePermissions{Profile: golemruntime.ProfileTrusted,
		Tools: []golemruntime.ToolPermission{{Name: "run_command"}}, Command: golemruntime.CommandPermissions{Runtime: "host"}}, true)
	colored := renderGolemSection(consoleStyle{true, 80}, []golemRow{{label: "commands", value: []textPart{plain(host)}, emphasize: hostEmph}})
	if !strings.Contains(colored, "\x1b["+sgrCyan+"mcommands\x1b[0m") || !strings.Contains(colored, "\x1b["+sgrYellowBold+"m"+host+"\x1b[0m") {
		t.Errorf("colored row = %q, want a cyan label and a yellow bold value", colored)
	}
	if plainText := sgrRE.ReplaceAllString(colored, ""); plainText != renderGolemSection(consoleStyle{false, 80}, []golemRow{{label: "commands", value: []textPart{plain(host)}}}) {
		t.Errorf("color changed the text: %q", plainText)
	}
}

// Review Focus 4: at 40 columns a 70-column workspace path and a long
// selector stay whole, nothing passes 40 columns but a lone token, and the
// session state is still shown, at the 11-column continuation indent.
func TestGolemSectionNarrowLongTokens(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	root := "/" + strings.Repeat("w", 69)
	model := "qwen3.6:" + strings.Repeat("m", 40)
	sess := &replSession{selection: modelSelection{requested: "agent", requestedKind: selectorRole, chain: []string{"llamacpp/" + model}}}
	got := renderGolemSection(consoleStyle{false, 40}, []golemRow{
		{label: "workspace", value: workspaceParts(root, "resumed session")},
		{label: "primary", value: primaryParts(sess)},
	})
	lines := strings.Split(got, "\n")
	var sawRoot, sawModel, sawState bool
	for _, l := range lines[1:] {
		tok := strings.TrimSpace(l)
		switch {
		case tok == root:
			sawRoot = true
		case strings.Contains(l, model):
			sawModel = strings.Count(l, model) == 1
		case strings.Contains(l, "(resumed session)"):
			sawState = true
		}
		if displayCols(l) > 40 && !strings.Contains(tok, " ") {
			continue // a lone token
		}
		if displayCols(l) > 40 && tok != root && !strings.Contains(l, model) {
			t.Errorf("line wider than 40 (%d): %q", displayCols(l), l)
		}
	}
	if !sawRoot || !sawModel || !sawState {
		t.Errorf("root=%v model=%v state=%v in:\n%s", sawRoot, sawModel, sawState, got)
	}
	want := []string{"workspace", root, "           (resumed session)"}
	if len(lines) < 4 || strings.Join(lines[1:4], "\n") != strings.Join(want, "\n") {
		t.Errorf("workspace row = %q, want %q", lines[1:min(4, len(lines))], want)
	}
	// A path that fits beside the label wraps only the state, also at 11.
	short := "/" + strings.Repeat("s", 24)
	got = renderGolemSection(consoleStyle{false, 40}, []golemRow{{label: "workspace", value: workspaceParts(short, "resumed session")}})
	narrow := consoleStyle{false, 40}
	if want := narrow.rule("golem", "") + "\nworkspace  " + short + "\n           (resumed session)"; got != want {
		t.Errorf("wrapped state:\n%q\nwant\n%q", got, want)
	}
}

func TestCommandsRowCases(t *testing.T) {
	trusted := golemruntime.ProfileTrusted
	cmd := []golemruntime.ToolPermission{{Name: "read_file"}, {Name: "run_command"}}
	write := []golemruntime.ToolPermission{{Name: "read_file"}, {Name: "write_file"}}
	host := golemruntime.CommandPermissions{Runtime: "host", Network: "unrestricted"}
	for _, tc := range []struct {
		name     string
		ep       golemruntime.EffectivePermissions
		terminal bool
		want     string
		emph     bool
	}{
		{"inspect", golemruntime.EffectivePermissions{Profile: golemruntime.ProfileInspect, Command: golemruntime.CommandPermissions{Runtime: "n/a"}}, true, "none (inspect profile)", false},
		{"trusted neither on a terminal", golemruntime.EffectivePermissions{Profile: trusted, Command: host, Verification: golemruntime.Verification{State: "none"}}, true, "none mounted (/allow-exec enables them)", false},
		{"trusted neither without a terminal", golemruntime.EffectivePermissions{Profile: trusted, Command: host}, false, "none mounted", false},
		{"write-only, armed verifier", golemruntime.EffectivePermissions{Profile: trusted, Tools: write, Command: host, Verification: golemruntime.Verification{State: "armed"}}, true,
			"post-write verifier only · not sandboxed: commands run with your files and network", true},
		{"write-only, host verifier", golemruntime.EffectivePermissions{Profile: trusted, Tools: write, Command: golemruntime.CommandPermissions{Runtime: "seatbelt", Network: "denied"}, Verification: golemruntime.Verification{State: "host-verifier"}}, true,
			"post-write verifier only · seatbelt sandbox · network denied", false},
		{"write-only, absent verifier", golemruntime.EffectivePermissions{Profile: trusted, Tools: write, Command: host, Verification: golemruntime.Verification{State: "absent"}}, true, "none mounted (/allow-exec enables them)", false},
		{"write-only, disabled verifier", golemruntime.EffectivePermissions{Profile: trusted, Tools: write, Command: host, Verification: golemruntime.Verification{State: "disabled"}}, false, "none mounted", false},
		{"-allow-tool run_command", golemruntime.EffectivePermissions{Profile: trusted, Tools: cmd, Command: host}, false, "not sandboxed: commands run with your files and network", true},
		{"start_command alone", golemruntime.EffectivePermissions{Profile: trusted, Tools: []golemruntime.ToolPermission{{Name: "start_command"}}, Command: host}, false, "not sandboxed: commands run with your files and network", true},
		{"seatbelt denied", golemruntime.EffectivePermissions{Profile: trusted, Tools: cmd, Command: golemruntime.CommandPermissions{Runtime: "seatbelt", Network: "denied"}}, true, "seatbelt sandbox · network denied", false},
		{"seatbelt allowed", golemruntime.EffectivePermissions{Profile: trusted, Tools: cmd, Command: golemruntime.CommandPermissions{Runtime: "seatbelt", Network: "allowed"}}, true, "seatbelt sandbox · network allowed", false},
		{"bwrap ip-denied", golemruntime.EffectivePermissions{Profile: trusted, Tools: cmd, Command: golemruntime.CommandPermissions{Runtime: "bwrap", Network: "ip-denied"}}, true, "bwrap sandbox · IP network denied (Unix sockets allowed)", false},
		{"bwrap allowed", golemruntime.EffectivePermissions{Profile: trusted, Tools: cmd, Command: golemruntime.CommandPermissions{Runtime: "bwrap", Network: "allowed"}}, true, "bwrap sandbox · network allowed", false},
		{"host", golemruntime.EffectivePermissions{Profile: trusted, Tools: cmd, Command: host}, true, "not sandboxed: commands run with your files and network", true},
		{"strict approval narrows allowed network", golemruntime.EffectivePermissions{Profile: trusted, Tools: cmd, StrictApproval: true, Command: golemruntime.CommandPermissions{Runtime: "seatbelt", Network: "allowed"}}, true,
			"seatbelt sandbox · network allowed · strict approval denies network to commands approved after exposure", false},
		{"strict approval, bwrap allowed", golemruntime.EffectivePermissions{Profile: trusted, Tools: cmd, StrictApproval: true, Command: golemruntime.CommandPermissions{Runtime: "bwrap", Network: "allowed"}}, true,
			"bwrap sandbox · network allowed · strict approval denies IP network to commands approved after exposure (Unix sockets allowed)", false},
		{"strict approval, network already denied", golemruntime.EffectivePermissions{Profile: trusted, Tools: cmd, StrictApproval: true, Command: golemruntime.CommandPermissions{Runtime: "seatbelt", Network: "denied"}}, true, "seatbelt sandbox · network denied", false},
		{"strict approval on host", golemruntime.EffectivePermissions{Profile: trusted, Tools: cmd, StrictApproval: true, Command: host}, true, "not sandboxed: commands run with your files and network", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, emph := commandsRow(tc.ep, tc.terminal)
			if got != tc.want || emph != tc.emph {
				t.Errorf("commandsRow = (%q, %v), want (%q, %v)", got, emph, tc.want, tc.emph)
			}
		})
	}
}

// commandsLine paints the disclosure yellow bold only when commandsRow
// emphasizes it and the style has color.
func TestCommandsLine(t *testing.T) {
	host := golemruntime.EffectivePermissions{Profile: golemruntime.ProfileTrusted, Tools: []golemruntime.ToolPermission{{Name: "run_command"}},
		Command: golemruntime.CommandPermissions{Runtime: "host", Network: "unrestricted"}}
	native := host
	native.Command = golemruntime.CommandPermissions{Runtime: "seatbelt", Network: "denied"}
	color, plain := consoleStyle{color: true, width: 80}, consoleStyle{width: 80}
	for _, tc := range []struct {
		name  string
		ep    golemruntime.EffectivePermissions
		style consoleStyle
		want  string
	}{
		{"host, color", host, color, "commands: \x1b[1;33mnot sandboxed: commands run with your files and network\x1b[0m"},
		{"host, no color", host, plain, "commands: not sandboxed: commands run with your files and network"},
		{"native, color", native, color, "commands: seatbelt sandbox · network denied"},
		{"native, no color", native, plain, "commands: seatbelt sandbox · network denied"},
	} {
		if got := commandsLine(tc.ep, false, tc.style); got != tc.want {
			t.Errorf("%s: commandsLine = %q, want %q", tc.name, got, tc.want)
		}
	}
}

func TestPrimaryRowCases(t *testing.T) {
	adm := testAdmission(t)
	for _, tc := range []struct {
		name string
		sel  modelSelection
		want string
	}{
		{"role", modelSelection{requested: "agent-m-2", requestedKind: selectorRole, chain: []string{"llamacpp/qwen3.6:35b-a3b", "opencode/x"}}, "agent-m-2 · qwen3.6:35b-a3b on llamacpp (local)"},
		{"remote role", modelSelection{requested: "cloud", requestedKind: selectorRole, chain: []string{"opencode/deepseek/v4"}}, "cloud · deepseek/v4 on opencode (remote)"},
		{"direct selector", modelSelection{requested: "llamacpp/m", requestedKind: selectorModel, chain: []string{"llamacpp/m"}}, "m on llamacpp (local)"},
		{"providerless bare head under a role", modelSelection{requested: "agent", requestedKind: selectorRole, chain: []string{"bare-model"}}, "agent · bare-model"},
		{"providerless bare head", modelSelection{chain: []string{"bare-model"}}, "bare-model"},
		{"empty chain", modelSelection{useRecommend: true, useCase: "agent"}, "model recommendation (use case: agent)"},
		{"unknown locality", modelSelection{requested: "agent", requestedKind: selectorRole, chain: []string{"elsewhere/m"}}, "agent · m on elsewhere"},
		{"escaped fields", modelSelection{requested: "r\x1b[2J", requestedKind: selectorRole, chain: []string{"p\u202e/m\n"}}, `r\x1b[2J · m\n on p\u202e`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := partsText(primaryParts(&replSession{destAdmission: adm, selection: tc.sel})); got != tc.want {
				t.Errorf("primary = %q, want %q", got, tc.want)
			}
		})
	}
	// No admission at all (a session built without one) is unknown locality.
	if got := partsText(primaryParts(&replSession{selection: modelSelection{chain: []string{"llamacpp/m"}}})); got != "m on llamacpp" {
		t.Errorf("primary without an admission = %q", got)
	}
}

// C10-11: resolveProfile names how the profile was chosen.
func TestProfileReason(t *testing.T) {
	for _, tc := range []struct {
		name   string
		args   []string
		want   golemruntime.Profile
		reason string
	}{
		{"explicit inspect", []string{"-profile", "inspect"}, golemruntime.ProfileInspect, "(-profile)"},
		{"explicit trusted", []string{"-profile", "trusted", "-allow-write"}, golemruntime.ProfileTrusted, "(-profile)"},
		{"legacy opt-in", []string{"-allow-exec"}, golemruntime.ProfileTrusted, "(-allow-exec)"},
		{"one-shot opt-in", []string{"-p", "hi", "-allow-tool", "run_command"}, golemruntime.ProfileTrusted, "(-allow-tool)"},
		{"dropped opt-in", []string{"-p", "hi", "-allow-write"}, golemruntime.ProfileInspect, "(default)"},
		{"default", nil, golemruntime.ProfileInspect, "(default)"},
		{"agentflow", []string{"-plan", "p.json", "-approve-plan-edits", "-approve-plan-gates"}, golemruntime.ProfileTrusted, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, err := parseFlags(tc.args)
			if err != nil {
				t.Fatal(err)
			}
			f, _, _ = normalizeFlags(f)
			got, _, reason := resolveProfile(f)
			if got != tc.want || reason != tc.reason {
				t.Errorf("resolveProfile(%q) = (%s, %q), want (%s, %q)", tc.args, got, reason, tc.want, tc.reason)
			}
		})
	}
}

// startupEntry is the spec section 6 sample problem, worded for a startup
// that goes on.
func startupEntry() attentionEntry {
	e := twoEntries()[0]
	e.consequence = "Golem works without them."
	return e
}

// The needs-attention section from spec section 6: a yellow bold title in the
// rule, each number at column 0, its text and continuations at column 3.
func TestNeedsAttentionGolden(t *testing.T) {
	style := consoleStyle{false, 75}
	got := renderNeedsAttention(style, []attentionEntry{startupEntry()}, false, "")
	want := style.rule("1 needs attention", "") + "\n" +
		"1  opencode doesn't list 2 fallback models: deepseek-v4-flash, mimo-v2.5\n" +
		"   Golem works without them.\n" +
		"   Fix: in ~/.config/go-llm/models.json, set cloud-flash and cloud-mimo to\n" +
		"        model names opencode lists, or remove them from the fallback lists"
	if got != want {
		t.Errorf("needs attention:\n%s\nwant:\n%s", got, want)
	}
	if got := renderNeedsAttention(style, nil, false, ""); got != "" {
		t.Errorf("no entries rendered %q, want nothing", got)
	}
	// Two or more: "need", and every number at column 0 with its text at 3.
	es := []attentionEntry{startupEntry(), {headline: []textPart{plain("second")}, consequence: "c"}}
	two := strings.Split(renderNeedsAttention(style, es, false, ""), "\n")
	if len(two) != 7 || !strings.HasPrefix(two[0], "── 2 need attention ") || two[5] != "2  second" || two[6] != "   c" {
		t.Errorf("two entries:\n%s", strings.Join(two, "\n"))
	}
	// Color: the title and each number yellow bold, Fix: green bold, the
	// text under the color unchanged.
	colored := renderNeedsAttention(consoleStyle{true, 75}, es, false, "")
	for _, w := range []string{"\x1b[" + sgrYellowBold + "m2 need attention\x1b[0m", "\x1b[" + sgrYellowBold + "m1\x1b[0m  opencode", "\x1b[" + sgrYellowBold + "m2\x1b[0m  second", "\x1b[" + sgrGreenBold + "mFix:\x1b[0m"} {
		if !strings.Contains(colored, w) {
			t.Errorf("colored section lacks %q:\n%q", w, colored)
		}
	}
	if s := sgrRE.ReplaceAllString(colored, ""); s != renderNeedsAttention(style, es, false, "") {
		t.Errorf("color changed the text:\n%s", s)
	}
	// Ten or more keep the text at column 3.
	var ten []attentionEntry
	for range 10 {
		ten = append(ten, attentionEntry{headline: []textPart{plain("h")}, consequence: "c"})
	}
	if lines := strings.Split(renderNeedsAttention(style, ten, false, ""), "\n"); len(lines) != 21 || lines[19] != "10 h" || lines[20] != "   c" {
		t.Errorf("ten entries = %q", lines)
	}
}

// Verbose entries add their dim Detail: line under the text.
func TestNeedsAttentionVerboseDetail(t *testing.T) {
	es := []attentionEntry{{headline: []textPart{plain("h")}, consequence: "c", detail: "model list at http://x: HTTP 500 Internal Server Error"}}
	if got := renderNeedsAttention(consoleStyle{false, 80}, es, false, ""); strings.Contains(got, "Detail:") {
		t.Errorf("detail without -v:\n%s", got)
	}
	if got := renderNeedsAttention(consoleStyle{false, 80}, es, true, ""); !strings.Contains(got, "\n   Detail: model list at http://x: HTTP 500 Internal Server Error") {
		t.Errorf("detail with -v:\n%s", got)
	}
	if got := renderHeadlessAttention(consoleStyle{false, 80}, es, true); !strings.Contains(got, "\n      Detail: model list") {
		t.Errorf("headless detail with -v:\n%s", got)
	}
}

// Headless output numbers a lone problem too, its number at column 3 (spec
// Decision 5); the block opens with golem: and the count.
func TestHeadlessAttentionNumbered(t *testing.T) {
	style := consoleStyle{false, 80}
	e := attentionEntry{headline: []textPart{plain("head")}, consequence: "Golem works without it.", fix: []textPart{plain("do it")}}
	if got, want := renderHeadlessAttention(style, []attentionEntry{e}, false),
		"golem: 1 needs attention\n   1  head\n      Golem works without it.\n      Fix: do it"; got != want {
		t.Errorf("one entry:\n%q\nwant\n%q", got, want)
	}
	if got := renderHeadlessAttention(style, []attentionEntry{e, e}, false); !strings.HasPrefix(got, "golem: 2 need attention\n   1  head\n") || !strings.Contains(got, "\n   2  head\n") {
		t.Errorf("two entries:\n%s", got)
	}
	if got := renderHeadlessAttention(style, nil, false); got != "" {
		t.Errorf("no entries rendered %q", got)
	}
	// Through a -p run with a missing fallback.
	spacingEnv(t)
	m := newMock857(t, "agent-model")
	_, stderr, err := runView(t, "", runHooks{}, viewArgs(missingFallbackCfg(t, m.URL, "gone-model"), t.TempDir(), "-p", "say done")...)
	if err != nil {
		t.Fatalf("run: %v\n%s", err, stderr)
	}
	if !strings.Contains(stderr, "\ngolem: 1 needs attention\n   1  local doesn't list fallback model gone-model\n      Golem works without it.\n") {
		t.Errorf("-p stderr:\n%s", stderr)
	}
	// With -v: the commands and notes block, the details, then needs attention.
	spacingEnv(t)
	_, stderr, err = runView(t, "", runHooks{}, viewArgs(missingFallbackCfg(t, m.URL, "gone-model"), t.TempDir(), "-p", "say done", "-allow-tool", "run_command", "-v")...)
	if err != nil {
		t.Fatalf("run -v: %v\n%s", err, stderr)
	}
	inOrder(t, stderr, "commands: ", "── details", "golem: 1 needs attention")
}

// ruleSGR paints the title in the given color; rule is ruleSGR with bold.
func TestRuleSGR(t *testing.T) {
	s := consoleStyle{true, 40}
	if got := s.ruleSGR(sgrYellowBold, "t", ""); !strings.Contains(got, "\x1b["+sgrYellowBold+"mt\x1b[0m") ||
		sgrRE.ReplaceAllString(got, "") != sgrRE.ReplaceAllString(s.rule("t", ""), "") {
		t.Errorf("ruleSGR = %q", got)
	}
	if s.rule("t", "sub") != s.ruleSGR(sgrBold, "t", "sub") {
		t.Error("rule is not ruleSGR with bold")
	}
}

// A headless run has no session to restart: its repairs say to run again,
// and golem models' to run golem models again. Kept parts are never
// rewritten.
func TestHeadlessRepairsSayRunAgain(t *testing.T) {
	e := attentionEntry{headline: parts("x"), consequence: "y.",
		fix: parts("check ", keep("then restart golem"), ", then restart golem (see docs)")}
	got := partsText(rewordRestart([]attentionEntry{e}, "then run again")[0].fix)
	if want := "check then restart golem, then run again (see docs)"; got != want {
		t.Errorf("fix = %q, want %q", got, want)
	}
	if partsText(e.fix) != "check then restart golem, then restart golem (see docs)" {
		t.Errorf("the entry itself was rewritten: %q", partsText(e.fix))
	}
	block := renderHeadlessAttention(consoleStyle{}, []attentionEntry{e}, false)
	if !strings.Contains(block, ", then run again (see docs)") || strings.Contains(block, ", then restart golem") {
		t.Errorf("headless block:\n%s", block)
	}
	if block := renderNeedsAttention(consoleStyle{}, []attentionEntry{e}, false, ""); !strings.Contains(block, ", then restart golem (see docs)") {
		t.Errorf("REPL block:\n%s", block)
	}
}

// A copyable command in a repair and a protected field in a reason stay on
// one physical line at every width that fits them (section 6's wrapping rule).
func TestNarrowWidthKeepsProtectedText(t *testing.T) {
	for _, tc := range []struct {
		name  string
		e     attentionEntry
		whole []string
	}{
		{"mcp review", mcpRefusalProblem(&mcpclient.AdmissionError{Alias: "fs", Reason: "connection_changed", ConnectionChanges: []string{"auth header"}}),
			[]string{"golem mcp inspect", "golem mcp approve", `"auth header"`}},
		{"mcp digests", mcpRefusalProblem(&mcpclient.AdmissionError{Alias: "fs", Reason: "catalog_changed", PinnedDigest: "old digest", CandidateDigest: "new digest",
			Diff: mcpclient.CatalogDiff{Added: []string{"mcp__fs__a", "mcp__fs__b", "mcp__fs__c"}, Changed: []mcpclient.CatalogChange{{Name: "mcp__fs__read", Fields: []string{"description", "schema"}}}}}),
			[]string{`"old digest"`, `"new digest"`}},
		{"vector spaces", retrieveIssue{kind: retrieveMismatch, stored: "old model", expected: []string{"new model", "next model"}}.problem(repairFacts{}),
			[]string{`"old model"`, `"new model"`, `"next model"`}},
		{"local git key", gitContextProblem(&gitContextError{err: errors.New("refused"), kind: gitRefusedInclude, key: "include.my path"}),
			[]string{`"include.my path"`, "git config --local -e"}},
		{"worktree git key", gitContextProblem(&gitContextError{err: errors.New("refused"), kind: gitRefusedFilter, worktree: true, key: "filter.my name.clean"}),
			[]string{`"filter.my name.clean"`, "git config --worktree -e"}},
	} {
		for width := 24; width <= 160; width++ {
			lines := renderEntryBody(consoleStyle{false, width}, tc.e, true, "", "   ")
			// Every token here fits the narrowest width, so prose still wraps.
			for _, l := range lines {
				if displayCols(l) > width {
					t.Errorf("%s at width %d: line wider than the terminal: %q", tc.name, width, l)
				}
			}
			text := strings.Join(lines, "\n")
			for _, w := range tc.whole {
				if !strings.Contains(text, w) {
					t.Errorf("%s at width %d splits %q:\n%s", tc.name, width, w, text)
					break
				}
			}
		}
	}
}

func TestNotePartsCheckpointSummary(t *testing.T) {
	tests := []struct {
		name     string
		sum      checkpointSummary
		headless bool
		want     []string
	}{
		{
			name: "unset emits nothing",
			sum:  checkpointSummary{},
		},
		{
			name: "zero completed emits nothing",
			sum:  checkpointSummary{state: checkpointSummaryAvailable, completed: 0},
		},
		{
			name: "one completed",
			sum:  checkpointSummary{state: checkpointSummaryAvailable, completed: 1},
			want: []string{"1 checkpoint available (/rewind or /undo)"},
		},
		{
			name: "multiple completed",
			sum:  checkpointSummary{state: checkpointSummaryAvailable, completed: 3},
			want: []string{"3 checkpoints available (/rewind or /undo)"},
		},
		{
			name: "unavailable never fabricates zero",
			sum:  checkpointSummary{state: checkpointSummaryUnavailable},
			want: []string{"checkpoints unavailable"},
		},
		{
			name:     "headless omits REPL checkpoint note",
			sum:      checkpointSummary{state: checkpointSummaryAvailable, completed: 2},
			headless: true,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := liveNotes(&replSession{checkpoints: tc.sum}, &startupView{}, tc.headless)
			if !slices.Equal(got, tc.want) {
				t.Fatalf("liveNotes = %#v, want %#v", got, tc.want)
			}
		})
	}
}

func TestRenderCompactHeader(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	adm := testAdmission(t)
	trustedCmd := []golemruntime.ToolPermission{{Name: "read_file"}, {Name: "run_command"}}
	hostEP := golemruntime.EffectivePermissions{
		Profile: golemruntime.ProfileTrusted,
		Tools:   trustedCmd,
		Command: golemruntime.CommandPermissions{Runtime: "host", Network: "unrestricted"},
	}
	seatbeltEP := golemruntime.EffectivePermissions{
		Profile: golemruntime.ProfileTrusted,
		Tools:   trustedCmd,
		Command: golemruntime.CommandPermissions{Runtime: "seatbelt", Network: "denied"},
	}
	bwrapEP := golemruntime.EffectivePermissions{
		Profile: golemruntime.ProfileTrusted,
		Tools:   trustedCmd,
		Command: golemruntime.CommandPermissions{Runtime: "bwrap", Network: "ip-denied"},
	}
	inspectEP := golemruntime.EffectivePermissions{
		Profile: golemruntime.ProfileInspect,
		Command: golemruntime.CommandPermissions{Runtime: "n/a"},
	}

	t.Run("trusted ask with model profile and checkpoints fits 3 lines at 80 cols", func(t *testing.T) {
		sess := &replSession{
			root:            filepath.Join(home, "projects", "ws"),
			profile:         golemruntime.ProfileTrusted,
			mode:            modeAsk,
			activeProfileID: profiles.ID("curated/local"),
			destAdmission:   adm,
			selection:       modelSelection{chain: []string{"llamacpp/qwen3.6:35b-a3b"}, useCase: "agent"},
			checkpoints:     checkpointSummary{state: checkpointSummaryAvailable, completed: 3},
		}
		v := &startupView{sessionState: "new session"}
		plain := renderCompactHeaderFor(consoleStyle{color: false, width: 80}, sess, v, hostEP, true, true)
		lines := strings.Split(plain, "\n")
		if len(lines) != 3 {
			t.Fatalf("got %d lines, want 3:\n%s", len(lines), plain)
		}
		for i, l := range lines {
			if cols := displayCols(l); cols > 80 {
				t.Errorf("line %d is %d cols (>80): %q", i+1, cols, l)
			}
		}
		if lines[0] != "golem · model profile: curated/local · qwen3.6:35b-a3b on llamacpp (local)" {
			t.Errorf("line 1 = %q", lines[0])
		}
		if !strings.Contains(lines[1], "runtime: trusted") || !strings.Contains(lines[1], "mode: ask") || !strings.Contains(lines[1], "3 checkpoints (/undo)") {
			t.Errorf("line 2 = %q", lines[1])
		}
		if lines[2] != "commands: not sandboxed: commands run with your files and network" {
			t.Errorf("line 3 = %q", lines[2])
		}
		// Color preserves exact stripped text and paints host disclosure yellow bold.
		colored := renderCompactHeaderFor(consoleStyle{color: true, width: 80}, sess, v, hostEP, true, true)
		if stripped := sgrRE.ReplaceAllString(colored, ""); stripped != plain {
			t.Errorf("colored header differs when stripped:\n%s\nwant:\n%s", stripped, plain)
		}
		if !strings.Contains(colored, "\x1b["+sgrYellowBold+"mnot sandboxed: commands run with your files and network\x1b[0m") {
			t.Errorf("colored line 3 lacks yellow-bold host disclosure: %q", colored)
		}
	})

	t.Run("trusted plan preserves mandatory line 3 from EffectivePermissions", func(t *testing.T) {
		sess := &replSession{
			root:          filepath.Join(home, "ws"),
			profile:       golemruntime.ProfileTrusted,
			mode:          modePlan,
			destAdmission: adm,
			selection:     modelSelection{chain: []string{"llamacpp/agent-model"}, useCase: "agent"},
			checkpoints:   checkpointSummary{state: checkpointSummaryAvailable, completed: 0},
		}
		got := renderCompactHeaderFor(consoleStyle{width: 80}, sess, &startupView{sessionState: "new session"}, hostEP, true, true)
		lines := strings.Split(got, "\n")
		if len(lines) != 3 {
			t.Fatalf("trusted plan header = %d lines, want 3:\n%s", len(lines), got)
		}
		if !strings.Contains(lines[1], "runtime: trusted") || !strings.Contains(lines[1], "mode: plan") || !strings.Contains(lines[1], "0 checkpoints") {
			t.Errorf("line 2 = %q", lines[1])
		}
		if lines[2] != "commands: not sandboxed: commands run with your files and network" {
			t.Errorf("line 3 = %q", lines[2])
		}
	})

	t.Run("inspect omits line 3 for a 2-line header", func(t *testing.T) {
		sess := &replSession{
			root:          filepath.Join(home, "ws"),
			profile:       golemruntime.ProfileInspect,
			mode:          modePlan,
			destAdmission: adm,
			selection:     modelSelection{chain: []string{"llamacpp/agent-model"}, useCase: "agent"},
			checkpoints:   checkpointSummary{state: checkpointSummaryAvailable, completed: 0},
		}
		got := renderCompactHeaderFor(consoleStyle{width: 80}, sess, &startupView{sessionState: "persistence off"}, inspectEP, true, true)
		lines := strings.Split(got, "\n")
		if len(lines) != 2 {
			t.Fatalf("inspect header = %d lines, want 2:\n%s", len(lines), got)
		}
		if !strings.Contains(lines[1], "runtime: inspect") || !strings.Contains(lines[1], "mode: plan") {
			t.Errorf("line 2 = %q", lines[1])
		}
		if strings.Contains(got, "commands:") {
			t.Errorf("inspect header must omit commands line:\n%s", got)
		}
	})

	t.Run("seatbelt and bwrap preserve sandbox policy text on line 3", func(t *testing.T) {
		sess := &replSession{
			root:          filepath.Join(home, "ws"),
			profile:       golemruntime.ProfileTrusted,
			mode:          modeAsk,
			destAdmission: adm,
			selection:     modelSelection{chain: []string{"llamacpp/agent-model"}, useCase: "agent"},
			checkpoints:   checkpointSummary{state: checkpointSummaryUnavailable},
		}
		for _, tc := range []struct {
			name string
			ep   golemruntime.EffectivePermissions
			want string
		}{
			{"seatbelt", seatbeltEP, "commands: seatbelt sandbox · network denied"},
			{"bwrap", bwrapEP, "commands: bwrap sandbox · IP network denied (Unix sockets allowed)"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				got := renderCompactHeaderFor(consoleStyle{width: 80}, sess, &startupView{sessionState: "resumed session"}, tc.ep, true, true)
				lines := strings.Split(got, "\n")
				if len(lines) != 3 || lines[2] != tc.want {
					t.Fatalf("got:\n%s\nwant line 3 %q", got, tc.want)
				}
				if !strings.Contains(lines[1], "checkpoints unavailable") || strings.Contains(lines[1], "0 checkpoints") {
					t.Errorf("unavailable checkpoints must not fabricate zero: %q", lines[1])
				}
				for i, l := range lines {
					if displayCols(l) > 80 {
						t.Errorf("line %d exceeds 80 cols (%d): %q", i+1, displayCols(l), l)
					}
				}
			})
		}
	})

	t.Run("long dynamic segments and hostile control bytes fit 80 cols cleanly", func(t *testing.T) {
		hostile := "bad\x1b[2J\u202e" + strings.Repeat("x", 60)
		flood := "m" + strings.Repeat("\u0301", 30)
		sess := &replSession{
			root:            filepath.Join(home, "very", "deep", "nested", "workspace", hostile),
			profile:         golemruntime.ProfileTrusted,
			mode:            modeAsk,
			activeProfileID: profiles.ID("user/" + strings.Repeat("p", 50)),
			destAdmission:   adm,
			selection:       modelSelection{chain: []string{"opencode/" + flood + "-" + strings.Repeat("q", 50)}, useCase: "agent"},
			checkpoints:     checkpointSummary{state: checkpointSummaryAvailable, completed: 12},
		}
		for _, width := range []int{80, 40} {
			got := renderCompactHeaderFor(consoleStyle{width: width}, sess, &startupView{sessionState: "resumed session"}, hostEP, true, true)
			lines := strings.Split(got, "\n")
			if len(lines) < 3 {
				t.Fatalf("width %d: got %d lines:\n%s", width, len(lines), got)
			}
			for i, l := range lines {
				if cols := displayCols(l); cols > width {
					t.Errorf("width %d: line %d = %d cols: %q", width, i+1, cols, l)
				}
			}
			// The disclosure is never clipped: past the width it wraps at a word.
			if text := strings.Join(strings.Fields(strings.Join(lines[2:], " ")), " "); text != "commands: not sandboxed: commands run with your files and network" {
				t.Errorf("width %d: commands disclosure = %q", width, text)
			}
			if strings.ContainsAny(got, "\x1b\u202e\r") {
				t.Errorf("width %d: raw control or bidi byte leaked: %q", width, got)
			}
			if width == 80 && !strings.Contains(lines[0], "(remote)") {
				t.Errorf("width 80: line 1 lost remote locality: %q", lines[0])
			}
			if width == 40 && (!strings.Contains(lines[1], "runtime: trusted") || !strings.Contains(lines[1], "mode: ask")) {
				t.Errorf("width 40: line 2 dropped runtime/mode: %q", lines[1])
			}
		}
	})

	t.Run("escapes straddling cut boundary never emit corrupted half-escapes", func(t *testing.T) {
		// Place an escape right where clipping lands at narrow widths.
		escapedTail := "ab\x1b\u202ecd\x1bef"
		sess := &replSession{
			root:            filepath.Join(home, escapedTail),
			profile:         golemruntime.ProfileTrusted,
			mode:            modeAsk,
			activeProfileID: profiles.ID("user/p"),
			destAdmission:   adm,
			selection:       modelSelection{useRecommend: true, useCase: "agent\x1b[31m\u202e" + strings.Repeat("u", 30)},
			checkpoints:     checkpointSummary{state: checkpointSummaryAvailable, completed: 1},
		}
		for _, width := range []int{80, 40, 24} {
			got := renderCompactHeaderFor(consoleStyle{width: width}, sess, &startupView{sessionState: "new session"}, hostEP, true, true)
			lines := strings.Split(got, "\n")
			for i := 0; i < 2; i++ {
				if cols := displayCols(lines[i]); cols > width {
					t.Errorf("width %d: line %d = %d cols (>%d): %q", width, i+1, cols, width, lines[i])
				}
				if regexp.MustCompile(`\\(x[0-9a-f]?|u[0-9a-f]{0,3})(…|»|$)`).MatchString(lines[i]) {
					t.Errorf("width %d: line %d cut mid-escape: %q", width, i+1, lines[i])
				}
			}
		}
	})

	t.Run("recommendation mode and bare providerless selector on line 1", func(t *testing.T) {
		recSess := &replSession{
			root:            filepath.Join(home, "ws"),
			profile:         golemruntime.ProfileInspect,
			mode:            modePlan,
			activeProfileID: profiles.ID("curated/local"),
			selection:       modelSelection{useRecommend: true, useCase: "agent"},
		}
		gotRec := renderCompactHeaderFor(consoleStyle{width: 80}, recSess, &startupView{sessionState: "new session"}, inspectEP, true, true)
		if !strings.HasPrefix(gotRec, "golem · model profile: curated/local · model recommendation (use case: agent)\n") {
			t.Errorf("recommendation line 1 = %q", gotRec)
		}
		bareSess := &replSession{
			root:      filepath.Join(home, "ws"),
			profile:   golemruntime.ProfileInspect,
			mode:      modePlan,
			selection: modelSelection{chain: []string{"bare-model"}},
		}
		gotBare := renderCompactHeaderFor(consoleStyle{width: 80}, bareSess, &startupView{sessionState: "new session"}, inspectEP, true, true)
		if !strings.HasPrefix(gotBare, "golem · bare-model\n") {
			t.Errorf("bare selector line 1 = %q", gotBare)
		}
	})
}

func TestCompactHeaderKeepsWorkspaceName(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	for _, state := range []string{"new session", "resumed session", "persistence off"} {
		for _, completed := range []int{0, 1, 12, 345} {
			for _, dir := range []string{"github/go-llm", "github/geo-iq-server", "geo-iq-server"} {
				sess := &replSession{
					root:        filepath.Join(home, "projects", dir),
					profile:     golemruntime.ProfileTrusted,
					mode:        modeAsk,
					selection:   modelSelection{chain: []string{"local/m"}},
					checkpoints: checkpointSummary{state: checkpointSummaryAvailable, completed: completed},
				}
				got := compactLine2(consoleStyle{width: 80}, sess, &startupView{sessionState: state})
				if name := "/" + filepath.Base(dir) + " ("; !strings.Contains(got, name) {
					t.Errorf("%s, %d checkpoints: line 2 cut the workspace name %q: %q", state, completed, name, got)
				}
				if cols := displayCols(got); cols > 80 {
					t.Errorf("%s, %d checkpoints: line 2 = %d cols: %q", state, completed, cols, got)
				}
			}
		}
	}
}

func TestCompactHeaderWrapsLongCommandsPolicy(t *testing.T) {
	sess := &replSession{root: "/ws", profile: golemruntime.ProfileTrusted, mode: modeAsk, selection: modelSelection{chain: []string{"local/m"}}}
	for _, rt := range []string{"seatbelt", "bwrap"} {
		ep := golemruntime.EffectivePermissions{
			Profile:        golemruntime.ProfileTrusted,
			Tools:          []golemruntime.ToolPermission{{Name: "run_command"}},
			Command:        golemruntime.CommandPermissions{Runtime: rt, Network: "allowed"},
			StrictApproval: true,
		}
		policy, _ := commandsRow(ep, true)
		plain := renderCompactHeaderFor(consoleStyle{width: 80}, sess, &startupView{sessionState: "new session"}, ep, true, true)
		lines := strings.Split(plain, "\n")[2:]
		if len(lines) < 2 {
			t.Fatalf("%s: policy did not wrap: %q", rt, lines)
		}
		for i, l := range lines {
			if cols := displayCols(l); cols > 80 {
				t.Errorf("%s: policy row %d = %d cols: %q", rt, i+1, cols, l)
			}
		}
		if text := strings.Join(strings.Fields(strings.Join(lines, " ")), " "); text != "commands: "+policy {
			t.Errorf("%s: policy = %q, want %q", rt, text, "commands: "+policy)
		}
		colored := renderCompactHeaderFor(consoleStyle{color: true, width: 80}, sess, &startupView{sessionState: "new session"}, ep, true, true)
		if stripped := sgrRE.ReplaceAllString(colored, ""); stripped != plain {
			t.Errorf("%s: color changed the layout:\n%s\nwant:\n%s", rt, stripped, plain)
		}
	}
}

func TestCompactDeferredProjectContextFlushAndK1(t *testing.T) {
	t.Run("flushDeferredProject writes loadErr and mismatchLine without extra blank line", func(t *testing.T) {
		f, err := os.CreateTemp(t.TempDir(), "stderr")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = f.Close() })
		spacer := &blockSpacer{}
		v := &startupView{
			deferredProject: &deferredProjectContextReview{
				loadErr:      errors.New("boom"),
				mismatchLine: "project context untrusted: expected sha256:0000; actual unavailable: boom",
			},
		}
		v.flush(f, spacer, nil, flags{})
		got := readRunTestFile(t, f)
		want := "project context unavailable: the documents could not be read\nproject context untrusted: expected sha256:0000; actual unavailable: boom\n"
		if got != want {
			t.Errorf("flush output = %q, want %q", got, want)
		}
		if v.deferredProject != nil {
			t.Error("deferredProject was not cleared after flush")
		}
	})

	t.Run("transition keeps K1 shown false when stderr refuses write", func(t *testing.T) {
		ro, err := os.Open(os.DevNull)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = ro.Close() })
		docs := []projectcontext.Document{{Source: "workspace", Path: "/ws/AGENTS.md", Size: 4, Content: "rule"}}
		state := newProjectContextState("/ws", docs, false, nil)
		sess := &replSession{
			root:           "/ws",
			profile:        golemruntime.ProfileInspect,
			mode:           modePlan,
			stdinTerminal:  true,
			selection:      modelSelection{chain: []string{"local/m"}},
			projectContext: &state,
		}
		v := &startupView{
			sessionState:    "persistence off",
			deferredProject: &deferredProjectContextReview{},
		}
		v.transition(ro, &blockSpacer{}, sess, flags{}, repairFacts{})
		if sess.projectContext.shown.set {
			t.Error("K1 violated: shown.set marked true after failed stderr write")
		}
	})

	t.Run("transition writes deferredPublished approved receipt beneath compact header", func(t *testing.T) {
		f, err := os.CreateTemp(t.TempDir(), "stderr")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = f.Close() })
		docs := []projectcontext.Document{{Source: "workspace", Path: "/ws/AGENTS.md", Size: 4, Content: "rule"}}
		state := newProjectContextState("/ws", docs, false, nil)
		grants := newApprovalGrants()
		state.approve(grants, state.digest)
		sysIn := projectContextInputs(systemInputs{}, docs, gitContextSnapshot{}, true)
		sess := &replSession{
			root:           "/ws",
			profile:        golemruntime.ProfileInspect,
			mode:           modePlan,
			stdinTerminal:  true,
			selection:      modelSelection{chain: []string{"local/m"}},
			grants:         grants,
			sysInputs:      sysIn,
			projectContext: &state,
		}
		v := &startupView{
			sessionState:      "persistence off",
			deferredPublished: true,
		}
		v.transition(f, &blockSpacer{}, sess, flags{}, repairFacts{})
		got := readRunTestFile(t, f)
		hdrIdx := strings.Index(got, "golem · m on local")
		approvedIdx := strings.Index(got, "project context approved: "+formatProjectContextDigest(state.digest))
		if hdrIdx < 0 || approvedIdx < hdrIdx {
			t.Errorf("expected compact header before approved project-context receipt:\n%s", got)
		}
	})

	t.Run("pre-admission failure flushes deferred project-context mismatch", func(t *testing.T) {
		spacingEnv(t)
		root := t.TempDir()
		writeTrustDocument(t, root, "guidance")
		badDigest := "sha256:" + strings.Repeat("0", 64)
		_, stderr, err := runView(t, "", runHooks{stdinTerminal: boolPtr(true)},
			"-config", filepath.Join(t.TempDir(), "missing.json"),
			"-root", root,
			"-trust-project-context", badDigest,
			"-no-probe", "-no-cap-probe", "-no-memory", "-no-rag", "-no-git-context", "-no-auto-index", "-no-session",
		)
		if err == nil {
			t.Fatal("expected missing -config to fail")
		}
		if !strings.Contains(stderr, "project context untrusted: expected "+badDigest) {
			t.Errorf("pre-admission failure dropped deferred project-context mismatch:\n%s", stderr)
		}
	})
}

func TestCompactInterruptedUndoWarning(t *testing.T) {
	tests := []struct {
		name string
		sess *replSession
		want string
	}{
		{"none", &replSession{}, ""},
		{"eager pending", &replSession{undoPending: 2}, "warning: an interrupted undo exists (2 checkpoint(s)); /undo resumes it"},
		{"eager unknown", &replSession{undoPending: -1}, "warning: an interrupted undo may exist; /undo resumes it"},
		{"lazy peek undoing", &replSession{checkpoints: checkpointSummary{state: checkpointSummaryUnavailable, undoing: 1}},
			"warning: an interrupted undo exists (1 checkpoint(s)); /undo resumes it"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := compactInterruptedUndoWarning(consoleStyle{width: 80}, tc.sess); got != tc.want {
				t.Errorf("got %q, want %q", got, tc.want)
			}
		})
	}
}
