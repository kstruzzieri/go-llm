package tools

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"strings"
	"time"

	"github.com/kstruzzieri/go-llm/signing"
)

// MutationApprovalDomain separates v1 write-approval provenance records from
// v1 mutation receipts and other signed records (ADR 0005).
const MutationApprovalDomain = "go-llm/mutation-approval/v1"

// MaxMutationApprovalBytes is the 32 KiB envelope limit checked by signing,
// decoding, and verification before canonicalization and its allocations.
const MaxMutationApprovalBytes = 32 * 1024

// Closed-enum approval modes recorded in MutationApprovalBody.ApprovalMode
// (ADR 0005). Legacy v1 receipts without an adjacent approval record display
// as "unknown" at presentation/audit time and never sign "unknown".
const (
	ApprovalModePrompt            = "prompt"
	ApprovalModeGrantAllEdits     = "grant_all_edits"
	ApprovalModeModeEdit          = "mode_edit"
	ApprovalModeModeAuto          = "mode_auto"
	ApprovalModeHeadlessAllowTool = "headless_allow_tool"
	ApprovalModePromoteArtifact   = "promote_artifact"
	ApprovalModeUndo              = "undo"
)

// ValidMutationApprovalMode reports whether mode is in the closed v1 enum.
func ValidMutationApprovalMode(mode string) bool {
	switch mode {
	case ApprovalModePrompt,
		ApprovalModeGrantAllEdits,
		ApprovalModeModeEdit,
		ApprovalModeModeAuto,
		ApprovalModeHeadlessAllowTool,
		ApprovalModePromoteArtifact,
		ApprovalModeUndo:
		return true
	default:
		return false
	}
}

// IsBlanketApprovalMode reports whether mode authorized a write without an
// interactive per-file prompt.
func IsBlanketApprovalMode(mode string) bool {
	switch mode {
	case ApprovalModeGrantAllEdits,
		ApprovalModeModeEdit,
		ApprovalModeModeAuto,
		ApprovalModeHeadlessAllowTool:
		return true
	default:
		return false
	}
}

// RenderMutationApprovalMode formats an approval mode for human display.
// Interactive per-call approvals are rendered as "approved at a prompt" and
// never claim that a change was read or reviewed (ADR 0005).
func RenderMutationApprovalMode(mode string) string {
	switch mode {
	case ApprovalModePrompt:
		return "approved at a prompt"
	case ApprovalModeGrantAllEdits:
		return "session grant (/auto-edits)"
	case ApprovalModeModeEdit:
		return "mode edit"
	case ApprovalModeModeAuto:
		return "mode auto"
	case ApprovalModeHeadlessAllowTool:
		return "headless -allow-tool"
	case ApprovalModePromoteArtifact:
		return "approved at a prompt (scratch promotion)"
	case ApprovalModeUndo:
		return "undo"
	default:
		return "unknown"
	}
}

// MutationApprovalBody is the signed adjacent write-approval provenance record
// bound to one MutationReceiptBody (ADR 0005). MutationID, WorkspaceHash, Path,
// AfterHash, and AgentID bind it to the paired mutation receipt; ApprovalMode
// is a closed enum naming how the host authorized the write.
type MutationApprovalBody struct {
	MutationID    string `json:"mutation_id"`
	WorkspaceHash string `json:"workspace_hash"`
	Path          string `json:"path"`
	AfterHash     string `json:"after_hash"`
	Timestamp     string `json:"timestamp"`
	AgentID       string `json:"agent_id"`
	ApprovalMode  string `json:"approval_mode"`
}

// MutationApproval is a portable approval provenance body with its detached
// signature.
type MutationApproval struct {
	Body      MutationApprovalBody `json:"body"`
	Signature signing.Signature    `json:"signature"`
}

