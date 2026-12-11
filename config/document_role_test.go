package config

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math"
	"os"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/kstruzzieri/go-llm/provider"
)

// roleFixture: one provider, three roles, two routes. "spare" is
// unrouted and unreferenced (removable); "fast" is agent's fallback;
// "agent" is routed. The unknown members pin raw preservation.
const roleFixture = `{
  "providers": {
    "local": {"base_url": "http://localhost:1", "api_format": "openai-compat",
      "slot_discovery": true, "future_provider_field": true}
  },
  "models": {
    "agent": {"name": "m1", "provider": "local", "type": "moe",
      "description": "keep me", "parameters": "30B", "context_window": 32768,
      "capabilities": ["chat", "stream"], "fallbacks": ["fast"],
      "options": {"temperature": 0.2}, "slots": 2,
      "think_mode": "always", "think_tags": {"open": "<t>", "close": "</t>"},
      "future_role_field": {"nested": [1, 2], "dup": 1, "dup": 2}},
    "fast": {"name": "m2", "provider": "local", "type": "dense"},
    "spare": {"name": "m3", "provider": "local", "type": "dense",
      "stale_spare_field": true}
  },
  "defaults": {"agent": "agent", "chat": "fast"}
}`

func TestUnbindUseCase(t *testing.T) {
	d := loadTestDoc(t, roleFixture)
	if err := d.UnbindUseCase("chat"); err != nil {
		t.Fatal(err)
	}
	if _, ok := d.authored.Defaults["chat"]; ok {
		t.Fatal("authored still bound")
	}
	if _, ok := d.Config().Defaults["chat"]; ok {
		t.Fatal("effective still bound")
	}
}

// Unbinding "agent" is generically valid: defaults["agent"] is a
// NewDocument birth guarantee, not a standing invariant (spec ground truth).
func TestUnbindUseCaseAgentAllowed(t *testing.T) {
	d := loadTestDoc(t, roleFixture)
	if err := d.UnbindUseCase("agent"); err != nil {
		t.Fatal(err)
	}
}

func TestUnbindUseCaseRefusals(t *testing.T) {
	d := loadTestDoc(t, roleFixture)
	assertDiag(t, d.UnbindUseCase(""), CodeInvalidArgument, SubjectNone, "")
	assertDiag(t, d.UnbindUseCase("missing"), CodeUseCaseNotFound, SubjectUseCase, "missing")
}

// The rendered defaults map loses only the requested use case. Decode the
// map instead of scanning for "chat", which also appears as a capability.
func TestUnbindUseCaseRender(t *testing.T) {
	d := loadTestDoc(t, roleFixture)
	if err := d.UnbindUseCase("chat"); err != nil {
		t.Fatal(err)
	}
	path := d.Origin().Path
	if err := d.SaveReplace(path, d.Revision()); err != nil {
		t.Fatal(err)
	}
	out, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var rendered struct {
		Defaults map[string]string `json:"defaults"`
	}
	if err := json.Unmarshal(out, &rendered); err != nil {
		t.Fatal(err)
	}
	if _, ok := rendered.Defaults["chat"]; ok {
		t.Fatalf("published defaults still carry chat: %v", rendered.Defaults)
	}
	if rendered.Defaults["agent"] != "agent" {
		t.Fatalf("unrelated default changed: %v", rendered.Defaults)
	}
}

func TestRemoveRole(t *testing.T) {
	d := loadTestDoc(t, roleFixture)
	if err := d.RemoveRole("spare"); err != nil {
		t.Fatal(err)
	}
	if _, ok := d.authored.Models["spare"]; ok {
		t.Fatal("authored still holds role")
	}
	if _, ok := d.modelDrops["spare"]; !ok {
		t.Fatal("tombstone not recorded")
	}
}

func TestRemoveRoleRefusesSelectorStateDrop(t *testing.T) {
	tests := []struct {
		name  string
		field string
	}{
		{"context window", `"context_window": 8192`},
		{"quality ctx ceiling", `"quality_ctx_ceiling": 32768`},
		{"sampling options", `"options": {"temperature": 0.2}`},
		{"capabilities", `"capabilities": ["chat"]`},
		{"think mode", `"think_mode": "always"`},
		{"think tags", `"think_tags": {"open": "<t>", "close": "</t>"}`},
		{"slots", `"slots": 2`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			raw := fmt.Sprintf(`{
  "providers": {"ollama": {"base_url": "http://localhost:11434", "api_format": "openai-compat", "slot_discovery": true}},
  "models": {
    "live": {"name": "shared", "provider": "ollama", "type": "dense"},
    "carrier": {"name": "shared", "type": "dense", %s}
  },
  "defaults": {"agent": "live"}
}`, tt.field)
			d := loadTestDoc(t, raw)

			err := d.RemoveRole("carrier")
			assertDiag(t, err, CodeRoleInUse, SubjectRole, "live")
			if _, ok := d.authored.Models["carrier"]; !ok {
				t.Errorf("RemoveRole(%q) removed the selector-state carrier after refusal", "carrier")
			}
		})
	}
}

func TestRemoveRoleAllowsRedundantSelectorState(t *testing.T) {
	const raw = `{
  "providers": {"local": {"base_url": "http://localhost:1", "api_format": "openai-compat", "slot_discovery": true}},
  "models": {
    "live": {"name": "shared", "provider": "local", "type": "dense",
      "context_window": 8192, "options": {"temperature": 0.2},
      "capabilities": ["chat", "stream"], "think_mode": "ALWAYS",
      "think_tags": {"open": "<t>", "close": "</t>"}, "slots": 2},
    "carrier": {"name": "shared", "provider": "local", "type": "dense",
      "context_window": 8192, "options": {"temperature": 0.2},
      "capabilities": ["STREAM", "CHAT"], "think_mode": "always",
      "think_tags": {"open": "<t>", "close": "</t>"}, "slots": 2}
  },
  "defaults": {"agent": "live"}
}`
	d := loadTestDoc(t, raw)

	if err := d.RemoveRole("carrier"); err != nil {
		t.Errorf("RemoveRole(%q) = %v, want nil for redundant selector state", "carrier", err)
	}
}

func TestRemoveRoleDerivedCapabilityFloor(t *testing.T) {
	tests := []struct {
		name             string
		apiFormat        string
		liveType         string
		carrierType      string
		liveCapabilities string
		wantRefusal      bool
	}{
		{
			name:        "embedding carrier and dense survivor",
			apiFormat:   "openai-compat",
			liveType:    "dense",
			carrierType: "embedding",
			wantRefusal: true,
		},
		{
			name:        "dense carrier and embedding survivor",
			apiFormat:   "openai-compat",
			liveType:    "embedding",
			carrierType: "dense",
			wantRefusal: true,
		},
		{
			name:        "dense carrier and moe survivor",
			apiFormat:   "openai-compat",
			liveType:    "moe",
			carrierType: "dense",
		},
		{
			name:        "redundant embedding carrier",
			apiFormat:   "openai-compat",
			liveType:    "embedding",
			carrierType: "embedding",
		},
		{
			name:             "surviving explicit override",
			apiFormat:        "openai-compat",
			liveType:         "dense",
			carrierType:      "embedding",
			liveCapabilities: `, "capabilities": ["chat", "embed", "generate", "stream"]`,
		},
		{
			name:        "native ollama",
			apiFormat:   "ollama",
			liveType:    "dense",
			carrierType: "embedding",
		},
		{
			name:        "default ollama format",
			liveType:    "dense",
			carrierType: "embedding",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			raw := fmt.Sprintf(`{
  "providers": {"ollama": {"base_url": "http://localhost:11434", "api_format": %q}},
  "models": {
    "live": {"name": "shared", "provider": "ollama", "type": %q%s},
    "carrier": {"name": "shared", "type": %q}
  },
  "defaults": {"agent": "live"}
}`, tt.apiFormat, tt.liveType, tt.liveCapabilities, tt.carrierType)
			d := loadTestDoc(t, raw)

			err := d.RemoveRole("carrier")
			if tt.wantRefusal {
				assertDiag(t, err, CodeRoleInUse, SubjectRole, "live")
				if _, ok := d.authored.Models["carrier"]; !ok || len(d.modelDrops) != 0 {
					t.Errorf("RemoveRole(%q) refusal state = models %v, drops %v; want carrier retained and no tombstone",
						"carrier", d.authored.Models, d.modelDrops)
				}
				return
			}
			if err != nil {
				t.Errorf("RemoveRole(%q) = %v, want nil", "carrier", err)
				return
			}
			if _, ok := d.Config().Models["carrier"]; ok {
				t.Errorf("RemoveRole(%q) left carrier in effective config", "carrier")
			}
		})
	}
}

func TestRemoveRoleRefusals(t *testing.T) {
	d := loadTestDoc(t, roleFixture)
	assertDiag(t, d.RemoveRole(""), CodeInvalidArgument, SubjectNone, "")
	assertDiag(t, d.RemoveRole("nope"), CodeRoleNotFound, SubjectRole, "nope")
	// Routed: "agent" is defaults["agent"] — first routing use case named.
	assertDiag(t, d.RemoveRole("agent"), CodeRoleInUse, SubjectUseCase, "agent")
	// Fallback-referenced: unbind "chat" first so only the fallback blocks.
	if err := d.UnbindUseCase("chat"); err != nil {
		t.Fatal(err)
	}
	assertDiag(t, d.RemoveRole("fast"), CodeRoleInUse, SubjectRole, "agent")
	// Refusals are transactional: nothing changed.
	if len(d.authored.Models) != 3 || len(d.modelDrops) != 0 {
		t.Fatalf("refusal mutated state: %v %v", d.authored.Models, d.modelDrops)
	}
}

// Defaults precedence over fallback scan: "fast" is BOTH routed (chat)
// and fallback-referenced (agent) in the fixture; the refusal names the
// use case, proving the defaults walk runs first.
func TestRemoveRolePrecedence(t *testing.T) {
	d := loadTestDoc(t, roleFixture)
	assertDiag(t, d.RemoveRole("fast"), CodeRoleInUse, SubjectUseCase, "chat")
}

// Removing the last role is generically valid (no minimum-models rule):
// remove routes first, then every role.
func TestRemoveAllRoles(t *testing.T) {
	d := loadTestDoc(t, roleFixture)
	for _, uc := range []string{"agent", "chat"} {
		if err := d.UnbindUseCase(uc); err != nil {
			t.Fatal(err)
		}
	}
	for _, role := range []string{"agent", "fast", "spare"} {
		if err := d.RemoveRole(role); err != nil {
			t.Fatalf("remove %s: %v", role, err)
		}
	}
}

