package profileid

import (
	"strings"
	"testing"
	"unicode/utf8"
)

func TestParseAndValid(t *testing.T) {
	maxSlug := strings.Repeat("a", 64)
	overSlug := strings.Repeat("a", 65)

	tests := []struct {
		name   string
		in     string
		wantNS string
		wantSL string
		wantOK bool
	}{
		{name: "curated simple", in: "curated/local", wantNS: "curated", wantSL: "local", wantOK: true},
		{name: "user simple", in: "user/work-1", wantNS: "user", wantSL: "work-1", wantOK: true},
		{name: "single char slug", in: "user/a", wantNS: "user", wantSL: "a", wantOK: true},
		{name: "digit start", in: "user/0-dev", wantNS: "user", wantSL: "0-dev", wantOK: true},
		{name: "max length slug", in: "user/" + maxSlug, wantNS: "user", wantSL: maxSlug, wantOK: true},
		{name: "over max length", in: "user/" + overSlug, wantOK: false},
		{name: "empty", in: "", wantOK: false},
		{name: "no slash", in: "local", wantOK: false},
		{name: "unknown namespace", in: "managed/local", wantOK: false},
		{name: "empty slug", in: "user/", wantOK: false},
		{name: "leading dot", in: "user/.active", wantOK: false},
		{name: "leading dash", in: "user/-bad", wantOK: false},
		{name: "uppercase", in: "user/Local", wantOK: false},
		{name: "underscore", in: "user/my_profile", wantOK: false},
		{name: "path traversal", in: "user/../evil", wantOK: false},
		{name: "nested slash", in: "user/a/b", wantOK: false},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			ns, sl, ok := Parse(tc.in)
			if ok != tc.wantOK || ns != tc.wantNS || sl != tc.wantSL {
				t.Fatalf("Parse(%q) = (%q, %q, %v), want (%q, %q, %v)", tc.in, ns, sl, ok, tc.wantNS, tc.wantSL, tc.wantOK)
			}
			if got := Valid(tc.in); got != tc.wantOK {
				t.Fatalf("Valid(%q) = %v, want %v", tc.in, got, tc.wantOK)
			}
		})
	}
}

func TestTruncateForErrorRuneSafe(t *testing.T) {
	if got := TruncateForError("short"); got != "short" {
		t.Fatalf("short string changed: %q", got)
	}
	long := "a" + strings.Repeat("é", 60) // byte 80 lands mid-rune
	got := TruncateForError(long)
	if !strings.HasSuffix(got, "…") {
		t.Fatalf("want ellipsis suffix, got %q", got)
	}
	if !utf8.ValidString(got) {
		t.Fatalf("invalid UTF-8 after truncation: %q", got)
	}
	prefix := strings.TrimSuffix(got, "…")
	if len(prefix) > 80 {
		t.Fatalf("prefix len = %d, want <= 80", len(prefix))
	}
}
