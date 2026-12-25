package configproj

import (
	"context"
	"net"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/kstruzzieri/go-llm/config"
	"github.com/kstruzzieri/go-llm/configview"
	"github.com/kstruzzieri/go-llm/internal/golemmeta"
	"github.com/kstruzzieri/go-llm/internal/opsview"
	"github.com/kstruzzieri/go-llm/internal/workbenchfmt"
)

type opsBackendIndex struct {
	byName  map[string]opsview.Backend
	byTuple map[opsBackendTuple]opsview.Backend
}

type opsBackendTuple struct {
	name      string
	endpoint  string
	apiFormat string
}

// Build produces the complete read-only Profiles & Recipes snapshot from the
// active Document, live Ops snapshot, profile store, slash recipes directory,
// and /consult configuration.
func Build(ctx context.Context, in Input) Snapshot {
	nowFn := in.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	now := nowFn().UTC()

	lookupEnv := in.LookupEnv
	if lookupEnv == nil {
		lookupEnv = os.LookupEnv
	}

	activeOpsIndex := buildOpsIndex(in.Doc, in.Ops)
	active := buildActiveConfig(in.Doc, in.ReloadDiagnostic, activeOpsIndex, lookupEnv)
	for i := range active.Profile.Providers {
		p := &active.Profile.Providers[i]
		if p.AuthKind == AuthKindNone && in.ActiveStoredKeys[p.Name] {
			p.AuthKind, p.AuthLabel = AuthKindCredentialStore, credentialStoreLabel
		}
	}
	catalog := buildProfileCatalog(ctx, in.StoreRoot, active, activeOpsIndex, lookupEnv)

	commandsDir := in.CommandsDir
	if commandsDir == "" {
		if cfgDir, err := os.UserConfigDir(); err == nil {
			commandsDir = golemmeta.CommandsDir(cfgDir)
		}
	}
	recipes := scanRecipes(commandsDir)
	consultStatus := loadConsultStatus(in.ConsultPath, in.ConsultAbsent)
	display := BuildConfigDisplay(active, catalog, recipes, consultStatus, now)

	return Snapshot{
		Version:     SnapshotVersion,
		GeneratedAt: now.Format(time.RFC3339),
		Active:      active,
		Profiles:    catalog,
		Recipes:     recipes,
		Consult:     consultStatus,
		Display:     display,
	}
}

func buildOpsIndex(activeDoc *config.Document, ops opsview.Snapshot) opsBackendIndex {
	idx := opsBackendIndex{
		byName:  make(map[string]opsview.Backend, len(ops.Backends)),
		byTuple: make(map[opsBackendTuple]opsview.Backend, len(ops.Backends)),
	}
	type activeProviderMeta struct {
		baseURL   string
		apiFormat string
	}
	activeMeta := map[string]activeProviderMeta{}
	if activeDoc != nil {
		if cfg := activeDoc.Config(); cfg != nil {
			for name, p := range cfg.Providers {
				activeMeta[name] = activeProviderMeta{
					baseURL:   p.BaseURL,
					apiFormat: normalizeAPIFormat(p.APIFormat),
				}
			}
		}
	}
	for _, b := range ops.Backends {
		idx.byName[b.ID] = b
		if meta, ok := activeMeta[b.ID]; ok {
			rawEndpoint := meta.baseURL
			if rawEndpoint == "" && b.Endpoint != nil {
				rawEndpoint = *b.Endpoint
			}
			if rawEndpoint != "" {
				idx.byTuple[opsBackendTuple{
					name:      b.ID,
					endpoint:  normalizeEndpointKey(rawEndpoint),
					apiFormat: meta.apiFormat,
				}] = b
			}
		}
	}
	return idx
}

func buildActiveConfig(
	doc *config.Document,
	reloadDiag *ReloadDiagnostic,
	opsIdx opsBackendIndex,
	lookupEnv func(string) (string, bool),
) ActiveConfig {
	out := ActiveConfig{
		OriginSource: "unknown",
		Diagnostics:  []DiagnosticView{},
	}
	if reloadDiag != nil {
		cp := *reloadDiag
		cp.Subject = workbenchfmt.Selector(cp.Subject)
		out.ReloadDiagnostic = &cp
	}

	if doc == nil {
		cv := configview.Build(configview.BuildInput{})
		out.OriginSource = cv.Origin.Source
		out.Diagnostics = projectDiagnostics(cv.Diagnostics)
		out.Profile = ProfileView{
			ID:          "active",
			Label:       "Active models.json",
			Provenance:  ProvenanceActive,
			Description: "No models.json loaded (configless mode).",
			Diagnostics: out.Diagnostics,
			Providers:   []ProviderView{},
			Roles:       []RoleRouteView{},
			Models:      []configview.ModelSummary{},
		}
		return out
	}

	prof, cv := projectDocumentProfile(
		"active",
		"Active models.json",
		ProvenanceActive,
		"",
		doc,
		true,
		opsIdx,
		lookupEnv,
	)
	out.Ready = cv.Ready
	out.OriginSource = cv.Origin.Source
	out.Revision = doc.Revision()
	out.ReadOnly = prof.ReadOnly
	out.ReadOnlyDiagnostic = prof.ReadOnlyDiagnostic
	out.Diagnostics = prof.Diagnostics
	out.Profile = prof
	return out
}

