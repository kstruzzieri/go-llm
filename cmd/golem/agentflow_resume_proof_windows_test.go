//go:build windows

package main

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

// TestReadResumeProofLockedRead: on Windows a byte-range lock held through
// another handle lets readResumeProof open and stat the proof, then fails
// its read. The line prints golem's own path and the OS's errno words, never
// the root, and Error() keeps the stdlib error (#917 M59, R5).
func TestReadResumeProofLockedRead(t *testing.T) {
	root := filepath.Join(t.TempDir(), hostileMarker)
	path := filepath.Join(root, ".agent", "proof-pack.json")
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("retained proof"), 0o600); err != nil {
		t.Fatal(err)
	}
	lease, err := acquireFlockLease(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = lease.Close() })
	_, native := os.ReadFile(path)
	if !errors.Is(native, errorLockViolation) {
		t.Fatalf("fixture: native read = %v, want %v", native, errorLockViolation)
	}
	_, err = readResumeProof(path)
	if want := "read existing proof before resume: " + native.Error(); err == nil || err.Error() != want {
		t.Fatalf("err = %v\nwant %s", err, want)
	}
	if !errors.Is(err, errorLockViolation) {
		t.Fatalf("err = %v does not unwrap to %v", err, errorLockViolation)
	}
	line := resumeLine(err)
	if want := "agentflow resume failed: " + existingProofReadText + " (" + errorLockViolation.Error() + ")\n"; line != want {
		t.Fatalf("resume line = %q\nwant %q", line, want)
	}
	assertNoHostile(t, line)
}
