package config

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"sync"
)

// OriginSource identifies where a Document's bytes came from.
type OriginSource string

const (
	// OriginEnvOverride means the path came from $GO_LLM_CONFIG.
	OriginEnvOverride OriginSource = "env-override"
	// OriginWorkingDir means ./models.json in the working directory won.
	OriginWorkingDir OriginSource = "working-dir"
	// OriginUserConfig means UserConfigDir/go-llm/models.json won.
	OriginUserConfig OriginSource = "user-config"
	// OriginLegacy means the legacy ~/.config/go-llm/models.json path won.
	OriginLegacy OriginSource = "legacy"
	// OriginExplicit means the caller supplied the path directly.
	OriginExplicit OriginSource = "explicit-path"
	// OriginProfile means the bytes came from a named profile store entry.
	OriginProfile OriginSource = "profile"
	// OriginProgrammatic means the config was built in memory, not loaded.
	OriginProgrammatic OriginSource = "programmatic"
)

// Origin describes a Document's provenance. Path is host-side detail and must
// never cross a projection boundary (panels see Source only).
type Origin struct {
	Source OriginSource
	Path   string
}

// Document owns a configuration's bytes, provenance, and revision. authored
// is the config exactly as written (pre-expansion, pre-defaults, NOT
// validated); effective is what Load produces today. All state is guarded by
// mu — Documents are safe for concurrent use.
type Document struct {
	mu             sync.Mutex
	rawBytes       []byte
	revision       string
	origin         Origin
	originIdentity string
	authored       *Config
	effective      *Config
	providerDrops  map[string]struct{} // provider names removed since the rawBytes baseline
	// modelDrops and modelRawSeeds are the model-side raw bookkeeping
	// (#462 spec §1): role names removed since the rawBytes baseline
	// (generalized providerDrops tombstone — a re-added name must not
	// resurrect stale unknown members), and fork-captured raw entry
	// seeds keyed by NEW role name (unknown members travel with a fork).
	// Both are applied by canonicalBytes and cleared on save commit.
	modelDrops    map[string]struct{}
	modelRawSeeds map[string]json.RawMessage
	env           func(string) (string, bool)
	readOnly      *Diagnostic
}

// DocumentOptions configures document construction (spec §7).
type DocumentOptions struct {
	// LookupEnv resolves ${ENV} presence checks and expansion for this
	// document. nil = ambient os.LookupEnv, consulted on parse and every
	// mutation (compatibility). Hosts needing deterministic
	// document-lifetime behavior pass a stable snapshot-backed function.
	// A ("", true) result is treated as unset by api_key expansion (same
	// as ("", false)). The lookup runs under the document's internal
	// mutex during mutations — keep it fast; a blocking lookup stalls all
	// Document readers. The lookup must not call back into the same
	// Document (its mutex is held during mutations and is not reentrant).
	LookupEnv func(string) (string, bool)
}

// ParseDocument is the low-level parse seam: caller-owned bytes in (copied,
// never aliased), Document out. Performs no filesystem I/O. Input bytes must
// be valid UTF-8 (RFC 8259 §8.1); invalid UTF-8 is refused before decoding
// with CodeParseError, its cause an *InvalidUTF8Error naming the first
// invalid byte offset without echoing content. The bytes go through the same
// finalize pipeline as Load — validation is NOT deferred.
func ParseDocument(data []byte, origin Origin, opts DocumentOptions) (*Document, error) {
	owned := append([]byte(nil), data...)
	return newDocumentEnv(owned, origin, opts.LookupEnv)
}

// LoadDocument reads a models.json from an explicit path into a Document.
// The effective view goes through the same finalize pipeline as Load; the
// authored view keeps the file's content exactly as written (api_key
// literals unexpanded, defaults unmaterialized).
func LoadDocument(path string) (*Document, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, diagWrap(CodeIO, SubjectNone, "", fmt.Errorf("config: read %q: %w", path, err))
	}
	return newDocument(data, Origin{Source: OriginExplicit, Path: path})
}

// DefaultDocument resolves the same discovery order as Default and loads the
// winning path as a Document, retaining WHICH rule won as the origin.
//
// As with Default, an OriginWorkingDir document refuses ${NAME} api_key
// references with CodeKeyReferenceRefused (#776), at load and on every
// later mutation, since the rule is keyed on the stored origin. Saving the
// document to another path (SaveNew/SaveReplace, or a profile store's
// SaveAs) is the user's consent: the origin moves to that path and
// references are allowed from then on. Saving back to its own path keeps
// OriginWorkingDir and the refusal.
func DefaultDocument() (*Document, error) {
	path, src, err := discoverConfigPath()
	if err != nil {
		return nil, err
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, diagWrap(CodeIO, SubjectNone, "", fmt.Errorf("config: read %q: %w", path, err))
	}
	return newDocument(data, Origin{Source: src, Path: path})
}

