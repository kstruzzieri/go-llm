package main

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode"

	"github.com/kstruzzieri/go-llm/agent"
	agenttools "github.com/kstruzzieri/go-llm/agent/tools"
	"github.com/kstruzzieri/go-llm/internal/promptfence"
	"github.com/kstruzzieri/go-llm/internal/secretscan"
	"github.com/kstruzzieri/go-llm/provider"
	"github.com/kstruzzieri/go-llm/signing"
)

// DecisionLedgerDomain separates v1 opt-in decision ledger entries from
// mutation receipts, write-approval provenance, and other signed records
// (ADR 0005).
const DecisionLedgerDomain = "go-llm/decision-ledger/v1"

// MaxDecisionLedgerEntryBytes bounds one canonical signed decision ledger
// envelope before canonicalization.
const MaxDecisionLedgerEntryBytes = 32 * 1024

// DecisionLedgerGenesisDigest is the prev_digest of sequence 1 in a workspace's
// decision ledger hash chain.
const DecisionLedgerGenesisDigest = "0000000000000000000000000000000000000000000000000000000000000000"

// maxDecisionReasonRunes caps an operator-entered denial reason.
const maxDecisionReasonRunes = 256

// Closed-enum host approval-boundary event types recorded by the opt-in
// decision ledger (ADR 0005).
const (
	DecisionEventGoalSubmitted       = "goal_submitted"
	DecisionEventApprovalDenied      = "approval_denied"
	DecisionEventGrantChanged        = "grant_changed"
	DecisionEventStrictFreshApproval = "strict_fresh_approval"
	DecisionEventAdvisoryStaged      = "advisory_staged"
	DecisionEventUndoApplied         = "undo_applied"
)

// DecisionLedgerBody is the closed-schema, content-light signed payload of one
// decision ledger entry (ADR 0005). It stores identifiers, paths, and SHA-256
// digests — never raw prompts, model answers, tool arguments, or tool outputs.
type DecisionLedgerBody struct {
	Sequence      int64    `json:"sequence"`
	PrevDigest    string   `json:"prev_digest"`
	EventType     string   `json:"event_type"`
	Timestamp     string   `json:"timestamp"`
	WorkspaceHash string   `json:"workspace_hash"`
	SessionID     string   `json:"session_id"`
	AgentID       string   `json:"agent_id"`
	ToolName      string   `json:"tool_name"`
	Target        string   `json:"target"`
	Digest        string   `json:"digest"`
	Action        string   `json:"action"`
	Scope         string   `json:"scope"`
	ReasonAuthor  string   `json:"reason_author"`
	Reason        string   `json:"reason"`
	Paths         []string `json:"paths"`
	ReceiptIDs    []string `json:"receipt_ids"`
}

// DecisionLedgerEntry is a portable decision ledger body with its detached
// Ed25519 signature.
type DecisionLedgerEntry struct {
	Body      DecisionLedgerBody `json:"body"`
	Signature signing.Signature  `json:"signature"`
}

func validDecisionEventType(eventType string) bool {
	switch eventType {
	case DecisionEventGoalSubmitted,
		DecisionEventApprovalDenied,
		DecisionEventGrantChanged,
		DecisionEventStrictFreshApproval,
		DecisionEventAdvisoryStaged,
		DecisionEventUndoApplied:
		return true
	default:
		return false
	}
}

