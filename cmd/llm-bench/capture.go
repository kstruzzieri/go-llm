package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/kstruzzieri/go-llm/conversation"
	"github.com/kstruzzieri/go-llm/internal/secretscan"
	"github.com/kstruzzieri/go-llm/internal/sqlitedsn"

	_ "modernc.org/sqlite"
)

const defaultCaptureSource = "conversation-store"

// conversationTraceIDPrefix is prepended to a conversation's id when it
// becomes a trace (see conversationToTrace). Calibration strips it to match
// known-bug fixtures; keep the writer and reader on this single constant so
// the prefix can never drift between them.
const conversationTraceIDPrefix = "conversation-"

var (
	errConversationMissingID        = errors.New("conversation has empty id")
	errConversationMissingSystem    = errors.New("conversation has no system message")
	errConversationMissingUser      = errors.New("conversation has no user turn")
	errConversationMissingAssistant = errors.New("conversation has no final assistant answer")
	errConversationInvalidToolCall  = errors.New("conversation has invalid tool call")
)

type captureOptions struct {
	DBPath           string
	OutputDir        string
	Limit            int
	Source           string
	FallbackSystem   string
	ToolSchemaSource toolSchemaSource   // nil = no snapshot; configured empty snapshot is authoritative
	SampleSpec       *captureSampleSpec // nil = no sampling
	SampleSeed       int64
	Now              func() time.Time // injectable for deterministic recency tests
}

type captureResult struct {
	Written []string
	Skipped []string
}

type conversationStore interface {
	List(ctx context.Context) ([]conversation.Summary, error)
	Load(ctx context.Context, id string) (*conversation.Conversation, error)
}

func runCapture(ctx context.Context, opts captureOptions) (captureResult, error) {
	if strings.TrimSpace(opts.DBPath) == "" {
		return captureResult{}, fmt.Errorf("capture db path is required")
	}
	db, disk, err := openCaptureDB(ctx, opts.DBPath)
	if err != nil {
		return captureResult{}, err
	}
	defer func() { _ = db.Close() }()

	// Prefer the effective (RAG-included) prompt when the transcript store
	// recorded one; fall back to the canonical messages for older DBs or
	// conversations with no distinct rendered request.
	messagesCol := "messages"
	if has, herr := columnExists(ctx, db, "conversations", "rendered_messages"); herr != nil {
		return captureResult{}, fmt.Errorf("inspect capture db %q: %w", disk, herr)
	} else if has {
		messagesCol = "CASE WHEN rendered_messages != '' THEN rendered_messages ELSE messages END"
	}

	return captureConversations(ctx, &captureConversationReader{db: db, messagesCol: messagesCol}, opts)
}

// columnExists reports whether table has a column named col. table is always a
// trusted literal, so interpolating it into the PRAGMA is safe.
func columnExists(ctx context.Context, db *sql.DB, table, col string) (bool, error) {
	rows, err := db.QueryContext(ctx, "PRAGMA table_info("+table+")")
	if err != nil {
		return false, err
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var (
			cid       int
			name      string
			ctype     string
			notnull   int
			dfltValue sql.NullString
			pk        int
		)
		if err := rows.Scan(&cid, &name, &ctype, &notnull, &dfltValue, &pk); err != nil {
			return false, err
		}
		if name == col {
			return true, nil
		}
	}
	return false, rows.Err()
}

// openCaptureDB resolves path once (a plain file name, never a URI), checks
// the file SQLite will open, and opens that same Target read-only. The string
// is the resolved file, for later error text (#891).
func openCaptureDB(ctx context.Context, path string) (*sql.DB, string, error) {
	t, err := sqlitedsn.ResolveTarget(path, sqlitedsn.Options{Form: sqlitedsn.Literal, Policy: sqlitedsn.LiveReadOnly})
	if err != nil {
		return nil, "", fmt.Errorf("resolve capture db: %w", err)
	}
	info, err := os.Stat(t.Disk)
	if err != nil {
		return nil, "", fmt.Errorf("stat capture db %q: %w", t.Disk, err)
	}
	if info.IsDir() {
		return nil, "", fmt.Errorf("capture db %q is a directory", t.Disk)
	}
	db, err := openCaptureTarget(ctx, t)
	if err != nil {
		return nil, "", fmt.Errorf("open capture db %q: %w", t.Disk, err)
	}
	return db, t.Disk, nil
}

// openCaptureTarget opens t's DSN and confirms SQLite opened t's Disk.
func openCaptureTarget(ctx context.Context, t sqlitedsn.Target) (*sql.DB, error) {
	db, err := sql.Open("sqlite", t.DSN)
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	if err := sqlitedsn.CheckMainFile(ctx, db, t.Disk); err != nil {
		_ = db.Close()
		return nil, err
	}
	return db, nil
}

type captureConversationReader struct {
	db *sql.DB
	// messagesCol is the SQL expression that yields the message JSON to capture
	// (a trusted literal: either "messages" or a rendered-preferring CASE).
	messagesCol string
}

