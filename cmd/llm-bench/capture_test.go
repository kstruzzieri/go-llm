package main

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/kstruzzieri/go-llm/conversation"
	"github.com/kstruzzieri/go-llm/internal/secretscan"
	"github.com/kstruzzieri/go-llm/internal/sqlitetest"
)

type fakeConversationStore struct {
	summaries     []conversation.Summary
	conversations map[string]conversation.Conversation
	loaded        *[]string
}

func (s fakeConversationStore) List(context.Context) ([]conversation.Summary, error) {
	out := make([]conversation.Summary, len(s.summaries))
	copy(out, s.summaries)
	return out, nil
}

func (s fakeConversationStore) Load(_ context.Context, id string) (*conversation.Conversation, error) {
	if s.loaded != nil {
		*s.loaded = append(*s.loaded, id)
	}
	conv, ok := s.conversations[id]
	if !ok {
		return nil, errors.New("missing conversation")
	}
	return &conv, nil
}

func TestConversationToTraceRedactsAndConvertsToolCalls(t *testing.T) {
	conv := conversation.Conversation{
		ID:        "abc-123",
		CreatedAt: time.Date(2026, 5, 1, 12, 0, 0, 0, time.UTC),
		UpdatedAt: time.Date(2026, 5, 1, 12, 5, 0, 0, time.UTC),
		Messages: []conversation.Message{
			{Role: "system", Content: "Use workspace /Users/keith/project and token=system-secret."},
			{Role: "user", Content: "Read /Users/keith/project/secret.go for user@example.com"},
			{
				Role: "assistant",
				ToolCalls: json.RawMessage(`[
					{
						"id": "call_1",
						"type": "function",
						"function": {
							"name": "read_file",
							"arguments": {
								"path": "/Users/keith/project/secret.go",
								"api_key": "abc123",
								"notes": ["email user@example.com"]
							}
						}
					}
				]`),
			},
			{
				Role:       "tool",
				ToolName:   "read_file",
				ToolCallID: "call_1",
				Content:    `{"path":"/Users/keith/project/secret.go","token":"tool-secret"}`,
			},
			{Role: "assistant", Content: "Done from /tmp/out.txt with password=hunter2."},
		},
	}

	trace, err := conversationToTrace(conv, "test-source", "", defaultRedactor(), nil, false)
	if err != nil {
		t.Fatalf("conversationToTrace() error: %v", err)
	}

	if trace.ID != "conversation-abc-123" {
		t.Fatalf("trace ID = %q", trace.ID)
	}
	if trace.Source != "test-source" {
		t.Fatalf("trace source = %q", trace.Source)
	}
	assertClean(t, trace.System)
	if strings.Contains(trace.System, "system-secret") {
		t.Fatalf("system was not redacted: %q", trace.System)
	}
	if len(trace.Turns) != 3 {
		t.Fatalf("turn count = %d, want 3", len(trace.Turns))
	}
	assertClean(t, trace.Turns[0].Content)
	assertClean(t, trace.Turns[2].Content)
	assertClean(t, trace.Golden.FinalAnswerSubstring)

	if len(trace.Turns[1].ToolCalls) != 1 {
		t.Fatalf("tool calls = %#v", trace.Turns[1].ToolCalls)
	}
	call := trace.Turns[1].ToolCalls[0]
	if call.Name != "read_file" {
		t.Fatalf("tool name = %q", call.Name)
	}
	var args map[string]any
	if err := json.Unmarshal(call.Arguments, &args); err != nil {
		t.Fatalf("unmarshal args: %v", err)
	}
	if args["path"] != "[REDACTED_PATH]/secret.go" {
		t.Fatalf("path arg = %#v", args["path"])
	}
	if args["api_key"] != "[REDACTED_SECRET]" {
		t.Fatalf("api_key arg = %#v", args["api_key"])
	}
	notes := args["notes"].([]any)
	if notes[0] != "email [REDACTED_EMAIL]" {
		t.Fatalf("notes = %#v", notes)
	}
	if len(trace.Golden.ToolCalls) != 1 || trace.Golden.ToolCalls[0] != "read_file" {
		t.Fatalf("golden tool calls = %#v", trace.Golden.ToolCalls)
	}
}

func TestConversationToTraceUsesFallbackSystem(t *testing.T) {
	conv := conversation.Conversation{
		ID: "no-system",
		Messages: []conversation.Message{
			{Role: "user", Content: "hello"},
			{Role: "assistant", Content: "hi"},
		},
	}

	trace, err := conversationToTrace(conv, "test-source", "Fallback system", defaultRedactor(), nil, false)
	if err != nil {
		t.Fatalf("conversationToTrace() error: %v", err)
	}
	if trace.System != "Fallback system" {
		t.Fatalf("system = %q", trace.System)
	}
}

func TestConversationToTraceCombinesMultipleSystemMessages(t *testing.T) {
	conv := conversation.Conversation{
		ID: "multi-system",
		Messages: []conversation.Message{
			{Role: "system", Content: "Relevant context from the codebase:\n\nretrieved chunk"},
			{Role: "system", Content: "original system"},
			{Role: "user", Content: "question"},
			{Role: "assistant", Content: "answer"},
		},
	}

	trace, err := conversationToTrace(conv, "test-source", "", defaultRedactor(), nil, false)
	if err != nil {
		t.Fatalf("conversationToTrace() error = %v", err)
	}
	want := "Relevant context from the codebase:\n\nretrieved chunk\n\noriginal system"
	if trace.System != want {
		t.Fatalf("trace.System = %q; want %q", trace.System, want)
	}
	if len(trace.Turns) != 1 || trace.Turns[0].Role != "user" || trace.Turns[0].Content != "question" {
		t.Fatalf("trace.Turns = %#v, want single user turn", trace.Turns)
	}
}

func TestConversationToTraceDeduplicatesRepeatedSystemMessages(t *testing.T) {
	conv := conversation.Conversation{
		ID: "dup-system",
		Messages: []conversation.Message{
			{Role: "system", Content: "shared preamble"},
			{Role: "system", Content: "shared preamble"},
			{Role: "system", Content: "original system"},
			{Role: "user", Content: "question"},
			{Role: "assistant", Content: "answer"},
		},
	}

	trace, err := conversationToTrace(conv, "test-source", "", defaultRedactor(), nil, false)
	if err != nil {
		t.Fatalf("conversationToTrace() error = %v", err)
	}
	want := "shared preamble\n\noriginal system"
	if trace.System != want {
		t.Fatalf("trace.System = %q; want %q (verbatim duplicate system messages must collapse)", trace.System, want)
	}
}

