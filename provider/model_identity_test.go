package provider

import (
	"slices"
	"testing"

	"github.com/kstruzzieri/go-llm/fingerprint"
)

func TestSameModelIdentity(t *testing.T) {
	const (
		epA = "http://127.0.0.1:11434"
		epB = "http://127.0.0.1:11435"
	)

	tests := []struct {
		name string
		a, b ModelIdentity
		want bool
	}{
		{
			name: "both zero",
			want: false,
		},
		{
			name: "left zero",
			b:    ModelIdentity{Key: ModelKey{Provider: "ollama", Model: "gemma4:31b"}, Endpoint: epA, Adapter: fingerprint.AdapterOllama, Model: "gemma4:31b"},
			want: false,
		},
		{
			name: "missing model name",
			a:    ModelIdentity{Key: ModelKey{Provider: "ollama"}, Endpoint: epA, Adapter: fingerprint.AdapterOllama},
			b:    ModelIdentity{Key: ModelKey{Provider: "ollama"}, Endpoint: epA, Adapter: fingerprint.AdapterOllama},
			want: false,
		},
		{
			name: "different canonical endpoints never match",
			a:    ModelIdentity{Key: ModelKey{Provider: "a", Model: "gemma4:31b"}, Endpoint: epA, Adapter: fingerprint.AdapterOpenAICompat, Model: "gemma4:31b"},
			b:    ModelIdentity{Key: ModelKey{Provider: "b", Model: "gemma4:31b"}, Endpoint: epB, Adapter: fingerprint.AdapterOpenAICompat, Model: "gemma4:31b"},
			want: false,
		},
		{
			name: "dual provider alias on same openai-compat endpoint",
			a:    ModelIdentity{Key: ModelKey{Provider: "author", Model: "gemma4:latest"}, Endpoint: epA, Adapter: fingerprint.AdapterOpenAICompat, Model: "gemma4:latest"},
			b:    ModelIdentity{Key: ModelKey{Provider: "reviewer", Model: "gemma4:latest"}, Endpoint: epA, Adapter: fingerprint.AdapterOpenAICompat, Model: "gemma4:latest"},
			want: true,
		},
		{
			name: "same openai-compat endpoint keeps exact model names distinct",
			a:    ModelIdentity{Key: ModelKey{Provider: "author", Model: "gemma4"}, Endpoint: epA, Adapter: fingerprint.AdapterOpenAICompat, Model: "gemma4"},
			b:    ModelIdentity{Key: ModelKey{Provider: "reviewer", Model: "gemma4:latest"}, Endpoint: epA, Adapter: fingerprint.AdapterOpenAICompat, Model: "gemma4:latest"},
			want: false,
		},
		{
			name: "same ollama endpoint normalizes implicit latest tag",
			a:    ModelIdentity{Key: ModelKey{Provider: "ollama-a", Model: "gemma4"}, Endpoint: epA, Adapter: fingerprint.AdapterOllama, Model: "gemma4"},
			b:    ModelIdentity{Key: ModelKey{Provider: "ollama-b", Model: "gemma4:latest"}, Endpoint: epA, Adapter: fingerprint.AdapterOllama, Model: "gemma4:latest"},
			want: true,
		},
		{
			name: "same ollama endpoint distinguishes explicit tags",
			a:    ModelIdentity{Key: ModelKey{Provider: "ollama", Model: "gemma4:31b"}, Endpoint: epA, Adapter: fingerprint.AdapterOllama, Model: "gemma4:31b"},
			b:    ModelIdentity{Key: ModelKey{Provider: "ollama", Model: "gemma4:latest"}, Endpoint: epA, Adapter: fingerprint.AdapterOllama, Model: "gemma4:latest"},
			want: false,
		},
		{
			name: "ollama cp digest alias matches different model names",
			a:    ModelIdentity{Key: ModelKey{Provider: "ollama", Model: "gemma4:latest"}, Endpoint: epA, Adapter: fingerprint.AdapterOllama, Model: "gemma4:latest", Digest: "sha256:aaa"},
			b:    ModelIdentity{Key: ModelKey{Provider: "ollama", Model: "review-copy:latest"}, Endpoint: epA, Adapter: fingerprint.AdapterOllama, Model: "review-copy:latest", Digest: "sha256:aaa"},
			want: true,
		},
		{
			name: "ollama latest repull with different digest does not match",
			a:    ModelIdentity{Key: ModelKey{Provider: "ollama", Model: "gemma4:latest"}, Endpoint: epA, Adapter: fingerprint.AdapterOllama, Model: "gemma4:latest", Digest: "sha256:aaa"},
			b:    ModelIdentity{Key: ModelKey{Provider: "ollama", Model: "gemma4:latest"}, Endpoint: epA, Adapter: fingerprint.AdapterOllama, Model: "gemma4:latest", Digest: "sha256:bbb"},
			want: false,
		},
		{
			name: "one side missing digest falls back to adapter-normalized name",
			a:    ModelIdentity{Key: ModelKey{Provider: "ollama", Model: "gemma4"}, Endpoint: epA, Adapter: fingerprint.AdapterOllama, Model: "gemma4:latest", Digest: "sha256:aaa"},
			b:    ModelIdentity{Key: ModelKey{Provider: "ollama", Model: "gemma4:latest"}, Endpoint: epA, Adapter: fingerprint.AdapterOllama, Model: "gemma4:latest"},
			want: true,
		},
		{
			name: "dual adapter on same endpoint matches ollama untagged vs openai-compat latest",
			a:    ModelIdentity{Key: ModelKey{Provider: "ollama", Model: "gemma4"}, Endpoint: epA, Adapter: fingerprint.AdapterOllama, Model: "gemma4:latest", Digest: "sha256:aaa"},
			b:    ModelIdentity{Key: ModelKey{Provider: "compat", Model: "gemma4:latest"}, Endpoint: epA, Adapter: fingerprint.AdapterOpenAICompat, Model: "gemma4:latest"},
			want: true,
		},
		{
			name: "dual adapter on same endpoint distinguishes different models",
			a:    ModelIdentity{Key: ModelKey{Provider: "ollama", Model: "gemma4:31b"}, Endpoint: epA, Adapter: fingerprint.AdapterOllama, Model: "gemma4:31b"},
			b:    ModelIdentity{Key: ModelKey{Provider: "compat", Model: "qwen3:8b"}, Endpoint: epA, Adapter: fingerprint.AdapterOpenAICompat, Model: "qwen3:8b"},
			want: false,
		},
		{
			name: "unbound fallback matches identical provider and model key",
			a:    ModelIdentity{Key: ModelKey{Provider: "local", Model: "m1"}},
			b:    ModelIdentity{Key: ModelKey{Provider: "local", Model: "m1"}},
			want: true,
		},
		{
			name: "unbound fallback rejects different provider keys",
			a:    ModelIdentity{Key: ModelKey{Provider: "local-a", Model: "m1"}},
			b:    ModelIdentity{Key: ModelKey{Provider: "local-b", Model: "m1"}},
			want: false,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := SameModelIdentity(tc.a, tc.b); got != tc.want {
				t.Fatalf("SameModelIdentity(%+v, %+v) = %v, want %v", tc.a, tc.b, got, tc.want)
			}
			if got := SameModelIdentity(tc.b, tc.a); got != tc.want {
				t.Fatalf("SameModelIdentity symmetry(%+v, %+v) = %v, want %v", tc.b, tc.a, got, tc.want)
			}
		})
	}
}

