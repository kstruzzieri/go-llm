package config

import (
	"encoding/json"
	"math"
	"path/filepath"
	"strings"
	"testing"

	"github.com/kstruzzieri/go-llm/provider"
)

func TestGolemDefaultsRoundTripThroughDocument(t *testing.T) {
	const raw = `{
  "providers": {
    "local": {"base_url": "http://127.0.0.1:8080", "api_format": "openai-compat"}
  },
  "models": {
    "agent": {"name": "gemma4:31b", "provider": "local", "type": "dense"},
    "fast": {"name": "qwen3.6:35b", "provider": "local", "type": "moe"},
    "coding": {"name": "qwen3-coder", "provider": "local", "type": "moe"}
  },
  "defaults": {
    "agent": "agent"
  },
  "golem": {
    "dispatch": true,
    "dispatch_role": "fast",
    "delegate": false,
    "delegate_role": "coding",
    "max_steps": 24,
    "escalation_profile": "user/cloud-claude",
    "warn_tokens": 500000,
    "warn_cost_usd": 1.75,
    "future_advisory_hint": "kept"
  }
}`
	doc, err := NewDocumentFromBytes([]byte(raw), Origin{Source: OriginExplicit})
	if err != nil {
		t.Fatalf("NewDocumentFromBytes: %v", err)
	}
	g := doc.Config().Golem
	if g == nil {
		t.Fatal("Golem is nil")
	}
	if g.Dispatch == nil || !*g.Dispatch || g.DispatchRole != "fast" {
		t.Fatalf("dispatch = (%v, %q), want (true, fast)", g.Dispatch, g.DispatchRole)
	}
	if g.Delegate == nil || *g.Delegate || g.DelegateRole != "coding" {
		t.Fatalf("delegate = (%v, %q), want (false, coding)", g.Delegate, g.DelegateRole)
	}
	if g.MaxSteps == nil || *g.MaxSteps != 24 {
		t.Fatalf("max_steps = %v, want 24", g.MaxSteps)
	}
	if g.EscalationProfile != "user/cloud-claude" {
		t.Fatalf("escalation_profile = %q, want user/cloud-claude", g.EscalationProfile)
	}
	if g.WarnTokens == nil || *g.WarnTokens != 500000 {
		t.Fatalf("warn_tokens = %v, want 500000", g.WarnTokens)
	}
	if g.WarnCostUSD == nil || *g.WarnCostUSD != 1.75 {
		t.Fatalf("warn_cost_usd = %v, want 1.75", g.WarnCostUSD)
	}

	// Mutating returned Config copy must not mutate Document.
	*g.Dispatch = false
	*g.MaxSteps = 99
	if !*doc.Config().Golem.Dispatch || *doc.Config().Golem.MaxSteps != 24 {
		t.Fatal("Document.Config() aliased GolemDefaults pointers")
	}

	// Save and reload via Document: every public field and benign unknown field round-trips.
	dest := filepath.Join(t.TempDir(), "profile.json")
	if err := doc.SaveNew(dest); err != nil {
		t.Fatalf("SaveNew: %v", err)
	}
	reloaded, err := LoadDocument(dest)
	if err != nil {
		t.Fatalf("LoadDocument: %v", err)
	}
	rg := reloaded.Config().Golem
	if rg == nil || rg.Dispatch == nil || !*rg.Dispatch || rg.DispatchRole != "fast" ||
		rg.Delegate == nil || *rg.Delegate || rg.DelegateRole != "coding" ||
		rg.MaxSteps == nil || *rg.MaxSteps != 24 ||
		rg.EscalationProfile != "user/cloud-claude" ||
		rg.WarnTokens == nil || *rg.WarnTokens != 500000 ||
		rg.WarnCostUSD == nil || *rg.WarnCostUSD != 1.75 {
		t.Fatalf("reloaded GolemDefaults = %+v", rg)
	}
	savedBytes := renderToString(t, reloaded)
	if !strings.Contains(savedBytes, `"future_advisory_hint": "kept"`) {
		t.Fatalf("unknown non-authority field lost on round-trip:\n%s", savedBytes)
	}
}