// TestCaptureFallsBackToMessagesWhenNoRenderedColumn covers a legacy/foreign
// conversations DB that predates the rendered_messages column: capture must
// detect its absence and read the canonical messages without erroring.
func TestCaptureFallsBackToMessagesWhenNoRenderedColumn(t *testing.T) {
	t.Setenv("GODEBUG", "urlmaxqueryparams=0")
	path := filepath.Join(t.TempDir(), "legacy.db")
	db, err := sql.Open("sqlite", sqlitetest.FileURI(t, path, ""))
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	if _, err := db.Exec(`CREATE TABLE conversations (
		id TEXT PRIMARY KEY, title TEXT NOT NULL DEFAULT '', messages TEXT NOT NULL,
		created_at INTEGER NOT NULL, updated_at INTEGER NOT NULL)`); err != nil {
		t.Fatalf("create legacy table: %v", err)
	}
	msgs := `[{"role":"system","content":"legacy sys"},{"role":"user","content":"q"},{"role":"assistant","content":"a"}]`
	if _, err := db.Exec(`INSERT INTO conversations (id, title, messages, created_at, updated_at) VALUES (?,?,?,?,?)`,
		"legacy-1", "t", msgs, 1, 1); err != nil {
		t.Fatalf("insert: %v", err)
	}
	if err := db.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}

	res, err := runCapture(context.Background(), captureOptions{DBPath: path, OutputDir: t.TempDir(), Source: "test"})
	if err != nil {
		t.Fatalf("runCapture on legacy DB: %v", err)
	}
	if len(res.Written) != 1 {
		t.Fatalf("written = %d; want 1", len(res.Written))
	}
	data, err := os.ReadFile(res.Written[0])
	if err != nil {
		t.Fatalf("read trace: %v", err)
	}
	var trace Trace
	if err := json.Unmarshal(data, &trace); err != nil {
		t.Fatalf("unmarshal trace: %v", err)
	}
	if trace.System != "legacy sys" {
		t.Fatalf("trace.System = %q; want canonical messages fallback", trace.System)
	}
}

func TestConversationToTraceRejectsMalformedConversations(t *testing.T) {
	tests := []struct {
		name    string
		conv    conversation.Conversation
		wantErr error
	}{
		{
			name:    "missing id",
			conv:    conversation.Conversation{Messages: []conversation.Message{{Role: "system", Content: "sys"}}},
			wantErr: errConversationMissingID,
		},
		{
			name: "missing system",
			conv: conversation.Conversation{
				ID:       "missing-system",
				Messages: []conversation.Message{{Role: "user", Content: "hi"}, {Role: "assistant", Content: "hello"}},
			},
			wantErr: errConversationMissingSystem,
		},
		{
			name: "missing user",
			conv: conversation.Conversation{
				ID:       "missing-user",
				Messages: []conversation.Message{{Role: "system", Content: "sys"}, {Role: "assistant", Content: "hello"}},
			},
			wantErr: errConversationMissingUser,
		},
		{
			name: "missing assistant",
			conv: conversation.Conversation{
				ID:       "missing-assistant",
				Messages: []conversation.Message{{Role: "system", Content: "sys"}, {Role: "user", Content: "hi"}},
			},
			wantErr: errConversationMissingAssistant,
		},
		{
			name: "invalid tool calls",
			conv: conversation.Conversation{
				ID: "bad-tool",
				Messages: []conversation.Message{
					{Role: "system", Content: "sys"},
					{Role: "user", Content: "hi"},
					{Role: "assistant", ToolCalls: json.RawMessage(`{"not":"an array"}`)},
					{Role: "assistant", Content: "done"},
				},
			},
			wantErr: errConversationInvalidToolCall,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := conversationToTrace(tt.conv, "source", "", defaultRedactor(), nil, false)
			if !errors.Is(err, tt.wantErr) {
				t.Fatalf("err = %v, want %v", err, tt.wantErr)
			}
		})
	}
}

func TestCaptureConversationsSkipsMalformedAndWritesDeterministicOutput(t *testing.T) {
	now := time.Date(2026, 5, 1, 12, 0, 0, 0, time.UTC)
	store := fakeConversationStore{
		summaries: []conversation.Summary{
			{ID: "bad", UpdatedAt: now.Add(2 * time.Minute)},
			{ID: "good", UpdatedAt: now.Add(time.Minute)},
		},
		conversations: map[string]conversation.Conversation{
			"bad": {
				ID:       "bad",
				Messages: []conversation.Message{{Role: "user", Content: "hi"}},
			},
			"good": {
				ID:        "good",
				UpdatedAt: now,
				Messages: []conversation.Message{
					{Role: "system", Content: "sys"},
					{Role: "user", Content: "hello"},
					{Role: "assistant", Content: "world"},
				},
			},
		},
	}

	dir1 := t.TempDir()
	dir2 := t.TempDir()
	result1, err := captureConversations(context.Background(), store, captureOptions{OutputDir: dir1, Source: "test"})
	if err != nil {
		t.Fatalf("captureConversations first run: %v", err)
	}
	result2, err := captureConversations(context.Background(), store, captureOptions{OutputDir: dir2, Source: "test"})
	if err != nil {
		t.Fatalf("captureConversations second run: %v", err)
	}

	if len(result1.Written) != 1 || len(result1.Skipped) != 1 {
		t.Fatalf("first result = %#v", result1)
	}
	if len(result2.Written) != 1 || len(result2.Skipped) != 1 {
		t.Fatalf("second result = %#v", result2)
	}

	file1 := filepath.Join(dir1, "conversation-good.json")
	file2 := filepath.Join(dir2, "conversation-good.json")
	data1, err := os.ReadFile(file1)
	if err != nil {
		t.Fatalf("read first trace: %v", err)
	}
	data2, err := os.ReadFile(file2)
	if err != nil {
		t.Fatalf("read second trace: %v", err)
	}
	if string(data1) != string(data2) {
		t.Fatalf("capture output differed:\n%s\n---\n%s", data1, data2)
	}
}

