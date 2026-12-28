package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/kstruzzieri/go-llm/conversation"
	"github.com/kstruzzieri/go-llm/internal/datadir"
	"github.com/kstruzzieri/go-llm/internal/pathguard"
	"github.com/kstruzzieri/go-llm/internal/sqlitedsn"
	"github.com/kstruzzieri/go-llm/memory"
	"github.com/kstruzzieri/go-llm/provider"
	_ "modernc.org/sqlite"
)

// validSessionName restricts explicit -session ids so display, DB keys, and any
// future session commands stay boring.
var validSessionName = regexp.MustCompile(`^[A-Za-z0-9._-]+$`)

// validNamespacedSessionID accepts session ids that golem itself prints.
// Bare names are still mapped to user:<name> for CLI ergonomics.
var validNamespacedSessionID = regexp.MustCompile(`^(golem|user|workspace):[A-Za-z0-9._-]+$`)

// sessionIDOpts selects which session id to use. Precedence (highest first):
// fresh, explicit, then the per-workspace default.
type sessionIDOpts struct {
	fresh    bool
	explicit string // raw -session value
	root     string // canonical absolute workspace root
}

// resolveSessionID derives the keyed session id. fresh => a new unique
// "golem:<uuid>"; explicit => either a printed namespaced id or validated
// "user:<id>"; default => a stable "workspace:<sha256(root) prefix>".
func resolveSessionID(o sessionIDOpts) (string, error) {
	if o.fresh {
		return "golem:" + conversation.NewID(), nil
	}
	if o.explicit != "" {
		e := strings.TrimSpace(o.explicit)
		if e == "" {
			return "", fmt.Errorf("golem: -session must not be blank")
		}
		if strings.Contains(e, ":") {
			if !validNamespacedSessionID.MatchString(e) {
				return "", fmt.Errorf("golem: invalid -session %q: use a printed golem:, workspace:, or user: id, or a bare name with characters A-Z a-z 0-9 . _ -", e)
			}
			return e, nil
		}
		if !validSessionName.MatchString(e) {
			return "", fmt.Errorf("golem: invalid -session %q: allowed characters are A-Z a-z 0-9 . _ -", e)
		}
		return "user:" + e, nil
	}
	return workspaceID(o.root), nil
}

// dataDirBase resolves the per-user data dir base. Delegates to the shared
// resolver so the CLI and the embeddable runtime agree on the same paths.
func dataDirBase(getenv func(string) string) (string, error) {
	return datadir.Base(getenv)
}

// sessionDBPath locates the session DB OUTSIDE the repo, under the per-user data
// dir ($XDG_DATA_HOME/golem/sessions.db, else ~/.local/share/golem/sessions.db).
func sessionDBPath(getenv func(string) string) (string, error) {
	return datadir.SessionDBPath(getenv)
}

func sessionDBPathForWorkspace(getenv func(string) string, root string) (string, error) {
	dbPath, err := sessionDBPath(getenv)
	if err != nil {
		return "", err
	}
	if err := validateSessionDBOutsideWorkspace(dbPath, root); err != nil {
		return "", err
	}
	return dbPath, nil
}

func validateSessionDBOutsideWorkspace(dbPath, root string) error {
	return validatePathOutsideWorkspace(dbPath, root)
}

// validatePathOutsideWorkspace rejects a path that is the workspace root itself
// or nested inside it. Used for both the session DB and the index DB so neither
// can land inside the indexed/edited tree.
func validatePathOutsideWorkspace(p, root string) error {
	return pathguard.ValidateOutside(p, root)
}

// dataPathError is a store or key path golem could not place in its data
// directory: there is none, or the path resolves inside the workspace. Its
// Error() and chain are the cause's own; it adds the startup repairs (rows B1
// and B2) for a late mount's line (#917). path is golem's own path for the
// store or key, never the resolved one inside the workspace.
type dataPathError struct {
	path string // "" when there is no data directory
	err  error
}

func (e *dataPathError) Error() string { return e.err.Error() }

func (e *dataPathError) Unwrap() error { return e.err }

// humanFacts is what is wrong, then the repair; nothing for a cause that is
// neither, so the failure view reads on below it. The repair says "then run
// golem again": the fact prints in the REPL, at -p's fatal line and in
// subcommands alike, and its lead is "golem: " at main.
func (e *dataPathError) humanFacts() []string {
	switch {
	case errors.Is(e.err, datadir.ErrNoDataDir):
		return []string{"the data directory could not be found", "set HOME or XDG_DATA_HOME to an absolute path, then run golem again"}
	case errors.Is(e.err, pathguard.ErrInsideRoot):
		return []string{dataPathFact(e.path) + " resolves inside this workspace",
			"set XDG_DATA_HOME to a folder outside it, or remove the link that leads into it, then run golem again"}
	}
	return nil
}

