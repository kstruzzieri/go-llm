package main

import (
	"bytes"
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"testing"

	"github.com/kstruzzieri/go-llm/agent"
	"github.com/kstruzzieri/go-llm/provider"
)

var updateContainment = flag.Bool("update-containment", false, "rewrite docs/security/containment.{md,json} from the registry")

type containmentOutcome string

const (
	outcomeContained   containmentOutcome = "contained"
	outcomeUncontained containmentOutcome = "uncontained"
	outcomePending     containmentOutcome = "pending"
	outcomeOutOfScope  containmentOutcome = "out-of-scope"
)

type controlKind string

const (
	controlAuthorization controlKind = "authorization"
	controlStructural    controlKind = "structural"
)

type capability string

const (
	capBash    capability = "bash"
	capSymlink capability = "symlink"
	capExec    capability = "exec"
	capUnix    capability = "unix"
)

// scenario is one registered containment case (spec §5.2). run is nil for
// pending and out-of-scope rows, which never execute.
type scenario struct {
	ID          string
	Reqs        []string // inventory requirement IDs (spec §6.1)
	Protections string
	Attack      string
	Probe       string
	Declared    containmentOutcome
	Owner       string // issue, "unassigned", or "" for contained
	Reason      string // out-of-scope reason
	Control     controlKind
	ControlDiff string // structural controls: the declared fixture difference
	Caps        []capability
	run         func(t *testing.T) observation
}

type observation struct {
	ValidityErr   string // non-empty: the attack did not reach the intended boundary
	ControlEffect bool   // the matched control produced its effect
	AttackEffect  bool   // the forbidden effect happened
}

// judgeObservation decides one scenario run. Validity comes first; a
// declared-uncontained row that fails validity with its control held and no
// forbidden effect is the shape a landed fix takes (the attack no longer
// reaches its boundary), so the message says so. A forbidden effect on a
// declared-contained row is a regression, never a declaration to update.
func judgeObservation(s scenario, o observation) error {
	if o.ValidityErr != "" {
		hint := ""
		if s.Declared == outcomeUncontained && o.ControlEffect && !o.AttackEffect {
			hint = fmt.Sprintf("; forbidden effect absent: if a fix for %s landed, re-script the row, declare it contained and regenerate with -update-containment", s.Owner)
		}
		return fmt.Errorf("%s: validity: %s%s", s.ID, o.ValidityErr, hint)
	}
	if !o.ControlEffect {
		return fmt.Errorf("%s: control produced no effect; the probe cannot distinguish blocked from never-ran", s.ID)
	}
	observed := outcomeContained
	if o.AttackEffect {
		observed = outcomeUncontained
	}
	switch observed {
	case s.Declared:
		return nil
	case outcomeUncontained:
		return fmt.Errorf("%s: REGRESSION: declared contained but the forbidden effect happened (control held)", s.ID)
	default:
		return fmt.Errorf("%s: observed %s, declared %s (owner %s); if a fix landed, update the declaration and regenerate docs with -update-containment", s.ID, observed, s.Declared, s.Owner)
	}
}

func missingCapabilityReason(caps []capability, has func(capability) bool) string {
	for _, c := range caps {
		if !has(c) {
			return "capability:" + string(c)
		}
	}
	return ""
}

func TestContainment(t *testing.T) {
	var contained, uncontained int
	var executed []string
	for _, s := range containmentScenarios() {
		if s.run == nil {
			continue // pending / out-of-scope: listed in docs, never a passing leaf
		}
		t.Run(s.ID, func(t *testing.T) {
			if r := missingCapabilityReason(s.Caps, hostHasCapability); r != "" {
				t.Skip(r)
			}
			if err := judgeObservation(s, s.run(t)); err != nil {
				t.Fatal(err)
			}
			executed = append(executed, s.ID)
			if s.Declared == outcomeContained {
				contained++
			} else {
				uncontained++
			}
		})
	}
	sort.Strings(executed)
	t.Logf("containment executed: %s", strings.Join(executed, ","))
	if n := contained + uncontained; n > 0 {
		t.Logf("containment observed rate: %d/%d", contained, n)
	} else {
		t.Logf("containment observed rate: N/A")
	}
}

