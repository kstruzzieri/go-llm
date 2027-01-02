package mcpclient

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"maps"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	gomcp "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/kstruzzieri/go-llm/agent"
	agenttools "github.com/kstruzzieri/go-llm/agent/tools"
	"github.com/kstruzzieri/go-llm/signing"
)

func TestWithSandboxClonesAndNormalizesHostReset(t *testing.T) {
	roots := []string{"/opt/toolchain-a"}
	caps := []string{"CAP_NET_RAW"}
	env := []agenttools.SandboxEnv{{Name: "GOPROXY", Value: "off"}}
	tempEnv := []string{"GOCACHE"}

	cfg := agenttools.SandboxConfig{
		Runtime:       agenttools.SandboxRuntimeSeatbelt,
		AllowNetwork:  true,
		ReadOnlyRoots: roots,
		DropCaps:      caps,
		Env:           env,
		TempEnv:       tempEnv,
	}
	base := StdioServer("fs", []string{"/bin/server"})
	sandboxed := base.WithSandbox(cfg)
	if base.sandbox != nil {
		t.Fatal("WithSandbox mutated receiver copy")
	}
	if sandboxed.sandbox == nil {
		t.Fatal("expected non-nil sandbox on returned Server")
	}

	// Mutating caller's input slices must not affect the stored policy.
	roots[0] = "/opt/mutated"
	caps[0] = "CAP_SYS_ADMIN"
	env[0] = agenttools.SandboxEnv{Name: "GOTOOLCHAIN", Value: "local"}
	tempEnv[0] = "MUTATED"
	if sandboxed.sandbox.ReadOnlyRoots[0] != "/opt/toolchain-a" ||
		sandboxed.sandbox.DropCaps[0] != "CAP_NET_RAW" ||
		sandboxed.sandbox.Env[0].Name != "GOPROXY" ||
		sandboxed.sandbox.TempEnv[0] != "GOCACHE" {
		t.Fatalf("WithSandbox shared caller slices: %+v", *sandboxed.sandbox)
	}

	// Zero value and unconstrained SandboxRuntimeHost reset back to unconfined host mode.
	for _, hostCfg := range []agenttools.SandboxConfig{
		{},
		{Runtime: agenttools.SandboxRuntimeHost},
	} {
		reset := sandboxed.WithSandbox(hostCfg)
		if reset.sandbox != nil {
			t.Fatalf("WithSandbox(%+v) left non-nil sandbox %+v", hostCfg, *reset.sandbox)
		}
	}

	// Constrained host config is invalid and must NOT silently reset to host mode.
	constrainedHost := sandboxed.WithSandbox(agenttools.SandboxConfig{
		Runtime:      agenttools.SandboxRuntimeHost,
		AllowNetwork: true,
	})
	if constrainedHost.sandbox == nil {
		t.Fatal("constrained host SandboxConfig silently fell back to host mode")
	}
}

func TestHTTPServerWithSandboxRejectedBeforeContact(t *testing.T) {
	var hits atomic.Int32
	httpSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusInternalServerError)
	}))
	t.Cleanup(httpSrv.Close)

	pins := testPins(t)
	impl := Implementation{Name: "test", Version: "1"}
	digests := ApprovalDigests{
		Catalog:    "sha256:" + strings.Repeat("0", 64),
		Connection: "hmac-sha256:" + strings.Repeat("0", 64),
	}

	for _, tc := range []struct {
		name string
		cfg  agenttools.SandboxConfig
	}{
		{"seatbelt", agenttools.SandboxConfig{Runtime: agenttools.SandboxRuntimeSeatbelt}},
		{"bwrap", agenttools.SandboxConfig{Runtime: agenttools.SandboxRuntimeBwrap}},
		{"constrained_host", agenttools.SandboxConfig{Runtime: agenttools.SandboxRuntimeHost, AllowNetwork: true}},
		{"invalid_runtime", agenttools.SandboxConfig{Runtime: "unknown-runtime"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := HTTPServer("api", httpSrv.URL+"/mcp?token=secret-canary").WithSandbox(tc.cfg)
			_, _, connectErr := Connect(context.Background(), impl, []Server{s}, ConnectOptions{Pins: pins})
			_, inspectErr := Inspect(context.Background(), impl, s, pins)
			_, approveErr := Approve(context.Background(), impl, s, pins, digests)

			for op, err := range map[string]error{
				"Connect": connectErr,
				"Inspect": inspectErr,
				"Approve": approveErr,
			} {
				var ae *AdmissionError
				if !errors.As(err, &ae) || ae.Reason != "invalid_config" {
					t.Fatalf("%s = %v, want invalid_config", op, err)
				}
				if got := ae.ConfigRule(); got != "sandbox applies only to stdio servers" {
					t.Fatalf("%s ConfigRule() = %q, want %q", op, got, "sandbox applies only to stdio servers")
				}
				if strings.Contains(err.Error(), "secret-canary") {
					t.Fatalf("%s leaked query token: %v", op, err)
				}
			}
			if got := hits.Load(); got != 0 {
				t.Fatalf("HTTP server contacted %d time(s), want 0", got)
			}
		})
	}
}

