//go:build linux && keyring_integration

package config

import (
	"context"
	"crypto/rand"
	"errors"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"
)

// TestLinuxSecretServiceRead starts a private session bus and a disposable
// GNOME keyring. Only the shell running on that new bus may lock a collection.
func TestLinuxSecretServiceRead(t *testing.T) {
	const phase = "GO_LLM_TEST_PRIVATE_KEYRING"
	if mode := os.Getenv(phase); mode != "" {
		store := NewOSCredentialStore()
		name, url := "test-"+rand.Text(), "https://example.invalid"
		switch mode {
		case "unlocked":
			key := rand.Text()
			if err := StoreProviderCredential(store, name, url, key); err != nil {
				t.Fatal(err)
			}
			got, err := LookupProviderCredential(store, name, url)
			if delErr := DeleteProviderCredential(store, name, url); delErr != nil {
				t.Fatal(delErr)
			}
			if err != nil || got != key {
				t.Fatalf("Secret Service round trip failed: %v", err)
			}
		case "locked":
			// Even a missing item used to request a collection unlock.
			if _, err := LookupProviderCredential(store, name, url); !errors.Is(err, ErrCredentialAccessDenied) {
				t.Fatalf("locked lookup error = %v", err)
			}
		default:
			t.Fatal("unexpected keyring test phase")
		}
		return
	}
	for _, name := range []string{"dbus-run-session", "dbus-monitor", "gnome-keyring-daemon", "gdbus"} {
		if _, err := exec.LookPath(name); err != nil {
			t.Skipf("Linux Secret Service test needs %s", name)
		}
	}
	const script = `
gnome-keyring-daemon --unlock --components=secrets
GO_LLM_TEST_PRIVATE_KEYRING=unlocked "$1" -test.run '^TestLinuxSecretServiceRead$'
gdbus call --session -d org.freedesktop.secrets -o /org/freedesktop/secrets \
  -m org.freedesktop.Secret.Service.Lock "[objectpath '/org/freedesktop/secrets/collection/login']"
dbus-monitor --session "type='method_call',interface='org.freedesktop.Secret.Service',member='Unlock'" > "$HOME/events" &
monitor=$!
trap 'kill "$monitor"' EXIT
# Wait for the monitor's own NameAcquired signal before testing the read.
until grep -q NameAcquired "$HOME/events"; do kill -0 "$monitor"; sleep 0.05; done
GO_LLM_TEST_PRIVATE_KEYRING=locked "$1" -test.run '^TestLinuxSecretServiceRead$'
if grep -q member=Unlock "$HOME/events"; then echo 'implicit lookup requested an unlock'; exit 1; fi
`
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "dbus-run-session", "--", "sh", "-ec", script, "keyring-test", os.Args[0])
	cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "HOME=" + t.TempDir(), "XDG_RUNTIME_DIR=" + t.TempDir()}
	cmd.Stdin = strings.NewReader(rand.Text())
	cmd.WaitDelay = time.Second
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("private Secret Service: %v\n%s", err, out)
	}
}
