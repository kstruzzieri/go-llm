package golem_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/kstruzzieri/go-llm/agent"
	"github.com/kstruzzieri/go-llm/golem"
	"github.com/kstruzzieri/go-llm/provider"
	"github.com/kstruzzieri/go-llm/provider/openaicompat"
)

func TestRunProviderAuth_OpenAICompat401And403(t *testing.T) {
	const (
		providerName = "hosted-cloud"
		secretBody   = "invalid_api_key: SECRET-BODY-LEAK-709"
		authHeader   = "Bearer sk-synthetic-leak-709"
	)

	for _, status := range []int{http.StatusUnauthorized, http.StatusForbidden} {
		t.Run(fmt.Sprint(status), func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/v1/models":
					w.Header().Set("Content-Type", "application/json")
					_, _ = w.Write([]byte(`{"data":[{"id":"qwen3:8b"}]}`))
				case "/v1/chat/completions":
					w.Header().Set("WWW-Authenticate", `Bearer realm="secret-realm-709"`)
					w.WriteHeader(status)
					_, _ = fmt.Fprintf(w, "%s echoed=%s", secretBody, r.Header.Get("Authorization"))
				default:
					http.NotFound(w, r)
				}
			}))
			t.Cleanup(srv.Close)

			client := openaicompat.NewClient(srv.URL, openaicompat.WithAPIKey("sk-synthetic-leak-709"))
			prov := openaicompat.NewProvider(client, openaicompat.WithProviderName(providerName))
			provReg := provider.NewRegistry()
			if err := provReg.Register(prov); err != nil {
				t.Fatalf("Register: %v", err)
			}
			if err := provReg.RefreshModels(context.Background(), providerName); err != nil {
				t.Fatalf("RefreshModels: %v", err)
			}
			modelReg, err := provider.NewModelRegistry(provReg, nil)
			if err != nil {
				t.Fatalf("NewModelRegistry: %v", err)
			}
			router := provider.NewRouter(modelReg, provReg)
			t.Cleanup(func() { _ = router.Close() })

			caller := agent.NewRouterModelCallerWithChain(router, []string{providerName + "/qwen3:8b"})

			var presentedCode string
			var presentedProvider string
			var presentedStatus int
			typ, payload, runErr := runFailure(t, golem.Options{
				Orchestrator: agent.New(caller, agent.ContextManager{}),
				FailureMessage: func(code string, err error) string {
					presentedCode = code
					var ae *provider.CredentialsRejectedError
					if errors.As(err, &ae) {
						presentedProvider = ae.Provider
						presentedStatus = ae.StatusCode
					}
					return fmt.Sprintf("check API key for %s", presentedProvider)
				},
			}, golem.Turn{RunID: fmt.Sprintf("run-709-%d", status)})

			if typ != "run.failed" {
				t.Fatalf("terminal event = %q, want run.failed", typ)
			}
			if !errors.Is(runErr, provider.ErrCredentialsRejected) {
				t.Fatalf("Run error = %v, want ErrCredentialsRejected", runErr)
			}
			var authErr *provider.CredentialsRejectedError
			if !errors.As(runErr, &authErr) || authErr.Provider != providerName || authErr.StatusCode != status {
				t.Fatalf("CredentialsRejectedError = %+v, want Provider=%q StatusCode=%d", authErr, providerName, status)
			}
			var statuser interface{ HTTPStatusCode() int }
			if !errors.As(runErr, &statuser) || statuser.HTTPStatusCode() != status {
				t.Fatalf("HTTPStatusCode() not preserved on Run error: %v", runErr)
			}
			if presentedCode != "provider_auth" || presentedProvider != providerName || presentedStatus != status {
				t.Fatalf("presenter saw (%q, %q, %d), want (provider_auth, %q, %d)",
					presentedCode, presentedProvider, presentedStatus, providerName, status)
			}

			// Verify payload carries code, message, and provider (from config).
			keys := make([]string, 0, len(payload))
			for k := range payload {
				keys = append(keys, k)
			}
			slices.Sort(keys)
			if !slices.Equal(keys, []string{"code", "message", "provider"}) {
				t.Fatalf("payload keys = %v, want [code message provider]", keys)
			}
			if got := codeOf(t, payload); got != "provider_auth" {
				t.Fatalf("code = %q, want provider_auth", got)
			}
			var gotProvider, gotMessage string
			if err := json.Unmarshal(payload["provider"], &gotProvider); err != nil || gotProvider != providerName {
				t.Fatalf("provider = %q (%v), want %q", gotProvider, err, providerName)
			}
			if err := json.Unmarshal(payload["message"], &gotMessage); err != nil {
				t.Fatal(err)
			}

			// Privacy pin: neither Run error nor default payload leaks response text,
			// status text, headers, or key material.
			_, defaultPayload, _ := runFailure(t, golem.Options{
				Orchestrator: agent.New(caller, agent.ContextManager{}),
			}, golem.Turn{RunID: fmt.Sprintf("run-709-default-%d", status)})
			var defaultMsg string
			_ = json.Unmarshal(defaultPayload["message"], &defaultMsg)

			for _, surface := range []string{runErr.Error(), defaultMsg, gotProvider, gotMessage} {
				for _, forbidden := range []string{
					secretBody,
					"SECRET-BODY-LEAK-709",
					"sk-synthetic-leak-709",
					authHeader,
					"secret-realm-709",
					"WWW-Authenticate",
					http.StatusText(status),
				} {
					if strings.Contains(surface, forbidden) {
						t.Errorf("surface %q leaked %q", surface, forbidden)
					}
				}
			}
		})
	}
}

