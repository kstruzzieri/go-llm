package tools

import (
	"bytes"
	"context"
	"errors"
	"go/parser"
	"go/token"
	"io"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestSandboxPolicyEqualCoversAllFields(t *testing.T) {
	// Pin the exact field count of SandboxConfig so adding a field forces an
	// explicit update to SandboxPolicyEqual and its tests.
	if got := reflect.TypeFor[SandboxConfig]().NumField(); got != 9 {
		t.Fatalf("SandboxConfig has %d fields; update SandboxPolicyEqual and this test", got)
	}

	base := SandboxConfig{
		Runtime:            SandboxRuntimeSeatbelt,
		AllowNetwork:       true,
		MemoryCapMB:        512,
		CPULimit:           1.5,
		DropCaps:           []string{"CAP_NET_RAW", "CAP_SYS_ADMIN"},
		ReadOnlyRoots:      []string{"/opt/toolchain-a", "/opt/toolchain-b"},
		DeveloperDirectory: "/Applications/Xcode.app/Contents/Developer",
		Env: []SandboxEnv{
			{Name: "GOPROXY", Value: "off"},
			{Name: "GOMODCACHE", Value: "/opt/toolchain-a/mod"},
		},
		TempEnv: []string{"GOCACHE"},
	}

	reordered := SandboxConfig{
		Runtime:            SandboxRuntimeSeatbelt,
		AllowNetwork:       true,
		MemoryCapMB:        512,
		CPULimit:           1.5,
		DropCaps:           []string{"CAP_SYS_ADMIN", "CAP_NET_RAW", "CAP_NET_RAW"},
		ReadOnlyRoots:      []string{"/opt/toolchain-b", "/opt/toolchain-a", "/opt/toolchain-a"},
		DeveloperDirectory: "/Applications/Xcode.app/Contents/Developer",
		Env: []SandboxEnv{
			{Name: "GOMODCACHE", Value: "/opt/toolchain-a/mod"},
			{Name: "GOPROXY", Value: "off"},
		},
		TempEnv: []string{"GOCACHE"},
	}

	cases := []struct {
		name string
		a, b SandboxConfig
		want bool
	}{
		{"identical_full", base, base.Clone(), true},
		{"normalized_reordered_and_deduped", base, reordered, true},
		{"empty_runtime_equals_host", SandboxConfig{}, SandboxConfig{Runtime: SandboxRuntimeHost}, true},
		{"neg_zero_cpu_equals_zero", SandboxConfig{Runtime: SandboxRuntimeSeatbelt, CPULimit: math.Copysign(0, -1)}, SandboxConfig{Runtime: SandboxRuntimeSeatbelt, CPULimit: 0}, true},
		{"nil_vs_empty_slices", SandboxConfig{Runtime: SandboxRuntimeBwrap}, SandboxConfig{Runtime: SandboxRuntimeBwrap, DropCaps: []string{}, ReadOnlyRoots: []string{}, Env: []SandboxEnv{}, TempEnv: []string{}}, true},
		{"diff_runtime", base, func() SandboxConfig { c := base.Clone(); c.Runtime = SandboxRuntimeBwrap; return c }(), false},
		{"diff_network", base, func() SandboxConfig { c := base.Clone(); c.AllowNetwork = false; return c }(), false},
		{"diff_memory", base, func() SandboxConfig { c := base.Clone(); c.MemoryCapMB = 256; return c }(), false},
		{"diff_cpu", base, func() SandboxConfig { c := base.Clone(); c.CPULimit = 2.0; return c }(), false},
		{"diff_drop_caps", base, func() SandboxConfig { c := base.Clone(); c.DropCaps = []string{"CAP_NET_RAW"}; return c }(), false},
		{"diff_read_only_roots", base, func() SandboxConfig { c := base.Clone(); c.ReadOnlyRoots = []string{"/opt/toolchain-a"}; return c }(), false},
		{"diff_developer_dir", base, func() SandboxConfig { c := base.Clone(); c.DeveloperDirectory = ""; return c }(), false},
		{"diff_env", base, func() SandboxConfig {
			c := base.Clone()
			c.Env = []SandboxEnv{{Name: "GOPROXY", Value: "off"}}
			return c
		}(), false},
		{"diff_temp_env", base, func() SandboxConfig { c := base.Clone(); c.TempEnv = nil; return c }(), false},
		{"invalid_a_returns_false", SandboxConfig{Runtime: SandboxRuntimeSeatbelt, MemoryCapMB: -1}, SandboxConfig{Runtime: SandboxRuntimeSeatbelt}, false},
		{"invalid_both_fail_closed", SandboxConfig{Runtime: SandboxRuntimeSeatbelt, MemoryCapMB: -1}, SandboxConfig{Runtime: SandboxRuntimeSeatbelt, MemoryCapMB: -1}, false},
		{"invalid_host_with_network", SandboxConfig{Runtime: SandboxRuntimeHost, AllowNetwork: true}, SandboxConfig{Runtime: SandboxRuntimeHost, AllowNetwork: true}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := SandboxPolicyEqual(tc.a, tc.b); got != tc.want {
				t.Fatalf("SandboxPolicyEqual = %v, want %v", got, tc.want)
			}
			if got := SandboxPolicyEqual(tc.b, tc.a); got != tc.want {
				t.Fatalf("SandboxPolicyEqual (reversed) = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestAgentToolsHasZeroMCPSDKImports(t *testing.T) {
	entries, err := os.ReadDir(".")
	if err != nil {
		t.Fatal(err)
	}
	fset := token.NewFileSet()
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".go") {
			continue
		}
		f, err := parser.ParseFile(fset, e.Name(), nil, parser.ImportsOnly)
		if err != nil {
			t.Fatalf("parse %s: %v", e.Name(), err)
		}
		for _, imp := range f.Imports {
			if strings.Contains(imp.Path.Value, "modelcontextprotocol/go-sdk") {
				t.Errorf("%s imports forbidden MCP SDK %s", e.Name(), imp.Path.Value)
			}
		}
	}
}

func TestNewStdioProcessLauncherFailClosed(t *testing.T) {
	ws := t.TempDir()
	otherRuntime := SandboxRuntimeBwrap
	if runtime.GOOS == "linux" {
		otherRuntime = SandboxRuntimeSeatbelt
	}

	cases := []struct {
		name string
		cfg  SandboxConfig
		root string
	}{
		{"empty_runtime_host", SandboxConfig{}, ws},
		{"explicit_host_runtime", SandboxConfig{Runtime: SandboxRuntimeHost}, ws},
		{"unknown_runtime", SandboxConfig{Runtime: "docker-future"}, ws},
		{"negative_memory", SandboxConfig{Runtime: SandboxRuntimeSeatbelt, MemoryCapMB: -1}, ws},
		{"nan_cpu", SandboxConfig{Runtime: SandboxRuntimeSeatbelt, CPULimit: math.NaN()}, ws},
		{"wrong_os_runtime", SandboxConfig{Runtime: otherRuntime}, ws},
		{"broad_root", SandboxConfig{Runtime: SandboxRuntimeSeatbelt}, "/"},
		{"nonexistent_root", SandboxConfig{Runtime: SandboxRuntimeSeatbelt}, filepath.Join(ws, "does-not-exist")},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			l, err := NewStdioProcessLauncher(tc.cfg, tc.root)
			if err == nil {
				t.Fatalf("expected error, got launcher %+v", l)
			}
			if !errors.Is(err, ErrSandboxPolicy) {
				t.Fatalf("err = %v, want wrapping ErrSandboxPolicy", err)
			}
		})
	}

	t.Run("nil_launcher_methods_safe_and_fail_closed", func(t *testing.T) {
		var l *StdioProcessLauncher
		if got := l.Config(); got.Runtime != "" {
			t.Fatalf("nil Config() = %+v, want zero", got)
		}
		if got := l.WorkspaceRoot(); got != "" {
			t.Fatalf("nil WorkspaceRoot() = %q, want empty", got)
		}
		if _, err := l.Start(context.Background(), StdioProcessSpec{}); !errors.Is(err, ErrSandboxPolicy) {
			t.Fatalf("nil Start err = %v, want ErrSandboxPolicy", err)
		}
	})

	t.Run("nil_process_methods_safe", func(t *testing.T) {
		var p *StdioProcess
		if p.PID() != 0 || p.Stdin() != nil || p.Stdout() != nil || p.Stderr() != nil || p.StderrTruncated() {
			t.Fatalf("nil StdioProcess getters returned non-zero values")
		}
		if err := p.Terminate(); err != nil {
			t.Fatalf("nil Terminate = %v", err)
		}
		if err := p.Kill(); err != nil {
			t.Fatalf("nil Kill = %v", err)
		}
		if err := p.Wait(); err != nil {
			t.Fatalf("nil Wait = %v", err)
		}
	})
}

func TestMergeStdioEnv(t *testing.T) {
	cfgWithToolchain := SandboxConfig{
		Runtime:            SandboxRuntimeSeatbelt,
		ReadOnlyRoots:      []string{"/opt/go"},
		DeveloperDirectory: "/Applications/Xcode.app/Contents/Developer",
		Env: []SandboxEnv{
			{Name: "GOPROXY", Value: "off"},
			{Name: "GOMODCACHE", Value: "/opt/go/pkg/mod"},
		},
		TempEnv: []string{"GOCACHE"},
	}

	t.Run("valid_merge_and_578_path_filtering", func(t *testing.T) {
		got, err := mergeStdioEnv(
			[]string{
				"Z_CUSTOM=value-z",
				"PATH=.:/usr/bin::relative/bin:/bin:",
				"API_TOKEN=secret-token-value",
				"GOCACHE=/custom/cache", // allowed when cfg does not claim TempEnv GOCACHE
			},
			SandboxConfig{Runtime: SandboxRuntimeBwrap},
			"/tmp",
		)
		if err != nil {
			t.Fatalf("mergeStdioEnv: %v", err)
		}
		want := []string{
			"API_TOKEN=secret-token-value",
			"GOCACHE=/custom/cache",
			"PATH=/usr/bin:/bin",
			"TMPDIR=/tmp",
			"Z_CUSTOM=value-z",
		}
		if !slices.Equal(got, want) {
			t.Fatalf("got %v, want %v", got, want)
		}
	})

	t.Run("all_relative_path_is_omitted_not_empty", func(t *testing.T) {
		got, err := mergeStdioEnv([]string{"PATH=.:./bin::relative"}, SandboxConfig{Runtime: SandboxRuntimeBwrap}, "/tmp")
		if err != nil {
			t.Fatalf("mergeStdioEnv: %v", err)
		}
		want := []string{"TMPDIR=/tmp"}
		if !slices.Equal(got, want) {
			t.Fatalf("got %v, want %v", got, want)
		}
	})

	t.Run("empty_spec_env_returns_non_nil_slice_with_backend_env", func(t *testing.T) {
		got, err := mergeStdioEnv(nil, cfgWithToolchain, "/private/tmp/sb-1")
		if err != nil {
			t.Fatalf("mergeStdioEnv: %v", err)
		}
		if got == nil {
			t.Fatal("got nil slice, want non-nil")
		}
		for _, wantEntry := range []string{
			"TMPDIR=/private/tmp/sb-1",
			"GOCACHE=/private/tmp/sb-1/gocache",
			"GOMODCACHE=/opt/go/pkg/mod",
			"GOPROXY=off",
			"GIT_CONFIG_GLOBAL=/dev/null",
			"GIT_CONFIG_NOSYSTEM=1",
			"PYTHONDONTWRITEBYTECODE=1",
		} {
			if !slices.Contains(got, wantEntry) {
				t.Errorf("missing %q in %v", wantEntry, got)
			}
		}
	})

	const canary = "SUPER_SECRET_CANARY_987654"
	rejectCases := []struct {
		name string
		env  []string
		cfg  SandboxConfig
		want string
	}{
		{"tmpdir_conflict", []string{"TMPDIR=" + canary}, SandboxConfig{Runtime: SandboxRuntimeBwrap}, "backend-owned variable TMPDIR"},
		{"tmpdir_even_matching_tmp", []string{"TMPDIR=/tmp"}, SandboxConfig{Runtime: SandboxRuntimeBwrap}, "backend-owned variable TMPDIR"},
		{"gocache_conflict", []string{"GOCACHE=" + canary}, cfgWithToolchain, "backend-owned variable GOCACHE"},
		{"goproxy_conflict", []string{"GOPROXY=" + canary}, cfgWithToolchain, "backend-owned variable GOPROXY"},
		{"gomodcache_conflict", []string{"GOMODCACHE=" + canary}, cfgWithToolchain, "backend-owned variable GOMODCACHE"},
		{"git_config_global_conflict", []string{"GIT_CONFIG_GLOBAL=" + canary}, cfgWithToolchain, "backend-owned variable GIT_CONFIG_GLOBAL"},
		{"git_config_nosystem_conflict", []string{"GIT_CONFIG_NOSYSTEM=" + canary}, cfgWithToolchain, "backend-owned variable GIT_CONFIG_NOSYSTEM"},
		{"python_bytecode_conflict", []string{"PYTHONDONTWRITEBYTECODE=" + canary}, cfgWithToolchain, "backend-owned variable PYTHONDONTWRITEBYTECODE"},
		{"ld_preload", []string{"LD_PRELOAD=" + canary}, SandboxConfig{Runtime: SandboxRuntimeBwrap}, "loader-control variable LD_PRELOAD"},
		{"ld_library_path", []string{"LD_LIBRARY_PATH=" + canary}, SandboxConfig{Runtime: SandboxRuntimeBwrap}, "loader-control variable LD_LIBRARY_PATH"},
		{"ld_audit_lowercase", []string{"ld_audit=" + canary}, SandboxConfig{Runtime: SandboxRuntimeBwrap}, "loader-control variable ld_audit"},
		{"dyld_insert_libraries", []string{"DYLD_INSERT_LIBRARIES=" + canary}, SandboxConfig{Runtime: SandboxRuntimeSeatbelt}, "loader-control variable DYLD_INSERT_LIBRARIES"},
		{"dyld_library_path", []string{"DYLD_LIBRARY_PATH=" + canary}, SandboxConfig{Runtime: SandboxRuntimeSeatbelt}, "loader-control variable DYLD_LIBRARY_PATH"},
		{"dyld_framework_path", []string{"DYLD_FRAMEWORK_PATH=" + canary}, SandboxConfig{Runtime: SandboxRuntimeSeatbelt}, "loader-control variable DYLD_FRAMEWORK_PATH"},
		{"rtld_preload", []string{"RTLD_PRELOAD=" + canary}, SandboxConfig{Runtime: SandboxRuntimeBwrap}, "loader-control variable RTLD_PRELOAD"},
		{"glibc_tunables", []string{"GLIBC_TUNABLES=" + canary}, SandboxConfig{Runtime: SandboxRuntimeBwrap}, "loader-control variable GLIBC_TUNABLES"},
		{"gconv_path", []string{"GCONV_PATH=" + canary}, SandboxConfig{Runtime: SandboxRuntimeBwrap}, "loader-control variable GCONV_PATH"},
		{"hostaliases", []string{"HOSTALIASES=" + canary}, SandboxConfig{Runtime: SandboxRuntimeBwrap}, "loader-control variable HOSTALIASES"},
		{"duplicate_name", []string{"FOO=first", "FOO=" + canary}, SandboxConfig{Runtime: SandboxRuntimeBwrap}, "repeats variable FOO"},
		{"bare_secret_missing_equals", []string{canary}, SandboxConfig{Runtime: SandboxRuntimeBwrap}, "entry 1 is not a valid NAME=value"},
		{"invalid_name", []string{"1BAD=" + canary}, SandboxConfig{Runtime: SandboxRuntimeBwrap}, "entry 1 is not a valid NAME=value"},
		{"nul_in_value", []string{"FOO=" + canary + "\x00tail"}, SandboxConfig{Runtime: SandboxRuntimeBwrap}, "entry 1 contains NUL"},
	}
	for _, tc := range rejectCases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := mergeStdioEnv(tc.env, tc.cfg, "/tmp")
			if err == nil {
				t.Fatalf("expected error containing %q, got nil", tc.want)
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %q, want substring %q", err.Error(), tc.want)
			}
			if strings.Contains(err.Error(), canary) {
				t.Fatalf("error leaked secret value canary: %q", err.Error())
			}
		})
	}
}

