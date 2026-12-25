//go:build darwin || linux || windows

package config

import (
	"errors"
	"os"
	"os/exec"
	"runtime"
	"strconv"
	"strings"
	"testing"

	"github.com/zalando/go-keyring"
)

func TestClassifyKeyringError(t *testing.T) {
	const leakedSecret = "sk-must-never-appear-in-classified-error-9999"

	cases := []struct {
		name     string
		in       error
		wantErr  error
		wantCode ErrorCode
	}{
		{
			name:    "not found",
			in:      keyring.ErrNotFound,
			wantErr: ErrCredentialNotFound,
		},
		{
			name:    "unsupported platform",
			in:      keyring.ErrUnsupportedPlatform,
			wantErr: ErrCredentialStoreUnavailable,
		},
		{
			name:     "set data too big",
			in:       keyring.ErrSetDataTooBig,
			wantCode: CodeInvalidArgument,
		},
		{
			name:    "exec not found",
			in:      exec.ErrNotFound,
			wantErr: ErrCredentialStoreUnavailable,
		},
		{
			name:    "os ErrPermission",
			in:      os.ErrPermission,
			wantErr: ErrCredentialAccessDenied,
		},
		{
			name:    "windows access is denied",
			in:      errors.New("Access is denied. " + leakedSecret),
			wantErr: ErrCredentialAccessDenied,
		},
		{
			name:    "generic access denied",
			in:      errors.New("access denied: " + leakedSecret),
			wantErr: ErrCredentialAccessDenied,
		},
		{
			name:    "secret service locked",
			in:      errors.New("collection is locked (" + leakedSecret + ")"),
			wantErr: ErrCredentialAccessDenied,
		},
		{
			name:    "headless dbus unavailable",
			in:      errors.New("dbus: cannot autolaunch (" + leakedSecret + ")"),
			wantErr: ErrCredentialStoreUnavailable,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := classifyKeyringError(tc.in)
			if got == nil {
				t.Fatal("classifyKeyringError returned nil")
			}
			if tc.wantErr != nil && !errors.Is(got, tc.wantErr) {
				t.Fatalf("classifyKeyringError(%v) = %v, want errors.Is %v", tc.in, got, tc.wantErr)
			}
			if tc.wantCode != "" {
				assertDiag(t, got, tc.wantCode, SubjectNone, "")
			}
			if strings.Contains(got.Error(), leakedSecret) {
				t.Fatalf("classified error leaked raw backend bytes: %v", got)
			}
		})
	}
}

// On macOS go-keyring reports a Keychain failure as the security command's
// exit status. Only that status says whether the item is missing, access was
// refused, or the store cannot be used.
func TestClassifyKeyringErrorDarwinExitStatus(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("the exit-status mapping applies to macOS only")
	}
	cases := []struct {
		status int
		want   error
	}{
		{44, ErrCredentialNotFound},
		{36, ErrCredentialAccessDenied},
		{51, ErrCredentialAccessDenied},
		{128, ErrCredentialAccessDenied},
		{1, ErrCredentialStoreUnavailable},
	}
	for _, tc := range cases {
		t.Run(strconv.Itoa(tc.status), func(t *testing.T) {
			err := exec.Command("/bin/sh", "-c", "exit "+strconv.Itoa(tc.status)).Run()
			var exitErr *exec.ExitError
			if !errors.As(err, &exitErr) {
				t.Fatalf("fixture did not exit with a status: %v", err)
			}
			if got := classifyKeyringError(err); !errors.Is(got, tc.want) {
				t.Fatalf("status %d classified as %v, want %v", tc.status, got, tc.want)
			}
		})
	}
}
