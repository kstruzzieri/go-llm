package hostgit

import (
	"slices"
	"strings"
	"testing"
)

func TestBuildIsolatedReadOnlyEnv(t *testing.T) {
	parent := map[string]string{
		"PATH":                  "/usr/bin:/bin",
		"HOME":                  "/tmp/home",
		"USER":                  "tester",
		"TMPDIR":                "/tmp",
		"LANG":                  "en_US.UTF-8",
		"XDG_CONFIG_HOME":       "/tmp/xdg",
		"GIT_CONFIG_GLOBAL":     "/tmp/evil.gitconfig",
		"GIT_CONFIG_SYSTEM":     "/tmp/evil.system",
		"GIT_CONFIG_NOSYSTEM":   "0",
		"GIT_DIR":               "/tmp/other/.git",
		"GIT_WORK_TREE":         "/tmp/other",
		"GIT_INDEX_FILE":        "/tmp/other/index",
		"GIT_PAGER":             "evil-pager",
		"GIT_TERMINAL_PROMPT":   "1",
		"GIT_NO_LAZY_FETCH":     "0",
		"GIT_CONFIG_PARAMETERS": "'core.sshCommand=evil'",
		"OPENAI_API_KEY":        "synthetic-parent-key",
	}
	lookup := func(k string) (string, bool) {
		v, ok := parent[k]
		return v, ok
	}

	env := BuildIsolatedReadOnlyEnv("darwin", lookup)
	wantPresent := []string{
		"GIT_ATTR_NOSYSTEM=1",
		"GIT_CONFIG_GLOBAL=/dev/null",
		"GIT_CONFIG_NOSYSTEM=1",
		"GIT_LITERAL_PATHSPECS=1",
		"GIT_NO_LAZY_FETCH=1",
		"GIT_PAGER=cat",
		"GIT_TERMINAL_PROMPT=0",
		"HOME=/tmp/home",
		"LANG=en_US.UTF-8",
		"LC_ALL=C",
		"PATH=/usr/bin:/bin",
		"TMPDIR=/tmp",
		"USER=tester",
	}
	if !slices.Equal(env, wantPresent) {
		t.Fatalf("BuildIsolatedReadOnlyEnv(darwin) =\n%v\nwant:\n%v", env, wantPresent)
	}

	winEnv := BuildIsolatedReadOnlyEnv("windows", lookup)
	if !slices.Contains(winEnv, "GIT_CONFIG_GLOBAL=NUL") {
		t.Fatalf("windows env missing GIT_CONFIG_GLOBAL=NUL: %v", winEnv)
	}
}

func TestVersionAtLeast(t *testing.T) {
	cases := []struct {
		major, minor int
		min          Version
		want         bool
	}{
		{2, 44, MinReadOnlyVersion, false},
		{2, 45, MinReadOnlyVersion, true},
		{2, 50, MinReadOnlyVersion, true},
		{3, 0, MinReadOnlyVersion, true},
		{2, 37, MinHostVersion, false},
		{2, 38, MinHostVersion, true},
	}
	for _, tc := range cases {
		if got := VersionAtLeast(tc.major, tc.minor, tc.min); got != tc.want {
			t.Errorf("VersionAtLeast(%d, %d, %s) = %v, want %v", tc.major, tc.minor, tc.min, got, tc.want)
		}
	}
}

func TestFilterCredentialStatusLines(t *testing.T) {
	raw := strings.Join([]string{
		"## main...origin/main",
		" M main.go",
		"?? .env",
		"?? .env.local",
		"?? .env.example",
		" M sub/.ssh/id_rsa",
		`?? "dir/.aws/credentials"`,
		"A  pkg/ok.go",
		"",
	}, "\n")
	got, withheld := FilterCredentialStatusLines(raw)
	if withheld != 4 {
		t.Fatalf("withheld = %d, want 4\ngot:\n%s", withheld, got)
	}
	for _, forbidden := range []string{".env\n", ".env.local", "id_rsa", "credentials"} {
		if strings.Contains(got, forbidden) {
			t.Errorf("filtered status leaked %q:\n%s", forbidden, got)
		}
	}
	for _, kept := range []string{"## main...origin/main", " M main.go", "?? .env.example", "A  pkg/ok.go"} {
		if !strings.Contains(got, kept) {
			t.Errorf("filtered status dropped %q:\n%s", kept, got)
		}
	}
}

