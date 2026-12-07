package sqlitedsn

import (
	"context"
	"database/sql"
	"errors"
	"net/url"
	"os"
	"slices"
	"strings"
	"testing"
	"time"
)

// ragOptions are the options rag.NewSQLiteStore opens with: a 5s default
// busy_timeout and BEGIN IMMEDIATE transactions.
var ragOptions = Options{Form: Lexical, Policy: ReadWrite, Busy: 5 * time.Second, TxLock: "immediate"}

// snapshotOptions are the read-only snapshot opener's options.
var snapshotOptions = Options{Form: Preserving, Policy: Snapshot}

// buildQuery runs the query steps in the resolver's order (#891, spec §5.2
// steps 4 and 7): read and validate every field, apply the input rules (which
// count the caller's busy_timeout setters), apply the policy's edits, render,
// then check the final query.
func buildQuery(rawQuery string, opts Options) ([]queryField, string, error) {
	fields, err := readQuery(rawQuery)
	if err != nil {
		return nil, "", err
	}
	setters, err := applyInputRules(fields, opts.Policy)
	if err != nil {
		return nil, "", err
	}
	if fields, err = applyPolicy(fields, opts, setters); err != nil {
		return nil, "", err
	}
	final := renderQuery(fields)
	if err := finalCheck(final); err != nil {
		return nil, "", err
	}
	return fields, final, nil
}

// inEmptyWorkDir moves the test into a new, empty working directory, returns
// it, and fails the test if anything is there when it ends: a refusal must
// leave the filesystem unchanged (#891, spec §12, Refusals). The check runs
// before the directory change is undone and before the directory is removed.
func inEmptyWorkDir(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	t.Chdir(dir)
	t.Cleanup(func() {
		entries, err := os.ReadDir(dir)
		if err != nil {
			t.Errorf("read the working directory: %v", err)
			return
		}
		for _, e := range entries {
			t.Errorf("the working directory gained %q; a refusal must create nothing", e.Name())
		}
	})
	return dir
}

// TestReadQueryValidatesEveryField: every original field is checked before
// any policy edit, so a field the policy drops cannot hide a ';', a bad
// escape or a NUL (#891, spec §6.1 and §12 "Also"); untouched fields keep
// their exact bytes. Each refusal is asserted at readQuery itself, with the
// bad field first and after a good one: finalCheck's ParseQuery would also
// refuse most of them, so an assertion on the whole chain could pass with the
// reader letting the field through.
func TestReadQueryValidatesEveryField(t *testing.T) {
	t.Setenv("GODEBUG", "urlmaxqueryparams=0")
	refused := []struct {
		name, field string
		reason      string // "" means a wrapped url.EscapeError
	}{
		{"raw semicolon in a _txlock field RAG drops", "_txlock=deferred;x=1", "raw ';'"},
		{"raw semicolon in a mode field Snapshot drops", "mode=ro;x=1", "raw ';'"},
		{"raw semicolon in a kept field", "a=1;b=2", "raw ';'"},
		{"bad escape in a value", "x=%zz", ""},
		{"bad escape in a key", "%zz=1", ""},
		{"bad escape in a cache field Snapshot drops", "cache=%zz", ""},
		{"bad escape in a mode value", "mode=r%zz", ""},
		{"NUL in a key", "a%00=1", "NUL"},
		{"NUL in a value", "a=%00", "NUL"},
		{"NUL in an immutable field Snapshot drops", "immutable=1%00", "NUL"},
		{"NUL in a mode value", "mode=ro%00", "NUL"},
	}
	policies := map[string]Options{"ReadWrite": {}, "RAG": ragOptions, "Snapshot": snapshotOptions}
	for _, tc := range refused {
		for pos, query := range map[string]string{"first": tc.field, "second": "ok=1&" + tc.field} {
			t.Run(tc.name+"/"+pos, func(t *testing.T) {
				inEmptyWorkDir(t)
				fields, err := readQuery(query)
				if err == nil {
					t.Fatalf("readQuery(%q) = %+v, nil; want refused", query, fields)
				}
				if tc.reason == "" {
					var esc url.EscapeError
					if !errors.As(err, &esc) {
						t.Fatalf("readQuery(%q): %v; want a wrapped url.EscapeError", query, err)
					}
				} else if !strings.Contains(err.Error(), tc.reason) {
					t.Fatalf("readQuery(%q): %v; want reason %q", query, err, tc.reason)
				}
				// The reader's refusal stands under every policy, including
				// one that drops the bad field; a caller may wrap it.
				for pname, opts := range policies {
					if _, final, chainErr := buildQuery(query, opts); chainErr == nil || !strings.Contains(chainErr.Error(), err.Error()) {
						t.Errorf("query %q under %s = %q, %v; want the reader's refusal %v", query, pname, final, chainErr, err)
					}
				}
			})
		}
	}

	kept := []struct {
		query string
		want  []queryField
	}{
		{"", nil},
		{"modeof=private%20template", []queryField{{raw: "modeof=private%20template", key: "modeof", value: "private template"}}},
		{"a=1&&b=2", []queryField{{raw: "a=1", key: "a", value: "1"}, {empty: true}, {raw: "b=2", key: "b", value: "2"}}},
		{"b=2&a=1&b=3", []queryField{{raw: "b=2", key: "b", value: "2"}, {raw: "a=1", key: "a", value: "1"}, {raw: "b=3", key: "b", value: "3"}}},
		{"&", []queryField{{empty: true}, {empty: true}}},
		{"a=1&", []queryField{{raw: "a=1", key: "a", value: "1"}, {empty: true}}},
		{"flag", []queryField{{raw: "flag", key: "flag"}}},
		{"=x", []queryField{{raw: "=x", value: "x"}}},
		{"x=a+b&y=%41", []queryField{{raw: "x=a+b", key: "x", value: "a b"}, {raw: "y=%41", key: "y", value: "A"}}},
		// modernc reads _pragma after Go's ParseQuery: '+' is a space.
		{"_pragma=busy_timeout+=+17", []queryField{{raw: "_pragma=busy_timeout+=+17", key: "_pragma", value: "busy_timeout = 17"}}},
		// SQLite reads mode itself: %HH decoded, '+' literal (spec §6.2).
		{"mode=ro+", []queryField{{raw: "mode=ro+", key: "mode", value: "ro+"}}},
		{"mode=r%6F", []queryField{{raw: "mode=r%6F", key: "mode", value: "ro"}}},
		{"m%6Fde=rw", []queryField{{raw: "m%6Fde=rw", key: "mode", value: "rw"}}},
	}
	for _, tc := range kept {
		fields, err := readQuery(tc.query)
		if err != nil {
			t.Errorf("readQuery(%q): %v", tc.query, err)
			continue
		}
		if !slices.Equal(fields, tc.want) {
			t.Errorf("readQuery(%q) = %+v, want %+v", tc.query, fields, tc.want)
		}
		if got := renderQuery(fields); got != tc.query {
			t.Errorf("renderQuery(readQuery(%q)) = %q, want the input bytes", tc.query, got)
		}
	}
}

