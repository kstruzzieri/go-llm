package sqlitedsn

import (
	"cmp"
	"context"
	"database/sql"
	"fmt"
	"strings"
	"testing"
)

// moderncBusyTimeout opens an in-memory database whose DSN carries query and
// returns the busy_timeout a replacement connection reports: modernc and
// SQLite are the oracle for what an accepted form does. The first connection
// is forced and, with no idle connections kept, closed on release, so a
// setting that reached only the first connection is not seen.
func moderncBusyTimeout(t *testing.T, query string) int {
	t.Helper()
	ctx := context.Background()
	db, err := sql.Open("sqlite", "file::memory:?"+query)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	db.SetMaxIdleConns(0)
	if err := db.PingContext(ctx); err != nil {
		t.Fatalf("modernc with query %q: first connection: %v", query, err)
	}
	var ms int
	if err := db.QueryRowContext(ctx, "PRAGMA busy_timeout").Scan(&ms); err != nil {
		t.Fatalf("modernc with query %q: replacement connection: %v", query, err)
	}
	return ms
}

// TestBusyTimeoutRule is A3 at unit level (#891, spec §7): go-llm accepts a
// busy_timeout read and setters in its own exact grammar, refuses every other
// _pragma value that SQLite would read as naming busy_timeout or that modernc
// would run first, and refuses two setters. Rows are raw queries fed through
// readQuery, so %0B is a real vertical tab and '+' is a space.
func TestBusyTimeoutRule(t *testing.T) {
	t.Setenv("GODEBUG", "urlmaxqueryparams=0")
	const ragTail = "&_txlock=immediate"
	const ragDefault = "&_pragma=busy_timeout%285000%29"

	accepted := []struct {
		name, query string
		setters     int
		timeout     int // PRAGMA busy_timeout under RAG's options, read through modernc
	}{
		{"setter in parentheses", "_pragma=busy_timeout(250)", 1, 250},
		{"setter with = and spaces", "_pragma=busy_timeout%20=%20250", 1, 250},
		{"'+' decodes to a space", "_pragma=busy_timeout+=+17", 1, 17},
		{"upper case with a plus sign", "_pragma=BUSY_TIMEOUT(%2B1)", 1, 1},
		{"negative value", "_pragma=busy_timeout(-1)", 1, 0},
		{"mixed case with =", "_pragma=Busy_Timeout=9", 1, 9},
		{"each whitespace between every token", "_pragma=%20%09%0A%0C%0Dbusy_timeout%20%09%0A%0C%0D(%20%09%0A%0C%0D250%20%09%0A%0C%0D)", 1, 250},
		{"whitespace around =", "_pragma=%0D%0Cbusy_timeout%09=%0A-3", 1, 0},
		{"recognized is not a promise about the duration", "_pragma=busy_timeout=2147483648", 1, 0},
		{"read leaves the default", "_pragma=busy_timeout", 0, 5000},
		{"read with whitespace", "_pragma=%09BUSY_TIMEOUT%20%0D%0A%0C", 0, 5000},
		{"reads beside one setter", "_pragma=busy_timeout&_pragma=busy_timeout(7)&_pragma=busy_timeout", 1, 7},
		{"setter after an unrelated pragma", "_pragma=application_id=7&_pragma=busy_timeout(250)", 1, 250},
		{"unrelated vertical tab", "_pragma=user_version%20%0B", 0, 5000},
		{"unrelated pragma", "_pragma=application_id=7", 0, 5000},
		{"lookalike neither mentioned nor first", "_pragma=user_version%3B%20pragma%20BUSY_T%C4%B0MEOUT=1", 0, 5000},
		{"busy_timeout outside a _pragma field", "note=busy_timeout(1)", 0, 5000},
	}
	for _, tc := range accepted {
		t.Run("accepted/"+tc.name, func(t *testing.T) {
			fields, err := readQuery(tc.query)
			if err != nil {
				t.Fatalf("readQuery(%q): %v", tc.query, err)
			}
			setters, err := classifyBusyPragmas(fields)
			if err != nil || setters != tc.setters {
				t.Fatalf("classifyBusyPragmas(%q) = %d, %v; want %d, nil", tc.query, setters, err, tc.setters)
			}
			// RAG's default is added only when no setter exists.
			want := tc.query + ragTail
			if tc.setters == 0 {
				want = tc.query + ragDefault + ragTail
			}
			_, final, err := buildQuery(tc.query, ragOptions)
			if err != nil || final != want {
				t.Fatalf("query %q under RAG's options = %q, %v; want %q", tc.query, final, err, want)
			}
			if got := moderncBusyTimeout(t, final); got != tc.timeout {
				t.Errorf("modernc reports busy_timeout %d for %q, want %d", got, final, tc.timeout)
			}
			if _, final, err := buildQuery(tc.query, Options{}); err != nil || final != tc.query {
				t.Errorf("query %q with no options = %q, %v; want it unchanged", tc.query, final, err)
			}
		})
	}

	// Each row's reason names its bad field: the whole query unless bad says.
	notAccepted := []struct{ name, query, bad string }{
		{"main schema", "_pragma=main.busy_timeout(250)", ""},
		{"temp schema", "_pragma=temp.busy_timeout(250)", ""},
		{"quoted name", "_pragma=%22busy_timeout%22(250)", ""},
		{"comment between tokens", "_pragma=busy_timeout%20/*%20c%20*/%20=%20250", ""},
		{"trailing SQL", "_pragma=busy_timeout=1%3B%20select%201", ""},
		{"setter in a second statement", "_pragma=user_version%3B%20pragma%20busy_timeout=1", ""},
		{"vertical tab inside a whitespace run", "_pragma=busy_timeout%20%0B=17", ""},
		{"vertical tab first", "_pragma=busy_timeout%0B=17", ""},
		{"leading vertical tab", "_pragma=%0Bbusy_timeout(250)", ""},
		{"leading no-break space", "_pragma=%C2%A0busy_timeout(250)", ""},
		{"leading next line", "_pragma=%C2%85busy_timeout(250)", ""},
		{"dotted capital I lookalike modernc runs first", "_pragma=BUSY_T%C4%B0MEOUT%3B%20PRAGMA%20application_id%3D7", ""},
		{"lookalike behind a no-break space", "_pragma=%C2%A0BUSY_T%C4%B0MEOUT", ""},
		{"longer identifier", "_pragma=busy_timeout_ms=1", ""},
		{"prefix of a longer name", "_pragma=busy_timeoutx(1)", ""},
		{"comment-only mention", "_pragma=/*%20busy_timeout%20*/%20user_version", ""},
		{"line comment", "_pragma=user_version%20--%20.busy_timeout(250)", ""},
		{"empty argument", "_pragma=busy_timeout()", ""},
		{"missing value", "_pragma=busy_timeout=", ""},
		{"unclosed parenthesis", "_pragma=busy_timeout(250", ""},
		{"extra parenthesis", "_pragma=busy_timeout(250))", ""},
		{"space inside the number", "_pragma=busy_timeout=-%201", ""},
		{"two signs", "_pragma=busy_timeout=%2B-1", ""},
		{"hexadecimal", "_pragma=busy_timeout=0x10", ""},
		{"whitespace after a setter", "_pragma=busy_timeout(250)%20", ""},
		{"schema setter after an unrelated pragma", "_pragma=application_id=7&_pragma=main.busy_timeout(250)", "_pragma=main.busy_timeout(250)"},
		{"lookalike after a setter", "_pragma=busy_timeout(250)&_pragma=BUSY_T%C4%B0MEOUT%3B%20PRAGMA%20application_id%3D7", "_pragma=BUSY_T%C4%B0MEOUT%3B%20PRAGMA%20application_id%3D7"},
	}
	for _, tc := range notAccepted {
		reason := fmt.Sprintf("query field %q is not an accepted busy_timeout form", cmp.Or(tc.bad, tc.query))
		t.Run("refused/"+tc.name, func(t *testing.T) { checkBusyRefused(t, tc.query, reason) })
	}
	for _, tc := range []struct{ name, query string }{
		{"two setters", "_pragma=busy_timeout(10)&_pragma=busy_timeout(20)"},
		{"two setters with one value", "_pragma=busy_timeout(10)&_pragma=busy_timeout=10"},
		{"two setters, one key escaped", "_pragm%61=busy_timeout(1)&_pragma=busy_timeout(2)"},
		{"two setters beside a read and another field", "_pragma=busy_timeout&_pragma=busy_timeout(1)&a=1&_pragma=busy_timeout(2)"},
	} {
		t.Run("refused/"+tc.name, func(t *testing.T) { checkBusyRefused(t, tc.query, "more than one _pragma sets busy_timeout") })
	}
}

