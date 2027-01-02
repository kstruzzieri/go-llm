//go:build !darwin && !linux

package tools

// Non-darwin/non-linux builds have no native sandbox backend;
// NewStdioProcessLauncher fails closed through newExecBackend with
// ErrSandboxPolicy.
