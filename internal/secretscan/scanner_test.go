package secretscan

import (
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestRedactDiff(t *testing.T) {
	t.Parallel()
	const value = "SyntheticAlphaBeta1234567890Example"
	for _, tc := range []struct {
		name, patch, want string
		spans             int
	}{
		{"both sides", "-password=" + value + "\n+password=" + value + "\n",
			"-password=[REDACTED_SECRET]\n+password=[REDACTED_SECRET]\n", 2},
		{"bearer", "@@ -1 +0,0 @@\n-Bearer " + value + "\n", "@@ -1 +0,0 @@\n-Bearer [REDACTED_SECRET]\n", 1},
		{"multiline", "------BEGIN PRIVATE KEY-----\n-synthetic\n------END PRIVATE KEY-----\n",
			"-[REDACTED_SECRET]\n\n\n", 1},
		{"combined, removed from both parents", "@@@ -1,1 -1,1 +1,0 @@@\n--password=" + value + "\n",
			"@@@ -1,1 -1,1 +1,0 @@@\n--password=[REDACTED_SECRET]\n", 1},
		{"combined, removed from second parent", "@@@ -1,1 -1,1 +1,1 @@@\n -password=" + value + "\n",
			"@@@ -1,1 -1,1 +1,1 @@@\n -password=[REDACTED_SECRET]\n", 1},
		{"combined, three parents", "@@@@ -1,1 -1,1 -1,1 +1,0 @@@@\n---sk-" + value + "\n",
			"@@@@ -1,1 -1,1 -1,1 +1,0 @@@@\n---[REDACTED_SECRET]\n", 1},
		// Blanking a second column here would expose the token.
		{"one column again after a combined section", "@@@ -1 -1 +1 @@@\ndiff --git a/x b/x\n@@ -1 +0,0 @@\n--sk-" + value + "\n",
			"@@@ -1 -1 +1 @@@\ndiff --git a/x b/x\n@@ -1 +0,0 @@\n--sk-" + value + "\n", 0},
		{"removed flag", "@@ -1 +0,0 @@\n---token " + value + "\n", "@@ -1 +0,0 @@\n---token [REDACTED_SECRET]\n", 1},
		{"unchanged markers", "--- a/file\n+++ b/file\n-old\n+new\n", "--- a/file\n+++ b/file\n-old\n+new\n", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got, n := RedactDiff(tc.patch); got != tc.want || n != tc.spans {
				t.Errorf("redacted patch = %q (%d spans), want %q (%d spans)", got, n, tc.want, tc.spans)
			}
		})
	}
}

func TestProviderTokens(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name, prefix, body string
		kind               Kind
		minimum            int
	}{
		{"openai", "sk-", "aB3_dE7-fG9_hJ2-kL4", OpenAIToken, 17},
		{"github", "ghp_", "aB3dE7fG9hJ2kL4mN6", GitHubToken, 16},
		{"github_pat", "github_pat_", "aB3_dE7_fG9_hJ2_kL4", GitHubToken, 16},
		{"gitlab", "glpat-", "aB3_dE7-fG9_hJ2-kL4", GitLabToken, 16},
		{"slack_bot", "xoxb-", "aB3-dE7-fG9-hJ2", SlackToken, 10},
		{"slack_app", "xoxa-", "aB3-dE7-fG9-hJ2", SlackToken, 10},
		{"slack_user", "xoxp-", "aB3-dE7-fG9-hJ2", SlackToken, 10},
		{"slack_refresh", "xoxr-", "aB3-dE7-fG9-hJ2", SlackToken, 10},
		{"slack_session", "xoxs-", "aB3-dE7-fG9-hJ2", SlackToken, 10},
		{"npm", "npm_", "aB3dE7fG9hJ2kL4mN6", NPMToken, 16},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			value := tt.prefix + tt.body
			checkScan(t, "("+value+")", []Finding{{Kind: tt.kind, Start: 1, End: 1 + len(value)}})
			minimum := tt.prefix + tt.body[:tt.minimum]
			checkScan(t, minimum, []Finding{{Kind: tt.kind, Start: 0, End: len(minimum)}})
			for _, excluded := range []string{
				tt.prefix + tt.body[:tt.minimum-1], strings.ToUpper(tt.prefix) + tt.body,
				"a" + value, "0" + value, tt.prefix + strings.Repeat("xX", tt.minimum),
				tt.prefix + strings.Repeat("*", tt.minimum),
			} {
				checkScan(t, excluded, nil)
			}
		})
	}
}

func checkScan(t *testing.T, input string, want []Finding) {
	t.Helper()
	if got := Scan(input); !reflect.DeepEqual(got, want) {
		t.Errorf("Scan fixture (%d bytes) = %v, want %v", len(input), got, want)
	}
}

