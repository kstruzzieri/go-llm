package main

import (
	"strings"
	"sync"
	"testing"
)

func TestApprovalGrantsLifecycle(t *testing.T) {
	g := newApprovalGrants()
	if g.granted(grantScopeExec, "exec:abc") {
		t.Fatal("fresh store must grant nothing")
	}
	g.grant(grantScopeExec, "exec:abc")
	if !g.granted(grantScopeExec, "exec:abc") {
		t.Fatal("granted (scope, key) must report granted")
	}
	if g.granted(grantScopeExec, "exec:abd") {
		t.Fatal("a one-character key difference must not match")
	}
	if g.granted(grantScopeFiles, "exec:abc") {
		t.Fatal("the same key under a different scope must not match (D12)")
	}
	g.revoke(grantScopeExec, "exec:abc")
	if g.granted(grantScopeExec, "exec:abc") {
		t.Fatal("revoked key must not report granted")
	}
	g.grant(grantScopeExec, "a")
	g.grant(grantScopeFiles, "b")
	if g.count() != 2 {
		t.Fatalf("count = %d, want 2", g.count())
	}
	g.clear()
	if g.granted(grantScopeExec, "a") || g.granted(grantScopeFiles, "b") || g.count() != 0 {
		t.Fatal("clear must drop every grant")
	}
}

func TestApprovalGrantsEmptyScopeOrKeyNeverGrantable(t *testing.T) {
	g := newApprovalGrants()
	g.grant("", "exec:abc")
	g.grant(grantScopeExec, "")
	if g.granted("", "exec:abc") || g.granted(grantScopeExec, "") || g.count() != 0 {
		t.Fatal("empty scope or key must never become granted")
	}
}

func TestApprovalGrantsNilReceiverSafe(t *testing.T) {
	// nil store = grants disabled (the Agentflow author's approver). Every
	// method must be a safe no-op, not a panic (D9).
	var g *approvalGrants
	g.grant(grantScopeExec, "exec:abc")
	if g.granted(grantScopeExec, "exec:abc") {
		t.Fatal("nil store must grant nothing")
	}
	g.revoke(grantScopeExec, "exec:abc")
	g.clear()
	if g.count() != 0 {
		t.Fatalf("nil store count = %d, want 0", g.count())
	}
}

func TestGrantScopeAllowlist(t *testing.T) {
	// The allowlist IS the authorization boundary (D12): pin it exactly.
	cases := map[string]string{
		"run_command":   grantScopeExec,
		"write_file":    grantScopeFiles,
		"edit_file":     grantScopeFiles,
		"mcp__fs__read": "",
		"submit_plan":   "",
		"dispatch":      "",
		"evil_tool":     "",
		"":              "",
	}
	for name, want := range cases {
		if got := grantScope(name); got != want {
			t.Errorf("grantScope(%q) = %q, want %q", name, got, want)
		}
	}
}

func TestProjectContextGrantScopeIsSeparateFromTools(t *testing.T) {
	t.Parallel()
	g := newApprovalGrants()
	g.grant(grantScopeProjectContext, "snapshot")
	if !g.granted(grantScopeProjectContext, "snapshot") {
		t.Fatal("approvalGrants project-context grant was not stored")
	}
	for _, scope := range []string{grantScopeExec, grantScopeFiles, grantScopeVerify} {
		if g.granted(scope, "snapshot") {
			t.Errorf("approvalGrants project-context key crossed into %q scope", scope)
		}
	}
	if got := grantScope("project-context"); got != "" {
		t.Errorf("grantScope(%q) = %q, want empty", "project-context", got)
	}
}

func TestGrantScopeBackgroundAllowlist(t *testing.T) {
	// #346: only start_command joins the exec scope. Status/tail never prompt,
	// so they need no scope; stop_command stays structurally ungrantable. The
	// exec-bg:v2: key prefix already partitions the grant space from
	// run_command's exec:v3:, so the shared scope cannot cross-authorize.
	cases := map[string]string{
		"start_command":  grantScopeExec,
		"stop_command":   "",
		"command_status": "",
		"command_tail":   "",
		// Pre-existing mappings must be unchanged.
		"run_command": grantScopeExec,
		"write_file":  grantScopeFiles,
		"edit_file":   grantScopeFiles,
	}
	for name, want := range cases {
		if got := grantScope(name); got != want {
			t.Errorf("grantScope(%q) = %q, want %q", name, got, want)
		}
	}
}

// The store is the #346 background-exec contract: concurrent consult/update
// must be race-free (run under -race).
func TestApprovalGrantsConcurrentAccess(t *testing.T) {
	g := newApprovalGrants()
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 100; j++ {
				id := g.grantWithLabel(grantScopeExec, "k", "run_command: go test")
				_ = g.granted(grantScopeExec, "k")
				_ = g.list()
				_ = g.count()
				g.revokeByID(id)
				g.revoke(grantScopeExec, "k")
				g.clear()
			}
		}()
	}
	wg.Wait()
}