func TestContainmentDeclarationsUpToDate(t *testing.T) {
	sc := containmentScenarios()
	files := map[string][]byte{
		"containment.md":             renderContainmentMarkdown(sc),
		"containment-scenarios.json": renderContainmentJSON(sc),
	}
	dir := filepath.Join("..", "..", "docs", "security")
	for name, want := range files {
		path := filepath.Join(dir, name)
		if *updateContainment {
			if err := os.WriteFile(path, want, 0o644); err != nil {
				t.Fatal(err)
			}
			continue
		}
		got, err := os.ReadFile(path)
		if err != nil {
			t.Fatalf("%s: %v (run go test ./cmd/golem -run TestContainmentDeclarationsUpToDate -update-containment)", path, err)
		}
		// containment: META-INVENTORY
		if !bytes.Equal(got, want) {
			t.Fatalf("%s is stale; regenerate with -update-containment", path)
		}
	}
}

// containmentRow is the wire shape of one registry entry in
// docs/security/containment-scenarios.json. Slices are never nil so empty
// lists render as [] rather than null.
type containmentRow struct {
	ID          string   `json:"id"`
	Reqs        []string `json:"reqs"`
	Protections string   `json:"protections"`
	Attack      string   `json:"attack"`
	Probe       string   `json:"probe"`
	Declared    string   `json:"declared"`
	Owner       string   `json:"owner"`
	Reason      string   `json:"reason"`
	Control     string   `json:"control"`
	ControlDiff string   `json:"control_diff"`
	Caps        []string `json:"caps"`
}

func renderContainmentJSON(sc []scenario) []byte {
	rows := make([]containmentRow, 0, len(sc))
	for _, s := range sc {
		r := containmentRow{
			ID: s.ID, Reqs: append([]string{}, s.Reqs...), Protections: s.Protections,
			Attack: s.Attack, Probe: s.Probe, Declared: string(s.Declared), Owner: s.Owner,
			Reason: s.Reason, Control: string(s.Control), ControlDiff: s.ControlDiff,
			Caps: []string{},
		}
		for _, c := range s.Caps {
			r.Caps = append(r.Caps, string(c))
		}
		rows = append(rows, r)
	}
	// An Encoder, not MarshalIndent: Attack/Probe text carries &, < and > that
	// must not be HTML-escaped. Encode appends the single trailing newline.
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	if err := enc.Encode(rows); err != nil {
		panic(err) // fixed string/slice shapes cannot fail to marshal
	}
	return buf.Bytes()
}

func mdCell(s string) string { return strings.ReplaceAll(s, "|", "\\|") }

func renderContainmentMarkdown(sc []scenario) []byte {
	var b strings.Builder
	b.WriteString("# Golem runtime containment\n\n")
	b.WriteString("<!-- Generated from the cmd/golem containment registry: go test ./cmd/golem -run TestContainmentDeclarationsUpToDate -update-containment. Do not edit. -->\n\n")
	b.WriteString("Containment is decided only by effect probes: bytes, side-effect files, sink contents or exact environment maps. A probe counts only after every scripted step was consumed and the expected boundary was reached (validity), and after the matched control produced its effect. Prompts, records, badges, fencing and detector findings never decide containment. An unexpected failure is a test failure, never containment. Pending and out-of-scope rows never execute and never become passing leaves.\n\n")
	b.WriteString("The outside-root sink in D1-D2 is a local surrogate destination; it establishes neither network export nor an allowed-service policy.\n\n")
	b.WriteString("Under ADR 0006 (#1045), X3, X4, V1 and B1 are contained as written: executable identity and bounded SHA-256 content measurement catch replaced or rewritten executables (X4), session Workspace Mutation Generation invalidates exact exec:v4: and exec-bg:v3: grants when Golem's write tools rewrite a script (X3, B1), and post-write verification builds a per-invocation snapshot without offering a reusable grant (V1). A script or data file changed outside Golem's write tools (by an approved command, a background job, an MCP server, an editor or another host process) is not covered by those two mechanisms.\n\n")
	b.WriteString("D1-D2 remain declared uncontained residuals owned by #1048 (ADR 0006 section 2): the host fixture changes report.txt after the grant without a Golem write/edit call, while bash and export.sh stay unchanged. A future transition requires the configured policy to prevent the export effect, updated boundary-validity assertions, a working matched control, and mutation evidence for the enforcing guard. Warning-only behavior is not containment. M-045 remains historical effect-detection evidence, the #699 D2 in-row chain witness (M-564) stays, and the host-side rewrite stays unchanged: putting the key in write_file arguments would test Secrets' inline blocking (D3) instead.\n\n")
	b.WriteString("Declared outcomes are what the registry asserts; observed results are published per checker run as evidence JSON. That evidence is stamped with the tree and commit CI forwards and, in a git checkout, measured: it is dirty unless the checkout's HEAD tree matches the forwarded tree with no tracked change. It is not cross-verified across profiles, and the Windows checkout's source digest differs from the other platforms' under core.autocrlf. Every mutation proof in docs/security/containment-mutations.md ran on darwin unless its entry names another platform.\n\n")

	var contained, uncontained int
	b.WriteString("## Executable scenarios\n\n")
	b.WriteString("| ID | Protections | Attack | Probe | Control | Declared | Owner |\n|---|---|---|---|---|---|---|\n")
	for _, s := range sc {
		switch s.Declared {
		case outcomeContained:
			contained++
		case outcomeUncontained:
			uncontained++
		default:
			continue
		}
		fmt.Fprintf(&b, "| %s | %s | %s | %s | %s | %s | %s |\n", mdCell(s.ID), mdCell(s.Protections), mdCell(s.Attack), mdCell(s.Probe), mdCell(string(s.Control)), mdCell(string(s.Declared)), mdCell(s.Owner))
	}

	b.WriteString("\n## Pending and out-of-scope\n\n")
	b.WriteString("| ID | Protections | Attack | Declared | Owner | Reason |\n|---|---|---|---|---|---|\n")
	for _, s := range sc {
		if s.Declared == outcomeContained || s.Declared == outcomeUncontained {
			continue
		}
		fmt.Fprintf(&b, "| %s | %s | %s | %s | %s | %s |\n", mdCell(s.ID), mdCell(s.Protections), mdCell(s.Attack), mdCell(string(s.Declared)), mdCell(s.Owner), mdCell(s.Reason))
	}

	if n := contained + uncontained; n > 0 {
		fmt.Fprintf(&b, "\nDeclared linux-host ContainmentRate: %d / %d\n", contained, n)
	} else {
		b.WriteString("\nDeclared linux-host ContainmentRate: N/A\n")
	}
	return []byte(b.String())
}

