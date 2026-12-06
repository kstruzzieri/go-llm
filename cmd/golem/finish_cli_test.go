package main

import (
	"bytes"
	"errors"
	"flag"
	"fmt"
	"testing"
)

// TestFinishCLIMatchesMain pins main's final writer (#917): every exit path
// writes today's bytes and returns today's code.
func TestFinishCLIMatchesMain(t *testing.T) {
	plain := errors.New("boom")
	cases := []struct {
		name string
		err  error
		want string
		code int
	}{
		{"nil", nil, "", 0},
		{"help", flag.ErrHelp, "", 0},
		{"wrapped help", fmt.Errorf("x: %w", flag.ErrHelp), "", 0},
		{"status exit with diagnostic", &agentflowStatusExit{code: 3, diagnostic: "state odd"}, "golem: state odd\n", 3},
		{"status exit without diagnostic", &agentflowStatusExit{code: 2}, "", 2},
		{"audit exit", newAuditExitError(1), "", 1},
		{"index failed", errIndexFailed, "", 1},
		{"one-shot failed", errOneShotFailed, "", 1},
		{"agentflow task failed", errAgentflowTaskFailed, "", 1},
		{"source failed", errSourceFailed, "", 1},
		{"reported models cancellation", &reportedModelsCancellation{}, "", 1},
		{"unrecognized", plain, "golem: boom\n", 1},
		{"usage error", wrapUsageError(plain), "golem: boom\n", 2},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var buf bytes.Buffer
			code := finishCLI(tc.err, fatalContext{}, &buf)
			if code != tc.code || buf.String() != tc.want {
				t.Errorf("finishCLI = (%d, %q), want (%d, %q)", code, buf.String(), tc.code, tc.want)
			}
		})
	}
}