// A removed role's raw entry (unknown members included) leaves the
// rendered bytes, and the tombstone survives to the save commit.
func TestRemoveRoleRender(t *testing.T) {
	d := loadTestDoc(t, roleFixture)
	if err := d.UnbindUseCase("agent"); err != nil {
		t.Fatal(err)
	}
	if err := d.RemoveRole("agent"); err != nil {
		t.Fatal(err)
	}
	path := d.Origin().Path
	if err := d.SaveReplace(path, d.Revision()); err != nil {
		t.Fatal(err)
	}
	out, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(out), "future_role_field") {
		t.Fatalf("removed role's raw members survived:\n%s", out)
	}
	if len(d.modelDrops) != 0 {
		t.Fatal("commitSavedLocked did not clear modelDrops")
	}
}

func eligibleAddOpts() SetRoleModelOpts {
	return SetRoleModelOpts{
		Requirements:   map[string]provider.Capability{"agent": provider.CapChat},
		Caps:           provider.CapChat | provider.CapStream,
		KnownMask:      provider.CapChat | provider.CapStream,
		ConfirmUnknown: true, // new roles are unrouted: unknown/no_requirements
	}
}

func TestAddRoleModel(t *testing.T) {
	d := loadTestDoc(t, roleFixture)
	facts := ModelFacts{
		Key:  provider.ModelKey{Provider: "local", Model: "m9"},
		Type: "dense", Parameters: "9B", ContextWindow: 8192,
	}
	if err := d.AddRoleModel("fresh", facts, eligibleAddOpts()); err != nil {
		t.Fatal(err)
	}
	m := d.authored.Models["fresh"]
	if m.Name != "m9" || m.Provider != "local" || m.Type != "dense" ||
		m.Parameters != "9B" || m.ContextWindow != 8192 {
		t.Fatalf("identity/capacity: %+v", m)
	}
	if m.Description != "" || m.Fallbacks != nil || m.Options != nil ||
		m.Capabilities != nil || m.ThinkMode != "" || m.ThinkTags != nil || m.Slots != 0 {
		t.Fatalf("new role not born minimal: %+v", m)
	}
}

func TestAddRoleModelRefusals(t *testing.T) {
	d := loadTestDoc(t, roleFixture)
	facts := ModelFacts{Key: provider.ModelKey{Provider: "local", Model: "m9"}, Type: "dense"}
	assertDiag(t, d.AddRoleModel("", facts, eligibleAddOpts()),
		CodeInvalidArgument, SubjectNone, "")
	assertDiag(t, d.AddRoleModel("x", ModelFacts{Type: "dense"}, eligibleAddOpts()),
		CodeInvalidArgument, SubjectNone, "")
	assertDiag(t, d.AddRoleModel("x", ModelFacts{Key: facts.Key, Type: "huge"}, eligibleAddOpts()),
		CodeInvalidArgument, SubjectNone, "")
	assertDiag(t, d.AddRoleModel("agent", facts, eligibleAddOpts()),
		CodeRoleExists, SubjectRole, "agent")
	assertDiag(t, d.AddRoleModel("x",
		ModelFacts{Key: provider.ModelKey{Provider: "ghost", Model: "m"}, Type: "dense"},
		eligibleAddOpts()), CodeProviderNotFound, SubjectProvider, "ghost")
	// Malformed capabilities override dies at the eligibility gate, before
	// any mutation. The finalize validate backstop shares code/subject but
	// a different message shape, so pin the gate's wrap to stay non-blind.
	opts := eligibleAddOpts()
	opts.Capabilities = []string{"bogus"}
	capErr := d.AddRoleModel("x2", facts, opts)
	assertDiag(t, capErr, CodeModelInvalid, SubjectRole, "x2")
	if !strings.Contains(capErr.Error(), `add role model "x2": capabilities:`) {
		t.Fatalf("refusal not from eligibility gate: %v", capErr)
	}
}

// Unrouted new role with no override: unknown/no_requirements requires
// ConfirmUnknown (amendment-5 consistency — spec checkbox 2).
func TestAddRoleModelUnroutedRequiresConfirm(t *testing.T) {
	d := loadTestDoc(t, roleFixture)
	facts := ModelFacts{Key: provider.ModelKey{Provider: "local", Model: "m9"}, Type: "dense"}
	opts := eligibleAddOpts()
	opts.ConfirmUnknown = false
	assertDiag(t, d.AddRoleModel("fresh", facts, opts),
		CodeEligibilityUnknown, SubjectRole, "fresh")
}

// A capabilities override joining a LIVE shared selector changes
// selector-wide truth: the gate evaluates existing selector roles. "agent"
// is routed and requires chat; an override without chat is ineligible.
func TestAddRoleModelOverrideGatesSelectorRoles(t *testing.T) {
	d := loadTestDoc(t, roleFixture)
	facts := ModelFacts{Key: provider.ModelKey{Provider: "local", Model: "m1"}, Type: "moe"}
	opts := SetRoleModelOpts{
		Requirements:   map[string]provider.Capability{"agent": provider.CapChat},
		Capabilities:   []string{"embed"}, // valid vocabulary, lacks chat
		ConfirmUnknown: true,
	}
	assertDiag(t, d.AddRoleModel("joiner", facts, opts),
		CodeEligibilityIneligible, SubjectRole, "joiner")
}

// Re-assertions install deep copies.
func TestAddRoleModelReassertions(t *testing.T) {
	d := loadTestDoc(t, roleFixture)
	facts := ModelFacts{Key: provider.ModelKey{Provider: "local", Model: "m9"}, Type: "dense"}
	caps := []string{"chat", "stream"}
	tags := &ThinkTagsConfig{Open: "<r>", Close: "</r>"}
	opts := eligibleAddOpts()
	opts.Capabilities, opts.ThinkMode, opts.ThinkTags = caps, "toggle", tags
	if err := d.AddRoleModel("fresh", facts, opts); err != nil {
		t.Fatal(err)
	}
	caps[0] = "mutated"
	tags.Open = "<mutated>"
	m := d.authored.Models["fresh"]
	if m.Capabilities[0] != "chat" || m.ThinkTags.Open != "<r>" || m.ThinkMode != "toggle" {
		t.Fatalf("aliased inputs: %+v", m)
	}
}

// Resurrection pin (the tombstone acceptance behavior): remove a role
// whose raw entry has unknown members, re-add the same name, save — the
// stale members must NOT come back.
func TestAddRoleModelNoResurrection(t *testing.T) {
	d := loadTestDoc(t, roleFixture)
	if err := d.UnbindUseCase("agent"); err != nil {
		t.Fatal(err)
	}
	if err := d.RemoveRole("agent"); err != nil {
		t.Fatal(err)
	}
	facts := ModelFacts{Key: provider.ModelKey{Provider: "local", Model: "m9"}, Type: "dense"}
	if err := d.AddRoleModel("agent", facts, eligibleAddOpts()); err != nil {
		t.Fatal(err)
	}
	path := d.Origin().Path
	if err := d.SaveReplace(path, d.Revision()); err != nil {
		t.Fatal(err)
	}
	out, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(out), "future_role_field") {
		t.Fatalf("stale raw members resurrected:\n%s", out)
	}
	if !strings.Contains(string(out), `"m9"`) {
		t.Fatalf("re-added role missing:\n%s", out)
	}
}

// The baseline-reset variant: removal is saved first, then the same role
// name is added and saved again. The old unknown subtree is gone from the
// new raw baseline and cannot return.
func TestAddRoleModelNoResurrectionAfterSavedRemoval(t *testing.T) {
	d := loadTestDoc(t, roleFixture)
	if err := d.UnbindUseCase("agent"); err != nil {
		t.Fatal(err)
	}
	if err := d.RemoveRole("agent"); err != nil {
		t.Fatal(err)
	}
	path := d.Origin().Path
	if err := d.SaveReplace(path, d.Revision()); err != nil {
		t.Fatal(err)
	}
	facts := ModelFacts{Key: provider.ModelKey{Provider: "local", Model: "m9"}, Type: "dense"}
	if err := d.AddRoleModel("agent", facts, eligibleAddOpts()); err != nil {
		t.Fatal(err)
	}
	if err := d.SaveReplace(path, d.Revision()); err != nil {
		t.Fatal(err)
	}
	out, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(out), "future_role_field") {
		t.Fatalf("saved stale raw members resurrected:\n%s", out)
	}
}

// Transactionality through a finalize-stage failure: an invalid re-asserted
// think mode passes the closure and dies at finalize; nothing changes.
func TestAddRoleModelFinalizeFailureTransactional(t *testing.T) {
	d := loadTestDoc(t, roleFixture)
	beforeEffective := d.Config()
	beforeRender := renderToString(t, d)
	beforeDrops, beforeSeeds := len(d.modelDrops), len(d.modelRawSeeds)
	facts := ModelFacts{Key: provider.ModelKey{Provider: "local", Model: "m9"}, Type: "dense"}
	opts := eligibleAddOpts()
	opts.ThinkMode = "sometimes"
	assertDiag(t, d.AddRoleModel("fresh", facts, opts), CodeThinkInvalid, SubjectRole, "fresh")
	if _, ok := d.authored.Models["fresh"]; ok {
		t.Fatal("failed mutation left the role behind")
	}
	if !reflect.DeepEqual(beforeEffective, d.Config()) || beforeRender != renderToString(t, d) {
		t.Fatal("effective view changed on failure")
	}
	if len(d.modelDrops) != beforeDrops || len(d.modelRawSeeds) != beforeSeeds {
		t.Fatal("raw bookkeeping changed on failure")
	}
}

// A providers-only document (validate requires only >= 1 provider) has a
// nil Models map after cloning; AddRoleModel materializes it.
func TestAddRoleModelMaterializesNilModels(t *testing.T) {
	body := `{"providers": {"local": {"base_url": "http://localhost:1"}}}`
	d := loadTestDoc(t, body)
	facts := ModelFacts{Key: provider.ModelKey{Provider: "local", Model: "m9"}, Type: "dense"}
	if err := d.AddRoleModel("first", facts, SetRoleModelOpts{ConfirmUnknown: true}); err != nil {
		t.Fatal(err)
	}
	if d.authored.Models["first"].Name != "m9" {
		t.Fatalf("role not created: %+v", d.authored.Models)
	}
}

