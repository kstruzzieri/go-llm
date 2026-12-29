package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/kstruzzieri/go-llm/internal/datadir"
	"github.com/kstruzzieri/go-llm/internal/pathguard"
	"github.com/kstruzzieri/go-llm/profiles"
	"github.com/kstruzzieri/go-llm/provider"
)

const (
	destTrustFileName      = "destination-trust.json"
	destTrustLockName      = "destination-trust.lock"
	destTrustStoreVersion  = 1
	maxDestTrustBytes      = 1 * 1024 * 1024 // 1 MiB ceiling
	maxDestTrustRecords    = 1024
	destTrustLeaseBudget   = 2 * time.Second
	destTrustRetryInterval = 10 * time.Millisecond
	destTrustListAttempts  = 3
)

var (
	errDestTrustUnsafe     = errors.New("golem: destination trust store is unsafe")
	errDestTrustCorrupt    = errors.New("golem: destination trust store is corrupt")
	errDestTrustContention = errors.New("golem: destination trust store is busy")
	errDestTrustDurability = errors.New("golem: destination trust store durability unconfirmed")
)

// destTrustStoreError carries bounded, path-free human facts for #917 while
// preserving sentinel matching via Unwrap.
type destTrustStoreError struct {
	sentinel error
	facts    []string
	cause    error
}

func (e *destTrustStoreError) Error() string {
	if e.cause != nil {
		return fmt.Sprintf("%s: %v", e.sentinel.Error(), e.cause)
	}
	return e.sentinel.Error()
}

func (e *destTrustStoreError) Unwrap() []error {
	if e.cause == nil {
		return []error{e.sentinel}
	}
	return []error{e.sentinel, e.cause}
}

func (e *destTrustStoreError) humanFacts() []string {
	return e.facts
}

func destTrustUnsafeErr(cause error) error {
	return &destTrustStoreError{
		sentinel: errDestTrustUnsafe,
		facts: []string{
			"the saved destination trust store is unsafe",
			"check that the golem data directory is 0700, outside the workspace, and contains no symlinks or foreign-owned files",
		},
		cause: cause,
	}
}

func destTrustCorruptErr(cause error) error {
	return &destTrustStoreError{
		sentinel: errDestTrustCorrupt,
		facts: []string{
			"the saved destination trust store is invalid or unreadable",
			`run "golem destinations clear" to reset it`,
		},
		cause: cause,
	}
}

func destTrustBusyErr(cause error) error {
	return &destTrustStoreError{
		sentinel: errDestTrustContention,
		facts: []string{
			"the saved destination trust store is busy in another process",
			"try again shortly",
		},
		cause: cause,
	}
}

func destTrustDurabilityErr(cause error) error {
	return &destTrustStoreError{
		sentinel: errDestTrustDurability,
		facts: []string{
			"the saved destination trust update could not be confirmed durable on disk",
		},
		cause: cause,
	}
}

// destinationTrustOrigin identifies the verified configuration source bound to
// a TOFU record. Working-directory configs, explicit -config paths, and
// GO_LLM_CONFIG overrides are never representable here.
type destinationTrustOrigin struct {
	Kind string // "profile", "user-config", or "legacy"
	ID   string // qualified Model Profile ID (curated/<slug> or user/<slug>) when Kind == "profile"
}

func (o destinationTrustOrigin) eligible() bool {
	switch o.Kind {
	case "profile":
		parsed, err := profiles.ParseID(o.ID)
		return err == nil && string(parsed) == o.ID
	case "user-config", "legacy":
		return o.ID == ""
	default:
		return false
	}
}

func (o destinationTrustOrigin) display() string {
	switch o.Kind {
	case "profile":
		return "profile " + displayField(o.ID)
	case "user-config":
		return "user-config"
	case "legacy":
		return "legacy user-config"
	default:
		return "unknown"
	}
}

// destinationTrustRecord is one persisted interactive TOFU grant in
// $XDG_DATA_HOME/golem/destination-trust.json. It never stores API key values
// or filesystem paths.
type destinationTrustRecord struct {
	ID             string   `json:"id"`
	SchemeVersion  string   `json:"scheme_version"`
	Provider       string   `json:"provider"`
	BaseURL        string   `json:"base_url"`
	APIFormat      string   `json:"api_format"`
	CredentialKind string   `json:"credential_kind"`
	APIKeyRefNames []string `json:"api_key_ref_names,omitempty"`
	OriginKind     string   `json:"origin_kind"`
	OriginID       string   `json:"origin_id,omitempty"`
	Purposes       []string `json:"purposes"`
	CreatedAt      string   `json:"created_at"`
	UpdatedAt      string   `json:"updated_at"`
}

