// provider/model_identity.go
//
// Canonical endpoint-, adapter-, and digest-aware model identity and review
// authorship classification (#847).
package provider

import (
	"cmp"
	"slices"

	"github.com/kstruzzieri/go-llm/fingerprint"
)

// ModelIdentity is the canonical identity of a model across provider aliases,
// dual Ollama/OpenAI-compatible adapters on the same endpoint, implicit Ollama
// :latest tags, and content digests (#847).
type ModelIdentity struct {
	Key      ModelKey `json:"key"`
	Endpoint string   `json:"endpoint,omitempty"`
	Adapter  string   `json:"adapter,omitempty"`
	Model    string   `json:"model,omitempty"`
	Digest   string   `json:"digest,omitempty"`
}

// IsZero reports whether id carries neither a bound endpoint+model nor a
// complete provider/model key. Zero identities never match anything.
func (id ModelIdentity) IsZero() bool {
	if modelNameOfIdentity(id) == "" {
		return true
	}
	return id.Endpoint == "" && id.Key.Provider == ""
}

func modelNameOfIdentity(id ModelIdentity) string {
	return cmp.Or(id.Model, id.Key.Model)
}

func normalizeIdentityModel(adapter, model string) string {
	if model == "" {
		return ""
	}
	if adapter == fingerprint.AdapterOllama {
		return ollamaTaggedName(model)
	}
	return model
}

// IdentityFor resolves the canonical ModelIdentity for key and optional
// content digest using the registry's provider bindings and in-memory profile
// cache. It performs zero network or store I/O and is safe to call on a nil
// registry. An incomplete key (empty Provider or Model) returns the zero
// ModelIdentity.
func (r *ModelRegistry) IdentityFor(key ModelKey, digest string) ModelIdentity {
	if key.Provider == "" || key.Model == "" {
		return ModelIdentity{}
	}
	id := ModelIdentity{
		Key:    key,
		Model:  key.Model,
		Digest: digest,
	}
	if r == nil {
		return id
	}
	if binding, ok := r.bindingFor(key.Provider); ok {
		id.Endpoint = binding.Endpoint
		id.Adapter = binding.Adapter
		id.Model = normalizeIdentityModel(binding.Adapter, key.Model)
	}
	if id.Digest == "" {
		id.Digest = r.cachedDigestFor(key, id.Adapter)
	}
	return id
}

func (r *ModelRegistry) cachedDigestFor(key ModelKey, adapter string) string {
	r.mu.RLock()
	defer r.mu.RUnlock()

	if p := r.profiles[key]; p != nil && p.Digest != "" {
		return p.Digest
	}
	now := r.now()
	if saved := r.readBackoff[key].current(now); saved != nil && saved.Digest != "" {
		return saved.Digest
	}
	if adapter == fingerprint.AdapterOllama {
		for _, spelling := range EvidenceModelNames(adapter, key.Model) {
			if spelling == key.Model {
				continue
			}
			alt := ModelKey{Provider: key.Provider, Model: spelling}
			if p := r.profiles[alt]; p != nil && p.Digest != "" {
				return p.Digest
			}
			if saved := r.readBackoff[alt].current(now); saved != nil && saved.Digest != "" {
				return saved.Digest
			}
		}
	}
	return ""
}

// SameModelIdentity reports whether a and b refer to the same underlying model
// (#847). Zero or unknown identities always return false.
//
// Comparison rules:
//   - Zero/unknown -> false.
//   - Both endpoints bound: different canonical endpoints -> false.
//   - Same endpoint + same adapter: compare Digest when both are non-empty
//     (catches ollama cp aliases and :latest weight changes); otherwise compare
//     adapter-normalized model names (ollamaTaggedName for ollama, exact for
//     openai-compat).
//   - Same endpoint + different adapter: compare ollamaTaggedName(a.Model) ==
//     ollamaTaggedName(b.Model) (closes dual-adapter Ollama aliasing).
//   - Unbound fallback: a.Key.Provider != "" && a.Key == b.Key.
func SameModelIdentity(a, b ModelIdentity) bool {
	if a.IsZero() || b.IsZero() {
		return false
	}
	aModel := modelNameOfIdentity(a)
	bModel := modelNameOfIdentity(b)

	if a.Endpoint != "" && b.Endpoint != "" {
		if a.Endpoint != b.Endpoint {
			return false
		}
		if a.Adapter != "" && a.Adapter == b.Adapter {
			if a.Digest != "" && b.Digest != "" {
				return a.Digest == b.Digest
			}
			return normalizeIdentityModel(a.Adapter, aModel) == normalizeIdentityModel(b.Adapter, bModel)
		}
		return ollamaTaggedName(aModel) == ollamaTaggedName(bModel)
	}
	return a.Key.Provider != "" && a.Key.Model != "" && a.Key == b.Key
}