func forkFacts() ModelFacts {
	return ModelFacts{
		Key:  provider.ModelKey{Provider: "local", Model: "m7"},
		Type: "moe", Parameters: "7B", ContextWindow: 4096,
	}
}

func forkOpts(confirm ...string) ForkRoleModelOpts {
	return ForkRoleModelOpts{
		SetRoleModelOpts: SetRoleModelOpts{ConfirmUnknown: true},
		ConfirmDrops:     confirm,
	}
}

// The fork overlay: role-level intent (Description, Fallbacks, Options)
// travels; identity/capacity from facts; caps/think/slots cleared unless
// re-asserted (SetRoleModel preservation table).
func TestForkRoleModelOverlay(t *testing.T) {
	d := loadTestDoc(t, roleFixture)
	if err := d.ForkRoleModel("agent", "agent-m", forkFacts(),
		forkOpts("slots", "think_tags")); err != nil {
		t.Fatal(err)
	}
	src := d.authored.Models["agent"]
	m := d.authored.Models["agent-m"]
	if m.Name != "m7" || m.Provider != "local" || m.Type != "moe" ||
		m.Parameters != "7B" || m.ContextWindow != 4096 {
		t.Fatalf("identity/capacity: %+v", m)
	}
	if m.Description != "keep me" || !reflect.DeepEqual(m.Fallbacks, src.Fallbacks) ||
		m.Options == nil || *m.Options.Temperature != 0.2 {
		t.Fatalf("role-level intent not copied: %+v", m)
	}
	if m.Capabilities != nil || m.ThinkMode != "" || m.ThinkTags != nil || m.Slots != 0 {
		t.Fatalf("model-specific fields not cleared: %+v", m)
	}
	// Deep copy: mutating the fork's Options cannot reach the source.
	*m.Options.Temperature = 0.9
	m.Fallbacks[0] = "mutated"
	if *d.authored.Models["agent"].Options.Temperature != 0.2 {
		t.Fatal("Options aliased between source and fork")
	}
	if d.authored.Models["agent"].Fallbacks[0] != "fast" {
		t.Fatal("Fallbacks aliased between source and fork")
	}
	// Source untouched.
	if src.Slots != 2 || src.ThinkTags == nil {
		t.Fatalf("source mutated: %+v", src)
	}
}

// Drop confirmation: exact sorted match or refusal BEFORE mutation, with
// the computed set extractable via DropSetOf.
func TestForkRoleModelDropConfirmation(t *testing.T) {
	cases := []struct {
		name    string
		confirm []string
	}{
		{"missing", nil},
		{"partial", []string{"slots"}},
		{"unknown-token", []string{"slots", "think_tags", "capabilities"}},
		{"duplicate", []string{"slots", "slots", "think_tags"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			d := loadTestDoc(t, roleFixture)
			err := d.ForkRoleModel("agent", "agent-m", forkFacts(), forkOpts(tc.confirm...))
			if err == nil {
				t.Fatal("expected refusal")
			}
			if _, ok := d.authored.Models["agent-m"]; ok {
				t.Fatal("refusal mutated the document")
			}
			switch tc.name {
			case "unknown-token", "duplicate":
				assertDiag(t, err, CodeInvalidArgument, SubjectNone, "")
			default:
				assertDiag(t, err, CodeDropConfirmationRequired, SubjectRole, "agent")
				drops, ok := DropSetOf(err)
				if !ok || !slices.Equal(drops, []string{"slots", "think_tags"}) {
					t.Fatalf("DropSetOf = %v, %v", drops, ok)
				}
			}
		})
	}
}

// Pin every ThinkTags present/absent × Slots set/unset combination. A
// valid-vocabulary superset is a confirmation mismatch, not invalid input.
func TestForkRoleModelDropSetAllCombinations(t *testing.T) {
	cases := []struct {
		name     string
		hasSlots bool
		hasTags  bool
		want     []string
	}{
		{"neither", false, false, nil},
		{"slots-only", true, false, []string{"slots"}},
		{"tags-only", false, true, []string{"think_tags"}},
		{"both", true, true, []string{"slots", "think_tags"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			body := roleFixture
			if !tc.hasSlots {
				body = strings.Replace(body, `"slots": 2,`, "", 1)
			}
			if !tc.hasTags {
				body = strings.Replace(body,
					`"think_tags": {"open": "<t>", "close": "</t>"},`, "", 1)
			}
			d := loadTestDoc(t, body)
			if err := d.ForkRoleModel("agent", "agent-m", forkFacts(),
				forkOpts(tc.want...)); err != nil {
				t.Fatal(err)
			}
		})
	}

	body := strings.Replace(roleFixture,
		`"think_tags": {"open": "<t>", "close": "</t>"},`, "", 1)
	d := loadTestDoc(t, body) // slots-only
	err := d.ForkRoleModel("agent", "agent-m", forkFacts(),
		forkOpts("slots", "think_tags"))
	assertDiag(t, err, CodeDropConfirmationRequired, SubjectRole, "agent")
	drops, ok := DropSetOf(err)
	if !ok || !slices.Equal(drops, []string{"slots"}) {
		t.Fatalf("DropSetOf = %v, %v", drops, ok)
	}

	// Wrong token, same length: slots-only source confirmed with think_tags.
	d2 := loadTestDoc(t, body)
	err = d2.ForkRoleModel("agent", "agent-m", forkFacts(), forkOpts("think_tags"))
	assertDiag(t, err, CodeDropConfirmationRequired, SubjectRole, "agent")
	if drops, ok := DropSetOf(err); !ok || !slices.Equal(drops, []string{"slots"}) {
		t.Fatalf("DropSetOf = %v, %v", drops, ok)
	}
}

// A re-asserted ThinkTags is not a drop; a source without think_tags/slots
// requires an empty confirmation; unordered confirmation is accepted
// (compared sorted).
func TestForkRoleModelDropSetVariants(t *testing.T) {
	d := loadTestDoc(t, roleFixture)
	opts := forkOpts("slots")
	opts.ThinkTags = &ThinkTagsConfig{Open: "<n>", Close: "</n>"}
	if err := d.ForkRoleModel("agent", "agent-m", forkFacts(), opts); err != nil {
		t.Fatal(err)
	}
	if d.authored.Models["agent-m"].ThinkTags.Open != "<n>" {
		t.Fatal("re-asserted think tags missing")
	}
	// fast: no think_tags, no slots -> empty drop set, empty confirm.
	if err := d.ForkRoleModel("fast", "fast-m", forkFacts(), forkOpts()); err != nil {
		t.Fatal(err)
	}
	// Unordered confirmation.
	if err := d.ForkRoleModel("agent", "agent-m2", forkFacts(),
		forkOpts("think_tags", "slots")); err != nil {
		t.Fatal(err)
	}
}

func TestForkRoleModelRefusals(t *testing.T) {
	d := loadTestDoc(t, roleFixture)
	assertDiag(t, d.ForkRoleModel("", "x", forkFacts(), forkOpts()),
		CodeInvalidArgument, SubjectNone, "")
	assertDiag(t, d.ForkRoleModel("agent", "", forkFacts(), forkOpts()),
		CodeInvalidArgument, SubjectNone, "")
	missingModel := forkFacts()
	missingModel.Key.Model = ""
	assertDiag(t, d.ForkRoleModel("agent", "x", missingModel, forkOpts()),
		CodeInvalidArgument, SubjectNone, "")
	badType := forkFacts()
	badType.Type = "quantum"
	assertDiag(t, d.ForkRoleModel("agent", "x", badType, forkOpts()),
		CodeInvalidArgument, SubjectNone, "")
	assertDiag(t, d.ForkRoleModel("ghost", "x", forkFacts(), forkOpts()),
		CodeRoleNotFound, SubjectRole, "ghost")
	assertDiag(t, d.ForkRoleModel("agent", "fast", forkFacts(), forkOpts("slots", "think_tags")),
		CodeRoleExists, SubjectRole, "fast")
	bad := forkFacts()
	bad.Key.Provider = "ghost"
	assertDiag(t, d.ForkRoleModel("agent", "x", bad, forkOpts("slots", "think_tags")),
		CodeProviderNotFound, SubjectProvider, "ghost")
	// Malformed capabilities override dies at the eligibility gate, before
	// any mutation. The finalize validate backstop shares code/subject but
	// a different message shape, so pin the gate's wrap to stay non-blind.
	fopts := forkOpts("slots", "think_tags")
	fopts.Capabilities = []string{"bogus"}
	capErr := d.ForkRoleModel("agent", "x2", forkFacts(), fopts)
	assertDiag(t, capErr, CodeModelInvalid, SubjectRole, "x2")
	if !strings.Contains(capErr.Error(), `fork role model "x2": capabilities:`) {
		t.Fatalf("refusal not from eligibility gate: %v", capErr)
	}
}

// Guard precedence is contract-visible. Malformed confirmation is checked
// only after facts, source, destination, and provider guards.
func TestForkRoleModelRefusalPrecedence(t *testing.T) {
	d := loadTestDoc(t, roleFixture)
	badDrops := forkOpts("bogus")
	assertDiag(t, d.ForkRoleModel("ghost", "x", forkFacts(), badDrops),
		CodeRoleNotFound, SubjectRole, "ghost")
	assertDiag(t, d.ForkRoleModel("agent", "fast", forkFacts(), badDrops),
		CodeRoleExists, SubjectRole, "fast")
	badProvider := forkFacts()
	badProvider.Key.Provider = "ghost"
	assertDiag(t, d.ForkRoleModel("agent", "x", badProvider, badDrops),
		CodeProviderNotFound, SubjectProvider, "ghost")
}

// A supplied capability override joining a live selector gates the existing
// selector role before the fork can mutate anything.
func TestForkRoleModelOverrideGatesSelectorRoles(t *testing.T) {
	d := loadTestDoc(t, roleFixture)
	facts := ModelFacts{Key: provider.ModelKey{Provider: "local", Model: "m1"}, Type: "moe"}
	opts := forkOpts("slots", "think_tags")
	opts.Capabilities = []string{"embed"}
	opts.Requirements = map[string]provider.Capability{"agent": provider.CapChat}
	assertDiag(t, d.ForkRoleModel("agent", "agent-m", facts, opts),
		CodeEligibilityIneligible, SubjectRole, "agent-m")
}

