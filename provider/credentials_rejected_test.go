package provider

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
)

func TestCredentialsRejectedError_ContractAndPrivacy(t *testing.T) {
	raw := &HTTPStatusError{
		StatusCode: 401,
		Status:     "401 Unauthorized: Bearer sk-secret-value-9999 WWW-Authenticate: realm=corp",
	}
	err := wrapCredentialsRejected("hosted-gw", fmt.Errorf("openaicompat: %w", raw))

	if !errors.Is(err, ErrCredentialsRejected) {
		t.Fatalf("errors.Is(err, ErrCredentialsRejected) = false, want true")
	}
	var credErr *CredentialsRejectedError
	if !errors.As(err, &credErr) {
		t.Fatalf("errors.As(CredentialsRejectedError) = false, want true")
	}
	if credErr.Provider != "hosted-gw" || credErr.StatusCode != 401 {
		t.Fatalf("credErr = %+v, want Provider=hosted-gw StatusCode=401", credErr)
	}
	var hs *HTTPStatusError
	if !errors.As(err, &hs) || hs.StatusCode != 401 {
		t.Fatalf("errors.As(HTTPStatusError) = (%v, %+v), want 401", hs != nil, hs)
	}
	if IsInfrastructureError(err) {
		t.Fatalf("IsInfrastructureError(CredentialsRejectedError) = true, want false")
	}
	if got := err.Error(); got != `provider "hosted-gw" rejected credentials (HTTP 401)` {
		t.Fatalf("Error() = %q, want bounded configured-provider text", got)
	}
	for _, forbidden := range []string{"Unauthorized", "sk-secret", "WWW-Authenticate", "realm=corp", "Bearer"} {
		if strings.Contains(err.Error(), forbidden) {
			t.Errorf("Error() %q leaked %q", err.Error(), forbidden)
		}
	}

	var nilErr *CredentialsRejectedError
	if nilErr.HTTPStatusCode() != 0 || nilErr.Unwrap() != nil || nilErr.Error() == "" {
		t.Fatalf("nil receiver methods misbehaved: code=%d unwrap=%v err=%q", nilErr.HTTPStatusCode(), nilErr.Unwrap(), nilErr.Error())
	}
}

