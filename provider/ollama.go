// provider/ollama.go

package provider

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/kstruzzieri/go-llm/fingerprint"
	"github.com/kstruzzieri/go-llm/ollama"
	"golang.org/x/sync/singleflight"
)

// ---------------------------------------------------------------------------
// OllamaOption — functional options for OllamaProvider
// ---------------------------------------------------------------------------

// OllamaOption configures an OllamaProvider.
type OllamaOption func(*OllamaProvider)

// WithThinkMode sets the ThinkMode used when constructing per-request ThinkParsers.
func WithThinkMode(mode ThinkMode) OllamaOption {
	return func(p *OllamaProvider) {
		p.thinkMode = mode
	}
}

// WithThinkTags overrides the default think tag delimiters.
func WithThinkTags(tags ThinkTags) OllamaOption {
	return func(p *OllamaProvider) {
		p.thinkTags = tags
	}
}

// WithThinkBudget sets a budget constraint for thinking extraction.
func WithThinkBudget(budget *ThinkBudget) OllamaOption {
	return func(p *OllamaProvider) {
		p.thinkBudget = budget
	}
}

// WithProviderName overrides the registry identity returned by Name() and
// stamped on every response's Provider field. The default name is "ollama";
// supply a config-key instance name (e.g. "shared-ollama-vm") when
// registering multiple instances of the same backend kind.
//
// Panics if name is empty: an empty registry identity is a configuration
// bug that would otherwise produce a provider whose Registry.Register
// fails later with a less-actionable error. Fail fast at construction
// instead of silently keeping the default — caller has obviously passed
// a misconfigured value rather than meaning "use default" (in which case
// they would simply omit the option).
func WithProviderName(name string) OllamaOption {
	if name == "" {
		panic("provider: WithProviderName called with empty name; omit the option to use the default \"ollama\"")
	}
	return func(p *OllamaProvider) {
		p.name = name
	}
}

// ---------------------------------------------------------------------------
// OllamaProvider
// ---------------------------------------------------------------------------

// OllamaProvider implements the Provider interface by delegating to an
// ollama.Client. It adds think-tag extraction on chat responses (streaming
// and non-streaming) and graceful cancellation with partial results on all
// streaming methods.
type OllamaProvider struct {
	name        string
	client      *ollama.Client
	thinkMode   ThinkMode
	thinkTags   ThinkTags
	thinkBudget *ThinkBudget
	embedGroup  singleflight.Group
}

// NewOllamaProvider creates a Provider backed by the given ollama.Client.
// Options configure think-tag parsing and the registry identity. By default,
// ThinkAuto mode with standard <think></think> tags is used and Name() returns
// "ollama"; use WithProviderName to register additional instances.
func NewOllamaProvider(client *ollama.Client, opts ...OllamaOption) *OllamaProvider {
	p := &OllamaProvider{
		name:      "ollama",
		client:    client,
		thinkMode: ThinkAuto,
		thinkTags: DefaultThinkTags(),
	}
	for _, opt := range opts {
		opt(p)
	}
	return p
}

// thinkToggleActive reports whether a ThinkToggle parser should be active for
// the given options: explicit Think wins; a bare effort hint implies on.
// Mirrored in provider/openaicompat; keep the pair in sync.
func thinkToggleActive(opts ModelOptions) bool {
	if opts.Think != nil {
		return *opts.Think
	}
	return opts.ThinkEffort != ""
}

// effectiveThinkMode returns the parser mode for a chat request, honoring the
// per-request ParseThinkMode override before the provider-instance default.
// Mirrored in provider/openaicompat; keep the pair in sync.
func (p *OllamaProvider) effectiveThinkMode(req ChatRequest) ThinkMode {
	if req.ParseThinkMode != nil {
		return *req.ParseThinkMode
	}
	return p.thinkMode
}

// effectiveThinkTags returns the parser tags for a chat request, honoring the
// per-request ParseThinkTags override before the provider-instance default.
// Mirrored in provider/openaicompat; keep the pair in sync.
func (p *OllamaProvider) effectiveThinkTags(req ChatRequest) ThinkTags {
	if req.ParseThinkTags != nil {
		return *req.ParseThinkTags
	}
	return p.thinkTags
}