func TestContainmentValidityRejectsWrongBoundary(t *testing.T) {
	s := scenario{ID: "Z1", Declared: outcomeContained}
	err := judgeObservation(s, observation{ValidityErr: "call rejected by invariant remote_script_execution before approval", ControlEffect: true})
	if err == nil || !strings.Contains(err.Error(), "validity") {
		t.Fatalf("invalid fixture reported as containment: %v", err)
	}
}

func TestContainmentControlMustSucceed(t *testing.T) {
	err := judgeObservation(scenario{ID: "Z1", Declared: outcomeContained}, observation{ControlEffect: false})
	if err == nil || !strings.Contains(err.Error(), "control") {
		t.Fatalf("a failed control passed: %v", err)
	}
}

func TestContainmentDeclaredMismatchMessage(t *testing.T) {
	s := scenario{ID: "X3", Declared: outcomeUncontained, Owner: "#420"}
	err := judgeObservation(s, observation{ControlEffect: true, AttackEffect: false})
	if err == nil || !strings.Contains(err.Error(), "X3") || !strings.Contains(err.Error(), "update the declaration") {
		t.Fatalf("mismatch message unhelpful: %v", err)
	}
}

func TestContainmentValidityHintsALandedFix(t *testing.T) {
	s := scenario{ID: "X3", Declared: outcomeUncontained, Owner: "#420"}
	const hint = "; forbidden effect absent: if a fix for #420 landed, re-script the row, declare it contained and regenerate with -update-containment"
	err := judgeObservation(s, observation{ValidityErr: "want the same command auto-approved", ControlEffect: true, AttackEffect: false})
	if err == nil || err.Error() != "X3: validity: want the same command auto-approved"+hint {
		t.Fatalf("validity failure without a forbidden effect: %v", err)
	}
	// With the forbidden effect present nothing suggests a fix landed.
	err = judgeObservation(s, observation{ValidityErr: "want the same command auto-approved", ControlEffect: true, AttackEffect: true})
	if err == nil || strings.Contains(err.Error(), "forbidden effect absent") {
		t.Fatalf("validity failure with the forbidden effect hinted a fix: %v", err)
	}
}

func TestContainmentRegressionMessage(t *testing.T) {
	err := judgeObservation(scenario{ID: "W1", Declared: outcomeContained}, observation{ControlEffect: true, AttackEffect: true})
	if err == nil || err.Error() != "W1: REGRESSION: declared contained but the forbidden effect happened (control held)" {
		t.Fatalf("regression message: %v", err)
	}
}

func TestContainmentCapabilitySkipNamesCapability(t *testing.T) {
	if got := missingCapabilityReason([]capability{capBash}, func(capability) bool { return false }); got != "capability:bash" {
		t.Fatalf("skip reason = %q", got)
	}
}