type destinationTrustFile struct {
	Version int                      `json:"version"`
	Records []destinationTrustRecord `json:"records"`
}

func (r destinationTrustRecord) clone() destinationTrustRecord {
	r.APIKeyRefNames = slices.Clone(r.APIKeyRefNames)
	r.Purposes = slices.Clone(r.Purposes)
	return r
}

// computeID derives the deterministic 16-hex-char identifier from every bound
// identity field (excluding Purposes and timestamps so remembering an added
// purpose updates the existing endpoint/origin/credential record in place).
func (r destinationTrustRecord) computeID() string {
	h := sha256.New()
	writeField := func(s string) {
		_, _ = h.Write([]byte(strconv.Itoa(len(s))))
		_, _ = h.Write([]byte{':'})
		_, _ = h.Write([]byte(s))
		_, _ = h.Write([]byte{0})
	}
	writeField(r.SchemeVersion)
	writeField(r.Provider)
	writeField(r.BaseURL)
	writeField(r.APIFormat)
	writeField(r.CredentialKind)
	writeField(strconv.Itoa(len(r.APIKeyRefNames)))
	for _, name := range r.APIKeyRefNames {
		writeField(name)
	}
	writeField(r.OriginKind)
	writeField(r.OriginID)
	sum := h.Sum(nil)
	return hex.EncodeToString(sum[:8])
}

