package probers

import (
	"bufio"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"

	"github.com/kstruzzieri/go-llm/fingerprint"
	"github.com/kstruzzieri/go-llm/internal/responsebound"
	"github.com/kstruzzieri/go-llm/provider"
)

// Compile-time check: the prober runs the streamed recipes.
var _ fingerprint.CapabilityProber = (*OpenAICompatProber)(nil)

// ErrToolsNotFound marks a 404 from a tools request. A gateway can lack a
// tool-capable route for an accessible model. The error retains the HTTP
// failure for callers that back off by status.
var ErrToolsNotFound = errors.New("fingerprint: tools request returned HTTP 404")

// ProbeCapabilities runs a streamed recipe, chat-stream or chat-stream-tools,
// and judges the reply by the recipe's contract. Every request is a bounded
// request (responsebound) under its own recipe timeout: a byte limit, no
// redirect, and a rejection whose body cannot be read is a failure.
//
// A completed stream (a final chunk and usage) proves chat and stream. For
// chat-stream-tools it also decides tool_call: yes when every emitted call
// meets completeToolCall, otherwise an inconclusive attempt with one of the
// Detail codes. A 400 or 422 on the first tools request sends a second without
// tool_choice; on the second it records request_rejected. A tools 404 returns
// ErrToolsNotFound without retrying. Other failures and caller cancellation
// return an error and no answers. No failure yields a no.
// result.Requests counts the requests sent, on failure too; a request the
// transport could not send while the call was still live (for example a
// refused connection) is not sent.
func (p *OpenAICompatProber) ProbeCapabilities(ctx context.Context, model string, req fingerprint.CapabilityProbeRequest) (fingerprint.CapabilityProbeResult, error) {
	if p == nil || p.prov == nil {
		return fingerprint.CapabilityProbeResult{}, fmt.Errorf("fingerprint: openaicompat probe %q: provider is required", model)
	}
	recipe, err := fingerprint.RecipeForRequest(req, fingerprint.AdapterOpenAICompat)
	if err != nil {
		return fingerprint.CapabilityProbeResult{}, fmt.Errorf("fingerprint: openaicompat probe %q: %w", model, err)
	}
	if model == "" {
		return fingerprint.CapabilityProbeResult{}, errors.New("fingerprint: openaicompat probe: model name is required")
	}
	wrap := func(err error) error {
		return fmt.Errorf("fingerprint: openaicompat %s probe %q: %w", recipe.Method, model, err)
	}
	tools := recipe.ToolName != ""
	result := fingerprint.CapabilityProbeResult{Method: recipe.Method}
	for i := range recipe.MaxRequests {
		// Checked again here so a caller who cancels just after a clean
		// rejection gets no second request.
		if err := ctx.Err(); err != nil {
			return result, wrap(err)
		}
		final, notSent, err := p.streamOnce(ctx, model, recipe, i == 0)
		// Requests counts what was sent, decided by what the transport
		// reported: a request it could not send while the call was still
		// live (for example a refused connection) was not sent. Without a report it counts, unless
		// this code can prove it never left: a body the client's content guard
		// refuses, or a destination denial from the guarded transport or gate,
		// which is a *DestinationDeniedError. A refused redirect also matches
		// ErrDestinationDenied but is not that type, and follows a request that
		// was sent, so it counts.
		var denied *provider.DestinationDeniedError
		if !notSent && !errors.Is(err, provider.ErrContentDenied) && !errors.As(err, &denied) {
			result.Requests++
		}
		if err == nil {
			p.observe(model, final.Usage)
			result.Answers = streamAnswers(final, recipe, i > 0)
			return result, nil
		}
		// The order of these checks is the contract.
		if ctxErr := ctx.Err(); ctxErr != nil {
			return result, wrap(ctxErr)
		}
		status, unreadable := streamRejection(err)
		if tools && status == http.StatusNotFound {
			return result, wrap(fmt.Errorf("%w: %w", ErrToolsNotFound, err))
		}
		if unreadable {
			return result, wrap(err)
		}
		if tools && (status == http.StatusBadRequest || status == http.StatusUnprocessableEntity) {
			continue
		}
		if errors.Is(err, bufio.ErrTooLong) {
			// One line over the reader's cap reads as one body over the limit.
			err = responsebound.ErrExceeded
		}
		return result, wrap(err)
	}
	// Only a tools recipe gets here: every request was rejected.
	result.Answers = []fingerprint.ProbeAnswer{toolAttempt(fingerprint.DetailRequestRejected)}
	return result, nil
}

