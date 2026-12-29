package main

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"strconv"

	agenttools "github.com/kstruzzieri/go-llm/agent/tools"
	"github.com/kstruzzieri/go-llm/signing"
	"modernc.org/sqlite"
	sqlite3 "modernc.org/sqlite/lib"
)

func auditDecisions(ctx context.Context, root string) (result auditResult) {
	return auditDecisionsWithEnv(ctx, root, os.Getenv)
}

func auditDecisionsWithEnv(ctx context.Context, root string, getenv func(string) string) (result auditResult) {
	if getenv == nil {
		getenv = os.Getenv
	}
	defer func() { result.scope, result.assurance = "decisions", "signed" }()
	canonical, err := agenttools.CanonicalWorkspaceRoot(root)
	if err != nil {
		return auditStoreFailure(root, "incomplete", "workspace-unavailable", "Workspace is unavailable or unsafe.")
	}
	path, err := decisionLedgerDBPath(getenv, canonical)
	if err != nil || validatePathOutsideWorkspace(path, canonical) != nil {
		return auditStoreFailure(root, "incomplete", "store-unavailable", "Store is unavailable or unsafe.")
	}
	store := &decisionLedgerStore{dbPath: path, workspaceHash: agenttools.ContentHash([]byte(canonical))}
	result = withAuditStore(ctx, path, func(db *sql.DB, _ string) auditResult {
		store.db = db
		return scanAuditDecisions(ctx, canonical, getenv, store)
	})
	if result.outcome != "not-present" {
		return result
	}
	return auditDecisionCheckpoint(ctx, canonical, getenv, store, result, "")
}

func decisionAuditVerifier(root string, getenv func(string) string) (signing.Verifier, error) {
	base, err := dataDirBase(getenv)
	if err != nil {
		return nil, err
	}
	key := filepath.Join(base, "golem", "signing", "agent-ed25519.pem")
	if err := validatePathOutsideWorkspace(key, root); err != nil {
		return nil, err
	}
	return loadAuditWorkspaceVerifier(key)
}

// A checkpoint survives deletion of the whole database. Only an authenticated
// checkpoint can establish that a particular history should be present.
func auditDecisionCheckpoint(ctx context.Context, root string, getenv func(string) string, store *decisionLedgerStore, result auditResult, last string) auditResult {
	fail := func(outcome, code, message string) auditResult {
		failed := auditStoreFailure(store.dbPath, outcome, code, message)
		failed.checked = result.checked
		return failed
	}
	unavailable := func() auditResult {
		return fail("incomplete", "decision-checkpoint-unavailable", "A trusted decision checkpoint is unavailable. Ledger completeness is unknown.")
	}
	checkpoint, err := newDecisionCheckpoint(getenv, root)
	if err != nil {
		return unavailable()
	}
	dir, exists, err := checkpoint.open(false)
	if err != nil {
		return unavailable()
	}
	var raw []byte
	if exists {
		raw, err = checkpoint.read(dir)
		if errors.Join(err, dir.Close()) != nil {
			return unavailable()
		}
	}
	if raw == nil {
		if result.outcome == "not-present" {
			return result
		}
		return unavailable()
	}
	verifier := store.verifier
	if verifier == nil {
		verifier, err = decisionAuditVerifier(root, getenv)
		if err != nil {
			return unavailable()
		}
	}
	tip, err := verifyDecisionTip(ctx, raw, store.workspaceHash, verifier)
	if ctx.Err() != nil {
		return unavailable()
	}
	if errors.Is(err, signing.ErrKeyMismatch) {
		return fail("incomplete", "decisions-key", "Trusted decision ledger verifier is unavailable or mismatched.")
	}
	if err != nil {
		return fail("violation", "decision-checkpoint-invalid", "Decision checkpoint signature or workspace binding is invalid.")
	}
	if result.outcome == "not-present" && tip.Sequence == 0 {
		return unavailable()
	}
	// Even a stale checkpoint must match the verified prefix at its
	// sequence. A divergent prefix is evidence of conflicting histories.
	if tip.Sequence < result.checked {
		last = DecisionLedgerGenesisDigest
		if tip.Sequence > 0 {
			if err := store.db.QueryRowContext(ctx, "SELECT entry_hash FROM decision_entries WHERE sequence = ?", tip.Sequence).Scan(&last); err != nil {
				return auditStoreReadFailure(store.dbPath, err)
			}
		}
	}
	if tip.Sequence > result.checked || tip.Digest != last {
		return fail("violation", "decision-rollback", "Decision history is missing or differs from its signed checkpoint.")
	}
	if tip.Sequence < result.checked {
		return fail("incomplete", "decision-checkpoint-stale", "The ledger extends beyond its checkpoint. Verify the last publication before continuing.")
	}
	return result
}

