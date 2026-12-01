package config

import "fmt"

// ProviderSpec is the api_key-free authored provider value used by Add and
// Update (spec §2). There is no field for the dedicated API key; key entry
// is single-pathed through SetProviderAPIKey. BaseURL stays backend-only in
// consumers because userinfo/query data may itself be sensitive.
type ProviderSpec struct {
	BaseURL       string
	Timeout       Duration // zero = provider default (5m) per existing semantics
	APIFormat     string   // "" = default ("ollama")
	SlotDiscovery bool
}

// AddProvider adds a new provider entry. The full finalize gate (including
// static slot policy) validates the candidate; failure leaves the document
// unchanged. A name or base_url that is not valid UTF-8 is refused without
// echoing it; saving would rewrite it.
func (d *Document) AddProvider(name string, p ProviderSpec) error {
	return d.mutate(func(a *Config) error {
		// Keep argument validation inside mutate so the central read-only
		// guard always wins on an ambiguous document. The UTF-8 check runs
		// first: the name rule's error quotes the name.
		if err := refuseNonUTF8(CodeProviderNameInvalid, "add provider", "name", name); err != nil {
			return err
		}
		if err := ValidateProviderName(name); err != nil {
			return diagWrap(CodeProviderNameInvalid, SubjectProvider, name,
				fmt.Errorf("config: %w", err))
		}
		if err := refuseNonUTF8(CodeInvalidArgument, "add provider", "base_url", p.BaseURL); err != nil {
			return err
		}
		// Refuse a negative timeout as an argument error before it reaches
		// the candidate; validate would also refuse it, naming the provider.
		if p.Timeout.Duration < 0 {
			return diagWrap(CodeInvalidArgument, SubjectNone, "",
				fmt.Errorf("config: provider timeout must not be negative"))
		}
		if _, exists := a.Providers[name]; exists {
			return diagWrap(CodeProviderExists, SubjectProvider, name,
				fmt.Errorf("config: add provider: %q already configured", name))
		}
		if a.Providers == nil {
			a.Providers = map[string]ProviderConfig{}
		}
		a.Providers[name] = ProviderConfig{
			BaseURL: p.BaseURL, Timeout: p.Timeout,
			APIFormat: p.APIFormat, SlotDiscovery: p.SlotDiscovery,
		}
		return nil
	})
}

// UpdateProvider replaces the four ProviderSpec fields wholesale (form
// semantics — no patch language). It preserves the fields ProviderSpec does
// not carry, the authored APIKey and CacheAffinity, by updating the current
// value in place; CacheAffinity is kept only while the updated api_format is
// "openai-compat" (empty means ollama), since it is invalid on any other
// format. Callers needing the current authored base use AuthoredProvider and
// overlay their edits. A base_url that is not valid UTF-8 is refused without
// echoing it; saving would rewrite it.
func (d *Document) UpdateProvider(name string, p ProviderSpec) error {
	return d.mutate(func(a *Config) error {
		if err := refuseNonUTF8(CodeInvalidArgument, "update provider", "base_url", p.BaseURL); err != nil {
			return err
		}
		if p.Timeout.Duration < 0 {
			return diagWrap(CodeInvalidArgument, SubjectNone, "",
				fmt.Errorf("config: provider timeout must not be negative"))
		}
		cur, ok := a.Providers[name]
		if !ok {
			return providerNotFoundErr("update provider", name)
		}
		cur.BaseURL, cur.Timeout = p.BaseURL, p.Timeout
		cur.APIFormat, cur.SlotDiscovery = p.APIFormat, p.SlotDiscovery
		if p.APIFormat != "openai-compat" {
			cur.CacheAffinity = ""
		}
		a.Providers[name] = cur
		return nil
	})
}

// RemoveProvider deletes a provider no model references. The explicit
// in-use pre-check names the first referencing role in sorted order; the
// finalize gate (>= 1 provider, model references) remains the authority.
func (d *Document) RemoveProvider(name string) error {
	return d.mutate(func(a *Config) error {
		if _, ok := a.Providers[name]; !ok {
			return providerNotFoundErr("remove provider", name)
		}
		for _, role := range sortedStringKeys(a.Models) {
			providerName := a.Models[role].Provider
			if providerName == "" {
				providerName = "ollama"
			}
			if providerName == name {
				return diagWrap(CodeProviderInUse, SubjectRole, role,
					fmt.Errorf("config: remove provider %q: still referenced by model %q", name, role))
			}
		}
		delete(a.Providers, name)
		return nil
	})
}

