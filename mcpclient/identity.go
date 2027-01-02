package mcpclient

import (
	"context"
	"crypto/subtle"
	"encoding/hex"
	"regexp"
	"strconv"

	agenttools "github.com/kstruzzieri/go-llm/agent/tools"
	"github.com/kstruzzieri/go-llm/signing"
)

// connectionIdentity is a server's frozen launch or destination identity
// (spec §5.6). Values can be secret: argv and endpoint are never rendered and
// no value is persisted; only keyed digests leave the process. Values must be
// valid UTF-8: digestConnection refuses anything else (signing.ErrInvalidUTF8).
type connectionIdentity struct {
	workspace, alias, kind string
	// stdio
	envBaseline           string
	env                   []string // source:NAME, sorted
	launcher, target, dir string
	argv                  []string
	sandbox               *agenttools.SandboxConfig // non-nil for v3 sandboxed stdio
	// http
	origin   string // canonical scheme://host[:port]
	endpoint string // canonical path plus optional query
}

const (
	connectionFormat      = 1
	connectionFormatV2    = 2
	connectionDomain      = "go-llm/mcp-connection/v1"
	connectionDomainV2    = "go-llm/mcp-connection/v2"
	connectionFieldDomain = "go-llm/mcp-connection-field/v1/"
	connectionKeyFile     = "connection-hmac.pem"
)

var (
	fingerprintRE = regexp.MustCompile(`^hmac-sha256:[0-9a-f]{64}$`)
	hexTagRE      = regexp.MustCompile(`^[0-9a-f]{64}$`)
)

// connectionFieldNames lists each v2 kind's digest-bearing fields in label order.
var connectionFieldNames = map[string][]string{
	"stdio": {"launcher", "target", "dir", "env", "env_baseline", "argv"},
	"http":  {"origin", "endpoint"},
}

// stdioV3FieldNames lists v3 sandboxed stdio fields in label order. The first
// six share connectionFieldDomain with v2 host stdio so host<->sandbox
// transitions report connection_changed (sandbox).
var stdioV3FieldNames = []string{"launcher", "target", "dir", "env", "env_baseline", "argv", "sandbox"}

type sandboxEnvIdentity struct {
	Name  string `json:"name"`
	Value string `json:"value"`
}

type sandboxIdentity struct {
	AllowNetwork       bool                 `json:"allow_network"`
	CPULimit           string               `json:"cpu_limit"`
	DeveloperDirectory string               `json:"developer_directory"`
	DropCaps           []string             `json:"drop_caps"`
	Env                []sandboxEnvIdentity `json:"env"`
	MemoryCapMB        int                  `json:"memory_cap_mb"`
	ReadOnlyRoots      []string             `json:"read_only_roots"`
	Runtime            string               `json:"runtime"`
	TempEnv            []string             `json:"temp_env"`
	WorkspaceWritable  bool                 `json:"workspace_writable"`
}

func buildSandboxIdentity(cfg agenttools.SandboxConfig) (sandboxIdentity, error) {
	norm, err := canonicalizeSandboxConfig(cfg)
	if err != nil {
		return sandboxIdentity{}, err
	}
	env := make([]sandboxEnvIdentity, len(norm.Env))
	for i, e := range norm.Env {
		env[i] = sandboxEnvIdentity{Name: e.Name, Value: e.Value}
	}
	return sandboxIdentity{
		AllowNetwork:       norm.AllowNetwork,
		CPULimit:           strconv.FormatFloat(norm.CPULimit, 'g', -1, 64),
		DeveloperDirectory: norm.DeveloperDirectory,
		DropCaps:           nonNilStrings(norm.DropCaps),
		Env:                env,
		MemoryCapMB:        norm.MemoryCapMB,
		ReadOnlyRoots:      nonNilStrings(norm.ReadOnlyRoots),
		Runtime:            string(norm.Runtime),
		TempEnv:            nonNilStrings(norm.TempEnv),
		WorkspaceWritable:  false,
	}, nil
}