func (r *captureConversationReader) List(ctx context.Context) ([]conversation.Summary, error) {
	rows, err := r.db.QueryContext(ctx,
		`SELECT id,
		        title,
		        CASE WHEN json_valid(messages) THEN json_array_length(messages) ELSE 0 END,
		        created_at,
		        updated_at
		   FROM conversations
		  ORDER BY updated_at DESC, id ASC`,
	)
	if err != nil {
		return nil, fmt.Errorf("capture: list conversations: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var summaries []conversation.Summary
	for rows.Next() {
		var s conversation.Summary
		var createdMs, updatedMs int64
		if err := rows.Scan(&s.ID, &s.Title, &s.MessageCount, &createdMs, &updatedMs); err != nil {
			return nil, fmt.Errorf("capture: scan conversation summary: %w", err)
		}
		s.CreatedAt = time.UnixMilli(createdMs)
		s.UpdatedAt = time.UnixMilli(updatedMs)
		summaries = append(summaries, s)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("capture: iterate conversation summaries: %w", err)
	}
	if summaries == nil {
		return []conversation.Summary{}, nil
	}
	return summaries, nil
}

func (r *captureConversationReader) Load(ctx context.Context, id string) (*conversation.Conversation, error) {
	var conv conversation.Conversation
	var messagesJSON string
	var createdMs, updatedMs int64

	messagesCol := r.messagesCol
	if messagesCol == "" {
		messagesCol = "messages"
	}
	err := r.db.QueryRowContext(ctx,
		`SELECT id, title, `+messagesCol+`, created_at, updated_at FROM conversations WHERE id = ?`,
		id,
	).Scan(&conv.ID, &conv.Title, &messagesJSON, &createdMs, &updatedMs)
	if err != nil {
		return nil, fmt.Errorf("capture: load conversation %q: %w", id, err)
	}
	if err := json.Unmarshal([]byte(messagesJSON), &conv.Messages); err != nil {
		return nil, fmt.Errorf("capture: load conversation %q: unmarshal messages: %w", id, err)
	}
	conv.CreatedAt = time.UnixMilli(createdMs)
	conv.UpdatedAt = time.UnixMilli(updatedMs)
	return &conv, nil
}

func captureConversations(ctx context.Context, store conversationStore, opts captureOptions) (captureResult, error) {
	outDir := strings.TrimSpace(opts.OutputDir)
	if outDir == "" {
		outDir = filepath.Join("docs", "llm", "traces")
	}
	source := strings.TrimSpace(opts.Source)
	if source == "" {
		source = defaultCaptureSource
	}

	summaries, err := store.List(ctx)
	if err != nil {
		return captureResult{}, err
	}
	sort.SliceStable(summaries, func(i, j int) bool {
		if !summaries[i].UpdatedAt.Equal(summaries[j].UpdatedAt) {
			return summaries[i].UpdatedAt.After(summaries[j].UpdatedAt)
		}
		return summaries[i].ID < summaries[j].ID
	})

	redactor := defaultRedactor()
	snapshotConfigured := opts.ToolSchemaSource != nil
	var snapshotTools []json.RawMessage
	if snapshotConfigured {
		tools, err := opts.ToolSchemaSource.Snapshot(ctx)
		if err != nil {
			return captureResult{}, fmt.Errorf("capture: tool schema snapshot: %w", err)
		}
		snapshotTools, err = redactToolSchemas(tools, redactor)
		if err != nil {
			return captureResult{}, fmt.Errorf("capture: redact tool schema snapshot: %w", err)
		}
	}

	if err := os.MkdirAll(outDir, 0o700); err != nil {
		return captureResult{}, fmt.Errorf("create trace dir %q: %w", outDir, err)
	}

	var result captureResult

	// Phase A: list → convert → enrich.
	// Skipped conversations are removed here, before sampling, so they
	// are never sampling candidates (spec §4.4 ordering).
	type pendingTrace struct {
		Trace Trace
		Path  string
	}
	var enriched []pendingTrace
	for _, summary := range summaries {
		conv, err := store.Load(ctx, summary.ID)
		if err != nil {
			result.Skipped = append(result.Skipped, fmt.Sprintf("%s: %v", summary.ID, err))
			continue
		}
		trace, err := conversationToTrace(*conv, source, opts.FallbackSystem, redactor, snapshotTools, snapshotConfigured)
		if err != nil {
			if errors.Is(err, errToolNameNotDeclared) {
				name := undeclaredToolName(err)
				result.Skipped = append(result.Skipped, fmt.Sprintf("%s: tool %q not in MCP snapshot", summary.ID, name))
			} else {
				result.Skipped = append(result.Skipped, fmt.Sprintf("%s: %v", summary.ID, err))
			}
			continue
		}
		enriched = append(enriched, pendingTrace{
			Trace: trace,
			Path:  filepath.Join(outDir, safeTraceFilename(trace.ID)+".json"),
		})
		if opts.SampleSpec == nil && opts.Limit > 0 && len(enriched) >= opts.Limit {
			break
		}
	}

	// Phase B: sample (if requested) or apply -capture-limit.
	now := opts.Now
	if now == nil {
		now = time.Now
	}
	var written []pendingTrace
	var manifest *sampleManifest
	switch {
	case opts.SampleSpec != nil:
		traces := make([]Trace, 0, len(enriched))
		for _, p := range enriched {
			traces = append(traces, p.Trace)
		}
		seed := opts.SampleSeed
		if seed == 0 {
			seed = now().UnixNano()
		}
		sampled, m, err := stratifiedSample(traces, *opts.SampleSpec, seed, now())
		if err != nil {
			return result, fmt.Errorf("capture: sample: %w", err)
		}
		manifest = &m
		idx := make(map[string]pendingTrace, len(enriched))
		for _, p := range enriched {
			idx[p.Trace.ID] = p
		}
		for _, t := range sampled {
			if p, ok := idx[t.ID]; ok {
				written = append(written, p)
			}
		}
	case opts.Limit > 0:
		if opts.Limit > len(enriched) {
			written = enriched
		} else {
			written = enriched[:opts.Limit]
		}
	default:
		written = enriched
	}

	// Phase C: write traces.
	for _, p := range written {
		data, err := json.MarshalIndent(p.Trace, "", "  ")
		if err != nil {
			return result, fmt.Errorf("marshal trace %q: %w", p.Trace.ID, err)
		}
		data = append(data, '\n')
		if err := os.WriteFile(p.Path, data, 0o600); err != nil {
			return result, fmt.Errorf("write trace %q: %w", p.Path, err)
		}
		result.Written = append(result.Written, p.Path)
	}

	// Write the sample manifest when sampling was requested.
	if manifest != nil {
		data, err := json.MarshalIndent(manifest, "", "  ")
		if err != nil {
			return result, fmt.Errorf("marshal sample manifest: %w", err)
		}
		manifestPath := filepath.Join(outDir, "_sample-manifest.json")
		if err := os.WriteFile(manifestPath, append(data, '\n'), 0o600); err != nil {
			return result, fmt.Errorf("write sample manifest: %w", err)
		}
	}

	return result, nil
}

func conversationToTrace(conv conversation.Conversation, source, fallbackSystem string, redactor redactor, tools []json.RawMessage, schemaSnapshotConfigured bool) (Trace, error) {
	if strings.TrimSpace(conv.ID) == "" {
		return Trace{}, errConversationMissingID
	}

	system, turns, finalAnswer, err := conversationTurns(conv.Messages, fallbackSystem, redactor)
	if err != nil {
		return Trace{}, err
	}

	if tools == nil {
		tools = []json.RawMessage{}
	}

	trace := Trace{
		ID:         conversationTraceIDPrefix + conv.ID,
		Source:     source,
		CapturedAt: captureTime(conv),
		System:     system,
		Tools:      tools,
		Turns:      turns,
		Golden: Golden{
			ToolCalls:            goldenToolCalls(turns),
			FinalAnswerCriteria:  "Assistant answer should satisfy the captured final assistant response.",
			FinalAnswerSubstring: finalAnswer,
		},
	}
	if schemaSnapshotConfigured && len(trace.Tools) == 0 && len(trace.Golden.ToolCalls) > 0 {
		return Trace{}, fmt.Errorf("tool %q: %w", trace.Golden.ToolCalls[0], errToolNameNotDeclared)
	}
	if err := validateTrace(trace); err != nil {
		return Trace{}, err
	}
	return trace, nil
}

func conversationTurns(messages []conversation.Message, fallbackSystem string, redactor redactor) (string, []Turn, string, error) {
	// Preserve every distinct system message in model-visible order so a
	// RAG-injected context prefix and the original system prompt both survive
	// into the replayed prompt. Verbatim duplicates (e.g. a system message
	// re-injected on re-capture) are collapsed; content is never truncated,
	// because a faithful replay must send the same prompt the model saw.
	var systemParts []string
	seenSystem := make(map[string]bool)
	var turns []Turn
	sawUser := false
	finalAssistantIndex, finalAnswer := capturedFinalAnswer(messages, redactor)

	for i, msg := range messages {
		role := strings.TrimSpace(msg.Role)
		if role == "" {
			continue
		}

		if role == "system" {
			if content := strings.TrimSpace(redactor.Redact(msg.Content)); content != "" && !seenSystem[content] {
				seenSystem[content] = true
				systemParts = append(systemParts, content)
			}
			continue
		}
		if i == finalAssistantIndex {
			continue
		}

		turn := Turn{
			Role:       role,
			Content:    redactor.Redact(msg.Content),
			ToolCallID: redactor.Redact(msg.ToolCallID),
			Name:       redactor.Redact(msg.ToolName),
		}
		if len(msg.ToolCalls) > 0 {
			toolCalls, err := convertToolCalls(msg.ToolCalls, redactor)
			if err != nil {
				return "", nil, "", err
			}
			turn.ToolCalls = toolCalls
		}
		if role == "user" {
			sawUser = true
		}
		turns = append(turns, turn)
	}

	system := strings.Join(systemParts, "\n\n")
	if system == "" {
		system = redactor.Redact(strings.TrimSpace(fallbackSystem))
	}
	if system == "" {
		return "", nil, "", errConversationMissingSystem
	}
	if !sawUser {
		return "", nil, "", errConversationMissingUser
	}
	if strings.TrimSpace(finalAnswer) == "" {
		return "", nil, "", errConversationMissingAssistant
	}

	return system, turns, finalAnswer, nil
}

func capturedFinalAnswer(messages []conversation.Message, redactor redactor) (int, string) {
	for i := len(messages) - 1; i >= 0; i-- {
		if strings.TrimSpace(messages[i].Role) == "assistant" && strings.TrimSpace(messages[i].Content) != "" {
			return i, redactor.Redact(messages[i].Content)
		}
	}
	return -1, ""
}

type storedToolCall struct {
	Name      string          `json:"name"`
	Arguments json.RawMessage `json:"arguments"`
	Function  struct {
		Name      string          `json:"name"`
		Arguments json.RawMessage `json:"arguments"`
	} `json:"function"`
}

func convertToolCalls(raw json.RawMessage, redactor redactor) ([]ToolCall, error) {
	var stored []storedToolCall
	if err := json.Unmarshal(raw, &stored); err != nil {
		return nil, fmt.Errorf("%w: %v", errConversationInvalidToolCall, err)
	}

	toolCalls := make([]ToolCall, 0, len(stored))
	for _, call := range stored {
		name := strings.TrimSpace(call.Name)
		args := call.Arguments
		if name == "" {
			name = strings.TrimSpace(call.Function.Name)
			args = call.Function.Arguments
		}
		if name == "" {
			return nil, fmt.Errorf("%w: missing name", errConversationInvalidToolCall)
		}

		redactedArgs, err := redactRawJSON(args, redactor)
		if err != nil {
			return nil, fmt.Errorf("%w: %v", errConversationInvalidToolCall, err)
		}
		toolCalls = append(toolCalls, ToolCall{
			Name:      redactor.Redact(name),
			Arguments: redactedArgs,
		})
	}

	return toolCalls, nil
}

func redactRawJSON(raw json.RawMessage, redactor redactor) (json.RawMessage, error) {
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" || trimmed == "null" {
		return json.RawMessage(`{}`), nil
	}

	var value any
	if err := json.Unmarshal(raw, &value); err != nil {
		return nil, err
	}
	value = redactJSONValue(value, redactor)

	data, err := json.Marshal(value)
	if err != nil {
		return nil, err
	}
	return json.RawMessage(data), nil
}

func redactToolSchemas(tools []json.RawMessage, redactor redactor) ([]json.RawMessage, error) {
	if len(tools) == 0 {
		return []json.RawMessage{}, nil
	}
	out := make([]json.RawMessage, len(tools))
	for i, raw := range tools {
		redacted, err := redactToolSchema(raw, redactor)
		if err != nil {
			return nil, fmt.Errorf("tool[%d]: %w", i, err)
		}
		out[i] = redacted
	}
	return out, nil
}

func redactToolSchema(raw json.RawMessage, redactor redactor) (json.RawMessage, error) {
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" || trimmed == "null" {
		return json.RawMessage(`{}`), nil
	}

	var value any
	if err := json.Unmarshal(raw, &value); err != nil {
		return nil, err
	}
	value = redactSchemaJSONValue(value, redactor, false)

	data, err := json.Marshal(value)
	if err != nil {
		return nil, err
	}
	return json.RawMessage(data), nil
}

