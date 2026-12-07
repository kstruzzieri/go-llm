package sqlitetest

import (
	"bytes"
	"fmt"
	"regexp"
	"strings"
)

// FramedVerbose is the -test.v form a helper run uses (#891): every line the
// testing package frames (=== RUN, --- SKIP and the rest) starts with a ^V
// byte, as `go test -json` asks for, so text the code under test prints, or a
// nested run's output logged by a test, can never pass for a verdict line.
const FramedVerbose = "-test.v=test2json"

// Outcome is how one test ended in a helper run: its verdict line ("PASS",
// "FAIL" or "SKIP") and Reason, the first line of the last log entry that
// same test printed before that line, without its file:line prefix: the
// reason a skip or failure gave. An earlier log entry, or a subtest's, is
// never its reason.
type Outcome struct {
	Verdict, Reason string
	lines           int // verdict lines naming the test
}

var (
	framedHeader  = regexp.MustCompile(`^\x16=== (?:RUN|PAUSE|CONT|NAME)\s+(.*)$`)
	framedVerdict = regexp.MustCompile(`^\x16--- (PASS|FAIL|SKIP): (.+) \(\d+\.\d+s\)$`)
	// A failure's entry is bracketed by ^O and ^N, as test2json reads it.
	logEntry = regexp.MustCompile(`^\x0f?    \S+\.go:\d+: (.*?)\x0e?$`)
)

// Outcomes reads every test's outcome from a helper run's output, written
// with FramedVerbose. A log line belongs to the test the last framed line
// named, as the testing package prints them.
func Outcomes(out []byte) map[string]Outcome {
	outcomes := map[string]Outcome{}
	last := map[string]string{} // each test's latest log entry, first line
	cur := ""
	for _, line := range strings.Split(string(bytes.ReplaceAll(out, []byte("\r\n"), []byte("\n"))), "\n") {
		if m := framedHeader.FindStringSubmatch(line); m != nil {
			cur = m[1]
		} else if m := framedVerdict.FindStringSubmatch(line); m != nil {
			o := outcomes[m[2]]
			o.Verdict, o.Reason, o.lines = m[1], last[m[2]], o.lines+1
			outcomes[m[2]] = o
			cur = m[2]
		} else if strings.HasPrefix(line, "\x16") {
			cur = "" // the run's own PASS or FAIL
		} else if m := logEntry.FindStringSubmatch(line); m != nil && cur != "" {
			last[cur] = m[1]
		}
	}
	return outcomes
}

// JudgeRun is the outcome of the test named name in one helper run: out, the
// run's combined output with FramedVerbose, and err, its exit
// (exec.Cmd.CombinedOutput's error). It fails unless exactly one framed
// verdict line names the test and the exit agrees with it: PASS or SKIP with
// a successful exit, FAIL with a failed one. A run that ended before the
// verdict, or after it with a failed exit, is no outcome.
func JudgeRun(out []byte, err error, name string) (Outcome, error) {
	o, ok := Outcomes(out)[name]
	switch {
	case !ok:
		return Outcome{}, fmt.Errorf("no verdict line for %s (exit: %v)", name, err)
	case o.lines != 1:
		return Outcome{}, fmt.Errorf("%d verdict lines for %s", o.lines, name)
	case (err == nil) != (o.Verdict != "FAIL"):
		return Outcome{}, fmt.Errorf("%s ended %s with exit %v", name, o.Verdict, exitText(err))
	}
	return o, nil
}

// exitText is err as JudgeRun names an exit: "0" for a successful one.
func exitText(err error) string {
	if err == nil {
		return "0"
	}
	return err.Error()
}