// TestInputRules: one rule set for every policy (#891, spec §6.3). Snapshot
// applies the rules even to fields it then replaces.
func TestInputRules(t *testing.T) {
	inEmptyWorkDir(t)
	both := []Policy{ReadWrite, Snapshot}
	cases := []struct {
		query    string
		policies []Policy
		reason   string // "" means accepted
	}{
		{"vfs=unix", both, "selects a VFS"},
		{"a=1&v%66s=unix", both, "selects a VFS"},
		{"mode=ro&mode=rw", both, "repeats mode"},
		{"mode=ro&mode=ro", both, "repeats mode"},
		{"mode=memory&a=1&mode=memory", both, "repeats mode"},
		{"mode=", both, "mode must be"},
		{"mode", both, "mode must be"},
		{"mode=ro+", both, "mode must be"},
		{"mode=ro%20", both, "mode must be"},
		{"mode=RO", both, "mode must be"},
		{"mode=bogus", both, "mode must be"},
		{"_pragma=user_version", []Policy{Snapshot}, "refuses _pragma"},
		{"_pragma=busy_timeout(250)", []Policy{Snapshot}, "refuses _pragma"},
		{"a=1&_pragm%61=user_version", []Policy{Snapshot}, "refuses _pragma"},
		{"_pragma=user_version", []Policy{ReadWrite}, ""},
		{"mode=ro", both, ""},
		{"mode=rw", both, ""},
		{"mode=rwc", both, ""},
		{"mode=memory", both, ""},
		{"mode=r%6F", both, ""},
		{"cache=bogus", both, ""},
		{"cache=shared&cache=private", both, ""},
		{"modeof=private%20template&a=1&&b=2", both, ""},
		{"", both, ""},
	}
	for _, tc := range cases {
		fields, err := readQuery(tc.query)
		if err != nil {
			t.Fatalf("readQuery(%q): %v", tc.query, err)
		}
		for _, p := range tc.policies {
			_, err := applyInputRules(fields, p)
			switch {
			case tc.reason == "" && err != nil:
				t.Errorf("applyInputRules(%q, %v): %v; want accepted", tc.query, p, err)
			case tc.reason != "" && (err == nil || !strings.Contains(err.Error(), tc.reason)):
				t.Errorf("applyInputRules(%q, %v) = %v; want reason %q", tc.query, p, err, tc.reason)
			}
		}
	}
}

