package main

import (
	"regexp"
	"strings"
	"testing"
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
			reason:      "This run's automatic checks are used up.",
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
		es = append(es, attentionEntry{headline: []textPart{plain("alpha beta gamma delta epsilon zeta eta theta iota kappa lambda mu nu xi omicron")}, reason: "why"})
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
	e := attentionEntry{headline: []textPart{plain("head")}, reason: "reason", consequence: "cons", fix: []textPart{plain("do it")}}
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
				{headline: []textPart{plain(h)}, reason: h, consequence: h, fix: []textPart{plain(h)}},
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
