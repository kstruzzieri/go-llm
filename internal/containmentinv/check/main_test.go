package main

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/kstruzzieri/go-llm/internal/containmentinv"
)

// threePackages writes a fixture inventory of ./a, ./b and ./c on profile p.
func threePackages(t *testing.T) string {
	t.Helper()
	t.Setenv("GO_LLM_CI_TREE", "")
	t.Setenv("GO_LLM_CI_COMMIT", "")
	inv := filepath.Join(t.TempDir(), "inventory.json")
	const doc = `{"schema":"containment-inventory/v1","profiles":[{"name":"p","timeout":"1s"}],"rows":[
{"id":"A","refs":[{"package":"./a","test":"TestA","file":"a/a_test.go","func":"TestA"}],"profiles":["p"]},
{"id":"B","refs":[{"package":"./b","test":"TestB","file":"b/b_test.go","func":"TestB"}],"profiles":["p"]},
{"id":"C","refs":[{"package":"./c","test":"TestC","file":"c/c_test.go","func":"TestC"}],"profiles":["p"]}]}`
	if err := os.WriteFile(inv, []byte(doc), 0o600); err != nil {
		t.Fatal(err)
	}
	return inv
}

// stream is a complete go test -json stream that ends every leaf of r with action.
func stream(r containmentinv.PackageRun, action string) []byte {
	var b strings.Builder
	for _, leaf := range r.Leaves {
		b.WriteString(`{"Action":"run","Test":"` + leaf + `"}` + "\n" + `{"Action":"` + action + `","Test":"` + leaf + `"}` + "\n")
	}
	b.WriteString(`{"Action":"` + action + `"}` + "\n")
	return []byte(b.String())
}

// TestCheckStopsOnCancel: a context canceled before the run starts no package
// and records no failure.
func TestCheckStopsOnCancel(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	ev, err := check(ctx, threePackages(t), "p", 2, func(context.Context, []string, containmentinv.PackageRun) ([]byte, error) {
		t.Error("a package run started against a canceled context")
		return nil, nil
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled", err)
	}
	if len(ev.Failures) != 0 {
		t.Fatalf("failures = %v, want no package run against a canceled context", ev.Failures)
	}
}

// TestCheckCancelInFlight: ./a finishes, ./b is killed by cancellation, and
// ./c never starts. Only ./a is judged; the killed run adds no made-up
// "never ran" failure.
func TestCheckCancelInFlight(t *testing.T) {
	t.Run("passed_then_canceled", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		ev, err := check(ctx, threePackages(t), "p", 1, func(_ context.Context, _ []string, r containmentinv.PackageRun) ([]byte, error) {
			switch r.Package {
			case "./b":
				cancel()
				return nil, errors.New("signal: killed")
			case "./c":
				t.Error("./c started after cancel")
				return nil, nil
			}
			return stream(r, "pass"), nil
		})
		if !errors.Is(err, context.Canceled) || !strings.Contains(err.Error(), "0 of 3 package runs failed, 2 not finished") {
			t.Fatalf("err = %v", err)
		}
		if !slices.Equal(ev.Executed, []string{"./a TestA"}) || len(ev.Failures) != 0 {
			t.Fatalf("executed %v failures %v, want only ./a and no failure", ev.Executed, ev.Failures)
		}
	})

	t.Run("failed_then_canceled", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		ev, err := check(ctx, threePackages(t), "p", 1, func(_ context.Context, _ []string, r containmentinv.PackageRun) ([]byte, error) {
			switch r.Package {
			case "./a":
				return stream(r, "fail"), errors.New("exit status 1")
			case "./b":
				cancel()
				return nil, errors.New("signal: killed")
			case "./c":
				t.Error("./c started after cancel")
				return nil, nil
			}
			return nil, nil
		})
		if !errors.Is(err, context.Canceled) || !strings.Contains(err.Error(), "1 of 3 package runs failed, 2 not finished") {
			t.Fatalf("err = %v", err)
		}
		if len(ev.Executed) != 0 || len(ev.Failures) == 0 {
			t.Fatalf("executed %v failures %v, want ./a failure only", ev.Executed, ev.Failures)
		}
		for _, f := range ev.Failures {
			if !strings.HasPrefix(f, "./a: ") {
				t.Errorf("unexpected failure entry %q, want only ./a failures", f)
			}
		}
	})

	t.Run("passed_despite_cancel", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		ev, err := check(ctx, threePackages(t), "p", 1, func(_ context.Context, _ []string, r containmentinv.PackageRun) ([]byte, error) {
			cancel() // arrives as ./a exits green
			return stream(r, "pass"), nil
		})
		if !errors.Is(err, context.Canceled) || !strings.Contains(err.Error(), "0 of 3 package runs failed, 2 not finished") {
			t.Fatalf("err = %v", err)
		}
		if !slices.Equal(ev.Executed, []string{"./a TestA"}) || len(ev.Failures) != 0 {
			t.Fatalf("executed %v failures %v, want the green ./a kept", ev.Executed, ev.Failures)
		}
	})

	t.Run("deadline_exceeded", func(t *testing.T) {
		ctx, cancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
		defer cancel()
		_, err := check(ctx, threePackages(t), "p", 2, func(context.Context, []string, containmentinv.PackageRun) ([]byte, error) {
			t.Error("a package run started after deadline exceeded")
			return nil, nil
		})
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("err = %v, want context.DeadlineExceeded", err)
		}
	})
}