func redactSchemaJSONValue(value any, redactor redactor, sensitiveProperty bool) any {
	switch v := value.(type) {
	case map[string]any:
		for key, nested := range v {
			keySensitive := sensitiveProperty || isSensitiveKey(key)
			if isSchemaPatternKey(key) {
				if pattern, ok := nested.(string); ok {
					v[key] = redactRegexString(pattern, redactor)
					continue
				}
			}
			if isSchemaPatternPropertiesKey(key) {
				if patterns, ok := nested.(map[string]any); ok {
					v[key] = redactPatternProperties(patterns, redactor, keySensitive)
					continue
				}
			}
			if sensitiveProperty && isSensitiveSchemaValueKey(key) {
				v[key] = redactSensitiveSchemaValue(nested, redactor)
				continue
			}
			redacted := redactSchemaJSONValue(nested, redactor, keySensitive)
			if _, ok := redacted.(string); ok && isSensitiveKey(key) {
				v[key] = redactor.secretPlaceholder
				continue
			}
			v[key] = redacted
		}
		return v
	case []any:
		for i, nested := range v {
			v[i] = redactSchemaJSONValue(nested, redactor, sensitiveProperty)
		}
		return v
	case string:
		return redactor.Redact(v)
	default:
		return value
	}
}

func redactSensitiveSchemaValue(value any, redactor redactor) any {
	switch v := value.(type) {
	case map[string]any:
		for key, nested := range v {
			v[key] = redactSensitiveSchemaValue(nested, redactor)
		}
		return v
	case []any:
		for i, nested := range v {
			v[i] = redactSensitiveSchemaValue(nested, redactor)
		}
		return v
	case string:
		return redactor.secretPlaceholder
	default:
		return value
	}
}