// Copied role-level intent still passes the normal finalize authority. A
// changed type that makes a copied fallback incompatible is refused.
func TestForkRoleModelCopiedFallbackMustRemainCompatible(t *testing.T) {
	d := loadTestDoc(t, roleFixture)
	before := renderToString(t, d)
	facts := forkFacts()
	facts.Type = "embedding"
	err := d.ForkRoleModel("agent", "agent-m", facts,
		forkOpts("slots", "think_tags"))
	assertDiag(t, err, CodeModelInvalid, SubjectRole, "agent-m")
	if renderToString(t, d) != before || len(d.modelRawSeeds) != 0 {
		t.Fatal("incompatible copied fallback mutated the document")
	}
}

// Fork transactionality through a finalize failure: re-asserted
// capabilities that conflict with the source selector's authored override
// die at validate's selector-conflict check when the fork keeps the same
// selector; the document is unchanged and no seed is registered.
func TestForkRoleModelFinalizeFailureTransactional(t *testing.T) {
	d := loadTestDoc(t, roleFixture)
	beforeEffective := d.Config()
	beforeRender := renderToString(t, d)
	beforeDrops, beforeSeeds := len(d.modelDrops), len(d.modelRawSeeds)
	sameSelector := ModelFacts{
		Key:  provider.ModelKey{Provider: "local", Model: "m1"},
		Type: "moe",
	}
	opts := forkOpts("slots", "think_tags")
	opts.Capabilities = []string{"chat"} // agent has ["chat","stream"]: conflict
	opts.Requirements = map[string]provider.Capability{"agent": provider.CapChat}
	err := d.ForkRoleModel("agent", "agent-m", sameSelector, opts)
	assertDiag(t, err, CodeSelectorConflict, SubjectRole, "agent")
	if _, ok := d.authored.Models["agent-m"]; ok {
		t.Fatal("failed fork left the role")
	}
	if !reflect.DeepEqual(beforeEffective, d.Config()) || beforeRender != renderToString(t, d) ||
		len(d.modelDrops) != beforeDrops || len(d.modelRawSeeds) != beforeSeeds {
		t.Fatal("failed fork changed authored/effective/raw bookkeeping state")
	}
}

func renderedModelEntries(t *testing.T, data []byte) map[string]json.RawMessage {
	t.Helper()
	var doc struct {
		Models map[string]json.RawMessage `json:"models"`
	}
	if err := json.Unmarshal(data, &doc); err != nil {
		t.Fatal(err)
	}
	return doc.Models
}

// ACCEPTANCE GATE (firn-ide#263 Slice B Task 0): unknown/future authored
// JSON members survive ForkRoleModel into the published bytes; the
// dropped think_tags/slots do not; the source entry equals its canonical
// pre-fork baseline. The unknown subtree's duplicate keys stay duplicated.
func TestForkRoleModelLosslessUnknownMembers(t *testing.T) {
	d := loadTestDoc(t, roleFixture)
	beforeEntries := renderedModelEntries(t, []byte(renderToString(t, d)))
	sourceBefore := append(json.RawMessage(nil), beforeEntries["agent"]...)
	if err := d.ForkRoleModel("agent", "agent-m", forkFacts(),
		forkOpts("slots", "think_tags")); err != nil {
		t.Fatal(err)
	}
	path := d.Origin().Path
	if err := d.SaveReplace(path, d.Revision()); err != nil {
		t.Fatal(err)
	}
	out, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	entries := renderedModelEntries(t, out)
	if !bytes.Equal(entries["agent"], sourceBefore) {
		t.Fatalf("source changed:\nbefore=%s\nafter=%s", sourceBefore, entries["agent"])
	}
	var source, fork map[string]json.RawMessage
	if err := json.Unmarshal(entries["agent"], &source); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(entries["agent-m"], &fork); err != nil {
		t.Fatal(err)
	}
	if fork == nil {
		t.Fatalf("fork missing from published bytes:\n%s", out)
	}
	if !bytes.Equal(fork["future_role_field"], source["future_role_field"]) ||
		bytes.Count(fork["future_role_field"], []byte(`"dup"`)) != 2 {
		t.Fatalf("unknown duplicate subtree changed: source=%s fork=%s",
			source["future_role_field"], fork["future_role_field"])
	}
	if _, ok := fork["think_tags"]; ok {
		t.Fatal("dropped think_tags survived in fork")
	}
	if _, ok := fork["slots"]; ok {
		t.Fatal("dropped slots survived in fork")
	}
	if string(fork["name"]) != `"m7"` {
		t.Fatalf("fork selector wrong: %s", fork["name"])
	}
	// Source keeps everything.
	if _, ok := source["think_tags"]; !ok {
		t.Fatal("source lost think_tags")
	}
	if string(source["future_role_field"]) == "" {
		t.Fatal("source lost unknown member")
	}
}

// Chained fork in one draft: A -> B, then fork B -> C carries A's unknown members.
func TestForkRoleModelChained(t *testing.T) {
	d := loadTestDoc(t, roleFixture)
	if err := d.ForkRoleModel("agent", "b", forkFacts(),
		forkOpts("slots", "think_tags")); err != nil {
		t.Fatal(err)
	}
	if err := d.ForkRoleModel("b", "c", forkFacts(), forkOpts()); err != nil {
		t.Fatal(err)
	}
	path := d.Origin().Path
	if err := d.SaveReplace(path, d.Revision()); err != nil {
		t.Fatal(err)
	}
	out, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var doc struct {
		Models map[string]map[string]json.RawMessage `json:"models"`
	}
	if err := json.Unmarshal(out, &doc); err != nil {
		t.Fatal(err)
	}
	if string(doc.Models["c"]["future_role_field"]) == "" {
		t.Fatal("chained fork lost the unknown member")
	}
}

// A source born in-draft has no raw continuity: fork succeeds with no seed.
func TestForkRoleModelFromInDraftRole(t *testing.T) {
	d := loadTestDoc(t, roleFixture)
	facts := ModelFacts{Key: provider.ModelKey{Provider: "local", Model: "m9"}, Type: "dense"}
	if err := d.AddRoleModel("fresh", facts, eligibleAddOpts()); err != nil {
		t.Fatal(err)
	}
	if err := d.ForkRoleModel("fresh", "fresh-m", forkFacts(), forkOpts()); err != nil {
		t.Fatal(err)
	}
	if _, ok := d.modelRawSeeds["fresh-m"]; ok {
		t.Fatal("seed registered for a source with no raw entry")
	}
}

// A source re-created after in-draft removal has no raw continuity either:
// the tombstone blocks the stale raw entry from seeding the fork.
func TestForkRoleModelTombstonedSource(t *testing.T) {
	d := loadTestDoc(t, roleFixture)
	if err := d.UnbindUseCase("agent"); err != nil {
		t.Fatal(err)
	}
	if err := d.RemoveRole("agent"); err != nil {
		t.Fatal(err)
	}
	facts := ModelFacts{Key: provider.ModelKey{Provider: "local", Model: "m9"}, Type: "dense"}
	if err := d.AddRoleModel("agent", facts, eligibleAddOpts()); err != nil {
		t.Fatal(err)
	}
	if err := d.ForkRoleModel("agent", "agent-m", forkFacts(), forkOpts()); err != nil {
		t.Fatal(err)
	}
	if _, ok := d.modelRawSeeds["agent-m"]; ok {
		t.Fatal("tombstoned source seeded stale raw members")
	}
}

// Removing a forked role deletes its pending seed (mutate diff rule).
func TestRemoveForkedRoleDeletesSeed(t *testing.T) {
	d := loadTestDoc(t, roleFixture)
	if err := d.ForkRoleModel("agent", "agent-m", forkFacts(),
		forkOpts("slots", "think_tags")); err != nil {
		t.Fatal(err)
	}
	if _, ok := d.modelRawSeeds["agent-m"]; !ok {
		t.Fatal("seed not registered")
	}
	if err := d.RemoveRole("agent-m"); err != nil {
		t.Fatal(err)
	}
	if _, ok := d.modelRawSeeds["agent-m"]; ok {
		t.Fatal("seed survived removal")
	}
}

// A removed target name may be reused by a fork in the same draft. The
// tombstone deletes the target's stale raw subtree, then the source seed wins.
func TestForkRoleModelReusedTargetUsesSourceSeed(t *testing.T) {
	d := loadTestDoc(t, roleFixture)
	if err := d.RemoveRole("spare"); err != nil {
		t.Fatal(err)
	}
	if err := d.ForkRoleModel("agent", "spare", forkFacts(),
		forkOpts("slots", "think_tags")); err != nil {
		t.Fatal(err)
	}
	if _, ok := d.modelDrops["spare"]; !ok {
		t.Fatal("reused target lost its tombstone")
	}
	if _, ok := d.modelRawSeeds["spare"]; !ok {
		t.Fatal("reused target did not receive the source seed")
	}
	path := d.Origin().Path
	if err := d.SaveReplace(path, d.Revision()); err != nil {
		t.Fatal(err)
	}
	out, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(renderedModelEntries(t, out)["spare"], &fields); err != nil {
		t.Fatal(err)
	}
	if fields["future_role_field"] == nil || fields["stale_spare_field"] != nil {
		t.Fatalf("wrong raw subtree won: %v", fields)
	}
}

// Ordinary pre-publication failure retains a fork seed and the old revision;
// retry still publishes the lossless fork.
func TestForkRoleModelFailedSaveRetry(t *testing.T) {
	d := loadTestDoc(t, roleFixture)
	if err := d.ForkRoleModel("agent", "agent-m", forkFacts(),
		forkOpts("slots", "think_tags")); err != nil {
		t.Fatal(err)
	}
	path, revision := d.Origin().Path, d.Revision()
	orig := publishReplaceFn
	t.Cleanup(func() { publishReplaceFn = orig })
	publishReplaceFn = func(string, []byte, string) error {
		return errors.New("injected pre-publication failure")
	}
	err := d.SaveReplace(path, revision)
	publishReplaceFn = orig
	if err == nil || d.Revision() != revision || d.modelRawSeeds["agent-m"] == nil {
		t.Fatalf("failed save consumed pending state: err=%v", err)
	}
	if err := d.SaveReplace(path, revision); err != nil {
		t.Fatal(err)
	}
	out, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(renderedModelEntries(t, out)["agent-m"], &fields); err != nil {
		t.Fatal(err)
	}
	if fields["future_role_field"] == nil {
		t.Fatal("retry lost fork seed")
	}
}