// SignMutationApproval validates and signs the complete approval provenance
// body under MutationApprovalDomain. Body.AgentID must equal signer.KeyID().
func SignMutationApproval(ctx context.Context, signer signing.Signer, body MutationApprovalBody) (MutationApproval, error) {
	if err := mutationApprovalContext(ctx); err != nil {
		return MutationApproval{}, err
	}
	if signer == nil {
		return MutationApproval{}, signing.ErrUninitializedKey
	}
	if err := validateMutationApprovalBody(body); err != nil {
		return MutationApproval{}, err
	}
	if body.AgentID != signer.KeyID() {
		return MutationApproval{}, signing.ErrKeyMismatch
	}
	size := ed25519.SignatureSize
	if signer.Algorithm() == signing.AlgHMACSHA256 {
		size = sha256.Size
	}
	approval := MutationApproval{Body: body, Signature: signing.Signature{
		Alg: signer.Algorithm(), KeyID: signer.KeyID(), Bytes: make([]byte, size),
	}}
	if err := validateMutationApprovalSignature(approval); err != nil {
		return MutationApproval{}, err
	}
	if err := mutationApprovalSize(approval); err != nil {
		return MutationApproval{}, err
	}
	payload, err := signing.MarshalCanonical(body)
	if err != nil {
		return MutationApproval{}, err
	}
	sig, err := signer.Sign(ctx, MutationApprovalDomain, payload)
	if err != nil {
		return MutationApproval{}, fmt.Errorf("tools: sign mutation approval: %w", err)
	}
	if sig.Alg != signer.Algorithm() || sig.KeyID != signer.KeyID() {
		return MutationApproval{}, signing.ErrKeyMismatch
	}
	approval.Signature = sig
	if err := validateMutationApprovalSignature(approval); err != nil {
		return MutationApproval{}, err
	}
	return approval, nil
}

// DecodeMutationApproval strictly decodes an envelope of at most
// MaxMutationApprovalBytes. Duplicate, unknown, missing, case-variant, null,
// or mistyped members are rejected. Callers must still call
// VerifyMutationApproval with a trusted verifier before relying on the record.
func DecodeMutationApproval(raw []byte) (MutationApproval, error) {
	if len(raw) > MaxMutationApprovalBytes {
		return MutationApproval{}, fmt.Errorf("tools: mutation approval exceeds %d bytes", MaxMutationApprovalBytes)
	}
	canonical, err := signing.Canonicalize(raw)
	if err != nil {
		return MutationApproval{}, fmt.Errorf("tools: decode mutation approval: %w", err)
	}
	envelope, err := mutationApprovalObject(canonical, "body signature")
	if err != nil {
		return MutationApproval{}, err
	}
	if _, err := mutationApprovalObject(envelope["body"], "mutation_id workspace_hash path after_hash timestamp agent_id approval_mode"); err != nil {
		return MutationApproval{}, fmt.Errorf("tools: mutation approval body: %w", err)
	}
	if _, err := mutationApprovalObject(envelope["signature"], "alg kid sig"); err != nil {
		return MutationApproval{}, fmt.Errorf("tools: mutation approval signature: %w", err)
	}
	var approval MutationApproval
	if err := json.Unmarshal(canonical, &approval); err != nil {
		return MutationApproval{}, fmt.Errorf("tools: decode mutation approval: %w", err)
	}
	if err := validateMutationApprovalBody(approval.Body); err != nil {
		return MutationApproval{}, err
	}
	if err := validateMutationApprovalSignature(approval); err != nil {
		return MutationApproval{}, err
	}
	return approval, nil
}

// VerifyMutationApproval authenticates the complete body and validates its
// semantics and key/algorithm binding under MutationApprovalDomain.
func VerifyMutationApproval(ctx context.Context, verifier signing.Verifier, approval MutationApproval) error {
	if err := mutationApprovalContext(ctx); err != nil {
		return err
	}
	if verifier == nil {
		return signing.ErrUninitializedKey
	}
	if err := validateMutationApprovalBody(approval.Body); err != nil {
		return err
	}
	if err := validateMutationApprovalSignature(approval); err != nil {
		return err
	}
	if approval.Signature.KeyID != verifier.KeyID() || approval.Signature.Alg != verifier.Algorithm() {
		return signing.ErrKeyMismatch
	}
	if err := mutationApprovalSize(approval); err != nil {
		return err
	}
	payload, err := signing.MarshalCanonical(approval.Body)
	if err != nil {
		return err
	}
	if err := verifier.Verify(ctx, MutationApprovalDomain, payload, approval.Signature); err != nil {
		return fmt.Errorf("tools: verify mutation approval: %w", err)
	}
	return nil
}

