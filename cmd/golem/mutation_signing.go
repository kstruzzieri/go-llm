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
		return nil, nil, err
	}
	keyPath := filepath.Join(base, "golem", "signing", "agent-ed25519.pem")
	if err := validatePathOutsideWorkspace(keyPath, root); err != nil {
		return nil, nil, fmt.Errorf("golem: signing key path: %w", checkpointDisplayError{cause: err})
	}
	entries, err := store.scanReceipts(ctx, 0, 1)
	if err != nil {
		return nil, nil, mutationHistoryError{cause: err}
	}
	var signer *signing.Ed25519Signer
	created := false
	identityReceipt := func(kid string) {
		if emit != nil {
			emit(fmt.Sprintf("new signing identity: kid %s (key file %s)\nBack up this shared key securely; losing it disables writes and authenticated undo for existing workspace receipt history.", kid, displayField(keyPath)))
		}
	}
	if len(entries) > 0 {
		signer, err = signing.LoadEd25519(keyPath)
		if errors.Is(err, os.ErrNotExist) {
			intent := entries[0].intent // scan validated structure, not the claim
			return nil, nil, fmt.Errorf("golem: signing key missing: key file %s is required by receipt %s claiming kid %s; restore the matching key from backup; writes disabled to preserve receipt integrity", checkpointDisplayText(keyPath), intent.Body.MutationID, intent.Body.AgentID)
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
		return nil, nil, fmt.Errorf("golem: signing key: %w", checkpointDisplayError{cause: err})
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
		for _, entry := range entries {
			intent := entry.intent
			if intent.Body.AgentID != signer.KeyID() {
				return nil, nil, fmt.Errorf("golem: signing key mismatch: receipt %s names kid %s, but key file %s has kid %s; writes disabled to preserve receipt integrity", intent.Body.MutationID, intent.Body.AgentID, checkpointDisplayText(keyPath), signer.KeyID())
			}
			if _, err := authenticateCheckpointReceipt(ctx, verifier, entry); err != nil {
				return nil, nil, mutationHistoryError{cause: err}
			}
			if intent.Body.WorkspaceHash != store.workspaceHash {
				return nil, nil, mutationHistoryError{cause: errors.New("workspace identity mismatch")}
			}
			cursor = entry.sequence
		}
	}
	return signer, verifier, nil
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
