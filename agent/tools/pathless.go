package tools

import (
	"errors"
	"fmt"
	"io/fs"
	"syscall"
)

// pathlessFailure keeps a filesystem failure's operation and errno and drops
// every pathname in it. Inside a private temp or a scratch tree that pathname
// names the child that failed, which the command chose (a credential-shaped
// name, say), and cleanup and capture diagnostics reach the model without
// passing the command's credential screen. op names the operation when err
// carries none of its own.
func pathlessFailure(op string, err error) error {
	var pe *fs.PathError
	if errors.As(err, &pe) {
		op = pe.Op
	}
	var errno syscall.Errno
	if !errors.As(err, &errno) {
		return errors.New(op + ": failed")
	}
	return fmt.Errorf("%s: %w", op, errno)
}