// TestCheckRunsTwoAtOnce: with jobs 2 exactly two runs enter initially (never
// one, never three); releasing ./b admits ./c; ./a finishes last and fails,
// and the report still follows plan order with single-line failure entries.
func TestCheckRunsTwoAtOnce(t *testing.T) {
	inv := threePackages(t)
	synctest.Test(t, func(t *testing.T) {
		var entered, active, peak atomic.Int32
		releaseA := make(chan struct{})
		releaseB := make(chan struct{})
		releaseC := make(chan struct{})
		done := make(chan struct{})
		var ev containmentinv.Evidence
		var err error

		go func() {
			defer close(done)
			ev, err = check(t.Context(), inv, "p", 2, func(_ context.Context, _ []string, r containmentinv.PackageRun) ([]byte, error) {
				entered.Add(1)
				n := active.Add(1)
				defer active.Add(-1)
				for old := peak.Load(); n > old && !peak.CompareAndSwap(old, n); old = peak.Load() {
				}
				switch r.Package {
				case "./a":
					<-releaseA
					return stream(r, "fail"), errors.New("exit status 1")
				case "./b":
					<-releaseB
					return stream(r, "pass"), errors.New("exit status 1\nwith detail") // green stream, nonzero multiline exit
				}
				<-releaseC
				return stream(r, "pass"), nil
			})
		}()

		synctest.Wait()
		if got := entered.Load(); got != 2 {
			close(releaseA)
			close(releaseB)
			close(releaseC)
			<-done
			t.Fatalf("initially entered = %d package runs, want 2", got)
		}

		close(releaseB)
		synctest.Wait()
		if got := entered.Load(); got != 3 {
			close(releaseA)
			close(releaseC)
			<-done
			t.Fatalf("entered after releasing ./b = %d, want 3", got)
		}

		close(releaseC)
		synctest.Wait()
		close(releaseA)
		<-done

		if peak.Load() != 2 {
			t.Errorf("peak = %d package runs at once, want 2", peak.Load())
		}
		if err == nil || !strings.Contains(err.Error(), "2 of 3 package runs failed") {
			t.Errorf("err = %v, want both failures counted", err)
		}
		wantFlags := []string{"-count=1", "-json", "-timeout", "1s"}
		if !slices.Equal(ev.Flags, wantFlags) {
			t.Errorf("flags = %v, want %v (-jobs must not enter ev.Flags)", ev.Flags, wantFlags)
		}
		if !slices.Equal(ev.Executed, []string{"./c TestC"}) {
			t.Errorf("executed = %v, want only ./c", ev.Executed)
		}
		const wantLast = "./b: go test: exit status 1 with detail"
		hasA, seenB := false, false
		inOrder := len(ev.Failures) >= 2 && ev.Failures[len(ev.Failures)-1] == wantLast
		for _, f := range ev.Failures {
			if strings.ContainsAny(f, "\r\n") {
				t.Errorf("failure entry contains CR/LF: %q", f)
			}
			switch {
			case strings.HasPrefix(f, "./a: "):
				hasA = true
				if seenB {
					inOrder = false
				}
			case strings.HasPrefix(f, "./b: "):
				seenB = true
			default:
				inOrder = false
			}
		}
		if !inOrder || !hasA || !seenB {
			t.Errorf("failures = %q, want ./a failures followed by %q", ev.Failures, wantLast)
		}
	})
}