// The same retry invariant holds for a tombstoned remove/re-add: stale raw
// members remain suppressed after the failed publication and retry.
func TestAddRoleModelFailedSaveRetryDoesNotResurrect(t *testing.T) {
	d := loadTestDoc(t, roleFixture)
	if err := d.UnbindUseCase("agent"); err != nil {
		t.Fatal(err)
	}
	if err := d.RemoveRole("agent"); err != nil {
		t.Fatal(err)
	}
	facts := ModelFacts{Key: provider.ModelKey{Provider: "local", Model: "m9"}, Type: "dense"}
	if err := d.AddRoleModel("agent", facts, eligibleAddOpts()); err != nil {
		t.Fatal(err)
	}
	path, revision := d.Origin().Path, d.Revision()
	orig := publishReplaceFn
	t.Cleanup(func() { publishReplaceFn = orig })
	publishReplaceFn = func(string, []byte, string) error {
		return errors.New("injected pre-publication failure")
	}
	err := d.SaveReplace(path, revision)
	publishReplaceFn = orig
	if err == nil || d.Revision() != revision {
		t.Fatalf("failed save changed revision: err=%v", err)
	}
	if _, ok := d.modelDrops["agent"]; !ok {
		t.Fatal("failed save consumed tombstone")
	}
	if err := d.SaveReplace(path, revision); err != nil {
		t.Fatal(err)
	}
	out, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(out), "future_role_field") {
		t.Fatal("retry resurrected stale raw members")
	}
}

// Byte-stability: fork -> save publishes once; an immediate second save
// publishes nothing (seeds cleared at commit; published bytes canonical).
func TestForkRoleModelByteStability(t *testing.T) {
	d := loadTestDoc(t, roleFixture)
	if err := d.ForkRoleModel("agent", "agent-m", forkFacts(),
		forkOpts("slots", "think_tags")); err != nil {
		t.Fatal(err)
	}
	path := d.Origin().Path
	if err := d.SaveReplace(path, d.Revision()); err != nil {
		t.Fatal(err)
	}
	if len(d.modelRawSeeds) != 0 || len(d.modelDrops) != 0 {
		t.Fatal("commit did not clear model bookkeeping")
	}
	published := 0
	orig := publishReplaceFn
	publishReplaceFn = func(p string, data []byte, rev string) error {
		published++
		return orig(p, data, rev)
	}
	defer func() { publishReplaceFn = orig }()
	if err := d.SaveReplace(path, d.Revision()); err != nil {
		t.Fatal(err)
	}
	if published != 0 {
		t.Fatalf("no-op save published %d times", published)
	}
}

// ACCEPTANCE GATE (firn-ide#263 Slice B Task 0): omitted authored fields
// — ThinkTags, Slots, Options, Fallbacks, Description, unknown members —
// survive SetRoleOverrides; only capabilities/think_mode change.
func TestSetRoleOverridesLossless(t *testing.T) {
	d := loadTestDoc(t, roleFixture)
	var beforeFields map[string]json.RawMessage
	beforeEntry := renderedModelEntries(t, []byte(renderToString(t, d)))["agent"]
	if err := json.Unmarshal(beforeEntry, &beforeFields); err != nil {
		t.Fatal(err)
	}
	sel := provider.ModelKey{Provider: "local", Model: "m1"}
	ov := RoleOverrides{Capabilities: []string{"chat"}, ThinkMode: "toggle"}
	opts := SetRoleOverridesOpts{
		Requirements: map[string]provider.Capability{"agent": provider.CapChat},
	}
	if err := d.SetRoleOverrides(sel, ov, opts); err != nil {
		t.Fatal(err)
	}
	m := d.authored.Models["agent"]
	if !slices.Equal(m.Capabilities, []string{"chat"}) || m.ThinkMode != "toggle" {
		t.Fatalf("overrides not applied: %+v", m)
	}
	if m.ThinkTags == nil || m.Slots != 2 || m.Options == nil ||
		m.Description != "keep me" || len(m.Fallbacks) != 1 {
		t.Fatalf("omitted fields lost: %+v", m)
	}
	path := d.Origin().Path
	if err := d.SaveReplace(path, d.Revision()); err != nil {
		t.Fatal(err)
	}
	out, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var entry map[string]json.RawMessage
	if err := json.Unmarshal(renderedModelEntries(t, out)["agent"], &entry); err != nil {
		t.Fatal(err)
	}
	for key, want := range beforeFields {
		if key == "capabilities" || key == "think_mode" {
			continue
		}
		if !bytes.Equal(entry[key], want) {
			t.Fatalf("published bytes changed omitted field %q: before=%s after=%s",
				key, want, entry[key])
		}
	}
	for key := range entry {
		if key == "capabilities" || key == "think_mode" {
			continue
		}
		if _, existed := beforeFields[key]; !existed {
			t.Fatalf("published bytes added unrelated field %q", key)
		}
	}
	if string(entry["think_mode"]) != `"toggle"` {
		t.Fatalf("think_mode not published: %s", entry["think_mode"])
	}
	var caps []string
	if err := json.Unmarshal(entry["capabilities"], &caps); err != nil || !slices.Equal(caps, []string{"chat"}) {
		t.Fatalf("capabilities not published: %s (%v)", entry["capabilities"], err)
	}
}

func TestSetRoleOverridesNoOpByteStable(t *testing.T) {
	d := loadTestDoc(t, roleFixture)
	before := renderToString(t, d)
	err := d.SetRoleOverrides(
		provider.ModelKey{Provider: "local", Model: "m1"},
		RoleOverrides{Capabilities: []string{"chat", "stream"}, ThinkMode: "always"},
		SetRoleOverridesOpts{
			Requirements: map[string]provider.Capability{"agent": provider.CapChat},
		},
	)
	if err != nil {
		t.Fatal(err)
	}
	if after := renderToString(t, d); after != before {
		t.Fatalf("no-op override changed canonical bytes:\nbefore=%s\nafter=%s", before, after)
	}
}

// Selector-wide: every matching role gets identical values; clearing uses
// nil capabilities / empty think mode.
func TestSetRoleOverridesSelectorWideAndClear(t *testing.T) {
	d := loadTestDoc(t, roleFixture)
	// Put "spare" on agent's selector so two roles match.
	facts := ModelFacts{Key: provider.ModelKey{Provider: "local", Model: "m1"}, Type: "moe"}
	if _, err := d.SetRoleModel("spare", facts, SetRoleModelOpts{ConfirmUnknown: true}); err != nil {
		t.Fatal(err)
	}
	sel := provider.ModelKey{Provider: "local", Model: "m1"}
	ov := RoleOverrides{Capabilities: []string{"chat", "stream"}, ThinkMode: "auto"}
	opts := SetRoleOverridesOpts{ConfirmUnknown: true}
	if err := d.SetRoleOverrides(sel, ov, opts); err != nil {
		t.Fatal(err)
	}
	for _, role := range []string{"agent", "spare"} {
		m := d.authored.Models[role]
		if !slices.Equal(m.Capabilities, []string{"chat", "stream"}) || m.ThinkMode != "auto" {
			t.Fatalf("%s: not uniform: %+v", role, m)
		}
	}
	// Clear both.
	if err := d.SetRoleOverrides(sel, RoleOverrides{}, opts); err != nil {
		t.Fatal(err)
	}
	for _, role := range []string{"agent", "spare"} {
		m := d.authored.Models[role]
		if m.Capabilities != nil || m.ThinkMode != "" {
			t.Fatalf("%s: not cleared: %+v", role, m)
		}
		if role == "agent" && (m.ThinkTags == nil || m.Slots != 2) {
			t.Fatalf("clear touched omitted fields: %+v", m)
		}
	}
}

func TestSetRoleOverridesRefusals(t *testing.T) {
	d := loadTestDoc(t, roleFixture)
	opts := SetRoleOverridesOpts{ConfirmUnknown: true}
	assertDiag(t, d.SetRoleOverrides(provider.ModelKey{}, RoleOverrides{}, opts),
		CodeInvalidArgument, SubjectNone, "")
	assertDiag(t, d.SetRoleOverrides(provider.ModelKey{Provider: "local", Model: "m1"},
		RoleOverrides{Capabilities: []string{}}, opts),
		CodeInvalidArgument, SubjectNone, "")
	assertDiag(t, d.SetRoleOverrides(provider.ModelKey{Provider: "local", Model: "nope"},
		RoleOverrides{}, opts), CodeRoleNotFound, SubjectNone, "")
	assertDiag(t, d.SetRoleOverrides(provider.ModelKey{Provider: "local", Model: "m1"},
		RoleOverrides{Capabilities: []string{"bogus"}}, opts),
		CodeModelInvalid, SubjectRole, "agent")
}

// Eligibility: setting an override that removes a required capability from
// a routed selector refuses; clearing falls back to opts facts.
func TestSetRoleOverridesEligibility(t *testing.T) {
	d := loadTestDoc(t, roleFixture)
	sel := provider.ModelKey{Provider: "local", Model: "m1"}
	opts := SetRoleOverridesOpts{
		Requirements: map[string]provider.Capability{"agent": provider.CapToolCall},
	}
	assertDiag(t, d.SetRoleOverrides(sel, RoleOverrides{Capabilities: []string{"chat"}}, opts),
		CodeEligibilityIneligible, SubjectRole, "agent")
	// Clearing with unknown facts: requires ConfirmUnknown.
	clearOpts := SetRoleOverridesOpts{
		Requirements: map[string]provider.Capability{"agent": provider.CapChat},
	}
	assertDiag(t, d.SetRoleOverrides(sel, RoleOverrides{}, clearOpts),
		CodeEligibilityUnknown, SubjectRole, "agent")
	clearOpts.Caps = provider.CapChat | provider.CapStream
	clearOpts.KnownMask = provider.CapChat | provider.CapStream
	if err := d.SetRoleOverrides(sel, RoleOverrides{}, clearOpts); err != nil {
		t.Fatal(err)
	}
}

func TestSetRoleOverridesFinalizeFailureTransactional(t *testing.T) {
	d := loadTestDoc(t, roleFixture)
	beforeEffective := d.Config()
	beforeRender := renderToString(t, d)
	err := d.SetRoleOverrides(
		provider.ModelKey{Provider: "local", Model: "m1"},
		RoleOverrides{Capabilities: []string{"chat", "stream"}, ThinkMode: "sometimes"},
		SetRoleOverridesOpts{
			Requirements: map[string]provider.Capability{"agent": provider.CapChat},
		},
	)
	assertDiag(t, err, CodeThinkInvalid, SubjectRole, "agent")
	if !reflect.DeepEqual(beforeEffective, d.Config()) || beforeRender != renderToString(t, d) {
		t.Fatal("finalize refusal changed the document")
	}
}