func scanAuditDecisions(ctx context.Context, root string, getenv func(string) string, store *decisionLedgerStore) (result auditResult) {
	if getenv == nil {
		getenv = os.Getenv
	}
	result = auditResult{outcome: "valid"}
	defer func() {
		if ctx.Err() != nil {
			result = auditStoreReadFailure(store.dbPath, ctx.Err())
		}
	}()
	fail := func(outcome, code, target, message string) auditResult {
		result.outcome = outcome
		result.earlyStop = true
		result.diagnostics = append(result.diagnostics, auditDiagnostic{code: code, target: target, message: message})
		return result
	}
	evidenceFailure := func(err error, code, target, message string) auditResult {
		var sqliteErr *sqlite.Error
		if errors.As(err, &sqliteErr) && sqliteErr.Code()&0xff != sqlite3.SQLITE_ERROR {
			failure := auditStoreReadFailure(store.dbPath, err)
			diagnostic := failure.diagnostics[0]
			return fail(failure.outcome, diagnostic.code, diagnostic.target, diagnostic.message)
		}
		return fail("violation", code, target, message)
	}

	var version int
	if err := store.db.QueryRowContext(ctx, "PRAGMA user_version").Scan(&version); err != nil {
		return auditStoreReadFailure(store.dbPath, err)
	}
	if version != 1 && version != decisionLedgerSchemaVersion {
		return fail("incomplete", "decisions-schema", store.dbPath, "Decision ledger schema is unsupported.")
	}

	rows, err := store.db.QueryContext(ctx, `SELECT sequence, entry_json, entry_hash FROM decision_entries LIMIT 0`)
	if err != nil {
		if ctx.Err() != nil {
			return auditStoreReadFailure(store.dbPath, err)
		}
		return evidenceFailure(err, "decisions-schema", store.dbPath, "Required decision ledger structure is invalid.")
	}
	if err := rows.Close(); err != nil {
		return auditStoreReadFailure(store.dbPath, err)
	}

	var invalid bool
	err = store.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM decision_entries WHERE typeof(sequence)!='integer' OR sequence<=0 OR entry_json IS NULL OR entry_hash IS NULL)
 OR EXISTS(SELECT 1 FROM decision_entries GROUP BY sequence HAVING COUNT(*)>1)`).Scan(&invalid)
	if err != nil {
		return auditStoreReadFailure(store.dbPath, err)
	}
	if invalid {
		return fail("violation", "decisions-schema", store.dbPath, "Required decision ledger structure is invalid.")
	}

	expectedSeq := int64(1)
	prevDigest := DecisionLedgerGenesisDigest
	for cursor := int64(0); ; {
		entries, err := store.scan(ctx, cursor, 100)
		if err != nil {
			if ctx.Err() != nil {
				return auditStoreReadFailure(store.dbPath, err)
			}
			return evidenceFailure(err, "decision-invalid", store.dbPath, "Decision ledger entry is invalid.")
		}
		if len(entries) == 0 {
			break
		}
		if store.verifier == nil {
			store.verifier, err = decisionAuditVerifier(root, getenv)
			if err != nil {
				return fail("incomplete", "decisions-key", store.dbPath, "Trusted decision ledger verifier is unavailable or mismatched.")
			}
		}
		verifier := store.verifier
		for _, row := range entries {
			seqLabel := strconv.FormatInt(row.sequence, 10)
			if row.sequence != expectedSeq {
				return fail("violation", "decision-chain", seqLabel, "Decision ledger sequence is non-contiguous or dropped.")
			}
			if row.entry.Body.WorkspaceHash != store.workspaceHash {
				return fail("violation", "decision-binding", seqLabel, "Decision ledger entry does not bind this workspace.")
			}
			if row.entry.Body.PrevDigest != prevDigest {
				return fail("violation", "decision-chain", seqLabel, "Decision ledger hash chain link is invalid.")
			}
			actualHash := agenttools.ContentHash(row.entryJSON)
			if row.entryHash != actualHash {
				return fail("violation", "decision-chain", seqLabel, "Decision ledger stored entry hash does not match entry bytes.")
			}
			if row.entry.Body.AgentID != verifier.KeyID() || row.entry.Signature.Alg != verifier.Algorithm() {
				return fail("incomplete", "decisions-key", seqLabel, "Trusted decision ledger verifier is unavailable or mismatched.")
			}
			if err := verifyDecisionLedgerEntry(ctx, verifier, row.entry); err != nil {
				return fail("violation", "decision-invalid", seqLabel, "Decision ledger signature verification failed.")
			}
			result.checked++
			prevDigest = actualHash
			expectedSeq++
			cursor = row.sequence
		}
	}
	return auditDecisionCheckpoint(ctx, root, getenv, store, result, prevDigest)
}