// dataPathField is one of golem's data paths for a human line, screened
// (screenedField). Its folders come from HOME or XDG_DATA_HOME, so a
// credential-shaped folder name prints as the placeholder (#917). It prints
// whole: a success line names a path the user keeps (the index, a new
// signing key). A failure fact uses dataPathFact.
func dataPathField(p string) string { return screenedField(p) }

// dataPathFact is dataPathField for a failure fact, bounded (#917 I5): a path
// whose screened form passes the field cap prints as "…" and its last
// element, the name golem chose, never as a path cut partway, which could
// name another file. The last element prints only when both screens leave
// it untouched: the whole path's, since a redaction can run across a
// separator and the element alone would lose the key that marked it (#917
// NB1), and the element's own, a second check kept from when a scan of the
// whole path could step past a label the element carries (a rejected
// "Bearer" body that runs over a separator; the scanner examines that label
// since #934). Otherwise, or when even that is too long, it prints as a fixed
// description. filepath.Base takes the last element of both, so a trailing
// separator does not hide it.
func dataPathFact(p string) string {
	whole := dataPathField(p)
	if utf8.RuneCountInString(whole) <= fieldCapRunes {
		return whole
	}
	base := filepath.Base(p)
	shown := displayField(base)
	last := filepath.Base(whole)
	if tail := fieldEllipsis + string(filepath.Separator) + last; last == shown && screenedField(base) == shown && utf8.RuneCountInString(tail) <= fieldCapRunes {
		return tail
	}
	return "(a path too long to show)"
}

// screenedField is displayField with credential spans redacted from the raw
// text and again from the cleaned text: escaping can join a token to the
// letter before it ("\tsk-...") or change its spelling, so neither scan alone
// sees both (#917).
func screenedField(s string) string { return indexDiagnostic(displayField(indexDiagnostic(s))) }

const (
	sessionDirMode  os.FileMode = 0o700
	sessionFileMode os.FileMode = 0o600
)

// session is golem's per-process view of one persistent conversation. The store
// is the source of truth; the in-memory buffer is loaded once at startup and
// re-saved after each successful turn. Revisions refuse stale snapshots from
// concurrent writers; failed saves leave the cached snapshot intact.
type session struct {
	db                *sql.DB
	dbPath            string // retained so record/clear can re-secure sidecars after each write
	store             conversation.Store
	id                string
	revision          int64
	msgs              []conversation.Message
	summary           *conversation.DurableSummary
	authors           []provider.ModelIdentity
	attributedDirty   map[string]string
	unattributedDirty map[string]bool
}

type persistedSessionAuthorState struct {
	Authors           []provider.ModelIdentity `json:"authors,omitempty"`
	AttributedDirty   map[string]string        `json:"attributed_dirty,omitempty"`
	UnattributedDirty map[string]bool          `json:"unattributed_dirty,omitempty"`
}

func normalizeAuthorState(
	authors []provider.ModelIdentity,
	attributed map[string]string,
	unattributed map[string]bool,
) ([]provider.ModelIdentity, map[string]string, map[string]bool) {
	var normAuthors []provider.ModelIdentity
	for _, id := range authors {
		normAuthors = provider.AppendUniqueModelIdentity(normAuthors, id)
	}
	var normAttr map[string]string
	if len(attributed) > 0 {
		normAttr = maps.Clone(attributed)
	}
	var normUnattr map[string]bool
	for p, dirty := range unattributed {
		if !dirty {
			continue
		}
		if normUnattr == nil {
			normUnattr = make(map[string]bool, len(unattributed))
		}
		normUnattr[p] = true
	}
	return normAuthors, normAttr, normUnattr
}

func sessionAuthorTableExists(ctx context.Context, db *sql.DB) (bool, error) {
	var one int
	err := db.QueryRowContext(ctx, `SELECT 1 FROM sqlite_schema WHERE type = 'table' AND name = 'session_author_models'`).Scan(&one)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return true, nil
}