// checkBusyRefused asserts the busy_timeout rule refuses query with reason,
// names the accepted forms, leaves the working directory empty, and that the
// refusal stands in the resolver's chain under ReadWrite whether or not
// go-llm adds a default.
func checkBusyRefused(t *testing.T, query, reason string) {
	t.Helper()
	inEmptyWorkDir(t)
	fields, err := readQuery(query)
	if err != nil {
		t.Fatalf("readQuery(%q): %v", query, err)
	}
	setters, err := classifyBusyPragmas(fields)
	if err == nil {
		t.Fatalf("classifyBusyPragmas(%q) = %d, nil; want refused", query, setters)
	}
	msg := err.Error()
	if !strings.Contains(msg, reason) {
		t.Errorf("classifyBusyPragmas(%q): %v; want reason %q", query, err, reason)
	}
	for _, form := range []string{"a read", "busy_timeout = N", "busy_timeout(N)", "space, tab, LF, FF or CR"} {
		if !strings.Contains(msg, form) {
			t.Errorf("classifyBusyPragmas(%q): %v; the reason must name the accepted forms (%q)", query, err, form)
		}
	}
	// The chain's error carries the rule's whole message: its reason and the
	// accepted forms, with room for context a caller wraps around it.
	for _, opts := range []Options{ragOptions, {}} {
		if _, final, chainErr := buildQuery(query, opts); chainErr == nil || !strings.Contains(chainErr.Error(), msg) || Reason(chainErr) == "" {
			t.Errorf("query %q with %+v = %q, %v; want the rule's refusal %q, with a Reason", query, opts, final, chainErr, msg)
		}
	}
}