func redactPatternProperties(patterns map[string]any, redactor redactor, sensitiveProperty bool) map[string]any {
	redacted := make(map[string]any, len(patterns))
	for pattern, schema := range patterns {
		redacted[redactRegexString(pattern, redactor)] = redactSchemaJSONValue(schema, redactor, sensitiveProperty || isSensitiveKey(pattern))
	}
	return redacted
}

func redactRegexString(pattern string, redactor redactor) string {
	redacted := redactor.Redact(pattern)
	for _, placeholder := range []string{redactor.pathPlaceholder, redactor.secretPlaceholder, redactor.emailPlaceholder} {
		redacted = strings.ReplaceAll(redacted, placeholder, regexp.QuoteMeta(placeholder))
	}
	return redacted
}

func isSensitiveSchemaValueKey(key string) bool {
	switch normalizeSchemaKey(key) {
	case "default", "examples", "enum", "const":
		return true
	default:
		return false
	}
}

func isSchemaPatternKey(key string) bool {
	return normalizeSchemaKey(key) == "pattern"
}

func isSchemaPatternPropertiesKey(key string) bool {
	normalized := normalizeSchemaKey(key)
	return normalized == "pattern_properties" || normalized == "patternproperties"
}

func normalizeSchemaKey(key string) string {
	return strings.ToLower(strings.ReplaceAll(strings.ReplaceAll(key, "-", "_"), " ", "_"))
}

