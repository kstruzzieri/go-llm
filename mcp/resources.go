package mcp

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	gomcp "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/kstruzzieri/go-llm/configview"
	"github.com/kstruzzieri/go-llm/provider"
)

func (s *Server) registerResources() {
	s.mcpServer.AddResource(&gomcp.Resource{
		URI:         "go-llm://health",
		Name:        "health",
		Description: "Server health status (Ollama connectivity and RAG store status)",
		MIMEType:    "application/json",
	}, s.handleHealthResource)

	s.mcpServer.AddResource(&gomcp.Resource{
		URI:         "go-llm://models",
		Name:        "models",
		Description: "List of available provider models with metadata",
		MIMEType:    "application/json",
	}, s.handleModelsResource)

	s.mcpServer.AddResource(&gomcp.Resource{
		URI:         "go-llm://rag/stats",
		Name:        "rag-stats",
		Description: "RAG vector store statistics",
		MIMEType:    "application/json",
	}, s.handleRAGStatsResource)

	s.mcpServer.AddResource(&gomcp.Resource{
		URI:         "go-llm://config",
		Name:        "config",
		Description: "Current resolved model configuration",
		MIMEType:    "application/json",
	}, s.handleConfigResource)

	s.mcpServer.AddResource(&gomcp.Resource{
		URI:         "go-llm://configview/v1",
		Name:        "configview",
		Description: "Pure configuration snapshot (configview v1 wire contract): bindings, models, providers. No network I/O, no probing.",
		MIMEType:    "application/json",
	}, s.handleConfigViewResource)

	s.mcpServer.AddResourceTemplate(&gomcp.ResourceTemplate{
		URITemplate: "go-llm://models/{name}",
		Name:        "model-detail",
		Description: "Details for a specific provider model",
		MIMEType:    "application/json",
	}, s.handleModelDetailResource)

	s.mcpServer.AddResource(&gomcp.Resource{
		URI:         "route://breakers",
		Name:        "Provider circuit breakers",
		Description: "Live circuit breaker state for every provider with a breaker.",
		MIMEType:    "application/json",
	}, s.handleRouteBreakersResource)

	s.mcpServer.AddResource(&gomcp.Resource{
		URI:         "route://warmth",
		Name:        "Warm models",
		Description: "Models currently loaded in provider memory (warmth snapshot).",
		MIMEType:    "application/json",
	}, s.handleRouteWarmthResource)

	s.mcpServer.AddResource(&gomcp.Resource{
		URI:         "route://sticky",
		Name:        "Sticky routes",
		Description: "Active sticky routing entries (empty for chain-routed requests).",
		MIMEType:    "application/json",
	}, s.handleRouteStickyResource)
}

func resourceResult(uri, mimeType, text string) *gomcp.ReadResourceResult {
	return &gomcp.ReadResourceResult{
		Contents: []*gomcp.ResourceContents{
			{URI: uri, MIMEType: mimeType, Text: text},
		},
	}
}

// marshalResource marshals v to indented JSON for a resource response.
func marshalResource(uri string, v any) (*gomcp.ReadResourceResult, error) {
	data, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return nil, fmt.Errorf("mcp: marshal resource %s: %w", uri, err)
	}
	return resourceResult(uri, "application/json", string(data)), nil
}

func (s *Server) handleHealthResource(ctx context.Context, req *gomcp.ReadResourceRequest) (*gomcp.ReadResourceResult, error) {
	ollamaOK, herr := s.checkOllamaAvailable(ctx)
	if herr != nil {
		// The health edge is always in an installed generation's manifest,
		// but a typed denial can still arrive here: the guard refuses every
		// redirect, and the backend can start redirecting after startup.
		// Report unavailable rather than failing the resource read.
		ollamaOK = false
	}

	health := map[string]any{
		"ollama": map[string]any{
			"url":       s.ollamaURL,
			"available": ollamaOK,
		},
		"rag": map[string]any{
			"enabled": !s.ragDisabled,
		},
	}

	if !s.ragDisabled {
		s.mu.RLock()
		store := s.store
		s.mu.RUnlock()

		if store != nil {
			stats, err := store.Stats(ctx)
			if err == nil {
				health["rag"].(map[string]any)["total_chunks"] = stats.TotalChunks
				health["rag"].(map[string]any)["total_sources"] = stats.TotalSources
			}
		}
	}

	return marshalResource("go-llm://health", health)
}