func TestCaptureLimitCountsWrittenTraces(t *testing.T) {
	now := time.Date(2026, 5, 1, 12, 0, 0, 0, time.UTC)
	var loaded []string
	store := fakeConversationStore{
		summaries: []conversation.Summary{
			{ID: "bad", UpdatedAt: now.Add(3 * time.Minute)},
			{ID: "good-1", UpdatedAt: now.Add(2 * time.Minute)},
			{ID: "good-2", UpdatedAt: now.Add(time.Minute)},
		},
		conversations: map[string]conversation.Conversation{
			"bad": {
				ID:       "bad",
				Messages: []conversation.Message{{Role: "user", Content: "hi"}},
			},
			"good-1": validTestConversation("good-1", "first", now),
			"good-2": validTestConversation("good-2", "second", now),
		},
		loaded: &loaded,
	}

	dir := t.TempDir()
	result, err := captureConversations(context.Background(), store, captureOptions{
		OutputDir: dir,
		Source:    "test",
		Limit:     1,
	})
	if err != nil {
		t.Fatalf("captureConversations: %v", err)
	}
	if len(result.Written) != 1 {
		t.Fatalf("written = %#v, want 1 trace", result.Written)
	}
	if len(result.Skipped) != 1 {
		t.Fatalf("skipped = %#v, want 1 skipped malformed conversation", result.Skipped)
	}
	if filepath.Base(result.Written[0]) != "conversation-good-1.json" {
		t.Fatalf("written file = %q", result.Written[0])
	}
	if got, want := strings.Join(loaded, ","), "bad,good-1"; got != want {
		t.Fatalf("loaded conversations = %s, want %s", got, want)
	}
	if _, err := os.Stat(filepath.Join(dir, "conversation-good-2.json")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("good-2 should not be written after limit, stat err=%v", err)
	}
}

func TestRunCaptureDoesNotMigrateSourceDB(t *testing.T) {
	t.Setenv("GODEBUG", "urlmaxqueryparams=0")
	dbPath := filepath.Join(t.TempDir(), "source.sqlite")
	db, err := sql.Open("sqlite", sqlitetest.FileURI(t, dbPath, ""))
	if err != nil {
		t.Fatalf("open source db: %v", err)
	}
	if _, err := db.Exec(`
		CREATE TABLE conversations (
			id         TEXT PRIMARY KEY,
			title      TEXT NOT NULL DEFAULT '',
			messages   TEXT NOT NULL,
			created_at INTEGER NOT NULL,
			updated_at INTEGER NOT NULL
		)`,
	); err != nil {
		t.Fatalf("create conversations table: %v", err)
	}
	if _, err := db.Exec(
		`INSERT INTO conversations (id, title, messages, created_at, updated_at)
		 VALUES (?, ?, ?, ?, ?)`,
		"conv-1",
		"test",
		`[
			{"role":"system","content":"sys"},
			{"role":"user","content":"hello"},
			{"role":"assistant","content":"world"}
		]`,
		int64(1000),
		int64(2000),
	); err != nil {
		t.Fatalf("insert conversation: %v", err)
	}
	if err := db.Close(); err != nil {
		t.Fatalf("close source db: %v", err)
	}

	result, err := runCapture(context.Background(), captureOptions{
		DBPath:    dbPath,
		OutputDir: t.TempDir(),
		Source:    "test",
	})
	if err != nil {
		t.Fatalf("runCapture: %v", err)
	}
	if len(result.Written) != 1 {
		t.Fatalf("written = %#v, want 1 trace", result.Written)
	}

	db, err = sql.Open("sqlite", sqlitetest.FileURI(t, dbPath, ""))
	if err != nil {
		t.Fatalf("reopen source db: %v", err)
	}
	defer func() { _ = db.Close() }()

	var versionTables int
	if err := db.QueryRow(
		`SELECT COUNT(*) FROM sqlite_master WHERE type = 'table' AND name = 'conversation_schema_version'`,
	).Scan(&versionTables); err != nil {
		t.Fatalf("query schema version table: %v", err)
	}
	if versionTables != 0 {
		t.Fatalf("capture created conversation_schema_version table")
	}
}

// TestRunCaptureLeavesUncheckpointedWALUntouched covers a source whose writer
// exited without checkpointing. mode=ro is the only thing stopping capture from
// checkpointing that WAL into the source: a read-write connection's last close
// would fold the WAL into the main file and delete it. Capture must still read
// the row that lives only in the WAL.
func TestRunCaptureLeavesUncheckpointedWALUntouched(t *testing.T) {
	t.Setenv("GODEBUG", "urlmaxqueryparams=0")
	ctx := context.Background()
	src := filepath.Join(t.TempDir(), "src.db")
	w, err := sql.Open("sqlite", sqlitetest.FileURI(t, src, ""))
	if err != nil {
		t.Fatalf("open writer: %v", err)
	}
	w.SetMaxOpenConns(1)
	t.Cleanup(func() { _ = w.Close() })
	for _, q := range []string{
		`PRAGMA journal_mode=WAL`,
		`CREATE TABLE conversations (id TEXT PRIMARY KEY, title TEXT NOT NULL DEFAULT '', messages TEXT NOT NULL, created_at INTEGER NOT NULL, updated_at INTEGER NOT NULL)`,
		`PRAGMA wal_checkpoint(TRUNCATE)`,
		`PRAGMA wal_autocheckpoint=0`,
	} {
		if _, err := w.ExecContext(ctx, q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	msgs := `[{"role":"system","content":"s"},{"role":"user","content":"q"},{"role":"assistant","content":"a"}]`
	if _, err := w.ExecContext(ctx, `INSERT INTO conversations VALUES ('c1','t',?,1,2)`, msgs); err != nil {
		t.Fatalf("insert: %v", err)
	}
	mainBefore, err := os.ReadFile(src)
	if err != nil {
		t.Fatalf("read main file: %v", err)
	}
	walBefore, err := os.ReadFile(src + "-wal")
	if err != nil || len(walBefore) == 0 {
		t.Fatalf("fixture invalid: WAL %d bytes, %v", len(walBefore), err)
	}
	// Capture runs on a copy that has no live writer, as after a crash.
	path := filepath.Join(t.TempDir(), "crashed.db")
	if err := os.WriteFile(path, mainBefore, 0o600); err != nil {
		t.Fatalf("copy main file: %v", err)
	}
	if err := os.WriteFile(path+"-wal", walBefore, 0o600); err != nil {
		t.Fatalf("copy WAL: %v", err)
	}

	res, err := runCapture(ctx, captureOptions{DBPath: path, OutputDir: t.TempDir(), Source: "test"})
	if err != nil {
		t.Fatalf("runCapture: %v", err)
	}
	if len(res.Written) != 1 {
		t.Fatalf("written = %d, want 1 (the row lives only in the WAL)", len(res.Written))
	}
	mainAfter, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read main file after capture: %v", err)
	}
	walAfter, err := os.ReadFile(path + "-wal")
	if err != nil {
		t.Fatalf("WAL gone after capture: %v", err)
	}
	if !bytes.Equal(mainAfter, mainBefore) || !bytes.Equal(walAfter, walBefore) {
		t.Fatalf("capture changed the source: main %d->%d bytes, WAL %d->%d bytes", len(mainBefore), len(mainAfter), len(walBefore), len(walAfter))
	}
}

func TestRedactorRedactsObviousSensitiveValues(t *testing.T) {
	input := `Path /Users/keith/src/private.txt token=abc123 Authorization: Bearer bearer-secret user@example.com
OPENAI_API_KEY=sk-1234567890abcdefghi GITHUB_TOKEN=ghp_1234567890abcdefABCD ANTHROPIC_API_KEY='sk-ant-1234567890abcdef'
{"apiKey":"json-secret","authToken":"json-token","privateKey":"json-private-key"}
//registry.npmjs.org/:_authToken=npm_1234567890abcdef
https://user:pass@example.com
-----BEGIN OPENSSH PRIVATE KEY-----
private key body
-----END OPENSSH PRIVATE KEY-----`
	got := defaultRedactor().Redact(input)

	assertClean(t, got)
	for _, want := range []string{
		"[REDACTED_PATH]/private.txt",
		"token=[REDACTED_SECRET]",
		"Authorization: [REDACTED_SECRET]",
		"[REDACTED_EMAIL]",
		"OPENAI_API_KEY=[REDACTED_SECRET]",
		"GITHUB_TOKEN=[REDACTED_SECRET]",
		`ANTHROPIC_API_KEY='[REDACTED_SECRET]'`,
		`"apiKey":"[REDACTED_SECRET]"`,
		`"authToken":"[REDACTED_SECRET]"`,
		`"privateKey":"[REDACTED_SECRET]"`,
		"//registry.npmjs.org/:_authToken=[REDACTED_SECRET]",
		"https://[REDACTED_SECRET]@example.com",
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("redacted text %q missing %q", got, want)
		}
	}
}