func (c connectionIdentity) fieldValues() (map[string]any, error) {
	if c.kind == "http" {
		return map[string]any{"origin": c.origin, "endpoint": c.endpoint}, nil
	}
	vals := map[string]any{
		"launcher":     c.launcher,
		"target":       c.target,
		"dir":          c.dir,
		"env":          nonNilStrings(c.env),
		"env_baseline": c.envBaseline,
		"argv":         nonNilStrings(c.argv),
	}
	if c.sandbox != nil {
		sb, err := buildSandboxIdentity(*c.sandbox)
		if err != nil {
			return nil, err
		}
		vals["sandbox"] = sb
	}
	return vals, nil
}

// nonNilStrings makes nil and empty lists encode identically, as [].
func nonNilStrings(s []string) []string {
	if s == nil {
		return []string{}
	}
	return s
}

// connectionPin is the keyed fingerprint material for one identity: all a pin
// record stores about a connection.
type connectionPin struct {
	fingerprint string            // "hmac-sha256:" + 64 hex, over the whole identity
	keyID       string            // 64 hex
	kind        string            // "stdio" or "http"
	fields      map[string]string // field name -> 64 hex
}

// digestConnection fingerprints c, overall and per field, with the store's
// per-user key (spec §5.6). Unsandboxed stdio and HTTP emit v2 connection pins
// (unchanged domain and payload); sandboxed stdio emits v3 connection pins
// binding the canonical "sandbox" field while preserving the six shared stdio
// field-tag domains.
func (s *PinStore) digestConnection(ctx context.Context, c connectionIdentity) (*connectionPin, error) {
	values, err := c.fieldValues()
	if err != nil {
		return nil, err
	}
	format := connectionFormat
	domain := connectionDomain
	if c.kind == "stdio" && c.sandbox != nil {
		format = connectionFormatV2
		domain = connectionDomainV2
	}
	whole := map[string]any{"format": format, "workspace": c.workspace, "alias": c.alias, "kind": c.kind}
	for name, v := range values {
		whole[name] = v
	}
	sign := func(domain string, v any) (signing.Signature, error) {
		payload, err := signing.MarshalCanonical(v)
		if err != nil {
			return signing.Signature{}, err
		}
		return s.connKey.Sign(ctx, domain, payload)
	}
	sig, err := sign(domain, whole)
	if err != nil {
		return nil, err
	}
	pin := &connectionPin{fingerprint: "hmac-sha256:" + hex.EncodeToString(sig.Bytes), keyID: sig.KeyID, kind: c.kind, fields: make(map[string]string, len(values))}
	for name, v := range values {
		fieldSig, err := sign(connectionFieldDomain+name, v)
		if err != nil {
			return nil, err
		}
		pin.fields[name] = hex.EncodeToString(fieldSig.Bytes)
	}
	return pin, nil
}

// compareConnectionPins returns fixed labels for what differs; nil means the
// connections are identical. Tags compare in constant time.
func compareConnectionPins(pinned, candidate *connectionPin) []string {
	// A kind or key change makes every field tag differ, so those labels
	// alone describe it (spec §5.7: kind, then key).
	var labels []string
	if pinned.kind != candidate.kind {
		labels = append(labels, "kind")
	}
	if pinned.keyID != candidate.keyID {
		labels = append(labels, "key")
	}
	if len(labels) > 0 {
		return labels
	}
	if equalTag(pinned.fingerprint, candidate.fingerprint) {
		return nil
	}
	fieldNames := connectionFieldNames[candidate.kind]
	if candidate.kind == "stdio" {
		fieldNames = stdioV3FieldNames
	}
	for _, name := range fieldNames {
		if !equalTag(pinned.fields[name], candidate.fields[name]) {
			labels = append(labels, name)
		}
	}
	if len(labels) == 0 {
		// Unexplained by any field: corruption or a non-field change.
		return []string{"identity"}
	}
	return labels
}

func equalTag(a, b string) bool { return subtle.ConstantTimeCompare([]byte(a), []byte(b)) == 1 }