func redactJSONValue(value any, redactor redactor) any {
	switch v := value.(type) {
	case map[string]any:
		for key, nested := range v {
			redacted := redactJSONValue(nested, redactor)
			if _, ok := redacted.(string); ok && isSensitiveKey(key) {
				v[key] = redactor.secretPlaceholder
				continue
			}
			v[key] = redacted
		}
		return v
	case []any:
		for i, nested := range v {
			v[i] = redactJSONValue(nested, redactor)
		}
		return v
	case string:
		return redactor.Redact(v)
	default:
		return value
	}
}

func goldenToolCalls(turns []Turn) []string {
	var names []string
	for _, turn := range turns {
		for _, call := range turn.ToolCalls {
			names = append(names, call.Name)
		}
	}
	if names == nil {
		return []string{}
	}
	return names
}

func finalAssistantAnswer(turns []Turn) string {
	for i := len(turns) - 1; i >= 0; i-- {
		if turns[i].Role == "assistant" {
			return turns[i].Content
		}
	}
	return ""
}

func captureTime(conv conversation.Conversation) time.Time {
	if !conv.UpdatedAt.IsZero() {
		return conv.UpdatedAt.UTC()
	}
	if !conv.CreatedAt.IsZero() {
		return conv.CreatedAt.UTC()
	}
	return time.Unix(0, 0).UTC()
}

func safeTraceFilename(id string) string {
	var b strings.Builder
	for _, r := range id {
		switch {
		case r >= 'a' && r <= 'z':
			b.WriteRune(r)
		case r >= 'A' && r <= 'Z':
			b.WriteRune(r)
		case r >= '0' && r <= '9':
			b.WriteRune(r)
		case r == '-' || r == '_':
			b.WriteRune(r)
		default:
			b.WriteByte('-')
		}
	}
	name := strings.Trim(b.String(), "-")
	if name == "" {
		return "trace"
	}
	return name
}

type redactor struct {
	pathPlaceholder   string
	secretPlaceholder string
	emailPlaceholder  string
}

func defaultRedactor() redactor {
	return redactor{
		pathPlaceholder:   "[REDACTED_PATH]",
		secretPlaceholder: "[REDACTED_SECRET]",
		emailPlaceholder:  "[REDACTED_EMAIL]",
	}
}

// The label-then-value patterns, each written as its label and its value. The
// patterns below join the two; labelPasses matches them apart, so that every
// label is examined on its own.
const (
	authLabel   = `\bAuthorization\s*:\s*`
	authValue   = `([^\s,;&]+)(?:\s+[^\s,;&]+)?`
	bearerLabel = `\bBearer\s+`
	bearerValue = `([A-Za-z0-9._~+/-]+)=*`
	secretLabel = `["']?[A-Z0-9_./:-]*(?:api[_-]?key|apikey|auth[_-]?token|access[_-]?token|refresh[_-]?token|id[_-]?token|token|secret|password|passwd|private[_-]?key|authorization)["']?\s*[:=]\s*`
	secretValue = `(["']?)([^"',\s;&}]+)(["']?)`
)