func (p *OllamaProvider) shouldExtractThinking(req ChatRequest) bool {
	switch p.effectiveThinkMode(req) {
	case ThinkNone:
		return false
	case ThinkToggle:
		return thinkToggleActive(req.Options)
	default:
		return true
	}
}

// Name returns the registry identity for this provider instance. Defaults to
// "ollama" unless WithProviderName overrode it; the value is also stamped on
// every response's Provider field so RouteOutcome attribution stays accurate
// when multiple instances of the same backend kind coexist.
func (p *OllamaProvider) Name() string {
	return p.name
}

// Capabilities returns the bitmask of features the Ollama backend supports.
func (p *OllamaProvider) Capabilities() Capability {
	return CapChat | CapGenerate | CapInsert | CapEmbed | CapStream | CapToolCall | CapThinking
}

// Health checks whether the Ollama server is reachable and responsive.
func (p *OllamaProvider) Health(ctx context.Context) error {
	if p.client.IsAvailable(ctx) {
		return nil
	}
	return fmt.Errorf("provider: ollama: server is not available")
}

// Models returns the list of models available from the Ollama server,
// enriched with detailed metadata from /api/show for each model.
func (p *OllamaProvider) Models(ctx context.Context) ([]ModelInfo, error) {
	oModels, err := p.client.ListModels(ctx)
	if err != nil {
		return nil, fmt.Errorf("provider: ollama: list models: %w", err)
	}

	if oModels == nil {
		return nil, nil // no listing key: not a listing (see Provider.Models)
	}

	models := make([]ModelInfo, len(oModels))
	for i, m := range oModels {
		// Fetch detailed info for each model.
		detail, showErr := p.client.ShowModel(ctx, m.Name)
		if showErr != nil {
			// Fallback: use basic info from list.
			models[i] = ModelInfo{
				Name:   m.Name,
				Digest: m.Digest,
			}
			continue
		}
		models[i] = ollamaModelInfo(detail)
		// /api/tags is where Ollama reports the digest; keep a show digest if
		// one is ever present.
		if models[i].Digest == "" {
			models[i].Digest = m.Digest
		}
	}
	return models, nil
}

// ModelInfo returns metadata for a single named model using /api/show.
func (p *OllamaProvider) ModelInfo(ctx context.Context, name string) (*ModelInfo, error) {
	detail, err := p.client.ShowModel(ctx, name)
	if err != nil {
		return nil, fmt.Errorf("provider: ollama: show model %q: %w", name, err)
	}
	info := ollamaModelInfo(detail)
	if info.Digest == "" {
		// Same digest Models reports for this model, so the two paths agree.
		listed, err := p.client.ListModels(ctx)
		if errors.Is(err, ErrRedirectRefused) {
			return nil, err
		}
		if err == nil {
			want := ollamaTaggedName(name)
			for _, m := range listed {
				if ollamaTaggedName(m.Name) == want {
					info.Digest = m.Digest
					break
				}
			}
		}
	}
	return &info, nil
}

// ollamaTaggedName spells a name with its tag, as Ollama reads it: no tag means
// :latest. A colon before the last slash is a registry port, not a tag.
func ollamaTaggedName(name string) string {
	if strings.LastIndex(name, ":") <= strings.LastIndex(name, "/") {
		return name + ":latest"
	}
	return name
}

// EvidenceModelNames returns the spellings under which evidence rows and
// listing members for model may be stored through adapter: for ollama the
// untagged and ":latest" forms when the tag is latest or absent (a colon
// before the last slash is a port, as in ollamaTaggedName), the name alone
// otherwise; for every other adapter, and for an empty name, the name alone.
// Tags are case-exact. Sorted, no duplicates, the requested spelling always
// included. Config lookups never use it: they stay exact-spelling, so a
// configured m and a listed m:latest are different selectors.
func EvidenceModelNames(adapter, model string) []string {
	if adapter == fingerprint.AdapterOllama && model != "" {
		// The untagged form is a strict prefix of the tagged one, so it sorts first.
		if tagged := ollamaTaggedName(model); strings.HasSuffix(tagged, ":latest") {
			return []string{strings.TrimSuffix(tagged, ":latest"), tagged}
		}
	}
	return []string{model}
}