func TestSeatbeltProfileReadOnlyWorkspace(t *testing.T) {
	p := seatbeltPolicy{
		workspaceRoot:     "/Users/dev/project",
		tempRoot:          "/private/tmp/go-llm-seatbelt-123",
		exePath:           "/usr/local/bin/mcp-server",
		systemReadRoots:   []string{"/usr/bin", "/usr/lib"},
		metadataAncestors: []string{"/", "/Users", "/Users/dev", "/private", "/private/tmp", "/usr", "/usr/local", "/usr/local/bin"},
		workspaceReadOnly: true,
	}
	prof, err := buildSeatbeltProfile(p)
	if err != nil {
		t.Fatalf("buildSeatbeltProfile: %v", err)
	}
	if !strings.Contains(prof, "(allow file-write*\n  (subpath \"/private/tmp/go-llm-seatbelt-123\"))\n") {
		t.Fatalf("expected write allow for private temp only, got:\n%s", prof)
	}
	if strings.Contains(prof, "(deny file-write*") {
		t.Fatalf("read-only workspace profile should not emit git write-deny block:\n%s", prof)
	}
	if !strings.Contains(prof, "(allow file-read*") || !strings.Contains(prof, "(subpath \"/Users/dev/project\")") {
		t.Fatalf("expected workspace read allowance, got:\n%s", prof)
	}

	// Contradictory git write-deny lists with workspaceReadOnly must fail closed.
	pBad := p
	pBad.gitDirs = []string{"/Users/dev/project/.git"}
	if _, err := buildSeatbeltProfile(pBad); err == nil {
		t.Fatal("expected error combining workspaceReadOnly with gitDirs")
	}
}