// pathTrailing is the punctuation a path match loses from its end (pathBase).
const pathTrailing = `.,;:`

// PEM private-key block delimiters shared by privateKeyPattern and scannedKeyBlocks.
const (
	privateKeyBegin = `-----BEGIN [A-Z0-9 ]*PRIVATE KEY-----`
	privateKeyEnd   = `-----END [A-Z0-9 ]*PRIVATE KEY-----`
)

var (
	absolutePathPattern    = regexp.MustCompile(`(?i)(?:/(?:Users|home|private|var|tmp|Volumes|opt|etc|usr|workspace|mnt)/[^\s,'"()]+)|(?:[A-Z]:\\[^\s,'"()]+)`)
	secretPattern          = regexp.MustCompile(`(?i)(` + secretLabel + `)` + secretValue)
	authHeaderPattern      = regexp.MustCompile(`(?i)` + authLabel + authValue)
	bearerPattern          = regexp.MustCompile(`(?i)` + bearerLabel + bearerValue)
	tokenValuePattern      = regexp.MustCompile(`(?i)\b(?:sk-[A-Za-z0-9][A-Za-z0-9_-]{16,}|ghp_[A-Za-z0-9_]{16,}|github_pat_[A-Za-z0-9_]{16,}|glpat-[A-Za-z0-9_-]{16,}|xox[baprs]-[A-Za-z0-9-]{10,}|npm_[A-Za-z0-9]{16,})\b`)
	urlCredentialPattern   = regexp.MustCompile(`(?i)\b([a-z][a-z0-9+.-]*://)([^/\s:@]+):([^@\s/]+)@`)
	privateKeyPattern      = regexp.MustCompile(`(?s)` + privateKeyBegin + `.*?` + privateKeyEnd)
	privateKeyBeginPattern = regexp.MustCompile(privateKeyBegin)
	privateKeyEndPattern   = regexp.MustCompile(privateKeyEnd)
	emailPattern           = regexp.MustCompile(`(?i)\b[A-Z0-9._%+\-]+@[A-Z0-9.\-]+\.[A-Z]{2,}\b`)
)

// Redact removes credentials and personal details from s. The patterns run in
// turn, each on the text the one before it left. What they miss is found on
// the text as given, before any of them rewrites it, and taken out of their
// result afterwards: nothing a pattern replaces can come back, and no pattern
// reads anything but what it always read (#934).
func (r redactor) Redact(s string) string {
	if s == "" {
		return ""
	}
	missed := mergeSpans(append(consumedLabelValues(s), scannedKeyBlocks(s)...))
	t := r.applyPatterns(s)
	if len(missed) > 0 {
		t.text = t.without(missed, r.secretPlaceholder)
	}
	return r.redactScannedTokens(t.text)
}

// applyPatterns runs the patterns in turn and keeps track of where each byte
// of the result came from.
func (r redactor) applyPatterns(s string) traced {
	secret := []piece{{lit: r.secretPlaceholder}}
	whole := func(string, []int) []piece { return secret }
	t := traced{text: s}
	t = t.replace(privateKeyPattern, whole)
	t = t.replace(absolutePathPattern, func(text string, m []int) []piece {
		base := pathBase(text[m[0]:m[1]])
		if base == "" {
			return []piece{{lit: r.pathPlaceholder}}
		}
		end := m[0] + len(strings.TrimRight(text[m[0]:m[1]], pathTrailing))
		return []piece{{lit: r.pathPlaceholder + "/"}, {from: end - len(base), to: end}}
	})
	t = t.replace(urlCredentialPattern, func(_ string, m []int) []piece {
		return []piece{{from: m[2], to: m[3]}, {lit: r.secretPlaceholder + "@"}}
	})
	t = t.replace(authHeaderPattern, func(string, []int) []piece {
		return []piece{{lit: "Authorization: " + r.secretPlaceholder}}
	})
	t = t.replace(bearerPattern, func(string, []int) []piece {
		return []piece{{lit: "Bearer " + r.secretPlaceholder}}
	})
	t = t.replace(secretPattern, func(_ string, m []int) []piece {
		// The label and the quotes around the value stay.
		return []piece{{from: m[2], to: m[3]}, {from: m[4], to: m[5]}, {lit: r.secretPlaceholder}, {from: m[8], to: m[9]}}
	})
	t = t.replace(tokenValuePattern, whole)
	return t.replace(emailPattern, func(string, []int) []piece {
		return []piece{{lit: r.emailPlaceholder}}
	})
}

// traced is text under redaction with the source of each byte: origin[i] is
// the offset of text[i] in the text Redact was given, or -1 for a byte a
// replacement wrote. A nil origin means nothing has been replaced yet.
type traced struct {
	text   string
	origin []int
}

// piece is one part of what replaces a match: text to write or, when lit is
// empty, the bytes [from, to) of the text to keep.
type piece struct {
	lit      string
	from, to int
}