// #479: a fork targets a different model; the source's ceiling stays behind.
func TestForkRoleModelClearsQualityCtxCeiling(t *testing.T) {
	d := loadTestDoc(t, `{
  "providers": {"local": {"base_url": "http://localhost:1", "api_format": "openai-compat"}},
  "models": {"agent": {"name": "m1", "provider": "local", "type": "dense", "quality_ctx_ceiling": 32768}},
  "defaults": {"agent": "agent"}
}`)
	if err := d.ForkRoleModel("agent", "agent-m", forkFacts(), forkOpts()); err != nil {
		t.Fatal(err)
	}
	if got := d.authored.Models["agent-m"].QualityCtxCeiling; got != 0 {
		t.Errorf("fork QualityCtxCeiling = %d, want 0", got)
	}
	if got := d.authored.Models["agent"].QualityCtxCeiling; got != 32768 {
		t.Errorf("source QualityCtxCeiling = %d, want 32768 untouched", got)
	}
}

// #479 R4: a fork onto the source's own provider/model keeps the ceiling,
// which is a fact about that model.
func TestForkRoleModelSameModelKeepsQualityCtxCeiling(t *testing.T) {
	d := loadTestDoc(t, `{
  "providers": {"local": {"base_url": "http://localhost:1", "api_format": "openai-compat"}},
  "models": {"agent": {"name": "m7", "provider": "local", "type": "moe", "quality_ctx_ceiling": 32768}},
  "defaults": {"agent": "agent"}
}`)
	if err := d.ForkRoleModel("agent", "agent-m", forkFacts(), forkOpts()); err != nil { // forkFacts: local/m7, moe
		t.Fatal(err)
	}
	if got := d.authored.Models["agent-m"].QualityCtxCeiling; got != 32768 {
		t.Errorf("same-model fork QualityCtxCeiling = %d, want 32768 kept", got)
	}
	if got := d.authored.Models["agent"].QualityCtxCeiling; got != 32768 {
		t.Errorf("source QualityCtxCeiling = %d, want 32768 untouched", got)
	}
}

// forkNilIntentGolden is the canonical saved models.json for a nil-intent
// fork of roleFixture's agent (#739 acceptance: "a fork with nil options is
// byte-identical to today's"). Captured on origin/develop 43bc5e5d, whose
// config/ package is unchanged since f4a52382 (the S1 plan's baseline), so
// these are the bytes f4a52382 writes. It must never be regenerated from a
// revision that changes fork or save behavior.
const forkNilIntentGolden = `{
  "defaults": {
    "agent": "agent",
    "chat": "fast"
  },
  "models": {
    "agent": {
      "capabilities": [
        "chat",
        "stream"
      ],
      "context_window": 32768,
      "description": "keep me",
      "fallbacks": [
        "fast"
      ],
      "future_role_field": {
        "nested": [
          1,
          2
        ],
        "dup": 1,
        "dup": 2
      },
      "name": "m1",
      "options": {
        "temperature": 0.2
      },
      "parameters": "30B",
      "provider": "local",
      "slots": 2,
      "think_mode": "always",
      "think_tags": {
        "close": "\u003c/t\u003e",
        "open": "\u003ct\u003e"
      },
      "type": "moe"
    },
    "agent-m": {
      "context_window": 4096,
      "description": "keep me",
      "fallbacks": [
        "fast"
      ],
      "future_role_field": {
        "nested": [
          1,
          2
        ],
        "dup": 1,
        "dup": 2
      },
      "name": "m7",
      "options": {
        "temperature": 0.2
      },
      "parameters": "7B",
      "provider": "local",
      "type": "moe"
    },
    "fast": {
      "name": "m2",
      "provider": "local",
      "type": "dense"
    },
    "spare": {
      "name": "m3",
      "provider": "local",
      "stale_spare_field": true,
      "type": "dense"
    }
  },
  "providers": {
    "local": {
      "api_format": "openai-compat",
      "base_url": "http://localhost:1",
      "future_provider_field": true,
      "slot_discovery": true,
      "timeout": "0s"
    }
  }
}
`

// A fork that leaves Description, Fallbacks and Options nil saves exactly
// the bytes the pre-#739 implementation saved. Unlike
// TestForkRoleModelByteStability, which compares two saves by one
// implementation, this pins the output against a frozen capture.
func TestForkRoleModelNilIntentGolden(t *testing.T) {
	d := loadTestDoc(t, roleFixture)
	if err := d.ForkRoleModel("agent", "agent-m", forkFacts(),
		forkOpts("slots", "think_tags")); err != nil {
		t.Fatal(err)
	}
	path := d.Origin().Path
	if err := d.SaveReplace(path, d.Revision()); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != forkNilIntentGolden {
		t.Fatalf("nil-intent fork bytes differ from the frozen capture:\n%s", got)
	}
}

// roleIntentFixture is roleFixture plus an embedding role (for the
// fallback kind rule) and an unknown member inside agent's options (for
// the stated nested-unknown behavior, #739).
const roleIntentFixture = `{
  "providers": {
    "local": {"base_url": "http://localhost:1", "api_format": "openai-compat",
      "slot_discovery": true, "future_provider_field": true}
  },
  "models": {
    "agent": {"name": "m1", "provider": "local", "type": "moe",
      "description": "keep me", "parameters": "30B", "context_window": 32768,
      "capabilities": ["chat", "stream"], "fallbacks": ["fast"],
      "options": {"temperature": 0.2, "future_opt": 1}, "slots": 2,
      "think_mode": "always", "think_tags": {"open": "<t>", "close": "</t>"},
      "future_role_field": {"nested": [1, 2], "dup": 1, "dup": 2}},
    "fast": {"name": "m2", "provider": "local", "type": "dense"},
    "spare": {"name": "m3", "provider": "local", "type": "dense",
      "stale_spare_field": true},
    "emb": {"name": "e1", "provider": "local", "type": "embedding"}
  },
  "defaults": {"agent": "agent", "chat": "fast"}
}`

// intentOp is one of the three setters #739 extends, run with intent opts
// on roleIntentFixture. target is the role the setter writes.
type intentOp struct {
	name, target string
	run          func(d *Document, opts SetRoleModelOpts) error
}

func intentOps() []intentOp {
	return []intentOp{
		{"add", "new", func(d *Document, o SetRoleModelOpts) error {
			return d.AddRoleModel("new", forkFacts(), o)
		}},
		{"set", "agent", func(d *Document, o SetRoleModelOpts) error {
			_, err := d.SetRoleModel("agent", forkFacts(), o)
			return err
		}},
		{"fork", "agent-m", func(d *Document, o SetRoleModelOpts) error {
			return forkIntent(d, forkFacts(), o)
		}},
	}
}

// forkIntent forks agent to agent-m with o as the embedded options and the
// drop confirmations agent needs, so the drop gate never refuses first
// (re-asserted think_tags are not dropped).
func forkIntent(d *Document, facts ModelFacts, o SetRoleModelOpts) error {
	fo := forkOpts("slots", "think_tags")
	if o.ThinkTags != nil {
		fo = forkOpts("slots")
	}
	o.ConfirmUnknown = true
	fo.SetRoleModelOpts = o
	return d.ForkRoleModel("agent", "agent-m", facts, fo)
}

// savedEntry saves d and returns the saved role entry decoded to its keys.
func savedEntry(t *testing.T, d *Document, role string) map[string]json.RawMessage {
	t.Helper()
	path := d.Origin().Path
	if err := d.SaveReplace(path, d.Revision()); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(renderedModelEntries(t, data)[role], &fields); err != nil {
		t.Fatal(err)
	}
	return fields
}

// savedOptions decodes entry's options object (nil when absent), values
// included, so a member saved with the wrong value is caught.
func savedOptions(t *testing.T, entry map[string]json.RawMessage) map[string]any {
	t.Helper()
	raw, ok := entry["options"]
	if !ok {
		return nil
	}
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatal(err)
	}
	return m
}

// docSnapshot is the state a refused mutation must leave unchanged. The
// render alone cannot see a leaked fork seed for a refused role, so the
// raw bookkeeping maps are compared directly, as are the effective config
// (expanded keys never reach the render) and the save identity.
type docSnapshot struct {
	authored      *Config
	effective     *Config
	render        string
	seeds         map[string]json.RawMessage
	drops         map[string]struct{}
	providerDrops map[string]struct{}
	revision      string
	origin        Origin
}

func snapshotDoc(t *testing.T, d *Document) docSnapshot {
	t.Helper()
	var seeds map[string]json.RawMessage
	if d.modelRawSeeds != nil {
		seeds = make(map[string]json.RawMessage, len(d.modelRawSeeds))
		for k, v := range d.modelRawSeeds {
			seeds[k] = append(json.RawMessage(nil), v...)
		}
	}
	return docSnapshot{
		authored: d.authored.clone(), effective: d.effective.clone(),
		render: renderToString(t, d), seeds: seeds, drops: maps.Clone(d.modelDrops),
		providerDrops: maps.Clone(d.providerDrops), revision: d.revision, origin: d.origin,
	}
}

// loadPendingDoc loads roleIntentFixture with unsaved raw bookkeeping in
// both maps (a fork seed for agent-p, a tombstone for spare), so a refusal
// that resets either map cannot pass the unchanged-state check.
func loadPendingDoc(t *testing.T) *Document {
	t.Helper()
	d := loadTestDoc(t, roleIntentFixture)
	facts := forkFacts()
	facts.Key.Model = "m8"
	if err := d.ForkRoleModel("agent", "agent-p", facts, forkOpts("slots", "think_tags")); err != nil {
		t.Fatal(err)
	}
	if err := d.RemoveRole("spare"); err != nil {
		t.Fatal(err)
	}
	if len(d.modelRawSeeds) == 0 || len(d.modelDrops) == 0 {
		t.Fatalf("setup: want pending seeds and drops, got %d and %d", len(d.modelRawSeeds), len(d.modelDrops))
	}
	return d
}

// renderedFields decodes role's entry from d's current render (no save).
func renderedFields(t *testing.T, d *Document, role string) map[string]json.RawMessage {
	t.Helper()
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(renderedModelEntries(t, []byte(renderToString(t, d)))[role], &fields); err != nil {
		t.Fatal(err)
	}
	return fields
}