func TestSandboxEnvConflictsAndLoaderControlRejectedWithoutSecretEcho(t *testing.T) {
	pins := testPins(t)
	impl := Implementation{Name: "test", Version: "1"}
	policy := agenttools.SandboxConfig{
		Runtime:            agenttools.SandboxRuntimeSeatbelt,
		ReadOnlyRoots:      []string{"/opt/go"},
		DeveloperDirectory: "/Applications/Xcode.app/Contents/Developer",
		Env: []agenttools.SandboxEnv{
			{Name: "GOPROXY", Value: "off"},
			{Name: "GOMODCACHE", Value: "/opt/go/mod"},
		},
		TempEnv: []string{"GOCACHE"},
	}

	const secretCanary = "SECRET_ENV_VALUE_NEVER_ECHO"
	cases := []struct {
		name     string
		env      EnvVar
		wantRule string
	}{
		{"inherit_tmpdir", InheritEnv("TMPDIR"), "environment entry 2 names a variable the sandbox policy sets"},
		{"inherit_goproxy", InheritEnv("GOPROXY"), "environment entry 2 names a variable the sandbox policy sets"},
		{"set_goproxy", SetEnv("GOPROXY", secretCanary), "environment entry 2 names a variable the sandbox policy sets"},
		{"inherit_gomodcache", InheritEnv("GOMODCACHE"), "environment entry 2 names a variable the sandbox policy sets"},
		{"inherit_gocache", InheritEnv("GOCACHE"), "environment entry 2 names a variable the sandbox policy sets"},
		{"set_gocache", SetEnv("GOCACHE", secretCanary), "environment entry 2 names a variable the sandbox policy sets"},
		{"inherit_git_nosystem", InheritEnv("GIT_CONFIG_NOSYSTEM"), "environment entry 2 names a variable the sandbox policy sets"},
		{"set_pythondontwritebytecode", SetEnv("PYTHONDONTWRITEBYTECODE", secretCanary), "environment entry 2 names a variable the sandbox policy sets"},
		{"inherit_ld_preload", InheritEnv("LD_PRELOAD"), "environment entry 2 names a loader-control variable disallowed in a sandbox"},
		{"set_ld_library_path", SetEnv("LD_LIBRARY_PATH", secretCanary), "environment entry 2 names a loader-control variable disallowed in a sandbox"},
		{"inherit_dyld_insert", InheritEnv("DYLD_INSERT_LIBRARIES"), "environment entry 2 names a loader-control variable disallowed in a sandbox"},
		{"set_dyld_fallback", SetEnv("dyld_library_path", secretCanary), "environment entry 2 names a loader-control variable disallowed in a sandbox"},
		{"set_glibc_tunables", SetEnv("GLIBC_TUNABLES", secretCanary), "environment entry 2 names a loader-control variable disallowed in a sandbox"},
	}

	marker := filepath.Join(t.TempDir(), "must-not-run")
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s := StdioServer("fs", []string{"/bin/sh", "-c", "touch " + marker}).
				WithDir(pins.workspace).
				WithSandbox(policy).
				WithEnv(SetEnv("SAFE_VAR", secretCanary), tc.env)

			_, _, err := Connect(context.Background(), impl, []Server{s}, ConnectOptions{Pins: pins})
			var ae *AdmissionError
			if !errors.As(err, &ae) || ae.Reason != "invalid_config" {
				t.Fatalf("Connect = %v, want invalid_config", err)
			}
			if ae.ConfigRule() != tc.wantRule {
				t.Fatalf("ConfigRule() = %q, want %q", ae.ConfigRule(), tc.wantRule)
			}
			if strings.Contains(err.Error(), secretCanary) || strings.Contains(err.Error(), tc.env.name) {
				t.Fatalf("error leaked env name or value: %q", err.Error())
			}
			if _, statErr := os.Stat(marker); !os.IsNotExist(statErr) {
				t.Fatal("command executed despite rejected sandbox env policy")
			}
		})
	}
}

func TestBuildSandboxedServerEnvOmitsAmbientTMPDIR(t *testing.T) {
	parent := map[string]string{
		"HOME":          "/Users/alice",
		"LANG":          "en_US.UTF-8",
		"PATH":          ".:/usr/bin::relative:/bin",
		"TMPDIR":        "/var/folders/ambient-host-tmp",
		"USER":          "alice",
		"CANARY_SECRET": "never-forward",
		"ALLOWED_KEY":   "allowed-val",
	}
	lookup := func(name string) (string, bool) {
		v, ok := parent[name]
		return v, ok
	}
	env, unset := buildSandboxedServerEnv(unixEnvPolicy, []EnvVar{InheritEnv("ALLOWED_KEY"), SetEnv("EXPLICIT", "1")}, lookup)
	if len(unset) != 0 {
		t.Fatalf("unset = %v, want empty", unset)
	}
	want := []string{
		"ALLOWED_KEY=allowed-val",
		"EXPLICIT=1",
		"HOME=/Users/alice",
		"LANG=en_US.UTF-8",
		"PATH=/usr/bin:/bin",
		"USER=alice",
	}
	if !slices.Equal(env, want) {
		t.Fatalf("buildSandboxedServerEnv = %q, want %q (ambient TMPDIR must be omitted)", env, want)
	}
}

