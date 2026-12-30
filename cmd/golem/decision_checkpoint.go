package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"github.com/kstruzzieri/go-llm/internal/datadir"
	"github.com/kstruzzieri/go-llm/signing"
)

const decisionCheckpointDomain = "go-llm/decision-checkpoint/v1"
const checkpointDirectory = "decision-checkpoints"

type decisionTip struct {
	Workspace string `json:"workspace_hash"`
	Agent     string `json:"agent_id"`
	Sequence  int64  `json:"sequence"`
	Digest    string `json:"entry_hash"`
}

type signedDecisionTip struct {
	Body      decisionTip       `json:"body"`
	Signature signing.Signature `json:"signature"`
}

type decisionCheckpoint struct {
	base, name string
	ops        privateFileOps
}

func newDecisionCheckpoint(getenv func(string) string, workspace string) (decisionCheckpoint, error) {
	base, err := dataDirBase(getenv)
	if err != nil {
		return decisionCheckpoint{}, err
	}
	base, err = resolveDestTrustBase(base)
	if err != nil {
		return decisionCheckpoint{}, err
	}
	name := datadir.WorkspaceKey(workspace) + ".json"
	if err := validatePathOutsideWorkspace(filepath.Join(base, "golem", checkpointDirectory, name), workspace); err != nil {
		return decisionCheckpoint{}, err
	}
	return decisionCheckpoint{base: base, name: name, ops: defaultPrivateFileOps()}, nil
}

func (c decisionCheckpoint) open(create bool) (*os.Root, bool, error) {
	parent, ok, err := c.ops.openDataRoot(c.base, false, create)
	if err != nil || !ok {
		return nil, false, err
	}
	dir, ok, err := c.ops.openDirectory(parent, checkpointDirectory, true, create)
	if e := parent.Close(); e != nil {
		if dir != nil {
			err = errors.Join(err, dir.Close())
		}
		return nil, false, errors.Join(err, e)
	}
	return dir, ok, err
}

// Keep the shared file helpers' destination-specific repair advice out of
// ledger diagnostics, retaining the underlying error for callers.
type decisionCheckpointError struct{ cause error }

func (e *decisionCheckpointError) Error() string {
	return "golem: decision checkpoint: " + e.cause.Error()
}
func (e *decisionCheckpointError) Unwrap() error { return e.cause }
func (e *decisionCheckpointError) humanFacts() []string {
	return []string{"the decision checkpoint could not be confirmed", "close writers and run golem audit -scope decisions before continuing"}
}

// Serialize the tip check, database commit and checkpoint replacement across
// Golem processes. A slower writer must never overwrite a newer checkpoint.
func (c decisionCheckpoint) locked(ctx context.Context, fn func(*os.Root) error) (err error) {
	defer func() {
		var storage *destTrustStoreError
		if errors.As(err, &storage) || errors.Is(err, errDecisionTipMismatch) || errors.Is(err, errInvalidDecisionCheckpoint) {
			err = &decisionCheckpointError{cause: err}
		}
	}()
	dir, _, err := c.open(true)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, dir.Close()) }()
	lease, err := c.ops.acquireLease(ctx, dir, c.name+".lock")
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, lease.Close()) }()
	return fn(dir)
}

func (c decisionCheckpoint) read(dir *os.Root) (raw []byte, err error) {
	f, exists, err := c.ops.openRegular(dir, c.name, false)
	if err != nil || !exists {
		return nil, err
	}
	defer func() { err = errors.Join(err, f.Close()) }()
	const limit = 4096
	raw, err = io.ReadAll(io.LimitReader(f, limit+1))
	if err != nil {
		return nil, err
	}
	if len(raw) == 0 || len(raw) > limit {
		return nil, errors.New("golem: invalid decision checkpoint size")
	}
	return raw, nil
}

var errInvalidDecisionCheckpoint = errors.New("golem: invalid decision checkpoint")
var errDecisionTipMismatch = errors.New("golem: decision ledger does not match the signed checkpoint")

func verifyDecisionTip(ctx context.Context, raw []byte, workspace string, verifier signing.Verifier) (decisionTip, error) {
	var doc signedDecisionTip
	if err := json.Unmarshal(raw, &doc); err != nil {
		return decisionTip{}, errInvalidDecisionCheckpoint
	}
	canonical, err := signing.MarshalCanonical(doc)
	b := doc.Body
	if err != nil || !bytes.Equal(raw, canonical) || b.Sequence < 0 || !isLowerHex64(b.Digest) ||
		(b.Sequence == 0) != (b.Digest == DecisionLedgerGenesisDigest) || b.Workspace != workspace ||
		!isLowerHex64(b.Agent) || doc.Signature.KeyID != b.Agent {
		return decisionTip{}, errInvalidDecisionCheckpoint
	}
	if b.Agent != verifier.KeyID() || doc.Signature.Alg != verifier.Algorithm() {
		return decisionTip{}, fmt.Errorf("%w: %w", errInvalidDecisionCheckpoint, signing.ErrKeyMismatch)
	}
	payload, err := signing.MarshalCanonical(b)
	if err != nil {
		return decisionTip{}, err
	}
	if err := verifier.Verify(ctx, decisionCheckpointDomain, payload, doc.Signature); err != nil {
		return decisionTip{}, fmt.Errorf("%w: %w", errInvalidDecisionCheckpoint, err)
	}
	return b, nil
}

func (s *decisionLedgerStore) checkTip(ctx context.Context, dir *os.Root, seq int64, digest string) error {
	raw, err := s.checkpoint.read(dir)
	if err != nil {
		return err
	}
	tip, err := verifyDecisionTip(ctx, raw, s.workspaceHash, s.verifier)
	if err != nil {
		return err
	}
	if tip.Sequence != seq || tip.Digest != digest {
		return errDecisionTipMismatch
	}
	return nil
}

func (s *decisionLedgerStore) signTip(ctx context.Context, seq int64, digest string) ([]byte, error) {
	b := decisionTip{Workspace: s.workspaceHash, Agent: s.signer.KeyID(), Sequence: seq, Digest: digest}
	payload, err := signing.MarshalCanonical(b)
	if err != nil {
		return nil, err
	}
	sig, err := s.signer.Sign(ctx, decisionCheckpointDomain, payload)
	if err != nil {
		return nil, fmt.Errorf("golem: sign decision checkpoint: %w", err)
	}
	raw, err := signing.MarshalCanonical(signedDecisionTip{Body: b, Signature: sig})
	if err != nil {
		return nil, err
	}
	_, err = verifyDecisionTip(ctx, raw, s.workspaceHash, s.verifier)
	return raw, err
}