// TestPolicyEdits pins the rendered query after the policy's edits: retained
// fields in order with their exact bytes, then the generated timeout, the
// forced _txlock, and Snapshot's forced fields (#891, spec §5.5, §6.3), and
// the effective mode the resolver classifies by.
func TestPolicyEdits(t *testing.T) {
	t.Setenv("GODEBUG", "urlmaxqueryparams=0")
	const kept = "modeof=private%20template&a=1&&b=2&a=1&x=a+b"
	cases := []struct {
		name      string
		query     string
		opts      Options
		want      string
		wantMode  string // "" means no mode field
		reasonErr string // non-empty means refused with this reason
	}{
		{name: "RAG on an empty query", opts: ragOptions, want: "_pragma=busy_timeout%285000%29&_txlock=immediate"},
		{name: "RAG keeps fields then appends", query: kept, opts: ragOptions, want: kept + "&_pragma=busy_timeout%285000%29&_txlock=immediate"},
		{name: "no options keep the query", query: kept, opts: Options{}, want: kept},
		{name: "empty query no options", opts: Options{}, want: ""},
		{name: "Busy renders milliseconds", opts: Options{Busy: 250 * time.Millisecond}, want: "_pragma=busy_timeout%28250%29"},
		{
			name: "three _txlock fields collapse to one forced at the end", opts: ragOptions,
			query: "_txlock=deferred&a=1&_txlock=exclusive&_tx%6Cock=IMMEDIATE",
			want:  "a=1&_pragma=busy_timeout%285000%29&_txlock=immediate",
		},
		{name: "empty TxLock keeps the caller's _txlock", query: "_txlock=IMMEDIATE", opts: Options{Busy: 5 * time.Second}, want: "_txlock=IMMEDIATE&_pragma=busy_timeout%285000%29"},
		{name: "TxLock deferred", query: "_txlock=exclusive&a=1", opts: Options{TxLock: "deferred"}, want: "a=1&_txlock=deferred"},
		{name: "TxLock immediate", query: "a=1", opts: Options{TxLock: "immediate"}, want: "a=1&_txlock=immediate"},
		{name: "TxLock exclusive", query: "a=1", opts: Options{TxLock: "exclusive"}, want: "a=1&_txlock=exclusive"},
		{name: "ReadWrite keeps mode and an unknown cache", query: "cache=bogus&mode=memory", opts: ragOptions, want: "cache=bogus&mode=memory&_pragma=busy_timeout%285000%29&_txlock=immediate", wantMode: "memory"},
		{name: "ReadWrite keeps a caller mode=ro", query: "mode=ro", opts: Options{}, want: "mode=ro", wantMode: "ro"},
		{name: "Snapshot on an empty query", opts: snapshotOptions, want: "mode=ro&immutable=1&cache=private", wantMode: "ro"},
		{
			name: "Snapshot drops every mode, immutable and cache", opts: snapshotOptions,
			query: "cache=shared&a=1&immutable=0&mode=rw&c%61che=private&immutable=1&&b=2",
			want:  "a=1&&b=2&mode=ro&immutable=1&cache=private", wantMode: "ro",
		},
		{name: "Snapshot turns mode=memory into ro", query: "mode=memory", opts: snapshotOptions, want: "mode=ro&immutable=1&cache=private", wantMode: "ro"},
		{name: "Snapshot keeps other fields", query: "modeof=private%20template", opts: snapshotOptions, want: "modeof=private%20template&mode=ro&immutable=1&cache=private", wantMode: "ro"},
		{name: "TxLock outside the vocabulary", opts: Options{TxLock: "bogus"}, reasonErr: "TxLock"},
		{name: "TxLock in upper case", opts: Options{TxLock: "IMMEDIATE"}, reasonErr: "TxLock"},
		{name: "Busy with Snapshot", opts: Options{Policy: Snapshot, Busy: time.Millisecond}, reasonErr: "Snapshot"},
		{name: "negative Busy with Snapshot", opts: Options{Policy: Snapshot, Busy: -1}, reasonErr: "Snapshot"},
		{name: "TxLock with Snapshot", opts: Options{Policy: Snapshot, TxLock: "immediate"}, reasonErr: "Snapshot"},
		{name: "unknown policy", opts: Options{Policy: Policy(2)}, reasonErr: "policy"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			inEmptyWorkDir(t)
			fields, final, err := buildQuery(tc.query, tc.opts)
			if tc.reasonErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.reasonErr) {
					t.Fatalf("query %q with %+v = %q, %v; want reason %q", tc.query, tc.opts, final, err, tc.reasonErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("query %q with %+v: %v", tc.query, tc.opts, err)
			}
			if final != tc.want {
				t.Errorf("query %q with %+v renders %q, want %q", tc.query, tc.opts, final, tc.want)
			}
			mode, ok := lastQueryValue(fields, "mode")
			if mode != tc.wantMode || ok != (tc.wantMode != "") {
				t.Errorf("last mode = %q, %v; want %q", mode, ok, tc.wantMode)
			}
		})
	}
}

