//go:build !windows

package sqlitetest

// symlinkPrivilegeRefused is false off Windows: making a symlink needs no
// privilege there, so every refusal fails the fixture (#891).
func symlinkPrivilegeRefused(error) bool { return false }
