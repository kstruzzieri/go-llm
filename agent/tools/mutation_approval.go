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

// MutationApprovalDomainV2 separates v2 write-approval provenance records
// carrying the signed integer version discriminator and grant_file mode from
// v1 records (ADR 0006).
const MutationApprovalDomainV2 = "go-llm/mutation-approval/v2"

// Signed schema version discriminators for write-approval provenance records.
const (
	MutationApprovalVersionV1 = 1
	MutationApprovalVersionV2 = 2
)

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

// ApprovalModeGrantFile records a write auto-approved by an active session
// exact-file grant (ADR 0006). It is valid only in v2 approval records
// ("go-llm/mutation-approval/v2") and rejected by v1 decoders and signers.
const ApprovalModeGrantFile = "grant_file"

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

// ValidMutationApprovalModeV2 reports whether mode is in the closed v2 enum
// (the 7 v1 modes plus grant_file, ADR 0006).
func ValidMutationApprovalModeV2(mode string) bool {
	return ValidMutationApprovalMode(mode) || mode == ApprovalModeGrantFile
}

// IsBlanketApprovalMode reports whether mode authorized a write without an
// interactive per-file prompt. Exact-file grants (grant_file) are scoped to
// one verified canonical path and return false (ADR 0006).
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
// exact-file grants as "session file grant"; neither ever claims that a change
// was read or reviewed (ADR 0005, ADR 0006).
func RenderMutationApprovalMode(mode string) string {
	switch mode {
	case ApprovalModePrompt:
		return "approved at a prompt"
	case ApprovalModeGrantFile:
		return "session file grant"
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

// MutationApprovalBodyV2 is the signed v2 adjacent write-approval provenance
// record bound to one MutationReceiptBody (ADR 0006). It adds the signed
// integer Version discriminator (2) to the 7 v1 fields and admits the closed
// 8-value v2 approval_mode enum (including grant_file).
type MutationApprovalBodyV2 struct {
	Version       int    `json:"version"`
	MutationID    string `json:"mutation_id"`
	WorkspaceHash string `json:"workspace_hash"`
	Path          string `json:"path"`
	AfterHash     string `json:"after_hash"`
	Timestamp     string `json:"timestamp"`
	AgentID       string `json:"agent_id"`
	ApprovalMode  string `json:"approval_mode"`
}

func (b MutationApprovalBodyV2) common() MutationApprovalBody {
	return MutationApprovalBody{
		MutationID:    b.MutationID,
		WorkspaceHash: b.WorkspaceHash,
		Path:          b.Path,
		AfterHash:     b.AfterHash,
		Timestamp:     b.Timestamp,
		AgentID:       b.AgentID,
		ApprovalMode:  b.ApprovalMode,
	}
}

// MutationApprovalV2 is a portable v2 approval provenance body with its
// detached signature.
type MutationApprovalV2 struct {
	Body      MutationApprovalBodyV2 `json:"body"`
	Signature signing.Signature      `json:"signature"`
}

// MutationApprovalRecord represents a decoded v1 or v2 write-approval
// provenance record (ADR 0006). Version is MutationApprovalVersionV1 (1) or
// MutationApprovalVersionV2 (2). Body holds the 7 fields shared across both
// versions; v2 records carry the signed "version": 2 discriminator on the wire
// and verify exclusively under MutationApprovalDomainV2.
type MutationApprovalRecord struct {
	Version   int
	Body      MutationApprovalBody
	Signature signing.Signature
}

// V1 returns the underlying v1 approval record if r is a v1 record.
func (r MutationApprovalRecord) V1() (MutationApproval, bool) {
	if r.Version != MutationApprovalVersionV1 {
		return MutationApproval{}, false
	}
	return MutationApproval{Body: r.Body, Signature: r.Signature}, true
}

// V2 returns the underlying v2 approval record if r is a v2 record.
func (r MutationApprovalRecord) V2() (MutationApprovalV2, bool) {
	if r.Version != MutationApprovalVersionV2 {
		return MutationApprovalV2{}, false
	}
	return MutationApprovalV2{
		Body: MutationApprovalBodyV2{
			Version:       MutationApprovalVersionV2,
			MutationID:    r.Body.MutationID,
			WorkspaceHash: r.Body.WorkspaceHash,
			Path:          r.Body.Path,
			AfterHash:     r.Body.AfterHash,
			Timestamp:     r.Body.Timestamp,
			AgentID:       r.Body.AgentID,
			ApprovalMode:  r.Body.ApprovalMode,
		},
		Signature: r.Signature,
	}, true
}

// MarshalJSON encodes r in its exact versioned wire format (7-field v1 body or
// 8-field v2 body with "version": 2) so signing.MarshalCanonical produces the
// canonical wire envelope for either version.
func (r MutationApprovalRecord) MarshalJSON() ([]byte, error) {
	switch r.Version {
	case MutationApprovalVersionV1:
		return signing.MarshalCanonical(MutationApproval{Body: r.Body, Signature: r.Signature})
	case MutationApprovalVersionV2:
		v2, _ := r.V2()
		return signing.MarshalCanonical(v2)
	default:
		return nil, fmt.Errorf("tools: mutation approval: unsupported version %d", r.Version)
	}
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

// SignMutationApprovalV2 validates and signs the complete v2 approval
// provenance body under MutationApprovalDomainV2 (ADR 0006). Body.Version must
// equal MutationApprovalVersionV2 (2) and Body.AgentID must equal signer.KeyID().
func SignMutationApprovalV2(ctx context.Context, signer signing.Signer, body MutationApprovalBodyV2) (MutationApprovalV2, error) {
	if err := mutationApprovalContext(ctx); err != nil {
		return MutationApprovalV2{}, err
	}
	if signer == nil {
		return MutationApprovalV2{}, signing.ErrUninitializedKey
	}
	if err := validateMutationApprovalBodyV2(body); err != nil {
		return MutationApprovalV2{}, err
	}
	if body.AgentID != signer.KeyID() {
		return MutationApprovalV2{}, signing.ErrKeyMismatch
	}
	size := ed25519.SignatureSize
	if signer.Algorithm() == signing.AlgHMACSHA256 {
		size = sha256.Size
	}
	approval := MutationApprovalV2{Body: body, Signature: signing.Signature{
		Alg: signer.Algorithm(), KeyID: signer.KeyID(), Bytes: make([]byte, size),
	}}
	if err := validateMutationApprovalSig(approval.Body.AgentID, approval.Signature); err != nil {
		return MutationApprovalV2{}, err
	}
	if err := mutationApprovalWireSize(approval); err != nil {
		return MutationApprovalV2{}, err
	}
	payload, err := signing.MarshalCanonical(body)
	if err != nil {
		return MutationApprovalV2{}, err
	}
	sig, err := signer.Sign(ctx, MutationApprovalDomainV2, payload)
	if err != nil {
		return MutationApprovalV2{}, fmt.Errorf("tools: sign mutation approval v2: %w", err)
	}
	if sig.Alg != signer.Algorithm() || sig.KeyID != signer.KeyID() {
		return MutationApprovalV2{}, signing.ErrKeyMismatch
	}
	approval.Signature = sig
	if err := validateMutationApprovalSig(approval.Body.AgentID, approval.Signature); err != nil {
		return MutationApprovalV2{}, err
	}
	return approval, nil
}

// DecodeMutationApproval strictly decodes a v1 envelope of at most
// MaxMutationApprovalBytes. Duplicate, unknown, missing, case-variant, null,
// or mistyped members are rejected, as are v2 envelopes and grant_file. Callers
// must still call VerifyMutationApproval with a trusted verifier before relying
// on the record.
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
	return decodeMutationApprovalV1Canonical(canonical, envelope)
}

func decodeMutationApprovalV1Canonical(canonical []byte, envelope map[string]json.RawMessage) (MutationApproval, error) {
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

// DecodeMutationApprovalV2 strictly decodes a canonical v2 envelope of at most
// MaxMutationApprovalBytes (ADR 0006). Non-canonical JSON, wrong or non-integer
// version values, and duplicate, unknown, missing, case-variant, null, or
// mistyped members are rejected. Callers must still call VerifyMutationApprovalV2
// with a trusted verifier before relying on the record.
func DecodeMutationApprovalV2(raw []byte) (MutationApprovalV2, error) {
	if len(raw) > MaxMutationApprovalBytes {
		return MutationApprovalV2{}, fmt.Errorf("tools: mutation approval exceeds %d bytes", MaxMutationApprovalBytes)
	}
	canonical, err := signing.Canonicalize(raw)
	if err != nil {
		return MutationApprovalV2{}, fmt.Errorf("tools: decode mutation approval v2: %w", err)
	}
	if !bytes.Equal(raw, canonical) {
		return MutationApprovalV2{}, errors.New("tools: mutation approval v2: noncanonical JSON")
	}
	envelope, err := mutationApprovalObject(canonical, "body signature")
	if err != nil {
		return MutationApprovalV2{}, err
	}
	return decodeMutationApprovalV2Canonical(canonical, envelope)
}

func decodeMutationApprovalV2Canonical(canonical []byte, envelope map[string]json.RawMessage) (MutationApprovalV2, error) {
	bodyObj, err := mutationApprovalObject(envelope["body"], "version mutation_id workspace_hash path after_hash timestamp agent_id approval_mode")
	if err != nil {
		return MutationApprovalV2{}, fmt.Errorf("tools: mutation approval v2 body: %w", err)
	}
	if !bytes.Equal(bodyObj["version"], []byte("2")) {
		return MutationApprovalV2{}, errors.New("tools: mutation approval v2 body: unsupported version")
	}
	if _, err := mutationApprovalObject(envelope["signature"], "alg kid sig"); err != nil {
		return MutationApprovalV2{}, fmt.Errorf("tools: mutation approval v2 signature: %w", err)
	}
	var approval MutationApprovalV2
	if err := json.Unmarshal(canonical, &approval); err != nil {
		return MutationApprovalV2{}, fmt.Errorf("tools: decode mutation approval v2: %w", err)
	}
	if err := validateMutationApprovalBodyV2(approval.Body); err != nil {
		return MutationApprovalV2{}, err
	}
	if err := validateMutationApprovalSig(approval.Body.AgentID, approval.Signature); err != nil {
		return MutationApprovalV2{}, err
	}
	return approval, nil
}

// DecodeMutationApprovalAny strictly decodes either a v1 (7-field body without
// version) or v2 (8-field canonical body with "version": 2) envelope of at most
// MaxMutationApprovalBytes (ADR 0006). Callers must still call
// VerifyMutationApprovalAny with a trusted verifier before relying on the record.
func DecodeMutationApprovalAny(raw []byte) (MutationApprovalRecord, error) {
	if len(raw) > MaxMutationApprovalBytes {
		return MutationApprovalRecord{}, fmt.Errorf("tools: mutation approval exceeds %d bytes", MaxMutationApprovalBytes)
	}
	canonical, err := signing.Canonicalize(raw)
	if err != nil {
		return MutationApprovalRecord{}, fmt.Errorf("tools: decode mutation approval: %w", err)
	}
	envelope, err := mutationApprovalObject(canonical, "body signature")
	if err != nil {
		return MutationApprovalRecord{}, err
	}
	var bodyObj map[string]json.RawMessage
	if err := json.Unmarshal(envelope["body"], &bodyObj); err != nil {
		return MutationApprovalRecord{}, fmt.Errorf("tools: mutation approval body: %w", err)
	}
	if _, hasVersion := bodyObj["version"]; hasVersion {
		if !bytes.Equal(raw, canonical) {
			return MutationApprovalRecord{}, errors.New("tools: mutation approval v2: noncanonical JSON")
		}
		v2, err := decodeMutationApprovalV2Canonical(canonical, envelope)
		if err != nil {
			return MutationApprovalRecord{}, err
		}
		return MutationApprovalRecord{
			Version:   MutationApprovalVersionV2,
			Body:      v2.Body.common(),
			Signature: v2.Signature,
		}, nil
	}
	v1, err := decodeMutationApprovalV1Canonical(canonical, envelope)
	if err != nil {
		return MutationApprovalRecord{}, err
	}
	return MutationApprovalRecord{
		Version:   MutationApprovalVersionV1,
		Body:      v1.Body,
		Signature: v1.Signature,
	}, nil
}

// VerifyMutationApproval authenticates the complete v1 body and validates its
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

// VerifyMutationApprovalV2 authenticates the complete v2 body and validates
// its semantics and key/algorithm binding strictly under
// MutationApprovalDomainV2 (ADR 0006).
func VerifyMutationApprovalV2(ctx context.Context, verifier signing.Verifier, approval MutationApprovalV2) error {
	if err := mutationApprovalContext(ctx); err != nil {
		return err
	}
	if verifier == nil {
		return signing.ErrUninitializedKey
	}
	if err := validateMutationApprovalBodyV2(approval.Body); err != nil {
		return err
	}
	if err := validateMutationApprovalSig(approval.Body.AgentID, approval.Signature); err != nil {
		return err
	}
	if approval.Signature.KeyID != verifier.KeyID() || approval.Signature.Alg != verifier.Algorithm() {
		return signing.ErrKeyMismatch
	}
	if err := mutationApprovalWireSize(approval); err != nil {
		return err
	}
	payload, err := signing.MarshalCanonical(approval.Body)
	if err != nil {
		return err
	}
	if err := verifier.Verify(ctx, MutationApprovalDomainV2, payload, approval.Signature); err != nil {
		return fmt.Errorf("tools: verify mutation approval v2: %w", err)
	}
	return nil
}

// VerifyMutationApprovalAny authenticates a decoded v1 or v2 approval record
// strictly under its corresponding domain (ADR 0006).
func VerifyMutationApprovalAny(ctx context.Context, verifier signing.Verifier, record MutationApprovalRecord) error {
	switch record.Version {
	case MutationApprovalVersionV1:
		v1, _ := record.V1()
		return VerifyMutationApproval(ctx, verifier, v1)
	case MutationApprovalVersionV2:
		v2, _ := record.V2()
		return VerifyMutationApprovalV2(ctx, verifier, v2)
	default:
		return fmt.Errorf("tools: mutation approval: unsupported version %d", record.Version)
	}
}

// BindMutationApproval verifies that a v1 approval's fields bind strictly to
// receipt, including forward vs undo directionality.
func BindMutationApproval(receipt MutationReceipt, approval MutationApproval) error {
	if !ValidMutationApprovalMode(approval.Body.ApprovalMode) {
		return errors.New("tools: mutation approval: invalid approval mode")
	}
	return bindMutationApprovalFields(receipt, approval.Body)
}

// BindMutationApprovalV2 verifies that a v2 approval's fields bind strictly to
// receipt, including forward vs undo directionality (rejecting grant_file on
// inverse receipts, ADR 0006).
func BindMutationApprovalV2(receipt MutationReceipt, approval MutationApprovalV2) error {
	if approval.Body.Version != MutationApprovalVersionV2 {
		return errors.New("tools: mutation approval v2: unsupported version")
	}
	if !ValidMutationApprovalModeV2(approval.Body.ApprovalMode) {
		return errors.New("tools: mutation approval v2: invalid approval mode")
	}
	return bindMutationApprovalFields(receipt, approval.Body.common())
}

// BindMutationApprovalAny verifies that a v1 or v2 approval record's fields
// bind strictly to receipt, enforcing the closed enum for record.Version and
// forward vs undo directionality (ADR 0006).
func BindMutationApprovalAny(receipt MutationReceipt, record MutationApprovalRecord) error {
	switch record.Version {
	case MutationApprovalVersionV1:
		if !ValidMutationApprovalMode(record.Body.ApprovalMode) {
			return errors.New("tools: mutation approval: invalid approval mode")
		}
		return bindMutationApprovalFields(receipt, record.Body)
	case MutationApprovalVersionV2:
		if !ValidMutationApprovalModeV2(record.Body.ApprovalMode) {
			return errors.New("tools: mutation approval v2: invalid approval mode")
		}
		return bindMutationApprovalFields(receipt, record.Body)
	default:
		return fmt.Errorf("tools: mutation approval: unsupported version %d", record.Version)
	}
}

func bindMutationApprovalFields(receipt MutationReceipt, a MutationApprovalBody) error {
	r := receipt.Body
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
	return mutationApprovalWireSize(approval)
}

func mutationApprovalWireSize(approval any) error {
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

func validateMutationApprovalBodyCommon(mutationID, workspaceHash, path, afterHash, timestamp, agentID string) error {
	if !validMutationID(mutationID) {
		return errors.New("tools: mutation approval: invalid mutation identity")
	}
	if !mutationReceiptHash(workspaceHash) || !mutationReceiptHash(agentID) {
		return errors.New("tools: mutation approval: invalid workspace or agent hash")
	}
	if afterHash != absentHash && !mutationReceiptHash(afterHash) {
		return errors.New("tools: mutation approval: invalid after hash")
	}
	if !fs.ValidPath(path) || path == "." || strings.ContainsAny(path, "\\\x00") || len(path) >= 2 && path[1] == ':' {
		return errors.New("tools: mutation approval: noncanonical relative path")
	}
	at, err := time.Parse(time.RFC3339Nano, timestamp)
	if err != nil || at.UTC().Format(time.RFC3339Nano) != timestamp {
		return errors.New("tools: mutation approval: noncanonical UTC timestamp")
	}
	return nil
}

func validateMutationApprovalBody(body MutationApprovalBody) error {
	if err := validateMutationApprovalBodyCommon(body.MutationID, body.WorkspaceHash, body.Path, body.AfterHash, body.Timestamp, body.AgentID); err != nil {
		return err
	}
	if !ValidMutationApprovalMode(body.ApprovalMode) {
		return errors.New("tools: mutation approval: invalid approval mode")
	}
	return nil
}

func validateMutationApprovalBodyV2(body MutationApprovalBodyV2) error {
	if body.Version != MutationApprovalVersionV2 {
		return errors.New("tools: mutation approval v2: unsupported version")
	}
	if err := validateMutationApprovalBodyCommon(body.MutationID, body.WorkspaceHash, body.Path, body.AfterHash, body.Timestamp, body.AgentID); err != nil {
		return err
	}
	if !ValidMutationApprovalModeV2(body.ApprovalMode) {
		return errors.New("tools: mutation approval v2: invalid approval mode")
	}
	return nil
}

func validateMutationApprovalSignature(approval MutationApproval) error {
	return validateMutationApprovalSig(approval.Body.AgentID, approval.Signature)
}

func validateMutationApprovalSig(agentID string, sig signing.Signature) error {
	if sig.KeyID != agentID {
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