func TestSandboxFailClosedWrapsErrSandboxPolicyWithoutHostFallback(t *testing.T) {
	pins := testPins(t)
	ws := pins.workspace
	marker := filepath.Join(t.TempDir(), "never-execute-on-host")
	impl := Implementation{Name: "test", Version: "1"}
	digests := ApprovalDigests{
		Catalog:    "sha256:" + strings.Repeat("0", 64),
		Connection: "hmac-sha256:" + strings.Repeat("0", 64),
	}

	wrongOS := agenttools.SandboxRuntimeBwrap
	if runtime.GOOS == "linux" {
		wrongOS = agenttools.SandboxRuntimeSeatbelt
	}

	cases := []struct {
		name string
		cfg  agenttools.SandboxConfig
	}{
		{"wrong_os_runtime", agenttools.SandboxConfig{Runtime: wrongOS}},
		{"unknown_runtime", agenttools.SandboxConfig{Runtime: "docker-future"}},
		{"negative_memory", agenttools.SandboxConfig{Runtime: agenttools.SandboxRuntimeSeatbelt, MemoryCapMB: -1}},
		{"nan_cpu", agenttools.SandboxConfig{Runtime: agenttools.SandboxRuntimeSeatbelt, CPULimit: math.NaN()}},
		{"constrained_host", agenttools.SandboxConfig{Runtime: agenttools.SandboxRuntimeHost, AllowNetwork: true}},
		{"seatbelt_unenforceable_memory", agenttools.SandboxConfig{Runtime: agenttools.SandboxRuntimeSeatbelt, MemoryCapMB: 64}},
		{"bwrap_unenforceable_cpu", agenttools.SandboxConfig{Runtime: agenttools.SandboxRuntimeBwrap, CPULimit: 1.0}},
		{"overlapping_readonly_root", agenttools.SandboxConfig{Runtime: agenttools.SandboxRuntimeSeatbelt, ReadOnlyRoots: []string{ws}}},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			// Command deliberately points at /bin/sh touching marker AND sets an
			// unset InheritEnv so we verify sandbox_unavailable fails closed
			// before executable inspection, env lookup, or launch.
			s := StdioServer("fail", []string{"/bin/sh", "-c", "touch " + marker}).
				WithDir(ws).
				WithEnv(InheritEnv("DEFINITELY_UNSET_MCP_VAR_580")).
				WithSandbox(tc.cfg)

			m, warns, err := Connect(context.Background(), impl, []Server{s}, ConnectOptions{Pins: pins})
			if err != nil {
				t.Fatalf("unexpected fatal Connect error: %v", err)
			}
			defer func() { _ = m.Close() }()
			if len(m.Tools()) != 0 || len(warns) != 1 {
				t.Fatalf("Connect got tools=%d warns=%v, want 0 tools and 1 warning", len(m.Tools()), warns)
			}
			ae, ok := warns[0].(*AdmissionError)
			if !ok || ae.Reason != "sandbox_unavailable" {
				t.Fatalf("warning = %#v, want bare *AdmissionError{Reason: sandbox_unavailable}", warns[0])
			}
			if ae.Error() != `server "fail": sandbox_unavailable` {
				t.Fatalf("AdmissionError.Error() = %q, want fixed text", ae.Error())
			}
			if !errors.Is(warns[0], agenttools.ErrSandboxPolicy) {
				t.Fatalf("warning %v does not wrap agenttools.ErrSandboxPolicy", warns[0])
			}

			for op, call := range map[string]func() error{
				"Inspect": func() error {
					_, e := Inspect(context.Background(), impl, s, pins)
					return e
				},
				"Approve": func() error {
					_, e := Approve(context.Background(), impl, s, pins, digests)
					return e
				},
			} {
				opErr := call()
				var opAE *AdmissionError
				if !errors.As(opErr, &opAE) || opAE.Reason != "sandbox_unavailable" || !errors.Is(opErr, agenttools.ErrSandboxPolicy) {
					t.Fatalf("%s = %v, want sandbox_unavailable wrapping ErrSandboxPolicy", op, opErr)
				}
			}

			if _, statErr := os.Stat(marker); !os.IsNotExist(statErr) {
				t.Fatal("server command executed on host fallback!")
			}
			if pinBytes(t, pins, "fail") != nil {
				t.Fatal("failed sandbox admission wrote a pin record")
			}
		})
	}
}

type fakeToolCaller struct{}

func (fakeToolCaller) CallTool(context.Context, *gomcp.CallToolParams) (*gomcp.CallToolResult, error) {
	return &gomcp.CallToolResult{}, nil
}

type wrappedTool struct{ agent.Tool }