func projectDocumentProfile(
	id, label, provenance, description string,
	doc *config.Document,
	isActive bool,
	opsIdx opsBackendIndex,
	lookupEnv func(string) (string, bool),
) (ProfileView, configview.Snapshot) {
	cfg := doc.Config()
	// Always build pure config-only configview (Inventory{}) so unloaded local/
	// Ollama/remote models are never misclassified as none-eligible.
	cv := configview.Build(configview.BuildInput{
		Doc: configview.DocSnapshot{
			Config:   cfg,
			Origin:   doc.Origin(),
			Revision: doc.Revision(),
		},
		Inventory: configview.Inventory{},
	})

	prof := ProfileView{
		ID:          id,
		Label:       label,
		Provenance:  provenance,
		Description: description,
		Revision:    doc.Revision(),
		Diagnostics: projectDiagnostics(cv.Diagnostics),
		Providers:   make([]ProviderView, 0, len(cv.Providers)),
		Roles:       make([]RoleRouteView, 0, len(cv.Bindings)),
		Models:      cv.Models,
	}
	for i := range prof.Models {
		prof.Models[i].Selector = workbenchfmt.Selector(prof.Models[i].Selector)
	}
	if prof.Models == nil {
		prof.Models = []configview.ModelSummary{}
	}
	if d, ro := doc.ReadOnly(); ro {
		prof.ReadOnly = true
		prof.ReadOnlyDiagnostic = &DiagnosticView{Code: string(d.Code), Subject: workbenchfmt.Selector(d.Subject)}
	}

	provMap := make(map[string]ProviderView, len(cv.Providers))
	for _, ps := range cv.Providers {
		pv := projectProvider(ps, cfg, isActive, opsIdx, lookupEnv)
		prof.Providers = append(prof.Providers, pv)
		provMap[pv.Name] = pv
	}

	for _, rb := range cv.Bindings {
		prof.Roles = append(prof.Roles, projectRoleRoute(rb, provMap))
	}

	return prof, cv
}

func projectProvider(
	ps configview.ProviderSummary,
	cfg *config.Config,
	isActive bool,
	opsIdx opsBackendIndex,
	lookupEnv func(string) (string, bool),
) ProviderView {
	loopback := isLoopbackEndpoint(ps.Endpoint)
	authKind, authLabel, envRefs := projectAuth(ps, loopback, lookupEnv)

	opsState := "unknown"
	opsRuntime := ""
	opsMatched := false

	var matched opsview.Backend
	var ok bool
	if isActive {
		matched, ok = opsIdx.byName[ps.Name]
	} else if loopback {
		rawEndpoint := ps.Endpoint
		if cfg != nil {
			if p, hasProv := cfg.Providers[ps.Name]; hasProv && p.BaseURL != "" {
				rawEndpoint = p.BaseURL
			}
		}
		matched, ok = opsIdx.byTuple[opsBackendTuple{
			name:      ps.Name,
			endpoint:  normalizeEndpointKey(rawEndpoint),
			apiFormat: normalizeAPIFormat(ps.APIFormat),
		}]
	}

	if ok {
		opsMatched = true
		opsState = matched.Reachability.State
		opsRuntime = matched.Runtime.Kind
	} else if !loopback && ps.Endpoint != "" {
		opsState = "not_observed_remote"
	}

	return ProviderView{
		Name:          ps.Name,
		Endpoint:      ps.Endpoint,
		APIFormat:     normalizeAPIFormat(ps.APIFormat),
		Loopback:      loopback,
		SlotDiscovery: ps.SlotDiscovery,
		AuthKind:      authKind,
		AuthLabel:     authLabel,
		EnvRefs:       envRefs,
		OpsState:      opsState,
		OpsRuntime:    opsRuntime,
		OpsMatched:    opsMatched,
	}
}

const credentialStoreLabel = "OS credential store"

func projectAuth(
	ps configview.ProviderSummary,
	loopback bool,
	lookupEnv func(string) (string, bool),
) (kind, label string, refs []EnvRefStatus) {
	switch ps.KeySource {
	case configview.KeySourceEnvRef:
		refs = make([]EnvRefStatus, 0, len(ps.KeyRefNames))
		labels := make([]string, 0, len(ps.KeyRefNames))
		for _, name := range ps.KeyRefNames {
			v, ok := lookupEnv(name)
			refs = append(refs, EnvRefStatus{
				Name:   name,
				EnvSet: ok && v != "",
			})
			labels = append(labels, "${"+name+"}")
		}
		return AuthKindEnvRef, strings.Join(labels, ", "), refs
	case configview.KeySourceCredentialStore:
		return AuthKindCredentialStore, credentialStoreLabel, nil
	case configview.KeySourceLiteral:
		return AuthKindLiteralRedacted, "Literal key (redacted)", nil
	default:
		if ps.HasKey {
			return AuthKindLiteralRedacted, "Literal key (redacted)", nil
		}
		if loopback {
			return AuthKindNone, "None (loopback)", nil
		}
		return AuthKindNone, "None", nil
	}
}

