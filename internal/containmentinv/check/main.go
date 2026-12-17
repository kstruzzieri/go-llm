// Command check is the #452 execution checker. It runs every ref mandatory on
// one inventory profile, one `go test -count=1 -json` per package, decides
// each run from its complete output and exit status with
// containmentinv.DecideRun, and writes the source-bound evidence JSON, on
// failure too, with a failures list. Its success line names the evidence's
// tree, commit and source digest, so a run whose evidence file is discarded
// (the pre-push container) still shows them. Run it from the module root, as
// scripts/ci-local and the CI workflows do.
package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/kstruzzieri/go-llm/internal/containmentinv"
	"golang.org/x/sync/errgroup"
)

func main() {
	inventory := flag.String("inventory", "", "inventory JSON (docs/security/containment-inventory.json)")
	profile := flag.String("profile", "", "inventory profile to run")
	evidenceOut := flag.String("evidence-out", "", "evidence JSON path; stdout when empty")
	jobs := flag.Int("jobs", 0, "package runs at once; 0 picks the profile's default")
	flag.Parse()
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	ev := containmentinv.Evidence{Profile: *profile, Commit: "unknown", Dirty: true}
	err := unsetGitLocation(ctx)
	if err == nil {
		ev, err = check(ctx, *inventory, *profile, resolveJobs(*jobs, *profile), goTest)
	}
	stop()
	os.Exit(report(os.Stderr, ev, err, *evidenceOut))
}

// report writes the evidence, on failure too, and returns the exit status. A
// failed check and a failed evidence write are each printed.
func report(w io.Writer, ev containmentinv.Evidence, err error, evidenceOut string) int {
	if err != nil {
		appendFailure(&ev, err.Error())
	}
	werr := writeEvidence(ev, evidenceOut)
	for _, e := range []error{err, werr} {
		if e != nil {
			_, _ = fmt.Fprintf(w, "containment check: %v\n", e)
		}
	}
	if err != nil || werr != nil {
		return 1
	}
	_, _ = fmt.Fprintf(w, "containment check: %s %d leaves passed (tree %s commit %s source_digest %s)\n",
		ev.Profile, len(ev.Executed), orNone(ev.Tree), orNone(ev.Commit), orNone(ev.SourceDigest))
	return 0
}

// singleLine normalizes CR/LF so every evidence failure entry stays one line.
var singleLine = strings.NewReplacer("\r\n", " ", "\r", " ", "\n", " ")

func appendFailure(ev *containmentinv.Evidence, msg string) {
	ev.Failures = append(ev.Failures, singleLine.Replace(msg))
}

// orNone prints an empty identity field, such as a manual run's tree, as none.
func orNone(s string) string {
	if s == "" {
		return "none"
	}
	return s
}

// resolveJobs turns -jobs 0 into the profile's default: two for the host
// profiles, which run six or seven packages, one for every other.
func resolveJobs(jobs int, profile string) int {
	if jobs != 0 {
		return jobs
	}
	switch profile {
	case "linux-host", "darwin-host":
		return 2
	}
	return 1
}

// unsetGitLocation drops the variables that point git at another repository,
// so the source identity and every package run use the folder they name.
func unsetGitLocation(ctx context.Context) error {
	var stderr bytes.Buffer
	cmd := exec.CommandContext(ctx, "git", "rev-parse", "--local-env-vars")
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return fmt.Errorf("containmentinv: git rev-parse --local-env-vars: %w: %s", err, strings.TrimSpace(stderr.String()))
	}
	for _, name := range strings.Fields(string(out)) {
		if err := os.Unsetenv(name); err != nil {
			return fmt.Errorf("containmentinv: unset %s: %w", name, err)
		}
	}
	return nil
}

