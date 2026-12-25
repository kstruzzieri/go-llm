// provider/observed_evidence.go
//
// Host-callable recorder for passive real-run capability evidence, refusal
// flags, and per-account model_access claims (#741). Hosts (Golem, Firn's
// direct runtime, or any library caller) pass their materialized
// config.ProviderConfig via ObservedProviderConfig; this package derives the
// canonical endpoint, adapter, and delegates account HMAC computation to
// fingerprint.EvidenceStore so no account HMAC ever leaves fingerprint and no
// prompt or reply content is stored.
package provider

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"reflect"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/kstruzzieri/go-llm/fingerprint"
)

// observedRepeatWindow is the minimum interval between repeated positive
// observed capability answers or repeated "answered" model_access rows.
const observedRepeatWindow = 24 * time.Hour

// observedRunMu makes a completed run's throttle check and its append one step
// within a process. Without it, runs that finish together (dispatched child
// agents) each read "no row today" and each append one. Two processes sharing
// a store can still each append once; readers take the newest row and Prune
// compacts the rest.
//
// ponytail: one process-wide lock held across two short store calls; a
// store-level conditional append if recorders ever contend.
var observedRunMu sync.Mutex

// ObservedProviderConfig supplies the materialized provider connection settings
// from which RecordObservedRun derives the canonical endpoint, adapter, and
// account identity. config.ProviderConfig implements this interface directly so
// callers pass their materialized ProviderConfig without unpacking endpoints,
// adapters, keys, or account HMACs.
type ObservedProviderConfig interface {
	ObservedProviderEndpoint() (baseURL, apiFormat, apiKey string)
}

// ObservedRunOption configures optional behavior on RecordObservedRun.
type ObservedRunOption func(*observedRunOptions)

type observedRunOptions struct {
	now    func() time.Time
	digest string
}

// WithObservedNow overrides the clock used for observation timestamps,
// snapshot expiry evaluation, and daily throttling. A nil fn is ignored.
func WithObservedNow(fn func() time.Time) ObservedRunOption {
	return func(o *observedRunOptions) {
		if fn != nil {
			o.now = fn
		}
	}
}

// WithObservedDigest supplies the runtime content digest the model ran under
// (empty for name-only / openai-compat). A ModelRegistry reads evidence at the
// digest its runtime listing reports (ModelProfile.Digest, ModelInfo.Digest),
// so a host on native Ollama should pass that digest: rows filed under any
// other identity are never read for the model. When empty, RecordObservedRun
// falls back to the current listing snapshot's digest for the model, else "".
func WithObservedDigest(digest string) ObservedRunOption {
	return func(o *observedRunOptions) {
		o.digest = digest
	}
}