// AuthoredProvider returns an api_key-free copy of the AUTHORED provider
// fields — no default materialization, no expansion. Works on read-only
// documents. The result is backend-only: BaseURL may carry sensitive
// userinfo/query data and must not be projected or logged.
func (d *Document) AuthoredProvider(name string) (ProviderSpec, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	cur, ok := d.authored.Providers[name]
	if !ok {
		return ProviderSpec{}, providerNotFoundErr("authored provider", name)
	}
	return ProviderSpec{
		BaseURL: cur.BaseURL, Timeout: cur.Timeout,
		APIFormat: cur.APIFormat, SlotDiscovery: cur.SlotDiscovery,
	}, nil
}

// SetProviderAPIKey stores value verbatim as the provider's authored
// api_key: a raw literal or a ${ENV} template (every ${NAME} occurrence is
// a template; raw literals containing "${" are not representable). The
// finalize gate validates templates against the document's environment
// lookup; failure leaves the document unchanged. An empty value is
// rejected — clearing is a distinct operation, ClearProviderAPIKey. A value
// that is not valid UTF-8 is rejected with CodeInvalidArgument, since saving
// would rewrite it; the check applies to the value as passed, so a ${NAME}
// reference whose environment value is not UTF-8 keeps its exact bytes.
// On an OriginWorkingDir document any ${NAME} template is refused with
// CodeKeyReferenceRefused before the environment is read (#776); saving the
// document to another path moves its origin and lifts the refusal (see
// DefaultDocument). Rejections carry CodeInvalidArgument,
// CodeKeyReferenceMalformed, CodeKeyReferenceUnavailable, or
// CodeKeyReferenceRefused, and rejection errors never echo the submitted
// value, so they are safe to surface and log.
func (d *Document) SetProviderAPIKey(name, value string) error {
	return d.mutate(func(a *Config) error {
		if value == "" {
			return diagWrap(CodeInvalidArgument, SubjectNone, "",
				fmt.Errorf("config: set provider api key: empty value (use ClearProviderAPIKey)"))
		}
		if err := refuseNonUTF8(CodeInvalidArgument, "set provider api key", "value", value); err != nil {
			return err
		}
		cur, ok := a.Providers[name]
		if !ok {
			return providerNotFoundErr("set provider api key", name)
		}
		cur.APIKey = value
		a.Providers[name] = cur
		return nil
	})
}

// ClearProviderAPIKey removes the provider's stored key. Deliberately
// separate from Set: an accidentally blank write-only field can never
// erase a stored credential. Clearing a provider that holds no key
// succeeds — consumers cannot read key presence, so Clear must be
// unconditional.
func (d *Document) ClearProviderAPIKey(name string) error {
	return d.mutate(func(a *Config) error {
		cur, ok := a.Providers[name]
		if !ok {
			return providerNotFoundErr("clear provider api key", name)
		}
		cur.APIKey = ""
		a.Providers[name] = cur
		return nil
	})
}

// ClearAllProviderAPIKeys removes the authored api_key from EVERY provider
// in one atomic mutation — literal values and ${ENV} reference forms
// alike. It returns no provider names, no values, and no Config; the only
// refusal is the document's own central read-only gate, and the scrub
// itself contributes no provider identity to any error. Clearing is
// unconditional (ClearProviderAPIKey precedent: consumers cannot read key
// presence) and cannot fail the finalize gate — no provider requires a
// key statically, and cleared keys leave expansion entirely. Consumers
// needing a secret-free document (profile Apply, SaveAs, Export) call
// this BEFORE any Config()/projection access. Firn's profile loader uses a
// fixed non-secret sentinel LookupEnv for ambient-unset references, then
// scrubs before first access. A reference unresolved by the Document's own
// lookup still fails at load before this API can run (unchanged behavior).
func (d *Document) ClearAllProviderAPIKeys() error {
	err := d.mutate(func(a *Config) error {
		for name, p := range a.Providers {
			p.APIKey = ""
			a.Providers[name] = p
		}
		return nil
	})
	if diag, ok := DiagnosticOf(err); ok && diag.Code == CodeDuplicateKeys {
		return diagWrap(CodeDuplicateKeys, SubjectNone, "",
			fmt.Errorf("config: document is read-only: duplicate or case-alias keys"))
	}
	return err
}

func providerNotFoundErr(op, name string) error {
	return diagWrap(CodeProviderNotFound, SubjectProvider, name,
		fmt.Errorf("config: %s: provider %q not configured", op, name))
}