// replace rewrites every match of re as the pieces with returns for it, given
// the text and the match's submatch offsets. It matches what
// regexp.ReplaceAllString would.
func (t traced) replace(re *regexp.Regexp, with func(text string, m []int) []piece) traced {
	matches := re.FindAllStringSubmatchIndex(t.text, -1)
	if len(matches) == 0 {
		return t
	}
	if t.origin == nil {
		t.origin = make([]int, len(t.text))
		for i := range t.origin {
			t.origin[i] = i
		}
	}
	var text strings.Builder
	origin := make([]int, 0, len(t.origin))
	done := 0
	keep := func(from, to int) {
		text.WriteString(t.text[from:to])
		origin = append(origin, t.origin[from:to]...)
	}
	for _, m := range matches {
		keep(done, m[0])
		for _, p := range with(t.text, m) {
			if p.lit == "" {
				keep(p.from, p.to)
				continue
			}
			text.WriteString(p.lit)
			for range len(p.lit) {
				origin = append(origin, -1)
			}
		}
		done = m[1]
	}
	keep(done, len(t.text))
	return traced{text.String(), origin}
}

// without returns the text with every byte that came from one of spans, and
// that no pattern replaced, written over by with: once for each run of such
// bytes. The spans are offsets in the original text, in order, not
// overlapping.
func (t traced) without(spans [][2]int, with string) string {
	if t.origin == nil {
		return replaceSpans(t.text, spans, with)
	}
	var b strings.Builder
	next, covered := 0, false
	for i, from := range t.origin {
		for from >= 0 && next < len(spans) && spans[next][1] <= from {
			next++
		}
		if from >= 0 && next < len(spans) && spans[next][0] <= from {
			if !covered {
				b.WriteString(with)
			}
			covered = true
			continue
		}
		covered = false
		b.WriteByte(t.text[i])
	}
	return b.String()
}

// The shared secret scanner is used for the two shapes the patterns cannot
// express: key blocks and provider tokens. Its other rules (Bearer tokens,
// assignments, payment cards) are not applied.

// scannedKeyBlocks lists the private-key blocks the scanner reports in s.
// privateKeyPattern misses a block whose BEGIN line shares dashes with the END
// line before it, because its match takes those dashes (#934).
func scannedKeyBlocks(s string) [][2]int {
	var spans [][2]int
	for _, f := range secretscan.Scan(s) {
		if f.Kind != secretscan.PrivateKey {
			continue
		}
		// A finding that overlaps another kind spans both. Keep to the
		// blocks: the rest is for the patterns.
		block := s[f.Start:f.End]
		from, to := 0, len(block)
		if m := privateKeyBeginPattern.FindStringIndex(block); m != nil {
			from = m[0]
		}
		if ends := privateKeyEndPattern.FindAllStringIndex(block, -1); len(ends) > 0 {
			to = ends[len(ends)-1][1]
		}
		if from >= to {
			from, to = 0, len(block)
		}
		spans = append(spans, [2]int{f.Start + from, f.Start + to})
	}
	return spans
}

// redactScannedTokens replaces the provider tokens the scanner reports in what
// the patterns left. tokenValuePattern asks for a word boundary on both sides
// and an underscore is a word character, so it misses a token behind its own
// prefix ("npm_npm_<token>") or between underscores (#934). It reads the
// redacted text, not the text as given: replacing a key block can uncover a
// token that the block's last dash had kept the scanner from reading.
func (r redactor) redactScannedTokens(s string) string {
	var spans [][2]int
	for _, f := range secretscan.Scan(s) {
		switch f.Kind {
		case secretscan.OpenAIToken, secretscan.GitHubToken, secretscan.GitLabToken, secretscan.SlackToken, secretscan.NPMToken:
			spans = append(spans, [2]int{f.Start, f.End})
		}
	}
	if len(spans) == 0 {
		return s
	}
	return replaceSpans(s, spans, r.secretPlaceholder)
}

// mergeSpans sorts spans by start and joins those that overlap.
func mergeSpans(spans [][2]int) [][2]int {
	slices.SortFunc(spans, func(a, b [2]int) int { return a[0] - b[0] })
	merged := spans[:0]
	for _, span := range spans {
		if n := len(merged); n > 0 && span[0] < merged[n-1][1] {
			merged[n-1][1] = max(merged[n-1][1], span[1])
		} else {
			merged = append(merged, span)
		}
	}
	return merged
}

// replaceSpans writes with in place of each span of s. The spans are in
// source order and do not overlap.
func replaceSpans(s string, spans [][2]int, with string) string {
	var b strings.Builder
	done := 0
	for _, span := range spans {
		b.WriteString(s[done:span[0]])
		b.WriteString(with)
		done = span[1]
	}
	b.WriteString(s[done:])
	return b.String()
}