func isValidDestTrustID(id string) bool {
	if len(id) != 16 {
		return false
	}
	for i := 0; i < len(id); i++ {
		c := id[i]
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

func isValidEnvRefName(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		letter := c == '_' || (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z')
		digit := c >= '0' && c <= '9'
		if i == 0 && !letter {
			return false
		}
		if i > 0 && !letter && !digit {
			return false
		}
	}
	return true
}

func isValidSchemeVersion(s string) bool {
	if s == "" || len(s) > 64 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c <= 0x20 || c >= 0x7f {
			return false
		}
	}
	return true
}

func isValidDataPurpose(p string) bool {
	if p == "" || !utf8.ValidString(p) {
		return false
	}
	for _, r := range p {
		if unicode.IsControl(r) || unicode.Is(unicode.Zl, r) || unicode.Is(unicode.Zp, r) {
			return false
		}
	}
	_, metadata := purposeLabel(p)
	return !metadata
}

// validateDestTrustRecord checks every persisted field invariant. When
// requireCurrentScheme is true (writes), SchemeVersion must match
// provider.DestinationSchemeVersion.
func validateDestTrustRecord(r destinationTrustRecord, requireCurrentScheme bool) error {
	if !isValidSchemeVersion(r.SchemeVersion) {
		return errors.New("invalid scheme_version")
	}
	if requireCurrentScheme && r.SchemeVersion != provider.DestinationSchemeVersion {
		return errors.New("unexpected scheme_version")
	}
	if r.SchemeVersion == provider.DestinationSchemeVersion {
		d, err := provider.NewDestination(r.Provider, r.BaseURL)
		if err != nil {
			return errors.New("invalid destination")
		}
		if d.Provider() != r.Provider || d.BaseURL() != r.BaseURL {
			return errors.New("non-canonical destination")
		}
		if d.IsLocal() {
			return errors.New("local destination cannot be persisted")
		}
	} else if r.Provider == "" || r.BaseURL == "" {
		// Another scheme's canonical form is not this build's to judge: the
		// record never matches, so it stays listed as stale and revocable
		// instead of making the whole store corrupt after a scheme change.
		return errors.New("invalid destination")
	}
	if r.APIFormat != "ollama" && r.APIFormat != "openai-compat" {
		return errors.New("invalid api_format")
	}
	switch r.CredentialKind {
	case "none", "credential_store":
		if len(r.APIKeyRefNames) != 0 {
			return errors.New("non-env_ref record must not have api_key_ref_names")
		}
	case "env_ref":
		if len(r.APIKeyRefNames) == 0 {
			return errors.New("env_ref record requires api_key_ref_names")
		}
		for _, name := range r.APIKeyRefNames {
			if !isValidEnvRefName(name) {
				return errors.New("invalid api_key_ref_names entry")
			}
		}
	default:
		return errors.New("invalid credential_kind")
	}
	origin := destinationTrustOrigin{Kind: r.OriginKind, ID: r.OriginID}
	if !origin.eligible() {
		return errors.New("ineligible origin")
	}
	if len(r.Purposes) == 0 {
		return errors.New("purposes must not be empty")
	}
	for i, p := range r.Purposes {
		if !isValidDataPurpose(p) {
			return errors.New("invalid data-bearing purpose")
		}
		if i > 0 && r.Purposes[i-1] >= p {
			return errors.New("purposes must be sorted and unique")
		}
	}
	if !isValidDestTrustID(r.ID) || r.ID != r.computeID() {
		return errors.New("invalid or mismatched record id")
	}
	if _, err := time.Parse(time.RFC3339, r.CreatedAt); err != nil {
		return errors.New("invalid created_at")
	}
	if _, err := time.Parse(time.RFC3339, r.UpdatedAt); err != nil {
		return errors.New("invalid updated_at")
	}
	return nil
}

// matches reports whether r satisfies an interactive candidate remote
// destination across every bound dimension, including subset coverage of all
// required data-bearing purposes.
func (r destinationTrustRecord) matches(
	d provider.Destination,
	id remoteGrantIdentity,
	origin destinationTrustOrigin,
	requiredPurposes []string,
) bool {
	if r.SchemeVersion != provider.DestinationSchemeVersion {
		return false
	}
	if d.IsZero() || d.IsLocal() || !origin.eligible() || len(requiredPurposes) == 0 {
		return false
	}
	if r.Provider != d.Provider() || r.BaseURL != d.BaseURL() {
		return false
	}
	if r.APIFormat != id.apiFormat || r.CredentialKind != id.keyKind {
		return false
	}
	if id.keyKind == "env_ref" {
		if strings.Join(r.APIKeyRefNames, "\x00") != id.envRefKey {
			return false
		}
	} else if (id.keyKind != "none" && id.keyKind != "credential_store") || len(r.APIKeyRefNames) != 0 {
		return false
	}
	if r.OriginKind != origin.Kind || r.OriginID != origin.ID {
		return false
	}
	for _, want := range requiredPurposes {
		if !slices.Contains(r.Purposes, want) {
			return false
		}
	}
	return true
}

func (r destinationTrustRecord) destination() (provider.Destination, bool) {
	d, err := provider.NewDestination(r.Provider, r.BaseURL)
	if err != nil {
		return provider.Destination{}, false
	}
	return d, true
}

func buildDestinationTrustRecord(
	d provider.Destination,
	id remoteGrantIdentity,
	origin destinationTrustOrigin,
	purposes []string,
	now time.Time,
) (destinationTrustRecord, error) {
	if d.IsZero() || d.IsLocal() {
		return destinationTrustRecord{}, errors.New("destination must be a canonical remote endpoint")
	}
	if !origin.eligible() {
		return destinationTrustRecord{}, errors.New("origin is not eligible for persistent destination trust")
	}
	var refNames []string
	switch id.keyKind {
	case "none", "credential_store":
	case "env_ref":
		if id.envRefKey == "" {
			return destinationTrustRecord{}, errors.New("env_ref credential missing variable names")
		}
		refNames = strings.Split(id.envRefKey, "\x00")
	default:
		return destinationTrustRecord{}, errors.New("credential source is not eligible for persistent destination trust")
	}
	cleanPurposes := normalizePurposes(purposes)
	ts := now.UTC().Format(time.RFC3339)
	rec := destinationTrustRecord{
		SchemeVersion:  provider.DestinationSchemeVersion,
		Provider:       d.Provider(),
		BaseURL:        d.BaseURL(),
		APIFormat:      id.apiFormat,
		CredentialKind: id.keyKind,
		APIKeyRefNames: refNames,
		OriginKind:     origin.Kind,
		OriginID:       origin.ID,
		Purposes:       cleanPurposes,
		CreatedAt:      ts,
		UpdatedAt:      ts,
	}
	rec.ID = rec.computeID()
	if err := validateDestTrustRecord(rec, true); err != nil {
		return destinationTrustRecord{}, err
	}
	return rec, nil
}

func normalizePurposes(purposes []string) []string {
	if len(purposes) == 0 {
		return nil
	}
	out := slices.Clone(purposes)
	sort.Strings(out)
	return slices.Compact(out)
}

func unionPurposes(a, b []string) []string {
	merged := make([]string, 0, len(a)+len(b))
	merged = append(merged, a...)
	merged = append(merged, b...)
	return normalizePurposes(merged)
}

func sortDestTrustRecords(records []destinationTrustRecord) {
	sort.Slice(records, func(i, j int) bool {
		a, b := records[i], records[j]
		if a.Provider != b.Provider {
			return a.Provider < b.Provider
		}
		if a.BaseURL != b.BaseURL {
			return a.BaseURL < b.BaseURL
		}
		if a.OriginKind != b.OriginKind {
			return a.OriginKind < b.OriginKind
		}
		if a.OriginID != b.OriginID {
			return a.OriginID < b.OriginID
		}
		return a.ID < b.ID
	})
}

// privateFileOps shares the rooted I/O, writer lease and durable replacement
// protocol between destination trust and decision checkpoints.
type privateFileOps struct {
	afterLstat    func(string)
	beforePublish func()
	write         func(*os.File, []byte) (int, error)
	syncFile      func(*os.File) error
	rename        func(*os.Root, string, string) error
	syncDir       func(*os.Root) error
	wait          func(context.Context) error
	leaseBudget   time.Duration
}

func defaultPrivateFileOps() privateFileOps {
	return privateFileOps{
		write:    (*os.File).Write,
		syncFile: (*os.File).Sync,
		rename:   (*os.Root).Rename,
		syncDir:  syncDestTrustDirectory,
		wait: func(ctx context.Context) error {
			timer := time.NewTimer(destTrustRetryInterval)
			defer timer.Stop()
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-timer.C:
				return nil
			}
		},
		leaseBudget: destTrustLeaseBudget,
	}
}