// streamRejection reports the HTTP status and whether the rejection body
// was unreadable. A broken body precludes a retry but keeps its status.
func streamRejection(err error) (status int, unreadable bool) {
	var broken *responsebound.RejectionReadError
	if errors.As(err, &broken) {
		return broken.StatusCode, true
	}
	var hs interface{ HTTPStatusCode() int }
	if errors.As(err, &hs) {
		return hs.HTTPStatusCode(), false
	}
	return 0, false
}

// streamOnce sends one recipe request under its own timeout and returns the
// stream's final response (metadata, usage, finish reason and tool calls) and
// whether the transport could not send it while the call was live. Content
// and thinking deltas are discarded.
func (p *OpenAICompatProber) streamOnce(ctx context.Context, model string, recipe fingerprint.ProbeRecipe, first bool) (final provider.ChatResponse, notSent bool, err error) {
	ctx, sends := responsebound.TrackSends(responsebound.WithLimit(ctx, recipe.MaxResponseBytes))
	ctx, cancel := context.WithTimeout(ctx, cmp.Or(p.requestTimeout, recipe.RequestTimeout))
	defer cancel()
	req := provider.ChatRequest{
		Model:    model,
		Messages: []provider.ChatMessage{{Role: "user", Content: recipe.Message}},
		Options:  provider.ModelOptions{NumPredict: recipe.MaxOutputTokensPerRequest},
	}
	if recipe.ToolName != "" {
		req.Tools = []provider.Tool{{Type: "function", Function: provider.ToolFunction{
			Name: recipe.ToolName, Description: recipe.ToolDescription, Parameters: json.RawMessage(recipe.ToolParameters),
		}}}
		if first && recipe.RequiredToolChoiceFirst {
			req.ToolChoice = "required"
		}
	}
	send := p.streamChat
	if send == nil {
		send = p.prov.ChatStream
	}
	var done bool
	err = send(ctx, req, func(r provider.ChatResponse) error {
		if r.Done { // a partial final comes only with an error, which discards it
			final, done = r, true
		}
		return nil
	})
	if err == nil && !done {
		err = errors.New("stream ended without a final response")
	}
	// Read before the deferred cancel ends this request's context.
	return final, sends.NotSent(ctx), err
}

// streamAnswers classifies a completed stream. retried is true for the second
// request.
func streamAnswers(final provider.ChatResponse, recipe fingerprint.ProbeRecipe, retried bool) []fingerprint.ProbeAnswer {
	answers := []fingerprint.ProbeAnswer{probeYes("chat", ""), probeYes("stream", "")}
	if recipe.ToolName == "" {
		return answers
	}
	complete, misidentified := 0, false
	for _, c := range final.ToolCalls {
		if completeToolCall(c, recipe.ToolName) {
			complete++
		}
		if c.Function.Name != recipe.ToolName || c.ID == "" || c.Type != "function" {
			misidentified = true
		}
	}
	calls := len(final.ToolCalls)
	var tool fingerprint.ProbeAnswer
	switch {
	case calls > 0 && complete == calls:
		tool = probeYes("tool_call", fingerprint.DetailToolCalled)
	case misidentified || complete > 0:
		tool = toolAttempt(fingerprint.DetailToolCallInvalid)
	case final.Finish().Reason == provider.FinishLength:
		tool = toolAttempt(fingerprint.DetailCutOff)
	case calls > 0:
		tool = toolAttempt(fingerprint.DetailToolCallInvalid)
	case retried:
		tool = toolAttempt(fingerprint.DetailToolNotCalled)
	default:
		tool = toolAttempt(fingerprint.DetailToolIgnored)
	}
	return append(answers, tool)
}

func probeYes(capability, detail string) fingerprint.ProbeAnswer {
	return fingerprint.ProbeAnswer{
		Capability: capability, Source: fingerprint.EvidenceSourceProbe, Kind: fingerprint.EvidenceKindAnswer,
		State: fingerprint.CapProbeYes, Detail: detail,
	}
}

func toolAttempt(detail string) fingerprint.ProbeAnswer {
	return fingerprint.ProbeAnswer{
		Capability: "tool_call", Source: fingerprint.EvidenceSourceProbe, Kind: fingerprint.EvidenceKindAttempt,
		State: fingerprint.CapProbeInconclusive, Detail: detail, TTL: fingerprint.CapProbeInconclusiveTTL,
	}
}

// completeToolCall reports whether c meets the probe's certification rule:
// the expected name, a call ID, explicit function type, and object arguments.
func completeToolCall(c provider.ToolCall, expectedName string) bool {
	return c.Function.Name == expectedName && c.ID != "" && c.Type == "function" &&
		c.HasObjectArguments()
}
