package golem_test

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/kstruzzieri/go-llm/agent"
	"github.com/kstruzzieri/go-llm/conversation"
	"github.com/kstruzzieri/go-llm/golem"
	"github.com/kstruzzieri/go-llm/provider"
)

func TestTurnHistoryProjectionPreservesStoredHistoryAndPriorExposure(t *testing.T) {
	t.Parallel()

	store := &mapSessionStore{conversations: map[string]conversation.Conversation{
		"t": {
			ID:       "t",
			Revision: 1,
			Exposure: agent.Exposure{Recorded: true, Foreign: true, First: "consult"},
			DurableSummary: &conversation.DurableSummary{
				Content:      "ORIGINAL-STORED-SUMMARY",
				MessageCount: 2,
			},
			Messages: []conversation.Message{
				{Role: "user", Content: "old-turn-1"},
				{Role: "assistant", Content: "old-reply-1"},
				{Role: "user", Content: "old-turn-2"},
				{Role: "assistant", Content: "old-reply-2"},
				{Role: "user", Content: "recent-turn-3"},
				{Role: "assistant", Content: "recent-reply-3"},
			},
		},
	}}

	caller := &exposureCaller{answer: "escalated-answer"}
	rt := newExposureRuntime(t, caller, golem.Options{SessionStore: store, StrictApproval: true})

	res, err := rt.Run(t.Context(), golem.Turn{
		ThreadID:              "t",
		RunID:                 "esc-proj-1",
		Message:               "fix bug",
		ForeignExposure:       "escalate",
		RetainForeignExposure: true,
		HistoryProjection: &golem.HistoryProjection{
			Summary: "PROJECTED-SUMMARY",
			History: []provider.ChatMessage{
				{Role: "user", Content: "recent-turn-3"},
				{Role: "assistant", Content: "recent-reply-3"},
			},
		},
	}, func(golem.Event) error { return nil })
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if res.Answer != "escalated-answer" {
		t.Fatalf("Answer = %q, want escalated-answer", res.Answer)
	}
	if len(caller.seen) != 1 {
		t.Fatalf("seen requests = %d, want 1", len(caller.seen))
	}
	var wire strings.Builder
	for _, m := range caller.seen[0].Messages {
		wire.WriteString(m.Role + ":" + m.Content + "\n")
	}
	gotWire := wire.String()
	if !strings.Contains(gotWire, "PROJECTED-SUMMARY") || !strings.Contains(gotWire, "recent-turn-3") {
		t.Fatalf("wire request missing projected context:\n%s", gotWire)
	}
	if strings.Contains(gotWire, "old-turn-1") || strings.Contains(gotWire, "ORIGINAL-STORED-SUMMARY") {
		t.Fatalf("wire request leaked unprojected history:\n%s", gotWire)
	}

	// Stored conversation must retain ALL 6 original messages + the new turn,
	// keep original durable summary, and preserve original prior exposure First.
	stored := store.conversations["t"]
	if len(stored.Messages) < 8 {
		t.Fatalf("stored messages = %d, want >= 8 (6 prior + new turn)", len(stored.Messages))
	}
	if stored.Messages[0].Content != "old-turn-1" {
		t.Fatalf("stored.Messages[0] = %q, want old-turn-1", stored.Messages[0].Content)
	}
	if stored.DurableSummary == nil || stored.DurableSummary.Content != "ORIGINAL-STORED-SUMMARY" {
		t.Fatalf("stored DurableSummary = %+v, want ORIGINAL-STORED-SUMMARY", stored.DurableSummary)
	}
	wantExp := agent.Exposure{Recorded: true, Foreign: true, First: "consult"}
	if stored.Exposure != wantExp || res.Exposure != wantExp {
		t.Fatalf("exposure stored=%+v result=%+v, want %+v", stored.Exposure, res.Exposure, wantExp)
	}
}

func TestTurnHistoryProjectionAndRetainValidation(t *testing.T) {
	t.Parallel()
	rt := newExposureRuntime(t, &exposureCaller{answer: "ok"}, golem.Options{SessionStore: &mapSessionStore{}, MaxMessageBytes: 64})
	sink := func(golem.Event) error { return nil }

	cases := []struct {
		name string
		turn golem.Turn
	}{
		{
			name: "retain without foreign label",
			turn: golem.Turn{ThreadID: "t", RunID: "r1", Message: "hi", RetainForeignExposure: true},
		},
		{
			name: "projection invalid role",
			turn: golem.Turn{ThreadID: "t", RunID: "r2", Message: "hi", HistoryProjection: &golem.HistoryProjection{
				History: []provider.ChatMessage{{Role: "system", Content: "bad"}},
			}},
		},
		{
			name: "projection empty content",
			turn: golem.Turn{ThreadID: "t", RunID: "r3", Message: "hi", HistoryProjection: &golem.HistoryProjection{
				History: []provider.ChatMessage{{Role: "user", Content: ""}},
			}},
		},
		{
			name: "projection oversized summary",
			turn: golem.Turn{ThreadID: "t", RunID: "r4", Message: "hi", HistoryProjection: &golem.HistoryProjection{
				Summary: strings.Repeat("a", 65),
			}},
		},
		{
			name: "projection oversized history",
			turn: golem.Turn{ThreadID: "t", RunID: "r5", Message: "hi", HistoryProjection: &golem.HistoryProjection{
				History: []provider.ChatMessage{{Role: "user", Content: strings.Repeat("b", 65)}},
			}},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := rt.Run(t.Context(), tc.turn, sink); !errors.Is(err, golem.ErrInvalidRequest) {
				t.Fatalf("Run(%s) err = %v, want ErrInvalidRequest", tc.name, err)
			}
		})
	}
}