func TestRoutePlan_CredentialsRejectedAcrossOperationsAndFallbacks(t *testing.T) {
	for _, status := range []int{401, 403} {
		t.Run(fmt.Sprintf("direct_%d", status), func(t *testing.T) {
			statusErr := &HTTPStatusError{StatusCode: status, Status: fmt.Sprintf("%d SecretStatusBody", status)}
			tests := []struct {
				name          string
				arm           func(*rpMockProvider) func(*RoutePlan) error
				fallbackCalls func(*rpMockProvider) int
			}{
				{
					name: "chat",
					arm: func(p *rpMockProvider) func(*RoutePlan) error {
						p.chatErr = statusErr
						return func(rp *RoutePlan) error { _, err := rp.ExecuteChat(context.Background()); return err }
					},
					fallbackCalls: (*rpMockProvider).getChatCalls,
				},
				{
					name: "chat_stream",
					arm: func(p *rpMockProvider) func(*RoutePlan) error {
						p.chatStreamErr = statusErr
						return func(rp *RoutePlan) error {
							return rp.ExecuteChatStream(context.Background(), func(ChatResponse) error { return nil })
						}
					},
					fallbackCalls: (*rpMockProvider).getChatCalls,
				},
				{
					name: "generate",
					arm: func(p *rpMockProvider) func(*RoutePlan) error {
						p.genErr = statusErr
						return func(rp *RoutePlan) error { _, err := rp.ExecuteGenerate(context.Background()); return err }
					},
					fallbackCalls: (*rpMockProvider).getGenCalls,
				},
				{
					name: "generate_stream",
					arm: func(p *rpMockProvider) func(*RoutePlan) error {
						p.genStreamErr = statusErr
						return func(rp *RoutePlan) error {
							return rp.ExecuteGenerateStream(context.Background(), func(GenerateResponse) error { return nil })
						}
					},
					fallbackCalls: (*rpMockProvider).getGenCalls,
				},
				{
					name: "embed",
					arm: func(p *rpMockProvider) func(*RoutePlan) error {
						p.embedErr = statusErr
						return func(rp *RoutePlan) error { _, err := rp.ExecuteEmbed(context.Background()); return err }
					},
					fallbackCalls: (*rpMockProvider).getEmbedCalls,
				},
			}

			for _, tc := range tests {
				t.Run(tc.name, func(t *testing.T) {
					primary := &rpMockProvider{name: "alpha", caps: CapChat | CapStream | CapGenerate | CapEmbed}
					fallback := &rpMockProvider{
						name:             "beta",
						caps:             CapChat | CapStream | CapGenerate | CapEmbed,
						chatResp:         &ChatResponse{Content: "ok", Done: true},
						chatStreamChunks: []ChatResponse{{Content: "ok", Done: true}},
						genResp:          &GenerateResponse{Response: "ok", Done: true},
						genStreamChunks:  []GenerateResponse{{Response: "ok", Done: true}},
						embedResp:        &EmbedResponse{Embeddings: [][]float64{{1}}},
					}
					rec := &rpMockRecorder{}
					plan := newTestPlan(primary, rec)
					plan.Request.Prompt = "p"
					plan.Request.Input = []string{"i"}
					plan.Fallbacks = []RoutePlan{{
						Profile:  &ModelProfile{Key: ModelKey{Provider: "beta", Model: "m2"}},
						Provider: fallback,
						Model:    "m2",
					}}

					err := tc.arm(primary)(plan)
					if !errors.Is(err, ErrCredentialsRejected) {
						t.Fatalf("errors.Is(ErrCredentialsRejected) = false, err=%v", err)
					}
					var ce *CredentialsRejectedError
					if !errors.As(err, &ce) || ce.Provider != "alpha" || ce.StatusCode != status {
						t.Fatalf("CredentialsRejectedError = %+v, want Provider=alpha StatusCode=%d", ce, status)
					}
					var hs *HTTPStatusError
					if !errors.As(err, &hs) || hs.StatusCode != status {
						t.Fatalf("underlying HTTPStatusError not preserved: %v", err)
					}
					if strings.Contains(err.Error(), "SecretStatusBody") {
						t.Fatalf("Error() leaked status body: %q", err.Error())
					}
					if n := tc.fallbackCalls(fallback); n != 0 {
						t.Errorf("fallback calls = %d, want 0 (401/403 must not fall back)", n)
					}
					if got := rec.getFailures(); len(got) != 0 {
						t.Errorf("breaker failures = %v, want none", got)
					}
				})
			}
		})
	}

	t.Run("fallback_503_then_401_names_rejecting_fallback", func(t *testing.T) {
		primary := &rpMockProvider{
			name:    "primary-p",
			caps:    CapChat | CapStream,
			chatErr: &HTTPStatusError{StatusCode: 503, Status: "503 Service Unavailable"},
		}
		fallback := &rpMockProvider{
			name:    "fallback-p",
			caps:    CapChat | CapStream,
			chatErr: &HTTPStatusError{StatusCode: 401, Status: "401 Unauthorized: bad key"},
		}
		plan := newTestPlan(primary, &rpMockRecorder{})
		plan.Fallbacks = []RoutePlan{{
			Profile:  &ModelProfile{Key: ModelKey{Provider: "fallback-p", Model: "m2"}},
			Provider: fallback,
			Model:    "m2",
		}}
		_, err := plan.ExecuteChat(context.Background())
		var ce *CredentialsRejectedError
		if !errors.As(err, &ce) || ce.Provider != "fallback-p" || ce.StatusCode != 401 {
			t.Fatalf("err = %v (%+v), want CredentialsRejectedError for fallback-p 401", err, ce)
		}
	})

	t.Run("fallback_503_then_500_stays_infra_not_cred", func(t *testing.T) {
		primary := &rpMockProvider{
			name:    "primary-p",
			caps:    CapChat,
			chatErr: &HTTPStatusError{StatusCode: 503},
		}
		fallback := &rpMockProvider{
			name:    "fallback-p",
			caps:    CapChat,
			chatErr: &HTTPStatusError{StatusCode: 500},
		}
		plan := newTestPlan(primary, &rpMockRecorder{})
		plan.Fallbacks = []RoutePlan{{
			Profile:  &ModelProfile{Key: ModelKey{Provider: "fallback-p", Model: "m2"}},
			Provider: fallback,
			Model:    "m2",
		}}
		_, err := plan.ExecuteChat(context.Background())
		if errors.Is(err, ErrCredentialsRejected) {
			t.Fatalf("500 fallback must not be ErrCredentialsRejected: %v", err)
		}
		if !IsInfrastructureError(err) {
			t.Fatalf("500 fallback should stay infrastructure error: %v", err)
		}
	})

	t.Run("stream_callback_401_is_not_wrapped_as_provider_auth", func(t *testing.T) {
		cbErr := &HTTPStatusError{StatusCode: 401, Status: "401 from callback"}
		primary := &rpMockProvider{
			name:             "alpha",
			caps:             CapChat | CapStream,
			chatStreamChunks: []ChatResponse{{Content: "chunk"}},
		}
		plan := newTestPlan(primary, &rpMockRecorder{})
		err := plan.ExecuteChatStream(context.Background(), func(ChatResponse) error {
			return cbErr
		})
		if errors.Is(err, ErrCredentialsRejected) {
			t.Fatalf("callback 401 must not be wrapped as provider CredentialsRejectedError: %v", err)
		}
		if !errors.Is(err, cbErr) {
			t.Fatalf("err = %v, want callback error", err)
		}
	})
}