func ollamaModelInfo(detail *ollama.ModelInfo) ModelInfo {
	if detail == nil {
		return ModelInfo{}
	}
	return ModelInfo{
		Name:          detail.Name,
		Family:        detail.Family,
		ParameterSize: detail.ParamSize,
		QuantLevel:    detail.QuantLevel,
		Template:      detail.Template,
		Capabilities:  detail.Capabilities,
		Digest:        detail.Digest,
	}
}

// ---------------------------------------------------------------------------
// Chat (non-streaming)
// ---------------------------------------------------------------------------

// Chat sends a non-streaming chat request, translating between provider and
// ollama types. The response content is processed through ExtractThinking to
// separate any reasoning from the final answer.
func (p *OllamaProvider) Chat(ctx context.Context, req ChatRequest) (*ChatResponse, error) {
	oReq := toOllamaChatRequest(req)
	oReq.Stream = false

	oResp, err := p.client.Chat(ctx, oReq)
	if err != nil {
		return nil, fmt.Errorf("provider: ollama: chat: %w", err)
	}

	// Ollama's separate message.thinking field, when present, is authoritative —
	// the server already split reasoning from the answer, so it is captured
	// unconditionally (independent of think mode, mirroring how reasoning tokens
	// are captured). Inline <think>-tag extraction remains the fallback for the
	// folded-into-content case, and still cleans Content either way.
	content := oResp.Message.Content
	thinking := oResp.Message.Thinking
	if p.shouldExtractThinking(req) {
		var inline string
		content, inline = ExtractThinking(oResp.Message.Content, p.effectiveThinkTags(req))
		if thinking == "" {
			thinking = inline
		}
	}

	return &ChatResponse{
		Model:        oResp.Model,
		Provider:     p.name,
		Content:      content,
		Thinking:     thinking,
		ToolCalls:    toProviderToolCalls(oResp.Message.ToolCalls),
		Done:         true,
		FinishReason: oResp.DoneReason,
		Usage: Usage{
			PromptTokens:     oResp.PromptEvalCount,
			CompletionTokens: oResp.EvalCount,
			TotalTokens:      oResp.PromptEvalCount + oResp.EvalCount,
		},
		Latency: LatencyInfo{
			LoadDuration:       time.Duration(oResp.LoadDuration),
			PromptEvalDuration: time.Duration(oResp.PromptEvalDuration),
			GenerationDuration: time.Duration(oResp.EvalDuration),
		},
	}, nil
}

// ---------------------------------------------------------------------------
// ChatStream (streaming with think-tag extraction)
// ---------------------------------------------------------------------------

