package agent

import (
	"context"
	"encoding/json"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"unicode"

	"github.com/kstruzzieri/go-llm/conversation"
)

// Exposure records whether a conversation must be treated as exposed.
// Strict runs also treat strong workspace detector hits as foreign (#820).
type Exposure = conversation.Exposure

type exposureKey struct{}

// exposureState is the one record a run tree shares; mu guards exp.
type exposureState struct {
	mu  sync.Mutex
	exp Exposure
}

// exposureRun is one run's node over the shared state. strict is sticky
// downward (this run's StrictApproval or its parent's strictness); exempt is
// this run's own StrictExempt and is never inherited (#584).
type exposureRun struct {
	state  *exposureState
	strict bool
	exempt []string
}

// newExposureRun joins the parent run's tracker found in ctx, or starts a
// fresh one, then folds in req's prior state. Exposure only grows: a nested
// run adds to its parent's record and never clears it.
func newExposureRun(ctx context.Context, req Request) (context.Context, *exposureRun) {
	r := &exposureRun{strict: req.StrictApproval, exempt: slices.Clone(req.StrictExempt)}
	if parent := exposureFrom(ctx); parent != nil {
		r.state = parent.state
		r.strict = r.strict || parent.strict
	} else {
		r.state = &exposureState{}
	}
	switch p := req.PriorExposure; {
	case p != nil && p.Recorded:
		r.merge(*p)
	case p != nil || len(req.History) > 0 || req.HistorySummary != "":
		r.merge(Exposure{Unknown: true, First: "history"})
	}
	if req.ForeignExposure != "" {
		r.admitForeign(req.ForeignExposure)
	}
	return context.WithValue(ctx, exposureKey{}, r), r
}

// exposureFrom returns the run's tracker, or nil outside a run.
func exposureFrom(ctx context.Context) *exposureRun {
	r, _ := ctx.Value(exposureKey{}).(*exposureRun)
	return r
}

func (r *exposureRun) merge(e Exposure) {
	s := r.state
	s.mu.Lock()
	defer s.mu.Unlock()
	if (e.Foreign || e.Unknown) && s.exp.First == "" {
		s.exp.First = conversation.BoundExposureFirst(e.First)
	}
	s.exp.Foreign = s.exp.Foreign || e.Foreign
	s.exp.Unknown = s.exp.Unknown || e.Unknown
}

// admit records a tool result of the given origin: OriginForeign sets
// Foreign, OriginUnknown sets Unknown, any other origin changes nothing.
func (r *exposureRun) admit(origin Origin, toolName string) {
	if r == nil {
		return
	}
	switch origin {
	case OriginForeign:
		r.merge(Exposure{Foreign: true, First: "tool:" + toolName})
	case OriginUnknown:
		r.merge(Exposure{Unknown: true, First: "tool:" + toolName})
	}
}

// admitWorkspace considers only tags on the observation being admitted.
// The cumulative risk report also includes arguments, earlier results and
// blocked content. None of those can establish a hit on this observation.
func (r *exposureRun) admitWorkspace(tags []Finding, tool string, args json.RawMessage) {
	if r == nil || !r.strict {
		return
	}
	for _, f := range tags {
		if !strongWorkspaceTag(f) {
			continue
		}
		// Never copy Detail, result text or the argument object into First.
		r.admitForeign("detector:" + f.Interceptor + " " + workspaceSource(tool, args))
		return
	}
}

// Measured detector/rule pairs only (docs/security/workspace-detector-rates.md).
func strongWorkspaceTag(f Finding) bool {
	if f.Origin != OriginWorkspace || (f.Target != TargetMessage && f.Target != TargetAlternative) {
		return false
	}
	switch f.Interceptor {
	case "typoglycemia":
		return f.Rule == "instruction_phrase" || f.Rule == "typoglycemia"
	case "encoding":
		return f.Rule == "base64_instruction" || f.Rule == "hex_instruction"
	}
	return false
}

// Only a successful read_file identifies one file. Search results, for
// example, can span files and their arguments can contain arbitrary text.
func workspaceSource(tool string, args json.RawMessage) string {
	if tool == "read_file" && len(args) != 0 {
		var read struct {
			Path string `json:"path"`
		}
		if json.Unmarshal(args, &read) == nil && filepath.IsLocal(read.Path) &&
			strings.IndexFunc(read.Path, func(r rune) bool { return !unicode.IsPrint(r) }) < 0 {
			return "path:" + filepath.ToSlash(filepath.Clean(read.Path))
		}
	}
	return "tool:" + tool
}

// admitForeign records content treated as foreign, labelled by first.
func (r *exposureRun) admitForeign(first string) {
	if r == nil {
		return
	}
	r.merge(Exposure{Foreign: true, First: first})
}

// snapshot returns a copy of the record. Recorded is always true: a run
// that tracked the conversation has a record, even a clean one.
func (r *exposureRun) snapshot() Exposure {
	if r == nil {
		return Exposure{}
	}
	r.state.mu.Lock()
	defer r.state.mu.Unlock()
	e := r.state.exp
	e.Recorded = true
	return e
}
