//go:build windows

package sqlitedsn

import (
	"path/filepath"
	"syscall"
)

// windowsTargetDisk is step 6 on Windows (#891, spec §5.4): windowsDisk with
// the platform's own GetFullPathNameW (syscall.FullPath) and filepath.Abs.
func windowsTargetDisk(name string, isURI bool) (string, error) {
	return windowsDisk(name, isURI, syscall.FullPath, filepath.Abs)
}