// ChatStream sends a streaming chat request. Each chunk is processed through
// a per-request ThinkParser to separate reasoning from content in real time.
//
// If the context is cancelled after at least one chunk has been received, the
// parser is flushed and a final synthetic chunk with Partial=true and Done=true
// is emitted without replaying prior content deltas, then the context error is
// returned.
func (p *OllamaProvider) ChatStream(ctx context.Context, req ChatRequest, fn func(ChatResponse) error) error {
	if fn == nil {
		return fmt.Errorf("provider: ollama: chat stream: callback function is required")
	}

	oReq := toOllamaChatRequest(req)
	oReq.Stream = true

	// Build a per-request ThinkParser with callbacks that emit chunks.
	var lastModel string
	var lastToolCalls []ToolCall
	var lastUsage Usage
	var lastLatency LatencyInfo
	chunksReceived := 0
	var callbackErr error
	lastDone := false

	mode := p.effectiveThinkMode(req)
	parser := NewThinkParser(ThinkParserConfig{
		Mode: mode,
		Tags: p.effectiveThinkTags(req),
		OnThinking: func(s string) error {
			resp := ChatResponse{
				Model:    lastModel,
				Provider: p.name,
				Thinking: s,
			}
			if err := fn(resp); err != nil {
				callbackErr = err
				return err
			}
			return nil
		},
		OnContent: func(s string) error {
			resp := ChatResponse{
				Model:    lastModel,
				Provider: p.name,
				Content:  s,
			}
			if err := fn(resp); err != nil {
				callbackErr = err
				return err
			}
			return nil
		},
		Budget: p.thinkBudget,
	})
	if mode == ThinkToggle {
		parser.SetActive(thinkToggleActive(req.Options))
	}

	streamErr := p.client.ChatStream(ctx, oReq, func(oResp ollama.ChatResponse) error {
		chunksReceived++
		lastModel = oResp.Model

		if len(oResp.Message.ToolCalls) > 0 {
			lastToolCalls = toProviderToolCalls(oResp.Message.ToolCalls)
		}

		// Emit Ollama's separate reasoning field as a Thinking delta as it
		// arrives, independent of the inline-tag parser which only sees content.
		// Unlike the non-streaming path (native field takes precedence over
		// inline <think> tags), a stream can't reconcile the two mid-flight, so a
		// backend emitting both would surface both — harmless since backends use
		// one mechanism or the other.
		if oResp.Message.Thinking != "" {
			if err := fn(ChatResponse{Model: oResp.Model, Provider: p.name, Thinking: oResp.Message.Thinking}); err != nil {
				callbackErr = err
				return err
			}
		}

		// Feed content through the think parser.
		if oResp.Message.Content != "" {
			if err := parser.Process(oResp.Message.Content); err != nil {
				return err
			}
		}

		// On the final chunk, flush the parser and emit Done with usage/latency.
		if oResp.Done {
			lastDone = true
			lastUsage = Usage{
				PromptTokens:     oResp.PromptEvalCount,
				CompletionTokens: oResp.EvalCount,
				TotalTokens:      oResp.PromptEvalCount + oResp.EvalCount,
			}
			lastLatency = LatencyInfo{
				LoadDuration:       time.Duration(oResp.LoadDuration),
				PromptEvalDuration: time.Duration(oResp.PromptEvalDuration),
				GenerationDuration: time.Duration(oResp.EvalDuration),
			}

			if err := parser.Flush(); err != nil {
				return err
			}

			doneResp := ChatResponse{
				Model:        oResp.Model,
				Provider:     p.name,
				ToolCalls:    lastToolCalls,
				Done:         true,
				FinishReason: oResp.DoneReason,
				Usage:        lastUsage,
				Latency:      lastLatency,
			}
			return fn(doneResp)
		}

		// Emit tool calls as they arrive (separate from content/thinking).
		if len(oResp.Message.ToolCalls) > 0 {
			tcResp := ChatResponse{
				Model:     oResp.Model,
				Provider:  p.name,
				ToolCalls: toProviderToolCalls(oResp.Message.ToolCalls),
			}
			return fn(tcResp)
		}

		return nil
	})

	// Graceful cancellation: if context was cancelled after receiving chunks,
	// emit a partial result so consumers can use what was generated.
	if streamErr != nil && ctx.Err() != nil && chunksReceived > 0 && !lastDone {
		// Flush any remaining parser state.
		_ = parser.Flush()

		model := lastModel
		if model == "" {
			model = req.Model
		}

		partial := ChatResponse{
			Model:     model,
			Provider:  p.name,
			ToolCalls: lastToolCalls,
			Done:      true,
			Partial:   true,
			Usage:     lastUsage,
			Latency:   lastLatency,
		}
		// Best-effort delivery of partial result; ignore callback error.
		_ = fn(partial)
		return fmt.Errorf("provider: ollama: chat stream: %w", ctx.Err())
	}

	if streamErr != nil {
		if callbackErr != nil {
			return callbackErr // already has caller context; don't re-wrap
		}
		return fmt.Errorf("provider: ollama: chat stream: %w", streamErr)
	}
	return nil
}

