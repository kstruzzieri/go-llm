//go:build !darwin && !linux && !windows

package config

type unsupportedCredentialStore struct{}

// NewOSCredentialStore returns a CredentialStore that reports
// ErrCredentialStoreUnavailable on platforms without a supported OS secret
// store backend.
func NewOSCredentialStore() CredentialStore {
	return unsupportedCredentialStore{}
}

func (unsupportedCredentialStore) Get(string, string) (string, error) {
	return "", ErrCredentialStoreUnavailable
}

func (unsupportedCredentialStore) Set(string, string, string) error {
	return ErrCredentialStoreUnavailable
}

func (unsupportedCredentialStore) Delete(string, string) error {
	return ErrCredentialStoreUnavailable
}
