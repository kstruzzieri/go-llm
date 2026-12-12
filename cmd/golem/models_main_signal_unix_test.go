//go:build unix

package main

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestMainModelsInterruptDuringDiscovery(t *testing.T) {
	const childConfig = "GOLEM_TEST_MODELS_INTERRUPT_CONFIG"
	if cfg := os.Getenv(childConfig); cfg != "" {
		// The first discovery request proves the signal handler is installed.
		// Hold its reply until cancellation so discovery cannot finish first.
		release := make(chan struct{})
		defer close(release)
		serveViewHTTP(t, func(http.ResponseWriter, *http.Request) {
			if err := syscall.Kill(os.Getpid(), syscall.SIGINT); err != nil {
				t.Error(err)
				return
			}
			<-release
		})
		os.Args = []string{"golem", "models", "-config", cfg, "-root", filepath.Dir(cfg)}
		main()
		return
	}

	cfg := cfg857(t, prov857("local", "http://127.0.0.1:1"), model857("agent", "model", "local", full857), `"agent":"agent"`)
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^"+t.Name()+"$")
	cmd.Env = append(os.Environ(), childConfig+"="+cfg)
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	err := cmd.Run()
	var exit *exec.ExitError
	if !errors.As(err, &exit) || exit.ExitCode() != 1 {
		t.Fatalf("exit = %v, want status 1; stderr %q", err, stderr.String())
	}
	// Admission may describe the model server before the scan starts.
	if got := stderr.String(); !strings.HasSuffix(got, "cancelled\n") || strings.Count(got, "cancelled\n") != 1 ||
		strings.Contains(got, "context canceled") || strings.Contains(got, "no local openai-compat server") || stdout.Len() != 0 {
		t.Fatalf("stdout %q, stderr %q; want only the cancellation after admission", stdout.String(), got)
	}
}