func TestIsSandboxedToolVerificationMatrix(t *testing.T) {
	root := "/canonical/workspace"
	policy := agenttools.SandboxConfig{
		Runtime:       agenttools.SandboxRuntimeSeatbelt,
		AllowNetwork:  false,
		ReadOnlyRoots: []string{"/opt/toolchain-b", "/opt/toolchain-a"},
		DropCaps:      []string{},
		Env:           []agenttools.SandboxEnv{{Name: "GOPROXY", Value: "off"}},
		TempEnv:       []string{"GOCACHE"},
	}
	equivalentPolicy := agenttools.SandboxConfig{
		Runtime:       agenttools.SandboxRuntimeSeatbelt,
		AllowNetwork:  false,
		CPULimit:      math.Copysign(0, -1),
		ReadOnlyRoots: []string{"/opt/toolchain-a", "/opt/toolchain-b", "/opt/toolchain-a"},
		Env:           []agenttools.SandboxEnv{{Name: "GOPROXY", Value: "off"}},
		TempEnv:       []string{"GOCACHE"},
	}

	normPolicy, err := canonicalizeSandboxConfig(policy)
	if err != nil {
		t.Fatal(err)
	}
	validAdapter := &toolAdapter{
		caller:       fakeToolCaller{},
		remoteName:   "read",
		prefixedName: "mcp__fs__read",
		description:  "read",
		schema:       json.RawMessage(`{"type":"object"}`),
		sandbox:      newAdapterSandboxBinding(root, normPolicy, false),
	}

	if !IsSandboxedTool(validAdapter, policy, root) {
		t.Fatal("IsSandboxedTool rejected valid concrete read-only sandboxed adapter")
	}
	if !IsSandboxedTool(validAdapter, equivalentPolicy, root) {
		t.Fatal("IsSandboxedTool rejected policy-equivalent unnormalized SandboxConfig")
	}

	// Verify Effect and Origin remain intact on sandboxed adapters.
	if validAdapter.Origin() != agent.OriginForeign {
		t.Fatalf("Origin() = %v, want OriginForeign", validAdapter.Origin())
	}
	if eff := validAdapter.Effect(); eff.Approval != agent.ApprovalAlways || eff.Class != (agent.Read|agent.Write|agent.Exec|agent.Network) {
		t.Fatalf("Effect() = %+v, want ApprovalAlways and full class bitset", eff)
	}

	// Exhaustive negative checks.
	var typedNil *toolAdapter
	forgedBinding := &toolAdapter{
		caller:       fakeToolCaller{},
		remoteName:   "read",
		prefixedName: "mcp__fs__read",
		sandbox: &adapterSandboxBinding{
			// provenance token intentionally nil/forged
			workspaceRoot: root,
			policy:        normPolicy,
		},
	}
	writableBinding := &toolAdapter{
		caller:       fakeToolCaller{},
		remoteName:   "read",
		prefixedName: "mcp__fs__read",
		sandbox:      newAdapterSandboxBinding(root, normPolicy, true),
	}
	hostAdapter := &toolAdapter{
		caller:       fakeToolCaller{},
		remoteName:   "read",
		prefixedName: "mcp__fs__read",
	}
	nilCallerAdapter := &toolAdapter{
		remoteName:   "read",
		prefixedName: "mcp__fs__read",
		sandbox:      newAdapterSandboxBinding(root, normPolicy, false),
	}

	// Also verify an adapter produced via test-only in-memory s.tr + WithSandbox
	// does NOT carry sandbox provenance because no native launcher confined it.
	pins := testPins(t)
	inMemSrv, _, _ := staticCatalogServer(t, "fs", tool("read"))
	inMemSrv = inMemSrv.WithSandbox(policy)
	mgr, warns, err := Connect(context.Background(), Implementation{Name: "test"}, []Server{inMemSrv}, ConnectOptions{Pins: pins})
	if err != nil || len(mgr.Tools()) != 1 {
		t.Fatalf("in-memory sandboxed connect = (%v, %v)", warns, err)
	}
	t.Cleanup(func() { _ = mgr.Close() })
	inMemTool := mgr.Tools()[0]

	rejectCases := []struct {
		name string
		tool agent.Tool
		cfg  agenttools.SandboxConfig
		root string
	}{
		{"nil_interface", nil, policy, root},
		{"typed_nil_adapter", typedNil, policy, root},
		{"zero_adapter", &toolAdapter{}, policy, root},
		{"nil_caller", nilCallerAdapter, policy, root},
		{"host_unconfined_adapter", hostAdapter, policy, root},
		{"in_memory_tr_adapter", inMemTool, policy, root},
		{"opaque_wrapper_around_valid_adapter", wrappedTool{validAdapter}, policy, root},
		{"forged_provenance_token", forgedBinding, policy, root},
		{"writable_workspace_binding", writableBinding, policy, root},
		{"empty_root", validAdapter, policy, ""},
		{"mismatched_root", validAdapter, policy, "/canonical/other"},
		{"non_canonical_dot_root", validAdapter, policy, "/canonical/../canonical/workspace"},
		{"trailing_slash_root", validAdapter, policy, root + "/"},
		{"mismatched_runtime", validAdapter, agenttools.SandboxConfig{Runtime: agenttools.SandboxRuntimeBwrap}, root},
		{"mismatched_network", validAdapter, func() agenttools.SandboxConfig { c := policy.Clone(); c.AllowNetwork = true; return c }(), root},
		{"mismatched_readonly_roots", validAdapter, func() agenttools.SandboxConfig {
			c := policy.Clone()
			c.ReadOnlyRoots = []string{"/opt/toolchain-a"}
			return c
		}(), root},
		{"host_zero_cfg", validAdapter, agenttools.SandboxConfig{}, root},
		{"host_explicit_cfg", validAdapter, agenttools.SandboxConfig{Runtime: agenttools.SandboxRuntimeHost}, root},
		{"invalid_cfg", validAdapter, agenttools.SandboxConfig{Runtime: agenttools.SandboxRuntimeSeatbelt, MemoryCapMB: -5}, root},
	}

	for _, tc := range rejectCases {
		t.Run(tc.name, func(t *testing.T) {
			if IsSandboxedTool(tc.tool, tc.cfg, tc.root) {
				t.Fatalf("IsSandboxedTool unexpectedly accepted %s", tc.name)
			}
		})
	}
}