func TestBwrapArgsReadOnlyWorkspaceAndArgsFD(t *testing.T) {
	base := bwrapPolicy{
		workspaceRoot:     "/home/dev/project",
		exePath:           "/opt/bin/mcp-server",
		chdir:             "/home/dev/project",
		systemReadRoots:   []string{"/usr/bin", "/usr/lib"},
		topLevelDirs:      []string{"/bin"},
		etcLiterals:       []string{"/etc/ld.so.cache"},
		workspaceReadOnly: true,
		envFromArgsFD:     3,
	}

	t.Run("external_exe_gets_ro_bind_and_args_fd", func(t *testing.T) {
		args, err := buildBwrapArgs(base)
		if err != nil {
			t.Fatalf("buildBwrapArgs: %v", err)
		}
		joined := strings.Join(args, " ")
		if !strings.Contains(joined, "--clearenv --args 3") {
			t.Fatalf("expected --clearenv --args 3, got: %s", joined)
		}
		if strings.Contains(joined, "--setenv") {
			t.Fatalf("unexpected --setenv in argv when envFromArgsFD is set: %s", joined)
		}
		if !strings.Contains(joined, "--ro-bind /home/dev/project /home/dev/project") {
			t.Fatalf("expected read-only workspace mount, got: %s", joined)
		}
		if strings.Contains(joined, " --bind /home/dev/project ") {
			t.Fatalf("unexpected writable --bind for workspace: %s", joined)
		}
		if !strings.Contains(joined, "--ro-bind /opt/bin/mcp-server /opt/bin/mcp-server") {
			t.Fatalf("expected external exe --ro-bind, got: %s", joined)
		}
	})

	t.Run("workspace_resident_exe_omits_redundant_ro_bind", func(t *testing.T) {
		p := base
		p.exePath = "/home/dev/project/bin/mcp-server"
		args, err := buildBwrapArgs(p)
		if err != nil {
			t.Fatalf("buildBwrapArgs: %v", err)
		}
		joined := strings.Join(args, " ")
		if strings.Contains(joined, "--ro-bind /home/dev/project/bin/mcp-server") {
			t.Fatalf("workspace-resident exe must not emit redundant --ro-bind inside RO workspace: %s", joined)
		}
	})

	t.Run("contradictory_policies_fail_closed", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			edit func(*bwrapPolicy)
		}{
			{"args_fd_negative", func(p *bwrapPolicy) { p.envFromArgsFD = -1 }},
			{"args_fd_1", func(p *bwrapPolicy) { p.envFromArgsFD = 1 }},
			{"args_fd_2", func(p *bwrapPolicy) { p.envFromArgsFD = 2 }},
			{"args_fd_with_payload_env", func(p *bwrapPolicy) { p.payloadEnv = []string{"PATH=/usr/bin"} }},
			{"args_fd_with_toolchain_env", func(p *bwrapPolicy) { p.toolchainEnv = []string{"GOPROXY=off"} }},
			{"ro_workspace_with_git_writable", func(p *bwrapPolicy) { p.gitWritable = []string{"/home/dev/project/.git"} }},
			{"ro_workspace_with_git_readonly", func(p *bwrapPolicy) { p.gitReadOnly = []string{"/home/dev/project/.git/hooks"} }},
		} {
			t.Run(tc.name, func(t *testing.T) {
				p := base
				tc.edit(&p)
				if _, err := buildBwrapArgs(p); err == nil {
					t.Fatalf("expected error for %s, got nil", tc.name)
				}
			})
		}
	})
}

