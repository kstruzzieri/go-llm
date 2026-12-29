// Package consult runs one external subscription CLI for a single-shot
// advisory judgment (#382). It owns the bounded host runner, subscription CLI
// adapters and the unsigned receipt. It is not a provider, a Router member
// or a tool; consultant commands come only from local config.
package consult

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
)

// ErrDisabled reports that no consultants file exists at the default path;
// /consult is then unavailable rather than misconfigured.
var ErrDisabled = errors.New("consult: no consultants configured")

// ConfigError is a consultants file or command that Load or a launch
// refused, with the rule it broke in words that hold no value from the file,
// so a host can name the rule without echoing what was written.
//
// Consultant is the 0-based index of the declaration that broke it, the one
// Error() prints, or -1 when no declaration is named: a rule about the file
// itself, or a command check at launch (the runner rechecks each command
// with the same rules as Load, and names no declaration).
//
// Rule is golem-facing text such as "unsupported adapter (want claude or
// codex)" or "command must not be a symlink": a literal, never a value from
// the file or the file system.
//
// Error() is the text the refusal had before ConfigError existed. An error
// that wrapped one cause with %w (a JSON decoder error, a file-system error)
// still unwraps to that cause; one that wrapped nothing still does not, and
// errors.As finds the *ConfigError in both.
type ConfigError struct {
	Consultant int
	Rule       string
	err        error
}

func (e *ConfigError) Error() string { return e.err.Error() }

// configWrapError is a ConfigError over an error that wrapped one cause: it
// unwraps to that cause, as the error it stands for did, and errors.As finds
// its ConfigError. ConfigError itself has no Unwrap, so a refusal that wrapped
// nothing keeps no Unwrap method.
type configWrapError struct{ ce *ConfigError }

func (e *configWrapError) Error() string { return e.ce.Error() }

func (e *configWrapError) Unwrap() error { return errors.Unwrap(e.ce.err) }

func (e *configWrapError) As(target any) bool {
	if t, ok := target.(**ConfigError); ok {
		*t = e.ce
		return true
	}
	return false
}

// configError is err refused for rule, about the file until Load names the
// declaration: opaque or wrapping one cause, as err was.
func configError(rule string, err error) error {
	return newConfigError(-1, rule, err)
}

func newConfigError(consultant int, rule string, err error) error {
	ce := &ConfigError{Consultant: consultant, Rule: rule, err: err}
	if _, wraps := err.(interface{ Unwrap() error }); wraps {
		return &configWrapError{ce: ce}
	}
	return ce
}

// Consultant is one explicitly trusted local consultant declaration.
type Consultant struct {
	Name    string `json:"name"`
	Adapter string `json:"adapter"` // "claude" or "codex"
	// Transport is "exec" (also the empty default) or Codex-only "app-server".
	// Remove this field entirely when rolling back to an exec-only binary.
	Transport string `json:"transport,omitempty"`
	// DisabledMCPServers names native MCP servers to disable for Codex app-server.
	// At most 32 unique names, each 1–64 ASCII letters, digits, underscores or hyphens.
	DisabledMCPServers []string `json:"disabled_mcp_servers,omitempty"`
	// Command is the absolute path of a regular file (never a symlink) that
	// is executed as-is; the adapter owns argv.
	Command string `json:"command"`
	// SHA256 is an optional lowercase hex digest the runner re-verifies
	// immediately before exec.
	SHA256               string `json:"sha256,omitempty"`
	Model                string `json:"model"`
	TimeoutSeconds       int    `json:"timeout_seconds,omitempty"`  // 0 => 120, max 300
	MaxOutputBytes       int    `json:"max_output_bytes,omitempty"` // 0 => 1 MiB, max 1 MiB
	TrustedProcessEgress bool   `json:"trusted_process_egress"`     // must be true: vendor traffic bypasses #477
	// TrustedVendorRuntime acknowledges native configuration and host-resource
	// access. Required for Codex; false by default and unused for Claude.
	TrustedVendorRuntime bool `json:"trusted_vendor_runtime,omitempty"`
}

// Config is the on-disk shape of consultants.json.
type Config struct {
	Version     int          `json:"version"`
	Consultants []Consultant `json:"consultants"`
}

const (
	defaultTimeoutSeconds = 120
	maxTimeoutSeconds     = 300
	maxOutputBytes        = 1 << 20
	maxDisabledMCPServers = 32
	// maxConfigBytes bounds the consultants file itself. It names the
	// executable to run, so it is read under the same discipline as that
	// executable: bounded, regular, and the same file when opened as when
	// inspected.
	maxConfigBytes = 65536
)