// BindMutationApproval verifies that approval's fields bind strictly to
// receipt, including forward vs undo directionality.
func BindMutationApproval(receipt MutationReceipt, approval MutationApproval) error {
	r, a := receipt.Body, approval.Body
	if a.MutationID != r.MutationID ||
		a.WorkspaceHash != r.WorkspaceHash ||
		a.Path != r.Path ||
		a.AfterHash != r.AfterHash ||
		a.AgentID != r.AgentID {
		return errors.New("tools: mutation approval does not bind mutation receipt")
	}
	if r.UndoOf != "" && a.ApprovalMode != ApprovalModeUndo {
		return errors.New("tools: inverse mutation receipt requires undo approval mode")
	}
	if r.UndoOf == "" && a.ApprovalMode == ApprovalModeUndo {
		return errors.New("tools: forward mutation receipt cannot use undo approval mode")
	}
	return nil
}

func mutationApprovalSize(approval MutationApproval) error {
	var raw bytes.Buffer
	enc := json.NewEncoder(&raw)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(approval); err != nil {
		return fmt.Errorf("tools: encode mutation approval: %w", err)
	}
	if raw.Len()-1 > MaxMutationApprovalBytes {
		return fmt.Errorf("tools: mutation approval exceeds %d bytes", MaxMutationApprovalBytes)
	}
	return nil
}

func mutationApprovalContext(ctx context.Context) error {
	if ctx == nil {
		return errors.New("tools: mutation approval: nil context")
	}
	return ctx.Err()
}

func mutationApprovalObject(raw []byte, members string) (map[string]json.RawMessage, error) {
	var object map[string]json.RawMessage
	if err := json.Unmarshal(raw, &object); err != nil {
		return nil, err
	}
	names := strings.Fields(members)
	if len(object) != len(names) {
		return nil, errors.New("tools: mutation approval: wrong object members")
	}
	for _, name := range names {
		value, ok := object[name]
		if !ok || bytes.Equal(value, []byte("null")) {
			return nil, fmt.Errorf("tools: mutation approval: missing or null %s", name)
		}
	}
	return object, nil
}

func validateMutationApprovalBody(body MutationApprovalBody) error {
	if !validMutationID(body.MutationID) {
		return errors.New("tools: mutation approval: invalid mutation identity")
	}
	if !mutationReceiptHash(body.WorkspaceHash) || !mutationReceiptHash(body.AgentID) {
		return errors.New("tools: mutation approval: invalid workspace or agent hash")
	}
	if body.AfterHash != absentHash && !mutationReceiptHash(body.AfterHash) {
		return errors.New("tools: mutation approval: invalid after hash")
	}
	if !fs.ValidPath(body.Path) || body.Path == "." || strings.ContainsAny(body.Path, "\\\x00") || len(body.Path) >= 2 && body.Path[1] == ':' {
		return errors.New("tools: mutation approval: noncanonical relative path")
	}
	at, err := time.Parse(time.RFC3339Nano, body.Timestamp)
	if err != nil || at.UTC().Format(time.RFC3339Nano) != body.Timestamp {
		return errors.New("tools: mutation approval: noncanonical UTC timestamp")
	}
	if !ValidMutationApprovalMode(body.ApprovalMode) {
		return errors.New("tools: mutation approval: invalid approval mode")
	}
	return nil
}

func validateMutationApprovalSignature(approval MutationApproval) error {
	sig := approval.Signature
	if sig.KeyID != approval.Body.AgentID {
		return signing.ErrKeyMismatch
	}
	var size int
	switch sig.Alg {
	case signing.AlgEd25519:
		size = ed25519.SignatureSize
	case signing.AlgHMACSHA256:
		size = sha256.Size
	default:
		return errors.New("tools: mutation approval: unsupported signature algorithm")
	}
	if len(sig.Bytes) != size {
		return signing.ErrInvalidSignature
	}
	return nil
}