// labelPass is one label-then-value pattern, split in two. value is anchored
// where a label ends. Its group run is the value's first run, within which a
// later label of the same pass has no value of its own, and its group replace
// is the part the pattern replaces.
type labelPass struct {
	label, value *regexp.Regexp
	run, replace int
}

// labelPasses lists the label patterns.
var labelPasses = []labelPass{
	{regexp.MustCompile(`(?i)` + authLabel), regexp.MustCompile(`^` + authValue), 1, 0},
	{regexp.MustCompile(`(?i)` + bearerLabel), regexp.MustCompile(`^` + bearerValue), 1, 0},
	{regexp.MustCompile(`(?i)` + secretLabel), regexp.MustCompile(`^` + secretValue), 2, 2},
}

// labelUse is one label of a pass that has a value after it.
type labelUse struct {
	start, end int // the label
	valueEnd   int // where the value, which starts at end, stops
	runEnd     int // where the value's first run stops
	from, to   int // the part of the value the pattern replaces
}

// uses lists every label of the pass in s that has a value, in source order.
// Each value is read once: a label that ends inside the first run of the value
// before it has the rest of that value as its own, so no long run of labels
// is measured once per label.
func (p labelPass) uses(s string) []labelUse {
	var uses []labelUse
	for _, at := range p.label.FindAllStringIndex(s, -1) {
		u := labelUse{start: at[0], end: at[1], from: at[1]}
		if n := len(uses); n > 0 && u.end < uses[n-1].runEnd {
			u.valueEnd, u.runEnd, u.to = uses[n-1].valueEnd, uses[n-1].runEnd, uses[n-1].to
		} else if m := p.value.FindStringSubmatchIndex(s[u.end:]); m != nil {
			u.valueEnd, u.runEnd = u.end+m[1], u.end+m[2*p.run+1]
			u.from, u.to = u.end+m[2*p.replace], u.end+m[2*p.replace+1]
		} else {
			continue
		}
		uses = append(uses, u)
	}
	return uses
}

// consumedLabelValues lists the value of every label in s whose text overlaps
// what a pattern rewrites: another label's value, or the punctuation a path
// match drops from its end. Each pattern replaces what it matches, so such a
// label can be gone before its own pattern reads it, and its value stays: in
// "Bearer Bearer <token>" the first label takes the second as its value
// (#934). A value listed here that its pattern did replace costs nothing:
// Redact takes out only what is still there.
func consumedLabelValues(s string) [][2]int {
	var uses [][]labelUse
	var rewritten [][2]int
	for _, pass := range labelPasses {
		uses = append(uses, pass.uses(s))
		for _, u := range uses[len(uses)-1] {
			rewritten = append(rewritten, [2]int{u.end, u.valueEnd})
		}
	}
	if len(rewritten) == 0 {
		return nil
	}
	for _, at := range absolutePathPattern.FindAllStringIndex(s, -1) {
		if kept := at[0] + len(strings.TrimRight(s[at[0]:at[1]], pathTrailing)); kept < at[1] {
			rewritten = append(rewritten, [2]int{kept, at[1]})
		}
	}
	slices.SortFunc(rewritten, func(a, b [2]int) int { return a[0] - b[0] })
	var values [][2]int
	for _, pass := range uses {
		next, reach := 0, 0
		for _, u := range pass {
			// Every span that starts before this label ends. The label's own
			// value starts where it ends, so it is never one of them.
			for ; next < len(rewritten) && rewritten[next][0] < u.end; next++ {
				reach = max(reach, rewritten[next][1])
			}
			if u.start < reach {
				values = append(values, [2]int{u.from, u.to})
			}
		}
	}
	return values
}

func pathBase(path string) string {
	path = strings.TrimRight(path, pathTrailing)
	idx := strings.LastIndexAny(path, `/\`)
	if idx < 0 || idx == len(path)-1 {
		return ""
	}
	return path[idx+1:]
}

// undeclaredToolName recovers the offending tool name embedded in the
// wrapped error chain by validateToolNamesDeclared. Returns "" if the
// chain doesn't include a quoted name (defensive — the validator
// always quotes the name today).
func undeclaredToolName(err error) string {
	msg := err.Error()
	first := strings.Index(msg, `"`)
	if first < 0 {
		return ""
	}
	last := strings.Index(msg[first+1:], `"`)
	if last < 0 {
		return ""
	}
	return msg[first+1 : first+1+last]
}

func isSensitiveKey(key string) bool {
	k := strings.ToLower(strings.ReplaceAll(strings.ReplaceAll(key, "-", "_"), " ", "_"))
	return strings.Contains(k, "token") ||
		strings.Contains(k, "secret") ||
		strings.Contains(k, "password") ||
		strings.Contains(k, "passwd") ||
		strings.Contains(k, "private_key") ||
		strings.Contains(k, "privatekey") ||
		strings.Contains(k, "api_key") ||
		(strings.Contains(k, "api") && strings.Contains(k, "key")) ||
		(strings.Contains(k, "access") && strings.Contains(k, "key")) ||
		k == "apikey" ||
		k == "authorization"
}