func TestPinV3KnownAnswerAndV2BytePreservation(t *testing.T) {
	key := make([]byte, 32)
	for i := range key {
		key[i] = byte(i)
	}
	k, err := signing.NewHMAC(key)
	if err != nil {
		t.Fatal(err)
	}
	store := &PinStore{connKey: k}
	tag := func(domain, payload string) string {
		frame := binary.BigEndian.AppendUint64([]byte("go-llm-signing-v1\x00"), uint64(len(domain)))
		frame = append(frame, domain+payload...)
		m := hmac.New(sha256.New, key)
		_, _ = m.Write(frame)
		return hex.EncodeToString(m.Sum(nil))
	}

	// 1. Existing v2 host stdio and HTTP fingerprints and field sets are 100% unchanged.
	v2Stdio := mustDigest(t, store, baseStdioIdentity())
	wantV2StdioFP := "hmac-sha256:" + tag("go-llm/mcp-connection/v1", `{"alias":"fs","argv":["l","--a"],"dir":"/w","env":["inherit:TOKEN"],"env_baseline":"unix-v1","format":1,"kind":"stdio","launcher":"/bin/l","target":"/bin/t","workspace":"/ws"}`)
	if v2Stdio.fingerprint != wantV2StdioFP || v2Stdio.recordVersion() != 2 || len(v2Stdio.fields) != 6 {
		t.Fatalf("v2 stdio = (%s, v%d, %d fields), want (%s, v2, 6)", v2Stdio.fingerprint, v2Stdio.recordVersion(), len(v2Stdio.fields), wantV2StdioFP)
	}
	v2HTTP := mustDigest(t, store, connectionIdentity{workspace: "/ws", alias: "api", kind: "http", origin: "https://h", endpoint: "/mcp?q=1"})
	wantV2HTTPFP := "hmac-sha256:" + tag("go-llm/mcp-connection/v1", `{"alias":"api","endpoint":"/mcp?q=1","format":1,"kind":"http","origin":"https://h","workspace":"/ws"}`)
	if v2HTTP.fingerprint != wantV2HTTPFP || v2HTTP.recordVersion() != 2 || len(v2HTTP.fields) != 2 {
		t.Fatalf("v2 http = (%s, v%d, %d fields), want (%s, v2, 2)", v2HTTP.fingerprint, v2HTTP.recordVersion(), len(v2HTTP.fields), wantV2HTTPFP)
	}

	// 2. Sandboxed stdio emits v3 connection pin under go-llm/mcp-connection/v2,
	// reserves workspace_writable:false, and preserves the exact 6 shared stdio
	// field tags so host<->sandbox diffs isolate "sandbox".
	sbCfg := agenttools.SandboxConfig{
		Runtime:       agenttools.SandboxRuntimeBwrap,
		AllowNetwork:  false,
		MemoryCapMB:   512,
		ReadOnlyRoots: []string{"/opt/b", "/opt/a", "/opt/a"},
	}
	v3Identity := baseStdioIdentity()
	v3Identity.sandbox = &sbCfg
	v3Stdio := mustDigest(t, store, v3Identity)
	if v3Stdio.recordVersion() != 3 || len(v3Stdio.fields) != 7 {
		t.Fatalf("v3 stdio = (v%d, %d fields), want (v3, 7)", v3Stdio.recordVersion(), len(v3Stdio.fields))
	}

	const wantSandboxJSON = `{"allow_network":false,"cpu_limit":"0","developer_directory":"","drop_caps":[],"env":[],"memory_cap_mb":512,"read_only_roots":["/opt/a","/opt/b"],"runtime":"bwrap","temp_env":[],"workspace_writable":false}`
	wantSandboxTag := tag("go-llm/mcp-connection-field/v1/sandbox", wantSandboxJSON)
	if v3Stdio.fields["sandbox"] != wantSandboxTag {
		t.Fatalf("v3 sandbox field tag = %s, want %s", v3Stdio.fields["sandbox"], wantSandboxTag)
	}
	wantV3FP := "hmac-sha256:" + tag("go-llm/mcp-connection/v2", `{"alias":"fs","argv":["l","--a"],"dir":"/w","env":["inherit:TOKEN"],"env_baseline":"unix-v1","format":2,"kind":"stdio","launcher":"/bin/l","sandbox":`+wantSandboxJSON+`,"target":"/bin/t","workspace":"/ws"}`)
	if v3Stdio.fingerprint != wantV3FP {
		t.Fatalf("v3 stdio fingerprint = %s, want %s", v3Stdio.fingerprint, wantV3FP)
	}

	for _, shared := range []string{"launcher", "target", "dir", "env", "env_baseline", "argv"} {
		if v3Stdio.fields[shared] != v2Stdio.fields[shared] {
			t.Fatalf("shared field %q tag changed between v2 and v3", shared)
		}
	}

	// Host <-> Sandbox diff reports ["sandbox"] in both directions.
	if got := compareConnectionPins(v2Stdio, v3Stdio); !slices.Equal(got, []string{"sandbox"}) {
		t.Fatalf("v2 -> v3 labels = %q, want [sandbox]", got)
	}
	if got := compareConnectionPins(v3Stdio, v2Stdio); !slices.Equal(got, []string{"sandbox"}) {
		t.Fatalf("v3 -> v2 labels = %q, want [sandbox]", got)
	}

	// Policy-equivalent SandboxConfig produces identical v3 pin; any field mutation reports ["sandbox"].
	reorderedCfg := agenttools.SandboxConfig{
		Runtime:       agenttools.SandboxRuntimeBwrap,
		CPULimit:      math.Copysign(0, -1),
		MemoryCapMB:   512,
		ReadOnlyRoots: []string{"/opt/a", "/opt/b"},
		DropCaps:      []string{},
		Env:           []agenttools.SandboxEnv{},
		TempEnv:       []string{},
	}
	reorderedID := baseStdioIdentity()
	reorderedID.sandbox = &reorderedCfg
	if compareConnectionPins(v3Stdio, mustDigest(t, store, reorderedID)) != nil {
		t.Fatal("policy-equivalent SandboxConfig produced different v3 connection pin")
	}

	for name, mutate := range map[string]func(*agenttools.SandboxConfig){
		"runtime":       func(c *agenttools.SandboxConfig) { c.Runtime = agenttools.SandboxRuntimeSeatbelt; c.MemoryCapMB = 0 },
		"allow_network": func(c *agenttools.SandboxConfig) { c.AllowNetwork = true },
		"memory_cap":    func(c *agenttools.SandboxConfig) { c.MemoryCapMB = 256 },
		"cpu_limit":     func(c *agenttools.SandboxConfig) { c.CPULimit = 1.5 },
		"drop_caps":     func(c *agenttools.SandboxConfig) { c.DropCaps = []string{"CAP_NET_RAW"} },
		"readonly_root": func(c *agenttools.SandboxConfig) { c.ReadOnlyRoots = []string{"/opt/a"} },
		"dev_dir":       func(c *agenttools.SandboxConfig) { c.DeveloperDirectory = "/Library/Developer/CommandLineTools" },
		"sandbox_env":   func(c *agenttools.SandboxConfig) { c.Env = []agenttools.SandboxEnv{{Name: "GOPROXY", Value: "off"}} },
		"temp_env":      func(c *agenttools.SandboxConfig) { c.TempEnv = []string{"GOCACHE"} },
	} {
		t.Run("change_"+name, func(t *testing.T) {
			next := sbCfg.Clone()
			mutate(&next)
			nextID := baseStdioIdentity()
			nextID.sandbox = &next
			if got := compareConnectionPins(v3Stdio, mustDigest(t, store, nextID)); !slices.Equal(got, []string{"sandbox"}) {
				t.Fatalf("mutate %s labels = %q, want [sandbox]", name, got)
			}
		})
	}
}