func (s *Server) handleModelsResource(ctx context.Context, req *gomcp.ReadResourceRequest) (*gomcp.ReadResourceResult, error) {
	models, err := s.listModels(ctx)
	if err != nil {
		return nil, err
	}
	return marshalResource("go-llm://models", models)
}

func (s *Server) handleRAGStatsResource(ctx context.Context, req *gomcp.ReadResourceRequest) (*gomcp.ReadResourceResult, error) {
	if s.ragDisabled {
		return resourceResult("go-llm://rag/stats", "application/json", `{"enabled":false}`), nil
	}

	s.mu.RLock()
	store := s.store
	s.mu.RUnlock()

	if store == nil {
		return resourceResult("go-llm://rag/stats", "application/json", `{"enabled":true,"status":"store unavailable"}`), nil
	}

	stats, err := store.Stats(ctx)
	if err != nil {
		return nil, err
	}
	return marshalResource("go-llm://rag/stats", stats)
}

func (s *Server) handleConfigResource(_ context.Context, req *gomcp.ReadResourceRequest) (*gomcp.ReadResourceResult, error) {
	s.mu.RLock()
	resolved := s.resolved
	s.mu.RUnlock()

	result := map[string]any{
		"has_config": s.cfg != nil,
		"resolved":   resolved,
	}
	return marshalResource("go-llm://config", result)
}

// handleConfigViewResource projects the server's loaded config through
// configview.Build. Deliberately no Inventory and near-empty Requirements:
// resource reads are no-network by contract, and MCP's overloaded chat role
// (chat + generate ops with different shapes) gets NO declared requirement —
// its candidates stay honestly "unknown" until operation-specific projections
// exist. Only unambiguous shapes are declared. The origin path stays
// server-side; Build projects the Source enum only.
func (s *Server) handleConfigViewResource(_ context.Context, _ *gomcp.ReadResourceRequest) (*gomcp.ReadResourceResult, error) {
	s.mu.RLock()
	cfg := s.viewConfig
	s.mu.RUnlock()
	if cfg == nil {
		cfg = s.cfg
	}
	snap := configview.Build(configview.BuildInput{
		Doc: configview.DocSnapshot{
			Config: cfg,
			Origin: s.configOrigin,
		},
		Requirements: map[string]provider.Capability{
			"completion": provider.CapGenerate | provider.CapInsert,
			"embedding":  provider.CapEmbed,
		},
	})
	return marshalResource("go-llm://configview/v1", snap)
}

func (s *Server) handleModelDetailResource(ctx context.Context, req *gomcp.ReadResourceRequest) (*gomcp.ReadResourceResult, error) {
	name := strings.TrimPrefix(req.Params.URI, "go-llm://models/")
	if name == "" || name == req.Params.URI {
		return nil, gomcp.ResourceNotFoundError(req.Params.URI)
	}

	info, err := s.showModel(ctx, name, "")
	if err != nil {
		return nil, err
	}
	return marshalResource(req.Params.URI, info)
}

// breakerEntry is the route://breakers wire projection of one provider's
// circuit breaker. The last error is reduced to its bounded routing class: its
// text can carry endpoint URLs, and an error value has no stable JSON form.
// Zero times are omitted, as is a class ErrorClassOf leaves empty (no error, or
// a cancellation, which the router never records).
type breakerEntry struct {
	Provider       string              `json:"provider"`
	State          string              `json:"state"`
	Failures       int                 `json:"failures"`
	LastFailure    string              `json:"last_failure,omitempty"`
	RecoverAt      string              `json:"recover_at,omitempty"`
	LastErrorClass provider.ErrorClass `json:"last_error_class,omitempty"`
}

