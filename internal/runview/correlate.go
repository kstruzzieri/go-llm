package runview

import (
	"fmt"
	"time"

	"github.com/kstruzzieri/go-llm/internal/opsview"
)

const defaultOpsInterval = 2 * time.Second

type indexedOpsLoad struct {
	provider     string
	backendModel string
	configured   bool
	at           time.Time
	atRaw        string
}

type opsLoadKey struct {
	provider string
	model    string
}

// correlateOpsLoads overlays coincident Ops "loaded" transitions onto runs
// offline without asserting causal cold-load latency. Correlation is suppressed
// entirely when ops.TimingUncertain is true.
func correlateOpsLoads(tel *TelemetrySnapshot, ops opsview.Snapshot) {
	if len(tel.Runs) == 0 {
		return
	}
	if ops.TimingUncertain {
		for i := range tel.Runs {
			tel.Runs[i].CorrelationNote = "Cold-load correlation suppressed because Ops timing is uncertain."
		}
		return
	}

	backendKind := make(map[string]string, len(ops.Backends))
	for _, b := range ops.Backends {
		backendKind[b.ID] = b.Runtime.Kind
	}

	loadsByKey := make(map[opsLoadKey][]indexedOpsLoad)
	for _, m := range ops.Models {
		if m.Loads == nil || len(m.Loads.Transitions) == 0 {
			continue
		}
		norm := normalizeOpsModelName(backendKind[m.Provider], m.BackendModel)
		key := opsLoadKey{provider: m.Provider, model: norm}
		for _, tr := range m.Loads.Transitions {
			if tr.To != "loaded" {
				continue
			}
			ts, err := time.Parse(time.RFC3339Nano, tr.At)
			if err != nil {
				continue
			}
			loadsByKey[key] = append(loadsByKey[key], indexedOpsLoad{
				provider:     m.Provider,
				backendModel: m.BackendModel,
				configured:   m.Configured,
				at:           ts.UTC(),
				atRaw:        tr.At,
			})
		}
	}
	if len(loadsByKey) == 0 {
		return
	}

	opsInterval := time.Duration(ops.IntervalMs) * time.Millisecond
	if opsInterval <= 0 {
		opsInterval = defaultOpsInterval
	}

	for i := range tel.Runs {
		run := &tel.Runs[i]
		if run.StartedAt == nil {
			continue
		}
		runStart, err := time.Parse(time.RFC3339Nano, *run.StartedAt)
		if err != nil {
			continue
		}
		runStart = runStart.UTC()

		observed := make(map[loadTransition]bool)
		if run.TimingSource == TimingRecorded {
			for j := range run.Spans {
				sp := &run.Spans[j]
				if sp.Kind != "model_step" || sp.StartedAt == nil || sp.Provider == "" || sp.BackendModel == "" {
					continue
				}
				spanStart, serr := time.Parse(time.RFC3339Nano, *sp.StartedAt)
				if serr != nil {
					continue
				}
				spanStart = spanStart.UTC()
				spanEnd := spanStart.Add(time.Duration(sp.DurationMS*float64(time.Millisecond)) + opsInterval)
				key := opsLoadKey{
					provider: sp.Provider,
					model:    normalizeOpsModelName(backendKind[sp.Provider], sp.BackendModel),
				}
				if match, ok := trackCoincidentLoads(observed, key, loadsByKey[key], spanStart, spanEnd); ok {
					sp.CoincidentLoad = &CoincidentLoad{
						Provider:     match.provider,
						BackendModel: match.backendModel,
						Configured:   match.configured,
						At:           match.atRaw,
						Notice:       fmt.Sprintf("Coincident load observed by Ops at %s (poll window +%ds; not a measured cold-load duration).", match.atRaw, int(opsInterval.Seconds())),
					}
				}
			}
		} else {
			runEnd := runStart.Add(time.Duration(run.DurationMS*float64(time.Millisecond)) + opsInterval)
			matchedModel := map[opsLoadKey]bool{}
			for j := range run.Spans {
				sp := &run.Spans[j]
				if sp.Kind != "model_step" || sp.Provider == "" || sp.BackendModel == "" {
					continue
				}
				key := opsLoadKey{
					provider: sp.Provider,
					model:    normalizeOpsModelName(backendKind[sp.Provider], sp.BackendModel),
				}
				if matchedModel[key] {
					continue
				}
				if match, ok := trackCoincidentLoads(observed, key, loadsByKey[key], runStart, runEnd); ok {
					matchedModel[key] = true
					sp.CoincidentLoad = &CoincidentLoad{
						Provider:     match.provider,
						BackendModel: match.backendModel,
						Configured:   match.configured,
						At:           match.atRaw,
						Notice:       fmt.Sprintf("Coincident load observed by Ops during this run window at %s (estimated legacy timing; not a measured cold-load duration).", match.atRaw),
					}
				}
			}
		}
		run.ColdLoadEvents = len(observed)
	}
}

func normalizeOpsModelName(runtimeKind, model string) string {
	if runtimeKind == "ollama" {
		return opsview.NormalizeOllama(model)
	}
	return model
}

type loadTransition struct {
	key opsLoadKey
	at  time.Time
}

// Track every distinct observation while returning the first for the span annotation.
func trackCoincidentLoads(observed map[loadTransition]bool, key opsLoadKey, loads []indexedOpsLoad, start, end time.Time) (indexedOpsLoad, bool) {
	var first indexedOpsLoad
	found := false
	for _, item := range loads {
		if item.at.Before(start) || item.at.After(end) {
			continue
		}
		observed[loadTransition{key, item.at}] = true
		if !found {
			first, found = item, true
		}
	}
	return first, found
}