func projectRoleRoute(rb configview.RoleBinding, providers map[string]ProviderView) RoleRouteView {
	hops := make([]RouteHopView, 0, len(rb.Chain))
	for i, sel := range rb.Chain {
		sel = workbenchfmt.Selector(sel)
		prov, model := splitSelector(sel)
		pv, exists := providers[prov]
		reach := "unknown"
		remoteGrant := false
		if exists {
			switch {
			case !pv.Loopback && pv.Endpoint != "":
				reach = "remote_grant_required"
				remoteGrant = true
			case pv.OpsState == opsview.ReachOK:
				reach = "ok"
			case pv.OpsState == opsview.ReachUnreachable:
				reach = "unreachable"
			case pv.OpsState == opsview.StateNotObserved:
				reach = "not_observed"
			default:
				reach = "unknown"
			}
		}
		hops = append(hops, RouteHopView{
			Selector:            sel,
			Provider:            prov,
			BackendModel:        model,
			Reachability:        reach,
			IsFallback:          i > 0,
			RemoteGrantRequired: remoteGrant,
		})
	}

	var primary, primaryProv, primaryModel string
	var fallbacks []RouteHopView
	if len(hops) > 0 {
		primary = hops[0].Selector
		primaryProv = hops[0].Provider
		primaryModel = hops[0].BackendModel
		fallbacks = hops[1:]
	} else {
		fallbacks = []RouteHopView{}
	}

	health := computeRouteHealth(hops)
	return RoleRouteView{
		UseCase:               rb.UseCase,
		Role:                  rb.Role,
		Primary:               primary,
		PrimaryProvider:       primaryProv,
		PrimaryModel:          primaryModel,
		Fallbacks:             fallbacks,
		Chain:                 hops,
		Health:                health,
		HealthLabel:           routeHealthLabel(health),
		ConfigResolutionState: rb.ResolutionState,
		Source:                rb.Source,
	}
}

func computeRouteHealth(hops []RouteHopView) string {
	if len(hops) == 0 {
		return RouteHealthUnknown
	}
	primary := hops[0]
	switch primary.Reachability {
	case "ok":
		return RouteHealthPrimaryReachable
	case "remote_grant_required":
		return RouteHealthRemoteGrantRequired
	case "unreachable":
		for _, fb := range hops[1:] {
			if fb.Reachability == "ok" {
				return RouteHealthFallbackAvailable
			}
		}
		for _, fb := range hops[1:] {
			if fb.Reachability == "unreachable" {
				continue
			}
			if fb.Reachability == "remote_grant_required" {
				return RouteHealthRemoteGrantRequired
			}
			return RouteHealthUnknown
		}
		return RouteHealthBlocked
	default:
		return RouteHealthUnknown
	}
}

func routeHealthLabel(health string) string {
	switch health {
	case RouteHealthPrimaryReachable:
		return "Primary reachable"
	case RouteHealthFallbackAvailable:
		return "Fallback available"
	case RouteHealthBlocked:
		return "Blocked (unreachable)"
	case RouteHealthRemoteGrantRequired:
		return "Remote grant required"
	default:
		return "Unknown (not observed)"
	}
}

func projectDiagnostics(diags []configview.Diagnostic) []DiagnosticView {
	if len(diags) == 0 {
		return []DiagnosticView{}
	}
	out := make([]DiagnosticView, 0, len(diags))
	for _, d := range diags {
		out = append(out, DiagnosticView{Code: d.Code, Subject: workbenchfmt.Selector(d.Subject)})
	}
	return out
}

func splitSelector(sel string) (provider, model string) {
	p, m, ok := strings.Cut(sel, "/")
	if !ok {
		return "", sel
	}
	return p, m
}

func normalizeAPIFormat(apiFormat string) string {
	if apiFormat == "" {
		return "ollama"
	}
	return apiFormat
}

func normalizeEndpointKey(raw string) string {
	trimmed := strings.TrimSpace(raw)
	u, err := url.Parse(trimmed)
	if err != nil || u.Scheme == "" || u.Host == "" {
		return strings.ToLower(strings.TrimRight(trimmed, "/"))
	}
	var b strings.Builder
	b.WriteString(strings.ToLower(u.Scheme))
	b.WriteString("://")
	if u.User != nil {
		b.WriteString("auth@")
	}
	b.WriteString(strings.ToLower(u.Host))
	if path := strings.TrimRight(u.EscapedPath(), "/"); path != "" {
		b.WriteString(path)
	}
	if u.RawQuery != "" {
		b.WriteByte('?')
		b.WriteString(u.RawQuery)
	}
	if u.Fragment != "" {
		b.WriteByte('#')
		b.WriteString(u.EscapedFragment())
	}
	return b.String()
}

func isLoopbackEndpoint(raw string) bool {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.Host == "" {
		return false
	}
	host := strings.ToLower(u.Hostname())
	if host == "localhost" {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}