func TestTurnRetainForeignExposureAcrossFailureCancellationAndEmptyAnswer(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name         string
		prior        agent.Exposure
		hasMessages  bool
		caller       func(cancel context.CancelFunc) *exposureCaller
		wantErr      bool
		wantExposure agent.Exposure
	}{
		{
			name:        "model error on clean thread",
			prior:       agent.Exposure{Recorded: true},
			hasMessages: true,
			caller: func(context.CancelFunc) *exposureCaller {
				return &exposureCaller{fail: errors.New("provider 500")}
			},
			wantErr:      true,
			wantExposure: agent.Exposure{Recorded: true, Foreign: true, First: "escalate"},
		},
		{
			name:        "context cancel mid-call on clean thread",
			prior:       agent.Exposure{Recorded: true},
			hasMessages: true,
			caller: func(cancel context.CancelFunc) *exposureCaller {
				return &exposureCaller{
					before: func() { cancel() },
					fail:   context.Canceled,
				}
			},
			wantErr:      true,
			wantExposure: agent.Exposure{Recorded: true, Foreign: true, First: "escalate"},
		},
		{
			name:        "empty answer on clean thread",
			prior:       agent.Exposure{Recorded: true},
			hasMessages: true,
			caller: func(context.CancelFunc) *exposureCaller {
				return &exposureCaller{answer: ""}
			},
			wantErr:      false,
			wantExposure: agent.Exposure{Recorded: true, Foreign: true, First: "escalate"},
		},
		{
			name:        "model error preserves legacy unrecorded history",
			prior:       agent.Exposure{},
			hasMessages: true,
			caller: func(context.CancelFunc) *exposureCaller {
				return &exposureCaller{fail: errors.New("boom")}
			},
			wantErr:      true,
			wantExposure: agent.Exposure{Recorded: true, Unknown: true, Foreign: true, First: "history"},
		},
		{
			name:        "model error preserves prior foreign first",
			prior:       agent.Exposure{Recorded: true, Foreign: true, First: "consult"},
			hasMessages: true,
			caller: func(context.CancelFunc) *exposureCaller {
				return &exposureCaller{fail: errors.New("boom")}
			},
			wantErr:      true,
			wantExposure: agent.Exposure{Recorded: true, Foreign: true, First: "consult"},
		},
		{
			name:        "model error on brand new empty thread persists exposure",
			prior:       agent.Exposure{},
			hasMessages: false,
			caller: func(context.CancelFunc) *exposureCaller {
				return &exposureCaller{fail: errors.New("boom")}
			},
			wantErr:      true,
			wantExposure: agent.Exposure{Recorded: true, Foreign: true, First: "escalate"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			store := &mapSessionStore{conversations: map[string]conversation.Conversation{}}
			beforeMsgs := 0
			if tc.hasMessages {
				store.conversations["t"] = conversation.Conversation{
					ID:       "t",
					Revision: 1,
					Exposure: tc.prior,
					Messages: []conversation.Message{
						{Role: "user", Content: "q"},
						{Role: "assistant", Content: "a"},
					},
				}
				beforeMsgs = 2
			}
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()

			rt := newExposureRuntime(t, tc.caller(cancel), golem.Options{SessionStore: store, StrictApproval: true})
			_, err := rt.Run(ctx, golem.Turn{
				ThreadID:              "t",
				RunID:                 "esc-retain",
				Message:               "help",
				ForeignExposure:       "escalate",
				RetainForeignExposure: true,
			}, func(golem.Event) error { return nil })
			if tc.wantErr && err == nil {
				t.Fatal("Run error = nil, want error")
			}
			if !tc.wantErr && err != nil {
				t.Fatalf("Run error = %v, want nil", err)
			}
			gotExp := mustExposure(t, rt, "t")
			if gotExp != tc.wantExposure {
				t.Fatalf("ThreadExposure = %+v, want %+v", gotExp, tc.wantExposure)
			}
			if gotMsgs := len(store.conversations["t"].Messages); gotMsgs != beforeMsgs {
				t.Fatalf("stored messages = %d, want %d (failed turn must not append messages)", gotMsgs, beforeMsgs)
			}
		})
	}
}

