package golem

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/kstruzzieri/go-llm/agent"
	agenttools "github.com/kstruzzieri/go-llm/agent/tools"
	"github.com/kstruzzieri/go-llm/conversation"
	"github.com/kstruzzieri/go-llm/internal/datadir"
	"github.com/kstruzzieri/go-llm/internal/pathguard"
	"github.com/kstruzzieri/go-llm/memory"
	"github.com/kstruzzieri/go-llm/provider"
)

const (
	memorySearchRedactedMarker    = "memory_search result omitted from session history"
	agentMemoryRedactedMarker     = "agent memory tool result omitted from session history"
	agentMemoryArgsRedactedMarker = `{"redacted":"agent memory arguments omitted from session history"}`
)

type threadStore struct {
	db    *sql.DB
	path  string
	store SessionStore
}

type threadState struct {
	conversation conversation.Conversation
	projected    bool // this run's request came from a HistoryProjection
}

func canonicalRoot(root string) (string, error) {
	if root == "" {
		return "", fmt.Errorf("golem: root is required")
	}
	abs, err := filepath.Abs(root)
	if err != nil {
		return "", fmt.Errorf("golem: resolve root: %w", err)
	}
	canonical, err := filepath.EvalSymlinks(abs)
	if err != nil {
		return "", fmt.Errorf("golem: canonicalize root %q: %w", abs, err)
	}
	info, err := os.Stat(canonical)
	if err != nil {
		return "", fmt.Errorf("golem: stat root %q: %w", canonical, err)
	}
	if !info.IsDir() {
		return "", fmt.Errorf("golem: root %q is not a directory", canonical)
	}
	return canonical, nil
}

func (r *Runtime) loadThread(ctx context.Context, id string) (*threadState, error) {
	store, err := r.threadStore(ctx)
	if err != nil {
		return nil, err
	}
	conv, err := store.store.Load(ctx, id)
	if err != nil {
		if errors.Is(err, conversation.ErrNotFound) {
			return &threadState{conversation: conversation.Conversation{ID: id}}, nil
		}
		return nil, fmt.Errorf("golem: load thread %q: %w", id, err)
	}
	if conv == nil || conv.ID != id {
		return nil, fmt.Errorf("golem: load thread %q: session store returned invalid conversation", id)
	}
	return &threadState{conversation: *conv}, nil
}

func (s *threadState) history() []provider.ChatMessage {
	history := make([]provider.ChatMessage, 0, len(s.conversation.Messages))
	for _, message := range s.conversation.Messages {
		if replayed(message) {
			history = append(history, provider.ChatMessage{Role: message.Role, Content: message.Content})
		}
	}
	return history
}

// replayed reports whether history sends message back to the model: only
// user and assistant text. Tool results and tool-call frames stay stored but
// are never replayed across turns.
func replayed(message conversation.Message) bool {
	return (message.Role == "user" || message.Role == "assistant") && message.Content != ""
}

// visibleCost prices a message at the tokens history replays for it, so
// compression counts what the model will actually see rather than what is
// merely stored.
func visibleCost(estimate conversation.TokenEstimator) func(conversation.Message) int {
	return func(message conversation.Message) int {
		if !replayed(message) {
			return 0
		}
		return estimate(message.Content)
	}
}

// priorExposure is the record the next turn starts from, as a copy. A recorded
// value stands even for an empty conversation. Only the exact zero Exposure on
// an empty conversation (no messages, no summary) is a clean start; any other
// unrecorded value, or an unrecorded one on any history, stays unrecorded,
// which the agent reads as unknown.
func (s *threadState) priorExposure() *agent.Exposure {
	e := s.conversation.Exposure
	if e == (agent.Exposure{}) && len(s.conversation.Messages) == 0 && s.conversation.DurableSummary == nil {
		e = agent.Exposure{Recorded: true}
	}
	return &e
}