func TestGenericCredentials(t *testing.T) {
	t.Parallel()
	value := "aB3dE7fG9hJ2" + "kL4mN6pQ8rS0"
	for _, key := range []string{"api_key", "apikey", "auth_token", "access_token", "refresh_token", "id_token", "token", "secret", "password", "passwd", "private_key", "authorization", "API-KEY"} {
		t.Run(key, func(t *testing.T) {
			t.Parallel()
			for _, syntax := range []struct{ before, after string }{
				{key + "=", ""}, {key + " \t: \t", ", tail"}, {"\"" + key + "\":\"", "\"}"}, {"'" + key + "' = '", "'"},
			} {
				checkScan(t, syntax.before+value+syntax.after, []Finding{{Kind: SecretAssignment, Start: len(syntax.before), End: len(syntax.before) + len(value)}})
			}
			if !ScanAssignment(key, value) {
				t.Error("ScanAssignment high-entropy fixture = false, want true")
			}
		})
	}
	for _, before := range []string{"Bearer ", "bEaReR\t", "Authorization: Bearer  \t"} {
		checkScan(t, before+value, []Finding{{Kind: BearerToken, Start: len(before), End: len(before) + len(value)}})
	}
	for _, scalar := range []string{value[:20], value + "._~+/-=="} {
		checkScan(t, "Bearer "+scalar+",", []Finding{{Kind: BearerToken, Start: 7, End: 7 + len(scalar)}})
	}
	for _, excluded := range []string{
		"my_api_key=" + value, "apitoken=" + value, "api_key_suffix=" + value, "api-key-more=" + value, "0token=" + value,
		"'token\"=" + value, "tokenx=" + value, "token=\"" + value,
		"Bearer " + value[:19], "Bearer\n" + value, "xBearer " + value, "Bearer =" + value, "Bearer " + value + "=tail",
		"Bearer " + strings.Repeat("a", 30), "token=" + strings.Repeat("a", 30),
	} {
		checkScan(t, excluded, nil)
	}
	for _, terminator := range []string{" ", "\t", "\r", "\n", "\v", "\f", ",", ";", "]", "}", "#"} {
		checkScan(t, "token="+value+terminator+"suffix", []Finding{{Kind: SecretAssignment, Start: 6, End: 6 + len(value)}})
	}
	quoted := value + "\\\"tail"
	checkScan(t, "token=\""+quoted+"\" ignored", []Finding{{Kind: SecretAssignment, Start: 7, End: 7 + len(quoted)}})
	for _, value := range []string{"[ReDaCtEd]", "[redacted_secret]", "[redacted_payment_card]", "<redacted>", "${LONG_EXAMPLE_TEMPLATE_NAME}", "{{LONG_EXAMPLE_TEMPLATE_NAME}}", "<LONG_EXAMPLE_TEMPLATE_NAME>", "YOUR_LONG_EXAMPLE_TEMPLATE_NAME", strings.Repeat("xX*", 10), "example", "placeholder", "changeme", "dummy", "sample", "test", "todo"} {
		if ScanAssignment("api_key", value) {
			t.Error("ScanAssignment whole placeholder = true, want false")
		}
		checkScan(t, "token=\""+value+"\"", nil)
		if ScanAssignment("TOKEN", " \t'"+value+"'\r\n") {
			t.Error("ScanAssignment trimmed placeholder = true, want false")
		}
	}
	for _, value := range []string{value + "example", "test" + value, "dev" + value, "sample" + value, "YOUR_name" + value, "${MixedCaseNameWithEntropy123}", "prefix<EXAMPLE>" + value} {
		if !ScanAssignment("token", value) {
			t.Error("ScanAssignment non-placeholder fixture = false, want true")
		}
		checkScan(t, "token=\""+value+"\"", []Finding{{Kind: SecretAssignment, Start: 7, End: 7 + len(value)}})
	}
	if ScanAssignment("prefix_token", value) || ScanAssignment("token", value[:19]) {
		t.Error("ScanAssignment excluded key/value = true, want false")
	}
}

