package consult

import (
	"bytes"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strconv"
	"strings"
	"testing"
)

// realTempDir is t.TempDir resolved through symlinks: on macOS temp paths live
// under /var, itself a symlink to /private/var, so an unresolved temp path
// would trip the command symlink-traversal check on its own.
func realTempDir(t *testing.T) string {
	t.Helper()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return dir
}

// writeConfig writes body as a consultants file, substituting @CMD@ with a
// real executable it creates, and returns the config and command paths.
func writeConfig(t *testing.T, body string) (configPath, cmdPath string) {
	t.Helper()
	dir := realTempDir(t)
	cmdPath = filepath.Join(dir, "claude-2.1.240")
	if err := os.WriteFile(cmdPath, []byte("#!/bin/sh\nexit 0\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	configPath = filepath.Join(dir, "consultants.json")
	encoded, err := json.Marshal(cmdPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(configPath, []byte(strings.ReplaceAll(body, `"@CMD@"`, string(encoded))), 0o600); err != nil {
		t.Fatal(err)
	}
	return configPath, cmdPath
}

// symlinkedParentCmd returns a path to a real executable reached through a
// symlinked parent directory; the leaf itself is not a symlink.
func symlinkedParentCmd(t *testing.T) string {
	t.Helper()
	root := realTempDir(t)
	realDir := filepath.Join(root, "real")
	if err := os.Mkdir(realDir, 0o700); err != nil {
		t.Fatal(err)
	}
	cmd := filepath.Join(realDir, "claude-2.1.240")
	if err := os.WriteFile(cmd, []byte("#!/bin/sh\nexit 0\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(realDir, filepath.Join(root, "link")); err != nil {
		t.Fatal(err)
	}
	return filepath.Join(root, "link", "claude-2.1.240")
}

const goodConfig = `{"version":1,"consultants":[{"name":"claude","adapter":"claude","command":"@CMD@","sha256":"","model":"opus","timeout_seconds":120,"max_output_bytes":1048576,"trusted_process_egress":true}]}`

func TestLoadAcceptsMinimalValidConfig(t *testing.T) {
	p, _ := writeConfig(t, goodConfig)
	cs, err := Load(p)
	if err != nil || len(cs) != 1 || cs["claude"].Adapter != "claude" || cs["claude"].TimeoutSeconds != 120 {
		t.Fatalf("load: %v %+v", err, cs)
	}
}

func TestLoadRejectsInvalidConfigs(t *testing.T) {
	sub := func(old, new string) string { return strings.Replace(goodConfig, old, new, 1) }
	for name, tc := range map[string]struct{ body, want string }{
		"unknown_field":    {sub(`"model":"opus"`, `"model":"opus","args":["--evil"]`), `unknown field "args"`},
		"relative_command": {sub(`"command":"@CMD@"`, `"command":"claude"`), "command must be an absolute path"},
		"dir_command":      {strings.Replace(goodConfig, "@CMD@", realTempDir(t), 1), "command must be a regular file"},
		"symlink_parent":   {strings.Replace(goodConfig, "@CMD@", symlinkedParentCmd(t), 1), "command path must not traverse symlinks"},
		"egress_false":     {sub(`"trusted_process_egress":true`, `"trusted_process_egress":false`), "trusted_process_egress must be true"},
		"egress_missing":   {sub(`,"trusted_process_egress":true`, ``), "trusted_process_egress must be true"},
		"bad_name":         {sub(`"name":"claude"`, `"name":"Claude Max"`), "name must match"},
		"bad_adapter":      {sub(`"adapter":"claude"`, `"adapter":"future"`), `unsupported adapter "future"`},
		"bad_model":        {sub(`"model":"opus"`, `"model":"sonnet"`), `unsupported model "sonnet"`},
		"timeout_too_long": {sub(`"timeout_seconds":120`, `"timeout_seconds":301`), "timeout_seconds must be 0..300"},
		"timeout_negative": {sub(`"timeout_seconds":120`, `"timeout_seconds":-1`), "timeout_seconds must be 0..300"},
		"output_too_large": {sub(`"max_output_bytes":1048576`, `"max_output_bytes":1048577`), "max_output_bytes must be 0..1048576"},
		"output_negative":  {sub(`"max_output_bytes":1048576`, `"max_output_bytes":-1`), "max_output_bytes must be 0..1048576"},
		"bad_sha":          {sub(`"sha256":""`, `"sha256":"ABC"`), "sha256 must be 64 lowercase hex characters"},
		"version_2":        {sub(`"version":1`, `"version":2`), "unsupported config version 2"},
		"trailing_content": {goodConfig + ` {"version":1,"consultants":[]}`, "trailing content after JSON object"},
		"duplicate_name":   {sub(`]}`, `,{"name":"claude","adapter":"claude","command":"@CMD@","model":"opus","trusted_process_egress":true}]}`), `duplicate consultant name "claude"`},
	} {
		p, _ := writeConfig(t, tc.body)
		_, err := Load(p)
		if err == nil {
			t.Errorf("%s: accepted", name)
			continue
		}
		if !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: rejected for the wrong reason:\n got  %v\n want substring %q", name, err, tc.want)
		}
	}
}

func TestLoadDefaultsAndDisabled(t *testing.T) {
	p, _ := writeConfig(t, strings.Replace(goodConfig, `"timeout_seconds":120,"max_output_bytes":1048576,`, ``, 1))
	cs, err := Load(p)
	if err != nil || cs["claude"].TimeoutSeconds != 120 || cs["claude"].MaxOutputBytes != 1<<20 {
		t.Fatalf("defaults: %v %+v", err, cs)
	}
	// os.UserConfigDir reads XDG_CONFIG_HOME on unix and HOME on darwin; set
	// both so the default path is absent whichever one this platform uses.
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("HOME", t.TempDir())
	if _, err := Load(""); !errors.Is(err, ErrDisabled) {
		t.Fatalf("missing default must disable, got %v", err)
	}
	// The guard must be what rejects a relative path, not a failing open: put
	// a real, loadable config in the working directory so the only reason to
	// fail is the IsAbs check.
	rel, _ := writeConfig(t, goodConfig)
	t.Chdir(filepath.Dir(rel))
	if _, err := Load("consultants.json"); err == nil || !strings.Contains(err.Error(), "config path must be absolute") {
		t.Fatalf("relative explicit path must be rejected as non-absolute, got %v", err)
	}
	if _, err := Load(filepath.Join(t.TempDir(), "missing.json")); err == nil || errors.Is(err, ErrDisabled) {
		t.Fatalf("missing explicit path must fail, not disable: %v", err)
	}
}

// TestLoadDisablesWhenConfigDirIsUnresolvable covers a host with no usable
// config directory at all: a caller that starts with the default path must be
// told /consult is unavailable, not that it is misconfigured, or the whole
// program refuses to start in a stripped environment.
func TestLoadDisablesWhenConfigDirIsUnresolvable(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", "")
	t.Setenv("HOME", "")
	if _, err := DefaultPath(); err == nil {
		t.Skip("this platform resolves a config dir without HOME or XDG_CONFIG_HOME")
	}
	if _, err := Load(""); !errors.Is(err, ErrDisabled) {
		t.Fatalf("unresolvable config dir must disable, got %v", err)
	}
	// An explicit path never consults the environment, so it still fails loud.
	if _, err := Load(filepath.Join(t.TempDir(), "missing.json")); err == nil || errors.Is(err, ErrDisabled) {
		t.Fatalf("explicit path must fail, not disable: %v", err)
	}
}

// TestLoadRejectsAConfigSwappedDuringOpen closes the Lstat-to-open window: a
// file renamed over the path between the two is a different inode, and reading
// it would mean validating one file and obeying another. The swap is a
// write-sibling-then-rename, never a remove-and-recreate: inode reuse would let
// a broken identity check pass on APFS.
func TestLoadRejectsAConfigSwappedDuringOpen(t *testing.T) {
	path, _ := writeConfig(t, goodConfig)
	other, _ := writeConfig(t, goodConfig)
	restore := afterConfigLstat
	t.Cleanup(func() { afterConfigLstat = restore })
	afterConfigLstat = func(string) {
		afterConfigLstat = nil // swap once, so the retry inside Load cannot loop
		if err := os.Rename(other, path); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := Load(path); err == nil || !strings.Contains(err.Error(), "identity changed") {
		t.Fatalf("a config swapped during open must be rejected, got %v", err)
	}
}

// TestLoadHardensTheConfigRead covers the file that names the executable: it
// gets the same regular-file, identity and size discipline as the command it
// declares, so a symlinked, swapped or unbounded config cannot be read.
func TestLoadHardensTheConfigRead(t *testing.T) {
	real, _ := writeConfig(t, goodConfig)
	link := filepath.Join(realTempDir(t), "linked.json")
	if err := os.Symlink(real, link); err != nil {
		t.Fatal(err)
	}
	if _, err := Load(link); err == nil || !strings.Contains(err.Error(), "symlink") {
		t.Fatalf("symlinked config must be rejected, got %v", err)
	}

	big := filepath.Join(realTempDir(t), "big.json")
	if err := os.WriteFile(big, append([]byte(goodConfig), make([]byte, maxConfigBytes)...), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Load(big); err == nil || !strings.Contains(err.Error(), "too large") {
		t.Fatalf("oversized config must be rejected, got %v", err)
	}
}

func TestDefaultPathIsTheDocumentedLocation(t *testing.T) {
	path, err := DefaultPath()
	if err != nil {
		t.Fatal(err)
	}
	if want := filepath.Join("go-llm", "consultants.json"); !strings.HasSuffix(path, want) {
		t.Fatalf("DefaultPath %q does not end in %q", path, want)
	}
}

func TestLoadRejectsSymlinkCommand(t *testing.T) {
	p, cmd := writeConfig(t, goodConfig)
	link := filepath.Join(filepath.Dir(p), "claude")
	if err := os.Symlink(cmd, link); err != nil {
		t.Fatal(err)
	}
	// Pin the message: Lstat also reports a symlink as non-regular, so only the
	// wording distinguishes the symlink arm from the regular-file arm.
	lp, _ := writeConfig(t, strings.Replace(goodConfig, "@CMD@", link, 1))
	_, err := Load(lp)
	if err == nil || !strings.Contains(err.Error(), "must not be a symlink") {
		t.Fatalf("symlink command must be rejected as a symlink, got %v", err)
	}
}

const codexConfig = `{"version":1,"consultants":[{"name":"codex","adapter":"codex","command":"@CMD@","model":"gpt-6-astra","trusted_process_egress":true,"trusted_vendor_runtime":true}]}`

func TestLoadCodex(t *testing.T) {
	for _, tc := range []struct {
		name, old, new string
		valid          bool
	}{
		{"valid", "", "", true},
		{"trust-false", `"trusted_vendor_runtime":true`, `"trusted_vendor_runtime":false`, false},
		{"trust-missing", `,"trusted_vendor_runtime":true`, "", false},
		{"egress", `"trusted_process_egress":true`, `"trusted_process_egress":false`, false},
		{"model", "gpt-6-astra", "gpt-5.5", false},
		{"adapter", `"adapter":"codex"`, `"adapter":"future"`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body := codexConfig
			if tc.old != "" {
				body = strings.Replace(body, tc.old, tc.new, 1)
			}
			path, _ := writeConfig(t, body)
			cs, err := Load(path)
			if (err == nil) != tc.valid {
				t.Fatalf("Load(%s) = %v, want valid=%t", tc.name, err, tc.valid)
			}
			if tc.valid {
				c := cs["codex"]
				if c.Transport != "" || c.Adapter != "codex" || c.Model != "gpt-6-astra" || !c.TrustedVendorRuntime || !c.TrustedProcessEgress || c.TimeoutSeconds != 120 || c.MaxOutputBytes != 1048576 {
					t.Fatalf("Codex defaults = %+v", c)
				}
			}
		})
	}
	for _, flag := range []string{"false", "true"} {
		path, _ := writeConfig(t, strings.Replace(goodConfig, `"model":"opus"`, `"trusted_vendor_runtime":`+flag+`,"model":"opus"`, 1))
		if _, err := Load(path); err != nil {
			t.Fatalf("Claude vendor flag %s: %v", flag, err)
		}
	}
}

func TestLoadTransport(t *testing.T) {
	for _, adapter := range []string{"claude", "codex"} {
		for _, transport := range []string{"", "exec", "app-server", "unknown", "Exec", " app-server"} {
			t.Run(adapter+"/"+transport, func(t *testing.T) {
				body := goodConfig
				if adapter == "codex" {
					body = codexConfig
				}
				body = strings.Replace(body, `"adapter":"`+adapter+`"`, `"adapter":"`+adapter+`","transport":"`+transport+`"`, 1)
				path, _ := writeConfig(t, body)
				cs, err := Load(path)
				valid := transport == "" || transport == "exec" || adapter == "codex" && transport == "app-server"
				if (err == nil) != valid {
					t.Fatalf("Load(%s,%q) = %+v, %v; want valid=%t", adapter, transport, cs, err, valid)
				}
				if !valid && !strings.Contains(err.Error(), "unsupported transport") {
					t.Fatalf("Load(%s,%q) = %v; want unsupported transport", adapter, transport, err)
				}
			})
		}
	}
}

func TestTransportRollbackAndZeroValue(t *testing.T) {
	// Frozen declaration shape from the exec-only strict loader. New binaries
	// accept explicit exec, but this old shape rejects the entire new field.
	type legacyConsultant struct {
		Name                 string `json:"name"`
		Adapter              string `json:"adapter"`
		Command              string `json:"command"`
		SHA256               string `json:"sha256,omitempty"`
		Model                string `json:"model"`
		TimeoutSeconds       int    `json:"timeout_seconds,omitempty"`
		MaxOutputBytes       int    `json:"max_output_bytes,omitempty"`
		TrustedProcessEgress bool   `json:"trusted_process_egress"`
		TrustedVendorRuntime bool   `json:"trusted_vendor_runtime,omitempty"`
	}
	for _, field := range []string{"", `,"transport":""`, `,"transport":"exec"`, `,"transport":"app-server"`} {
		body := strings.Replace(codexConfig, `"adapter":"codex"`, `"adapter":"codex"`+field, 1)
		path, _ := writeConfig(t, body)
		cs, err := Load(path)
		if err != nil {
			t.Fatal(err)
		}
		if field == "" && cs["codex"].Transport != "" {
			t.Fatalf("omitted transport changed zero-value declaration: %+v", cs["codex"])
		}
		var legacy struct {
			Version     int                `json:"version"`
			Consultants []legacyConsultant `json:"consultants"`
		}
		dec := json.NewDecoder(strings.NewReader(body))
		dec.DisallowUnknownFields()
		err = dec.Decode(&legacy)
		if field == "" && err != nil || field != "" && (err == nil || !strings.Contains(err.Error(), `unknown field "transport"`)) {
			t.Fatalf("old schema with %q = %v", field, err)
		}
		c := cs["codex"]
		c.Transport = "" // Removal, not transport:exec, produces the old shape.
		raw, err := json.Marshal(c)
		if err != nil || bytes.Contains(raw, []byte(`"transport"`)) {
			t.Fatalf("rollback declaration = %s, %v", raw, err)
		}
		dec = json.NewDecoder(bytes.NewReader(raw))
		dec.DisallowUnknownFields()
		var old legacyConsultant
		if err := dec.Decode(&old); err != nil {
			t.Fatalf("removed transport still fails old schema: %v", err)
		}
	}
}

func invalidDisabledMCPDeclarations() []struct {
	name, adapter, transport string
	servers                  []string
} {
	tooMany := make([]string, 33)
	for i := range tooMany {
		tooMany[i] = strconv.Itoa(i)
	}
	return []struct {
		name, adapter, transport string
		servers                  []string
	}{
		{"empty-name", "codex", "app-server", []string{""}},
		{"dot", "codex", "app-server", []string{"private.server"}},
		{"double-quote", "codex", "app-server", []string{`private"server`}},
		{"single-quote", "codex", "app-server", []string{"private'server"}},
		{"space", "codex", "app-server", []string{"private server"}},
		{"slash", "codex", "app-server", []string{"private/server"}},
		{"backslash", "codex", "app-server", []string{`private\server`}},
		{"newline", "codex", "app-server", []string{"private\nserver"}},
		{"nul", "codex", "app-server", []string{"private\x00server"}},
		{"unicode", "codex", "app-server", []string{"privaté"}},
		{"long-name", "codex", "app-server", []string{strings.Repeat("s", 65)}},
		{"duplicate", "codex", "app-server", []string{"private", "private"}},
		{"too-many", "codex", "app-server", tooMany},
		{"codex-default", "codex", "", []string{"private"}},
		{"codex-exec", "codex", "exec", []string{"private"}},
		{"claude-default", "claude", "", []string{"private"}},
		{"claude-exec", "claude", "exec", []string{"private"}},
	}
}

func TestLoadDisabledMCPServers(t *testing.T) {
	for _, tc := range invalidDisabledMCPDeclarations() {
		t.Run(tc.name, func(t *testing.T) {
			path, command := writeConfig(t, codexConfig)
			c := Consultant{Name: "configured", Adapter: tc.adapter, Transport: tc.transport, Command: command,
				Model: "gpt-6-astra", TrustedProcessEgress: true, TrustedVendorRuntime: true, DisabledMCPServers: tc.servers}
			if c.Adapter == "claude" {
				c.Model = "opus"
			}
			raw, err := json.Marshal(Config{Version: 1, Consultants: []Consultant{c}})
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(path, raw, 0600); err != nil {
				t.Fatal(err)
			}
			_, err = Load(path)
			want := "consult: consultant 0: disabled_mcp_servers requires Codex app-server and at most 32 unique names matching ^[A-Za-z0-9_-]{1,64}$"
			if err == nil || err.Error() != want {
				t.Fatalf("Load(%s) = %v, want fixed disabled_mcp_servers validation error", tc.name, err)
			}
		})
	}
	maximum := make([]string, 32)
	for i := range maximum {
		suffix := strconv.Itoa(i)
		maximum[i] = strings.Repeat("a", 64-len(suffix)) + suffix
	}
	for name, servers := range map[string][]string{
		"omitted": nil, "empty": {}, "bare-keys": {"A", "0", "_", "-", "Mixed_case-123"}, "maximum": maximum,
	} {
		t.Run(name, func(t *testing.T) {
			names, err := json.Marshal(servers)
			if err != nil {
				t.Fatal(err)
			}
			body := strings.Replace(codexConfig, `"adapter":"codex"`, `"adapter":"codex","transport":"app-server","disabled_mcp_servers":`+string(names), 1)
			if servers == nil {
				body = strings.Replace(body, `,"disabled_mcp_servers":null`, "", 1)
			}
			path, _ := writeConfig(t, body)
			cs, err := Load(path)
			if err != nil || !reflect.DeepEqual(cs["codex"].DisabledMCPServers, servers) {
				t.Fatalf("Load(%s) = %+v, %v; want declared server names", name, cs, err)
			}
		})
	}
}

// TestConsultConfigErrorSites pins every refusal Load returns (#917): the
// declaration it names (-1 for the file), the value-free rule a host may
// print, and Error() byte for byte as it read before ConfigError existed.
func TestConsultConfigErrorSites(t *testing.T) {
	sub := func(body, old, new string) string { return strings.Replace(body, old, new, 1) }
	second := `,{"name":"other","adapter":"claude","command":"@CMD@","model":"opus","trusted_process_egress":true}]}`
	missing := filepath.Join(realTempDir(t), "missing-claude")
	for _, tc := range []struct {
		name, body, rule, err string
		consultant            int
		wraps                 bool // the refusal wrapped one cause with %w
	}{
		{"unknown field", sub(goodConfig, `"model":"opus"`, `"model":"opus","args":["--evil"]`),
			"config is not valid JSON, or has a field this version does not know", `consult: parse config: json: unknown field "args"`, -1, true},
		{"not JSON", sub(goodConfig, `"version":1`, `"version":1,,`),
			"config is not valid JSON, or has a field this version does not know", "consult: parse config: invalid character ',' looking for beginning of object key string", -1, true},
		{"trailing content", goodConfig + ` {}`, "trailing content after JSON object", "consult: parse config: trailing content after JSON object", -1, false},
		{"version", sub(goodConfig, `"version":1`, `"version":2`), "unsupported config version (want 1)", "consult: unsupported config version 2", -1, false},
		{"duplicate name", sub(goodConfig, `]}`, `,{"name":"claude","adapter":"claude","command":"@CMD@","model":"opus","trusted_process_egress":true}]}`),
			"duplicate consultant name", `consult: duplicate consultant name "claude"`, 1, false},
		{"bad name", sub(goodConfig, `"name":"claude"`, `"name":"Claude Max"`),
			"name must match ^[a-z0-9][a-z0-9-]{0,31}$", "consult: consultant 0: name must match ^[a-z0-9][a-z0-9-]{0,31}$", 0, false},
		{"adapter", sub(goodConfig, `"adapter":"claude"`, `"adapter":"future"`),
			"unsupported adapter (want claude or codex)", `consult: consultant 0: unsupported adapter "future"`, 0, false},
		{"transport", sub(goodConfig, `"adapter":"claude"`, `"adapter":"claude","transport":"app-server"`),
			"unsupported transport for this adapter", `consult: consultant 0: unsupported transport "app-server" for adapter claude`, 0, false},
		{"disabled mcp servers", sub(goodConfig, `"model":"opus"`, `"model":"opus","disabled_mcp_servers":["a"]`),
			"disabled_mcp_servers requires Codex app-server and at most 32 unique names matching ^[A-Za-z0-9_-]{1,64}$",
			"consult: consultant 0: disabled_mcp_servers requires Codex app-server and at most 32 unique names matching ^[A-Za-z0-9_-]{1,64}$", 0, false},
		{"relative command", sub(goodConfig, `"command":"@CMD@"`, `"command":"claude"`),
			"command must be an absolute path", "consult: consultant 0: command must be an absolute path", 0, false},
		{"sha256", sub(goodConfig, `"sha256":""`, `"sha256":"ABC"`),
			"sha256 must be 64 lowercase hex characters", "consult: consultant 0: sha256 must be 64 lowercase hex characters", 0, false},
		{"model", sub(goodConfig, `"model":"opus"`, `"model":"sonnet"`),
			"unsupported model for this adapter", `consult: consultant 0: unsupported model "sonnet" for adapter claude`, 0, false},
		{"timeout", sub(goodConfig, `"timeout_seconds":120`, `"timeout_seconds":301`),
			"timeout_seconds must be 0..300", "consult: consultant 0: timeout_seconds must be 0..300", 0, false},
		{"output", sub(goodConfig, `"max_output_bytes":1048576`, `"max_output_bytes":-1`),
			"max_output_bytes must be 0..1048576", "consult: consultant 0: max_output_bytes must be 0..1048576", 0, false},
		{"egress", sub(goodConfig, `"trusted_process_egress":true`, `"trusted_process_egress":false`),
			"trusted_process_egress must be true: consultant traffic is not filtered by go-llm",
			"consult: consultant 0: trusted_process_egress must be true: consultant traffic is not filtered by go-llm", 0, false},
		{"vendor runtime", sub(codexConfig, `"trusted_vendor_runtime":true`, `"trusted_vendor_runtime":false`),
			"trusted_vendor_runtime must be true: Codex native configuration and host access are trusted",
			"consult: consultant 0: trusted_vendor_runtime must be true: Codex native configuration and host access are trusted", 0, false},
		{"command missing", strings.Replace(goodConfig, "@CMD@", missing, 1),
			"command could not be checked", "consult: consultant 0: command: lstat " + missing + ": no such file or directory", 0, true},
		{"command directory", strings.Replace(goodConfig, "@CMD@", realTempDir(t), 1),
			"command must be a regular file", "consult: consultant 0: command must be a regular file", 0, false},
		{"command through a symlinked folder", strings.Replace(goodConfig, "@CMD@", symlinkedParentCmd(t), 1),
			"command path must not traverse symlinks", "consult: consultant 0: command path must not traverse symlinks", 0, false},
		{"second entry", sub(goodConfig, `]}`, sub(second, `"model":"opus"`, `"model":"sonnet"`)),
			"unsupported model for this adapter", `consult: consultant 1: unsupported model "sonnet" for adapter claude`, 1, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path, _ := writeConfig(t, tc.body)
			_, err := Load(path)
			assertConfigError(t, err, tc.consultant, tc.rule, tc.err)
			assertConfigShape(t, err, tc.wraps)
		})
	}
	t.Run("command missing keeps its chain", func(t *testing.T) {
		path, _ := writeConfig(t, strings.Replace(goodConfig, "@CMD@", missing, 1))
		_, err := Load(path)
		pe := (*fs.PathError)(nil)
		if !errors.Is(err, os.ErrNotExist) || !errors.As(err, &pe) || errors.Unwrap(configNode(err)) != pe {
			t.Errorf("err = %v, want its ConfigError to unwrap to the lstat *fs.PathError", err)
		}
	})
	t.Run("decoder error keeps its chain", func(t *testing.T) {
		path, _ := writeConfig(t, sub(goodConfig, `"version":1`, `"version":1,,`))
		_, err := Load(path)
		se := (*json.SyntaxError)(nil)
		if !errors.As(err, &se) || errors.Unwrap(configNode(err)) != se {
			t.Errorf("err = %v, want its ConfigError to unwrap to the decoder's *json.SyntaxError", err)
		}
	})
	t.Run("relative path", func(t *testing.T) {
		_, err := Load("consultants.json")
		assertConfigError(t, err, -1, "config path must be absolute", "consult: config path must be absolute")
		assertConfigShape(t, err, false)
	})
	t.Run("symlinked file", func(t *testing.T) {
		real, _ := writeConfig(t, goodConfig)
		link := filepath.Join(realTempDir(t), "linked.json")
		if err := os.Symlink(real, link); err != nil {
			t.Fatal(err)
		}
		_, err := Load(link)
		assertConfigError(t, err, -1, "config path must not be a symlink", "consult: read config: config path must not be a symlink")
	})
	t.Run("folder", func(t *testing.T) {
		_, err := Load(realTempDir(t))
		assertConfigError(t, err, -1, "config path must be a regular file", "consult: read config: config path must be a regular file")
	})
	t.Run("too large", func(t *testing.T) {
		big := filepath.Join(realTempDir(t), "big.json")
		if err := os.WriteFile(big, append([]byte(goodConfig), make([]byte, maxConfigBytes)...), 0o600); err != nil {
			t.Fatal(err)
		}
		_, err := Load(big)
		assertConfigError(t, err, -1, "config is too large", "consult: read config: config is too large: over 65536 bytes")
	})
	t.Run("swapped while opening", func(t *testing.T) {
		path, _ := writeConfig(t, goodConfig)
		other, _ := writeConfig(t, goodConfig)
		restore := afterConfigLstat
		t.Cleanup(func() { afterConfigLstat = restore })
		afterConfigLstat = func(string) {
			afterConfigLstat = nil
			if err := os.Rename(other, path); err != nil {
				t.Fatal(err)
			}
		}
		_, err := Load(path)
		assertConfigError(t, err, -1, "config file identity changed while opening", "consult: read config: config file identity changed while opening")
	})
	t.Run("command permissions", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("Unix mode and ownership checks only")
		}
		path, cmd := writeConfig(t, goodConfig)
		if err := os.Chmod(cmd, 0o770); err != nil {
			t.Fatal(err)
		}
		_, err := Load(path)
		assertConfigError(t, err, 0, "command must not be group- or world-writable", "consult: consultant 0: command must not be group- or world-writable")
		if err := os.Chmod(cmd, 0o700); err != nil {
			t.Fatal(err)
		}
		dir := filepath.Dir(cmd)
		if err := os.Chmod(dir, 0o777); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })
		_, err = Load(path)
		assertConfigError(t, err, 0, "each folder above command must not be writable by group or others without the sticky bit",
			"consult: consultant 0: path directories must not be group- or world-writable without the sticky bit")
		assertConfigShape(t, err, false)
	})
	t.Run("missing file is no rule", func(t *testing.T) {
		_, err := Load(filepath.Join(realTempDir(t), "missing.json"))
		if ce := (*ConfigError)(nil); err == nil || errors.As(err, &ce) || !errors.Is(err, os.ErrNotExist) {
			t.Errorf("err = %v, want an unreadable file with no rule", err)
		}
	})
	t.Run("command symlink leaf", func(t *testing.T) {
		dir := realTempDir(t)
		target := filepath.Join(dir, "real-claude")
		if err := os.WriteFile(target, []byte("#!/bin/sh\n"), 0o700); err != nil {
			t.Fatal(err)
		}
		link := filepath.Join(dir, "link-claude")
		if err := os.Symlink(target, link); err != nil {
			t.Fatal(err)
		}
		path, _ := writeConfig(t, strings.Replace(goodConfig, "@CMD@", link, 1))
		_, err := Load(path)
		assertConfigError(t, err, 0, "command must not be a symlink", "consult: consultant 0: command must not be a symlink")
		assertConfigShape(t, err, false)
	})
	t.Run("command EvalSymlinks failure", func(t *testing.T) {
		path, cmd := writeConfig(t, goodConfig)
		restore := afterCommandLstat
		t.Cleanup(func() { afterCommandLstat = restore })
		afterCommandLstat = func(p string) {
			afterCommandLstat = nil
			if err := os.Remove(p); err != nil {
				t.Fatal(err)
			}
		}
		_, err := Load(path)
		ce := (*ConfigError)(nil)
		pe := (*fs.PathError)(nil)
		if !errors.As(err, &ce) || ce.Consultant != 0 || ce.Rule != "command could not be checked" ||
			!errors.Is(err, os.ErrNotExist) || !errors.As(err, &pe) || !strings.Contains(err.Error(), cmd) {
			t.Errorf("err = %v, rule = %+v, want command could not be checked wrapping *fs.PathError", err, ce)
		}
		assertConfigShape(t, err, true)
	})
}