func TestTurnRetainForeignExposureWhenSaveThreadFails(t *testing.T) {
	t.Parallel()

	t.Run("ErrConflict on non-empty answer retains exposure on winning revision", func(t *testing.T) {
		t.Parallel()
		store := &mapSessionStore{conversations: map[string]conversation.Conversation{
			"t": {
				ID:       "t",
				Revision: 1,
				Exposure: agent.Exposure{Recorded: true},
				Messages: []conversation.Message{{Role: "user", Content: "q"}, {Role: "assistant", Content: "a"}},
			},
		}}
		caller := &exposureCaller{
			answer: "completed-answer",
			before: func() {
				// Racing writer advances revision cleanly while escalation turn is in flight.
				won := cloneConversation(store.conversations["t"])
				won.Messages = append(won.Messages, conversation.Message{Role: "user", Content: "racer"})
				if _, err := store.Save(context.Background(), won); err != nil {
					t.Errorf("racing save: %v", err)
				}
			},
		}
		rt := newExposureRuntime(t, caller, golem.Options{SessionStore: store, StrictApproval: true})
		_, err := rt.Run(t.Context(), golem.Turn{
			ThreadID:              "t",
			RunID:                 "esc-save-conflict",
			Message:               "help",
			ForeignExposure:       "escalate",
			RetainForeignExposure: true,
		}, func(golem.Event) error { return nil })
		if !errors.Is(err, conversation.ErrConflict) {
			t.Fatalf("Run error = %v, want ErrConflict", err)
		}
		wantExp := agent.Exposure{Recorded: true, Foreign: true, First: "escalate"}
		if got := mustExposure(t, rt, "t"); got != wantExp {
			t.Fatalf("ThreadExposure after saveThread conflict = %+v, want %+v", got, wantExp)
		}
	})

	t.Run("cancellation racing commitTerminal on non-empty answer retains exposure", func(t *testing.T) {
		t.Parallel()
		store := &mapSessionStore{conversations: map[string]conversation.Conversation{
			"t": {
				ID:       "t",
				Revision: 1,
				Exposure: agent.Exposure{Recorded: true},
				Messages: []conversation.Message{{Role: "user", Content: "q"}, {Role: "assistant", Content: "a"}},
			},
		}}
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		// Cancel ctx during Chat while still returning a non-empty answer so
		// RunWithVerifier succeeds but saveThread's commitTerminal returns ctx.Err().
		caller := &exposureCaller{
			answer: "raced-answer",
			before: func() { cancel() },
		}
		rt := newExposureRuntime(t, caller, golem.Options{SessionStore: store, StrictApproval: true})
		_, err := rt.Run(ctx, golem.Turn{
			ThreadID:              "t",
			RunID:                 "esc-save-cancel-race",
			Message:               "help",
			ForeignExposure:       "escalate",
			RetainForeignExposure: true,
		}, func(golem.Event) error { return nil })
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("Run error = %v, want context.Canceled", err)
		}
		wantExp := agent.Exposure{Recorded: true, Foreign: true, First: "escalate"}
		if got := mustExposure(t, rt, "t"); got != wantExp {
			t.Fatalf("ThreadExposure after commitTerminal cancel race = %+v, want %+v", got, wantExp)
		}
	})
}

// A projected turn reserves the budget of whatever profile runs it, so its save
// must not compress the stored thread against that budget. The next ordinary
// turn compresses under its own.
func TestTurnHistoryProjectionDoesNotCompressStoredThread(t *testing.T) {
	t.Parallel()

	store := &mapSessionStore{conversations: map[string]conversation.Conversation{}}
	conv := conversation.Conversation{ID: "t", Revision: 1, Exposure: agent.Exposure{Recorded: true}}
	for range 6 {
		conv.Messages = append(conv.Messages,
			conversation.Message{Role: "user", Content: strings.Repeat("u", 2000)},
			conversation.Message{Role: "assistant", Content: strings.Repeat("a", 2000)},
		)
	}
	store.conversations["t"] = conv

	summaries := 0
	rt := newExposureRuntime(t, &exposureCaller{answer: "done"}, golem.Options{
		SessionStore: store,
		Budget:       agent.Budget{InputCeiling: 4096},
		Summarizer: func(context.Context, string, []conversation.Message) (string, error) {
			summaries++
			return "SUMMARY", nil
		},
	})
	run := func(turn golem.Turn) {
		t.Helper()
		turn.ThreadID, turn.Message = "t", "q"
		if _, err := rt.Run(t.Context(), turn, func(golem.Event) error { return nil }); err != nil {
			t.Fatalf("Run %s: %v", turn.RunID, err)
		}
	}

	run(golem.Turn{RunID: "projected", HistoryProjection: &golem.HistoryProjection{}})
	if stored := store.conversations["t"]; summaries != 0 || len(stored.Messages) != 14 || stored.DurableSummary != nil {
		t.Fatalf("after projected turn: summarizer calls %d, messages %d, summary %+v; want 0, 14, nil",
			summaries, len(stored.Messages), stored.DurableSummary)
	}
	run(golem.Turn{RunID: "ordinary"})
	if stored := store.conversations["t"]; summaries == 0 || stored.DurableSummary == nil {
		t.Fatalf("ordinary turn did not compress: calls %d, summary %+v", summaries, stored.DurableSummary)
	}
}