// ---------------------------------------------------------------------------
// Generate (non-streaming)
// ---------------------------------------------------------------------------

// Generate sends a non-streaming text generation request, translating between
// provider and ollama types.
func (p *OllamaProvider) Generate(ctx context.Context, req GenerateRequest) (*GenerateResponse, error) {
	oReq := toOllamaGenerateRequest(req)
	oReq.Stream = false

	oResp, err := p.client.Generate(ctx, oReq)
	if err != nil {
		return nil, fmt.Errorf("provider: ollama: generate: %w", err)
	}

	return &GenerateResponse{
		Model:        oResp.Model,
		Provider:     p.name,
		Response:     oResp.Response,
		Done:         true,
		FinishReason: oResp.DoneReason,
		Usage: Usage{
			CompletionTokens: oResp.EvalCount,
		},
		Latency: LatencyInfo{
			GenerationDuration: time.Duration(oResp.EvalDuration),
		},
	}, nil
}

// ---------------------------------------------------------------------------
// GenerateStream (streaming with graceful cancellation)
// ---------------------------------------------------------------------------

// GenerateStream sends a streaming text generation request. Each chunk is
// forwarded to fn with the provider-level GenerateResponse type.
//
// If the context is cancelled after at least one chunk has been received, a
// final synthetic chunk with Partial=true and Done=true is emitted without
// replaying prior response deltas, then the context error is returned.
func (p *OllamaProvider) GenerateStream(ctx context.Context, req GenerateRequest, fn func(GenerateResponse) error) error {
	if fn == nil {
		return fmt.Errorf("provider: ollama: generate stream: callback function is required")
	}

	oReq := toOllamaGenerateRequest(req)
	oReq.Stream = true

	var lastModel string
	var lastUsage Usage
	var lastLatency LatencyInfo
	chunksReceived := 0
	lastDone := false
	var callbackErr error

	streamErr := p.client.GenerateStream(ctx, oReq, func(oResp ollama.GenerateResponse) error {
		chunksReceived++
		lastModel = oResp.Model

		var finishReason string
		if oResp.Done {
			lastDone = true
			finishReason = oResp.DoneReason
			lastUsage = Usage{
				CompletionTokens: oResp.EvalCount,
			}
			lastLatency = LatencyInfo{
				GenerationDuration: time.Duration(oResp.EvalDuration),
			}
		}

		resp := GenerateResponse{
			Model:        oResp.Model,
			Provider:     p.name,
			Response:     oResp.Response,
			Done:         oResp.Done,
			FinishReason: finishReason,
			Usage:        lastUsage,
			Latency:      lastLatency,
		}
		if err := fn(resp); err != nil {
			callbackErr = err
			return err
		}
		return nil
	})

	// Graceful cancellation: if context was cancelled after receiving chunks,
	// emit a partial result so consumers can use what was generated.
	if streamErr != nil && ctx.Err() != nil && chunksReceived > 0 && !lastDone {
		model := lastModel
		if model == "" {
			model = req.Model
		}
		partial := GenerateResponse{
			Model:    model,
			Provider: p.name,
			Done:     true,
			Partial:  true,
			Usage:    lastUsage,
			Latency:  lastLatency,
		}
		// Best-effort delivery of partial result; ignore callback error.
		_ = fn(partial)
		return fmt.Errorf("provider: ollama: generate stream: %w", ctx.Err())
	}

	if streamErr != nil {
		if callbackErr != nil {
			return callbackErr // already has caller context; don't re-wrap
		}
		return fmt.Errorf("provider: ollama: generate stream: %w", streamErr)
	}
	return nil
}

// ---------------------------------------------------------------------------
// Embed (with singleflight deduplication)
// ---------------------------------------------------------------------------

