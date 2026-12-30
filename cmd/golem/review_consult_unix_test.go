//go:build unix

package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/kstruzzieri/go-llm/agent"
	"github.com/kstruzzieri/go-llm/agent/interceptor"
	"github.com/kstruzzieri/go-llm/analysis"
	"github.com/kstruzzieri/go-llm/recipe"
)

func consultJSONTranscript(t *testing.T, answer string) string {
	t.Helper()
	encoded, err := json.Marshal(answer)
	if err != nil {
		t.Fatal(err)
	}
	assistant := strings.Replace(consultAssistantOK, `"text":"OK"`, `"text":`+string(encoded), 1)
	result := strings.Replace(consultGoodResult, `"result":"OK"`, `"result":`+string(encoded), 1)
	return strings.Join([]string{consultValidInit, assistant, result}, "\n")
}

func TestReviewWithConsultantComparison(t *testing.T) {
	dir := initReviewTestRepo(t)
	if err := os.WriteFile(filepath.Join(dir, "main.go"), []byte("package main\n\nfunc add(a, b int) int { return a - b }\n"), 0o600); err != nil {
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

	t.Run("prerequisite refusals make zero model or consultant calls", func(t *testing.T) {
		h := newReviewTestHarness(t, dir, []string{"chat", "stream"}, sampleValidReviewJSON(nil, nil, "approve"), nil, "")
		h.srv.resetCounts()
		prior := makePrior()
		h.sess.advisory = prior

		// 1. Missing consultants.json
		var out1 bytes.Buffer
		dispatchSlash(t.Context(), &out1, h.sess, "/review --with claude")
		if !strings.Contains(out1.String(), "consult disabled: no consultants.json") {
			t.Fatalf("unexpected output: %q", out1.String())
		}
		if h.srv.totalRequests.Load() != 0 || h.sess.advisory != prior {
			t.Fatalf("refusal made %d requests or mutated advisory", h.srv.totalRequests.Load())
		}

		// 2. Missing -interceptors
		h.sess.consultants = fakeConsultants(t, "claude", consultJSONTranscript(t, sampleValidReviewJSON(nil, nil, "approve")))
		h.sess.interceptorsOn = false
		var out2 bytes.Buffer
		dispatchSlash(t.Context(), &out2, h.sess, "/review --with claude")
		if !strings.Contains(out2.String(), "consult requires -interceptors") {
			t.Fatalf("unexpected output: %q", out2.String())
		}
		if h.srv.totalRequests.Load() != 0 || h.sess.advisory != prior {
			t.Fatalf("refusal made %d requests or mutated advisory", h.srv.totalRequests.Load())
		}

		// 3. Unknown consultant
		h.sess.interceptorsOn = true
		var out3 bytes.Buffer
		dispatchSlash(t.Context(), &out3, h.sess, "/review --with nope")
		if !strings.Contains(out3.String(), `unknown consultant "nope"`) {
			t.Fatalf("unexpected output: %q", out3.String())
		}
		if h.srv.totalRequests.Load() != 0 || h.sess.advisory != prior {
			t.Fatalf("refusal made %d requests or mutated advisory", h.srv.totalRequests.Load())
		}
	})

	t.Run("agreement, local-only, consultant-only, and observed downgrade", func(t *testing.T) {
		localJSON := sampleValidReviewJSON([]map[string]any{
			{
				"id":             "F1",
				"severity":       "high",
				"location":       "./main.go:3",
				"why_it_matters": "local sees subtraction bug",
				"suggested_fix":  "return a + b",
				"evidence":       "observed",
				"excerpt":        "return a - b",
			},
			{
				"id":             "F2",
				"severity":       "low",
				"location":       "main.go:1",
				"why_it_matters": "local-only style concern",
				"suggested_fix":  "add package comment",
				"evidence":       "inferred",
			},
		}, nil, "block")

		consultJSON := sampleValidReviewJSON([]map[string]any{
			{
				"id":             "C1",
				"severity":       "high",
				"location":       "main.go:2-4",
				"why_it_matters": "consultant sees arithmetic defect",
				"suggested_fix":  "use + operator",
				"evidence":       "observed",
				"excerpt":        "func add(a, b int) int { return a - b }",
			},
			{
				"id":             "C2",
				"severity":       "medium",
				"location":       "README.md:10",
				"why_it_matters": "consultant-only doc issue",
				"suggested_fix":  "update docs",
				"evidence":       "inferred",
			},
		}, nil, "block")

		h := newReviewTestHarness(t, dir, []string{"chat", "stream"}, localJSON, nil, "")
		h.sess.interceptorsOn = true
		h.sess.orch = agent.New(&captureCaller{answer: "ok"}, agent.ContextManager{},
			agent.WithInterceptors(interceptor.Defaults()...))
		h.sess.consultants = fakeConsultants(t, "claude", consultJSONTranscript(t, consultJSON))
		h.sess.lastGoal = "PRIVATE_CHAT_MARKER"
		h.sess.reviewIntent = "Make addition work"

		var out bytes.Buffer
		dispatchSlash(t.Context(), &out, h.sess, "/review --with claude")
		got := out.String()
		for _, want := range []string{
			"consulting claude...",
			"### Cited by both (overlapping locations)",
			"- path: main.go",
			"local [F1]",
			"consultant [C1]",
			"### Local only",
			"- [F2]",
			"### Consultant only",
			"- [C2]",
			"may describe different issues",
			"staged for the next goal",
		} {
			if !strings.Contains(got, want) {
				t.Errorf("comparison output missing %q:\n%s", want, got)
			}
		}
		if strings.Contains(got, "evidence: command-observed") {
			t.Fatalf("unbacked observed claim survived in comparison output:\n%s", got)
		}
		if h.sess.advisory == nil || h.sess.advisory.Source != "review+claude" {
			t.Fatalf("unexpected staged advisory: %+v", h.sess.advisory)
		}
		if err := agent.ValidateAdvisory(h.sess.advisory); err != nil {
			t.Fatalf("staged comparison advisory invalid: %v", err)
		}

		// Verify consultant stdin received the fenced diff and schema instruction, not prior history.
		stdin := consultStdin(t, h.sess.consultants["claude"])
		if strings.Contains(stdin, "PRIVATE_CHAT_MARKER") || !strings.Contains(stdin, "Make addition work") {
			t.Fatal("consultant should receive only the edit intent alongside the diff")
		}
		if !strings.Contains(stdin, "<<<REVIEW_DIFF") || !strings.Contains(stdin, "return a - b") {
			t.Fatalf("consultant stdin missing fenced diff:\n%s", stdin)
		}
	})

	t.Run("zero findings on both sides", func(t *testing.T) {
		emptyJSON := sampleValidReviewJSON(nil, nil, "approve")
		h := newReviewTestHarness(t, dir, []string{"chat", "stream"}, emptyJSON, nil, "")
		h.sess.interceptorsOn = true
		h.sess.orch = agent.New(&captureCaller{answer: "ok"}, agent.ContextManager{},
			agent.WithInterceptors(interceptor.Defaults()...))
		h.sess.consultants = fakeConsultants(t, "claude", consultJSONTranscript(t, emptyJSON))

		var out bytes.Buffer
		dispatchSlash(t.Context(), &out, h.sess, "/review --with claude")
		if h.sess.advisory == nil {
			t.Fatalf("expected staged advisory; out:\n%s", out.String())
		}
		if strings.Count(out.String(), "- none\n") != 3 {
			t.Fatalf("expected 3 empty buckets:\n%s", out.String())
		}
	})

	t.Run("malformed consultant output fails and leaves prior advisory untouched", func(t *testing.T) {
		localJSON := sampleValidReviewJSON(nil, nil, "approve")
		h := newReviewTestHarness(t, dir, []string{"chat", "stream"}, localJSON, nil, "")
		h.sess.interceptorsOn = true
		h.sess.orch = agent.New(&captureCaller{answer: "ok"}, agent.ContextManager{},
			agent.WithInterceptors(interceptor.Defaults()...))
		h.sess.consultants = fakeConsultants(t, "claude", consultJSONTranscript(t, "not valid json"))
		prior := makePrior()
		h.sess.advisory = prior

		var out bytes.Buffer
		dispatchSlash(t.Context(), &out, h.sess, "/review --with claude")
		if !strings.Contains(out.String(), "malformed structured output") {
			t.Fatalf("expected malformed consultant error:\n%s", out.String())
		}
		if h.sess.advisory != prior {
			t.Fatalf("malformed consultant output mutated prior advisory")
		}
	})

	t.Run("interceptor-blocked consultant answer leaves prior advisory untouched", func(t *testing.T) {
		localJSON := sampleValidReviewJSON(nil, nil, "approve")
		secretToken := "ghp_" + strings.Repeat("Q", 36)
		blockedJSON := sampleValidReviewJSON([]map[string]any{{
			"id":             "C1",
			"severity":       "low",
			"location":       "main.go:1",
			"why_it_matters": "saw " + secretToken,
			"suggested_fix":  "remove",
			"evidence":       "cited",
		}}, nil, "approve")
		h := newReviewTestHarness(t, dir, []string{"chat", "stream"}, localJSON, nil, "")
		h.sess.interceptorsOn = true
		h.sess.orch = agent.New(&captureCaller{answer: "ok"}, agent.ContextManager{},
			agent.WithInterceptors(interceptor.Defaults()...))
		h.sess.consultants = fakeConsultants(t, "claude", consultJSONTranscript(t, blockedJSON))
		prior := makePrior()
		h.sess.advisory = prior

		var out bytes.Buffer
		dispatchSlash(t.Context(), &out, h.sess, "/review --with claude")
		if !strings.Contains(out.String(), "consult failed: blocked by interceptor policy") {
			t.Fatalf("expected consultant interceptor block:\n%s", out.String())
		}
		if h.sess.advisory != prior {
			t.Fatalf("blocked consultant answer mutated prior advisory")
		}
	})

	t.Run("withheld recipe IDs stop both reviewers", func(t *testing.T) {
		reply := sampleValidReviewJSON(nil, nil, "approve")
		h := newReviewTestHarness(t, dir, []string{"chat", "stream"}, reply, nil, "")
		h.sess.interceptorsOn = true
		h.sess.consultants = fakeConsultants(t, "claude", consultJSONTranscript(t, reply))
		h.sess.reviewCriteria = screenReviewCriteria(h.sess, []recipe.Criterion{{ID: "ghp_" + strings.Repeat("Q", 36), Text: "check"}})
		prior := makePrior()
		h.sess.advisory = prior
		var out bytes.Buffer
		dispatchSlash(t.Context(), &out, h.sess, "/review --with claude")
		if !strings.Contains(out.String(), reviewCriteriaWithheld) || len(h.chatReqs) != 0 || h.sess.advisory != prior {
			t.Fatal("refused comparison must preserve prior advice and avoid model calls")
		}
		if _, err := os.Stat(filepath.Join(filepath.Dir(h.sess.consultants["claude"].Command), "stdin")); !os.IsNotExist(err) {
			t.Fatal("refused comparison should not reach the consultant")
		}
	})

	t.Run("criteria reported per line in consultant comparison and malformed consultant criteria fail loudly", func(t *testing.T) {
		criteria := []analysis.ReviewCriterion{
			{ID: "ac-1", Text: "add returns a + b"},
			{ID: "ac-2", Text: "live check verified"},
		}
		localJSON := sampleValidReviewJSONWithCriteria(nil, nil, []map[string]any{
			{"id": "ac-1", "status": "not_met", "evidence": "subtracts at main.go:3"},
			{"id": "ac-2", "status": "cannot_tell", "evidence": "no runtime output"},
		}, "block")
		consultJSON := sampleValidReviewJSONWithCriteria(nil, nil, []map[string]any{
			{"id": "ac-1", "status": "not_met", "evidence": "wrong operator"},
			{"id": "ac-2", "status": "met", "evidence": "verified statically"},
		}, "block")

		h := newReviewTestHarness(t, dir, []string{"chat", "stream"}, localJSON, nil, "")
		h.sess.interceptorsOn = true
		h.sess.orch = agent.New(&captureCaller{answer: "ok"}, agent.ContextManager{},
			agent.WithInterceptors(interceptor.Defaults()...))
		h.sess.consultants = fakeConsultants(t, "claude", consultJSONTranscript(t, consultJSON))
		h.sess.reviewCriteria.items = criteria

		var out bytes.Buffer
		dispatchSlash(t.Context(), &out, h.sess, "/review --with claude")
		got := out.String()
		for _, want := range []string{
			"### Criteria\n",
			"- ac-1: local=not_met (subtracts at main.go:3) | consultant=not_met (wrong operator)\n",
			"- ac-2: local=cannot_tell (no runtime output) | consultant=met (verified statically)\n",
			"missing: acceptance evidence for ac-1: not_met — subtracts at main.go:3\n",
			"missing: acceptance evidence for ac-2: cannot_tell — no runtime output\n",
			"staged for the next goal",
		} {
			if !strings.Contains(got, want) {
				t.Errorf("comparison output missing %q:\n%s", want, got)
			}
		}
		stdin := consultStdin(t, h.sess.consultants["claude"])
		if !strings.Contains(stdin, "<<<ACCEPTANCE_CRITERIA") || !strings.Contains(stdin, "add returns a + b") {
			t.Fatalf("consultant stdin missing fenced acceptance criteria:\n%s", stdin)
		}

		// Consultant omitting ac-2 must fail loudly and keep prior advisory.
		badConsultJSON := sampleValidReviewJSONWithCriteria(nil, nil, []map[string]any{
			{"id": "ac-1", "status": "not_met", "evidence": "wrong operator"},
		}, "block")
		h2 := newReviewTestHarness(t, dir, []string{"chat", "stream"}, localJSON, nil, "")
		h2.sess.interceptorsOn = true
		h2.sess.orch = agent.New(&captureCaller{answer: "ok"}, agent.ContextManager{},
			agent.WithInterceptors(interceptor.Defaults()...))
		h2.sess.consultants = fakeConsultants(t, "claude", consultJSONTranscript(t, badConsultJSON))
		h2.sess.reviewCriteria.items = criteria
		prior := makePrior()
		h2.sess.advisory = prior

		var out2 bytes.Buffer
		dispatchSlash(t.Context(), &out2, h2.sess, "/review --with claude")
		if !strings.Contains(out2.String(), "malformed structured output") {
			t.Fatalf("expected malformed consultant criteria error, got:\n%s", out2.String())
		}
		if h2.sess.advisory != prior {
			t.Fatal("malformed consultant criteria mutated prior advisory")
		}
	})
}