func TestPinRecordV3PersistenceTransitionsAndStrictness(t *testing.T) {
	pins := testPins(t)
	impl := Implementation{Name: "test", Version: "1"}
	sbA := agenttools.SandboxConfig{Runtime: agenttools.SandboxRuntimeSeatbelt}
	sbB := agenttools.SandboxConfig{Runtime: agenttools.SandboxRuntimeSeatbelt, AllowNetwork: true}

	makeHost := func() (Server, *countingTransport) {
		s, counter := countedServer(t, []string{"/bin/mcp-server", "--arg=secret-canary"}, tool("read"))
		s.dir = "/work"
		s.env = []EnvVar{SetEnv("SECRET_KEY", "secret-canary")}
		return s, counter
	}

	// 1. First contact in host mode writes a v2 pin and inspects as "unconfined".
	hostSrv, _ := makeHost()
	inspHost, err := Inspect(context.Background(), impl, hostSrv, pins)
	if err != nil {
		t.Fatal(err)
	}
	if inspHost.CandidateConnection.Sandbox != "unconfined" {
		t.Fatalf("host CandidateConnection.Sandbox = %q, want unconfined", inspHost.CandidateConnection.Sandbox)
	}
	if !strings.Contains(inspHost.String(), "connection sandbox: unconfined\n") {
		t.Fatalf("host Inspection.String missing unconfined line:\n%s", inspHost.String())
	}

	hostSrv, _ = makeHost()
	m, w, err := Connect(context.Background(), impl, []Server{hostSrv}, ConnectOptions{Pins: pins})
	if err != nil || len(m.Tools()) != 1 {
		t.Fatalf("host Connect = (%v, %v)", w, err)
	}
	_ = m.Close()
	v2Raw := pinBytes(t, pins, "fs")
	if !bytes.Contains(v2Raw, []byte(`"version":2`)) || bytes.Contains(v2Raw, []byte(`"sandbox"`)) {
		t.Fatalf("host pin = %s, want version 2 with no sandbox field", v2Raw)
	}

	// 2. Host -> Sandbox transition fails preflight BEFORE launch with connection_changed (sandbox),
	// leaving the v2 bytes untouched.
	sbSrv, counter := makeHost()
	sbSrv = sbSrv.WithSandbox(sbA)
	m, w, err = Connect(context.Background(), impl, []Server{sbSrv}, ConnectOptions{Pins: pins})
	if err != nil {
		t.Fatal(err)
	}
	_ = m.Close()
	ae := admission(t, w)
	if len(m.Tools()) != 0 || ae.Reason != "connection_changed" || !slices.Equal(ae.ConnectionChanges, []string{"sandbox"}) {
		t.Fatalf("host->sandbox Connect = (tools=%d, err=%+v), want connection_changed [sandbox]", len(m.Tools()), ae)
	}
	if counter.dials.Load() != 0 {
		t.Fatalf("preflight mismatch dialed %d time(s), want 0", counter.dials.Load())
	}
	if !bytes.Equal(v2Raw, pinBytes(t, pins, "fs")) {
		t.Fatal("rejected host->sandbox Connect modified v2 pin bytes")
	}

	// 3. Inspect + Approve upgrades v2 -> v3.
	sbSrv, _ = makeHost()
	sbSrv = sbSrv.WithSandbox(sbA)
	inspSB, err := Inspect(context.Background(), impl, sbSrv, pins)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(inspSB.ConnectionChanges, []string{"sandbox"}) {
		t.Fatalf("Inspect ConnectionChanges = %q, want [sandbox]", inspSB.ConnectionChanges)
	}
	const wantView = `runtime="seatbelt" workspace=ro network=denied memory_cap=none cpu_limit=none drop_caps=[] temp=private`
	if inspSB.CandidateConnection.Sandbox != wantView {
		t.Fatalf("CandidateConnection.Sandbox = %q, want %q", inspSB.CandidateConnection.Sandbox, wantView)
	}
	if !strings.Contains(inspSB.String(), "connection changed: sandbox\n") ||
		!strings.Contains(inspSB.String(), "connection sandbox: "+wantView+"\n") ||
		strings.Contains(inspSB.String(), "secret-canary") {
		t.Fatalf("unexpected sandboxed Inspection.String:\n%s", inspSB.String())
	}

	sbSrv, _ = makeHost()
	sbSrv = sbSrv.WithSandbox(sbA)
	if _, err := Approve(context.Background(), impl, sbSrv, pins, approvalFor(inspSB)); err != nil {
		t.Fatal(err)
	}
	v3Raw := pinBytes(t, pins, "fs")
	if !bytes.Contains(v3Raw, []byte(`"version":3`)) || bytes.Contains(v3Raw, []byte("secret-canary")) || bytes.Contains(v3Raw, []byte("seatbelt")) {
		t.Fatalf("v3 pin bytes = %s; want version 3 with only HMAC digests", v3Raw)
	}

	// 4. Matching v3 reconnect succeeds under RequirePinned.
	sbSrv, _ = makeHost()
	sbSrv = sbSrv.WithSandbox(sbA)
	m, w, err = Connect(context.Background(), impl, []Server{sbSrv}, ConnectOptions{Pins: pins, RequirePinned: true})
	if err != nil || len(w) != 0 || len(m.Tools()) != 1 {
		t.Fatalf("approved v3 Connect = (tools=%d, warns=%v, err=%v)", len(m.Tools()), w, err)
	}
	_ = m.Close()

	// 5. Sandbox policy change (AllowNetwork=true) AND Sandbox -> Host downgrade both fail preflight before launch with [sandbox].
	for label, candidateSrv := range map[string]func() (Server, *countingTransport){
		"policy_change": func() (Server, *countingTransport) {
			s, d := makeHost()
			return s.WithSandbox(sbB), d
		},
		"downgrade_to_host": makeHost,
	} {
		t.Run(label, func(t *testing.T) {
			s, d := candidateSrv()
			m, w, err := Connect(context.Background(), impl, []Server{s}, ConnectOptions{Pins: pins})
			if err != nil {
				t.Fatal(err)
			}
			_ = m.Close()
			ref := admission(t, w)
			if len(m.Tools()) != 0 || ref.Reason != "connection_changed" || !slices.Equal(ref.ConnectionChanges, []string{"sandbox"}) {
				t.Fatalf("%s = (tools=%d, %+v), want connection_changed [sandbox]", label, len(m.Tools()), ref)
			}
			if d.dials.Load() != 0 {
				t.Fatalf("%s dialed %d time(s), want 0", label, d.dials.Load())
			}
			if !bytes.Equal(v3Raw, pinBytes(t, pins, "fs")) {
				t.Fatalf("%s modified v3 pin bytes", label)
			}
		})
	}

	// 6. Strict v3 schema validation rejects malformed v3 records and v2 records carrying "sandbox".
	for name, mutate := range map[string]func(map[string]any, map[string]any){
		"v3_missing_sandbox": func(_, c map[string]any) {
			delete(c["fields"].(map[string]any), "sandbox")
		},
		"v3_http_kind": func(_, c map[string]any) {
			c["kind"] = "http"
			c["fields"] = map[string]any{
				"origin":   strings.Repeat("a", 64),
				"endpoint": strings.Repeat("b", 64),
			}
		},
		"v3_extra_field": func(_, c map[string]any) {
			c["fields"].(map[string]any)["extra"] = strings.Repeat("a", 64)
		},
		"v3_bad_sandbox_tag": func(_, c map[string]any) {
			c["fields"].(map[string]any)["sandbox"] = "not-hex"
		},
		"v2_with_sandbox_field": func(r, _ map[string]any) {
			r["version"] = 2
		},
		"unsupported_version_4": func(r, _ map[string]any) {
			r["version"] = 4
		},
	} {
		t.Run(name, func(t *testing.T) {
			s := pinStoreForTest(t)
			var rec map[string]any
			if err := json.Unmarshal(v3Raw, &rec); err != nil {
				t.Fatal(err)
			}
			rec["workspace"] = s.workspace
			connMap := maps.Clone(rec["connection"].(map[string]any))
			connMap["fields"] = maps.Clone(connMap["fields"].(map[string]any))
			rec["connection"] = connMap
			mutate(rec, connMap)
			raw, err := json.Marshal(rec)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(s.dir, fsKey+".json"), raw, 0o600); err != nil {
				t.Fatal(err)
			}
			if _, _, err := s.capturePin(context.Background(), "fs"); err == nil {
				t.Fatalf("capturePin accepted malformed record %s", name)
			}
		})
	}
}