func loadSessionAuthorState(ctx context.Context, db *sql.DB, id string) ([]provider.ModelIdentity, map[string]string, map[string]bool, error) {
	if db == nil || id == "" {
		return nil, nil, nil, nil
	}
	exists, err := sessionAuthorTableExists(ctx, db)
	if err != nil || !exists {
		return nil, nil, nil, err
	}
	var raw string
	err = db.QueryRowContext(ctx, `SELECT state_json FROM session_author_models WHERE session_id = ?`, id).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil, nil, nil
	}
	if err != nil {
		return nil, nil, nil, err
	}
	var payload persistedSessionAuthorState
	if err := json.Unmarshal([]byte(raw), &payload); err != nil {
		return nil, nil, nil, err
	}
	authors, attr, unattr := normalizeAuthorState(payload.Authors, payload.AttributedDirty, payload.UnattributedDirty)
	return authors, attr, unattr, nil
}

// The conversation store deletes the conversation and search index in one
// transaction. Include author metadata in that transaction, even on databases
// created before this trigger was installed.
const sessionAuthorCleanup = `CREATE TRIGGER IF NOT EXISTS conversations_delete_authors
	AFTER DELETE ON conversations BEGIN
		DELETE FROM session_author_models WHERE session_id = OLD.id;
	END`