// A command-line flag's dashes are not part of its name, and its value may
// follow after a space.
func TestFlagAssignments(t *testing.T) {
	t.Parallel()
	value := "aB3dE7fG9hJ2" + "kL4mN6pQ8rS0"
	for _, before := range []string{
		"--token=", "-token=", "--token: ", "--token ", "-token \t", "tool --api-key ", "tool --API_KEY=",
		"--token \"", "--token='", "$ curl --password ", "(--secret ", "\"--token=", "--token --token ",
	} {
		after := " push"
		if quote := before[len(before)-1]; quote == '"' || quote == '\'' {
			after = string(quote) + after
		}
		checkScan(t, before+value+after, []Finding{{Kind: SecretAssignment, Start: len(before), End: len(before) + len(value)}})
	}
	for _, excluded := range []string{
		"token " + value, "\"token\" " + value, "x--token=" + value, "x--token " + value, "--no-token=" + value,
		"--token-file " + value, "--token\n" + value, "--token " + value[:19], "--token", "--token ", "--token \"" + value,
		"--token ${LONG_EXAMPLE_TEMPLATE_NAME}", "--token <LONG_EXAMPLE_TEMPLATE_NAME>",
		"--token/" + value, "--token\"" + value + "\"",
		// The next word is another flag, so this one has no value.
		"mysql --password --default-character-set=utf8mb4", "-password -" + value,
	} {
		checkScan(t, excluded, nil)
	}
}

func TestEntropyThreshold(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name, body string
		want       bool
	}{
		{"below", "aaabbccddeefghijk", false},
		{"exactly", "aabbccdde fghijkl", true},
		{"above", "abcdefghijklmnop", true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			body := strings.Repeat(strings.ReplaceAll(tt.body, " ", ""), 2)
			if got := ScanAssignment("token", body); got != tt.want {
				t.Errorf("ScanAssignment entropy fixture = %t, want %t", got, tt.want)
			}
			findings := Scan("Bearer " + body)
			if (len(findings) != 0) != tt.want {
				t.Errorf("Scan Bearer entropy fixture = %v, want detected %t", findings, tt.want)
			}
		})
	}
}

func TestNestedAssignments(t *testing.T) {
	t.Parallel()
	body := "aB3dE7fG9hJ2" + "kL4mN6pQ8rS0"
	for _, tt := range []struct{ name, before, after string }{
		{"quoted outer unquoted inner", "token=\"" + strings.Repeat("x", 256) + " password=", " " + strings.Repeat("x", 256) + "\""},
		{"quoted outer quoted inner", "token=\"" + strings.Repeat("x", 256) + " password='", "' " + strings.Repeat("x", 256) + "\""},
		{"incomplete outer", "token=\"" + strings.Repeat("x", 256) + " password=", " "},
		{"nested unquoted run", strings.Repeat("token="+strings.Repeat("x", 256)+":", 64) + "password=", ""},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			checkScan(t, tt.before+body+tt.after, []Finding{{Kind: SecretAssignment, Start: len(tt.before), End: len(tt.before) + len(body)}})
		})
	}
}

func TestRedactExposedBoundaries(t *testing.T) {
	t.Parallel()
	body := "aB3dE7fG9hJ2" + "kL4mN6pQ8rS0"
	begin, end := envelopeMarkers("PRIVATE KEY")
	envelope := begin + "\nplaceholder\n" + end
	for _, tt := range []struct{ suffix, want string }{
		{"sk-" + body, "[REDACTED_SECRET]\n\n[REDACTED_SECRET]"},
		{"Bearer " + body, "[REDACTED_SECRET]\n\nBearer [REDACTED_SECRET]"},
	} {
		input := envelope + tt.suffix
		checkScan(t, input, []Finding{{Kind: PrivateKey, Start: 0, End: len(envelope)}})
		if got := Redact(input, Scan(input)); got != tt.want {
			t.Error("Redact did not remove newly exposed provider/Bearer boundary")
		}
		checkScan(t, Redact(input, Scan(input)), nil)
	}
	card := "45320198" + "7654321" + "5"
	provider := "sk-" + strings.Repeat("0", 17)
	input := provider + " " + card
	checkScan(t, input, []Finding{{Kind: OpenAIToken, Start: 0, End: len(provider)}})
	if got := Redact(input, Scan(input)); got != "[REDACTED_SECRET] [REDACTED_PAYMENT_CARD]" {
		t.Error("Redact did not remove card exposed from an overlength digit run")
	}
}

func TestScanHasNoPrefixCutoff(t *testing.T) {
	t.Parallel()
	prefix := strings.Repeat("ordinary source\n", 1<<17)
	value := "npm_" + "aB3dE7fG9hJ2" + "kL4mN6pQ8rS0"
	checkScan(t, prefix+value, []Finding{{Kind: NPMToken, Start: len(prefix), End: len(prefix) + len(value)}})
}