// configNode is the node in err's chain where errors.As(*ConfigError) stops.
func configNode(err error) error {
	for e := err; e != nil; e = errors.Unwrap(e) {
		switch e.(type) {
		case *ConfigError, *configWrapError:
			return e
		}
	}
	return nil
}

// assertConfigShape checks the ConfigError node's method set against the
// error it stands for (#917 I4): an Unwrap method only where that error
// wrapped one cause.
func assertConfigShape(t *testing.T, err error, wraps bool) {
	t.Helper()
	node := configNode(err)
	if node == nil {
		t.Fatalf("err = %v has no ConfigError node", err)
	}
	u, hasUnwrap := node.(interface{ Unwrap() error })
	if hasUnwrap != wraps {
		t.Errorf("ConfigError node %T has Unwrap = %v, want %v", node, hasUnwrap, wraps)
	}
	if hasUnwrap && u.Unwrap() == nil {
		t.Errorf("ConfigError node %T unwraps to nil", node)
	}
	if _, joined := node.(interface{ Unwrap() []error }); joined {
		t.Errorf("ConfigError node %T unwraps to a slice", node)
	}
}

// assertConfigError checks err's ConfigError and its unchanged Error().
func assertConfigError(t *testing.T, err error, consultant int, rule, text string) {
	t.Helper()
	ce := (*ConfigError)(nil)
	if !errors.As(err, &ce) {
		t.Fatalf("err = %v, want a *ConfigError", err)
	}
	if ce.Consultant != consultant || ce.Rule != rule {
		t.Errorf("ConfigError = {%d, %q}, want {%d, %q}", ce.Consultant, ce.Rule, consultant, rule)
	}
	if err.Error() != text {
		t.Errorf("Error() =\n%q\nwant\n%q", err.Error(), text)
	}
}