func TestModelRegistryIdentityForZeroIO(t *testing.T) {
	var nilReg *ModelRegistry
	if got := nilReg.IdentityFor(ModelKey{Provider: "p", Model: "m"}, ""); got.Key != (ModelKey{Provider: "p", Model: "m"}) || got.Model != "m" {
		t.Fatalf("nilReg.IdentityFor = %+v, want bare key identity", got)
	}
	if got := nilReg.IdentityFor(ModelKey{Provider: "p"}, ""); !got.IsZero() {
		t.Fatalf("incomplete key IdentityFor = %+v, want zero", got)
	}

	binding, err := EvidenceBindingFor("http://127.0.0.1:11434/", "ollama")
	if err != nil {
		t.Fatal(err)
	}
	mr, err := NewModelRegistry(NewRegistry(), nil, WithEvidenceBindings(func(name string) (EvidenceBinding, bool) {
		return binding, name == "ollama"
	}))
	if err != nil {
		t.Fatal(err)
	}
	seedChainProfile(t, mr, &ModelProfile{
		Key:    ModelKey{Provider: "ollama", Model: "gemma4:latest"},
		Digest: "sha256:cached",
	})

	got := mr.IdentityFor(ModelKey{Provider: "ollama", Model: "gemma4"}, "")
	if got.Endpoint != binding.Endpoint || got.Adapter != fingerprint.AdapterOllama {
		t.Fatalf("IdentityFor binding = (%q, %q), want (%q, %q)", got.Endpoint, got.Adapter, binding.Endpoint, fingerprint.AdapterOllama)
	}
	if got.Model != "gemma4:latest" {
		t.Fatalf("IdentityFor Model = %q, want %q", got.Model, "gemma4:latest")
	}
	if got.Digest != "sha256:cached" {
		t.Fatalf("IdentityFor Digest = %q, want %q from cached alias profile", got.Digest, "sha256:cached")
	}
}