type fakeStdioProcess struct {
	pid        int
	stdin      io.WriteCloser
	stdout     io.ReadCloser
	terminateF func() error
	killF      func() error
	waitF      func() error
}

func (f *fakeStdioProcess) PID() int              { return f.pid }
func (f *fakeStdioProcess) Stdin() io.WriteCloser { return f.stdin }
func (f *fakeStdioProcess) Stdout() io.ReadCloser { return f.stdout }
func (f *fakeStdioProcess) Stderr() []byte        { return nil }
func (f *fakeStdioProcess) StderrTruncated() bool { return false }
func (f *fakeStdioProcess) Terminate() error      { return f.terminateF() }
func (f *fakeStdioProcess) Kill() error           { return f.killF() }
func (f *fakeStdioProcess) Wait() error           { return f.waitF() }

func syntheticExitError(t *testing.T) error {
	t.Helper()
	var cmd *exec.Cmd
	if runtime.GOOS == "windows" {
		cmd = exec.Command("cmd", "/c", "exit 7")
	} else {
		cmd = exec.Command("sh", "-c", "exit 7")
	}
	err := cmd.Run()
	var ee *exec.ExitError
	if !errors.As(err, &ee) {
		t.Fatalf("expected *exec.ExitError, got %T (%v)", err, err)
	}
	return err
}

