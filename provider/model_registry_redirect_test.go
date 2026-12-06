package provider

import (
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"

	"github.com/kstruzzieri/go-llm/ollama"
)

// Serve synthetic Ollama replies below the real destination guard, without a listener.
type ollamaLookupTransport http.HandlerFunc

func (h ollamaLookupTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	w := httptest.NewRecorder()
	h(w, req)
	return w.Result(), nil
}

func TestOllamaLookupRefusedListing(t *testing.T) {
	for _, tt := range []struct {
		name         string
		replies      []int // initial /api/tags, then optional digest /api/tags after /api/show
		wantPaths    []string
		wantRedirect bool
		recommend    bool
	}{
		{"listing redirects before detail", []int{302}, []string{"/api/tags"}, true, false},
		{"digest listing redirects", []int{200, 302}, []string{"/api/tags", "/api/show", "/api/tags"}, true, false},
		{"failed listing, digest listing redirects", []int{500, 302}, []string{"/api/tags", "/api/show", "/api/tags"}, true, false},
		{"restricted recommendation re-lists", []int{200, 302}, []string{"/api/tags", "/api/show", "/api/tags"}, true, true},
		{"detail survives ordinary list outages", []int{500, 500}, []string{"/api/tags", "/api/show", "/api/tags"}, false, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			const endpoint = "https://ollama.example"
			dest := mustDest(t, "ollama", endpoint)
			gate := installTestGate(t, DestinationEdge{Purpose: DestinationPurposeModelRefresh, Destination: dest})
			var paths []string
			lists := 0
			transport := ollamaLookupTransport(func(w http.ResponseWriter, req *http.Request) {
				paths = append(paths, req.URL.Path)
				switch req.URL.Path {
				case "/api/tags":
					if lists >= len(tt.replies) {
						t.Fatalf("unexpected additional listing: %v", paths)
					}
					status := tt.replies[lists]
					lists++
					if status == http.StatusFound {
						w.Header().Set("Location", "/moved")
					}
					w.WriteHeader(status)
					if tt.recommend {
						_, _ = io.WriteString(w, `{"models":[{"name":"model"}]}`)
					} else {
						_, _ = io.WriteString(w, `{"models":[]}`)
					}
				case "/api/show":
					_, _ = io.WriteString(w, `{}`)
				default:
					t.Fatalf("unexpected request: %s", req.URL.Path)
				}
			})
			client, err := GuardHTTPClient(gate, dest, &http.Client{Transport: transport})
			if err != nil {
				t.Fatal(err)
			}
			reg := NewRegistry()
			if err := reg.Register(NewOllamaProvider(ollama.NewClient(ollama.WithBaseURL(endpoint), ollama.WithHTTPClient(client)))); err != nil {
				t.Fatal(err)
			}
			mr, err := NewModelRegistry(reg, nil, WithModelRegistryDestinationGate(gate))
			if err != nil {
				t.Fatal(err)
			}
			if tt.recommend {
				_, err = mr.Recommend(t.Context(), RecommendOpts{RestrictToProvider: "ollama"})
			} else {
				_, err = mr.Lookup(t.Context(), ModelKey{Provider: "ollama", Model: "model"})
			}
			if tt.wantRedirect && !errors.Is(err, ErrRedirectRefused) {
				t.Fatalf("error = %v, want a refused redirect", err)
			}
			if !tt.wantRedirect && err != nil {
				t.Fatalf("lookup on ordinary outage: %v", err)
			}
			if !slices.Equal(paths, tt.wantPaths) {
				t.Errorf("requests %v, want %v", paths, tt.wantPaths)
			}
		})
	}
}

func TestLookupAnyStopsOnRedirectWithHealthyProvider(t *testing.T) {
	reg := NewRegistry()
	good := &mrMockProvider{name: "healthy", models: []ModelInfo{{Name: "model"}}}
	moved := &mrMockProvider{name: "moved", modelsErr: ErrRedirectRefused}
	for _, p := range []Provider{good, moved} {
		if err := reg.Register(p); err != nil {
			t.Fatal(err)
		}
		if err := reg.AddModelToIndex("model", p.Name()); err != nil {
			t.Fatal(err)
		}
	}
	mr, err := NewModelRegistry(reg, nil)
	if err != nil {
		t.Fatal(err)
	}
	if profiles, err := mr.LookupAny(t.Context(), "model"); len(profiles) != 0 || !errors.Is(err, ErrRedirectRefused) {
		t.Fatalf("LookupAny returned %d profiles, %v; want refused redirect", len(profiles), err)
	}
}
