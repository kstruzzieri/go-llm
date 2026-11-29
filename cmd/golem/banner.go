package main

import (
	"strings"
	"unicode/utf8"
)

// bannerHead is the Golem head as a pixel map, two pixel rows per text row.
// 1-5 are stone shades (light to dark), '#' is the dark gap, '@' is teal and
// '.' is clear.
var bannerHead = [12]string{
	"....11223....",
	"...1112233...",
	"..415525535..",
	"..41@@2@@35..",
	"..411222335..",
	"...4255535...",
	"....42235....",
	"..21.###.33..",
	"2211122333344",
	"21112@@@33344",
	".2112@3@3344.",
	"...42@@@44...",
}

// bannerPixelColor maps a pixel to its 256-color index.
var bannerPixelColor = map[byte]string{
	'1': "253", '2': "251", '3': "249", '4': "246", '5': "242", '#': "236", '@': "38",
}

// bannerWordmark is the half-block "golem". Columns 6 to 10 of rows 1 to 3
// are the teal "o".
var bannerWordmark = [5]string{
	"            █",
	"▄▀▀▀█ ▄▀▀▀▄ █ ▄▀▀▀▄ █▀█▀▄",
	"█   █ █   █ █ █▀▀▀▀ █ █ █",
	"▀▄▄▄█ ▀▄▄▄▀ █ ▀▄▄▄▄ █ █ █",
	"▄▄▄▄▀",
}

const bannerHeadWidth = 13

// bannerTagline is the line under the wordmark.
func bannerTagline(v string) string {
	if v == "" || v == "dev" || v == "(devel)" {
		return "coding agent · dev"
	}
	return "coding agent · v" + strings.TrimPrefix(v, "v")
}

// bannerCell draws one head cell from its top and bottom pixels.
func bannerCell(style consoleStyle, t, b byte) string {
	tc, bc := bannerPixelColor[t], bannerPixelColor[b]
	if style.color {
		switch {
		case tc == "" && bc == "":
			return " "
		case bc == "":
			return style.paint("38;5;"+tc, "▀")
		case tc == "":
			return style.paint("38;5;"+bc, "▄")
		}
		return style.paint("38;5;"+tc+";48;5;"+bc, "▀")
	}
	stone := func(p byte) bool { return p >= '1' && p <= '5' }
	switch {
	case stone(t) && stone(b):
		return "█"
	case stone(t):
		return "▀"
	case stone(b):
		return "▄"
	}
	return " "
}

// renderBanner draws the six-line banner. The head is left out when the
// terminal is too narrow to hold it beside the wordmark and tagline. textOnly
// gives one text line instead, for terminals that draw block characters from
// the font: macOS Terminal.app's fonts make them one em tall in a taller row,
// so the pixel art would show seams between rows.
func renderBanner(style consoleStyle, termWidth int, version string, textOnly bool) string {
	tagline := bannerTagline(version)
	if textOnly {
		return style.paint(sgrBold, "g") + style.paint(sgrBold+";"+sgrTeal, "o") + style.paint(sgrBold, "lem") + "  " + tagline + "\n"
	}
	withHead := termWidth >= bannerHeadWidth+3+max(25, utf8.RuneCountInString(tagline))
	var b strings.Builder
	for i := 0; i < 6; i++ {
		if withHead {
			for c := 0; c < bannerHeadWidth; c++ {
				b.WriteString(bannerCell(style, bannerHead[2*i][c], bannerHead[2*i+1][c]))
			}
			b.WriteString("   ")
		}
		if i == 5 {
			b.WriteString(tagline)
		} else if r := []rune(bannerWordmark[i]); i >= 1 && i <= 3 {
			b.WriteString(string(r[:6]) + style.paint(sgrTeal, string(r[6:11])) + string(r[11:]))
		} else {
			b.WriteString(string(r))
		}
		b.WriteString("\n")
	}
	return b.String()
}

// bannerEligible reports whether this run is an interactive terminal REPL.
func bannerEligible(f flags, stdinTerm, stderrTerm bool) bool {
	return lineSourceModeFor(f) == sourceREPL && isREPLMode(f) && stdinTerm && stderrTerm
}