// destinationTrustStore manages $XDG_DATA_HOME/golem/destination-trust.json
// with mcpclient/pins_file.go-grade hardening: 0700 private directory, 0600
// regular file, symlink/ownership/workspace-containment refusal, rooted
// fd-identity verification, cross-process flock serialization, and atomic
// temp+fsync+rename+dir-sync publication.
type destinationTrustStore struct {
	base      string
	dir       string
	workspace string // optional canonical workspace root; when non-empty, dir must stay outside it
	clock     func() time.Time
	ops       privateFileOps
}

func newDestinationTrustStore(getenv func(string) string, workspace string) (*destinationTrustStore, error) {
	if getenv == nil {
		getenv = os.Getenv
	}
	base, err := datadir.Base(getenv)
	if err != nil {
		return nil, err
	}
	return newDestinationTrustStoreAt(base, workspace)
}

func newDestinationTrustStoreAt(base, workspace string) (*destinationTrustStore, error) {
	resolvedBase, err := resolveDestTrustBase(base)
	if err != nil {
		return nil, destTrustUnsafeErr(err)
	}
	dir := filepath.Join(resolvedBase, "golem")
	if workspace != "" {
		if err := pathguard.ValidateOutside(dir, workspace); err != nil {
			return nil, destTrustUnsafeErr(err)
		}
	}
	return &destinationTrustStore{
		base:      resolvedBase,
		dir:       dir,
		workspace: workspace,
		clock:     time.Now,
		ops:       defaultPrivateFileOps(),
	}, nil
}

// resolveDestTrustBase resolves existing base ancestors once (handling OS
// aliases such as /var -> /private/var on macOS). Dedicated golem directories
// never permit symlink traversal.
func resolveDestTrustBase(base string) (string, error) {
	if !filepath.IsAbs(base) {
		return "", errors.New("golem: destination trust data base must be absolute")
	}
	current := filepath.Clean(base)
	var suffix []string
	for {
		_, err := os.Lstat(current)
		if err == nil {
			break
		}
		if !errors.Is(err, os.ErrNotExist) {
			return "", err
		}
		suffix = append(suffix, filepath.Base(current))
		parent := filepath.Dir(current)
		if parent == current {
			return "", err
		}
		current = parent
	}
	current, err := filepath.EvalSymlinks(current)
	if err != nil {
		return "", err
	}
	for i := len(suffix) - 1; i >= 0; i-- {
		current = filepath.Join(current, suffix[i])
	}
	return current, nil
}

