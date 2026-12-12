//go:build !unix

package sqlitedsn

import "errors"

// kernelGetwd is Unix only. On Windows SQLite resolves every name with
// GetFullPathNameW, so the resolver never reads the working directory itself
// and never calls this.
func kernelGetwd() (string, error) {
	return "", errors.New("the kernel working directory is read only on Unix")
}