// TestCheckSortsExecutedOnFailure: ./c finishes before ./b and ./a fails, and
// ev.Executed is still sorted.
func TestCheckSortsExecutedOnFailure(t *testing.T) {
	cDone := make(chan struct{})
	ev, err := check(t.Context(), threePackages(t), "p", 2, func(_ context.Context, _ []string, r containmentinv.PackageRun) ([]byte, error) {
		switch r.Package {
		case "./a":
			return stream(r, "fail"), errors.New("exit status 1")
		case "./b":
			<-cDone
		case "./c":
			defer close(cDone)
		}
		return stream(r, "pass"), nil
	})
	if err == nil {
		t.Fatal("err = nil, want failure")
	}
	want := []string{"./b TestB", "./c TestC"}
	if !slices.Equal(ev.Executed, want) {
		t.Fatalf("executed = %v, want %v", ev.Executed, want)
	}
}

// TestReport: either error alone fails the check, both are printed, and the
// check's error is recorded in the evidence.
func TestReport(t *testing.T) {
	checkErr := errors.New("profile p: broken")
	for _, tc := range []struct {
		name      string
		err       error
		writable  bool
		wantCode  int
		wantLines []string
	}{
		{"pass", nil, true, 0, []string{"p 1 leaves passed (tree none commit unknown source_digest none)"}},
		{"check_error", checkErr, true, 1, []string{"profile p: broken"}},
		{"write_error", nil, false, 1, []string{"containmentinv: write evidence: "}},
		{"both", checkErr, false, 1, []string{"profile p: broken", "containmentinv: write evidence: "}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			out := filepath.Join(t.TempDir(), "ev.json")
			if !tc.writable {
				out = filepath.Join(t.TempDir(), "missing", "ev.json")
			}
			var stderr strings.Builder
			ev := containmentinv.Evidence{Profile: "p", Commit: "unknown", Executed: []string{"./a TestA"}}
			if code := report(&stderr, ev, tc.err, out); code != tc.wantCode {
				t.Errorf("exit status = %d, want %d", code, tc.wantCode)
			}
			lines := strings.Split(strings.TrimSuffix(stderr.String(), "\n"), "\n")
			if len(lines) != len(tc.wantLines) {
				t.Fatalf("stderr = %q, want %d lines", lines, len(tc.wantLines))
			}
			for i, want := range tc.wantLines {
				if !strings.HasPrefix(lines[i], "containment check: "+want) {
					t.Errorf("line %d = %q, want %q", i, lines[i], want)
				}
			}
			if !tc.writable {
				return
			}
			var want []string
			if tc.err != nil {
				want = []string{tc.err.Error()}
			}
			if got := readEvidence(t, out); !slices.Equal(got.Failures, want) {
				t.Errorf("evidence failures = %q, want %q", got.Failures, want)
			}
		})
	}
}

func readEvidence(t *testing.T, path string) containmentinv.Evidence {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var ev containmentinv.Evidence
	if err := json.Unmarshal(data, &ev); err != nil {
		t.Fatal(err)
	}
	return ev
}