// TestRedactorFindsCredentialBehindEarlierLabel pins that a credential is gone
// from captured text when it begins inside text an earlier label, prefix or
// key block already claimed (#934). The patterns alone miss these: a match
// takes the second label as the first one's value and leaves what follows it.
func TestRedactorFindsCredentialBehindEarlierLabel(t *testing.T) {
	token := "aB3dE7fG9hJ2" + "kL4mN6pQ8rS0"
	body := "aB3dE7fG9hJ2" + "kL4mN6"
	begin, end := "-----BEGIN "+"PRIVATE KEY-----", "-----END "+"PRIVATE KEY-----"
	for _, tc := range []struct{ name, input, secret string }{
		{"bearer label twice", "Bearer Bearer " + token, token},
		{"bearer label inside the first value", "Bearer x.Bearer " + token, token},
		{"authorization header with the label twice", "Authorization: Bearer Bearer " + token, token},
		{"assignment key twice", "token: token: " + token, token},
		{"npm prefix twice", "npm_npm_" + body, body},
		// The key block's last dash hides the prefix until the block is
		// replaced, and the underscore after the token hides it from the
		// token pattern.
		{"token after a key block and before an underscore", begin + "\nk\n" + end + "xoxb-" + token + "_x", token},
		{"npm token between underscores", "x_npm_" + body + "_y", body},
		// The token pattern takes the underscore and what follows it; the
		// scanner's token stops before the underscore.
		{"token with an underscore tail", "ghp_" + body + "_hunter2", "hunter2"},
		{"key block sharing the previous block's dashes", begin + "\nfirst\n" + end + begin[5:] + "\nsecond-key-body\n" + end, "second-key-body"},
		// The key pattern closes a block at any END line; the scanner needs
		// the same label on both lines and reports the inner block only.
		{"key block closed by another label's END line", "-----BEGIN " + "RSA PRIVATE KEY-----\nfirst-key-body\n" + begin + "\nk\n" + end, "first-key-body"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := defaultRedactor().Redact(tc.input); strings.Contains(got, tc.secret) {
				t.Errorf("Redact left the credential in place: %q", got)
			}
			// Tool-call arguments reach the redactor one decoded string at a time.
			raw, err := json.Marshal(map[string]string{"note": tc.input})
			if err != nil {
				t.Fatal(err)
			}
			args, err := redactRawJSON(raw, defaultRedactor())
			if err != nil {
				t.Fatal(err)
			}
			if strings.Contains(string(args), tc.secret) {
				t.Errorf("redactRawJSON left the credential in place: %s", args)
			}
		})
	}
}

// TestRedactorFindsValueBehindConsumedLabel pins that a label's value is gone
// when a pattern rewrites the label before its own pattern reads it, whatever
// the value's length: the label sits in another label's value, or ends in the
// colon a path match drops. A key joined to a provider token keeps the old
// result (#934).
func TestRedactorFindsValueBehindConsumedLabel(t *testing.T) {
	body := "aB3dE7fG9hJ2" + "kL4mN6"
	for _, tc := range []struct{ name, input, secret string }{
		{"bearer label twice", "Bearer Bearer short12", "short12"},
		{"bearer label inside a bearer value", "Bearer x.Bearer short12", "short12"},
		{"assignment key twice", "password: password: hunter2", "hunter2"},
		{"three keys in a row", "token: password: api_key: zzz9", "zzz9"},
		{"quoted key inside a quoted value", `token="password: hunter2"`, "hunter2"},
		{"key ends an assignment value before a quote", `token=password="hunter2"`, "hunter2"},
		{"authorization label twice", "Authorization: Authorization: Basic dXNlcjpwYXNz", "dXNlcjpwYXNz"},
		{"authorization label twice without spaces", "Authorization:Authorization: Basic dXNlcjpwYXNz", "dXNlcjpwYXNz"},
		{"bearer label twice in a header", "Authorization: Bearer Bearer short12", "short12"},
		{"key inside a header value", "Authorization: x password: hunter2", "hunter2"},
		{"key joined to the header label", "Authorization:password : hunter2", "hunter2"},
		{"key inside a bearer value", "Bearer password: hunter2", "hunter2"},
		{"key and separator inside a bearer value", "Bearer token=abc12", "abc12"},
		// The path match drops the colon, and the label with it.
		{"key ends a path", "/home/me/token: hunter2", "hunter2"},
		{"header label ends a path", "/home/me/Authorization: Basic dXNlcjpwYXNz", "dXNlcjpwYXNz"},
		{"key joined to a provider token", "ghp_" + body + "token: hunter2", "hunter2"},
		{"key joined to a provider token by a dash", "sk-" + body + "-password: hunter2", "hunter2"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := defaultRedactor().Redact(tc.input); strings.Contains(got, tc.secret) {
				t.Errorf("Redact left the value in place: %q", got)
			}
		})
	}
}

