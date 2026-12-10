package runview

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"

	agenttools "github.com/kstruzzieri/go-llm/agent/tools"
	"github.com/kstruzzieri/go-llm/internal/pathguard"
	"github.com/kstruzzieri/go-llm/internal/sqlitedsn"
	"github.com/kstruzzieri/go-llm/signing"

	"modernc.org/sqlite"
	sqlite3 "modernc.org/sqlite/lib"
)

const supportedCheckpointSchemaVersion = 3

type auditStoreObservation struct {
	files [4]os.FileInfo
	dir   os.FileInfo
}

type keyFileObservation struct {
	info   os.FileInfo
	exists bool
	unsafe bool
}

func (r *Reader) readReceipts(ctx context.Context) ReceiptLedger {
	baseLedger := ReceiptLedger{
		State:       LedgerStateWorkspaceUnavailable,
		KeyState:    KeyStateUnavailable,
		ScopeNotice: ReceiptsScopeNotice,
		WindowLimit: maxReceiptsWindow,
		Receipts:    []ReceiptEntry{},
	}

	canonical, err := r.canonicalWorkspace()
	if err != nil {
		return baseLedger
	}
	wsHash := agenttools.ContentHash([]byte(canonical))
	baseLedger.WorkspaceHashShort = shortPrefix(wsHash, 12)

	base, err := r.resolveDataDirBase()
	if err != nil {
		baseLedger.State = LedgerStateUnavailable
		return baseLedger
	}

	dbPath := filepath.Join(base, "golem", "checkpoints", wsHash+".db")
	keyPath := filepath.Join(base, "golem", "signing", "agent-ed25519.pem")
	if isUNCOrDoubleSlash(dbPath) || pathguard.ValidateOutside(dbPath, canonical) != nil {
		baseLedger.State = LedgerStateUnavailable
		return baseLedger
	}

	before, err := observeAuditStore(dbPath)
	if err != nil {
		baseLedger.State = LedgerStateUnavailable
		return baseLedger
	}
	if before.files[0] == nil {
		baseLedger.State = LedgerStateNotPresent
		return baseLedger
	}
	// Refuse nonempty -wal or -journal sidecars matching audit_store.go.
	for _, idx := range []int{1, 3} {
		if before.files[idx] != nil && before.files[idx].Size() > 0 {
			baseLedger.State = LedgerStateActiveJournal
			return baseLedger
		}
	}

	keyPathSafe := !isUNCOrDoubleSlash(keyPath) && pathguard.ValidateOutside(keyPath, canonical) == nil
	keyObs := observeKeyFile(keyPath, keyPathSafe)

	// Fast path: reuse verified ledger when both DB sidecars and key file stats
	// are completely unchanged since the last verified read.
	if cached, ok := r.loadCachedLedger(dbPath, before, keyPath, keyObs); ok {
		return cached
	}

	ledger, cacheable := r.scanReceiptLedger(ctx, dbPath, before, keyPath, keyPathSafe, wsHash)
	ledger.WorkspaceHashShort = baseLedger.WorkspaceHashShort
	ledger.ScopeNotice = ReceiptsScopeNotice
	ledger.WindowLimit = maxReceiptsWindow
	if ledger.Receipts == nil {
		ledger.Receipts = []ReceiptEntry{}
	}
	if cacheable {
		r.storeCachedLedger(dbPath, before, keyPath, keyObs, ledger)
	}
	return ledger
}

func (r *Reader) loadCachedLedger(dbPath string, dbObs auditStoreObservation, keyPath string, keyObs keyFileObservation) (ReceiptLedger, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	c := r.cachedLedger
	if c == nil || c.dbPath != dbPath || c.keyPath != keyPath {
		return ReceiptLedger{}, false
	}
	if !auditStoreUnchanged(c.dbObs, dbObs) || !keyObsUnchanged(c.keyObs, keyObs) {
		return ReceiptLedger{}, false
	}
	cp := c.ledger
	cp.Receipts = slices.Clone(c.ledger.Receipts)
	return cp, true
}