// ThreadExposure returns the exposure record the next turn on threadID would
// start from: the stored record, a clean record for a well-formed ID with no
// stored conversation (no conversation is inserted), or an unrecorded record
// (which reads as exposed) for a conversation saved without one. It never
// writes a conversation row, reserves the thread, or needs compression, but on
// a runtime with no SessionStore it opens the default session database on first
// use, creating and migrating the file if absent, as CompactThread does. An
// empty or over-long ID returns ErrInvalidRequest and a closed runtime
// ErrClosed; on any error the zero Exposure, which reads as exposed, is
// returned. Close cancels a call in flight, which then returns the context
// error, and waits for it.
func (r *Runtime) ThreadExposure(ctx context.Context, threadID string) (agent.Exposure, error) {
	if threadID == "" || len(threadID) > maxCorrelationIDBytes {
		return agent.Exposure{}, fmt.Errorf("%w: thread ID must contain 1 to %d bytes", ErrInvalidRequest, maxCorrelationIDBytes)
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	reader := &activeRun{cancel: cancel}
	r.mu.Lock()
	if r.closed {
		r.mu.Unlock()
		return agent.Exposure{}, ErrClosed
	}
	r.readers[reader] = struct{}{}
	r.wg.Add(1)
	r.mu.Unlock()
	defer func() {
		r.mu.Lock()
		delete(r.readers, reader)
		r.mu.Unlock()
		r.wg.Done()
	}()
	state, err := r.loadThread(ctx, threadID)
	if err != nil {
		return agent.Exposure{}, err
	}
	return *state.priorExposure(), nil
}

func (s *threadState) summary() string {
	if s.conversation.DurableSummary == nil {
		return ""
	}
	return s.conversation.DurableSummary.Content
}

// CompactThread summarizes stored history to the existing retention floor and
// atomically saves an actual change. An active turn or compaction on threadID
// returns ErrRunConflict; disabled compression returns ErrCompressionUnavailable.
// The caller context and Close cancel work. Save returning nil determines
// success, even if cancellation races afterward. On an error after loading,
// the report retains the before estimate with Changed false; before loading it
// is zero. An unchanged result may still incur a model request to consolidate
// an existing summary. With compression enabled, a well-formed missing thread ID
// returns a zero, unchanged report and nil error without inserting a conversation.
func (r *Runtime) CompactThread(ctx context.Context, threadID string) (CompactionReport, error) {
	var report CompactionReport
	if threadID == "" || len(threadID) > maxCorrelationIDBytes {
		return report, fmt.Errorf("%w: thread ID must contain 1 to %d bytes", ErrInvalidRequest, maxCorrelationIDBytes)
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	r.mu.Lock()
	if r.closed {
		r.mu.Unlock()
		return report, ErrClosed
	}
	if !r.compress || r.summarizer == nil {
		r.mu.Unlock()
		return report, ErrCompressionUnavailable
	}
	if _, busy := r.activeThreads[threadID]; busy {
		r.mu.Unlock()
		return report, fmt.Errorf("%w: thread %q is active", ErrRunConflict, threadID)
	}
	r.activeThreads[threadID] = &activeRun{cancel: cancel}
	// Reservation is the linearization point for compaction too: the budget
	// this compaction runs under is fixed here, with the reservation (#376).
	snap := r.snap
	r.wg.Add(1)
	r.mu.Unlock()
	defer func() {
		r.mu.Lock()
		delete(r.activeThreads, threadID)
		r.mu.Unlock()
		r.wg.Done()
	}()
	if err := ctx.Err(); err != nil {
		return report, fmt.Errorf("golem: compact thread %q: %w", threadID, err)
	}
	state, err := r.loadThread(ctx, threadID)
	if err != nil {
		return report, err
	}
	report.TokensBefore = estimateStoredHistory(state.conversation)
	report.TokensAfter = report.TokensBefore
	if err := ctx.Err(); err != nil {
		return report, fmt.Errorf("golem: compact thread %q: %w", threadID, err)
	}
	candidate, changed, err := r.compressConversation(ctx, snap.budget, state.conversation, true)
	if err != nil {
		return report, fmt.Errorf("golem: compact thread %q: %w", threadID, err)
	}
	if err := ctx.Err(); err != nil {
		return report, fmt.Errorf("golem: compact thread %q: %w", threadID, err)
	}
	if !changed {
		return report, nil
	}
	store, err := r.threadStore(ctx)
	if err != nil {
		return report, err
	}
	if err := ctx.Err(); err != nil {
		return report, fmt.Errorf("golem: compact thread %q: %w", threadID, err)
	}
	if _, err := store.store.Save(ctx, candidate); err != nil {
		return report, fmt.Errorf("%w: compact thread %q: %w", ErrSessionPersistence, threadID, err)
	}
	r.secureThreadStore(store)
	report.TokensAfter = estimateStoredHistory(candidate)
	report.Changed = true
	return report, nil
}

// saveThreadExposure persists the merged exposure record onto the thread
// without appending any turn messages (used when Turn.RetainForeignExposure is
// set and a turn fails, is canceled, or ends without a final answer) (#943).
// It runs with context.WithoutCancel so cancellation cannot drop the exposure
// record, and retries once on a CAS conflict to preserve concurrent updates.
func (r *Runtime) saveThreadExposure(ctx context.Context, state *threadState, foreignLabel string, runExp agent.Exposure) error {
	persistCtx := context.WithoutCancel(ctx)
	store, err := r.threadStore(persistCtx)
	if err != nil {
		return err
	}
	current := state.conversation
	for attempt := range 2 {
		prior := (&threadState{conversation: current}).priorExposure()
		merged := mergeRetainedExposure(*prior, runExp, foreignLabel)
		if current.Exposure == merged && current.Revision > 0 {
			state.conversation = current
			return nil
		}
		candidate := current
		candidate.Exposure = merged
		revision, err := store.store.Save(persistCtx, candidate)
		if err == nil {
			candidate.Revision = revision
			state.conversation = candidate
			r.secureThreadStore(store)
			return nil
		}
		if !errors.Is(err, conversation.ErrConflict) || attempt == 1 {
			return fmt.Errorf("golem: save thread exposure %q: %w", candidate.ID, err)
		}
		reloaded, lerr := r.loadThread(persistCtx, current.ID)
		if lerr != nil {
			return fmt.Errorf("golem: reload thread exposure %q: %w", candidate.ID, lerr)
		}
		current = reloaded.conversation
	}
	return nil
}

func mergeRetainedExposure(prior, runExp agent.Exposure, foreignLabel string) agent.Exposure {
	merged := agent.Exposure{Recorded: true}
	apply := func(e agent.Exposure) {
		if (e.Foreign || e.Unknown) && merged.First == "" {
			merged.First = conversation.BoundExposureFirst(e.First)
		}
		merged.Foreign = merged.Foreign || e.Foreign
		merged.Unknown = merged.Unknown || e.Unknown
	}
	if prior.Recorded {
		apply(prior)
	} else {
		apply(agent.Exposure{Unknown: true, First: "history"})
	}
	if runExp.Recorded {
		apply(runExp)
	}
	if foreignLabel != "" {
		apply(agent.Exposure{Foreign: true, First: foreignLabel})
	}
	return merged
}

// saveThread persists one completed turn and then compresses it against
// budget — the budget the turn reserved, never a later publication (#376). A
// turn with a HistoryProjection is saved without compression.
func (r *Runtime) saveThread(ctx context.Context, active *activeRun, budget agent.Budget, state *threadState, userMessage string, result agent.Result) error {
	messages, err := resultMessages(userMessage, result)
	if err != nil {
		return err
	}
	candidate := state.conversation
	candidate.Messages = append(append([]conversation.Message(nil), candidate.Messages...), messages...)
	candidate.Title = threadTitle(candidate.Messages)
	candidate.Exposure = result.Exposure

	if r.commitTerminal(active, ctx, "run.finished") == "run.canceled" {
		return ctx.Err()
	}
	// Cancellation loses once finalization is claimed; otherwise a successful
	// save could still be reported as canceled and be duplicated on retry.
	persistCtx := context.WithoutCancel(ctx)
	store, err := r.threadStore(persistCtx)
	if err != nil {
		return err
	}
	revision, err := store.store.Save(persistCtx, candidate)
	if err != nil {
		return fmt.Errorf("golem: save thread %q: %w", candidate.ID, err)
	}
	candidate.Revision = revision
	state.conversation = candidate
	// The turn is durable from here. Hardening and compression failures are
	// warnings, not run failures: reporting a failure for a committed turn
	// invites a consumer retry that would duplicate it.
	r.secureThreadStore(store)
	if !r.compress || state.projected {
		return nil
	}
	compacted, changed, err := r.compressConversation(ctx, budget, candidate, false)
	if err != nil {
		r.reportCompressionWarning(candidate.ID, err, false)
		return nil
	}
	if !changed {
		return nil
	}
	revision, err = store.store.Save(ctx, compacted)
	if err != nil {
		r.reportCompressionWarning(candidate.ID, fmt.Errorf("save compressed conversation: %w", err), true)
		return nil
	}
	compacted.Revision = revision
	state.conversation = compacted
	r.secureThreadStore(store)
	return nil
}

func (r *Runtime) secureThreadStore(store *threadStore) {
	if store.db == nil {
		return
	}
	if err := memory.SecureResolvedDBFiles(store.path); err != nil {
		r.reportWarning(&SessionHardeningWarning{Err: fmt.Errorf("golem: secure session database: %w", err)})
	}
}

// CompressionWarning is the warning Options.OnWarning receives when a saved
// turn's conversation could not be compressed, or its compressed form could
// not be saved. The turn itself stays saved. Error returns Err's text, the
// warning's text before this type existed. Unwrap returns Err itself, so every
// errors.Is and errors.As match the warning had through Err still holds.
type CompressionWarning struct {
	// Err is the cause, wrapped with the thread it concerns.
	Err error
	// Saving reports that compressing succeeded and saving the compressed
	// conversation failed.
	Saving bool
}

// Error returns Err's text.
func (w *CompressionWarning) Error() string { return w.Err.Error() }

// Unwrap returns Err.
func (w *CompressionWarning) Unwrap() error { return w.Err }

// SessionHardeningWarning is the warning Options.OnWarning receives when the
// session database files could not be restricted to their owner. Error returns
// Err's text and Unwrap returns Err, as for CompressionWarning.
type SessionHardeningWarning struct {
	// Err is the cause.
	Err error
}

// Error returns Err's text.
func (w *SessionHardeningWarning) Error() string { return w.Err.Error() }

// Unwrap returns Err.
func (w *SessionHardeningWarning) Unwrap() error { return w.Err }

func (r *Runtime) reportWarning(err error) {
	if r.onWarning != nil {
		r.onWarning(err)
	}
}

func (r *Runtime) reportCompressionWarning(threadID string, err error, saving bool) {
	r.reportWarning(&CompressionWarning{Err: fmt.Errorf("golem: compress thread %q: %w", threadID, err), Saving: saving})
}

// compressConversation compresses current against budget, which the caller
// captured when it reserved the thread. It must never reread runtime
// configuration: a publication landing mid-compression would otherwise split
// one operation across two budgets (#376).
func (r *Runtime) compressConversation(ctx context.Context, budget agent.Budget, current conversation.Conversation, force bool) (conversation.Conversation, bool, error) {
	estimate := conversation.CharRatioEstimator(4.0)
	maxHistoryTokens := budget.InputCeiling
	if maxHistoryTokens <= 0 {
		maxHistoryTokens = agent.DefaultInputCeiling
	}
	maxHistoryTokens /= 2
	if !force && estimateStoredHistory(current) <= maxHistoryTokens {
		return current, false, nil
	}
	// Evict to half the trigger, not to the trigger. The summary is
	// messages[0] of every request, so each rewrite busts the provider's prompt
	// cache; fitting just under the trigger would put the next turn back over
	// it. The gap buys several quiet turns between rewrites.
	lowWater := maxHistoryTokens / 2
	// The model's output allowance excludes the rendered envelope and quoting.
	// Reserve the envelope up front and account for actual output below, since
	// escaping (or a custom summarizer) can exceed the anticipated content cost.
	reserve := max(agent.DefaultSummaryOutputReserve+estimate(agent.DurableSummaryPrompt("")),
		estimate(agent.DurableSummaryPrompt(strings.TrimSpace(currentSummary(current)))))
	fold := summarizeReplayed(r.summarizer)
	input, summarize := current, fold
	var compacted conversation.Conversation
	for {
		maxRawTokens := max(0, lowWater-reserve)
		if force {
			maxRawTokens = 0
		}
		var err error
		compacted, err = conversation.CompressMessagesWithCost(ctx, input, maxRawTokens, 4, visibleCost(estimate), summarize)
		if err != nil {
			return conversation.Conversation{}, false, err
		}
		if force || maxRawTokens == 0 || estimateStoredHistory(compacted) <= lowWater || len(compacted.Messages) >= len(input.Messages) {
			break
		}
		// Each retry must evict more history; the retention floor can still
		// exceed the budget. Fold additional messages into the new summary,
		// but do not pay for another rewrite when the floor keeps everything.
		input = compacted
		reserve = max(reserve, estimate(agent.DurableSummaryPrompt(currentSummary(compacted))))
		summarize = func(ctx context.Context, prior string, old []conversation.Message) (string, error) {
			if len(old) == 0 {
				return prior, nil
			}
			return fold(ctx, prior, old)
		}
	}
	changed := len(compacted.Messages) != len(current.Messages) ||
		currentSummary(compacted) != currentSummary(current) ||
		summaryMessageCount(compacted) != summaryMessageCount(current)
	return compacted, changed, nil
}

// summarizeReplayed adapts summarize so a fold batch reaches it as replayed
// history only. The durable summary stands in for what history() sends back,
// and tool results were never replayed. Costing them at zero for the trigger
// also leaves the fold batch unbounded by it (about a dozen turns of tool
// output in one request), while the summary itself is capped at
// agent.DefaultSummaryOutputReserve tokens. Each message is passed as role and
// text only, as history() sends it: an assistant message carrying text beside a
// tool call would otherwise drag its full tool-call JSON, name and call ID into
// the request, unpriced by the trigger. A non-empty batch with nothing
// replayed in it leaves a non-empty prior summary alone instead of paying for
// a rewrite that would bust the prompt cache for no new content.
func summarizeReplayed(summarize conversation.Summarizer) conversation.Summarizer {
	return func(ctx context.Context, prior string, old []conversation.Message) (string, error) {
		visible := make([]conversation.Message, 0, len(old))
		for _, message := range old {
			if replayed(message) {
				visible = append(visible, conversation.Message{Role: message.Role, Content: message.Content})
			}
		}
		if len(old) > 0 && len(visible) == 0 && strings.TrimSpace(prior) != "" {
			return prior, nil
		}
		return summarize(ctx, prior, visible)
	}
}

func estimateStoredHistory(current conversation.Conversation) int {
	estimate := conversation.CharRatioEstimator(4)
	cost := visibleCost(estimate)
	tokens := 0
	for _, message := range current.Messages {
		tokens += cost(message)
	}
	if summary := strings.TrimSpace(currentSummary(current)); summary != "" {
		tokens += estimate(agent.DurableSummaryPrompt(summary))
	}
	return tokens
}

func currentSummary(current conversation.Conversation) string {
	if current.DurableSummary == nil {
		return ""
	}
	return current.DurableSummary.Content
}

func summaryMessageCount(current conversation.Conversation) int {
	if current.DurableSummary == nil {
		return 0
	}
	return current.DurableSummary.MessageCount
}

func resultMessages(userMessage string, result agent.Result) ([]conversation.Message, error) {
	if len(result.Messages) == 0 {
		return []conversation.Message{
			{Role: "user", Content: userMessage},
			{Role: "assistant", Content: result.Answer},
		}, nil
	}
	messages := make([]conversation.Message, len(result.Messages))
	for i, message := range result.Messages {
		messages[i] = conversation.Message{
			Role:       message.Role,
			Content:    message.Content,
			ToolName:   message.ToolName,
			ToolCallID: message.ToolCallID,
		}
		if i == 0 && message.Role == "user" {
			messages[i].Content = userMessage
		}
		if message.Role == "tool" {
			switch {
			case message.ToolName == agenttools.MemorySearchToolName:
				messages[i].Content = memorySearchRedactedMarker
			case isAgentMemoryTool(message.ToolName):
				messages[i].Content = agentMemoryRedactedMarker
			}
		}
		if len(message.ToolCalls) > 0 {
			raw, err := json.Marshal(redactAgentMemoryToolCalls(message.ToolCalls))
			if err != nil {
				return nil, fmt.Errorf("golem: marshal tool calls at message %d: %w", i, err)
			}
			messages[i].ToolCalls = raw
		}
	}
	return messages, nil
}

func isAgentMemoryTool(name string) bool {
	return name == agenttools.AgentMemorySearchToolName ||
		name == agenttools.AgentMemoryCreateToolName ||
		name == agenttools.AgentMemoryPromoteToolName
}

func redactAgentMemoryToolCalls(calls []provider.ToolCall) []provider.ToolCall {
	for i, call := range calls {
		if !isAgentMemoryTool(call.Function.Name) {
			continue
		}
		redacted := append([]provider.ToolCall(nil), calls...)
		for j := i; j < len(redacted); j++ {
			if isAgentMemoryTool(redacted[j].Function.Name) {
				redacted[j].Function.Arguments = json.RawMessage(agentMemoryArgsRedactedMarker)
			}
		}
		return redacted
	}
	return calls
}

func threadTitle(messages []conversation.Message) string {
	for _, message := range messages {
		if message.Role == "user" {
			runes := []rune(strings.TrimSpace(message.Content))
			if len(runes) > 60 {
				runes = runes[:60]
			}
			return string(runes)
		}
	}
	return ""
}

func (r *Runtime) threadStore(ctx context.Context) (*threadStore, error) {
	r.sessionMu.Lock()
	defer r.sessionMu.Unlock()
	if r.sessions != nil {
		return r.sessions, nil
	}
	path, err := defaultSessionDBPath(r.root)
	if err != nil {
		return nil, err
	}
	db, disk, err := memory.OpenHardenedDBDisk(ctx, path)
	if err != nil {
		return nil, fmt.Errorf("golem: open session database: %w", err)
	}
	store, err := conversation.NewStore(ctx, db)
	if err != nil {
		_ = db.Close()
		// Best-effort: migrations may have created loose sidecars before failing.
		_ = memory.SecureResolvedDBFiles(disk)
		return nil, fmt.Errorf("golem: init session store: %w", err)
	}
	if err := memory.SecureResolvedDBFiles(disk); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("golem: secure session database: %w", err)
	}
	r.sessions = &threadStore{db: db, path: disk, store: store}
	return r.sessions, nil
}

func (r *Runtime) closeThreadStore() error {
	r.sessionMu.Lock()
	store := r.sessions
	r.sessions = nil
	r.sessionMu.Unlock()
	if store == nil {
		return nil
	}
	if store.db == nil {
		return nil
	}
	return store.db.Close()
}

func defaultSessionDBPath(root string) (string, error) {
	path, err := datadir.SessionDBPath(os.Getenv)
	if err != nil {
		return "", err
	}
	if err := pathguard.ValidateOutside(path, root); err != nil {
		return "", fmt.Errorf("golem: validate session database: %w", err)
	}
	return path, nil
}