func TestRunProviderAuth_ProviderDisplayBound(t *testing.T) {
	const limit = 8 * 1024
	for _, tc := range []struct {
		name, providerName string
	}{
		{"at_limit", strings.Repeat("&", limit)},
		{"json_escaping", strings.Repeat("&", 22000)},
		{"multibyte", strings.Repeat("界", limit)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cause := &provider.CredentialsRejectedError{Provider: tc.providerName, StatusCode: 401}
			typ, payload, runErr := runFailure(t, golem.Options{
				Orchestrator: agent.New(errorCaller{err: cause}, agent.ContextManager{}),
				// Exercise maximum escaping of both fields in the same envelope.
				FailureMessage: func(string, error) string { return strings.Repeat("&", limit) },
			}, golem.Turn{})
			if typ != "run.failed" || codeOf(t, payload) != "provider_auth" {
				t.Fatalf("last event = %q, want run.failed with provider_auth", typ)
			}
			var got string
			if err := json.Unmarshal(payload["provider"], &got); err != nil {
				t.Fatal(err)
			}
			if len(tc.providerName) == limit {
				if got != tc.providerName {
					t.Error("name at the display limit was changed")
				}
			} else if len(got) > limit || !strings.HasSuffix(got, "…[truncated]") || strings.ContainsRune(got, '\uFFFD') {
				t.Errorf("provider display did not truncate cleanly (%d bytes)", len(got))
			}
			var auth *provider.CredentialsRejectedError
			if !errors.As(runErr, &auth) || auth.Provider != tc.providerName {
				t.Error("Run lost the full provider identity")
			}
		})
	}
}

func TestRunApproverCredentialsRejectedIsNotProviderAuth(t *testing.T) {
	approverErr := &provider.CredentialsRejectedError{Provider: "other", StatusCode: 401}
	approver := &failingApprover{err: approverErr}
	typ, payload, runErr := runFailure(t, golem.Options{
		Profile:      golem.ProfileTrusted,
		Tools:        []agent.Tool{approvalTool{}},
		Orchestrator: agent.New(&exposureCaller{tool: "put_note", answer: "x"}, agent.ContextManager{}),
	}, golem.Turn{RunID: "run-709-approver", Approver: approver})
	if !errors.Is(runErr, approverErr) {
		t.Fatalf("runErr = %v, want approverErr", runErr)
	}
	if typ != "run.failed" || codeOf(t, payload) != "internal" {
		t.Fatalf("terminal = %s %v, want run.failed internal", typ, payload)
	}
	if _, hasProvider := payload["provider"]; hasProvider {
		t.Fatalf("non-provider_auth payload must not carry provider key: %v", payload)
	}
}

