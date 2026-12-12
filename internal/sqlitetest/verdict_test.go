package sqlitetest

import (
	"errors"
	"strings"
	"testing"
)

// TestJudgeRunReadsOneTestsOwnEnd pins how a parent reads a helper run
// (#891): one framed verdict line naming the test, an exit that agrees with
// it, and the test's own last log entry before that line as its reason.
// Text the code under test prints, a nested run logged inside an entry, an
// earlier entry and a subtest's entry are never the verdict or the reason.
// Named mutations: match verdict lines without the ^V frame (the forged and
// nested rows take the wrong verdict); keep the first log entry instead of
// the last (the earlier-phrase row takes the phrase); ignore the exit (the
// mismatch rows are accepted).
func TestJudgeRunReadsOneTestsOwnEnd(t *testing.T) {
	const f = "\x16"
	failed := errors.New("exit status 1")
	for _, tc := range []struct {
		name, out    string
		err          error
		test         string
		verdict, why string // want; verdict "" wants an error naming why
	}{
		{"a skip and its reason", f + "=== RUN   TestH\n    h_test.go:1: harness reason (detail)\n" + f + "--- SKIP: TestH (0.00s)\n" + f + "PASS\n", nil, "TestH", "SKIP", "harness reason (detail)"},
		{"an earlier phrase, then an unrelated skip", f + "=== RUN   TestH\n    h_test.go:1: harness reason, informational\n    h_test.go:2: a skip of the test's own\n" + f + "--- SKIP: TestH (0.00s)\n" + f + "PASS\n", nil, "TestH", "SKIP", "a skip of the test's own"},
		{"a subtest's reason is its own", f + "=== RUN   TestH\n" + f + "=== RUN   TestH/row\n    h_test.go:1: harness reason\n" + f + "--- SKIP: TestH/row (0.00s)\n" + f + "=== NAME  TestH\n    h_test.go:2: unrelated\n" + f + "--- SKIP: TestH (0.00s)\n" + f + "PASS\n", nil, "TestH", "SKIP", "unrelated"},
		{"a multi-line reason gives its first line", f + "=== RUN   TestH\n    h_test.go:1: first line\n        second line\n" + f + "--- FAIL: TestH (0.00s)\n" + f + "FAIL\n", failed, "TestH", "FAIL", "first line"},
		{"a nested run logged in an entry", f + "=== RUN   TestH\n    h_test.go:1: the child:\n        " + f + "--- SKIP: TestH (0.00s)\n        x_test.go:9: harness reason\n" + f + "--- PASS: TestH (0.00s)\n" + f + "PASS\n", nil, "TestH", "PASS", "the child:"},
		{"a printed, unframed verdict", f + "=== RUN   TestH\n--- SKIP: TestH (0.00s)\n    h_test.go:1: failed\n" + f + "--- FAIL: TestH (0.00s)\n" + f + "FAIL\n", failed, "TestH", "FAIL", "failed"},
		{"a failure's bracketed reason", f + "=== RUN   TestH\n\x0f    h_test.go:1: failed here\x0e\n" + f + "--- FAIL: TestH (0.00s)\n" + f + "FAIL\n", failed, "TestH", "FAIL", "failed here"},
		{"a skip with a failed exit", f + "=== RUN   TestH\n    h_test.go:1: harness reason\n" + f + "--- SKIP: TestH (0.00s)\n", failed, "TestH", "", "ended SKIP with exit exit status 1"},
		{"a failure with a successful exit", f + "=== RUN   TestH\n" + f + "--- FAIL: TestH (0.00s)\n", nil, "TestH", "", "ended FAIL with exit 0"},
		{"no verdict: the run ended first", f + "=== RUN   TestH\n    h_test.go:1: harness reason\n", failed, "TestH", "", "no verdict line for TestH"},
		{"two verdict lines", f + "=== RUN   TestH\n" + f + "--- SKIP: TestH (0.00s)\n" + f + "--- SKIP: TestH (0.00s)\n", nil, "TestH", "", "2 verdict lines for TestH"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			o, err := JudgeRun([]byte(tc.out), tc.err, tc.test)
			switch {
			case tc.verdict == "" && (err == nil || !strings.Contains(err.Error(), tc.why)):
				t.Errorf("JudgeRun = %+v, %v; want an error naming %q", o, err, tc.why)
			case tc.verdict != "" && (err != nil || o.Verdict != tc.verdict || o.Reason != tc.why):
				t.Errorf("JudgeRun = %+v, %v; want %s with reason %q", o, err, tc.verdict, tc.why)
			}
		})
	}
}