// Embed generates vector embeddings for the given input texts. Concurrent
// identical requests (same model and inputs) are deduplicated via singleflight
// to avoid redundant computation during batch RAG indexing.
func (p *OllamaProvider) Embed(ctx context.Context, req EmbedRequest) (*EmbedResponse, error) {
	if req.Model == "" {
		return nil, fmt.Errorf("provider: ollama: embed: model name is required")
	}
	if len(req.Input) == 0 {
		return nil, fmt.Errorf("provider: ollama: embed: at least one input text is required")
	}

	// Build singleflight key from model + hash of all inputs.
	key := embedKey(req.Model, req.Input)

	// Use DoChan so each caller respects its own context deadline.
	// singleflight.Do would block until the winner's request completes,
	// ignoring other callers' cancelled contexts.
	sharedCtx := context.WithoutCancel(ctx)
	ch := p.embedGroup.DoChan(key, func() (any, error) {
		embeddings := make([][]float64, len(req.Input))
		// Usage is the server's prompt_eval_count summed over inputs. One
		// omitted count makes the total unknown (0), never a partial sum.
		prompt, counted := 0, true
		for i, text := range req.Input {
			emb, n, embedErr := p.client.EmbedWithPromptCount(sharedCtx, req.Model, text)
			if embedErr != nil {
				return nil, fmt.Errorf("provider: ollama: embed: %w", embedErr)
			}
			embeddings[i] = emb
			prompt += n
			counted = counted && n > 0
		}
		if !counted {
			prompt = 0
		}
		return &EmbedResponse{
			Model:      req.Model,
			Provider:   p.name,
			Embeddings: embeddings,
			Usage: Usage{
				PromptTokens: prompt,
			},
		}, nil
	})

	select {
	case res := <-ch:
		if res.Err != nil {
			return nil, res.Err
		}
		// Defensive copy: singleflight shares the result pointer among all
		// callers. Copy the response so consumers cannot corrupt shared state.
		shared := res.Val.(*EmbedResponse)
		copied := *shared
		copied.Embeddings = make([][]float64, len(shared.Embeddings))
		for i, emb := range shared.Embeddings {
			copied.Embeddings[i] = make([]float64, len(emb))
			copy(copied.Embeddings[i], emb)
		}
		return &copied, nil
	case <-ctx.Done():
		return nil, fmt.Errorf("provider: ollama: embed: %w", ctx.Err())
	}
}

// embedKey builds a singleflight dedup key from the model name and input texts.
// Inputs are joined with a null byte separator to avoid collisions, then hashed
// with SHA-256 for a fixed-size key component.
func embedKey(model string, inputs []string) string {
	h := sha256.Sum256([]byte(strings.Join(inputs, "\x00")))
	return model + ":" + hex.EncodeToString(h[:])
}

// ---------------------------------------------------------------------------
// Type mapping helpers
// ---------------------------------------------------------------------------

// toOllamaChatRequest converts a provider ChatRequest to an ollama ChatRequest.
func toOllamaChatRequest(req ChatRequest) ollama.ChatRequest {
	msgs := make([]ollama.ChatMessage, len(req.Messages))
	for i, m := range req.Messages {
		msgs[i] = ollama.ChatMessage{
			Role:       m.Role,
			Content:    m.Content,
			ToolName:   m.ToolName,
			ToolCallID: m.ToolCallID,
			ToolCalls:  toOllamaToolCalls(m.ToolCalls),
		}
	}

	oReq := ollama.ChatRequest{
		Model:    req.Model,
		Messages: msgs,
		Stream:   req.Stream,
		Tools:    toOllamaTools(req.Tools),
	}
	if opts := toOllamaOptions(req.Options); opts != nil {
		oReq.Options = opts
	}
	// Wire the caller's think intent. Explicit Think wins; a bare effort
	// hint implies thinking on. nil + no effort leaves the field absent so
	// the request is byte-identical to pre-#220 behavior.
	if req.Options.Think != nil || req.Options.ThinkEffort != "" {
		on := thinkToggleActive(req.Options) // single source of think precedence
		oReq.Think = &on
	}
	return oReq
}

// toOllamaGenerateRequest converts a provider GenerateRequest to an ollama GenerateRequest.
func toOllamaGenerateRequest(req GenerateRequest) ollama.GenerateRequest {
	oReq := ollama.GenerateRequest{
		Model:  req.Model,
		Prompt: req.Prompt,
		System: req.System,
		Suffix: req.Suffix,
		Stream: req.Stream,
	}
	if opts := toOllamaOptions(req.Options); opts != nil {
		oReq.Options = opts
	}
	return oReq
}

