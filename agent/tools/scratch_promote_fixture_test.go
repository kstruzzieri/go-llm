//go:build go_llm_scratch_test && (darwin || linux)

package tools_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path"
	"path/filepath"
	"testing"

	"github.com/kstruzzieri/go-llm/agent"
	"github.com/kstruzzieri/go-llm/agent/tools"
	"github.com/kstruzzieri/go-llm/provider"
)

// Use only the API available to a separate test executable.
type promotionJournal struct {
	prepared, committed []tools.MutationRecord
}

func (*promotionJournal) Record(tools.MutationRecord) { panic("expected write-ahead intent") }
func (j *promotionJournal) Prepare(rec tools.MutationRecord) (tools.PreparedMutation, error) {
	j.prepared = append(j.prepared, rec)
	return j, nil
}
func (j *promotionJournal) Commit() error {
	j.committed = append(j.committed, j.prepared[len(j.prepared)-1])
	return nil
}
func (*promotionJournal) Abort() error { return nil }

type promotionModel struct{ args json.RawMessage }

func (m *promotionModel) Chat(_ context.Context, req provider.ChatRequest, _ func(provider.ChatResponse) error) (agent.ModelResult, error) {
	if len(req.Tools) != 1 || req.Tools[0].Function.Name != "promote_artifact" {
		return agent.ModelResult{}, errors.New("expected only promote_artifact")
	}
	if m.args == nil {
		return agent.ModelResult{Response: provider.ChatResponse{Content: "done", Done: true}}, nil
	}
	call := provider.ToolCall{ID: "one", Type: "function", Function: provider.ToolCallFunction{
		Name: "promote_artifact", Arguments: m.args,
	}}
	m.args = nil
	return agent.ModelResult{Response: provider.ChatResponse{ToolCalls: []provider.ToolCall{call}, Done: true}}, nil
}

type promotionReview func(context.Context, json.RawMessage) bool

func (promotionReview) Approve(context.Context, provider.ToolCall, string) (bool, error) {
	return false, errors.New("expected keyed approval")
}

func (review promotionReview) ApproveKeyed(ctx context.Context, call provider.ToolCall, _, key string) (agent.ApprovalDecision, error) {
	switch key {
	case tools.WriteClassApprovalKey: // Host already has a grant for workspace edits.
		return agent.ApprovalDecision{Approved: true, ViaGrant: true}, nil
	case "":
		return agent.ApprovalDecision{Approved: review(ctx, call.Function.Arguments)}, nil
	default:
		return agent.ApprovalDecision{}, errors.New("unexpected grant key")
	}
}

func promotionArgs(id, name string) json.RawMessage {
	raw, _ := json.Marshal(map[string]string{"id": id, "path": name})
	return raw
}

func TestScratchPromotionFixture(t *testing.T) {
	root := t.TempDir()
	if err := os.Mkdir(filepath.Join(root, "dir"), 0o700); err != nil {
		t.Fatal(err)
	}
	allow := tools.ScratchFixtureFile{Path: "dir/a.txt", Data: []byte("alpha-marker\r\nlast"), Mode: 0o640}
	deny := tools.ScratchFixtureFile{Path: "b.txt", Data: []byte("beta-marker\n"), Mode: 0o600}
	journal := &promotionJournal{}
	f, err := tools.NewScratchPromotionFixture(t.Context(), root, journal, allow, deny)
	if err != nil {
		t.Fatal(err)
	}
	if effect := f.Tool.Effect(); effect.Class != agent.Write || effect.Approval != agent.ApprovalAlways {
		t.Fatalf("promotion effect = %+v", effect)
	}
	run := func(file tools.ScratchFixtureFile, approve bool, duringReview func(context.Context)) {
		t.Helper()
		args := promotionArgs(f.ID, file.Path)
		var scope context.Context
		review := promotionReview(func(ctx context.Context, raw json.RawMessage) bool {
			if scope != nil || agent.ToolCallScope(ctx) == "" || !bytes.Equal(raw, args) {
				t.Fatal("expected one scoped decision for the requested file")
			}
			scope = ctx
			got, ok := f.Pending(ctx, raw)
			if !ok || got.ID != f.ID || got.Path != file.Path || !got.CreateOnly || got.Parent != path.Dir(file.Path) ||
				got.Size != int64(len(file.Data)) || got.Mode != file.Mode || got.Hash != tools.ContentHash(file.Data) ||
				!bytes.Equal(got.Data, file.Data) {
				t.Fatalf("review does not match %s", file.Path)
			}
			got.Data[0] ^= 1
			duringReview(ctx)
			if again, ok := f.Pending(ctx, raw); !ok || !bytes.Equal(again.Data, file.Data) {
				t.Fatal("review consumed or changed the pending selection")
			}
			return approve
		})
		res, err := agent.New(&promotionModel{args}, agent.ContextManager{}).Run(t.Context(), agent.Request{
			Goal: "review one create", Tools: []agent.Tool{f.Tool}, Approver: review,
		}, nil)
		if err != nil || scope == nil || res.StopReason != agent.Completed || len(res.ToolCalls) != 1 {
			t.Fatalf("expected one review for %s: %v, %v", file.Path, res.StopReason, err)
		}
		if call := res.ToolCalls[0]; call.AutoApproved || call.Invoked != approve || call.Denied == approve || call.IsError == approve {
			t.Fatalf("unexpected decision: %+v", call)
		}
		if _, ok := f.Pending(scope, args); ok {
			t.Fatal("dispatch left a review behind")
		}
		if replay, err := f.Tool.Invoke(scope, args); err != nil || !replay.IsError {
			t.Fatal("consumed or denied decision was reusable")
		}
		trace, err := json.Marshal(res)
		if err != nil || bytes.Contains(trace, []byte("alpha-marker")) || bytes.Contains(trace, []byte("beta-marker")) {
			t.Fatal("run history must serialize without artifact contents")
		}
	}

	// Hold A's review open while B plans and is denied on the same tool.
	run(allow, true, func(a context.Context) {
		run(deny, false, func(b context.Context) {
			raw := promotionArgs(f.ID, deny.Path)
			if _, ok := f.Pending(a, raw); ok {
				t.Fatal("another scope read B's plan")
			}
			if result, err := f.Tool.Invoke(a, raw); err != nil || !result.IsError {
				t.Fatal("A's decision could install B")
			}
			changed := append(raw, ' ')
			if _, ok := f.Pending(b, changed); ok {
				t.Fatal("changed arguments read a pending plan")
			}
			if result, err := f.Tool.Invoke(b, changed); err != nil || !result.IsError {
				t.Fatal("changed arguments consumed a pending plan")
			}
		})
	})
	data, err := os.ReadFile(filepath.Join(root, allow.Path))
	if err != nil || !bytes.Equal(data, allow.Data) {
		t.Fatalf("installed bytes differ from review: %v", err)
	}
	if info, err := os.Lstat(filepath.Join(root, allow.Path)); err != nil || info.Mode() != allow.Mode {
		t.Fatalf("installed mode differs from review: %v", err)
	}
	if _, err := os.Lstat(filepath.Join(root, deny.Path)); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("denied destination must be absent")
	}
	if len(journal.prepared) != 1 || len(journal.committed) != 1 {
		t.Fatal("expected exactly one prepared and committed create")
	}
	if rec := journal.committed[0]; rec.Path != allow.Path || rec.Existed || !rec.TrackedMode ||
		rec.AfterMode != allow.Mode || rec.AfterHash != tools.ContentHash(allow.Data) {
		t.Fatal("journal differs from review")
	}
}