// RecordObservedRun records what a real chat run proved into store, deriving
// the canonical endpoint, adapter (ollama vs openai-compat), and account
// identity directly from providerConfig. It sends no network requests, never
// exports account HMACs, and never stores prompt or reply content.
//
// A nil store is a no-op returning nil.
//
// On a completed, usable reply (callErr == nil, finalResp != nil, Done &&
// !Partial, with content, thinking, tool calls, or reported usage tokens):
//   - Proves chat (always), stream (when req.Stream), tool_call (when
//     req.Stream, tools were offered, and every emitted tool call satisfies
//     the complete-tool-call contract), and sampling (when explicit sampling
//     options were sent).
//   - A plain reply to a request that offered tools appends chat/stream and
//     nothing for tool_call.
//   - Positive observations are throttled to at most one row per 24 hours per
//     capability, EXCEPT an answer that clears an active flag or supersedes a
//     newer probe answer is never throttled. The throttle holds across
//     concurrent calls in one process; two processes can each append once.
//   - Appends an "answered" model_access row for the credential's account
//     (skipped when the key still holds an unexpanded ${...} placeholder),
//     throttled to at most once per 24 hours only while the newest row is
//     already "answered" (always appended immediately when absent or "refused").
//
// On a refused request (callErr carrying HTTP 400 or 422):
//   - Immediately appends unthrottled run_refused flags (with HTTPStatus) on
//     the capabilities the request used (chat, stream, tool_call, thinking,
//     sampling). Never records a "no" and writes no model_access row.
//
// Incomplete/partial/errored streams and all other errors (including 401, 403,
// 404, 429, 5xx, transport failures, and cancellations) record nothing.
func RecordObservedRun(
	ctx context.Context,
	store fingerprint.EvidenceStore,
	providerConfig ObservedProviderConfig,
	model string,
	req ChatRequest,
	finalResp *ChatResponse,
	callErr error,
	opts ...ObservedRunOption,
) error {
	if store == nil {
		return nil
	}
	if ctx == nil {
		return errors.New("provider: record observed run: nil context")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if isNilObservedProviderConfig(providerConfig) {
		return errors.New("provider: record observed run: nil provider config")
	}
	if strings.TrimSpace(model) == "" || strings.ContainsRune(model, 0) {
		return errors.New("provider: record observed run: model is required")
	}

	o := observedRunOptions{now: time.Now}
	for _, opt := range opts {
		if opt != nil {
			opt(&o)
		}
	}
	if strings.ContainsRune(o.digest, 0) {
		return errors.New("provider: record observed run: digest holds a NUL")
	}

	baseURL, apiFormat, apiKey := providerConfig.ObservedProviderEndpoint()
	binding, err := EvidenceBindingFor(baseURL, apiFormat)
	if err != nil {
		return fmt.Errorf("provider: record observed run: %w", err)
	}

	now := o.now()
	observedAt := observedStoreMillis(now)
	unresolved := strings.Contains(apiKey, "${")

	if callErr != nil {
		return recordObservedError(ctx, store, binding, apiKey, unresolved, model, o.digest, req, callErr, now, observedAt)
	}
	if !usableObservedReply(finalResp) {
		return nil
	}
	observedRunMu.Lock()
	defer observedRunMu.Unlock()
	if err := ctx.Err(); err != nil { // the wait for the lock can outlast ctx
		return err
	}
	return recordObservedSuccess(ctx, store, binding, apiKey, unresolved, model, o.digest, req, *finalResp, now, observedAt)
}

func recordObservedError(
	ctx context.Context,
	store fingerprint.EvidenceStore,
	binding EvidenceBinding,
	apiKey string,
	unresolved bool,
	model, digest string,
	req ChatRequest,
	callErr error,
	now, observedAt time.Time,
) error {
	if errors.Is(callErr, context.Canceled) || errors.Is(callErr, context.DeadlineExceeded) ||
		errors.Is(callErr, ErrContentDenied) || errors.Is(callErr, ErrDestinationDenied) {
		return nil
	}
	status := probeFailureStatus(callErr)
	if status != http.StatusBadRequest && status != http.StatusUnprocessableEntity {
		return nil
	}

	if digest == "" && !unresolved {
		key := apiKey
		snap, err := store.ReadSnapshot(ctx, binding.Endpoint, binding.Adapter, &key, "", nil, now)
		if err != nil {
			if cerr := ctx.Err(); cerr != nil {
				return cerr
			}
			return fmt.Errorf("provider: record observed run: read snapshot: %w", err)
		}
		digest = observedListingDigest(snap.Listing, binding.Adapter, model)
	}

	caps := observedRefusalCapabilities(binding.Adapter, req)
	methodVersion := fingerprint.MethodVersion(fingerprint.MethodObservedRun)
	rows := make([]fingerprint.EvidenceRow, 0, len(caps))
	for _, capName := range caps {
		rows = append(rows, fingerprint.EvidenceRow{
			KeyVersion:    fingerprint.EvidenceKeyVersion,
			Endpoint:      binding.Endpoint,
			Adapter:       binding.Adapter,
			Model:         model,
			Digest:        digest,
			Capability:    capName,
			Source:        fingerprint.EvidenceSourceObserved,
			Kind:          fingerprint.EvidenceKindFlag,
			State:         fingerprint.CapProbeFlagged,
			Method:        fingerprint.MethodObservedRun,
			MethodVersion: methodVersion,
			Detail:        fingerprint.DetailRunRefused,
			HTTPStatus:    status,
			ObservedAt:    observedAt,
		})
	}
	if err := store.AppendEvidence(ctx, rows...); err != nil {
		if cerr := ctx.Err(); cerr != nil {
			return cerr
		}
		return fmt.Errorf("provider: record observed run: %w", err)
	}
	return nil
}

type observedPositive struct {
	capability string
	detail     string
}

func recordObservedSuccess(
	ctx context.Context,
	store fingerprint.EvidenceStore,
	binding EvidenceBinding,
	apiKey string,
	unresolved bool,
	model, digest string,
	req ChatRequest,
	finalResp ChatResponse,
	now, observedAt time.Time,
) error {
	var keyPtr *string
	if !unresolved {
		key := apiKey
		keyPtr = &key
	}
	spellings := EvidenceModelNames(binding.Adapter, model)
	snap, err := store.ReadSnapshot(ctx, binding.Endpoint, binding.Adapter, keyPtr, "", spellings, now)
	if err != nil {
		if cerr := ctx.Err(); cerr != nil {
			return cerr
		}
		return fmt.Errorf("provider: record observed run: read snapshot: %w", err)
	}

	if digest == "" && !unresolved {
		digest = observedListingDigest(snap.Listing, binding.Adapter, model)
	}

	readings := fingerprint.ReadCapabilities(snap.Rows, binding.Adapter, digest, now)
	proved := observedPositiveCapabilities(binding.Adapter, req, finalResp)
	methodVersion := fingerprint.MethodVersion(fingerprint.MethodObservedRun)

	var rows []fingerprint.EvidenceRow
	for _, p := range proved {
		if !shouldAppendObservedPositive(readings[p.capability], observedAt) {
			continue
		}
		row := fingerprint.EvidenceRow{
			KeyVersion:    fingerprint.EvidenceKeyVersion,
			Endpoint:      binding.Endpoint,
			Adapter:       binding.Adapter,
			Model:         model,
			Digest:        digest,
			Capability:    p.capability,
			Source:        fingerprint.EvidenceSourceObserved,
			Kind:          fingerprint.EvidenceKindAnswer,
			State:         fingerprint.CapProbeYes,
			Method:        fingerprint.MethodObservedRun,
			MethodVersion: methodVersion,
			Detail:        p.detail,
			ObservedAt:    observedAt,
		}
		freshUntil, expiresAt := fingerprint.ExpiryFor(row, 0)
		row.FreshUntil, row.ExpiresAt = observedStoreMillis(freshUntil), observedStoreMillis(expiresAt)
		rows = append(rows, row)
	}

	var access *fingerprint.ModelAccess
	if !unresolved && shouldAppendObservedAccess(snap.Access[model], observedAt) {
		access = &fingerprint.ModelAccess{
			Model:      model,
			State:      fingerprint.AccessAnswered,
			ObservedAt: observedAt,
		}
	}

	if len(rows) == 0 && access == nil {
		return nil
	}
	writeKey := apiKey
	if access == nil {
		writeKey = ""
	}
	if err := store.AppendCheckResult(ctx, binding.Endpoint, writeKey, model, rows, access); err != nil {
		if cerr := ctx.Err(); cerr != nil {
			return cerr
		}
		return fmt.Errorf("provider: record observed run: %w", err)
	}
	return nil
}

func isNilObservedProviderConfig(cfg ObservedProviderConfig) bool {
	if cfg == nil {
		return true
	}
	v := reflect.ValueOf(cfg)
	return v.Kind() == reflect.Pointer && v.IsNil()
}

func observedStoreMillis(t time.Time) time.Time {
	if t.IsZero() {
		return t
	}
	return time.UnixMilli(t.UnixMilli())
}

// usableObservedReply reports whether finalResp represents a completed, usable
// reply. Incomplete or partial streams (Done == false or Partial == true) and
// completely vacuous responses return false.
func usableObservedReply(finalResp *ChatResponse) bool {
	if finalResp == nil || !finalResp.Done || finalResp.Partial {
		return false
	}
	return finalResp.Content != "" ||
		finalResp.Thinking != "" ||
		len(finalResp.ToolCalls) > 0 ||
		finalResp.Usage.TotalTokens > 0 ||
		finalResp.Usage.PromptTokens > 0 ||
		finalResp.Usage.CompletionTokens > 0
}

func hasExplicitSamplingOptions(adapter string, opts ModelOptions) bool {
	if opts.Temperature != nil || opts.TopP != nil || opts.TopK != nil {
		return true
	}
	// openaicompat drops RepeatPenalty and never sends it on the wire; only
	// Ollama sends repeat_penalty.
	return adapter == fingerprint.AdapterOllama && opts.RepeatPenalty != nil
}

// observedRefusalCapabilities lists the capabilities exercised by req so a
// 400/422 refusal flags only what the request actually used. Non-streaming
// tool_call is omitted to stay symmetric with positive observations (and #735),
// preventing un-clearable tool_call flags on non-streaming hosts.
func observedRefusalCapabilities(adapter string, req ChatRequest) []string {
	caps := []string{"chat"}
	if req.Stream {
		caps = append(caps, "stream")
		if len(req.Tools) > 0 {
			caps = append(caps, capabilityToolCall)
		}
	}
	if thinkToggleActive(req.Options) {
		caps = append(caps, "thinking")
	}
	if hasExplicitSamplingOptions(adapter, req.Options) {
		caps = append(caps, "sampling")
	}
	return caps
}

// observedPositiveCapabilities lists the capabilities positively proved by a
// completed, usable reply under the #735 reply contract.
func observedPositiveCapabilities(adapter string, req ChatRequest, finalResp ChatResponse) []observedPositive {
	out := []observedPositive{{capability: "chat"}}
	if req.Stream {
		out = append(out, observedPositive{capability: "stream"})
	}
	if req.Stream && len(req.Tools) > 0 && allObservedToolCallsComplete(adapter, req.Tools, finalResp.ToolCalls) {
		out = append(out, observedPositive{capability: capabilityToolCall, detail: fingerprint.DetailToolCalled})
	}
	if thinkToggleActive(req.Options) && (finalResp.Thinking != "" || finalResp.Usage.ReasoningTokens > 0) {
		out = append(out, observedPositive{capability: "thinking"})
	}
	if hasExplicitSamplingOptions(adapter, req.Options) {
		out = append(out, observedPositive{capability: "sampling"})
	}
	return out
}

// allObservedToolCallsComplete applies the #735 complete-tool-call rule to a
// real run: at least one call emitted, every emitted call names an offered
// tool and carries valid JSON-object arguments, with strict ID and "function"
// type required on openai-compat (native Ollama /api/chat omits call IDs).
func allObservedToolCallsComplete(adapter string, tools []Tool, calls []ToolCall) bool {
	if len(calls) == 0 {
		return false
	}
	offered := make(map[string]bool, len(tools))
	for _, t := range tools {
		if t.Function.Name != "" {
			offered[t.Function.Name] = true
		}
	}
	for _, c := range calls {
		if c.Function.Name == "" || !offered[c.Function.Name] || !c.HasObjectArguments() {
			return false
		}
		if adapter == fingerprint.AdapterOpenAICompat {
			if c.ID == "" || c.Type != "function" {
				return false
			}
		} else if c.Type != "" && c.Type != "function" {
			return false
		}
	}
	return true
}

func shouldAppendObservedPositive(reading fingerprint.CapabilityReading, observedAt time.Time) bool {
	if reading.Flag != nil && !reading.Flag.ObservedAt.After(observedAt) {
		return true
	}
	if reading.Probe != nil && observedAt.After(reading.Probe.ObservedAt) &&
		(reading.Observed == nil || !reading.Observed.ObservedAt.After(reading.Probe.ObservedAt)) {
		return true
	}
	if reading.Observed == nil || reading.Observed.State != fingerprint.CapProbeYes {
		return true
	}
	return !observedAt.Before(reading.Observed.ObservedAt.Add(observedRepeatWindow))
}

func shouldAppendObservedAccess(latest *fingerprint.ModelAccess, observedAt time.Time) bool {
	if latest == nil || latest.State != fingerprint.AccessAnswered {
		return true
	}
	return !observedAt.Before(latest.ObservedAt.Add(observedRepeatWindow))
}

// observedListingDigest mirrors internal/evidencesel.ListingDigest: exact
// member digest first, else first matching Ollama alias spelling, else "".
func observedListingDigest(listing *fingerprint.ListingSnapshot, adapter, model string) string {
	if listing == nil {
		return ""
	}
	names := EvidenceModelNames(adapter, model)
	var aliasDigest string
	aliased := false
	for _, m := range listing.Members {
		if m.Model == model {
			return m.Digest
		}
		if !aliased && slices.Contains(names, m.Model) {
			aliasDigest, aliased = m.Digest, true
		}
	}
	return aliasDigest
}