func TestPrefixGrantScopeAndSanitizedListing(t *testing.T) {
	if got := prefixGrantScope("run_command"); got != grantScopeExecPrefix {
		t.Fatalf("prefixGrantScope(run_command) = %q, want %q", got, grantScopeExecPrefix)
	}
	for _, tool := range []string{"start_command", "stop_command", verifyToolName, "promote_artifact", "write_file", "edit_file", "mcp__fs__run", ""} {
		if got := prefixGrantScope(tool); got != "" {
			t.Errorf("prefixGrantScope(%q) = %q, want empty", tool, got)
		}
	}

	g := newApprovalGrants()
	id1 := g.grantWithLabel(grantScopeExec, "exec:v3:1", "run_command: go")
	// Synthetic token shape + ANSI control bytes + newline must be neutralized.
	syntheticToken := "ghp_" + "a1b2c3d4e5f6g7h8i9j0k1l2m3n4o5p6q7r8"
	id2 := g.grantWithLabel(grantScopeExecPrefix, "exec-prefix:v1:2", "go test\x1b[31m\n"+syntheticToken)
	if id1 == "" || id2 == "" || id1 == id2 {
		t.Fatalf("expected distinct stable IDs, got %q and %q", id1, id2)
	}
	// Scope isolation: prefix key does not satisfy exact scope and vice versa.
	if g.granted(grantScopeExec, "exec-prefix:v1:2") || g.granted(grantScopeExecPrefix, "exec:v3:1") {
		t.Fatal("exact and exec-prefix scopes must never cross-authorize")
	}
	// Re-granting keeps the same stable ID.
	if same := g.grantWithLabel(grantScopeExec, "exec:v3:1", ""); same != id1 {
		t.Fatalf("re-grant changed ID from %q to %q", id1, same)
	}
	list := g.list()
	if len(list) != 2 || list[0].id != id1 || list[1].id != id2 {
		t.Fatalf("unexpected list: %+v", list)
	}
	if strings.Contains(list[1].label, "\x1b") || strings.Contains(list[1].label, "\n") || strings.Contains(list[1].label, syntheticToken) {
		t.Fatalf("label was not sanitized/redacted: %q", list[1].label)
	}
	// Revoking id1 leaves id2 stable with its original ID.
	rec, ok := g.revokeByID(id1)
	if !ok || rec.id != id1 || g.count() != 1 {
		t.Fatalf("revokeByID(%q) = (%+v, %v), count=%d", id1, rec, ok, g.count())
	}
	after := g.list()
	if len(after) != 1 || after[0].id != id2 {
		t.Fatalf("remaining grant ID shifted after revoke: %+v", after)
	}
}

func TestGrantStrictStatePerScope(t *testing.T) {
	t.Parallel()
	const reason = "foreign: mcp__docs__fetch"
	cases := []struct {
		scope         string
		wantSuspended bool
		wantClean     string
		wantExposed   string
	}{
		{grantScopeExec, true, "active", "suspended (" + reason + ")"},
		{grantScopeExecPrefix, true, "active", "suspended (" + reason + ")"},
		{grantScopeFiles, true, "active", "suspended (" + reason + ")"},
		{grantScopeVerify, true, "active", "suspended (" + reason + ")"},
		{grantScopeProjectContext, false, "active", "active"},
		{"", false, "active", "active"},
	}
	for _, tc := range cases {
		if got := grantSuspendedByStrict(tc.scope); got != tc.wantSuspended {
			t.Errorf("grantSuspendedByStrict(%q) = %v, want %v", tc.scope, got, tc.wantSuspended)
		}
		if got := grantStrictState(tc.scope, false, reason); got != tc.wantClean {
			t.Errorf("grantStrictState(%q, clean) = %q, want %q", tc.scope, got, tc.wantClean)
		}
		if got := grantStrictState(tc.scope, true, reason); got != tc.wantExposed {
			t.Errorf("grantStrictState(%q, exposed) = %q, want %q", tc.scope, got, tc.wantExposed)
		}
	}
	if got := grantStrictState(grantScopeExec, true, ""); got != "suspended" {
		t.Errorf("grantStrictState(exec, exposed, empty) = %q, want suspended", got)
	}
	syntheticToken := "ghp_" + "a1b2c3d4e5f6g7h8i9j0k1l2m3n4o5p6q7r8"
	if got := grantStrictState(grantScopeExec, true, "workspace: detector:typoglycemia path:"+syntheticToken); strings.Contains(got, syntheticToken) || !strings.Contains(got, "[REDACTED_SECRET]") {
		t.Errorf("grantStrictState did not redact secret in reason: %q", got)
	}
}