func (s docSnapshot) assertUnchanged(t *testing.T, d *Document) {
	t.Helper()
	if !reflect.DeepEqual(s.authored, d.authored) || !reflect.DeepEqual(s.effective, d.effective) ||
		s.render != renderToString(t, d) ||
		!reflect.DeepEqual(s.seeds, d.modelRawSeeds) || !reflect.DeepEqual(s.drops, d.modelDrops) ||
		!reflect.DeepEqual(s.providerDrops, d.providerDrops) ||
		s.revision != d.revision || !reflect.DeepEqual(s.origin, d.origin) {
		t.Fatal("refused mutation changed authored, effective, rendered, raw bookkeeping or save identity state")
	}
}

func TestRoleIntentOptsSetOnEveryOperation(t *testing.T) {
	for _, op := range intentOps() {
		t.Run(op.name, func(t *testing.T) {
			d := loadTestDoc(t, roleIntentFixture)
			err := op.run(d, SetRoleModelOpts{
				ConfirmUnknown: true,
				Description:    provider.Ptr("routed"),
				Fallbacks:      provider.Ptr([]string{"spare"}),
				Options:        provider.Ptr(SamplingOptions{TopP: provider.Ptr(0.9)}),
			})
			if err != nil {
				t.Fatal(err)
			}
			m := d.authored.Models[op.target]
			if m.Description != "routed" || !slices.Equal(m.Fallbacks, []string{"spare"}) {
				t.Fatalf("description/fallbacks not set: %+v", m)
			}
			if m.Options == nil || m.Options.TopP == nil || *m.Options.TopP != 0.9 ||
				m.Options.Temperature != nil || m.Options.TopK != nil {
				t.Fatalf("options not replaced: %+v", m.Options)
			}
		})
	}
}

// D3: an emptied value clears, and the fork's raw seed (agent's entry,
// which has all three) cannot bring the key back at save.
func TestRoleIntentOptsEmptyClearsPublishedEntry(t *testing.T) {
	d := loadTestDoc(t, roleIntentFixture)
	agentBefore := append(json.RawMessage(nil),
		renderedModelEntries(t, []byte(renderToString(t, d)))["agent"]...)
	if err := forkIntent(d, forkFacts(), SetRoleModelOpts{
		Description: provider.Ptr(""),
		Fallbacks:   provider.Ptr([]string{}),
		Options:     provider.Ptr(SamplingOptions{}),
	}); err != nil {
		t.Fatal(err)
	}
	m := d.authored.Models["agent-m"]
	if m.Description != "" || m.Fallbacks != nil || m.Options != nil {
		t.Fatalf("authored not cleared to \"\", nil, nil: %+v", m)
	}
	entry := savedEntry(t, d, "agent-m")
	for _, k := range []string{"description", "fallbacks", "options"} {
		if _, ok := entry[k]; ok {
			t.Fatalf("saved agent-m kept %q: %s", k, entry[k])
		}
	}
	if _, ok := entry["future_role_field"]; !ok {
		t.Fatal("saved agent-m lost the unknown sibling member")
	}
	data, err := os.ReadFile(d.Origin().Path)
	if err != nil {
		t.Fatal(err)
	}
	if got := renderedModelEntries(t, data)["agent"]; !bytes.Equal(got, agentBefore) {
		t.Fatalf("source entry changed:\n%s\nwant:\n%s", got, agentBefore)
	}
}

// Stated behavior (A9): replacing options keeps unknown members of the raw
// options object and drops known ones not set; clearing removes the whole
// object; a clear is final only once saved.
func TestRoleIntentOptsUnknownOptionMembers(t *testing.T) {
	t.Run("replace", func(t *testing.T) {
		d := loadTestDoc(t, roleIntentFixture)
		if err := forkIntent(d, forkFacts(), SetRoleModelOpts{
			Options: provider.Ptr(SamplingOptions{TopP: provider.Ptr(0.9)}),
		}); err != nil {
			t.Fatal(err)
		}
		want := map[string]any{"future_opt": 1.0, "top_p": 0.9}
		if got := savedOptions(t, savedEntry(t, d, "agent-m")); !reflect.DeepEqual(got, want) {
			t.Fatalf("saved options = %v, want %v", got, want)
		}
	})
	t.Run("clear", func(t *testing.T) {
		d := loadTestDoc(t, roleIntentFixture)
		if err := forkIntent(d, forkFacts(), SetRoleModelOpts{
			Options: provider.Ptr(SamplingOptions{}),
		}); err != nil {
			t.Fatal(err)
		}
		if _, ok := savedEntry(t, d, "agent-m")["options"]; ok {
			t.Fatal("cleared options saved an options object")
		}
	})
	// The raw baseline moves only on save: a clear followed by a set before
	// saving brings the old unknown members back; a save in between removes
	// them for good.
	for _, c := range []struct {
		name      string
		saveClear bool
		want      map[string]any
	}{
		{"clear then set before save", false, map[string]any{"future_opt": 1.0, "top_p": 0.9}},
		{"clear, save, then set", true, map[string]any{"top_p": 0.9}},
	} {
		t.Run(c.name, func(t *testing.T) {
			d := loadTestDoc(t, roleIntentFixture)
			same := ModelFacts{Key: provider.ModelKey{Provider: "local", Model: "m1"}, Type: "moe"}
			set := func(so SamplingOptions) {
				t.Helper()
				if _, err := d.SetRoleModel("agent", same, SetRoleModelOpts{
					ConfirmUnknown: true, Options: provider.Ptr(so),
				}); err != nil {
					t.Fatal(err)
				}
			}
			set(SamplingOptions{})
			if d.authored.Models["agent"].Options != nil {
				t.Fatal("SetRoleModel did not clear authored options")
			}
			if _, ok := renderedFields(t, d, "agent")["options"]; ok {
				t.Fatal("cleared options still render an options object")
			}
			if c.saveClear {
				if _, ok := savedEntry(t, d, "agent")["options"]; ok {
					t.Fatal("cleared options saved an options object")
				}
			}
			set(SamplingOptions{TopP: provider.Ptr(0.9)})
			if got := savedOptions(t, savedEntry(t, d, "agent")); !reflect.DeepEqual(got, c.want) {
				t.Fatalf("saved options = %v, want %v", got, c.want)
			}
		})
	}
}

// D3: an options value whose only set field is an explicit zero is kept,
// not treated as empty. One field per case, so an emptiness check that
// overlooks either field fails.
func TestRoleIntentOptsExplicitZeroSurvives(t *testing.T) {
	for _, c := range []struct {
		name string
		so   SamplingOptions
		ok   func(o *SamplingOptions) bool
	}{
		{"temperature", SamplingOptions{Temperature: provider.Ptr(0.0)}, func(o *SamplingOptions) bool {
			return o.Temperature != nil && *o.Temperature == 0 && o.TopP == nil && o.TopK == nil
		}},
		{"top_k", SamplingOptions{TopK: provider.Ptr(0)}, func(o *SamplingOptions) bool {
			return o.TopK != nil && *o.TopK == 0 && o.Temperature == nil && o.TopP == nil
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			d := loadTestDoc(t, roleIntentFixture)
			if err := forkIntent(d, forkFacts(), SetRoleModelOpts{Options: provider.Ptr(c.so)}); err != nil {
				t.Fatal(err)
			}
			savedEntry(t, d, "agent-m")
			data, err := os.ReadFile(d.Origin().Path)
			if err != nil {
				t.Fatal(err)
			}
			o := loadTestDoc(t, string(data)).authored.Models["agent-m"].Options
			if o == nil || !c.ok(o) {
				t.Fatalf("explicit zero lost across save and reload: %+v", o)
			}
		})
	}
}

// Setting one intent field leaves the other two as nil would: kept on
// retarget, copied on fork. Checked in the saved entry, not just authored.
func TestRoleIntentOptsPartialKeepsOthers(t *testing.T) {
	same := ModelFacts{Key: provider.ModelKey{Provider: "local", Model: "m1"}, Type: "moe"}
	ops := []struct {
		name, target string
		run          func(d *Document, o SetRoleModelOpts) error
	}{
		{"set", "agent", func(d *Document, o SetRoleModelOpts) error {
			o.ConfirmUnknown = true
			_, err := d.SetRoleModel("agent", same, o)
			return err
		}},
		{"fork", "agent-m", func(d *Document, o SetRoleModelOpts) error {
			return forkIntent(d, forkFacts(), o)
		}},
	}
	// Each row sets one field to a value distinct from agent's, so a
	// setter that ignores the edit fails too; want is its saved JSON.
	fields := []struct {
		name, key, want string
		opts            SetRoleModelOpts
	}{
		{"description only", "description", `"routed"`,
			SetRoleModelOpts{Description: provider.Ptr("routed")}},
		{"fallbacks only", "fallbacks", `["spare","fast"]`,
			SetRoleModelOpts{Fallbacks: provider.Ptr([]string{"spare", "fast"})}},
		{"options only", "options", `{"future_opt":1,"top_p":0.5}`,
			SetRoleModelOpts{Options: provider.Ptr(SamplingOptions{TopP: provider.Ptr(0.5)})}},
	}
	for _, op := range ops {
		for _, f := range fields {
			t.Run(op.name+"/"+f.name, func(t *testing.T) {
				d := loadTestDoc(t, roleIntentFixture)
				want := renderedFields(t, d, "agent")
				if err := op.run(d, f.opts); err != nil {
					t.Fatal(err)
				}
				got := savedEntry(t, d, op.target)
				for _, k := range []string{"description", "fallbacks", "options"} {
					if k != f.key && !bytes.Equal(got[k], want[k]) {
						t.Fatalf("%s changed: %s, want %s", k, got[k], want[k])
					}
				}
				var gotSet, wantSet any
				if err := json.Unmarshal(got[f.key], &gotSet); err != nil {
					t.Fatalf("%s not saved: %v", f.key, err)
				}
				if err := json.Unmarshal([]byte(f.want), &wantSet); err != nil {
					t.Fatal(err)
				}
				if !reflect.DeepEqual(gotSet, wantSet) {
					t.Fatalf("%s = %s, want %s", f.key, got[f.key], f.want)
				}
			})
		}
	}
}

