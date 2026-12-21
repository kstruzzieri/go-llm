//go:build !unix

package main

import "os"

// checkpointOwnerAndModeOK relies on host profile ACLs on non-Unix platforms,
// mirroring signing and memory hardened loaders.
func checkpointOwnerAndModeOK(fi os.FileInfo) bool {
	return fi != nil
}
