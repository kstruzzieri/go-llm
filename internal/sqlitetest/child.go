package sqlitetest

import (
	"errors"
	"os"
	"os/exec"
	"regexp"
	"strings"
	"testing"
)

// ownProcessEnv names, in InOwnProcess's child, the test that child runs.
const ownProcessEnv = "GO_LLM_SQLITETEST_OWN_PROCESS"

// passOnFiles returns the files InOwnProcess's child inherits: on Linux,
// inside A2's mount namespace, the reference to the A2 parent's namespace the
// child needs to prove its own isolation; otherwise none.
var passOnFiles = func() ([]*os.File, error) { return nil, nil }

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
	cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run="+strings.Join(elems, "/"), "-test.v", "-test.count=1")
	cmd.Env = append(os.Environ(), ownProcessEnv+"="+t.Name())
	files, err := passOnFiles()
	if err != nil {
		t.Fatal(err)
	}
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
// name did, from its -test.v output and its exit: PASS or SKIP only when the
// child exited 0 and printed that verdict for t's full name; anything else,
// an exit before the verdict included, fails t with the child's output.
func reportChild(t *testing.T, what string, out []byte, err error) {
	t.Helper()
	verdict := func(v string) bool {
		return regexp.MustCompile(`(?m)^\s*--- ` + v + `: ` + regexp.QuoteMeta(t.Name()) + ` \(`).Match(out)
	}
	switch {
	case err == nil && verdict("PASS"):
		t.Logf("%s:\n%s", what, out)
	case err == nil && verdict("SKIP"):
		t.Skipf("%s skipped:\n%s", what, out)
	default:
		t.Fatalf("%s did not pass (exit: %v):\n%s", what, err, out)
	}
}