// TestLaterStartInsideEarlierCandidate pins that a Bearer label, provider
// prefix or BEGIN marker is still examined when it lies inside the text an
// earlier one measured, whether that earlier candidate was reported or not.
func TestLaterStartInsideEarlierCandidate(t *testing.T) {
	t.Parallel()
	first := "aB3dE7fG9hJ2" + "kL4mN6pQ8rS0"
	second := "zY9xW8vU7tS6" + "rQ5pO4nM3lK2"
	body := "aB3dE7fG9hJ2" + "kL4mN6"
	card := "45320198" + "7654321" + "5"
	begin, end := envelopeMarkers("PRIVATE KEY")
	type row struct {
		name, input string
		want        []Finding
	}
	rows := []row{
		{"bearer label is the candidate", "Bearer Bearer " + second, []Finding{{Kind: BearerToken, Start: 14, End: 38}}},
		{"bearer label any case then tab", "bearer BEARER\t" + second, []Finding{{Kind: BearerToken, Start: 14, End: 38}}},
		{"bearer label after dot", "Bearer x.Bearer " + second, []Finding{{Kind: BearerToken, Start: 16, End: 40}}},
		{"bearer label after slash", "Bearer x/Bearer " + second, []Finding{{Kind: BearerToken, Start: 16, End: 40}}},
		{"bearer label after tilde", "Bearer x~Bearer " + second, []Finding{{Kind: BearerToken, Start: 16, End: 40}}},
		{"bearer label after plus", "Bearer x+Bearer " + second, []Finding{{Kind: BearerToken, Start: 16, End: 40}}},
		{"bearer label ends a reported token", "Bearer " + first + "/Bearer " + second, []Finding{{Kind: BearerToken, Start: 7, End: 38}, {Kind: BearerToken, Start: 39, End: 63}}},
		{"bearer label ends a low-entropy candidate", "Bearer " + strings.Repeat("a", 20) + ".Bearer " + second, []Finding{{Kind: BearerToken, Start: 35, End: 59}}},
		{"bearer word after a letter is no label", "Bearer xBearer " + second, nil},
		{"bearer word after an underscore is no label", "Bearer x_Bearer " + second, nil},
		{"bearer word after a dash is no label", "Bearer x-Bearer " + second, nil},
		{"github prefix twice", "ghp_ghp_" + body, []Finding{{Kind: GitHubToken, Start: 4, End: 26}}},
		{"npm prefix twice", "npm_npm_" + body, []Finding{{Kind: NPMToken, Start: 4, End: 26}}},
		{"github prefix after a refused start", "aghp_ghp_" + body, []Finding{{Kind: GitHubToken, Start: 5, End: 27}}},
		{"openai prefix twice is one token", "sk-sk-" + body, []Finding{{Kind: OpenAIToken, Start: 0, End: 24}}},
		{"slack prefix twice is one token", "xoxb-xoxb-" + body, []Finding{{Kind: SlackToken, Start: 0, End: 28}}},
		{"bearer label before a card", "Bearer Bearer aB3dE7fG." + card, []Finding{{Kind: BearerToken, Start: 14, End: 39}}},
		{"github prefix before a card", "ghp_ghp_" + card, []Finding{{Kind: GitHubToken, Start: 4, End: 24}}},
	}
	// A second envelope can share one to five dashes with the first: its BEGIN
	// marker with the tail of the first END marker, or with that marker's head.
	// Either way the two spans overlap and resolve into one.
	for shared := 1; shared <= 5; shared++ {
		tail := begin + "k" + end + begin[shared:] + "\n" + second + "\n" + end
		head := begin + begin + end[shared:] + "\n" + second + "\n" + end
		rows = append(rows,
			row{fmt.Sprintf("next begin shares %d dashes with the end marker's tail", shared), tail, []Finding{{Kind: PrivateKey, Start: 0, End: len(tail)}}},
			row{fmt.Sprintf("second begin shares %d dashes with the end marker's head", shared), head, []Finding{{Kind: PrivateKey, Start: 0, End: len(head)}}},
		)
	}
	for _, tt := range rows {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			checkScan(t, tt.input, tt.want)
			if tt.want == nil {
				return
			}
			redacted := Redact(tt.input, Scan(tt.input))
			for _, value := range []string{second, body, card} {
				if strings.Contains(tt.input, value) && strings.Contains(redacted, value) {
					t.Error("Redact left the value that follows the later start")
				}
			}
			checkScan(t, redacted, nil)
		})
	}
}

// acceptedStarts lists every offset where the Bearer, provider and private-key
// rules accept a start. Only that boundary rule is restated here; what follows
// a start is judged by Scan itself.
func acceptedStarts(text string) []int {
	var starts []int
	for i := 0; i+6 <= len(text); i++ {
		if strings.EqualFold(text[i:i+6], "Bearer") && (i == 0 || !alphabet(text[i-1], "_-")) {
			starts = append(starts, i)
		}
	}
	each := func(marker string, accept func(at int) bool) {
		for next := 0; ; next++ {
			i := strings.Index(text[next:], marker)
			if i < 0 {
				return
			}
			if next += i; accept(next) {
				starts = append(starts, next)
			}
		}
	}
	for _, rule := range providerRules {
		each(rule.prefix, func(at int) bool { return at == 0 || !alphabet(text[at-1], rule.extra) })
	}
	for _, label := range privateKeyLabels {
		begin, _ := envelopeMarkers(label)
		each(begin, func(int) bool { return true })
	}
	return starts
}