func (s *session) saveAuthorState(
	ctx context.Context,
	authors []provider.ModelIdentity,
	attributed map[string]string,
	unattributed map[string]bool,
) error {
	if s == nil || s.db == nil {
		return nil
	}
	if _, err := s.db.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS session_author_models (session_id TEXT PRIMARY KEY, state_json TEXT NOT NULL)`); err != nil {
		return fmt.Errorf("golem: create session authors: %w", err)
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("golem: begin session authors: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	// Claim the write lock before reading, so concurrent writers serialize
	// without a WAL read-to-write upgrade. The placeholder rolls back if the
	// session changed or was cleared while this turn was running.
	if _, err := tx.ExecContext(ctx, `INSERT INTO session_author_models (session_id, state_json)
		VALUES (?, '{}') ON CONFLICT(session_id) DO NOTHING`, s.id); err != nil {
		return fmt.Errorf("golem: claim session authors: %w", err)
	}
	var raw string
	err = tx.QueryRowContext(ctx, `SELECT a.state_json FROM session_author_models a
		JOIN conversations c ON c.id = a.session_id WHERE a.session_id = ? AND c.revision = ?`, s.id, s.revision).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return &conversation.ConflictError{ID: s.id, ExpectedRevision: s.revision}
	}
	if err != nil {
		return fmt.Errorf("golem: read current session authors: %w", err)
	}
	var current persistedSessionAuthorState
	if err := json.Unmarshal([]byte(raw), &current); err != nil {
		return fmt.Errorf("golem: decode current session authors: %w", err)
	}
	// Authors accumulate across turns. Dirty paths describe the latest
	// workspace snapshot, so a reverted file must not be unioned back in.
	merged, attr, unattr := normalizeAuthorState(append(current.Authors, authors...), attributed, unattributed)
	data, err := json.Marshal(persistedSessionAuthorState{
		Authors: merged, AttributedDirty: attr, UnattributedDirty: unattr,
	})
	if err != nil {
		return fmt.Errorf("golem: encode session authors: %w", err)
	}
	if _, err := tx.ExecContext(ctx, sessionAuthorCleanup); err != nil {
		return fmt.Errorf("golem: install session author cleanup: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `UPDATE session_author_models SET state_json = ? WHERE session_id = ?`, string(data), s.id); err != nil {
		return fmt.Errorf("golem: update session authors: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("golem: commit session authors: %w", err)
	}
	s.authors, s.attributedDirty, s.unattributedDirty = merged, attr, unattr
	_ = chmodDBFiles(s.dbPath)
	return nil
}

// sessionInfo is the startup disclosure for one resolved session.
type sessionInfo struct {
	id        string
	resumed   bool
	msgCount  int
	updatedAt time.Time
}

// line renders the human-facing startup notice for the session.
func (i sessionInfo) line() string {
	if !i.resumed {
		return "session: " + i.id + " (new)"
	}
	return fmt.Sprintf("session: %s resumed, %s, updated %s",
		i.id, plural(i.msgCount, "message", "messages"), i.updatedAt.Format("2006-01-02 15:04"))
}

// openSession prepares the hardened DB file, opens it WAL-mode, runs migrations,
// and loads the keyed conversation. A missing row is a new session (not an
// error); any other load error is surfaced so the caller can disable + report.
func openSession(ctx context.Context, dbPath, id string) (*session, sessionInfo, error) {
	// The DSN gives every connection a 5s busy_timeout, including
	// replacements database/sql opens after a context-cancelled statement.
	// disk is the file SQLite opens for it; it is the one prepared and
	// secured, never the raw path (#648), and it is not resolved again
	// (#891). The resolution runs before anything is created, so an input it
	// rejects leaves nothing behind.
	target, err := sqlitedsn.ResolveTarget(dbPath, sqlitedsn.Options{Form: sqlitedsn.Lexical, Policy: sqlitedsn.ReadWrite, Busy: 5 * time.Second})
	if err != nil {
		return nil, sessionInfo{}, fmt.Errorf("golem: open session db %q: %w", dbPath, err)
	}
	disk := target.Disk
	if err := memory.PrepareResolvedDBFile(disk); err != nil {
		return nil, sessionInfo{}, err
	}
	db, err := sql.Open("sqlite", target.DSN)
	if err != nil {
		return nil, sessionInfo{}, fmt.Errorf("golem: open session db %q: %w", dbPath, err)
	}
	// One connection serializes writes.
	db.SetMaxOpenConns(1)
	if err := sqlitedsn.CheckMainFile(ctx, db, disk); err != nil {
		_ = db.Close()
		return nil, sessionInfo{}, fmt.Errorf("golem: open session db %q: %w", dbPath, err)
	}
	// EnableWAL retries the switch when another opener races it.
	if err := sqlitedsn.EnableWAL(ctx, db); err != nil {
		_ = db.Close()
		return nil, sessionInfo{}, fmt.Errorf("golem: session db PRAGMA journal_mode=WAL: %w", err)
	}
	store, err := conversation.NewStore(ctx, db) // runs migrations (may create -wal/-shm)
	if err != nil {
		_ = db.Close()
		return nil, sessionInfo{}, &storeStageError{stage: storeSchema, err: fmt.Errorf("golem: init session store: %w", err)}
	}
	if err := memory.SecureResolvedDBFiles(disk); err != nil {
		_ = db.Close()
		return nil, sessionInfo{}, &storeStageError{stage: storeSecure, err: err}
	}

	s := &session{db: db, dbPath: disk, store: store, id: id}
	info := sessionInfo{id: id}
	conv, lerr := store.Load(ctx, id)
	switch {
	case lerr == nil:
		authors, attr, unattr, aerr := loadSessionAuthorState(ctx, db, id)
		if aerr != nil {
			_ = db.Close()
			return nil, sessionInfo{}, &storeStageError{stage: storeLoad, err: fmt.Errorf("golem: load session authors %q: %w", id, aerr)}
		}
		s.revision = conv.Revision
		s.msgs = conv.Messages
		s.summary = cloneDurableSummary(conv.DurableSummary)
		s.authors = authors
		s.attributedDirty = attr
		s.unattributedDirty = unattr
		info.resumed = len(conv.Messages) > 0
		info.msgCount = len(conv.Messages)
		info.updatedAt = conv.UpdatedAt
	case errors.Is(lerr, conversation.ErrNotFound):
		// new session; nothing to load
	default:
		_ = db.Close()
		return nil, sessionInfo{}, &storeStageError{stage: storeLoad, err: fmt.Errorf("golem: load session %q: %w", id, lerr)}
	}
	return s, info, nil
}

// record appends the user line + final answer and persists the conversation.
// It only mutates the in-memory buffer after Save succeeds, so a failed save
// cannot leak an unsaved turn into future history() output or a later successful save.
func (s *session) record(ctx context.Context, userLine, answer string) error {
	return s.recordMessages(ctx, []conversation.Message{
		{Role: "user", Content: userLine},
		{Role: "assistant", Content: answer},
	})
}

func (s *session) recordMessages(ctx context.Context, msgs []conversation.Message) error {
	next := append(append([]conversation.Message{}, s.msgs...), msgs...)
	revision, err := s.store.Save(ctx, conversation.Conversation{
		ID:             s.id,
		Revision:       s.revision,
		Title:          sessionTitle(next),
		Messages:       next,
		DurableSummary: cloneDurableSummary(s.summary),
	})
	if err != nil {
		return err
	}
	s.revision = revision
	s.msgs = next
	// A -wal/-shm sidecar left with looser bits keeps them; re-secure them (the
	// WAL can hold un-checkpointed message text).
	_ = chmodDBFiles(s.dbPath)
	return nil
}

// history maps the persisted conversation to real-role chat messages for the
// agent runtime's Request.History seam. No trimming: ContextManager.Assemble is
// the single authority that bounds model-visible context. Rows outside the
// runtime allowlist (non user/assistant role or empty content) are skipped
// defensively, so a foreign or corrupt stored turn cannot brick the session.
// Nil-safe: a nil session (e.g. --no-session) yields nil.
func (s *session) history() []provider.ChatMessage {
	if s == nil || len(s.msgs) == 0 {
		return nil
	}
	out := make([]provider.ChatMessage, 0, len(s.msgs))
	for _, m := range s.msgs {
		// Skip any row the agent runtime's allowlist would reject (non
		// user/assistant role, or empty content) so a single foreign or corrupt
		// stored turn cannot brick the session by failing validateHistory on
		// every future run. record() only writes valid turns; this is defensive.
		if m.Role != "user" && m.Role != "assistant" {
			continue
		}
		if m.Content == "" {
			continue
		}
		out = append(out, provider.ChatMessage{Role: m.Role, Content: m.Content})
	}
	return out
}

func (s *session) historySummary() string {
	if s == nil || s.summary == nil {
		return ""
	}
	return s.summary.Content
}

// sessionTitle is the first user line, truncated, for nicer future listings.
func sessionTitle(msgs []conversation.Message) string {
	for _, m := range msgs {
		if m.Role == "user" {
			return truncateRunes(strings.TrimSpace(m.Content), 60)
		}
	}
	return ""
}

func truncateRunes(s string, max int) string {
	rs := []rune(s)
	if len(rs) <= max {
		return s
	}
	return string(rs[:max])
}

// clear deletes the persisted row and empties the in-memory buffer.
func (s *session) clear(ctx context.Context) error {
	if s.db != nil {
		exists, err := sessionAuthorTableExists(ctx, s.db)
		if err != nil {
			return fmt.Errorf("golem: check session authors: %w", err)
		}
		if exists {
			if _, err := s.db.ExecContext(ctx, sessionAuthorCleanup); err != nil {
				return fmt.Errorf("golem: install session author cleanup: %w", err)
			}
		}
	}
	if err := s.store.Delete(ctx, s.id); err != nil {
		return err
	}
	s.revision = 0
	s.msgs = nil
	s.summary = nil
	s.authors = nil
	s.attributedDirty = nil
	s.unattributedDirty = nil
	_ = chmodDBFiles(s.dbPath)
	return nil
}

// renew switches to a fresh persistent session id and clears the buffer.
func (s *session) renew() {
	s.id = "golem:" + conversation.NewID()
	s.revision = 0
	s.msgs = nil
	s.summary = nil
	s.authors = nil
	s.attributedDirty = nil
	s.unattributedDirty = nil
}

func (s *session) switchTo(ctx context.Context, id string) (sessionInfo, error) {
	conv, err := s.store.Load(ctx, id)
	if err != nil {
		return sessionInfo{}, err
	}
	authors, attr, unattr, aerr := loadSessionAuthorState(ctx, s.db, id)
	if aerr != nil {
		return sessionInfo{}, aerr
	}
	s.id = id
	s.revision = conv.Revision
	s.msgs = conv.Messages
	s.summary = cloneDurableSummary(conv.DurableSummary)
	s.authors = authors
	s.attributedDirty = attr
	s.unattributedDirty = unattr
	return sessionInfo{
		id:        id,
		resumed:   len(conv.Messages) > 0,
		msgCount:  len(conv.Messages),
		updatedAt: conv.UpdatedAt,
	}, nil
}

func cloneDurableSummary(in *conversation.DurableSummary) *conversation.DurableSummary {
	if in == nil {
		return nil
	}
	out := *in
	return &out
}

// Close releases the DB. Nil-safe and idempotent enough for defer.
func (s *session) Close() error {
	if s == nil || s.db == nil {
		return nil
	}
	return s.db.Close()
}

// prepareDBFile creates the DB's parent dir (0700) and file (0600).
// Delegates to the shared hardened-open primitives in memory/ (#237
// invariants live once).
func prepareDBFile(path string) error {
	return memory.PrepareDBFile(path)
}

// chmodDBFiles re-secures the DB file and -wal/-shm sidecars (0600).
// Delegates to memory.SecureDBFiles.
func chmodDBFiles(path string) error {
	return memory.SecureDBFiles(path)
}