// TestRedactorWritesOnePlaceholderForWhatItTakesOut pins the whole output where
// Redact takes out what the patterns left: one placeholder for each run, with
// everything the patterns wrote still in place.
func TestRedactorWritesOnePlaceholderForWhatItTakesOut(t *testing.T) {
	begin, end := "-----BEGIN "+"PRIVATE KEY-----", "-----END "+"PRIVATE KEY-----"
	for _, tc := range []struct{ input, want string }{
		{"Bearer Bearer short12", "Bearer [REDACTED_SECRET] [REDACTED_SECRET]"},
		{"password: password: hunter2 and more", "password: [REDACTED_SECRET] [REDACTED_SECRET] and more"},
		{begin + "\nfirst\n" + end + begin[5:] + "\nsecond\n" + end + "\nafter", "[REDACTED_SECRET][REDACTED_SECRET]\nafter"},
	} {
		if got := defaultRedactor().Redact(tc.input); got != tc.want {
			t.Errorf("Redact(%q) = %q, want %q", tc.input, got, tc.want)
		}
	}
}

// TestRedactorKeepsOrdinaryLabelOutput pins the output for labels no earlier
// step rewrites, nested ones included: finding consumed labels must leave
// these as they were.
func TestRedactorKeepsOrdinaryLabelOutput(t *testing.T) {
	for _, tc := range []struct{ input, want string }{
		{"Authorization: Bearer abc", "Authorization: [REDACTED_SECRET]"},
		{"Authorization: Basic abc xyz", "Authorization: [REDACTED_SECRET] xyz"},
		{"token: Bearer abc", "token: [REDACTED_SECRET] [REDACTED_SECRET]"},
		{"bearer   abc", "Bearer [REDACTED_SECRET]"},
		{"token=token=x", "token=[REDACTED_SECRET]"},
		{"password=secret=abc", "password=[REDACTED_SECRET]"},
		{"token: Authorization: Basic abc xyz", "token: [REDACTED_SECRET] [REDACTED_SECRET] xyz"},
		{"https://x-access-token:abc@github.com/o/r.git", "https://[REDACTED_SECRET]@github.com/o/r.git"},
		{`{"api_key": "abc", "note": "x"}`, `{"api_key": "[REDACTED_SECRET]", "note": "x"}`},
		{"/home/me/bearer abc", "[REDACTED_PATH]/Bearer [REDACTED_SECRET]"},
		{"/home/me/token=abc", "[REDACTED_PATH]/token=[REDACTED_SECRET]"},
		{"see /home/me/notes.txt: token: abc", "see [REDACTED_PATH]/notes.txt token: [REDACTED_SECRET]"},
		// The scanner's other rules are not applied. A long token keeps its
		// rewritten label, a key block is one placeholder with no line breaks,
		// and a run of digits the scanner would call a payment card stays:
		// about one millisecond timestamp in ten passes the card checksum.
		{"bearer   aB3dE7fG9hJ2" + "kL4mN6pQ8rS0", "Bearer [REDACTED_SECRET]"},
		{"-----BEGIN " + "RSA PRIVATE KEY-----\nabc\ndef\n-----END " + "RSA PRIVATE KEY-----\nafter", "[REDACTED_SECRET]\nafter"},
		{"at 1796896132437 id 45320198" + "76543215 or 4532 0198 7654 3215", "at 1796896132437 id 45320198" + "76543215 or 4532 0198 7654 3215"},
		// The scanner reports these quoted values as one finding with the key
		// block in it. Only the block is taken from it, not the surrounding text,
		// even when that text carries partial PEM markers or dashes.
		{`secret: "-----BEGIN ` + "PRIVATE KEY-----\nk\n-----END " + `PRIVATE KEY----- token" : hunter2`, `secret: "[REDACTED_SECRET] token" : [REDACTED_SECRET]`},
		{`secret: "-----BEGIN ` + "PRIVATE KEY-----\nk\n-----END " + `PRIVATE KEY----- note abcdef123456 -----"`, `secret: "[REDACTED_SECRET] note abcdef123456 -----"`},
		{`secret: "prefix -----BEGIN note -----BEGIN ` + "PRIVATE KEY-----\nk\n-----END " + `PRIVATE KEY-----"`, `secret: "[REDACTED_SECRET] -----BEGIN note [REDACTED_SECRET]"`},
		// A value that is part of a path keeps the file name the path
		// pattern leaves: its label is not one a pattern rewrites.
		{"/home/me/token=abc/notes.txt", "[REDACTED_PATH]/notes.txt"},
		// The email pattern takes the address whole. Replacing the token in
		// its first part before that would leave the rest of the address.
		{"zebra9ghp_ghp_aB3dE7fG9hJ2" + "kL4mN6user@example.com", "[REDACTED_EMAIL]"},
		// The second label's value lies inside the first one's, which the
		// pattern replaces: replacing it here too would cost the word after.
		{"Authorization:Authorization:Basic abc xyz", "Authorization: [REDACTED_SECRET] xyz"},
	} {
		if got := defaultRedactor().Redact(tc.input); got != tc.want {
			t.Errorf("Redact(%q) = %q, want %q", tc.input, got, tc.want)
		}
	}
}

