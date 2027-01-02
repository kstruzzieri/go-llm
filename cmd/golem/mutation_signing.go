package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	agenttools "github.com/kstruzzieri/go-llm/agent/tools"
	"github.com/kstruzzieri/go-llm/signing"
)

// loadOrCreateSigningKey is the key creation step; a variable so a test can
// fail it after the key file is published.
var loadOrCreateSigningKey = signing.LoadOrCreateEd25519

// loadMutationSigning initializes one write-enabled runtime. Current-workspace
// history requires the existing key; it can never silently create a replacement.
// A key this call created is announced through emit (nil is allowed) the moment
// it exists, before the history scan, so a later failure cannot drop the
// receipt: on success with the new signer's ID, and when the creation step
// published the key and then failed with the ID it reports
// (signing.PublishedKeyIDOf).
func loadMutationSigning(ctx context.Context, getenv func(string) string, root string, store *checkpointStore, emit func(string)) (signing.Signer, signing.Verifier, error) {
	base, err := dataDirBase(getenv)
	if err != nil {
		return nil, nil, &dataPathError{err: err}
	}
	keyPath := filepath.Join(base, "golem", "signing", "agent-ed25519.pem")
	if err := validatePathOutsideWorkspace(keyPath, root); err != nil {
		return nil, nil, fmt.Errorf("golem: signing key path: %w", checkpointDisplayError{cause: &dataPathError{path: keyPath, err: err}})
	}
	entries, err := store.scanReceipts(ctx, 0, 1)
	if err != nil {
		return nil, nil, mutationHistoryError{cause: err}
	}
	hasApprovals, err := store.hasApprovalTable(ctx)
	if err != nil {
		return nil, nil, mutationHistoryError{cause: err}
	}
	if hasApprovals {
		if err := store.validateApprovalTableStructure(ctx); err != nil {
			return nil, nil, mutationHistoryError{cause: err}
		}
	}
	var signer *signing.Ed25519Signer
	created := false
	identityReceipt := func(kid string) {
		if emit != nil {
			emit(fmt.Sprintf("new signing identity: kid %s (key file %s)\nBack up this shared key securely; losing it disables writes and authenticated undo for existing workspace receipt history.", kid, dataPathField(keyPath)))
		}
	}
	if len(entries) > 0 {
		signer, err = signing.LoadEd25519(keyPath)
		if errors.Is(err, os.ErrNotExist) {
			intent := entries[0].intent // scan validated structure, not the claim
			return nil, nil, &signingKeyError{keyPath: keyPath, mutationID: intent.Body.MutationID, kid: intent.Body.AgentID}
		}
	} else {
		signer, created, err = loadOrCreateSigningKey(keyPath)
	}
	if err != nil {
		// The key file can be published and a later durability step fail; the
		// next run then loads it as existing and never announces it. Announce
		// the key the creation step reports as published (never what the file
		// holds now); the original error is returned unchanged.
		if kid := signing.PublishedKeyIDOf(err); kid != "" {
			identityReceipt(kid)
		}
		return nil, nil, newIndexRefusal(signingKeyFacts(keyPath, err), "golem: signing key: %w", checkpointDisplayError{cause: err})
	}
	if created {
		identityReceipt(signer.KeyID())
	}
	verifier := signer.Verifier()
	// Bounded pages include retained evidence after snapshot pruning and undo.
	for cursor := int64(0); ; {
		entries, err := store.scanReceipts(ctx, cursor, 100)
		if err != nil {
			return nil, nil, mutationHistoryError{cause: err}
		}
		if len(entries) == 0 {
			break
		}
		var approvals map[string]checkpointApproval
		if hasApprovals {
			ids := make([]string, len(entries))
			for i, entry := range entries {
				ids[i] = entry.mutationID
			}
			approvals, err = store.loadApprovals(ctx, ids)
			if err != nil {
				return nil, nil, mutationHistoryError{cause: err}
			}
		}
		for _, entry := range entries {
			intent := entry.intent
			if intent.Body.AgentID != signer.KeyID() {
				return nil, nil, &signingKeyError{keyPath: keyPath, mutationID: intent.Body.MutationID, kid: intent.Body.AgentID, fileKid: signer.KeyID()}
			}
			if _, err := authenticateCheckpointReceipt(ctx, verifier, entry); err != nil {
				return nil, nil, mutationHistoryError{cause: err}
			}
			if intent.Body.WorkspaceHash != store.workspaceHash {
				return nil, nil, mutationHistoryError{cause: errors.New("workspace identity mismatch")}
			}
			if approvalEntry, ok := approvals[entry.mutationID]; ok {
				if approvalEntry.approval.Body.AgentID != signer.KeyID() {
					return nil, nil, &signingKeyError{keyPath: keyPath, mutationID: entry.mutationID, kid: approvalEntry.approval.Body.AgentID, fileKid: signer.KeyID()}
				}
				if err := agenttools.VerifyMutationApprovalAny(ctx, verifier, approvalEntry.approval); err != nil {
					return nil, nil, mutationHistoryError{cause: err}
				}
				if err := agenttools.BindMutationApprovalAny(intent, approvalEntry.approval); err != nil {
					return nil, nil, mutationHistoryError{cause: err}
				}
			}
			cursor = entry.sequence
		}
	}
	return signer, verifier, nil
}

