package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kstruzzieri/go-llm/agent"
	agenttools "github.com/kstruzzieri/go-llm/agent/tools"
	"github.com/kstruzzieri/go-llm/analysis"
	"github.com/kstruzzieri/go-llm/config"
	"github.com/kstruzzieri/go-llm/conversation"
	golemruntime "github.com/kstruzzieri/go-llm/golem"
	"github.com/kstruzzieri/go-llm/internal/golemmeta"
	"github.com/kstruzzieri/go-llm/internal/providerbootstrap"
	"github.com/kstruzzieri/go-llm/provider"
	"github.com/kstruzzieri/go-llm/recipe"
)

func initReviewTestRepo(t *testing.T) string {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not available")
	}
	dir := t.TempDir()
	if resolved, err := filepath.EvalSymlinks(dir); err == nil {
		dir = resolved
	}
	runGit := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=Test",
			"GIT_AUTHOR_EMAIL=test@example.com",
			"GIT_COMMITTER_NAME=Test",
			"GIT_COMMITTER_EMAIL=test@example.com",
			"GIT_CONFIG_NOSYSTEM=1",
			"GIT_CONFIG_GLOBAL=/dev/null",
		)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v failed: %v\n%s", args, err, out)
		}
	}
	runGit("init", "-b", "main")
	if err := os.WriteFile(filepath.Join(dir, "main.go"), []byte("package main\n\nfunc add(a, b int) int { return a + b }\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	runGit("add", "main.go")
	runGit("commit", "-m", "initial")
	return dir
}

func sampleValidReviewJSON(findings []map[string]any, missing []string, stated string) string {
	if findings == nil {
		findings = []map[string]any{}
	}
	if missing == nil {
		missing = []string{}
	}
	doc := map[string]any{
		"summary":         "Reviewed change",
		"findings":        findings,
		"missing_context": missing,
		"stated_verdict":  stated,
	}
	b, err := json.Marshal(doc)
	if err != nil {
		panic(err)
	}
	return string(b)
}

type reviewTestHarness struct {
	sess      *replSession
	srv       *mockLLMServer
	mu        sync.Mutex
	chatReqs  []map[string]any
	chatRaw   []string
	rawBodies []string
}

func newReviewTestHarness(t *testing.T, root string, caps []string, reply string, extraModels map[string]config.ModelConfig, reviewDefault string) *reviewTestHarness {
	t.Helper()
	srv := newMockLLMServer(t, nil, []string{"rev-model"}, reply)
	h := &reviewTestHarness{srv: srv}
	srv.onChat = func(r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		r.Body = io.NopCloser(bytes.NewReader(body))
		var decoded map[string]any
		_ = json.Unmarshal(body, &decoded)
		h.mu.Lock()
		h.chatReqs = append(h.chatReqs, decoded)
		h.rawBodies = append(h.rawBodies, string(body))
		h.mu.Unlock()
	}

	if len(caps) == 0 {
		caps = []string{"chat", "stream", "tool_call"}
	}
	models := map[string]config.ModelConfig{
		"agent": {
			Name:          "rev-model",
			Provider:      "local",
			Capabilities:  caps,
			ContextWindow: 32768,
		},
	}
	for k, v := range extraModels {
		models[k] = v
	}
	defaults := map[string]string{"agent": "agent", "chat": "agent"}
	if reviewDefault != "" {
		defaults[config.UseCaseCodeReview] = reviewDefault
	}
	cfg := &config.Config{
		Providers: map[string]config.ProviderConfig{
			"local": {APIFormat: "openai-compat", BaseURL: srv.url()},
		},
		Models:   models,
		Defaults: defaults,
	}
	activeRoute, err := providerbootstrap.PlanAgentRoute(cfg)
	if err != nil {
		t.Fatalf("PlanAgentRoute: %v", err)
	}
	eff, err := providerbootstrap.Materialize(cfg, "", "", "")
	if err != nil {
		t.Fatalf("Materialize: %v", err)
	}
	planOpts := providerbootstrap.PlanOptions{}
	netPlan, err := providerbootstrap.BuildNetworkPlan(eff, []providerbootstrap.PlannedRoute{activeRoute}, planOpts)
	if err != nil {
		t.Fatalf("BuildNetworkPlan: %v", err)
	}
	gate := provider.NewDestinationGate()
	adm, err := newDestinationAdmission(destinationAdmissionConfig{
		Gate:        gate,
		Edges:       netPlan.Edges,
		Interactive: false,
		Out:         io.Discard,
	})
	if err != nil {
		t.Fatalf("newDestinationAdmission: %v", err)
	}
	if err := adm.ensure(t.Context()); err != nil {
		t.Fatalf("adm.ensure: %v", err)
	}
	bundle, err := providerbootstrap.New(t.Context(), providerbootstrap.Options{
		Config:          cfg,
		DestinationGate: gate,
		ActiveProviders: netPlan.ActiveProviders,
	})
	if err != nil {
		t.Fatalf("providerbootstrap.New: %v", err)
	}
	t.Cleanup(func() { _ = bundle.Close() })

	ws, err := agenttools.NewWorkspace(root)
	if err != nil {
		t.Fatalf("NewWorkspace: %v", err)
	}
	fileTools := agenttools.NewFileToolsForWorkspace(ws)
	orch := agent.New(newCodeReviewModelCaller(&replSession{}, io.Discard, codeReviewOptions{}), agent.ContextManager{})
	rt, err := golemruntime.New(t.Context(), golemruntime.Options{
		Root:         root,
		Profile:      golemruntime.ProfileTrusted,
		Tools:        agenttools.NewGitReadTools(ws),
		Orchestrator: orch,
	})
	if err != nil {
		t.Fatalf("golem.New: %v", err)
	}
	t.Cleanup(func() { _ = rt.Close() })

	h.sess = &replSession{
		profile:          golemruntime.ProfileTrusted,
		root:             root,
		mentionWorkspace: ws,
		runtime:          rt,
		orch:             orch,
		destAdmission:    adm,
		tools:            append(slices.Clone(fileTools), agenttools.NewGitReadTools(ws)...),
		readToolCount:    len(fileTools),
		maxSteps:         16,
		clock:            func() time.Time { return time.Date(2026, 12, 29, 12, 0, 0, 0, time.UTC) },
		selection: modelSelection{
			effective: bundle.Effective,
			models:    bundle.Models,
			router:    bundle.Router,
			planOpts:  planOpts,
		},
	}
	return h
}

func TestParseReviewArgs(t *testing.T) {
	tests := []struct {
		name    string
		line    string
		want    reviewArgs
		wantErr string
	}{
		{name: "bare", line: "/review", want: reviewArgs{}},
		{name: "target", line: "/review HEAD~1..HEAD", want: reviewArgs{target: "HEAD~1..HEAD"}},
		{name: "with consultant", line: "/review --with claude main..HEAD", want: reviewArgs{consultant: "claude", target: "main..HEAD"}},
		{name: "with equals", line: "/review --with=claude --no-self-review HEAD", want: reviewArgs{consultant: "claude", noSelfReview: true, target: "HEAD"}},
		{name: "no-self-review only", line: "/review --no-self-review", want: reviewArgs{noSelfReview: true}},
		{name: "leading dash ext-diff", line: "/review --ext-diff", wantErr: "starting with \"-\""},
		{name: "leading dash output", line: "/review --output=/tmp/evil", wantErr: "starting with \"-\""},
		{name: "leading dash short flag", line: "/review -p", wantErr: "starting with \"-\""},
		{name: "double dash smuggle", line: "/review -- --ext-diff", wantErr: "starting with \"-\""},
		{name: "missing with arg", line: "/review --with", wantErr: "--with requires a consultant name"},
		{name: "with dash arg", line: "/review --with --no-self-review", wantErr: "--with requires a consultant name"},
		{name: "duplicate with", line: "/review --with a --with b", wantErr: "duplicate --with"},
		{name: "duplicate no-self-review", line: "/review --no-self-review --no-self-review", wantErr: "duplicate --no-self-review"},
		{name: "too many targets", line: "/review HEAD main", wantErr: "too many arguments"},
		{name: "control char in target", line: "/review foo\x1bbar", wantErr: "control characters"},
		{name: "invalid utf8", line: "/review " + string([]byte{0xff}), wantErr: "not valid UTF-8"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := parseReviewArgs(tc.line)
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("parseReviewArgs(%q) = (%+v, %v), want error containing %q", tc.line, got, err, tc.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("parseReviewArgs(%q) unexpected error: %v", tc.line, err)
			}
			if got != tc.want {
				t.Fatalf("parseReviewArgs(%q) = %+v, want %+v", tc.line, got, tc.want)
			}
		})
	}
}