type failingWriteCloser struct {
	writeFn func(p []byte) (int, error)
	closeFn func() error
}

func (f *failingWriteCloser) Write(p []byte) (int, error) {
	if f.writeFn != nil {
		return f.writeFn(p)
	}
	return len(p), nil
}

func (f *failingWriteCloser) Close() error {
	if f.closeFn != nil {
		return f.closeFn()
	}
	return nil
}

func TestEncodeAndWriteBwrapArgsFD(t *testing.T) {
	const secret = "SECRET_BWRAP_TOKEN_4242"

	encoded, err := encodeBwrapEnvArgs([]string{"API_KEY=" + secret, "TMPDIR=/tmp"})
	if err != nil {
		t.Fatalf("encodeBwrapEnvArgs: %v", err)
	}
	want := "--setenv\x00API_KEY\x00" + secret + "\x00--setenv\x00TMPDIR\x00/tmp\x00"
	if string(encoded) != want {
		t.Fatalf("encoded = %q, want %q", encoded, want)
	}

	for _, tc := range []struct {
		name string
		env  []string
	}{
		{"nul_value", []string{"API_KEY=" + secret + "\x00x"}},
		{"malformed", []string{secret}},
		{"duplicate", []string{"API_KEY=a", "API_KEY=" + secret}},
	} {
		t.Run("encode_reject_"+tc.name, func(t *testing.T) {
			_, err := encodeBwrapEnvArgs(tc.env)
			if err == nil {
				t.Fatal("expected error")
			}
			if strings.Contains(err.Error(), secret) {
				t.Fatalf("error leaked secret: %q", err.Error())
			}
		})
	}

	t.Run("write_large_payload_over_pipe", func(t *testing.T) {
		r, w := io.Pipe()
		large := bytes.Repeat([]byte("A"), 192*1024)
		readCh := make(chan []byte, 1)
		go func() {
			data, _ := io.ReadAll(r)
			_ = r.Close()
			readCh <- data
		}()
		if err := writeBwrapArgsFD(context.Background(), w, large, nil); err != nil {
			t.Fatalf("writeBwrapArgsFD: %v", err)
		}
		if got := <-readCh; !bytes.Equal(got, large) {
			t.Fatalf("read %d bytes, want %d", len(got), len(large))
		}
	})

	t.Run("write_error_accounted_and_redacted", func(t *testing.T) {
		wantErr := errors.New("broken pipe")
		err := writeBwrapArgsFD(context.Background(), &failingWriteCloser{
			writeFn: func([]byte) (int, error) { return 0, wantErr },
		}, []byte(secret), nil)
		if !errors.Is(err, wantErr) {
			t.Fatalf("err = %v, want %v", err, wantErr)
		}
		if strings.Contains(err.Error(), secret) {
			t.Fatalf("error leaked secret: %q", err.Error())
		}
	})

	t.Run("short_write_accounted", func(t *testing.T) {
		err := writeBwrapArgsFD(context.Background(), &failingWriteCloser{
			writeFn: func(p []byte) (int, error) { return len(p) - 1, nil },
		}, []byte("hello"), nil)
		if !errors.Is(err, io.ErrShortWrite) {
			t.Fatalf("err = %v, want io.ErrShortWrite", err)
		}
	})

	t.Run("close_error_accounted", func(t *testing.T) {
		wantErr := errors.New("close failed")
		err := writeBwrapArgsFD(context.Background(), &failingWriteCloser{
			closeFn: func() error { return wantErr },
		}, []byte("hello"), nil)
		if !errors.Is(err, wantErr) {
			t.Fatalf("err = %v, want %v", err, wantErr)
		}
	})

	t.Run("context_cancel_unblocks_and_invokes_onCancel", func(t *testing.T) {
		r, w := io.Pipe()
		defer func() { _ = r.Close() }()
		ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
		defer cancel()
		canceled := false
		err := writeBwrapArgsFD(ctx, w, bytes.Repeat([]byte("X"), 1024), func() {
			canceled = true
		})
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("err = %v, want DeadlineExceeded", err)
		}
		if !canceled {
			t.Fatal("expected onCancel callback to run")
		}
	})
}

