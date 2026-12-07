//go:build unix

package sqlitedsn

import "golang.org/x/sys/unix"

// kernelGetwd returns the working directory as the kernel reports it: the
// directory SQLite resolves a relative name against (#891, D1, spec §5.3).
// Unlike os.Getwd it never answers with $PWD, a cached directory or a walk up
// the parents, since SQLite's getcwd has none of those fallbacks.
func kernelGetwd() (string, error) { return unix.Getwd() }
