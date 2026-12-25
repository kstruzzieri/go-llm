//go:build darwin || linux || windows

package config

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"runtime"
	"strings"

	"github.com/zalando/go-keyring"
)

type osCredentialStore struct{}

// NewOSCredentialStore returns the platform-backed OS credential store using
// macOS Keychain, Windows Credential Manager, or Linux Secret Service via
// zalando/go-keyring (pure Go, CGO_ENABLED=0).
func NewOSCredentialStore() CredentialStore {
	return osCredentialStore{}
}

func (osCredentialStore) Get(service, account string) (string, error) {
	secret, err := readKeyringItem(service, account)
	if err != nil {
		return "", classifyKeyringError(err)
	}
	if secret == "" {
		return "", ErrCredentialNotFound
	}
	return secret, nil
}

func (osCredentialStore) Set(service, account, secret string) error {
	if secret == "" {
		return diagWrap(CodeInvalidArgument, SubjectNone, "",
			errors.New("config: credential secret must not be empty"))
	}
	if err := keyring.Set(service, account, secret); err != nil {
		return classifyKeyringError(err)
	}
	return nil
}

func (osCredentialStore) Delete(service, account string) error {
	if err := keyring.Delete(service, account); err != nil {
		return classifyKeyringError(err)
	}
	return nil
}

// classifyKeyringError maps zalando/go-keyring errors to bounded, secret-free
// sentinel errors. Raw command or backend text is never forwarded verbatim so
// no secret bytes or host-specific output can leak into diagnostics or logs.
func classifyKeyringError(err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, keyring.ErrNotFound) {
		return ErrCredentialNotFound
	}
	if errors.Is(err, keyring.ErrUnsupportedPlatform) {
		return ErrCredentialStoreUnavailable
	}
	if errors.Is(err, keyring.ErrSetDataTooBig) {
		return diagWrap(CodeInvalidArgument, SubjectNone, "",
			errors.New("config: credential exceeds OS credential store size limit"))
	}
	if errors.Is(err, exec.ErrNotFound) || errors.Is(err, os.ErrNotExist) {
		return ErrCredentialStoreUnavailable
	}
	if errors.Is(err, os.ErrPermission) {
		return ErrCredentialAccessDenied
	}

	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) && runtime.GOOS == "darwin" {
		switch exitErr.ExitCode() {
		case 44: // errSecItemNotFound
			return ErrCredentialNotFound
		case 36, 51, 128: // errSecInteractionNotAllowed, errSecAuthFailed, errSecUserCanceled
			return fmt.Errorf("%w (keychain status %d)", ErrCredentialAccessDenied, exitErr.ExitCode())
		default:
			return fmt.Errorf("%w (keychain status %d)", ErrCredentialStoreUnavailable, exitErr.ExitCode())
		}
	}

	// Lowercased substring classification on error messages for Linux D-Bus /
	// Secret Service and Windows Credential Manager without forwarding the raw
	// backend error string.
	msg := strings.ToLower(err.Error())
	switch {
	case strings.Contains(msg, "access denied"),
		strings.Contains(msg, "access is denied"),
		strings.Contains(msg, "permission denied"),
		strings.Contains(msg, "locked"),
		strings.Contains(msg, "dismissed"),
		strings.Contains(msg, "canceled"),
		strings.Contains(msg, "cancelled"),
		strings.Contains(msg, "user interaction is not allowed"):
		return ErrCredentialAccessDenied
	default:
		return ErrCredentialStoreUnavailable
	}
}