func TestGolemDefaultsValidation(t *testing.T) {
	cases := []struct {
		name    string
		golem   map[string]any
		code    ErrorCode
		kind    SubjectKind
		subject string
	}{
		{"unknown dispatch_role", map[string]any{"dispatch_role": "ghost"}, CodeDefaultsInvalid, SubjectRole, "ghost"},
		{"unknown delegate_role", map[string]any{"delegate_role": "ghost"}, CodeDefaultsInvalid, SubjectRole, "ghost"},
		{"max_steps zero", map[string]any{"max_steps": 0}, CodeDefaultsInvalid, SubjectNone, ""},
		{"max_steps negative", map[string]any{"max_steps": -5}, CodeDefaultsInvalid, SubjectNone, ""},
		{"max_steps above the limit", map[string]any{"max_steps": 201}, CodeDefaultsInvalid, SubjectNone, ""},
		{"invalid escalation_profile bare", map[string]any{"escalation_profile": "local"}, CodeDefaultsInvalid, SubjectNone, ""},
		{"invalid escalation_profile traversal", map[string]any{"escalation_profile": "user/../evil"}, CodeDefaultsInvalid, SubjectNone, ""},
		{"warn_tokens negative", map[string]any{"warn_tokens": -1}, CodeDefaultsInvalid, SubjectNone, ""},
		{"warn_cost_usd negative", map[string]any{"warn_cost_usd": -0.01}, CodeDefaultsInvalid, SubjectNone, ""},
		{"authority runtime_profile", map[string]any{"runtime_profile": "trusted"}, CodeDefaultsInvalid, SubjectNone, ""},
		{"authority permission_mode", map[string]any{"permission_mode": "auto"}, CodeDefaultsInvalid, SubjectNone, ""},
		{"authority sandbox", map[string]any{"sandbox": "host"}, CodeDefaultsInvalid, SubjectNone, ""},
		{"authority allow_write", map[string]any{"allow_write": true}, CodeDefaultsInvalid, SubjectNone, ""},
		{"authority allow_exec", map[string]any{"allow_exec": true}, CodeDefaultsInvalid, SubjectNone, ""},
		{"authority allow_destination", map[string]any{"allow_destination": []string{"p/https://x"}}, CodeDefaultsInvalid, SubjectNone, ""},
		{"authority grants", map[string]any{"grants": []string{"all"}}, CodeDefaultsInvalid, SubjectNone, ""},
		{"authority trust", map[string]any{"trust": true}, CodeDefaultsInvalid, SubjectNone, ""},
		{"authority strict_approval", map[string]any{"strict_approval": false}, CodeDefaultsInvalid, SubjectNone, ""},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			base := validBaseConfigMap()
			base["golem"] = tc.golem
			raw, err := json.Marshal(base)
			if err != nil {
				t.Fatal(err)
			}
			_, derr := NewDocumentFromBytes(raw, Origin{Source: OriginExplicit})
			assertDiag(t, derr, tc.code, tc.kind, tc.subject)
		})
	}

	// Programmatic Config with NaN/Inf warn_cost_usd must also fail validate().
	for name, badCost := range map[string]float64{"NaN": math.NaN(), "+Inf": math.Inf(1), "-Inf": math.Inf(-1)} {
		t.Run("programmatic_"+name, func(t *testing.T) {
			cfg := &Config{
				Providers: map[string]ProviderConfig{"p": {BaseURL: "http://localhost:1234"}},
				Models:    map[string]ModelConfig{"agent": {Name: "m", Provider: "p", Type: "dense"}},
				Golem:     &GolemDefaults{WarnCostUSD: provider.Ptr(badCost)},
			}
			assertDiag(t, cfg.validate(), CodeDefaultsInvalid, SubjectNone, "")
		})
	}

	// Zero warn_tokens and warn_cost_usd are explicitly allowed (disables warning).
	base := validBaseConfigMap()
	base["golem"] = map[string]any{"warn_tokens": 0, "warn_cost_usd": 0}
	raw, _ := json.Marshal(base)
	if _, err := NewDocumentFromBytes(raw, Origin{Source: OriginExplicit}); err != nil {
		t.Fatalf("zero warn thresholds should be valid: %v", err)
	}
}

func TestDocumentRemoveRoleBlockedByGolemDefaults(t *testing.T) {
	const body = `{
  "providers": {"p": {"base_url": "http://localhost:1234"}},
  "models": {
    "agent": {"name": "m1", "provider": "p", "type": "dense"},
    "fast": {"name": "m2", "provider": "p", "type": "moe"},
    "coding": {"name": "m3", "provider": "p", "type": "moe"}
  },
  "defaults": {"agent": "agent"},
  "golem": {
    "dispatch": true,
    "dispatch_role": "fast",
    "delegate": true,
    "delegate_role": "coding"
  }
}`
	doc, err := NewDocumentFromBytes([]byte(body), Origin{Source: OriginExplicit})
	if err != nil {
		t.Fatalf("NewDocumentFromBytes: %v", err)
	}
	assertDiag(t, doc.RemoveRole("fast"), CodeRoleInUse, SubjectRole, "fast")
	assertDiag(t, doc.RemoveRole("coding"), CodeRoleInUse, SubjectRole, "coding")
}

func TestCheckAuthoredUTF8RejectsInvalidGolemDefaults(t *testing.T) {
	cfg := &Config{
		Golem: &GolemDefaults{EscalationProfile: "user/\xff"},
	}
	assertDiag(t, checkAuthoredUTF8(cfg), CodeRenderError, SubjectNone, "")
}