var nameRE = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,31}$`)
var shaRE = regexp.MustCompile(`^[0-9a-f]{64}$`)
var mcpServerNameRE = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)

// DefaultPath is go-llm/consultants.json under os.UserConfigDir
// ($XDG_CONFIG_HOME on Linux, ~/Library/Application Support on macOS).
func DefaultPath() (string, error) {
	dir, err := os.UserConfigDir()
	if err != nil {
		return "", fmt.Errorf("consult: user config dir: %w", err)
	}
	return filepath.Join(dir, "go-llm", "consultants.json"), nil
}

// Load reads and validates the consultants file. An explicit path must be
// absolute and must load. An empty path uses DefaultPath, and /consult is
// disabled rather than misconfigured whenever that default is unusable: both
// a missing file and an unresolvable config directory (no HOME, as in a
// stripped test or service environment) yield an error satisfying
// errors.Is(err, ErrDisabled).
func Load(explicit string) (map[string]Consultant, error) {
	path := explicit
	if path == "" {
		var err error
		if path, err = DefaultPath(); err != nil {
			// No resolvable config directory is indistinguishable, for the
			// caller, from no consultants file: neither is a misconfiguration
			// and both simply mean /consult is unavailable.
			return nil, fmt.Errorf("%w: %v", ErrDisabled, err)
		}
	} else if !filepath.IsAbs(path) {
		return nil, configError("config path must be absolute", errors.New("consult: config path must be absolute"))
	}
	raw, err := readConfigFile(path)
	if err != nil {
		if explicit == "" && errors.Is(err, os.ErrNotExist) {
			return nil, ErrDisabled
		}
		return nil, fmt.Errorf("consult: read config: %w", err)
	}
	var cfg Config
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&cfg); err != nil {
		return nil, configError("config is not valid JSON, or has a field this version does not know", fmt.Errorf("consult: parse config: %w", err))
	}
	// Reject trailing content after the object: one file, one config.
	var trailing json.RawMessage
	if err := dec.Decode(&trailing); !errors.Is(err, io.EOF) {
		return nil, configError("trailing content after JSON object", errors.New("consult: parse config: trailing content after JSON object"))
	}
	if cfg.Version != 1 {
		return nil, configError("unsupported config version (want 1)", fmt.Errorf("consult: unsupported config version %d", cfg.Version))
	}
	out := make(map[string]Consultant, len(cfg.Consultants))
	for i := range cfg.Consultants {
		c := cfg.Consultants[i]
		if err := validate(&c); err != nil {
			// validateCommand is shared with every launch, so the index is
			// attached here, never inside it.
			if ce := (*ConfigError)(nil); errors.As(err, &ce) {
				ce.Consultant = i
			}
			return nil, fmt.Errorf("consult: consultant %d: %w", i, err)
		}
		if _, dup := out[c.Name]; dup {
			return nil, newConfigError(i, "duplicate consultant name", fmt.Errorf("consult: duplicate consultant name %q", c.Name))
		}
		out[c.Name] = c
	}
	return out, nil
}

// afterConfigLstat runs between readConfigFile's Lstat and its open. It is nil
// in production and exists only so a test can swap the path in that window; it
// is package-level state, so no test that sets it may t.Parallel.
var afterConfigLstat func(path string)

// readConfigFile reads the consultants file under the same discipline Load
// applies to the command it declares. The path must be a regular file and not
// a symlink, the opened descriptor must still be that same file, and the
// content is bounded, so neither a redirected path, a file swapped during the
// open, a FIFO nor an unbounded stream can steer or stall startup. The
// identity check is what closes the Lstat-to-open window: without it a
// validated file and an obeyed file can be two different inodes.
func readConfigFile(path string) ([]byte, error) {
	before, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	if afterConfigLstat != nil {
		afterConfigLstat(path)
	}
	if before.Mode()&os.ModeSymlink != 0 {
		return nil, configError("config path must not be a symlink", errors.New("config path must not be a symlink"))
	}
	if !before.Mode().IsRegular() {
		return nil, configError("config path must be a regular file", errors.New("config path must be a regular file"))
	}
	f, err := openConfigFile(path)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	after, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !after.Mode().IsRegular() {
		return nil, configError("config path must be a regular file", errors.New("config path must be a regular file"))
	}
	if !os.SameFile(before, after) {
		return nil, configError("config file identity changed while opening", errors.New("config file identity changed while opening"))
	}
	raw, err := io.ReadAll(io.LimitReader(f, maxConfigBytes+1))
	if err != nil {
		return nil, err
	}
	if len(raw) > maxConfigBytes {
		return nil, configError("config is too large", fmt.Errorf("config is too large: over %d bytes", maxConfigBytes))
	}
	return raw, nil
}

// validate checks one consultant declaration and applies the documented
// defaults for timeout_seconds and max_output_bytes in place. Each refusal is
// a ConfigError whose rule names no value from the declaration.
func validate(c *Consultant) error {
	switch {
	case !nameRE.MatchString(c.Name):
		return configError("name must match ^[a-z0-9][a-z0-9-]{0,31}$", errors.New("name must match ^[a-z0-9][a-z0-9-]{0,31}$"))
	case c.Adapter != claudeAdapter && c.Adapter != codexAdapter:
		return configError("unsupported adapter (want claude or codex)", fmt.Errorf("unsupported adapter %q", c.Adapter))
	case !supportedTransport(c.Adapter, c.Transport):
		return configError("unsupported transport for this adapter", fmt.Errorf("unsupported transport %q for adapter %s", c.Transport, c.Adapter))
	case !validDisabledMCPServers(c.Adapter, c.Transport, c.DisabledMCPServers):
		const rule = "disabled_mcp_servers requires Codex app-server and at most 32 unique names matching ^[A-Za-z0-9_-]{1,64}$"
		return configError(rule, errors.New(rule))
	case !filepath.IsAbs(c.Command):
		return configError("command must be an absolute path", errors.New("command must be an absolute path"))
	case c.SHA256 != "" && !shaRE.MatchString(c.SHA256):
		return configError("sha256 must be 64 lowercase hex characters", errors.New("sha256 must be 64 lowercase hex characters"))
	case !supportedModel(c.Adapter, c.Model):
		return configError("unsupported model for this adapter", fmt.Errorf("unsupported model %q for adapter %s", c.Model, c.Adapter))
	case c.TimeoutSeconds < 0 || c.TimeoutSeconds > maxTimeoutSeconds:
		err := fmt.Errorf("timeout_seconds must be 0..%d", maxTimeoutSeconds)
		return configError(err.Error(), err)
	case c.MaxOutputBytes < 0 || c.MaxOutputBytes > maxOutputBytes:
		err := fmt.Errorf("max_output_bytes must be 0..%d", maxOutputBytes)
		return configError(err.Error(), err)
	case !c.TrustedProcessEgress:
		const rule = "trusted_process_egress must be true: consultant traffic is not filtered by go-llm"
		return configError(rule, errors.New(rule))
	}
	if c.Adapter == codexAdapter && !c.TrustedVendorRuntime {
		const rule = "trusted_vendor_runtime must be true: Codex native configuration and host access are trusted"
		return configError(rule, errors.New(rule))
	}
	if _, err := validateCommand(c.Command); err != nil {
		return err
	}
	if c.TimeoutSeconds == 0 {
		c.TimeoutSeconds = defaultTimeoutSeconds
	}
	if c.MaxOutputBytes == 0 {
		c.MaxOutputBytes = maxOutputBytes
	}
	return nil
}

// afterCommandLstat runs between validateCommand's Lstat and its EvalSymlinks.
// Nil in production; exists only so tests can exercise EvalSymlinks failure
// after Lstat succeeds. Package-level state, so tests setting it must not t.Parallel.
var afterCommandLstat func(path string)

// validateCommand is shared by config loading and every executable launch.
// Its refusals are ConfigErrors about the file; Load names the declaration.
func validateCommand(path string) (os.FileInfo, error) {
	if !filepath.IsAbs(path) {
		return nil, configError("command must be an absolute path", errors.New("command must be an absolute path"))
	}
	info, err := os.Lstat(path)
	if err != nil {
		return nil, configError("command could not be checked", fmt.Errorf("command: %w", err))
	}
	if afterCommandLstat != nil {
		afterCommandLstat(path)
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return nil, configError("command must not be a symlink", errors.New("command must not be a symlink"))
	}
	if !info.Mode().IsRegular() {
		return nil, configError("command must be a regular file", errors.New("command must be a regular file"))
	}
	// Lstat only inspects the leaf: reject a command reached through a
	// symlinked parent directory too, so the path cannot be redirected.
	resolved, err := filepath.EvalSymlinks(path)
	if err != nil {
		return nil, configError("command could not be checked", fmt.Errorf("command: %w", err))
	}
	if resolved != path {
		return nil, configError("command path must not traverse symlinks", errors.New("command path must not traverse symlinks"))
	}
	if err := validateCommandPermissions(path, info); err != nil {
		return nil, err
	}
	return info, nil
}

func supportedTransport(adapter, transport string) bool {
	return (adapter == claudeAdapter || adapter == codexAdapter) &&
		(transport == "" || transport == "exec" || adapter == codexAdapter && transport == "app-server")
}

func validDisabledMCPServers(adapter, transport string, names []string) bool {
	if len(names) == 0 {
		return true
	}
	if len(names) > maxDisabledMCPServers || adapter != codexAdapter || transport != "app-server" {
		return false
	}
	seen := make(map[string]bool, len(names))
	for _, name := range names {
		if !mcpServerNameRE.MatchString(name) || seen[name] {
			return false
		}
		seen[name] = true
	}
	return true
}

// supportedModel keeps configuration and direct Run calls on the same catalog.
func supportedModel(adapter, model string) bool {
	switch adapter {
	case claudeAdapter:
		return claudeModels[model]
	case codexAdapter:
		return codexModels[model]
	default:
		return false
	}
}