func TestAppendUniqueModelIdentityAndClassifyReviewAuthorship(t *testing.T) {
	const ep = "http://127.0.0.1:11434"
	base := ModelIdentity{Key: ModelKey{Provider: "ollama", Model: "gemma4"}}
	enriched := ModelIdentity{
		Key:      ModelKey{Provider: "ollama", Model: "gemma4"},
		Endpoint: ep,
		Adapter:  fingerprint.AdapterOllama,
		Model:    "gemma4:latest",
		Digest:   "sha256:aaa",
	}
	alias := ModelIdentity{
		Key:      ModelKey{Provider: "compat", Model: "gemma4:latest"},
		Endpoint: ep,
		Adapter:  fingerprint.AdapterOpenAICompat,
		Model:    "gemma4:latest",
	}
	other := ModelIdentity{
		Key:      ModelKey{Provider: "remote", Model: "reviewer-x"},
		Endpoint: "https://review.example.com",
		Adapter:  fingerprint.AdapterOpenAICompat,
		Model:    "reviewer-x",
	}

	orig := []ModelIdentity{base}
	set := AppendUniqueModelIdentity(orig, enriched)
	if len(set) != 1 || set[0].Endpoint != ep || set[0].Digest != "sha256:aaa" || set[0].Model != "gemma4:latest" {
		t.Fatalf("enrichment = %+v, want enriched single entry", set)
	}
	if orig[0].Endpoint != "" {
		t.Fatalf("AppendUniqueModelIdentity mutated caller slice: %+v", orig)
	}
	if same := AppendUniqueModelIdentity(set, alias); !slices.Equal(same, set) {
		t.Fatalf("alias should dedupe: got %+v, want %+v", same, set)
	}
	if added := AppendUniqueModelIdentity(set, other); len(added) != 2 {
		t.Fatalf("distinct model should append: got %+v", added)
	}

	cases := []struct {
		name          string
		reviewer      ModelIdentity
		authors       []ModelIdentity
		externalDirty bool
		want          ReviewAuthorship
	}{
		{
			name:     "empty authors is unknown",
			reviewer: other,
			want:     AuthorshipUnknown,
		},
		{
			name:    "zero reviewer is unknown",
			authors: set,
			want:    AuthorshipUnknown,
		},
		{
			name:     "alias match is self review",
			reviewer: alias,
			authors:  set,
			want:     AuthorshipSelfReview,
		},
		{
			name:          "known self review never hidden behind external dirty",
			reviewer:      alias,
			authors:       set,
			externalDirty: true,
			want:          AuthorshipSelfReview,
		},
		{
			name:          "different model with external dirty is unknown",
			reviewer:      other,
			authors:       set,
			externalDirty: true,
			want:          AuthorshipUnknown,
		},
		{
			name:     "different model with clean attribution is different_model",
			reviewer: other,
			authors:  set,
			want:     AuthorshipDifferentModel,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := ClassifyReviewAuthorship(tc.reviewer, tc.authors, tc.externalDirty); got != tc.want {
				t.Fatalf("ClassifyReviewAuthorship = %q, want %q", got, tc.want)
			}
		})
	}
}