func check(ctx context.Context, invPath, profile string, jobs int, run pkgRunner) (containmentinv.Evidence, error) {
	// Until the source identity is bound, failure evidence is a manual run's.
	ev := containmentinv.Evidence{Profile: profile, Commit: "unknown", Dirty: true}
	if jobs < 1 {
		return ev, fmt.Errorf("-jobs must not be negative")
	}
	data, err := os.ReadFile(invPath)
	if err != nil {
		return ev, fmt.Errorf("containmentinv: read inventory: %w", err)
	}
	inv, err := containmentinv.Parse(data, invPath) // the bytes inventory_digest names
	if err != nil {
		return ev, err
	}
	runs, err := containmentinv.PlanRuns(inv, profile)
	if err != nil {
		return ev, err
	}
	p := inv.Profiles[slices.IndexFunc(inv.Profiles, func(p containmentinv.Profile) bool { return p.Name == profile })]
	if _, err := time.ParseDuration(p.Timeout); err != nil {
		return ev, fmt.Errorf("profile %s: timeout: %w", profile, err)
	}
	id, err := containmentinv.SourceIdentity(os.Getenv, ".")
	if err != nil {
		return ev, err
	}
	ev = containmentinv.WithProfile(id, p)
	sum := sha256.Sum256(data)
	ev.InventoryDigest = hex.EncodeToString(sum[:])
	ev.Flags = []string{"-count=1", "-json", "-timeout", p.Timeout}
	if p.Race {
		ev.Flags = append(ev.Flags, "-race")
	}
	if len(p.Tags) > 0 {
		ev.Flags = append(ev.Flags, "-tags", strings.Join(p.Tags, ","))
	}
	if err := containmentinv.RequireClean(ev); err != nil {
		return ev, err // CI and hook evidence is clean or absent; a manual run stays dirty
	}

	type result struct {
		out      []byte
		err      error
		finished bool // false: never started, or killed by the cancellation
	}
	results := make([]result, len(runs))
	var g errgroup.Group // no shared context: one failed package never stops the rest
	g.SetLimit(jobs)
	for i, r := range runs {
		g.Go(func() error {
			if ctx.Err() != nil {
				return nil // SetLimit may have held this run back until after the cancel
			}
			out, err := run(ctx, ev.Flags, r)
			results[i] = result{out, err, err == nil || ctx.Err() == nil}
			return nil
		})
	}
	_ = g.Wait()

	// Plan order is sorted by package, then leaf, so ev.Executed is too.
	failed, interrupted := 0, 0
	for i, r := range runs {
		res := results[i]
		if !res.finished {
			interrupted++
			continue
		}
		executed, errs := containmentinv.DecideRun(res.out, res.err, r.Leaves, p.AllowedSkips)
		if len(errs) > 0 {
			failed++
			if events, decodeErr := containmentinv.DecodeEvents(res.out); decodeErr != nil {
				// Not a complete test stream (a build failure, a text
				// line): show it as captured.
				_, _ = os.Stderr.Write(res.out)
			} else {
				failureOutput(os.Stderr, events)
			}
			for _, err := range errs {
				_, _ = fmt.Fprintf(os.Stderr, "containment check: %s: %v\n", r.Package, err)
				appendFailure(&ev, r.Package+": "+err.Error())
			}
			continue
		}
		for _, leaf := range executed {
			ev.Executed = append(ev.Executed, r.Package+" "+leaf)
		}
	}
	switch {
	case interrupted > 0:
		return ev, fmt.Errorf("profile %s: %d of %d package runs failed, %d not finished: %w", profile, failed, len(runs), interrupted, ctx.Err())
	case failed > 0:
		return ev, fmt.Errorf("profile %s: %d of %d package runs failed", profile, failed, len(runs))
	}
	return ev, nil
}

// pkgRunner runs one package and returns its complete stdout. Runs share flags
// and r's slices, so a runner must not modify them.
type pkgRunner func(ctx context.Context, flags []string, r containmentinv.PackageRun) ([]byte, error)

// goTest is the real pkgRunner. stderr stays live: under -json, go test puts
// build and test output on stdout, so stderr carries only the go command's own
// messages.
func goTest(ctx context.Context, flags []string, r containmentinv.PackageRun) ([]byte, error) {
	cmd := exec.CommandContext(ctx, "go", slices.Concat([]string{"test"}, flags, []string{"-run", r.Pattern, r.Package})...)
	cmd.Stderr = os.Stderr
	cmd.WaitDelay = 10 * time.Second // a test binary holding stdout open past cancellation
	return cmd.Output()
}

// failureOutput prints the build output, and the output of the package and
// of every failed test.
func failureOutput(w io.Writer, events []containmentinv.TestEvent) {
	failed := map[string]bool{"": true}
	for _, e := range events {
		if e.Action == "fail" {
			failed[e.Test] = true
		}
	}
	for _, e := range events {
		if e.Action == "build-output" || e.Action == "output" && failed[e.Test] {
			_, _ = io.WriteString(w, e.Output)
		}
	}
}

func writeEvidence(ev containmentinv.Evidence, path string) error {
	data, err := json.MarshalIndent(ev, "", "  ")
	if err != nil {
		return fmt.Errorf("containmentinv: encode evidence: %w", err)
	}
	data = append(data, '\n')
	if path == "" {
		_, err = os.Stdout.Write(data)
	} else {
		err = os.WriteFile(path, data, 0o644)
	}
	if err != nil {
		return fmt.Errorf("containmentinv: write evidence: %w", err)
	}
	return nil
}