// uncoveredFromStart reports whether scanning from some accepted start finds a
// span that the scan of the whole text leaves uncovered, and how many spans it
// compared. Text before a start can add findings but never excuses one, so a
// sound scanner always covers them. It compares coverage only: kinds, spans
// that are too wide, and a rule missing from both scans are for other tests.
func uncoveredFromStart(text string) (uncovered bool, compared int) {
	full := Scan(text)
	for _, at := range acceptedStarts(text) {
		for _, alone := range Scan(text[at:]) {
			compared++
			if !slices.ContainsFunc(full, func(f Finding) bool { return f.Start <= at+alone.Start && at+alone.End <= f.End }) {
				uncovered = true
			}
		}
	}
	return uncovered, compared
}

// TestScanCoversEveryAcceptedStart checks every string built from a few atoms
// up to a fixed length, so it also reaches shapes no table row lists.
func TestScanCoversEveryAcceptedStart(t *testing.T) {
	t.Parallel()
	token := "aB3dE7fG9hJ2" + "kL4mN6pQ8rS0"
	body := "aB3dE7fG9hJ2" + "kL4mN6"
	begin, end := envelopeMarkers("PRIVATE KEY")
	type atom struct{ name, text string }
	provider := []atom{{"underscore", "_"}, {"x", "x"}, {"body", body}}
	for _, rule := range providerRules {
		provider = append(provider, atom{rule.prefix, rule.prefix})
	}
	for _, set := range []struct {
		name  string
		depth int
		atoms []atom
	}{
		{"bearer", 7, []atom{{"Bearer", "Bearer"}, {"space", " "}, {"dot", "."}, {"x", "x"}, {"token", token}}},
		{"bearer separators", 5, []atom{{"Bearer", "Bearer"}, {"space", " "}, {"tab", "\t"}, {"slash", "/"}, {"equals", "="}, {"dash", "-"}, {"underscore", "_"}, {"token", token}}},
		{"provider", 3, provider},
		{"provider fragments", 4, []atom{{"ghp_", "ghp_"}, {"npm_", "npm_"}, {"gh", "gh"}, {"p_", "p_"}, {"x", "x"}, {"underscore", "_"}, {"body", body}}},
		{"private key", 4, []atom{{"begin", begin}, {"end", end}, {"begin-tail", begin[5:]}, {"end-tail", end[5:]}, {"begin-less-one", begin[1:]}, {"end-less-one", end[1:]}, {"k", "k"}, {"newline", "\n"}}},
	} {
		t.Run(set.name, func(t *testing.T) {
			t.Parallel()
			total := 0
			var names []string
			var walk func(text string)
			walk = func(text string) {
				if text != "" {
					uncovered, compared := uncoveredFromStart(text)
					total += compared
					if uncovered {
						t.Fatalf("scan from an accepted start found a span the full scan missed; atoms: %s", strings.Join(names, " "))
					}
				}
				if len(names) == set.depth {
					return
				}
				for _, next := range set.atoms {
					names = append(names, next.name)
					walk(text + next.text)
					names = names[:len(names)-1]
				}
			}
			walk("")
			if total == 0 {
				t.Fatal("no span was compared, so the check proved nothing")
			}
		})
	}
}

