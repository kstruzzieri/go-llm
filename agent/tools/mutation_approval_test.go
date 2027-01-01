package tools

import (
	"bytes"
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

func TestMutationApprovalV2SignDecodeVerifyAndDualReader(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	signer := testApprovalSigner(t)
	verifier := signer.Verifier()
	wsHash := ContentHash([]byte("/workspace"))
	afterHash := ContentHash([]byte("hello"))

	if ValidMutationApprovalMode(ApprovalModeGrantFile) {
		t.Fatal("ValidMutationApprovalMode(grant_file) = true, want false (closed v1 enum)")
	}
	if !ValidMutationApprovalModeV2(ApprovalModeGrantFile) {
		t.Fatal("ValidMutationApprovalModeV2(grant_file) = false, want true")
	}
	if IsBlanketApprovalMode(ApprovalModeGrantFile) {
		t.Fatal("IsBlanketApprovalMode(grant_file) = true, want false")
	}
	rendered := RenderMutationApprovalMode(ApprovalModeGrantFile)
	if rendered != "session file grant" {
		t.Fatalf("RenderMutationApprovalMode(grant_file) = %q, want %q", rendered, "session file grant")
	}
	if lower := strings.ToLower(rendered); strings.Contains(lower, "read") || strings.Contains(lower, "reviewed") {
		t.Fatalf("RenderMutationApprovalMode(grant_file) = %q must never claim read/reviewed", rendered)
	}

	modes := []struct {
		mode      string
		afterHash string
		undoOf    string
	}{
		{ApprovalModePrompt, afterHash, ""},
		{ApprovalModeGrantFile, afterHash, ""},
		{ApprovalModeGrantAllEdits, afterHash, ""},
		{ApprovalModeModeEdit, afterHash, ""},
		{ApprovalModeModeAuto, afterHash, ""},
		{ApprovalModeHeadlessAllowTool, afterHash, ""},
		{ApprovalModePromoteArtifact, afterHash, ""},
		{ApprovalModeUndo, absentHash, rand.Text()},
	}

	for _, tc := range modes {
		t.Run("v2/"+tc.mode, func(t *testing.T) {
			t.Parallel()
			mutID := rand.Text()
			now := time.Now().UTC().Format(time.RFC3339Nano)
			body := MutationApprovalBodyV2{
				Version:       MutationApprovalVersionV2,
				MutationID:    mutID,
				WorkspaceHash: wsHash,
				Path:          "dir/file.go",
				AfterHash:     tc.afterHash,
				Timestamp:     now,
				AgentID:       signer.KeyID(),
				ApprovalMode:  tc.mode,
			}
			v2, err := SignMutationApprovalV2(ctx, signer, body)
			if err != nil {
				t.Fatalf("SignMutationApprovalV2: %v", err)
			}
			raw, err := signing.MarshalCanonical(v2)
			if err != nil {
				t.Fatalf("MarshalCanonical(v2): %v", err)
			}

			// Strict v1 decoder must always reject 8-field v2 envelopes.
			if _, err := DecodeMutationApproval(raw); err == nil {
				t.Fatalf("DecodeMutationApproval (v1) accepted v2 envelope for %s", tc.mode)
			}

			decodedV2, err := DecodeMutationApprovalV2(raw)
			if err != nil {
				t.Fatalf("DecodeMutationApprovalV2: %v", err)
			}
			if err := VerifyMutationApprovalV2(ctx, verifier, decodedV2); err != nil {
				t.Fatalf("VerifyMutationApprovalV2: %v", err)
			}

			// Dual-version reader decodes, verifies, binds, and round-trips canonical bytes.
			rec, err := DecodeMutationApprovalAny(raw)
			if err != nil {
				t.Fatalf("DecodeMutationApprovalAny(v2): %v", err)
			}
			if rec.Version != MutationApprovalVersionV2 || rec.Body.ApprovalMode != tc.mode {
				t.Fatalf("decoded record = %+v, want version=2 mode=%s", rec, tc.mode)
			}
			if _, ok := rec.V1(); ok {
				t.Fatal("v2 record reported V1() == true")
			}
			if gotV2, ok := rec.V2(); !ok || gotV2.Body.Version != MutationApprovalVersionV2 {
				t.Fatalf("v2 record V2() = %+v, %v", gotV2, ok)
			}
			reencoded, err := signing.MarshalCanonical(rec)
			if err != nil {
				t.Fatalf("MarshalCanonical(record v2): %v", err)
			}
			if !bytes.Equal(reencoded, raw) {
				t.Fatalf("reencoded v2 mismatch:\ngot:  %s\nwant: %s", reencoded, raw)
			}
			if err := VerifyMutationApprovalAny(ctx, verifier, rec); err != nil {
				t.Fatalf("VerifyMutationApprovalAny(v2): %v", err)
			}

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
			if err := BindMutationApprovalV2(receipt, decodedV2); err != nil {
				t.Fatalf("BindMutationApprovalV2: %v", err)
			}
			if err := BindMutationApprovalAny(receipt, rec); err != nil {
				t.Fatalf("BindMutationApprovalAny(v2): %v", err)
			}
		})
	}

	// Dual-version reader also decodes, verifies, binds, and round-trips v1 envelopes.
	t.Run("dual_reader_v1", func(t *testing.T) {
		t.Parallel()
		mutID := rand.Text()
		now := time.Now().UTC().Format(time.RFC3339Nano)
		v1, err := SignMutationApproval(ctx, signer, MutationApprovalBody{
			MutationID:    mutID,
			WorkspaceHash: wsHash,
			Path:          "dir/file.go",
			AfterHash:     afterHash,
			Timestamp:     now,
			AgentID:       signer.KeyID(),
			ApprovalMode:  ApprovalModePrompt,
		})
		if err != nil {
			t.Fatal(err)
		}
		raw, err := signing.MarshalCanonical(v1)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := DecodeMutationApprovalV2(raw); err == nil {
			t.Fatal("DecodeMutationApprovalV2 accepted 7-field v1 envelope")
		}
		rec, err := DecodeMutationApprovalAny(raw)
		if err != nil {
			t.Fatalf("DecodeMutationApprovalAny(v1): %v", err)
		}
		if rec.Version != MutationApprovalVersionV1 || rec.Body.ApprovalMode != ApprovalModePrompt {
			t.Fatalf("decoded v1 record = %+v, want version=1 mode=prompt", rec)
		}
		if _, ok := rec.V2(); ok {
			t.Fatal("v1 record reported V2() == true")
		}
		if _, ok := rec.V1(); !ok {
			t.Fatal("v1 record reported V1() == false")
		}
		reencoded, err := signing.MarshalCanonical(rec)
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(reencoded, raw) {
			t.Fatalf("reencoded v1 mismatch:\ngot:  %s\nwant: %s", reencoded, raw)
		}
		if err := VerifyMutationApprovalAny(ctx, verifier, rec); err != nil {
			t.Fatalf("VerifyMutationApprovalAny(v1): %v", err)
		}
		receipt, err := SignMutationReceipt(ctx, signer, MutationReceiptBody{
			Kind:          "intent",
			MutationID:    mutID,
			WorkspaceHash: wsHash,
			Path:          "dir/file.go",
			BeforeHash:    absentHash,
			AfterHash:     afterHash,
			Timestamp:     now,
			AgentID:       signer.KeyID(),
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := BindMutationApprovalAny(receipt, rec); err != nil {
			t.Fatalf("BindMutationApprovalAny(v1): %v", err)
		}
	})
}

func TestMutationApprovalV2SecurityAndRejectionCases(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	signer := testApprovalSigner(t)
	other := testApprovalSigner(t)
	wsHash := ContentHash([]byte("/workspace"))
	afterHash := ContentHash([]byte("hello"))
	mutID := rand.Text()
	now := time.Now().UTC().Format(time.RFC3339Nano)

	v2Body := MutationApprovalBodyV2{
		Version:       MutationApprovalVersionV2,
		MutationID:    mutID,
		WorkspaceHash: wsHash,
		Path:          "a.go",
		AfterHash:     afterHash,
		Timestamp:     now,
		AgentID:       signer.KeyID(),
		ApprovalMode:  ApprovalModeGrantFile,
	}
	v2Valid, err := SignMutationApprovalV2(ctx, signer, v2Body)
	if err != nil {
		t.Fatal(err)
	}
	v2Raw, err := signing.MarshalCanonical(v2Valid)
	if err != nil {
		t.Fatal(err)
	}

	t.Run("v1_rejects_grant_file", func(t *testing.T) {
		v1GrantFile := MutationApprovalBody{
			MutationID:    mutID,
			WorkspaceHash: wsHash,
			Path:          "a.go",
			AfterHash:     afterHash,
			Timestamp:     now,
			AgentID:       signer.KeyID(),
			ApprovalMode:  ApprovalModeGrantFile,
		}
		if _, err := SignMutationApproval(ctx, signer, v1GrantFile); err == nil {
			t.Fatal("SignMutationApproval (v1) accepted grant_file")
		}
		// Even a manually signed 7-field v1 body with grant_file must fail decode/verify/bind.
		payload, err := signing.MarshalCanonical(v1GrantFile)
		if err != nil {
			t.Fatal(err)
		}
		sig, err := signer.Sign(ctx, MutationApprovalDomain, payload)
		if err != nil {
			t.Fatal(err)
		}
		forged := MutationApproval{Body: v1GrantFile, Signature: sig}
		forgedRaw, err := signing.MarshalCanonical(forged)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := DecodeMutationApproval(forgedRaw); err == nil {
			t.Fatal("DecodeMutationApproval accepted 7-field grant_file")
		}
		if _, err := DecodeMutationApprovalAny(forgedRaw); err == nil {
			t.Fatal("DecodeMutationApprovalAny accepted 7-field grant_file")
		}
		if err := VerifyMutationApproval(ctx, signer.Verifier(), forged); err == nil {
			t.Fatal("VerifyMutationApproval accepted grant_file")
		}
		if err := VerifyMutationApprovalAny(ctx, signer.Verifier(), MutationApprovalRecord{
			Version: MutationApprovalVersionV1, Body: v1GrantFile, Signature: sig,
		}); err == nil {
			t.Fatal("VerifyMutationApprovalAny accepted v1 record with grant_file")
		}
	})

	t.Run("cross_domain_replay_rejected", func(t *testing.T) {
		// v2 body signed under v1 domain must fail verification.
		v2Payload, err := signing.MarshalCanonical(v2Body)
		if err != nil {
			t.Fatal(err)
		}
		sigUnderV1, err := signer.Sign(ctx, MutationApprovalDomain, v2Payload)
		if err != nil {
			t.Fatal(err)
		}
		crossV2 := MutationApprovalV2{Body: v2Body, Signature: sigUnderV1}
		crossV2Raw, err := signing.MarshalCanonical(crossV2)
		if err != nil {
			t.Fatal(err)
		}
		recV2, err := DecodeMutationApprovalAny(crossV2Raw)
		if err != nil {
			t.Fatalf("structural decode of cross-domain v2 failed unexpectedly: %v", err)
		}
		if err := VerifyMutationApprovalV2(ctx, signer.Verifier(), crossV2); err == nil {
			t.Fatal("VerifyMutationApprovalV2 accepted v2 body signed under v1 domain")
		}
		if err := VerifyMutationApprovalAny(ctx, signer.Verifier(), recV2); err == nil {
			t.Fatal("VerifyMutationApprovalAny accepted v2 body signed under v1 domain")
		}

		// v1 body signed under v2 domain must fail verification.
		v1Body := MutationApprovalBody{
			MutationID:    mutID,
			WorkspaceHash: wsHash,
			Path:          "a.go",
			AfterHash:     afterHash,
			Timestamp:     now,
			AgentID:       signer.KeyID(),
			ApprovalMode:  ApprovalModePrompt,
		}
		v1Payload, err := signing.MarshalCanonical(v1Body)
		if err != nil {
			t.Fatal(err)
		}
		sigUnderV2, err := signer.Sign(ctx, MutationApprovalDomainV2, v1Payload)
		if err != nil {
			t.Fatal(err)
		}
		crossV1 := MutationApproval{Body: v1Body, Signature: sigUnderV2}
		crossV1Raw, err := signing.MarshalCanonical(crossV1)
		if err != nil {
			t.Fatal(err)
		}
		recV1, err := DecodeMutationApprovalAny(crossV1Raw)
		if err != nil {
			t.Fatalf("structural decode of cross-domain v1 failed unexpectedly: %v", err)
		}
		if err := VerifyMutationApproval(ctx, signer.Verifier(), crossV1); err == nil {
			t.Fatal("VerifyMutationApproval accepted v1 body signed under v2 domain")
		}
		if err := VerifyMutationApprovalAny(ctx, signer.Verifier(), recV1); err == nil {
			t.Fatal("VerifyMutationApprovalAny accepted v1 body signed under v2 domain")
		}
	})

	t.Run("tampered_version_values_rejected", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			val  string
		}{
			{"zero", "0"},
			{"one", "1"},
			{"three", "3"},
			{"negative", "-2"},
			{"float", "2.0"},
			{"exponent", "2e0"},
			{"string", `"2"`},
			{"null", "null"},
			{"bool", "true"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				raw := bytes.Replace(v2Raw, []byte(`"version":2`), []byte(`"version":`+tc.val), 1)
				if bytes.Equal(raw, v2Raw) {
					t.Fatal("test fixture did not replace version literal")
				}
				if _, err := DecodeMutationApprovalV2(raw); err == nil {
					t.Fatalf("DecodeMutationApprovalV2 accepted version=%s", tc.val)
				}
				if _, err := DecodeMutationApprovalAny(raw); err == nil {
					t.Fatalf("DecodeMutationApprovalAny accepted version=%s", tc.val)
				}
			})
		}

		// SignMutationApprovalV2 also rejects wrong integer versions.
		for _, badVer := range []int{0, 1, 3, -1} {
			bad := v2Body
			bad.Version = badVer
			if _, err := SignMutationApprovalV2(ctx, signer, bad); err == nil {
				t.Fatalf("SignMutationApprovalV2 accepted version=%d", badVer)
			}
		}
	})

	t.Run("structural_and_canonical_violations_rejected", func(t *testing.T) {
		cases := []struct {
			name string
			raw  []byte
		}{
			{"leading_whitespace", append([]byte(" "), v2Raw...)},
			{"trailing_newline", append(append([]byte(nil), v2Raw...), '\n')},
			{"unsorted_keys", func() []byte {
				// Go struct order puts mutation_id before after_hash (non-canonical).
				b, err := json.Marshal(v2Valid)
				if err != nil {
					t.Fatal(err)
				}
				return b
			}()},
			{"duplicate_version", bytes.Replace(v2Raw, []byte(`"version":2`), []byte(`"version":2,"version":2`), 1)},
			{"case_variant_version", bytes.Replace(v2Raw, []byte(`"version":2`), []byte(`"Version":2`), 1)},
			{"unknown_body_member", bytes.Replace(v2Raw, []byte(`"version":2`), []byte(`"extra":1,"version":2`), 1)},
			{"unknown_envelope_member", bytes.Replace(v2Raw, []byte(`{"body":`), []byte(`{"extra":true,"body":`), 1)},
			{"missing_approval_mode", bytes.Replace(v2Raw, []byte(`,"approval_mode":"grant_file"`), nil, 1)},
			{"null_path", bytes.Replace(v2Raw, []byte(`"path":"a.go"`), []byte(`"path":null`), 1)},
			{"noncanonical_path", bytes.Replace(v2Raw, []byte(`"path":"a.go"`), []byte(`"path":"./a.go"`), 1)},
			{"noncanonical_timestamp", bytes.Replace(v2Raw, []byte(`"timestamp":"`+now+`"`), []byte(`"timestamp":"2026-09-05T12:00:00+00:00"`), 1)},
			{"invalid_mode", bytes.Replace(v2Raw, []byte(`"grant_file"`), []byte(`"unknown"`), 1)},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				if _, err := DecodeMutationApprovalV2(tc.raw); err == nil {
					t.Fatalf("DecodeMutationApprovalV2(%s) succeeded, want error", tc.name)
				}
				if _, err := DecodeMutationApprovalAny(tc.raw); err == nil {
					t.Fatalf("DecodeMutationApprovalAny(%s) succeeded, want error", tc.name)
				}
			})
		}
	})

	t.Run("wrong_key_and_tampered_body_rejected", func(t *testing.T) {
		if err := VerifyMutationApprovalV2(ctx, other.Verifier(), v2Valid); err == nil {
			t.Fatal("VerifyMutationApprovalV2 accepted wrong verifier")
		}
		tampered := v2Valid
		tampered.Body.Path = "b.go"
		if err := VerifyMutationApprovalV2(ctx, signer.Verifier(), tampered); err == nil {
			t.Fatal("VerifyMutationApprovalV2 accepted tampered body")
		}
	})

	t.Run("grant_file_inverse_binding_rejected", func(t *testing.T) {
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
		if err := BindMutationApprovalV2(invReceipt, v2Valid); err == nil {
			t.Fatal("BindMutationApprovalV2 accepted grant_file for inverse receipt")
		}
		rec, err := DecodeMutationApprovalAny(v2Raw)
		if err != nil {
			t.Fatal(err)
		}
		if err := BindMutationApprovalAny(invReceipt, rec); err == nil {
			t.Fatal("BindMutationApprovalAny accepted grant_file for inverse receipt")
		}
	})

	t.Run("unsupported_record_version_rejected", func(t *testing.T) {
		fwdReceipt, err := SignMutationReceipt(ctx, signer, MutationReceiptBody{
			Kind:          "intent",
			MutationID:    mutID,
			WorkspaceHash: wsHash,
			Path:          "a.go",
			BeforeHash:    absentHash,
			AfterHash:     afterHash,
			Timestamp:     now,
			AgentID:       signer.KeyID(),
		})
		if err != nil {
			t.Fatal(err)
		}
		for _, ver := range []int{0, 3} {
			bad := MutationApprovalRecord{Version: ver, Body: v2Body.common(), Signature: v2Valid.Signature}
			if _, err := signing.MarshalCanonical(bad); err == nil {
				t.Fatalf("MarshalCanonical accepted version=%d", ver)
			}
			if err := VerifyMutationApprovalAny(ctx, signer.Verifier(), bad); err == nil {
				t.Fatalf("VerifyMutationApprovalAny accepted version=%d", ver)
			}
			if err := BindMutationApprovalAny(fwdReceipt, bad); err == nil {
				t.Fatalf("BindMutationApprovalAny accepted version=%d", ver)
			}
		}
	})
}