// moderncOpen opens an in-memory database whose DSN carries query, so
// modernc parses exactly query ("" when the DSN has no '?'), and forces a
// connection.
func moderncOpen(t *testing.T, query string) error {
	t.Helper()
	dsn := "file::memory:"
	if query != "" {
		dsn += "?" + query
	}
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	return db.PingContext(context.Background())
}

const limitReason = "number of URL query parameters exceeded limit"

// TestFinalCheckCountsLikeModernc: modernc runs url.ParseQuery on the final
// query, counting an empty query as one field, so finalCheck must refuse
// exactly what modernc refuses at open (#891, spec §6.4, A6, A7). modernc
// itself is the oracle for each row.
func TestFinalCheckCountsLikeModernc(t *testing.T) {
	cases := []struct {
		limit, query string
		ok           bool
	}{
		{"1", "", false},
		{"2", "", true},
		{"2", "a=1", true},
		{"2", "a=1&b=2", false},
		{"3", "a=1&b=2&c=3", false},
		{"4", "a=1&b=2&c=3", true},
		// Go skips empty fields but counts them.
		{"3", "a=1&&b=2", false},
		{"4", "a=1&&b=2", true},
	}
	for _, tc := range cases {
		t.Run(tc.limit+"/"+tc.query, func(t *testing.T) {
			inEmptyWorkDir(t)
			t.Setenv("GODEBUG", "urlmaxqueryparams="+tc.limit)
			err := finalCheck(tc.query)
			oracle := moderncOpen(t, tc.query)
			if tc.ok {
				if err != nil || oracle != nil {
					t.Fatalf("finalCheck = %v, modernc = %v; want both to accept", err, oracle)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), limitReason) {
				t.Errorf("finalCheck = %v; want the limit reason", err)
			}
			if oracle == nil || !strings.Contains(oracle.Error(), limitReason) {
				t.Errorf("modernc = %v; want the limit reason (the oracle disagrees with this row)", oracle)
			}
		})
	}

	// A6: only the final query is counted. Three _txlock fields at limit 3
	// become one timeout plus one forced _txlock under RAG's options.
	t.Run("A6", func(t *testing.T) {
		t.Setenv("GODEBUG", "urlmaxqueryparams=3")
		_, final, err := buildQuery("_txlock=deferred&_txlock=exclusive&_txlock=IMMEDIATE", ragOptions)
		if err != nil {
			t.Fatalf("three _txlock fields under RAG's options at limit 3: %v", err)
		}
		if want := "_pragma=busy_timeout%285000%29&_txlock=immediate"; final != want {
			t.Fatalf("final query = %q, want %q", final, want)
		}
		if err := moderncOpen(t, final); err != nil {
			t.Fatalf("modernc refuses the final query %q: %v", final, err)
		}
	})

	// A7: the input query is split by hand, never counted; the final query is
	// counted even when empty, so at limit 1 every input is refused.
	t.Run("A7", func(t *testing.T) {
		inEmptyWorkDir(t)
		t.Setenv("GODEBUG", "urlmaxqueryparams=1")
		for _, q := range []string{"", "a=1&b=2&c=3"} {
			if _, err := readQuery(q); err != nil {
				t.Errorf("readQuery(%q) at limit 1: %v; the input must not be counted", q, err)
			}
		}
		if _, final, err := buildQuery("", Options{}); err == nil || !strings.Contains(err.Error(), limitReason) {
			t.Errorf("empty final query at limit 1 = %q, %v; want the limit reason", final, err)
		}
		t.Setenv("GODEBUG", "urlmaxqueryparams=2")
		if _, final, err := buildQuery("", Options{}); err != nil || final != "" {
			t.Errorf("empty final query at limit 2 = %q, %v; want accepted", final, err)
		}
	})
}