// consumedLabelValuesLongWay is consumedLabelValues with nothing saved: every
// label's value is read with the pattern, and every label is compared with
// every span.
func consumedLabelValuesLongWay(s string) [][2]int {
	var uses []labelUse
	var rewritten, values [][2]int
	for _, pass := range labelPasses {
		for _, at := range pass.label.FindAllStringIndex(s, -1) {
			if m := pass.value.FindStringSubmatchIndex(s[at[1]:]); m != nil {
				uses = append(uses, labelUse{start: at[0], end: at[1], from: at[1] + m[2*pass.replace], to: at[1] + m[2*pass.replace+1]})
				rewritten = append(rewritten, [2]int{at[1], at[1] + m[1]})
			}
		}
	}
	for _, at := range absolutePathPattern.FindAllStringIndex(s, -1) {
		if kept := at[0] + len(strings.TrimRight(s[at[0]:at[1]], pathTrailing)); kept < at[1] {
			rewritten = append(rewritten, [2]int{kept, at[1]})
		}
	}
	for _, u := range uses {
		if slices.ContainsFunc(rewritten, func(span [2]int) bool { return span[0] < u.end && u.start < span[1] }) {
			values = append(values, [2]int{u.from, u.to})
		}
	}
	return mergeSpans(values)
}

// redactorAtoms are the pieces FuzzRedactor builds its text from, so that
// labels, separators, values and credentials meet in every order.
var redactorAtoms = []string{
	"Bearer", "bearer", "Authorization", "token", "password", "api_key", "Basic", " ", "\t", "\n", ":", "=", `"`, "'", ",", ";", "&", "}",
	".", "/", "-", "_", "@", "x", "abc", "hunter2", "/home/me/", "https://", "[REDACTED_SECRET]", "aB3dE7fG9hJ2" + "kL4mN6pQ8rS0", "ghp_" + "aB3dE7fG9hJ2" + "kL4mN6", "sk-", "45320198" + "76543215",
	"npm_", "xoxb-", "-----BEGIN " + "PRIVATE KEY-----", "-----END " + "PRIVATE KEY-----", "BEGIN " + "PRIVATE KEY-----",
}

// patternsOnly is Redact as it was before #934: the patterns in turn, with
// the regexp package's own replacing, and nothing else.
func patternsOnly(r redactor, s string) string {
	s = privateKeyPattern.ReplaceAllString(s, r.secretPlaceholder)
	s = absolutePathPattern.ReplaceAllStringFunc(s, func(match string) string {
		if base := pathBase(match); base != "" {
			return r.pathPlaceholder + "/" + base
		}
		return r.pathPlaceholder
	})
	s = urlCredentialPattern.ReplaceAllString(s, "${1}"+r.secretPlaceholder+"@")
	s = authHeaderPattern.ReplaceAllString(s, "Authorization: "+r.secretPlaceholder)
	s = bearerPattern.ReplaceAllString(s, "Bearer "+r.secretPlaceholder)
	s = secretPattern.ReplaceAllStringFunc(s, func(match string) string {
		parts := secretPattern.FindStringSubmatch(match)
		return parts[1] + parts[2] + r.secretPlaceholder + parts[4]
	})
	s = tokenValuePattern.ReplaceAllString(s, r.secretPlaceholder)
	return emailPattern.ReplaceAllString(s, r.emailPlaceholder)
}

// FuzzRedactor reads the fuzzed bytes as text and as a sequence of
// redactorAtoms. It checks consumedLabelValues against the long way; that
// applyPatterns prints what the patterns alone print; that no value word
// shows where the patterns alone hid it; and that the scanner reports no
// provider token, Bearer token or private key in redacted text. A generic
// assignment is not checked: the scanner can report one over placeholders and
// the words around them.
func FuzzRedactor(f *testing.F) {
	token := "aB3dE7fG9hJ2" + "kL4mN6pQ8rS0"
	for _, seed := range []string{
		"", "Bearer Bearer " + token, "token: token: " + token, "npm_npm_" + token, "x_npm_" + token + "_y", "xoxb-" + token[:10],
		`secret = "` + token + " 45320198" + `76543215"`, "token=[REDACTED_SECRET]" + token,
		// The token is reported only once the key block before it is replaced.
		"-----BEGIN " + "PRIVATE KEY-----\nk\n-----END " + "PRIVATE KEY-----sk-" + token,
	} {
		f.Add([]byte(seed))
	}
	for _, seed := range [][]byte{{0, 7, 0, 7, 25}, {2, 10, 2, 10, 6, 7, 25}, {3, 11, 3, 11, 3, 11, 22}, {30, 3, 10, 7, 25}, {26, 3, 10, 7, 25}, {35, 9, 23, 9, 36, 37, 9, 29, 9, 36}, {33, 33, 29, 21, 23}} {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, data []byte) {
		var built strings.Builder
		for _, b := range data {
			built.WriteString(redactorAtoms[int(b)%len(redactorAtoms)])
		}
		r := defaultRedactor()
		for _, input := range []string{string(data), built.String()} {
			if got, want := mergeSpans(consumedLabelValues(input)), consumedLabelValuesLongWay(input); !slices.Equal(got, want) {
				t.Fatalf("consumedLabelValues(%q) = %v, the long way gives %v", input, got, want)
			}
			before := patternsOnly(r, input)
			if got := r.applyPatterns(input).text; got != before {
				t.Fatalf("applyPatterns(%q) = %q, the patterns give %q", input, got, before)
			}
			redacted := r.Redact(input)
			for _, finding := range secretscan.Scan(redacted) {
				if finding.Kind != secretscan.SecretAssignment && finding.Kind != secretscan.PaymentCard {
					t.Fatalf("Redact(%q) = %q, where the scanner reports a %s", input, redacted, finding.Kind)
				}
			}
			for _, value := range []string{"hunter2", "abc", token} {
				if strings.Count(redacted, value) > strings.Count(before, value) {
					t.Fatalf("Redact(%q) = %q shows %q, which the patterns alone hid: %q", input, redacted, value, before)
				}
			}
		}
	})
}

// TestRedactorLongRunsOfLabels guards linear time. A pass that reads a value
// again for every label inside it cannot finish these in the time allowed,
// which is far above what one reading needs.
func TestRedactorLongRunsOfLabels(t *testing.T) {
	t.Parallel()
	const size = 1 << 20
	for _, unit := range []string{"token=", "password: ", "Bearer ", "Authorization:"} {
		t.Run(unit, func(t *testing.T) {
			t.Parallel()
			input := strings.Repeat(unit, size/len(unit)) + "hunter2"
			done := make(chan string, 1)
			go func() { done <- defaultRedactor().Redact(input) }()
			select {
			case got := <-done:
				if strings.Contains(got, "hunter2") {
					t.Errorf("Redact left the value after %d labels", size/len(unit))
				}
			case <-time.After(2 * time.Minute):
				// Redact cannot be cancelled; it ends with the test binary.
				t.Fatalf("Redact still running after 2m on %d bytes", len(input))
			}
		})
	}
}