func TestStdioWaitErrorSeparation(t *testing.T) {
	if err := buildStdioWaitError(nil, nil, nil, nil); err != nil {
		t.Fatalf("all-nil buildStdioWaitError = %v, want nil", err)
	}

	exitErr := &exec.ExitError{}
	obsErr := errors.New("observer boom")
	sigErr := errors.New("signal boom")
	cleanErr := errors.New("cleanup boom")

	err := buildStdioWaitError(exitErr, obsErr, sigErr, cleanErr)
	var we *StdioWaitError
	if !errors.As(err, &we) {
		t.Fatalf("expected *StdioWaitError, got %T", err)
	}
	if we.ExitErr != exitErr || we.ObserveErr != obsErr || we.SignalErr != sigErr || we.CleanupErr != cleanErr {
		t.Fatalf("fields mismatch: %+v", we)
	}
	var gotExit *exec.ExitError
	if !errors.As(err, &gotExit) {
		t.Fatal("errors.As(*exec.ExitError) should match")
	}
	for _, want := range []error{obsErr, sigErr, cleanErr} {
		if !errors.Is(err, want) {
			t.Errorf("errors.Is(%v) = false", want)
		}
		if !errors.Is(we.NonExitErr(), want) {
			t.Errorf("NonExitErr errors.Is(%v) = false", want)
		}
	}
	if errors.Is(we.NonExitErr(), exitErr) {
		t.Fatal("NonExitErr must not contain ExitErr")
	}
	if onlyExit := (&StdioWaitError{ExitErr: exitErr}).NonExitErr(); onlyExit != nil {
		t.Fatalf("exit-only NonExitErr = %v, want nil", onlyExit)
	}

	t.Run("classifyStdioReapErr_separates_exit_from_reap_failure", func(t *testing.T) {
		if ex, obs := classifyStdioReapErr(nil); ex != nil || obs != nil {
			t.Fatalf("nil reapErr = (%v, %v), want (nil, nil)", ex, obs)
		}
		if ex, obs := classifyStdioReapErr(exitErr); ex != exitErr || obs != nil {
			t.Fatalf("ExitError = (%v, %v), want (%v, nil)", ex, obs, exitErr)
		}
		reapFail := errors.New("wait4 ECHILD")
		ex, obs := classifyStdioReapErr(reapFail)
		if ex != nil {
			t.Fatalf("non-exit reap failure populated ExitErr: %v", ex)
		}
		if !errors.Is(obs, reapFail) {
			t.Fatalf("non-exit reap failure ObserveErr = %v, want wrapping %v", obs, reapFail)
		}
		we := buildStdioWaitError(ex, obs, nil, nil).(*StdioWaitError)
		if !errors.Is(we.NonExitErr(), reapFail) {
			t.Fatalf("NonExitErr = %v, want wrapping %v", we.NonExitErr(), reapFail)
		}
	})
}

func TestStdioStderrBuffer(t *testing.T) {
	b := &stdioStderrBuffer{cap: 10}
	var wg sync.WaitGroup
	for range 4 {
		wg.Go(func() {
			n, err := b.Write([]byte("123456"))
			if n != 6 || err != nil {
				t.Errorf("Write = (%d, %v), want (6, nil)", n, err)
			}
		})
	}
	wg.Wait()
	got := b.bytes()
	if len(got) != 10 {
		t.Fatalf("len(bytes) = %d, want 10", len(got))
	}
	if !b.wasTruncated() {
		t.Fatal("expected truncated = true")
	}
	// Mutating returned slice must not affect internal buffer.
	got[0] = 'X'
	if b.bytes()[0] == 'X' {
		t.Fatal("bytes() did not return an owned copy")
	}
}