func isLowerHex64(s string) bool {
	if len(s) != sha256.Size*2 {
		return false
	}
	for _, c := range s {
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

func hasControlOrNonGraphic(s string) bool {
	for _, r := range s {
		if !unicode.IsGraphic(r) {
			return true
		}
	}
	return false
}

func validateDecisionLedgerBody(body DecisionLedgerBody) error {
	if body.Sequence < 1 {
		return errors.New("golem: decision ledger: sequence must be positive")
	}
	if !isLowerHex64(body.PrevDigest) {
		return errors.New("golem: decision ledger: invalid prev_digest")
	}
	if body.Sequence == 1 && body.PrevDigest != DecisionLedgerGenesisDigest {
		return errors.New("golem: decision ledger: sequence 1 must use genesis prev_digest")
	}
	if body.Sequence > 1 && body.PrevDigest == DecisionLedgerGenesisDigest {
		return errors.New("golem: decision ledger: non-genesis entry cannot use genesis prev_digest")
	}
	if !validDecisionEventType(body.EventType) {
		return errors.New("golem: decision ledger: invalid event_type")
	}
	at, err := time.Parse(time.RFC3339Nano, body.Timestamp)
	if err != nil || at.UTC().Format(time.RFC3339Nano) != body.Timestamp {
		return errors.New("golem: decision ledger: noncanonical UTC timestamp")
	}
	if !isLowerHex64(body.WorkspaceHash) || !isLowerHex64(body.AgentID) {
		return errors.New("golem: decision ledger: invalid workspace or agent hash")
	}
	if body.Digest != "" && !isLowerHex64(body.Digest) {
		return errors.New("golem: decision ledger: invalid digest")
	}
	if body.Paths == nil || body.ReceiptIDs == nil {
		return errors.New("golem: decision ledger: paths and receipt_ids must be JSON arrays")
	}
	if body.Reason != "" {
		if body.EventType != DecisionEventApprovalDenied || body.ReasonAuthor != "operator" {
			return errors.New("golem: decision ledger: reason requires approval_denied and operator author")
		}
		if len([]rune(body.Reason)) > maxDecisionReasonRunes || hasControlOrNonGraphic(body.Reason) {
			return errors.New("golem: decision ledger: invalid operator reason")
		}
	} else if body.ReasonAuthor != "" {
		return errors.New("golem: decision ledger: reason_author requires non-empty reason")
	}
	for _, field := range []string{body.SessionID, body.ToolName, body.Target, body.Action, body.Scope} {
		if hasControlOrNonGraphic(field) {
			return errors.New("golem: decision ledger: control character in metadata")
		}
	}
	for _, p := range body.Paths {
		if p == "" || hasControlOrNonGraphic(p) {
			return errors.New("golem: decision ledger: invalid path entry")
		}
	}
	for _, id := range body.ReceiptIDs {
		if len(id) < 26 || hasControlOrNonGraphic(id) {
			return errors.New("golem: decision ledger: invalid receipt id")
		}
	}
	switch body.EventType {
	case DecisionEventGoalSubmitted:
		if !isLowerHex64(body.Digest) {
			return errors.New("golem: decision ledger: goal_submitted requires sha256 digest")
		}
	case DecisionEventApprovalDenied, DecisionEventStrictFreshApproval:
		if body.ToolName == "" || body.Target == "" {
			return errors.New("golem: decision ledger: tool decision requires tool_name and target")
		}
	case DecisionEventGrantChanged:
		switch body.Action {
		case "created", "revoked":
			if body.Target == "" || body.Scope == "" {
				return errors.New("golem: decision ledger: grant_changed requires grant id and scope")
			}
		case "cleared":
			if body.Scope == "" {
				return errors.New("golem: decision ledger: grant_changed cleared requires scope")
			}
		default:
			return errors.New("golem: decision ledger: invalid grant_changed action")
		}
	case DecisionEventAdvisoryStaged:
		if body.Scope == "" || !isLowerHex64(body.Digest) {
			return errors.New("golem: decision ledger: advisory_staged requires source scope and sha256 digest")
		}
	case DecisionEventUndoApplied:
		if body.Scope == "" || len(body.Paths) == 0 || len(body.ReceiptIDs) == 0 {
			return errors.New("golem: decision ledger: undo_applied requires checkpoint scope, paths, and receipt_ids")
		}
	}
	return nil
}

func validateDecisionLedgerSignature(entry DecisionLedgerEntry) error {
	sig := entry.Signature
	if sig.KeyID != entry.Body.AgentID {
		return signing.ErrKeyMismatch
	}
	var size int
	switch sig.Alg {
	case signing.AlgEd25519:
		size = ed25519.SignatureSize
	case signing.AlgHMACSHA256:
		size = sha256.Size
	default:
		return errors.New("golem: decision ledger: unsupported signature algorithm")
	}
	if len(sig.Bytes) != size {
		return signing.ErrInvalidSignature
	}
	return nil
}

func decisionLedgerSize(entry DecisionLedgerEntry) error {
	var raw bytes.Buffer
	enc := json.NewEncoder(&raw)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(entry); err != nil {
		return fmt.Errorf("golem: encode decision ledger entry: %w", err)
	}
	if raw.Len()-1 > MaxDecisionLedgerEntryBytes {
		return fmt.Errorf("golem: decision ledger entry exceeds %d bytes", MaxDecisionLedgerEntryBytes)
	}
	return nil
}

func signDecisionLedgerEntry(ctx context.Context, signer signing.Signer, body DecisionLedgerBody) (DecisionLedgerEntry, []byte, error) {
	if ctx == nil {
		return DecisionLedgerEntry{}, nil, errors.New("golem: decision ledger: nil context")
	}
	if err := ctx.Err(); err != nil {
		return DecisionLedgerEntry{}, nil, err
	}
	if signer == nil {
		return DecisionLedgerEntry{}, nil, signing.ErrUninitializedKey
	}
	if body.Paths == nil {
		body.Paths = []string{}
	}
	if body.ReceiptIDs == nil {
		body.ReceiptIDs = []string{}
	}
	if err := validateDecisionLedgerBody(body); err != nil {
		return DecisionLedgerEntry{}, nil, err
	}
	if body.AgentID != signer.KeyID() {
		return DecisionLedgerEntry{}, nil, signing.ErrKeyMismatch
	}
	size := ed25519.SignatureSize
	if signer.Algorithm() == signing.AlgHMACSHA256 {
		size = sha256.Size
	}
	entry := DecisionLedgerEntry{
		Body: body,
		Signature: signing.Signature{
			Alg:   signer.Algorithm(),
			KeyID: signer.KeyID(),
			Bytes: make([]byte, size),
		},
	}
	if err := decisionLedgerSize(entry); err != nil {
		return DecisionLedgerEntry{}, nil, err
	}
	payload, err := signing.MarshalCanonical(body)
	if err != nil {
		return DecisionLedgerEntry{}, nil, err
	}
	sig, err := signer.Sign(ctx, DecisionLedgerDomain, payload)
	if err != nil {
		return DecisionLedgerEntry{}, nil, fmt.Errorf("golem: sign decision ledger entry: %w", err)
	}
	if sig.Alg != signer.Algorithm() || sig.KeyID != signer.KeyID() {
		return DecisionLedgerEntry{}, nil, signing.ErrKeyMismatch
	}
	entry.Signature = sig
	if err := validateDecisionLedgerSignature(entry); err != nil {
		return DecisionLedgerEntry{}, nil, err
	}
	raw, err := signing.MarshalCanonical(entry)
	if err != nil {
		return DecisionLedgerEntry{}, nil, err
	}
	if len(raw) > MaxDecisionLedgerEntryBytes {
		return DecisionLedgerEntry{}, nil, fmt.Errorf("golem: decision ledger entry exceeds %d bytes", MaxDecisionLedgerEntryBytes)
	}
	return entry, raw, nil
}

func decisionLedgerObject(raw []byte, members string) (map[string]json.RawMessage, error) {
	var object map[string]json.RawMessage
	if err := json.Unmarshal(raw, &object); err != nil {
		return nil, err
	}
	names := strings.Fields(members)
	if len(object) != len(names) {
		return nil, errors.New("golem: decision ledger: wrong object members")
	}
	for _, name := range names {
		value, ok := object[name]
		if !ok || bytes.Equal(value, []byte("null")) {
			return nil, fmt.Errorf("golem: decision ledger: missing or null %s", name)
		}
	}
	return object, nil
}

func decodeStoredDecisionLedgerEntry(raw []byte) (DecisionLedgerEntry, error) {
	if len(raw) > MaxDecisionLedgerEntryBytes {
		return DecisionLedgerEntry{}, fmt.Errorf("golem: decision ledger entry exceeds %d bytes", MaxDecisionLedgerEntryBytes)
	}
	canonical, err := signing.Canonicalize(raw)
	if err != nil {
		return DecisionLedgerEntry{}, fmt.Errorf("golem: decode decision ledger entry: %w", err)
	}
	if !bytes.Equal(raw, canonical) {
		return DecisionLedgerEntry{}, errors.New("golem: noncanonical stored decision ledger entry")
	}
	envelope, err := decisionLedgerObject(canonical, "body signature")
	if err != nil {
		return DecisionLedgerEntry{}, err
	}
	if _, err := decisionLedgerObject(envelope["body"],
		"sequence prev_digest event_type timestamp workspace_hash session_id agent_id tool_name target digest action scope reason_author reason paths receipt_ids"); err != nil {
		return DecisionLedgerEntry{}, err
	}
	if _, err := decisionLedgerObject(envelope["signature"], "alg kid sig"); err != nil {
		return DecisionLedgerEntry{}, err
	}
	var entry DecisionLedgerEntry
	if err := json.Unmarshal(canonical, &entry); err != nil {
		return DecisionLedgerEntry{}, fmt.Errorf("golem: decode decision ledger entry: %w", err)
	}
	if err := validateDecisionLedgerBody(entry.Body); err != nil {
		return DecisionLedgerEntry{}, err
	}
	if err := validateDecisionLedgerSignature(entry); err != nil {
		return DecisionLedgerEntry{}, err
	}
	return entry, nil
}

func verifyDecisionLedgerEntry(ctx context.Context, verifier signing.Verifier, entry DecisionLedgerEntry) error {
	if ctx == nil {
		return errors.New("golem: decision ledger: nil context")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if verifier == nil {
		return signing.ErrUninitializedKey
	}
	if err := validateDecisionLedgerBody(entry.Body); err != nil {
		return err
	}
	if err := validateDecisionLedgerSignature(entry); err != nil {
		return err
	}
	if entry.Signature.KeyID != verifier.KeyID() || entry.Signature.Alg != verifier.Algorithm() {
		return signing.ErrKeyMismatch
	}
	payload, err := signing.MarshalCanonical(entry.Body)
	if err != nil {
		return err
	}
	if err := verifier.Verify(ctx, DecisionLedgerDomain, payload, entry.Signature); err != nil {
		return fmt.Errorf("golem: verify decision ledger entry: %w", err)
	}
	return nil
}

// screenDecisionReason sanitizes an operator-entered denial reason to one
// graphic line, redacting recognized secrets both before and after control
// sanitization and capping rune length (ADR 0005).
func screenDecisionReason(raw string) string {
	line := promptfence.FlattenLine(strings.TrimSpace(raw))
	if line == "" {
		return ""
	}
	if hits := secretscan.Scan(line); len(hits) > 0 {
		line = secretscan.Redact(line, hits)
	}
	line = promptfence.FlattenLine(agent.SanitizePreview(line))
	if hits := secretscan.Scan(line); len(hits) > 0 {
		line = secretscan.Redact(line, hits)
	}
	var b strings.Builder
	for _, r := range strings.TrimSpace(line) {
		if unicode.IsGraphic(r) {
			b.WriteRune(r)
		}
	}
	runes := []rune(strings.TrimSpace(b.String()))
	if len(runes) > maxDecisionReasonRunes {
		runes = runes[:maxDecisionReasonRunes]
	}
	return string(runes)
}

// decisionTargetForToolCall produces a content-light, secret-free target
// identifier for a denied or strict-fresh-approved tool call (ADR 0005).
// File tools record a sanitized relative path (falling back to a SHA-256
// digest if the path looks like a credential or cannot be parsed). Other
// tools use argument digests. For a verifier the host supplies a digest of
// the displayed command in place of the synthetic empty arguments.
func decisionTargetForToolCall(call provider.ToolCall) string {
	switch call.Function.Name {
	case "write_file", "edit_file", "promote_artifact":
		var args struct {
			Path string `json:"path"`
		}
		if json.Unmarshal(call.Function.Arguments, &args) == nil && strings.TrimSpace(args.Path) != "" {
			clean := undoPathText(args.Path)
			if clean != withheldPathText && clean != "" && !hasControlOrNonGraphic(clean) {
				return clean
			}
		}
	}
	return "sha256:" + agenttools.ContentHash(call.Function.Arguments)
}
