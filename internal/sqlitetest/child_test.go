package sqlitetest

import (
	"errors"
	"os"
	"os/exec"
	"regexp"
	"strings"
	"testing"
)

// reportHelperEnv selects the helper role of TestReportChildJudgesOneRun when
// that test runs itself again as a child process.
const reportHelperEnv = "GO_LLM_SQLITETEST_REPORT_HELPER"

// runSelf runs the top-level test name again as a child process with env
// added and files at descriptors 3 and up, and returns its combined output,
// framed (FramedVerbose), and its exit.
func runSelf(t *testing.T, name string, files []*os.File, env ...string) (string, error) {
	t.Helper()
	cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^"+regexp.QuoteMeta(name)+"$", FramedVerbose, "-test.count=1")
	cmd.Env = append(os.Environ(), env...)
	cmd.ExtraFiles = files
	out, err := cmd.CombinedOutput()
	return string(out), err
}

// wantOutcome fails t unless the helper run (out, err) of the test name ended
// as verdict, judged once by JudgeRun, with a reason of its own that names
// every one of reasons.
func wantOutcome(t *testing.T, out string, err error, name, verdict string, reasons ...string) {
	t.Helper()
	o, jerr := JudgeRun([]byte(out), err, name)
	ok := jerr == nil && o.Verdict == verdict
	for _, r := range reasons {
		ok = ok && strings.Contains(o.Reason, r)
	}
	if !ok {
		t.Fatalf("%s ended %+v (%v); want %s with a reason naming %q:\n%s", name, o, jerr, verdict, reasons, out)
	}
}

// TestReportChildJudgesOneRun pins how a parent takes its child's run
// (#891): from the one framed verdict line for its own name, an exit that
// agrees with it, and the reason it gave just before that line. A harness
// skip is taken only for a given reason, and fails under RequireA2Env=1 in
// the parent even when the child did not see it; a phrase in an earlier log
// entry, or a subtest's, never stands for the test's own reason. Named
// mutations: search the whole output for a reason (the earlier-phrase and
// subtest rows skip); take the reason without RequireA2Env (the required row
// skips); ignore the exit (the mismatch row passes).
func TestReportChildJudgesOneRun(t *testing.T) {
	name := t.Name()
	const f = "\x16"
	const harness, unrelated = "harness reason (detail)", "a skip of the test's own"
	if role := os.Getenv(reportHelperEnv); role != "" {
		var err error
		out := f + "=== RUN   " + name + "\n"
		switch role {
		case "harness", "harness-required":
			out += "    x_test.go:1: " + harness + "\n" + f + "--- SKIP: " + name + " (0.00s)\n"
		case "earlier-phrase":
			out += "    x_test.go:1: " + harness + ", informational\n    x_test.go:2: " + unrelated + "\n" + f + "--- SKIP: " + name + " (0.00s)\n"
		case "subtest-phrase":
			out += f + "=== RUN   " + name + "/row\n    x_test.go:1: " + harness + "\n" + f + "--- SKIP: " + name + "/row (0.00s)\n" +
				f + "=== NAME  " + name + "\n    x_test.go:2: " + unrelated + "\n" + f + "--- SKIP: " + name + " (0.00s)\n"
		case "skip-failed-exit":
			out += "    x_test.go:1: " + harness + "\n" + f + "--- SKIP: " + name + " (0.00s)\n"
			err = errors.New("exit status 1")
		case "pass":
			out += f + "--- PASS: " + name + " (0.00s)\n"
		case "fail":
			out += "    x_test.go:1: the child's own failure\n" + f + "--- FAIL: " + name + " (0.00s)\n"
			err = errors.New("exit status 1")
		}
		if role == "harness-required" {
			t.Setenv(RequireA2Env, "1") // the parent's, not the child's
		}
		reportChild(t, "the child", []byte(out), err, "harness reason")
		if role != "pass" {
			t.Fatal("reportChild returned without ending the test")
		}
		return
	}
	for _, tc := range []struct {
		role, want, reason string
	}{
		{"harness", "SKIP", harness + " (the child)"},
		{"harness-required", "FAIL", RequireA2Env + "=1, but the A2 harness cannot run here: " + harness},
		{"earlier-phrase", "FAIL", "the child skipped for a reason other than [\"harness reason\"]: " + unrelated},
		{"subtest-phrase", "FAIL", "the child skipped for a reason other than [\"harness reason\"]: " + unrelated},
		{"skip-failed-exit", "FAIL", "the child: " + name + " ended SKIP with exit"},
		{"pass", "PASS", ""},
		{"fail", "FAIL", "the child's own failure (the child, failed)"},
	} {
		t.Run(tc.role, func(t *testing.T) {
			out, err := runSelf(t, name, nil, reportHelperEnv+"="+tc.role, RequireA2Env+"=")
			wantOutcome(t, out, err, name, tc.want, tc.reason)
		})
	}
}