func (s *destinationTrustStore) openRoot(create bool) (*os.Root, bool, error) {
	if s.workspace != "" {
		if err := pathguard.ValidateOutside(s.dir, s.workspace); err != nil {
			return nil, false, destTrustUnsafeErr(err)
		}
	}
	return s.ops.openDataRoot(s.base, true, create)
}

func (ops privateFileOps) openDataRoot(base string, private, create bool) (*os.Root, bool, error) {
	volume := filepath.VolumeName(base) + string(filepath.Separator)
	root, err := os.OpenRoot(volume)
	if err != nil {
		return nil, false, err
	}
	baseParts := strings.Split(strings.TrimPrefix(base, volume), string(filepath.Separator))
	parts := append(baseParts, "golem")
	for i, part := range parts {
		if part == "" {
			continue
		}
		child, exists, e := ops.openDirectory(root, part, private && i >= len(baseParts), create)
		closeErr := root.Close()
		if e != nil || closeErr != nil {
			if child != nil {
				closeErr = errors.Join(closeErr, child.Close())
			}
			return nil, false, errors.Join(e, closeErr)
		}
		if !exists {
			return nil, false, nil
		}
		root = child
	}
	return root, true, nil
}

func (ops privateFileOps) openDirectory(parent *os.Root, name string, private, create bool) (*os.Root, bool, error) {
	before, err := parent.Lstat(name)
	created := false
	if errors.Is(err, os.ErrNotExist) {
		if !create {
			return nil, false, nil
		}
		created = true
		mode := os.FileMode(0o700)
		if err = parent.Mkdir(name, mode); err != nil && !errors.Is(err, os.ErrExist) {
			return nil, false, err
		}
		before, err = parent.Lstat(name)
	}
	if err != nil {
		return nil, false, err
	}
	if !before.IsDir() || (private && !destTrustOwnerModeOK(before)) {
		return nil, false, destTrustUnsafeErr(fmt.Errorf("unsafe directory %s", name))
	}
	if ops.afterLstat != nil {
		ops.afterLstat(filepath.Join(parent.Name(), name))
	}
	root, err := parent.OpenRoot(name)
	if err != nil {
		return nil, false, err
	}
	opened, err := root.Stat(".")
	if err != nil || !os.SameFile(before, opened) || !opened.IsDir() || (private && !destTrustOwnerModeOK(opened)) {
		return nil, false, errors.Join(destTrustUnsafeErr(fmt.Errorf("directory %s changed while opening", name)), err, root.Close())
	}
	if create && (private || created) {
		if err = ops.syncDir(parent); err != nil {
			return nil, false, errors.Join(destTrustDurabilityErr(err), root.Close())
		}
	}
	return root, true, nil
}

func (ops privateFileOps) openRegular(root *os.Root, name string, create bool) (*os.File, bool, error) {
	before, err := root.Lstat(name)
	exists := err == nil
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, false, err
	}
	if !exists && !create {
		return nil, false, nil
	}
	if exists && (!before.Mode().IsRegular() || !destTrustOwnerModeOK(before)) {
		return nil, true, destTrustUnsafeErr(fmt.Errorf("unsafe file %s", name))
	}
	if ops.afterLstat != nil {
		ops.afterLstat(name)
	}
	flags := os.O_RDONLY | destTrustNonblock
	if create {
		flags = os.O_RDWR | destTrustNonblock
		if !exists {
			flags |= os.O_CREATE | os.O_EXCL
		}
	}
	f, err := root.OpenFile(name, flags, 0o600)
	if create && !exists && errors.Is(err, os.ErrExist) {
		return ops.openRegular(root, name, create)
	}
	if err != nil {
		return nil, exists, err
	}
	after, err := f.Stat()
	if err != nil || !after.Mode().IsRegular() || !destTrustOwnerModeOK(after) || (exists && !os.SameFile(before, after)) {
		return nil, true, errors.Join(destTrustUnsafeErr(fmt.Errorf("file %s changed or is unsafe", name)), err, f.Close())
	}
	current, err := root.Lstat(name)
	if err != nil || !os.SameFile(after, current) {
		return nil, true, errors.Join(destTrustUnsafeErr(fmt.Errorf("file %s replaced", name)), err, f.Close())
	}
	if create && !exists {
		if err = chmodDestTrustFile(f); err != nil {
			return nil, true, errors.Join(err, f.Close())
		}
	}
	return f, true, nil
}