func (r *Reader) storeCachedLedger(dbPath string, dbObs auditStoreObservation, keyPath string, keyObs keyFileObservation, ledger ReceiptLedger) {
	r.mu.Lock()
	defer r.mu.Unlock()
	cp := ledger
	cp.Receipts = slices.Clone(ledger.Receipts)
	r.cachedLedger = &cachedReceiptLedger{
		dbPath:  dbPath,
		dbObs:   dbObs,
		keyPath: keyPath,
		keyObs:  keyObs,
		ledger:  cp,
	}
}

func (r *Reader) scanReceiptLedger(
	ctx context.Context,
	dbPath string,
	before auditStoreObservation,
	keyPath string,
	keyPathSafe bool,
	wsHash string,
) (ledger ReceiptLedger, cacheable bool) {
	ledger = ReceiptLedger{
		State:    LedgerStateUnavailable,
		KeyState: KeyStateUnavailable,
		Receipts: []ReceiptEntry{},
	}

	target, err := sqlitedsn.ResolveTarget(dbPath, sqlitedsn.Options{
		Form:   sqlitedsn.Literal,
		Policy: sqlitedsn.Snapshot,
	})
	if err != nil {
		return ledger, false
	}

	// Pin resolved target disk file and parent directory to the pre-resolution
	// observation (matching cmd/golem/audit_store.go).
	fileInfo, err := os.Lstat(target.Disk)
	if err != nil || !os.SameFile(fileInfo, before.files[0]) {
		ledger.State = LedgerStateChanged
		return ledger, false
	}
	dirInfo, err := os.Stat(filepath.Dir(target.Disk))
	if err != nil || !os.SameFile(dirInfo, before.dir) {
		ledger.State = LedgerStateChanged
		return ledger, false
	}

	defer func() {
		// Registered first so this post-close comparison runs after db.Close().
		after, aerr := observeAuditStore(dbPath)
		if aerr != nil || !auditStoreUnchanged(before, after) {
			ledger = ReceiptLedger{
				State:    LedgerStateChanged,
				KeyState: ledger.KeyState,
				KeyCode:  ledger.KeyCode,
				Receipts: []ReceiptEntry{},
			}
			cacheable = false
		}
	}()

	db, err := sql.Open("sqlite", target.DSN)
	if err != nil {
		ledger.State = classifySQLiteError(err)
		return ledger, false
	}
	db.SetMaxOpenConns(1)
	defer func() {
		if cerr := db.Close(); cerr != nil {
			ledger = ReceiptLedger{
				State:    classifySQLiteError(cerr),
				KeyState: ledger.KeyState,
				KeyCode:  ledger.KeyCode,
				Receipts: []ReceiptEntry{},
			}
			cacheable = false
		}
	}()

	if err := sqlitedsn.CheckMainFile(ctx, db, target.Disk); err != nil {
		ledger.State = classifySQLiteError(err)
		return ledger, false
	}

	var integrity string
	if err := db.QueryRowContext(ctx, "PRAGMA quick_check(1)").Scan(&integrity); err != nil {
		ledger.State = classifySQLiteError(err)
		return ledger, false
	}
	if integrity != "ok" {
		ledger.State = LedgerStateCorrupt
		return ledger, false
	}

	var version int
	if err := db.QueryRowContext(ctx, "PRAGMA user_version").Scan(&version); err != nil {
		ledger.State = classifySQLiteError(err)
		return ledger, false
	}
	if version != supportedCheckpointSchemaVersion {
		ledger.State = LedgerStateSchemaUnsupported
		return ledger, true
	}

	// Validate mutation_receipts columns and structural invariants only (never
	// querying checkpoints.goal or checkpoint_files.prior_content).
	schemaRows, err := db.QueryContext(ctx, `SELECT sequence, mutation_id, intent_json, applied_json FROM mutation_receipts LIMIT 0`)
	if err != nil {
		ledger.State = classifySchemaError(err)
		return ledger, false
	}
	if err := schemaRows.Close(); err != nil {
		ledger.State = classifySQLiteError(err)
		return ledger, false
	}

	var badStructure bool
	err = db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM mutation_receipts WHERE typeof(sequence)!='integer' OR sequence<=0 OR typeof(mutation_id)!='text' OR intent_json IS NULL)
 OR EXISTS(SELECT 1 FROM mutation_receipts GROUP BY sequence HAVING COUNT(*)>1)
 OR EXISTS(SELECT 1 FROM mutation_receipts GROUP BY mutation_id HAVING COUNT(*)>1)`).Scan(&badStructure)
	if err != nil {
		ledger.State = classifySQLiteError(err)
		return ledger, false
	}
	if badStructure {
		ledger.State = LedgerStateSchemaUnsupported
		return ledger, false
	}

	// Load public verifier via signing.LoadEd25519 -> Verifier() and drop the
	// private signer immediately. Never create keys or leak raw paths/errors.
	verifier, keyState, keyCode := loadReceiptVerifier(keyPath, keyPathSafe)
	ledger.KeyState = keyState
	ledger.KeyCode = keyCode

	// Query at most maxReceiptsWindow+1 rows to detect truncation cleanly.
	rows, err := db.QueryContext(ctx,
		`SELECT sequence, mutation_id, intent_json, applied_json FROM mutation_receipts ORDER BY sequence DESC LIMIT ?`,
		maxReceiptsWindow+1,
	)
	if err != nil {
		ledger.State = classifySQLiteError(err)
		return ledger, false
	}

	type rawReceiptRow struct {
		sequence    int64
		mutationID  string
		intentJSON  string
		appliedJSON sql.NullString
	}
	var rawRows []rawReceiptRow
	for rows.Next() {
		var rr rawReceiptRow
		if err = rows.Scan(&rr.sequence, &rr.mutationID, &rr.intentJSON, &rr.appliedJSON); err != nil {
			break
		}
		rawRows = append(rawRows, rr)
	}
	if err = errors.Join(err, rows.Err(), rows.Close()); err != nil {
		ledger.State = classifySQLiteError(err)
		return ledger, false
	}

	if len(rawRows) > maxReceiptsWindow {
		ledger.Truncated = true
		rawRows = rawRows[:maxReceiptsWindow]
	}
	if len(rawRows) == 0 {
		ledger.State = LedgerStateEmpty
		return ledger, true
	}

	entries := make([]ReceiptEntry, 0, len(rawRows))
	for _, rr := range rawRows {
		entry, verr := verifyReceiptRow(ctx, rr.sequence, rr.mutationID, rr.intentJSON, rr.appliedJSON, wsHash, verifier)
		if verr != nil {
			// Context cancelled/timed out mid-verification: never misclassify as
			// invalid and never cache a partial/cancelled ledger.
			ledger.State = LedgerStateUnavailable
			ledger.Receipts = []ReceiptEntry{}
			ledger.Counts = ReceiptCounts{}
			return ledger, false
		}
		entries = append(entries, entry)
		ledger.Counts.Total++
		switch entry.Status {
		case ReceiptStatusVerifiedApplied:
			ledger.Counts.VerifiedApplied++
		case ReceiptStatusVerifiedIntentOnly:
			ledger.Counts.VerifiedIntentOnly++
		case ReceiptStatusUnverifiedKeyUnavailable:
			ledger.Counts.UnverifiedKeyUnavailable++
		case ReceiptStatusUnverifiedKeyMismatch:
			ledger.Counts.UnverifiedKeyMismatch++
		default:
			ledger.Counts.Invalid++
		}
	}

	if ctx.Err() != nil {
		ledger.State = LedgerStateUnavailable
		ledger.Receipts = []ReceiptEntry{}
		ledger.Counts = ReceiptCounts{}
		return ledger, false
	}

	ledger.State = LedgerStateOK
	ledger.Receipts = entries
	return ledger, true
}

func loadReceiptVerifier(keyPath string, keyPathSafe bool) (signing.Verifier, string, string) {
	if !keyPathSafe {
		return nil, KeyStateUnsafe, KeyCodeUnsafePath
	}
	signer, err := signing.LoadEd25519(keyPath)
	if err != nil {
		switch {
		case errors.Is(err, os.ErrNotExist), errors.Is(err, signing.ErrUninitializedKey):
			return nil, KeyStateUnavailable, KeyCodeMissing
		case errors.Is(err, signing.ErrInsecureKeyFile),
			errors.Is(err, signing.ErrInsecureKeyDirectory),
			errors.Is(err, signing.ErrKeyFileNotRegular):
			return nil, KeyStateUnsafe, KeyCodeInsecure
		default:
			return nil, KeyStateUnavailable, KeyCodeUnreadable
		}
	}
	return signer.Verifier(), KeyStateAvailable, ""
}

// verifyReceiptRow executes the strict §4.3.2 verification order so structural,
// pairing, and cross-workspace failures always classify as "invalid" even when
// the signing key is missing or rotated.
func verifyReceiptRow(
	ctx context.Context,
	seq int64,
	mutationID string,
	intentJSON string,
	appliedJSON sql.NullString,
	workspaceHash string,
	verifier signing.Verifier,
) (ReceiptEntry, error) {
	if err := ctx.Err(); err != nil {
		return ReceiptEntry{}, err
	}
	entry := ReceiptEntry{
		Sequence:   seq,
		MutationID: mutationID,
		Status:     ReceiptStatusInvalid,
		Operation:  "unknown",
	}

	// Step 1: strict decode of intent_json (and applied_json if present) +
	// intent/applied field pairing.
	intent, err := agenttools.DecodeMutationReceipt([]byte(intentJSON))
	if err != nil || intent.Body.Kind != "intent" || intent.Body.MutationID != mutationID {
		return entry, nil
	}
	entry.Timestamp = intent.Body.Timestamp
	entry.Operation = receiptOperation(intent.Body)
	entry.UndoOf = intent.Body.UndoOf
	entry.AgentIDShort = shortPrefix(intent.Body.AgentID, 12)
	entry.BeforeHashShort = shortHashOrAbsent(intent.Body.BeforeHash)
	entry.AfterHashShort = shortHashOrAbsent(intent.Body.AfterHash)

	var applied *agenttools.MutationReceipt
	if appliedJSON.Valid {
		dec, aerr := agenttools.DecodeMutationReceipt([]byte(appliedJSON.String))
		if aerr != nil || dec.Body.Kind != "applied" || !intentMatchesApplied(intent.Body, dec.Body) {
			return entry, nil
		}
		applied = &dec
		entry.Timestamp = dec.Body.Timestamp
	}

	// Step 2: verify WorkspaceHash matches current workspace.
	if intent.Body.WorkspaceHash != workspaceHash {
		return entry, nil
	}

	// Step 4: key unavailable.
	if verifier == nil {
		entry.Status = ReceiptStatusUnverifiedKeyUnavailable
		return entry, nil
	}

	// Step 5: key ID or algorithm mismatch (e.g., rotated key).
	if intent.Body.AgentID != verifier.KeyID() || intent.Signature.Alg != verifier.Algorithm() {
		entry.Status = ReceiptStatusUnverifiedKeyMismatch
		return entry, nil
	}
	if applied != nil && (applied.Body.AgentID != verifier.KeyID() || applied.Signature.Alg != verifier.Algorithm()) {
		entry.Status = ReceiptStatusUnverifiedKeyMismatch
		return entry, nil
	}

	// Step 6: cryptographic Ed25519 signature verification on intent (and applied).
	if err := agenttools.VerifyMutationReceipt(ctx, verifier, intent); err != nil {
		if ctx.Err() != nil || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return ReceiptEntry{}, err
		}
		return entry, nil
	}
	if applied != nil {
		if err := agenttools.VerifyMutationReceipt(ctx, verifier, *applied); err != nil {
			if ctx.Err() != nil || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
				return ReceiptEntry{}, err
			}
			return entry, nil
		}
		entry.Status = ReceiptStatusVerifiedApplied
		return entry, nil
	}
	entry.Status = ReceiptStatusVerifiedIntentOnly
	return entry, nil
}

func intentMatchesApplied(intent, applied agenttools.MutationReceiptBody) bool {
	if intent.MutationID != applied.MutationID ||
		intent.WorkspaceHash != applied.WorkspaceHash ||
		intent.Path != applied.Path ||
		intent.BeforeHash != applied.BeforeHash ||
		intent.AfterHash != applied.AfterHash ||
		intent.AgentID != applied.AgentID ||
		intent.UndoOf != applied.UndoOf {
		return false
	}
	if (intent.AfterMode == nil) != (applied.AfterMode == nil) {
		return false
	}
	if intent.AfterMode != nil && *intent.AfterMode != *applied.AfterMode {
		return false
	}
	return true
}

func receiptOperation(body agenttools.MutationReceiptBody) string {
	switch {
	case body.UndoOf != "":
		return "undo"
	case body.BeforeHash == "absent" && body.AfterHash != "absent":
		return "create"
	case body.BeforeHash != "absent" && body.AfterHash == "absent":
		return "delete"
	default:
		return "modify"
	}
}

func observeAuditStore(path string) (auditStoreObservation, error) {
	var o auditStoreObservation
	dir := strings.TrimSuffix(path, filepath.Base(path))
	if dir == "" {
		dir = "."
	}
	info, err := os.Stat(dir)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return o, err
	}
	if err == nil {
		if !os.SameFile(info, info) {
			return o, os.ErrInvalid
		}
		o.dir = info
	}
	for i, suffix := range []string{"", "-wal", "-shm", "-journal"} {
		finfo, ferr := os.Lstat(path + suffix)
		if errors.Is(ferr, os.ErrNotExist) {
			continue
		}
		if ferr != nil {
			return o, ferr
		}
		if !finfo.Mode().IsRegular() || !os.SameFile(finfo, finfo) {
			return o, os.ErrInvalid
		}
		o.files[i] = finfo
	}
	return o, nil
}

func auditStoreUnchanged(before, after auditStoreObservation) bool {
	if (before.dir == nil) != (after.dir == nil) || before.dir != nil && !os.SameFile(before.dir, after.dir) {
		return false
	}
	for i, old := range before.files {
		now := after.files[i]
		if old == nil || now == nil {
			if old != nil || now != nil {
				return false
			}
			continue
		}
		if !os.SameFile(old, now) || old.Size() != now.Size() || old.Mode() != now.Mode() || !old.ModTime().Equal(now.ModTime()) {
			return false
		}
	}
	return true
}

func observeKeyFile(path string, safe bool) keyFileObservation {
	if !safe {
		return keyFileObservation{unsafe: true}
	}
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return keyFileObservation{}
	}
	if err != nil || !info.Mode().IsRegular() || !os.SameFile(info, info) {
		return keyFileObservation{unsafe: true}
	}
	return keyFileObservation{info: info, exists: true}
}

func keyObsUnchanged(a, b keyFileObservation) bool {
	if a.unsafe != b.unsafe || a.exists != b.exists {
		return false
	}
	if !a.exists {
		return true
	}
	return os.SameFile(a.info, b.info) &&
		a.info.Size() == b.info.Size() &&
		a.info.Mode() == b.info.Mode() &&
		a.info.ModTime().Equal(b.info.ModTime())
}

func classifySQLiteError(err error) string {
	var sqliteErr *sqlite.Error
	if errors.As(err, &sqliteErr) {
		switch sqliteErr.Code() & 0xff {
		case sqlite3.SQLITE_CORRUPT, sqlite3.SQLITE_NOTADB:
			return LedgerStateCorrupt
		}
	}
	return LedgerStateUnavailable
}

func classifySchemaError(err error) string {
	var sqliteErr *sqlite.Error
	if errors.As(err, &sqliteErr) {
		switch sqliteErr.Code() & 0xff {
		case sqlite3.SQLITE_CORRUPT, sqlite3.SQLITE_NOTADB:
			return LedgerStateCorrupt
		case sqlite3.SQLITE_ERROR:
			return LedgerStateSchemaUnsupported
		}
	}
	return LedgerStateSchemaUnsupported
}

func isUNCOrDoubleSlash(p string) bool {
	return strings.HasPrefix(p, "//") || strings.HasPrefix(p, `\\`)
}

func shortPrefix(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n]
}

func shortHashOrAbsent(h string) string {
	if h == "" || h == "absent" {
		return h
	}
	return shortPrefix(h, 12)
}