func TestRunProviderAuth_FallbackChain(t *testing.T) {
	newStubServer := func(t *testing.T, chatStatus int) *httptest.Server {
		t.Helper()
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/v1/models":
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"data":[{"id":"qwen3:8b"}]}`))
			case "/v1/chat/completions":
				w.WriteHeader(chatStatus)
				_, _ = w.Write([]byte("secret-fallback-body"))
			default:
				http.NotFound(w, r)
			}
		}))
		t.Cleanup(srv.Close)
		return srv
	}

	t.Run("primary_503_fallback_401_reports_fallback_provider_auth", func(t *testing.T) {
		primarySrv := newStubServer(t, http.StatusServiceUnavailable)
		fallbackSrv := newStubServer(t, http.StatusUnauthorized)

		provReg := provider.NewRegistry()
		for name, srv := range map[string]*httptest.Server{"primary-gw": primarySrv, "backup-gw": fallbackSrv} {
			p := openaicompat.NewProvider(openaicompat.NewClient(srv.URL), openaicompat.WithProviderName(name))
			if err := provReg.Register(p); err != nil {
				t.Fatalf("Register %s: %v", name, err)
			}
			if err := provReg.RefreshModels(context.Background(), name); err != nil {
				t.Fatalf("RefreshModels %s: %v", name, err)
			}
		}
		modelReg, err := provider.NewModelRegistry(provReg, nil)
		if err != nil {
			t.Fatalf("NewModelRegistry: %v", err)
		}
		router := provider.NewRouter(modelReg, provReg)
		t.Cleanup(func() { _ = router.Close() })

		caller := agent.NewRouterModelCallerWithChain(router, []string{"primary-gw/qwen3:8b", "backup-gw/qwen3:8b"})
		typ, payload, runErr := runFailure(t, golem.Options{
			Orchestrator: agent.New(caller, agent.ContextManager{}),
		}, golem.Turn{RunID: "run-709-fb-401"})

		if typ != "run.failed" || codeOf(t, payload) != "provider_auth" {
			t.Fatalf("terminal = %s %v, want run.failed provider_auth", typ, payload)
		}
		var prov string
		if err := json.Unmarshal(payload["provider"], &prov); err != nil || prov != "backup-gw" {
			t.Fatalf("provider = %q (%v), want backup-gw", prov, err)
		}
		var authErr *provider.CredentialsRejectedError
		if !errors.As(runErr, &authErr) || authErr.Provider != "backup-gw" || authErr.StatusCode != 401 {
			t.Fatalf("Run error = %v (%+v), want backup-gw 401", runErr, authErr)
		}
		if strings.Contains(runErr.Error(), "secret-fallback-body") {
			t.Fatalf("Run error leaked response body: %q", runErr.Error())
		}
	})

	t.Run("primary_503_fallback_500_stays_provider_unavailable", func(t *testing.T) {
		primarySrv := newStubServer(t, http.StatusServiceUnavailable)
		fallbackSrv := newStubServer(t, http.StatusInternalServerError)

		provReg := provider.NewRegistry()
		for name, srv := range map[string]*httptest.Server{"primary-gw": primarySrv, "backup-gw": fallbackSrv} {
			p := openaicompat.NewProvider(openaicompat.NewClient(srv.URL), openaicompat.WithProviderName(name))
			if err := provReg.Register(p); err != nil {
				t.Fatalf("Register %s: %v", name, err)
			}
			if err := provReg.RefreshModels(context.Background(), name); err != nil {
				t.Fatalf("RefreshModels %s: %v", name, err)
			}
		}
		modelReg, err := provider.NewModelRegistry(provReg, nil)
		if err != nil {
			t.Fatalf("NewModelRegistry: %v", err)
		}
		router := provider.NewRouter(modelReg, provReg)
		t.Cleanup(func() { _ = router.Close() })

		caller := agent.NewRouterModelCallerWithChain(router, []string{"primary-gw/qwen3:8b", "backup-gw/qwen3:8b"})
		typ, payload, runErr := runFailure(t, golem.Options{
			Orchestrator: agent.New(caller, agent.ContextManager{}),
		}, golem.Turn{RunID: "run-709-fb-500"})

		if typ != "run.failed" || codeOf(t, payload) != "provider_unavailable" {
			t.Fatalf("terminal = %s %v, want run.failed provider_unavailable", typ, payload)
		}
		if _, hasProvider := payload["provider"]; hasProvider {
			t.Fatalf("provider_unavailable must not carry provider key: %v", payload)
		}
		if errors.Is(runErr, provider.ErrCredentialsRejected) {
			t.Fatalf("500 fallback must not match ErrCredentialsRejected: %v", runErr)
		}
	})
}
