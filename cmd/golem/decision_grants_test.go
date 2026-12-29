package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/kstruzzieri/go-llm/conversation"
)

type decisionGrantChange struct {
	action, id, scope string
}

func assertDecisionGrantChanges(t *testing.T, sess *replSession, sessionID string, want ...decisionGrantChange) {
	t.Helper()
	entries, err := sess.decisions.listVerified(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	var got []decisionGrantChange
	for _, entry := range entries {
		b := entry.Body
		if b.EventType != DecisionEventGrantChanged {
			continue
		}
		if b.SessionID != sessionID {
			t.Fatalf("grant %s recorded for session %q, want %q", b.Target, b.SessionID, sessionID)
		}
		raw, err := json.Marshal(b)
		if err != nil {
			t.Fatal(err)
		}
		if bytes.Contains(raw, []byte("private-fixture")) {
			t.Fatal("grant payload contains raw key, label or document content")
		}
		got = append(got, decisionGrantChange{b.Action, b.Target, b.Scope})
	}
	if !slices.Equal(got, want) {
		t.Fatalf("grant changes = %v, want %v", got, want)
	}
}

func enableDecisionGrantLedger(t *testing.T, sess *replSession, out *bytes.Buffer) {
	t.Helper()
	dispatchSlash(t.Context(), out, sess, "/decisions on")
	if !sess.decisionLedgerActive() {
		t.Fatalf("enable decision ledger: %s", out.String())
	}
	t.Cleanup(func() { _ = sess.closeLateMounts() })
}

func TestDecisionLedger_GrantSessionReset(t *testing.T) {
	for _, command := range []string{"/clear", "/new", "/resume user:other", "/grants clear"} {
		t.Run(command, func(t *testing.T) {
			root := t.TempDir()
			sess := newSessionedTestSession(t, &captureCaller{answer: "ok"}, root, "workspace:current")
			sess.root, sess.allowWrite = root, true
			outgoing := sess.session.id
			var out bytes.Buffer
			enableDecisionGrantLedger(t, sess, &out)
			slash := func(line string) { dispatchSlash(t.Context(), &out, sess, line) }
			slash("/auto-edits on") // Creates the grant store lazily.
			sess.grants.grantWithLabel(grantScopeExec, "private-fixture-key", "private-fixture-command")
			if command == "/resume user:other" {
				slash("/resume missing")
				if sess.grants.count() != 2 {
					t.Fatal("failed resume revoked active grants")
				}
				if _, err := sess.session.store.Save(t.Context(), conversation.Conversation{
					ID: "user:other", Title: "other", Messages: []conversation.Message{{Role: "user", Content: "hi"}},
				}); err != nil {
					t.Fatal(err)
				}
			}
			slash(command)
			if sess.grants.count() != 0 {
				t.Fatalf("%s left active grants: %s", command, out.String())
			}
			slash("/grants clear") // An empty clear must add nothing.
			assertDecisionGrantChanges(t, sess, outgoing,
				decisionGrantChange{"created", "g1", grantScopeFiles},
				decisionGrantChange{"created", "g2", grantScopeExec},
				decisionGrantChange{"cleared", "g1", grantScopeFiles},
				decisionGrantChange{"cleared", "g2", grantScopeExec})
		})
	}
}

func TestDecisionLedger_GrantApprovalAndToggles(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	sess, _ := newWriteProvenanceSession(t, t.TempDir(), t.TempDir(), writeCallScript("a.txt", "private-fixture-content"), modeAsk, nil)
	var out bytes.Buffer
	enableDecisionGrantLedger(t, sess, &out)
	sessionID := sess.decisionSessionID()
	src := newScannerSource(strings.NewReader("a\n"), &out)
	if _, err := runOnce(t.Context(), &out, nil, sess, "apply edit", src); err != nil {
		t.Fatal(err)
	}
	assertDecisionGrantChanges(t, sess, sessionID, decisionGrantChange{"created", "g1", grantScopeFiles})
	for _, line := range []string{
		"/auto-edits on", "/auto-edits off", "/auto-edits off",
		"/auto-edits on", "/grants revoke g2", "/grants revoke g2",
		"/decisions off", "/auto-edits on", "/new",
		"/decisions on", "/auto-edits on", "/clear",
	} {
		dispatchSlash(t.Context(), &out, sess, line)
	}
	assertDecisionGrantChanges(t, sess, sessionID,
		decisionGrantChange{"created", "g1", grantScopeFiles},
		decisionGrantChange{"revoked", "g1", grantScopeFiles},
		decisionGrantChange{"created", "g2", grantScopeFiles},
		decisionGrantChange{"revoked", "g2", grantScopeFiles},
		decisionGrantChange{"created", "g4", grantScopeFiles},
		decisionGrantChange{"cleared", "g4", grantScopeFiles})
}

func TestDecisionLedger_GrantProjectTrust(t *testing.T) {
	sess, _ := newTrustSession(t, "private-fixture-guidance")
	var out bytes.Buffer
	enableDecisionGrantLedger(t, sess, &out)
	trust := "/trust " + trustFixtureDigest(t, sess.root)
	trustSlash(t, sess, trust)
	trustSlash(t, sess, trust)
	writeTrustDocument(t, sess.root, "changed-guidance")
	trustSlash(t, sess, "/trust malformed")
	assertDecisionGrantChanges(t, sess, sess.decisionSessionID(),
		decisionGrantChange{"created", "g1", grantScopeProjectContext},
		decisionGrantChange{"revoked", "g1", grantScopeProjectContext})

	trustSlash(t, sess, "/trust "+trustFixtureDigest(t, sess.root))
	writeTrustDocument(t, sess.root, "changed-again")
	sess.decisions.injectAppendErr = func() error { return errors.New("simulated disk full") }
	out.Reset()
	trustSlash(t, sess, "/trust")
	if !strings.Contains(out.String(), "decision ledger error:") || sess.grants.count() != 0 {
		t.Fatalf("silent rediscovery must revoke and surface the recording error: %s", out.String())
	}
}

func TestDecisionLedger_GrantStartupTrust(t *testing.T) {
	config, root, _ := dispatchOneShotHarness(t)
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	writeTrustDocument(t, root, "private-fixture-guidance")
	args := []string{"-config", config, "-root", root, "-p", "answer", "-no-probe", "-no-cap-probe",
		"-no-git-context", "-no-memory", "-no-rag", "-decision-ledger", "-trust-project-context", trustFixtureDigest(t, root)}
	in, out, diag := runTestFiles(t)
	if err := run(args, in, out, diag, runHooks{afterSessionReady: func(sess *replSession) error {
		assertDecisionGrantChanges(t, sess, sess.decisionSessionID(),
			decisionGrantChange{"created", "g1", grantScopeProjectContext})
		return nil
	}}); err != nil {
		t.Fatalf("run with startup trust: %v, %s", err, readRunTestFile(t, diag))
	}
}
