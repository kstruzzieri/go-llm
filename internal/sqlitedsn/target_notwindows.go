//go:build !windows

package sqlitedsn

import "errors"

// windowsTargetDisk is Windows only: fileDisk never calls it on another OS.
// It exists so target.go builds everywhere (#891); windowsDisk's rules are
// tested on every OS with models of the Windows functions.
func windowsTargetDisk(string, bool) (string, error) {
	return "", errors.New("the Windows full path is computed only on Windows")
}