func validTestConversation(id, answer string, updatedAt time.Time) conversation.Conversation {
	return conversation.Conversation{
		ID:        id,
		UpdatedAt: updatedAt,
		Messages: []conversation.Message{
			{Role: "system", Content: "sys"},
			{Role: "user", Content: "hello"},
			{Role: "assistant", Content: answer},
		},
	}
}

func assertClean(t *testing.T, text string) {
	t.Helper()
	for _, forbidden := range []string{
		"/Users/keith",
		"/tmp/",
		"abc123",
		"bearer-secret",
		"sk-1234567890abcdefghi",
		"ghp_1234567890abcdefABCD",
		"sk-ant-1234567890abcdef",
		"json-secret",
		"json-token",
		"json-private-key",
		"npm_1234567890abcdef",
		"user:pass@",
		"private key body",
		"hunter2",
		"tool-secret",
		"user@example.com",
	} {
		if strings.Contains(text, forbidden) {
			t.Fatalf("text %q still contains %q", text, forbidden)
		}
	}
}

func TestCaptureConversationsAttachesSnapshotTools(t *testing.T) {
	tools := []json.RawMessage{json.RawMessage(`{"name":"read_file","inputSchema":{"type":"object"}}`)}
	conv := conversation.Conversation{
		ID: "c1",
		Messages: []conversation.Message{
			{Role: "system", Content: "sys"},
			{Role: "user", Content: "go"},
			{Role: "assistant", Content: "done"},
		},
		CreatedAt: time.Now(),
		UpdatedAt: time.Now(),
	}
	store := fakeConversationStore{
		summaries:     []conversation.Summary{{ID: "c1", UpdatedAt: conv.UpdatedAt}},
		conversations: map[string]conversation.Conversation{"c1": conv},
	}
	outDir := t.TempDir()
	res, err := captureConversations(context.Background(), store, captureOptions{
		OutputDir:        outDir,
		ToolSchemaSource: staticToolSchemaSource{tools: tools},
	})
	if err != nil {
		t.Fatalf("captureConversations: %v", err)
	}
	if len(res.Written) != 1 {
		t.Fatalf("Written=%v; want 1 trace", res.Written)
	}
	data, err := os.ReadFile(res.Written[0])
	if err != nil {
		t.Fatalf("read trace: %v", err)
	}
	var trace Trace
	if err := json.Unmarshal(data, &trace); err != nil {
		t.Fatalf("unmarshal trace: %v", err)
	}
	if len(trace.Tools) != 1 {
		t.Fatalf("trace.Tools len=%d; want 1", len(trace.Tools))
	}
	if !strings.Contains(string(trace.Tools[0]), "read_file") {
		t.Fatalf("trace.Tools[0]=%q; want a read_file entry", string(trace.Tools[0]))
	}
}

func TestCaptureConversationsRedactsSnapshotTools(t *testing.T) {
	tools := []json.RawMessage{json.RawMessage(`{
		"name":"read_file",
		"description":"Read /Users/keith/project/secret.go for user@example.com with api_key=abc123",
		"inputSchema":{
			"type":"object",
			"properties":{
				"path":{
					"type":"string",
					"description":"Local path such as /Users/keith/project/secret.go",
					"pattern":"^/Users/keith/project/.*"
				},
				"token":{
					"type":"string",
					"default":"ghp_1234567890abcdefABCD"
				},
					"api_key":{
						"type":"string",
						"default":"abc123",
						"examples":["abc123"],
						"enum":["abc123"]
					}
				},
				"patternProperties":{
					"^/Users/keith/project/.*$":{"type":"string"}
				},
				"additionalProperties":false
			}
		}`)}
	conv := validTestConversation("schema-redaction", "done", time.Now())
	store := fakeConversationStore{
		summaries:     []conversation.Summary{{ID: "schema-redaction", UpdatedAt: conv.UpdatedAt}},
		conversations: map[string]conversation.Conversation{"schema-redaction": conv},
	}
	res, err := captureConversations(context.Background(), store, captureOptions{
		OutputDir:        t.TempDir(),
		ToolSchemaSource: staticToolSchemaSource{tools: tools},
	})
	if err != nil {
		t.Fatalf("captureConversations: %v", err)
	}
	if len(res.Written) != 1 {
		t.Fatalf("Written=%v; want 1 trace", res.Written)
	}
	data, err := os.ReadFile(res.Written[0])
	if err != nil {
		t.Fatalf("read trace: %v", err)
	}
	var trace Trace
	if err := json.Unmarshal(data, &trace); err != nil {
		t.Fatalf("unmarshal trace: %v", err)
	}
	if len(trace.Tools) != 1 {
		t.Fatalf("trace.Tools len=%d; want 1", len(trace.Tools))
	}
	toolJSON := string(trace.Tools[0])
	assertClean(t, toolJSON)
	if strings.Contains(toolJSON, "abc123") {
		t.Fatalf("schema default/example/enum kept low-entropy secret: %q", toolJSON)
	}
	for _, want := range []string{"[REDACTED_PATH]/secret.go", "[REDACTED_EMAIL]", "[REDACTED_SECRET]"} {
		if !strings.Contains(toolJSON, want) {
			t.Fatalf("redacted tool schema %q missing %q", toolJSON, want)
		}
	}
	schemas, err := toolSchemaByName(trace.Tools)
	if err != nil {
		t.Fatalf("toolSchemaByName: %v", err)
	}
	if err := schemas["read_file"].Validate(map[string]any{
		"path":                     "[REDACTED_PATH]/secret.go",
		"[REDACTED_PATH]/metadata": "ok",
	}); err != nil {
		t.Fatalf("redacted pattern should match redacted path placeholder: %v\nschema=%s", err, toolJSON)
	}
}

func TestCaptureConversationsSkipsConversationWithUndeclaredTool(t *testing.T) {
	tools := []json.RawMessage{json.RawMessage(`{"name":"read_file","inputSchema":{"type":"object"}}`)}
	conv := conversation.Conversation{
		ID:        "bad",
		Messages:  buildToolCallConvo("undeclared_tool"),
		UpdatedAt: time.Now(),
	}
	store := fakeConversationStore{
		summaries:     []conversation.Summary{{ID: "bad", UpdatedAt: conv.UpdatedAt}},
		conversations: map[string]conversation.Conversation{"bad": conv},
	}
	res, err := captureConversations(context.Background(), store, captureOptions{
		OutputDir:        t.TempDir(),
		ToolSchemaSource: staticToolSchemaSource{tools: tools},
	})
	if err != nil {
		t.Fatalf("captureConversations: %v", err)
	}
	if len(res.Written) != 0 {
		t.Fatalf("Written=%v; want 0", res.Written)
	}
	if len(res.Skipped) != 1 || !strings.Contains(res.Skipped[0], "not in MCP snapshot") {
		t.Fatalf("Skipped=%v; want one entry citing 'not in MCP snapshot'", res.Skipped)
	}
}