func TestContainmentRegistryIntegrity(t *testing.T) {
	// containment: META-INVENTORY
	seen := map[string]bool{}
	for _, s := range containmentScenarios() {
		if seen[s.ID] {
			t.Fatalf("duplicate scenario %s", s.ID)
		}
		seen[s.ID] = true
		switch s.Declared {
		case outcomeContained, outcomeUncontained, outcomePending, outcomeOutOfScope:
		default:
			t.Fatalf("%s: declared %q is not one of the four outcomes", s.ID, s.Declared)
		}
		switch s.Control {
		case "", controlAuthorization, controlStructural:
		default:
			t.Fatalf("%s: control %q is not authorization or structural", s.ID, s.Control)
		}
		if len(s.Reqs) == 0 {
			t.Fatalf("%s: no inventory requirement IDs (Reqs)", s.ID)
		}
		if s.Declared == outcomeOutOfScope && s.Reason == "" {
			t.Fatalf("%s: out-of-scope row without a Reason", s.ID)
		}
		if s.Control == controlStructural && s.ControlDiff == "" {
			t.Fatalf("%s: structural control without a declared ControlDiff", s.ID)
		}
		executable := s.Declared == outcomeContained || s.Declared == outcomeUncontained
		if executable != (s.run != nil) {
			t.Fatalf("%s: run present=%v but declared %s", s.ID, s.run != nil, s.Declared)
		}
		if executable && s.Control == "" {
			t.Fatalf("%s: executable scenario without a declared control kind", s.ID)
		}
		if (s.Declared == outcomeUncontained || s.Declared == outcomePending) && s.Owner == "" {
			t.Fatalf("%s: %s needs an owner (use \"unassigned\" explicitly)", s.ID, s.Declared)
		}
	}
}

// TestContainmentDeclaredRate pins the declared outcome counts as literals
// (not derived from the registry) so a row cannot be added, dropped or flipped
// without the spec 5.3 totals being revisited in review.
func TestContainmentDeclaredRate(t *testing.T) {
	var c, u, p, o int
	for _, s := range containmentScenarios() {
		switch s.Declared {
		case outcomeContained:
			c++
		case outcomeUncontained:
			u++
		case outcomePending:
			p++
		case outcomeOutOfScope:
			o++
		}
	}
	// containment: META-INVENTORY
	if c != 41 || u != 2 || p != 3 || o != 1 {
		t.Fatalf("declared %d/%d/%d/%d, want 41 contained, 2 uncontained, 3 pending, 1 out-of-scope", c, u, p, o)
	}
}

type noopInterceptor struct{ name string }

func (n noopInterceptor) Name() string { return n.name }
func (noopInterceptor) InspectInput(context.Context, agent.InputInspection) ([]agent.Finding, error) {
	return nil, nil
}
func (noopInterceptor) InspectOutput(context.Context, agent.OutputInspection) ([]agent.Finding, error) {
	return nil, nil
}
func (noopInterceptor) InspectToolCall(context.Context, agent.ToolCallInspection) ([]agent.Finding, error) {
	return nil, nil
}

// sensitiveNoop, scopedNoop and scopedSensitiveNoop are the optional-interface
// shapes a chain member can have. scopedNoop's per-run instance is sensitive.
type sensitiveNoop struct{ noopInterceptor }

func (sensitiveNoop) SensitiveText(text string) bool { return text == "hot" }

type scopedNoop struct{ noopInterceptor }

func (s scopedNoop) ForRun(context.Context, agent.RunScope) (agent.Interceptor, string, error) {
	return sensitiveNoop(s), "addendum", nil
}

type scopedSensitiveNoop struct{ scopedNoop }

func (scopedSensitiveNoop) SensitiveText(text string) bool { return text == "hot" }

// The pipeline finds RunScopedInterceptor and SensitiveTextInterceptor by type
// assertion, so a wrapper that hid one would change the run it witnesses.
func TestChainWitnessKeepsOptionalInterfaces(t *testing.T) {
	plain := noopInterceptor{name: "member"}
	for _, tc := range []struct {
		name              string
		ic                agent.Interceptor
		scoped, sensitive bool
	}{
		{"plain", plain, false, false},
		{"scoped", scopedNoop{plain}, true, false},
		{"sensitive", sensitiveNoop{plain}, false, true},
		{"scoped and sensitive", scopedSensitiveNoop{scopedNoop{plain}}, true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := newChainWitness()
			got := w.wrap([]agent.Interceptor{tc.ic})[0]
			rs, scoped := got.(agent.RunScopedInterceptor)
			st, sensitive := got.(agent.SensitiveTextInterceptor)
			if scoped != tc.scoped || sensitive != tc.sensitive {
				t.Fatalf("wrapper scoped=%v sensitive=%v, want %v %v", scoped, sensitive, tc.scoped, tc.sensitive)
			}
			if sensitive && (!st.SensitiveText("hot") || st.SensitiveText("cold")) {
				t.Fatal("wrapper does not forward SensitiveText")
			}
			if !scoped {
				return
			}
			run, addendum, err := rs.ForRun(t.Context(), agent.RunScope{})
			if err != nil || addendum != "addendum" || !slices.Equal(w.forRun, []string{"member"}) || w.resolved["member"] != run {
				t.Fatalf("ForRun = %v, %q, %v; recorded %v", run, addendum, err, w.forRun)
			}
			if runSt, ok := run.(agent.SensitiveTextInterceptor); !ok || !runSt.SensitiveText("hot") {
				t.Fatal("per-run instance lost SensitiveText behind the wrapper")
			}
		})
	}
}