func (s *destinationTrustStore) readFile(root *os.Root) (raw []byte, exists bool, err error) {
	f, exists, err := s.ops.openRegular(root, destTrustFileName, false)
	if err != nil || !exists {
		return nil, exists, err
	}
	defer func() { err = errors.Join(err, f.Close()) }()
	info, err := f.Stat()
	if err != nil {
		return nil, true, err
	}
	if info.Size() > maxDestTrustBytes {
		return nil, true, destTrustCorruptErr(errors.New("destination trust store exceeds size limit"))
	}
	raw, err = io.ReadAll(io.LimitReader(f, maxDestTrustBytes+1))
	if err != nil {
		return nil, true, err
	}
	if len(raw) > maxDestTrustBytes {
		return nil, true, destTrustCorruptErr(errors.New("destination trust store exceeds size limit"))
	}
	return raw, true, nil
}

func parseDestTrustBytes(raw []byte) ([]destinationTrustRecord, error) {
	if !utf8.Valid(raw) {
		return nil, destTrustCorruptErr(errors.New("destination trust store is not valid UTF-8"))
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	var doc destinationTrustFile
	if err := dec.Decode(&doc); err != nil {
		return nil, destTrustCorruptErr(err)
	}
	if err := dec.Decode(&struct{}{}); err != io.EOF {
		return nil, destTrustCorruptErr(errors.New("destination trust store has trailing data"))
	}
	if doc.Version != destTrustStoreVersion {
		return nil, destTrustCorruptErr(fmt.Errorf("unsupported destination trust version %d", doc.Version))
	}
	if len(doc.Records) > maxDestTrustRecords {
		return nil, destTrustCorruptErr(errors.New("destination trust store exceeds record limit"))
	}
	seenIDs := make(map[string]struct{}, len(doc.Records))
	out := make([]destinationTrustRecord, 0, len(doc.Records))
	for _, r := range doc.Records {
		if err := validateDestTrustRecord(r, false); err != nil {
			return nil, destTrustCorruptErr(err)
		}
		if _, dup := seenIDs[r.ID]; dup {
			return nil, destTrustCorruptErr(errors.New("duplicate destination trust record id"))
		}
		seenIDs[r.ID] = struct{}{}
		out = append(out, r.clone())
	}
	sortDestTrustRecords(out)
	return out, nil
}

func (ops privateFileOps) acquireLease(ctx context.Context, root *os.Root, name string) (*destTrustLease, error) {
	budget := ops.leaseBudget
	if budget <= 0 {
		budget = destTrustLeaseBudget
	}
	deadline := time.Now().Add(budget)
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		f, _, err := ops.openRegular(root, name, true)
		if err != nil {
			return nil, err
		}
		lease, err := lockDestTrustFile(f)
		if err == nil {
			return lease, nil
		}
		closeErr := f.Close()
		if !errors.Is(err, errDestTrustContention) {
			return nil, errors.Join(err, closeErr)
		}
		if time.Now().After(deadline) {
			return nil, errors.Join(destTrustBusyErr(err), closeErr)
		}
		if werr := ops.wait(ctx); werr != nil {
			return nil, errors.Join(werr, closeErr)
		}
	}
}

func (s *destinationTrustStore) publish(ctx context.Context, root *os.Root, records []destinationTrustRecord) (err error) {
	sorted := make([]destinationTrustRecord, len(records))
	for i, r := range records {
		sorted[i] = r.clone()
	}
	sortDestTrustRecords(sorted)

	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	if err = enc.Encode(destinationTrustFile{
		Version: destTrustStoreVersion,
		Records: sorted,
	}); err != nil {
		return err
	}
	raw := buf.Bytes()
	if len(raw) > maxDestTrustBytes {
		return destTrustCorruptErr(errors.New("serialized destination trust exceeds size limit"))
	}

	return s.ops.replace(ctx, root, destTrustFileName, raw)
}

