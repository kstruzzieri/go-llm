package main

import (
	"errors"
	"os"
	"regexp"
	"strings"
	"testing"
	"unicode/utf8"
)

var sgrSeq = regexp.MustCompile("\x1b\\[[0-9;]*m")

func TestBannerHeadMap(t *testing.T) {
	for i, row := range bannerHead {
		if n := utf8.RuneCountInString(row); n != 13 {
			t.Errorf("row %d has %d runes, want 13", i, n)
		}
		if strings.Trim(row, ".12345#@") != "" {
			t.Errorf("row %d = %q has a rune outside .12345#@", i, row)
		}
	}
}

const bannerNoColorGolden = `   ▄█████▄                  █
  ██▀▀█▀▀██     ▄▀▀▀█ ▄▀▀▀▄ █ ▄▀▀▀▄ █▀█▀▄
  ▀███████▀     █   █ █   █ █ █▀▀▀▀ █ █ █
  ▄▄▀▀▀▀▀▄▄     ▀▄▄▄█ ▀▄▄▄▀ █ ▀▄▄▄▄ █ █ █
█████▀▀▀█████   ▄▄▄▄▀
 ▀▀██ ▀ ██▀▀    coding agent · v0.9.0
`

func TestRenderBannerNoColorGolden(t *testing.T) {
	got := renderBanner(consoleStyle{false, 80}, 80, "0.9.0", false)
	if got != bannerNoColorGolden {
		t.Errorf("banner =\n%s\nwant\n%s", got, bannerNoColorGolden)
	}
	if strings.Contains(got, "\x1b") {
		t.Error("no-color banner contains ESC")
	}
}

func TestRenderBannerColor(t *testing.T) {
	const wantPlain = `   ▄▀▀▀▀▀▄                  █
  ▀▀▀▀▀▀▀▀▀     ▄▀▀▀█ ▄▀▀▀▄ █ ▄▀▀▀▄ █▀█▀▄
  ▀▀▀▀▀▀▀▀▀     █   █ █   █ █ █▀▀▀▀ █ █ █
  ▄▄▀▀▀▀▀▄▄     ▀▄▄▄█ ▀▄▄▄▀ █ ▀▄▄▄▄ █ █ █
▀▀▀▀▀▀▀▀▀▀▀▀▀   ▄▄▄▄▀
 ▀▀▀▀▀▀▀▀▀▀▀    coding agent · v0.9.0
`
	got := renderBanner(consoleStyle{true, 80}, 80, "0.9.0", false)
	if plain := sgrSeq.ReplaceAllString(got, ""); plain != wantPlain {
		t.Errorf("banner without SGR =\n%s\nwant\n%s", plain, wantPlain)
	}
	lines := strings.Split(got, "\n")
	if !strings.Contains(lines[1], "\x1b[38;5;38m▄▀▀▀▄\x1b[0m") {
		t.Errorf("line 1 = %q, want the teal o segment", lines[1])
	}
	tag := lines[5]
	i := strings.Index(tag, "coding")
	if i < 4 {
		t.Fatalf("tagline line = %q, want coding agent after the head", tag)
	}
	if sgrSeq.MatchString(tag[i-4:]) {
		t.Errorf("tagline line has SGR after the head: %q", tag)
	}
	// Pixel rows 2 and 3, column 4: '5' over '@'. Rows 10 and 11, column 5: '@' over '@'.
	for _, c := range []struct{ line, cell string }{
		{lines[1], "\x1b[38;5;242;48;5;38m▀\x1b[0m"},
		{lines[5], "\x1b[38;5;38;48;5;38m▀\x1b[0m"},
	} {
		if !strings.Contains(c.line, c.cell) {
			t.Errorf("line %q lacks cell %q", c.line, c.cell)
		}
	}
}

func TestBannerHeadDropThreshold(t *testing.T) {
	for _, c := range []struct {
		version  string
		width    int
		wantHead bool
	}{
		{"0.9.0", 40, false}, {"0.9.0", 41, true},
		{"0.10.0-rc1", 41, false}, {"0.10.0-rc1", 42, true},
		{"0.9.0", 80, true}, {"0.10.0-rc1", 80, true},
	} {
		got := renderBanner(consoleStyle{false, 80}, c.width, c.version, false)
		if n := strings.Count(got, "\n"); n != 6 {
			t.Errorf("%s@%d: %d lines, want 6", c.version, c.width, n)
		}
		if headless := strings.HasPrefix(got, "            █"); headless == c.wantHead {
			t.Errorf("%s@%d: head present = %v, want %v\n%s", c.version, c.width, !headless, c.wantHead, got)
		}
	}
}

