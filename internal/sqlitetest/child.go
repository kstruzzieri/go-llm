package sqlitetest

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"regexp"
	"slices"
	"strings"
	"testing"
)

// ownProcessEnv names, in InOwnProcess's child, the test that child runs.
const ownProcessEnv = "GO_LLM_SQLITETEST_OWN_PROCESS"

// RequireA2Env, set to 1, turns every skip meaning the A2 harness could not
// run here (a refused namespaced start, a denied mount or proof read, a
// system other than Linux) into a failure that names the reason (#891), as
// GO_LLM_REQUIRE_BWRAP does for bwrap. A test's own per-row skips are not
// A2 harness skips and stay skips.
const RequireA2Env = "GO_LLM_REQUIRE_A2"

// skipA2 skips t with the reason the A2 harness cannot run here, or fails t
// with it under RequireA2Env=1.
func skipA2(t *testing.T, format string, args ...any) {
	t.Helper()
	reason := fmt.Sprintf(format, args...)
	if os.Getenv(RequireA2Env) == "1" {
		t.Fatalf("%s=1, but the A2 harness cannot run here: %s", RequireA2Env, reason)
	}
	t.Skip(reason)
}

// passOnFiles returns the files InOwnProcess's child inherits, and the
// environment it needs to read them: on Linux, inside A2's mount namespace,
// the proof the child needs to show its own isolation (passOnProof);
// otherwise none.
var passOnFiles = func() ([]*os.File, []string, error) { return nil, nil, nil }

// InOwnProcess runs the calling test, a subtest included, again in a child
// process of its own, so a log.Fatalf or os.Exit in the code under test ends
// only that child, and the parent records the test's own result and goes on
// to its siblings (#891: llm-bench's -report guard stops a run with
// log.Fatalf). In the parent it waits for the child, logs its output,
// passes, skips or fails t as the child did, and returns false: the caller
// returns. In the child it returns true.
//
// The child runs the test binary again with -test.run naming t, so every
// enclosing test's code up to t runs there too, InMountNamespace included
// (the child stays in its parent's namespaces). Call it first in t, before
// any fixture.
func InOwnProcess(t *testing.T) bool {
	t.Helper()
	if os.Getenv(ownProcessEnv) == t.Name() {
		return true
	}
	// testing matches -test.run element by element against the test's name
	// split at "/", so a subtest name holding "/" splits the same way.
	elems := strings.Split(t.Name(), "/")
	for i, e := range elems {
		elems[i] = "^" + regexp.QuoteMeta(e) + "$"
	}
	cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run="+strings.Join(elems, "/"), FramedVerbose, "-test.count=1")
	files, env, err := passOnFiles()
	if err != nil {
		t.Fatal(err)
	}
	cmd.Env = append(append(os.Environ(), ownProcessEnv+"="+t.Name()), env...)
	cmd.ExtraFiles = files
	out, err := cmd.CombinedOutput()
	for _, f := range files {
		_ = f.Close()
	}
	var exit *exec.ExitError
	if err != nil && !errors.As(err, &exit) {
		t.Fatalf("start %s in a process of its own: %v", t.Name(), err)
	}
	reportChild(t, t.Name()+", in a process of its own", out, err)
	return false
}

// reportChild passes, skips or fails t as the child process that ran t by
// name did, judged once from that one run (JudgeRun): its exit, the framed
// verdict line for t's full name, and the reason t gave just before that
// line, together. Anything but PASS or SKIP, a run that ended before the
// verdict included, fails t with the child's output. With reasons, a SKIP is
// taken only when t's own reason names one of them, and then as an A2
// harness skip (skipA2), so RequireA2Env=1 fails t here, in the parent,
// whatever the child saw; a skip for any other reason fails t:
// InMountNamespace's child may skip only because the A2 harness cannot run.
// Without them t mirrors the child, which is t itself run again
// (InOwnProcess). The reason leads each message, so it reaches a grandparent
// as t's own.
func reportChild(t *testing.T, what string, out []byte, err error, reasons ...string) {
	t.Helper()
	o, jerr := JudgeRun(out, err, t.Name())
	switch {
	case jerr != nil:
		t.Fatalf("%s: %v:\n%s", what, jerr, out)
	case o.Verdict == "PASS":
		t.Logf("%s:\n%s", what, out)
	case o.Verdict == "FAIL":
		t.Fatalf("%s (%s, failed)\n%s", o.Reason, what, out)
	case len(reasons) == 0:
		t.Skipf("%s (%s, skipped)\n%s", o.Reason, what, out)
	case !slices.ContainsFunc(reasons, func(r string) bool { return strings.Contains(o.Reason, r) }):
		t.Fatalf("%s skipped for a reason other than %q: %s\n%s", what, reasons, o.Reason, out)
	default:
		skipA2(t, "%s (%s)\n%s", o.Reason, what, out)
	}
}