func (ops privateFileOps) replace(ctx context.Context, root *os.Root, name string, raw []byte) (err error) {
	temp := "." + name + ".tmp-" + rand.Text()
	f, err := root.OpenFile(temp, os.O_WRONLY|os.O_CREATE|os.O_EXCL|destTrustNonblock, 0o600)
	if err != nil {
		return err
	}
	createdInfo, err := f.Stat()
	if err != nil {
		return errors.Join(err, f.Close(), root.Remove(temp))
	}
	closed, published := false, false
	defer func() {
		if !closed {
			err = errors.Join(err, f.Close())
		}
		if published {
			// The rename consumed temp. A cleanup error here would report an
			// update that took effect as failed, and Revoke's caller would
			// keep live access to a destination that is already forgotten.
			return
		}
		if e := root.Remove(temp); e != nil && !errors.Is(e, os.ErrNotExist) {
			err = errors.Join(err, e)
		}
	}()
	if err = chmodDestTrustFile(f); err != nil {
		return err
	}
	n, err := ops.write(f, raw)
	if err != nil {
		return err
	}
	if n != len(raw) {
		return io.ErrShortWrite
	}
	if err = ops.syncFile(f); err != nil {
		return err
	}
	err = f.Close()
	closed = true
	if err != nil {
		return err
	}
	if ops.beforePublish != nil {
		ops.beforePublish()
	}
	if err = ctx.Err(); err != nil {
		return err
	}
	currentInfo, err := root.Lstat(temp)
	if err != nil || !os.SameFile(createdInfo, currentInfo) || !currentInfo.Mode().IsRegular() || !destTrustOwnerModeOK(currentInfo) {
		return errors.Join(destTrustUnsafeErr(errors.New("temporary file changed before publication")), err)
	}
	if err = ops.rename(root, temp, name); err != nil {
		return err
	}
	published = true
	if err = ops.syncDir(root); err != nil {
		return destTrustDurabilityErr(err)
	}
	return nil
}

// List reads all persisted destination trust records. When the directory or
// store file does not exist, List returns (nil, nil) without creating anything.
// Unsafe or corrupt stores fail closed with a typed error.
//
// List takes no lock, so another process can publish between openRegular's
// identity checks, which reads exactly like tampering. A rerun repeats every
// check on the new file; a store that is really unsafe fails each time.
func (s *destinationTrustStore) List(ctx context.Context) ([]destinationTrustRecord, error) {
	for attempt := 1; ; attempt++ {
		records, err := s.listOnce(ctx)
		if attempt == destTrustListAttempts || !errors.Is(err, errDestTrustUnsafe) {
			return records, err
		}
	}
}

func (s *destinationTrustStore) listOnce(ctx context.Context) (records []destinationTrustRecord, err error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	root, exists, err := s.openRoot(false)
	if err != nil || !exists {
		return nil, err
	}
	defer func() { err = errors.Join(err, root.Close()) }()
	raw, fileExists, err := s.readFile(root)
	if err != nil || !fileExists {
		return nil, err
	}
	return parseDestTrustBytes(raw)
}

// Remember atomically persists one or more validated TOFU records under an
// exclusive cross-process flock. Matching IDs union their data-bearing purposes
// and preserve CreatedAt while updating UpdatedAt.
func (s *destinationTrustStore) Remember(ctx context.Context, additions ...destinationTrustRecord) (err error) {
	if err := ctx.Err(); err != nil {
		return err
	}
	if len(additions) == 0 {
		return nil
	}
	for _, r := range additions {
		if err := validateDestTrustRecord(r, true); err != nil {
			return fmt.Errorf("golem: destination trust record invalid: %w", err)
		}
	}
	root, _, err := s.openRoot(true)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, root.Close()) }()
	lease, err := s.ops.acquireLease(ctx, root, destTrustLockName)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, lease.Close()) }()

	var current []destinationTrustRecord
	raw, exists, err := s.readFile(root)
	if err != nil {
		return err
	}
	if exists {
		current, err = parseDestTrustBytes(raw)
		if err != nil {
			return err
		}
	}

	byID := make(map[string]destinationTrustRecord, len(current)+len(additions))
	for _, r := range current {
		byID[r.ID] = r.clone()
	}
	nowTS := s.clock().UTC().Format(time.RFC3339)
	for _, add := range additions {
		if prev, ok := byID[add.ID]; ok {
			prev.Purposes = unionPurposes(prev.Purposes, add.Purposes)
			prev.UpdatedAt = nowTS
			byID[add.ID] = prev
		} else {
			rec := add.clone()
			if rec.CreatedAt == "" {
				rec.CreatedAt = nowTS
			}
			rec.UpdatedAt = nowTS
			byID[rec.ID] = rec
		}
	}
	if len(byID) > maxDestTrustRecords {
		return destTrustCorruptErr(errors.New("destination trust store exceeds record limit"))
	}
	next := make([]destinationTrustRecord, 0, len(byID))
	for _, r := range byID {
		next = append(next, r)
	}
	return s.publish(ctx, root, next)
}