func (s *Server) handleRouteBreakersResource(_ context.Context, _ *gomcp.ReadResourceRequest) (*gomcp.ReadResourceResult, error) {
	entries := []breakerEntry{}
	router := s.routerSnapshot()
	providerRegistry := s.providerRegistrySnapshot()
	if router != nil && providerRegistry != nil {
		for _, name := range providerRegistry.Names() {
			if info, ok := router.BreakerInfo(name); ok {
				entries = append(entries, breakerEntry{
					Provider:       name,
					State:          info.State.String(),
					Failures:       info.Failures,
					LastFailure:    rfc3339OrEmpty(info.LastFailure),
					RecoverAt:      rfc3339OrEmpty(info.RecoverAt),
					LastErrorClass: provider.ErrorClassOf(info.LastError),
				})
			}
		}
	}
	return marshalResource("route://breakers", entries)
}

// warmEntry is the route://warmth wire projection of one warm model. Zero
// times are omitted, and so is a zero VRAM figure, because 0 also stands for
// "not measured yet": OllamaWarmthSource.RecordUse records a model with VRAM 0
// until its next poll.
type warmEntry struct {
	Provider  string  `json:"provider"`
	Model     string  `json:"model"`
	Loaded    bool    `json:"loaded"`
	Since     string  `json:"since,omitempty"`
	ExpiresAt string  `json:"expires_at,omitempty"`
	VRAMGB    float64 `json:"vram_gb,omitempty"`
}

func (s *Server) handleRouteWarmthResource(_ context.Context, _ *gomcp.ReadResourceRequest) (*gomcp.ReadResourceResult, error) {
	entries := []warmEntry{}
	for _, m := range s.WarmthSnapshot() {
		entries = append(entries, warmEntry{
			Provider:  m.Key.Provider,
			Model:     m.Key.Model,
			Loaded:    m.Info.Loaded,
			Since:     rfc3339OrEmpty(m.Info.Since),
			ExpiresAt: rfc3339OrEmpty(m.Info.ExpiresAt),
			VRAMGB:    m.Info.VRAM,
		})
	}
	// Warmth sources may iterate a map, so sort for a stable read-to-read order.
	slices.SortFunc(entries, func(a, b warmEntry) int {
		if c := cmp.Compare(a.Provider, b.Provider); c != 0 {
			return c
		}
		return cmp.Compare(a.Model, b.Model)
	})
	return marshalResource("route://warmth", entries)
}

// stickyEntry is the route://sticky wire projection of one cached route,
// keyed in the resource by its sticky key hash. Zero times are omitted.
type stickyEntry struct {
	Provider   string  `json:"provider"`
	Model      string  `json:"model"`
	Score      float64 `json:"score"`
	Reason     string  `json:"reason"`
	CreatedAt  string  `json:"created_at,omitempty"`
	LastUsedAt string  `json:"last_used_at,omitempty"`
	ExpiresAt  string  `json:"expires_at,omitempty"`
}

func (s *Server) handleRouteStickyResource(_ context.Context, _ *gomcp.ReadResourceRequest) (*gomcp.ReadResourceResult, error) {
	entries := map[string]stickyEntry{}
	for key, r := range s.StickyRoutes() {
		entries[key] = stickyEntry{
			Provider:   r.Key.Provider,
			Model:      r.Key.Model,
			Score:      r.Score,
			Reason:     r.Reason,
			CreatedAt:  rfc3339OrEmpty(r.CreatedAt),
			LastUsedAt: rfc3339OrEmpty(r.LastUsedAt),
			ExpiresAt:  rfc3339OrEmpty(r.ExpiresAt),
		}
	}
	return marshalResource("route://sticky", entries)
}