// signingKeyError refuses a signing key that cannot authenticate the
// workspace's receipt history: the key file is missing, or holds another key.
// Its Error() is the text it replaced; it wraps nothing. The receipt's ID is
// in Error() only: the human facts name the key file and the kids, the one a
// receipt names (a validated hash, read before its signature is checked, so
// only a claim) and the loaded key's.
type signingKeyError struct {
	keyPath    string
	mutationID string // the first receipt that names kid
	kid        string // the kid the receipts name
	fileKid    string // the key file's kid; "" when the file is missing
}

func (e *signingKeyError) Error() string {
	if e.fileKid == "" {
		return fmt.Sprintf("golem: signing key missing: key file %s is required by receipt %s claiming kid %s; restore the matching key from backup; writes disabled to preserve receipt integrity", checkpointDisplayText(e.keyPath), e.mutationID, e.kid)
	}
	return fmt.Sprintf("golem: signing key mismatch: receipt %s names kid %s, but key file %s has kid %s; writes disabled to preserve receipt integrity", e.mutationID, e.kid, checkpointDisplayText(e.keyPath), e.fileKid)
}

// humanFacts is what is wrong with the key file, in Error()'s words for the
// receipt's kid ("claims" for a missing file, "names" for a mismatch), then
// the repair (#917).
func (e *signingKeyError) humanFacts() []string {
	file := "signing key file " + dataPathFact(e.keyPath)
	what := file + " is missing; a receipt claims kid " + displayField(e.kid)
	if e.fileKid != "" {
		what = file + " has kid " + displayField(e.fileKid) + ", but a receipt names kid " + displayField(e.kid)
	}
	return []string{what, "restore the matching key from backup"}
}

// authenticateCheckpointReceipt authenticates both phases before callers rely
// on any claimed transition. Every store read strictly decodes its own bytes
// and enforces pairing; reusing that read's parsed values avoids repeated JSON
// canonicalization. Signature verification is never cached between operations.
func authenticateCheckpointReceipt(ctx context.Context, verifier signing.Verifier, entry checkpointReceipt) (agenttools.MutationReceipt, error) {
	intent := entry.intent
	if err := agenttools.VerifyMutationReceipt(ctx, verifier, intent); err != nil {
		return agenttools.MutationReceipt{}, err
	}
	if entry.applied != nil {
		if err := agenttools.VerifyMutationReceipt(ctx, verifier, *entry.applied); err != nil {
			return agenttools.MutationReceipt{}, err
		}
	}
	return intent, nil
}

// Decoder diagnostics may contain unchecked record bytes. Retain the cause for
// errors.Is/As without echoing it or claiming every storage failure is tampering.
type mutationHistoryError struct{ cause error }

func (e mutationHistoryError) Error() string {
	return "golem: mutation receipt history invalid or unavailable; writes disabled"
}
func (e mutationHistoryError) Unwrap() error { return e.cause }

// humanFacts is the refusal with its cause's errno words only: the cause can
// carry unchecked record bytes.
func (e mutationHistoryError) humanFacts() []string {
	return []string{withErrno("the checkpoint receipt history could not be verified, so writes are disabled", e.cause)}
}

// signingKeyFacts is a signing key that could not be loaded or created, by
// signing's sentinels: the key file golem chose and its repair, or errno
// words. Never the error's text, which names modes and paths it chose.
// ErrInsecureKeyFile is reached only for a regular file golem opened, so its
// chmod cannot follow a link; the folder and not-regular sentinels also cover
// a link and a swap while golem opened it, so their repairs prescribe no
// chmod, which would follow a link to whatever it names.
func signingKeyFacts(keyPath string, err error) []string {
	switch {
	case errors.Is(err, signing.ErrInsecureKeyFile):
		return []string{"the signing key file " + dataPathFact(keyPath) + " has insecure permissions or ownership",
			"chmod 600 it and make sure you own it, then run golem again"}
	case errors.Is(err, signing.ErrInsecureKeyDirectory):
		return []string{"the signing key's folder could not be verified as a real folder only you can open",
			"check that the signing-key folder is a real directory you own that only you can open, then run golem again"}
	case errors.Is(err, signing.ErrKeyFileNotRegular):
		return []string{"the signing key file " + dataPathFact(keyPath) + " could not be verified as a regular file",
			"check that it is a regular file you own, not a link, then run golem again"}
	case errors.Is(err, signing.ErrKeyFileDurability):
		return []string{withErrno("golem could not confirm the signing key was saved durably", err)}
	}
	return []string{withErrno("the signing key could not be loaded", err)}
}