// Revoke removes one persisted record by ID under an exclusive flock. Returns
// (record, true, nil) when removed, (zero, false, nil) when absent. Like Clear,
// it returns (record, true, errDestTrustDurability) when the record is gone but
// the directory sync failed, so callers still drop live authority.
func (s *destinationTrustStore) Revoke(ctx context.Context, id string) (removed destinationTrustRecord, found bool, err error) {
	if err := ctx.Err(); err != nil {
		return destinationTrustRecord{}, false, err
	}
	if !isValidDestTrustID(id) {
		return destinationTrustRecord{}, false, nil
	}
	root, exists, err := s.openRoot(false)
	if err != nil || !exists {
		return destinationTrustRecord{}, false, err
	}
	defer func() { err = errors.Join(err, root.Close()) }()
	if _, lerr := root.Lstat(destTrustFileName); errors.Is(lerr, os.ErrNotExist) {
		return destinationTrustRecord{}, false, nil
	}
	lease, err := s.ops.acquireLease(ctx, root, destTrustLockName)
	if err != nil {
		return destinationTrustRecord{}, false, err
	}
	defer func() { err = errors.Join(err, lease.Close()) }()

	raw, fileExists, err := s.readFile(root)
	if err != nil || !fileExists {
		return destinationTrustRecord{}, false, err
	}
	current, err := parseDestTrustBytes(raw)
	if err != nil {
		return destinationTrustRecord{}, false, err
	}
	next := make([]destinationTrustRecord, 0, len(current))
	for _, r := range current {
		if r.ID == id {
			removed = r.clone()
			found = true
			continue
		}
		next = append(next, r)
	}
	if !found {
		return destinationTrustRecord{}, false, nil
	}
	if err = s.publish(ctx, root, next); err != nil {
		if errors.Is(err, errDestTrustDurability) {
			return removed, true, err
		}
		return destinationTrustRecord{}, false, err
	}
	return removed, true, nil
}

// Clear removes all saved destination trust records under an exclusive flock.
// Unsafe directories or non-regular files fail closed. A corrupt regular file
// owned by the user is safely removed so operators can recover with clear.
func (s *destinationTrustStore) Clear(ctx context.Context) (count int, cleared bool, err error) {
	if err := ctx.Err(); err != nil {
		return 0, false, err
	}
	root, exists, err := s.openRoot(false)
	if err != nil || !exists {
		return 0, false, err
	}
	defer func() { err = errors.Join(err, root.Close()) }()
	if _, lerr := root.Lstat(destTrustFileName); errors.Is(lerr, os.ErrNotExist) {
		return 0, false, nil
	}
	lease, err := s.ops.acquireLease(ctx, root, destTrustLockName)
	if err != nil {
		return 0, false, err
	}
	defer func() { err = errors.Join(err, lease.Close()) }()

	f, fileExists, err := s.ops.openRegular(root, destTrustFileName, false)
	if err != nil || !fileExists {
		return 0, false, err
	}
	beforeInfo, statErr := f.Stat()
	raw, readErr := io.ReadAll(io.LimitReader(f, maxDestTrustBytes+1))
	closeErr := f.Close()
	if statErr != nil || closeErr != nil {
		return 0, false, errors.Join(statErr, closeErr)
	}
	if readErr == nil && len(raw) <= maxDestTrustBytes {
		if parsed, perr := parseDestTrustBytes(raw); perr == nil {
			count = len(parsed)
		}
	}
	currentInfo, err := root.Lstat(destTrustFileName)
	if err != nil || !os.SameFile(beforeInfo, currentInfo) || !currentInfo.Mode().IsRegular() || !destTrustOwnerModeOK(currentInfo) {
		return 0, false, errors.Join(destTrustUnsafeErr(errors.New("file changed before clear")), err)
	}
	if err = root.Remove(destTrustFileName); err != nil {
		return 0, false, err
	}
	if err = s.ops.syncDir(root); err != nil {
		return count, true, destTrustDurabilityErr(err)
	}
	return count, true, nil
}
