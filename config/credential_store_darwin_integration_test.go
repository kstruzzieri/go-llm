//go:build darwin && keyring_integration

package config

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"testing"
)

// TestOSCredentialStoreMacOSKeychainRoundTrip exercises real macOS Keychain
// Set -> Get -> Delete through zalando/go-keyring using a unique synthetic
// provider name and endpoint, and guarantees cleanup on exit.
func TestOSCredentialStoreMacOSKeychainRoundTrip(t *testing.T) {
	var nonce [8]byte
	if _, err := rand.Read(nonce[:]); err != nil {
		t.Fatalf("rand.Read: %v", err)
	}
	suffix := hex.EncodeToString(nonce[:])
	providerName := "golem-it-" + suffix
	baseURL := "https://keyring-test-" + suffix + ".invalid/v1"
	const syntheticSecret = "sk-golem-it-synthetic-keychain-fixture-0001"

	store := NewOSCredentialStore()
	t.Cleanup(func() {
		_ = DeleteProviderCredential(store, providerName, baseURL)
	})

	if _, err := LookupProviderCredential(store, providerName, baseURL); !errors.Is(err, ErrCredentialNotFound) {
		t.Fatalf("initial lookup err = %v, want ErrCredentialNotFound", err)
	}

	if err := StoreProviderCredential(store, providerName, baseURL, syntheticSecret); err != nil {
		t.Fatalf("StoreProviderCredential: %v", err)
	}

	got, err := LookupProviderCredential(store, providerName, baseURL)
	if err != nil {
		t.Fatalf("LookupProviderCredential: %v", err)
	}
	if got != syntheticSecret {
		t.Fatalf("LookupProviderCredential returned mismatched secret (len %d vs %d)", len(got), len(syntheticSecret))
	}

	if err := DeleteProviderCredential(store, providerName, baseURL); err != nil {
		t.Fatalf("DeleteProviderCredential: %v", err)
	}

	if _, err := LookupProviderCredential(store, providerName, baseURL); !errors.Is(err, ErrCredentialNotFound) {
		t.Fatalf("post-delete lookup err = %v, want ErrCredentialNotFound", err)
	}
}