// TestScanLongChainsOfStarts pins the findings on long chains of starts and
// guards linear time. A cursor that measures a candidate again for every start
// inside it cannot finish these rows in the time allowed; the allowance is far
// above what a single pass needs, so a slow runner does not trip it.
func TestScanLongChainsOfStarts(t *testing.T) {
	t.Parallel()
	token := "aB3dE7fG9hJ2" + "kL4mN6pQ8rS0"
	body := "aB3dE7fG9hJ2" + "kL4mN6"
	begin, end := envelopeMarkers("PRIVATE KEY")
	const whole = -1 // one finding spanning the whole input
	for _, tt := range []struct {
		name, unit, tail string
		size             int
		want             func(units int) int
	}{
		{"bearer labels only", "Bearer ", "", 4 << 20, func(int) int { return 0 }},
		{"bearer label inside each candidate", "Bearer x.Bearer ", "", 4 << 20, func(int) int { return 0 }},
		{"bearer tokens", "Bearer " + token + " ", "", 4 << 20, func(units int) int { return units }},
		{"flags without a value", "--token ", "", 4 << 20, func(int) int { return 0 }},
		{"flags opening a quote", "--token \"", "", 4 << 20, func(int) int { return 0 }},
		{"dashes in one run", "-", "token=" + token, 4 << 20, func(int) int { return 1 }},
		{"flags inside one value", "--token=", "", 4 << 20, func(int) int { return 0 }},
		{"openai prefixes in one run", "sk-", "", 4 << 20, func(int) int { return whole }},
		{"github prefixes too short", "ghp_", "", 4 << 20, func(int) int { return 0 }},
		{"github prefix twice per token", "ghp_ghp_" + body + " ", "", 4 << 20, func(units int) int { return units }},
		{"envelopes sharing dashes", begin + end[5:], "", 4 << 20, func(int) int { return whole }},
		{"begin markers before one end", begin, end, 16 << 20, func(int) int { return whole }},
	} {
		// Rows run one at a time so they do not compete with each other for the
		// allowance.
		t.Run(tt.name, func(t *testing.T) {
			units := tt.size / len(tt.unit)
			input := strings.Repeat(tt.unit, units) + tt.tail
			done := make(chan []Finding, 1)
			go func() { done <- Scan(input) }()
			select {
			case got := <-done:
				if want := tt.want(units); want == whole {
					if len(got) != 1 || got[0].Start != 0 || got[0].End != len(input) {
						t.Errorf("Scan chain (%d bytes) = %d findings, want one spanning the input", len(input), len(got))
					}
				} else if len(got) != want {
					t.Errorf("Scan chain (%d bytes) = %d findings, want %d", len(input), len(got), want)
				}
			case <-time.After(2 * time.Minute):
				// The scan cannot be cancelled; it ends with the test binary.
				t.Fatalf("Scan chain (%d bytes) still running after 2m: a cursor measures its candidate once per start", len(input))
			}
		})
	}
}

func TestPrivateKeysAndRedaction(t *testing.T) {
	t.Parallel()
	for _, label := range []string{"PRIVATE KEY", "ENCRYPTED PRIVATE KEY", "RSA PRIVATE KEY", "EC PRIVATE KEY", "DSA PRIVATE KEY", "OPENSSH PRIVATE KEY"} {
		t.Run(label, func(t *testing.T) {
			t.Parallel()
			for _, newline := range []string{"\n", "\r\n"} {
				begin, end := envelopeMarkers(label)
				value := begin + newline + "placeholder" + newline + end
				input := "before\n" + value + "\nafter"
				want := []Finding{{Kind: PrivateKey, Start: 7, End: 7 + len(value)}}
				checkScan(t, input, want)
				if got := Redact(input, Scan(input)); got != "before\n[REDACTED_SECRET]"+newline+newline+"\nafter" {
					t.Error("Redact private envelope did not preserve surrounding text and line breaks")
				}
				checkScan(t, begin+newline+"placeholder", nil)
				checkScan(t, "placeholder"+newline+end, nil)
				_, otherEnd := envelopeMarkers("OTHER PRIVATE KEY")
				checkScan(t, begin+newline+"placeholder"+newline+otherEnd, nil)
			}
		})
	}
	if got := Redact("unchanged", nil); got != "unchanged" {
		t.Error("Redact with no findings changed text")
	}
}

func envelopeMarkers(label string) (string, string) {
	return strings.Join([]string{"-----", "BEGIN ", label, "-----"}, ""), strings.Join([]string{"-----", "END ", label, "-----"}, "")
}

func TestPaymentCards(t *testing.T) {
	t.Parallel()
	base := "453201987" + "654321098"
	for i, check := range "7905963" {
		value := base[:12+i] + string(check)
		checkScan(t, "("+value+")", []Finding{{Kind: PaymentCard, Start: 1, End: 1 + len(value)}})
		formatted := strings.Join(strings.Split(value, ""), " --  ")
		checkScan(t, " -- "+formatted+" -- ", []Finding{{Kind: PaymentCard, Start: 4, End: 4 + len(formatted)}})
		checkScan(t, value[:len(value)-1]+string('0'+(check-'0'+1)%10), nil)
	}
	for _, value := range []string{base[:12], base + "34", base + " -- 34", strings.Repeat("1", 16), strings.Repeat("0", 16), "0" + base + "3", base + "3" + "0", strings.Repeat("1 - ", 10000) + "1"} {
		checkScan(t, value, nil)
	}
	for _, parts := range [][2]string{{"41111111", "11111111"}, {"42424242", "42424242"}, {"55555555", "55554444"}, {"37828224", "6310005"}, {"60111111", "11111117"}, {"3056930", "9025904"}, {"35660020", "20360505"}} {
		checkScan(t, parts[0]+parts[1], nil)
		checkScan(t, parts[0]+" - "+parts[1], nil)
	}
	card := base[:15] + "5"
	input := "token=" + card
	findings := Scan(input)
	checkScan(t, input, []Finding{{Kind: PaymentCard, Start: 6, End: 6 + len(card)}})
	redacted := Redact(input, findings)
	if redacted != "token=[REDACTED_PAYMENT_CARD]" {
		t.Error("Redact card assignment used wrong marker or coverage")
	}
	checkScan(t, redacted, nil)
	if Redact(redacted, Scan(redacted)) != redacted {
		t.Error("Redact card assignment is not idempotent")
	}
}