func TestBannerTagline(t *testing.T) {
	for in, want := range map[string]string{
		"0.9.0": "coding agent · v0.9.0", "v0.9.0": "coding agent · v0.9.0",
		"": "coding agent · dev", "(devel)": "coding agent · dev", "dev": "coding agent · dev",
		"v0.9.1-0.20261128000000-abcdef123456": "coding agent · v0.9.1-0.20261128000000-abcdef123456",
	} {
		if got := bannerTagline(in); got != want {
			t.Errorf("bannerTagline(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestBannerEligible(t *testing.T) {
	for _, c := range []struct {
		name               string
		args               []string
		stdinTerm, errTerm bool
		want               bool
	}{
		{"repl", nil, true, true, true},
		{"agentflow src", []string{"-agentflow-src", "x"}, true, true, true},
		{"prompt", []string{"-p", "hi"}, true, true, false},
		{"prompt stdin", []string{"-p", "-"}, true, true, false},
		{"goal", []string{"-goal", "g"}, true, true, false},
		{"plan", []string{"-plan", "p"}, true, true, false},
		{"resume", []string{"-agentflow-resume", "-plan", "p"}, true, true, false},
		{"stdin not a terminal", nil, false, true, false},
		{"stderr not a terminal", nil, true, false, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			f, err := parseFlags(c.args)
			if err != nil {
				t.Fatal(err)
			}
			if got := bannerEligible(f, c.stdinTerm, c.errTerm); got != c.want {
				t.Errorf("bannerEligible = %v, want %v", got, c.want)
			}
		})
	}
}

type widthOps struct {
	term  bool
	width int
	err   error
}

func (o widthOps) IsTerminal(int) bool           { return o.term }
func (o widthOps) GetSize(int) (int, int, error) { return o.width, 24, o.err }
func (o widthOps) supportsANSI(int) bool         { return true }

func TestRawTermWidth(t *testing.T) {
	for _, c := range []struct {
		ops  widthOps
		want int
	}{
		{widthOps{true, 0, errors.New("no size")}, 80},
		{widthOps{true, 0, nil}, 80},
		{widthOps{true, 30, nil}, 30},
		{widthOps{true, 120, nil}, 120},
		{widthOps{false, 120, nil}, 80},
	} {
		if got := rawTermWidth(c.ops, os.Stderr); got != c.want {
			t.Errorf("rawTermWidth(%+v) = %d, want %d", c.ops, got, c.want)
		}
	}
}

// TestRenderBannerColorGolden pins every colored byte of the banner against
// an oracle built independently of renderBanner from the approved pixel map.
func TestRenderBannerColorGolden(t *testing.T) {
	want := []string{
		"   \x1b[38;5;253m▄\x1b[0m\x1b[38;5;253;48;5;253m▀\x1b[0m\x1b[38;5;253;48;5;253m▀\x1b[0m\x1b[38;5;251;48;5;251m▀\x1b[0m\x1b[38;5;251;48;5;251m▀\x1b[0m\x1b[38;5;249;48;5;249m▀\x1b[0m\x1b[38;5;249m▄\x1b[0m                  █",
		"  \x1b[38;5;246;48;5;246m▀\x1b[0m\x1b[38;5;253;48;5;253m▀\x1b[0m\x1b[38;5;242;48;5;38m▀\x1b[0m\x1b[38;5;242;48;5;38m▀\x1b[0m\x1b[38;5;251;48;5;251m▀\x1b[0m\x1b[38;5;242;48;5;38m▀\x1b[0m\x1b[38;5;242;48;5;38m▀\x1b[0m\x1b[38;5;249;48;5;249m▀\x1b[0m\x1b[38;5;242;48;5;242m▀\x1b[0m     ▄▀▀▀█ \x1b[38;5;38m▄▀▀▀▄\x1b[0m █ ▄▀▀▀▄ █▀█▀▄",
		"  \x1b[38;5;246m▀\x1b[0m\x1b[38;5;253;48;5;246m▀\x1b[0m\x1b[38;5;253;48;5;251m▀\x1b[0m\x1b[38;5;251;48;5;242m▀\x1b[0m\x1b[38;5;251;48;5;242m▀\x1b[0m\x1b[38;5;251;48;5;242m▀\x1b[0m\x1b[38;5;249;48;5;249m▀\x1b[0m\x1b[38;5;249;48;5;242m▀\x1b[0m\x1b[38;5;242m▀\x1b[0m     █   █ \x1b[38;5;38m█   █\x1b[0m █ █▀▀▀▀ █ █ █",
		"  \x1b[38;5;251m▄\x1b[0m\x1b[38;5;253m▄\x1b[0m\x1b[38;5;246m▀\x1b[0m\x1b[38;5;251;48;5;236m▀\x1b[0m\x1b[38;5;251;48;5;236m▀\x1b[0m\x1b[38;5;249;48;5;236m▀\x1b[0m\x1b[38;5;242m▀\x1b[0m\x1b[38;5;249m▄\x1b[0m\x1b[38;5;249m▄\x1b[0m     ▀▄▄▄█ \x1b[38;5;38m▀▄▄▄▀\x1b[0m █ ▀▄▄▄▄ █ █ █",
		"\x1b[38;5;251;48;5;251m▀\x1b[0m\x1b[38;5;251;48;5;253m▀\x1b[0m\x1b[38;5;253;48;5;253m▀\x1b[0m\x1b[38;5;253;48;5;253m▀\x1b[0m\x1b[38;5;253;48;5;251m▀\x1b[0m\x1b[38;5;251;48;5;38m▀\x1b[0m\x1b[38;5;251;48;5;38m▀\x1b[0m\x1b[38;5;249;48;5;38m▀\x1b[0m\x1b[38;5;249;48;5;249m▀\x1b[0m\x1b[38;5;249;48;5;249m▀\x1b[0m\x1b[38;5;249;48;5;249m▀\x1b[0m\x1b[38;5;246;48;5;246m▀\x1b[0m\x1b[38;5;246;48;5;246m▀\x1b[0m   ▄▄▄▄▀",
		" \x1b[38;5;251m▀\x1b[0m\x1b[38;5;253m▀\x1b[0m\x1b[38;5;253;48;5;246m▀\x1b[0m\x1b[38;5;251;48;5;251m▀\x1b[0m\x1b[38;5;38;48;5;38m▀\x1b[0m\x1b[38;5;249;48;5;38m▀\x1b[0m\x1b[38;5;38;48;5;38m▀\x1b[0m\x1b[38;5;249;48;5;246m▀\x1b[0m\x1b[38;5;249;48;5;246m▀\x1b[0m\x1b[38;5;246m▀\x1b[0m\x1b[38;5;246m▀\x1b[0m    coding agent · v0.9.0",
	}
	got := renderBanner(consoleStyle{true, 80}, 80, "0.9.0", false)
	if want := strings.Join(want, "\n") + "\n"; got != want {
		t.Errorf("colored banner =\n%q\nwant\n%q", got, want)
	}
}

// TestRenderBannerTerminalApp pins the one-line banner used in macOS
// Terminal.app, whose fonts' block characters stop short of the row and would
// draw the pixel art with seams between rows.
func TestRenderBannerTerminalApp(t *testing.T) {
	for _, c := range []struct {
		style   consoleStyle
		width   int
		version string
		want    string
	}{
		{consoleStyle{false, 80}, 80, "0.9.0", "golem  coding agent · v0.9.0\n"},
		{consoleStyle{false, 80}, 30, "0.9.0", "golem  coding agent · v0.9.0\n"},
		{consoleStyle{false, 80}, 120, "", "golem  coding agent · dev\n"},
		{consoleStyle{true, 80}, 80, "0.9.0", "\x1b[1mg\x1b[0m\x1b[1;38;5;38mo\x1b[0m\x1b[1mlem\x1b[0m  coding agent · v0.9.0\n"},
		{consoleStyle{true, 80}, 30, "v0.9.0", "\x1b[1mg\x1b[0m\x1b[1;38;5;38mo\x1b[0m\x1b[1mlem\x1b[0m  coding agent · v0.9.0\n"},
	} {
		got := renderBanner(c.style, c.width, c.version, true)
		if got != c.want {
			t.Errorf("color=%v width=%d version=%q: banner = %q, want %q", c.style.color, c.width, c.version, got, c.want)
		}
		for _, r := range got {
			if r >= 0x2580 && r <= 0x259F {
				t.Errorf("color=%v width=%d: banner holds block element %q: %q", c.style.color, c.width, r, got)
			}
		}
	}
}
