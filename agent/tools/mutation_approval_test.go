package tools

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/kstruzzieri/go-llm/signing"
)

func testApprovalSigner(t *testing.T) *signing.Ed25519Signer {
	t.Helper()
	signer, _, err := signing.LoadOrCreateEd25519(filepath.Join(t.TempDir(), "signing", "agent-ed25519.pem"))
	if err != nil {
		t.Fatalf("LoadOrCreateEd25519: %v", err)
	}
	return signer
}

func TestMutationApprovalSignDecodeVerifyAllModes(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	signer := testApprovalSigner(t)
	verifier := signer.Verifier()
	wsHash := ContentHash([]byte("/workspace"))
	afterHash := ContentHash([]byte("hello"))

	modes := []struct {
		mode       string
		afterHash  string
		undoOf     string
		blanket    bool
		wantRender string
	}{
		{ApprovalModePrompt, afterHash, "", false, "approved at a prompt"},
		{ApprovalModeGrantAllEdits, afterHash, "", true, "session grant (/auto-edits)"},
		{ApprovalModeModeEdit, afterHash, "", true, "mode edit"},
		{ApprovalModeModeAuto, afterHash, "", true, "mode auto"},
		{ApprovalModeHeadlessAllowTool, afterHash, "", true, "headless -allow-tool"},
		{ApprovalModePromoteArtifact, afterHash, "", false, "approved at a prompt (scratch promotion)"},
		{ApprovalModeUndo, absentHash, rand.Text(), false, "undo"},
	}

	for _, tc := range modes {
		t.Run(tc.mode, func(t *testing.T) {
			t.Parallel()
			if !ValidMutationApprovalMode(tc.mode) {
				t.Fatalf("ValidMutationApprovalMode(%q) = false", tc.mode)
			}
			if IsBlanketApprovalMode(tc.mode) != tc.blanket {
				t.Fatalf("IsBlanketApprovalMode(%q) = %v, want %v", tc.mode, IsBlanketApprovalMode(tc.mode), tc.blanket)
			}
			rendered := RenderMutationApprovalMode(tc.mode)
			if rendered != tc.wantRender {
				t.Fatalf("RenderMutationApprovalMode(%q) = %q, want %q", tc.mode, rendered, tc.wantRender)
			}
			lower := strings.ToLower(rendered)
			if strings.Contains(lower, "read") || strings.Contains(lower, "reviewed") {
				t.Fatalf("RenderMutationApprovalMode(%q) = %q must never claim read/reviewed", tc.mode, rendered)
			}

			mutID := rand.Text()
			now := time.Now().UTC().Format(time.RFC3339Nano)
			body := MutationApprovalBody{
				MutationID:    mutID,
				WorkspaceHash: wsHash,
				Path:          "dir/file.go",
				AfterHash:     tc.afterHash,
				Timestamp:     now,
				AgentID:       signer.KeyID(),
				ApprovalMode:  tc.mode,
			}
			approval, err := SignMutationApproval(ctx, signer, body)
			if err != nil {
				t.Fatalf("SignMutationApproval: %v", err)
			}
			raw, err := signing.MarshalCanonical(approval)
			if err != nil {
				t.Fatalf("MarshalCanonical: %v", err)
			}
			decoded, err := DecodeMutationApproval(raw)
			if err != nil {
				t.Fatalf("DecodeMutationApproval: %v", err)
			}
			if err := VerifyMutationApproval(ctx, verifier, decoded); err != nil {
				t.Fatalf("VerifyMutationApproval: %v", err)
			}

			// Verify binding against matching receipt.
			beforeHash := absentHash
			if tc.afterHash == absentHash {
				beforeHash = afterHash
			}
			receipt, err := SignMutationReceipt(ctx, signer, MutationReceiptBody{
				Kind:          "intent",
				MutationID:    mutID,
				WorkspaceHash: wsHash,
				Path:          "dir/file.go",
				BeforeHash:    beforeHash,
				AfterHash:     tc.afterHash,
				Timestamp:     now,
				AgentID:       signer.KeyID(),
				UndoOf:        tc.undoOf,
			})
			if err != nil {
				t.Fatalf("SignMutationReceipt: %v", err)
			}
			if err := BindMutationApproval(receipt, decoded); err != nil {
				t.Fatalf("BindMutationApproval: %v", err)
			}
		})
	}
}

func TestMutationApprovalRejectsTamperAndInvalidModes(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	signer := testApprovalSigner(t)
	other := testApprovalSigner(t)
	wsHash := ContentHash([]byte("/workspace"))
	afterHash := ContentHash([]byte("hello"))
	mutID := rand.Text()
	now := time.Now().UTC().Format(time.RFC3339Nano)

	for _, bad := range []string{"", "unknown", "reviewed", "read", "PROMPT", "auto"} {
		if ValidMutationApprovalMode(bad) {
			t.Fatalf("ValidMutationApprovalMode(%q) = true, want false", bad)
		}
		_, err := SignMutationApproval(ctx, signer, MutationApprovalBody{
			MutationID:    mutID,
			WorkspaceHash: wsHash,
			Path:          "a.go",
			AfterHash:     afterHash,
			Timestamp:     now,
			AgentID:       signer.KeyID(),
			ApprovalMode:  bad,
		})
		if err == nil {
			t.Fatalf("SignMutationApproval(%q) succeeded, want error", bad)
		}
	}

	approval, err := SignMutationApproval(ctx, signer, MutationApprovalBody{
		MutationID:    mutID,
		WorkspaceHash: wsHash,
		Path:          "a.go",
		AfterHash:     afterHash,
		Timestamp:     now,
		AgentID:       signer.KeyID(),
		ApprovalMode:  ApprovalModePrompt,
	})
	if err != nil {
		t.Fatalf("SignMutationApproval: %v", err)
	}

	// Wrong verifier fails.
	if err := VerifyMutationApproval(ctx, other.Verifier(), approval); err == nil {
		t.Fatal("VerifyMutationApproval accepted wrong key")
	}

	// Tampering approval_mode invalidates signature.
	tampered := approval
	tampered.Body.ApprovalMode = ApprovalModeModeEdit
	if err := VerifyMutationApproval(ctx, signer.Verifier(), tampered); err == nil {
		t.Fatal("VerifyMutationApproval accepted tampered approval_mode")
	}

	// Extra/unknown field fails strict decode.
	raw, err := signing.MarshalCanonical(approval)
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatal(err)
	}
	m["extra"] = true
	badRaw, _ := json.Marshal(m)
	if _, err := DecodeMutationApproval(badRaw); err == nil {
		t.Fatal("DecodeMutationApproval accepted unknown top-level field")
	}

	// Forward vs undo binding mismatch fails.
	invReceipt, err := SignMutationReceipt(ctx, signer, MutationReceiptBody{
		Kind:          "intent",
		MutationID:    mutID,
		WorkspaceHash: wsHash,
		Path:          "a.go",
		BeforeHash:    ContentHash([]byte("old")),
		AfterHash:     afterHash,
		Timestamp:     now,
		AgentID:       signer.KeyID(),
		UndoOf:        rand.Text(),
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := BindMutationApproval(invReceipt, approval); err == nil {
		t.Fatal("BindMutationApproval accepted non-undo approval for inverse receipt")
	}
}