func TestRedactDoesNotCreateAssignment(t *testing.T) {
	t.Parallel()
	card := strings.Repeat("0", 5) + "12" + "0" + "7" + strings.Repeat("0", 9)
	value := strings.Repeat("0", 6) + "\\" + card + "A" + strings.Repeat("0", 3) + "1"
	input := "token=\"" + value + "\""
	findings := Scan(input)
	if len(findings) != 1 || findings[0].Kind != PaymentCard {
		t.Fatalf("Scan low-entropy scalar = %v, want one card finding", findings)
	}
	checkScan(t, Redact(input, findings), nil)
}

func TestOverlapResolution(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name        string
		input, want []Finding
	}{
		{"narrow priority full union", []Finding{{Kind: SecretAssignment, Start: 0, End: 20}, {Kind: OpenAIToken, Start: 3, End: 15}}, []Finding{{Kind: OpenAIToken, Start: 0, End: 20}}},
		{"transitive", []Finding{{Kind: SecretAssignment, Start: 0, End: 3}, {Kind: PrivateKey, Start: 2, End: 6}, {Kind: PaymentCard, Start: 5, End: 12}}, []Finding{{Kind: PrivateKey, Start: 0, End: 12}}},
		{"adjacent source order", []Finding{{Kind: PaymentCard, Start: 8, End: 12}, {Kind: OpenAIToken, Start: 0, End: 8}}, []Finding{{Kind: OpenAIToken, Start: 0, End: 8}, {Kind: PaymentCard, Start: 8, End: 12}}},
		{"provider tie", []Finding{{Kind: OpenAIToken, Start: 0, End: 20}, {Kind: GitHubToken, Start: 3, End: 15}, {Kind: GitLabToken, Start: 2, End: 18}}, []Finding{{Kind: GitHubToken, Start: 0, End: 20}}},
		{"bearer over card", []Finding{{Kind: PaymentCard, Start: 0, End: 20}, {Kind: BearerToken, Start: 3, End: 15}}, []Finding{{Kind: BearerToken, Start: 0, End: 20}}},
		{"card over assignment", []Finding{{Kind: SecretAssignment, Start: 0, End: 20}, {Kind: PaymentCard, Start: 3, End: 15}}, []Finding{{Kind: PaymentCard, Start: 0, End: 20}}},
		{"same kind ties", []Finding{{Kind: OpenAIToken, Start: 3, End: 15}, {Kind: OpenAIToken, Start: 0, End: 20}, {Kind: OpenAIToken, Start: 0, End: 15}}, []Finding{{Kind: OpenAIToken, Start: 0, End: 20}}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if got := resolve(tt.input); !reflect.DeepEqual(got, tt.want) {
				t.Errorf("resolve spans = %v, want %v", got, tt.want)
			}
		})
	}
	body := "aB3dE7fG9hJ2" + "kL4mN6pQ8rS0"
	provider := "sk-" + body
	for _, newline := range []string{"\n", "\r\n", "\r"} {
		value := "prefix /" + provider + newline + "tail"
		input := "token=\"" + value + "\""
		want := []Finding{{Kind: OpenAIToken, Start: 7, End: 7 + len(value)}}
		checkScan(t, input, want)
		redacted := Redact(input, Scan(input))
		if redacted != "token=\"[REDACTED_SECRET]"+newline+"\"" {
			t.Error("Redact overlapping assignment narrowed union or changed line breaks")
		}
		checkScan(t, redacted, nil)
	}
	input := "Bearer " + provider + " / npm_" + body
	checkScan(t, input, []Finding{{Kind: OpenAIToken, Start: 7, End: 7 + len(provider)}, {Kind: NPMToken, Start: 10 + len(provider), End: len(input)}})
	card := "45320198" + "7654321" + "5"
	value := "aB3dE7fG9hJ2!" + card + "\r\ntail"
	input = "token='" + value + "'"
	checkScan(t, input, []Finding{{Kind: PaymentCard, Start: 7, End: 7 + len(value)}})
	if got := Redact(input, Scan(input)); got != "token='[REDACTED_PAYMENT_CARD]\r\n'" {
		t.Error("Redact canonical card union changed marker or line breaks")
	}
}