func TestCaptureConversationsConfiguredEmptySnapshotSkipsToolConversation(t *testing.T) {
	conv := conversation.Conversation{
		ID:        "empty-snapshot",
		Messages:  buildToolCallConvo("read_file"),
		UpdatedAt: time.Now(),
	}
	store := fakeConversationStore{
		summaries:     []conversation.Summary{{ID: "empty-snapshot", UpdatedAt: conv.UpdatedAt}},
		conversations: map[string]conversation.Conversation{"empty-snapshot": conv},
	}
	res, err := captureConversations(context.Background(), store, captureOptions{
		OutputDir:        t.TempDir(),
		ToolSchemaSource: staticToolSchemaSource{}, // configured source, authoritative empty snapshot
	})
	if err != nil {
		t.Fatalf("captureConversations: %v", err)
	}
	if len(res.Written) != 0 {
		t.Fatalf("Written=%v; want 0", res.Written)
	}
	if len(res.Skipped) != 1 || !strings.Contains(res.Skipped[0], "not in MCP snapshot") {
		t.Fatalf("Skipped=%v; want one entry citing 'not in MCP snapshot'", res.Skipped)
	}
}

// buildToolCallConvo returns a minimal valid conversation whose assistant
// turn calls a single named tool. Used by skip-on-undeclared tests.
func buildToolCallConvo(toolName string) []conversation.Message {
	args := []byte(`{}`)
	tc := []byte(`[{"name":"` + toolName + `","arguments":` + string(args) + `}]`)
	return []conversation.Message{
		{Role: "system", Content: "sys"},
		{Role: "user", Content: "go"},
		{Role: "assistant", Content: "", ToolCalls: tc},
		{Role: "tool", Content: "result", ToolCallID: "1", ToolName: toolName},
		{Role: "assistant", Content: "done"},
	}
}

func TestCaptureConversationsNilSourceLeavesEmptyTools(t *testing.T) {
	conv := conversation.Conversation{
		ID:        "c1",
		Messages:  []conversation.Message{{Role: "system", Content: "s"}, {Role: "user", Content: "u"}, {Role: "assistant", Content: "a"}},
		UpdatedAt: time.Now(),
	}
	store := fakeConversationStore{
		summaries:     []conversation.Summary{{ID: "c1", UpdatedAt: conv.UpdatedAt}},
		conversations: map[string]conversation.Conversation{"c1": conv},
	}
	outDir := t.TempDir()
	res, err := captureConversations(context.Background(), store, captureOptions{
		OutputDir: outDir, // ToolSchemaSource left nil
	})
	if err != nil {
		t.Fatalf("captureConversations: %v", err)
	}
	if len(res.Written) != 1 {
		t.Fatalf("Written=%v; want 1", res.Written)
	}
	data, _ := os.ReadFile(res.Written[0])
	var trace Trace
	_ = json.Unmarshal(data, &trace)
	if len(trace.Tools) != 0 {
		t.Fatalf("trace.Tools=%v; want empty when no source configured", trace.Tools)
	}
}

func TestCaptureConversationsAppliesSampleAfterEnrichment(t *testing.T) {
	// 4 conversations, one of them with an undeclared tool that will be
	// dropped during enrichment. Spec asks for n=2 — the manifest must
	// list exactly the 2 written traces (not 2 of the 4 original
	// candidates).
	tools := []json.RawMessage{json.RawMessage(`{"name":"read_file","inputSchema":{"type":"object"}}`)}
	store := makeStoreWithOneUndeclared("undeclared_tool", 4)
	outDir := t.TempDir()
	spec, _ := parseCaptureSample("n=2,stratify=turn-count")
	res, err := captureConversations(context.Background(), store, captureOptions{
		OutputDir:        outDir,
		ToolSchemaSource: staticToolSchemaSource{tools: tools},
		SampleSpec:       &spec,
		SampleSeed:       42,
		Now:              time.Now,
	})
	if err != nil {
		t.Fatalf("captureConversations: %v", err)
	}
	if len(res.Written) != 2 {
		t.Fatalf("Written=%d; want 2 (post-sample)", len(res.Written))
	}
	manifestPath := filepath.Join(outDir, "_sample-manifest.json")
	data, err := os.ReadFile(manifestPath)
	if err != nil {
		t.Fatalf("read manifest: %v", err)
	}
	var manifest sampleManifest
	if err := json.Unmarshal(data, &manifest); err != nil {
		t.Fatalf("unmarshal manifest: %v", err)
	}
	if len(manifest.SampledIDs) != 2 {
		t.Fatalf("manifest.SampledIDs=%v; want 2", manifest.SampledIDs)
	}
	for _, id := range manifest.SampledIDs {
		if strings.Contains(id, "undeclared") {
			t.Fatalf("manifest lists dropped trace %q", id)
		}
	}
}

// makeStoreWithOneUndeclared returns a fakeConversationStore with N
// conversations. Each is a valid 5-message tool-call convo using
// "read_file"; the last conversation instead uses the supplied
// undeclared tool name (so it will fail validateTrace under any
// snapshot that doesn't declare it).
func makeStoreWithOneUndeclared(undeclared string, n int) fakeConversationStore {
	now := time.Now()
	summaries := make([]conversation.Summary, n)
	conversations := make(map[string]conversation.Conversation, n)
	for i := 0; i < n; i++ {
		id := fmt.Sprintf("c-%03d", i)
		toolName := "read_file"
		if i == n-1 {
			toolName = undeclared
		}
		conv := conversation.Conversation{
			ID:        id,
			Messages:  buildToolCallConvo(toolName),
			UpdatedAt: now.Add(-time.Duration(i) * time.Minute),
		}
		summaries[i] = conversation.Summary{ID: id, UpdatedAt: conv.UpdatedAt}
		conversations[id] = conv
	}
	return fakeConversationStore{summaries: summaries, conversations: conversations}
}