func TestJobs(t *testing.T) {
	for profile, want := range map[string]int{
		"linux-host":            2,
		"darwin-host":           2,
		"bwrap":                 1,
		"seatbelt":              1,
		"windows":               1,
		"agentflow-integration": 1,
		"p":                     1,
	} {
		if got := resolveJobs(0, profile); got != want {
			t.Errorf("resolveJobs(0, %q) = %d, want %d", profile, got, want)
		}
	}
	if got := resolveJobs(1, "linux-host"); got != 1 {
		t.Errorf("an explicit -jobs 1 became %d", got)
	}
	if got := resolveJobs(4, "bwrap"); got != 4 {
		t.Errorf("an explicit -jobs 4 became %d", got)
	}
	_, err := check(t.Context(), threePackages(t), "p", resolveJobs(-1, "p"), func(context.Context, []string, containmentinv.PackageRun) ([]byte, error) {
		t.Error("a package run started with -jobs -1")
		return nil, nil
	})
	if err == nil {
		t.Error("-jobs -1 accepted")
	}
}

// TestUnsetGitLocation: an inherited override no longer redirects git, and
// every local Git variable is restored after the test.
func TestUnsetGitLocation(t *testing.T) {
	// Snapshot and restore every local Git variable before unsetting them so
	// no process-wide env change leaks into later tests.
	allVarsOut, err := exec.Command("git", "rev-parse", "--local-env-vars").Output()
	if err != nil {
		t.Fatalf("git rev-parse --local-env-vars: %v", err)
	}
	for _, name := range strings.Fields(string(allVarsOut)) {
		orig, ok := os.LookupEnv(name)
		t.Cleanup(func() {
			if ok {
				_ = os.Setenv(name, orig)
			} else {
				_ = os.Unsetenv(name)
			}
		})
	}

	repo := t.TempDir()
	overrides := []string{"GIT_DIR", "GIT_WORK_TREE", "GIT_INDEX_FILE", "GIT_COMMON_DIR", "GIT_OBJECT_DIRECTORY"}
	for _, name := range overrides {
		t.Setenv(name, filepath.Join(t.TempDir(), "elsewhere"))
	}
	if err := unsetGitLocation(t.Context()); err != nil {
		t.Fatal(err)
	}
	for _, name := range overrides {
		if val, ok := os.LookupEnv(name); ok {
			t.Errorf("%s still set to %q", name, val)
		}
	}
	if out, err := exec.Command("git", "init", "-q", repo).CombinedOutput(); err != nil {
		t.Fatalf("git init: %v\n%s", err, out)
	}
	out, err := exec.Command("git", "-C", repo, "rev-parse", "--git-dir").Output()
	if err != nil || strings.TrimSpace(string(out)) != ".git" {
		t.Fatalf("git dir = %q, %v, want the repository's own", out, err)
	}
}

// TestMainReportsGitFailure runs main in a child whose git always fails: main
// clears the git variables before anything else, exits 1, and the printed and
// recorded error carries git's own reason, which its exit status leaves out.
func TestMainReportsGitFailure(t *testing.T) {
	if out := os.Getenv("CHECK_TEST_MAIN_EVIDENCE"); out != "" {
		os.Args = []string{"check", "-jobs", "-1", "-evidence-out", out}
		main()
		return
	}
	if runtime.GOOS == "windows" {
		t.Skip("the fake git is a shell script")
	}
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "git"), []byte("#!/bin/sh\necho 'license not accepted' >&2\nexit 69\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	evidence := filepath.Join(dir, "ev.json")
	cmd := exec.Command(exe, "-test.run=^TestMainReportsGitFailure$")
	cmd.Env = append(os.Environ(), "PATH="+dir, "CHECK_TEST_MAIN_EVIDENCE="+evidence)
	out, err := cmd.CombinedOutput()
	var exit *exec.ExitError
	if !errors.As(err, &exit) || exit.ExitCode() != 1 {
		t.Fatalf("main: %v, want exit status 1\n%s", err, out)
	}
	const want = "containmentinv: git rev-parse --local-env-vars: exit status 69: license not accepted"
	if got := string(out); got != "containment check: "+want+"\n" {
		t.Errorf("output = %q, want only %q", got, want)
	}
	if got := readEvidence(t, evidence); !slices.Equal(got.Failures, []string{want}) {
		t.Errorf("evidence failures = %q, want %q", got.Failures, want)
	}
}
