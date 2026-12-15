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

func TestMainStartupInterruptDuringCheck(t *testing.T) {
	const childConfig = "GOLEM_TEST_STARTUP_INTERRUPT_CONFIG"
	if cfg := os.Getenv(childConfig); cfg != "" {
		os.Args = []string{"golem", "-config", cfg, "-root", filepath.Join(filepath.Dir(cfg), "workspace"), "-no-probe", "-no-session", "-no-memory", "-no-rag", "-no-project-context", "-no-git-context", "-no-auto-index", "-no-editor", "-p", "hello"}
		main()
		return
	}
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^"+t.Name()+"$")
	started := make(chan struct{})
	srv, e := cancelFixture(t, func() {
		<-started
		if err := cmd.Process.Signal(os.Interrupt); err != nil {
			t.Error(err)
		}
	})
	t.Setenv("HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	cmd.Env = append(os.Environ(), childConfig+"="+e.cfg)
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	close(started)
	err := cmd.Wait()
	var exit *exec.ExitError
	if !errors.As(err, &exit) || exit.ExitCode() != 1 || strings.Count(stderr.String(), "cancelled") != 1 || strings.Contains(stderr.String(), "context canceled") || strings.Contains(stderr.String(), "preflight failed") {
		t.Fatalf("exit %v, stderr %q", err, stderr.String())
	}
	if srv.totalChecks() != 1 || len(mcRows(t, e.root, srv.URL, "openai-compat", "mystery")) != 0 {
		t.Fatal("expected one request and no saved result")
	}
}