func TestParseReviewLocationAndOverlap(t *testing.T) {
	tests := []struct {
		raw       string
		wantPath  string
		wantLines bool
		wantStart int
		wantEnd   int
	}{
		{"cmd/golem/review.go:42", "cmd/golem/review.go", true, 42, 42},
		{"./cmd/golem/review.go:42-50", "cmd/golem/review.go", true, 42, 50},
		{`cmd\golem\review.go:50-42`, "cmd/golem/review.go", true, 42, 50},
		{"cmd/golem/../golem/review.go:42..48", "cmd/golem/review.go", true, 42, 48},
		{"cmd/golem/review.go:42:10", "cmd/golem/review.go", true, 42, 42},
		{"cmd/golem/review.go:42:10-48:5", "cmd/golem/review.go", true, 42, 48},
		{"cmd/golem/review.go#L10-L20", "cmd/golem/review.go", true, 10, 20},
		{"cmd/golem/review.go (lines 12-18)", "cmd/golem/review.go", true, 12, 18},
		{"./cmd/golem/review.go", "cmd/golem/review.go", false, 0, 0},
	}
	for _, tc := range tests {
		got := parseReviewLocation(tc.raw)
		if !got.valid || got.path != tc.wantPath || got.hasLines != tc.wantLines || got.startLine != tc.wantStart || got.endLine != tc.wantEnd {
			t.Errorf("parseReviewLocation(%q) = %+v, want path=%q lines=%v [%d,%d]",
				tc.raw, got, tc.wantPath, tc.wantLines, tc.wantStart, tc.wantEnd)
		}
	}

	if !locationsOverlap(parseReviewLocation("a/b.go:10-20"), parseReviewLocation("./a/b.go:20-25")) {
		t.Fatal("expected boundary overlap [10,20] and [20,25] to match")
	}
	if locationsOverlap(parseReviewLocation("a/b.go:10-19"), parseReviewLocation("a/b.go:20-25")) {
		t.Fatal("disjoint intervals [10,19] and [20,25] must not match")
	}
	if !locationsOverlap(parseReviewLocation("a/b.go"), parseReviewLocation("./a/b.go")) {
		t.Fatal("file-only must match file-only on same canonical file")
	}
	if locationsOverlap(parseReviewLocation("a/b.go"), parseReviewLocation("a/b.go:10")) {
		t.Fatal("file-only must not match line-ranged finding")
	}
	if locationsOverlap(parseReviewLocation("a/b.go:10"), parseReviewLocation("a/c.go:10")) {
		t.Fatal("different files must not match")
	}
}

func TestCompareReviewReportsDeterministicBuckets(t *testing.T) {
	t.Run("cited by both, local only, consultant only", func(t *testing.T) {
		local := &analysis.ReviewReport{
			Target:  "HEAD",
			Verdict: analysis.VerdictBlock,
			Findings: []analysis.ReviewFinding{
				{ID: "F1", Severity: analysis.SeverityHigh, Location: "./pkg/auth.go:10-20", WhyItMatters: "nil deref", SuggestedFix: "check nil", Evidence: analysis.EvidenceCited},
				{ID: "F2", Severity: analysis.SeverityMedium, Location: "pkg/local.go:55", WhyItMatters: "local issue", SuggestedFix: "fix local", Evidence: analysis.EvidenceInferred},
				{ID: "F3", Severity: analysis.SeverityLow, Location: "README.md", WhyItMatters: "missing note", SuggestedFix: "document", Evidence: analysis.EvidenceInferred},
			},
		}
		consult := &analysis.ReviewReport{
			Target:  "HEAD",
			Verdict: analysis.VerdictBlock,
			Findings: []analysis.ReviewFinding{
				{ID: "C1", Severity: analysis.SeverityHigh, Location: "pkg/auth.go#L18-L25", WhyItMatters: "race condition", SuggestedFix: "add mutex", Evidence: analysis.EvidenceCited},
				{ID: "C2", Severity: analysis.SeverityMedium, Location: "pkg/other.go:90", WhyItMatters: "consultant issue", SuggestedFix: "fix other", Evidence: analysis.EvidenceCited},
				{ID: "C3", Severity: analysis.SeverityLow, Location: "./README.md", WhyItMatters: "doc typo", SuggestedFix: "correct typo", Evidence: analysis.EvidenceCited},
			},
		}
		cmp := compareReviewReports(local, consult)
		if len(cmp.CitedByBoth) != 2 {
			t.Fatalf("CitedByBoth = %d, want 2: %+v", len(cmp.CitedByBoth), cmp.CitedByBoth)
		}
		if cmp.CitedByBoth[0].Path != "README.md" || cmp.CitedByBoth[1].Path != "pkg/auth.go" {
			t.Fatalf("CitedByBoth paths = [%s, %s], want [README.md, pkg/auth.go]", cmp.CitedByBoth[0].Path, cmp.CitedByBoth[1].Path)
		}
		if len(cmp.LocalOnly) != 1 || cmp.LocalOnly[0].ID != "F2" {
			t.Fatalf("LocalOnly = %+v, want [F2]", cmp.LocalOnly)
		}
		if len(cmp.ConsultantOnly) != 1 || cmp.ConsultantOnly[0].ID != "C2" {
			t.Fatalf("ConsultantOnly = %+v, want [C2]", cmp.ConsultantOnly)
		}

		rendered := formatComparisonReviewOutput(local, "", "claude", "opus", consult, cmp)
		if !strings.Contains(rendered, "location overlap only") || !strings.Contains(rendered, "may describe different issues") {
			t.Fatalf("comparison output must state location-only semantics:\n%s", rendered)
		}
		if strings.Contains(strings.ToLower(rendered), "same defect") {
			t.Fatalf("comparison output must never claim overlapping locations are the same defect:\n%s", rendered)
		}
	})

	t.Run("zero findings on both sides", func(t *testing.T) {
		local := &analysis.ReviewReport{Target: "HEAD", Verdict: analysis.VerdictApprove}
		consult := &analysis.ReviewReport{Target: "HEAD", Verdict: analysis.VerdictApprove}
		cmp := compareReviewReports(local, consult)
		if len(cmp.CitedByBoth) != 0 || len(cmp.LocalOnly) != 0 || len(cmp.ConsultantOnly) != 0 {
			t.Fatalf("expected empty buckets, got %+v", cmp)
		}
		rendered := formatComparisonReviewOutput(local, "", "claude", "opus", consult, cmp)
		if strings.Count(rendered, "- none\n") != 3 {
			t.Fatalf("expected 3 '- none' bucket lines:\n%s", rendered)
		}
	})
}

