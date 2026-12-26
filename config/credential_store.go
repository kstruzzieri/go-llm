package config

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"

	"github.com/kstruzzieri/go-llm/provider"
)

// CredentialServiceV1 is the Firn v1 compatible OS credential store service
// identifier for provider API keys (#690). Keys stored under this service and
// the v1 endpoint-bound account scheme interoperate between Firn IDE and Golem
// with zero migration.
const CredentialServiceV1 = "io.github.kstruzzieri.go-llm.provider-api-key.v1"

// Sentinel errors returned by CredentialStore implementations and helpers.
// None of these errors ever carry secret bytes.
var (
	// ErrCredentialNotFound indicates no stored credential exists for the
	// requested (service, account) pair (or the stored value was empty).
	ErrCredentialNotFound = errors.New("config: credential not found in OS credential store")
	// ErrCredentialStoreUnavailable indicates the OS credential store is not
	// reachable on this platform or session (e.g., headless Linux without a
	// Secret Service daemon, or an unsupported OS).
	ErrCredentialStoreUnavailable = errors.New("config: OS credential store unavailable")
	// ErrCredentialAccessDenied indicates the OS credential store is locked or
	// access to the credential item was denied.
	ErrCredentialAccessDenied = errors.New("config: OS credential store access denied or locked")
)

// CredentialStore reads, writes, and deletes provider API keys in an OS
// credential store (macOS Keychain, Windows Credential Manager, Linux Secret
// Service) or an in-memory test fake.
//
// Implementations must return ErrCredentialNotFound when no item exists for
// (service, account), ErrCredentialStoreUnavailable when the store is
// unavailable, and ErrCredentialAccessDenied when the store is locked or
// access is denied. Errors must never contain secret bytes.
type CredentialStore interface {
	Get(service, account string) (string, error)
	Set(service, account, secret string) error
	Delete(service, account string) error
}

// CredentialLookupError records a non-not-found OS credential store failure
// encountered while resolving a single provider's API key. Err wraps a typed
// sentinel (such as ErrCredentialStoreUnavailable or ErrCredentialAccessDenied)
// and never contains secret bytes.
type CredentialLookupError struct {
	Provider string
	Err      error
}

// Error formats the provider name and secret-free store failure.
func (e CredentialLookupError) Error() string {
	return fmt.Sprintf("config: provider %q: %v", e.Provider, e.Err)
}

// Unwrap returns the underlying store failure.
func (e CredentialLookupError) Unwrap() error { return e.Err }

// CredentialAccount computes the Firn v1 endpoint-bound account identifier
// "<slug>-<digest>" (66 to 89 ASCII bytes from [a-z0-9-]) for providerName
// and baseURL.
//
// digest is the lowercase hex SHA-256 of:
//
//	exact UTF-8 providerName || 0x00 || provider.NewDestination(providerName, baseURL).BaseURL()
//
// Because the provider name is case-sensitive and the canonical endpoint is
// included in the digest, a key stored for one provider name or endpoint is
// never resolved for another.
func CredentialAccount(providerName, baseURL string) (string, error) {
	dest, err := provider.NewDestination(providerName, baseURL)
	if err != nil {
		return "", fmt.Errorf("config: credential account: %w", err)
	}
	canonical := dest.BaseURL()

	h := sha256.New()
	_, _ = h.Write([]byte(providerName))
	_, _ = h.Write([]byte{0x00})
	_, _ = h.Write([]byte(canonical))
	digest := hex.EncodeToString(h.Sum(nil))

	return credentialSlug(providerName) + "-" + digest, nil
}