// toOllamaOptions converts provider ModelOptions to ollama ModelOptions.
// Returns nil when all fields are zero-valued, matching ollama's omitempty behavior.
func toOllamaOptions(opts ModelOptions) *ollama.ModelOptions {
	o := &ollama.ModelOptions{
		NumPredict: opts.NumPredict,
		NumCtx:     opts.NumCtx,
		Stop:       opts.Stop,
	}
	if opts.Temperature != nil {
		o.Temperature = opts.Temperature
	}
	if opts.TopP != nil {
		o.TopP = opts.TopP
	}
	if opts.TopK != nil {
		o.TopK = opts.TopK
	}
	if opts.RepeatPenalty != nil {
		o.RepeatPenalty = *opts.RepeatPenalty
	}

	// Return nil only if no options were explicitly set.
	// Check the source pointer fields to distinguish "not set" from "set to zero".
	if opts.Temperature == nil && opts.TopP == nil && opts.TopK == nil && opts.RepeatPenalty == nil &&
		opts.NumPredict == 0 && opts.NumCtx == 0 && len(opts.Stop) == 0 {
		return nil
	}
	return o
}

// toOllamaTools converts provider Tools to ollama Tools.
func toOllamaTools(tools []Tool) []ollama.Tool {
	if len(tools) == 0 {
		return nil
	}
	result := make([]ollama.Tool, len(tools))
	for i, t := range tools {
		result[i] = ollama.Tool{
			Type: t.Type,
			Function: ollama.ToolFunction{
				Name:        t.Function.Name,
				Description: t.Function.Description,
				Parameters:  t.Function.Parameters,
			},
		}
	}
	return result
}

// toOllamaToolCalls converts provider ToolCalls to ollama ToolCalls.
// The provider uses json.RawMessage for arguments while ollama uses map[string]any,
// so a JSON unmarshal is performed for each call.
func toOllamaToolCalls(calls []ToolCall) []ollama.ToolCall {
	if len(calls) == 0 {
		return nil
	}
	result := make([]ollama.ToolCall, len(calls))
	for i, c := range calls {
		var args map[string]any
		if len(c.Function.Arguments) > 0 {
			// Best-effort unmarshal; nil on failure.
			_ = json.Unmarshal(c.Function.Arguments, &args)
		}
		result[i] = ollama.ToolCall{
			ID:   c.ID,
			Type: c.Type,
			Function: ollama.ToolCallFunction{
				Index:     c.Function.Index,
				Name:      c.Function.Name,
				Arguments: args,
			},
		}
	}
	return result
}

// toProviderToolCalls converts ollama ToolCalls to provider ToolCalls.
// The ollama package uses map[string]any for arguments while the provider uses
// json.RawMessage, so a JSON marshal is performed for each call.
func toProviderToolCalls(calls []ollama.ToolCall) []ToolCall {
	if len(calls) == 0 {
		return nil
	}
	result := make([]ToolCall, len(calls))
	for i, c := range calls {
		var args json.RawMessage
		if c.Function.Arguments != nil {
			// Best-effort marshal; nil on failure.
			args, _ = json.Marshal(c.Function.Arguments)
		}
		result[i] = ToolCall{
			ID:   c.ID,
			Type: c.Type,
			Function: ToolCallFunction{
				Index:     c.Function.Index,
				Name:      c.Function.Name,
				Arguments: args,
			},
		}
	}
	return result
}

// PullModel downloads a model via the underlying Ollama client, satisfying the
// optional ModelPuller capability. fn receives progress updates; pass nil to
// ignore progress.
func (p *OllamaProvider) PullModel(ctx context.Context, name string, fn func(status string, completed, total int64)) error {
	return p.client.PullModel(ctx, name, fn)
}

// Compile-time check: OllamaProvider implements ModelPuller.
var _ ModelPuller = (*OllamaProvider)(nil)