// NewDocumentFromBytes builds a Document from raw models.json bytes with the
// caller's origin (profile stores, embedded catalogs, tests). The input
// slice is COPIED by ParseDocument — the document never aliases caller
// memory.
func NewDocumentFromBytes(data []byte, origin Origin) (*Document, error) {
	return ParseDocument(data, origin, DocumentOptions{})
}

// newDocument is the ambient-env construction path shared by LoadDocument
// and DefaultDocument; data must already be owned by the callee.
func newDocument(data []byte, origin Origin) (*Document, error) {
	return newDocumentEnv(data, origin, nil)
}

func newDocumentEnv(data []byte, origin Origin, env func(string) (string, bool)) (*Document, error) {
	if err := checkRawUTF8(origin.Path, data); err != nil {
		return nil, err
	}
	var authored Config
	if err := json.Unmarshal(data, &authored); err != nil {
		return nil, diagWrap(CodeParseError, SubjectNone, "", fmt.Errorf("config: parse %q: %w", origin.Path, err))
	}
	var effective Config
	if err := json.Unmarshal(data, &effective); err != nil {
		return nil, diagWrap(CodeParseError, SubjectNone, "", fmt.Errorf("config: parse %q: %w", origin.Path, err))
	}
	if err := effective.finalizeEnv(env, origin.Source); err != nil {
		return nil, err
	}
	diag, found, err := detectCollisions(data)
	if err != nil {
		return nil, diagWrap(CodeParseError, SubjectNone, "",
			fmt.Errorf("config: parse %q: %w", origin.Path, err))
	}
	var readOnly *Diagnostic
	if found {
		readOnly = &diag
	}
	sum := sha256.Sum256(data)
	return &Document{
		rawBytes:       data,
		revision:       hex.EncodeToString(sum[:]),
		origin:         origin,
		originIdentity: documentPathIdentity(origin.Path),
		authored:       &authored,
		effective:      &effective,
		env:            env,
		readOnly:       readOnly,
	}, nil
}

func documentPathIdentity(path string) string {
	if path == "" {
		return ""
	}
	abs, err := filepath.Abs(path)
	if err != nil {
		abs = path
	}
	return filepath.Clean(abs)
}

// Origin returns the document's provenance.
func (d *Document) Origin() Origin {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.origin
}

// Revision returns the sha256 hex digest of the document's loaded bytes.
func (d *Document) Revision() string {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.revision
}

// Config returns a deep clone of the effective (expanded, defaulted)
// configuration — callers can never mutate the document through it.
func (d *Document) Config() *Config {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.effective.clone()
}

// clone deep-copies field by field. A JSON round trip would rewrite bytes
// that are not UTF-8 to U+FFFD, and an api_key expanded from the
// environment, or a Config built in Go, can hold such bytes (Document
// setters refuse them up front). Struct
// assignment copies every value field, exported or not; each map, slice
// and pointer is copied here by hand (TestConfigCloneIsByteExactAndSharesNothing
// fails for one that is not). Expansion is NOT re-triggered: it lives in
// finalize.
func (c *Config) clone() *Config {
	out := &Config{
		Providers: maps.Clone(c.Providers), // ProviderConfig holds only values
		Defaults:  maps.Clone(c.Defaults),
		resolved:  maps.Clone(c.resolved),
	}
	if c.Models != nil {
		out.Models = make(map[string]ModelConfig, len(c.Models))
		for name, m := range c.Models {
			m.Capabilities = slices.Clone(m.Capabilities)
			m.Fallbacks = slices.Clone(m.Fallbacks)
			if m.Options != nil {
				o := *m.Options
				o.Temperature, o.TopP, o.TopK = clonePtr(o.Temperature), clonePtr(o.TopP), clonePtr(o.TopK)
				m.Options = &o
			}
			m.ThinkTags = clonePtr(m.ThinkTags)
			if m.Price != nil {
				p := *m.Price
				p.CachedInput, p.CacheWrite = clonePtr(p.CachedInput), clonePtr(p.CacheWrite)
				m.Price = &p
			}
			out.Models[name] = m
		}
	}
	if c.Golem != nil {
		g := *c.Golem
		g.Dispatch = clonePtr(g.Dispatch)
		g.Delegate = clonePtr(g.Delegate)
		g.MaxSteps = clonePtr(g.MaxSteps)
		g.WarnTokens = clonePtr(g.WarnTokens)
		g.WarnCostUSD = clonePtr(g.WarnCostUSD)
		out.Golem = &g
	}
	for name, rk := range out.resolved {
		rk.components = slices.Clone(rk.components)
		rk.names = slices.Clone(rk.names)
		out.resolved[name] = rk
	}
	return out
}

// clonePtr returns a pointer to a copy of *p, or nil for nil.
func clonePtr[T any](p *T) *T {
	if p == nil {
		return nil
	}
	v := *p
	return &v
}