func TestFilterCredentialStatLines(t *testing.T) {
	raw := strings.Join([]string{
		" main.go             | 4 ++--",
		" .env                | 2 ++",
		" .../.ssh/id_rsa     | 1 +",
		" cfg/{.env.example => .env.prod} | 1 +",
		" 4 files changed, 6 insertions(+), 2 deletions(-)",
		"",
	}, "\n")
	got, withheld := FilterCredentialStatLines(raw)
	if withheld != 3 {
		t.Fatalf("withheld = %d, want 3\ngot:\n%s", withheld, got)
	}
	for _, forbidden := range []string{".env ", "id_rsa", ".env.prod"} {
		if strings.Contains(got, forbidden) {
			t.Errorf("filtered stat leaked %q:\n%s", forbidden, got)
		}
	}
	if !strings.Contains(got, "main.go") || !strings.Contains(got, "4 files changed") {
		t.Errorf("filtered stat dropped expected lines:\n%s", got)
	}
}

func TestScreenAndBoundRedactsAndCaps(t *testing.T) {
	syntheticToken := "sk-" + "test1234567890abcdef123456"
	raw := "line1\n+api_key=" + syntheticToken + "\n" + strings.Repeat("a", 500) + "\n"
	content, truncated, spans := ScreenAndBound(raw, false, 200, true)
	if !truncated {
		t.Fatal("expected truncation")
	}
	if spans == 0 {
		t.Fatal("expected redacted span count > 0")
	}
	if len(content) > 200 {
		t.Fatalf("len(content) = %d, want <= 200", len(content))
	}
	if strings.Contains(content, syntheticToken) {
		t.Fatalf("synthetic token leaked: %s", content)
	}
	if !strings.Contains(content, "[truncated at 200 bytes]") {
		t.Fatalf("missing truncation marker: %s", content)
	}
}

func TestSafeConfigKeyRedactsSubsectionAndCapsLength(t *testing.T) {
	urlKey := "credential.https://user:sk-syntheticSecret12345@example.invalid.helper"
	got := SafeConfigKey(urlKey)
	if got != "credential.<redacted>.helper" {
		t.Fatalf("SafeConfigKey(url) = %q, want credential.<redacted>.helper", got)
	}
	if strings.Contains(got, "syntheticSecret") {
		t.Fatalf("SafeConfigKey leaked secret: %q", got)
	}
	if got := SafeConfigKey("include.path"); got != "include.path" {
		t.Fatalf("SafeConfigKey(include.path) = %q, want include.path", got)
	}
	longKey := "pager." + strings.Repeat("a", 500)
	if got := SafeConfigKey(longKey); len(got) > 128 {
		t.Fatalf("len(SafeConfigKey(long)) = %d, want <= 128", len(got))
	}
}

func TestDropDanglingTailRequiresMatchingPEMLabel(t *testing.T) {
	// A truncated PRIVATE KEY followed by an unrelated END CERTIFICATE line must
	// still be dropped from the BEGIN PRIVATE KEY line onward.
	in := "safe header\n-----BEGIN PRIVATE KEY-----\nMIIBsyntheticBodyLine\n-----END CERTIFICATE-----\ntrailing\n"
	got := DropDanglingTail(in)
	if strings.Contains(got, "MIIBsyntheticBodyLine") || strings.Contains(got, "BEGIN PRIVATE KEY") {
		t.Fatalf("DropDanglingTail kept mismatched PEM block:\n%s", got)
	}
	if got != "safe header\n" {
		t.Fatalf("DropDanglingTail = %q, want %q", got, "safe header\n")
	}

	// An earlier unclosed PRIVATE KEY followed by a closed CERTIFICATE must also
	// be dropped.
	in2 := "keep\n-----BEGIN PRIVATE KEY-----\nMIIBsyntheticBodyLine\n-----BEGIN CERTIFICATE-----\nabc\n-----END CERTIFICATE-----\n"
	got2 := DropDanglingTail(in2)
	if got2 != "keep\n" {
		t.Fatalf("DropDanglingTail(mixed) = %q, want %q", got2, "keep\n")
	}
}

func TestFilterCredentialStatLinesHandlesPipeInDirName(t *testing.T) {
	raw := " foo | /.env | 2 ++\n ok.go | 1 +\n"
	got, withheld := FilterCredentialStatLines(raw)
	if withheld != 1 || strings.Contains(got, ".env") || !strings.Contains(got, "ok.go") {
		t.Fatalf("FilterCredentialStatLines = (%q, %d), want withheld=1 without .env", got, withheld)
	}
}