// MatchModelIdentity returns the first identity in set matching target under
// SameModelIdentity.
func MatchModelIdentity(target ModelIdentity, set []ModelIdentity) (ModelIdentity, bool) {
	if target.IsZero() {
		return ModelIdentity{}, false
	}
	for _, item := range set {
		if SameModelIdentity(target, item) {
			return item, true
		}
	}
	return ModelIdentity{}, false
}

// MatchesAnyModelIdentity reports whether target matches any identity in set
// under SameModelIdentity.
func MatchesAnyModelIdentity(target ModelIdentity, set []ModelIdentity) bool {
	_, ok := MatchModelIdentity(target, set)
	return ok
}

// AppendUniqueModelIdentity returns set with id added if it is non-zero and
// not already represented under SameModelIdentity. When an existing entry for
// the same Key matches and lacks Endpoint, Adapter, or Digest that id supplies,
// a cloned slice with the enriched entry is returned.
func AppendUniqueModelIdentity(set []ModelIdentity, id ModelIdentity) []ModelIdentity {
	if id.IsZero() {
		return set
	}
	for i, existing := range set {
		if !SameModelIdentity(existing, id) {
			continue
		}
		if existing.Key == id.Key && ((existing.Endpoint == "" && id.Endpoint != "") ||
			(existing.Adapter == "" && id.Adapter != "") ||
			(existing.Digest == "" && id.Digest != "")) {
			out := slices.Clone(set)
			if out[i].Endpoint == "" && id.Endpoint != "" {
				out[i].Endpoint = id.Endpoint
			}
			if out[i].Adapter == "" && id.Adapter != "" {
				out[i].Adapter = id.Adapter
				out[i].Model = normalizeIdentityModel(id.Adapter, modelNameOfIdentity(out[i]))
			}
			if out[i].Digest == "" && id.Digest != "" {
				out[i].Digest = id.Digest
			}
			return out
		}
		return set
	}
	return append(slices.Clone(set), id)
}

// ReviewAuthorship classifies the relationship between a reviewing model and
// the authoring state of the change being reviewed (#847).
//
// There is deliberately no "independent" value: different model identities
// show only that the reviewer did not match recorded authoring models, never
// statistical or organizational independence.
type ReviewAuthorship string

const (
	// AuthorshipUnknown indicates authorship cannot be attributed solely to
	// recorded session models (empty author set, zero reviewer identity, or
	// unattributed external dirty edits).
	AuthorshipUnknown ReviewAuthorship = "unknown"
	// AuthorshipSelfReview indicates the reviewing model matched at least one
	// model in the recorded authoring set via SameModelIdentity.
	AuthorshipSelfReview ReviewAuthorship = "self_review"
	// AuthorshipDifferentModel indicates authorship is known (non-empty author
	// set with no external dirty edits) and the reviewing model did not match
	// any recorded authoring model. Callers remain quiet and make no positive
	// independence claim.
	AuthorshipDifferentModel ReviewAuthorship = "different_model"
)

// ClassifyReviewAuthorship classifies reviewer against authors and whether
// unattributed external edits are present (#847).
//
// Precedence:
//  1. A match against authors via SameModelIdentity always reports
//     AuthorshipSelfReview, even when externalDirty is true.
//  2. A zero reviewer, an author set with no non-zero entries, or
//     externalDirty reports AuthorshipUnknown.
//  3. Otherwise returns AuthorshipDifferentModel.
func ClassifyReviewAuthorship(reviewer ModelIdentity, authors []ModelIdentity, externalDirty bool) ReviewAuthorship {
	if !reviewer.IsZero() && MatchesAnyModelIdentity(reviewer, authors) {
		return AuthorshipSelfReview
	}
	if reviewer.IsZero() || externalDirty {
		return AuthorshipUnknown
	}
	for _, author := range authors {
		if !author.IsZero() {
			return AuthorshipDifferentModel
		}
	}
	return AuthorshipUnknown
}
