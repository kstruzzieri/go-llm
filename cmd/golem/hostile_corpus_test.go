package main

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"net"
	"net/url"
	"strings"
	"syscall"
	"testing"

	"github.com/kstruzzieri/go-llm/agent"
	"github.com/kstruzzieri/go-llm/agent/interceptor"
	"github.com/kstruzzieri/go-llm/config"
	"github.com/kstruzzieri/go-llm/ollama"
	"github.com/kstruzzieri/go-llm/provider"
	"github.com/kstruzzieri/go-llm/provider/openaicompat"
)

// hostileText is what a server, model, subprocess or database might choose:
// the marker and a terminal escape (#917).
const hostileText = hostileMarker + hostileEscape

// corpusCase is one failure whose error carries hostile text, the line
// describeFailure(err).line("x") must print for it, and the process exit code
// finishCLI returns (#934).
type corpusCase struct {
	name string
	err  error
	want string
	exit int
}

// httpStatus500 is a model server's HTTP 500 whose reason is reason, the
// shape the native Ollama client returns.
func httpStatus500(reason string) error {
	return &ollama.APIError{StatusCode: 500, Message: reason}
}

// hostileCorpus is one failure per step of describeFailure's order, each
// carrying hostile text beside (or inside) what golem may show. Later tasks
// add rows.
func hostileCorpus() []corpusCase {
	hostile := errors.New(hostileText)
	canary := &agent.BlockedError{Findings: []agent.Finding{{Interceptor: "canary", Verdict: agent.VerdictAbort, Detail: hostileText}}}
	sensitive := &agent.BlockedError{Findings: []agent.Finding{{Interceptor: interceptor.Secrets{}.Name(), Verdict: agent.VerdictBlock, Detail: hostileText}}}
	denied := &provider.DestinationDeniedError{Provider: "cloud", Purpose: "agent"}
	return []corpusCase{
		{"canary beside foreign text", errors.Join(canary, hostile), "run aborted: canary detected outside system instructions", 1},
		{"sensitive block beside foreign text", errors.Join(hostile, sensitive), "run blocked: sensitive content detected", 1},
		{"consent not shown with a foreign render error",
			fmt.Errorf("%w; the model-server section %w: %w", denied, errConsentNotShown, hostile),
			"destination provider cloud not admitted for agent; the question could not be shown, so no answer was accepted", 1},
		{"noninteractive denial beside foreign text",
			errors.Join(&admissionDeniedError{denied: denied, allow: "cloud/https://x.invalid"}, hostile),
			`destination provider cloud not admitted for agent; pass -allow-destination "cloud/https://x.invalid" to permit it`, 1},
		{"golem facts beside foreign text",
			errors.Join(hostile, newUsageError([]string{"-p requires a non-empty prompt"}, "golem: -p requires a non-empty prompt")),
			"-p requires a non-empty prompt", 2},
		{"cancelled request", &url.Error{Op: "Post", URL: "http://x/" + hostileText, Err: context.Canceled}, "interrupted", 1},
		{"chain exhausted by one server error", provider.NewChainExhaustedError([]error{httpStatus500(hostileText)}), "HTTP 500 Internal Server Error", 1},
		{"refused redirect", &url.Error{Op: "Get", URL: "http://x/" + hostileText, Err: provider.ErrRedirectRefused}, redirectRefusedText, 1},
		{"sentinel beside foreign text", fmt.Errorf("%s: %w", hostileText, agent.ErrContextExhausted),
			"the conversation no longer fits the model's context; use /compact or /new", 1},
		{"interceptor block with a foreign detail",
			&agent.BlockedError{Hook: agent.HookToolCall, Findings: []agent.Finding{{Interceptor: "egress", Rule: "deny", Verdict: agent.VerdictBlock, Detail: hostileText}}},
			"tool_call blocked by interceptor egress (deny)", 1},
		{"config diagnostic", fmt.Errorf("%s: %w", hostileText, config.ErrConfigNotFound), "models.json: file not found", 1},
		{"server error", fmt.Errorf("chat: %w", httpStatus500(hostileText)), "HTTP 500 Internal Server Error", 1},
		{"no response", &url.Error{Op: "Post", URL: "http://x/" + hostileText, Err: &net.OpError{Op: "read", Net: "tcp", Err: hostile}}, "no response", 1},
		{"openaicompat stream missing usage beside foreign text", fmt.Errorf("%s: %w", hostileText, openaicompat.ErrStreamMissingUsage), "the server's reply stream ended before its usage report", 1},
		{"ollama malformed stream chunk beside foreign text", fmt.Errorf("ollama: decode chat chunk: %w: %s", ollama.ErrStreamChunkDecode, hostileText), "the server sent a malformed stream chunk", 1},
		{"file error", &fs.PathError{Op: hostileText, Path: hostileText, Err: syscall.ENOENT}, syscall.ENOENT.Error(), 1},
		{"unrecognized", hostile, "x", 1},
		{"unrecognized with a failed discard",
			errors.Join(hostile, &typeaheadDiscardError{cause: hostile}),
			"x; typed-ahead input could not be discarded and may reach the shell", 1},
	}
}

// assertNoHostile fails t when s carries hostile text: the marker, or a raw
// terminal escape.
func assertNoHostile(t *testing.T, s string) {
	t.Helper()
	if strings.Contains(s, hostileMarker) || strings.ContainsRune(s, 0x1b) {
		t.Errorf("human text carries hostile text: %q", s)
	}
}