func FuzzScan(f *testing.F) {
	seedBegin, seedEnd := envelopeMarkers("PRIVATE KEY")
	for _, seed := range []string{
		"", "\r\n\n\r", "[REDACTED_PAYMENT_CARD]", "${EXAMPLE_TOKEN}", "\"'\\,;]}#", "token=", "Bearer ", "sk-", " -- 123 -- ",
		"Bearer aB3dE7fG9hJ2" + "kL4mN6pQ8rS0", "x.Bearer aB3dE7fG9hJ2" + "kL4mN6pQ8rS0", "ghp_ghp_aB3dE7fG9hJ2" + "kL4mN6",
		seedEnd + seedBegin[5:] + "\nk", seedBegin + seedEnd[5:] + "\nk",
	} {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, suffix string) {
		body := "aB3dE7fG9hJ2" + "kL4mN6pQ8rS0"
		begin, end := envelopeMarkers("PRIVATE KEY")
		for _, input := range []string{suffix, "token=\"" + suffix + "\"", "Bearer " + suffix, "token=\"prefix /sk-" + body + suffix + "\"", begin + "\r\n" + suffix + "\n" + end} {
			findings := Scan(input)
			if !reflect.DeepEqual(findings, Scan(input)) {
				t.Fatal("Scan is nondeterministic")
			}
			lastEnd := 0
			for _, finding := range findings {
				if finding.Start < lastEnd || finding.Start >= finding.End || finding.End > len(input) {
					t.Fatalf("Scan returned invalid span: %v", finding)
				}
				lastEnd = finding.End
			}
			redacted := Redact(input, findings)
			if lineBreaks(input) != lineBreaks(redacted) {
				t.Fatal("Redact changed CR/LF sequence")
			}
			remaining := Scan(redacted)
			if len(remaining) != 0 {
				t.Fatalf("Scan after complete redaction = %v, want no findings", remaining)
			}
			if Redact(redacted, remaining) != redacted {
				t.Fatal("Redact is not idempotent")
			}
			// The check rescans from every start, so it is kept to short inputs.
			if len(input) > 4<<10 {
				continue
			}
			if uncovered, _ := uncoveredFromStart(input); uncovered {
				t.Fatal("Scan from an accepted start found a span the full scan missed")
			}
		}
	})
}

func lineBreaks(value string) string {
	var out strings.Builder
	for i := range len(value) {
		if value[i] == '\r' || value[i] == '\n' {
			out.WriteByte(value[i])
		}
	}
	return out.String()
}

func BenchmarkScan(b *testing.B) {
	body := "aB3dE7fG9hJ2" + "kL4mN6pQ8rS0"
	begin, end := envelopeMarkers("PRIVATE KEY")
	for _, sample := range []struct{ name, text string }{
		{"clean_source", "func add(a, b int) int { return a + b }\n"},
		{"many_candidates", "token=\"" + body + "\"\nBearer " + body + "\nsk-" + body + "\n"},
		{"incomplete_envelopes", begin + "\nplaceholder\n"},
		{"digit_separator_run", "1234567890 --  -- "},
		{"nested_unquoted_keys", "token=" + strings.Repeat("x", 256) + ":"},
		{"dense_nested_keys", "token=api_key:password="},
		{"bearer_label_in_candidate", "Bearer x.Bearer "},
		{"provider_prefix_chain", "ghp_ghp_"},
		{"provider_prefix_in_run", "sk-"},
		{"envelopes_sharing_dashes", begin + end[5:]},
	} {
		for _, size := range []int{64 << 10, 1 << 20, 8 << 20} {
			b.Run(fmt.Sprintf("%s/%dKiB", sample.name, size>>10), func(b *testing.B) {
				input := strings.Repeat(sample.text, size/len(sample.text)+1)[:size]
				b.SetBytes(int64(len(input)))
				b.ReportAllocs()
				for b.Loop() {
					Scan(input)
				}
			})
		}
	}
}

func BenchmarkRedact(b *testing.B) {
	card := strings.Repeat("0", 5) + "12" + "0" + "7" + strings.Repeat("0", 9)
	promotion := "token=\"" + strings.Repeat("0", 6) + "\\" + card + "A" + strings.Repeat("0", 3) + "1\"\n"
	for _, sample := range []struct{ name, text string }{
		{"clean_source", "func add(a, b int) int { return a + b }\n"},
		{"card_assignment_promotion", promotion},
	} {
		for _, size := range []int{64 << 10, 1 << 20, 8 << 20} {
			b.Run(fmt.Sprintf("%s/%dKiB", sample.name, size>>10), func(b *testing.B) {
				input := strings.Repeat(sample.text, size/len(sample.text)+1)[:size]
				findings := Scan(input)
				b.SetBytes(int64(len(input)))
				b.ReportAllocs()
				for b.Loop() {
					Redact(input, findings)
				}
			})
		}
	}
}
