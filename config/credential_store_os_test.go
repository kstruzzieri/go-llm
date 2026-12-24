//go:build darwin || linux || windows

package config

import (
	"errors"
	"os"
	"os/exec"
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
