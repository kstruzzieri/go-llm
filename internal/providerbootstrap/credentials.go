package providerbootstrap

import (
	"os"

	"github.com/kstruzzieri/go-llm/config"
)

// CommandCredentialStore selects the store for Golem and go-llm-mcp. Hosts
// without a keyring can skip even the first lookup. Library callers choose
// their own store independently of the process environment.
func CommandCredentialStore() config.CredentialStore {
	if os.Getenv("GO_LLM_NO_CREDENTIAL_STORE") == "1" {
		return nil
	}
	return config.NewOSCredentialStore()
}