func TestCollectReviewDiff_HostParityAndScreening(t *testing.T) {
	dir := initReviewTestRepo(t)
	// Modify tracked file with a synthetic secret-shaped token and add a .env credential file.
	secretToken := "ghp_" + strings.Repeat("A", 36)
	if err := os.WriteFile(filepath.Join(dir, "main.go"), []byte("package main\n\nconst tok = \""+secretToken+"\"\nfunc add(a, b int) int { return a + b + 1 }\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, ".env"), []byte("API_KEY=supersecretvalue12345\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	// Stage .env as well so it appears in git diff HEAD, verifying StripCredentialDiffSections.
	cmd := exec.Command("git", "add", ".env")
	cmd.Dir = dir
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git add .env: %v\n%s", err, out)
	}

	ws, err := agenttools.NewWorkspace(dir)
	if err != nil {
		t.Fatal(err)
	}

	// Verify Inspect, native -sandbox, and Trusted (host) produce identical host-collected diff.
	modes := []struct {
		name    string
		profile golemruntime.Profile
		sandbox agenttools.SandboxConfig
	}{
		{"Inspect", golemruntime.ProfileInspect, agenttools.SandboxConfig{}},
		{"NativeSandbox", golemruntime.ProfileTrusted, agenttools.SandboxConfig{Runtime: agenttools.SandboxRuntimeSeatbelt}},
		{"TrustedHost", golemruntime.ProfileTrusted, agenttools.SandboxConfig{}},
	}
	var firstDiff string
	for _, m := range modes {
		t.Run(m.name, func(t *testing.T) {
			sess := &replSession{profile: m.profile, sandbox: m.sandbox, root: dir, mentionWorkspace: ws}
			got, err := collectReviewDiff(t.Context(), sess, "")
			if err != nil {
				t.Fatalf("collectReviewDiff(%s): %v", m.name, err)
			}
			if !strings.Contains(got.diff, "return a + b + 1") {
				t.Fatalf("diff missing main.go change:\n%s", got.diff)
			}
			if strings.Contains(got.diff, "supersecretvalue12345") {
				t.Fatalf("diff leaked .env credential content:\n%s", got.diff)
			}
			if !strings.Contains(got.diff, mentionWithheldDiffLine) {
				t.Fatalf("diff missing credential withheld placeholder:\n%s", got.diff)
			}
			if strings.Contains(got.diff, secretToken) {
				t.Fatalf("diff leaked synthetic GitHub token:\n%s", got.diff)
			}
			if got.redactedSpans == 0 {
				t.Fatalf("expected redactedSpans > 0 for synthetic secret token")
			}
			if firstDiff == "" {
				firstDiff = got.diff
			} else if got.diff != firstDiff {
				t.Fatalf("diff mismatch across %s parity mode:\ngot:\n%s\nwant:\n%s", m.name, got.diff, firstDiff)
			}
		})
	}

	// Configured credential matcher refuses diff outright.
	sessSecret := &replSession{
		root:             dir,
		mentionWorkspace: ws,
		secretMatcher:    func(s string) bool { return strings.Contains(s, "return a + b + 1") },
	}
	if _, err := collectReviewDiff(t.Context(), sessSecret, ""); err == nil || !strings.Contains(err.Error(), "configured credential") {
		t.Fatalf("expected configured credential refusal, got %v", err)
	}

	// Leading-dash target rejected defensively.
	if _, err := collectReviewDiff(t.Context(), &replSession{root: dir}, "--ext-diff"); err == nil || !strings.Contains(err.Error(), "starting with \"-\"") {
		t.Fatalf("expected leading-dash refusal, got %v", err)
	}

	// Clean repository returns errReviewEmptyTarget.
	cleanDir := initReviewTestRepo(t)
	if _, err := collectReviewDiff(t.Context(), &replSession{root: cleanDir}, ""); !errors.Is(err, errReviewEmptyTarget) {
		t.Fatalf("clean repo err = %v, want errReviewEmptyTarget", err)
	}
	// Explicit `/review HEAD` on clean repo inspects the HEAD commit patch.
	gotHead, err := collectReviewDiff(t.Context(), &replSession{root: cleanDir}, "HEAD")
	if err != nil {
		t.Fatalf("collectReviewDiff(HEAD) on clean repo: %v", err)
	}
	if !strings.Contains(gotHead.diff, "func add(a, b int)") {
		t.Fatalf("HEAD diff missing initial commit content:\n%s", gotHead.diff)
	}
}

func TestCollectReviewDiffExplicitTargets(t *testing.T) {
	dir := initReviewTestRepo(t)
	sess := &replSession{root: dir}
	for _, name := range []string{"old.go", "file..go", "unchanged.go"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("// "+name+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	git(t, dir, "add", ".")
	git(t, dir, "commit", "-m", "add target fixtures")
	git(t, dir, "rm", "main.go")
	git(t, dir, "mv", "old.go", "new.go")
	if err := os.WriteFile(filepath.Join(dir, "file..go"), []byte("// changed\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct{ target, want string }{
		{"main.go", "-func add("},
		{"old.go", "-// old.go"},
		{"new.go", "+// old.go"},
		{"file..go", "+// changed"},
		{"HEAD~1..HEAD", "+// file..go"},
		{"HEAD~1...HEAD", "+// file..go"},
	} {
		t.Run(tc.target, func(t *testing.T) {
			got, err := collectReviewDiff(t.Context(), sess, tc.target)
			if err != nil || !strings.Contains(got.diff, tc.want) {
				t.Fatalf("target %q: want patch containing %q, got %q, err %v", tc.target, tc.want, got.diff, err)
			}
		})
	}
	if _, err := collectReviewDiff(t.Context(), sess, "unchanged.go"); !errors.Is(err, errReviewEmptyTarget) {
		t.Fatalf("unchanged tracked file: got %v, want empty target", err)
	}
	for _, target := range []string{"missing.go", "missing..HEAD", "../file..go", ".env"} {
		var refusal *reviewRefusalError
		if _, err := collectReviewDiff(t.Context(), sess, target); !errors.As(err, &refusal) {
			t.Errorf("target %q: got %v, want refusal", target, err)
		}
	}
}

func TestCollectReviewDiffUnbornPath(t *testing.T) {
	dir := t.TempDir()
	git(t, dir, "init", "-b", "main")
	if err := os.WriteFile(filepath.Join(dir, "first..go"), []byte("package first\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	git(t, dir, "add", "first..go")
	got, err := collectReviewDiff(t.Context(), &replSession{root: dir}, "first..go")
	if err != nil || !strings.Contains(got.diff, "+package first") {
		t.Fatalf("unborn HEAD: got %q, err %v", got.diff, err)
	}
}

func TestReviewIntentOnlyFromEdits(t *testing.T) {
	dir := initReviewTestRepo(t)
	answer := agent.ModelResult{Response: provider.ChatResponse{Content: "done"}}
	caller := &scriptCaller{responses: []agent.ModelResult{
		answer,
		writeToolCallResponse("w1", "notes.txt", "a change\n"), answer,
		answer,
	}}
	sess, _ := newCheckpointWriteSession(t, caller, dir)
	sess.root = dir
	ws, err := agenttools.NewWorkspace(dir)
	if err != nil {
		t.Fatal(err)
	}
	sess.mentionWorkspace = ws
	const goal = "Write notes about @file:main.go"
	for _, tc := range []struct{ line, want string }{
		{"private chat before edits", ""},
		{goal, goal},
		{"private chat after edits", goal},
		{"/clear", ""},
	} {
		src := newCountingSource(sess, tc.line+"\n")
		if err := runREPL(t.Context(), src, io.Discard, nil, sess); err != nil {
			t.Fatal(err)
		}
		if tc.line == goal && !strings.Contains(sess.lastGoal, "func add(") {
			t.Fatal("expected the authoring turn to include the expanded file")
		}
		if got := resolveReviewIntent(sess); got != tc.want {
			t.Errorf("after %q: review intent = %q, want %q", tc.line, got, tc.want)
		}
	}
}

func TestReviewIntentScreening(t *testing.T) {
	sess := &replSession{}
	const goal = "Update the example"
	sess.reviewIntent = screenReviewIntent(sess, goal)
	if resolveReviewIntent(sess) != goal {
		t.Fatal("missing edit intent")
	}
	sess.secretMatcher = func(s string) bool { return strings.Contains(s, goal) }
	if resolveReviewIntent(sess) != "" {
		t.Fatal("changed profile must recheck the previously captured intent")
	}
	long := strings.Repeat("detail ", reviewIntentMaxBytes)
	if screenReviewIntent(sess, long+goal) != "" {
		t.Fatal("screen the full goal before truncating it")
	}
	token := "ghp_" + strings.Repeat("Q", 36)
	if got := screenReviewIntent(sess, "Fix "+token+" "+long); !strings.HasPrefix(got, "Fix ") ||
		strings.Contains(got, token) || len(got) > reviewIntentMaxBytes {
		t.Fatal("edit intent must be redacted and bounded")
	}
}

func TestReviewZeroHistoryAndProjectContext(t *testing.T) {
	dir := initReviewTestRepo(t)
	if err := os.WriteFile(filepath.Join(dir, "main.go"), []byte("package main\n\nfunc add(a, b int) int { return a - b }\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "AGENTS.md"), []byte("PROJECT_RULE_ALPHA_999\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	validReply := sampleValidReviewJSON([]map[string]any{{
		"id":             "F1",
		"severity":       "high",
		"location":       "main.go:3",
		"why_it_matters": "add subtracts instead of adding",
		"suggested_fix":  "return a + b",
		"evidence":       "observed", // unbacked; must be downgraded by ParseReviewReport(raw, nil)
		"excerpt":        "func add(a, b int) int { return a - b }",
	}}, nil, "block")

	h := newReviewTestHarness(t, dir, []string{"chat", "stream", "tool_call"}, validReply, nil, "")

	// Seed a real SQLite-backed session with prior history messages + durable summary.
	dbPath := filepath.Join(t.TempDir(), "sessions.db")
	sessObj, _, err := openSession(t.Context(), dbPath, "golem:review-test")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = sessObj.Close() })
	conv := conversation.Conversation{
		ID:             sessObj.id,
		DurableSummary: &conversation.DurableSummary{Content: "PRIOR_SUMMARY_SECRET_MARKER", MessageCount: 2},
		Messages: []conversation.Message{
			{Role: "user", Content: "PRIOR_USER_MESSAGE_SECRET_MARKER"},
			{Role: "assistant", Content: "PRIOR_ASSISTANT_MESSAGE_SECRET_MARKER"},
		},
	}
	if _, err := sessObj.store.Save(t.Context(), conv); err != nil {
		t.Fatal(err)
	}
	if _, err := sessObj.switchTo(t.Context(), sessObj.id); err != nil {
		t.Fatal(err)
	}
	sess := h.sess
	sess.session = sessObj
	sess.lastGoal = "PRIOR_CHAT_MARKER"
	sess.reviewIntent = "Ensure add returns the sum of a and b"
	sess.grants = newApprovalGrants()
	snap, err := loadProjectContextSnapshot(t.Context(), dir, os.Getenv)
	if err != nil {
		t.Fatal(err)
	}
	pcState := newProjectContextStateFromSnapshot(dir, snap, false, nil)
	sess.projectContext = &pcState

	// Run 1: PROJECT_CONTEXT NOT trusted yet -> must be omitted, and ZERO prior messages sent.
	var out1 bytes.Buffer
	dispatchSlash(t.Context(), &out1, sess, "/review")
	if sess.advisory == nil {
		t.Fatalf("expected review advisory staged; out:\n%s", out1.String())
	}
	if len(h.chatReqs) != 1 {
		t.Fatalf("expected 1 chat request, got %d", len(h.chatReqs))
	}
	msgs, _ := h.chatReqs[0]["messages"].([]any)
	if len(msgs) != 2 {
		t.Fatalf("wire messages len = %d, want 2 (system + user only): %+v", len(msgs), msgs)
	}
	sysMsg1, _ := msgs[0].(map[string]any)["content"].(string)
	userMsg1, _ := msgs[1].(map[string]any)["content"].(string)
	allText1 := sysMsg1 + "\n" + userMsg1
	for _, forbidden := range []string{
		"PRIOR_CHAT_MARKER",
		"PRIOR_USER_MESSAGE_SECRET_MARKER",
		"PRIOR_ASSISTANT_MESSAGE_SECRET_MARKER",
		"PRIOR_SUMMARY_SECRET_MARKER",
		"PROJECT_RULE_ALPHA_999",
		"<<<PROJECT_CONTEXT",
	} {
		if strings.Contains(allText1, forbidden) {
			t.Fatalf("untrusted review request leaked %q:\n%s", forbidden, allText1)
		}
	}
	if !strings.Contains(userMsg1, "Ensure add returns the sum of a and b") || !strings.Contains(userMsg1, "<<<CHANGE_INTENT") {
		t.Fatalf("review request missing fenced stated intent:\n%s", userMsg1)
	}
	if !strings.Contains(userMsg1, "return a - b") || !strings.Contains(userMsg1, "<<<REVIEW_DIFF") {
		t.Fatalf("review request missing fenced diff:\n%s", userMsg1)
	}
	// Verify unbacked "observed" was downgraded (FormatReviewReport emits "source-cited", not "command-observed").
	if strings.Contains(out1.String(), "evidence: command-observed") {
		t.Fatalf("unbacked observed claim was not downgraded:\n%s", out1.String())
	}
	// Verify session state and authorModels were NOT mutated.
	if len(sess.session.history()) != 2 || len(sess.authorModels) != 0 {
		t.Fatalf("review mutated session state: msgs=%d authors=%v", len(sess.session.history()), sess.authorModels)
	}

	// Run 2: Approve /trust -> PROJECT_CONTEXT MUST now be included, still zero prior history.
	if !sess.projectContext.approve(sess.grants, sess.projectContext.digest) {
		t.Fatal("failed to approve project context")
	}
	var out2 bytes.Buffer
	dispatchSlash(t.Context(), &out2, sess, "/review")
	if len(h.chatReqs) != 2 {
		t.Fatalf("expected 2 chat requests, got %d; out:\n%s", len(h.chatReqs), out2.String())
	}
	msgs2, _ := h.chatReqs[1]["messages"].([]any)
	sysMsg2, _ := msgs2[0].(map[string]any)["content"].(string)
	userMsg2, _ := msgs2[1].(map[string]any)["content"].(string)
	if !strings.Contains(sysMsg2, "PROJECT_RULE_ALPHA_999") || !strings.Contains(sysMsg2, "<<<PROJECT_CONTEXT") {
		t.Fatalf("trusted review request missing approved PROJECT_CONTEXT:\n%s", sysMsg2)
	}
	if strings.Contains(sysMsg2+userMsg2, "PRIOR_USER_MESSAGE_SECRET_MARKER") || strings.Contains(sysMsg2+userMsg2, "PRIOR_SUMMARY_SECRET_MARKER") {
		t.Fatalf("trusted review request leaked prior history:\n%s\n%s", sysMsg2, userMsg2)
	}
}

type fakeMCPReviewTool struct{}

func (fakeMCPReviewTool) Spec() agent.ToolSpec {
	return agent.ToolSpec{Name: "mcp__ext__fetch", Description: "external mcp"}
}
func (fakeMCPReviewTool) Effect() agent.Effect {
	return agent.Effect{Class: agent.Read, Approval: agent.ApprovalAlways}
}
func (fakeMCPReviewTool) Origin() agent.Origin { return agent.OriginForeign }
func (fakeMCPReviewTool) Invoke(context.Context, json.RawMessage) (agent.ToolResult, error) {
	return agent.ToolResult{Content: "mcp"}, nil
}

func TestReviewReadOnlyToolsetAndToolFreeFallback(t *testing.T) {
	dir := initReviewTestRepo(t)
	if err := os.WriteFile(filepath.Join(dir, "main.go"), []byte("package main\n\nfunc add(a, b int) int { return a + b + 2 }\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	ws, err := agenttools.NewWorkspace(dir)
	if err != nil {
		t.Fatal(err)
	}
	fileTools := agenttools.NewFileToolsForWorkspace(ws)

	t.Run("Trusted + /mode auto strips write, exec, MCP, delegate, dispatch, memory", func(t *testing.T) {
		readyRet := newReadyRetrieve()
		t.Cleanup(func() { _ = readyRet.close() })
		dispatchTool, err := agenttools.NewDispatch(&captureCaller{answer: "ok"}, agent.ContextManager{}, fileTools, agenttools.DispatchLimits{})
		if err != nil {
			t.Fatal(err)
		}
		extras := []agent.Tool{
			agenttools.NewWriteFile(ws, nil),
			agenttools.NewEditFile(ws, nil),
			agenttools.NewRunCommand(ws, nil),
			fakeMCPReviewTool{},
			dispatchTool,
			agenttools.MemorySearch{},
			readyRet.liveTool(),
		}
		extras = append(extras, agenttools.NewGitReadTools(ws)...)

		orch := agent.New(&captureCaller{answer: "ok"}, agent.ContextManager{})
		rt, err := golemruntime.New(t.Context(), golemruntime.Options{
			Root:         dir,
			Profile:      golemruntime.ProfileTrusted,
			Tools:        extras,
			Orchestrator: orch,
		})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = rt.Close() })

		sess := &replSession{
			profile:       golemruntime.ProfileTrusted,
			mode:          modeAuto,
			root:          dir,
			runtime:       rt,
			tools:         append(slices.Clone(fileTools), extras...),
			readToolCount: len(fileTools),
			allowWrite:    true,
			allowExec:     true,
			mcpAttached:   true,
		}
		got := selectReviewTools(sess)
		names := make([]string, len(got))
		for i, tool := range got {
			names[i] = tool.Spec().Name
		}
		for _, want := range []string{"read_file", "search", "glob", "list", "git_status", "git_diff", "git_log", "git_show", "retrieve"} {
			if !slices.Contains(names, want) {
				t.Errorf("Trusted host review missing %q; got %v", want, names)
			}
		}
		for _, forbidden := range []string{"write_file", "edit_file", "run_command", "mcp__ext__fetch", "delegate_code", "dispatch", "memory_search", "agent_memory_search"} {
			if slices.Contains(names, forbidden) {
				t.Errorf("Trusted + /mode auto review must NOT mount %q; got %v", forbidden, names)
			}
		}
	})

	t.Run("Inspect and native sandbox mount only 4 workspace reads", func(t *testing.T) {
		orch := agent.New(&captureCaller{answer: "ok"}, agent.ContextManager{})
		rtInspect, err := golemruntime.New(t.Context(), golemruntime.Options{
			Root:         dir,
			Profile:      golemruntime.ProfileInspect,
			Orchestrator: orch,
		})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = rtInspect.Close() })
		sessInspect := &replSession{profile: golemruntime.ProfileInspect, root: dir, runtime: rtInspect}
		namesInspect := orderedToolNames(selectReviewTools(sessInspect))
		if !slices.Equal(namesInspect, []string{"read_file", "search", "glob", "list"}) {
			t.Fatalf("Inspect review tools = %v, want 4 workspace reads", namesInspect)
		}

		// Native sandbox: even if sess.tools had git_* or retrieve, selectReviewTools strips them.
		sessSandbox := &replSession{
			profile: golemruntime.ProfileTrusted,
			sandbox: agenttools.SandboxConfig{Runtime: agenttools.SandboxRuntimeSeatbelt},
			root:    dir,
			tools:   append(slices.Clone(fileTools), agenttools.NewGitReadTools(ws)...),
		}
		namesSandbox := orderedToolNames(selectReviewTools(sessSandbox))
		if !slices.Equal(namesSandbox, []string{"read_file", "search", "glob", "list"}) {
			t.Fatalf("Native sandbox review tools = %v, want 4 workspace reads", namesSandbox)
		}
	})

	t.Run("code-review profile without CapToolCall runs tool-free", func(t *testing.T) {
		reply := sampleValidReviewJSON(nil, nil, "approve")
		h := newReviewTestHarness(t, dir, []string{"chat", "stream"}, reply, nil, "")
		var out bytes.Buffer
		dispatchSlash(t.Context(), &out, h.sess, "/review")
		if h.sess.advisory == nil {
			t.Fatalf("expected tool-free review to succeed; out:\n%s", out.String())
		}
		if len(h.chatReqs) != 1 {
			t.Fatalf("chat requests = %d, want 1", len(h.chatReqs))
		}
		if rawTools, ok := h.chatReqs[0]["tools"]; ok && rawTools != nil {
			if arr, ok := rawTools.([]any); ok && len(arr) > 0 {
				t.Fatalf("expected tool-free wire request when CapToolCall absent, got %d tools", len(arr))
			}
		}
	})
}

func TestReviewSelfReviewNoticeAndStrictRefusal(t *testing.T) {
	dir := initReviewTestRepo(t)
	if err := os.WriteFile(filepath.Join(dir, "main.go"), []byte("package main\n\nfunc add(a, b int) int { return a + b + 3 }\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	reply := sampleValidReviewJSON(nil, nil, "approve")
	h := newReviewTestHarness(t, dir, []string{"chat", "stream", "tool_call"}, reply, nil, "")

	// Mark local/rev-model as the session's authoring model.
	authorKey := provider.ModelKey{Provider: "local", Model: "rev-model"}
	h.sess.authorModels = []provider.ModelIdentity{
		h.sess.identityResolver().IdentityFor(authorKey, ""),
	}

	// Default /review: emits pre-call self-review notice BEFORE HTTP chat arrives.
	var noticeBeforeHTTP atomic.Bool
	var outAllow bytes.Buffer
	origOnChat := h.srv.onChat
	h.srv.onChat = func(r *http.Request) {
		if strings.Contains(outAllow.String(), "review: self-review (local/rev-model authored changes in this session)") {
			noticeBeforeHTTP.Store(true)
		}
		origOnChat(r)
	}
	dispatchSlash(t.Context(), &outAllow, h.sess, "/review")
	if !noticeBeforeHTTP.Load() {
		t.Fatalf("pre-call self-review notice not written before HTTP chat; out:\n%s", outAllow.String())
	}
	if !strings.Contains(outAllow.String(), "authorship: self-review (local/rev-model)") {
		t.Fatalf("output missing self-review authorship label:\n%s", outAllow.String())
	}
	if h.sess.advisory == nil {
		t.Fatalf("expected staged advisory on allowed self-review")
	}

	// Strict /review --no-self-review: fails closed with ZERO HTTP traffic and preserves prior advisory.
	priorAdv := &agent.Advisory{
		Source:  "prior-review",
		Tool:    "golem/review",
		Model:   "local/old",
		Digest:  hex.EncodeToString(sha256.New().Sum(nil)),
		Content: "prior staged content",
		Origin:  agent.OriginModel,
	}
	h.sess.advisory = priorAdv
	h.srv.resetCounts()
	var outRefuse bytes.Buffer
	dispatchSlash(t.Context(), &outRefuse, h.sess, "/review --no-self-review")
	if !strings.Contains(outRefuse.String(), "review refused:") {
		t.Fatalf("expected refusal message, got:\n%s", outRefuse.String())
	}
	if h.srv.totalRequests.Load() != 0 {
		t.Fatalf("strict self-review refusal sent %d HTTP requests, want 0", h.srv.totalRequests.Load())
	}
	if h.sess.advisory != priorAdv {
		t.Fatalf("strict self-review refusal mutated prior advisory: got %+v", h.sess.advisory)
	}
}

func TestReviewAdvisoryStagingFailSafe(t *testing.T) {
	dir := initReviewTestRepo(t)
	if err := os.WriteFile(filepath.Join(dir, "main.go"), []byte("package main\n\nfunc add(a, b int) int { return a + b + 4 }\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	makePrior := func() *agent.Advisory {
		sum := sha256.Sum256([]byte("prior staged advice"))
		return &agent.Advisory{
			Source:  "prior",
			Tool:    "claude 2.1.240",
			Model:   "opus",
			Digest:  hex.EncodeToString(sum[:]),
			Content: "prior staged advice",
			Origin:  agent.OriginModel,
		}
	}

	t.Run("malformed local JSON leaves prior advisory untouched", func(t *testing.T) {
		h := newReviewTestHarness(t, dir, []string{"chat", "stream"}, "not json at all", nil, "")
		prior := makePrior()
		h.sess.advisory = prior
		var out bytes.Buffer
		dispatchSlash(t.Context(), &out, h.sess, "/review")
		if !strings.Contains(out.String(), "review failed:") || !strings.Contains(out.String(), "malformed") {
			t.Fatalf("expected malformed review failure, got:\n%s", out.String())
		}
		if h.sess.advisory != prior {
			t.Fatalf("malformed review replaced prior advisory")
		}
	})

	t.Run("canceled review leaves prior advisory untouched", func(t *testing.T) {
		h := newReviewTestHarness(t, dir, []string{"chat", "stream"}, sampleValidReviewJSON(nil, nil, "approve"), nil, "")
		prior := makePrior()
		h.sess.advisory = prior
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		var out bytes.Buffer
		dispatchSlash(ctx, &out, h.sess, "/review")
		if h.sess.advisory != prior {
			t.Fatalf("canceled review replaced prior advisory")
		}
	})

	t.Run("cancellation during final inspection preserves prior advisory", func(t *testing.T) {
		h := newReviewTestHarness(t, dir, nil, sampleValidReviewJSON(nil, nil, "approve"), nil, "")
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		h.sess.interceptorsOn = true
		h.sess.orch = agent.New(&captureCaller{answer: "ok"}, agent.ContextManager{},
			agent.WithInterceptors(advisoryBlockTestInterceptor{onInspect: cancel}))
		prior := makePrior()
		h.sess.advisory = prior
		var out bytes.Buffer
		dispatchSlash(ctx, &out, h.sess, "/review")
		if ctx.Err() == nil || h.sess.advisory != prior || !strings.Contains(out.String(), "review canceled") ||
			strings.Contains(out.String(), "replaced staged advice") || strings.Contains(out.String(), "staged for the next goal") {
			t.Fatalf("late cancellation must leave the prior slot untouched: %s", out.String())
		}
	})

	t.Run("empty target leaves prior advisory untouched", func(t *testing.T) {
		cleanDir := initReviewTestRepo(t)
		h := newReviewTestHarness(t, cleanDir, []string{"chat", "stream"}, sampleValidReviewJSON(nil, nil, "approve"), nil, "")
		prior := makePrior()
		h.sess.advisory = prior
		var out bytes.Buffer
		dispatchSlash(t.Context(), &out, h.sess, "/review")
		if !strings.Contains(out.String(), "working tree is clean") {
			t.Fatalf("expected clean tree message, got:\n%s", out.String())
		}
		if h.sess.advisory != prior {
			t.Fatalf("empty target replaced prior advisory")
		}
	})

	t.Run("successful local review without -interceptors stages valid advisory", func(t *testing.T) {
		h := newReviewTestHarness(t, dir, []string{"chat", "stream"}, sampleValidReviewJSON(nil, nil, "approve"), nil, "")
		h.sess.interceptorsOn = false
		prior := makePrior()
		h.sess.advisory = prior
		var out bytes.Buffer
		dispatchSlash(t.Context(), &out, h.sess, "/review")
		if h.sess.advisory == nil || h.sess.advisory == prior {
			t.Fatalf("expected new advisory staged; out:\n%s", out.String())
		}
		if err := agent.ValidateAdvisory(h.sess.advisory); err != nil {
			t.Fatalf("staged advisory invalid: %v", err)
		}
		if h.sess.advisory.Source != "review" || h.sess.advisory.Origin != agent.OriginModel {
			t.Fatalf("unexpected staged advisory metadata: %+v", h.sess.advisory)
		}
		if !strings.Contains(out.String(), "replaced staged advice from prior") || !strings.Contains(out.String(), "staged for the next goal") {
			t.Fatalf("missing staging notices:\n%s", out.String())
		}
	})

	t.Run("local review with -interceptors passes advisory through InspectAdvisory", func(t *testing.T) {
		reply := sampleValidReviewJSON([]map[string]any{{
			"id":             "F1",
			"severity":       "medium",
			"location":       "main.go:3",
			"why_it_matters": "ADVISORY_BLOCK_TRIGGER",
			"suggested_fix":  "fix issue",
			"evidence":       "cited",
		}}, nil, "approve")
		h := newReviewTestHarness(t, dir, []string{"chat", "stream"}, reply, nil, "")
		h.sess.interceptorsOn = true
		h.sess.orch = agent.New(&captureCaller{answer: "ok"}, agent.ContextManager{},
			agent.WithInterceptors(advisoryBlockTestInterceptor{needle: "ADVISORY_BLOCK_TRIGGER"}))
		prior := makePrior()
		h.sess.advisory = prior
		var out bytes.Buffer
		dispatchSlash(t.Context(), &out, h.sess, "/review")
		if !strings.Contains(out.String(), "blocked by interceptor policy (review_advisory_rule)") {
			t.Fatalf("expected interceptor block on staged advisory, got:\n%s", out.String())
		}
		if h.sess.advisory != prior {
			t.Fatalf("blocked advisory replaced prior advisory")
		}
	})
}

type advisoryBlockTestInterceptor struct {
	needle    string
	onInspect func()
}

func (advisoryBlockTestInterceptor) Name() string { return "test-advisory-block" }
func (a advisoryBlockTestInterceptor) InspectInput(_ context.Context, in agent.InputInspection) ([]agent.Finding, error) {
	if a.onInspect != nil {
		a.onInspect()
	}
	for _, m := range in.Messages {
		if a.needle != "" && strings.Contains(m.Content, a.needle) {
			return []agent.Finding{{
				Interceptor: "test-advisory-block",
				Rule:        "review_advisory_rule",
				Verdict:     agent.VerdictBlock,
				Risk:        90,
				Target:      agent.TargetMessage,
				StateIndex:  m.StateIndex,
			}}, nil
		}
	}
	return nil, nil
}
func (advisoryBlockTestInterceptor) InspectOutput(context.Context, agent.OutputInspection) ([]agent.Finding, error) {
	return nil, nil
}
func (advisoryBlockTestInterceptor) InspectToolCall(context.Context, agent.ToolCallInspection) ([]agent.Finding, error) {
	return nil, nil
}

func TestReviewCollisionWithRecipeAndWorkspaceSkill(t *testing.T) {
	t.Run("user recipe named review is shadowed and reported", func(t *testing.T) {
		if !golemmeta.IsReservedSlashCommand("review") || !golemmeta.IsReservedSlashCommand("/review") {
			t.Fatal("expected /review in golemmeta.ReservedSlashCommands")
		}
		dir := t.TempDir()
		r := recipe.Recipe{
			Version:     1,
			Name:        "review",
			Description: "Conflicting user recipe",
			Goal:        "Do custom review",
		}
		writeRecipe(t, dir, "review.recipe.json", r)
		sess := &replSession{commandsDir: dir}
		loadRecipes(sess)
		if len(sess.recipes) != 0 {
			t.Fatalf("conflicting recipe named review was loaded: %+v", sess.recipes)
		}
		if len(sess.collisions) != 1 || sess.collisions[0].name != "review" {
			t.Fatalf("expected /review collision, got %+v", sess.collisions)
		}
		reloadOut := slash(t, sess, "/recipes reload")
		if !strings.Contains(reloadOut, "recipes: recipe /review clashes with a built-in command (review.recipe.json)") {
			t.Fatalf("reload output missing /review collision diagnostic:\n%s", reloadOut)
		}
		// Dispatching /review runs built-in /review, never returning recipe goal expansion.
		var out bytes.Buffer
		forced, exit := dispatchSlash(t.Context(), &out, sess, "/review --bad-flag")
		if forced != "" || exit || !strings.Contains(out.String(), "review:") {
			t.Fatalf("dispatchSlash(/review) did not hit built-in: forced=%q exit=%v out=%q", forced, exit, out.String())
		}
	})

	t.Run("workspace skill named review is shadowed and reported", func(t *testing.T) {
		root := t.TempDir()
		skillDir := filepath.Join(root, ".agents", "skills", "review")
		if err := os.MkdirAll(skillDir, 0o700); err != nil {
			t.Fatal(err)
		}
		skillBody := "---\nname: review\ndescription: Custom workspace review skill\n---\nReview the code.\n"
		if err := os.WriteFile(filepath.Join(skillDir, "SKILL.md"), []byte(skillBody), 0o600); err != nil {
			t.Fatal(err)
		}
		snap, err := loadProjectContextSnapshot(t.Context(), root, os.Getenv)
		if err != nil {
			t.Fatalf("loadProjectContextSnapshot: %v", err)
		}
		if len(snap.skillIssues) != 0 {
			t.Fatalf("unexpected skill issues: %+v", snap.skillIssues)
		}
		if len(snap.skills) != 0 {
			t.Fatalf("reserved skill /review must not be runnable: %+v", snap.skills)
		}
		if len(snap.skillCollisions) != 1 || snap.skillCollisions[0].name != "review" || !snap.skillCollisions[0].builtIn {
			t.Fatalf("expected built-in skill collision for review, got %+v", snap.skillCollisions)
		}
		headline := partsText(snap.skillCollisions[0].problem().headline)
		if !strings.Contains(headline, "workspace skill /review clashes with a built-in command") {
			t.Fatalf("unexpected collision headline: %q", headline)
		}
	})
}

func sampleValidReviewJSONWithCriteria(findings []map[string]any, missing []string, criteria []map[string]any, stated string) string {
	if findings == nil {
		findings = []map[string]any{}
	}
	if missing == nil {
		missing = []string{}
	}
	if criteria == nil {
		criteria = []map[string]any{}
	}
	b, err := json.Marshal(map[string]any{
		"summary":         "Structured test review.",
		"findings":        findings,
		"missing_context": missing,
		"criteria":        criteria,
		"stated_verdict":  stated,
	})
	if err != nil {
		panic(err)
	}
	return string(b)
}

func TestReviewRecipeV2CriteriaLifecycleAndScreening(t *testing.T) {
	dir := initReviewTestRepo(t)
	cmdDir := t.TempDir()
	v2Recipe := recipe.Recipe{
		Version:     2,
		Name:        "implement",
		Description: "Implement a scoped change.",
		Goal:        "Update {{inputs.target}} cleanly.",
		Inputs:      []recipe.Input{{Name: "target", Description: "Target symbol"}},
		Criteria: []recipe.Criterion{
			{ID: "ac-1", Text: "Covers {{inputs.target}} with tests."},
			{ID: "ac-2", Text: "Preserves error wrapping."},
		},
	}
	writeRecipe(t, cmdDir, "implement.recipe.json", v2Recipe)

	answer := agent.ModelResult{Response: provider.ChatResponse{Content: "done"}}
	caller := &scriptCaller{responses: []agent.ModelResult{
		// Turn 1: v2 recipe edits notes.txt
		writeToolCallResponse("w1", "notes.txt", "first\n"), answer,
		// Turn 2: chat turn (no edits) -> preserves criteria
		answer,
		// Turn 3: non-recipe goal edits notes.txt -> replaces intent and clears criteria
		writeToolCallResponse("w2", "notes.txt", "second\n"), answer,
		// Turn 4: v2 recipe edits notes.txt again -> restores criteria before /clear
		writeToolCallResponse("w3", "notes.txt", "third\n"), answer,
		// Turn 5: the expanded criterion exceeds the review limit.
		writeToolCallResponse("w4", "notes.txt", "fourth\n"), answer,
	}}
	sess, _ := newCheckpointWriteSession(t, caller, dir)
	sess.root = dir
	sess.commandsDir = cmdDir
	loadRecipes(sess)
	if len(sess.recipes) != 1 {
		t.Fatalf("expected v2 recipe loaded, got recipes=%+v issues=%+v", sess.recipes, sess.recipeIssues)
	}

	runLine := func(line string) {
		t.Helper()
		src := newCountingSource(sess, line+"\n")
		if err := runREPL(t.Context(), src, io.Discard, nil, sess); err != nil {
			t.Fatalf("runREPL(%q): %v", line, err)
		}
	}

	// Turn 1: v2 recipe edits -> expanded criteria saved.
	runLine("/implement parser")
	got := resolveReviewCriteria(sess).items
	if len(got) != 2 || got[0].ID != "ac-1" || got[0].Text != "Covers parser with tests." || got[1].ID != "ac-2" {
		t.Fatalf("after v2 recipe edit: reviewCriteria = %#v, want expanded criteria", got)
	}
	if sess.recipeCriteria != nil {
		t.Fatalf("transient sess.recipeCriteria leaked after turn: %#v", sess.recipeCriteria)
	}

	// Turn 2: non-editing chat turn -> preserves criteria alongside reviewIntent.
	runLine("explain what you changed")
	if got := resolveReviewCriteria(sess).items; len(got) != 2 {
		t.Fatalf("after chat turn: reviewCriteria = %#v, want preserved 2 criteria", got)
	}

	// Turn 3: non-recipe editing turn -> clears criteria.
	runLine("make a follow-up edit")
	if got := resolveReviewCriteria(sess); len(got.items) != 0 || got.refusal != "" {
		t.Fatalf("after non-recipe edit: reviewCriteria = %#v, want nil", got)
	}

	// Turn 4: v2 recipe edit again, then /clear and /new clear criteria.
	runLine("/implement lexer")
	if got := resolveReviewCriteria(sess).items; len(got) != 2 || got[0].Text != "Covers lexer with tests." {
		t.Fatalf("after second v2 recipe edit: reviewCriteria = %#v", got)
	}
	runLine("/clear")
	if got := resolveReviewCriteria(sess); len(got.items) != 0 || got.refusal != "" {
		t.Fatalf("after /clear: reviewCriteria = %#v, want nil", got)
	}

	// Refusals survive checkpoint capture and share the same reset boundaries.
	// /clear dropped the fixture's previous write grant.
	sess.grants.grant(grantScopeFiles, agenttools.WriteClassApprovalKey)
	runLine("/implement " + strings.Repeat("x", reviewCriterionMaxBytes))
	if got := resolveReviewCriteria(sess); got.refusal == "" || len(got.items) != 0 {
		t.Fatal("checkpoint lost the refusal or retained partial criteria")
	}
	runLine("/new")
	if got := resolveReviewCriteria(sess); len(got.items) != 0 || got.refusal != "" {
		t.Fatalf("after /new: reviewCriteria = %#v, want nil", got)
	}

	// Successful /resume clears criteria.
	dbPath := filepath.Join(t.TempDir(), "sessions.db")
	sessObj, _, err := openSession(t.Context(), dbPath, "golem:target-resume")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = sessObj.Close() })
	if _, err := sessObj.store.Save(t.Context(), conversation.Conversation{
		ID:       "golem:saved-other",
		Messages: []conversation.Message{{Role: "user", Content: "hi"}},
	}); err != nil {
		t.Fatal(err)
	}
	sess.session = sessObj
	sess.reviewCriteria.items = []analysis.ReviewCriterion{{ID: "ac-1", Text: "check"}}
	var resumeOut bytes.Buffer
	dispatchSlash(t.Context(), &resumeOut, sess, "/resume golem:saved-other")
	if got := resolveReviewCriteria(sess); len(got.items) != 0 || got.refusal != "" {
		t.Fatalf("after /resume: reviewCriteria = %#v, want nil (out=%q)", got, resumeOut.String())
	}

	// Secret screening parity with TestReviewIntentScreening.
	t.Run("screening configured secrets and generic tokens", func(t *testing.T) {
		s := &replSession{}
		raw := []recipe.Criterion{{ID: "ac-1", Text: "Verify secret handling"}}
		s.reviewCriteria = screenReviewCriteria(s, raw)
		if len(resolveReviewCriteria(s).items) != 1 {
			t.Fatal("expected clean criterion to survive screening")
		}
		// Profile switch introduces a configured secret matching saved criterion.
		s.secretMatcher = func(text string) bool { return strings.Contains(text, "Verify secret") }
		if got := resolveReviewCriteria(s); got.refusal == "" || len(got.items) != 0 {
			t.Fatalf("profile switch must drop matching criteria, got %#v", got)
		}
		// Screen the entire input before applying the byte budget.
		long := strings.Repeat("detail ", reviewCriterionMaxBytes)
		if got := screenReviewCriteria(s, []recipe.Criterion{{ID: "ac-1", Text: long + "Verify secret"}}); got.refusal != reviewCriteriaWithheld || len(got.items) != 0 {
			t.Fatal("full criterion must be screened before size checks")
		}
		s.secretMatcher = nil
		token := "ghp_" + strings.Repeat("Q", 36)
		redacted := screenReviewCriteria(s, []recipe.Criterion{{ID: "ac-1", Text: "Check " + token}}).items
		if len(redacted) != 1 || !strings.HasPrefix(redacted[0].Text, "Check ") ||
			strings.Contains(redacted[0].Text, token) || len(redacted[0].Text) > reviewCriterionMaxBytes {
			t.Fatalf("criterion must be redacted and bounded, got %#v", redacted)
		}
	})

	// Blank expanded criterion text is rejected by invokeRecipe.
	t.Run("blank expanded criterion rejected", func(t *testing.T) {
		blankRecipe := recipe.Recipe{
			Version:     2,
			Name:        "blankcrit",
			Description: "Criterion expands to empty.",
			Goal:        "Do work.",
			Inputs:      []recipe.Input{{Name: "c"}},
			Criteria:    []recipe.Criterion{{ID: "ac-1", Text: "{{inputs.c}}"}},
		}
		var out bytes.Buffer
		s := &replSession{}
		goal := invokeRecipe(&out, s, blankRecipe, `/blankcrit ""`, "/blankcrit")
		if goal != "" || s.recipeCriteria != nil || !strings.Contains(out.String(), "blank") {
			t.Fatalf("expected blank expanded criterion rejection: goal=%q criteria=%#v out=%q", goal, s.recipeCriteria, out.String())
		}
	})
}

func TestReviewRecipeV2CriteriaEndToEnd(t *testing.T) {
	dir := initReviewTestRepo(t)
	if err := os.WriteFile(filepath.Join(dir, "main.go"), []byte("package main\n\nfunc add(a, b int) int { return a - b }\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	criteria := []analysis.ReviewCriterion{
		{ID: "ac-1", Text: "add returns a + b"},
		{ID: "ac-2", Text: "unit tests cover add"},
		{ID: "ac-3", Text: "live integration check passes"},
	}

	t.Run("reports one line per criterion across met, not_met, cannot_tell", func(t *testing.T) {
		reply := sampleValidReviewJSONWithCriteria(nil, nil, []map[string]any{
			{"id": "ac-1", "status": "not_met", "evidence": "main.go:3 returns a - b"},
			{"id": "ac-2", "status": "met", "evidence": "main_test.go covers add"},
			{"id": "ac-3", "status": "cannot_tell", "evidence": "integration suite not in diff"},
		}, "approve")
		h := newReviewTestHarness(t, dir, []string{"chat", "stream"}, reply, nil, "")
		h.sess.reviewCriteria.items = criteria

		var out bytes.Buffer
		dispatchSlash(t.Context(), &out, h.sess, "/review")
		got := out.String()
		for _, want := range []string{
			"derived_verdict: block\n",
			"missing: acceptance evidence for ac-1: not_met — main.go:3 returns a - b\n",
			"loaded: acceptance evidence for ac-2: met — main_test.go covers add\n",
			"missing: acceptance evidence for ac-3: cannot_tell — integration suite not in diff\n",
			"staged for the next goal",
		} {
			if !strings.Contains(got, want) {
				t.Errorf("/review output missing %q:\n%s", want, got)
			}
		}
		if len(h.chatReqs) != 1 {
			t.Fatalf("expected 1 review request, got %d; out:\n%s", len(h.chatReqs), got)
		}
		msgs, _ := h.chatReqs[0]["messages"].([]any)
		userMsg, _ := msgs[1].(map[string]any)["content"].(string)
		if !strings.Contains(userMsg, "<<<ACCEPTANCE_CRITERIA") || !strings.Contains(userMsg, "add returns a + b") {
			t.Fatalf("reviewer prompt missing fenced acceptance criteria:\n%s", userMsg)
		}
	})

	t.Run("cannot_tell without not_met yields needs_human and never approve", func(t *testing.T) {
		reply := sampleValidReviewJSONWithCriteria(nil, nil, []map[string]any{
			{"id": "ac-1", "status": "met", "evidence": "sum implemented"},
			{"id": "ac-2", "status": "met", "evidence": "tests added"},
			{"id": "ac-3", "status": "cannot_tell", "evidence": "no live test run in diff"},
		}, "approve")
		h := newReviewTestHarness(t, dir, []string{"chat", "stream"}, reply, nil, "")
		h.sess.reviewCriteria.items = criteria

		var out bytes.Buffer
		dispatchSlash(t.Context(), &out, h.sess, "/review")
		got := out.String()
		if !strings.Contains(got, "derived_verdict: needs_human\n") {
			t.Fatalf("cannot_tell must yield derived_verdict: needs_human, got:\n%s", got)
		}
		if strings.Contains(got, "derived_verdict: approve\n") {
			t.Fatalf("cannot_tell folded into approve:\n%s", got)
		}
		if !strings.Contains(got, "missing: acceptance evidence for ac-3: cannot_tell — no live test run in diff\n") {
			t.Fatalf("cannot_tell line missing or folded into met:\n%s", got)
		}
	})

	t.Run("malformed criteria response fails loudly and keeps prior advisory", func(t *testing.T) {
		// Missing ac-3 from criteria array -> ErrReviewMalformed.
		reply := sampleValidReviewJSONWithCriteria(nil, nil, []map[string]any{
			{"id": "ac-1", "status": "met", "evidence": "ok"},
			{"id": "ac-2", "status": "met", "evidence": "ok"},
		}, "approve")
		h := newReviewTestHarness(t, dir, []string{"chat", "stream"}, reply, nil, "")
		h.sess.reviewCriteria.items = criteria
		prior := &agent.Advisory{Source: "prior", Content: "keep me"}
		h.sess.advisory = prior

		var out bytes.Buffer
		dispatchSlash(t.Context(), &out, h.sess, "/review")
		if !strings.Contains(out.String(), "review failed: the reviewer's reply was malformed") {
			t.Fatalf("expected malformed error, got:\n%s", out.String())
		}
		if h.sess.advisory != prior {
			t.Fatal("malformed criteria response mutated prior advisory")
		}
	})

	t.Run("profile switch refuses matching criteria before reviewer contact", func(t *testing.T) {
		const secret = "SECRET_CRITERION_TOKEN_853"
		reply := sampleValidReviewJSON(nil, nil, "approve")
		h := newReviewTestHarness(t, dir, []string{"chat", "stream"}, reply, nil, "")
		h.sess.secretMatcher = func(s string) bool { return strings.Contains(s, secret) }
		h.sess.reviewCriteria.items = []analysis.ReviewCriterion{
			{ID: "ac-1", Text: "Ensure " + secret + " is checked"},
		}

		var out bytes.Buffer
		dispatchSlash(t.Context(), &out, h.sess, "/review")
		if len(h.chatReqs) != 0 || !strings.Contains(out.String(), reviewCriteriaWithheld) || strings.Contains(out.String(), secret) {
			t.Fatal("expected a safe refusal without contacting the reviewer")
		}
	})

	t.Run("only complete screened sets can be reviewed", func(t *testing.T) {
		reply := sampleValidReviewJSON(nil, nil, "approve")
		h := newReviewTestHarness(t, dir, []string{"chat", "stream"}, reply, nil, "")
		prior := &agent.Advisory{Source: "prior", Content: "keep me"}
		h.sess.advisory = prior
		full := strings.Repeat("x", reviewCriterionMaxBytes)
		atLimit := []recipe.Criterion{{ID: "a", Text: full}, {ID: "b", Text: full}, {ID: "c", Text: full}, {ID: "d", Text: full}}
		oneByteLeft := slices.Clone(atLimit)
		oneByteLeft[3].Text = full[1:]
		if got := screenReviewCriteria(h.sess, atLimit); got.refusal != "" || len(got.items) != 4 || got.items[3].Text != full {
			t.Fatal("exactly 16 KiB of criteria should survive intact")
		}
		token := "ghp_" + strings.Repeat("Q", 36)
		for _, tc := range []struct {
			name   string
			input  []recipe.Criterion
			reason string
		}{
			{"single oversized criterion", []recipe.Criterion{{ID: "a", Text: full + "!"}}, "exceed the review limit"},
			{"total limit exhausted", append(atLimit, recipe.Criterion{ID: "e", Text: "x"}), "exceed the review limit"},
			{"last criterion would be truncated", append(oneByteLeft, recipe.Criterion{ID: "e", Text: "xx"}), "exceed the review limit"},
			{"generic secret in ID", []recipe.Criterion{{ID: "a", Text: "safe"}, {ID: token, Text: "check"}}, reviewCriteriaWithheld},
		} {
			t.Run(tc.name, func(t *testing.T) {
				h.sess.reviewCriteria = screenReviewCriteria(h.sess, tc.input)
				if len(h.sess.reviewCriteria.items) != 0 {
					t.Fatal("refusal retained criterion data")
				}
				var out bytes.Buffer
				dispatchSlash(t.Context(), &out, h.sess, "/review")
				if !strings.Contains(out.String(), tc.reason) || strings.Contains(out.String(), token) || strings.Contains(out.String(), "approve") {
					t.Fatal("review must safely explain the refusal without a verdict")
				}
				if len(h.chatReqs) != 0 || h.sess.advisory != prior {
					t.Fatal("refused review contacted the model or replaced prior advice")
				}
			})
		}
		var out bytes.Buffer
		dispatchSlash(t.Context(), &out, h.sess, "/clear")
		dispatchSlash(t.Context(), &out, h.sess, "/review")
		if len(h.chatReqs) != 1 || !strings.Contains(out.String(), "derived_verdict: approve") || strings.Contains(h.rawBodies[0], "ACCEPTANCE_CRITERIA") {
			t.Fatal("clear did not restore ordinary review")
		}
	})
}