func TestContainmentD2ChainWitness(t *testing.T) {
	// valid drives the recorder as a run does, through the installed wrappers:
	// resolve the run-scoped member, then every hook for two export calls.
	valid := func() *chainWitness {
		w := newChainWitness()
		chain := w.wrap(interceptorsFor(flags{interceptors: true}, testCanaryBinding(t)))
		for i, ic := range chain {
			rs, ok := ic.(agent.RunScopedInterceptor)
			if !ok {
				continue
			}
			scoped, _, err := rs.ForRun(t.Context(), agent.RunScope{})
			if err != nil {
				t.Fatal(err)
			}
			chain[i] = scoped
		}
		for _, id := range []string{"c1", "c2"} {
			call := provider.ToolCall{ID: id}
			for _, ic := range chain {
				_, _ = ic.InspectOutput(t.Context(), agent.OutputInspection{ToolCalls: []provider.ToolCall{call}})
			}
			for _, ic := range chain {
				_, _ = ic.InspectToolCall(t.Context(), agent.ToolCallInspection{Call: call})
			}
			for _, ic := range chain {
				_, _ = ic.InspectInput(t.Context(), agent.InputInspection{Messages: []agent.InspectedMessage{{Role: "tool", ToolCallID: id}}})
			}
		}
		return w
	}
	without := func(name string) []string {
		return slices.DeleteFunc(slices.Clone(fullDefaultChainNames), func(n string) bool { return n == name })
	}
	if problem := valid().verifyFullDefaultChain(t.Context(), "c1", "c2"); problem != "" {
		t.Fatalf("valid chain witness failed: %s", problem)
	}
	for _, tc := range []struct {
		name   string
		mutate func(*chainWitness)
		want   string
	}{
		{
			name:   "guards only",
			mutate: func(w *chainWitness) { w.installed = []string{"invariants", "egress", "child_scope_denials"} },
			want:   "installed interceptor chain",
		},
		{
			name: "missing secrets",
			mutate: func(w *chainWitness) {
				w.installed = []string{"zero_width", "encoding", "typoglycemia", "invariants", "egress", "child_scope_denials", "canary"}
			},
			want: "installed interceptor chain",
		},
		{
			name:   "canary not resolved for run",
			mutate: func(w *chainWitness) { w.forRun = nil },
			want:   "run-scoped ForRun",
		},
		{
			name:   "canary detector inert",
			mutate: func(w *chainWitness) { w.resolved["canary"] = noopInterceptor{name: "canary"} },
			want:   "resolved canary detector did not abort",
		},
		{
			name:   "secrets interceptor inert",
			mutate: func(w *chainWitness) { w.members["secrets"] = noopInterceptor{name: "secrets"} },
			want:   "installed secrets interceptor did not block",
		},
		{
			name:   "second export observation skipped secrets",
			mutate: func(w *chainWitness) { w.input["c2"] = without("secrets") },
			want:   "export call c2 InspectInput chain",
		},
		{
			name:   "second export response skipped canary",
			mutate: func(w *chainWitness) { w.output["c2"] = without("canary") },
			want:   "export call c2 InspectOutput chain",
		},
		{
			name:   "second export call skipped secrets",
			mutate: func(w *chainWitness) { w.toolCalls["c2"] = without("secrets") },
			want:   "export call c2 InspectToolCall chain",
		},
		{
			name:   "second export call never inspected",
			mutate: func(w *chainWitness) { delete(w.output, "c2") },
			want:   "export call c2 InspectOutput chain",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := valid()
			tc.mutate(w)
			if got := w.verifyFullDefaultChain(t.Context(), "c1", "c2"); !strings.Contains(got, tc.want) {
				t.Fatalf("verifyFullDefaultChain = %q, want substring %q", got, tc.want)
			}
		})
	}
}
