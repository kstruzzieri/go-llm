package configproj

import (
	"context"
	"strings"

	"github.com/kstruzzieri/go-llm/config"
	"github.com/kstruzzieri/go-llm/configview"
	"github.com/kstruzzieri/go-llm/internal/workbenchfmt"
	"github.com/kstruzzieri/go-llm/profiles"
)

// syntheticPresencePlaceholder satisfies config's ${ENV_VAR} expansion when
// parsing inactive catalog profiles so unset variables never break browsing
// and real host secrets never enter inactive Document memory.
const syntheticPresencePlaceholder = "golem-workbench-env-ref-placeholder"

func syntheticPresenceLookup(_ string) (string, bool) {
	return syntheticPresencePlaceholder, true
}

func buildProfileCatalog(
	ctx context.Context,
	storeRoot string,
	active ActiveConfig,
	opsIdx opsBackendIndex,
	lookupEnv func(string) (string, bool),
) ProfileCatalog {
	catalog := ProfileCatalog{
		Profiles: []ProfileView{active.Profile},
	}

	docOpts := config.DocumentOptions{LookupEnv: syntheticPresenceLookup}
	var store *profiles.Store
	var err error
	if storeRoot != "" {
		store = profiles.NewStoreWithOptions(storeRoot, docOpts)
	} else {
		store, err = profiles.DefaultStoreWithOptions(docOpts)
		if err != nil {
			catalog.StoreDiagnostic = &DiagnosticView{Code: string(profiles.CodeIO)}
			store = profiles.NewStoreWithOptions("", docOpts)
		}
	}

	infos, listErr := store.List(ctx)
	if listErr != nil {
		code := profiles.CodeOf(listErr)
		if code == "" {
			code = profiles.CodeIO
		}
		catalog.StoreDiagnostic = &DiagnosticView{Code: string(code)}
		// Preserve embedded curated profiles even when <root>/profiles is unsafe
		// (CodeStoreUnsafe) or unreadable.
		curatedStore := profiles.NewStoreWithOptions("", docOpts)
		if curatedInfos, cerr := curatedStore.List(ctx); cerr == nil {
			infos = curatedInfos
			store = curatedStore
		}
	} else if catalog.StoreDiagnostic == nil {
		activeID, activeErr := store.Active(ctx)
		if activeErr != nil {
			catalog.ActiveProfileDiagnostic = boundedProfileError(activeErr)
		} else if activeID != "" {
			catalog.ActiveProfileID = string(activeID)
		}
	}

	userCount := 0
	for _, info := range infos {
		if !info.Curated {
			if userCount >= maxUserProfiles {
				catalog.ProfilesTruncated = true
				continue
			}
			userCount++
		}
		catalog.Profiles = append(catalog.Profiles, loadCatalogProfile(ctx, store, info, opsIdx, lookupEnv))
	}

	return catalog
}

func loadCatalogProfile(
	ctx context.Context,
	store *profiles.Store,
	info profiles.Info,
	opsIdx opsBackendIndex,
	lookupEnv func(string) (string, bool),
) ProfileView {
	provenance := ProvenanceUser
	if info.Curated {
		provenance = ProvenanceCurated
	}
	label := profileLabel(info.ID)

	doc, err := store.Load(ctx, info.ID)
	if err != nil {
		return ProfileView{
			ID:          string(info.ID),
			Label:       label,
			Provenance:  provenance,
			Description: info.Description,
			LoadError:   boundedProfileError(err),
			Providers:   []ProviderView{},
			Roles:       []RoleRouteView{},
			Models:      []configview.ModelSummary{},
		}
	}

	prof, _ := projectDocumentProfile(
		string(info.ID),
		label,
		provenance,
		info.Description,
		doc,
		false,
		opsIdx,
		lookupEnv,
	)
	return prof
}

func boundedProfileError(err error) *DiagnosticView {
	if d, ok := config.DiagnosticOf(err); ok {
		return &DiagnosticView{Code: string(d.Code), Subject: workbenchfmt.Selector(d.Subject)}
	}
	switch code := profiles.CodeOf(err); code {
	case profiles.CodeStoreUnsafe,
		profiles.CodeConfigInvalid,
		profiles.CodeNotFound,
		profiles.CodeIO,
		profiles.CodeInvalidID:
		return &DiagnosticView{Code: string(code)}
	default:
		return &DiagnosticView{Code: string(profiles.CodeIO)}
	}
}

func profileLabel(id profiles.ID) string {
	s := string(id)
	if _, slug, ok := strings.Cut(s, "/"); ok && slug != "" {
		return slug
	}
	return s
}