func TestRoleIntentOptsDeepCopied(t *testing.T) {
	d := loadTestDoc(t, roleIntentFixture)
	fb := []string{"spare"}
	so := SamplingOptions{Temperature: provider.Ptr(0.3), TopP: provider.Ptr(0.9), TopK: provider.Ptr(40)}
	desc := "routed"
	if err := forkIntent(d, forkFacts(), SetRoleModelOpts{
		Description: &desc, Fallbacks: &fb, Options: &so,
	}); err != nil {
		t.Fatal(err)
	}
	fb[0] = "mutated"
	*so.Temperature, *so.TopP, *so.TopK = 1.5, 0.1, 1
	m := d.authored.Models["agent-m"]
	if m.Fallbacks[0] != "spare" || *m.Options.Temperature != 0.3 ||
		*m.Options.TopP != 0.9 || *m.Options.TopK != 40 {
		t.Fatalf("authored state aliases the caller's values: %+v %+v", m.Fallbacks, *m.Options)
	}
}

func TestRoleIntentOptsFallbackRefusals(t *testing.T) {
	cases := []struct {
		name, subject, reason string
		run                   func(d *Document) error
	}{
		{"self", "agent-m", "lists itself as a fallback", func(d *Document) error {
			return forkIntent(d, forkFacts(), SetRoleModelOpts{Fallbacks: provider.Ptr([]string{"agent-m"})})
		}},
		{"unknown", "agent-m", "references unknown role", func(d *Document) error {
			return forkIntent(d, forkFacts(), SetRoleModelOpts{Fallbacks: provider.Ptr([]string{"nope"})})
		}},
		{"kind", "agent-m", "incompatible type", func(d *Document) error {
			return forkIntent(d, forkFacts(), SetRoleModelOpts{Fallbacks: provider.Ptr([]string{"emb"})})
		}},
		// The sorted cycle search starts at agent, though the setter edits fast.
		{"cycle", "agent", "circular fallback chain", func(d *Document) error {
			_, err := d.SetRoleModel("fast",
				ModelFacts{Key: provider.ModelKey{Provider: "local", Model: "m2"}, Type: "dense"},
				SetRoleModelOpts{ConfirmUnknown: true, Fallbacks: provider.Ptr([]string{"agent"})})
			return err
		}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			d := loadPendingDoc(t)
			before := snapshotDoc(t, d)
			err := c.run(d)
			assertDiag(t, err, CodeModelInvalid, SubjectRole, c.subject)
			if !strings.Contains(err.Error(), c.reason) {
				t.Fatalf("refused for the wrong reason: %v (want %q)", err, c.reason)
			}
			before.assertUnchanged(t, d)
		})
	}
}

// Review Focus 1 (A2): a value json.Marshal cannot encode must be refused
// before it enters the document, which could no longer be saved.
func TestRoleIntentOptsInvalidSamplingRefused(t *testing.T) {
	bad := []struct {
		name string
		so   SamplingOptions
	}{
		{"temperature NaN", SamplingOptions{Temperature: provider.Ptr(math.NaN())}},
		{"temperature +Inf", SamplingOptions{Temperature: provider.Ptr(math.Inf(1))}},
		{"top_p NaN", SamplingOptions{TopP: provider.Ptr(math.NaN())}},
		{"top_p -Inf", SamplingOptions{TopP: provider.Ptr(math.Inf(-1))}},
		{"top_p 0", SamplingOptions{TopP: provider.Ptr(0.0)}},
		{"top_k -1", SamplingOptions{TopK: provider.Ptr(-1)}},
	}
	for _, op := range intentOps() {
		for _, b := range bad {
			t.Run(op.name+"/"+b.name, func(t *testing.T) {
				d := loadPendingDoc(t)
				before := snapshotDoc(t, d)
				err := op.run(d, SetRoleModelOpts{ConfirmUnknown: true, Options: provider.Ptr(b.so)})
				assertDiag(t, err, CodeModelInvalid, SubjectRole, op.target)
				before.assertUnchanged(t, d)
			})
		}
	}
}

// Saving rewrites invalid UTF-8 to U+FFFD, so such text is refused up
// front: a description would be saved silently rewritten, and a fallback
// "\xff" would name a different role in the saved file (the existing
// "\uFFFD") than in memory.
func TestRoleIntentOptsInvalidUTF8Refused(t *testing.T) {
	fixture := strings.Replace(roleIntentFixture, `"fast": {`,
		`"\ufffd": {"name": "m9", "provider": "local", "type": "dense"},
    "fast": {`, 1)
	bad := []struct {
		name string
		opts SetRoleModelOpts
	}{
		{"description", SetRoleModelOpts{Description: provider.Ptr("private-note-marker\xff")}},
		{"fallback", SetRoleModelOpts{Fallbacks: provider.Ptr([]string{"\xff"})}},
		{"think_tags open", SetRoleModelOpts{ThinkTags: &ThinkTagsConfig{Open: "<t\xff>", Close: "</t>"}}},
		{"think_tags close", SetRoleModelOpts{ThinkTags: &ThinkTagsConfig{Open: "<t>", Close: "</t\xff>"}}},
	}
	for _, op := range intentOps() {
		for _, b := range bad {
			t.Run(op.name+"/"+b.name, func(t *testing.T) {
				d := loadTestDoc(t, fixture)
				if _, ok := d.authored.Models["\uFFFD"]; !ok {
					t.Fatal("setup: fixture lacks the U+FFFD role")
				}
				before := snapshotDoc(t, d)
				o := b.opts
				o.ConfirmUnknown = true
				err := op.run(d, o)
				assertDiag(t, err, CodeModelInvalid, SubjectRole, op.target)
				if !strings.Contains(err.Error(), "not valid UTF-8") {
					t.Fatalf("refused for the wrong reason: %v", err)
				}
				if strings.Contains(err.Error(), "private-note-marker") {
					t.Fatalf("error echoes the rejected description: %v", err)
				}
				before.assertUnchanged(t, d)
			})
		}
	}
}

// Saving applies the same U+FFFD rewrite to role names and facts: "\x80"
// is a different Go string from an existing "\uFFFD" role, so without this
// guard it passes the existence check and then collides with that role on
// save (and facts would be saved rewritten).
func TestRoleModelInvalidUTF8ArgumentsRefused(t *testing.T) {
	fixture := strings.Replace(roleIntentFixture, `"fast": {`,
		`"\ufffd": {"name": "m9", "provider": "local", "type": "dense"},
    "fast": {`, 1)
	o := SetRoleModelOpts{ConfirmUnknown: true, Fallbacks: provider.Ptr([]string{"missing"})}
	badFacts := func(mut func(*ModelFacts)) ModelFacts {
		f := forkFacts()
		mut(&f)
		return f
	}
	cases := []struct {
		name      string
		hasMarker bool
		run       func(d *Document) error
	}{
		{"add role name", false, func(d *Document) error { return d.AddRoleModel("\x80", forkFacts(), o) }},
		{"add role name no echo", true, func(d *Document) error { return d.AddRoleModel("SYNMARK\x80", forkFacts(), o) }},
		{"set role name no echo", true, func(d *Document) error {
			_, err := d.SetRoleModel("SYNMARK\x80", forkFacts(), o)
			return err
		}},
		{"fork role name", false, func(d *Document) error {
			fo := forkOpts("slots", "think_tags")
			fo.SetRoleModelOpts = o
			return d.ForkRoleModel("agent", "\x80", forkFacts(), fo)
		}},
		{"fork role name no echo", true, func(d *Document) error {
			fo := forkOpts("slots", "think_tags")
			fo.SetRoleModelOpts = o
			return d.ForkRoleModel("agent", "SYNMARK\x80", forkFacts(), fo)
		}},
		{"add provider", false, func(d *Document) error {
			return d.AddRoleModel("new", badFacts(func(f *ModelFacts) { f.Key.Provider = "local\xff" }), eligibleAddOpts())
		}},
		{"add provider no echo", true, func(d *Document) error {
			return d.AddRoleModel("new", badFacts(func(f *ModelFacts) { f.Key.Provider = "SYNMARK\xff" }), eligibleAddOpts())
		}},
		{"add model", false, func(d *Document) error {
			return d.AddRoleModel("new", badFacts(func(f *ModelFacts) { f.Key.Model = "m\x80" }), eligibleAddOpts())
		}},
		{"add model no echo", true, func(d *Document) error {
			return d.AddRoleModel("new", badFacts(func(f *ModelFacts) { f.Key.Model = "SYNMARK\x80" }), eligibleAddOpts())
		}},
		{"set parameters", false, func(d *Document) error {
			_, err := d.SetRoleModel("agent", badFacts(func(f *ModelFacts) { f.Parameters = "7B\x80" }),
				SetRoleModelOpts{ConfirmUnknown: true})
			return err
		}},
		{"set parameters no echo", true, func(d *Document) error {
			_, err := d.SetRoleModel("agent", badFacts(func(f *ModelFacts) { f.Parameters = "SYNMARK\x80" }),
				SetRoleModelOpts{ConfirmUnknown: true})
			return err
		}},
		{"fork model", false, func(d *Document) error {
			return forkIntent(d, badFacts(func(f *ModelFacts) { f.Key.Model = "m\x80" }), SetRoleModelOpts{})
		}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			d := loadTestDoc(t, fixture)
			before := snapshotDoc(t, d)
			err := c.run(d)
			assertDiag(t, err, CodeInvalidArgument, SubjectNone, "")
			if !strings.Contains(err.Error(), "not valid UTF-8") {
				t.Fatalf("refused for the wrong reason: %v", err)
			}
			if c.hasMarker {
				assertNoEcho(t, err, "SYNMARK")
			}
			before.assertUnchanged(t, d)
		})
	}
}

// Review Focus 5 (A10): roles on one selector share sampling defaults, so
// different non-nil options are a selector conflict; equal ones are fine.
func TestRoleIntentOptsSameSelectorOptions(t *testing.T) {
	same := ModelFacts{Key: provider.ModelKey{Provider: "local", Model: "m1"}, Type: "moe"}
	t.Run("different", func(t *testing.T) {
		d := loadTestDoc(t, roleIntentFixture)
		before := snapshotDoc(t, d)
		err := forkIntent(d, same, SetRoleModelOpts{
			Options: provider.Ptr(SamplingOptions{TopP: provider.Ptr(0.9)}),
		})
		assertDiag(t, err, CodeSelectorConflict, SubjectRole, "agent")
		before.assertUnchanged(t, d)
	})
	t.Run("equal", func(t *testing.T) {
		d := loadTestDoc(t, roleIntentFixture)
		if err := forkIntent(d, same, SetRoleModelOpts{
			Options: provider.Ptr(SamplingOptions{Temperature: provider.Ptr(0.2)}),
		}); err != nil {
			t.Fatal(err)
		}
	})
}
