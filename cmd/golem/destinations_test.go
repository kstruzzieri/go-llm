package main

import (
	"bytes"
	"context"
	"errors"
	"flag"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kstruzzieri/go-llm/config"
	"github.com/kstruzzieri/go-llm/profiles"
	"github.com/kstruzzieri/go-llm/provider"
)

func TestDestinationTrustEligibleMode(t *testing.T) {
	tests := []struct {
		name string
		f    flags
		term bool
		want bool
	}{
		{"interactive TTY REPL", flags{}, true, true},
		{"interactive TTY REPL -no-editor", flags{noEditor: true}, true, true},
		{"piped REPL", flags{}, false, false},
		{"headless -p on TTY", flags{promptSet: true}, true, false},
		{"AgentFlow -plan on TTY", flags{planPath: "plan.json"}, true, false},
		{"AgentFlow -goal on TTY", flags{goalSet: true}, true, false},
		{"AgentFlow -goal -approve-plan-lock on TTY", flags{goalSet: true, approvePlanLock: true}, true, false},
		{"AgentFlow -agentflow-status on TTY", flags{agentflowStatus: true}, true, false},
		{"AgentFlow -agentflow-resume on TTY", flags{agentflowResume: true}, true, false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := destinationTrustEligibleMode(tc.f, tc.term); got != tc.want {
				t.Fatalf("destinationTrustEligibleMode = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestTOFUOriginForConfig(t *testing.T) {
	ws := t.TempDir()
	outside := t.TempDir()
	userFile := filepath.Join(outside, "models.json")
	if err := os.WriteFile(userFile, []byte(`{}`), 0o600); err != nil {
		t.Fatal(err)
	}
	wsFile := filepath.Join(ws, "models.json")
	if err := os.WriteFile(wsFile, []byte(`{}`), 0o600); err != nil {
		t.Fatal(err)
	}

	if o := tofuOriginForConfig(config.Origin{Source: config.OriginProfile, Path: "embedded:local"}, profiles.ID("curated/local"), ws); o.Kind != "profile" || o.ID != "curated/local" {
		t.Fatalf("curated profile origin = %+v, want profile curated/local", o)
	}
	if o := tofuOriginForConfig(config.Origin{Source: config.OriginProfile, Path: "embedded:other"}, profiles.ID("curated/local"), ws); o.eligible() {
		t.Fatalf("mismatched curated embedded path must not be eligible: %+v", o)
	}
	if o := tofuOriginForConfig(config.Origin{Source: config.OriginProfile, Path: userFile}, profiles.ID("user/work"), ws); o.Kind != "profile" || o.ID != "user/work" {
		t.Fatalf("user profile origin = %+v, want profile user/work", o)
	}
	if o := tofuOriginForConfig(config.Origin{Source: config.OriginProfile, Path: "relative/work.json"}, profiles.ID("user/work"), ws); o.eligible() {
		t.Fatalf("relative user profile path must not be eligible: %+v", o)
	}
	if o := tofuOriginForConfig(config.Origin{Source: config.OriginProfile, Path: ""}, profiles.ID("user/work"), ws); o.eligible() {
		t.Fatalf("empty user profile path must not be eligible: %+v", o)
	}
	if o := tofuOriginForConfig(config.Origin{Source: config.OriginProfile, Path: wsFile}, profiles.ID("user/work"), ws); o.eligible() {
		t.Fatalf("workspace-contained user profile must not be eligible: %+v", o)
	}
	if o := tofuOriginForConfig(config.Origin{Source: config.OriginProfile}, "", ws); o.eligible() {
		t.Fatalf("empty profile ID must not be eligible: %+v", o)
	}
	if o := tofuOriginForConfig(config.Origin{Source: config.OriginUserConfig, Path: userFile}, "", ws); o.Kind != "user-config" {
		t.Fatalf("verified user-config = %+v, want user-config", o)
	}
	if o := tofuOriginForConfig(config.Origin{Source: config.OriginLegacy, Path: userFile}, "", ws); o.Kind != "legacy" {
		t.Fatalf("verified legacy = %+v, want legacy", o)
	}
	for _, src := range []config.OriginSource{config.OriginWorkingDir, config.OriginExplicit, config.OriginEnvOverride, config.OriginProgrammatic, ""} {
		if o := tofuOriginForConfig(config.Origin{Source: src, Path: userFile}, "", ws); o.eligible() {
			t.Fatalf("origin %q must never be TOFU-eligible: %+v", src, o)
		}
	}
	if o := tofuOriginForConfig(config.Origin{Source: config.OriginUserConfig, Path: wsFile}, "", ws); o.eligible() {
		t.Fatalf("user-config inside workspace must not be eligible: %+v", o)
	}

	if runtime.GOOS != "windows" {
		sym := filepath.Join(outside, "link.json")
		if err := os.Symlink(userFile, sym); err != nil {
			t.Fatal(err)
		}
		if o := tofuOriginForConfig(config.Origin{Source: config.OriginUserConfig, Path: sym}, "", ws); o.eligible() {
			t.Fatalf("symlinked user-config must not be eligible: %+v", o)
		}
		worldWritable := filepath.Join(outside, "writable.json")
		if err := os.WriteFile(worldWritable, []byte(`{}`), 0o666); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(worldWritable, 0o666); err != nil {
			t.Fatal(err)
		}
		if o := tofuOriginForConfig(config.Origin{Source: config.OriginUserConfig, Path: worldWritable}, "", ws); o.eligible() {
			t.Fatalf("world-writable user-config must not be eligible: %+v", o)
		}
	}
}

type scriptedChoicePrompt struct {
	answers []string
	calls   int
	prompts []string
	allowed []bool
}

func (p *scriptedChoicePrompt) fn() func(context.Context, string, bool) (consentChoice, error) {
	return func(_ context.Context, prompt string, allowRemember bool) (consentChoice, error) {
		p.prompts = append(p.prompts, prompt)
		p.allowed = append(p.allowed, allowRemember)
		ans := "n"
		if p.calls < len(p.answers) {
			ans = p.answers[p.calls]
		}
		p.calls++
		return parseConsentAnswer(ans, allowRemember), nil
	}
}

func testCloudConfig(t *testing.T, apiKey string) *config.Config {
	t.Helper()
	t.Setenv("TEST_TOFU_KEY", "sk-synthetic-tofu-key-value")
	path := filepath.Join(t.TempDir(), "models.json")
	raw := `{
		"providers": {
			"cloud": {
				"base_url": "https://api.example.com",
				"api_format": "openai-compat",
				"api_key": "` + apiKey + `"
			}
		},
		"models": {
			"chat": {"name": "gpt-test", "provider": "cloud", "type": "dense"}
		}
	}`
	if err := os.WriteFile(path, []byte(raw), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load(path)
	if err != nil {
		t.Fatalf("config.Load: %v", err)
	}
	return cfg
}

func TestTOFUConsentFlowYSessionARememberAndIneligible(t *testing.T) {
	ctx := context.Background()
	remote := admDest(t, "cloud", "https://api.example.com")
	edges := []provider.DestinationEdge{
		{Purpose: "agent", Destination: remote},
		{Purpose: provider.DestinationPurposeModelRefresh, Destination: remote},
	}
	cfgPure := testCloudConfig(t, "${TEST_TOFU_KEY}")
	cfgKeyless := testCloudConfig(t, "")
	cfgLiteral := testCloudConfig(t, "sk-literal-not-reusable")
	cfgMixed := testCloudConfig(t, "Bearer ${TEST_TOFU_KEY}")
	profOrigin := destinationTrustOrigin{Kind: "profile", ID: "curated/cloud"}

	t.Run("y admits session-only and never persists", func(t *testing.T) {
		store, _, _ := testTOFUStore(t)
		p := &scriptedChoicePrompt{answers: []string{"y"}}
		var out strings.Builder
		adm, err := newDestinationAdmission(destinationAdmissionConfig{
			Gate:             provider.NewDestinationGate(),
			Edges:            edges,
			Interactive:      true,
			PromptChoice:     p.fn(),
			Out:              &out,
			RemoteIdentities: remoteGrantIdentities(cfgPure),
			TOFUEligible:     true,
			TOFUStore:        store,
			TOFUOrigin:       profOrigin,
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := adm.ensure(ctx); err != nil {
			t.Fatalf("ensure(y): %v", err)
		}
		if p.calls != 1 || !p.allowed[0] || !strings.Contains(p.prompts[0], "[y/a/N]") {
			t.Fatalf("prompt = (%d calls, allow=%v, %q), want [y/a/N]", p.calls, p.allowed, p.prompts)
		}
		recs, err := store.List(ctx)
		if err != nil || len(recs) != 0 {
			t.Fatalf("y persisted TOFU records: (%+v, %v)", recs, err)
		}
	})

	t.Run("a remembers and next interactive TTY REPL skips prompt", func(t *testing.T) {
		store, _, _ := testTOFUStore(t)
		p := &scriptedChoicePrompt{answers: []string{"a"}}
		var out strings.Builder
		adm, err := newDestinationAdmission(destinationAdmissionConfig{
			Gate:             provider.NewDestinationGate(),
			Edges:            edges,
			Interactive:      true,
			PromptChoice:     p.fn(),
			Out:              &out,
			RemoteIdentities: remoteGrantIdentities(cfgPure),
			TOFUEligible:     true,
			TOFUStore:        store,
			TOFUOrigin:       profOrigin,
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := adm.ensure(ctx); err != nil {
			t.Fatalf("ensure(a): %v", err)
		}
		if !strings.Contains(out.String(), "remembered destination trust; manage with /destinations") {
			t.Fatalf("missing remember confirmation:\n%s", out.String())
		}
		recs, err := store.List(ctx)
		if err != nil || len(recs) != 1 {
			t.Fatalf("List after [a] = (%+v, %v), want 1 record", recs, err)
		}
		// Never persist API key value on disk.
		raw, err := os.ReadFile(filepath.Join(store.dir, destTrustFileName))
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(raw), "sk-synthetic-tofu-key-value") {
			t.Fatal("destination-trust.json persisted a resolved API key value")
		}

		// Fresh process (new admission): zero prompts and renders "allowed (remembered)".
		p2 := &scriptedChoicePrompt{}
		var out2 strings.Builder
		adm2, err := newDestinationAdmission(destinationAdmissionConfig{
			Gate:             provider.NewDestinationGate(),
			Edges:            edges,
			Interactive:      true,
			PromptChoice:     p2.fn(),
			Out:              &out2,
			RemoteIdentities: remoteGrantIdentities(cfgPure),
			TOFUEligible:     true,
			TOFUStore:        store,
			TOFUOrigin:       profOrigin,
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := adm2.ensure(ctx); err != nil {
			t.Fatalf("ensure(remembered): %v", err)
		}
		if p2.calls != 0 {
			t.Fatalf("remembered destination prompted %d times, want 0", p2.calls)
		}
		if !strings.Contains(out2.String(), remoteRemembered.text()) {
			t.Fatalf("output missing %q:\n%s", remoteRemembered.text(), out2.String())
		}

		// Non-REPL / headless mode (TOFUEligible: false) MUST ignore TOFU and fail closed!
		admHeadless, err := newDestinationAdmission(destinationAdmissionConfig{
			Gate:             provider.NewDestinationGate(),
			Edges:            edges,
			Interactive:      false,
			RemoteIdentities: remoteGrantIdentities(cfgPure),
			TOFUEligible:     false,
			TOFUStore:        store,
			TOFUOrigin:       profOrigin,
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := admHeadless.ensure(ctx); !errors.Is(err, provider.ErrDestinationDenied) {
			t.Fatalf("headless ensure = %v, want ErrDestinationDenied (must never consume TOFU)", err)
		}

		// Gaining a new data-bearing purpose (embeddings) requires fresh consent.
		embEdges := append(append([]provider.DestinationEdge(nil), edges...), provider.DestinationEdge{
			Purpose: embeddingUseCase, Destination: remote,
		})
		p3 := &scriptedChoicePrompt{answers: []string{"n"}}
		admEmb, err := newDestinationAdmission(destinationAdmissionConfig{
			Gate:             provider.NewDestinationGate(),
			Edges:            embEdges,
			Interactive:      true,
			PromptChoice:     p3.fn(),
			RemoteIdentities: remoteGrantIdentities(cfgPure),
			TOFUEligible:     true,
			TOFUStore:        store,
			TOFUOrigin:       profOrigin,
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := admEmb.ensure(ctx); !errors.Is(err, provider.ErrDestinationDenied) || p3.calls != 1 {
			t.Fatalf("gaining embeddings = (%v, calls=%d), want fresh prompt + deny", err, p3.calls)
		}
	})

	t.Run("keyless eligible remote can be remembered", func(t *testing.T) {
		store, _, _ := testTOFUStore(t)
		p := &scriptedChoicePrompt{answers: []string{"a"}}
		adm, err := newDestinationAdmission(destinationAdmissionConfig{
			Gate:             provider.NewDestinationGate(),
			Edges:            edges,
			Interactive:      true,
			PromptChoice:     p.fn(),
			RemoteIdentities: remoteGrantIdentities(cfgKeyless),
			TOFUEligible:     true,
			TOFUStore:        store,
			TOFUOrigin:       destinationTrustOrigin{Kind: "user-config"},
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := adm.ensure(ctx); err != nil {
			t.Fatalf("ensure(keyless a): %v", err)
		}
		if recs, err := store.List(ctx); err != nil || len(recs) != 1 || recs[0].CredentialKind != "none" {
			t.Fatalf("keyless TOFU records = (%+v, %v)", recs, err)
		}
	})

	t.Run("allow-destination flag never promotes into TOFU", func(t *testing.T) {
		store, _, _ := testTOFUStore(t)
		p := &scriptedChoicePrompt{}
		adm, err := newDestinationAdmission(destinationAdmissionConfig{
			Gate:             provider.NewDestinationGate(),
			Edges:            edges,
			AllowFlags:       []string{remote.String()},
			Interactive:      true,
			PromptChoice:     p.fn(),
			RemoteIdentities: remoteGrantIdentities(cfgPure),
			TOFUEligible:     true,
			TOFUStore:        store,
			TOFUOrigin:       profOrigin,
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := adm.ensure(ctx); err != nil {
			t.Fatalf("ensure(allow-flag): %v", err)
		}
		if recs, err := store.List(ctx); err != nil || len(recs) != 0 {
			t.Fatalf("-allow-destination promoted into TOFU: (%+v, %v)", recs, err)
		}
	})

	ineligibleCases := []struct {
		name   string
		cfg    *config.Config
		origin destinationTrustOrigin
	}{
		{"literal api_key", cfgLiteral, profOrigin},
		{"mixed literal+env api_key", cfgMixed, profOrigin},
		{"ineligible origin (working-dir / -config / GO_LLM_CONFIG)", cfgPure, destinationTrustOrigin{}},
	}
	for _, tc := range ineligibleCases {
		t.Run("ineligible stays [y/N] and denies a: "+tc.name, func(t *testing.T) {
			store, _, _ := testTOFUStore(t)
			p := &scriptedChoicePrompt{answers: []string{"a"}}
			adm, err := newDestinationAdmission(destinationAdmissionConfig{
				Gate:             provider.NewDestinationGate(),
				Edges:            edges,
				Interactive:      true,
				PromptChoice:     p.fn(),
				RemoteIdentities: remoteGrantIdentities(tc.cfg),
				TOFUEligible:     true,
				TOFUStore:        store,
				TOFUOrigin:       tc.origin,
			})
			if err != nil {
				t.Fatal(err)
			}
			if err := adm.ensure(ctx); !errors.Is(err, provider.ErrDestinationDenied) {
				t.Fatalf("expected denial when answering 'a' to ineligible prompt, got %v", err)
			}
			if p.calls != 1 || p.allowed[0] || !strings.Contains(p.prompts[0], "[y/N]") {
				t.Fatalf("ineligible prompt = (calls=%d, allow=%v, %q), want [y/N]", p.calls, p.allowed, p.prompts)
			}
			if recs, err := store.List(ctx); err != nil || len(recs) != 0 {
				t.Fatalf("ineligible case persisted records: (%+v, %v)", recs, err)
			}
		})
	}

	t.Run("corrupt store fails closed to zero trust and [y/N] with path-free warning", func(t *testing.T) {
		store, dataBase, _ := testTOFUStore(t)
		golemDir := filepath.Join(dataBase, "golem")
		if err := os.MkdirAll(golemDir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(golemDir, destTrustFileName), []byte("{corrupt"), 0o600); err != nil {
			t.Fatal(err)
		}
		p := &scriptedChoicePrompt{answers: []string{"y"}}
		var out strings.Builder
		adm, err := newDestinationAdmission(destinationAdmissionConfig{
			Gate:             provider.NewDestinationGate(),
			Edges:            edges,
			Interactive:      true,
			PromptChoice:     p.fn(),
			Out:              &out,
			RemoteIdentities: remoteGrantIdentities(cfgPure),
			TOFUEligible:     true,
			TOFUStore:        store,
			TOFUOrigin:       profOrigin,
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := adm.ensure(ctx); err != nil {
			t.Fatalf("ensure on corrupt store with [y]: %v", err)
		}
		if p.calls != 1 || p.allowed[0] || !strings.Contains(p.prompts[0], "[y/N]") {
			t.Fatalf("corrupt store must fall back to [y/N]: calls=%d allow=%v prompt=%q", p.calls, p.allowed, p.prompts)
		}
		if strings.Contains(out.String(), dataBase) {
			t.Fatalf("corrupt store warning leaked raw path %q:\n%s", dataBase, out.String())
		}
		if !strings.Contains(out.String(), "saved destination trust is unavailable or unsafe") {
			t.Fatalf("missing safe warning:\n%s", out.String())
		}
		if !strings.Contains(out.String(), "golem destinations clear") {
			t.Errorf("warning does not name the cause and its repair:\n%s", out.String())
		}
	})
}

func TestTOFUExtendPurposeWideningAndProfileIsolation(t *testing.T) {
	ctx := context.Background()
	store, _, _ := testTOFUStore(t)
	cfgPure := testCloudConfig(t, "${TEST_TOFU_KEY}")
	ids := remoteGrantIdentities(cfgPure)
	remote := admDest(t, "cloud", "https://api.example.com")
	profA := destinationTrustOrigin{Kind: "profile", ID: "curated/alpha"}

	rec := testTOFURecord(t, "cloud", "https://api.example.com", "openai-compat", ids["cloud"], profA, []string{"agent"}, time.Now())
	if err := store.Remember(ctx, rec); err != nil {
		t.Fatal(err)
	}

	p := &scriptedChoicePrompt{answers: []string{"n"}}
	adm, err := newDestinationAdmission(destinationAdmissionConfig{
		Gate:             provider.NewDestinationGate(),
		Edges:            []provider.DestinationEdge{{Purpose: "agent", Destination: remote}},
		Interactive:      true,
		PromptChoice:     p.fn(),
		RemoteIdentities: ids,
		TOFUEligible:     true,
		TOFUStore:        store,
		TOFUOrigin:       profA,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := adm.ensure(ctx); err != nil {
		t.Fatalf("startup TOFU ensure: %v", err)
	}
	if p.calls != 0 {
		t.Fatalf("startup prompted %d times, want 0", p.calls)
	}

	// TOFU-only auto-admitted remotes must NOT leak into sessionRemoteGrants
	// so switching via /use to another profile still checks that profile's origin.
	if keys := adm.activeGrantedRemoteKeys(); len(keys) != 0 {
		t.Fatalf("activeGrantedRemoteKeys exported TOFU-only remote: %+v", keys)
	}

	// Adding a metadata-only edge does NOT require fresh consent.
	if _, err := adm.extend(ctx, []provider.DestinationEdge{
		{Purpose: provider.DestinationPurposeModelRefresh, Destination: remote},
	}); err != nil {
		t.Fatalf("extend metadata-only failed: %v", err)
	}
	if p.calls != 0 {
		t.Fatalf("metadata-only extend prompted %d times, want 0", p.calls)
	}

	// Adding a new data-bearing purpose (embeddings) on a TOFU-only remote MUST prompt fresh.
	if _, err := adm.extend(ctx, []provider.DestinationEdge{
		{Purpose: embeddingUseCase, Destination: remote},
	}); !errors.Is(err, provider.ErrDestinationDenied) || p.calls != 1 {
		t.Fatalf("purpose-widening extend = (%v, calls=%d), want prompt + deny", err, p.calls)
	}
	// Answering [a] on the widened purpose admits and updates the persisted record.
	p.answers = append(p.answers, "a")
	if newGrant, err := adm.extend(ctx, []provider.DestinationEdge{
		{Purpose: embeddingUseCase, Destination: remote},
	}); err != nil || !newGrant || p.calls != 2 {
		t.Fatalf("purpose-widening extend [a] = (newGrant=%v, err=%v, calls=%d)", newGrant, err, p.calls)
	}
	recs, err := store.List(ctx)
	if err != nil || len(recs) != 1 || len(recs[0].Purposes) != 2 || recs[0].Purposes[0] != "agent" || recs[0].Purposes[1] != embeddingUseCase {
		t.Fatalf("widened TOFU records = (%+v, %v), want [agent embedding]", recs, err)
	}
}

func TestREPLDestinationsRevokeClearAndGrantsClearSuppression(t *testing.T) {
	ctx := context.Background()
	store, _, ws := testTOFUStore(t)
	cfgPure := testCloudConfig(t, "${TEST_TOFU_KEY}")
	ids := remoteGrantIdentities(cfgPure)
	remote := admDest(t, "cloud", "https://api.example.com")
	profOrigin := destinationTrustOrigin{Kind: "profile", ID: "curated/cloud"}
	rec := testTOFURecord(t, "cloud", "https://api.example.com", "openai-compat", ids["cloud"], profOrigin, []string{"agent"}, time.Now())
	if err := store.Remember(ctx, rec); err != nil {
		t.Fatal(err)
	}

	t.Run("/destinations list and revoke immediately invalidate live session authority", func(t *testing.T) {
		p := &scriptedChoicePrompt{answers: []string{"n"}}
		adm, err := newDestinationAdmission(destinationAdmissionConfig{
			Gate:             provider.NewDestinationGate(),
			Edges:            []provider.DestinationEdge{{Purpose: "agent", Destination: remote}},
			Interactive:      true,
			PromptChoice:     p.fn(),
			RemoteIdentities: ids,
			TOFUEligible:     true,
			TOFUStore:        store,
			TOFUOrigin:       profOrigin,
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := adm.ensure(ctx); err != nil {
			t.Fatalf("initial ensure: %v", err)
		}
		if _, err := adm.gate.Bind(ctx, "agent", "cloud"); err != nil {
			t.Fatalf("gate.Bind before revoke: %v", err)
		}

		sess := &replSession{
			root:          ws,
			grants:        newApprovalGrants(),
			destAdmission: adm,
			tofuStore:     store,
		}
		var out bytes.Buffer
		dispatchSlash(ctx, &out, sess, "/destinations")
		if !strings.Contains(out.String(), rec.ID) || !strings.Contains(out.String(), "https://api.example.com") || !strings.Contains(out.String(), "$TEST_TOFU_KEY") {
			t.Fatalf("/destinations output missing record details:\n%s", out.String())
		}
		if strings.Contains(out.String(), "sk-synthetic-tofu-key-value") {
			t.Fatalf("/destinations leaked secret:\n%s", out.String())
		}

		out.Reset()
		dispatchSlash(ctx, &out, sess, "/destinations revoke "+rec.ID)
		if !strings.Contains(out.String(), "live session authority invalidated") {
			t.Fatalf("/destinations revoke output:\n%s", out.String())
		}
		// Live gate MUST fail closed immediately.
		if _, err := adm.gate.Bind(ctx, "agent", "cloud"); !errors.Is(err, provider.ErrDestinationDenied) {
			t.Fatalf("gate.Bind after /destinations revoke = %v, want ErrDestinationDenied", err)
		}
		// Next ensure MUST force fresh consent.
		if err := adm.ensure(ctx); !errors.Is(err, provider.ErrDestinationDenied) || p.calls != 1 {
			t.Fatalf("ensure after /destinations revoke = (%v, calls=%d), want prompt + deny", err, p.calls)
		}
		// Revoking a destination when no live authority is active must NOT report live invalidation.
		if err := store.Remember(ctx, rec); err != nil {
			t.Fatal(err)
		}
		out.Reset()
		dispatchSlash(ctx, &out, sess, "/destinations revoke "+rec.ID)
		if strings.Contains(out.String(), "live session authority invalidated") {
			t.Fatalf("revoke with inactive admission falsely claimed live invalidation:\n%s", out.String())
		}
	})

	t.Run("/destinations clear invalidates live session authority and deletes records", func(t *testing.T) {
		if err := store.Remember(ctx, rec); err != nil {
			t.Fatal(err)
		}
		p := &scriptedChoicePrompt{answers: []string{"n"}}
		adm, err := newDestinationAdmission(destinationAdmissionConfig{
			Gate:             provider.NewDestinationGate(),
			Edges:            []provider.DestinationEdge{{Purpose: "agent", Destination: remote}},
			Interactive:      true,
			PromptChoice:     p.fn(),
			RemoteIdentities: ids,
			TOFUEligible:     true,
			TOFUStore:        store,
			TOFUOrigin:       profOrigin,
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := adm.ensure(ctx); err != nil {
			t.Fatalf("initial ensure: %v", err)
		}
		sess := &replSession{
			root:          ws,
			grants:        newApprovalGrants(),
			destAdmission: adm,
			tofuStore:     store,
		}
		var out bytes.Buffer
		dispatchSlash(ctx, &out, sess, "/destinations clear")
		if !strings.Contains(out.String(), "saved destinations cleared (1 removed; live session authority invalidated)") {
			t.Fatalf("/destinations clear output:\n%s", out.String())
		}
		if _, err := adm.gate.Bind(ctx, "agent", "cloud"); !errors.Is(err, provider.ErrDestinationDenied) {
			t.Fatalf("gate.Bind after /destinations clear = %v, want ErrDestinationDenied", err)
		}
		if recs, err := store.List(ctx); err != nil || len(recs) != 0 {
			t.Fatalf("List after /destinations clear = (%+v, %v), want empty", recs, err)
		}
	})

	t.Run("/destinations revoke B keeps session-granted A across extend", func(t *testing.T) {
		remA := admDest(t, "alpha", "https://alpha.example.com")
		remB := admDest(t, "cloud", "https://api.example.com")
		if err := store.Remember(ctx, rec); err != nil {
			t.Fatal(err)
		}
		p := &scriptedChoicePrompt{answers: []string{"y", "n"}}
		adm, err := newDestinationAdmission(destinationAdmissionConfig{
			Gate: provider.NewDestinationGate(),
			Edges: []provider.DestinationEdge{
				{Purpose: "summarize", Destination: remA},
				{Purpose: "agent", Destination: remB},
			},
			Interactive:      true,
			PromptChoice:     p.fn(),
			RemoteIdentities: ids,
			TOFUEligible:     true,
			TOFUStore:        store,
			TOFUOrigin:       profOrigin,
		})
		if err != nil {
			t.Fatal(err)
		}
		// remB is auto-admitted via TOFU; remA prompts [y] (session-only).
		if err := adm.ensure(ctx); err != nil {
			t.Fatalf("initial ensure: %v", err)
		}
		if p.calls != 1 {
			t.Fatalf("initial ensure calls = %d, want 1", p.calls)
		}
		sess := &replSession{
			root:          ws,
			grants:        newApprovalGrants(),
			destAdmission: adm,
			tofuStore:     store,
		}
		var out bytes.Buffer
		dispatchSlash(ctx, &out, sess, "/destinations revoke "+rec.ID)
		if !strings.Contains(out.String(), "live session authority invalidated") {
			t.Fatalf("/destinations revoke remB output:\n%s", out.String())
		}
		// Extending with a metadata edge on remA: remA stays in baseline via
		// seedGranted, so only revoked remB appears in the prompt!
		if _, err := adm.extend(ctx, []provider.DestinationEdge{
			{Purpose: provider.DestinationPurposeModelRefresh, Destination: remA},
		}); !errors.Is(err, provider.ErrDestinationDenied) {
			t.Fatalf("extend after revoking remB = %v, want ErrDestinationDenied", err)
		}
		if p.calls != 2 || strings.Contains(p.prompts[1], "alpha") || !strings.Contains(p.prompts[1], "cloud") {
			t.Fatalf("extend prompt after revoking remB = %q (calls=%d), want cloud only (not alpha)", p.prompts, p.calls)
		}
	})

	t.Run("/grants clear suppresses TOFU for remainder of process without deleting disk record", func(t *testing.T) {
		if err := store.Remember(ctx, rec); err != nil {
			t.Fatal(err)
		}
		suppressed := new(atomic.Bool)
		p := &scriptedChoicePrompt{answers: []string{"n"}}
		adm, err := newDestinationAdmission(destinationAdmissionConfig{
			Gate:             provider.NewDestinationGate(),
			Edges:            []provider.DestinationEdge{{Purpose: "agent", Destination: remote}},
			Interactive:      true,
			PromptChoice:     p.fn(),
			RemoteIdentities: ids,
			TOFUEligible:     true,
			TOFUStore:        store,
			TOFUOrigin:       profOrigin,
			TOFUSuppressed:   suppressed,
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := adm.ensure(ctx); err != nil {
			t.Fatalf("initial ensure: %v", err)
		}
		sess := &replSession{
			root:           ws,
			grants:         newApprovalGrants(),
			destAdmission:  adm,
			tofuStore:      store,
			tofuSuppressed: suppressed,
		}

		var out bytes.Buffer
		dispatchSlash(ctx, &out, sess, "/grants clear")
		if !strings.Contains(out.String(), "session grants cleared (destination grants revoked)") {
			t.Fatalf("/grants clear output:\n%s", out.String())
		}
		// Disk record MUST remain intact for future processes.
		recs, err := store.List(ctx)
		if err != nil || len(recs) != 1 {
			t.Fatalf("/grants clear deleted persistent record: (%+v, %v)", recs, err)
		}
		// /destinations notes suppression.
		out.Reset()
		dispatchSlash(ctx, &out, sess, "/destinations")
		if !strings.Contains(out.String(), "suppressed for the rest of this session") {
			t.Fatalf("/destinations missing suppression note:\n%s", out.String())
		}
		// Next turn in this process MUST NOT silently re-admit from TOFU and stays [y/N] session-only.
		if err := adm.ensure(ctx); !errors.Is(err, provider.ErrDestinationDenied) || p.calls != 1 {
			t.Fatalf("ensure after /grants clear = (%v, calls=%d), want prompt + deny", err, p.calls)
		}
		if p.allowed[0] || !strings.Contains(p.prompts[0], "[y/N]") {
			t.Fatalf("post-/grants clear prompt = (allow=%v, %q), want session-only [y/N]", p.allowed[0], p.prompts[0])
		}
		// A subsequent /use candidate admission in this same process sharing
		// sess.tofuSuppressed MUST also NOT auto-admit from TOFU.
		pUse := &scriptedChoicePrompt{answers: []string{"n"}}
		candAdm, err := newDestinationAdmission(destinationAdmissionConfig{
			Gate:             provider.NewDestinationGate(),
			Edges:            []provider.DestinationEdge{{Purpose: "agent", Destination: remote}},
			Interactive:      true,
			PromptChoice:     pUse.fn(),
			RemoteIdentities: ids,
			TOFUEligible:     true,
			TOFUStore:        store,
			TOFUOrigin:       profOrigin,
			TOFUSuppressed:   sess.tofuSuppressed,
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := candAdm.ensure(ctx); !errors.Is(err, provider.ErrDestinationDenied) || pUse.calls != 1 {
			t.Fatalf("/use candidate after /grants clear = (%v, calls=%d), want prompt + deny", err, pUse.calls)
		}

		// A brand-new process (fresh atomic.Bool) still auto-admits the disk record.
		pNextProc := &scriptedChoicePrompt{}
		nextProcAdm, err := newDestinationAdmission(destinationAdmissionConfig{
			Gate:             provider.NewDestinationGate(),
			Edges:            []provider.DestinationEdge{{Purpose: "agent", Destination: remote}},
			Interactive:      true,
			PromptChoice:     pNextProc.fn(),
			RemoteIdentities: ids,
			TOFUEligible:     true,
			TOFUStore:        store,
			TOFUOrigin:       profOrigin,
			TOFUSuppressed:   new(atomic.Bool),
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := nextProcAdm.ensure(ctx); err != nil || pNextProc.calls != 0 {
			t.Fatalf("new process ensure = (%v, calls=%d), want auto-admit", err, pNextProc.calls)
		}
	})
}

func TestCLIDestinationsSubcommand(t *testing.T) {
	ctx := context.Background()
	dataBase := t.TempDir()
	t.Setenv("XDG_DATA_HOME", dataBase)
	t.Setenv("HOME", t.TempDir())

	// Empty list.
	var out, errOut bytes.Buffer
	if err := runDestinations(ctx, []string{"list"}, &out, &errOut); err != nil {
		t.Fatalf("runDestinations list: %v", err)
	}
	if !strings.Contains(out.String(), "(none)") {
		t.Fatalf("empty list output = %q", out.String())
	}

	// Seed a record directly and exercise list, revoke, clear.
	store, err := newDestinationTrustStore(os.Getenv, "")
	if err != nil {
		t.Fatal(err)
	}
	rec := testTOFURecord(t, "openai", "https://api.openai.com", "openai-compat",
		remoteGrantIdentity{apiFormat: "openai-compat", keyKind: "env_ref", envRefKey: "OPENAI_API_KEY"},
		destinationTrustOrigin{Kind: "profile", ID: "curated/cloud"},
		[]string{"agent"}, time.Now())
	if err := store.Remember(ctx, rec); err != nil {
		t.Fatal(err)
	}

	out.Reset()
	if err := runDestinations(ctx, nil, &out, &errOut); err != nil {
		t.Fatalf("runDestinations default list: %v", err)
	}
	if !strings.Contains(out.String(), rec.ID) || !strings.Contains(out.String(), "openai") {
		t.Fatalf("list output missing record: %q", out.String())
	}

	// Bad flags must never echo argv secrets.
	out.Reset()
	errOut.Reset()
	badErr := runDestinations(ctx, []string{"-sk-SECRET-DEST-CLI"}, &out, &errOut)
	if badErr == nil || strings.Contains(badErr.Error()+out.String()+errOut.String(), "SECRET-DEST-CLI") {
		t.Fatalf("flag error leaked argv: err=%v out=%q errOut=%q", badErr, out.String(), errOut.String())
	}

	// Help returns flag.ErrHelp.
	out.Reset()
	errOut.Reset()
	if err := runDestinations(ctx, []string{"-h"}, &out, &errOut); !errors.Is(err, flag.ErrHelp) {
		t.Fatalf("-h err = %v, want flag.ErrHelp", err)
	}
	for _, want := range []string{"revoke <id>", "clear"} {
		if !strings.Contains(errOut.String(), want) {
			t.Errorf("-h does not name %q:\n%s", want, errOut.String())
		}
	}

	// Revoke invalid ID fails cleanly without echoing.
	if err := runDestinations(ctx, []string{"revoke", "sk-SECRET-ID"}, &out, &errOut); err == nil || strings.Contains(err.Error(), "SECRET-ID") {
		t.Fatalf("revoke invalid id = %v", err)
	}

	// Revoke valid ID succeeds.
	out.Reset()
	if err := runDestinations(ctx, []string{"revoke", rec.ID}, &out, &errOut); err != nil {
		t.Fatalf("revoke valid id: %v", err)
	}
	if !strings.Contains(out.String(), "revoked saved destination "+rec.ID) {
		t.Fatalf("revoke output = %q", out.String())
	}

	// Re-add and clear.
	if err := store.Remember(ctx, rec); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	if err := runDestinations(ctx, []string{"clear"}, &out, &errOut); err != nil {
		t.Fatalf("clear: %v", err)
	}
	if !strings.Contains(out.String(), "saved destinations cleared (1 removed)") {
		t.Fatalf("clear output = %q", out.String())
	}
}

// newTOFUTestAdmission is an interactive admission over edges whose cloud
// provider is remembered under profile curated/cloud in store. alpha is
// keyless, so its approval lives only in the session.
func newTOFUTestAdmission(t *testing.T, store *destinationTrustStore, p *scriptedChoicePrompt, out *strings.Builder, edges ...provider.DestinationEdge) *destinationAdmission {
	t.Helper()
	ids := remoteGrantIdentities(testCloudConfig(t, "${TEST_TOFU_KEY}"))
	ids["alpha"] = remoteGrantIdentity{apiFormat: "openai-compat", keyKind: "none"}
	adm, err := newDestinationAdmission(destinationAdmissionConfig{
		Gate:             provider.NewDestinationGate(),
		Edges:            edges,
		Interactive:      true,
		PromptChoice:     p.fn(),
		Out:              out,
		RemoteIdentities: ids,
		TOFUEligible:     true,
		TOFUStore:        store,
		TOFUOrigin:       destinationTrustOrigin{Kind: "profile", ID: "curated/cloud"},
	})
	if err != nil {
		t.Fatal(err)
	}
	return adm
}

func rememberedCloudRecord(t *testing.T) destinationTrustRecord {
	t.Helper()
	ids := remoteGrantIdentities(testCloudConfig(t, "${TEST_TOFU_KEY}"))
	return testTOFURecord(t, "cloud", "https://api.example.com", "openai-compat", ids["cloud"],
		destinationTrustOrigin{Kind: "profile", ID: "curated/cloud"}, []string{"agent"}, time.Now())
}

// A record that is gone while its directory sync failed must take the live
// authority with it: a retry finds no record, so nothing else would.
func TestREPLDestinationsUnconfirmedUpdateStillInvalidates(t *testing.T) {
	ctx := context.Background()
	rec := rememberedCloudRecord(t)
	for _, tc := range []struct{ command, want string }{
		{"/destinations revoke " + rec.ID, "revoked saved destination " + rec.ID},
		{"/destinations clear", "saved destinations cleared (1 removed"},
	} {
		t.Run(tc.command, func(t *testing.T) {
			store, _, ws := testTOFUStore(t)
			if err := store.Remember(ctx, rec); err != nil {
				t.Fatal(err)
			}
			adm := newTOFUTestAdmission(t, store, &scriptedChoicePrompt{}, &strings.Builder{},
				provider.DestinationEdge{Purpose: "agent", Destination: admDest(t, "cloud", "https://api.example.com")})
			if err := adm.ensure(ctx); err != nil {
				t.Fatal(err)
			}
			store.ops.syncDir = func(*os.Root) error { return errors.New("synthetic sync failure") }
			sess := &replSession{root: ws, grants: newApprovalGrants(), destAdmission: adm, tofuStore: store}
			var out bytes.Buffer
			dispatchSlash(ctx, &out, sess, tc.command)
			if _, err := adm.gate.Bind(ctx, "agent", "cloud"); !errors.Is(err, provider.ErrDestinationDenied) {
				t.Errorf("gate.Bind = %v, want ErrDestinationDenied: the record is gone but live access stayed", err)
			}
			for _, want := range []string{tc.want, "live session authority invalidated", "warning: ", "could not be confirmed durable"} {
				if !strings.Contains(out.String(), want) {
					t.Errorf("output lacks %q:\n%s", want, out.String())
				}
			}
			if strings.Contains(out.String(), "synthetic") {
				t.Errorf("output carries the raw cause:\n%s", out.String())
			}
		})
	}
}

// The listings name the command that withdrew access, and show an approval the
// next admission reuses as allowed.
func TestGrantsListingAfterDestinationsCommands(t *testing.T) {
	ctx := context.Background()
	rec := rememberedCloudRecord(t)
	alpha, cloud := admDest(t, "alpha", "https://alpha.example.com"), admDest(t, "cloud", "https://api.example.com")
	for _, tc := range []struct {
		command, note string
		alpha         remoteState
		asks          []string // providers the next admission's one question names
	}{
		{"/destinations revoke " + rec.ID, "access withdrawn by /destinations revoke", remoteAllowedEarlier, []string{"cloud"}},
		{"/destinations clear", "access cleared by /destinations clear", remoteNotAllowed, []string{"alpha", "cloud"}},
		{"/grants clear", "access cleared by /grants clear", remoteNotAllowed, []string{"alpha", "cloud"}},
	} {
		t.Run(tc.command, func(t *testing.T) {
			store, _, ws := testTOFUStore(t)
			if err := store.Remember(ctx, rec); err != nil {
				t.Fatal(err)
			}
			p := &scriptedChoicePrompt{answers: []string{"y", "y"}}
			adm := newTOFUTestAdmission(t, store, p, &strings.Builder{},
				provider.DestinationEdge{Purpose: "summarize", Destination: alpha},
				provider.DestinationEdge{Purpose: "agent", Destination: cloud})
			if err := adm.ensure(ctx); err != nil {
				t.Fatal(err)
			}
			sess := &replSession{
				root: ws, grants: newApprovalGrants(), destAdmission: adm, tofuStore: store,
				tofuSuppressed: adm.tofuSuppressed,
			}
			dispatchSlash(ctx, &bytes.Buffer{}, sess, tc.command)

			var out bytes.Buffer
			dispatchSlash(ctx, &out, sess, "/grants")
			var status strings.Builder
			if err := adm.renderStatus(&status, consoleStyle{false, 80}, adm.edges); err != nil {
				t.Fatal(err)
			}
			for name, got := range map[string]string{"/grants": out.String(), "/status": status.String()} {
				if !strings.Contains(flat(got), tc.note) {
					t.Errorf("%s lacks %q:\n%s", name, tc.note, got)
				}
				if !strings.Contains(destBlock(got, "alpha"), tc.alpha.text()) || !strings.Contains(destBlock(got, "cloud"), remoteNotAllowed.text()) {
					t.Errorf("%s states: want alpha %q, cloud %q:\n%s", name, tc.alpha.text(), remoteNotAllowed.text(), got)
				}
			}

			if err := adm.ensure(ctx); err != nil {
				t.Fatal(err)
			}
			question := p.prompts[len(p.prompts)-1]
			for _, name := range []string{"alpha", "cloud"} {
				if got, want := strings.Contains(question, name), slices.Contains(tc.asks, name); got != want {
					t.Errorf("next question names %s = %v, want %v: %q", name, got, want, question)
				}
			}
			out.Reset()
			dispatchSlash(ctx, &out, sess, "/grants")
			if strings.Contains(out.String(), "access ") {
				t.Errorf("/grants still shows the note after re-admission:\n%s", out.String())
			}
		})
	}
}

// After [a], the note must not claim "this session only" when the record may
// already be on disk, and a failure that saved nothing names its cause.
func TestTOFURememberFailureNotes(t *testing.T) {
	ctx := context.Background()
	edge := provider.DestinationEdge{Purpose: "agent", Destination: admDest(t, "cloud", "https://api.example.com")}
	for _, tc := range []struct {
		name          string
		breakStore    func(*destinationTrustStore)
		want, exclude string
		saved         int
	}{
		{"published but not confirmed", func(s *destinationTrustStore) {
			published, rename, syncDir := false, s.ops.rename, s.ops.syncDir
			s.ops.rename = func(r *os.Root, from, to string) error { published = true; return rename(r, from, to) }
			s.ops.syncDir = func(r *os.Root) error {
				if published {
					return errors.New("synthetic sync failure")
				}
				return syncDir(r)
			}
		}, "check with /destinations", "this session only", 1},
		{"not published", func(s *destinationTrustStore) {
			s.ops.rename = func(*os.Root, string, string) error { return destTrustBusyErr(nil) }
		}, "this session only: the saved destination trust store is busy in another process", "check with /destinations", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store, _, _ := testTOFUStore(t)
			tc.breakStore(store)
			var out strings.Builder
			if err := newTOFUTestAdmission(t, store, &scriptedChoicePrompt{answers: []string{"a"}}, &out, edge).ensure(ctx); err != nil {
				t.Fatal(err)
			}
			if got := out.String(); !strings.Contains(got, tc.want) || strings.Contains(got, tc.exclude) || strings.Contains(got, "synthetic") {
				t.Errorf("note: want %q, without %q or the raw cause:\n%s", tc.want, tc.exclude, got)
			}
			if recs, err := store.List(ctx); err != nil || len(recs) != tc.saved {
				t.Errorf("saved records = (%d, %v), want %d", len(recs), err, tc.saved)
			}
		})
	}
}
