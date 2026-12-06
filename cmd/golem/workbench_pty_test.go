//go:build linux || darwin

package main

import (
	"context"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/kstruzzieri/go-llm/internal/opsfixture"
)

// TestWorkbenchRealPTYStdinRotateRevokeAndShutdown exercises runWorkbench on a
// real Unix PTY: prints launch link, rotates via Enter, revokes via r + Enter,
// and exits cleanly while stdin Read is actively blocked on the open PTY.
func TestWorkbenchRealPTYStdinRotateRevokeAndShutdown(t *testing.T) {
	p := openPTY(t)
	seen := drainMaster(p)
	f := opsfixture.NewLlamaSwap(t)
	cfg := fixtureConfig(t, f.URL())

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		done <- runWorkbench(ctx, []string{"-config", cfg}, p.slave, p.slave, p.slave)
	}()

	waitSeen(seen, func(s string) bool { return len(launchLinkRe.FindAllString(s, -1)) >= 1 })
	links1 := launchLinkRe.FindAllStringSubmatch(seen.String(), -1)
	if len(links1) < 1 {
		t.Fatalf("launch link never appeared on PTY:\n%s", seen.String())
	}
	base, sec1 := parseBaseAndSecret(t, links1[0][0])

	// Send Enter on PTY master -> rotates launch link.
	if _, err := p.master.Write([]byte("\n")); err != nil {
		t.Fatal(err)
	}
	waitSeen(seen, func(s string) bool { return len(launchLinkRe.FindAllString(s, -1)) >= 2 })
	links2 := launchLinkRe.FindAllStringSubmatch(seen.String(), -1)
	if len(links2) < 2 {
		t.Fatalf("rotated launch link never appeared on PTY:\n%s", seen.String())
	}
	_, sec2 := parseBaseAndSecret(t, links2[1][0])

	client := workbenchTestClient()
	if st, _, _ := workbenchRedeem(t, client, base, sec1); st != http.StatusUnauthorized {
		t.Fatalf("old rotated secret status = %d, want 401", st)
	}
	st, tok, _ := workbenchRedeem(t, client, base, sec2)
	if st != http.StatusCreated || tok == "" {
		t.Fatalf("redeem sec2 status = %d", st)
	}

	// Send r + Enter -> revokes live session.
	if _, err := p.master.Write([]byte("r\n")); err != nil {
		t.Fatal(err)
	}
	waitSeen(seen, func(s string) bool { return strings.Contains(s, "all sessions revoked") })
	if !strings.Contains(seen.String(), "all sessions revoked") {
		t.Fatalf("revocation notice missing on PTY:\n%s", seen.String())
	}
	if code, _ := workbenchGet(t, client, base, "/api/v1/meta", tok); code != http.StatusUnauthorized {
		t.Fatalf("meta after PTY r + Enter = %d, want 401", code)
	}

	// Cancel while PTY stdin Read is actively blocked (no EOF written to master).
	start := time.Now()
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("runWorkbench PTY exit error: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("runWorkbench hung on open PTY stdin")
	}
	if elapsed := time.Since(start); elapsed > 4*time.Second {
		t.Fatalf("PTY shutdown took %v, want < 4s", elapsed)
	}
}

// TestWorkbenchRealPTYSignals verifies that both SIGINT and SIGTERM trigger
// clean exit-0 shutdown on a real PTY while stdin Read is blocked.
func TestWorkbenchRealPTYSignals(t *testing.T) {
	for _, sig := range []syscall.Signal{syscall.SIGINT, syscall.SIGTERM} {
		t.Run(sig.String(), func(t *testing.T) {
			held := make(chan os.Signal, 1)
			signal.Notify(held, sig)
			defer signal.Stop(held)

			p := openPTY(t)
			seen := drainMaster(p)
			f := opsfixture.NewLlamaSwap(t)
			cfg := fixtureConfig(t, f.URL())

			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			done := make(chan error, 1)
			go func() {
				done <- runWorkbench(ctx, []string{"-config", cfg}, p.slave, p.slave, p.slave)
			}()

			waitSeen(seen, func(s string) bool { return len(launchLinkRe.FindAllString(s, -1)) >= 1 })
			if len(launchLinkRe.FindAllString(seen.String(), -1)) < 1 {
				t.Fatalf("launch link never appeared before %v:\n%s", sig, seen.String())
			}

			if err := syscall.Kill(os.Getpid(), sig); err != nil {
				t.Fatal(err)
			}
			select {
			case err := <-done:
				if err != nil {
					t.Fatalf("runWorkbench after %v returned error: %v", sig, err)
				}
			case <-time.After(5 * time.Second):
				t.Fatalf("%v did not shut down runWorkbench within 5s", sig)
			}
		})
	}
}