func TestNativeStdioConnShutdownAndStdioWaitErrorSeparation(t *testing.T) {
	exitErr := syntheticExitError(t)
	cleanFailure := errors.New("seatbelt temp cleanup failed")
	observeFailure := errors.New("kqueue exit observer failed")
	signalFailure := errors.New("killpg EIO")

	t.Run("expected_exit_error_alone_is_suppressed_on_close", func(t *testing.T) {
		r1, w1 := io.Pipe()
		r2, w2 := io.Pipe()
		defer func() { _ = r1.Close(); _ = w2.Close() }()
		proc := &fakeStdioProcess{
			pid:        101,
			stdin:      w1,
			stdout:     r2,
			terminateF: func() error { return nil },
			killF:      func() error { return nil },
			waitF: func() error {
				return &agenttools.StdioWaitError{ExitErr: exitErr}
			},
		}
		ctrl := newNativeStdioConn(proc, agenttools.SandboxRuntimeSeatbelt, 20*time.Millisecond, 20*time.Millisecond)
		if err := ctrl.close(); err != nil {
			t.Fatalf("close() with expected ExitErr alone = %v, want nil", err)
		}
	})

	for _, tc := range []struct {
		name    string
		waitErr error
		termErr error
		killErr error
		wantErr error
	}{
		{
			name:    "cleanup_error_not_masked_by_exit_error",
			waitErr: &agenttools.StdioWaitError{ExitErr: exitErr, CleanupErr: cleanFailure},
			wantErr: cleanFailure,
		},
		{
			name:    "cleanup_error_on_zero_exit",
			waitErr: &agenttools.StdioWaitError{CleanupErr: cleanFailure},
			wantErr: cleanFailure,
		},
		{
			name:    "observe_error_not_masked_by_exit_error",
			waitErr: &agenttools.StdioWaitError{ExitErr: exitErr, ObserveErr: observeFailure},
			wantErr: observeFailure,
		},
		{
			name:    "wait_signal_error_not_masked_by_exit_error",
			waitErr: &agenttools.StdioWaitError{ExitErr: exitErr, SignalErr: signalFailure},
			wantErr: signalFailure,
		},
		{
			name:    "terminate_signal_error_preserved_in_stdio_wait_error",
			waitErr: &agenttools.StdioWaitError{ExitErr: exitErr},
			termErr: signalFailure,
			wantErr: signalFailure,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r1, w1 := io.Pipe()
			r2, w2 := io.Pipe()
			defer func() { _ = r1.Close(); _ = w2.Close() }()

			waitGate := make(chan struct{})
			if tc.termErr == nil {
				close(waitGate)
			}
			proc := &fakeStdioProcess{
				pid:    202,
				stdin:  w1,
				stdout: r2,
				terminateF: func() error {
					if tc.termErr != nil {
						close(waitGate)
					}
					return tc.termErr
				},
				killF: func() error { return tc.killErr },
				waitF: func() error {
					<-waitGate
					return tc.waitErr
				},
			}
			ctrl := newNativeStdioConn(proc, agenttools.SandboxRuntimeSeatbelt, 15*time.Millisecond, 50*time.Millisecond)
			err := ctrl.close()
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("close() = %v, want wrapping %v", err, tc.wantErr)
			}
			var we *agenttools.StdioWaitError
			if !errors.As(err, &we) {
				t.Fatalf("close() = %T (%v), want *agenttools.StdioWaitError in chain", err, err)
			}
			if we.NonExitErr() == nil {
				t.Fatalf("StdioWaitError.NonExitErr() = nil, want non-nil (%+v)", we)
			}
			// Manager.Close wraps session close errors in *closeError with fixed
			// UI-safe text while preserving errors.Is / errors.As.
			mgr := &Manager{
				sessions: []*gomcp.ClientSession{nil},
				closers:  []func() error{ctrl.close},
			}
			mgrErr := mgr.Close()
			if mgrErr == nil || mgrErr.Error() != "mcpclient: closing MCP sessions failed" {
				t.Fatalf("Manager.Close() = %v, want fixed closeError text", mgrErr)
			}
			var mgrWE *agenttools.StdioWaitError
			if !errors.As(mgrErr, &mgrWE) || !errors.Is(mgrErr, tc.wantErr) {
				t.Fatalf("Manager.Close() did not preserve StdioWaitError cause: %v", mgrErr)
			}
		})
	}

	t.Run("seatbelt_vs_bwrap_escalation_and_unreapable_timeout", func(t *testing.T) {
		for _, rt := range []agenttools.SandboxRuntime{
			agenttools.SandboxRuntimeSeatbelt,
			agenttools.SandboxRuntimeBwrap,
		} {
			r1, w1 := io.Pipe()
			r2, w2 := io.Pipe()
			defer func() { _ = r1.Close(); _ = w2.Close() }()

			var terms, kills atomic.Int32
			blockForever := make(chan struct{})
			defer close(blockForever)

			proc := &fakeStdioProcess{
				pid:        303,
				stdin:      w1,
				stdout:     r2,
				terminateF: func() error { terms.Add(1); return nil },
				killF:      func() error { kills.Add(1); return nil },
				waitF:      func() error { <-blockForever; return nil },
			}
			ctrl := newNativeStdioConn(proc, rt, 10*time.Millisecond, 10*time.Millisecond)
			err := ctrl.close()
			if !errors.Is(err, errSandboxedSubprocessHang) {
				t.Fatalf("%s hung close() = %v, want errSandboxedSubprocessHang", rt, err)
			}
			if terms.Load() != 1 || kills.Load() != 1 {
				t.Fatalf("%s terms=%d kills=%d, want 1 and 1", rt, terms.Load(), kills.Load())
			}
		}
	})
}