// credentialSlug derives the readable Firn v1 byte-level slug for providerName:
//  1. Map A-Z to a-z and keep a-z and 0-9.
//  2. Replace each run of any other bytes with a single '-'.
//  3. Trim leading and trailing '-'.
//  4. Keep at most the first 24 bytes, then trim any trailing '-'.
//  5. If empty, return "provider".
func credentialSlug(providerName string) string {
	var b strings.Builder
	b.Grow(len(providerName))
	prevDash := false
	for i := 0; i < len(providerName); i++ {
		c := providerName[i]
		switch {
		case c >= 'A' && c <= 'Z':
			b.WriteByte(c + ('a' - 'A'))
			prevDash = false
		case (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9'):
			b.WriteByte(c)
			prevDash = false
		default:
			if !prevDash {
				b.WriteByte('-')
				prevDash = true
			}
		}
	}
	slug := strings.Trim(b.String(), "-")
	if len(slug) > 24 {
		slug = strings.TrimRight(slug[:24], "-")
	}
	if slug == "" {
		return "provider"
	}
	return slug
}

// StoreProviderCredential stores secret in store under the Firn v1
// endpoint-bound address (CredentialServiceV1, CredentialAccount(providerName, baseURL)).
// Empty secrets are refused with CodeInvalidArgument without touching store;
// errors never contain secret bytes.
func StoreProviderCredential(store CredentialStore, providerName, baseURL, secret string) error {
	if secret == "" {
		return diagWrap(CodeInvalidArgument, SubjectProvider, providerName,
			fmt.Errorf("config: store provider credential: secret must not be empty"))
	}
	if store == nil {
		return diagWrap(CodeCredentialStoreUnavailable, SubjectProvider, providerName,
			fmt.Errorf("config: store provider credential: %w", ErrCredentialStoreUnavailable))
	}
	account, err := CredentialAccount(providerName, baseURL)
	if err != nil {
		return wrapCredentialAccountErr(providerName, err)
	}
	if err := store.Set(CredentialServiceV1, account, secret); err != nil {
		return wrapCredentialStoreOpErr("store provider credential", providerName, err)
	}
	return nil
}

// LookupProviderCredential reads the stored secret for (providerName, baseURL)
// from store under the Firn v1 endpoint-bound address. An empty stored secret
// is treated as ErrCredentialNotFound. Errors never contain secret bytes.
func LookupProviderCredential(store CredentialStore, providerName, baseURL string) (string, error) {
	if store == nil {
		return "", diagWrap(CodeCredentialStoreUnavailable, SubjectProvider, providerName,
			fmt.Errorf("config: lookup provider credential: %w", ErrCredentialStoreUnavailable))
	}
	account, err := CredentialAccount(providerName, baseURL)
	if err != nil {
		return "", wrapCredentialAccountErr(providerName, err)
	}
	secret, err := store.Get(CredentialServiceV1, account)
	if err != nil {
		return "", wrapCredentialStoreOpErr("lookup provider credential", providerName, err)
	}
	if secret == "" {
		return "", diagWrap(CodeCredentialNotFound, SubjectProvider, providerName,
			fmt.Errorf("config: lookup provider credential: %w", ErrCredentialNotFound))
	}
	return secret, nil
}

// DeleteProviderCredential removes the stored secret for (providerName, baseURL)
// from store under the Firn v1 endpoint-bound address. Errors never contain
// secret bytes.
func DeleteProviderCredential(store CredentialStore, providerName, baseURL string) error {
	if store == nil {
		return diagWrap(CodeCredentialStoreUnavailable, SubjectProvider, providerName,
			fmt.Errorf("config: delete provider credential: %w", ErrCredentialStoreUnavailable))
	}
	account, err := CredentialAccount(providerName, baseURL)
	if err != nil {
		return wrapCredentialAccountErr(providerName, err)
	}
	if err := store.Delete(CredentialServiceV1, account); err != nil {
		return wrapCredentialStoreOpErr("delete provider credential", providerName, err)
	}
	return nil
}

func wrapCredentialAccountErr(providerName string, err error) error {
	var input *provider.DestinationInputError
	if errors.As(err, &input) && input.URLProvider == "" {
		return diagWrap(CodeProviderNameInvalid, SubjectProvider, providerName, err)
	}
	return diagWrap(CodeProviderEndpointInvalid, SubjectProvider, providerName, err)
}

func wrapCredentialStoreOpErr(op, providerName string, err error) error {
	code := CodeCredentialStoreUnavailable
	switch {
	case errors.Is(err, ErrCredentialNotFound):
		code = CodeCredentialNotFound
	case errors.Is(err, ErrCredentialAccessDenied):
		code = CodeCredentialAccessDenied
	case errors.Is(err, ErrCredentialStoreUnavailable):
		code = CodeCredentialStoreUnavailable
	default:
		if d, ok := DiagnosticOf(err); ok {
			code = d.Code
		}
	}
	return diagWrap(code, SubjectProvider, providerName, fmt.Errorf("config: %s: %w", op, err))
}

// MemoryCredentialStore is a concurrency-safe in-memory CredentialStore for
// unit and integration tests. It never contacts any OS keychain.
type MemoryCredentialStore struct {
	mu    sync.RWMutex
	items map[credItemKey]string
	gets  int
	// GetErr, SetErr, and DeleteErr optionally inject errors before consulting
	// the map (for testing unavailable or denied stores).
	GetErr    error
	SetErr    error
	DeleteErr error
}

type credItemKey struct {
	service string
	account string
}

// NewMemoryCredentialStore returns an empty in-memory CredentialStore.
func NewMemoryCredentialStore() *MemoryCredentialStore {
	return &MemoryCredentialStore{items: make(map[credItemKey]string)}
}

// Get returns the stored secret for (service, account) or ErrCredentialNotFound.
func (m *MemoryCredentialStore) Get(service, account string) (string, error) {
	m.mu.Lock()
	m.gets++
	injectErr := m.GetErr
	if injectErr != nil {
		m.mu.Unlock()
		return "", injectErr
	}
	val, ok := m.items[credItemKey{service: service, account: account}]
	m.mu.Unlock()
	if !ok {
		return "", ErrCredentialNotFound
	}
	return val, nil
}

// Set stores secret under (service, account).
func (m *MemoryCredentialStore) Set(service, account, secret string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.SetErr != nil {
		return m.SetErr
	}
	if m.items == nil {
		m.items = make(map[credItemKey]string)
	}
	m.items[credItemKey{service: service, account: account}] = secret
	return nil
}

// Delete removes (service, account) or returns ErrCredentialNotFound.
func (m *MemoryCredentialStore) Delete(service, account string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.DeleteErr != nil {
		return m.DeleteErr
	}
	k := credItemKey{service: service, account: account}
	if _, ok := m.items[k]; !ok {
		return ErrCredentialNotFound
	}
	delete(m.items, k)
	return nil
}

// GetCount reports how many times Get was called on this store.
func (m *MemoryCredentialStore) GetCount() int {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.gets
}

// ResolveCredentialStore resolves empty provider api_key values on c from
// store using the Firn v1 endpoint-bound scheme (CredentialServiceV1 and
// CredentialAccount). It enforces the three-step lookup rule:
//
//  1. When origin == OriginWorkingDir, store is never consulted.
//  2. When a provider's api_key is non-empty (exact check, no trimming), store
//     is never consulted for that provider.
//  3. When a provider's api_key is empty, store.Get is called for the
//     provider's exact name and canonical endpoint (after URL overrides).
//     Providers whose name or base URL fail provider.NewDestination are skipped
//     without calling store. An empty stored secret or ErrCredentialNotFound
//     leaves the provider keyless with no error.
//
// Found non-empty secrets populate ProviderConfig.APIKey and record
// store-backed provenance (APIKeyFromStore == true, APIKeyHasLiteral == false).
// The first hit copies both maps so resolving a shallow copy leaves the
// original Config unchanged. Store errors (unavailable, locked/denied) are
// returned per provider without aborting resolution of other providers and
// without leaking secret bytes.
//
// Callers must run this AFTER URL overrides have been applied to a copied
// effective Config so a key stored for the original URL is never sent to an
// overridden URL.
func (c *Config) ResolveCredentialStore(origin OriginSource, store CredentialStore) []CredentialLookupError {
	if c == nil || store == nil || origin == OriginWorkingDir || len(c.Providers) == 0 {
		return nil
	}
	var lookupErrs []CredentialLookupError
	var nextResolved map[string]resolvedKey
	for _, name := range slices.Sorted(maps.Keys(c.Providers)) {
		p := c.Providers[name]
		// Rule 2: non-empty authored api_key wins (exact check, no trimming).
		if p.APIKey != "" {
			continue
		}
		account, err := CredentialAccount(name, p.BaseURL)
		if err != nil {
			// Rule 3: uncanonicalizable endpoint or rejected name gets no lookup.
			continue
		}
		secret, err := store.Get(CredentialServiceV1, account)
		if err != nil {
			if errors.Is(err, ErrCredentialNotFound) {
				continue
			}
			lookupErrs = append(lookupErrs, CredentialLookupError{
				Provider: name,
				Err:      wrapCredentialStoreOpErr("resolve credential", name, err),
			})
			continue
		}
		if secret == "" {
			// Firn v1 contract: empty stored secret is treated as no key.
			continue
		}
		if nextResolved == nil {
			c.Providers = maps.Clone(c.Providers)
			nextResolved = maps.Clone(c.resolved)
			if nextResolved == nil {
				nextResolved = make(map[string]resolvedKey)
			}
		}
		p.APIKey = secret
		c.Providers[name] = p
		nextResolved[name] = resolvedKey{
			effective:  secret,
			hasLiteral: false,
			fromStore:  true,
		}
	}
	if nextResolved != nil {
		c.resolved = nextResolved
	}
	return lookupErrs
}
